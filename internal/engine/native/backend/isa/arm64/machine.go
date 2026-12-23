package arm64

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

type (
	// machine implements backend.Machine.
	machine struct {
		compiler backend.Compiler
		// paramBlocks is the block each block parameter belongs to, indexed by value ID, and zextVisiting
		// zeroExtendedParam's scratch.
		paramBlocks  []ssa.BasicBlock
		zextVisiting []ssa.Value
		currentABI   *backend.FunctionABI
		instrPool    nativeapi.Pool[instruction]
		// labelPositionPool is the pool of labelPosition. The id is the label where
		// if the label is less than the maxSSABlockID, it's the ssa.BasicBlockID.
		labelPositionPool nativeapi.IDedPool[labelPosition]

		// nextLabel is the next label to be allocated. The first free label comes after maxSSABlockID
		// so that we can have an identical label for the SSA block ID, which is useful for debugging.
		nextLabel label
		// rootInstr is the first instruction of the function.
		rootInstr *instruction
		// currentLabelPos is the currently-compiled ssa.BasicBlock's labelPosition.
		currentLabelPos *labelPosition
		// orderedSSABlockLabelPos is the ordered list of labelPosition in the generated code for each ssa.BasicBlock.
		orderedSSABlockLabelPos []*labelPosition
		// blockOffsets is what CompiledBlockOffsets returns.
		blockOffsets []backend.CompiledBlockOffset
		// entryABI is the ABI of the entry preamble being compiled.
		entryABI backend.FunctionABI
		// returnLabelPos is the labelPosition for the return block.
		returnLabelPos labelPosition
		// perBlockHead and perBlockEnd are the head and tail of the instruction list per currently-compiled ssa.BasicBlock.
		perBlockHead, perBlockEnd *instruction
		// pendingInstructions are the instructions which are not yet emitted into the instruction list.
		pendingInstructions []*instruction
		// maxSSABlockID is the maximum ssa.BasicBlockID in the current function.
		maxSSABlockID label

		regAlloc   regalloc.Allocator[*instruction, *labelPosition, *regAllocFn]
		regAllocFn regAllocFn

		amodePool nativeapi.Pool[addressMode]

		// addendsWorkQueue is used during address lowering, defined here for reuse.
		addendsWorkQueue nativeapi.Queue[ssa.Value]
		addends32        nativeapi.Queue[addend32]
		// addends64 is used during address lowering, defined here for reuse.
		addends64 nativeapi.Queue[regalloc.VReg]
		// shiftedIndex holds an `index << log2(size)` folded into the scaled index of an
		// addressMode (base + index<<n). ext==extendOpUXTX means a 64-bit index (RegScaled);
		// ext==UXTW/SXTW means a 32-bit index sign/zero-extended then scaled (RegScaledExtended).
		shiftedIndex           addend32
		shiftedIndexSet        bool
		unresolvedAddressModes []*instruction

		// condBrRelocs holds the conditional branches which need offset relocation.
		condBrRelocs []condBrReloc

		// threadTargets is threadJumps' scratch.
		threadTargets []label
		// threadJumpsBuf is threadJumps' scratch.
		threadJumpsBuf, threadCondJumpsBuf []*instruction
		threadReferenced                   []bool
		// jmpTableTargets holds the labels of the jump table targets.
		jmpTableTargets [][]uint32
		// jmpTableTargetNext is the index to the jmpTableTargets slice to be used for the next jump table.
		jmpTableTargetsNext int

		// trapIslands are this function's shared conditional-trap exit
		// sequences, one per exit code, emitted once after register
		// allocation (see lowerExitIfTrueWithCodeShared and emitTrapIslands).
		trapIslands []trapIsland

		// preemptIslands are the out-of-line halves of masked preemption checks,
		// emitted after register allocation (see emitPreemptIslands).
		preemptIslands []preemptIsland

		// fpConstPool is this function's deduplicated pool of high-entropy
		// FP/SIMD constants, materialized once after the function body (see
		// emitFpConstPool). Each entry is loaded via a PC-relative ldr-literal
		// (loadFpuConstPooled) that shares one copy across identical loads,
		// instead of the inline ldr+branch-over-literal form.
		fpConstPool []fpConst
		// fpConstPoolRelocs gathers the pooled loads whose ±1MB range must be
		// checked in resolveRelativeAddresses; reused across rerun iterations.
		fpConstPoolRelocs []fpConstPoolReloc

		// spillSlotSize is the size of the stack slot in bytes used for spilling registers.
		// During the execution of the function, the stack looks like:
		//
		//
		//            (high address)
		//          +-----------------+
		//          |     .......     |
		//          |      ret Y      |
		//          |     .......     |
		//          |      ret 0      |
		//          |      arg X      |
		//          |     .......     |
		//          |      arg 1      |
		//          |      arg 0      |
		//          |      xxxxx      |
		//          |   ReturnAddress |
		//          +-----------------+   <<-|
		//          |   ...........   |      |
		//          |   spill slot M  |      | <--- spillSlotSize
		//          |   ............  |      |
		//          |   spill slot 2  |      |
		//          |   spill slot 1  |   <<-+
		//          |   clobbered N   |
		//          |   ...........   |
		//          |   clobbered 1   |
		//          |   clobbered 0   |
		//   SP---> +-----------------+
		//             (low address)
		//
		// and it represents the size of the space between FP and the first spilled slot. This must be a multiple of 16.
		// Also note that this is only known after register allocation.
		spillSlotSize int64
		spillSlots    map[regalloc.VRegID]int64 // regalloc.VRegID to offset.
		// spillSlotOwners maps a value spilling to another's slot to that other, which may spill to a
		// third's; see ShareSpillSlot.
		spillSlotOwners map[regalloc.VRegID]regalloc.VRegID
		// remat holds the bits of each constant LICM pinned, by its VReg: spilling one stores
		// nothing and reloading it loads the constant again. See insertReloadRegisterAt.
		remat map[regalloc.VRegID]uint64
		// deadRegs is deadAfter's scratch.
		deadRegs []regalloc.VReg
		// clobberedRegs holds real-register backed VRegs saved at the function prologue, and restored at the epilogue.
		clobberedRegs []regalloc.VReg
		// clobberSlots is clobberedRegSlots' scratch.
		clobberSlots []registerSaveRestoreSlot

		maxRequiredStackSizeForCalls int64
		stackBoundsCheckDisabled     bool
		// hasEHContext is set (via SetHasEHContext) for functions containing
		// a try_table with catch clauses. When true, RegAlloc reserves the
		// first ehCtxReservedSlotSize bytes of the spill-slot region for the
		// execCtx/moduleCtx slots and setupPrologue stores x0/x1 there. See
		// backend.Machine.EhCtxSlotOffsets. P3.0 groundwork; nothing reads
		// the slots yet.
		hasEHContext bool
		// ctxPinned is set by PinContext: see execCtxArgVReg.
		ctxPinned bool

		regAllocStarted bool

		// onePass is Compile's state, kept to reuse its slices.
		onePass onePass
		// hasVecMaps is set once the function being compiled has a vecMap for expandVecMaps to expand.
		hasVecMaps bool
	}

	addend32 struct {
		r   regalloc.VReg
		ext extendOp
	}

	condBrReloc struct {
		cbr *instruction
		// currentLabelPos is the labelPosition within which condBr is defined.
		currentLabelPos *labelPosition
		offset          int64
	}

	// trapIsland is a shared per-function exit sequence for conditional traps
	// with the given exit code, reachable via the label.
	trapIsland struct {
		code nativeapi.ExitCode
		l    label
		// src is where in the wasm binary the one trap the island serves is, for an island of its own:
		// see newTrapIsland.
		src ssa.SourceOffset
	}
	// fpConst is one deduplicated entry in the per-function FP/SIMD literal pool.
	fpConst struct {
		lo, hi uint64
		width  byte // 32, 64 or 128
		l      label
	}
	// fpConstPoolReloc is a pooled load whose ldr-literal offset needs range
	// checking / resolution against its pool slot.
	fpConstPoolReloc struct {
		ldr    *instruction
		offset int64 // byte offset of the ldr from the function start.
	}
)

type (
	// label represents a position in the generated code which is either
	// a real instruction or the constant InstructionPool (e.g. jump tables).
	//
	// This is exactly the same as the traditional "label" in assembly code.
	label uint32

	// labelPosition represents the regions of the generated code which the label represents.
	// This implements regalloc.Block.
	labelPosition struct {
		// sb is not nil if this corresponds to a ssa.BasicBlock.
		sb ssa.BasicBlock
		// cur is used to walk through the instructions in the block during the register allocation.
		cur,
		// begin and end are the first and last instructions of the block.
		begin, end *instruction
		// binaryOffset is the offset in the binary where the label is located.
		binaryOffset int64
	}
)

const (
	labelReturn  label = math.MaxUint32
	labelInvalid       = labelReturn - 1
)

// String implements backend.Machine.
func (l label) String() string {
	return fmt.Sprintf("L%d", l)
}

func resetLabelPosition(l *labelPosition) {
	*l = labelPosition{}
}

// NewBackend returns a new backend for arm64.
func NewBackend() backend.Machine {
	m := &machine{
		spillSlots:        make(map[regalloc.VRegID]int64),
		spillSlotOwners:   make(map[regalloc.VRegID]regalloc.VRegID),
		remat:             map[regalloc.VRegID]uint64{},
		regAlloc:          regalloc.NewAllocator[*instruction, *labelPosition, *regAllocFn](regInfo),
		amodePool:         nativeapi.NewPool[addressMode](resetAddressMode),
		instrPool:         nativeapi.NewPool[instruction](resetInstruction),
		labelPositionPool: nativeapi.NewIDedPool[labelPosition](resetLabelPosition),
	}
	m.regAllocFn.m = m
	return m
}

func ssaBlockLabel(sb ssa.BasicBlock) label {
	if sb.ReturnBlock() {
		return labelReturn
	}
	return label(sb.ID())
}

// getOrAllocateSSABlockLabelPosition returns the labelPosition for the given basic block.
func (m *machine) getOrAllocateSSABlockLabelPosition(sb ssa.BasicBlock) *labelPosition {
	if sb.ReturnBlock() {
		m.returnLabelPos.sb = sb
		return &m.returnLabelPos
	}

	l := ssaBlockLabel(sb)
	pos := m.labelPositionPool.GetOrAllocate(int(l))
	pos.sb = sb
	return pos
}

// LinkAdjacentBlocks implements backend.Machine.
func (m *machine) LinkAdjacentBlocks(prev, next ssa.BasicBlock) {
	prevPos, nextPos := m.getOrAllocateSSABlockLabelPosition(prev), m.getOrAllocateSSABlockLabelPosition(next)
	prevPos.end.next = nextPos.begin
}

// StartBlock implements backend.Machine.
func (m *machine) StartBlock(blk ssa.BasicBlock) {
	m.aliasZeroExtended32(blk)
	m.currentLabelPos = m.getOrAllocateSSABlockLabelPosition(blk)
	labelPos := m.currentLabelPos
	end := m.allocateNop()
	m.perBlockHead, m.perBlockEnd = end, end
	labelPos.begin, labelPos.end = end, end
	m.orderedSSABlockLabelPos = append(m.orderedSSABlockLabelPos, labelPos)
}

// EndBlock implements ExecutableContext.
func (m *machine) EndBlock() {
	// Insert nop0 as the head of the block for convenience to simplify the logic of inserting instructions.
	m.insertAtPerBlockHead(m.allocateNop())

	m.currentLabelPos.begin = m.perBlockHead

	if m.currentLabelPos.sb.EntryBlock() {
		m.rootInstr = m.perBlockHead
	}
}

func (m *machine) insertAtPerBlockHead(i *instruction) {
	if m.perBlockHead == nil {
		m.perBlockHead = i
		m.perBlockEnd = i
		return
	}

	i.next = m.perBlockHead
	m.perBlockHead.prev = i
	m.perBlockHead = i
}

// FlushPendingInstructions implements backend.Machine.
func (m *machine) FlushPendingInstructions() {
	l := len(m.pendingInstructions)
	if l == 0 {
		return
	}
	for i := l - 1; i >= 0; i-- { // reverse because we lower instructions in reverse order.
		m.insertAtPerBlockHead(m.pendingInstructions[i])
	}
	m.pendingInstructions = m.pendingInstructions[:0]
}

// ehCtxReservedSlotSize is the number of bytes at the bottom of the
// spill-slot region reserved for the fixed execCtx/moduleCtx slots when
// the function has an EH context (see SetHasEHContext / EhCtxSlotOffsets).
// Two 8-byte words, already 16-byte aligned so it preserves the frame's
// 16-byte alignment invariant.
const ehCtxReservedSlotSize = 16

// SetHasEHContext implements backend.Machine.
func (m *machine) SetHasEHContext(v bool) { m.hasEHContext = v }

// EhCtxSlotOffsets implements backend.Machine.
//
// On arm64 spill-slot offsets are relative to SP but sit above the 16-byte
// frame-size slot (getVRegSpillSlotOffsetFromSP adds 16), so the two reserved
// words -- spill offsets 0 and 8 -- live at [SP+16] (execCtx) and [SP+24]
// (moduleCtx).
func (m *machine) EhCtxSlotOffsets() (execCtxOffset, moduleCtxOffset int64) {
	return 16, 24
}

// needsCtxSlot reports whether this function reserves the fixed exec-context slot at the bottom of the
// spill region: for the EH path, and for the shared conditional-trap islands of a function that does not
// pin the execution context, which reload it from there rather than have every trap site copy it to a
// register (see lowerExitIfTrueWithCodeShared and emitTrapIslands). Trap islands are created during
// lowering, so len(trapIslands) is final by RegAlloc.
func (m *machine) needsCtxSlot() bool {
	return m.hasEHContext || len(m.trapIslands) > 0 && !m.ctxPinned
}

// execCtxKept reports whether execCtxArgVReg holds the execution context throughout the function, which
// is known once registers are allocated: it does if the function pins it, or never writes it.
func (m *machine) execCtxKept() bool {
	if m.ctxPinned {
		return true
	}
	for _, r := range m.clobberedRegs {
		if r == execCtxArgVReg {
			return false
		}
	}
	return true
}

// RegAlloc implements backend.Machine Function.
func (m *machine) RegAlloc() {
	// Reserve the fixed execCtx/moduleCtx slots at the bottom of the
	// spill-slot region before the allocator hands out any of its own slots,
	// so the reserved offsets ([SP+16]/[SP+24]) are stable regardless of how
	// many spill slots this function ends up needing.
	if m.needsCtxSlot() {
		m.spillSlotSize = ehCtxReservedSlotSize
	}
	m.regAllocStarted = true
	if m.ctxPinned {
		m.regAlloc.Reserve(ctxRegs)
	} else {
		m.regAlloc.Reserve(0)
	}
	m.regAlloc.DoAllocation(&m.regAllocFn)
	// Now that we know the final spill slot size, we must align spillSlotSize to 16 bytes.
	m.spillSlotSize = (m.spillSlotSize + 15) &^ 15
}

// Reset implements backend.Machine.
func (m *machine) Reset() {
	clear(m.remat)
	m.clobberedRegs = m.clobberedRegs[:0]
	for key := range m.spillSlots {
		m.clobberedRegs = append(m.clobberedRegs, regalloc.VReg(key))
	}
	for _, key := range m.clobberedRegs {
		delete(m.spillSlots, regalloc.VRegID(key))
	}
	clear(m.spillSlotOwners)
	m.clobberedRegs = m.clobberedRegs[:0]
	m.regAllocStarted = false
	m.hasEHContext = false
	m.hasVecMaps = false
	m.ctxPinned = false
	m.regAlloc.Reset()
	m.spillSlotSize = 0
	m.unresolvedAddressModes = m.unresolvedAddressModes[:0]
	m.maxRequiredStackSizeForCalls = 0
	m.jmpTableTargetsNext = 0
	m.amodePool.Reset()
	m.instrPool.Reset()
	m.labelPositionPool.Reset()
	m.pendingInstructions = m.pendingInstructions[:0]
	m.perBlockHead, m.perBlockEnd, m.rootInstr = nil, nil, nil
	m.orderedSSABlockLabelPos = m.orderedSSABlockLabelPos[:0]
	m.trapIslands = m.trapIslands[:0]
	m.preemptIslands = m.preemptIslands[:0]
	m.fpConstPool = m.fpConstPool[:0]
	m.fpConstPoolRelocs = m.fpConstPoolRelocs[:0]
}

// getOrAddFpConst returns the label of the pool slot holding the width-bit
// constant (lo,hi), allocating (and deduplicating) it on first use. The slot
// itself is materialized by emitFpConstPool after register allocation.
func (m *machine) getOrAddFpConst(lo, hi uint64, width byte) label {
	for i := range m.fpConstPool {
		if c := &m.fpConstPool[i]; c.lo == lo && c.hi == hi && c.width == width {
			return c.l
		}
	}
	l := m.nextLabel
	m.nextLabel++
	m.fpConstPool = append(m.fpConstPool, fpConst{lo: lo, hi: hi, width: width, l: l})
	return l
}

// preemptIsland is the out-of-line half of a masked preemption check: at l, it
// reads g.stackguard0 and branches to slow if the runtime asked the goroutine to
// stop, and back to the loop otherwise. test is the masked test, and backInstr
// the label instruction that back names.
type preemptIsland struct {
	l, slow, back   label
	test, backInstr *instruction
}

// getOrCreateTrapIsland returns the label of this function's shared trap
// island for the given exit code, allocating it on first use. The island
// itself is materialized by emitTrapIslands after register allocation.
func (m *machine) getOrCreateTrapIsland(code nativeapi.ExitCode) label {
	for _, ti := range m.trapIslands {
		if ti.code == code && !ti.src.Valid() {
			return ti.l
		}
	}
	return m.newTrapIsland(code, ssa.SourceOffsetUnknown)
}

// newTrapIsland returns the label of a trap island for the given exit code of the one trap at src in the
// wasm binary, which a trap's source position then maps to, or of a shared one if src is not valid.
func (m *machine) newTrapIsland(code nativeapi.ExitCode, src ssa.SourceOffset) label {
	l := m.nextLabel
	m.nextLabel++
	m.trapIslands = append(m.trapIslands, trapIsland{code: code, l: l, src: src})
	return l
}

// StartLoweringFunction implements backend.Machine StartLoweringFunction.
func (m *machine) StartLoweringFunction(maxBlockID ssa.BasicBlockID) {
	m.maxSSABlockID = label(maxBlockID)
	m.nextLabel = label(maxBlockID) + 1
	clear(m.paramBlocks)
	m.paramBlocks = m.paramBlocks[:0]
	builder := m.compiler.SSABuilder()
	for blk := builder.BlockIteratorBegin(); blk != nil; blk = builder.BlockIteratorNext() {
		for i := range blk.Params() {
			id := int(blk.Param(i).ID())
			for len(m.paramBlocks) <= id {
				m.paramBlocks = append(m.paramBlocks, nil)
			}
			m.paramBlocks[id] = blk
		}
	}
}

// SetCurrentABI implements backend.Machine SetCurrentABI.
func (m *machine) SetCurrentABI(abi *backend.FunctionABI) {
	m.currentABI = abi
}

// DisableStackCheck implements backend.Machine DisableStackCheck.
func (m *machine) DisableStackCheck() {
	m.stackBoundsCheckDisabled = true
}

// SetCompiler implements backend.Machine.
func (m *machine) SetCompiler(ctx backend.Compiler) {
	m.compiler = ctx
	m.regAllocFn.ssaB = ctx.SSABuilder()
}

func (m *machine) insert(i *instruction) {
	m.pendingInstructions = append(m.pendingInstructions, i)
}

func (m *machine) insertBrTargetLabel() label {
	nop, l := m.allocateBrTarget()
	m.insert(nop)
	return l
}

func (m *machine) allocateBrTarget() (nop *instruction, l label) {
	l = m.nextLabel
	m.nextLabel++
	nop = m.allocateInstr()
	nop.asNop0WithLabel(l)
	pos := m.labelPositionPool.GetOrAllocate(int(l))
	pos.begin, pos.end = nop, nop
	return
}

// allocateInstr allocates an instruction.
func (m *machine) allocateInstr() *instruction {
	instr := m.instrPool.Allocate()
	if !m.regAllocStarted {
		instr.addedBeforeRegAlloc = true
	}
	return instr
}

func resetInstruction(i *instruction) {
	*i = instruction{}
}

func (m *machine) allocateNop() *instruction {
	instr := m.allocateInstr()
	instr.asNop0()
	return instr
}

func (m *machine) resolveAddressingMode(arg0offset, ret0offset int64, i *instruction) {
	amode := i.getAmode()
	switch amode.kind {
	case addressModeKindResultStackSpace:
		amode.imm += ret0offset
	case addressModeKindArgStackSpace:
		amode.imm += arg0offset
	default:
		panic("BUG")
	}

	var sizeInBits byte
	switch i.kind {
	case store8, uLoad8:
		sizeInBits = 8
	case store16, uLoad16:
		sizeInBits = 16
	case store32, fpuStore32, uLoad32, fpuLoad32:
		sizeInBits = 32
	case store64, fpuStore64, uLoad64, fpuLoad64:
		sizeInBits = 64
	case fpuStore128, fpuLoad128:
		sizeInBits = 128
	default:
		panic("BUG")
	}

	if offsetFitsInAddressModeKindRegUnsignedImm12(sizeInBits, amode.imm) {
		amode.kind = addressModeKindRegUnsignedImm12
	} else {
		// This case, we load the offset into the temporary register,
		// and then use it as the index register.
		newPrev := m.lowerConstantI64AndInsert(i.prev, tmpRegVReg, amode.imm)
		linkInstr(newPrev, i)
		*amode = addressMode{kind: addressModeKindRegReg, rn: amode.rn, rm: tmpRegVReg, extOp: extendOpUXTX /* indicates rm reg is 64-bit */}
	}
}

// resolveRelativeAddresses resolves the relative addresses before encoding.
func (m *machine) resolveRelativeAddresses(ctx context.Context) {
	if len(m.unresolvedAddressModes) > 0 {
		arg0offset, ret0offset := m.arg0OffsetFromSP(), m.ret0OffsetFromSP()
		for _, i := range m.unresolvedAddressModes {
			m.resolveAddressingMode(arg0offset, ret0offset, i)
		}
		m.unresolvedAddressModes = m.unresolvedAddressModes[:0]
	}
	for {
		// Reuse the slices to gather the unresolved conditional branches and
		// pooled FP-constant loads.
		m.condBrRelocs = m.condBrRelocs[:0]
		m.fpConstPoolRelocs = m.fpConstPoolRelocs[:0]

		var fn string
		var fnIndex int
		var labelPosToLabel map[*labelPosition]label
		if nativeapi.PerfMapEnabled {
			labelPosToLabel = make(map[*labelPosition]label)
			for i := 0; i <= m.labelPositionPool.MaxIDEncountered(); i++ {
				labelPosToLabel[m.labelPositionPool.Get(i)] = label(i)
			}

			fn = nativeapi.GetCurrentFunctionName(ctx)
			fnIndex = nativeapi.GetCurrentFunctionIndex(ctx)
		}

		// Next, in order to determine the offsets of relative jumps, we have to calculate the size of each label.
		var offset int64
		for _, pos := range m.orderedSSABlockLabelPos {
			pos.binaryOffset = offset
			var size int64
			for cur := pos.begin; ; cur = cur.next {
				switch cur.kind {
				case nop0:
					l := cur.nop0Label()
					if pos := m.labelPositionPool.Get(int(l)); pos != nil {
						pos.binaryOffset = offset + size
					}
				case condBr:
					if !cur.condBrOffsetResolved() {
						m.condBrRelocs = append(m.condBrRelocs, condBrReloc{
							cbr: cur, currentLabelPos: pos, offset: offset + size,
						})
					}
				case loadFpuConstPooled:
					m.fpConstPoolRelocs = append(m.fpConstPoolRelocs, fpConstPoolReloc{
						ldr: cur, offset: offset + size,
					})
				}
				size += cur.size()
				if cur == pos.end {
					break
				}
			}

			if nativeapi.PerfMapEnabled {
				if size > 0 {
					nativeapi.PerfMap.AddModuleEntry(fnIndex, offset, uint64(size), fmt.Sprintf("%s:::::%s", fn, labelPosToLabel[pos]))
				}
			}
			offset += size
		}

		// Before resolving any offsets, we need to check if all the conditional branches can be resolved.
		var needRerun bool
		for i := range m.condBrRelocs {
			reloc := &m.condBrRelocs[i]
			cbr := reloc.cbr
			offset := reloc.offset

			target := cbr.condBrLabel()
			offsetOfTarget := m.labelPositionPool.Get(int(target)).binaryOffset
			diff := offsetOfTarget - offset
			if !condBrReaches(cbr.condBrCond(), diff) {
				// The target is out of the conditional branch's ±1MB range: branch
				// over an unconditional (±128MB) branch to it instead.
				m.insertConditionalJumpTrampoline(cbr, reloc.currentLabelPos)
				// Then, we need to recall this function to fix up the label offsets
				// as they have changed after the trampoline is inserted.
				needRerun = true
			}
		}
		// A pooled FP-const load is a ±1MB ldr-literal to a slot that always
		// sits ahead of it (the pool is after the body), so only the forward
		// bound can be exceeded, and only in a >1MB function. If so, demote the
		// load back to the self-contained inline form (its size grows, shifting
		// offsets) and rerun. Demotion is monotonic -- the function only grows,
		// consts are finite -- so this converges like the condBr trampolines.
		for i := range m.fpConstPoolRelocs {
			reloc := &m.fpConstPoolRelocs[i]
			offsetOfTarget := m.labelPositionPool.Get(int(reloc.ldr.fpuConstPoolLabel())).binaryOffset
			diff := offsetOfTarget - reloc.offset
			if diff>>2 > maxSignedInt19 {
				reloc.ldr.demoteFpuConstPooledToInline()
				needRerun = true
			}
		}
		if needRerun {
			if nativeapi.PerfMapEnabled {
				nativeapi.PerfMap.ClearFunction(fnIndex)
			}
		} else {
			break
		}
	}

	var currentOffset int64
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		switch cur.kind {
		case br:
			target := m.threadJump(cur.brLabel())
			offsetOfTarget := m.labelPositionPool.Get(int(target)).binaryOffset
			diff := offsetOfTarget - currentOffset
			divided := diff >> 2
			if divided < minSignedInt26 || divided > maxSignedInt26 {
				// This means the currently compiled single function is extremely large.
				panic("too large function that requires branch relocation of large unconditional branch larger than 26-bit range")
			}
			cur.brOffsetResolve(diff)
		case condBr:
			if !cur.condBrOffsetResolved() {
				target := cur.condBrLabel()
				offsetOfTarget := m.labelPositionPool.Get(int(target)).binaryOffset
				diff := offsetOfTarget - currentOffset
				if !condBrReaches(cur.condBrCond(), diff) {
					panic("BUG: branch relocation for large conditional branch beyond its range must be handled properly")
				}
				cur.condBrOffsetResolve(diff)
			}
		case loadFpuConstPooled:
			target := cur.fpuConstPoolLabel()
			offsetOfTarget := m.labelPositionPool.Get(int(target)).binaryOffset
			diff := offsetOfTarget - currentOffset
			if diff>>2 > maxSignedInt19 || diff < 0 {
				panic("BUG: pooled FP-const load offset out of ldr-literal range must be demoted to inline")
			}
			cur.fpuConstPoolOffsetResolve(diff)
		case brTableSequence:
			tableIndex := cur.u1
			targets := m.jmpTableTargets[tableIndex]
			for i := range targets {
				l := m.threadJump(label(targets[i]))
				offsetOfTarget := m.labelPositionPool.Get(int(l)).binaryOffset
				diff := offsetOfTarget - (currentOffset + cur.brTableBegin())
				targets[i] = uint32(diff)
			}
			cur.brTableSequenceOffsetsResolved()
		case emitSourceOffsetInfo:
			m.compiler.AddSourceOffsetInfo(currentOffset, cur.sourceOffsetInfo())
		}
		currentOffset += cur.size()
	}
}

// threadJump returns where a jump to l can go instead: where l's block is only an unconditional branch,
// such as the block a br_table's edge has to itself when it moves nothing, that branch's target. A
// conditional branch keeps its target, which its range was checked against.
func (m *machine) threadJump(l label) label {
	for range 4 {
		if l == labelReturn || l == labelInvalid {
			return l
		}
		pos := m.labelPositionPool.Get(int(l))
		if pos == nil || pos.sb == nil || pos.begin == nil {
			return l
		}
		cur := pos.begin
		for cur != pos.end && (cur.kind == nop0 || cur.kind == emitSourceOffsetInfo) {
			cur = cur.next
		}
		if cur.kind != br || cur.brLabel() == l {
			return l
		}
		l = cur.brLabel()
	}
	return l
}

const (
	maxSignedInt26 = 1<<25 - 1
	minSignedInt26 = -(1 << 25)

	maxSignedInt19 = 1<<18 - 1
	minSignedInt19 = -(1 << 18)

	maxSignedInt14 = 1<<13 - 1
	minSignedInt14 = -(1 << 13)
)

// condBrReaches reports whether a conditional branch on c reaches diff bytes away.
func condBrReaches(c cond, diff int64) bool {
	divided := diff >> 2
	if c.kind() == condKindRegisterSignBit {
		return minSignedInt14 <= divided && divided <= maxSignedInt14
	}
	return minSignedInt19 <= divided && divided <= maxSignedInt19
}

// insertConditionalJumpTrampoline rewrites a conditional branch whose target is out of its ±1MB
// range into the inverted condition skipping over an unconditional branch to the target:
//
//	b.cond L          =>    b.!cond Lskip
//	                        b L
//	                        Lskip:
//
// The sequence sits at the branch itself, so it is in range wherever the branch is. (Putting the
// trampoline at the end of the branch's block instead fails when the block itself is over 1MB --
// a function the backend lays out as one huge block, such as CPython's interpreter loop -- and
// the relaxation loop then never converges.)
func (m *machine) insertConditionalJumpTrampoline(cbr *instruction, currentBlk *labelPosition) {
	originalTarget := cbr.condBrLabel()
	next := cbr.next

	c := invertTrapCond(cbr.condBrCond())
	skipInstr, skipLabel := m.allocateBrTarget()
	cbr.asCondBr(c, skipLabel, cbr.condBr64bit())

	br := m.allocateInstr()
	br.asBr(originalTarget)
	linkInstr(cbr, br)
	linkInstr(br, skipInstr)
	if next != nil {
		linkInstr(skipInstr, next)
	}
	if currentBlk.end == cbr {
		currentBlk.end = skipInstr
	}
}

// Format implements backend.Machine.
func (m *machine) Format() string {
	begins := map[*instruction]label{}
	for l := label(0); l < m.nextLabel; l++ {
		pos := m.labelPositionPool.Get(int(l))
		if pos != nil {
			begins[pos.begin] = l
		}
	}

	var lines []string
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		if l, ok := begins[cur]; ok {
			var labelStr string
			if l <= m.maxSSABlockID {
				labelStr = fmt.Sprintf("%s (SSA Block: blk%d):", l, int(l))
			} else {
				labelStr = fmt.Sprintf("%s:", l)
			}
			lines = append(lines, labelStr)
		}
		if cur.kind == nop0 {
			continue
		}
		lines = append(lines, "\t"+cur.String())
	}
	return "\n" + strings.Join(lines, "\n") + "\n"
}

// InsertReturn implements backend.Machine.
func (m *machine) InsertReturn() {
	i := m.allocateInstr()
	i.asRet()
	m.insert(i)
}

func (m *machine) getVRegSpillSlotOffsetFromSP(id regalloc.VRegID, size byte) int64 {
	for owner, ok := m.spillSlotOwners[id]; ok; owner, ok = m.spillSlotOwners[id] {
		id = owner
	}
	offset, ok := m.spillSlots[id]
	if !ok {
		// Align the slot to its own size (always 4, 8 or 16). The returned offset adds 16,
		// so an aligned slot keeps the scaled unsigned-imm12 addressing form, which reaches
		// 4096*size; an unaligned one falls back to the unscaled imm9 form (±256) and, past
		// that, to materializing the offset in a register.
		align := int64(size)
		offset = (m.spillSlotSize + align - 1) &^ (align - 1)
		m.spillSlots[id] = offset
		m.spillSlotSize = offset + align
	}
	return offset + 16 // spill slot starts above the clobbered registers and the frame size.
}

// clobberedRegSlots greedily pairs adjacent same-type clobbered registers so each pair is
// saved/restored with a single stp/ldp instead of two str/ldr (C9). Offsets are measured from the
// bottom (low address / SP) of the clobber region; an int pair packs into 16 bytes, a vector pair
// into 32, and any unpaired register keeps its own 16-byte-aligned slot. setupPrologue and
// setupEpilogueAfter both drive off this, so save and restore always agree on the layout. The slots are
// m's scratch, good until the next call.
func (m *machine) clobberedRegSlots() (slots []registerSaveRestoreSlot, totalSize int64) {
	regs := m.clobberedRegs
	slots = m.clobberSlots[:0]
	defer func() { m.clobberSlots = slots }()
	for i := 0; i < len(regs); {
		r1 := regs[i]
		if i+1 < len(regs) && regs[i+1].RegType() == r1.RegType() {
			slots = append(slots, registerSaveRestoreSlot{r1: r1, r2: regs[i+1], offset: totalSize})
			if r1.RegType() == regalloc.RegTypeInt {
				totalSize += 16 // two 8-byte registers packed into one 16-byte slot.
			} else {
				totalSize += 32 // two 16-byte registers packed into one 32-byte slot.
			}
			i += 2
		} else {
			slots = append(slots, registerSaveRestoreSlot{r1: r1, r2: regalloc.VRegInvalid, offset: totalSize})
			totalSize += 16 // single register keeps its own 16-byte-aligned slot.
			i++
		}
	}
	return
}

func (m *machine) clobberedRegSlotSize() int64 {
	// Allocation-free size-only mirror of clobberedRegSlots (frameSize() calls this repeatedly).
	regs := m.clobberedRegs
	var size int64
	for i := 0; i < len(regs); {
		if i+1 < len(regs) && regs[i+1].RegType() == regs[i].RegType() {
			if regs[i].RegType() == regalloc.RegTypeInt {
				size += 16
			} else {
				size += 32
			}
			i += 2
		} else {
			size += 16
			i++
		}
	}
	return size
}

func (m *machine) arg0OffsetFromSP() int64 {
	return m.frameSize() +
		16 + // 16-byte aligned return address
		16 // frame size saved below the clobbered registers.
}

func (m *machine) ret0OffsetFromSP() int64 {
	return m.arg0OffsetFromSP() + m.currentABI.ArgStackSize
}

func (m *machine) requiredStackSize() int64 {
	// H7: MARGIN (backend.StackBoundsCheckMarginBytes) is intentionally NOT
	// part of this immediate. It is instead reserved by biasing the stored
	// stackBottomPtr check-limit up by MARGIN (see call_engine.go and
	// backend/go_call.go), which keeps this hot-path prologue immediate
	// small. See the full invariant proof on
	// backend.StackBoundsCheckMarginBytes. The result below must stay a
	// multiple of 16 (insertStackBoundsCheck panics on
	// requiredStackSize%16 != 0); maxRequiredStackSizeForCalls, frameSize(),
	// and the fixed 32 below are all 16-byte aligned, so it still is.
	return m.maxRequiredStackSizeForCalls +
		m.frameSize() +
		16 + // 16-byte aligned return address.
		16 // frame size saved below the clobbered registers.
}

// canSkipStackBoundsCheck reports whether this function's prologue stack-bounds
// check can be elided. A leaf (makes no call of any kind -- so
// maxRequiredStackSizeForCalls stays 0, see prepareCall) whose frame fits
// within the H7 MARGIN its caller already reserved below it cannot overflow:
// by the invariant in backend/go_call.go (point 3) every callee's frame base
// sits >= MARGIN above stackBottomPtr, and a leaf never re-establishes that
// margin for a callee (it has none), so eliding its check cannot compromise a
// deeper frame.
func (m *machine) canSkipStackBoundsCheck() bool {
	return m.maxRequiredStackSizeForCalls == 0 &&
		m.frameSize()+backend.LeafStackCheckHeadroomBytes <= backend.StackBoundsCheckMarginBytes
}

// CompiledBlockOffsets implements backend.Machine.
func (m *machine) CompiledBlockOffsets() []backend.CompiledBlockOffset {
	ret := m.blockOffsets[:0]
	for _, pos := range m.orderedSSABlockLabelPos {
		ret = append(ret, backend.CompiledBlockOffset{BlockID: pos.sb.ID(), Offset: pos.binaryOffset})
	}
	m.blockOffsets = ret
	return ret
}

// FrameSize implements backend.Machine.
func (m *machine) FrameSize() int64 {
	return m.frameSize()
}

func (m *machine) frameSize() int64 {
	s := m.clobberedRegSlotSize() + m.spillSlotSize
	if s&0xf != 0 {
		panic(fmt.Errorf("BUG: frame size %d is not 16-byte aligned", s))
	}
	return s
}

func (m *machine) addJmpTableTarget(targets ssa.Values) (index int) {
	if m.jmpTableTargetsNext == len(m.jmpTableTargets) {
		m.jmpTableTargets = append(m.jmpTableTargets, make([]uint32, 0, len(targets.View())))
	}

	index = m.jmpTableTargetsNext
	m.jmpTableTargetsNext++
	m.jmpTableTargets[index] = m.jmpTableTargets[index][:0]
	for _, targetBlockID := range targets.View() {
		target := m.compiler.SSABuilder().BasicBlock(ssa.BasicBlockID(targetBlockID))
		m.jmpTableTargets[index] = append(m.jmpTableTargets[index], uint32(target.ID()))
	}
	return
}
