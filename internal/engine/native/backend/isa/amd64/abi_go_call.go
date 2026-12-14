package amd64

import (
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

var calleeSavedVRegs = []regalloc.VReg{
	rdxVReg, r12VReg, r13VReg, r14VReg, r15VReg,
	xmm8VReg, xmm9VReg, xmm10VReg, xmm11VReg, xmm12VReg, xmm13VReg, xmm14VReg, xmm15VReg,
}

// CompileGoFunctionTrampoline implements backend.Machine.
func (m *machine) CompileGoFunctionTrampoline(exitCode nativeapi.ExitCode, sig *ssa.Signature, needModuleContextPtr bool) []byte {
	argBegin := 1 // Skips exec context by default.
	if needModuleContextPtr {
		argBegin++
	}

	abi := &backend.FunctionABI{}
	abi.Init(sig, intArgResultRegs, floatArgResultRegs)
	m.currentABI = abi

	cur := m.allocateNop()
	m.rootInstr = cur

	// Execution context is the first argument, but of a host function, which wasm functions call, in
	// execCtxArgVReg.
	execCtrPtr := raxVReg
	if needModuleContextPtr {
		cur = linkInstr(cur, m.allocateInstr().asMovRR(execCtxArgVReg, execCtrPtr, true))
	}

	// First we update RBP and RSP just like the normal prologue.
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

	goSliceSizeAligned, goSliceSizeAlignedUnaligned := backend.GoFunctionCallRequiredStackSize(sig, argBegin)
	// H7: every wasm frame's prologue check reserves
	// backend.StackBoundsCheckMarginBytes of guaranteed slack below its own
	// frame base at every call site it makes (see the invariant proof on
	// that constant). So whenever this trampoline's own real stack usage
	// (the Go arg/result slice + the 8 bytes of size-field bookkeeping
	// pushed below it) fits within that margin, entering this trampoline
	// can never underflow the stack buffer, and the check/grow-call
	// sequence below can be skipped entirely. Larger (rare, huge-arity)
	// signatures keep the full check, exactly as before.
	requiredStackSizeForGoCall := goSliceSizeAligned + 8 // size of the Go slice, incl. the pushed slice-size field.
	if requiredStackSizeForGoCall > backend.StackBoundsCheckMarginBytes {
		cur = m.insertStackBoundsCheck(requiredStackSizeForGoCall, execCtrPtr, cur)
	}

	// Save the callee saved registers.
	cur = m.saveRegistersInExecutionContext(cur, execCtrPtr, calleeSavedVRegs)

	if needModuleContextPtr {
		moduleCtrPtr := moduleCtxArgVReg
		mem := m.newAmodeImmReg(
			nativeapi.ExecutionContextOffsetGoFunctionCallCalleeModuleContextOpaque.U32(),
			execCtrPtr)
		store := m.allocateInstr().asMovRM(moduleCtrPtr, newOperandMem(mem), 8)
		cur = linkInstr(cur, store)
	}

	// Now let's advance the RSP to the stack slot for the arguments.
	//
	//                (high address)                     (high address)
	//              +-----------------+               +-----------------+
	//              |     .......     |               |     .......     |
	//              |      ret Y      |               |      ret Y      |
	//              |     .......     |               |     .......     |
	//              |      ret 0      |               |      ret 0      |
	//              |      arg X      |               |      arg X      |
	//              |     .......     |   =======>    |     .......     |
	//              |      arg 1      |               |      arg 1      |
	//              |      arg 0      |               |      arg 0      |
	//              |   Return Addr   |               |   Return Addr   |
	//              |    Caller_RBP   |               |    Caller_RBP   |
	//  RBP,RSP --> +-----------------+               +-----------------+ <----- RBP
	//                 (low address)                  |  arg[N]/ret[M]  |
	//                                                |    ..........   |
	//                                                |  arg[1]/ret[1]  |
	//                                                |  arg[0]/ret[0]  |
	//                                                +-----------------+ <----- RSP
	//                                                   (low address)
	//
	// where the region of "arg[0]/ret[0] ... arg[N]/ret[M]" is the stack used by the Go functions,
	// therefore will be accessed as the usual []uint64. So that's where we need to pass/receive
	// the arguments/return values to/from Go function.
	cur = m.addRSP(-int32(goSliceSizeAligned), cur)

	// Next, we need to store all the arguments to the stack in the typical Wasm stack style.
	var offsetInGoSlice int32
	for i := range abi.Args[argBegin:] {
		arg := &abi.Args[argBegin+i]
		var v regalloc.VReg
		if arg.Kind == backend.ABIArgKindReg {
			v = arg.Reg
		} else {
			// We have saved callee saved registers, so we can use them.
			if arg.Type.IsInt() {
				v = r15VReg
			} else {
				v = xmm15VReg
			}
			mem := newOperandMem(m.newAmodeImmReg(uint32(arg.Offset+16 /* to skip caller_rbp and ret_addr */), rbpVReg))
			load := m.allocateInstr()
			switch arg.Type {
			case ssa.TypeI32:
				load.asMovzxRmR(extModeLQ, mem, v)
			case ssa.TypeI64:
				load.asMov64MR(mem, v)
			case ssa.TypeF32:
				load.asXmmUnaryRmR(sseOpcodeMovss, mem, v)
			case ssa.TypeF64:
				load.asXmmUnaryRmR(sseOpcodeMovsd, mem, v)
			case ssa.TypeV128:
				load.asXmmUnaryRmR(sseOpcodeMovdqu, mem, v)
			default:
				panic("BUG")
			}
			cur = linkInstr(cur, load)
		}

		store := m.allocateInstr()
		mem := newOperandMem(m.newAmodeImmReg(uint32(offsetInGoSlice), rspVReg))
		switch arg.Type {
		case ssa.TypeI32:
			store.asMovRM(v, mem, 4)
			offsetInGoSlice += 8 // always uint64 rep.
		case ssa.TypeI64:
			store.asMovRM(v, mem, 8)
			offsetInGoSlice += 8
		case ssa.TypeF32:
			store.asXmmMovRM(sseOpcodeMovss, v, mem)
			offsetInGoSlice += 8 // always uint64 rep.
		case ssa.TypeF64:
			store.asXmmMovRM(sseOpcodeMovsd, v, mem)
			offsetInGoSlice += 8
		case ssa.TypeV128:
			store.asXmmMovRM(sseOpcodeMovdqu, v, mem)
			offsetInGoSlice += 16
		default:
			panic("BUG")
		}
		cur = linkInstr(cur, store)
	}

	// Finally we push the size of the slice to the stack so the stack looks like:
	//
	//          (high address)
	//       +-----------------+
	//       |     .......     |
	//       |      ret Y      |
	//       |     .......     |
	//       |      ret 0      |
	//       |      arg X      |
	//       |     .......     |
	//       |      arg 1      |
	//       |      arg 0      |
	//       |   Return Addr   |
	//       |    Caller_RBP   |
	//       +-----------------+ <----- RBP
	//       |  arg[N]/ret[M]  |
	//       |    ..........   |
	//       |  arg[1]/ret[1]  |
	//       |  arg[0]/ret[0]  |
	//       |    slice size   |
	//       +-----------------+ <----- RSP
	//         (low address)
	//
	// 		push $sliceSize
	cur = linkInstr(cur, m.allocateInstr().asPush64(newOperandImm32(uint32(goSliceSizeAlignedUnaligned))))

	// Load the exitCode to the register.
	exitCodeReg := r12VReg // Callee saved which is already saved.
	cur = linkInstr(cur, m.allocateInstr().asImm(exitCodeReg, uint64(exitCode), false))

	saveRsp, saveRbp, setExitCode := m.allocateExitInstructions(execCtrPtr, exitCodeReg)
	cur = linkInstr(cur, setExitCode)
	cur = linkInstr(cur, saveRsp)
	cur = linkInstr(cur, saveRbp)

	// Ready to exit the execution. A host function's call goes to the host bridge rather than back to
	// the Go code that entered; see native.hostDispatch.
	code := exitCode & nativeapi.ExitCodeMask
	bridge := code == nativeapi.ExitCodeCallGoFunction || code == nativeapi.ExitCodeCallGoModuleFunction
	cur = m.storeReturnAddressAndExit(cur, execCtrPtr, bridge)

	// We don't need the slice size anymore, so pop it.
	cur = m.addRSP(8, cur)

	// Ready to set up the results.
	offsetInGoSlice = 0
	// To avoid overwriting with the execution context pointer by the result, we need to track the offset,
	// and defer the restoration of the result to the end of this function.
	var argOverlapWithExecCtxOffset int32 = -1
	var argOverlapWithExecCtxType ssa.Type
	for i := range abi.Rets {
		r := &abi.Rets[i]
		var v regalloc.VReg
		isRegResult := r.Kind == backend.ABIArgKindReg
		if isRegResult {
			v = r.Reg
			if v.RealReg() == execCtrPtr.RealReg() {
				argOverlapWithExecCtxOffset, argOverlapWithExecCtxType = offsetInGoSlice, r.Type
				offsetInGoSlice += 8 // always uint64 rep.
				continue
			}
		} else {
			if r.Type.IsInt() {
				v = r15VReg
			} else {
				v = xmm15VReg
			}
		}

		load := m.allocateInstr()
		mem := newOperandMem(m.newAmodeImmReg(uint32(offsetInGoSlice), rspVReg))
		switch r.Type {
		case ssa.TypeI32:
			load.asMovzxRmR(extModeLQ, mem, v)
			offsetInGoSlice += 8 // always uint64 rep.
		case ssa.TypeI64:
			load.asMov64MR(mem, v)
			offsetInGoSlice += 8
		case ssa.TypeF32:
			load.asXmmUnaryRmR(sseOpcodeMovss, mem, v)
			offsetInGoSlice += 8 // always uint64 rep.
		case ssa.TypeF64:
			load.asXmmUnaryRmR(sseOpcodeMovsd, mem, v)
			offsetInGoSlice += 8
		case ssa.TypeV128:
			load.asXmmUnaryRmR(sseOpcodeMovdqu, mem, v)
			offsetInGoSlice += 16
		default:
			panic("BUG")
		}
		cur = linkInstr(cur, load)

		if !isRegResult {
			// We need to store it back to the result slot above rbp.
			store := m.allocateInstr()
			mem := newOperandMem(m.newAmodeImmReg(uint32(abi.ArgStackSize+r.Offset+16 /* to skip caller_rbp and ret_addr */), rbpVReg))
			switch r.Type {
			case ssa.TypeI32:
				store.asMovRM(v, mem, 4)
			case ssa.TypeI64:
				store.asMovRM(v, mem, 8)
			case ssa.TypeF32:
				store.asXmmMovRM(sseOpcodeMovss, v, mem)
			case ssa.TypeF64:
				store.asXmmMovRM(sseOpcodeMovsd, v, mem)
			case ssa.TypeV128:
				store.asXmmMovRM(sseOpcodeMovdqu, v, mem)
			default:
				panic("BUG")
			}
			cur = linkInstr(cur, store)
		}
	}

	// Before return, we need to restore the callee saved registers.
	cur = m.restoreRegistersInExecutionContext(cur, execCtrPtr, calleeSavedVRegs)
	if argOverlapWithExecCtxOffset >= 0 {
		// At this point execCtt is not used anymore, so we can finally store the
		// result to the register which overlaps with the execution context pointer.
		mem := newOperandMem(m.newAmodeImmReg(uint32(argOverlapWithExecCtxOffset), rspVReg))
		load := m.allocateInstr()
		if argOverlapWithExecCtxType == ssa.TypeI32 {
			// Like every other i32, with bits 63:32 zero whatever Go left in the slot's upper half.
			load.asMovzxRmR(extModeLQ, mem, execCtrPtr)
		} else {
			load.asMov64MR(mem, execCtrPtr)
		}
		cur = linkInstr(cur, load)
	}

	// Finally ready to return.
	cur = m.revertRBPRSP(cur)
	linkInstr(cur, m.allocateInstr().asRet())

	m.encodeWithoutSSA(m.rootInstr)
	return m.c.Buf()
}

func (m *machine) saveRegistersInExecutionContext(cur *instruction, execCtx regalloc.VReg, regs []regalloc.VReg) *instruction {
	offset := nativeapi.ExecutionContextOffsetSavedRegistersBegin.I64()
	nativeapi.AssertSavedRegistersFit(offset + int64(len(regs))*16)
	for _, v := range regs {
		store := m.allocateInstr()
		mem := newOperandMem(m.newAmodeImmReg(uint32(offset), execCtx))
		switch v.RegType() {
		case regalloc.RegTypeInt:
			store.asMovRM(v, mem, 8)
		case regalloc.RegTypeFloat:
			store.asXmmMovRM(sseOpcodeMovdqu, v, mem)
		default:
			panic("BUG")
		}
		cur = linkInstr(cur, store)
		offset += 16 // See execution context struct. Each register is 16 bytes-aligned unconditionally.
	}
	return cur
}

func (m *machine) restoreRegistersInExecutionContext(cur *instruction, execCtx regalloc.VReg, regs []regalloc.VReg) *instruction {
	offset := nativeapi.ExecutionContextOffsetSavedRegistersBegin.I64()
	nativeapi.AssertSavedRegistersFit(offset + int64(len(regs))*16)
	for _, v := range regs {
		load := m.allocateInstr()
		mem := newOperandMem(m.newAmodeImmReg(uint32(offset), execCtx))
		switch v.RegType() {
		case regalloc.RegTypeInt:
			load.asMov64MR(mem, v)
		case regalloc.RegTypeFloat:
			load.asXmmUnaryRmR(sseOpcodeMovdqu, mem, v)
		default:
			panic("BUG")
		}
		cur = linkInstr(cur, load)
		offset += 16 // See execution context struct. Each register is 16 bytes-aligned unconditionally.
	}
	return cur
}

// storeReturnAddressAndExit exits to the Go code that entered, or, with bridge, to the host bridge.
func (m *machine) storeReturnAddressAndExit(cur *instruction, execCtx regalloc.VReg, bridge bool) *instruction {
	readRip := m.allocateInstr()
	cur = linkInstr(cur, readRip)

	ripReg := r12VReg // Callee saved which is already saved.
	saveRip := m.allocateInstr().asMovRM(
		ripReg,
		newOperandMem(m.newAmodeImmReg(nativeapi.ExecutionContextOffsetGoCallReturnAddress.U32(), execCtx)),
		8,
	)
	cur = linkInstr(cur, saveRip)

	exit := m.allocateExitSeq(execCtx)
	if bridge {
		exit.u1 = 1
	}
	cur = linkInstr(cur, exit)

	nop, l := m.allocateBrTarget()
	cur = linkInstr(cur, nop)
	readRip.asLEA(newOperandLabel(l), ripReg, true)
	return cur
}

// saveRequiredRegs is the set of registers that must be saved/restored during growing stack when there's insufficient
// stack space left. Basically this is the all allocatable registers except for RSP and RBP, and RAX which contains the
// execution context pointer whenever the sequence is entered, and which no wasm function takes an argument in.
var stackGrowSaveVRegs = []regalloc.VReg{
	rdxVReg, r12VReg, r13VReg, r14VReg, r15VReg,
	rcxVReg, rbxVReg, rsiVReg, rdiVReg, r8VReg, r9VReg, r10VReg, r11VReg,
	xmm8VReg, xmm9VReg, xmm10VReg, xmm11VReg, xmm12VReg, xmm13VReg, xmm14VReg, xmm15VReg,
	xmm0VReg, xmm1VReg, xmm2VReg, xmm3VReg, xmm4VReg, xmm5VReg, xmm6VReg, xmm7VReg,
}

// CompileStackGrowCallSequence implements backend.Machine.
func (m *machine) CompileStackGrowCallSequence() []byte {
	cur := m.allocateNop()
	m.rootInstr = cur

	cur = m.setupRBPRSP(cur)

	// Execution context is always the first argument.
	execCtrPtr := raxVReg

	// Save the callee saved and argument registers.
	cur = m.saveRegistersInExecutionContext(cur, execCtrPtr, stackGrowSaveVRegs)

	// Load the exitCode to the register.
	exitCodeReg := r12VReg // Already saved.
	cur = linkInstr(cur, m.allocateInstr().asImm(exitCodeReg, uint64(nativeapi.ExitCodeGrowStack), false))

	saveRsp, saveRbp, setExitCode := m.allocateExitInstructions(execCtrPtr, exitCodeReg)
	cur = linkInstr(cur, setExitCode)
	cur = linkInstr(cur, saveRsp)
	cur = linkInstr(cur, saveRbp)

	// Ready to exit the execution.
	cur = m.storeReturnAddressAndExit(cur, execCtrPtr, false)

	// After the exit, restore the saved registers.
	cur = m.restoreRegistersInExecutionContext(cur, execCtrPtr, stackGrowSaveVRegs)

	// Finally ready to return.
	cur = m.revertRBPRSP(cur)
	linkInstr(cur, m.allocateInstr().asRet())

	m.encodeWithoutSSA(m.rootInstr)
	return m.c.Buf()
}

// yieldSavedVRegs are the registers the yield trampoline keeps in the execution
// context's savedRegisters, slot i for the i-th: RAX and the rest of what the stack
// grow trampoline saves, which is every register but RSP and RBP.
var yieldSavedVRegs = append([]regalloc.VReg{raxVReg}, stackGrowSaveVRegs...)

// CompileYieldTrampoline implements backend.Machine. The caller has pushed the
// execution context above the return address (see yield), and any register may
// hold a live value.
func (m *machine) CompileYieldTrampoline() []byte {
	cur := m.allocateNop()
	m.rootInstr = cur
	cur = m.setupRBPRSP(cur)

	// RAX is parked on the stack to take the execution context, then moved to its
	// slot through RCX, once RCX is saved.
	execCtx := raxVReg
	cur = linkInstr(cur, m.allocateInstr().asPush64(newOperandReg(raxVReg)))
	cur = linkInstr(cur, m.allocateInstr().asMov64MR(newOperandMem(m.newAmodeImmReg(16, rbpVReg)), execCtx))
	cur = m.saveOrRestoreYieldRegisters(cur, execCtx, true)
	cur = linkInstr(cur, m.allocateInstr().asPop64(rcxVReg))
	cur = linkInstr(cur, m.allocateInstr().asMovRM(rcxVReg, newOperandMem(m.yieldSlot(0, execCtx)), 8))

	exitCodeReg := r12VReg // Already saved.
	cur = linkInstr(cur, m.allocateInstr().asImm(exitCodeReg, uint64(nativeapi.ExitCodeCheckModuleExitCode), false))
	saveRsp, saveRbp, setExitCode := m.allocateExitInstructions(execCtx, exitCodeReg)
	cur = linkInstr(cur, setExitCode)
	cur = linkInstr(cur, saveRsp)
	cur = linkInstr(cur, saveRbp)
	cur = m.storeReturnAddressAndExit(cur, execCtx, false)

	// Go comes back with the execution context in RAX, whose own value is restored last.
	cur = m.saveOrRestoreYieldRegisters(cur, execCtx, false)
	cur = linkInstr(cur, m.allocateInstr().asMov64MR(newOperandMem(m.yieldSlot(0, execCtx)), raxVReg))

	cur = m.revertRBPRSP(cur)
	linkInstr(cur, m.allocateInstr().asRet())

	m.encodeWithoutSSA(m.rootInstr)
	return m.c.Buf()
}

// saveOrRestoreYieldRegisters saves or restores yieldSavedVRegs but RAX, which the
// trampoline handles itself.
func (m *machine) saveOrRestoreYieldRegisters(cur *instruction, execCtx regalloc.VReg, save bool) *instruction {
	for i, v := range yieldSavedVRegs {
		if v == raxVReg {
			continue
		}
		mem := newOperandMem(m.yieldSlot(i, execCtx))
		instr := m.allocateInstr()
		switch {
		case v.RegType() == regalloc.RegTypeInt && save:
			instr.asMovRM(v, mem, 8)
		case v.RegType() == regalloc.RegTypeInt:
			instr.asMov64MR(mem, v)
		case save:
			instr.asXmmMovRM(sseOpcodeMovdqu, v, mem)
		default:
			instr.asXmmUnaryRmR(sseOpcodeMovdqu, mem, v)
		}
		cur = linkInstr(cur, instr)
	}
	return cur
}

// yieldSlot is the address of yieldSavedVRegs[i]'s slot in savedRegisters.
func (m *machine) yieldSlot(i int, execCtx regalloc.VReg) *amode {
	offset := nativeapi.ExecutionContextOffsetSavedRegistersBegin.I64() + int64(i)*16
	nativeapi.AssertSavedRegistersFit(offset + 16)
	return m.newAmodeImmReg(uint32(offset), execCtx)
}

// CompileThrowTransferRegisterRestore implements backend.Machine. It
// produces a tiny callable (CALL-then-RET) blob that restores the
// callee-saved registers from native.executionContext.savedRegisters
// (execCtx passed in RAX, matching every other Go-call trampoline's
// convention) and returns. Needs no RBP/RSP frame of its own: it touches
// no stack, only loads from [RAX+offset] into fixed registers.
//
// Used only by the throw-time control transfer
// (afterThrowTransferEntrypoint / (*callEngine).handleThrow), which cannot
// rely on a Go-call trampoline's own post-exit tail doing this: unlike
// every other exit code, a throw's control transfer jumps directly into an
// arbitrary landing pad (afterGoFunctionCallEntrypoint resumes *inside*
// the throw trampoline's own tail, which is unreachable here since the
// destination isn't goCallReturnAddress).
func (m *machine) CompileThrowTransferRegisterRestore() []byte {
	cur := m.allocateNop()
	m.rootInstr = cur

	// Execution context is always the first argument.
	execCtrPtr := raxVReg
	cur = m.restoreRegistersInExecutionContext(cur, execCtrPtr, calleeSavedVRegs)

	linkInstr(cur, m.allocateInstr().asRet())

	m.encodeWithoutSSA(m.rootInstr)
	return m.c.Buf()
}

// insertStackBoundsCheck will insert the instructions after `cur` to check the
// stack bounds, and if there's no sufficient spaces required for the function,
// exit the execution and try growing it in Go world.
func (m *machine) insertStackBoundsCheck(requiredStackSize int64, execCtx regalloc.VReg, cur *instruction) *instruction {
	//		add $requiredStackSize, %rsp ;; Temporarily update the sp.
	// 		cmp ExecutionContextOffsetStackBottomPtr(%rax), %rsp ;; Compare the stack bottom and the sp.
	// 		ja .ok
	//		sub $requiredStackSize, %rsp ;; Reverse the temporary update.
	//      pushq r15 ;; save the temporary.
	//		mov $requiredStackSize, %r15
	//		mov %15, ExecutionContextOffsetStackGrowRequiredSize(%rax) ;; Set the required size in the execution context.
	//      popq r15 ;; restore the temporary.
	//		callq *ExecutionContextOffsetStackGrowCallTrampolineAddress(%rax) ;; Call the Go function to grow the stack.
	//		jmp .cont
	// .ok:
	//		sub $requiredStackSize, %rsp ;; Reverse the temporary update.
	// .cont:
	// The stored limit is raised by backend.StackCheckBiasBytes, so only the excess is checked for.
	adjust := max(requiredStackSize-backend.StackCheckBiasBytes, 0)
	if adjust > 0 {
		cur = m.addRSP(-int32(adjust), cur)
	}
	cur = linkInstr(cur, m.allocateInstr().asCmpRmiR(true,
		newOperandMem(m.newAmodeImmReg(nativeapi.ExecutionContextOffsetStackBottomPtr.U32(), execCtx)),
		rspVReg, true))

	ja := m.allocateInstr()
	cur = linkInstr(cur, ja)

	if adjust > 0 {
		cur = m.addRSP(int32(adjust), cur)
	}

	// Save the temporary.
	tmp := r15VReg
	if execCtx == tmp {
		tmp = r14VReg
	}
	cur = linkInstr(cur, m.allocateInstr().asPush64(newOperandReg(tmp)))
	// Load the required size to the temporary.
	cur = linkInstr(cur, m.allocateInstr().asImm(tmp, uint64(requiredStackSize), true))
	// Set the required size in the execution context.
	cur = linkInstr(cur, m.allocateInstr().asMovRM(tmp,
		newOperandMem(m.newAmodeImmReg(nativeapi.ExecutionContextOffsetStackGrowRequiredSize.U32(), execCtx)), 8))
	// Restore the temporary.
	cur = linkInstr(cur, m.allocateInstr().asPop64(tmp))
	// The stack grow call sequence takes the execution context in RAX, which no wasm function takes
	// an argument in.
	if execCtx != raxVReg {
		cur = linkInstr(cur, m.allocateInstr().asMovRR(execCtx, raxVReg, true))
	}
	// Call the Go function to grow the stack.
	cur = linkInstr(cur, m.allocateInstr().asCallIndirect(newOperandMem(m.newAmodeImmReg(
		nativeapi.ExecutionContextOffsetStackGrowCallTrampolineAddress.U32(), raxVReg)), nil))
	// Jump to the continuation.
	jmpToCont := m.allocateInstr()
	cur = linkInstr(cur, jmpToCont)

	// .ok:
	okInstr, ok := m.allocateBrTarget()
	cur = linkInstr(cur, okInstr)
	ja.asJmpIf(condNBE, newOperandLabel(ok))
	// On the ok path, we only need to reverse the temporary update.
	if adjust > 0 {
		cur = m.addRSP(int32(adjust), cur)
	}

	// .cont:
	contInstr, cont := m.allocateBrTarget()
	cur = linkInstr(cur, contInstr)
	jmpToCont.asJmp(newOperandLabel(cont))

	return cur
}
