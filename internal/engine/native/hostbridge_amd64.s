//go:build !tinygo

#include "funcdata.h"
#include "go_asm.h"
#include "textflag.h"

// hostBridge is entered by a jump from a host function's trampoline, with SP and BP back where
// callWithStack's call to entrypointAsm left them and AX at the execution context, so that to Go's
// unwinder it is entrypointAsm, called from callWithStack.
TEXT hostBridge<>(SB), NOSPLIT|NOFRAME, $0-0
	NO_LOCAL_POINTERS
	PUSHQ   BP
	MOVQ    SP, BP
	ADJSP   $32
	SUBQ    $callEngine_execCtx, AX
	MOVQ    AX, 16(SP)
	MOVQ    AX, 0(SP)
	CALL    ·hostDispatch(SB)
	MOVQ    16(SP), AX
	MOVBLZX 8(SP), CX
	ADJSP   $-32
	POPQ    BP
	TESTL   CX, CX
	JNZ     threw
	JMP     hostBridgeResume<>(SB)

// The host function threw: callWithStack's loop throws it, as entrypointAsm's return.
threw:
	RET

// hostBridgeResume goes back into the trampoline that jumped to hostBridge, with AX at its callEngine.
// It writes SP, so it is a function of its own: Go's unwinder does not walk through one that does.
TEXT hostBridgeResume<>(SB), NOSPLIT|NOFRAME, $0-0
	// The goroutine's stack can have moved, so the next exit goes back to where hostBridge's frame is now.
	ADDQ $callEngine_execCtx, AX
	MOVQ BP, executionContext_originalFramePointer(AX)
	MOVQ SP, executionContext_originalStackPointer(AX)
	MOVQ executionContext_framePointerBeforeGoCall(AX), BP
	MOVQ executionContext_stackPointerBeforeGoCall(AX), SP
	MOVQ executionContext_goCallReturnAddress(AX), CX
	JMP  CX

// hostBridgeAddr returns hostBridge's own entry, rather than a func value's ABI wrapper's.
TEXT ·hostBridgeAddr(SB), NOSPLIT, $0-8
	LEAQ hostBridge<>(SB), AX
	MOVQ AX, ret+0(FP)
	RET
