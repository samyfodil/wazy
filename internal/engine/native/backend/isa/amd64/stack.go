package amd64

import (
	"encoding/binary"
	"unsafe"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/wasmdebug"
)

// sliceHeader mirrors the layout of reflect.SliceHeader. It lets stackView
// build a []byte over a raw machine-stack address (a plain uintptr, not a
// Go-managed pointer) without importing reflect. We deliberately avoid
// unsafe.Slice((*byte)(unsafe.Pointer(rbp)), l) here: that form makes go vet's
// unsafeptr check flag the uintptr->unsafe.Pointer conversion, and it would
// change the backing array's GC visibility. The stack memory is not
// GC-managed, so Data stays a uintptr, exactly as the original code did.
type sliceHeader struct {
	Data uintptr
	Len  int
	Cap  int
}

func stackView(rbp, top uintptr) []byte {
	l := int(top - rbp)
	var stackBuf []byte
	hdr := (*sliceHeader)(unsafe.Pointer(&stackBuf))
	hdr.Data = rbp
	hdr.Len = l
	hdr.Cap = l
	return stackBuf
}

// UnwindStack implements native.unwindStack.
func UnwindStack(_, rbp, top uintptr, returnAddresses []uintptr) []uintptr {
	stackBuf := stackView(rbp, top)

	for i := uint64(0); i < uint64(len(stackBuf)); {
		//       (high address)
		//    +-----------------+
		//    |     .......     |
		//    |      ret Y      |
		//    |     .......     |
		//    |      ret 0      |
		//    |      arg X      |
		//    |     .......     |
		//    |      arg 1      |
		//    |      arg 0      |
		//    |  ReturnAddress  |
		//    |   Caller_RBP    |
		//    +-----------------+ <---- Caller_RBP
		//    |   ...........   |
		//    |   clobbered  M  |
		//    |   ............  |
		//    |   clobbered  0  |
		//    |   spill slot N  |
		//    |   ............  |
		//    |   spill slot 0  |
		//    |  ReturnAddress  |
		//    |   Caller_RBP    |
		//    +-----------------+ <---- RBP
		//       (low address)

		callerRBP := binary.LittleEndian.Uint64(stackBuf[i:])
		retAddr := binary.LittleEndian.Uint64(stackBuf[i+8:])
		returnAddresses = append(returnAddresses, uintptr(retAddr))
		i = callerRBP - uint64(rbp)
		if len(returnAddresses) == wasmdebug.MaxFrames {
			break
		}
	}
	return returnAddresses
}

// UnwindStackForThrow is the exception-handling variant of UnwindStack: for
// each frame it additionally recovers FP (=RBP), which is directly available
// from the RBP chain. Unlike arm64, amd64 has no on-stack marker from which
// to recover a frame's SP directly during this walk (frames are chained
// purely via [Caller_RBP][ReturnAddress] pairs, with no frame_size word) --
// the caller (call_engine.go) computes SP = FP - FrameSize for whichever
// single frame matches an exception, using that function's FrameSize
// (backend.Machine.FrameSize) recorded at compile time. See
// nativeapi.ThrowFrame.
//
// Unlike UnwindStack, this has no wasmdebug.MaxFrames cap: silently giving
// up before reaching a matching (or the outermost) frame would wrongly
// report a catchable exception as uncaught.
func UnwindStackForThrow(rbp, top uintptr, frames []nativeapi.ThrowFrame) []nativeapi.ThrowFrame {
	stackBuf := stackView(rbp, top)

	for i := uint64(0); i < uint64(len(stackBuf)); {
		callerRBP := binary.LittleEndian.Uint64(stackBuf[i:])
		retAddr := binary.LittleEndian.Uint64(stackBuf[i+8:])
		frames = append(frames, nativeapi.ThrowFrame{
			ReturnAddress: uintptr(retAddr),
			FP:            uintptr(callerRBP),
		})
		i = callerRBP - uint64(rbp)
	}
	return frames
}

// GoCallStackView implements native.goCallStackView.
func GoCallStackView(stackPointerBeforeGoCall *uint64) []uint64 {
	//                  (high address)
	//              +-----------------+ <----+
	//              |   xxxxxxxxxxx   |      | ;; optional unused space to make it 16-byte aligned.
	//           ^  |  arg[N]/ret[M]  |      |
	// sliceSize |  |  ............   |      | SizeInBytes/8
	//           |  |  arg[1]/ret[1]  |      |
	//           v  |  arg[0]/ret[0]  | <----+
	//              |   SizeInBytes   |
	//              +-----------------+ <---- stackPointerBeforeGoCall
	//                 (low address)
	size := *stackPointerBeforeGoCall / 8
	// An array conversion bounds the size with one compare, where unsafe.Slice checks for overflow too.
	return (*[1 << 24]uint64)(unsafe.Add(unsafe.Pointer(stackPointerBeforeGoCall), 8))[:size:size]
}

func AdjustClonedStack(oldRsp, oldTop, rsp, rbp, top uintptr) {
	diff := uint64(rsp - oldRsp)

	newBuf := stackView(rbp, top)
	for i := uint64(0); i < uint64(len(newBuf)); {
		//       (high address)
		//    +-----------------+
		//    |     .......     |
		//    |      ret Y      |
		//    |     .......     |
		//    |      ret 0      |
		//    |      arg X      |
		//    |     .......     |
		//    |      arg 1      |
		//    |      arg 0      |
		//    |  ReturnAddress  |
		//    |   Caller_RBP    |
		//    +-----------------+ <---- Caller_RBP
		//    |   ...........   |
		//    |   clobbered  M  |
		//    |   ............  |
		//    |   clobbered  0  |
		//    |   spill slot N  |
		//    |   ............  |
		//    |   spill slot 0  |
		//    |  ReturnAddress  |
		//    |   Caller_RBP    |
		//    +-----------------+ <---- RBP
		//       (low address)

		callerRBP := binary.LittleEndian.Uint64(newBuf[i:])
		if callerRBP == 0 {
			// End of stack.
			break
		}
		if i64 := int64(callerRBP); i64 < int64(oldRsp) || i64 >= int64(oldTop) {
			panic("BUG: callerRBP is out of range")
		}
		if int(callerRBP) < 0 {
			panic("BUG: callerRBP is negative")
		}
		adjustedCallerRBP := callerRBP + diff
		if int(adjustedCallerRBP) < 0 {
			panic("BUG: adjustedCallerRBP is negative")
		}
		binary.LittleEndian.PutUint64(newBuf[i:], adjustedCallerRBP)
		i = adjustedCallerRBP - uint64(rbp)
	}
}

// InlinedCallMarker is the displacement of the nop that follows a call from a copy of a function's body
// lowered in place of a call to it, which no other nop has: see ssa.Instruction.MarkInlinedCall. A call
// from a copy inside a copy has the next one, and so on.
const InlinedCallMarker = 0x7c11ed1c

func inlinedCallMarker(frames uint8) uint32 {
	return InlinedCallMarker + uint32(frames-1)
}

// InlinedFramesAt returns how many copies the call returning to retAddr is made from.
// It reads no further than the instruction there: one that starts 0F 1F 80 is seven bytes long.
func InlinedFramesAt(retAddr uintptr) int {
	b := stackView(retAddr, retAddr+7) // Code, not stack, but read the same way.
	if b[0] != 0x0f || b[1] != 0x1f || b[2] != 0x80 {
		return 0
	}
	d := binary.LittleEndian.Uint32(b[3:])
	for f := uint8(1); f <= ssa.MaxInlinedFrames; f++ {
		if d == inlinedCallMarker(f) {
			return int(f)
		}
	}
	return 0
}
