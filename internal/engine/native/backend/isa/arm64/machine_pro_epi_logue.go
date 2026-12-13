package arm64

import (
	"fmt"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
)

// PostRegAlloc implements backend.Machine.
func (m *machine) PostRegAlloc() {
	m.setupPrologue()
	m.postRegAlloc()
	m.expandVecMaps()
	m.pairAccesses()
	m.emitTrapIslands()
	m.emitPreemptIslands()
	m.threadJumps()
	m.emitFpConstPool()
}

// emitPreemptIslands materializes the out-of-line halves of masked preemption
// checks after the trap islands:
//
//	island:
//		ldr  tmp, [preempt]
//		cmn  tmp, #1314
//		b.eq <slow>
//		cbz  counter, <exit>    ;; see foldZeroExit
//		b    <back>
//
// tmp is the register reserved for exactly this kind of scratch use, so nothing
// the allocator placed is disturbed.
func (m *machine) emitPreemptIslands() {
	if len(m.preemptIslands) == 0 {
		return
	}
	lastPos := m.orderedSSABlockLabelPos[len(m.orderedSSABlockLabelPos)-1]
	cur := lastPos.end
	for cur.next != nil {
		cur = cur.next
	}
	for _, pi := range m.preemptIslands {
		nop := m.allocateInstr()
		nop.asNop0WithLabel(pi.l)
		pos := m.labelPositionPool.GetOrAllocate(int(pi.l))
		pos.begin, pos.end = nop, nop
		cur = linkInstr(cur, nop)

		amode := m.amodePool.Allocate()
		*amode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: preemptVReg}
		load := m.allocateInstr()
		load.asULoad(tmpRegVReg, amode, 64)
		cur = linkInstr(cur, load)
		toSlow := m.allocateInstr()
		toSlow.asCondBr(registerAsSignBitCond(tmpRegVReg, true), pi.slow, true)
		cur = linkInstr(cur, toSlow)
		if test, exit := m.foldZeroExit(pi); exit != nil {
			if test != nil {
				cur = linkInstr(cur, test)
			}
			cur = linkInstr(cur, exit)
		}
		toBack := m.allocateInstr()
		toBack.asBr(pi.back)
		cur = linkInstr(cur, toBack)
	}
	// Extend the last block over the islands, so that encoding walks them.
	lastPos.end = cur
}

// foldZeroExit moves the exit test of a loop that counts down to zero into its
// preemption island, when it is the first thing after the masked check:
//
//		tst  counter, #mask
//		b.eq <island>
//	back:
//		cbz  counter, <exit>      ;; or subs wzr, counter, #0; b.eq <exit>
//
// Whenever the counter is zero its masked bits are too, so the island sees every
// exit, and the loop pays for neither the exit test nor the check. It returns
// copies of the test for the island, leaving nops in the loop, or nil if the
// shape is not there.
func (m *machine) foldZeroExit(pi preemptIsland) (test, branch *instruction) {
	r := pi.test.rn.nr().RealReg()
	first := pi.backInstr.next
	for first != nil && first.kind == nop0 {
		first = first.next
	}
	if first == nil {
		return nil, nil
	}
	switch first.kind {
	case condBr: // cbz counter, <exit>
		if c := cond(first.u1); c.kind() != condKindRegisterZero || c.register().RealReg() != r {
			return nil, nil
		}
		branch = m.allocateInstr()
		*branch = *first
		branch.prev, branch.next = nil, nil
		// In place rather than unlinked: it may end its block.
		first.asNop0WithLabel(labelInvalid)
		return nil, branch
	case aluRRImm12: // subs wzr, counter, #0; b.eq <exit>
		imm, shift := first.rm.imm12()
		if aluOp(first.u1) != aluOpSubS || first.rd != xzrVReg || first.rn.nr().RealReg() != r || imm != 0 || shift != 0 {
			return nil, nil
		}
		j := first.next
		if j == nil || j.kind != condBr || cond(j.u1) != eq.asCond() || j.next == nil {
			return nil, nil
		}
		switch k := j.next; k.kind {
		case cSel, cSet, fpuCSel, cCmpImm:
			return nil, nil // reads the flags the test set
		case condBr:
			if cond(k.u1).kind() == condKindCondFlagSet {
				return nil, nil
			}
		}
		test, branch = m.allocateInstr(), m.allocateInstr()
		*test, *branch = *first, *j
		test.prev, test.next, branch.prev, branch.next = nil, nil, nil, nil
		first.asNop0WithLabel(labelInvalid)
		j.asNop0WithLabel(labelInvalid)
		return test, branch
	}
	return nil, nil
}

// emitFpConstPool materializes the deduplicated FP/SIMD literal pool after the
// function body (and after any trap islands). Each slot is a labeled
// fpuConstPoolData holding the raw constant; loadFpuConstPooled sites ldr-load
// from it via a PC-relative offset resolved in resolveRelativeAddresses. Pool
// data is never executed (only loaded), so it sits past every branch/return.
func (m *machine) emitFpConstPool() {
	if len(m.fpConstPool) == 0 {
		return
	}

	lastPos := m.orderedSSABlockLabelPos[len(m.orderedSSABlockLabelPos)-1]
	// Trap-island / epilogue insertion may have appended past the recorded
	// block end; walk to the true tail so the pool comes after everything.
	cur := lastPos.end
	for cur.next != nil {
		cur = cur.next
	}

	for i := range m.fpConstPool {
		fc := &m.fpConstPool[i]

		nop := m.allocateInstr()
		nop.asNop0WithLabel(fc.l)
		pos := m.labelPositionPool.GetOrAllocate(int(fc.l))
		pos.begin, pos.end = nop, nop
		cur = linkInstr(cur, nop)

		data := m.allocateInstr()
		data.asFpuConstPoolData(fc.lo, fc.hi, fc.width)
		cur = linkInstr(cur, data)
	}

	// Extend the last block to cover the pool so label offset resolution walks
	// over it.
	lastPos.end = cur
}

// emitTrapIslands materializes the shared trap islands allocated by
// lowerExitIfTrueWithCodeShared at the end of the function body. Islands are
// only ever branched to (never fallen into) and never return, so they can be
// emitted after register allocation using real registers only: the execution
// context is in execCtxArgVReg or the reserved tmp register, and x17 serves as
// scratch, which is fine to clobber on a path that exits the function.
func (m *machine) emitTrapIslands() {
	if len(m.trapIslands) == 0 {
		return
	}

	lastPos := m.orderedSSABlockLabelPos[len(m.orderedSSABlockLabelPos)-1]
	// The epilogue insertion may have appended instructions past the recorded
	// block end; walk to the true tail so islands come after everything.
	cur := lastPos.end
	for cur.next != nil {
		cur = cur.next
	}

	for _, ti := range m.trapIslands {
		nop := m.allocateInstr()
		nop.asNop0WithLabel(ti.l)
		pos := m.labelPositionPool.GetOrAllocate(int(ti.l))
		pos.begin, pos.end = nop, nop
		cur = linkInstr(cur, nop)
		if ti.src.Valid() {
			cur = linkInstr(cur, m.allocateInstr().asEmitSourceOffsetInfo(ti.src))
		}

		// A function that writes the register the execution context came in reloads it from the slot the
		// prologue fills.
		ctx := execCtxArgVReg
		if !m.execCtxKept() {
			execOff, _ := m.EhCtxSlotOffsets()
			reloadMode := m.amodePool.Allocate()
			*reloadMode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: spVReg, imm: execOff}
			reload := m.allocateInstr()
			reload.asULoad(tmpRegVReg, reloadMode, 64)
			cur = linkInstr(cur, reload)
			ctx = tmpRegVReg
		}

		// Set the exit code in the execution context.
		movz := m.allocateInstr()
		movz.asMOVZ(x17VReg, uint64(ti.code)&0xffff, 0, true)
		cur = linkInstr(cur, movz)
		if hi := uint64(ti.code) >> 16; hi != 0 { // a payload above the code: see ExitCodeMask.
			movk := m.allocateInstr()
			movk.asMOVK(x17VReg, hi, 1, true)
			cur = linkInstr(cur, movk)
		}

		setExitCode := m.allocateInstr()
		mode := m.amodePool.Allocate()
		*mode = addressMode{
			kind: addressModeKindRegUnsignedImm12,
			rn:   ctx, imm: nativeapi.ExecutionContextOffsetExitCodeOffset.I64(),
		}
		setExitCode.asStore(operandNR(x17VReg), mode, 32)
		cur = linkInstr(cur, setExitCode)

		// Push the current stack pointer so the stack can be unwound.
		movSp := m.allocateInstr()
		movSp.asMove64(x17VReg, spVReg)
		cur = linkInstr(cur, movSp)

		strSp := m.allocateInstr()
		mode2 := m.amodePool.Allocate()
		*mode2 = addressMode{
			kind: addressModeKindRegUnsignedImm12,
			rn:   ctx, imm: nativeapi.ExecutionContextOffsetStackPointerBeforeGoCall.I64(),
		}
		strSp.asStore(operandNR(x17VReg), mode2, 64)
		cur = linkInstr(cur, strSp)

		// Record the address of this exit.
		adr := m.allocateInstr()
		adr.asAdr(x17VReg, 0)
		cur = linkInstr(cur, adr)

		strAddr := m.allocateInstr()
		mode3 := m.amodePool.Allocate()
		*mode3 = addressMode{
			kind: addressModeKindRegUnsignedImm12,
			rn:   ctx, imm: nativeapi.ExecutionContextOffsetGoCallReturnAddress.I64(),
		}
		strAddr.asStore(operandNR(x17VReg), mode3, 64)
		cur = linkInstr(cur, strAddr)

		exitSeq := m.allocateInstr()
		exitSeq.asExitSequence(ctx)
		cur = linkInstr(cur, exitSeq)
	}

	// Extend the last block to cover the islands so that label offset
	// resolution walks over them.
	lastPos.end = cur
}

// setupPrologue initializes the prologue of the function.
func (m *machine) setupPrologue() {
	cur := m.rootInstr
	prevInitInst := cur.next

	//
	//                   (high address)                    (high address)
	//         SP----> +-----------------+               +------------------+ <----+
	//                 |     .......     |               |     .......      |      |
	//                 |      ret Y      |               |      ret Y       |      |
	//                 |     .......     |               |     .......      |      |
	//                 |      ret 0      |               |      ret 0       |      |
	//                 |      arg X      |               |      arg X       |      |  size_of_arg_ret.
	//                 |     .......     |     ====>     |     .......      |      |
	//                 |      arg 1      |               |      arg 1       |      |
	//                 |      arg 0      |               |      arg 0       | <----+
	//                 |-----------------|               |  size_of_arg_ret |
	//                                                   |  return address  |
	//                                                   +------------------+ <---- SP
	//                    (low address)                     (low address)

	// Saves the return address (lr) and the size_of_arg_ret below the SP.
	// size_of_arg_ret is used for stack unwinding.
	cur = m.createReturnAddrAndSizeOfArgRetSlot(cur)

	if !m.stackBoundsCheckDisabled && !m.canSkipStackBoundsCheck() {
		cur = m.insertStackBoundsCheck(m.requiredStackSize(), execCtxArgVReg, cur)
	}

	// Decrement SP if spillSlotSize > 0.
	if m.spillSlotSize == 0 && len(m.spillSlots) != 0 {
		panic(fmt.Sprintf("BUG: spillSlotSize=%d, spillSlots=%v\n", m.spillSlotSize, m.spillSlots))
	}

	if regs := m.clobberedRegs; len(regs) > 0 {
		//
		//            (high address)                  (high address)
		//          +-----------------+             +-----------------+
		//          |     .......     |             |     .......     |
		//          |      ret Y      |             |      ret Y      |
		//          |     .......     |             |     .......     |
		//          |      ret 0      |             |      ret 0      |
		//          |      arg X      |             |      arg X      |
		//          |     .......     |             |     .......     |
		//          |      arg 1      |             |      arg 1      |
		//          |      arg 0      |             |      arg 0      |
		//          | size_of_arg_ret |             | size_of_arg_ret |
		//          |   ReturnAddress |             |  ReturnAddress  |
		//  SP----> +-----------------+    ====>    +-----------------+
		//             (low address)                |   clobbered M   |
		//                                          |   ............  |
		//                                          |   clobbered 0   |
		//                                          +-----------------+ <----- SP
		//                                             (low address)
		//
		// Reserve the whole clobber region in one SP adjustment, then save each register (or
		// stp-paired pair) at a positive offset from SP. C9: one sub + stp/ldp instead of a
		// pre-index str per register.
		slots, total := m.clobberedRegSlots()
		cur = m.addsAddOrSubStackPointer(cur, spVReg, total, false /* decrement */)
		for _, slot := range slots {
			store := m.allocateInstr()
			mode := m.amodePool.Allocate()
			if slot.r2 == regalloc.VRegInvalid {
				*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: spVReg, imm: slot.offset}
				store.asStore(operandNR(slot.r1), mode, regTypeToRegisterSizeInBits(slot.r1.RegType()))
			} else {
				*mode = addressMode{kind: addressModeKindRegSignedImm7, rn: spVReg, imm: slot.offset}
				if slot.r1.RegType() == regalloc.RegTypeInt {
					store.asStorePair64(slot.r1, slot.r2, mode)
				} else {
					store.asStorePair128(slot.r1, slot.r2, mode)
				}
			}
			cur = linkInstr(cur, store)
		}
	}

	// The frame size's store below reserves the spill slots too where its pre-index reaches past them.
	spillByFrameSizeSlot := m.spillSlotSize > 0 && m.spillSlotSize+16 <= 256
	if size := m.spillSlotSize; size > 0 {
		// Check if size is 16-byte aligned.
		if size&0xf != 0 {
			panic(fmt.Errorf("BUG: spill slot size %d is not 16-byte aligned", size))
		}

		if !spillByFrameSizeSlot {
			cur = m.addsAddOrSubStackPointer(cur, spVReg, size, false)
		}

		// At this point, the stack looks like:
		//
		//            (high address)
		//          +------------------+
		//          |     .......      |
		//          |      ret Y       |
		//          |     .......      |
		//          |      ret 0       |
		//          |      arg X       |
		//          |     .......      |
		//          |      arg 1       |
		//          |      arg 0       |
		//          |  size_of_arg_ret |
		//          |   ReturnAddress  |
		//          +------------------+
		//          |    clobbered M   |
		//          |   ............   |
		//          |    clobbered 0   |
		//          |   spill slot N   |
		//          |   ............   |
		//          |   spill slot 2   |
		//          |   spill slot 0   |
		//  SP----> +------------------+
		//             (low address)
	}

	// We push the frame size into the stack to make it possible to unwind stack:
	//
	//
	//            (high address)                  (high address)
	//         +-----------------+                +-----------------+
	//         |     .......     |                |     .......     |
	//         |      ret Y      |                |      ret Y      |
	//         |     .......     |                |     .......     |
	//         |      ret 0      |                |      ret 0      |
	//         |      arg X      |                |      arg X      |
	//         |     .......     |                |     .......     |
	//         |      arg 1      |                |      arg 1      |
	//         |      arg 0      |                |      arg 0      |
	//         | size_of_arg_ret |                | size_of_arg_ret |
	//         |  ReturnAddress  |                |  ReturnAddress  |
	//         +-----------------+      ==>       +-----------------+ <----+
	//         |   clobbered  M  |                |   clobbered  M  |      |
	//         |   ............  |                |   ............  |      |
	//         |   clobbered  2  |                |   clobbered  2  |      |
	//         |   clobbered  1  |                |   clobbered  1  |      | frame size
	//         |   clobbered  0  |                |   clobbered  0  |      |
	//         |   spill slot N  |                |   spill slot N  |      |
	//         |   ............  |                |   ............  |      |
	//         |   spill slot 0  |                |   spill slot 0  | <----+
	// SP--->  +-----------------+                |     xxxxxx      |  ;; unused space to make it 16-byte aligned.
	//                                            |   frame_size    |
	//                                            +-----------------+ <---- SP
	//            (low address)
	//
	below := int64(16)
	if spillByFrameSizeSlot {
		below += m.spillSlotSize
	}
	cur = m.createFrameSizeSlot(cur, m.frameSize(), below)

	// P3.0: for functions with an EH context, store the context registers
	// into the reserved fixed slots at the bottom of the spill region
	// ([SP+16]/[SP+24]). RegAlloc reserved ehCtxReservedSlotSize bytes there,
	// and SP is now at its final value (below the frame-size slot). The
	// context registers still hold the context pointers here: nothing before
	// the function's body writes them. Nothing reads the EH slots yet (P3.0).
	// A function with trap islands stores the execution context too where it
	// writes its register: they reload it from there.
	if m.hasEHContext || len(m.trapIslands) > 0 && !m.execCtxKept() {
		execOff, modOff := m.EhCtxSlotOffsets()
		cur = m.storeEhCtxSlot(cur, execCtxArgVReg, execOff)
		if m.hasEHContext {
			cur = m.storeEhCtxSlot(cur, moduleCtxArgVReg, modOff)
		}
	}

	linkInstr(cur, prevInitInst)
}

// storeEhCtxSlot emits `str src, [sp, #off]` for the reserved P3.0
// execCtx/moduleCtx frame slots.
func (m *machine) storeEhCtxSlot(cur *instruction, src regalloc.VReg, off int64) *instruction {
	amode := m.amodePool.Allocate()
	*amode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: spVReg, imm: off}
	store := m.allocateInstr()
	store.asStore(operandNR(src), amode, 64)
	return linkInstr(cur, store)
}

func (m *machine) createReturnAddrAndSizeOfArgRetSlot(cur *instruction) *instruction {
	// First we decrement the stack pointer to point the arg0 slot.
	var sizeOfArgRetReg regalloc.VReg
	s := int64(m.currentABI.AlignedArgResultStackSlotSize())
	if s > 0 {
		cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, s)
		sizeOfArgRetReg = tmpRegVReg

		subSp := m.allocateInstr()
		subSp.asALU(aluOpSub, spVReg, operandNR(spVReg), operandNR(sizeOfArgRetReg), true)
		cur = linkInstr(cur, subSp)
	} else {
		sizeOfArgRetReg = xzrVReg
	}

	// Saves the return address (lr) and the size_of_arg_ret below the SP.
	// size_of_arg_ret is used for stack unwinding.
	pstr := m.allocateInstr()
	amode := addressModePreOrPostIndex(m, spVReg, -16, true /* decrement before store */)
	pstr.asStorePair64(lrVReg, sizeOfArgRetReg, amode)
	cur = linkInstr(cur, pstr)
	return cur
}

// createFrameSizeSlot stores the frame size s at below bytes under the stack pointer, which it moves there.
func (m *machine) createFrameSizeSlot(cur *instruction, s, below int64) *instruction {
	var frameSizeReg regalloc.VReg
	if s > 0 {
		cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, s)
		frameSizeReg = tmpRegVReg
	} else {
		frameSizeReg = xzrVReg
	}
	_amode := addressModePreOrPostIndex(m, spVReg,
		-below, // a multiple of 16, as the stack pointer must be.
		true,   // Decrement before store.
	)
	store := m.allocateInstr()
	store.asStore(operandNR(frameSizeReg), _amode, 64)
	cur = linkInstr(cur, store)
	return cur
}

// postRegAlloc does multiple things while walking through the instructions:
// 1. Removes the redundant copy instruction.
// 2. Inserts the epilogue.
// 3. Expands each constant load, or drops it if its register is overwritten before anything reads it:
// a constant LICM hoisted that the allocator rematerializes at its uses is never read where it was hoisted.
func (m *machine) postRegAlloc() {
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		switch cur.kind {
		case ret:
			m.setupEpilogueAfter(cur.prev)
		case tailCall, tailCallInd:
			m.setupEpilogueAfter(cur.prev)
			// If this has been encoded as a proper tail call, we can remove the trailing instructions.
			// For details, see internal/engine/RATIONALE.md
			m.removeUntilRet(cur.next)
		case loadConstBlockArg:
			lc := cur
			next := lc.next
			if m.deadAfter(lc, lc.rd.RealReg()) {
				cur = lc.prev
				linkInstr(cur, next)
				continue
			}
			m.pendingInstructions = m.pendingInstructions[:0]
			m.lowerLoadConstantBlockArgAfterRegAlloc(lc)
			for _, instr := range m.pendingInstructions {
				cur = linkInstr(cur, instr)
			}
			linkInstr(cur, next)
			m.pendingInstructions = m.pendingInstructions[:0]
		default:
			// Removes the redundant copy instruction.
			if cur.IsCopy() && cur.rn.realReg() == cur.rd.RealReg() {
				prev, next := cur.prev, cur.next
				// Remove the copy instruction.
				prev.next = next
				if next != nil {
					next.prev = prev
				}
			}
		}
	}
}

// deadAfter reports whether the instructions after instr overwrite r before anything reads it, without
// leaving the block. It gives up at a label, a branch, a call, or anything else whose Uses and Defs do not
// name every register it touches; an instruction writing part of a register reads the rest.
func (m *machine) deadAfter(instr *instruction, r regalloc.RealReg) bool {
	const lookahead = 64
	cur := instr.next
	for n := 0; n < lookahead && cur != nil; n, cur = n+1, cur.next {
		switch cur.kind {
		case nop0, call, callInd, ret, br, condBr, brTableSequence, exitSequence, tailCall, tailCallInd, udf,
			yield, vecMap, atomicRmw, atomicCas, atomicLoad, atomicStore:
			return false
		case movK, movToVec, vecMovElement, vecLoad1Lane:
			if cur.rd.RealReg() == r {
				return false
			}
		}
		if cur.IsCopy() && cur.rn.realReg() == cur.rd.RealReg() {
			continue
		}
		for _, u := range cur.Uses(&m.deadRegs) {
			if u.RealReg() == r {
				return false
			}
		}
		for _, d := range cur.Defs(&m.deadRegs) {
			if d.RealReg() == r {
				return true
			}
		}
	}
	return false
}

func (m *machine) setupEpilogueAfter(cur *instruction) {
	prevNext := cur.next

	// We've stored the frame size in the prologue, and now that we are about to return from this function,
	// we won't need it anymore; one add frees it and the spill slots with it, adjusting SP to:
	//
	//            (high address)                        (high address)
	//          +-----------------+                  +-----------------+
	//          |     .......     |                  |     .......     |
	//          |      ret Y      |                  |      ret Y      |
	//          |     .......     |                  |     .......     |
	//          |      ret 0      |                  |      ret 0      |
	//          |      arg X      |                  |      arg X      |
	//          |     .......     |                  |     .......     |
	//          |      arg 1      |                  |      arg 1      |
	//          |      arg 0      |                  |      arg 0      |
	//          |      xxxxx      |                  |      xxxxx      |
	//          |   ReturnAddress |                  |   ReturnAddress |
	//          +-----------------+      ====>       +-----------------+
	//          |    clobbered M  |                  |    clobbered M  |
	//          |   ............  |                  |   ............  |
	//          |    clobbered 1  |                  |    clobbered 1  |
	//          |    clobbered 0  |                  |    clobbered 0  |
	//          |   spill slot N  |                  +-----------------+ <---- SP
	//          |   ............  |
	//          |   spill slot 0  |
	//   SP---> +-----------------+
	//             (low address)
	//
	cur = m.addsAddOrSubStackPointer(cur, spVReg, 16+m.spillSlotSize, true)

	// First we need to restore the clobbered registers.
	if len(m.clobberedRegs) > 0 {
		//            (high address)
		//          +-----------------+                      +-----------------+
		//          |     .......     |                      |     .......     |
		//          |      ret Y      |                      |      ret Y      |
		//          |     .......     |                      |     .......     |
		//          |      ret 0      |                      |      ret 0      |
		//          |      arg X      |                      |      arg X      |
		//          |     .......     |                      |     .......     |
		//          |      arg 1      |                      |      arg 1      |
		//          |      arg 0      |                      |      arg 0      |
		//          |      xxxxx      |                      |      xxxxx      |
		//          |   ReturnAddress |                      |   ReturnAddress |
		//          +-----------------+      ========>       +-----------------+ <---- SP
		//          |   clobbered M   |
		//          |   ...........   |
		//          |   clobbered 1   |
		//          |   clobbered 0   |
		//   SP---> +-----------------+
		//             (low address)

		// Restore each register (or ldp-paired pair) at its positive offset, then release the whole
		// clobber region with one SP adjustment -- mirror of the prologue save above (C9).
		slots, total := m.clobberedRegSlots()
		for _, slot := range slots {
			load := m.allocateInstr()
			mode := m.amodePool.Allocate()
			if slot.r2 == regalloc.VRegInvalid {
				*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: spVReg, imm: slot.offset}
				switch regTypeToRegisterSizeInBits(slot.r1.RegType()) {
				case 64: // int reg.
					load.asULoad(slot.r1, mode, 64)
				case 128: // vector reg.
					load.asFpuLoad(slot.r1, mode, 128)
				}
			} else {
				*mode = addressMode{kind: addressModeKindRegSignedImm7, rn: spVReg, imm: slot.offset}
				if slot.r1.RegType() == regalloc.RegTypeInt {
					load.asLoadPair64(slot.r1, slot.r2, mode)
				} else {
					load.asLoadPair128(slot.r1, slot.r2, mode)
				}
			}
			cur = linkInstr(cur, load)
		}
		cur = m.addsAddOrSubStackPointer(cur, spVReg, total, true /* increment */)
	}

	// Reload the return address (lr).
	//
	//            +-----------------+          +-----------------+
	//            |     .......     |          |     .......     |
	//            |      ret Y      |          |      ret Y      |
	//            |     .......     |          |     .......     |
	//            |      ret 0      |          |      ret 0      |
	//            |      arg X      |          |      arg X      |
	//            |     .......     |   ===>   |     .......     |
	//            |      arg 1      |          |      arg 1      |
	//            |      arg 0      |          |      arg 0      |
	//            |      xxxxx      |          +-----------------+ <---- SP
	//            |  ReturnAddress  |
	//    SP----> +-----------------+

	ldr := m.allocateInstr()
	ldr.asULoad(lrVReg,
		addressModePreOrPostIndex(m, spVReg, 16 /* stack pointer must be 16-byte aligned. */, false /* increment after loads */), 64)
	cur = linkInstr(cur, ldr)

	if s := int64(m.currentABI.AlignedArgResultStackSlotSize()); s > 0 {
		cur = m.addsAddOrSubStackPointer(cur, spVReg, s, true)
	}

	linkInstr(cur, prevNext)
}

// removeUntilRet removes the instructions starting from `cur` until the first `ret` instruction.
func (m *machine) removeUntilRet(cur *instruction) {
	for ; cur != nil; cur = cur.next {
		prev, next := cur.prev, cur.next
		prev.next = next
		if next != nil {
			next.prev = prev
		}
		if cur.kind == ret {
			return
		}
	}
}

// saveRequiredRegs is the set of registers that must be saved/restored during growing stack when there's insufficient
// stack space left. Basically this is the combination of CalleeSavedRegisters plus argument registers execpt for x0,
// which no wasm function takes an argument in, and which holds the execution context whenever the sequence is
// entered, as when Go comes back.
var saveRequiredRegs = []regalloc.VReg{
	x1VReg, x2VReg, x3VReg, x4VReg, x5VReg, x6VReg, x7VReg,
	x19VReg, x20VReg, x21VReg, x22VReg, x23VReg, x24VReg, x25VReg, x26VReg, x28VReg, lrVReg,
	v0VReg, v1VReg, v2VReg, v3VReg, v4VReg, v5VReg, v6VReg, v7VReg,
	v18VReg, v19VReg, v20VReg, v21VReg, v22VReg, v23VReg, v24VReg, v25VReg, v26VReg, v27VReg, v28VReg, v29VReg, v30VReg, v31VReg,
}

// insertStackBoundsCheck will insert the instructions after `cur` to check the
// stack bounds, and if there's no sufficient spaces required for the function,
// exit the execution and try growing it in Go world.
//
// TODO: we should be able to share the instructions across all the functions to reduce the size of compiled executable.
func (m *machine) insertStackBoundsCheck(requiredStackSize int64, execCtx regalloc.VReg, cur *instruction) *instruction {
	if requiredStackSize%16 != 0 {
		panic("BUG")
	}

	// The stored limit is raised by backend.StackCheckBiasBytes, so only the excess is checked for.
	adjust := max(requiredStackSize-backend.StackCheckBiasBytes, 0)
	if adjust == 0 {
		// sp itself is compared.
	} else if immm12op, ok := asImm12Operand(uint64(adjust)); ok {
		// sub tmp, sp, #adjust
		sub := m.allocateInstr()
		sub.asALU(aluOpSub, tmpRegVReg, operandNR(spVReg), immm12op, true)
		cur = linkInstr(cur, sub)
	} else {
		// This case, we first load the adjustment into the temporary register,
		cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, adjust)
		// Then subtract it.
		sub := m.allocateInstr()
		sub.asALU(aluOpSub, tmpRegVReg, operandNR(spVReg), operandNR(tmpRegVReg), true)
		cur = linkInstr(cur, sub)
	}

	tmp2 := x11VReg // Caller save, so it is safe to use it here in the prologue.

	// ldr tmp2, [executionContext #StackBottomPtr]
	ldr := m.allocateInstr()
	amode := m.amodePool.Allocate()
	*amode = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtx,
		imm:  nativeapi.ExecutionContextOffsetStackBottomPtr.I64(),
	}
	ldr.asULoad(tmp2, amode, 64)
	cur = linkInstr(cur, ldr)

	// subs xzr, tmp, tmp2, or subs xzr, sp, tmp2.
	subs := m.allocateInstr()
	if adjust == 0 {
		subs.asALU(aluOpSubS, xzrVReg, operandNR(spVReg), operandNR(tmp2), true)
	} else {
		subs.asALU(aluOpSubS, xzrVReg, operandNR(tmpRegVReg), operandNR(tmp2), true)
	}
	cur = linkInstr(cur, subs)

	// b.ge #imm
	cbr := m.allocateInstr()
	cbr.asCondBr(ge.asCond(), labelInvalid, false /* ignored */)
	cur = linkInstr(cur, cbr)

	// Set the required stack size and set it to the exec context.
	{
		// First load the requiredStackSize into the temporary register,
		cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, requiredStackSize)
		setRequiredStackSize := m.allocateInstr()
		amode := m.amodePool.Allocate()
		*amode = addressMode{
			kind: addressModeKindRegUnsignedImm12,
			rn:   execCtx, imm: nativeapi.ExecutionContextOffsetStackGrowRequiredSize.I64(),
		}
		setRequiredStackSize.asStore(operandNR(tmpRegVReg), amode, 64)

		cur = linkInstr(cur, setRequiredStackSize)
	}

	ldrAddress := m.allocateInstr()
	amode2 := m.amodePool.Allocate()
	*amode2 = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtx,
		imm:  nativeapi.ExecutionContextOffsetStackGrowCallTrampolineAddress.I64(),
	}
	ldrAddress.asULoad(tmpRegVReg, amode2, 64)
	cur = linkInstr(cur, ldrAddress)

	// The stack grow call sequence takes the execution context in x0, which no wasm function takes an
	// argument in.
	if execCtx != x0VReg {
		cur = m.move64(x0VReg, execCtx, cur)
	}

	// Then jumps to the stack grow call sequence's address, meaning
	// transferring the control to the code compiled by CompileStackGrowCallSequence.
	bl := m.allocateInstr()
	bl.asCallIndirect(tmpRegVReg, nil)
	cur = linkInstr(cur, bl)

	// Now that we know the entire code, we can finalize how many bytes
	// we have to skip when the stack size is sufficient.
	var cbrOffset int64
	for _cur := cbr; ; _cur = _cur.next {
		cbrOffset += _cur.size()
		if _cur == cur {
			break
		}
	}
	cbr.condBrOffsetResolve(cbrOffset)
	return cur
}

// CompileStackGrowCallSequence implements backend.Machine.
func (m *machine) CompileStackGrowCallSequence() []byte {
	cur := m.allocateInstr()
	cur.asNop0()
	m.rootInstr = cur

	// Save the callee saved and argument registers.
	cur = m.saveRegistersInExecutionContext(cur, saveRequiredRegs)

	// Save the current stack pointer.
	cur = m.saveCurrentStackPointer(cur, x0VReg)

	// Set the exit status on the execution context.
	cur = m.setExitCode(cur, x0VReg, nativeapi.ExitCodeGrowStack)

	// Exit the execution.
	cur = m.storeReturnAddressAndExit(cur, false)

	// After the exit, restore the saved registers.
	cur = m.restoreRegistersInExecutionContext(cur, saveRequiredRegs)

	// Then goes back the original address of this stack grow call.
	ret := m.allocateInstr()
	ret.asRet()
	linkInstr(cur, ret)

	m.encode(m.rootInstr)
	return m.compiler.Buf()
}

// CompileThrowTransferRegisterRestore implements backend.Machine. It
// produces a tiny callable (BL-then-RET) blob that restores the
// callee-saved registers from native.executionContext.savedRegisters
// (execCtx passed in x0, matching every other Go-call trampoline's
// convention -- see saveRegistersInExecutionContext/
// restoreRegistersInExecutionContext) and returns.
//
// Used only by the throw-time control transfer
// (afterThrowTransferEntrypoint / (*callEngine).handleThrow), which cannot
// rely on a Go-call trampoline's own post-exit tail doing this: unlike
// every other exit code, a throw's control transfer jumps directly into an
// arbitrary landing pad (afterGoFunctionCallEntrypoint resumes *inside*
// the throw trampoline's own tail, which is unreachable here since the
// destination isn't goCallReturnAddress).
func (m *machine) CompileThrowTransferRegisterRestore() []byte {
	cur := m.allocateInstr()
	cur.asNop0()
	m.rootInstr = cur

	cur = m.restoreRegistersInExecutionContext(cur, calleeSavedRegistersSorted)

	ret := m.allocateInstr()
	ret.asRet()
	linkInstr(cur, ret)

	m.encode(m.rootInstr)
	return m.compiler.Buf()
}

func (m *machine) addsAddOrSubStackPointer(cur *instruction, rd regalloc.VReg, diff int64, add bool) *instruction {
	m.pendingInstructions = m.pendingInstructions[:0]
	m.insertAddOrSubStackPointer(rd, diff, add)
	for _, inserted := range m.pendingInstructions {
		cur = linkInstr(cur, inserted)
	}
	return cur
}
