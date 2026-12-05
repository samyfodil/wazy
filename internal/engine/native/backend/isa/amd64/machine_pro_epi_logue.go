package amd64

import (
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
)

// PostRegAlloc implements backend.Machine.
func (m *machine) PostRegAlloc() {
	m.setupPrologue()
	m.postRegAlloc()
	m.dropDeadConstants()
	m.foldReloads()
	m.emitTrapIslands()
	m.emitPreemptIslands()
	m.threadJumps()
}

// emitPreemptIslands materializes the out-of-line halves of masked preemption
// checks after everything else in the function:
//
//	island:
//		testb $0x80, 7(%preempt)
//		jnz  <slow>
//		test %counter, %counter   ;; see foldZeroExit
//		jz   <exit>
//		jmp  <back>
//
// It runs after register allocation and takes no register: the slow block and
// the loop both expect exactly the registers the masked test left.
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
		nop := m.allocateInstr().asNop0WithLabel(pi.l)
		pos := m.labelPositionPool.GetOrAllocate(int(pi.l))
		pos.begin, pos.end = nop, nop
		cur = linkInstr(cur, nop)
		cur = linkInstr(cur, m.allocateInstr().asPreemptCheck(m.preemptWordTop()))
		cur = linkInstr(cur, m.allocateInstr().asJmpIf(condNZ, newOperandLabel(pi.slow)))
		if test, exit := m.foldZeroExit(pi); test != nil {
			cur = linkInstr(cur, test)
			cur = linkInstr(cur, m.allocateInstr().asJmpIf(condZ, newOperandLabel(exit)))
		}
		cur = linkInstr(cur, m.allocateInstr().asJmp(newOperandLabel(pi.back)))
	}
	// Extend the last block over the islands, so that encoding walks them.
	lastPos.end = cur
}

// foldZeroExit moves the exit test of a loop that counts down to zero into its
// preemption island, when it is the first thing after the masked check:
//
//		test $mask, %r
//		jz   <island>
//	back:
//		test %r, %r      ;; or cmp $0, %r
//		jz   <exit>
//
// Whenever %r is zero its masked bits are too, so the island sees every exit, and
// the loop pays for neither the exit test nor the check. It returns a copy of the
// test for the island, leaving nops in the loop, and the exit label, or nil if
// the shape is not there.
func (m *machine) foldZeroExit(pi preemptIsland) (*instruction, label) {
	r := pi.test.op2.reg().RealReg()
	t := pi.backInstr.next
	for t != nil && t.kind == nop0 {
		t = t.next
	}
	if t == nil || t.kind != cmpRmiR || t.op2.reg().RealReg() != r {
		return nil, 0
	}
	switch {
	case t.u1 == 0 && t.op1.kind == operandKindReg && t.op1.reg().RealReg() == r: // test %r, %r
	case t.u1 == 1 && t.op1.kind == operandKindImm32 && t.op1.imm32() == 0: // cmp $0, %r
	default:
		return nil, 0
	}
	j := t.next
	if j == nil || j.kind != jmpIf || cond(j.u1) != condZ || j.next == nil {
		return nil, 0
	}
	switch j.next.kind {
	case jmpIf, setcc, cmove:
		return nil, 0 // reads the flags the test set
	}
	moved := m.allocateInstr()
	*moved = *t
	moved.prev, moved.next = nil, nil
	exit := j.op1.label()
	// In place rather than unlinked: either may end its block.
	t.asNop0WithLabel(labelInvalid)
	j.asNop0WithLabel(labelInvalid)
	return moved, exit
}

// emitTrapIslands materializes the shared trap islands allocated by
// lowerExitIfTrueWithCodeShared at the end of the function body. Islands are
// only ever branched to (never fallen into) and never return, so they can be
// emitted after register allocation using real registers only: the execution
// context is in execCtxArgVReg, or reloaded from the reserved ctx slot (written
// once in the prologue, see needsCtxSlot) into RAX, and RBP serves as scratch —
// both are dead on a path that exits the function (the original RBP is stored
// for unwinding before it is clobbered).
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
		nop := m.allocateInstr().asNop0WithLabel(ti.l)
		pos := m.labelPositionPool.GetOrAllocate(int(ti.l))
		pos.begin, pos.end = nop, nop
		cur = linkInstr(cur, nop)
		if ti.src.Valid() {
			cur = linkInstr(cur, m.allocateInstr().asEmitSourceOffsetInfo(ti.src))
		}

		// A function that writes the register the execution context came in reloads it from the
		// reserved ctx slot.
		ctx := execCtxArgVReg
		if !m.execCtxKept() {
			execOff, _ := m.EhCtxSlotOffsets()
			reload := m.allocateInstr().asMov64MR(
				newOperandMem(m.newAmodeImmReg(uint32(execOff), rspVReg)),
				raxVReg,
			)
			cur = linkInstr(cur, reload)
			ctx = raxVReg
		}

		// Save RSP and the original RBP (before RBP is used as scratch), and
		// store the exit code.
		saveRsp, saveRbp, setExitCode := m.allocateExitInstructions(ctx, rbpVReg)
		cur = linkInstr(cur, saveRsp)
		cur = linkInstr(cur, saveRbp)
		cur = linkInstr(cur, m.allocateInstr().asImm(rbpVReg, uint64(ti.code), false))
		cur = linkInstr(cur, setExitCode)

		// Record the address of this exit.
		addrNop, addrLabel := m.allocateBrTarget()
		cur = linkInstr(cur, addrNop)
		cur = linkInstr(cur, m.allocateInstr().asLEA(newOperandLabel(addrLabel), rbpVReg, true))
		saveRip := m.allocateInstr().asMovRM(
			rbpVReg,
			newOperandMem(m.newAmodeImmReg(nativeapi.ExecutionContextOffsetGoCallReturnAddress.U32(), ctx)),
			8,
		)
		cur = linkInstr(cur, saveRip)

		cur = linkInstr(cur, m.allocateExitSeq(ctx))
	}

	// Extend the last block to cover the islands so that encoding and label
	// resolution walk over them.
	lastPos.end = cur
}

func (m *machine) setupPrologue() {
	cur := m.rootInstr
	prevInitInst := cur.next

	// At this point, we have the stack layout as follows:
	//
	//                   (high address)
	//                 +-----------------+ <----- RBP (somewhere in the middle of the stack)
	//                 |     .......     |
	//                 |      ret Y      |
	//                 |     .......     |
	//                 |      ret 0      |
	//                 |      arg X      |
	//                 |     .......     |
	//                 |      arg 1      |
	//                 |      arg 0      |
	//                 |   Return Addr   |
	//       RSP ----> +-----------------+
	//                    (low address)

	// First, we push the RBP, and update the RBP to the current RSP.
	//
	//                   (high address)                     (high address)
	//       RBP ----> +-----------------+                +-----------------+
	//                 |     .......     |                |     .......     |
	//                 |      ret Y      |                |      ret Y      |
	//                 |     .......     |                |     .......     |
	//                 |      ret 0      |                |      ret 0      |
	//                 |      arg X      |                |      arg X      |
	//                 |     .......     |     ====>      |     .......     |
	//                 |      arg 1      |                |      arg 1      |
	//                 |      arg 0      |                |      arg 0      |
	//                 |   Return Addr   |                |   Return Addr   |
	//       RSP ----> +-----------------+                |    Caller_RBP   |
	//                    (low address)                   +-----------------+ <----- RSP, RBP
	//
	cur = m.setupRBPRSP(cur)

	if !m.stackBoundsCheckDisabled && !m.canSkipStackBoundsCheck() {
		cur = m.insertStackBoundsCheck(m.requiredStackSize(), execCtxArgVReg, cur)
	}

	//
	//            (high address)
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
	//          |   Return Addr   |                  |   Return Addr   |
	//          |    Caller_RBP   |      ====>       |    Caller_RBP   |
	// RBP,RSP->+-----------------+                  +-----------------+ <----- RBP
	//             (low address)                     |   clobbered M   |
	//                                               |   clobbered 1   |
	//                                               |   ...........   |
	//                                               |   clobbered 0   |
	//                                               +-----------------+ <----- RSP
	//
	if regs := m.clobberedRegs; len(regs) > 0 {
		for i := len(regs) - 1; i >= 0; i-- { // Reverse order.
			if regs[i].RegType() == regalloc.RegTypeInt {
				cur = linkInstr(cur, m.allocateInstr().asPush64(newOperandReg(regs[i])))
				continue
			}
			// PUSH cannot take an XMM register, so they get slots reserved by hand. Reserve a
			// whole run of them with one SUB and store at displacements, rather than one SUB
			// each: the slot addresses are the same either way.
			run := i
			for run > 0 && regs[run-1].RegType() != regalloc.RegTypeInt {
				run--
			}
			cur = m.addRSP(int32(-16*(i-run+1)), cur)
			for j := run; j <= i; j++ {
				cur = linkInstr(cur, m.allocateInstr().asXmmMovRM(
					sseOpcodeMovdqu, regs[j], newOperandMem(m.newAmodeImmReg(uint32(16*(j-run)), rspVReg)),
				))
			}
			i = run
		}
	}

	if size := m.spillSlotSize; size > 0 {
		// Simply decrease the RSP to allocate the spill slots.
		// 		sub $size, %rsp
		cur = linkInstr(cur, m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(uint32(size)), rspVReg, true))

		// At this point, we have the stack layout as follows:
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
		//          |   ReturnAddress |
		//          |   Caller_RBP    |
		//          +-----------------+ <--- RBP
		//          |    clobbered M  |
		//          |   ............  |
		//          |    clobbered 1  |
		//          |    clobbered 0  |
		//          |   spill slot N  |
		//          |   ............  |
		//          |   spill slot 0  |
		//          +-----------------+ <--- RSP
		//             (low address)
	}

	// Store the context registers into the reserved fixed slots at the bottom
	// of the spill region. RegAlloc reserved ehCtxReservedSlotSize bytes there,
	// so RSP now points at them. execCtx is reloaded by the shared trap islands
	// and the yields of a function that does not pin it; moduleCtx is only
	// needed by the P3.0 EH path. The context registers still hold the context
	// pointers here: nothing before the function's body writes them.
	if m.needsCtxSlot() {
		execOff, modOff := m.EhCtxSlotOffsets()
		cur = linkInstr(cur, m.allocateInstr().asMovRM(execCtxArgVReg, newOperandMem(m.newAmodeImmReg(uint32(execOff), rspVReg)), 8))
		if m.hasEHContext {
			cur = linkInstr(cur, m.allocateInstr().asMovRM(moduleCtxArgVReg, newOperandMem(m.newAmodeImmReg(uint32(modOff), rspVReg)), 8))
		}
	}

	linkInstr(cur, prevInitInst)
}

// postRegAlloc does multiple things while walking through the instructions:
// 1. Inserts the epilogue code.
// 2. Removes the redundant copy instruction.
// 3. Inserts the dec/inc RSP instruction right before/after the call instruction.
// 4. Lowering that is supposed to be done after regalloc.
func (m *machine) postRegAlloc() {
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		switch k := cur.kind; k {
		case ret:
			m.setupEpilogueAfter(cur.prev)
			continue
		case fcvtToSintSequence, fcvtToUintSequence:
			m.pendingInstructions = m.pendingInstructions[:0]
			if k == fcvtToSintSequence {
				m.lowerFcvtToSintSequenceAfterRegalloc(cur)
			} else {
				m.lowerFcvtToUintSequenceAfterRegalloc(cur)
			}
			prev := cur.prev
			next := cur.next
			cur := prev
			for _, instr := range m.pendingInstructions {
				cur = linkInstr(cur, instr)
			}
			linkInstr(cur, next)
			continue
		case xmmCMov:
			m.pendingInstructions = m.pendingInstructions[:0]
			m.lowerXmmCmovAfterRegAlloc(cur)
			prev := cur.prev
			next := cur.next
			cur := prev
			for _, instr := range m.pendingInstructions {
				cur = linkInstr(cur, instr)
			}
			linkInstr(cur, next)
			continue
		case idivRemSequence:
			m.pendingInstructions = m.pendingInstructions[:0]
			m.lowerIDivRemSequenceAfterRegAlloc(cur)
			prev := cur.prev
			next := cur.next
			cur := prev
			for _, instr := range m.pendingInstructions {
				cur = linkInstr(cur, instr)
			}
			linkInstr(cur, next)
			continue
		case call, callIndirect:
			// At this point, reg alloc is done, therefore we can safely insert dec/inc RPS instruction
			// right before/after the call instruction. If this is done before reg alloc, the stack slot
			// can point to the wrong location and therefore results in a wrong value.
			call := cur
			next := call.next
			_, _, _, _, size := backend.ABIInfoFromUint64(call.u2)
			if size > 0 {
				dec := m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(size), rspVReg, true)
				linkInstr(call.prev, dec)
				linkInstr(dec, call)
				inc := m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandImm32(size), rspVReg, true)
				linkInstr(call, inc)
				linkInstr(inc, next)
			}
			continue
		case tailCall, tailCallIndirect:
			// At this point, reg alloc is done, therefore we can safely insert dec RPS instruction
			// right before the tail call (jump) instruction. If this is done before reg alloc, the stack slot
			// can point to the wrong location and therefore results in a wrong value.
			tailCall := cur
			_, _, _, _, size := backend.ABIInfoFromUint64(tailCall.u2)
			if size > 0 {
				dec := m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(size), rspVReg, true)
				linkInstr(tailCall.prev, dec)
				linkInstr(dec, tailCall)
			}
			// In a tail call, we insert the epilogue before the jump instruction.
			m.setupEpilogueAfter(tailCall.prev)
			// If this has been encoded as a proper tail call, we can remove the trailing instructions
			// For details, see internal/engine/RATIONALE.md
			m.removeUntilRet(cur.next)
			continue
		}

		// Removes the redundant copy instruction.
		if cur.IsCopy() && cur.op1.reg().RealReg() == cur.op2.reg().RealReg() {
			prev, next := cur.prev, cur.next
			// Remove the copy instruction.
			prev.next = next
			if next != nil {
				next.prev = prev
			}
		}
	}
}

func (m *machine) setupEpilogueAfter(cur *instruction) {
	prevNext := cur.next

	// At this point, we have the stack layout as follows:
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
	//          |   ReturnAddress |
	//          |   Caller_RBP    |
	//          +-----------------+ <--- RBP
	//          |    clobbered M  |
	//          |   ............  |
	//          |    clobbered 1  |
	//          |    clobbered 0  |
	//          |   spill slot N  |
	//          |   ............  |
	//          |   spill slot 0  |
	//          +-----------------+ <--- RSP
	//             (low address)

	if size := m.spillSlotSize; size > 0 && len(m.clobberedRegs) > 0 {
		// Simply increase the RSP to free the spill slots, for the clobbered registers to be popped. With
		// none, restoring RSP from RBP below frees them.
		// 		add $size, %rsp
		cur = linkInstr(cur, m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandImm32(uint32(size)), rspVReg, true))
	}

	//
	//             (high address)
	//            +-----------------+                     +-----------------+
	//            |     .......     |                     |     .......     |
	//            |      ret Y      |                     |      ret Y      |
	//            |     .......     |                     |     .......     |
	//            |      ret 0      |                     |      ret 0      |
	//            |      arg X      |                     |      arg X      |
	//            |     .......     |                     |     .......     |
	//            |      arg 1      |                     |      arg 1      |
	//            |      arg 0      |                     |      arg 0      |
	//            |   ReturnAddress |                     |   ReturnAddress |
	//            |    Caller_RBP   |                     |    Caller_RBP   |
	//   RBP ---> +-----------------+      ========>      +-----------------+ <---- RSP, RBP
	//            |    clobbered M  |
	//            |   ............  |
	//            |    clobbered 1  |
	//            |    clobbered 0  |
	//   RSP ---> +-----------------+
	//               (low address)
	//
	if regs := m.clobberedRegs; len(regs) > 0 {
		for i := 0; i < len(regs); i++ {
			if regs[i].RegType() == regalloc.RegTypeInt {
				cur = linkInstr(cur, m.allocateInstr().asPop64(regs[i]))
				continue
			}
			// POP cannot take an XMM register; mirror the prologue's single reservation
			// per run with a single release.
			run := i
			for run+1 < len(regs) && regs[run+1].RegType() != regalloc.RegTypeInt {
				run++
			}
			for j := i; j <= run; j++ {
				cur = linkInstr(cur, m.allocateInstr().asXmmUnaryRmR(
					sseOpcodeMovdqu, newOperandMem(m.newAmodeImmReg(uint32(16*(j-i)), rspVReg)), regs[j],
				))
			}
			cur = m.addRSP(int32(16*(run-i+1)), cur)
			i = run
		}
	}

	// Now roll back the RSP to RBP, and pop the caller's RBP.
	cur = m.revertRBPRSP(cur)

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

func (m *machine) addRSP(offset int32, cur *instruction) *instruction {
	if offset == 0 {
		return cur
	}
	opcode := aluRmiROpcodeAdd
	if offset < 0 {
		opcode = aluRmiROpcodeSub
		offset = -offset
	}
	return linkInstr(cur, m.allocateInstr().asAluRmiR(opcode, newOperandImm32(uint32(offset)), rspVReg, true))
}

func (m *machine) setupRBPRSP(cur *instruction) *instruction {
	cur = linkInstr(cur, m.allocateInstr().asPush64(newOperandReg(rbpVReg)))
	cur = linkInstr(cur, m.allocateInstr().asMovRR(rspVReg, rbpVReg, true))
	return cur
}

func (m *machine) revertRBPRSP(cur *instruction) *instruction {
	cur = linkInstr(cur, m.allocateInstr().asMovRR(rbpVReg, rspVReg, true))
	cur = linkInstr(cur, m.allocateInstr().asPop64(rbpVReg))
	return cur
}
