package arm64

import (
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

var calleeSavedRegistersSorted = []regalloc.VReg{
	x19VReg, x20VReg, x21VReg, x22VReg, x23VReg, x24VReg, x25VReg, x26VReg, x28VReg,
	v18VReg, v19VReg, v20VReg, v21VReg, v22VReg, v23VReg, v24VReg, v25VReg, v26VReg, v27VReg, v28VReg, v29VReg, v30VReg, v31VReg,
}

// CompileGoFunctionTrampoline implements backend.Machine.
func (m *machine) CompileGoFunctionTrampoline(exitCode nativeapi.ExitCode, sig *ssa.Signature, needModuleContextPtr bool) []byte {
	argBegin := 1 // Skips exec context by default.
	if needModuleContextPtr {
		argBegin++
	}

	abi := &backend.FunctionABI{}
	abi.Init(sig, intParamResultRegs, floatParamResultRegs)
	m.currentABI = abi

	cur := m.allocateInstr()
	cur.asNop0()
	m.rootInstr = cur

	// Execution context is the first argument, but of a host function, which wasm functions call, in
	// execCtxArgVReg.
	execCtrPtr := x0VReg

	// In the following, we create the following stack layout:
	//
	//                   (high address)
	//     SP ------> +-----------------+  <----+
	//                |     .......     |       |
	//                |      ret Y      |       |
	//                |     .......     |       |
	//                |      ret 0      |       |
	//                |      arg X      |       |  size_of_arg_ret
	//                |     .......     |       |
	//                |      arg 1      |       |
	//                |      arg 0      |  <----+ <-------- originalArg0Reg
	//                | size_of_arg_ret |
	//                |  ReturnAddress  |
	//                +-----------------+ <----+
	//                |      xxxx       |      |  ;; might be padded to make it 16-byte aligned.
	//           +--->|  arg[N]/ret[M]  |      |
	//  sliceSize|    |   ............  |      | goCallStackSize
	//           |    |  arg[1]/ret[1]  |      |
	//           +--->|  arg[0]/ret[0]  | <----+ <-------- arg0ret0AddrReg
	//                |    sliceSize    |
	//                |   frame_size    |
	//                +-----------------+
	//                   (low address)
	//
	// where the region of "arg[0]/ret[0] ... arg[N]/ret[M]" is the stack used by the Go functions,
	// therefore will be accessed as the usual []uint64. So that's where we need to pass/receive
	// the arguments/return values.

	if needModuleContextPtr {
		cur = m.move64(execCtrPtr, execCtxArgVReg, cur)
	}

	// First of all, to update the SP, and create "ReturnAddress + size_of_arg_ret".
	cur = m.createReturnAddrAndSizeOfArgRetSlot(cur)

	const frameInfoSize = 16 // == frame_size + sliceSize.

	// Next, we should allocate the stack for the Go function call if necessary.
	goCallStackSize, sliceSizeInBytes := backend.GoFunctionCallRequiredStackSize(sig, argBegin)
	// H7: every wasm frame's prologue check reserves
	// backend.StackBoundsCheckMarginBytes of guaranteed slack below its own
	// frame base at every call site it makes (see the invariant proof on
	// that constant). So whenever this trampoline's own real stack usage
	// (the Go arg/result slice + the frame_size/sliceSize bookkeeping pair
	// pushed below it) fits within that margin, entering this trampoline
	// can never underflow the stack buffer, and the check/grow-call
	// sequence below can be skipped entirely. Larger (rare, huge-arity)
	// signatures keep the full check, exactly as before.
	requiredStackSizeForGoCall := goCallStackSize + frameInfoSize
	if requiredStackSizeForGoCall > backend.StackBoundsCheckMarginBytes {
		cur = m.insertStackBoundsCheck(requiredStackSizeForGoCall, execCtrPtr, cur)
	}

	originalArg0Reg := x17VReg // Caller save, so we can use it for whatever we want.
	if m.currentABI.AlignedArgResultStackSlotSize() > 0 {
		// At this point, SP points to `ReturnAddress`, so add 16 to get the original arg 0 slot.
		cur = m.addsAddOrSubStackPointer(cur, originalArg0Reg, frameInfoSize, true)
	}

	// Save the callee saved registers.
	cur = m.saveRegistersInExecutionContext(cur, calleeSavedRegistersSorted)

	if needModuleContextPtr {
		offset := nativeapi.ExecutionContextOffsetGoFunctionCallCalleeModuleContextOpaque.I64()
		if !offsetFitsInAddressModeKindRegUnsignedImm12(64, offset) {
			panic("BUG: too large or un-aligned offset for goFunctionCallCalleeModuleContextOpaque in execution context")
		}

		moduleCtrPtr := moduleCtxArgVReg
		store := m.allocateInstr()
		amode := m.amodePool.Allocate()
		*amode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: execCtrPtr, imm: offset}
		store.asStore(operandNR(moduleCtrPtr), amode, 64)
		cur = linkInstr(cur, store)
	}

	// Advances the stack pointer.
	cur = m.addsAddOrSubStackPointer(cur, spVReg, goCallStackSize, false)

	// Copy the pointer to x15VReg.
	arg0ret0AddrReg := x15VReg // Caller save, so we can use it for whatever we want.
	copySp := m.allocateInstr()
	copySp.asMove64(arg0ret0AddrReg, spVReg)
	cur = linkInstr(cur, copySp)

	// Next, we need to store all the arguments to the stack in the typical Wasm stack style.
	for i := range abi.Args[argBegin:] {
		arg := &abi.Args[argBegin+i]
		store := m.allocateInstr()
		var v regalloc.VReg
		if arg.Kind == backend.ABIArgKindReg {
			v = arg.Reg
		} else {
			cur, v = m.goFunctionCallLoadStackArg(cur, originalArg0Reg, arg,
				// Caller save, so we can use it for whatever we want.
				x11VReg, v11VReg)
		}

		var sizeInBits byte
		if arg.Type == ssa.TypeV128 {
			sizeInBits = 128
		} else {
			sizeInBits = 64
		}
		amode := m.amodePool.Allocate()
		*amode = addressMode{kind: addressModeKindPostIndex, rn: arg0ret0AddrReg, imm: int64(sizeInBits / 8)}
		store.asStore(operandNR(v), amode, sizeInBits)
		cur = linkInstr(cur, store)
	}

	// Finally, now that we've advanced SP to arg[0]/ret[0], we allocate `frame_size + sliceSize`.
	var frameSizeReg, sliceSizeReg regalloc.VReg
	if goCallStackSize > 0 {
		cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, goCallStackSize)
		frameSizeReg = tmpRegVReg
		cur = m.lowerConstantI64AndInsert(cur, x16VReg, sliceSizeInBytes/8)
		sliceSizeReg = x16VReg
	} else {
		frameSizeReg = xzrVReg
		sliceSizeReg = xzrVReg
	}
	_amode := addressModePreOrPostIndex(m, spVReg, -16, true)
	storeP := m.allocateInstr()
	storeP.asStorePair64(frameSizeReg, sliceSizeReg, _amode)
	cur = linkInstr(cur, storeP)

	// Set the exit status on the execution context.
	cur = m.setExitCode(cur, x0VReg, exitCode)

	// Save the current stack pointer.
	cur = m.saveCurrentStackPointer(cur, x0VReg)

	// Exit the execution. A host function's call goes to the host bridge rather than back to the Go
	// code that entered; see native.hostDispatch.
	code := exitCode & nativeapi.ExitCodeMask
	cur = m.storeReturnAddressAndExit(cur, code == nativeapi.ExitCodeCallGoFunction || code == nativeapi.ExitCodeCallGoModuleFunction)

	// After the call, we need to restore the callee saved registers.
	cur = m.restoreRegistersInExecutionContext(cur, calleeSavedRegistersSorted)

	// Get the pointer to the arg[0]/ret[0]: We need to skip `frame_size + sliceSize`.
	if len(abi.Rets) > 0 {
		cur = m.addsAddOrSubStackPointer(cur, arg0ret0AddrReg, frameInfoSize, true)
	}

	// Advances the SP so that it points to `ReturnAddress`.
	cur = m.addsAddOrSubStackPointer(cur, spVReg, frameInfoSize+goCallStackSize, true)
	ldr := m.allocateInstr()
	// And load the return address.
	amode := addressModePreOrPostIndex(m, spVReg, 16 /* stack pointer must be 16-byte aligned. */, false /* increment after loads */)
	ldr.asULoad(lrVReg, amode, 64)
	cur = linkInstr(cur, ldr)

	originalRet0Reg := x17VReg // Caller save, so we can use it for whatever we want.
	if m.currentABI.RetStackSize > 0 {
		cur = m.addsAddOrSubStackPointer(cur, originalRet0Reg, m.currentABI.ArgStackSize, true)
	}

	// Make the SP point to the original address (above the result slot).
	if s := int64(m.currentABI.AlignedArgResultStackSlotSize()); s > 0 {
		cur = m.addsAddOrSubStackPointer(cur, spVReg, s, true)
	}

	for i := range abi.Rets {
		r := &abi.Rets[i]
		if r.Kind == backend.ABIArgKindReg {
			loadIntoReg := m.allocateInstr()
			mode := m.amodePool.Allocate()
			*mode = addressMode{kind: addressModeKindPostIndex, rn: arg0ret0AddrReg, imm: goCallSlotSize(r.Type)}
			// The register class is decided by the same predicate the ABI itself used when it
			// assigned r.Reg (backend.setABIArgs switches on Type.IsInt), so an int result is
			// always loaded with LDR Wt/Xt and a float or vector result with LDR St/Dt/Qt.
			if r.Type.IsInt() {
				loadIntoReg.asULoad(r.Reg, mode, r.Type.Bits())
			} else {
				loadIntoReg.asFpuLoad(r.Reg, mode, r.Type.Bits())
			}
			cur = linkInstr(cur, loadIntoReg)
		} else {
			// First we need to load the value to a temporary just like ^^.
			intTmp, floatTmp := x11VReg, v11VReg
			loadIntoTmpReg := m.allocateInstr()
			mode := m.amodePool.Allocate()
			*mode = addressMode{kind: addressModeKindPostIndex, rn: arg0ret0AddrReg, imm: goCallSlotSize(r.Type)}
			var resultReg regalloc.VReg
			// Same class rule as the register case above, but into the caller-save temporaries,
			// since this result still has to be copied on to its stack slot afterwards.
			if r.Type.IsInt() {
				loadIntoTmpReg.asULoad(intTmp, mode, r.Type.Bits())
				resultReg = intTmp
			} else {
				loadIntoTmpReg.asFpuLoad(floatTmp, mode, r.Type.Bits())
				resultReg = floatTmp
			}
			cur = linkInstr(cur, loadIntoTmpReg)
			cur = m.goFunctionCallStoreStackResult(cur, originalRet0Reg, r, resultReg)
		}
	}

	ret := m.allocateInstr()
	ret.asRet()
	linkInstr(cur, ret)

	m.encode(m.rootInstr)
	return m.compiler.Buf()
}

// yieldFrameVRegs are the registers the yield trampoline keeps in its own frame:
// those a call clobbers but lr, which the caller keeps in the execution context
// (see yield). The yieldFrameInts integer ones take 8 bytes each from the bottom of
// the frame, and the vectors 16 each from yieldFrameVecs.
var yieldFrameVRegs = []regalloc.VReg{
	x0VReg, x1VReg, x2VReg, x3VReg, x4VReg, x5VReg, x6VReg, x7VReg, x8VReg,
	x9VReg, x10VReg, x11VReg, x12VReg, x13VReg, x14VReg, x15VReg, x16VReg, x17VReg, x29VReg,
	v0VReg, v1VReg, v2VReg, v3VReg, v4VReg, v5VReg, v6VReg, v7VReg, v8VReg,
	v9VReg, v10VReg, v11VReg, v12VReg, v13VReg, v14VReg, v15VReg, v16VReg, v17VReg,
}

const (
	yieldFrameInts = 19
	yieldFrameVecs = (yieldFrameInts*8 + 15) &^ 15
	yieldFrameSize = yieldFrameVecs + 18*16
)

// CompileYieldTrampoline implements backend.Machine. It is entered from a yield
// instruction, with the execution context in tmp, the return address in lr and
// lr's own value in yieldSavedLR, and any other register may hold a live value.
//
// Its frame is a Go-call trampoline's, so unwinding walks it like any other, but
// one whose frame_size is the yieldFrameSize bytes that hold yieldFrameVRegs.
// Below the caller it takes those, the 16 bytes of the return address and
// size_of_arg_ret, and 16 of frame_size and slice size: 480 in all, within the
// margin every call site keeps (see backend.StackBoundsCheckMarginBytes). It
// returns through tmp, since lr goes back to its own value.
func (m *machine) CompileYieldTrampoline() []byte {
	cur := m.allocateInstr()
	cur.asNop0()
	m.rootInstr = cur

	stp := m.allocateInstr()
	stp.asStorePair64(lrVReg, xzrVReg, addressModePreOrPostIndex(m, spVReg, -16, true))
	cur = linkInstr(cur, stp)
	cur = m.addsAddOrSubStackPointer(cur, spVReg, yieldFrameSize, false)
	cur = m.saveOrRestoreYieldFrame(cur, true)
	cur = linkInstr(cur, m.allocateInstr().asMove64(x0VReg, tmpRegVReg))
	cur = m.saveRegistersInExecutionContext(cur, calleeSavedRegistersSorted)
	cur = m.lowerConstantI64AndInsert(cur, tmpRegVReg, yieldFrameSize)
	stp = m.allocateInstr()
	stp.asStorePair64(tmpRegVReg, xzrVReg, addressModePreOrPostIndex(m, spVReg, -16, true))
	cur = linkInstr(cur, stp)

	cur = m.setExitCode(cur, x0VReg, nativeapi.ExitCodeCheckModuleExitCode)
	cur = m.saveCurrentStackPointer(cur, x0VReg)
	cur = m.storeReturnAddressAndExit(cur, false)

	// Go comes back with the execution context in x0, whose own value is restored last.
	cur = m.restoreRegistersInExecutionContext(cur, calleeSavedRegistersSorted)
	cur = m.addsAddOrSubStackPointer(cur, spVReg, 16, true)
	ldr := m.allocateInstr()
	ldr.asULoad(tmpRegVReg, m.yieldAmode(spVReg, yieldFrameSize), 64)
	cur = linkInstr(cur, ldr)
	ldr = m.allocateInstr()
	ldr.asULoad(lrVReg, m.yieldAmode(x0VReg, nativeapi.ExecutionContextOffsetYieldSavedLR.I64()), 64)
	cur = linkInstr(cur, ldr)
	cur = m.saveOrRestoreYieldFrame(cur, false)
	cur = m.addsAddOrSubStackPointer(cur, spVReg, yieldFrameSize+16, true)

	br := m.allocateInstr()
	br.asTailCallIndirect(tmpRegVReg, nil)
	linkInstr(cur, br)

	m.encode(m.rootInstr)
	return m.compiler.Buf()
}

// saveOrRestoreYieldFrame saves or restores yieldFrameVRegs, restoring x0 last.
func (m *machine) saveOrRestoreYieldFrame(cur *instruction, save bool) *instruction {
	slot := func(i int) int64 {
		if i < yieldFrameInts {
			return int64(i) * 8
		}
		return yieldFrameVecs + int64(i-yieldFrameInts)*16
	}
	for i := range yieldFrameVRegs {
		if !save && i == 0 {
			continue
		}
		cur = m.saveOrRestoreYieldRegister(cur, yieldFrameVRegs[i], slot(i), save)
	}
	if !save {
		cur = m.saveOrRestoreYieldRegister(cur, x0VReg, 0, false)
	}
	return cur
}

func (m *machine) saveOrRestoreYieldRegister(cur *instruction, v regalloc.VReg, offset int64, save bool) *instruction {
	mode := m.yieldAmode(spVReg, offset)
	instr := m.allocateInstr()
	switch {
	case v.RegType() == regalloc.RegTypeInt && save:
		instr.asStore(operandNR(v), mode, 64)
	case v.RegType() == regalloc.RegTypeInt:
		instr.asULoad(v, mode, 64)
	case save:
		instr.asStore(operandNR(v), mode, 128)
	default:
		instr.asFpuLoad(v, mode, 128)
	}
	return linkInstr(cur, instr)
}

func (m *machine) yieldAmode(base regalloc.VReg, offset int64) *addressMode {
	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: base, imm: offset}
	return mode
}

// registerSaveRestoreSlot describes one step of saveRegistersInExecutionContext /
// restoreRegistersInExecutionContext: either a pair of adjacent same-type registers (r2 valid),
// saved/restored together via a single stp/ldp, or a single leftover register (r2 ==
// regalloc.VRegInvalid), saved/restored via a plain str/ldr exactly as before this pairing
// optimization was introduced.
type registerSaveRestoreSlot struct {
	r1, r2 regalloc.VReg
	offset int64
}

// registerSaveRestoreSlots walks regs -- one of the fixed register lists used by
// CompileGoFunctionTrampoline (calleeSavedRegistersSorted) or CompileStackGrowCallSequence
// (saveRequiredRegs) -- and greedily pairs up adjacent registers of the same type so they can be
// saved/restored with a single stp/ldp instead of two separate str/ldr. Any unpaired register
// (e.g. an int register followed by a float register, or a final odd-one-out) falls back to a
// single str/ldr at its own 16-byte-aligned slot, matching the layout used before pairing.
//
// saveRegistersInExecutionContext and restoreRegistersInExecutionContext both call this function
// so that a save and its matching restore always agree byte-for-byte on the layout. This is the
// only property that's required: native.executionContext.savedRegisters is otherwise only ever
// copied wholesale (try_table/snapshot bookkeeping in call_engine.go), never interpreted
// field-by-field, so it's fine for calleeSavedRegistersSorted and saveRequiredRegs to end up with
// different physical layouts from each other as long as each is self-consistent between its own
// save and restore call sites.
func registerSaveRestoreSlots(regs []regalloc.VReg) []registerSaveRestoreSlot {
	slots := make([]registerSaveRestoreSlot, 0, len(regs))
	offset := nativeapi.ExecutionContextOffsetSavedRegistersBegin.I64()
	for i := 0; i < len(regs); {
		r1 := regs[i]
		if i+1 < len(regs) && regs[i+1].RegType() == r1.RegType() {
			r2 := regs[i+1]
			slots = append(slots, registerSaveRestoreSlot{r1: r1, r2: r2, offset: offset})
			if r1.RegType() == regalloc.RegTypeInt {
				offset += 16 // Two 8-byte registers, packed contiguously into one 16-byte slot.
			} else {
				offset += 32 // Two 16-byte registers, packed contiguously into one 32-byte slot.
			}
			i += 2
		} else {
			slots = append(slots, registerSaveRestoreSlot{r1: r1, r2: regalloc.VRegInvalid, offset: offset})
			offset += 16 // Single register keeps its own 16-byte-aligned slot, as before pairing.
			i++
		}
	}
	nativeapi.AssertSavedRegistersFit(offset)
	return slots
}

func (m *machine) saveRegistersInExecutionContext(cur *instruction, regs []regalloc.VReg) *instruction {
	for _, slot := range registerSaveRestoreSlots(regs) {
		store := m.allocateInstr()
		mode := m.amodePool.Allocate()
		if slot.r2 == regalloc.VRegInvalid {
			var sizeInBits byte
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				sizeInBits = 64
			case regalloc.RegTypeFloat:
				sizeInBits = 128
			}
			// Execution context is always the first argument.
			*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: x0VReg, imm: slot.offset}
			store.asStore(operandNR(slot.r1), mode, sizeInBits)
		} else {
			var sizeInBits byte
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				sizeInBits = 64
			case regalloc.RegTypeFloat:
				sizeInBits = 128
			}
			if !offsetFitsInAddressModeKindRegSignedImm7(sizeInBits, slot.offset) {
				panic("BUG: offset for paired register save does not fit in the stp imm7")
			}
			// Execution context is always the first argument.
			*mode = addressMode{kind: addressModeKindRegSignedImm7, rn: x0VReg, imm: slot.offset}
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				store.asStorePair64(slot.r1, slot.r2, mode)
			case regalloc.RegTypeFloat:
				store.asStorePair128(slot.r1, slot.r2, mode)
			}
		}
		cur = linkInstr(cur, store)
	}
	return cur
}

func (m *machine) restoreRegistersInExecutionContext(cur *instruction, regs []regalloc.VReg) *instruction {
	for _, slot := range registerSaveRestoreSlots(regs) {
		load := m.allocateInstr()
		mode := m.amodePool.Allocate()
		if slot.r2 == regalloc.VRegInvalid {
			var as func(dst regalloc.VReg, amode *addressMode, sizeInBits byte)
			var sizeInBits byte
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				as = load.asULoad
				sizeInBits = 64
			case regalloc.RegTypeFloat:
				as = load.asFpuLoad
				sizeInBits = 128
			}
			// Execution context is always the first argument.
			*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: x0VReg, imm: slot.offset}
			as(slot.r1, mode, sizeInBits)
		} else {
			var sizeInBits byte
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				sizeInBits = 64
			case regalloc.RegTypeFloat:
				sizeInBits = 128
			}
			if !offsetFitsInAddressModeKindRegSignedImm7(sizeInBits, slot.offset) {
				panic("BUG: offset for paired register restore does not fit in the ldp imm7")
			}
			// Execution context is always the first argument.
			*mode = addressMode{kind: addressModeKindRegSignedImm7, rn: x0VReg, imm: slot.offset}
			switch slot.r1.RegType() {
			case regalloc.RegTypeInt:
				load.asLoadPair64(slot.r1, slot.r2, mode)
			case regalloc.RegTypeFloat:
				load.asLoadPair128(slot.r1, slot.r2, mode)
			}
		}
		cur = linkInstr(cur, load)
	}
	return cur
}

func (m *machine) lowerConstantI64AndInsert(cur *instruction, dst regalloc.VReg, v int64) *instruction {
	m.pendingInstructions = m.pendingInstructions[:0]
	m.lowerConstantI64(dst, v)
	for _, instr := range m.pendingInstructions {
		cur = linkInstr(cur, instr)
	}
	return cur
}

func (m *machine) lowerConstantI32AndInsert(cur *instruction, dst regalloc.VReg, v int32) *instruction {
	m.pendingInstructions = m.pendingInstructions[:0]
	m.lowerConstantI32(dst, v)
	for _, instr := range m.pendingInstructions {
		cur = linkInstr(cur, instr)
	}
	return cur
}

func (m *machine) setExitCode(cur *instruction, execCtr regalloc.VReg, exitCode nativeapi.ExitCode) *instruction {
	constReg := x17VReg // caller-saved, so we can use it.
	cur = m.lowerConstantI32AndInsert(cur, constReg, int32(exitCode))

	// Set the exit status on the execution context.
	setExistStatus := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: execCtr, imm: nativeapi.ExecutionContextOffsetExitCodeOffset.I64()}
	setExistStatus.asStore(operandNR(constReg), mode, 32)
	cur = linkInstr(cur, setExistStatus)
	return cur
}

// storeReturnAddressAndExit exits to the Go code that entered, or, with bridge, to the host bridge.
func (m *machine) storeReturnAddressAndExit(cur *instruction, bridge bool) *instruction {
	// Read the return address into tmp, and store it in the execution context.
	adr := m.allocateInstr()
	adr.asAdr(tmpRegVReg, exitSequenceSize+8)
	cur = linkInstr(cur, adr)

	storeReturnAddr := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		// Execution context is always the first argument.
		rn: x0VReg, imm: nativeapi.ExecutionContextOffsetGoCallReturnAddress.I64(),
	}
	storeReturnAddr.asStore(operandNR(tmpRegVReg), mode, 64)
	cur = linkInstr(cur, storeReturnAddr)

	// Exit the execution.
	trapSeq := m.allocateInstr()
	trapSeq.asExitSequence(x0VReg)
	if bridge {
		trapSeq.u1 = 1
	}
	cur = linkInstr(cur, trapSeq)
	return cur
}

func (m *machine) saveCurrentStackPointer(cur *instruction, execCtr regalloc.VReg) *instruction {
	// Save the current stack pointer:
	// 	mov tmp, sp,
	// 	str tmp, [exec_ctx, #stackPointerBeforeGoCall]
	movSp := m.allocateInstr()
	movSp.asMove64(tmpRegVReg, spVReg)
	cur = linkInstr(cur, movSp)

	strSp := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtr, imm: nativeapi.ExecutionContextOffsetStackPointerBeforeGoCall.I64(),
	}
	strSp.asStore(operandNR(tmpRegVReg), mode, 64)
	cur = linkInstr(cur, strSp)
	return cur
}

// goCallSlotSize returns how many bytes one value of the given type occupies in the
// arg[0]/ret[0]... region of the Go call stack. That region is read and written by the Go side
// as a plain []uint64, so every basic type takes one 8-byte slot regardless of its own width,
// and a v128 takes two. Deriving this from Type.Bits rather than enumerating the types keeps the
// stride and the load/store width answering to the same source.
func goCallSlotSize(t ssa.Type) int64 {
	if t.Bits() == 128 {
		return 16
	}
	return 8
}

func (m *machine) goFunctionCallLoadStackArg(cur *instruction, originalArg0Reg regalloc.VReg, arg *backend.ABIArg, intVReg, floatVReg regalloc.VReg) (*instruction, regalloc.VReg) {
	load := m.allocateInstr()
	var result regalloc.VReg
	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindPostIndex, rn: originalArg0Reg, imm: goCallSlotSize(arg.Type)}
	// Int args go to the integer temporary via LDR Wt/Xt, float and vector args to the float
	// temporary via LDR St/Dt/Qt. Type.IsInt is the same classifier backend.setABIArgs used to
	// give this arg a stack slot in the first place, so the two can never disagree.
	if arg.Type.IsInt() {
		load.asULoad(intVReg, mode, arg.Type.Bits())
		result = intVReg
	} else {
		load.asFpuLoad(floatVReg, mode, arg.Type.Bits())
		result = floatVReg
	}

	cur = linkInstr(cur, load)
	return cur, result
}

func (m *machine) goFunctionCallStoreStackResult(cur *instruction, originalRet0Reg regalloc.VReg, result *backend.ABIArg, resultVReg regalloc.VReg) *instruction {
	store := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{kind: addressModeKindPostIndex, rn: originalRet0Reg, imm: goCallSlotSize(result.Type)}
	// asStore already picks STR Wt/Xt vs STR St/Dt/Qt from the register class of resultVReg, so
	// the width is all this needs to supply.
	store.asStore(operandNR(resultVReg), mode, result.Type.Bits())
	return linkInstr(cur, store)
}
