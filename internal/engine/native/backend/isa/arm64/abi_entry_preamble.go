package arm64

import (
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

// CompileEntryPreamble implements backend.Machine. This assumes `entrypoint` function (in abi_go_entry_arm64.s) passes:
//
//  1. First (execution context ptr) and Second arguments are already passed in x0, and x1.
//  2. param/result slice ptr in x19; the pointer to []uint64{} which is used to pass arguments and accept return values.
//  3. Go-allocated stack slice ptr in x26.
//  4. Function executable in x24.
//
// also SP and FP are correct Go-runtime-based values, and LR is the return address to the Go-side caller.
func (m *machine) CompileEntryPreamble(signature *ssa.Signature) []byte {
	root := m.constructEntryPreamble(signature)
	m.encode(root)
	return m.compiler.Buf()
}

var (
	executionContextPtrReg = x0VReg
	// callee-saved regs so that they can be used in the prologue and epilogue.
	paramResultSlicePtr      = x19VReg
	savedExecutionContextPtr = x20VReg
	// goAllocatedStackPtr is not used in the epilogue.
	goAllocatedStackPtr = x26VReg
	// paramResultSliceCopied is not used in the epilogue.
	paramResultSliceCopied = x25VReg
	// tmpRegVReg is not used in the epilogue.
	functionExecutable = x24VReg
)

func (m *machine) goEntryPreamblePassArg(cur *instruction, paramSlicePtr regalloc.VReg, arg *backend.ABIArg, argStartOffsetFromSP int64) *instruction {
	typ := arg.Type
	bits := typ.Bits()
	isStackArg := arg.Kind == backend.ABIArgKindStack

	var loadTargetReg operand
	if !isStackArg {
		loadTargetReg = operandNR(arg.Reg)
	} else if typ.IsInt() {
		// A stack arg has no ABI register, so it is staged through a caller-save scratch of the
		// matching class: x15 for integers, v15 for floats and vectors. Type.IsInt is the same
		// classifier backend.setABIArgs used to give this arg a stack slot, so the scratch class
		// always agrees with the slot the value is being written into.
		loadTargetReg = operandNR(x15VReg)
	} else {
		loadTargetReg = operandNR(v15VReg)
	}

	var postIndexImm int64
	if typ == ssa.TypeV128 {
		postIndexImm = 16 // v128 is represented as 2x64-bit in Go slice.
	} else {
		postIndexImm = 8
	}
	loadMode := m.amodePool.Allocate()
	*loadMode = addressMode{kind: addressModeKindPostIndex, rn: paramSlicePtr, imm: postIndexImm}

	instr := m.allocateInstr()
	switch typ {
	case ssa.TypeI32:
		instr.asULoad(loadTargetReg.reg(), loadMode, 32)
	case ssa.TypeI64:
		instr.asULoad(loadTargetReg.reg(), loadMode, 64)
	case ssa.TypeF32:
		instr.asFpuLoad(loadTargetReg.reg(), loadMode, 32)
	case ssa.TypeF64:
		instr.asFpuLoad(loadTargetReg.reg(), loadMode, 64)
	case ssa.TypeV128:
		instr.asFpuLoad(loadTargetReg.reg(), loadMode, 128)
	}
	cur = linkInstr(cur, instr)

	if isStackArg {
		var storeMode *addressMode
		cur, storeMode = m.resolveAddressModeForOffsetAndInsert(cur, argStartOffsetFromSP+arg.Offset, bits, spVReg, true)
		toStack := m.allocateInstr()
		toStack.asStore(loadTargetReg, storeMode, bits)
		cur = linkInstr(cur, toStack)
	}
	return cur
}

func (m *machine) goEntryPreamblePassResult(cur *instruction, resultSlicePtr regalloc.VReg, result *backend.ABIArg, resultStartOffsetFromSP int64) *instruction {
	isStackArg := result.Kind == backend.ABIArgKindStack
	typ := result.Type
	bits := typ.Bits()

	var storeTargetReg operand
	if !isStackArg {
		storeTargetReg = operandNR(result.Reg)
	} else if typ.IsInt() {
		// Mirror of goEntryPreamblePassArg: a stack result is staged through x15 or v15
		// depending on the class backend.setABIArgs assigned it.
		storeTargetReg = operandNR(x15VReg)
	} else {
		storeTargetReg = operandNR(v15VReg)
	}

	var postIndexImm int64
	if typ == ssa.TypeV128 {
		postIndexImm = 16 // v128 is represented as 2x64-bit in Go slice.
	} else {
		postIndexImm = 8
	}

	if isStackArg {
		var loadMode *addressMode
		cur, loadMode = m.resolveAddressModeForOffsetAndInsert(cur, resultStartOffsetFromSP+result.Offset, bits, spVReg, true)
		toReg := m.allocateInstr()
		// bits is typ.Bits(), so this is LDR Wt/Xt for an integer result and LDR St/Dt/Qt for a
		// float or vector one, matching the scratch register class chosen above.
		if typ.IsInt() {
			toReg.asULoad(storeTargetReg.reg(), loadMode, bits)
		} else {
			toReg.asFpuLoad(storeTargetReg.reg(), loadMode, bits)
		}
		cur = linkInstr(cur, toReg)
	}

	// A 32-bit result fills its whole 64-bit slot, zero-extended as api.EncodeI32 and api.EncodeF32 do:
	// the slot held a parameter before. Writing a W register clears the upper half of its X register.
	switch typ {
	case ssa.TypeI32:
		if !isStackArg { // LDR Wt has already zero-extended a stack one.
			mov := m.allocateInstr()
			mov.asMove32(x15VReg, storeTargetReg.reg())
			cur = linkInstr(cur, mov)
		}
		storeTargetReg, bits = operandNR(x15VReg), 64
	case ssa.TypeF32:
		mov := m.allocateInstr()
		mov.asMovFromVec(x15VReg, storeTargetReg, vecArrangementS, vecIndex(0), false)
		cur = linkInstr(cur, mov)
		storeTargetReg, bits = operandNR(x15VReg), 64
	}

	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindPostIndex, rn: resultSlicePtr, imm: postIndexImm}
	instr := m.allocateInstr()
	instr.asStore(storeTargetReg, mode, bits)
	cur = linkInstr(cur, instr)
	return cur
}

func (m *machine) constructEntryPreamble(sig *ssa.Signature) (root *instruction) {
	abi := backend.FunctionABI{}
	abi.Init(sig, intParamResultRegs, floatParamResultRegs)

	root = m.allocateNop()

	//// ----------------------------------- prologue ----------------------------------- ////

	// First, we save executionContextPtrReg into a callee-saved register so that it can be used in epilogue as well.
	// 		mov savedExecutionContextPtr, x0
	cur := m.move64(savedExecutionContextPtr, executionContextPtrReg, root)

	// Next, save the current FP, SP and LR into the native.executionContext:
	// 		str fp, [savedExecutionContextPtr, #OriginalFramePointer]
	//      mov tmp, sp ;; sp cannot be str'ed directly.
	// 		str sp, [savedExecutionContextPtr, #OriginalStackPointer]
	// 		str lr, [savedExecutionContextPtr, #GoReturnAddress]
	cur = m.loadOrStoreAtExecutionContext(fpVReg, nativeapi.ExecutionContextOffsetOriginalFramePointer, true, cur)
	cur = m.move64(tmpRegVReg, spVReg, cur)
	cur = m.loadOrStoreAtExecutionContext(tmpRegVReg, nativeapi.ExecutionContextOffsetOriginalStackPointer, true, cur)
	cur = m.loadOrStoreAtExecutionContext(lrVReg, nativeapi.ExecutionContextOffsetGoReturnAddress, true, cur)

	// Then, move the Go-allocated stack pointer to SP:
	// 		mov sp, goAllocatedStackPtr
	cur = m.move64(spVReg, goAllocatedStackPtr, cur)

	// Load the address preemption checks read into the preempt register.
	// 		ldr preempt, [savedExecutionContextPtr, #PreemptWordAddress]
	cur = m.loadOrStoreAtExecutionContext(preemptVReg, nativeapi.ExecutionContextOffsetPreemptWordAddress, false, cur)

	// And the context pointers into the registers wasm functions take them in: see execCtxArgVReg.
	// 		mov execCtx, x0
	// 		mov moduleCtx, x1
	cur = m.move64(execCtxArgVReg, executionContextPtrReg, cur)
	cur = m.move64(moduleCtxArgVReg, x1VReg, cur)

	prReg := paramResultSlicePtr
	if len(abi.Args) > 2 && len(abi.Rets) > 0 {
		// paramResultSlicePtr is modified during the execution of goEntryPreamblePassArg,
		// so copy it to another reg.
		cur = m.move64(paramResultSliceCopied, paramResultSlicePtr, cur)
		prReg = paramResultSliceCopied
	}

	stackSlotSize := int64(abi.AlignedArgResultStackSlotSize())
	for i := range abi.Args {
		if i < 2 {
			// module context ptr and execution context ptr are passed in x0 and x1 by the Go assembly function.
			continue
		}
		arg := &abi.Args[i]
		cur = m.goEntryPreamblePassArg(cur, prReg, arg, -stackSlotSize)
	}

	// Call the real function.
	bl := m.allocateInstr()
	bl.asCallIndirect(functionExecutable, &abi)
	cur = linkInstr(cur, bl)

	///// ----------------------------------- epilogue ----------------------------------- /////

	// Store the register results into paramResultSlicePtr.
	for i := range abi.Rets {
		cur = m.goEntryPreamblePassResult(cur, paramResultSlicePtr, &abi.Rets[i], abi.ArgStackSize-stackSlotSize)
	}

	// Finally, restore the FP, SP and LR, and return to the Go code.
	// 		ldr fp, [savedExecutionContextPtr, #OriginalFramePointer]
	// 		ldr tmp, [savedExecutionContextPtr, #OriginalStackPointer]
	//      mov sp, tmp ;; sp cannot be str'ed directly.
	// 		ldr lr, [savedExecutionContextPtr, #GoReturnAddress]
	// 		ret ;; --> return to the Go code
	cur = m.loadOrStoreAtExecutionContext(fpVReg, nativeapi.ExecutionContextOffsetOriginalFramePointer, false, cur)
	cur = m.loadOrStoreAtExecutionContext(tmpRegVReg, nativeapi.ExecutionContextOffsetOriginalStackPointer, false, cur)
	cur = m.move64(spVReg, tmpRegVReg, cur)
	cur = m.loadOrStoreAtExecutionContext(lrVReg, nativeapi.ExecutionContextOffsetGoReturnAddress, false, cur)
	retInst := m.allocateInstr()
	retInst.asRet()
	linkInstr(cur, retInst)
	return
}

func (m *machine) move64(dst, src regalloc.VReg, prev *instruction) *instruction {
	instr := m.allocateInstr()
	instr.asMove64(dst, src)
	return linkInstr(prev, instr)
}

func (m *machine) loadOrStoreAtExecutionContext(d regalloc.VReg, offset nativeapi.Offset, store bool, prev *instruction) *instruction {
	instr := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: savedExecutionContextPtr, imm: offset.I64()}
	if store {
		instr.asStore(operandNR(d), mode, 64)
	} else {
		instr.asULoad(d, mode, 64)
	}
	return linkInstr(prev, instr)
}

func linkInstr(prev, next *instruction) *instruction {
	prev.next = next
	next.prev = prev
	return next
}
