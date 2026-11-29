//go:build !arm64 && !amd64

package native

const tieringSupported = false

const tierVeneerSize = 0

func tierPatchCall([]byte, uintptr, uintptr, bool) bool {
	panic("BUG: no tiering on this architecture")
}

func tierVeneer([]byte, uintptr) { panic("BUG: no tiering on this architecture") }
