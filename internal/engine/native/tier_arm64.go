package native

import "encoding/binary"

// tieringSupported is whether this architecture's one-pass compiler can tier up.
const tieringSupported = true

// tierVeneerSize is the size of a jump to an address too far for a call to reach directly.
const tierVeneerSize = 16

// tierPatchCall points the call at code, a bl, or a b if it is a tail call, from pc to target, and
// reports false if target is out of its reach.
func tierPatchCall(code []byte, pc, target uintptr, tail bool) bool {
	diff := int64(target) - int64(pc)
	if diff < -(1<<27) || diff >= 1<<27 {
		return false
	}
	op := uint32(0x94000000)
	if tail {
		op = 0x14000000
	}
	binary.LittleEndian.PutUint32(code, op|uint32(diff>>2)&0x03ff_ffff)
	return true
}

// tierVeneer writes at code a jump to target from anywhere: ldr x17, #8; br x17; then target.
func tierVeneer(code []byte, target uintptr) {
	binary.LittleEndian.PutUint32(code, 0x5800_0051)
	binary.LittleEndian.PutUint32(code[4:], 0xd61f_0220)
	binary.LittleEndian.PutUint64(code[8:], uint64(target))
}
