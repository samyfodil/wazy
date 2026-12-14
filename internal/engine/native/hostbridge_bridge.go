//go:build (amd64 || arm64) && !tinygo

package native

// hostBridgeAddr returns the entry of the host bridge, hostbridge_*.s: where a host function's trampoline
// goes instead of back to callWithStack's loop.
func hostBridgeAddr() uintptr

var hostBridgeAddress = hostBridgeAddr()
