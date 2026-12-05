package arm64

import (
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

// lowerConstant allocates a new VReg and inserts the instruction to load the constant value.
func (m *machine) lowerConstant(instr *ssa.Instruction) (vr regalloc.VReg) {
	val := instr.Return()
	valType := val.Type()

	vr = m.compiler.AllocateVReg(valType)
	v := instr.ConstantVal()
	m.insertLoadConstant(v, valType, vr)
	return
}

// InsertLoadConstantBlockArg implements backend.Machine.
func (m *machine) InsertLoadConstantBlockArg(instr *ssa.Instruction, vr regalloc.VReg) {
	val := instr.Return()
	valType := val.Type()
	v := instr.ConstantVal()
	load := m.allocateInstr()
	load.asLoadConstBlockArg(v, valType, vr)
	m.insert(load)
}

// pinConstant has the reloads of vr, which LICM pinned the constant c in, make c again rather than load it
// from a slot it was stored to, unless c is an integer that takes more instructions to make than that load.
func (m *machine) pinConstant(vr regalloc.VReg, c uint64, isInt bool) {
	if !isInt || m.intConstInstructions(vr, c) <= 2 {
		m.remat[vr.ID()] = c
	}
}

// intConstInstructions is how many instructions make the integer constant c in vr, of vr's type.
func (m *machine) intConstInstructions(vr regalloc.VReg, c uint64) int {
	n := len(m.pendingInstructions)
	if m.compiler.TypeOf(vr) == ssa.TypeI32 {
		m.lowerConstantI32(vr, int32(c))
	} else {
		m.lowerConstantI64(vr, int64(c))
	}
	k := len(m.pendingInstructions) - n
	m.pendingInstructions = m.pendingInstructions[:n]
	return k
}

func (m *machine) lowerLoadConstantBlockArgAfterRegAlloc(i *instruction) {
	v, typ, dst := i.loadConstBlockArgData()
	m.insertLoadConstant(v, typ, dst)
}

func (m *machine) insertLoadConstant(v uint64, valType ssa.Type, vr regalloc.VReg) {
	if valType.Bits() < 64 { // Clear the redundant bits just in case it's unexpectedly sign-extended, etc.
		v = v & ((1 << valType.Bits()) - 1)
	}

	switch valType {
	case ssa.TypeF32:
		m.lowerFpuConst32(vr, v)
	case ssa.TypeF64:
		m.lowerFpuConst64(vr, v)
	case ssa.TypeI32:
		if v == 0 {
			m.InsertMove(vr, xzrVReg, ssa.TypeI32)
		} else {
			m.lowerConstantI32(vr, int32(v))
		}
	case ssa.TypeI64:
		if v == 0 {
			m.InsertMove(vr, xzrVReg, ssa.TypeI64)
		} else {
			m.lowerConstantI64(vr, int64(v))
		}
	case ssa.TypeV128:
		// v carries the entire constant, so the V128 value it names is v zero-extended: the low
		// 64-bit lane is v and the high lane is zero. lowerFpuConst128 then picks the cheapest
		// materialization for that pattern: a single `eor Vd.16b, Vd.16b, Vd.16b` when it is all
		// zero, two `ins Vd.D[i], Xn` from GPRs before register allocation, and a pooled
		// PC-relative `ldr Qt, <literal>` after it. Only the pooled form works on the
		// post-register-allocation block argument path, which cannot allocate a scratch GPR, and
		// lowerFpuConst128 already selects it there via m.regAllocStarted.
		m.lowerFpuConst128(vr, v, 0)
	default:
		// The cases above name every ssa.Type that exists today (see ssa/type.go), and
		// valType.Bits() above already rejects typeInvalid, so no type reaches this arm yet. A
		// type added later still has a defined materialization: v has been masked to the type's
		// width above, so build it at that width in the class of register the value was allocated
		// into, which is what regalloc.RegTypeOf assigned. That is the same pairing the cases
		// above use, just derived instead of enumerated.
		switch {
		case vr.RegType() == regalloc.RegTypeInt && valType.Bits() <= 32:
			m.lowerConstantI32(vr, int32(v))
		case vr.RegType() == regalloc.RegTypeInt:
			m.lowerConstantI64(vr, int64(v))
		case valType.Bits() <= 32:
			m.lowerFpuConst32(vr, v)
		case valType.Bits() <= 64:
			m.lowerFpuConst64(vr, v)
		default:
			m.lowerFpuConst128(vr, v, 0)
		}
	}
}

// fpConstCheapToMaterialize reports whether the bit pattern v (of the given width) can be built in a
// GPR with at most two movz/movk (or a single bitmask-immediate). arm64 has no single-instruction
// 64-bit immediate, so high-entropy 64-bit patterns (3-4 nonzero 16-bit chunks) are cheaper to load
// from an inline literal than to materialize; those keep the ldr-literal form.
func fpConstCheapToMaterialize(v uint64, bits byte) bool {
	if bits <= 32 {
		return true // at most movz + movk.
	}
	var nzZero, nzNeg int // 16-bit chunks that differ from 0 (MOVZ) / from 0xffff (MOVN).
	for i := 0; i < 4; i++ {
		c := (v >> (uint(i) * 16)) & 0xffff
		if c != 0 {
			nzZero++
		}
		if c != 0xffff {
			nzNeg++
		}
	}
	return nzZero <= 2 || nzNeg <= 2 || isBitMaskImmediate(v, true)
}

// lowerFpuConst32/64/128 load a floating-point/vector constant into rd, picking the cheapest form:
//
//   - zero: a single `eor` (asLoadFpuConst*, handled by their zero special case).
//   - cheap to build in a GPR (fpConstCheapToMaterialize) and a scratch VReg is available
//     (pre-register-allocation): materialize in a GPR and move it in with `ins` -- no memory access.
//   - otherwise (high-entropy patterns, and the post-register-allocation block-arg path which has no
//     scratch VReg): load from the shared per-function literal pool via a single PC-relative
//     ldr-literal (loadFpuConstPooled). This drops the executed branch-over-literal of the inline
//     ldr form and shares one copy of the data across identical constants.
//
// The disassembler build (PrintMachineCodeHexPerFunctionDisassemblable) keeps the inline ldr form,
// which already emits dummy instructions in place of the non-disassemblable literal.
func (m *machine) fpPoolingEnabled() bool {
	return !nativeapi.PrintMachineCodeHexPerFunctionDisassemblable
}

func (m *machine) poolFpConst(rd regalloc.VReg, lo, hi uint64, width byte) {
	l := m.getOrAddFpConst(lo, hi, width)
	i := m.allocateInstr()
	i.asLoadFpuConstPooled(rd, lo, hi, width, l)
	m.insert(i)
}

func (m *machine) insertInlineFpuConst(rd regalloc.VReg, lo, hi uint64, width byte) {
	i := m.allocateInstr()
	switch width {
	case 32:
		i.asLoadFpuConst32(rd, lo)
	case 64:
		i.asLoadFpuConst64(rd, lo)
	default:
		i.asLoadFpuConst128(rd, lo, hi)
	}
	m.insert(i)
}

// fpImm8 returns the immediate of the fmov that sets a float of the given width to v, if one does:
// v is ±(16+f)/16 × 2^e with f and e+3 from 0 to 15 and 0 to 7, VFPExpandImm's floats.
func fpImm8(v uint64, bits byte) (uint32, bool) {
	var sign, exp, frac uint64
	var expBits, fracBits uint
	if bits == 64 {
		sign, exp, frac, expBits, fracBits = v>>63, v>>52&0x7ff, v&(1<<52-1), 11, 52
	} else {
		sign, exp, frac, expBits, fracBits = v>>31&1, v>>23&0xff, v&(1<<23-1), 8, 23
	}
	if frac&(1<<(fracBits-4)-1) != 0 {
		return 0, false
	}
	b := exp >> (expBits - 2) & 1
	mid := exp >> 2 & (1<<(expBits-3) - 1) // all b
	if exp>>(expBits-1) == b || mid != b*(1<<(expBits-3)-1) {
		return 0, false
	}
	return uint32(sign<<7 | b<<6 | (exp&3)<<4 | frac>>(fracBits-4)), true
}

func (m *machine) lowerFpuConst32(rd regalloc.VReg, v uint64) {
	if _, ok := fpImm8(v, 32); ok {
		m.insertInlineFpuConst(rd, v, 0, 32)
		return
	}
	if v == 0 {
		m.insertInlineFpuConst(rd, 0, 0, 32)
		return
	}
	if m.regAllocStarted {
		if m.fpPoolingEnabled() {
			m.poolFpConst(rd, v, 0, 32)
		} else {
			m.insertInlineFpuConst(rd, v, 0, 32)
		}
		return
	}
	tmp := m.compiler.AllocateVReg(ssa.TypeI32)
	m.lowerConstantI32(tmp, int32(uint32(v)))
	mov := m.allocateInstr()
	mov.asFpuMovFromInt(rd, operandNR(tmp), false)
	m.insert(mov)
}

func (m *machine) lowerFpuConst64(rd regalloc.VReg, v uint64) {
	if _, ok := fpImm8(v, 64); ok {
		m.insertInlineFpuConst(rd, v, 0, 64)
		return
	}
	if v == 0 {
		m.insertInlineFpuConst(rd, 0, 0, 64)
		return
	}
	if !m.regAllocStarted && fpConstCheapToMaterialize(v, 64) {
		tmp := m.compiler.AllocateVReg(ssa.TypeI64)
		m.lowerConstantI64(tmp, int64(v))
		mov := m.allocateInstr()
		mov.asFpuMovFromInt(rd, operandNR(tmp), true)
		m.insert(mov)
		return
	}
	if m.fpPoolingEnabled() {
		m.poolFpConst(rd, v, 0, 64)
	} else {
		m.insertInlineFpuConst(rd, v, 0, 64)
	}
}

func (m *machine) lowerFpuConst128(rd regalloc.VReg, lo, hi uint64) {
	if lo == 0 && hi == 0 {
		m.insertInlineFpuConst(rd, 0, 0, 128)
		return
	}
	if !m.regAllocStarted && fpConstCheapToMaterialize(lo, 64) && fpConstCheapToMaterialize(hi, 64) {
		m.insVecLaneConst(rd, lo, vecIndex(0))
		m.insVecLaneConst(rd, hi, vecIndex(1))
		return
	}
	if m.fpPoolingEnabled() {
		m.poolFpConst(rd, lo, hi, 128)
	} else {
		m.insertInlineFpuConst(rd, lo, hi, 128)
	}
}

// insVecLaneConst materializes laneVal in a GPR (xzr when zero) and moves it into rd's 64-bit lane
// via `ins Vd.D[index], Xn`, or for lane 0 via `fmov Dd, Xn`, which zeroes lane 1 rather than wait on
// whatever wrote rd last: lane 1 is inserted after it.
func (m *machine) insVecLaneConst(rd regalloc.VReg, laneVal uint64, index vecIndex) {
	gp := xzrVReg
	if laneVal != 0 {
		gp = m.compiler.AllocateVReg(ssa.TypeI64)
		m.lowerConstantI64(gp, int64(laneVal))
	}
	mov := m.allocateInstr()
	if index == 0 {
		mov.asFpuMovFromInt(rd, operandNR(gp), true)
	} else {
		mov.asMovToVec(rd, operandNR(gp), vecArrangementD, index)
	}
	m.insert(mov)
}

// The following logics are based on the old asm/arm64 package.
// https://github.com/samyfodil/wazy/blob/39f2ff23a6d609e10c82b9cc0b981f6de5b87a9c/internal/asm/arm64/impl.go

func (m *machine) lowerConstantI32(dst regalloc.VReg, c int32) {
	// Following the logic here:
	// https://github.com/golang/go/blob/release-branch.go1.15/src/cmd/internal/obj/arm64/asm7.go#L1637
	ic := int64(uint32(c))
	if ic >= 0 && (ic <= 0xfff || (ic&0xfff) == 0 && (uint64(ic>>12) <= 0xfff)) {
		if isBitMaskImmediate(uint64(c), false) {
			m.lowerConstViaBitMaskImmediate(uint64(uint32(c)), dst, false)
			return
		}
	}

	if t := const16bitAligned(int64(uint32(c))); t >= 0 {
		// If the const can fit within 16-bit alignment, for example, 0xffff, 0xffff_0000 or 0xffff_0000_0000_0000
		// We could load it into temporary with movk.
		m.insertMOVZ(dst, uint64(uint32(c)>>(16*t)), t, false)
	} else if t := const16bitAligned(int64(^c)); t >= 0 {
		// Also, if the inverse of the const can fit within 16-bit range, do the same ^^.
		m.insertMOVN(dst, uint64(^c>>(16*t)), t, false)
	} else if isBitMaskImmediate(uint64(uint32(c)), false) {
		m.lowerConstViaBitMaskImmediate(uint64(c), dst, false)
	} else {
		// Otherwise, we use MOVZ and MOVK to load it.
		c16 := uint16(c)
		m.insertMOVZ(dst, uint64(c16), 0, false)
		c16 = uint16(uint32(c) >> 16)
		m.insertMOVK(dst, uint64(c16), 1, false)
	}
}

func (m *machine) lowerConstantI64(dst regalloc.VReg, c int64) {
	// Following the logic here:
	// https://github.com/golang/go/blob/go1.24.0/src/cmd/internal/obj/arm64/asm7.go#L2161-L2215
	if c >= 0 && (c <= 0xfff || (c&0xfff) == 0 && (uint64(c>>12) <= 0xfff)) {
		if isBitMaskImmediate(uint64(c), true) {
			m.lowerConstViaBitMaskImmediate(uint64(c), dst, true)
			return
		}
	}

	if t := const16bitAligned(c); t >= 0 {
		// If the const can fit within 16-bit alignment, for example, 0xffff, 0xffff_0000 or 0xffff_0000_0000_0000
		// We could load it into temporary with movk.
		m.insertMOVZ(dst, uint64(c)>>(16*t), t, true)
	} else if t := const16bitAligned(^c); t >= 0 {
		// Also, if the reverse of the const can fit within 16-bit range, do the same ^^.
		m.insertMOVN(dst, uint64(^c)>>(16*t), t, true)
	} else if isBitMaskImmediate(uint64(c), true) {
		m.lowerConstViaBitMaskImmediate(uint64(c), dst, true)
	} else {
		m.load64bitConst(c, dst)
	}
}

func (m *machine) lowerConstViaBitMaskImmediate(c uint64, dst regalloc.VReg, b64 bool) {
	instr := m.allocateInstr()
	instr.asALUBitmaskImm(aluOpOrr, dst, xzrVReg, c, b64)
	m.insert(instr)
}

// isBitMaskImmediate determines if the value can be encoded as "bitmask immediate".
//
//	Such an immediate is a 32-bit or 64-bit pattern viewed as a vector of identical elements of size e = 2, 4, 8, 16, 32, or 64 bits.
//	Each element contains the same sub-pattern: a single run of 1 to e-1 non-zero bits, rotated by 0 to e-1 bits.
//
// See https://developer.arm.com/documentation/dui0802/b/A64-General-Instructions/MOV--bitmask-immediate-
func isBitMaskImmediate(x uint64, _64 bool) bool {
	if !_64 {
		// A 32-bit operation's pattern is its low half, repeated: element sizes are found in that.
		x = replicate32(x)
	}
	// All zeros and ones are not "bitmask immediate" by definition.
	if x == 0 || x == 0xffff_ffff_ffff_ffff {
		return false
	}

	switch {
	case x != x>>32|x<<32:
		// e = 64
	case x != x>>16|x<<48:
		// e = 32 (x == x>>32|x<<32).
		// e.g. 0x00ff_ff00_00ff_ff00
		x = uint64(int32(x))
	case x != x>>8|x<<56:
		// e = 16 (x == x>>16|x<<48).
		// e.g. 0x00ff_00ff_00ff_00ff
		x = uint64(int16(x))
	case x != x>>4|x<<60:
		// e = 8 (x == x>>8|x<<56).
		// e.g. 0x0f0f_0f0f_0f0f_0f0f
		x = uint64(int8(x))
	default:
		// e = 4 or 2.
		return true
	}
	return sequenceOfSetbits(x) || sequenceOfSetbits(^x)
}

// replicate32 returns the low 32 bits of x in both halves.
func replicate32(x uint64) uint64 {
	x = uint64(uint32(x))
	return x | x<<32
}

// sequenceOfSetbits returns true if the number's binary representation is the sequence set bit (1).
// For example: 0b1110 -> true, 0b1010 -> false
func sequenceOfSetbits(x uint64) bool {
	y := getLowestBit(x)
	// If x is a sequence of set bit, this should results in the number
	// with only one set bit (i.e. power of two).
	y += x
	return (y-1)&y == 0
}

func getLowestBit(x uint64) uint64 {
	return x & (^x + 1)
}

// const16bitAligned check if the value is on the 16-bit alignment.
// If so, returns the shift num divided by 16, and otherwise -1.
func const16bitAligned(v int64) (ret int) {
	ret = -1
	for s := 0; s < 64; s += 16 {
		if (uint64(v) &^ (uint64(0xffff) << uint(s))) == 0 {
			ret = s / 16
			break
		}
	}
	return
}

// load64bitConst loads a 64-bit constant into the register, following the same logic to decide how to load large 64-bit
// consts as in the Go assembler.
//
// See https://github.com/golang/go/blob/go1.24.0/src/cmd/internal/obj/arm64/asm7.go#L7555-L7682
func (m *machine) load64bitConst(c int64, dst regalloc.VReg) {
	var bits [4]uint64
	var zeros, negs int
	for i := 0; i < 4; i++ {
		bits[i] = uint64(c) >> uint(i*16) & 0xffff
		if v := bits[i]; v == 0 {
			zeros++
		} else if v == 0xffff {
			negs++
		}
	}

	if zeros == 3 {
		// one MOVZ instruction.
		for i, v := range bits {
			if v != 0 {
				m.insertMOVZ(dst, v, i, true)
			}
		}
	} else if negs == 3 {
		// one MOVN instruction.
		for i, v := range bits {
			if v != 0xffff {
				v = ^v
				m.insertMOVN(dst, v, i, true)
			}
		}
	} else if zeros == 2 {
		// one MOVZ then one OVK.
		var movz bool
		for i, v := range bits {
			if !movz && v != 0 { // MOVZ.
				m.insertMOVZ(dst, v, i, true)
				movz = true
			} else if v != 0 {
				m.insertMOVK(dst, v, i, true)
			}
		}

	} else if negs == 2 {
		// one MOVN then one or two MOVK.
		var movn bool
		for i, v := range bits { // Emit MOVN.
			if !movn && v != 0xffff {
				v = ^v
				// https://developer.arm.com/documentation/dui0802/a/A64-General-Instructions/MOVN
				m.insertMOVN(dst, v, i, true)
				movn = true
			} else if v != 0xffff {
				m.insertMOVK(dst, v, i, true)
			}
		}

	} else if zeros == 1 {
		// one MOVZ then two MOVK.
		var movz bool
		for i, v := range bits {
			if !movz && v != 0 { // MOVZ.
				m.insertMOVZ(dst, v, i, true)
				movz = true
			} else if v != 0 {
				m.insertMOVK(dst, v, i, true)
			}
		}

	} else if negs == 1 {
		// one MOVN then two MOVK.
		var movn bool
		for i, v := range bits { // Emit MOVN.
			if !movn && v != 0xffff {
				v = ^v
				// https://developer.arm.com/documentation/dui0802/a/A64-General-Instructions/MOVN
				m.insertMOVN(dst, v, i, true)
				movn = true
			} else if v != 0xffff {
				m.insertMOVK(dst, v, i, true)
			}
		}

	} else {
		// one MOVZ then up to three MOVK.
		var movz bool
		for i, v := range bits {
			if !movz && v != 0 { // MOVZ.
				m.insertMOVZ(dst, v, i, true)
				movz = true
			} else if v != 0 {
				m.insertMOVK(dst, v, i, true)
			}
		}
	}
}

func (m *machine) insertMOVZ(dst regalloc.VReg, v uint64, shift int, dst64 bool) {
	instr := m.allocateInstr()
	instr.asMOVZ(dst, v, uint32(shift), dst64)
	m.insert(instr)
}

func (m *machine) insertMOVK(dst regalloc.VReg, v uint64, shift int, dst64 bool) {
	instr := m.allocateInstr()
	instr.asMOVK(dst, v, uint32(shift), dst64)
	m.insert(instr)
}

func (m *machine) insertMOVN(dst regalloc.VReg, v uint64, shift int, dst64 bool) {
	instr := m.allocateInstr()
	instr.asMOVN(dst, v, uint32(shift), dst64)
	m.insert(instr)
}
