//go:build !tinygo

#include "funcdata.h"
#include "go_asm.h"
#include "textflag.h"

// hostBridge is entered by a jump from a host function's trampoline, with SP, FP and LR back where
// callWithStack's call to entrypointAsm left them and R0 at the execution context, so that to Go's
// unwinder it is entrypointAsm, called from callWithStack. The frame is laid out as the assembler
// would, written out so that the way out can jump instead of return, and with SUB and ADD, which the
// assembler accounts for in the unwind table where it does not for a hand-written MOVD.W.
TEXT hostBridge<>(SB), NOSPLIT|NOFRAME, $0-0
	NO_LOCAL_POINTERS
	SUB   $48, RSP
	MOVD  R30, 0(RSP)
	MOVD  R29, -8(RSP)
	SUB   $8, RSP, R29
	SUB   $callEngine_execCtx, R0
	MOVD  R0, 8(RSP)
	MOVD  R0, 24(RSP)
	CALL  ·hostDispatch(SB)
	MOVD  24(RSP), R0
	MOVBU 16(RSP), R1
	MOVD  -8(RSP), R29
	MOVD  0(RSP), R30
	ADD   $48, RSP
	CBNZ  R1, threw
	JMP   hostBridgeResume<>(SB)

// The host function threw: callWithStack's loop throws it, as entrypointAsm's return.
threw:
	RET

// hostBridgeResume goes back into the trampoline that jumped to hostBridge, with R0 at its callEngine.
// It writes SP, so it is a function of its own: Go's unwinder does not walk through one that does.
TEXT hostBridgeResume<>(SB), NOSPLIT|NOFRAME, $0-0
	// The goroutine's stack can have moved, so the next exit goes back to where hostBridge's frame is now.
	ADD  $callEngine_execCtx, R0
	MOVD R29, executionContext_originalFramePointer(R0)
	MOVD RSP, R27
	MOVD R27, executionContext_originalStackPointer(R0)
	MOVD R30, executionContext_goReturnAddress(R0)
	MOVD executionContext_goCallReturnAddress(R0), R20
	MOVD executionContext_stackPointerBeforeGoCall(R0), R19
	MOVD R19, RSP
	JMP  (R20)

// hostBridgeAddr returns hostBridge's own entry, rather than a func value's ABI wrapper's.
TEXT ·hostBridgeAddr(SB), NOSPLIT, $0-8
	MOVD $hostBridge<>(SB), R0
	MOVD R0, ret+0(FP)
	RET
