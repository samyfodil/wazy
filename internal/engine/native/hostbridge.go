package native

import (
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/wasm"
)

// hostDispatch runs the host function c's trampoline asked for. Where there is a host bridge
// (hostBridgeAddress is not zero), the trampoline jumps to it, and it calls this on the goroutine's stack
// without leaving callWithStack's call to entrypointAsm: that keeps the guest's call to the trampoline and
// the trampoline's return to it a pair the CPU predicts, which a round trip through callWithStack's loop
// is not. Elsewhere the loop calls it.
//
// It reports true when the function threw: the exception is in c.hostThrew, and the loop throws it into
// the guest. Listeners always go through the loop.
func hostDispatch(c *callEngine) (threw bool) {
	ec := c.execCtx.exitCode
	index := nativeapi.GoFunctionIndexFromExitCode(ec)
	opaque := c.execCtx.goFunctionCallCalleeModuleContextOpaque
	stack := goCallStackView(c.execCtx.stackPointerBeforeGoCall)
	ctx := c.ctx
	recovers := c.hostRecover || c.eng.catches.Load()
	var exn *wasm.Exception
	// A host function can block for as long as it likes, and this call's wasm stack does not move while it
	// does, so this is a parking point too: otherwise a collection would wait on an execution that is never
	// going to reach a loop header.
	c.gcExec.EnterGo()
	if ec&nativeapi.ExitCodeMask == nativeapi.ExitCodeCallGoModuleFunction {
		f := hostModuleGoFuncFromOpaque[api.GoModuleFunction](index, opaque)
		if recovers {
			exn = callGoModuleFunctionRecover(c, ctx, f, c.callerModuleInstance(), stack)
		} else if fn, ok := f.(api.GoModuleFunc); ok {
			// A typed host function is a func value behind the interface: calling it directly skips the
			// Call method's frame.
			fn(ctx, c.callerModuleInstance(), stack)
		} else {
			f.Call(ctx, c.callerModuleInstance(), stack)
		}
	} else {
		f := hostModuleGoFuncFromOpaque[api.GoFunction](index, opaque)
		if recovers {
			exn = callGoFunctionRecover(c, ctx, f, stack)
		} else if fn, ok := f.(api.GoFunc); ok {
			fn(ctx, stack)
		} else {
			f.Call(ctx, stack)
		}
	}
	c.gcExec.LeaveGo()
	c.afterHostCall(ctx)
	c.parkIfPaused()
	if exn != nil {
		c.hostThrew = exn
		return true
	}
	c.execCtx.exitCode = nativeapi.ExitCodeOK
	return false
}
