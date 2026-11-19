package native

import "encoding/binary"

// tieringSupported is whether this architecture's one-pass compiler can tier up.
const tieringSupported = true

// tierVeneerSize is the size of a jump to an address too far for a call to reach directly.
const tierVeneerSize = 16

// tierPatchCall points the call whose 32-bit displacement is at code, at pc, at target, and reports false
// if target is out of its reach. A tail call's jump takes the same displacement.
func tierPatchCall(code []byte, pc, target uintptr, _ bool) bool {
	diff := int64(target) - int64(pc+4)
	if diff != int64(int32(diff)) {
		return false
	}
	binary.LittleEndian.PutUint32(code, uint32(int32(diff)))
	return true
}

// tierVeneer writes at code a jump to target from anywhere: jmp qword ptr [rip], then target.
func tierVeneer(code []byte, target uintptr) {
	copy(code, []byte{0xff, 0x25, 0, 0, 0, 0})
	binary.LittleEndian.PutUint64(code[6:], uint64(target))
}
