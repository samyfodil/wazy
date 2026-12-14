//go:build (!amd64 && !arm64) || tinygo

package native

// hostBridgeAddress is zero where host calls always go back to callWithStack's loop.
const hostBridgeAddress = 0
