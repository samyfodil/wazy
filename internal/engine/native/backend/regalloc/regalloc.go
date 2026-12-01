// Package regalloc performs register allocation. The algorithm can work on any ISA by implementing the interfaces in
// api.go.
//
// References:
//   - https://web.stanford.edu/class/archive/cs/cs143/cs143.1128/lectures/17/Slides17.pdf
//   - https://en.wikipedia.org/wiki/Chaitin%27s_algorithm
//   - https://llvm.org/ProjectsWithLLVM/2004-Fall-CS426-LS.pdf
//   - https://pfalcon.github.io/ssabook/latest/book-full.pdf: Chapter 9. for liveness analysis.
//   - https://github.com/golang/go/blob/release-branch.go1.21/src/cmd/compile/internal/ssa/regalloc.go
package regalloc

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
)

// NewAllocator returns a new Allocator.
func NewAllocator[I Instr, B Block[I], F Function[I, B]](allocatableRegs *RegisterInfo) Allocator[I, B, F] {
	a := Allocator[I, B, F]{
		regInfo:            allocatableRegs,
		phiDefInstListPool: nativeapi.NewPool[phiDefInstList[I]](resetPhiDefInstList[I]),
		blockStates:        nativeapi.NewIDedPool[blockState[I, B, F]](resetBlockState[I, B, F]),
	}
	a.state.vrStates = nativeapi.NewIDedPool[vrState[I, B, F]](resetVrState[I, B, F])
	a.state.argRegs = allocatableRegs.CalleeSavedArgRegisters
	a.state.reset()
	a.setAllocatable(0)
	return a
}

// Reserve keeps the registers in rs out of the allocations that follow, on top of those RegisterInfo
// leaves out, until it is called again: a backend can keep registers of its own in some functions only.
func (a *Allocator[I, B, F]) Reserve(rs RegSet) {
	if rs != a.reserved {
		a.setAllocatable(rs)
	}
}

func (a *Allocator[I, B, F]) setAllocatable(reserved RegSet) {
	a.reserved, a.allocatableSet = reserved, 0
	for typ, regs := range a.regInfo.AllocatableRegisters {
		all, leaf := a.allRegs[typ][:0], a.leafRegs[typ][:0]
		for _, r := range regs {
			if !reserved.has(r) {
				a.allocatableSet = a.allocatableSet.add(r)
				all = append(all, r)
				if !a.regInfo.CalleeSavedRegisters.has(r) {
					leaf = append(leaf, r)
				}
			}
		}
		for _, r := range all {
			if a.regInfo.CalleeSavedRegisters.has(r) {
				leaf = append(leaf, r)
			}
		}
		a.allRegs[typ], a.leafRegs[typ] = all, leaf
	}
	a.allocatable = a.allRegs
}

type (
	// RegisterInfo holds the statically-known ISA-specific register information.
	RegisterInfo struct {
		// AllocatableRegisters is a 2D array of allocatable RealReg, indexed by regTypeNum and regNum.
		// The order matters: the first element is the most preferred one when allocating.
		AllocatableRegisters [NumRegType][]RealReg
		CalleeSavedRegisters RegSet
		// CalleeSavedArgRegisters are the callee-saved registers arguments are passed in.
		CalleeSavedArgRegisters RegSet
		CallerSavedRegisters    RegSet
		RealRegToVReg           []VReg
		// RealRegName returns the name of the given RealReg for debugging.
		RealRegName func(r RealReg) string
		RealRegType func(r RealReg) RegType
	}

	// Allocator is a register allocator.
	Allocator[I Instr, B Block[I], F Function[I, B]] struct {
		// regInfo is static per ABI/ISA, and is initialized by the machine during Machine.PrepareRegisterAllocator.
		regInfo *RegisterInfo
		// allocatableSet is the set of RealReg allRegs holds.
		allocatableSet RegSet
		// reserved is what Reserve keeps out of regInfo's allocatable registers.
		reserved RegSet
		// allocatable is the order registers are taken in for the function being allocated: allRegs, or,
		// for one that makes no call, leafRegs, its callee-saved registers last, as it would save and
		// restore them for nothing while a register no call is there to clobber is free.
		allocatable              [NumRegType][]RealReg
		allRegs, leafRegs        [NumRegType][]RealReg
		allocatedCalleeSavedRegs []VReg
		vs                       []VReg
		ss                       []*vrState[I, B, F]
		copies                   []_copy[I, B, F]
		phiDefInstListPool       nativeapi.Pool[phiDefInstList[I]]

		// Followings are re-used during various places.
		blks  []B
		reals []RealReg
		// liveInsBuf backs every blockState's live-in ranges for the function being allocated. Blocks only
		// ever append to its tail, so a single buffer (whose capacity survives across functions) replaces
		// one growing slice per block.
		liveInsBuf []*vrState[I, B, F]
		// useBuf holds the Uses of every instruction of the block being allocated, delimited by useEnds.
		// allocBlock walks the block twice, and the iterator yields the very same instructions both times,
		// so the second walk replays this instead of decoding Uses out of the encoding again.
		useBuf  []VReg
		useEnds []int32
		// callPCs are the program counters of the calls in the block being allocated, and curPC that of
		// the instruction being allocated. See evictionCost.
		callPCs []programCounter
		curPC   programCounter
		// loopDepth is indexed by block ID: how many loops each block is nested in. See computeLoopDepths.
		loopDepth []uint8
		// loopBlocks lists the blocks of every loop, the range of each header's in loopBlocksOf, so that
		// loopClobbers, indexed by header, can gather the fixed registers anything in the loop overwrites
		// from blockClobbers, indexed by block. A value live across the loop is better elsewhere.
		loopBlocks    []int32
		loopBlocksOf  map[int32][2]int32
		blockClobbers []RegSet
		loopClobbers  map[int32]RegSet
		// feeders are the values recordFeed found copied into another.
		feeders []*vrState[I, B, F]
		// firstUseBuf is parallel to liveInsBuf: where a live-in is first used in its block, from the
		// block's start, or -1. distBuf holds the blocks' next-use distances, and stamp numbers the passes
		// that use vrState scratch. See computeNextUseDistances.
		firstUseBuf []int32
		distBuf     []int32
		nextUseWork []edge[I, B, F]
		stamp       int32
		// outStamp and blockLen are, for the block being allocated, the stamp of its live-outs' distances
		// and how many instructions it has. See evictionCost.
		outStamp, blockLen int32
		// outPending is set while outBlk's live-outs' distances are still to be found: most blocks
		// evict nothing, and so never need them. See settleOut.
		outPending bool
		outBlk     B
		outF       F
		// distPending is set while computeNextUseDistances has yet to run for the function being
		// allocated: it runs when a distance is first needed, and many functions never need one.
		distPending bool
		// nextUseAfter is parallel to useBuf: for each use, the program counter of the same value's next
		// use in the block, programCounterLiveOut if it has none but stays live, or -1 if it dies there.
		nextUseAfter []programCounter
		// edgeDefs, edgeMoves and edgeStores are resolveEdge's: the values it marked, the moves into the
		// registers the successor starts with, and the stores into the slots of parameters it starts
		// without.
		edgeDefs              []*vrState[I, B, F]
		edgeMoves, edgeStores []edgeMove[I, B, F]
		// spills collects the vrStates that recordReload marked spilled, so that scheduleSpills does not
		// have to rescan every VRegID the function allocated to find the few percent that were.
		spills []*vrState[I, B, F]
		// edges holds, for each block edgesOf was asked about, its successors as f.Succ gives them and then
		// its predecessors as f.Pred does, each with its blockState: both go through the backend's block
		// wrappers on every call, and the passes over the CFG ask for the same edges over and over.
		edges []edge[I, B, F]
		// instrs records, for each block from instrsBegin, what livenessAnalysis found of its instructions,
		// from the last: what allocBlock's first walk needs, without asking the instructions again. Each
		// one's uses end at usesEnd in instrUses.
		instrs    []instrRecord
		instrUses []VReg

		// Following two fields are updated while iterating the blocks in the reverse postorder.
		state       state[I, B, F]
		blockStates nativeapi.IDedPool[blockState[I, B, F]]
	}

	// instrRecord is what livenessAnalysis records of an instruction: whether it is a call, and an
	// indirect one, and whether it is a copy, defining def.
	instrRecord struct {
		usesEnd              int32
		call, indirect, copy bool
		// multiDef is set for an instruction defining more than one register, and def is the one an
		// instruction of a single definition defines.
		multiDef bool
		def      VReg
	}

	// edgeMove is a value an edge out of a block moves into the register to, or a parameter's slot: val
	// from the register from, or from the stack if from is RealRegInvalid. dst is what to holds then: val,
	// or the parameter val is passed to.
	edgeMove[I Instr, B Block[I], F Function[I, B]] struct {
		val, dst *vrState[I, B, F]
		from, to RealReg
	}

	// edge is a block at the other end of an edge, nil for the return block, and its blockState.
	edge[I Instr, B Block[I], F Function[I, B]] struct {
		blk B
		st  *blockState[I, B, F]
	}

	// _copy represents a source and destination pair of a copy instruction.
	_copy[I Instr, B Block[I], F Function[I, B]] struct {
		src   *vrState[I, B, F]
		dstID VRegID
	}

	// programCounter represents an opaque index into the program which is used to represents a LiveInterval of a VReg.
	programCounter int32

	state[I Instr, B Block[I], F Function[I, B]] struct {
		argRealRegs []VReg
		regsInUse   regInUseSet[I, B, F]
		vrStates    nativeapi.IDedPool[vrState[I, B, F]]
		// realRegStates holds the vrState of every VReg reserved for a real register (ID < vRegIDReservedForRealNum).
		// They are the same for every function, so they live here instead of being re-allocated from vrStates --
		// and re-linked into its ID table -- on each livenessAnalysis.
		realRegStates [vRegIDReservedForRealNum]vrState[I, B, F]

		currentBlockID int32

		// allocatedRegSet is a set of RealReg that are allocated during the allocation phase. This is reset per function.
		allocatedRegSet RegSet
		// savesAllCalleeSaved is set once a call a throw may resume at has made allocatedRegSet all of
		// them. See releaseCalleeSavedRegs.
		savesAllCalleeSaved bool
		// writtenRegSet has the registers of RegisterInfo.CalleeSavedArgRegisters that hold anything but
		// the argument they came in with, whose vreg argVRegs has: that one is the copy of the register
		// the function starts with, and since a vreg's value never changes, the register keeps its own.
		writtenRegSet RegSet
		argVRegs      [64]VRegID
		// argRegs is RegisterInfo.CalleeSavedArgRegisters.
		argRegs RegSet
	}

	blockState[I Instr, B Block[I], F Function[I, B]] struct {
		// liveInsBegin/liveInsEnd delimit the VRegs live at the beginning of the block inside
		// Allocator.liveInsBuf, as computed by the block-wise pass of livenessAnalysis.
		liveInsBegin, liveInsEnd int32
		// loopLiveInsBegin/loopLiveInsEnd delimit the extra live-ins that loopTreeDFS propagates down the
		// loop nesting forest: those of the loop not among the block's own. Empty until loopTreeDFS runs.
		loopLiveInsBegin, loopLiveInsEnd int32
		// distBegin indexes Allocator.distBuf: from there, one next-use distance for each of the block's
		// live-ins and then each of its loop live-ins. See computeNextUseDistances.
		distBegin int32
		// queued is whether computeNextUseDistances has the block to visit again.
		queued bool
		// depth is the block's loop depth, from loopDepth, once computeNextUseDistances has run.
		depth uint8
		// instrCount is how many instructions the block has.
		instrCount int32
		// instrsBegin and instrsEnd delimit the block's records in Allocator.instrs, whose uses start at
		// instrUsesBegin in Allocator.instrUses.
		instrsBegin, instrsEnd, instrUsesBegin int32
		// edgesBegin indexes Allocator.edges: the block's nSucc successors, then its nPred predecessors.
		// nSucc is -1 until edgesOf records them.
		edgesBegin, nSucc, nPred int32
		// seen is true if the block is visited during the liveness analysis.
		seen bool
		// visited is true if the block is visited during the allocation phase.
		visited            bool
		startFromPredIndex int
		// startRegs is a list of RealReg that are used at the beginning of the block. This is used to fix the merge edges.
		startRegs regInUseSet[I, B, F]
		// endRegs is a list of RealReg that are used at the end of the block. This is used to fix the merge edges.
		endRegs regInUseSet[I, B, F]
	}

	vrState[I Instr, B Block[I], f Function[I, B]] struct {
		v VReg
		r RealReg
		// defInstr is the instruction that defines this value. If this is the phi value and not the entry block, this is nil.
		defInstr I
		// defBlk is the block that defines this value. If this is the phi value, this is the block whose arguments contain this value.
		defBlk B
		// lca = lowest common ancestor. This is the block that is the lowest common ancestor of all the blocks that
		// reloads this value. This is used to determine the spill location. Only valid if spilled=true.
		lca B
		// lastUse is the program counter of the last use of this value. This changes while iterating the block, and
		// should not be used across the blocks as it becomes invalid. To check the validity, use lastUseUpdatedAtBlockID.
		lastUse                 programCounter
		lastUseUpdatedAtBlockID int32
		// nextUse is the program counter of this value's next use in the block being allocated, valid
		// while nextUseBlockID is that block's ID. See state.nextUseOf.
		nextUse        programCounter
		nextUseBlockID int32
		// crosses is the fixed registers instructions overwrite while this value is live across them, other
		// than a call's: in one of those, the value would be moved out of the way there.
		crosses RegSet
		// loopMark is the ID of the block loopTreeDFS last found this value live into, from its own
		// live-ins or from what it propagated there.
		loopMark int32
		// firstUse is, while firstUseBlk is that block's ID, where livenessAnalysis found this value first
		// used in a block, counting instructions from the end.
		firstUse, firstUseBlk int32
		// dist is the distance from the end of a block to this value's next use, valid while distStamp
		// is the stamp nearestAfter ran with; own/ownStamp is computeNextUseDistances' scratch.
		dist, distStamp int32
		own, ownStamp   int32
		// feeds and feeds2 are values this one is copied into, if any; see homeOf. A loop variable
		// typically feeds two: its loop header's parameter and a parameter of the block after the loop.
		feeds, feeds2 *vrState[I, B, f]
		// feedsReg is the fixed register this value is copied into, if any, such as a call's argument
		// register.
		feedsReg RealReg
		// feedBlk is the block of the copy into feeds.
		feedBlk B
		// feedsMany is whether this value is copied into more values than feeds and feeds2.
		feedsMany bool
		// slotOf is the block parameter whose spill slot this value spills to, if any, and sharer the
		// value that spills to this block parameter's. See shareSpillSlots.
		slotOf, sharer *vrState[I, B, f]
		// homeReg is, for a block parameter, the register its block starts with it in, once known.
		// A value feeding it is best defined there, which makes the copy into it a no-op.
		homeReg RealReg
		// spilled is true if this value is spilled i.e. the value is reload from the stack somewhere in the program.
		//
		// Note that this field is used during liveness analysis for different purpose. This is used to determine the
		// value is live-in or not.
		spilled bool
		// isPhi is true if this is a phi value.
		isPhi      bool
		desiredLoc desiredLoc
		// phiDefInstList is a list of instructions that defines this phi value.
		// This is used to determine the spill location, and only valid if isPhi=true.
		*phiDefInstList[I]
		// edgeSrc is, while resolveEdge resolves the edge out of the block being allocated, the value the
		// copies on it pass to this one, and edge what else it knows of the value there.
		edgeSrc *vrState[I, B, f]
		edge    edgeMark
	}

	// edgeMark is what resolveEdge marks a value it moves with.
	edgeMark uint8

	// phiDefInstList is a linked list of instructions that defines a phi value.
	phiDefInstList[I Instr] struct {
		instr I
		v     VReg
		next  *phiDefInstList[I]
	}

	// desiredLoc represents a desired location for a VReg.
	desiredLoc uint16
	// desiredLocKind is a kind of desired location for a VReg.
	desiredLocKind uint16
)

const (
	// desiredLocKindUnspecified is a kind of desired location for a VReg that is not specified.
	desiredLocKindUnspecified desiredLocKind = iota
	// desiredLocKindStack is a kind of desired location for a VReg that is on the stack, only used for the phi values.
	desiredLocKindStack
	// desiredLocKindReg is a kind of desired location for a VReg that is in a register.
	desiredLocKindReg
	desiredLocUnspecified = desiredLoc(desiredLocKindUnspecified)
	desiredLocStack       = desiredLoc(desiredLocKindStack)
)

const (
	// edgeConst marks a parameter a constant is loaded into after the edge's moves.
	edgeConst edgeMark = iota + 1
	// edgeInSlot marks a parameter whose slot holds what it is passed already, so that it is not stored.
	edgeInSlot
)

func newDesiredLocReg(r RealReg) desiredLoc {
	return desiredLoc(desiredLocKindReg) | desiredLoc(r<<2)
}

func (d desiredLoc) realReg() RealReg {
	return RealReg(d >> 2)
}

func (d desiredLoc) stack() bool {
	return d&3 == desiredLoc(desiredLocKindStack)
}

func resetPhiDefInstList[I Instr](l *phiDefInstList[I]) {
	var nilInstr I
	l.instr = nilInstr
	l.next = nil
	l.v = VRegInvalid
}

func (s *state[I, B, F]) dump(info *RegisterInfo) { //nolint:unused
	fmt.Println("\t\tstate:")
	fmt.Println("\t\t\targRealRegs:", s.argRealRegs)
	fmt.Println("\t\t\tregsInUse", s.regsInUse.format(info))
	fmt.Println("\t\t\tallocatedRegSet:", s.allocatedRegSet.format(info))
	fmt.Println("\t\t\tused:", s.regsInUse.format(info))
	var strs []string
	for i := 0; i <= s.vrStates.MaxIDEncountered(); i++ {
		vs := s.vrStates.Get(i)
		if vs == nil {
			continue
		}
		if vs.r != RealRegInvalid {
			strs = append(strs, fmt.Sprintf("(v%d: %s)", vs.v.ID(), info.RealRegName(vs.r)))
		}
	}
	fmt.Println("\t\t\tvrStates:", strings.Join(strs, ", "))
}

func (s *state[I, B, F]) reset() {
	s.argRealRegs = s.argRealRegs[:0]
	s.vrStates.Reset()
	s.allocatedRegSet = RegSet(0)
	s.savesAllCalleeSaved = false
	s.writtenRegSet = 0
	for r := range s.argVRegs {
		s.argVRegs[r] = vRegIDInvalid
	}
	s.regsInUse.reset()
	s.currentBlockID = -1
}

func resetVrState[I Instr, B Block[I], F Function[I, B]](vs *vrState[I, B, F]) {
	vs.v = VRegInvalid
	vs.r = RealRegInvalid
	vs.spilled = false
	vs.lastUse = -1
	vs.lastUseUpdatedAtBlockID = -1
	vs.nextUseBlockID = -1
	vs.crosses = 0
	vs.firstUseBlk, vs.distStamp, vs.ownStamp, vs.loopMark = -1, -1, -1, -1
	vs.homeReg = RealRegInvalid
	vs.feedsReg = RealRegInvalid
	if vs.feeds != nil {
		vs.feeds, vs.feeds2 = nil, nil
	}
	vs.feedsMany = false
	if vs.slotOf != nil {
		vs.slotOf = nil
	}
	if vs.sharer != nil {
		vs.sharer = nil
	}
	vs.isPhi = false
	vs.desiredLoc = desiredLocUnspecified
	// The pointer fields are only set for VRegs the function actually defines, so on the states reused
	// every function (realRegStates) they are already nil: skipping the store skips its write barrier.
	var nilInstr I
	if vs.defInstr != nilInstr {
		vs.defInstr = nilInstr
	}
	var nilBlk B
	if vs.defBlk != nilBlk {
		vs.defBlk = nilBlk
	}
	if vs.lca != nilBlk {
		vs.lca = nilBlk
	}
	if vs.feedBlk != nilBlk {
		vs.feedBlk = nilBlk
	}
	if vs.phiDefInstList != nil {
		vs.phiDefInstList = nil
	}
	if vs.edgeSrc != nil {
		vs.edgeSrc = nil
	}
	vs.edge = 0
}

func (s *state[I, B, F]) getOrAllocateVRegState(v VReg) *vrState[I, B, F] {
	id := v.ID()
	if id < vRegIDReservedForRealNum {
		return &s.realRegStates[id]
	}
	st := s.vrStates.GetOrAllocate(int(id))
	if st.v == VRegInvalid {
		st.v = v
	}
	return st
}

func (s *state[I, B, F]) getVRegState(v VRegID) *vrState[I, B, F] {
	if v < vRegIDReservedForRealNum {
		return &s.realRegStates[v]
	}
	return s.vrStates.Get(int(v))
}

func (s *state[I, B, F]) useRealReg(r RealReg, vr *vrState[I, B, F]) {
	s.regsInUse.add(r, vr)
	vr.r = r
	s.allocatedRegSet = s.allocatedRegSet.add(r)
	// A register's own state stands for what it holds where nothing allocated is in it: the argument it
	// came in with, or what an instruction wrote to it, which allocBlock records as it sees the write.
	if s.argRegs.has(r) && !vr.v.IsRealReg() && vr.v.ID() != s.argVRegs[r] {
		s.writtenRegSet = s.writtenRegSet.add(r)
	}
}

func (s *state[I, B, F]) releaseRealReg(r RealReg) {
	current := s.regsInUse.get(r)
	if current != nil {
		s.regsInUse.remove(r)
		current.r = RealRegInvalid
	}
}

// recordReload records that the given VReg is reloaded in the given block.
// This is used to determine the spill location by tracking the lowest common ancestor of all the blocks that reloads the value.
func (a *Allocator[I, B, F]) recordReload(f F, vs *vrState[I, B, F], blk B) {
	if !vs.spilled {
		vs.spilled = true
		a.spills = append(a.spills, vs)
	}
	var nilBlk B
	if lca := vs.lca; lca == nilBlk {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("\t\tv%d is reloaded in blk%d,\n", vs.v.ID(), blk.ID())
		}
		vs.lca = blk
	} else if lca != blk {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("\t\tv%d is reloaded in blk%d, lca=%d\n", vs.v.ID(), blk.ID(), vs.lca.ID())
		}
		vs.lca = f.LowestCommonAncestor(lca, blk)
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("updated lca=%d\n", vs.lca.ID())
		}
	}
}

func (a *Allocator[I, B, F]) findOrSpillAllocatable(s *state[I, B, F], allocatable []RealReg, forbiddenMask RegSet, preferred RealReg) (r RealReg) {
	// First, check if the preferredMask has any allocatable register.
	if preferred != RealRegInvalid && !a.allocatableSet.has(preferred) {
		preferred = RealRegInvalid
	}
	if preferred != RealRegInvalid && !forbiddenMask.has(preferred) && !s.regsInUse.has(preferred) {
		return preferred
	}

	// An occupied preferred register still wins when evicting its value costs nothing, as when a call
	// is about to take the register from it anyway: a reload into an argument register then needs no
	// move after it.
	if preferred != RealRegInvalid && !forbiddenMask.has(preferred) {
		if occ := s.regsInUse.get(preferred); occ != nil && !occ.v.IsRealReg() && a.evictionCost(occ, preferred) >= 3<<32 {
			s.releaseRealReg(preferred)
			return preferred
		}
	}

	// Otherwise evicting a value costs a spill and a reload, so a free register always wins, even over an
	// occupied preferred one.
	if r = s.findAllocatable(allocatable, forbiddenMask); r != RealRegInvalid {
		return r
	}

	// Evict the value needed furthest away: a dead one first, then one only live out of the block, then
	// the one whose next use in it is latest. The preferred register only breaks a tie: evicting a value
	// the block is about to use, to honor a preference, costs a reload a moment later.
	var bestCost int64
	var spillVReg VReg
	for _, candidateReal := range allocatable {
		if forbiddenMask.has(candidateReal) {
			continue
		}

		using := s.regsInUse.get(candidateReal)
		if using == nil {
			// This is not used at this point.
			return candidateReal
		}

		// Real registers in use should not be spilled, so we skip them.
		// For example, if the register is used as an argument register, and it might be
		// spilled and not reloaded when it ends up being used as a temporary to pass
		// stack based argument.
		if using.v.IsRealReg() {
			continue
		}

		cost := a.evictionCost(using, candidateReal)
		if r == RealRegInvalid || cost > bestCost || (cost == bestCost && candidateReal == preferred) {
			bestCost = cost
			r = candidateReal
			spillVReg = using.v
		}
	}

	if r == RealRegInvalid {
		panic("not found any allocatable register")
	}

	if nativeapi.RegAllocLoggingEnabled {
		fmt.Printf("\tspilling v%d when nextUse=%d and regsInUse=%s\n", spillVReg.ID(), bestCost, s.regsInUse.format(a.regInfo))
	}
	s.releaseRealReg(r)
	return r
}

// nextUseOf returns where vs is next used in the block being allocated: a program counter in it,
// programCounterLiveOut when it is only used after the block, or -1 when it is not used again.
func (s *state[I, B, F]) nextUseOf(vs *vrState[I, B, F]) programCounter {
	if vs.nextUseBlockID == s.currentBlockID {
		return vs.nextUse
	}
	if vs.lastUseUpdatedAtBlockID == s.currentBlockID && vs.lastUse == programCounterLiveOut {
		return programCounterLiveOut
	}
	return -1
}

func (s *state[I, B, F]) findAllocatable(allocatable []RealReg, forbiddenMask RegSet) RealReg {
	for _, r := range allocatable {
		if !s.regsInUse.has(r) && !forbiddenMask.has(r) {
			return r
		}
	}
	return RealRegInvalid
}

func (s *state[I, B, F]) resetAt(bs *blockState[I, B, F]) {
	s.regsInUse.clearVRegs()
	bs.endRegs.range_(func(r RealReg, vs *vrState[I, B, F]) {
		if vs.lastUseUpdatedAtBlockID == s.currentBlockID && vs.lastUse == programCounterLiveIn {
			s.regsInUse.add(r, vs)
			vs.r = r
		}
	})
}

func resetBlockState[I Instr, B Block[I], F Function[I, B]](b *blockState[I, B, F]) {
	b.seen = false
	b.visited = false
	b.endRegs.reset()
	b.startRegs.reset()
	b.startFromPredIndex = -1
	b.liveInsBegin, b.liveInsEnd = 0, 0
	b.loopLiveInsBegin, b.loopLiveInsEnd = 0, 0
	b.distBegin, b.instrCount, b.depth = 0, 0, 0
	b.nSucc = -1
}

// edgesOf returns the successors and the predecessors of blk, whose blockState is info.
func (a *Allocator[I, B, F]) edgesOf(f F, blk B, info *blockState[I, B, F]) (succs, preds []edge[I, B, F]) {
	if info.nSucc < 0 {
		var nilBlk B
		info.edgesBegin = int32(len(a.edges))
		ns, np := blk.Succs(), blk.Preds()
		for i := 0; i < ns; i++ {
			e := edge[I, B, F]{blk: f.Succ(blk, i)}
			if e.blk != nilBlk {
				e.st = a.getOrAllocateBlockState(e.blk.ID())
			}
			a.edges = append(a.edges, e)
		}
		for i := 0; i < np; i++ {
			p := f.Pred(blk, i)
			a.edges = append(a.edges, edge[I, B, F]{blk: p, st: a.getOrAllocateBlockState(p.ID())})
		}
		info.nSucc, info.nPred = int32(ns), int32(np)
	}
	b, m := info.edgesBegin, info.edgesBegin+info.nSucc
	return a.edges[b:m:m], a.edges[m : m+info.nPred : m+info.nPred]
}

// liveIns returns the block's own live-in set.
func (a *Allocator[I, B, F]) liveIns(b *blockState[I, B, F]) []*vrState[I, B, F] {
	return a.liveInsBuf[b.liveInsBegin:b.liveInsEnd]
}

// loopLiveIns returns the live-in set propagated into the block by its loop nesting forest parent.
func (a *Allocator[I, B, F]) loopLiveIns(b *blockState[I, B, F]) []*vrState[I, B, F] {
	return a.liveInsBuf[b.loopLiveInsBegin:b.loopLiveInsEnd]
}

func (b *blockState[I, B, F]) dump(a *RegisterInfo) {
	fmt.Println("\t\tblockState:")
	fmt.Println("\t\t\tstartRegs:", b.startRegs.format(a))
	fmt.Println("\t\t\tendRegs:", b.endRegs.format(a))
	fmt.Println("\t\t\tstartFromPredIndex:", b.startFromPredIndex)
	fmt.Println("\t\t\tvisited:", b.visited)
}

// DoAllocation performs register allocation on the given Function.
func (a *Allocator[I, B, F]) DoAllocation(f F) {
	a.edges = a.edges[:0]
	a.computeLoopDepths(f)
	a.livenessAnalysis(f)
	a.shareSpillSlots(f)
	a.propagateCrossings()
	a.computeLoopClobbers()
	a.distPending = true
	a.alloc(f)
	a.determineCalleeSavedRealRegs(f)
}

// determineCalleeSavedRealRegs tells f the callee-saved registers its prologue saves: those it allocated,
// but of RegisterInfo.CalleeSavedArgRegisters only those it writes (see writtenRegSet), since one that
// only holds the argument it came in with keeps it for the caller. A function a throw may resume, whose
// abandoned callees restore nothing, saves them all but the reserved ones, which the backend keeps itself:
// restoring one in an epilogue would undo what it set for a tail call.
func (a *Allocator[I, B, F]) determineCalleeSavedRealRegs(f F) {
	a.allocatedCalleeSavedRegs = a.allocatedCalleeSavedRegs[:0]
	saved := a.state.allocatedRegSet & a.regInfo.CalleeSavedRegisters &^ a.reserved
	if !a.state.savesAllCalleeSaved {
		saved &^= a.regInfo.CalleeSavedArgRegisters &^ a.state.writtenRegSet
	}
	saved.Range(func(r RealReg) {
		a.allocatedCalleeSavedRegs = append(a.allocatedCalleeSavedRegs, a.regInfo.RealRegToVReg[r])
	})
	f.ClobberedRegisters(a.allocatedCalleeSavedRegs)
}

func (a *Allocator[I, B, F]) getOrAllocateBlockState(blockID int32) *blockState[I, B, F] {
	return a.blockStates.GetOrAllocate(int(blockID))
}

// phiBlk returns the block that defines the given phi value, nil otherwise.
func (vs *vrState[I, B, F]) phiBlk() B {
	if vs.isPhi {
		return vs.defBlk
	}
	var nilBlk B
	return nilBlk
}

const (
	programCounterLiveIn  = math.MinInt32
	programCounterLiveOut = math.MaxInt32
)

// liveAnalysis constructs Allocator.blockLivenessData.
// The algorithm here is described in https://pfalcon.github.io/ssabook/latest/book-full.pdf Chapter 9.2.
func (a *Allocator[I, B, F]) livenessAnalysis(f F) {
	s := &a.state

	a.liveInsBuf = a.liveInsBuf[:0]
	a.firstUseBuf = a.firstUseBuf[:0]
	a.instrs, a.instrUses = a.instrs[:0], a.instrUses[:0]
	a.feeders = a.feeders[:0]

	for i := range s.realRegStates {
		vs := &s.realRegStates[i]
		resetVrState(vs)
		vs.v = VReg(i).SetRealReg(RealReg(i))
	}

	var nilBlk B
	var nilInstr I
	calls := false
	for blk := f.PostOrderBlockIteratorBegin(); blk != nilBlk; blk = f.PostOrderBlockIteratorNext() {
		// We should gather phi value data.
		for _, p := range f.BlockParams(blk, &a.vs) {
			vs := s.getOrAllocateVRegState(p)
			vs.isPhi = true
			vs.defBlk = blk
		}

		blkID := blk.ID()
		info := a.getOrAllocateBlockState(blkID)

		a.ss = a.ss[:0]
		const (
			flagDeleted = false
			flagLive    = true
		)
		succs, _ := a.edgesOf(f, blk, info)
		for _, e := range succs {
			succ, succInfo := e.blk, e.st
			if succ == nilBlk {
				continue
			}
			if !succInfo.seen { // This means the back edge.
				continue
			}

			// succInfo's loop live-ins are still empty here: loopTreeDFS runs after this pass.
			for _, st := range a.liveIns(succInfo) {
				if st.phiBlk() != succ && st.spilled != flagLive { //nolint:gosimple
					// We use .spilled field to store the flag.
					st.spilled = flagLive
					a.ss = append(a.ss, st)
				}
			}
		}

		var n int32
		var clobbers RegSet
		info.instrsBegin, info.instrUsesBegin = int32(len(a.instrs)), int32(len(a.instrUses))
		for instr := blk.InstrRevIteratorBegin(); instr != nilInstr; instr = blk.InstrRevIteratorNext() {
			n++
			isCopy := instr.IsCopy()
			if isCopy {
				a.recordArgCopy(instr)
			}

			var use, def VReg
			var defIsPhi bool
			indirect := instr.IsIndirectCall()
			call := instr.IsCall() || indirect
			if call {
				clobbers |= a.regInfo.CallerSavedRegisters
			}
			calls = calls || call || instr.ClobbersAllRegisters()
			var fixed RegSet
			defs := instr.Defs(&a.vs)
			rec := instrRecord{call: call, indirect: indirect, copy: isCopy, multiDef: len(defs) > 1}
			if len(defs) == 1 {
				rec.def = defs[0]
			}
			ndefs := len(defs)
			for _, def = range defs {
				if def.IsRealReg() {
					fixed = fixed.add(def.RealReg())
				}
				if !def.IsRealReg() {
					st := s.getOrAllocateVRegState(def)
					defIsPhi = st.isPhi
					// Note: We use .spilled field to store the flag.
					st.spilled = flagDeleted
				}
			}
			clobbers |= fixed
			// A copy into a fixed register sets up the instruction after it, a call's arguments say, which
			// is the one that counts.
			if fixed != 0 && !call && !isCopy {
				for _, st := range a.ss {
					if st.spilled == flagLive { //nolint:gosimple
						st.crosses |= fixed
					}
				}
			}
			uses := instr.Uses(&a.vs)
			for _, use = range uses {
				if !use.IsRealReg() {
					st := s.getOrAllocateVRegState(use)
					st.firstUse, st.firstUseBlk = n, int32(blkID)
					// Note: We use .spilled field to store the flag.
					if st.spilled != flagLive { //nolint:gosimple
						st.spilled = flagLive
						a.ss = append(a.ss, st)
					}
				}
			}
			if isCopy {
				a.recordFeed(blk, rec.def, ndefs, uses)
			}
			a.instrUses = append(a.instrUses, uses...)
			rec.usesEnd = int32(len(a.instrUses))
			a.instrs = append(a.instrs, rec)

			if defIsPhi {
				if use.Valid() && use.IsRealReg() {
					// If the destination is a phi value, and the source is a real register, this is the beginning of the function.
					a.state.argRealRegs = append(a.state.argRealRegs, use)
				}
			}
		}

		info.instrCount = n
		info.instrsEnd = int32(len(a.instrs))
		for int(blkID) >= len(a.blockClobbers) {
			a.blockClobbers = append(a.blockClobbers, 0)
		}
		a.blockClobbers[blkID] = clobbers
		info.liveInsBegin = int32(len(a.liveInsBuf))
		for _, st := range a.ss {
			// We use .spilled field to store the flag.
			if st.spilled == flagLive { //nolint:gosimple
				a.liveInsBuf = append(a.liveInsBuf, st)
				first := int32(-1)
				if st.firstUseBlk == int32(blkID) {
					first = n - st.firstUse
				}
				a.firstUseBuf = append(a.firstUseBuf, first)
				st.spilled = false
			}
		}
		info.liveInsEnd = int32(len(a.liveInsBuf))

		info.seen = true
	}

	nrs := f.LoopNestingForestRoots()
	for i := 0; i < nrs; i++ {
		root := f.LoopNestingForestRoot(i)
		a.loopTreeDFS(f, root)
	}
	a.allocatable = a.allRegs
	if !calls {
		a.allocatable = a.leafRegs
	}
}

// loopTreeDFS implements the Algorithm 9.3 in the book in an iterative way.
func (a *Allocator[I, B, F]) loopTreeDFS(f F, entry B) {
	a.blks = a.blks[:0]
	a.blks = append(a.blks, entry)

	for len(a.blks) > 0 {
		tail := len(a.blks) - 1
		loop := a.blks[tail]
		a.blks = a.blks[:tail]
		a.ss = a.ss[:0]
		info := a.getOrAllocateBlockState(loop.ID())
		for _, st := range a.liveIns(info) {
			if st.phiBlk() != loop {
				a.ss = append(a.ss, st)
			}
		}
		for _, st := range a.loopLiveIns(info) {
			if st.phiBlk() != loop {
				a.ss = append(a.ss, st)
			}
		}

		cn := loop.LoopNestingForestChildren()
		for i := 0; i < cn; i++ {
			child := f.LoopNestingForestChild(loop, i)
			childID := child.ID()
			childInfo := a.getOrAllocateBlockState(childID)
			// A value among the child's own live-ins is there already, with where the child uses it, so
			// what the loop propagates leaves it out: every pass over the child's live-ins would find it
			// twice, to the same effect.
			for _, st := range a.liveIns(childInfo) {
				st.loopMark = childID
			}
			childInfo.loopLiveInsBegin = int32(len(a.liveInsBuf))
			for _, st := range a.ss {
				if st.loopMark != childID {
					st.loopMark = childID
					a.liveInsBuf = append(a.liveInsBuf, st)
					a.firstUseBuf = append(a.firstUseBuf, -1)
				}
			}
			childInfo.loopLiveInsEnd = int32(len(a.liveInsBuf))

			if child.LoopHeader() {
				a.blks = append(a.blks, child)
			}
		}
	}
}

// alloc allocates registers for the given function by iterating the blocks in the reverse postorder.
// The algorithm here is derived from the Go compiler's allocator https://github.com/golang/go/blob/release-branch.go1.21/src/cmd/compile/internal/ssa/regalloc.go
// In short, this is a simply linear scan register allocation where each block inherits the register allocation state from
// one of its predecessors. Each block inherits the selected state and starts allocation from there.
// If there's a discrepancy in the end states between predecessors, the adjustments are made to ensure consistency after allocation is done (which we call "fixing merge state").
// The spill instructions (store into the dedicated slots) are inserted after all the allocations and fixing merge states. That is because
// at the point, we all know where the reloads happen, and therefore we can know the best place to spill the values. More precisely,
// the spill happens in the block that is the lowest common ancestor of all the blocks that reloads the value.
//
// All of these logics are almost the same as Go's compiler which has a dedicated description in the source file ^^.
func (a *Allocator[I, B, F]) alloc(f F) {
	a.spills = a.spills[:0]
	// First we allocate each block in the reverse postorder (at least one predecessor should be allocated for each block).
	var nilBlk B
	for blk := f.ReversePostOrderBlockIteratorBegin(); blk != nilBlk; blk = f.ReversePostOrderBlockIteratorNext() {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("========== allocating blk%d ========\n", blk.ID())
		}
		if blk.Entry() {
			a.finalizeStartReg(f, blk)
		}
		a.allocBlock(f, blk)
	}
	// After the allocation, we all know the start and end state of each block. So we can fix the merge states.
	for blk := f.ReversePostOrderBlockIteratorBegin(); blk != nilBlk; blk = f.ReversePostOrderBlockIteratorNext() {
		a.fixMergeState(f, blk)
	}
	// Finally, we insert the spill instructions as we know all the places where the reloads happen.
	a.scheduleSpills(f)
}

func (a *Allocator[I, B, F]) updateLiveInVRState(liveness *blockState[I, B, F]) {
	currentBlockID := a.state.currentBlockID
	for _, vs := range a.liveIns(liveness) {
		vs.lastUse = programCounterLiveIn
		vs.lastUseUpdatedAtBlockID = currentBlockID
	}
	for _, vs := range a.loopLiveIns(liveness) {
		vs.lastUse = programCounterLiveIn
		vs.lastUseUpdatedAtBlockID = currentBlockID
	}
}

func (a *Allocator[I, B, F]) finalizeStartReg(f F, blk B) {
	bID := blk.ID()
	s := &a.state
	currentBlkState := a.getOrAllocateBlockState(bID)
	if currentBlkState.startFromPredIndex > -1 {
		return
	}

	s.currentBlockID = bID
	a.updateLiveInVRState(currentBlkState)

	_, preds := a.edgesOf(f, blk, currentBlkState)
	var predState *blockState[I, B, F]
	switch len(preds) {
	case 0: // This is the entry block.
	case 1:
		predState = preds[0].st
		currentBlkState.startFromPredIndex = 0
	default:
		// TODO: there should be some better heuristic to choose the predecessor.
		for i, p := range preds {
			if p.st.visited {
				predState = p.st
				currentBlkState.startFromPredIndex = i
				break
			}
		}
	}
	if predState == nil {
		if !blk.Entry() {
			panic(fmt.Sprintf("BUG: at lease one predecessor should be visited for blk%d", blk.ID()))
		}
		for _, u := range s.argRealRegs {
			s.useRealReg(u.RealReg(), s.getVRegState(u.ID()))
		}
		currentBlkState.startFromPredIndex = 0
	} else {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("allocating blk%d starting from blk%d (on index=%d) \n",
				bID, preds[currentBlkState.startFromPredIndex].blk.ID(), currentBlkState.startFromPredIndex)
		}
		s.resetAt(predState)
		if blk.LoopHeader() {
			a.preloadLoopLiveIns(f, preds[currentBlkState.startFromPredIndex].blk, blk, currentBlkState, a.loopClobbers[int32(bID)])
		}
	}

	s.regsInUse.range_(func(allocated RealReg, v *vrState[I, B, F]) {
		currentBlkState.startRegs.add(allocated, v)
		if v.isPhi && v.defBlk == blk {
			v.homeReg = allocated
		}
	})
	if nativeapi.RegAllocLoggingEnabled {
		fmt.Printf("finalized start reg for blk%d: %s\n", blk.ID(), currentBlkState.startRegs.format(a.regInfo))
	}
}

func (a *Allocator[I, B, F]) allocBlock(f F, blk B) {
	bID := blk.ID()
	s := &a.state
	currentBlkState := a.getOrAllocateBlockState(bID)
	s.currentBlockID = bID

	if currentBlkState.startFromPredIndex < 0 {
		panic("BUG: startFromPredIndex should be set in finalizeStartReg prior to allocBlock")
	}

	// Clears the previous state.
	s.regsInUse.clearVRegs()
	// Then set the start state.
	currentBlkState.startRegs.range_(func(allocatedRealReg RealReg, vr *vrState[I, B, F]) { s.useRealReg(allocatedRealReg, vr) })

	desiredUpdated := a.ss[:0]

	// Update the last use of each VReg.
	a.copies = a.copies[:0] // Stores the copy instructions.
	a.useBuf, a.useEnds = a.useBuf[:0], a.useEnds[:0]
	a.callPCs = a.callPCs[:0]
	var pc programCounter
	var nilInstr I
	// Liveness recorded the block's instructions from the last; nothing has changed them since.
	recs := a.instrs[currentBlkState.instrsBegin:currentBlkState.instrsEnd]
	for k := len(recs) - 1; k >= 0; k-- {
		rec := &recs[k]
		if rec.call {
			a.callPCs = append(a.callPCs, pc)
		}
		begin := currentBlkState.instrUsesBegin
		if k > 0 {
			begin = recs[k-1].usesEnd
		}
		var useState *vrState[I, B, F]
		uses := a.instrUses[begin:rec.usesEnd]
		a.useBuf = append(a.useBuf, uses...)
		a.useEnds = append(a.useEnds, int32(len(a.useBuf)))
		for _, use := range uses {
			useState = s.getVRegState(use.ID())
			if !use.IsRealReg() {
				useState.lastUse, useState.lastUseUpdatedAtBlockID = pc, bID
			}
		}

		if rec.copy {
			def := rec.def
			a.copies = append(a.copies, _copy[I, B, F]{src: useState, dstID: def.ID()})
			// A reserved register is written behind the allocator's back, so no value may live in it.
			if r := def.RealReg(); r != RealRegInvalid && a.allocatableSet.has(r) {
				if !useState.isPhi { // TODO: no idea why do we need this.
					useState.desiredLoc = newDesiredLocReg(r)
					desiredUpdated = append(desiredUpdated, useState)
				}
			}
		}
		pc++
	}
	a.blockLen = int32(pc)
	a.stamp++
	a.outStamp = a.stamp
	a.outPending, a.outBlk, a.outF = true, blk, f

	// Mark all live-out values by checking live-in of the successors.
	// While doing so, we also update the desired register values.
	var succ B
	var nilBlk B
	succs, _ := a.edgesOf(f, blk, currentBlkState)
	for _, e := range succs {
		succ = e.blk
		if succ == nilBlk {
			continue
		}

		succID := succ.ID()
		succState := e.st
		// A value succ starts with lives out of this block, whether it came in or was defined here. So
		// does a phi of succ this block neither receives nor reads: the copy feeding it defines it here.
		for _, st := range a.liveIns(succState) {
			if st.phiBlk() != succ || st.lastUseUpdatedAtBlockID != bID {
				st.lastUse, st.lastUseUpdatedAtBlockID = programCounterLiveOut, bID
			}
		}
		for _, st := range a.loopLiveIns(succState) {
			if st.phiBlk() != succ || st.lastUseUpdatedAtBlockID != bID {
				st.lastUse, st.lastUseUpdatedAtBlockID = programCounterLiveOut, bID
			}
		}

		if succState.startFromPredIndex > -1 {
			if nativeapi.RegAllocLoggingEnabled {
				fmt.Printf("blk%d -> blk%d: start_regs: %s\n", bID, succID, succState.startRegs.format(a.regInfo))
			}
			succState.startRegs.range_(func(allocatedRealReg RealReg, vs *vrState[I, B, F]) {
				vs.desiredLoc = newDesiredLocReg(allocatedRealReg)
				desiredUpdated = append(desiredUpdated, vs)
			})
			for _, p := range f.BlockParams(succ, &a.vs) {
				vs := s.getVRegState(p.ID())
				if vs.desiredLoc.realReg() == RealRegInvalid {
					vs.desiredLoc = desiredLocStack
					desiredUpdated = append(desiredUpdated, vs)
				}
			}
		}
	}

	a.computeNextUses(bID)

	// Propagate the desired register values from the end of the block to the beginning.
	for _, instr := range a.copies {
		defState := s.getVRegState(instr.dstID)
		desired := defState.desiredLoc.realReg()
		useState := instr.src
		if useState.phiBlk() != succ && useState.desiredLoc == desiredLocUnspecified {
			useState.desiredLoc = newDesiredLocReg(desired)
			desiredUpdated = append(desiredUpdated, useState)
		}
	}

	edgeAt, runEnd := -1, -1
	if len(succs) == 1 {
		edgeAt, runEnd = a.edgeRun(bID, succs[0], recs)
	}

	pc = 0
	useBegin, instrIndex := int32(0), 0
	for instr := blk.InstrIteratorBegin(); instr != nilInstr; instr = blk.InstrIteratorNext() {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Println(instr)
		}

		a.curPC = pc
		var currentUsedSet RegSet
		killSet := a.reals[:0]

		// Gather the set of registers that will be used in the current instruction.
		uses := a.useBuf[useBegin:a.useEnds[instrIndex]]
		rec := &recs[len(recs)-1-instrIndex]
		useBegin = a.useEnds[instrIndex]
		instrIndex++
		if k := instrIndex - 1; edgeAt >= 0 && k >= edgeAt {
			if k == edgeAt && !a.resolveEdge(f, blk, succs[0], instr, edgeAt, runEnd, recs) {
				edgeAt = -1
			} else if k < runEnd {
				a.passOnEdge(succs[0].blk, instr, rec, uses)
				pc++
				continue
			}
		}
		// A copy into a phi whose slot already holds the value defines the phi without a store: the phi is
		// passed to itself, or the value, reloaded for the copy, spills to the phi's slot. Nor does it need
		// a register if the phi is to be on the stack, or may be and either no register is free, which
		// makes the reload one the next copy wastes, or its block is no loop's: there a reload where the
		// phi is used costs what one here does. Then the copy is a no-op. A loop's phi is worth a register
		// on entry, or each trip around the loop stores it.
		var inSlot bool
		if rec.copy && len(uses) == 1 && !rec.def.IsRealReg() {
			if p := s.getVRegState(rec.def.ID()); p.isPhi {
				src := s.getVRegState(uses[0].ID())
				inSlot = src == p || (src.r == RealRegInvalid && src.slotOf != nil && slotRoot(src) == slotRoot(p))
				if inSlot && (p.desiredLoc.stack() || p.desiredLoc == desiredLocUnspecified && src != p &&
					(!p.defBlk.LoopHeader() || s.findAllocatable(a.allocatable[rec.def.RegType()], p.crosses) == RealRegInvalid)) {
					if src != p {
						a.recordReload(f, src, blk)
					}
					a.passToStackSlot(instr, src, rec.def, uses[0], useBegin-1)
					pc++
					continue
				}
			}
		}
		for _, use := range uses {
			if use.IsRealReg() {
				r := use.RealReg()
				currentUsedSet = currentUsedSet.add(r)
				if a.allocatableSet.has(r) {
					killSet = append(killSet, r)
				}
			} else {
				vs := s.getVRegState(use.ID())
				if r := vs.r; r != RealRegInvalid {
					currentUsedSet = currentUsedSet.add(r)
				}
			}
		}

		for i, use := range uses {
			if !use.IsRealReg() {
				vs := s.getVRegState(use.ID())
				killed := vs.lastUse == pc
				r := vs.r

				if r == RealRegInvalid {
					preferred := vs.desiredLoc.realReg()
					if preferred == RealRegInvalid && instr.IsCopy() {
						// Reloading straight into the register a copy fills, an argument register say,
						// leaves the copy nothing to do.
						if d := instr.Defs(&a.vs); len(d) == 1 && d[0].IsRealReg() && a.allocatableSet.has(d[0].RealReg()) {
							preferred = d[0].RealReg()
						}
					}
					r = a.findOrSpillAllocatable(s, a.allocatable[use.RegType()], currentUsedSet, preferred)
					a.recordReload(f, vs, blk)
					f.ReloadRegisterBefore(use.SetRealReg(r), instr)
					s.useRealReg(r, vs)
				}
				if nativeapi.RegAllocLoggingEnabled {
					fmt.Printf("\ttrying to use v%v on %s\n", use.ID(), a.regInfo.RealRegName(r))
				}
				instr.AssignUse(i, use.SetRealReg(r))
				currentUsedSet = currentUsedSet.add(r)
				if killed {
					if nativeapi.RegAllocLoggingEnabled {
						fmt.Printf("\tkill v%d with %s\n", use.ID(), a.regInfo.RealRegName(r))
					}
					killSet = append(killSet, r)
				}
			}
		}

		for j, use := range uses {
			if !use.IsRealReg() {
				s.getVRegState(use.ID()).nextUse = a.nextUseAfter[useBegin-int32(len(uses))+int32(j)]
			}
		}

		isIndirect := rec.indirect
		if rec.call {
			addr := RealRegInvalid
			if isIndirect {
				addr = uses[0].RealReg()
			}
			a.releaseCallerSavedRegs(addr)
			if instr.ClobbersAllRegisters() {
				a.releaseCalleeSavedRegs(addr)
			}
		}

		for _, r := range killSet {
			s.releaseRealReg(r)
		}
		a.reals = killSet

		defs := instr.Defs(&a.vs)
		switch len(defs) {
		default:
			// Some instructions define multiple values on real registers.
			// E.g. call instructions (following calling convention) / div instruction on x64 that defines both rax and rdx.
			//
			// Note that currently I assume that such instructions define only the pre colored real registers, not the VRegs
			// that require allocations. If we need to support such case, we need to add the logic to handle it here,
			// though is there any such instruction?
			var defined RegSet
			for _, def := range defs {
				defined = defined.add(def.RealReg())
			}
			for _, def := range defs {
				if !def.IsRealReg() {
					panic("BUG: multiple defs should be on real registers")
				}
				r := def.RealReg()
				a.moveAsideOccupant(f, instr, r, pc, currentUsedSet|defined)
				s.writtenRegSet = s.writtenRegSet.add(r)
				if s.regsInUse.has(r) {
					s.releaseRealReg(r)
				}
				s.useRealReg(r, s.getVRegState(def.ID()))
			}
		case 0:
		case 1:
			def := defs[0]
			vState := s.getVRegState(def.ID())
			if def.IsRealReg() {
				r := def.RealReg()
				s.writtenRegSet = s.writtenRegSet.add(r)
				if a.allocatableSet.has(r) {
					// A value still needed moves out of the way, rather than to the stack: the copy of a
					// division's dividend into rax, say, would otherwise spill the divisor that was there.
					a.moveAsideOccupant(f, instr, r, pc, currentUsedSet)
					if s.regsInUse.has(r) {
						s.releaseRealReg(r)
					}
					s.useRealReg(r, vState)
				}
			} else {
				r := vState.r

				if desired := vState.desiredLoc.realReg(); desired != RealRegInvalid {
					if r != desired {
						if (vState.isPhi && vState.defBlk == succ) ||
							// If this is not a phi and it's already assigned a real reg,
							// this value has multiple definitions, hence we cannot assign the desired register.
							(!s.regsInUse.has(desired) && r == RealRegInvalid) {
							// If the phi value is passed via a real register, we force the value to be in the desired register.
							if nativeapi.RegAllocLoggingEnabled {
								fmt.Printf("\t\tv%d is phi and desiredReg=%s\n", def.ID(), a.regInfo.RealRegName(desired))
							}
							if r != RealRegInvalid {
								// If the value is already in a different real register, we release it to change the state.
								// Otherwise, multiple registers might have the same values at the end, which results in
								// messing up the merge state reconciliation.
								s.releaseRealReg(r)
							}
							r = desired
							a.moveAsideOccupant(f, instr, desired, pc, currentUsedSet)
							s.releaseRealReg(r)
							s.useRealReg(r, vState)
						}
					}
				}

				// Allocate a new real register if `def` is not currently assigned one.
				// It can happen when multiple instructions define the same VReg (e.g. const loads).
				if r == RealRegInvalid {
					// A value keeps clear of the registers instructions overwrite while it is live across them,
					// and a loop's phi, live across the whole loop, of those the loop overwrites at fixed
					// places, a division's or a call's say, while another is free.
					avoid := vState.crosses
					if vState.isPhi && vState.defBlk.LoopHeader() {
						avoid |= a.loopClobbers[int32(vState.defBlk.ID())]
					}
					// A value feeding a block parameter goes where that parameter lives, which makes the copy
					// into it a no-op; that matters more than reusing a copy's source register, which saves
					// only this one move.
					home := homeOf(vState)
					if vState.crosses.has(home) {
						home = RealRegInvalid
					}
					if home != RealRegInvalid && !s.regsInUse.has(home) {
						r = home
					}
					if r == RealRegInvalid && instr.IsCopy() {
						copySrc := instr.Uses(&a.vs)[0].RealReg()
						if a.allocatableSet.has(copySrc) && !s.regsInUse.has(copySrc) && !avoid.has(copySrc) {
							r = copySrc
						}
					}
					if r == RealRegInvalid {
						regs := a.allocatable[def.RegType()]
						if avoid != 0 {
							r = s.findAllocatable(regs, avoid)
						}
						if r == RealRegInvalid {
							// Evicting a value now, once, beats the value being moved aside later.
							forbidden := RegSet(0)
							for _, cand := range regs {
								if !avoid.has(cand) {
									forbidden = avoid
									break
								}
							}
							r = a.findOrSpillAllocatable(s, regs, forbidden, home)
						}
					}
					s.useRealReg(r, vState)
				}
				dr := def.SetRealReg(r)
				instr.AssignDef(dr)
				if nativeapi.RegAllocLoggingEnabled {
					fmt.Printf("\tdefining v%d with %s\n", def.ID(), a.regInfo.RealRegName(r))
				}
				if vState.isPhi {
					if vState.desiredLoc.stack() { // Stack based phi value.
						f.StoreRegisterAfter(dr, instr)
						// Release the real register as it's not used anymore.
						s.releaseRealReg(r)
					} else if !inSlot {
						// Only the register based phis are necessary to track the defining instructions
						// since the stack-based phis are already having stores inserted ^.
						n := a.phiDefInstListPool.Allocate()
						n.instr = instr
						n.next = vState.phiDefInstList
						n.v = dr
						vState.phiDefInstList = n
					}
				} else {
					vState.defInstr = instr
					vState.defBlk = blk
				}
			}
		}
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Println(instr)
		}
		pc++
	}

	s.regsInUse.range_(func(allocated RealReg, v *vrState[I, B, F]) { currentBlkState.endRegs.add(allocated, v) })
	a.clearEdgeMarks()

	currentBlkState.visited = true
	if nativeapi.RegAllocLoggingEnabled {
		currentBlkState.dump(a.regInfo)
	}

	// Reset the desired end location.
	for _, vs := range desiredUpdated {
		vs.desiredLoc = desiredLocUnspecified
	}
	a.ss = desiredUpdated[:0]

	for _, e := range succs {
		if e.blk == nilBlk {
			continue
		}
		// If the successor is not visited yet, finalize the start state.
		a.finalizeStartReg(f, e.blk)
	}
}

// edgeRun finds where the edge out of a block is to be resolved as one parallel move: when the block
// jumps to e, whose start is already allocated, at the first of its last instructions, which are a run
// of copies into e's parameters, or into values only later copies in the run read, then the constants
// loaded into the rest of the parameters, then the jump. It returns that instruction and the first one
// after the run of copies, counting from the block's first instruction, or -1 when the copies and
// fixMergeState are left to resolve the edge.
func (a *Allocator[I, B, F]) edgeRun(bID int32, e edge[I, B, F], recs []instrRecord) (at, end int) {
	var nilBlk B
	if e.blk == nilBlk || e.st.startFromPredIndex < 0 {
		return -1, -1
	}
	s := &a.state
	n := len(recs)
	// The block's first instruction stays out of it: anything inserted before that would be before the
	// block's label.
	i := n - 1
	for ; i >= 1; i-- {
		rec := &recs[n-1-i]
		if rec.call || rec.copy || rec.multiDef || len(a.usesAt(i)) != 0 {
			break
		}
		if d := rec.def; d.Valid() {
			if p := s.getVRegState(d.ID()); !p.isPhi || p.defBlk != e.blk {
				break
			}
		}
	}
	end = i + 1
	for ; i >= 1; i-- {
		rec := &recs[n-1-i]
		uses := a.usesAt(i)
		if !rec.copy || len(uses) != 1 || uses[0].IsRealReg() {
			break
		}
		d := s.getVRegState(rec.def.ID())
		if d.isPhi {
			if d.defBlk != e.blk {
				break
			}
		} else if d.lastUseUpdatedAtBlockID != bID || d.lastUse == programCounterLiveOut || int(d.lastUse) <= i {
			break
		}
	}
	if i+1 == n {
		return -1, -1
	}
	return i + 1, end
}

// usesAt returns the uses of the i-th instruction of the block being allocated.
func (a *Allocator[I, B, F]) usesAt(i int) []VReg {
	begin := int32(0)
	if i > 0 {
		begin = a.useEnds[i-1]
	}
	return a.useBuf[begin:a.useEnds[i]]
}

// resolveEdge puts what e starts with where it starts with it, ahead of instr, the first instruction
// edgeRun found of the edge from blk to e, with the copies from there to end doing nothing: one
// parallel move of every value e starts with in a register, and of every value passed to a parameter e
// starts with on the stack, from wherever it is. It stores the parameters first, then moves values
// between registers, a swap breaking each cycle, then reloads the rest: those are the moves the copies
// and fixMergeState make, without moving a value out of the way of one only to move it again for the
// next, nor storing one e has no use for. It reports false, having changed nothing, where a value would
// need a register when none is free.
func (a *Allocator[I, B, F]) resolveEdge(f F, blk B, e edge[I, B, F], instr I, at, end int, recs []instrRecord) bool {
	s := &a.state
	succ, n := e.blk, len(recs)
	for i := at; i < end; i++ {
		src := s.getVRegState(a.usesAt(i)[0].ID())
		if src.edgeSrc != nil {
			src = src.edgeSrc
		}
		d := s.getVRegState(recs[n-1-i].def.ID())
		d.edgeSrc = src
		a.edgeDefs = append(a.edgeDefs, d)
	}
	for i := end; i < n; i++ {
		if d := recs[n-1-i].def; d.Valid() {
			p := s.getVRegState(d.ID())
			p.edge = edgeConst
			a.edgeDefs = append(a.edgeDefs, p)
		}
	}

	ok := true
	s.regsInUse.range_(func(_ RealReg, v *vrState[I, B, F]) { ok = ok && !v.v.IsRealReg() })
	moves, stores := a.edgeMoves[:0], a.edgeStores[:0]
	var final RegSet
	e.st.startRegs.range_(func(r RealReg, t *vrState[I, B, F]) {
		if t.edge == edgeConst {
			return
		}
		v := t
		if t.edgeSrc != nil {
			v = t.edgeSrc
			if v == t || v.r == RealRegInvalid && v.slotOf != nil && slotRoot(v) == slotRoot(t) {
				t.edge = edgeInSlot
			}
		}
		final = final.add(r)
		moves = append(moves, edgeMove[I, B, F]{val: v, dst: t, from: v.r, to: r})
	})
	var spare [NumRegType]RealReg
	for typ := range spare {
		spare[typ] = RealRegInvalid
		for _, r := range a.allocatable[typ] {
			if !final.has(r) {
				spare[typ] = r
				break
			}
		}
	}
	for _, p := range a.edgeDefs {
		if p.edge == edgeConst || !p.isPhi || p.defBlk != succ || !p.desiredLoc.stack() {
			continue
		}
		v := p.edgeSrc
		if v == p {
			continue
		}
		if v.r == RealRegInvalid {
			if v.slotOf != nil && slotRoot(v) == slotRoot(p) {
				a.recordReload(f, v, blk)
				continue
			}
			if spare[v.v.RegType()] == RealRegInvalid {
				ok = false
			}
		}
		stores = append(stores, edgeMove[I, B, F]{val: v, dst: p, from: v.r})
	}
	a.edgeMoves, a.edgeStores = moves, stores
	ok = ok && a.edgeSafe(moves, stores, final)
	if !ok {
		a.clearEdgeMarks()
		return false
	}

	// Stores and reloads go in the order of the values, which is the order their slots are laid out in
	// wherever the same values spill together, as a block's parameters do: then neighbouring slots pair
	// up into one access.
	slices.SortFunc(stores, func(x, y edgeMove[I, B, F]) int { return cmp.Compare(x.dst.v.ID(), y.dst.v.ID()) })
	for _, m := range stores {
		if m.from != RealRegInvalid {
			f.StoreRegisterBefore(m.dst.v.SetRealReg(m.from), instr)
		}
	}
	a.moveRegisters(f, moves, final, instr)
	for _, m := range stores {
		if m.from == RealRegInvalid {
			r := spare[m.val.v.RegType()]
			a.recordReload(f, m.val, blk)
			f.ReloadRegisterBefore(m.val.v.SetRealReg(r), instr)
			f.StoreRegisterBefore(m.dst.v.SetRealReg(r), instr)
			s.allocatedRegSet = s.allocatedRegSet.add(r)
			s.writtenRegSet = s.writtenRegSet.add(r)
		}
	}
	slices.SortFunc(moves, func(x, y edgeMove[I, B, F]) int { return cmp.Compare(x.val.v.ID(), y.val.v.ID()) })
	for _, m := range moves {
		if m.from == RealRegInvalid {
			a.recordReload(f, m.val, blk)
			f.ReloadRegisterBefore(m.val.v.SetRealReg(m.to), instr)
		}
	}
	s.regsInUse.clearVRegs()
	for _, m := range moves {
		s.useRealReg(m.to, m.dst)
	}
	return true
}

// edgeSafe reports whether resolveEdge can make moves and stores in the order it does: no value is read
// from a slot a store writes, which the copies would read before that store but resolveEdge after it,
// and a cycle of float moves always has a register to break it with, as a swap of two vector registers
// with none goes through the slot of one of them.
func (a *Allocator[I, B, F]) edgeSafe(moves, stores []edgeMove[I, B, F], final RegSet) bool {
	written := func(v *vrState[I, B, F]) bool {
		for _, st := range stores {
			if slotRoot(st.dst) == slotRoot(v) {
				return true
			}
		}
		return false
	}
	var sources RegSet
	floats := false
	for _, m := range moves {
		if m.from == RealRegInvalid {
			if written(m.val) {
				return false
			}
		} else if m.from != m.to && m.val.v.RegType() == RegTypeFloat {
			floats = true
			sources = sources.add(m.from)
		}
	}
	for _, m := range stores {
		if m.from == RealRegInvalid && written(m.val) {
			return false
		}
	}
	if !floats {
		return true
	}
	for _, r := range a.allocatable[RegTypeFloat] {
		if !final.has(r) && !sources.has(r) {
			return true
		}
	}
	return false
}

// moveRegisters makes the moves between registers among moves, ahead of instr: each once no move still
// to come reads the register it writes. Where every move left writes a register another reads, a cycle
// of them, the value in one move's register goes to a register nothing is moved into or out of, or,
// with none, the move swaps its two registers, which completes it and leaves the value it displaced where
// the moved value was. final is the registers the moves write.
func (a *Allocator[I, B, F]) moveRegisters(f F, moves []edgeMove[I, B, F], final RegSet, instr I) {
	s := &a.state
	var readers [64]int16
	var todo uint64
	for i := range moves {
		if m := &moves[i]; m.from != RealRegInvalid && m.from != m.to {
			readers[m.from]++
			todo |= 1 << i
		}
	}
	for todo != 0 {
		progress := false
		for t := todo; t != 0; t &= t - 1 {
			i := bits.TrailingZeros64(t)
			m := &moves[i]
			if readers[m.to] != 0 {
				continue
			}
			f.InsertMoveBefore(FromRealReg(m.to, m.val.v.RegType()), m.val.v.SetRealReg(m.from), instr)
			readers[m.from]--
			todo &^= 1 << i
			progress = true
		}
		if progress {
			continue
		}
		// What is left is cycles, as no two moves write one register: the move reading y, which m writes,
		// is the next one in m's.
		mi := bits.TrailingZeros64(todo)
		m := &moves[mi]
		x, y := m.from, m.to
		typ := m.val.v.RegType()
		ni := 0
		busy := final
		for t := todo; t != 0; t &= t - 1 {
			i := bits.TrailingZeros64(t)
			busy = busy.add(moves[i].from)
			if moves[i].from == y {
				ni = i
			}
		}
		next := &moves[ni]
		tmp := RealRegInvalid
		for _, r := range a.allocatable[typ] {
			if !busy.has(r) {
				tmp = r
				break
			}
		}
		if tmp != RealRegInvalid {
			f.InsertMoveBefore(FromRealReg(tmp, typ), next.val.v.SetRealReg(y), instr)
			s.allocatedRegSet = s.allocatedRegSet.add(tmp)
			s.writtenRegSet = s.writtenRegSet.add(tmp)
			next.from, readers[tmp], readers[y] = tmp, 1, 0
			continue
		}
		f.SwapBefore(next.val.v.SetRealReg(y), m.val.v.SetRealReg(x), VRegInvalid, instr)
		s.allocatedRegSet = s.allocatedRegSet.add(x).add(y)
		s.writtenRegSet = s.writtenRegSet.add(x).add(y)
		todo &^= 1 << mi
		next.from, readers[y] = x, 0
		if next.to == x {
			todo &^= 1 << ni
			readers[x] = 0
		}
	}
}

// passOnEdge makes instr, a copy in the run resolveEdge resolved, the no-op of moving a register to
// itself. A parameter of succ in a register is defined there, and stored after it if it spills, unless
// the slot holds the value already.
func (a *Allocator[I, B, F]) passOnEdge(succ B, instr I, rec *instrRecord, uses []VReg) {
	p := a.state.getVRegState(rec.def.ID())
	r := p.r
	inReg := p.isPhi && p.defBlk == succ && r != RealRegInvalid
	if !inReg {
		r = a.allocatable[rec.def.RegType()][0]
	}
	instr.AssignUse(0, uses[0].SetRealReg(r))
	dr := rec.def.SetRealReg(r)
	instr.AssignDef(dr)
	if inReg && p.edge != edgeInSlot {
		d := a.phiDefInstListPool.Allocate()
		d.instr = instr
		d.next = p.phiDefInstList
		d.v = dr
		p.phiDefInstList = d
	}
}

// clearEdgeMarks forgets what resolveEdge marked.
func (a *Allocator[I, B, F]) clearEdgeMarks() {
	for _, v := range a.edgeDefs {
		v.edgeSrc, v.edge = nil, 0
	}
	a.edgeDefs = a.edgeDefs[:0]
}

// passToStackSlot makes a copy into a phi whose slot already holds the value a no-op that leaves the phi in
// its slot. src is the state of use, the copied value, and useIndex is where the copy's use is in
// nextUseAfter.
func (a *Allocator[I, B, F]) passToStackSlot(instr I, src *vrState[I, B, F], def, use VReg, useIndex int32) {
	r := src.r
	if r == RealRegInvalid {
		// Any register makes the copy a move of a register to itself, which finalization drops.
		r = a.allocatable[use.RegType()][0]
	} else {
		a.state.releaseRealReg(r)
	}
	src.nextUse = a.nextUseAfter[useIndex]
	instr.AssignUse(0, use.SetRealReg(r))
	instr.AssignDef(def.SetRealReg(r))
}

func (a *Allocator[I, B, F]) releaseCallerSavedRegs(addrReg RealReg) {
	s := &a.state

	for m := s.regsInUse.mask; m != 0; m &= m - 1 {
		allocated := RealReg(bits.TrailingZeros64(m))
		if allocated == addrReg { // If this is the call indirect, we should not touch the addr register.
			continue
		}
		vs := s.regsInUse.get(allocated)
		if vs.v.IsRealReg() {
			continue // This is the argument register as it's already used by VReg backed by the corresponding RealReg.
		}
		if !a.regInfo.CallerSavedRegisters.has(allocated) {
			// If this is not a caller-saved register, it is safe to keep it across the call.
			continue
		}
		s.releaseRealReg(allocated)
	}
}

// releaseCalleeSavedRegs evicts every value held in a callee-saved register
// across a call that clobbers all registers, and records every callee-saved
// register as used so the prologue saves (and the epilogue restores) them all:
// the callees a throw abandons never restore theirs.
func (a *Allocator[I, B, F]) releaseCalleeSavedRegs(addrReg RealReg) {
	s := &a.state
	for m := s.regsInUse.mask; m != 0; m &= m - 1 {
		allocated := RealReg(bits.TrailingZeros64(m))
		if allocated == addrReg || !a.regInfo.CalleeSavedRegisters.has(allocated) {
			continue
		}
		if s.regsInUse.get(allocated).v.IsRealReg() {
			continue
		}
		s.releaseRealReg(allocated)
	}
	s.allocatedRegSet |= a.regInfo.CalleeSavedRegisters
	s.savesAllCalleeSaved = true
}

func (a *Allocator[I, B, F]) fixMergeState(f F, blk B) {
	if blk.Preds() <= 1 {
		return
	}

	s := &a.state

	// Restores the state at the beginning of the block.
	bID := blk.ID()
	blkSt := a.getOrAllocateBlockState(bID)
	_, preds := a.edgesOf(f, blk, blkSt)
	desiredOccupants := &blkSt.startRegs
	desiredOccupantsSet := RegSet(desiredOccupants.mask)

	if nativeapi.RegAllocLoggingEnabled {
		fmt.Println("fixMergeState", blk.ID(), ":", desiredOccupants.format(a.regInfo))
	}

	s.currentBlockID = bID
	a.updateLiveInVRState(blkSt)

	for i, e := range preds {
		if i == blkSt.startFromPredIndex {
			continue
		}

		pred, predSt := e.blk, e.st

		s.resetAt(predSt)

		// Finds the free registers if any.
		intTmp, floatTmp := VRegInvalid, VRegInvalid
		if intFree := s.findAllocatable(
			a.allocatable[RegTypeInt], desiredOccupantsSet,
		); intFree != RealRegInvalid {
			intTmp = FromRealReg(intFree, RegTypeInt)
		}
		if floatFree := s.findAllocatable(
			a.allocatable[RegTypeFloat], desiredOccupantsSet,
		); floatFree != RealRegInvalid {
			floatTmp = FromRealReg(floatFree, RegTypeFloat)
		}

		for m := desiredOccupants.mask; m != 0; m &= m - 1 {
			r := RealReg(bits.TrailingZeros64(m))
			desiredVReg := desiredOccupants.get(r)

			currentVReg := s.regsInUse.get(r)
			if currentVReg != nil && desiredVReg.v.ID() == currentVReg.v.ID() {
				continue
			}

			typ := desiredVReg.v.RegType()
			var tmpRealReg VReg
			if typ == RegTypeInt {
				tmpRealReg = intTmp
			} else {
				tmpRealReg = floatTmp
			}
			a.reconcileEdge(f, r, pred, currentVReg, desiredVReg, tmpRealReg, typ)
		}
	}
}

// reconcileEdge reconciles the register state between the current block and the predecessor for the real register `r`.
//
//   - currentVReg is the current VReg value that sits on the register `r`. This can be VRegInvalid if the register is not used at the end of the predecessor.
//   - desiredVReg is the desired VReg value that should be on the register `r`.
//   - freeReg is the temporary register that can be used to swap the values, which may or may not be used.
//   - typ is the register type of the `r`.
func (a *Allocator[I, B, F]) reconcileEdge(f F,
	r RealReg,
	pred B,
	currentState, desiredState *vrState[I, B, F],
	freeReg VReg,
	typ RegType,
) {
	desiredVReg := desiredState.v
	currentVReg := VRegInvalid
	if currentState != nil {
		currentVReg = currentState.v
	}
	// There are four cases to consider:
	// 1. currentVReg is valid, but desiredVReg is on the stack.
	// 2. Both currentVReg and desiredVReg are valid.
	// 3. Desired is on a different register than `r` and currentReg is not valid.
	// 4. Desired is on the stack and currentReg is not valid.

	s := &a.state
	if currentVReg.Valid() {
		er := desiredState.r
		if er == RealRegInvalid {
			// Case 1: currentVReg is valid, but desiredVReg is on the stack.
			if nativeapi.RegAllocLoggingEnabled {
				fmt.Printf("\t\tv%d is desired to be on %s, but currently on the stack\n",
					desiredVReg.ID(), a.regInfo.RealRegName(r),
				)
			}
			// We need to move the current value to the stack, and reload the desired value into the register.
			// TODO: we can do better here.
			f.StoreRegisterBefore(currentVReg.SetRealReg(r), pred.LastInstrForInsertion())
			s.releaseRealReg(r)

			a.recordReload(f, desiredState, pred)
			f.ReloadRegisterBefore(desiredVReg.SetRealReg(r), pred.LastInstrForInsertion())
			s.useRealReg(r, desiredState)
			return
		} else {
			// Case 2: Both currentVReg and desiredVReg are valid.
			if nativeapi.RegAllocLoggingEnabled {
				fmt.Printf("\t\tv%d is desired to be on %s, but currently on %s\n",
					desiredVReg.ID(), a.regInfo.RealRegName(r), a.regInfo.RealRegName(er),
				)
			}
			// This case, we need to swap the values between the current and desired values.
			f.SwapBefore(
				currentVReg.SetRealReg(r),
				desiredVReg.SetRealReg(er),
				freeReg,
				pred.LastInstrForInsertion(),
			)
			s.allocatedRegSet = s.allocatedRegSet.add(freeReg.RealReg())
			s.writtenRegSet = s.writtenRegSet.add(freeReg.RealReg())
			s.releaseRealReg(r)
			s.releaseRealReg(er)
			s.useRealReg(r, desiredState)
			s.useRealReg(er, currentState)
			if nativeapi.RegAllocLoggingEnabled {
				fmt.Printf("\t\tv%d previously on %s moved to %s\n", currentVReg.ID(), a.regInfo.RealRegName(r), a.regInfo.RealRegName(er))
			}
		}
	} else {
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("\t\tv%d is desired to be on %s, current not used\n",
				desiredVReg.ID(), a.regInfo.RealRegName(r),
			)
		}
		if currentReg := desiredState.r; currentReg != RealRegInvalid {
			// Case 3: Desired is on a different register than `r` and currentReg is not valid.
			// We simply need to move the desired value to the register.
			f.InsertMoveBefore(
				FromRealReg(r, typ),
				desiredVReg.SetRealReg(currentReg),
				pred.LastInstrForInsertion(),
			)
			s.releaseRealReg(currentReg)
		} else {
			// Case 4: Both currentVReg and desiredVReg are not valid.
			// We simply need to reload the desired value into the register.
			a.recordReload(f, desiredState, pred)
			f.ReloadRegisterBefore(desiredVReg.SetRealReg(r), pred.LastInstrForInsertion())
		}
		s.useRealReg(r, desiredState)
	}
}

func (a *Allocator[I, B, F]) scheduleSpills(f F) {
	for _, vs := range a.spills {
		a.scheduleSpill(f, vs)
	}
}

func (a *Allocator[I, B, F]) scheduleSpill(f F, vs *vrState[I, B, F]) {
	v := vs.v
	defInstr, def := vs.defInstr, VRegInvalid
	if vs.isPhi {
		// A parameter of the entry block, a parameter of the function, has its one definition there: it is
		// stored where its reloads need it, as any other value is, rather than on paths that never reload it.
		if d := vs.phiDefInstList; d != nil && d.next == nil && vs.defBlk.Entry() {
			defInstr, def = d.instr, d.v
		} else {
			for d := vs.phiDefInstList; d != nil; d = d.next {
				f.StoreRegisterAfter(d.v, d.instr)
			}
			return
		}
	}

	pos := vs.lca
	definingBlk := vs.defBlk
	r := RealRegInvalid
	var nilBlk B
	if definingBlk == nilBlk {
		panic(fmt.Sprintf("BUG: definingBlk should not be nil for %s. This is likley a bug in backend lowering logic", vs.v.String()))
	}
	if pos == nilBlk {
		panic(fmt.Sprintf("BUG: pos should not be nil for %s. This is likley a bug in backend lowering logic", vs.v.String()))
	}

	if nativeapi.RegAllocLoggingEnabled {
		fmt.Printf("v%d is spilled in blk%d, lca=blk%d\n", v.ID(), definingBlk.ID(), pos.ID())
	}
	// The spill goes at the start of the lowest block on the dominator chain from the
	// reloads' common ancestor up to the definition that starts with the value in a
	// register, but never inside a loop the definition is outside of: there it would
	// run on every trip around the loop instead of once.
	candidate := nilBlk
	for blk := pos; blk != definingBlk; blk = f.Idom(blk) {
		if blk.Entry() {
			panic(fmt.Sprintf("BUG: the definition of %s in blk%d does not dominate its reloads", v, definingBlk.ID()))
		}
		if blk.LoopHeader() {
			candidate, r = nilBlk, RealRegInvalid // anything found so far is in that loop
			continue
		}
		if r != RealRegInvalid {
			continue
		}
		st := a.getOrAllocateBlockState(blk.ID())
		for m := st.startRegs.mask; m != 0; m &= m - 1 {
			rr := RealReg(bits.TrailingZeros64(m))
			if st.startRegs.get(rr).v == v {
				candidate, r = blk, rr
				break
			}
		}
	}
	if candidate != nilBlk {
		pos = candidate
	} else {
		pos = definingBlk
	}

	if pos == definingBlk {
		if !def.Valid() {
			def = defInstr.Defs(&a.vs)[0]
		}
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("schedule spill v%d after %v\n", v.ID(), defInstr)
		}
		f.StoreRegisterAfter(def, defInstr)
	} else {
		// Found an ancestor block that holds the value in the register at the beginning of the block.
		// We need to insert a spill before the last use.
		first := pos.FirstInstr()
		if nativeapi.RegAllocLoggingEnabled {
			fmt.Printf("schedule spill v%d before %v\n", v.ID(), first)
		}
		f.StoreRegisterAfter(v.SetRealReg(r), first)
	}
}

// Reset resets the allocator's internal state so that it can be reused.
func (a *Allocator[I, B, F]) Reset() {
	a.state.reset()
	a.blockStates.Reset()
	a.phiDefInstListPool.Reset()
	a.vs = a.vs[:0]
	var nilB B
	var nilF F
	a.outPending, a.outBlk, a.outF = false, nilB, nilF
	a.distPending = false
}

// computeNextUses fills nextUseAfter for the block being allocated, and leaves each value it uses
// with nextUse at its first use there. It runs once the block's live-out values are marked, which is
// what tells a last use in the block that dies from one that stays live.
func (a *Allocator[I, B, F]) computeNextUses(bID int32) {
	s := &a.state
	next := a.nextUseAfter
	if cap(next) < len(a.useBuf) {
		next = make([]programCounter, len(a.useBuf))
	} else {
		next = next[:len(a.useBuf)]
	}
	a.nextUseAfter = next
	for i := len(a.useEnds) - 1; i >= 0; i-- {
		begin := int32(0)
		if i > 0 {
			begin = a.useEnds[i-1]
		}
		end := a.useEnds[i]
		for k := begin; k < end; k++ {
			if use := a.useBuf[k]; !use.IsRealReg() {
				vs := s.getVRegState(use.ID())
				switch {
				case vs.nextUseBlockID == bID:
					next[k] = vs.nextUse
				case vs.lastUse == programCounterLiveOut:
					next[k] = programCounterLiveOut
				default:
					next[k] = -1
				}
			}
		}
		for k := begin; k < end; k++ {
			if use := a.useBuf[k]; !use.IsRealReg() {
				vs := s.getVRegState(use.ID())
				vs.nextUse, vs.nextUseBlockID = programCounter(i), bID
			}
		}
	}
}

// preloadLoopLiveIns gives the values live into a loop header that are only on the stack when the
// loop is entered registers, reloading them once on the entry edge: a free one, or one holding a value
// the loop does not use, which goes to the stack instead. Left on the stack, each iteration reloads them
// where it uses them and drops them again at the back edge, since the back edge has to deliver the state
// the header starts with; and a value the loop does not use, left in a register, is what the loop evicts
// first and the back edge then reloads on every iteration. A value the loop does not use soon is what an
// eviction inside the loop picks first, so a preload costs at most the reload it adds. Whether the loop
// uses a value is whether it is used before an exit of this loop, blk, not of any loop as deep.
func (a *Allocator[I, B, F]) preloadLoopLiveIns(f F, entry, blk B, header *blockState[I, B, F], clobbered RegSet) {
	s := &a.state
	// A value the loop does not use is live into its header only to be used past one of its exits: its
	// distance from there is that far. One not live into it at all is dead.
	a.settleOut()
	a.stamp++
	live := a.liveIns(header)
	for k, st := range live {
		st.dist, st.distStamp = a.distBuf[header.distBegin+int32(k)], a.stamp
	}
	for k, st := range a.loopLiveIns(header) {
		st.dist, st.distStamp = a.distBuf[header.distBegin+int32(len(live)+k)], a.stamp
	}
	unused := func(vs *vrState[I, B, F]) bool { return vs.distStamp != a.stamp || vs.dist >= loopExitDistance }
	// A value that can go to the stack: not a parameter of the header, which the loop carries, nor a real
	// register. An outer loop's parameter can, stored where that loop defines it.
	movable := func(vs *vrState[I, B, F]) bool { return !(vs.isPhi && vs.defBlk == blk) && !vs.v.IsRealReg() }
	for _, vs := range live {
		if vs.isPhi || vs.v.IsRealReg() || (vs.r != RealRegInvalid && s.regsInUse.get(vs.r) == vs) {
			continue
		}
		if unused(vs) {
			continue
		}
		regs := a.allocatable[vs.v.RegType()]
		r := s.findAllocatable(regs, clobbered)
		if r == RealRegInvalid {
			r = s.findAllocatable(regs, 0)
		}
		if r == RealRegInvalid {
			for _, cand := range regs {
				occ := s.regsInUse.get(cand)
				if occ != nil && !occ.isPhi && movable(occ) && unused(occ) {
					s.releaseRealReg(cand)
					r = cand
					break
				}
			}
		}
		if r == RealRegInvalid {
			continue
		}
		a.recordReload(f, vs, entry)
		f.ReloadRegisterBefore(vs.v.SetRealReg(r), entry.LastInstrForInsertion())
		s.useRealReg(r, vs)
	}
	// The loop needs registers for its own temporaries. Taking one from a value it does not use, which
	// the header starts with, has the back edge reload that value on every iteration; leaving the value
	// on the stack instead reloads it once, after the loop. That value may be an outer loop's parameter,
	// which is then stored where that loop defines it. The values to leave are those used furthest away:
	// one used past the loops around this one is reloaded less often than one the next of them uses.
	// The header's parameters take registers too, once it starts.
	var phis [NumRegType]int
	for _, vs := range live {
		if vs.isPhi && vs.defBlk == blk && (vs.r == RealRegInvalid || s.regsInUse.get(vs.r) != vs) {
			phis[vs.v.RegType()]++
		}
	}
	// A value the loop does not use, in a register the loop overwrites at a fixed place, a call's say, loses
	// it there, and the back edge reloads it on every iteration.
	s.regsInUse.range_(func(r RealReg, occ *vrState[I, B, F]) {
		if clobbered.has(r) && movable(occ) && unused(occ) {
			s.releaseRealReg(r)
		}
	})
	for typ := RegType(0); typ < NumRegType; typ++ {
		regs := a.allocatable[typ]
		free := -phis[typ]
		for _, r := range regs {
			if !s.regsInUse.has(r) {
				free++
			}
		}
		for ; free < loopFreeRegs; free++ {
			victim, far := RealRegInvalid, int32(-1)
			for i := len(regs) - 1; i >= 0; i-- {
				occ := s.regsInUse.get(regs[i])
				if occ == nil || !movable(occ) || !unused(occ) {
					continue
				}
				d := int32(noNextUse)
				if occ.distStamp == a.stamp {
					d = occ.dist
				}
				if d > far {
					victim, far = regs[i], d
				}
			}
			if victim == RealRegInvalid {
				break
			}
			s.releaseRealReg(victim)
		}
	}
}

// loopFreeRegs is how many registers of each type preloadLoopLiveIns leaves a loop for temporaries: as
// many as a loop body's addressing and arithmetic typically needs at once. Fewer has the values the loop
// does not use evicted inside it, and reloaded on every iteration.
const loopFreeRegs = 4

// moveAsideOccupant moves the value in r to a free register, ahead of instr taking r over for a value
// that has to be there, such as a loop's carried value that its header expects in r. Dropping it
// instead would spill it at its definition and reload it at its next use: two memory accesses where
// one register move does, and on a back edge, on every iteration.
func (a *Allocator[I, B, F]) moveAsideOccupant(f F, instr I, r RealReg, pc programCounter, inUse RegSet) {
	s := &a.state
	occ := s.regsInUse.get(r)
	if occ == nil || occ.v.IsRealReg() || occ.lastUse == pc || s.nextUseOf(occ) == -1 {
		return
	}
	// A call coming before its next use takes a caller-saved register from it anyway.
	if a.evictionCost(occ, r) >= 3<<32 {
		return
	}
	typ := occ.v.RegType()
	// Where it is wanted next if that is free, else preferably not a register something overwrites while
	// the value is still live, which would only move it on.
	free := occ.desiredLoc.realReg()
	if free == RealRegInvalid || free == r || inUse.has(free) || s.regsInUse.has(free) || !a.allocatableSet.has(free) {
		free = s.findAllocatable(a.allocatable[typ], inUse.add(r)|occ.crosses)
	}
	if free == RealRegInvalid {
		free = s.findAllocatable(a.allocatable[typ], inUse.add(r))
	}
	if free == RealRegInvalid {
		return
	}
	f.InsertMoveBefore(FromRealReg(free, typ), occ.v.SetRealReg(r), instr)
	s.releaseRealReg(r)
	s.useRealReg(free, occ)
}

// evictionCost ranks vs as a value to evict; the highest goes first, as the one whose next use is
// farthest away. A dead value costs nothing, and so does one in a caller-saved register that a call
// comes before its next use: the call takes the register from it anyway. Otherwise the cost is the
// distance to the next use, in the block or, past its end, as computeNextUseDistances found it, and a
// little more for a value already on the stack, which evicting does not add a spill for.
func (a *Allocator[I, B, F]) evictionCost(vs *vrState[I, B, F], r RealReg) int64 {
	s := &a.state
	next := s.nextUseOf(vs)
	if next != -1 && a.regInfo.CallerSavedRegisters.has(r) {
		for _, c := range a.callPCs {
			if c >= a.curPC && (next == programCounterLiveOut || c < next) {
				return 3 << 32
			}
		}
	}
	switch next {
	case -1:
		return 3 << 32
	case programCounterLiveOut:
		a.settleOut()
		if vs.distStamp == a.outStamp {
			return int64(a.blockLen) - int64(a.curPC) + int64(vs.dist) + spilledBias(vs)
		}
		return noNextUse
	default:
		return int64(next) - int64(a.curPC) + spilledBias(vs)
	}
}

// settleOut finds the distances of the live-outs of the block being allocated, which allocBlock leaves
// for the first eviction to need them. It runs before anything moves the stamp on, so that they come out
// as they would have where allocBlock started.
func (a *Allocator[I, B, F]) settleOut() {
	if a.distPending {
		a.distPending = false
		a.computeNextUseDistances(a.outF)
		// That moved the stamp on, so the live-outs' distances take a fresh one.
		a.stamp++
		a.outStamp = a.stamp
	}
	if a.outPending {
		a.outPending = false
		a.nearestAfter(a.outF, a.outBlk, a.getOrAllocateBlockState(a.outBlk.ID()))
	}
}

// spilledBias is what being on the stack already adds to a value's eviction cost, in instructions of
// next-use distance.
func spilledBias[I Instr, B Block[I], F Function[I, B]](vs *vrState[I, B, F]) int64 {
	if vs.spilled {
		return 8
	}
	return 0
}

// noNextUse is the distance to a next use there is none of, or that is too far to tell apart.
const noNextUse = 1 << 30

// loopExitDistance is what leaving a loop adds to a next-use distance, so that a value the loop uses
// is always nearer than one used only after it, which is the one to evict.
const loopExitDistance = 1 << 20

// computeNextUseDistances gives every live-in of every block its distance, in instructions, from the
// block's start to its next use: where the block uses it, or past the block's end, the nearest of
// what its successors' distances are, plus loopExitDistance for each loop the edge leaves. It iterates
// over the blocks until no distance shrinks, which takes one pass more than the loops are deep.
func (a *Allocator[I, B, F]) computeNextUseDistances(f F) {
	var nilBlk B
	dist := a.distBuf[:0]
	// The blocks are swept in post-order, successors before predecessors, for as long as distances go
	// down, and a sweep visits only the blocks a successor's distances went down for since they last
	// were. One sweep settles all but what crosses a back edge, so it takes one more than the loops are
	// deep: a queue takes the blocks out of order, and visits each many times over.
	order := a.nextUseWork[:0]
	for blk := f.PostOrderBlockIteratorBegin(); blk != nilBlk; blk = f.PostOrderBlockIteratorNext() {
		info := a.getOrAllocateBlockState(blk.ID())
		order = append(order, edge[I, B, F]{blk: blk, st: info})
		info.queued, info.depth = true, a.depthOf(blk.ID())
		info.distBegin = int32(len(dist))
		for i := info.liveInsBegin; i < info.liveInsEnd; i++ {
			d := a.firstUseBuf[i]
			if d < 0 {
				d = noNextUse
			}
			dist = append(dist, d)
		}
		for i := info.loopLiveInsBegin; i < info.loopLiveInsEnd; i++ {
			dist = append(dist, noNextUse)
		}
	}
	a.distBuf = dist
	for again := true; again; {
		again = false
		for _, o := range order {
			blk, info := o.blk, o.st
			if !info.queued {
				continue
			}
			info.queued = false
			changed := false
			a.stamp++
			a.nearestAfter(f, blk, info)
			// A loop live-in the block also has among its own live-ins is used where that one says.
			for k, st := range a.liveIns(info) {
				if d := a.firstUseBuf[info.liveInsBegin+int32(k)]; d >= 0 {
					st.own, st.ownStamp = d, a.stamp
				}
			}
			ds := a.distBuf[info.distBegin:]
			for k, st := range a.liveIns(info) {
				if d := a.nextUseOver(st, info.instrCount); d < ds[k] {
					ds[k] = d
					changed = true
				}
			}
			ds = ds[info.liveInsEnd-info.liveInsBegin:]
			for k, st := range a.loopLiveIns(info) {
				if d := a.nextUseOver(st, info.instrCount); d < ds[k] {
					ds[k] = d
					changed = true
				}
			}
			if changed {
				_, preds := a.edgesOf(f, blk, info)
				for _, p := range preds {
					p.st.queued = true
				}
				again = true
			}
		}
	}
	a.nextUseWork = order[:0]
}

// nextUseOver returns the distance from the start of a block of n instructions to the next use of st,
// a value live into it, as the pass of computeNextUseDistances under way has found it.
func (a *Allocator[I, B, F]) nextUseOver(st *vrState[I, B, F], n int32) int32 {
	switch {
	case st.ownStamp == a.stamp:
		return st.own
	case st.distStamp == a.stamp:
		return min(n+st.dist, noNextUse)
	}
	return noNextUse
}

// nearestAfter leaves, in each value live into a successor of blk, dist with its distance from blk's
// end to its next use, valid while distStamp is a.stamp.
func (a *Allocator[I, B, F]) nearestAfter(f F, blk B, blkInfo *blockState[I, B, F]) {
	var nilBlk B
	depth := blkInfo.depth
	succs, _ := a.edgesOf(f, blk, blkInfo)
	for _, e := range succs {
		succ, info := e.blk, e.st
		if succ == nilBlk {
			continue
		}
		var extra int32
		if d := info.depth; d < depth {
			extra = int32(depth-d) * loopExitDistance
		}
		n := len(a.liveIns(info))
		for k, st := range a.liveIns(info) {
			a.offerDistance(st, a.distBuf[info.distBegin+int32(k)]+extra)
		}
		for k, st := range a.loopLiveIns(info) {
			a.offerDistance(st, a.distBuf[info.distBegin+int32(n+k)]+extra)
		}
	}
}

func (a *Allocator[I, B, F]) offerDistance(st *vrState[I, B, F], d int32) {
	d = min(d, noNextUse)
	if st.distStamp != a.stamp || d < st.dist {
		st.dist, st.distStamp = d, a.stamp
	}
}

// computeLoopDepths fills loopDepth with how many loops each block is in, and loopBlocksOf with the blocks
// of each loop: its header and the header's descendants in the loop nesting forest. Eviction asks whether a
// value is used in the loop at hand, and a value used only after an inner loop is not.
func (a *Allocator[I, B, F]) computeLoopDepths(f F) {
	var nilBlk B
	a.loopBlocks = a.loopBlocks[:0]
	if a.loopBlocksOf == nil {
		a.loopBlocksOf, a.loopClobbers = map[int32][2]int32{}, map[int32]RegSet{}
	}
	clear(a.loopBlocksOf)
	n := 0
	for blk := f.ReversePostOrderBlockIteratorBegin(); blk != nilBlk; blk = f.ReversePostOrderBlockIteratorNext() {
		n = max(n, int(blk.ID())+1)
	}
	a.loopDepth = append(a.loopDepth[:0], make([]uint8, n)...)
	for i := 0; i < f.LoopNestingForestRoots(); i++ {
		a.addLoopBlocks(f, f.LoopNestingForestRoot(i), 1)
	}
}

// addLoopBlocks gives the loop headed by h, at depth, and the loops inside it, their blocks.
func (a *Allocator[I, B, F]) addLoopBlocks(f F, h B, depth int) {
	begin := int32(len(a.loopBlocks))
	a.loopDepth[h.ID()] = uint8(min(depth, 255))
	a.loopBlocks = append(a.loopBlocks, h.ID())
	for i := 0; i < h.LoopNestingForestChildren(); i++ {
		if child := f.LoopNestingForestChild(h, i); child.LoopHeader() {
			a.addLoopBlocks(f, child, depth+1)
		} else {
			a.loopDepth[child.ID()] = uint8(min(depth, 255))
			a.loopBlocks = append(a.loopBlocks, child.ID())
		}
	}
	a.loopBlocksOf[h.ID()] = [2]int32{begin, int32(len(a.loopBlocks))}
}

// computeLoopClobbers gathers, for each loop, the registers the blocks in it overwrite at fixed places.
func (a *Allocator[I, B, F]) computeLoopClobbers() {
	clear(a.loopClobbers)
	for h, r := range a.loopBlocksOf {
		var set RegSet
		for _, b := range a.loopBlocks[r[0]:r[1]] {
			if int(b) < len(a.blockClobbers) {
				set |= a.blockClobbers[b]
			}
		}
		a.loopClobbers[h] = set
	}
}

// depthOf returns the loop depth of the block with the given ID, 0 for one computeLoopDepths did not see.
func (a *Allocator[I, B, F]) depthOf(id int32) uint8 {
	if int(id) < len(a.loopDepth) {
		return a.loopDepth[id]
	}
	return 0
}

// recordArgCopy notes the vreg a copy of a register of RegisterInfo.CalleeSavedArgRegisters defines: the
// argument it holds. See writtenRegSet.
func (a *Allocator[I, B, F]) recordArgCopy(instr I) {
	uses := instr.Uses(&a.vs)
	if len(uses) != 1 || !a.state.argRegs.has(uses[0].RealReg()) {
		return
	}
	r := uses[0].RealReg()
	if defs := instr.Defs(&a.vs); len(defs) == 1 && !defs[0].IsRealReg() {
		a.state.argVRegs[r] = defs[0].ID()
	}
}

// recordFeed notes, for a copy, which value it copies into: a block parameter, or a temporary on the way
// to one (see lowerBlockArguments). Liveness walks blocks in post-order, which reaches a loop's back edge
// before its header has marked its parameters, so the chain is only followed once allocation needs it:
// see homeOf.
func (a *Allocator[I, B, F]) recordFeed(blk B, def VReg, ndefs int, uses []VReg) {
	if ndefs != 1 {
		return
	}
	if len(uses) != 1 || uses[0].IsRealReg() {
		return
	}
	s := &a.state
	if def.IsRealReg() {
		// Only an allocatable register: a reserved one, such as a backend's scratch register, is written
		// behind the allocator's back.
		if r := def.RealReg(); a.allocatableSet.has(r) {
			s.getOrAllocateVRegState(uses[0]).feedsReg = r
		}
		return
	}
	src, dst := s.getOrAllocateVRegState(uses[0]), s.getOrAllocateVRegState(def)
	switch {
	case src.feeds == nil:
		src.feeds, src.feedBlk = dst, blk
		a.feeders = append(a.feeders, src)
	case src.feeds == dst || src.feeds2 == dst:
	case src.feeds2 == nil:
		src.feeds2 = dst
	default:
		src.feedsMany = true
	}
}

// shareSpillSlots has a value copied into a block parameter, and into nothing else, spill to the
// parameter's slot if no value already does and the two are never live at once, nor any of the values
// already spilling to either's. A loop's parameters that the code before it loads are then stored to their
// slots, not each to a slot of its own and copied, and those its exits pass on to the code after it are
// left there, not copied to the slots of the parameters of the block the exits go to.
func (a *Allocator[I, B, F]) shareSpillSlots(f F) {
	for _, src := range a.feeders {
		p := feedTarget(src)
		if p == nil || !p.isPhi || src.slotOf != nil || p.sharer != nil || slotRoot(p) == src {
			continue
		}
		if a.slotsInterfere(f, src, p) || !f.ShareSpillSlot(src.v, p.v) {
			continue
		}
		src.slotOf, p.sharer = p, src
	}
}

// slotsInterfere reports whether a value spilling to src's slot, src included, may be live at once with
// one spilling to p's.
func (a *Allocator[I, B, F]) slotsInterfere(f F, src, p *vrState[I, B, F]) bool {
	for u := src; u != nil; u = u.sharer {
		for w := p; w != nil; w = w.slotOf {
			if a.liveWhereDefined(f, u, w) || u.isPhi && a.liveWhereDefined(f, w, u) {
				return true
			}
		}
	}
	return false
}

// liveWhereDefined reports whether v may be live where the block parameter q is defined, or q where v is
// if v is not a block parameter. Two values that are never live where the other is defined are never live
// at once. q is defined by copies on the edges into its block, at the end of predecessors whose one
// successor is the block, so v is live there only if live into the block, or copied, after, into another
// of its parameters: if it is one of them, it is defined there too. q is live only in its block's
// dominance region, and in the predecessors after the copies, which define no value but parameters.
func (a *Allocator[I, B, F]) liveWhereDefined(f F, v, q *vrState[I, B, F]) bool {
	bq := q.defBlk
	if v.isPhi && v.defBlk == bq || v.feedsMany {
		return true
	}
	for _, t := range [2]*vrState[I, B, F]{v.feeds, v.feeds2} {
		if t != nil && t != v && t != q && t.isPhi && t.defBlk == bq {
			return true
		}
	}
	// A copy of v is somewhere its definition dominates.
	if !v.isPhi && (v.feedBlk == bq || f.LowestCommonAncestor(v.feedBlk, bq) == bq) {
		return true
	}
	st := a.getOrAllocateBlockState(bq.ID())
	return slices.Contains(a.liveIns(st), v) || slices.Contains(a.loopLiveIns(st), v)
}

// feedTarget returns the one value other than itself that vs is copied into, or nil if there is not
// exactly one.
func feedTarget[I Instr, B Block[I], F Function[I, B]](vs *vrState[I, B, F]) *vrState[I, B, F] {
	t, t2 := vs.feeds, vs.feeds2
	if t == vs {
		t, t2 = t2, nil
	} else if t2 == vs {
		t2 = nil
	}
	if vs.feedsMany || t2 != nil {
		return nil
	}
	return t
}

// slotRoot returns the value whose spill slot vs spills to.
func slotRoot[I Instr, B Block[I], F Function[I, B]](vs *vrState[I, B, F]) *vrState[I, B, F] {
	for vs.slotOf != nil {
		vs = vs.slotOf
	}
	return vs
}

// propagateCrossings has a value copied into another, a block parameter say, share the fixed registers it
// crosses: the copy is free only if both sit in the same register. Not the one the other is copied into
// itself, as a dividend is.
func (a *Allocator[I, B, F]) propagateCrossings() {
	// A copy chain through a temporary or two is the deepest that matters.
	for range 3 {
		changed := false
		for _, src := range a.feeders {
			for _, dst := range [2]*vrState[I, B, F]{src.feeds, src.feeds2} {
				if dst == nil {
					continue
				}
				c := src.crosses
				if dst.feedsReg != RealRegInvalid {
					c &^= RegSet(0).add(dst.feedsReg)
				}
				if dst.crosses|c != dst.crosses {
					dst.crosses |= c
					changed = true
				}
			}
		}
		if !changed {
			return
		}
	}
}

// homeOf returns where vs is best defined: the fixed register it is copied into, or the home register of
// the block parameter it is copied into, directly or through temporaries; RealRegInvalid if neither.
func homeOf[I Instr, B Block[I], F Function[I, B]](vs *vrState[I, B, F]) RealReg {
	if vs.feedsReg != RealRegInvalid {
		return vs.feedsReg
	}
	for _, first := range [2]*vrState[I, B, F]{vs.feeds, vs.feeds2} {
		for t, n := first, 0; t != nil && n < 4; t, n = t.feeds, n+1 {
			if t.isPhi && t.homeReg != RealRegInvalid {
				return t.homeReg
			}
			if t.feedsReg != RealRegInvalid {
				return t.feedsReg
			}
			// A parameter whose block has not been allocated yet has no home, but where it goes next may.
		}
	}
	return RealRegInvalid
}
