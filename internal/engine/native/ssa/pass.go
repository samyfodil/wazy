package ssa

import (
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
)

// RunPasses implements Builder.RunPasses.
//
// The order here matters; some pass depends on the previous ones.
//
// Note that passes suffixed with "Opt" are the optimization passes, meaning that they edit the instructions and blocks
// while the other passes are not, like passEstimateBranchProbabilities does not edit them, but only calculates the additional information.
func (b *builder) RunPasses() {
	b.runPreBlockLayoutPasses()
	b.runBlockLayoutPass()
	b.runPostBlockLayoutPasses()
	b.runFinalizingPasses()
}

func (b *builder) runPreBlockLayoutPasses() {
	passRemoveElidedPreemptChecks(b)
	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	// The result of passCalculateImmediateDominators will be used by various passes below.
	passCalculateImmediateDominators(b)
	passRedundantPhiEliminationOpt(b)
	passWidenMemoryBoundsOpt(b)
	passDominatedMemoryBoundsEliminationOpt(b)
	passReplayBoundsChecksOpt(b)
	passLimitBoundsChecksOpt(b)
	passMergeBoundsChecksOpt(b)
	passShareCompareBaseOpt(b)
	passGuardBoundsChecksOpt(b)

	// Note: wazy intentionally does NOT run middle-end "language compiler"
	// optimizations here (constant folding, algebraic identities, CSE,
	// shift-by-0 elimination). Real WebAssembly producers (LLVM/Go/Rust/...)
	// already perform them before emitting wasm, so on producer code these
	// passes fire ~never while costing compile time (passConstFoldAndCSE was
	// measured at +10.7% compile for execution-neutral output). They were
	// removed; DCE below still resolves the aliases the remaining passes create.

	// TODO: implement either conversion of irreducible CFG into reducible one, or irreducible CFG detection where we panic.
	// 	WebAssembly program shouldn't result in irreducible CFG, but we should handle it properly in just in case.
	// 	See FixIrreducible pass in LLVM: https://llvm.org/doxygen/FixIrreducible_8cpp_source.html

	// TODO: implement more optimization passes like:
	// 	block coalescing.
	// 	Copy-propagation.
	// 	and more!

	// Hoisting has to happen before the dead code pass, which stamps every
	// instruction with the group id the backend reads.
	passLinearFormOpt(b)
	passLoopInvariantCodeMotionOpt(b)

	passCloneSharedComparesOpt(b)

	// passDeadCodeEliminationOpt could be more accurate if we do this after other optimizations.
	passDeadCodeEliminationOpt(b)
	b.donePreBlockLayoutPasses = true
}

type dominatedMemoryBound struct {
	base ValueID
	// memLen is the memory the bounds check compared against the length of. See memoryOf.
	memLen memoryID
	ceil   uint64
	next   int
}

// passDominatedMemoryBoundsEliminationOpt removes a linear-memory bounds check
// when a stronger check of the same address AND memory dominates it. Redundant
// PHIs must be eliminated first so addresses forwarded unchanged through block
// parameters resolve to the same SSA value.
func passDominatedMemoryBoundsEliminationOpt(b *builder) {
	blockCount := b.basicBlocksPool.Allocated()
	if cap(b.dominatedMemoryBoundHeads) < blockCount {
		b.dominatedMemoryBoundHeads = make([]int, blockCount)
	} else {
		b.dominatedMemoryBoundHeads = b.dominatedMemoryBoundHeads[:blockCount]
	}
	for i := range b.dominatedMemoryBoundHeads {
		b.dominatedMemoryBoundHeads[i] = -1
	}
	b.dominatedMemoryBounds = b.dominatedMemoryBounds[:0]

	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; {
			next := cur.next
			base, memLen, ceil, ext, _, ok := memoryBoundsCheckParts(b, cur)
			if ok && b.boundedByDominator(blk, b.InstructionOfValue(b.resolveAlias(ext)).v, memLen, ceil, 2) {
				blk.removeInstruction(cur)
			} else if ok {
				b.recordDominatingMemoryBound(blk, base, memLen, ceil)
			}
			cur = next
		}
	}
}

func memoryBoundsCheckData(b *builder, instr *Instruction) (base ValueID, memLen memoryID, ceil uint64, ok bool) {
	base, memLen, ceil, _, _, ok = memoryBoundsCheckParts(b, instr)
	return
}

// passCloneSharedComparesOpt gives each select and conditional branch on an integer comparison of its
// block a copy of the comparison of its own, right before it, where the comparison has other uses: a
// comparison only one instruction uses becomes the flags that instruction reads, rather than a 0 or 1 in a
// register that it tests again. The original goes where nothing else uses it.
func passCloneSharedComparesOpt(b *builder) {
	// The comparisons of interest, those a select or a branch of their block takes, are marked by value
	// ID with this pass's stamp, and only their uses counted. A use through an alias is not, which at
	// worst leaves one comparison shared: a copy is never wrong, only sometimes not needed.
	b.cloneStamp++
	stamp := b.cloneStamp
	if n := int(b.nextValueID); len(b.cloneMark) < n {
		b.cloneMark = append(b.cloneMark, make([]cloneMark, n-len(b.cloneMark))...)
	}
	mark := b.cloneMark
	blockStamp := b.cloneBlockStamp
	any := false
	for _, blk := range b.reversePostOrderedBasicBlocks {
		blockStamp++
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			switch cur.opcode {
			case OpcodeIcmp:
				mark[cur.rValue.ID()] = cloneMark{stamp: stamp, block: blockStamp}
			case OpcodeSelect, OpcodeBrz, OpcodeBrnz:
				c := b.resolveAlias(cur.v)
				if m := &mark[c.ID()]; m.stamp == stamp && m.block == blockStamp {
					m.candidate, any = true, true
				}
			}
		}
	}
	if !any {
		b.cloneBlockStamp = blockStamp
		return
	}
	count := func(v Value) {
		if v.Valid() {
			if m := &mark[v.ID()]; m.stamp == stamp && m.candidate {
				m.uses++
			}
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			v1, v2, v3, vs := cur.Args()
			count(v1)
			count(v2)
			count(v3)
			for _, v := range vs {
				count(v)
			}
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			switch cur.opcode {
			case OpcodeSelect, OpcodeBrz, OpcodeBrnz:
			default:
				continue
			}
			c := b.resolveAlias(cur.v)
			m := &mark[c.ID()]
			if m.stamp != stamp || !m.candidate || m.uses < 2 {
				continue
			}
			x, y, cond := b.InstructionOfValue(c).IcmpData()
			cur.v = b.insertBefore(blk, cur, b.AllocateInstruction().AsIcmp(x, y, cond))
			m.uses--
		}
	}
	b.cloneBlockStamp = blockStamp
}

// cloneMark is passCloneSharedComparesOpt's per value scratch: a comparison's stamp, its block's, whether
// a select or a branch of the block takes it, and how many instructions do.
type cloneMark struct {
	stamp, block, uses int32
	candidate          bool
}

// widenOpen is a bounds check passWidenMemoryBoundsOpt may still widen: see there.
type widenOpen struct {
	base      ValueID
	memLen    memoryID
	ceil      uint64
	check     *Instruction
	ext, lenV Value
}

// passWidenMemoryBoundsOpt merges a bounds check into an earlier one in its block of the same address and
// memory, where only pure instructions, loads and other bounds checks run between them: the earlier one
// checks the greater ceiling of the two, and the later one goes. Two fields of a struct read one after
// the other then cost one check. A check that would have trapped later traps earlier instead, as out of
// bounds still, with nothing observable having happened between. With debug info, where a trap reports
// its place in the source, only a check of the same place widens.
func passWidenMemoryBoundsOpt(b *builder) {
	type open = widenOpen
	opens := b.widenOpens
	defer func() { b.widenOpens = opens[:0] }()
	for _, blk := range b.reversePostOrderedBasicBlocks {
		opens = opens[:0]
		for cur := blk.rootInstr; cur != nil; {
			next := cur.next
			base, memLen, ceil, ext, lenV, ok := memoryBoundsCheckParts(b, cur)
			switch {
			case ok:
				i := 0
				for i < len(opens) && (opens[i].base != base || opens[i].memLen != memLen) {
					i++
				}
				if i == len(opens) {
					opens = append(opens, open{base: base, memLen: memLen, ceil: ceil, check: cur, ext: ext, lenV: lenV})
					break
				}
				if o := &opens[i]; ceil > o.ceil && o.check.sourceOffset != cur.sourceOffset {
					// The earlier check trapping for this access would put the trap at the earlier one's
					// place in the source: this one stays, and checks for those after it.
					*o = open{base: base, memLen: memLen, ceil: ceil, check: cur, ext: ext, lenV: lenV}
					break
				} else if ceil > o.ceil {
					// memLen < zext(base) + ceil: the form that holds for any ceiling.
					k := b.insertBefore(blk, o.check, b.AllocateInstruction().AsIconst64(ceil))
					end := b.insertBefore(blk, o.check, b.AllocateInstruction().AsIadd(o.ext, k))
					o.check.v2 = b.insertBefore(blk, o.check, b.AllocateInstruction().AsIcmp(o.lenV, end, IntegerCmpCondUnsignedLessThan))
					o.ceil = ceil
				}
				blk.removeInstruction(cur)
			case cur.sideEffect() != sideEffectNone:
				opens = opens[:0]
			}
			cur = next
		}
	}
}

// insertBefore inserts instr, which returns one value, into blk right before at, and returns its value.
func (b *builder) insertBefore(blk *basicBlock, at, instr *Instruction) Value {
	t, _ := instructionReturnTypes[instr.opcode](b, instr)
	instr.rValue = b.allocateValue(t).setInstructionID(instr.id)
	instr.prev, instr.next = at.prev, at
	if at.prev != nil {
		at.prev.next = instr
	} else {
		blk.rootInstr = instr
	}
	at.prev = instr
	return instr.rValue
}

// memoryBoundsCheckParts is memoryBoundsCheckData with the zero-extended address and the memory length it
// compares.
func memoryBoundsCheckParts(b *builder, instr *Instruction) (base ValueID, memLen memoryID, ceil uint64, ext, lenV Value, ok bool) {
	if !isBoundsCheck(instr) {
		return
	}
	return memoryBoundsConditionParts(b, instr.v2)
}

// memoryBoundsConditionParts is memoryBoundsCheckParts of a check's condition.
func memoryBoundsConditionParts(b *builder, condition Value) (base ValueID, memLen memoryID, ceil uint64, ext, lenV Value, ok bool) {
	cmp := b.InstructionOfValue(b.resolveAlias(condition))
	if cmp == nil || cmp.opcode != OpcodeIcmp {
		return
	}
	lenOperand, end, cond := cmp.IcmpData()
	if cond == IntegerCmpCondUnsignedGreaterThan {
		// The form for an address with no offset: `zext(base) > memLen - ceil`.
		sub := b.InstructionOfValue(b.resolveAlias(end))
		if sub == nil || sub.opcode != OpcodeIsub {
			return
		}
		memLenV, k := sub.Arg2()
		constant := b.InstructionOfValue(b.resolveAlias(k))
		extend := b.InstructionOfValue(b.resolveAlias(lenOperand))
		if constant == nil || !constant.Constant() || extend == nil || extend.opcode != OpcodeUExtend {
			return
		}
		if from, to, _ := extend.ExtendData(); from != 32 || to != 64 {
			return
		}
		return b.addressBase(extend.Arg()), b.memoryOf(memLenV), uint64(constant.ConstantVal()), lenOperand, memLenV, true
	}
	if cond != IntegerCmpCondUnsignedLessThan {
		return
	}
	add := b.InstructionOfValue(b.resolveAlias(end))
	if add == nil || add.opcode != OpcodeIadd {
		return
	}
	x, y := add.Arg2()
	var extended Value
	if constant := b.InstructionOfValue(b.resolveAlias(y)); constant != nil && constant.Constant() {
		extended, ceil = x, uint64(constant.ConstantVal())
	} else if constant := b.InstructionOfValue(b.resolveAlias(x)); constant != nil && constant.Constant() {
		extended, ceil = y, uint64(constant.ConstantVal())
	} else {
		return
	}
	extend := b.InstructionOfValue(b.resolveAlias(extended))
	if extend == nil || extend.opcode != OpcodeUExtend {
		return
	}
	from, to, _ := extend.ExtendData()
	if from != 32 || to != 64 {
		return
	}
	return b.addressBase(extend.Arg()), b.memoryOf(lenOperand), ceil, extended, lenOperand, true
}

// memoryID identifies the memory a bounds check compares an address against the length of.
type memoryID struct {
	root      ValueID
	off, off2 uint32
	depth     uint8
}

// memoryOf identifies the memory memLen is the length of: where it is loaded from the module context,
// directly or through the memory's instance, the place it is loaded from, which every reload shares. A
// memory never shrinks, so a bound proven against one load of its length holds against any later one.
// Distinct memories are at distinct places, so a bound of one never stands for another.
//
// A length that a loop or a join takes as a block parameter, as where a call made the function load it
// again, is that memory's too where every value the parameter takes is: see memoryOfParam.
func (b *builder) memoryOf(memLen Value) memoryID {
	memLen = b.resolveAlias(memLen)
	l := b.InstructionOfValue(memLen)
	if l == nil {
		return b.memoryOfParam(memLen)
	}
	if l.opcode != OpcodeLoad || !l.contextLoad {
		return memoryID{root: memLen.ID()}
	}
	ptr := b.resolveAlias(l.v)
	if p := b.InstructionOfValue(ptr); p != nil && p.opcode == OpcodeLoad && p.contextLoad {
		return memoryID{root: b.resolveAlias(p.v).ID(), off: uint32(p.u1), off2: uint32(l.u1), depth: 2}
	}
	return memoryID{root: ptr.ID(), off: uint32(l.u1), depth: 1}
}

// memoryOfParam is memoryOf for p, a parameter of a block: the memory every value of p's web is the length
// of, the web being the values a parameter takes and the parameter, as in passLimitBoundsChecksOpt. The
// frontend has a length loaded again after whatever may grow the memory, so each of them is the length
// when it is compared.
func (b *builder) memoryOfParam(p Value) memoryID {
	s := &b.memoryWebs
	if !s.built {
		s.built = true
		s.web = resetWeb(s.web, int(b.nextValueID))
		clear(s.memories)
		for _, blk := range b.reversePostOrderedBasicBlocks {
			for i, param := range blk.params.View() {
				if param.Type() != TypeI64 {
					continue
				}
				for _, pred := range blk.preds {
					s.union(param.ID(), b.resolveAlias(pred.branch.vs.View()[i]).ID())
				}
			}
		}
		for _, blk := range b.reversePostOrderedBasicBlocks {
			for i, param := range blk.params.View() {
				if param.Type() != TypeI64 {
					continue
				}
				root := s.find(param.ID())
				// A function's parameter is no length.
				m, known := s.memories[root]
				if blk.EntryBlock() {
					m, known = memoryID{}, true
				}
				for _, pred := range blk.preds {
					arg := b.resolveAlias(pred.branch.vs.View()[i])
					def := b.InstructionOfValue(arg)
					if def == nil {
						continue
					}
					if of := b.memoryOf(arg); !known {
						m, known = of, true
					} else if of != m {
						m = memoryID{}
					}
				}
				if known {
					if s.memories == nil {
						s.memories = map[ValueID]memoryID{}
					}
					s.memories[root] = m
				}
			}
		}
	}
	if int(p.ID()) < len(s.web) {
		if m := s.memories[s.find(p.ID())]; m.depth != 0 {
			return m
		}
	}
	return memoryID{root: p.ID()}
}

// memoryWebs is memoryOfParam's: the webs of the function's 64-bit block parameters, and the memory each
// web's values are the length of, by the value standing for the web, with no depth where they are not
// one's.
type memoryWebs struct {
	built    bool
	web      []ValueID
	memories map[ValueID]memoryID
}

func (s *memoryWebs) find(v ValueID) ValueID {
	for s.web[v] != v {
		s.web[v] = s.web[s.web[v]]
		v = s.web[v]
	}
	return v
}

func (s *memoryWebs) union(a, b ValueID) {
	if a, b = s.find(a), s.find(b); a != b {
		s.web[a] = b
	}
}

// addressBase is what identifies the 32-bit address addr in a bounds check: the 64-bit value it wraps,
// where it is a wrap, since every block wrapping a value has a wrap of its own.
func (b *builder) addressBase(addr Value) ValueID {
	addr = b.resolveAlias(addr)
	if def := b.InstructionOfValue(addr); def != nil && def.opcode == OpcodeIreduce {
		return b.resolveAlias(def.v).ID()
	}
	return addr.ID()
}

func (b *builder) hasDominatingMemoryBound(blk *basicBlock, base ValueID, memLen memoryID, ceil uint64) bool {
	for {
		for i := b.dominatedMemoryBoundHeads[blk.id]; i >= 0; i = b.dominatedMemoryBounds[i].next {
			bound := &b.dominatedMemoryBounds[i]
			if bound.base == base && bound.memLen == memLen && bound.ceil >= ceil {
				return true
			}
		}
		idom := b.dominators[blk.id]
		if idom == blk {
			return false
		}
		blk = idom
	}
}

// boundedByDominator reports whether a check dominating blk shows the 32-bit address addr in bounds for
// ceil bytes: a check of addr itself or, where addr is x + y for a y of at most m, one of x for ceil + m.
// That one found zext(x) + m + ceil within the memory, which is at most 2^32 bytes, so the add did not
// wrap. A check of a struct's pointer for the struct's size then covers each element of a table in it
// read at an index masked to the table's.
func (b *builder) boundedByDominator(blk *basicBlock, addr Value, memLen memoryID, ceil uint64, depth int) bool {
	if b.hasDominatingMemoryBound(blk, b.addressBase(addr), memLen, ceil) {
		return true
	}
	addr = b.resolveAlias(addr)
	if def := b.InstructionOfValue(addr); def != nil && def.opcode == OpcodeIreduce {
		addr = b.resolveAlias(def.v)
	}
	add := b.InstructionOfValue(addr)
	if depth == 0 || add == nil || add.opcode != OpcodeIadd {
		return false
	}
	for _, xy := range [2][2]Value{{add.v, add.v2}, {add.v2, add.v}} {
		if m := b.upperBound(xy[1], 0); m <= math.MaxUint32 && b.boundedByDominator(blk, xy[0], memLen, ceil+m, depth-1) {
			return true
		}
	}
	return false
}

// upperBound returns a bound, inclusive, on v as an unsigned integer of its type, from the shape of what
// computes it: all ones where it knows none better.
func (b *builder) upperBound(v Value, depth int) uint64 {
	v = b.resolveAlias(v)
	all := ^uint64(0) >> (64 - v.Type().Bits())
	def := b.InstructionOfValue(v)
	if def == nil || depth > 4 {
		return all
	}
	switch def.opcode {
	case OpcodeIconst:
		return def.ConstantVal() & all
	case OpcodeBand:
		return min(b.upperBound(def.v, depth+1), b.upperBound(def.v2, depth+1))
	case OpcodeUshr:
		if k := b.InstructionOfValue(b.resolveAlias(def.v2)); k != nil && k.opcode == OpcodeIconst {
			return b.upperBound(def.v, depth+1) >> (k.ConstantVal() & uint64(v.Type().Bits()-1))
		}
	case OpcodeIadd:
		if sum, carry := bits.Add64(b.upperBound(def.v, depth+1), b.upperBound(def.v2, depth+1), 0); carry == 0 && sum <= all {
			return sum
		}
	case OpcodeUExtend:
		from, _, _ := def.ExtendData()
		return min(b.upperBound(def.v, depth+1), ^uint64(0)>>(64-from))
	case OpcodeIreduce:
		return min(b.upperBound(def.v, depth+1), all)
	case OpcodeUload8:
		return math.MaxUint8
	case OpcodeUload16:
		return math.MaxUint16
	case OpcodeUload32:
		return math.MaxUint32
	}
	return all
}

func (b *builder) recordDominatingMemoryBound(blk *basicBlock, base ValueID, memLen memoryID, ceil uint64) {
	head := b.dominatedMemoryBoundHeads[blk.id]
	for i := head; i >= 0; i = b.dominatedMemoryBounds[i].next {
		bound := &b.dominatedMemoryBounds[i]
		if bound.base == base && bound.memLen == memLen {
			bound.ceil = max(bound.ceil, ceil)
			return
		}
	}
	b.dominatedMemoryBounds = append(b.dominatedMemoryBounds,
		dominatedMemoryBound{base: base, memLen: memLen, ceil: ceil, next: head})
	b.dominatedMemoryBoundHeads[blk.id] = len(b.dominatedMemoryBounds) - 1
}

func (b *builder) runBlockLayoutPass() {
	if !b.donePreBlockLayoutPasses {
		panic("runBlockLayoutPass must be called after all pre passes are done")
	}
	passLayoutBlocks(b)
	b.doneBlockLayout = true
}

// runPostBlockLayoutPasses runs the post block layout passes. After this point, CFG is somewhat stable,
// but still can be modified before finalizing passes. At this point, critical edges are split by passLayoutBlocks.
func (b *builder) runPostBlockLayoutPasses() {
	if !b.doneBlockLayout {
		panic("runPostBlockLayoutPasses must be called after block layout pass is done")
	}
	// TODO: Do more. e.g. tail duplication, loop unrolling, etc.

	b.donePostBlockLayoutPasses = true
}

// runFinalizingPasses runs the finalizing passes. After this point, CFG should not be modified.
func (b *builder) runFinalizingPasses() {
	if !b.donePostBlockLayoutPasses {
		panic("runFinalizingPasses must be called after post block layout passes are done")
	}
	// Critical edges are split, so we fix the loop nesting forest.
	passBuildLoopNestingForest(b)
	passBuildDominatorTree(b)
	// Now that we know the final placement of the blocks, we can explicitly mark the fallthrough jumps.
	b.markFallthroughJumps()
}

// passDeadBlockEliminationOpt searches the unreachable blocks, and sets the basicBlock.invalid flag true if so.
func passDeadBlockEliminationOpt(b *builder) {
	entryBlk := b.entryBlk()
	b.blkStack = append(b.blkStack, entryBlk)
	for len(b.blkStack) > 0 {
		reachableBlk := b.blkStack[len(b.blkStack)-1]
		b.blkStack = b.blkStack[:len(b.blkStack)-1]
		reachableBlk.visited = 1

		if !reachableBlk.sealed && !reachableBlk.ReturnBlock() {
			panic(fmt.Sprintf("%s is not sealed", reachableBlk))
		}

		if nativeapi.SSAValidationEnabled {
			reachableBlk.validate(b)
		}

		for _, succ := range reachableBlk.success {
			if succ.visited == 1 {
				continue
			}
			b.blkStack = append(b.blkStack, succ)
		}
	}

	dead := false
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		if blk.visited != 1 {
			blk.invalid, dead = true, true
		}
		blk.visited = 0
	}
	// An unreachable block can still branch to a reachable one, as the start of an OSR entry's function
	// does (see frontend.Compiler.SetOSRLoop): the edge goes with it.
	if dead {
		for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
			if !blk.invalid {
				blk.preds = slices.DeleteFunc(blk.preds, func(p basicBlockPredecessorInfo) bool { return p.blk.invalid })
			}
		}
	}
}

// passRemoveElidedPreemptChecks takes the preemption checks the frontend elided
// (see Instruction.ElidePreemptCheck) out of the function, with the branches to
// their slow blocks: an elided check compiles to nothing, but its slow path, which
// makes a call, would still cost the code around it in registers and spills. A
// slow block left without predecessors goes too, along with its edges, before
// passDeadBlockEliminationOpt sees it.
func passRemoveElidedPreemptChecks(b *builder) {
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		br := blk.currentInstr // a conditional branch ends its block, or comes right before the jump that does
		if br != nil && br.opcode == OpcodeJump {
			br = br.prev
		}
		if br == nil || br.opcode != OpcodeBrnz {
			continue
		}
		check := b.InstructionOfValue(br.v)
		if check == nil || check.opcode != OpcodePreemptRequested {
			continue
		}
		if _, _, elided := check.PreemptCheckData(); !elided {
			continue
		}
		blk.removeInstruction(check)
		blk.removeInstruction(br)
		slow := b.basicBlock(BasicBlockID(br.rValue))
		removeEdge(blk, slow, br)
		detachDead(slow)
	}
}

// removeEdge removes the edge from pred to succ that branch makes.
func removeEdge(pred, succ *basicBlock, branch *Instruction) {
	for i := range succ.preds {
		if succ.preds[i].branch == branch {
			succ.preds = append(succ.preds[:i], succ.preds[i+1:]...)
			break
		}
	}
	for i, s := range pred.success {
		if s == succ {
			pred.success = append(pred.success[:i], pred.success[i+1:]...)
			break
		}
	}
}

// passRedundantPhiEliminationOpt eliminates the redundant PHIs (in our terminology, parameters of a block).
// This requires the reverse post-order traversal to be calculated before calling this function,
// hence passCalculateImmediateDominators must be called before this.
func passRedundantPhiEliminationOpt(b *builder) {
	redundantParams := b.redundantParams[:0] // reuse the slice from previous iterations.

	// TODO: this might be costly for large programs, but at least, as far as I did the experiment, it's almost the
	//  same as the single iteration version in terms of the overall compilation time. That *might be* mostly thanks to the fact
	//  that removing many PHIs results in the reduction of the total instructions, not because of this indefinite iteration is
	//  relatively small. For example, sqlite speedtest binary results in the large number of redundant PHIs,
	//  the maximum number of iteration was 22, which seems to be acceptable but not that small either since the
	//  complexity here is O(BlockNum * Iterations) at the worst case where BlockNum might be the order of thousands.
	//  -- Note --
	// 	Currently, each iteration can run in any order of blocks, but it empirically converges quickly in practice when
	// 	running on the reverse post-order. It might be possible to optimize this further by using the dominator tree.
	for {
		changed := false
		_ = b.blockIteratorReversePostOrderBegin() // skip entry block!
		// Below, we intentionally use the named iteration variable name, as this comes with inevitable nested for loops!
		for blk := b.blockIteratorReversePostOrderNext(); blk != nil; blk = b.blockIteratorReversePostOrderNext() {
			params := blk.params.View()
			paramNum := len(params)
			if paramNum == 0 {
				continue
			}

			// Resolve the alias in the arguments so that we could use the previous iteration's
			// result. Once per predecessor: this resolves the branch's whole argument vector,
			// which is the same vector every parameter below reads.
			for predIndex := range blk.preds {
				b.resolveArgumentAlias(blk.preds[predIndex].branch)
			}

			for paramIndex := 0; paramIndex < paramNum; paramIndex++ {
				phiValue := params[paramIndex]
				redundant := true

				nonSelfReferencingValue := ValueInvalid
				for predIndex := range blk.preds {
					pred := blk.preds[predIndex].branch.vs.View()[paramIndex]
					if pred == phiValue {
						// This is self-referencing: PHI from the same PHI.
						continue
					}

					if !nonSelfReferencingValue.Valid() {
						nonSelfReferencingValue = pred
						continue
					}

					if nonSelfReferencingValue != pred {
						redundant = false
						break
					}
				}

				if !nonSelfReferencingValue.Valid() {
					// This shouldn't happen, and must be a bug in builder.go.
					panic("BUG: params added but only self-referencing")
				}

				if redundant {
					redundantParams = append(redundantParams, redundantParam{
						index: paramIndex, uniqueValue: nonSelfReferencingValue,
					})
				}
			}

			if len(redundantParams) == 0 {
				continue
			}
			changed = true

			// Remove the redundant PHIs from the argument list of branching instructions.
			for predIndex := range blk.preds {
				redundantParamsCur, predParamCur := 0, 0
				predBlk := blk.preds[predIndex]
				branchInst := predBlk.branch
				view := branchInst.vs.View()
				for argIndex, value := range view {
					if len(redundantParams) == redundantParamsCur ||
						redundantParams[redundantParamsCur].index != argIndex {
						view[predParamCur] = value
						predParamCur++
					} else {
						redundantParamsCur++
					}
				}
				branchInst.vs.Cut(predParamCur)
			}

			// Still need to have the definition of the value of the PHI (previously as the parameter).
			for i := range redundantParams {
				redundantValue := &redundantParams[i]
				phiValue := params[redundantValue.index]
				// Create an alias in this block from the only phi argument to the phi value.
				b.alias(phiValue, redundantValue.uniqueValue)
			}

			// Finally, Remove the param from the blk.
			paramsCur, redundantParamsCur := 0, 0
			for paramIndex := 0; paramIndex < paramNum; paramIndex++ {
				param := params[paramIndex]
				if len(redundantParams) == redundantParamsCur || redundantParams[redundantParamsCur].index != paramIndex {
					params[paramsCur] = param
					paramsCur++
				} else {
					redundantParamsCur++
				}
			}
			blk.params.Cut(paramsCur)

			// Clears the map for the next iteration.
			redundantParams = redundantParams[:0]
		}

		if !changed {
			break
		}
	}

	// Reuse the slice for the future passes.
	b.redundantParams = redundantParams
}

// dceParam is, in passDeadCodeEliminationOpt, what it knows of a Value that is the parameter of a block
// other than the entry: which block, which parameter, and whether a live instruction needs it.
type dceParam struct {
	blk   *basicBlock
	index int32
	live  bool
}

// passDeadCodeEliminationOpt traverses all the instructions, and calculates the reference count of each Value, and
// eliminates all the unnecessary instructions whose ref count is zero. A block parameter goes too, with
// what each predecessor passes it, unless a live instruction uses it other than to pass it on to a
// parameter that goes: a loop's parameter that only its exits read, say, if none of them does.
// The results are stored at builder.valueRefCounts. This also assigns a InstructionGroupID to each Instruction
// during the process. This is the last SSA-level optimization pass and after this,
// the SSA function is ready to be used by backends.
//
// TODO: the algorithm here might not be efficient. Get back to this later.
func passDeadCodeEliminationOpt(b *builder) {
	nvid := int(b.nextValueID)
	if nvid >= len(b.valuesInfo) {
		l := nvid - len(b.valuesInfo) + 1
		b.valuesInfo = append(b.valuesInfo, make([]ValueInfo, l)...)
		view := b.valuesInfo[len(b.valuesInfo)-l:]
		for i := range view {
			view[i].alias = ValueInvalid
		}
	}

	params := b.dceParams
	if cap(params) < nvid {
		params = make([]dceParam, nvid)
	} else {
		params = params[:nvid]
		clear(params)
	}
	entry := b.entryBlk()
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		if blk == entry {
			continue
		}
		for i, p := range blk.params.View() {
			params[p.ID()] = dceParam{blk: blk, index: int32(i)}
		}
	}
	liveParams := b.dceLiveParams[:0]

	// First, we gather all the instructions with side effects.
	liveInstructions := b.instStack[:0]
	// During the process, we will assign InstructionGroupID to each instruction, which is not
	// relevant to dead code elimination, but we need in the backend.
	var gid InstructionGroupID
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			cur.gid = gid
			switch cur.sideEffect() {
			case sideEffectTraps:
				// The trappable should always be alive.
				liveInstructions = append(liveInstructions, cur)
			case sideEffectStrict:
				liveInstructions = append(liveInstructions, cur)
				// The strict side effect should create different instruction groups.
				gid++
			}
		}
	}

	// use has whatever defines v live: its instruction, or, for a parameter, what each predecessor
	// passes it.
	use := func(v Value) {
		if producingInst := b.InstructionOfValue(v); producingInst != nil {
			liveInstructions = append(liveInstructions, producingInst)
		} else if p := &params[v.ID()]; p.blk != nil && !p.live {
			p.live = true
			liveParams = append(liveParams, v)
		}
	}

	// Find all the instructions referenced by live instructions transitively.
	for len(liveInstructions) > 0 || len(liveParams) > 0 {
		if tail := len(liveParams) - 1; tail >= 0 {
			p := params[liveParams[tail].ID()]
			liveParams = liveParams[:tail]
			for _, pred := range p.blk.preds {
				b.resolveArgumentAlias(pred.branch)
				use(pred.branch.vs.View()[p.index])
			}
			continue
		}
		tail := len(liveInstructions) - 1
		live := liveInstructions[tail]
		liveInstructions = liveInstructions[:tail]
		if live.live {
			// If it's already marked alive, this is referenced multiple times,
			// so we can skip it.
			continue
		}
		live.live = true

		// Before we walk, we need to resolve the alias first.
		b.resolveArgumentAlias(live)

		v1, v2, v3, vs := live.Args()
		if v1.Valid() {
			use(v1)
		}
		if v2.Valid() {
			use(v2)
		}
		if v3.Valid() {
			use(v3)
		}
		// A branch's arguments are its target's parameters': each is needed once its parameter is. The
		// return block's are the function's results.
		switch live.opcode {
		case OpcodeJump, OpcodeBrz, OpcodeBrnz:
			if BasicBlockID(live.rValue) != basicBlockIDReturnBlock {
				break
			}
			fallthrough
		default:
			for _, v := range vs {
				use(v)
			}
		}
	}

	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		if blk == entry {
			continue
		}
		ps := blk.params.View()
		n := 0
		for _, p := range ps {
			if params[p.ID()].live {
				n++
			}
		}
		if n == len(ps) {
			continue
		}
		for _, pred := range blk.preds {
			args := pred.branch.vs.View()
			k := 0
			for i, a := range args {
				if params[ps[i].ID()].live {
					args[k] = a
					k++
				}
			}
			pred.branch.vs.Cut(k)
		}
		k := 0
		for _, p := range ps {
			if params[p.ID()].live {
				ps[k] = p
				k++
			}
		}
		blk.params.Cut(k)
	}
	b.dceParams, b.dceLiveParams = params, liveParams

	// Now that all the live instructions are flagged as live=true, we eliminate all dead instructions.
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if !cur.live {
				// Remove the instruction from the list.
				if prev := cur.prev; prev != nil {
					prev.next = cur.next
				} else {
					blk.rootInstr = cur.next
				}
				if next := cur.next; next != nil {
					next.prev = cur.prev
				}
				continue
			}

			// If the value alive, we can be sure that arguments are used definitely.
			// Hence, we can increment the value reference counts.
			v1, v2, v3, vs := cur.Args()
			if v1.Valid() {
				b.incRefCount(v1.ID(), cur)
			}
			if v2.Valid() {
				b.incRefCount(v2.ID(), cur)
			}
			if v3.Valid() {
				b.incRefCount(v3.ID(), cur)
			}
			for _, v := range vs {
				b.incRefCount(v.ID(), cur)
			}
		}
	}

	b.instStack = liveInstructions // we reuse the stack for the next iteration.
}

func (b *builder) incRefCount(id ValueID, from *Instruction) {
	if nativeapi.SSALoggingEnabled {
		fmt.Printf("v%d referenced from %v\n", id, from.Format(b))
	}
	info := &b.valuesInfo[id]
	info.RefCount++
}

// passSortSuccessors sorts the successors of each block in the natural program order.
func passSortSuccessors(b *builder) {
	for i := 0; i < b.basicBlocksPool.Allocated(); i++ {
		blk := b.basicBlocksPool.View(i)
		if len(blk.success) > 1 { // Two thirds of the blocks have zero or one successor.
			sortBlocks(blk.success)
		}
	}
}
