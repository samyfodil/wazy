package arm64

// Files prefixed as lower_instr** do the instruction selection, meaning that lowering SSA level instructions
// into machine specific instructions.
//
// Importantly, what the lower** functions does includes tree-matching; find the pattern from the given instruction tree,
// and merge the multiple instructions if possible. It can be considered as "N:1" instruction selection.

import (
	"fmt"
	"math"
	"math/bits"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

// LowerSingleBranch implements backend.Machine.
func (m *machine) LowerSingleBranch(br *ssa.Instruction) {
	switch br.Opcode() {
	case ssa.OpcodeJump:
		_, _, targetBlkID := br.BranchData()
		if br.IsFallthroughJump() {
			return
		}
		b := m.allocateInstr()
		targetBlk := m.compiler.SSABuilder().BasicBlock(targetBlkID)
		if targetBlk.ReturnBlock() {
			b.asRet()
		} else {
			b.asBr(ssaBlockLabel(targetBlk))
		}
		m.insert(b)
	case ssa.OpcodeBrTable:
		m.lowerBrTable(br)
	default:
		panic("BUG: unexpected branch opcode" + br.Opcode().String())
	}
}

func (m *machine) lowerBrTable(i *ssa.Instruction) {
	index, targetBlockIDs := i.BrTableData()
	targetBlockCount := len(targetBlockIDs.View())
	indexOperand := m.getOperand_NR(m.compiler.ValueDefinition(index), extModeNone)

	if targetBlockCount-1 <= 0xfff {
		// The sequence loads the target's offset over the index, so it takes a copy, which the index
		// is often not live past to need.
		copied := m.compiler.AllocateVReg(ssa.TypeI32)
		m.InsertMove(copied, indexOperand.nr(), ssa.TypeI32)
		brSequence := m.allocateInstr()
		brSequence.asBoundedBrTableSequence(copied, m.addJmpTableTarget(targetBlockIDs), targetBlockCount)
		m.insert(brSequence)
		return
	}

	// Firstly, we have to do the bounds check of the index, and
	// set it to the default target (sitting at the end of the list) if it's out of bounds.

	// mov  maxIndexReg #maximum_index
	// subs wzr, index, maxIndexReg
	// csel adjustedIndex, maxIndexReg, index, hs ;; if index is higher or equal than maxIndexReg.
	maxIndexReg := m.compiler.AllocateVReg(ssa.TypeI32)
	m.lowerConstantI32(maxIndexReg, int32(targetBlockCount-1))
	subs := m.allocateInstr()
	subs.asALU(aluOpSubS, xzrVReg, indexOperand, operandNR(maxIndexReg), false)
	m.insert(subs)
	csel := m.allocateInstr()
	adjustedIndex := m.compiler.AllocateVReg(ssa.TypeI32)
	csel.asCSel(adjustedIndex, operandNR(maxIndexReg), indexOperand, hs, false)
	m.insert(csel)

	brSequence := m.allocateInstr()

	tableIndex := m.addJmpTableTarget(targetBlockIDs)
	brSequence.asBrTableSequence(adjustedIndex, tableIndex, targetBlockCount)
	m.insert(brSequence)
}

// LowerConditionalBranch implements backend.Machine.
func (m *machine) LowerConditionalBranch(b *ssa.Instruction) {
	cval, args, targetBlkID := b.BranchData()
	if len(args) > 0 {
		panic(fmt.Sprintf(
			"conditional branch shouldn't have args; likely a bug in critical edge splitting: from %s to %s",
			m.currentLabelPos.sb,
			targetBlkID,
		))
	}

	targetBlk := m.compiler.SSABuilder().BasicBlock(targetBlkID)
	target := ssaBlockLabel(targetBlk)
	cvalDef := m.compiler.ValueDefinition(cval)

	switch {
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodePreemptRequested):
		// 		ldr tmp, [preempt]
		// 		tbnz tmp, #63, <slow>    ;; or tbz, for a Brz
		//
		// or, masked,
		// 		tst counter, #mask
		// 		b.eq <island>            ;; see emitPreemptIslands
		// 	back:
		//
		// The preempt register holds the address of g.stackguard0 (see
		// ssa.OpcodePreemptRequested). A stack bound is a user address, with the
		// top bit clear, and every value the runtime stores there instead --
		// StackPreempt, and the stackFork and poison values a check might also
		// see -- has it set: one that is not a preemption request makes the code
		// yield for nothing, which is harmless. A masked check reads the word only
		// when the counter's masked bits are zero, and an elided one not at all.
		counter, mask, elided := cvalDef.Instr.PreemptCheckData()
		brz := b.Opcode() == ssa.OpcodeBrz
		if elided {
			if brz {
				br := m.allocateInstr()
				br.asBr(target)
				m.insert(br)
			}
			cvalDef.Instr.MarkLowered()
			break
		}
		if counter.Valid() {
			if brz {
				panic("BUG: a masked preemption check is only ever consumed by Brnz")
			}
			// The full check is out of line, so the loop falls through a branch
			// that is almost never taken: a taken jump around an inline check would
			// cost every iteration more than the check itself.
			tst := m.allocateInstr()
			tst.asALUBitmaskImm(aluOpAnds, xzrVReg, m.compiler.VRegOf(counter), mask, counter.Type().Bits() == 64)
			m.insert(tst)
			island := m.nextLabel
			m.nextLabel++
			cbr := m.allocateInstr()
			cbr.asCondBr(eq.asCond(), island, false /* ignored */)
			m.insert(cbr)
			back, backLabel := m.allocateBrTarget()
			m.insert(back)
			m.preemptIslands = append(m.preemptIslands, preemptIsland{l: island, slow: target, back: backLabel, test: tst, backInstr: back})
			cvalDef.Instr.MarkLowered()
			break
		}
		tmp := m.compiler.AllocateVReg(ssa.TypeI64)
		amode := m.amodePool.Allocate()
		*amode = addressMode{kind: addressModeKindRegUnsignedImm12, rn: preemptVReg}
		load := m.allocateInstr()
		load.asULoad(tmp, amode, 64)
		m.insert(load)
		cbr := m.allocateInstr()
		cbr.asCondBr(registerAsSignBitCond(tmp, !brz), target, true)
		m.insert(cbr)
		cvalDef.Instr.MarkLowered()
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeBor) && m.lowerTwoIcmpsToFlag(cvalDef.Instr, b.Opcode() == ssa.OpcodeBrz, target),
		m.compiler.MatchInstr(cvalDef, ssa.OpcodeBand) && m.lowerTwoIcmpsToFlag(cvalDef.Instr, b.Opcode() == ssa.OpcodeBrz, target):
		cvalDef.Instr.MarkLowered()
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeBand):
		// A branch on x & y itself tests it with tst, an ands to the zero register, rather than taking a
		// register for the and to test with cbnz.
		m.lowerBitwiseAluOp(cvalDef.Instr, aluOpAnds, true)
		cvalDef.Instr.MarkLowered()
		cc := ne
		if b.Opcode() == ssa.OpcodeBrz {
			cc = eq
		}
		cbr := m.allocateInstr()
		cbr.asCondBr(cc.asCond(), target, false /* ignored */)
		m.insert(cbr)
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeIcmp): // This case, we can use the ALU flag set by SUBS instruction.
		cvalInstr := cvalDef.Instr
		x, y, c := cvalInstr.IcmpData()
		cc, signed := condFlagFromSSAIntegerCmpCond(c), c.Signed()
		if b.Opcode() == ssa.OpcodeBrz {
			cc = cc.invert()
		}

		cvalDef.Instr.MarkLowered()
		if !m.tryLowerBandToFlag(x, y, c) {
			if m.lowerBranchOnZero(x, y, c, cc == eq, target) {
				break
			}
			m.lowerIcmpToFlag(x, y, signed)
		}
		cbr := m.allocateInstr()
		cbr.asCondBr(cc.asCond(), target, false /* ignored */)
		m.insert(cbr)
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeFcmp): // This case we can use the Fpu flag directly.
		cvalInstr := cvalDef.Instr
		x, y, c := cvalInstr.FcmpData()
		cc := condFlagFromSSAFloatCmpCond(c)
		if b.Opcode() == ssa.OpcodeBrz {
			cc = cc.invert()
		}
		m.lowerFcmpToFlag(x, y)
		cbr := m.allocateInstr()
		cbr.asCondBr(cc.asCond(), target, false /* ignored */)
		m.insert(cbr)
		cvalDef.Instr.MarkLowered()
	default:
		rn := m.getOperand_NR(cvalDef, extModeNone)
		var c cond
		if b.Opcode() == ssa.OpcodeBrz {
			c = registerAsRegZeroCond(rn.nr())
		} else {
			c = registerAsRegNotZeroCond(rn.nr())
		}
		cbr := m.allocateInstr()
		cbr.asCondBr(c, target, false)
		m.insert(cbr)
	}
}

// lowerBranchOnZero branches to target where x is zero, or, with zero false, where it is not, if the
// comparison of x with y, c, tests x against zero: a cbz or a cbnz needs no compare. It reports false,
// emitting nothing, for any other comparison.
func (m *machine) lowerBranchOnZero(x, y ssa.Value, c ssa.IntegerCmpCond, zero bool, target label) bool {
	yDef := m.compiler.ValueDefinition(y)
	if c != ssa.IntegerCmpCondEqual && c != ssa.IntegerCmpCondNotEqual ||
		!yDef.IsFromInstr() || !yDef.Instr.Constant() || yDef.Instr.ConstantVal() != 0 {
		return false
	}
	if m.compiler.MatchInstr(yDef, ssa.OpcodeIconst) {
		yDef.Instr.MarkLowered()
	}
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone).nr()
	cond := registerAsRegNotZeroCond(rn)
	if zero {
		cond = registerAsRegZeroCond(rn)
	}
	cbr := m.allocateInstr()
	cbr.asCondBr(cond, target, x.Type().Bits() == 64)
	m.insert(cbr)
	return true
}

// lowerTwoIcmpsToFlag branches to target where twoIcmpsToFlag's condition holds, or, for a brz, where it
// does not. It reports false, emitting nothing, where twoIcmpsToFlag does.
func (m *machine) lowerTwoIcmpsToFlag(op *ssa.Instruction, brz bool, target label) bool {
	cc, ok := m.twoIcmpsToFlag(op)
	if !ok {
		return false
	}
	if brz {
		cc = cc.invert()
	}
	cbr := m.allocateInstr()
	cbr.asCondBr(cc.asCond(), target, false /* ignored */)
	m.insert(cbr)
	return true
}

// twoIcmpsToFlag sets the flags so that the condition it returns holds where op, an and or an or, does:
// op of a chain, and every and and or under it of a chain and a comparison, a chain being such an and
// or or, or a comparison. The deepest comparison sets the flags, and each and or or above it a
// conditional compare: by its comparison where the chain under it does not hold (holds, for an and),
// and otherwise to flags that satisfy its comparison (fail it). It reports false, emitting nothing,
// unless op is of at least two comparisons of same-width registers, or of a register with a constant,
// that are, with the ands and ors between them, their only uses. The deepest may be a test of an and
// with zero.
func (m *machine) twoIcmpsToFlag(op *ssa.Instruction) (condFlag, bool) {
	rest, _, ok := m.icmpChainSplit(op, op)
	if !ok || !m.icmpChain(rest, op) {
		return 0, false
	}
	return m.lowerIcmpChain(op, op), true
}

// icmpChainSplit returns the operands of op, an and or an or of the chain whose last is root, as the chain
// under it and the comparison it adds, which is its second operand unless only its first is one.
func (m *machine) icmpChainSplit(op, root *ssa.Instruction) (rest, leaf backend.SSAValueDefinition, ok bool) {
	if op.Opcode() != ssa.OpcodeBand && op.Opcode() != ssa.OpcodeBor {
		return rest, leaf, false
	}
	a, b := op.Arg2()
	ad, bd := m.compiler.ValueDefinition(a), m.compiler.ValueDefinition(b)
	switch {
	case m.icmpLeaf(bd, root):
		return ad, bd, true
	case m.icmpLeaf(ad, root):
		return bd, ad, true
	}
	return rest, leaf, false
}

// icmpChainMaxReach bounds how far before a chain's last instruction the walk looking for its others in the
// block goes.
const icmpChainMaxReach = 1024

// icmpChainNode reports whether def is an instruction of op the chain whose last is root may take in: one
// only it uses, of its group, or pure and of its block, which the chain then computes where root is. An
// earlier group's comparison must not make an operand live longer for it: each is a constant, or has a
// use besides.
func (m *machine) icmpChainNode(def backend.SSAValueDefinition, op ssa.Opcode, root *ssa.Instruction) bool {
	if m.compiler.MatchInstr(def, op) {
		return true
	}
	if !def.IsFromInstr() || def.Instr.Opcode() != op || def.RefCount >= 2 || def.Instr.Lowered() {
		return false
	}
	if op == ssa.OpcodeIcmp {
		x, y, _ := def.Instr.IcmpData()
		for _, v := range [2]ssa.Value{x, y} {
			if d := m.compiler.ValueDefinition(v); d.RefCount < 2 && !(d.IsFromInstr() && d.Instr.Opcode() == ssa.OpcodeIconst) {
				return false
			}
		}
	}
	cur := root.Prev()
	for n := 0; cur != nil && n < icmpChainMaxReach; n++ {
		if cur == def.Instr {
			return true
		}
		cur = cur.Prev()
	}
	return false
}

// icmpLeaf reports whether def is a comparison of same-width values the chain whose last is root takes in.
func (m *machine) icmpLeaf(def backend.SSAValueDefinition, root *ssa.Instruction) bool {
	if !m.icmpChainNode(def, ssa.OpcodeIcmp, root) {
		return false
	}
	x, y, _ := def.Instr.IcmpData()
	return x.Type() == y.Type()
}

// icmpChain reports whether def is a chain, as twoIcmpsToFlag takes them, that the chain whose last is
// root takes in.
func (m *machine) icmpChain(def backend.SSAValueDefinition, root *ssa.Instruction) bool {
	if m.icmpLeaf(def, root) {
		return true
	}
	if !m.icmpChainNode(def, ssa.OpcodeBand, root) && !m.icmpChainNode(def, ssa.OpcodeBor, root) {
		return false
	}
	rest, _, ok := m.icmpChainSplit(def.Instr, root)
	return ok && m.icmpChain(rest, root)
}

// lowerIcmpChain sets the flags for the chain op, an and or an or that icmpChain accepts as part of the
// chain whose last is root, and returns the condition that holds where it does.
func (m *machine) lowerIcmpChain(op, root *ssa.Instruction) condFlag {
	rest, leaf, _ := m.icmpChainSplit(op, root)
	var cc1 condFlag
	if m.icmpLeaf(rest, root) {
		x, y, c := rest.Instr.IcmpData()
		if !m.tryLowerBandToFlag(x, y, c) {
			m.lowerIcmpToFlag(x, y, c.Signed())
		}
		cc1 = condFlagFromSSAIntegerCmpCond(c)
	} else {
		cc1 = m.lowerIcmpChain(rest.Instr, root)
	}
	rest.Instr.MarkLowered()
	bx, by, bc := leaf.Instr.IcmpData()
	cc2 := condFlagFromSSAIntegerCmpCond(bc)
	when, otherwise := cc1.invert(), satisfyingFlags(cc2)
	if op.Opcode() == ssa.OpcodeBand {
		when, otherwise = cc1, satisfyingFlags(cc2.invert())
	}
	byDef := m.compiler.ValueDefinition(by)
	imm, isImm := uint64(0), false
	if byDef.IsFromInstr() && byDef.Instr.Opcode() == ssa.OpcodeIconst {
		k := byDef.Instr.ConstantVal()
		if bx.Type() == ssa.TypeI32 {
			k = uint64(uint32(k))
		}
		imm, isImm = k, k <= 31
	}
	rn := m.getOperand_NR(m.compiler.ValueDefinition(bx), extModeNone)
	ccmp := m.allocateInstr()
	if isImm {
		ccmp.asCCmpImm(rn, imm, when, otherwise, bx.Type().Bits() == 64)
		byDef.Instr.MarkLowered()
	} else {
		ccmp.asCCmpReg(rn, m.getOperand_NR(byDef, extModeNone), when, otherwise, bx.Type().Bits() == 64)
	}
	m.insert(ccmp)
	leaf.Instr.MarkLowered()
	return cc2
}

// satisfyingFlags returns NZCV flags under which c holds.
func satisfyingFlags(c condFlag) byte {
	for nzcv := byte(0); nzcv < 16; nzcv++ {
		n, z, cf, v := nzcv&8 != 0, nzcv&4 != 0, nzcv&2 != 0, nzcv&1 != 0
		var holds bool
		switch c {
		case eq:
			holds = z
		case ne:
			holds = !z
		case hs:
			holds = cf
		case lo:
			holds = !cf
		case mi:
			holds = n
		case pl:
			holds = !n
		case vs:
			holds = v
		case vc:
			holds = !v
		case hi:
			holds = cf && !z
		case ls:
			holds = !cf || z
		case ge:
			holds = n == v
		case lt:
			holds = n != v
		case gt:
			holds = !z && n == v
		case le:
			holds = z || n != v
		}
		if holds {
			return nzcv
		}
	}
	panic("BUG: no flags satisfy " + c.String())
}

// tryLowerBandToFlag sets the flags for comparing x, an and, with y, zero, under c, with an ands of
// the and's operands. It reports false, emitting nothing, for any other comparison: one of zero with an
// and, whose condition the flags would answer for the operands the other way round, and an unsigned one,
// as ands clears the carry a comparison with zero sets.
func (m *machine) tryLowerBandToFlag(x, y ssa.Value, c ssa.IntegerCmpCond) (ok bool) {
	xx := m.compiler.ValueDefinition(x)
	yy := m.compiler.ValueDefinition(y)
	switch c {
	case ssa.IntegerCmpCondEqual, ssa.IntegerCmpCondNotEqual,
		ssa.IntegerCmpCondSignedLessThan, ssa.IntegerCmpCondSignedGreaterThanOrEqual,
		ssa.IntegerCmpCondSignedGreaterThan, ssa.IntegerCmpCondSignedLessThanOrEqual:
	default:
		return false
	}
	if yy.IsFromInstr() && yy.Instr.Constant() && yy.Instr.ConstantVal() == 0 {
		if m.compiler.MatchInstr(xx, ssa.OpcodeBand) {
			bandInstr := xx.Instr
			m.lowerBitwiseAluOp(bandInstr, aluOpAnds, true)
			ok = true
			bandInstr.MarkLowered()
			return
		}
	}
	return
}

// LowerInstr implements backend.Machine.
func (m *machine) LowerInstr(instr *ssa.Instruction) {
	if l := instr.SourceOffset(); l.Valid() {
		info := m.allocateInstr().asEmitSourceOffsetInfo(l)
		m.insert(info)
	}

	switch op := instr.Opcode(); op {
	case ssa.OpcodeBrz, ssa.OpcodeBrnz, ssa.OpcodeJump, ssa.OpcodeBrTable:
		panic("BUG: branching instructions are handled by LowerBranches")
	case ssa.OpcodePreemptRequested:
		// The frontend only ever emits this immediately before the branch that
		// consumes it, so LowerConditionalBranch above has already folded it in and
		// marked it lowered. Reaching here means something moved it away from its
		// branch, which would leave the check without its test.
		panic("BUG: " + op.String() + " must be folded into the conditional branch consuming it")
	case ssa.OpcodeReturn:
		panic("BUG: return must be handled by backend.Compiler")
	case ssa.OpcodeIadd, ssa.OpcodeIsub:
		m.lowerSubOrAdd(instr, op == ssa.OpcodeIadd)
	case ssa.OpcodeFadd, ssa.OpcodeFsub, ssa.OpcodeFmul, ssa.OpcodeFdiv, ssa.OpcodeFmax, ssa.OpcodeFmin:
		m.lowerFpuBinOp(instr)
	case ssa.OpcodeIconst, ssa.OpcodeF32const, ssa.OpcodeF64const:
		// A constant is computed where it is used, but one LICM pinned is an ordinary value.
		if !instr.Constant() {
			vr := m.compiler.VRegOf(instr.Return())
			m.InsertLoadConstantBlockArg(instr, vr)
			m.pinConstant(vr, instr.ConstantVal(), op == ssa.OpcodeIconst)
		}
	case ssa.OpcodeExitWithCode:
		// As a conditional trap, through the island its code shares, or one of its own where its place in
		// the source is tracked: see lowerExitIfTrueWithCodeShared. That is where the function has islands
		// already, or keeps the execution context in its register: the first island of a function that does
		// not costs it a frame slot it stores the context to, which an exit in place does not take.
		execCtx, code := instr.ExitWithCodeData()
		if len(m.trapIslands) == 0 && !m.ctxPinned {
			m.lowerExitWithCode(m.compiler.VRegOf(execCtx), code)
			break
		}
		var island label
		if src := instr.SourceOffset(); src.Valid() {
			island = m.newTrapIsland(code, src)
		} else {
			island = m.getOrCreateTrapIsland(code)
		}
		br := m.allocateInstr()
		br.asBr(island)
		m.insert(br)
	case ssa.OpcodeExitIfTrueWithCode:
		_, c, code := instr.ExitIfTrueWithCodeData()
		m.lowerExitIfTrueWithCodeShared(c, code, instr.SourceOffset())
	case ssa.OpcodeStore, ssa.OpcodeIstore8, ssa.OpcodeIstore16, ssa.OpcodeIstore32:
		m.lowerStore(instr)
	case ssa.OpcodeLoad:
		dst := instr.Return()
		ptr, offset, typ := instr.LoadData()
		m.lowerLoad(ptr, offset, typ, dst)
	case ssa.OpcodeVZeroExtLoad:
		dst := instr.Return()
		ptr, offset, typ := instr.VZeroExtLoadData()
		m.lowerLoad(ptr, offset, typ, dst)
	case ssa.OpcodeUload8, ssa.OpcodeUload16, ssa.OpcodeUload32, ssa.OpcodeSload8, ssa.OpcodeSload16, ssa.OpcodeSload32:
		ptr, offset, _ := instr.LoadData()
		ret := m.compiler.VRegOf(instr.Return())
		m.lowerExtLoad(op, ptr, offset, ret)
	case ssa.OpcodeCall, ssa.OpcodeCallIndirect:
		m.lowerCall(instr)
	case ssa.OpcodeVecMap:
		m.lowerVecMap(instr)
	case ssa.OpcodeYield:
		// Below this frame the trampoline takes what a call passing nothing on the
		// stack does, which the margin every call site keeps covers (see
		// backend.StackBoundsCheckMarginBytes), and so does the headroom a leaf
		// keeps for a trampoline that exits to Go when it skips its own check (see
		// backend.LeafStackCheckHeadroomBytes): it is no call for the stack check,
		// as on amd64.
		y := m.allocateInstr()
		y.asYield(m.compiler.VRegOf(instr.Arg()))
		m.insert(y)
	case ssa.OpcodeIcmp:
		m.lowerIcmp(instr)
	case ssa.OpcodeVIcmp:
		m.lowerVIcmp(instr)
	case ssa.OpcodeVFcmp:
		m.lowerVFcmp(instr)
	case ssa.OpcodeVCeil:
		m.lowerVecMisc(vecOpFrintp, instr)
	case ssa.OpcodeVFloor:
		m.lowerVecMisc(vecOpFrintm, instr)
	case ssa.OpcodeVTrunc:
		m.lowerVecMisc(vecOpFrintz, instr)
	case ssa.OpcodeVNearest:
		m.lowerVecMisc(vecOpFrintn, instr)
	case ssa.OpcodeVMaxPseudo:
		m.lowerVMinMaxPseudo(instr, true)
	case ssa.OpcodeVMinPseudo:
		m.lowerVMinMaxPseudo(instr, false)
	case ssa.OpcodeBand, ssa.OpcodeBor:
		// Of comparisons, it is the condition of a chain of conditional compares.
		if cc, ok := m.twoIcmpsToFlag(instr); ok {
			cset := m.allocateInstr()
			cset.asCSet(m.compiler.VRegOf(instr.Return()), false, cc)
			m.insert(cset)
			break
		}
		op := aluOpAnd
		if instr.Opcode() == ssa.OpcodeBor {
			op = aluOpOrr
		}
		m.lowerBitwiseAluOp(instr, op, false)
	case ssa.OpcodeBxor:
		m.lowerBitwiseAluOp(instr, aluOpEor, false)
	case ssa.OpcodeBnot:
		m.lowerBitwiseNot(instr)
	case ssa.OpcodeIshl:
		m.lowerShifts(instr, extModeNone, aluOpLsl)
	case ssa.OpcodeSshr:
		if instr.Return().Type().Bits() == 64 {
			m.lowerShifts(instr, extModeSignExtend64, aluOpAsr)
		} else {
			m.lowerShifts(instr, extModeSignExtend32, aluOpAsr)
		}
	case ssa.OpcodeUshr:
		if instr.Return().Type().Bits() == 64 {
			m.lowerShifts(instr, extModeZeroExtend64, aluOpLsr)
		} else {
			m.lowerShifts(instr, extModeZeroExtend32, aluOpLsr)
		}
	case ssa.OpcodeRotl:
		m.lowerRotl(instr)
	case ssa.OpcodeRotr:
		m.lowerRotr(instr)
	case ssa.OpcodeSExtend, ssa.OpcodeUExtend:
		from, to, signed := instr.ExtendData()
		m.lowerExtend(instr.Arg(), instr.Return(), from, to, signed)
	case ssa.OpcodeFcmp:
		x, y, c := instr.FcmpData()
		m.lowerFcmp(x, y, instr.Return(), c)
	case ssa.OpcodeImul:
		x, y := instr.Arg2()
		result := instr.Return()
		m.lowerImul(x, y, result)
	case ssa.OpcodeUmulhi:
		m.lowerUmulhi(instr)
	case ssa.OpcodeUndefined:
		undef := m.allocateInstr()
		undef.asUDF()
		m.insert(undef)
	case ssa.OpcodeSelect:
		c, x, y := instr.SelectData()
		if x.Type() == ssa.TypeV128 {
			rc := m.getOperand_NR(m.compiler.ValueDefinition(c), extModeNone)
			rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
			rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
			rd := m.compiler.VRegOf(instr.Return())
			m.lowerSelectVec(rc, rn, rm, rd)
		} else {
			m.lowerSelect(c, x, y, instr.Return())
		}
	case ssa.OpcodeClz:
		x := instr.Arg()
		result := instr.Return()
		m.lowerClz(x, result)
	case ssa.OpcodeCtz:
		x := instr.Arg()
		result := instr.Return()
		m.lowerCtz(x, result)
	case ssa.OpcodePopcnt:
		x := instr.Arg()
		result := instr.Return()
		m.lowerPopcnt(x, result)
	case ssa.OpcodeFcvtToSint, ssa.OpcodeFcvtToSintSat:
		x, ctx := instr.Arg2()
		result := instr.Return()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(result)
		ctxVReg := m.compiler.VRegOf(ctx)
		if !instr.SourceOffset().Valid() {
			ctxVReg = regalloc.VRegInvalid // Trap through the shared islands.
		}
		m.lowerFpuToInt(rd, rn, ctxVReg, true, x.Type() == ssa.TypeF64,
			result.Type().Bits() == 64, op == ssa.OpcodeFcvtToSintSat)
	case ssa.OpcodeFcvtToUint, ssa.OpcodeFcvtToUintSat:
		x, ctx := instr.Arg2()
		result := instr.Return()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(result)
		ctxVReg := m.compiler.VRegOf(ctx)
		if !instr.SourceOffset().Valid() {
			ctxVReg = regalloc.VRegInvalid // Trap through the shared islands.
		}
		m.lowerFpuToInt(rd, rn, ctxVReg, false, x.Type() == ssa.TypeF64,
			result.Type().Bits() == 64, op == ssa.OpcodeFcvtToUintSat)
	case ssa.OpcodeFcvtFromSint:
		x := instr.Arg()
		result := instr.Return()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(result)
		m.lowerIntToFpu(rd, rn, true, x.Type() == ssa.TypeI64, result.Type().Bits() == 64)
	case ssa.OpcodeFcvtFromUint:
		x := instr.Arg()
		result := instr.Return()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(result)
		m.lowerIntToFpu(rd, rn, false, x.Type() == ssa.TypeI64, result.Type().Bits() == 64)
	case ssa.OpcodeFdemote:
		v := instr.Arg()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(v), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		cnt := m.allocateInstr()
		cnt.asFpuRR(fpuUniOpCvt64To32, rd, rn, false)
		m.insert(cnt)
	case ssa.OpcodeFpromote:
		v := instr.Arg()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(v), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		cnt := m.allocateInstr()
		cnt.asFpuRR(fpuUniOpCvt32To64, rd, rn, true)
		m.insert(cnt)
	case ssa.OpcodeIreduce:
		if m.lowerWrapOfAddOrSub(instr) {
			break
		}
		rn := m.getOperand_NR(m.compiler.ValueDefinition(instr.Arg()), extModeNone)
		retVal := instr.Return()
		rd := m.compiler.VRegOf(retVal)

		mov := m.allocateInstr()
		switch retVal.Type() {
		case ssa.TypeI32:
			// The truncation is the write itself: mov32 is ORR Wd, WZR, Wn, and a write to
			// a W register zeroes bits [63:32] of the X register.
			mov.asMove32(rd, rn.reg())
		case ssa.TypeI64:
			// i64 is the widest integer in this IR, so a reduce to it keeps every bit:
			// mov64 is ORR Xd, XZR, Xn.
			mov.asMove64(rd, rn.reg())
		default:
			// Ireduce is defined on integers, and ssa.TypeI32/I64 are the only ones.
			panic("BUG: Ireduce to " + retVal.Type().String())
		}
		m.insert(mov)
	case ssa.OpcodeFneg:
		m.lowerFpuUniOp(fpuUniOpNeg, instr.Arg(), instr.Return())
	case ssa.OpcodeSqrt:
		m.lowerFpuUniOp(fpuUniOpSqrt, instr.Arg(), instr.Return())
	case ssa.OpcodeCeil:
		m.lowerFpuUniOp(fpuUniOpRoundPlus, instr.Arg(), instr.Return())
	case ssa.OpcodeFloor:
		m.lowerFpuUniOp(fpuUniOpRoundMinus, instr.Arg(), instr.Return())
	case ssa.OpcodeTrunc:
		m.lowerFpuUniOp(fpuUniOpRoundZero, instr.Arg(), instr.Return())
	case ssa.OpcodeNearest:
		m.lowerFpuUniOp(fpuUniOpRoundNearest, instr.Arg(), instr.Return())
	case ssa.OpcodeFabs:
		m.lowerFpuUniOp(fpuUniOpAbs, instr.Arg(), instr.Return())
	case ssa.OpcodeBitcast:
		m.lowerBitcast(instr)
	case ssa.OpcodeFcopysign:
		x, y := instr.Arg2()
		m.lowerFcopysign(x, y, instr.Return())
	case ssa.OpcodeSdiv, ssa.OpcodeUdiv:
		x, y, ctx := instr.Arg3()
		ctxVReg := m.compiler.VRegOf(ctx)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		if !instr.SourceOffset().Valid() {
			ctxVReg = regalloc.VRegInvalid // Trap through the shared islands.
		}
		m.lowerIDiv(ctxVReg, rd, rn, rm, x.Type() == ssa.TypeI64, op == ssa.OpcodeSdiv)
	case ssa.OpcodeSrem, ssa.OpcodeUrem:
		x, y, ctx := instr.Arg3()
		ctxVReg := m.compiler.VRegOf(ctx)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		if !instr.SourceOffset().Valid() {
			ctxVReg = regalloc.VRegInvalid // Trap through the shared islands.
		}
		m.lowerIRem(ctxVReg, rd, rn.nr(), rm, x.Type() == ssa.TypeI64, op == ssa.OpcodeSrem)
	case ssa.OpcodeVconst:
		result := m.compiler.VRegOf(instr.Return())
		lo, hi := instr.VconstData()
		m.lowerFpuConst128(result, lo, hi)
	case ssa.OpcodeVbnot:
		x := instr.Arg()
		ins := m.allocateInstr()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		ins.asVecMisc(vecOpNot, rd, rn, vecArrangement16B)
		m.insert(ins)
	case ssa.OpcodeVbxor:
		x, y := instr.Arg2()
		m.lowerVecRRR(vecOpEOR, x, y, instr.Return(), vecArrangement16B)
	case ssa.OpcodeVbor:
		x, y := instr.Arg2()
		m.lowerVecRRR(vecOpOrr, x, y, instr.Return(), vecArrangement16B)
	case ssa.OpcodeVband:
		x, y := instr.Arg2()
		m.lowerVecRRR(vecOpAnd, x, y, instr.Return(), vecArrangement16B)
	case ssa.OpcodeVbandnot:
		x, y := instr.Arg2()
		m.lowerVecRRR(vecOpBic, x, y, instr.Return(), vecArrangement16B)
	case ssa.OpcodeVbitselect:
		c, x, y := instr.SelectData()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		creg := m.getOperand_NR(m.compiler.ValueDefinition(c), extModeNone)
		tmp := m.compiler.AllocateVReg(ssa.TypeV128)

		// creg is overwritten by BSL, so we need to move it to the result register before the instruction
		// in case when it is used somewhere else.
		mov := m.allocateInstr()
		mov.asFpuMov128(tmp, creg.nr())
		m.insert(mov)

		ins := m.allocateInstr()
		ins.asVecRRRRewrite(vecOpBsl, tmp, rn, rm, vecArrangement16B)
		m.insert(ins)

		mov2 := m.allocateInstr()
		rd := m.compiler.VRegOf(instr.Return())
		mov2.asFpuMov128(rd, tmp)
		m.insert(mov2)
	case ssa.OpcodeVanyTrue, ssa.OpcodeVallTrue:
		x, lane := instr.ArgWithLane()
		var arr vecArrangement
		if op == ssa.OpcodeVallTrue {
			arr = ssaLaneToArrangement(lane)
		}
		rm := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		m.lowerVcheckTrue(op, rm, rd, arr)
	case ssa.OpcodeVhighBits:
		x, lane := instr.ArgWithLane()
		rm := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		arr := ssaLaneToArrangement(lane)
		m.lowerVhighBits(rm, rd, arr)
	case ssa.OpcodeVIaddReduce:
		rn := m.getOperand_NR(m.compiler.ValueDefinition(instr.Arg()), extModeNone)
		sum := m.compiler.AllocateVReg(ssa.TypeV128)
		addv := m.allocateInstr()
		addv.asVecLanes(vecOpAddv, sum, rn, vecArrangement4S)
		m.insert(addv)
		mov := m.allocateInstr()
		mov.asMovFromVec(m.compiler.VRegOf(instr.Return()), operandNR(sum), vecArrangementS, vecIndex(0), false)
		m.insert(mov)
	case ssa.OpcodeVIadd:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpAdd, x, y, instr.Return(), arr)
	case ssa.OpcodeExtIaddPairwise:
		v, lane, signed := instr.ExtIaddPairwiseData()
		vv := m.getOperand_NR(m.compiler.ValueDefinition(v), extModeNone)

		tmpLo, tmpHi := operandNR(m.compiler.AllocateVReg(ssa.TypeV128)), operandNR(m.compiler.AllocateVReg(ssa.TypeV128))
		var widen vecOp
		if signed {
			widen = vecOpSshll
		} else {
			widen = vecOpUshll
		}

		var loArr, hiArr, dstArr vecArrangement
		switch lane {
		case ssa.VecLaneI8x16:
			loArr, hiArr, dstArr = vecArrangement8B, vecArrangement16B, vecArrangement8H
		case ssa.VecLaneI16x8:
			loArr, hiArr, dstArr = vecArrangement4H, vecArrangement8H, vecArrangement4S
		case ssa.VecLaneI32x4:
			loArr, hiArr, dstArr = vecArrangement2S, vecArrangement4S, vecArrangement2D
		default:
			panic("unsupported lane " + lane.String())
		}

		widenLo := m.allocateInstr().asVecShiftImm(widen, tmpLo.nr(), vv, operandShiftImm(0), loArr)
		widenHi := m.allocateInstr().asVecShiftImm(widen, tmpHi.nr(), vv, operandShiftImm(0), hiArr)
		addp := m.allocateInstr().asVecRRR(vecOpAddp, m.compiler.VRegOf(instr.Return()), tmpLo, tmpHi, dstArr)
		m.insert(widenLo)
		m.insert(widenHi)
		m.insert(addp)

	case ssa.OpcodeVSaddSat:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSqadd, x, y, instr.Return(), arr)
	case ssa.OpcodeVUaddSat:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpUqadd, x, y, instr.Return(), arr)
	case ssa.OpcodeVIsub:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSub, x, y, instr.Return(), arr)
	case ssa.OpcodeVSsubSat:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSqsub, x, y, instr.Return(), arr)
	case ssa.OpcodeVUsubSat:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpUqsub, x, y, instr.Return(), arr)
	case ssa.OpcodeVImin:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSmin, x, y, instr.Return(), arr)
	case ssa.OpcodeVUmin:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpUmin, x, y, instr.Return(), arr)
	case ssa.OpcodeVImax:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSmax, x, y, instr.Return(), arr)
	case ssa.OpcodeVUmax:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpUmax, x, y, instr.Return(), arr)
	case ssa.OpcodeVAvgRound:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpUrhadd, x, y, instr.Return(), arr)
	case ssa.OpcodeVImul:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		m.lowerVIMul(rd, rn, rm, arr)
	case ssa.OpcodeVIabs:
		m.lowerVecMisc(vecOpAbs, instr)
	case ssa.OpcodeVIneg:
		m.lowerVecMisc(vecOpNeg, instr)
	case ssa.OpcodeVIpopcnt:
		m.lowerVecMisc(vecOpCnt, instr)
	case ssa.OpcodeVIshl,
		ssa.OpcodeVSshr, ssa.OpcodeVUshr:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		if def := m.compiler.ValueDefinition(y); def.IsFromInstr() && def.Instr.Constant() {
			m.lowerVShiftImm(op, rd, rn, def.Instr.ConstantVal(), arr)
			break
		}
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		m.lowerVShift(op, rd, rn, rm, arr)
	case ssa.OpcodeVSqrt:
		m.lowerVecMisc(vecOpFsqrt, instr)
	case ssa.OpcodeVFabs:
		m.lowerVecMisc(vecOpFabs, instr)
	case ssa.OpcodeVFneg:
		m.lowerVecMisc(vecOpFneg, instr)
	case ssa.OpcodeVFmin:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFmin, x, y, instr.Return(), arr)
	case ssa.OpcodeVFmax:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFmax, x, y, instr.Return(), arr)
	case ssa.OpcodeVFadd:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFadd, x, y, instr.Return(), arr)
	case ssa.OpcodeVFsub:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFsub, x, y, instr.Return(), arr)
	case ssa.OpcodeVFmul:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFmul, x, y, instr.Return(), arr)
	case ssa.OpcodeSqmulRoundSat:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpSqrdmulh, x, y, instr.Return(), arr)
	case ssa.OpcodeVFdiv:
		x, y, lane := instr.Arg2WithLane()
		arr := ssaLaneToArrangement(lane)
		m.lowerVecRRR(vecOpFdiv, x, y, instr.Return(), arr)
	case ssa.OpcodeVFcvtToSintSat, ssa.OpcodeVFcvtToUintSat:
		x, lane := instr.ArgWithLane()
		arr := ssaLaneToArrangement(lane)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		m.lowerVfpuToInt(rd, rn, arr, op == ssa.OpcodeVFcvtToSintSat)
	case ssa.OpcodeVFcvtFromSint, ssa.OpcodeVFcvtFromUint:
		x, lane := instr.ArgWithLane()
		arr := ssaLaneToArrangement(lane)
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		m.lowerVfpuFromInt(rd, rn, arr, op == ssa.OpcodeVFcvtFromSint)
	case ssa.OpcodeSwidenLow, ssa.OpcodeUwidenLow:
		x, lane := instr.ArgWithLane()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		var arr vecArrangement
		switch lane {
		case ssa.VecLaneI8x16:
			arr = vecArrangement8B
		case ssa.VecLaneI16x8:
			arr = vecArrangement4H
		case ssa.VecLaneI32x4:
			arr = vecArrangement2S
		}

		shll := m.allocateInstr()
		if signed := op == ssa.OpcodeSwidenLow; signed {
			shll.asVecShiftImm(vecOpSshll, rd, rn, operandShiftImm(0), arr)
		} else {
			shll.asVecShiftImm(vecOpUshll, rd, rn, operandShiftImm(0), arr)
		}
		m.insert(shll)
	case ssa.OpcodeSwidenHigh, ssa.OpcodeUwidenHigh:
		x, lane := instr.ArgWithLane()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		arr := ssaLaneToArrangement(lane)

		shll := m.allocateInstr()
		if signed := op == ssa.OpcodeSwidenHigh; signed {
			shll.asVecShiftImm(vecOpSshll, rd, rn, operandShiftImm(0), arr)
		} else {
			shll.asVecShiftImm(vecOpUshll, rd, rn, operandShiftImm(0), arr)
		}
		m.insert(shll)

	case ssa.OpcodeSnarrow, ssa.OpcodeUnarrow:
		x, y, lane := instr.Arg2WithLane()
		var arr, arr2 vecArrangement
		switch lane {
		case ssa.VecLaneI16x8: // I16x8
			arr = vecArrangement8B
			arr2 = vecArrangement16B // Implies sqxtn2.
		case ssa.VecLaneI32x4:
			arr = vecArrangement4H
			arr2 = vecArrangement8H // Implies sqxtn2.
		default:
			panic("unsupported lane " + lane.String())
		}
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		tmp := m.compiler.AllocateVReg(ssa.TypeV128)

		loQxtn := m.allocateInstr()
		hiQxtn := m.allocateInstr()
		if signed := op == ssa.OpcodeSnarrow; signed {
			// Narrow lanes on rn and write them into lower-half of rd.
			loQxtn.asVecMisc(vecOpSqxtn, tmp, rn, arr) // low
			// Narrow lanes on rm and write them into higher-half of rd.
			hiQxtn.asVecMisc(vecOpSqxtn, tmp, rm, arr2) // high (sqxtn2)
		} else {
			// Narrow lanes on rn and write them into lower-half of rd.
			loQxtn.asVecMisc(vecOpSqxtun, tmp, rn, arr) // low
			// Narrow lanes on rm and write them into higher-half of rd.
			hiQxtn.asVecMisc(vecOpSqxtun, tmp, rm, arr2) // high (sqxtn2)
		}
		m.insert(loQxtn)
		m.insert(hiQxtn)

		mov := m.allocateInstr()
		mov.asFpuMov128(rd, tmp)
		m.insert(mov)
	case ssa.OpcodeFvpromoteLow:
		x, lane := instr.ArgWithLane()
		if lane != ssa.VecLaneF32x4 {
			panic("unsupported lane type " + lane.String())
		}
		ins := m.allocateInstr()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		ins.asVecMisc(vecOpFcvtl, rd, rn, vecArrangement2S)
		m.insert(ins)
	case ssa.OpcodeFvdemote:
		x, lane := instr.ArgWithLane()
		if lane != ssa.VecLaneF64x2 {
			panic("unsupported lane type " + lane.String())
		}
		ins := m.allocateInstr()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		ins.asVecMisc(vecOpFcvtn, rd, rn, vecArrangement2S)
		m.insert(ins)
	case ssa.OpcodeExtractlane:
		x, index, signed, lane := instr.ExtractlaneData()

		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		mov := m.allocateInstr()
		switch lane {
		case ssa.VecLaneI8x16:
			mov.asMovFromVec(rd, rn, vecArrangementB, vecIndex(index), signed)
		case ssa.VecLaneI16x8:
			mov.asMovFromVec(rd, rn, vecArrangementH, vecIndex(index), signed)
		case ssa.VecLaneI32x4:
			mov.asMovFromVec(rd, rn, vecArrangementS, vecIndex(index), signed)
		case ssa.VecLaneI64x2:
			mov.asMovFromVec(rd, rn, vecArrangementD, vecIndex(index), signed)
		case ssa.VecLaneF32x4:
			mov.asVecMovElement(rd, rn, vecArrangementS, vecIndex(0), vecIndex(index))
		case ssa.VecLaneF64x2:
			mov.asVecMovElement(rd, rn, vecArrangementD, vecIndex(0), vecIndex(index))
		default:
			panic("unsupported lane: " + lane.String())
		}

		m.insert(mov)

	case ssa.OpcodeInsertlane:
		x, y, index, lane := instr.InsertlaneData()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())
		tmpReg := m.compiler.AllocateVReg(ssa.TypeV128)

		// Initially mov rn to tmp.
		mov1 := m.allocateInstr()
		mov1.asFpuMov128(tmpReg, rn.nr())
		m.insert(mov1)

		// movToVec and vecMovElement do not clear the remaining bits to zero,
		// thus, we can mov rm in-place to tmp.
		mov2 := m.allocateInstr()
		switch lane {
		case ssa.VecLaneI8x16:
			mov2.asMovToVec(tmpReg, rm, vecArrangementB, vecIndex(index))
		case ssa.VecLaneI16x8:
			mov2.asMovToVec(tmpReg, rm, vecArrangementH, vecIndex(index))
		case ssa.VecLaneI32x4:
			mov2.asMovToVec(tmpReg, rm, vecArrangementS, vecIndex(index))
		case ssa.VecLaneI64x2:
			mov2.asMovToVec(tmpReg, rm, vecArrangementD, vecIndex(index))
		case ssa.VecLaneF32x4:
			mov2.asVecMovElement(tmpReg, rm, vecArrangementS, vecIndex(index), vecIndex(0))
		case ssa.VecLaneF64x2:
			mov2.asVecMovElement(tmpReg, rm, vecArrangementD, vecIndex(index), vecIndex(0))
		}
		m.insert(mov2)

		// Finally mov tmp to rd.
		mov3 := m.allocateInstr()
		mov3.asFpuMov128(rd, tmpReg)
		m.insert(mov3)

	case ssa.OpcodeSwizzle:
		x, y, lane := instr.Arg2WithLane()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		arr := ssaLaneToArrangement(lane)

		// tbl <rd>.<arr>, { <rn>.<arr> }, <rm>.<arr>
		tbl1 := m.allocateInstr()
		tbl1.asVecTbl(1, rd, rn, rm, arr)
		m.insert(tbl1)

	case ssa.OpcodeShuffle:
		x, y, lane1, lane2 := instr.ShuffleData()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		m.lowerShuffle(rd, rn, rm, lane1, lane2)

	case ssa.OpcodeSplat:
		x, lane := instr.ArgWithLane()
		rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
		rd := m.compiler.VRegOf(instr.Return())

		dup := m.allocateInstr()
		switch lane {
		case ssa.VecLaneI8x16:
			dup.asVecDup(rd, rn, vecArrangement16B)
		case ssa.VecLaneI16x8:
			dup.asVecDup(rd, rn, vecArrangement8H)
		case ssa.VecLaneI32x4:
			dup.asVecDup(rd, rn, vecArrangement4S)
		case ssa.VecLaneI64x2:
			dup.asVecDup(rd, rn, vecArrangement2D)
		case ssa.VecLaneF32x4:
			dup.asVecDupElement(rd, rn, vecArrangementS, vecIndex(0))
		case ssa.VecLaneF64x2:
			dup.asVecDupElement(rd, rn, vecArrangementD, vecIndex(0))
		}
		m.insert(dup)

	case ssa.OpcodeWideningPairwiseDotProductS:
		x, y := instr.Arg2()
		xx, yy := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone),
			m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
		tmp, tmp2 := operandNR(m.compiler.AllocateVReg(ssa.TypeV128)), operandNR(m.compiler.AllocateVReg(ssa.TypeV128))
		m.insert(m.allocateInstr().asVecRRR(vecOpSmull, tmp.nr(), xx, yy, vecArrangement8H))
		m.insert(m.allocateInstr().asVecRRR(vecOpSmull2, tmp2.nr(), xx, yy, vecArrangement8H))
		m.insert(m.allocateInstr().asVecRRR(vecOpAddp, tmp.nr(), tmp, tmp2, vecArrangement4S))

		rd := m.compiler.VRegOf(instr.Return())
		m.insert(m.allocateInstr().asFpuMov128(rd, tmp.nr()))

	case ssa.OpcodeLoadSplat:
		ptr, offset, lane := instr.LoadSplatData()
		m.lowerLoadSplat(ptr, offset, lane, instr.Return())

	case ssa.OpcodeAtomicRmw:
		m.lowerAtomicRmw(instr)

	case ssa.OpcodeAtomicCas:
		m.lowerAtomicCas(instr)

	case ssa.OpcodeAtomicLoad:
		m.lowerAtomicLoad(instr)

	case ssa.OpcodeAtomicStore:
		m.lowerAtomicStore(instr)

	case ssa.OpcodeFence:
		instr := m.allocateInstr()
		instr.asDMB()
		m.insert(instr)

	case ssa.OpcodeTailCallReturnCall, ssa.OpcodeTailCallReturnCallIndirect:
		m.lowerTailCall(instr)

	default:
		panic("TODO: lowering " + op.String())
	}
	m.FlushPendingInstructions()
}

func (m *machine) lowerShuffle(rd regalloc.VReg, rn, rm operand, lane1, lane2 uint64) {
	var lanes [16]byte
	for i := 0; i < 8; i++ {
		lanes[i], lanes[8+i] = byte(lane1>>(i*8)), byte(lane2>>(i*8))
	}
	// Sixteen bytes in a row of rn followed by rm, a window sliding over the two, is one ext.
	window := true
	for i, l := range lanes {
		window = window && l == lanes[0]+byte(i)
	}
	if window && lanes[0] > 0 && lanes[0] < 16 {
		ext := m.allocateInstr()
		ext.asVecExtract(rd, rn, rm, vecArrangement16B, uint32(lanes[0]))
		m.insert(ext)
		return
	}
	// Every lane from one of the two is a tbl of that one alone.
	fromRn, fromRm := true, true
	for _, l := range lanes {
		fromRn, fromRm = fromRn && l < 16, fromRm && l >= 16
	}
	if fromRn || fromRm {
		src := rn
		if fromRm {
			src = rm
			lane1 -= 0x1010101010101010
			lane2 -= 0x1010101010101010
		}
		tmp := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))
		m.lowerFpuConst128(tmp.nr(), lane1, lane2)
		tbl1 := m.allocateInstr()
		tbl1.asVecTbl(1, rd, src, tmp, vecArrangement16B)
		m.insert(tbl1)
		return
	}

	// `tbl2` requires 2 consecutive registers, so we arbitrarily pick v29, v30.
	vReg, wReg := v29VReg, v30VReg

	// Initialize v29, v30 to rn, rm.
	movv := m.allocateInstr()
	movv.asFpuMov128(vReg, rn.nr())
	m.insert(movv)

	movw := m.allocateInstr()
	movw.asFpuMov128(wReg, rm.nr())
	m.insert(movw)

	// `lane1`, `lane2` are already encoded as two u64s with the right layout:
	//     lane1 := lane[7]<<56 | ... | lane[1]<<8 | lane[0]
	//     lane2 := lane[15]<<56 | ... | lane[9]<<8 | lane[8]
	// A shuffle mask is usually high-entropy so this keeps the ldr-literal form; a cheap
	// mask is materialized in GPRs instead.
	tmp := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))
	m.lowerFpuConst128(tmp.nr(), lane1, lane2)

	// tbl <rd>.16b, { <vReg>.16B, <wReg>.16b }, <tmp>.16b
	tbl2 := m.allocateInstr()
	tbl2.asVecTbl(2, rd, operandNR(vReg), tmp, vecArrangement16B)
	m.insert(tbl2)
}

// lowerVShiftImm shifts by a constant amount, an immediate: shl, ushr or sshr, or a copy for a shift by
// zero once taken modulo the lane width.
func (m *machine) lowerVShiftImm(op ssa.Opcode, rd regalloc.VReg, rn operand, amount uint64, arr vecArrangement) {
	var bits uint64
	switch arr {
	case vecArrangement16B:
		bits = 8
	case vecArrangement8H:
		bits = 16
	case vecArrangement4S:
		bits = 32
	default:
		bits = 64
	}
	k := byte(amount & (bits - 1))
	i := m.allocateInstr()
	switch {
	case k == 0:
		i.asVecRRR(vecOpOrr, rd, rn, rn, vecArrangement16B)
	case op == ssa.OpcodeVIshl:
		i.asVecShiftImm(vecOpShl, rd, rn, operandShiftImm(k), arr)
	case op == ssa.OpcodeVSshr:
		i.asVecShiftImm(vecOpSshr, rd, rn, operandShiftImm(k), arr)
	default:
		i.asVecShiftImm(vecOpUshr, rd, rn, operandShiftImm(k), arr)
	}
	m.insert(i)
}

func (m *machine) lowerVShift(op ssa.Opcode, rd regalloc.VReg, rn, rm operand, arr vecArrangement) {
	var modulo byte
	switch arr {
	case vecArrangement16B:
		modulo = 0x7 // Modulo 8.
	case vecArrangement8H:
		modulo = 0xf // Modulo 16.
	case vecArrangement4S:
		modulo = 0x1f // Modulo 32.
	case vecArrangement2D:
		modulo = 0x3f // Modulo 64.
	default:
		panic("unsupported arrangment " + arr.String())
	}

	rtmp := operandNR(m.compiler.AllocateVReg(ssa.TypeI64))
	vtmp := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))

	and := m.allocateInstr()
	and.asALUBitmaskImm(aluOpAnd, rtmp.nr(), rm.nr(), uint64(modulo), true)
	m.insert(and)

	if op != ssa.OpcodeVIshl {
		// Negate the amount to make this as right shift.
		neg := m.allocateInstr()
		neg.asALU(aluOpSub, rtmp.nr(), operandNR(xzrVReg), rtmp, true)
		m.insert(neg)
	}

	// Copy the shift amount into a vector register as sshl/ushl requires it to be there.
	dup := m.allocateInstr()
	dup.asVecDup(vtmp.nr(), rtmp, arr)
	m.insert(dup)

	if op == ssa.OpcodeVIshl || op == ssa.OpcodeVSshr {
		sshl := m.allocateInstr()
		sshl.asVecRRR(vecOpSshl, rd, rn, vtmp, arr)
		m.insert(sshl)
	} else {
		ushl := m.allocateInstr()
		ushl.asVecRRR(vecOpUshl, rd, rn, vtmp, arr)
		m.insert(ushl)
	}
}

func (m *machine) lowerVcheckTrue(op ssa.Opcode, rm operand, rd regalloc.VReg, arr vecArrangement) {
	tmp := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))

	// Special case VallTrue for i64x2.
	if op == ssa.OpcodeVallTrue && arr == vecArrangement2D {
		// 	cmeq v3?.2d, v2?.2d, #0
		//	addp v3?.2d, v3?.2d, v3?.2d
		//	fcmp v3?, v3?
		//	cset dst, eq

		ins := m.allocateInstr()
		ins.asVecMisc(vecOpCmeq0, tmp.nr(), rm, vecArrangement2D)
		m.insert(ins)

		addp := m.allocateInstr()
		addp.asVecRRR(vecOpAddp, tmp.nr(), tmp, tmp, vecArrangement2D)
		m.insert(addp)

		fcmp := m.allocateInstr()
		fcmp.asFpuCmp(tmp, tmp, true)
		m.insert(fcmp)

		cset := m.allocateInstr()
		cset.asCSet(rd, false, eq)
		m.insert(cset)

		return
	}

	// Create a scalar value with umaxp or uminv, then compare it against zero.
	ins := m.allocateInstr()
	if op == ssa.OpcodeVanyTrue {
		// 	umaxp v4?.16b, v2?.16b, v2?.16b
		ins.asVecRRR(vecOpUmaxp, tmp.nr(), rm, rm, vecArrangement16B)
	} else {
		// 	uminv d4?, v2?.4s
		ins.asVecLanes(vecOpUminv, tmp.nr(), rm, arr)
	}
	m.insert(ins)

	//	mov x3?, v4?.d[0]
	//	ccmp x3?, #0x0, #0x0, al
	//	cset x3?, ne
	//	mov x0, x3?

	movv := m.allocateInstr()
	movv.asMovFromVec(rd, tmp, vecArrangementD, vecIndex(0), false)
	m.insert(movv)

	fc := m.allocateInstr()
	fc.asCCmpImm(operandNR(rd), uint64(0), al, 0, true)
	m.insert(fc)

	cset := m.allocateInstr()
	cset.asCSet(rd, false, ne)
	m.insert(cset)
}

func (m *machine) lowerVhighBits(rm operand, rd regalloc.VReg, arr vecArrangement) {
	r0 := operandNR(m.compiler.AllocateVReg(ssa.TypeI64))
	v0 := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))
	v1 := operandNR(m.compiler.AllocateVReg(ssa.TypeV128))

	switch arr {
	case vecArrangement16B:
		//	sshr v6?.16b, v2?.16b, #7
		//	movz x4?, #0x201, lsl 0
		//	movk x4?, #0x804, lsl 16
		//	movk x4?, #0x2010, lsl 32
		//	movk x4?, #0x8040, lsl 48
		//	dup v5?.2d, x4?
		//	and v6?.16b, v6?.16b, v5?.16b
		//	ext v5?.16b, v6?.16b, v6?.16b, #8
		//	zip1 v5?.16b, v6?.16b, v5?.16b
		//	addv s5?, v5?.8h
		//	umov s3?, v5?.h[0]

		// Right arithmetic shift on the original vector and store the result into v1. So we have:
		// v1[i] = 0xff if vi<0, 0 otherwise.
		sshr := m.allocateInstr()
		sshr.asVecShiftImm(vecOpSshr, v1.nr(), rm, operandShiftImm(7), vecArrangement16B)
		m.insert(sshr)

		// Load the bit mask into r0.
		m.insertMOVZ(r0.nr(), 0x0201, 0, true)
		m.insertMOVK(r0.nr(), 0x0804, 1, true)
		m.insertMOVK(r0.nr(), 0x2010, 2, true)
		m.insertMOVK(r0.nr(), 0x8040, 3, true)

		// dup r0 to v0.
		dup := m.allocateInstr()
		dup.asVecDup(v0.nr(), r0, vecArrangement2D)
		m.insert(dup)

		// Lane-wise logical AND with the bit mask, meaning that we have
		// v[i] = (1 << i) if vi<0, 0 otherwise.
		//
		// Below, we use the following notation:
		// wi := (1 << i) if vi<0, 0 otherwise.
		and := m.allocateInstr()
		and.asVecRRR(vecOpAnd, v1.nr(), v1, v0, vecArrangement16B)
		m.insert(and)

		// Swap the lower and higher 8 byte elements, and write it into v0, meaning that we have
		// v0[i] = w(i+8) if i < 8, w(i-8) otherwise.
		ext := m.allocateInstr()
		ext.asVecExtract(v0.nr(), v1, v1, vecArrangement16B, uint32(8))
		m.insert(ext)

		// v = [w0, w8, ..., w7, w15]
		zip1 := m.allocateInstr()
		zip1.asVecPermute(vecOpZip1, v0.nr(), v1, v0, vecArrangement16B)
		m.insert(zip1)

		// v.h[0] = w0 + ... + w15
		addv := m.allocateInstr()
		addv.asVecLanes(vecOpAddv, v0.nr(), v0, vecArrangement8H)
		m.insert(addv)

		// Extract the v.h[0] as the result.
		movfv := m.allocateInstr()
		movfv.asMovFromVec(rd, v0, vecArrangementH, vecIndex(0), false)
		m.insert(movfv)
	case vecArrangement8H:
		//	sshr v6?.8h, v2?.8h, #15
		//	movz x4?, #0x1, lsl 0
		//	movk x4?, #0x2, lsl 16
		//	movk x4?, #0x4, lsl 32
		//	movk x4?, #0x8, lsl 48
		//	dup v5?.2d, x4?
		//	lsl x4?, x4?, 0x4
		//	ins v5?.d[1], x4?
		//	and v5?.16b, v6?.16b, v5?.16b
		//	addv s5?, v5?.8h
		//	umov s3?, v5?.h[0]

		// Right arithmetic shift on the original vector and store the result into v1. So we have:
		// v[i] = 0xffff if vi<0, 0 otherwise.
		sshr := m.allocateInstr()
		sshr.asVecShiftImm(vecOpSshr, v1.nr(), rm, operandShiftImm(15), vecArrangement8H)
		m.insert(sshr)

		// Load the bit mask into r0.
		m.lowerConstantI64(r0.nr(), 0x0008000400020001)

		// dup r0 to vector v0.
		dup := m.allocateInstr()
		dup.asVecDup(v0.nr(), r0, vecArrangement2D)
		m.insert(dup)

		lsl := m.allocateInstr()
		lsl.asALUShift(aluOpLsl, r0.nr(), r0, operandShiftImm(4), true)
		m.insert(lsl)

		movv := m.allocateInstr()
		movv.asMovToVec(v0.nr(), r0, vecArrangementD, vecIndex(1))
		m.insert(movv)

		// Lane-wise logical AND with the bitmask, meaning that we have
		// v[i] = (1 << i)     if vi<0, 0 otherwise for i=0..3
		//      = (1 << (i+4)) if vi<0, 0 otherwise for i=3..7
		and := m.allocateInstr()
		and.asVecRRR(vecOpAnd, v0.nr(), v1, v0, vecArrangement16B)
		m.insert(and)

		addv := m.allocateInstr()
		addv.asVecLanes(vecOpAddv, v0.nr(), v0, vecArrangement8H)
		m.insert(addv)

		movfv := m.allocateInstr()
		movfv.asMovFromVec(rd, v0, vecArrangementH, vecIndex(0), false)
		m.insert(movfv)
	case vecArrangement4S:
		// 	sshr v6?.8h, v2?.8h, #15
		//	movz x4?, #0x1, lsl 0
		//	movk x4?, #0x2, lsl 16
		//	movk x4?, #0x4, lsl 32
		//	movk x4?, #0x8, lsl 48
		//	dup v5?.2d, x4?
		//	lsl x4?, x4?, 0x4
		//	ins v5?.d[1], x4?
		//	and v5?.16b, v6?.16b, v5?.16b
		//	addv s5?, v5?.8h
		//	umov s3?, v5?.h[0]

		// Right arithmetic shift on the original vector and store the result into v1. So we have:
		// v[i] = 0xffffffff if vi<0, 0 otherwise.
		sshr := m.allocateInstr()
		sshr.asVecShiftImm(vecOpSshr, v1.nr(), rm, operandShiftImm(31), vecArrangement4S)
		m.insert(sshr)

		// Load the bit mask into r0.
		m.lowerConstantI64(r0.nr(), 0x0000000200000001)

		// dup r0 to vector v0.
		dup := m.allocateInstr()
		dup.asVecDup(v0.nr(), r0, vecArrangement2D)
		m.insert(dup)

		lsl := m.allocateInstr()
		lsl.asALUShift(aluOpLsl, r0.nr(), r0, operandShiftImm(2), true)
		m.insert(lsl)

		movv := m.allocateInstr()
		movv.asMovToVec(v0.nr(), r0, vecArrangementD, vecIndex(1))
		m.insert(movv)

		// Lane-wise logical AND with the bitmask, meaning that we have
		// v[i] = (1 << i)     if vi<0, 0 otherwise for i in [0, 1]
		//      = (1 << (i+4)) if vi<0, 0 otherwise for i in [2, 3]
		and := m.allocateInstr()
		and.asVecRRR(vecOpAnd, v0.nr(), v1, v0, vecArrangement16B)
		m.insert(and)

		addv := m.allocateInstr()
		addv.asVecLanes(vecOpAddv, v0.nr(), v0, vecArrangement4S)
		m.insert(addv)

		movfv := m.allocateInstr()
		movfv.asMovFromVec(rd, v0, vecArrangementS, vecIndex(0), false)
		m.insert(movfv)
	case vecArrangement2D:
		// 	mov d3?, v2?.d[0]
		//	mov x4?, v2?.d[1]
		//	lsr x4?, x4?, 0x3f
		//	lsr d3?, d3?, 0x3f
		//	add s3?, s3?, w4?, lsl #1

		// Move the lower 64-bit int into result.
		movv0 := m.allocateInstr()
		movv0.asMovFromVec(rd, rm, vecArrangementD, vecIndex(0), false)
		m.insert(movv0)

		// Move the higher 64-bit int into r0.
		movv1 := m.allocateInstr()
		movv1.asMovFromVec(r0.nr(), rm, vecArrangementD, vecIndex(1), false)
		m.insert(movv1)

		// Move the sign bit into the least significant bit.
		lsr1 := m.allocateInstr()
		lsr1.asALUShift(aluOpLsr, r0.nr(), r0, operandShiftImm(63), true)
		m.insert(lsr1)

		lsr2 := m.allocateInstr()
		lsr2.asALUShift(aluOpLsr, rd, operandNR(rd), operandShiftImm(63), true)
		m.insert(lsr2)

		// rd = (r0<<1) | rd
		lsl := m.allocateInstr()
		lsl.asALU(aluOpAdd, rd, operandNR(rd), operandSR(r0.nr(), 1, shiftOpLSL), false)
		m.insert(lsl)
	default:
		panic("Unsupported " + arr.String())
	}
}

func (m *machine) lowerVecMisc(op vecOp, instr *ssa.Instruction) {
	x, lane := instr.ArgWithLane()
	arr := ssaLaneToArrangement(lane)
	ins := m.allocateInstr()
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rd := m.compiler.VRegOf(instr.Return())
	ins.asVecMisc(op, rd, rn, arr)
	m.insert(ins)
}

func (m *machine) lowerVecRRR(op vecOp, x, y, ret ssa.Value, arr vecArrangement) {
	ins := m.allocateInstr()
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	rd := m.compiler.VRegOf(ret)
	ins.asVecRRR(op, rd, rn, rm, arr)
	m.insert(ins)
}

func (m *machine) lowerVIMul(rd regalloc.VReg, rn, rm operand, arr vecArrangement) {
	if arr != vecArrangement2D {
		mul := m.allocateInstr()
		mul.asVecRRR(vecOpMul, rd, rn, rm, arr)
		m.insert(mul)
	} else {
		tmp1 := m.compiler.AllocateVReg(ssa.TypeV128)
		tmp2 := m.compiler.AllocateVReg(ssa.TypeV128)
		tmp3 := m.compiler.AllocateVReg(ssa.TypeV128)

		tmpRes := m.compiler.AllocateVReg(ssa.TypeV128)

		// Following the algorithm in https://chromium-review.googlesource.com/c/v8/v8/+/1781696
		rev64 := m.allocateInstr()
		rev64.asVecMisc(vecOpRev64, tmp2, rm, vecArrangement4S)
		m.insert(rev64)

		mul := m.allocateInstr()
		mul.asVecRRR(vecOpMul, tmp2, operandNR(tmp2), rn, vecArrangement4S)
		m.insert(mul)

		xtn1 := m.allocateInstr()
		xtn1.asVecMisc(vecOpXtn, tmp1, rn, vecArrangement2S)
		m.insert(xtn1)

		addp := m.allocateInstr()
		addp.asVecRRR(vecOpAddp, tmp2, operandNR(tmp2), operandNR(tmp2), vecArrangement4S)
		m.insert(addp)

		xtn2 := m.allocateInstr()
		xtn2.asVecMisc(vecOpXtn, tmp3, rm, vecArrangement2S)
		m.insert(xtn2)

		// Note: do not write the result directly into result yet. This is the same reason as in bsl.
		// In short, in UMLAL instruction, the result register is also one of the source register, and
		// the value on the result register is significant.
		shll := m.allocateInstr()
		shll.asVecMisc(vecOpShll, tmpRes, operandNR(tmp2), vecArrangement2S)
		m.insert(shll)

		umlal := m.allocateInstr()
		umlal.asVecRRRRewrite(vecOpUmlal, tmpRes, operandNR(tmp3), operandNR(tmp1), vecArrangement2S)
		m.insert(umlal)

		mov := m.allocateInstr()
		mov.asFpuMov128(rd, tmpRes)
		m.insert(mov)
	}
}

func (m *machine) lowerVMinMaxPseudo(instr *ssa.Instruction, max bool) {
	x, y, lane := instr.Arg2WithLane()
	arr := ssaLaneToArrangement(lane)

	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)

	// Note: this usage of tmp is important.
	// BSL modifies the destination register, so we need to use a temporary register so that
	// the actual definition of the destination register happens *after* the BSL instruction.
	// That way, we can force the spill instruction to be inserted after the BSL instruction.
	tmp := m.compiler.AllocateVReg(ssa.TypeV128)

	fcmgt := m.allocateInstr()
	if max {
		fcmgt.asVecRRR(vecOpFcmgt, tmp, rm, rn, arr)
	} else {
		// If min, swap the args.
		fcmgt.asVecRRR(vecOpFcmgt, tmp, rn, rm, arr)
	}
	m.insert(fcmgt)

	bsl := m.allocateInstr()
	bsl.asVecRRRRewrite(vecOpBsl, tmp, rm, rn, vecArrangement16B)
	m.insert(bsl)

	res := operandNR(m.compiler.VRegOf(instr.Return()))
	mov2 := m.allocateInstr()
	mov2.asFpuMov128(res.nr(), tmp)
	m.insert(mov2)
}

func (m *machine) lowerIRem(execCtxVReg regalloc.VReg, rd, rn regalloc.VReg, rm operand, _64bit, signed bool) {
	typ := ssa.TypeI32
	if _64bit {
		typ = ssa.TypeI64
	}
	// The quotient has a register of its own, so that rd is defined once, by the msub.
	quotient := m.compiler.AllocateVReg(typ)
	div := m.allocateInstr()
	if signed {
		div.asALU(aluOpSDiv, quotient, operandNR(rn), rm, _64bit)
	} else {
		div.asALU(aluOpUDiv, quotient, operandNR(rn), rm, _64bit)
	}
	m.insert(div)

	// Check if rm is zero:
	m.exitIfNot(execCtxVReg, registerAsRegNotZeroCond(rm.nr()), _64bit, nativeapi.ExitCodeIntegerDivisionByZero)

	msub := m.allocateInstr()
	msub.asALURRRR(aluOpMSub, rd, operandNR(quotient), rm, rn, _64bit)
	m.insert(msub)
}

func (m *machine) lowerIDiv(execCtxVReg, rd regalloc.VReg, rn, rm operand, _64bit, signed bool) {
	div := m.allocateInstr()

	if signed {
		div.asALU(aluOpSDiv, rd, rn, rm, _64bit)
	} else {
		div.asALU(aluOpUDiv, rd, rn, rm, _64bit)
	}
	m.insert(div)

	// Check if rm is zero:
	m.exitIfNot(execCtxVReg, registerAsRegNotZeroCond(rm.nr()), _64bit, nativeapi.ExitCodeIntegerDivisionByZero)

	if signed {
		// We need to check the signed overflow which happens iff "math.MinInt{32,64} / -1"
		minusOneCheck := m.allocateInstr()
		// Sets eq condition if rm == -1.
		minusOneCheck.asALU(aluOpAddS, xzrVReg, rm, operandImm12(1, 0), _64bit)
		m.insert(minusOneCheck)

		ccmp := m.allocateInstr()
		// If eq condition is set, sets the flag by the result based on "rn - 1", otherwise clears the flag.
		ccmp.asCCmpImm(rn, 1, eq, 0, _64bit)
		m.insert(ccmp)

		// Check the overflow flag.
		m.exitIfNot(execCtxVReg, vs.invert().asCond(), false, nativeapi.ExitCodeIntegerOverflow)
	}
}

// exitIfNot emits a conditional branch to exit if the condition is not met.
// If `c` (cond type) is a register, `cond64bit` must be chosen to indicate whether the register is 32-bit or 64-bit.
// Otherwise, `cond64bit` is ignored. With no execution context, it branches to the function's shared trap
// island for code, which reloads the context itself.
func (m *machine) exitIfNot(execCtxVReg regalloc.VReg, c cond, cond64bit bool, code nativeapi.ExitCode) {
	if !execCtxVReg.Valid() {
		cbr := m.allocateInstr()
		cbr.asCondBr(invertTrapCond(c), m.getOrCreateTrapIsland(code), cond64bit)
		m.insert(cbr)
		return
	}
	execCtxTmp := m.copyToTmp(execCtxVReg)

	cbr := m.allocateInstr()
	m.insert(cbr)
	m.lowerExitWithCode(execCtxTmp, code)
	// Conditional branch target is after exit.
	l := m.insertBrTargetLabel()
	cbr.asCondBr(c, l, cond64bit)
}

func (m *machine) lowerFcopysign(x, y, ret ssa.Value) {
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	var tmpI, tmpF regalloc.VReg
	_64 := x.Type() == ssa.TypeF64
	if _64 {
		tmpF = m.compiler.AllocateVReg(ssa.TypeF64)
		tmpI = m.compiler.AllocateVReg(ssa.TypeI64)
	} else {
		tmpF = m.compiler.AllocateVReg(ssa.TypeF32)
		tmpI = m.compiler.AllocateVReg(ssa.TypeI32)
	}
	rd := m.compiler.VRegOf(ret)
	m.lowerFcopysignImpl(rd, rn, rm, tmpI, tmpF, _64)
}

func (m *machine) lowerFcopysignImpl(rd regalloc.VReg, rn, rm operand, tmpI, tmpF regalloc.VReg, _64bit bool) {
	// This is exactly the same code emitted by GCC for "__builtin_copysign":
	//
	//    mov     x0, -9223372036854775808
	//    fmov    d2, x0
	//    vbit    v0.8b, v1.8b, v2.8b
	//

	setMSB := m.allocateInstr()
	if _64bit {
		m.lowerConstantI64(tmpI, math.MinInt64)
		setMSB.asFpuMovFromInt(tmpF, operandNR(tmpI), true)
	} else {
		m.lowerConstantI32(tmpI, math.MinInt32)
		setMSB.asFpuMovFromInt(tmpF, operandNR(tmpI), false)
	}
	m.insert(setMSB)

	tmpReg := m.compiler.AllocateVReg(ssa.TypeF64)

	mov := m.allocateInstr()
	mov.asFpuMov64(tmpReg, rn.nr())
	m.insert(mov)

	vbit := m.allocateInstr()
	vbit.asVecRRRRewrite(vecOpBit, tmpReg, rm, operandNR(tmpF), vecArrangement8B)
	m.insert(vbit)

	movDst := m.allocateInstr()
	movDst.asFpuMov64(rd, tmpReg)
	m.insert(movDst)
}

func (m *machine) lowerBitcast(instr *ssa.Instruction) {
	v, dstType := instr.BitcastData()
	srcType := v.Type()
	rn := m.getOperand_NR(m.compiler.ValueDefinition(v), extModeNone)
	rd := m.compiler.VRegOf(instr.Return())
	srcInt := srcType.IsInt()
	dstInt := dstType.IsInt()
	switch {
	case srcInt && !dstInt: // Int to Float:
		mov := m.allocateInstr()
		mov.asFpuMovFromInt(rd, rn, srcType.Bits() == 64)
		m.insert(mov)
	case !srcInt && dstInt: // Float to Int:
		mov := m.allocateInstr()
		var arr vecArrangement
		if dstType.Bits() == 64 {
			arr = vecArrangementD
		} else {
			arr = vecArrangementS
		}
		mov.asMovFromVec(rd, rn, arr, vecIndex(0), false)
		m.insert(mov)
	case srcInt && dstInt: // Int to Int:
		// Both ends live in a general register, so reinterpreting the bits is a copy of
		// the destination width: mov32 is ORR Wd, WZR, Wn (which zeroes bits [63:32],
		// exactly what a 32-bit value is) and mov64 is ORR Xd, XZR, Xn.
		mov := m.allocateInstr()
		if dstType.Bits() == 64 {
			mov.asMove64(rd, rn.nr())
		} else {
			mov.asMove32(rd, rn.nr())
		}
		m.insert(mov)
	default: // Float to Float, or vector to vector:
		// Both ends live in a vector register, so this is a copy as well: MOV Vd.16B, Vn.16B.
		mov := m.allocateInstr()
		if dstType.Bits() == 128 {
			mov.asFpuMov128(rd, rn.nr())
		} else {
			mov.asFpuMov64(rd, rn.nr())
		}
		m.insert(mov)
	}
}

func (m *machine) lowerFpuUniOp(op fpuUniOp, in, out ssa.Value) {
	rn := m.getOperand_NR(m.compiler.ValueDefinition(in), extModeNone)
	rd := m.compiler.VRegOf(out)

	neg := m.allocateInstr()
	neg.asFpuRR(op, rd, rn, in.Type().Bits() == 64)
	m.insert(neg)
}

func (m *machine) lowerFpuToInt(rd regalloc.VReg, rn operand, ctx regalloc.VReg, signed, src64bit, dst64bit, nonTrapping bool) {
	if !nonTrapping {
		// A NaN traps as an invalid conversion, and a value whose truncation the integer cannot hold as an
		// overflow. Comparisons tell both, where reading the FPSR after the conversion would wait for every
		// float instruction before it.
		fcmp := func(y operand) {
			c := m.allocateInstr()
			c.asFpuCmp(rn, y, src64bit)
			m.insert(c)
		}
		fcmp(rn)
		m.exitIfNot(ctx, vc.asCond(), false, nativeapi.ExitCodeInvalidConversionToInteger)
		lo, loInclusive, hi := fpuToIntBounds(signed, src64bit, dst64bit)
		for _, b := range [2]struct {
			v    float64
			cond condFlag
		}{{lo, gt}, {hi, lt}} {
			if b.cond == gt && loInclusive {
				b.cond = ge
			}
			var bound regalloc.VReg
			if src64bit {
				bound = m.compiler.AllocateVReg(ssa.TypeF64)
				m.lowerFpuConst64(bound, math.Float64bits(b.v))
			} else {
				bound = m.compiler.AllocateVReg(ssa.TypeF32)
				m.lowerFpuConst32(bound, uint64(math.Float32bits(float32(b.v))))
			}
			fcmp(operandNR(bound))
			m.exitIfNot(ctx, b.cond.asCond(), false, nativeapi.ExitCodeIntegerOverflow)
		}
	}

	cvt := m.allocateInstr()
	cvt.asFpuToInt(rd, rn, signed, src64bit, dst64bit)
	m.insert(cvt)
}

// fpuToIntBounds returns the floats a value converted to an integer must lie between: above lo, or at lo
// where loInclusive, and below hi. Each is the end of the range the integer holds where a float of the
// source's width is that end, and otherwise the nearest such float outside it, so that every value
// whose truncation the integer holds passes.
func fpuToIntBounds(signed, src64bit, dst64bit bool) (lo float64, loInclusive bool, hi float64) {
	bits := 32
	if dst64bit {
		bits = 64
	}
	if !signed {
		return -1, false, math.Ldexp(1, bits)
	}
	hi = math.Ldexp(1, bits-1)
	if bits == 32 && src64bit {
		return -hi - 1, false, hi
	}
	return -hi, true, hi
}

func (m *machine) lowerIntToFpu(rd regalloc.VReg, rn operand, signed, src64bit, dst64bit bool) {
	cvt := m.allocateInstr()
	cvt.asIntToFpu(rd, rn, signed, src64bit, dst64bit)
	m.insert(cvt)
}

func (m *machine) lowerFpuBinOp(si *ssa.Instruction) {
	instr := m.allocateInstr()
	var op fpuBinOp
	switch si.Opcode() {
	case ssa.OpcodeFadd:
		op = fpuBinOpAdd
	case ssa.OpcodeFsub:
		op = fpuBinOpSub
	case ssa.OpcodeFmul:
		op = fpuBinOpMul
	case ssa.OpcodeFdiv:
		op = fpuBinOpDiv
	case ssa.OpcodeFmax:
		op = fpuBinOpMax
	case ssa.OpcodeFmin:
		op = fpuBinOpMin
	}
	x, y := si.Arg2()
	xDef, yDef := m.compiler.ValueDefinition(x), m.compiler.ValueDefinition(y)
	rn := m.getOperand_NR(xDef, extModeNone)
	rm := m.getOperand_NR(yDef, extModeNone)
	rd := m.compiler.VRegOf(si.Return())
	instr.asFpuRRR(op, rd, rn, rm, x.Type().Bits() == 64)
	m.insert(instr)
}

func (m *machine) lowerSubOrAdd(si *ssa.Instruction, add bool) {
	x, y := si.Arg2()
	if !x.Type().IsInt() {
		panic("BUG?")
	}

	xDef, yDef := m.def32(x), m.def32(y)

	// Fold a feeding multiply into MADD/MSUB. `(a*b)-y` has no such form -- MSUB
	// subtracts the product -- so on a subtract only y may be the multiply. On an
	// add either may be, except when y is a constant: the plain form keeps that as
	// an imm12 while MADD would need it materialized into a register.
	if m.tryLowerMulAccumulate(si, yDef, xDef, add) {
		return
	}
	if add && !(yDef.IsFromInstr() && yDef.Instr.Constant()) &&
		m.tryLowerMulAccumulate(si, xDef, yDef, true) {
		return
	}

	// 0 - y is neg: sub rd, zr, y, where register 31 is the zero register only in the shifted form.
	if !add && xDef.IsFromInstr() && xDef.Instr.Constant() && xDef.Instr.ConstantVal() == 0 {
		xDef.Instr.MarkLowered()
		alu := m.allocateInstr()
		alu.asALU(aluOpSub, m.compiler.VRegOf(si.Return()), operandNR(xzrVReg), m.getOperand_SR_NR(yDef, extModeNone), x.Type().Bits() == 64)
		m.insert(alu)
		return
	}

	rn := m.getOperand_NR(xDef, extModeNone)
	rm, yNegated := m.getOperand_MaybeNegatedImm12_ER_SR_NR(yDef, extModeNone)

	var aop aluOp
	switch {
	case add && !yNegated: // rn+rm = x+y
		aop = aluOpAdd
	case add && yNegated: // rn-rm = x-(-y) = x+y
		aop = aluOpSub
	case !add && !yNegated: // rn-rm = x-y
		aop = aluOpSub
	case !add && yNegated: // rn+rm = x-(-y) = x-y
		aop = aluOpAdd
	}
	rd := m.compiler.VRegOf(si.Return())
	alu := m.allocateInstr()
	alu.asALU(aop, rd, rn, rm, x.Type().Bits() == 64)
	m.insert(alu)
}

// tryLowerMulAccumulate lowers `acc + a*b` (add) or `acc - a*b` (!add) as a single
// MADD/MSUB when mulDef is a multiply this instruction may consume, and reports
// whether it did. On Apple and Neoverse cores the fused form has the same latency
// as the MUL alone, so the accumulate comes for free.
func (m *machine) tryLowerMulAccumulate(si *ssa.Instruction, mulDef, accDef backend.SSAValueDefinition, add bool) bool {
	if !m.compiler.MatchInstr(mulDef, ssa.OpcodeImul) {
		return false
	}
	a, b := mulDef.Instr.Arg2()
	op := aluOpMSub
	if add {
		op = aluOpMAdd
	}
	var rn, rm operand
	if wn, wm, signed, ok := m.widenedFactors(a, b); ok {
		rn, rm = wn, wm
		switch {
		case signed && add:
			op = aluOpSMAddL
		case signed:
			op = aluOpSMSubL
		case add:
			op = aluOpUMAddL
		default:
			op = aluOpUMSubL
		}
	} else {
		rn = m.getOperand_NR(m.compiler.ValueDefinition(a), extModeNone)
		rm = m.getOperand_NR(m.compiler.ValueDefinition(b), extModeNone)
	}
	ra := m.getOperand_NR(accDef, extModeNone)
	mulDef.Instr.MarkLowered()

	mla := m.allocateInstr()
	mla.asALURRRR(op, m.compiler.VRegOf(si.Return()), rn, rm, ra.nr(), si.Return().Type().Bits() == 64)
	m.insert(mla)
	return true
}

// widenedFactors returns, for a 64-bit multiplication of x and y, the 32-bit values whose product it is
// where both are extended from 32 bits the same way, only for it, or one is so and the other a constant
// that fits 32 bits so extended: smull and umull multiply those and extend themselves. signed is which
// way. It reports false, lowering nothing, otherwise.
func (m *machine) widenedFactors(x, y ssa.Value) (rn, rm operand, signed, ok bool) {
	if x.Type() != ssa.TypeI64 {
		return
	}
	xd, yd := m.compiler.ValueDefinition(x), m.compiler.ValueDefinition(y)
	// extendOf reports whether d is a 32 to 64-bit extend for this multiplication alone, and which way.
	extendOf := func(d backend.SSAValueDefinition) (signed, ok bool) {
		if m.compiler.MatchInstr(d, ssa.OpcodeSExtend) || m.compiler.MatchInstr(d, ssa.OpcodeUExtend) {
			if from, _, s := d.Instr.ExtendData(); from == 32 {
				return s, true
			}
		}
		return false, false
	}
	xs, xok := extendOf(xd)
	if !xok {
		xd, yd = yd, xd
		if xs, xok = extendOf(xd); !xok {
			return
		}
	}
	src := func(d backend.SSAValueDefinition) operand {
		d.Instr.MarkLowered()
		return m.getOperand_NR(m.compiler.ValueDefinition(d.Instr.Arg()), extModeNone)
	}
	if ys, yok := extendOf(yd); yok {
		if ys != xs {
			return
		}
		return src(xd), src(yd), xs, true
	}
	if !m.compiler.MatchInstr(yd, ssa.OpcodeIconst) {
		return
	}
	k := yd.Instr.ConstantVal()
	if xs && int64(k) != int64(int32(k)) || !xs && k>>32 != 0 {
		return
	}
	yd.Instr.MarkLowered()
	kr := m.compiler.AllocateVReg(ssa.TypeI32)
	m.lowerConstantI32(kr, int32(k))
	return src(xd), operandNR(kr), xs, true
}

// InsertMove implements backend.Machine.
func (m *machine) InsertMove(dst, src regalloc.VReg, typ ssa.Type) {
	instr := m.allocateInstr()
	switch typ {
	case ssa.TypeI32, ssa.TypeI64:
		instr.asMove64(dst, src)
	case ssa.TypeF32, ssa.TypeF64:
		instr.asFpuMov64(dst, src)
	case ssa.TypeV128:
		instr.asFpuMov128(dst, src)
	default:
		// typ only picks the register class and the width to copy, and every ssa.Type
		// other than the ones above is handled by the register class alone. Copy the
		// whole register: ORR Xd, XZR, Xn for a general register, MOV Vd.16B, Vn.16B
		// for a vector one. Copying more bits than the value needs is harmless.
		if src.RegType() == regalloc.RegTypeInt {
			instr.asMove64(dst, src)
		} else {
			instr.asFpuMov128(dst, src)
		}
	}
	m.insert(instr)
}

func (m *machine) lowerIcmp(si *ssa.Instruction) {
	x, y, c := si.IcmpData()
	flag := condFlagFromSSAIntegerCmpCond(c)

	in64bit := x.Type().Bits() == 64
	var ext extMode
	if in64bit {
		if c.Signed() {
			ext = extModeSignExtend64
		} else {
			ext = extModeZeroExtend64
		}
	} else {
		if c.Signed() {
			ext = extModeSignExtend32
		} else {
			ext = extModeZeroExtend32
		}
	}

	rn := m.getOperand_NR(m.def32(x), ext)
	rm := m.getOperand_Imm12_ER_SR_NR(m.def32(y), ext)
	alu := m.allocateInstr()
	alu.asALU(aluOpSubS, xzrVReg, rn, rm, in64bit)
	m.insert(alu)

	cset := m.allocateInstr()
	cset.asCSet(m.compiler.VRegOf(si.Return()), false, flag)
	m.insert(cset)
}

func (m *machine) lowerVIcmp(si *ssa.Instruction) {
	x, y, c, lane := si.VIcmpData()
	flag := condFlagFromSSAIntegerCmpCond(c)
	arr := ssaLaneToArrangement(lane)

	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	rd := m.compiler.VRegOf(si.Return())

	switch flag {
	case eq:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmeq, rd, rn, rm, arr)
		m.insert(cmp)
	case ne:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmeq, rd, rn, rm, arr)
		m.insert(cmp)
		not := m.allocateInstr()
		not.asVecMisc(vecOpNot, rd, operandNR(rd), vecArrangement16B)
		m.insert(not)
	case ge:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmge, rd, rn, rm, arr)
		m.insert(cmp)
	case gt:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmgt, rd, rn, rm, arr)
		m.insert(cmp)
	case le:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmge, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	case lt:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmgt, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	case hs:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmhs, rd, rn, rm, arr)
		m.insert(cmp)
	case hi:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmhi, rd, rn, rm, arr)
		m.insert(cmp)
	case ls:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmhs, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	case lo:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpCmhi, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	}
}

func (m *machine) lowerVFcmp(si *ssa.Instruction) {
	x, y, c, lane := si.VFcmpData()
	flag := condFlagFromSSAFloatCmpCond(c)
	arr := ssaLaneToArrangement(lane)

	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	rd := m.compiler.VRegOf(si.Return())

	switch flag {
	case eq:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmeq, rd, rn, rm, arr)
		m.insert(cmp)
	case ne:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmeq, rd, rn, rm, arr)
		m.insert(cmp)
		not := m.allocateInstr()
		not.asVecMisc(vecOpNot, rd, operandNR(rd), vecArrangement16B)
		m.insert(not)
	case ge:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmge, rd, rn, rm, arr)
		m.insert(cmp)
	case gt:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmgt, rd, rn, rm, arr)
		m.insert(cmp)
	case mi:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmgt, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	case ls:
		cmp := m.allocateInstr()
		cmp.asVecRRR(vecOpFcmge, rd, rm, rn, arr) // rm, rn are swapped
		m.insert(cmp)
	}
}

func (m *machine) lowerVfpuToInt(rd regalloc.VReg, rn operand, arr vecArrangement, signed bool) {
	cvt := m.allocateInstr()
	if signed {
		cvt.asVecMisc(vecOpFcvtzs, rd, rn, arr)
	} else {
		cvt.asVecMisc(vecOpFcvtzu, rd, rn, arr)
	}
	m.insert(cvt)

	if arr == vecArrangement2D {
		narrow := m.allocateInstr()
		if signed {
			narrow.asVecMisc(vecOpSqxtn, rd, operandNR(rd), vecArrangement2S)
		} else {
			narrow.asVecMisc(vecOpUqxtn, rd, operandNR(rd), vecArrangement2S)
		}
		m.insert(narrow)
	}
}

func (m *machine) lowerVfpuFromInt(rd regalloc.VReg, rn operand, arr vecArrangement, signed bool) {
	cvt := m.allocateInstr()
	if signed {
		cvt.asVecMisc(vecOpScvtf, rd, rn, arr)
	} else {
		cvt.asVecMisc(vecOpUcvtf, rd, rn, arr)
	}
	m.insert(cvt)
}

func (m *machine) lowerShifts(si *ssa.Instruction, ext extMode, aluOp aluOp) {
	x, amount := si.Arg2()
	if (aluOp == aluOpAsr || aluOp == aluOpLsr) && m.lowerLowBitfield(si, aluOp == aluOpAsr) {
		return
	}
	rn := m.getOperand_NR(m.def32(x), ext)
	rm := m.getOperand_ShiftImm_NR(m.def32(amount), ext, x.Type().Bits())
	rd := m.compiler.VRegOf(si.Return())

	alu := m.allocateInstr()
	alu.asALUShift(aluOp, rd, rn, rm, x.Type().Bits() == 64)
	m.insert(alu)
}

// lowerWrapOfAddOrSub lowers the wrap to 32 bits of a 64-bit add or subtract that nothing else reads as
// the 32-bit add or subtract, the low 32 bits of a sum being the sum of the low 32 bits, and a W write
// the wrap.
func (m *machine) lowerWrapOfAddOrSub(wrap *ssa.Instruction) bool {
	def := m.compiler.ValueDefinition(wrap.Arg())
	add := m.compiler.MatchInstr(def, ssa.OpcodeIadd)
	if wrap.Return().Type() != ssa.TypeI32 || !add && !m.compiler.MatchInstr(def, ssa.OpcodeIsub) {
		return false
	}
	def.Instr.MarkLowered()
	x, y := def.Instr.Arg2()
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm, negated, ok := m.imm12Of32(m.compiler.ValueDefinition(y))
	if !ok {
		rm = m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	}
	add = add != negated
	op := aluOpSub
	if add {
		op = aluOpAdd
	}
	alu := m.allocateInstr()
	alu.asALU(op, m.compiler.VRegOf(wrap.Return()), rn, rm, false)
	m.insert(alu)
	return true
}

// imm12Of32 is the low 32 bits of def as the immediate of a 32-bit add or subtract, negated for the other
// one of the two when that is what fits, if def is a constant either fits.
func (m *machine) imm12Of32(def backend.SSAValueDefinition) (op operand, negated, ok bool) {
	if !def.IsFromInstr() || !def.Instr.Constant() {
		return operand{}, false, false
	}
	k := int64(int32(def.Instr.ConstantVal()))
	if op, ok = asImm12Operand(uint64(k)); !ok {
		op, ok = asImm12Operand(uint64(-k))
		negated = ok
	}
	if ok {
		def.Instr.MarkLowered()
	}
	return op, negated, ok
}

func (m *machine) lowerBitwiseAluOp(si *ssa.Instruction, op aluOp, ignoreResult bool) {
	x, y := si.Arg2()

	xDef, yDef := m.def32(x), m.def32(y)
	rn := m.getOperand_NR(xDef, extModeNone)

	var rd regalloc.VReg
	if ignoreResult {
		rd = xzrVReg
	} else {
		rd = m.compiler.VRegOf(si.Return())
	}

	_64 := x.Type().Bits() == 64
	alu := m.allocateInstr()
	// x ^ ~0 is ~x: orn rd, zr, x.
	if op == aluOpEor && allOnes(yDef, _64) {
		yDef.Instr.MarkLowered()
		alu.asALU(aluOpOrn, rd, operandNR(xzrVReg), rn, _64)
		m.insert(alu)
		return
	}
	// An operand that is ~z, used only here, is z under the instruction that inverts it itself.
	if notOp, ok := map[aluOp]aluOp{aluOpAnd: aluOpBic, aluOpAnds: aluOpBics, aluOpOrr: aluOpOrn, aluOpEor: aluOpEon}[op]; ok {
		if z, ok := m.notOf(yDef, _64); ok {
			alu.asALU(notOp, rd, rn, m.getOperand_NR(m.compiler.ValueDefinition(z), extModeNone), _64)
			m.insert(alu)
			return
		}
	}
	if op == aluOpAnd && m.lowerBitfieldExtract(xDef, yDef, rd, _64) {
		return
	}
	if instr := yDef.Instr; instr != nil && instr.Constant() {
		c := instr.ConstantVal()
		if isBitMaskImmediate(c, _64) {
			// Constant bit wise operations can be lowered to a single instruction.
			alu.asALUBitmaskImm(op, rd, rn.nr(), c, _64)
			m.insert(alu)
			return
		}
	}

	// The operations are commutative: a shift as the first operand folds as well as the second.
	if isConstShift(m, xDef) && !isConstShift(m, yDef) {
		rn = m.getOperand_NR(yDef, extModeNone)
		yDef = xDef
	}
	rm := m.getOperand_SR_NR(yDef, extModeNone)
	alu.asALU(op, rd, rn, rm, _64)
	m.insert(alu)
}

// lowerLowBitfield lowers si, a right shift by a constant k of a left shift by k used only here, as the
// extract of the low width-k bits, sign- or zero-extended: sxtb, sxth or sxtw where they fit. It reports
// false, emitting nothing, otherwise.
func (m *machine) lowerLowBitfield(si *ssa.Instruction, signed bool) bool {
	x, amount := si.Arg2()
	width := uint64(x.Type().Bits())
	xDef, aDef := m.compiler.ValueDefinition(x), m.compiler.ValueDefinition(amount)
	if !aDef.IsFromInstr() || !aDef.Instr.Constant() || !m.compiler.MatchInstr(xDef, ssa.OpcodeIshl) {
		return false
	}
	k := aDef.Instr.ConstantVal() & (width - 1)
	target, inner := xDef.Instr.Arg2()
	iDef := m.compiler.ValueDefinition(inner)
	if k == 0 || !iDef.IsFromInstr() || !iDef.Instr.Constant() || iDef.Instr.ConstantVal()&(width-1) != k {
		return false
	}
	rn := m.getOperand_NR(m.compiler.ValueDefinition(target), extModeNone)
	xDef.Instr.MarkLowered()
	for _, c := range [2]backend.SSAValueDefinition{aDef, iDef} {
		if m.compiler.MatchInstr(c, ssa.OpcodeIconst) {
			c.Instr.MarkLowered()
		}
	}
	op := aluOpUbfx
	if signed {
		op = aluOpSbfx
	}
	bfx := m.allocateInstr()
	bfx.asALUShift(op, m.compiler.VRegOf(si.Return()), rn, operandBitfield(0, byte(width-k)), width == 64)
	m.insert(bfx)
	return true
}

// isConstShift reports whether def is a shift by a constant that getOperand_SR_NR folds.
func isConstShift(m *machine, def backend.SSAValueDefinition) bool {
	if !m.compiler.MatchInstr(def, ssa.OpcodeIshl) && !m.compiler.MatchInstr(def, ssa.OpcodeUshr) && !m.compiler.MatchInstr(def, ssa.OpcodeSshr) {
		return false
	}
	_, amount := def.Instr.Arg2()
	a := m.compiler.ValueDefinition(amount)
	return a.IsFromInstr() && a.Instr.Constant()
}

// lowerBitfieldExtract lowers the and of x and y into rd as a ubfx where one is a logical right shift by
// a constant k, used only here, and the other a constant of the n lowest bits set: the field of n bits
// from bit k on, or of what is left above k. It reports false, emitting nothing, otherwise.
func (m *machine) lowerBitfieldExtract(x, y backend.SSAValueDefinition, rd regalloc.VReg, _64 bool) bool {
	if !m.compiler.MatchInstr(y, ssa.OpcodeIconst) {
		x, y = y, x
	}
	if !m.compiler.MatchInstr(y, ssa.OpcodeIconst) || !m.compiler.MatchInstr(x, ssa.OpcodeUshr) {
		return false
	}
	width := uint64(32)
	if _64 {
		width = 64
	}
	mask := y.Instr.ConstantVal()
	if !_64 {
		mask = uint64(uint32(mask))
	}
	n := uint64(bits.TrailingZeros64(^mask))
	if mask == 0 || mask&(mask+1) != 0 {
		return false
	}
	target, amount := x.Instr.Arg2()
	a := m.compiler.ValueDefinition(amount)
	if !a.IsFromInstr() || !a.Instr.Constant() {
		return false
	}
	k := a.Instr.ConstantVal() & (width - 1)
	if k == 0 {
		return false
	}
	// The shift leaves width-k bits: a mask of more keeps them all.
	n = min(n, width-k)
	rn := m.getOperand_NR(m.compiler.ValueDefinition(target), extModeNone)
	x.Instr.MarkLowered()
	a.Instr.MarkLowered()
	y.Instr.MarkLowered()
	ubfx := m.allocateInstr()
	ubfx.asALUShift(aluOpUbfx, rd, rn, operandBitfield(byte(k), byte(n)), _64)
	m.insert(ubfx)
	return true
}

// allOnes reports whether def is the constant with every bit of its width set.
func allOnes(def backend.SSAValueDefinition, _64 bool) bool {
	if !def.IsFromInstr() || !def.Instr.Constant() {
		return false
	}
	c := def.Instr.ConstantVal()
	if !_64 {
		return uint32(c) == ^uint32(0)
	}
	return c == ^uint64(0)
}

// notOf returns z where def is ~z, a not or an xor with all ones, that nothing else uses, and marks it
// lowered.
func (m *machine) notOf(def backend.SSAValueDefinition, _64 bool) (ssa.Value, bool) {
	switch {
	case m.compiler.MatchInstr(def, ssa.OpcodeBnot):
		def.Instr.MarkLowered()
		return def.Instr.Arg(), true
	case m.compiler.MatchInstr(def, ssa.OpcodeBxor):
		a, b := def.Instr.Arg2()
		if bd := m.compiler.ValueDefinition(b); allOnes(bd, _64) {
			def.Instr.MarkLowered()
			bd.Instr.MarkLowered()
			return a, true
		}
		if ad := m.compiler.ValueDefinition(a); allOnes(ad, _64) {
			def.Instr.MarkLowered()
			ad.Instr.MarkLowered()
			return b, true
		}
	}
	return ssa.ValueInvalid, false
}

// lowerBitwiseNot lowers `rd = ^rn` for OpcodeBnot.
func (m *machine) lowerBitwiseNot(si *ssa.Instruction) {
	x := si.Arg()
	if !x.Type().IsInt() {
		// Bnot is the scalar not; the vector one is OpcodeVbnot, which is lowered to
		// `not vd.16b, vn.16b` and never reaches here.
		panic("BUG: Bnot on " + x.Type().String())
	}
	// Plain register form only: encodeAluRRRShift does not implement aluOpOrn, so the
	// shifted register operand that getOperand_SR_NR could fold in has nowhere to go.
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rd := m.compiler.VRegOf(si.Return())

	// orn rd, xzr, rn, which is the MVN alias: "Logical (shifted register)" with
	// opc=01 and N=1 computes Rn OR NOT(shifted Rm), and 0 OR NOT(rn) is ^rn.
	alu := m.allocateInstr()
	alu.asALU(aluOpOrn, rd, operandNR(xzrVReg), rn, x.Type().Bits() == 64)
	m.insert(alu)
}

func (m *machine) lowerRotl(si *ssa.Instruction) {
	x, y := si.Arg2()
	r := si.Return()
	_64 := r.Type().Bits() == 64

	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	var tmp regalloc.VReg
	if _64 {
		tmp = m.compiler.AllocateVReg(ssa.TypeI64)
	} else {
		tmp = m.compiler.AllocateVReg(ssa.TypeI32)
	}
	rd := m.compiler.VRegOf(r)

	// Encode rotl as neg + rotr: neg is a sub against the zero-reg.
	m.lowerRotlImpl(rd, rn, rm, tmp, _64)
}

func (m *machine) lowerRotlImpl(rd regalloc.VReg, rn, rm operand, tmp regalloc.VReg, is64bit bool) {
	// Encode rotl as neg + rotr: neg is a sub against the zero-reg.
	neg := m.allocateInstr()
	neg.asALU(aluOpSub, tmp, operandNR(xzrVReg), rm, is64bit)
	m.insert(neg)
	alu := m.allocateInstr()
	alu.asALU(aluOpRotR, rd, rn, operandNR(tmp), is64bit)
	m.insert(alu)
}

func (m *machine) lowerRotr(si *ssa.Instruction) {
	x, y := si.Arg2()

	xDef, yDef := m.compiler.ValueDefinition(x), m.compiler.ValueDefinition(y)
	rn := m.getOperand_NR(xDef, extModeNone)
	rm := m.getOperand_NR(yDef, extModeNone)
	rd := m.compiler.VRegOf(si.Return())

	alu := m.allocateInstr()
	alu.asALU(aluOpRotR, rd, rn, rm, si.Return().Type().Bits() == 64)
	m.insert(alu)
}

// zeroExtends32 reports whether instr, producing a 32-bit result, leaves bits [63:32] of the X
// register holding it set to zero, which every write to a W register does:
// https://developer.arm.com/documentation/den0024/a/An-Introduction-to-the-ARMv8-Instruction-Sets/The-ARMv8-instruction-sets/Distinguishing-between-32-bit-and-64-bit-A64-instructions
// A truncation is a mov32, and a comparison a cset of 0 or 1.
// An unsigned 32->64 extend of such a result is the identity, so aliasZeroExtended32 hands the
// extend its operand's register and lowerExtend emits nothing at all for it.
func zeroExtends32(instr *ssa.Instruction) bool {
	if instr == nil {
		return false
	}
	switch instr.Opcode() {
	case
		ssa.OpcodeIadd, ssa.OpcodeIsub, ssa.OpcodeLoad,
		ssa.OpcodeBand, ssa.OpcodeBor, ssa.OpcodeBxor, ssa.OpcodeBnot,
		ssa.OpcodeIshl, ssa.OpcodeUshr, ssa.OpcodeSshr,
		ssa.OpcodeRotl, ssa.OpcodeRotr,
		ssa.OpcodeImul, ssa.OpcodeUdiv, ssa.OpcodeSdiv, ssa.OpcodeUrem, ssa.OpcodeSrem,
		ssa.OpcodeClz, ssa.OpcodeCtz, ssa.OpcodeSelect,
		ssa.OpcodeUload8, ssa.OpcodeUload16, ssa.OpcodeUload32,
		ssa.OpcodeIreduce, ssa.OpcodeIcmp, ssa.OpcodeFcmp:
		return true
	default:
		return false
	}
}

// aliasZeroExtended32 points the result of every unsigned 32->64 extend in blk at the virtual
// register of its operand, whenever that operand's producer already zeroes bits [63:32] (see
// zeroExtends32). The extend then needs no instruction, and -- unlike the register-to-register
// copy this replaces -- the two values no longer interfere, so the register allocator cannot be
// forced to keep them apart.
//
// This runs before any instruction of blk is lowered. Blocks are lowered in reverse post-order and
// a definition dominates its uses, so every consumer of the extend is lowered after this point.
func (m *machine) aliasZeroExtended32(blk ssa.BasicBlock) {
	builder := m.compiler.SSABuilder()
	for cur := blk.Root(); cur != nil; cur = cur.Next() {
		if cur.Opcode() != ssa.OpcodeUExtend {
			continue
		}
		if from, _ := cur.ExtendFromToBits(); from != 32 {
			continue
		}
		arg := cur.Arg()
		def := builder.InstructionOfValue(arg)
		if zeroExtends32(def) || def == nil && m.zeroExtendedParam(builder, arg) {
			m.compiler.AliasVReg(cur.Return(), arg)
		}
	}
}

// zeroExtendedParam reports whether v, a block parameter, is zero-extended where it is: every edge into
// its block passes a value that zeroExtends32, an i32 constant, which is built with a W write, or a
// parameter that is so too. Copies between parameters keep all 64 bits, so a cycle of them is
// zero-extended where everything coming into it is. The entry block's parameters, the function's, are
// not known to be.
func (m *machine) zeroExtendedParam(builder ssa.Builder, v ssa.Value) bool {
	if v.Type() != ssa.TypeI32 {
		return false
	}
	m.zextVisiting = m.zextVisiting[:0]
	return m.zeroExtendedParamIn(builder, v)
}

func (m *machine) zeroExtendedParamIn(builder ssa.Builder, v ssa.Value) bool {
	for _, p := range m.zextVisiting {
		if p == v {
			return true
		}
	}
	blk := m.paramBlockOf(v)
	if blk == nil || blk.EntryBlock() || len(m.zextVisiting) == zeroExtendedParamDepth {
		return false
	}
	idx := -1
	for i := range blk.Params() {
		if blk.Param(i) == v {
			idx = i
		}
	}
	m.zextVisiting = append(m.zextVisiting, v)
	for i := range blk.Preds() {
		found := false
		for br := blk.Pred(i).Tail(); br != nil; br = br.Prev() {
			op := br.Opcode()
			if op != ssa.OpcodeJump && op != ssa.OpcodeBrz && op != ssa.OpcodeBrnz {
				break
			}
			_, args, target := br.BranchData()
			if target != blk.ID() {
				continue
			}
			if idx < 0 || idx >= len(args) {
				return false
			}
			found = true
			a := args[idx]
			def := builder.InstructionOfValue(a)
			switch {
			case def == nil:
				if !m.zeroExtendedParamIn(builder, a) {
					return false
				}
			case zeroExtends32(def), def.Opcode() == ssa.OpcodeIconst:
			default:
				return false
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// zeroExtendedParamDepth is how many parameters deep zeroExtendedParam looks.
const zeroExtendedParamDepth = 8

// paramBlockOf returns the block v is a parameter of, or nil.
func (m *machine) paramBlockOf(v ssa.Value) ssa.BasicBlock {
	if id := int(v.ID()); id < len(m.paramBlocks) {
		return m.paramBlocks[id]
	}
	return nil
}

func (m *machine) lowerExtend(arg, ret ssa.Value, from, to byte, signed bool) {
	rd := m.compiler.VRegOf(ret)
	if !signed && from == 32 && rd == m.compiler.VRegOf(arg) {
		// aliasZeroExtended32 already gave ret the operand's register, whose upper half is known
		// zero, so the extend is a no-op.
		return
	}
	rn := m.getOperand_NR(m.compiler.ValueDefinition(arg), extModeNone)

	ext := m.allocateInstr()
	ext.asExtend(rd, rn.nr(), from, to, signed)
	m.insert(ext)
}

func (m *machine) lowerFcmp(x, y, result ssa.Value, c ssa.FloatCmpCond) {
	rn, rm := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone), m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)

	fc := m.allocateInstr()
	fc.asFpuCmp(rn, rm, x.Type().Bits() == 64)
	m.insert(fc)

	cset := m.allocateInstr()
	cset.asCSet(m.compiler.VRegOf(result), false, condFlagFromSSAFloatCmpCond(c))
	m.insert(cset)
}

func (m *machine) lowerImul(x, y, result ssa.Value) {
	rd := m.compiler.VRegOf(result)
	if rn, rm, signed, ok := m.widenedFactors(x, y); ok {
		op := aluOpUMAddL
		if signed {
			op = aluOpSMAddL
		}
		mul := m.allocateInstr()
		mul.asALURRRR(op, rd, rn, rm, xzrVReg, true)
		m.insert(mul)
		return
	}
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)

	mul := m.allocateInstr()
	mul.asALURRRR(aluOpMAdd, rd, rn, rm, xzrVReg, x.Type().Bits() == 64)
	m.insert(mul)
}

func (m *machine) lowerUmulhi(si *ssa.Instruction) {
	x, y := si.Arg2()
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)
	mul := m.allocateInstr()
	mul.asALURRRR(aluOpUMulH, m.compiler.VRegOf(si.Return()), rn, rm, xzrVReg, true)
	m.insert(mul)
}

func (m *machine) lowerClz(x, result ssa.Value) {
	rd := m.compiler.VRegOf(result)
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	clz := m.allocateInstr()
	clz.asBitRR(bitOpClz, rd, rn.nr(), x.Type().Bits() == 64)
	m.insert(clz)
}

func (m *machine) lowerCtz(x, result ssa.Value) {
	rd := m.compiler.VRegOf(result)
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rbit := m.allocateInstr()
	_64 := x.Type().Bits() == 64
	var tmpReg regalloc.VReg
	if _64 {
		tmpReg = m.compiler.AllocateVReg(ssa.TypeI64)
	} else {
		tmpReg = m.compiler.AllocateVReg(ssa.TypeI32)
	}
	rbit.asBitRR(bitOpRbit, tmpReg, rn.nr(), _64)
	m.insert(rbit)

	clz := m.allocateInstr()
	clz.asBitRR(bitOpClz, rd, tmpReg, _64)
	m.insert(clz)
}

func (m *machine) lowerPopcnt(x, result ssa.Value) {
	// arm64 doesn't have an instruction for population count on scalar register,
	// so we use the vector instruction `cnt`.
	// This is exactly what the official Go implements bits.OneCount.
	// For example, "func () int { return bits.OneCount(10) }" is compiled as
	//
	//    MOVD    $10, R0 ;; Load 10.
	//    FMOVD   R0, F0
	//    VCNT    V0.B8, V0.B8
	//    UADDLV  V0.B8, V0
	//
	// In aarch64 asm, FMOVD is encoded as `ins`, VCNT is `cnt`,
	// and the registers may use different names. In our encoding we use the following
	// instructions:
	//
	//    fmov d0, x0         ;; mov from GPR to vec
	//    cnt v0.16b, v0.16b  ;; we use vec arrangement 16b
	//    uaddlv h0, v0.8b    ;; h0 is still v0 with the dest width specifier 'H', implied when src arrangement is 8b
	//    mov x5, v0.d[0]     ;; finally we mov the result back to a GPR
	//

	rd := m.compiler.VRegOf(result)
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)

	rf1 := operandNR(m.compiler.AllocateVReg(ssa.TypeF64))
	fmov := m.allocateInstr()
	fmov.asFpuMovFromInt(rf1.nr(), rn, true)
	m.insert(fmov)

	rf2 := operandNR(m.compiler.AllocateVReg(ssa.TypeF64))
	cnt := m.allocateInstr()
	cnt.asVecMisc(vecOpCnt, rf2.nr(), rf1, vecArrangement16B)
	m.insert(cnt)

	rf3 := operandNR(m.compiler.AllocateVReg(ssa.TypeF64))
	uaddlv := m.allocateInstr()
	uaddlv.asVecLanes(vecOpUaddlv, rf3.nr(), rf2, vecArrangement8B)
	m.insert(uaddlv)

	mov := m.allocateInstr()
	mov.asMovFromVec(rd, rf3, vecArrangementD, vecIndex(0), false)
	m.insert(mov)
}

// lowerExitWithCode lowers the lowerExitWithCode takes a context pointer as argument.
func (m *machine) lowerExitWithCode(execCtxVReg regalloc.VReg, code nativeapi.ExitCode) {
	tmpReg1 := m.compiler.AllocateVReg(ssa.TypeI32)
	loadExitCodeConst := m.allocateInstr()
	loadExitCodeConst.asMOVZ(tmpReg1, uint64(code), 0, true)

	setExitCode := m.allocateInstr()
	mode := m.amodePool.Allocate()
	*mode = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtxVReg, imm: nativeapi.ExecutionContextOffsetExitCodeOffset.I64(),
	}
	setExitCode.asStore(operandNR(tmpReg1), mode, 32)

	// In order to unwind the stack, we also need to push the current stack pointer:
	tmp2 := m.compiler.AllocateVReg(ssa.TypeI64)
	movSpToTmp := m.allocateInstr()
	movSpToTmp.asMove64(tmp2, spVReg)
	strSpToExecCtx := m.allocateInstr()
	mode2 := m.amodePool.Allocate()
	*mode2 = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtxVReg, imm: nativeapi.ExecutionContextOffsetStackPointerBeforeGoCall.I64(),
	}
	strSpToExecCtx.asStore(operandNR(tmp2), mode2, 64)
	// Also the address of this exit.
	tmp3 := m.compiler.AllocateVReg(ssa.TypeI64)
	currentAddrToTmp := m.allocateInstr()
	currentAddrToTmp.asAdr(tmp3, 0)
	storeCurrentAddrToExecCtx := m.allocateInstr()
	mode3 := m.amodePool.Allocate()
	*mode3 = addressMode{
		kind: addressModeKindRegUnsignedImm12,
		rn:   execCtxVReg, imm: nativeapi.ExecutionContextOffsetGoCallReturnAddress.I64(),
	}
	storeCurrentAddrToExecCtx.asStore(operandNR(tmp3), mode3, 64)

	exitSeq := m.allocateInstr()
	exitSeq.asExitSequence(execCtxVReg)

	m.insert(loadExitCodeConst)
	m.insert(setExitCode)
	m.insert(movSpToTmp)
	m.insert(strSpToExecCtx)
	m.insert(currentAddrToTmp)
	m.insert(storeCurrentAddrToExecCtx)
	m.insert(exitSeq)
}

func (m *machine) lowerIcmpToFlag(x, y ssa.Value, signed bool) {
	m.lowerIcmpToFlagWith(x, y, signed, regalloc.VRegInvalid)
}

// lowerIcmpToFlagWith is lowerIcmpToFlag with y already in yReg, where that is valid.
func (m *machine) lowerIcmpToFlagWith(x, y ssa.Value, signed bool, yReg regalloc.VReg) {
	// subs has a 32 and a 64 bit form only, so the comparison happens at the width of
	// the wider operand, and the narrower one is extended into it by the operand helpers
	// below, from extMod. The extension follows `signed`, which is what makes comparing
	// the two registers mean comparing the two values: sxtw for a signed condition and
	// uxtw for an unsigned one.
	cmpType := x.Type()
	if y.Type().Bits() > cmpType.Bits() {
		cmpType = y.Type()
	}

	extMod := extModeOf(cmpType, signed)

	def := m.compiler.ValueDefinition
	if cmpType.Bits() == 32 {
		def = m.def32
	}
	// First operand must be in pure register form.
	rn := m.getOperand_NR(def(x), extMod)
	if yReg.Valid() && y.Type() == cmpType {
		alu := m.allocateInstr()
		alu.asALU(aluOpSubS, xzrVReg, rn, operandNR(yReg), cmpType.Bits() == 64)
		m.insert(alu)
		return
	}
	yDef := def(y)
	var rm operand
	if y.Type() == cmpType && m.compiler.MatchInstr(yDef, ssa.OpcodeIconst) {
		// A negative constant whose negation fits an immediate: cmn rn, #-y sets the flags cmp rn, y
		// would, -y being no minimum integer, rather than build the constant in a register.
		k := int64(yDef.Instr.ConstantVal())
		if cmpType.Bits() == 32 {
			k = int64(int32(k))
		}
		if imm, ok := asImm12Operand(uint64(-k)); ok && k < 0 {
			yDef.Instr.MarkLowered()
			alu := m.allocateInstr()
			alu.asALU(aluOpAddS, xzrVReg, rn, imm, cmpType.Bits() == 64)
			m.insert(alu)
			return
		}
	}
	if y.Type().Bits() == cmpType.Bits() {
		// Second operand can be in any of Imm12, ER, SR, or NR form supported by the SUBS instructions.
		rm = m.getOperand_Imm12_ER_SR_NR(yDef, extMod)
	} else {
		// y is the narrower operand, so it has to be extended into the comparison width,
		// and the shifted register form does not do that: getOperand_SR_NR folds a shift
		// without looking at the mode. Pure register form does, via sxtw/uxtw.
		rm = m.getOperand_NR(yDef, extMod)
	}

	alu := m.allocateInstr()
	// subs zr, rn, rm
	alu.asALU(
		aluOpSubS,
		// We don't need the result, just need to set flags.
		xzrVReg,
		rn,
		rm,
		cmpType.Bits() == 64,
	)
	m.insert(alu)
}

func (m *machine) lowerFcmpToFlag(x, y ssa.Value) {
	rn := m.getOperand_NR(m.compiler.ValueDefinition(x), extModeNone)
	rm := m.getOperand_NR(m.compiler.ValueDefinition(y), extModeNone)

	// fcmp only compares two registers of the same precision (C7.2.51 has an Sn, Sm and
	// a Dn, Dm form and nothing mixed), so the single precision side of a mixed compare
	// is promoted first with fcvt. f32 -> f64 is exact, so promoting does not change
	// which of the two values is the greater one, nor whether they are equal.
	switch {
	case x.Type() == y.Type():
	case x.Type() == ssa.TypeF32 && y.Type() == ssa.TypeF64:
		rn = operandNR(m.promoteToF64(rn))
	case x.Type() == ssa.TypeF64 && y.Type() == ssa.TypeF32:
		rm = operandNR(m.promoteToF64(rm))
	default:
		// fcmp is defined on floats, and ssa.TypeF32/F64 are the only ones. Vectors are
		// compared by OpcodeVFcmp, which does not come here.
		panic(fmt.Sprintf("BUG: fcmp on non-float types: v%d=%s, v%d=%s",
			x.ID(), x.Type(), y.ID(), y.Type()))
	}

	cmp := m.allocateInstr()
	cmp.asFpuCmp(rn, rm, x.Type() == ssa.TypeF64 || y.Type() == ssa.TypeF64)
	m.insert(cmp)
}

// promoteToF64 emits `fcvt d(ret), s(rn)` and returns the register holding the
// promoted value. See OpcodeFpromote, which lowers to the same instruction.
func (m *machine) promoteToF64(rn operand) regalloc.VReg {
	ret := m.compiler.AllocateVReg(ssa.TypeF64)
	cvt := m.allocateInstr()
	cvt.asFpuRR(fpuUniOpCvt32To64, ret, rn, true)
	m.insert(cvt)
	return ret
}

// lowerTrapCond returns the condition under which a conditional trap is taken,
// setting the flags first when the condition is a comparison it can fold.
//
// The comparison feeding the trap is folded whenever it is still foldable,
// which is the shape the frontend emits. It is not always: any pass that moves
// the comparison into another block, or a second use of it, leaves a condition
// already materialized as a 0-or-1 value, and cbnz tests that directly. An or
// of two comparisons, as two bounds checks merged make, is a compare and a
// conditional compare.
func (m *machine) lowerTrapCond(condDef backend.SSAValueDefinition) cond {
	if m.compiler.MatchInstr(condDef, ssa.OpcodeBor) {
		if cc, ok := m.twoIcmpsToFlag(condDef.Instr); ok {
			condDef.Instr.MarkLowered()
			return cc.asCond()
		}
	}
	if !m.compiler.MatchInstr(condDef, ssa.OpcodeIcmp) {
		rn := m.getOperand_NR(condDef, extModeNone)
		return registerAsRegNotZeroCond(rn.nr())
	}
	condDef.Instr.MarkLowered()
	x, y, c := condDef.Instr.IcmpData()
	if !m.tryLowerBandToFlag(x, y, c) {
		m.lowerIcmpToFlag(x, y, c.Signed())
	}
	return condFlagFromSSAIntegerCmpCond(c).asCond()
}

// invertTrapCond returns the opposite of c: the condition under which a trap is
// not taken, to branch over an inlined exit sequence, or a branch to a target out
// of c's range is not, to branch over a branch that reaches it.
func invertTrapCond(c cond) cond {
	switch c.kind() {
	case condKindRegisterZero:
		return registerAsRegNotZeroCond(c.register())
	case condKindRegisterNotZero:
		return registerAsRegZeroCond(c.register())
	case condKindRegisterSignBit:
		return registerAsSignBitCond(c.register(), !c.signBitSet())
	default:
		return c.flag().invert().asCond()
	}
}

// lowerExitIfTrueWithCodeShared lowers a conditional trap by branching to a
// per-function trap island shared by all sites trapping with the same exit
// code, instead of inlining the whole exit sequence at each site. The hot
// path falls through (the branch is taken only when trapping), and the
// island is materialized once, after register allocation, by emitTrapIslands.
// A site whose source offset is tracked (debug info) gets an island of its own,
// so that the recorded trap address still maps back to it.
func (m *machine) lowerExitIfTrueWithCodeShared(cond ssa.Value, code nativeapi.ExitCode, src ssa.SourceOffset) {
	condDef := m.compiler.ValueDefinition(cond)
	trapCond := m.lowerTrapCond(condDef)

	var island label
	if src.Valid() {
		island = m.newTrapIsland(code, src)
	} else {
		island = m.getOrCreateTrapIsland(code)
	}
	cbr := m.allocateInstr()
	cbr.asCondBr(trapCond, island, false /* ignored */)
	m.insert(cbr)
}

func (m *machine) lowerSelect(c, x, y, result ssa.Value) {
	cvalDef := m.compiler.ValueDefinition(c)
	shared, sharedReg := ssa.ValueInvalid, regalloc.VRegInvalid

	var cc condFlag
	// Either of two comparisons, or both, is a compare and a conditional compare, as for a branch.
	twoIcmps := false
	if op := cvalDef.Instr; m.compiler.MatchInstr(cvalDef, ssa.OpcodeBor) || m.compiler.MatchInstr(cvalDef, ssa.OpcodeBand) {
		cc, twoIcmps = m.twoIcmpsToFlag(op)
	}
	switch {
	case twoIcmps:
		cvalDef.Instr.MarkLowered()
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeIcmp): // This case, we can use the ALU flag set by SUBS instruction.
		cvalInstr := cvalDef.Instr
		cx, cy, c := cvalInstr.IcmpData()
		cc = condFlagFromSSAIntegerCmpCond(c)
		// A clamp selects the constant it compares with: built in a register once, it serves both.
		sameConst := func(v ssa.Value) bool {
			if v == cy {
				return true
			}
			dv, dy := m.compiler.ValueDefinition(v), m.compiler.ValueDefinition(cy)
			return v.Type() == cy.Type() && m.compiler.MatchInstr(dv, ssa.OpcodeIconst) && m.compiler.MatchInstr(dy, ssa.OpcodeIconst) &&
				dv.Instr.ConstantVal() == dy.Instr.ConstantVal()
		}
		if (sameConst(x) || sameConst(y)) && cy.Type() == cx.Type() && m.compiler.MatchInstr(m.compiler.ValueDefinition(cy), ssa.OpcodeIconst) {
			k := m.compiler.ValueDefinition(cy).Instr.ConstantVal()
			neg := -int64(k)
			if cy.Type() == ssa.TypeI32 {
				neg = -int64(int32(k))
			}
			_, imm := asImm12Operand(k)
			_, cmn := asImm12Operand(uint64(neg))
			if !imm && !(cmn && neg > 0) {
				shared, sharedReg = y, m.compiler.AllocateVReg(cy.Type())
				if sameConst(x) {
					shared = x
				}
				m.insertLoadConstant(k, cy.Type(), sharedReg)
				m.compiler.ValueDefinition(shared).Instr.MarkLowered()
			}
		}
		m.lowerIcmpToFlagWith(cx, cy, c.Signed(), sharedReg)
		cvalDef.Instr.MarkLowered()
	case m.compiler.MatchInstr(cvalDef, ssa.OpcodeFcmp): // This case we can use the Fpu flag directly.
		cvalInstr := cvalDef.Instr
		x, y, c := cvalInstr.FcmpData()
		cc = condFlagFromSSAFloatCmpCond(c)
		m.lowerFcmpToFlag(x, y)
		cvalDef.Instr.MarkLowered()
	default:
		rn := m.getOperand_NR(cvalDef, extModeNone)
		switch ct := c.Type(); ct {
		case ssa.TypeI32, ssa.TypeI64:
			alu := m.allocateInstr()
			// subs zr, rn, zr
			alu.asALU(
				aluOpSubS,
				// We don't need the result, just need to set flags.
				xzrVReg,
				rn,
				operandNR(xzrVReg),
				ct.Bits() == 64,
			)
			m.insert(alu)
		case ssa.TypeF32, ssa.TypeF64:
			// The condition holds when it is not zero, the same test as above, but the
			// value is a float in a vector register now. fcmp takes two registers, so the
			// zero to compare against is materialized first with FMOV Dd, XZR, which
			// zeroes the register, covering both the S and the D view of the temporary.
			//	fmov tmp, xzr
			//	fcmp s/d(rn), s/d(tmp)
			// A NaN condition compares unordered, which leaves Z clear, so it counts as
			// non-zero and selects x, and -0.0 compares equal to zero and selects y.
			tmp := m.compiler.AllocateVReg(ssa.TypeF64)
			zero := m.allocateInstr()
			zero.asFpuMovFromInt(tmp, operandNR(xzrVReg), true)
			m.insert(zero)

			cmp := m.allocateInstr()
			cmp.asFpuCmp(rn, operandNR(tmp), ct.Bits() == 64)
			m.insert(cmp)
		case ssa.TypeV128:
			// The condition holds when any of its 128 bits is set. umaxp of the vector
			// with itself folds the 16 bytes pairwise into the low 8, so d[0] is zero if
			// and only if the whole vector is (this is how VanyTrue is lowered as well).
			//	umaxp tmp.16b, rn.16b, rn.16b
			//	mov tmpI, tmp.d[0]
			//	subs xzr, tmpI, xzr
			tmp := m.compiler.AllocateVReg(ssa.TypeV128)
			umaxp := m.allocateInstr()
			umaxp.asVecRRR(vecOpUmaxp, tmp, rn, rn, vecArrangement16B)
			m.insert(umaxp)

			tmpI := m.compiler.AllocateVReg(ssa.TypeI64)
			mov := m.allocateInstr()
			mov.asMovFromVec(tmpI, operandNR(tmp), vecArrangementD, vecIndex(0), false)
			m.insert(mov)

			alu := m.allocateInstr()
			alu.asALU(aluOpSubS, xzrVReg, operandNR(tmpI), operandNR(xzrVReg), true)
			m.insert(alu)
		default:
			panic("BUG: select with a condition of type " + ct.String())
		}
		cc = ne
	}

	operandOf := func(v ssa.Value) operand {
		if v == shared {
			return operandNR(sharedReg)
		}
		// An integer zero is the zero register.
		if def := m.compiler.ValueDefinition(v); v.Type().IsInt() && m.compiler.MatchInstr(def, ssa.OpcodeIconst) && def.Instr.ConstantVal() == 0 {
			def.Instr.MarkLowered()
			return operandNR(xzrVReg)
		}
		return m.getOperand_NR(m.compiler.ValueDefinition(v), extModeNone)
	}
	rn, rm := operandOf(x), operandOf(y)

	rd := m.compiler.VRegOf(result)
	switch x.Type() {
	case ssa.TypeI32, ssa.TypeI64:
		// csel rd, rn, rm, cc
		csel := m.allocateInstr()
		csel.asCSel(rd, rn, rm, cc, x.Type().Bits() == 64)
		m.insert(csel)
	case ssa.TypeF32, ssa.TypeF64:
		// fcsel rd, rn, rm, cc
		fcsel := m.allocateInstr()
		fcsel.asFpuCSel(rd, rn, rm, cc, x.Type().Bits() == 64)
		m.insert(fcsel)
	default:
		panic("BUG")
	}
}

func (m *machine) lowerSelectVec(rc, rn, rm operand, rd regalloc.VReg) {
	// First check if `rc` is zero or not.
	checkZero := m.allocateInstr()
	checkZero.asALU(aluOpSubS, xzrVReg, rc, operandNR(xzrVReg), false)
	m.insert(checkZero)

	// Then use CSETM to set all bits to one if `rc` is zero.
	allOnesOrZero := m.compiler.AllocateVReg(ssa.TypeI64)
	cset := m.allocateInstr()
	cset.asCSet(allOnesOrZero, true, ne)
	m.insert(cset)

	// Then move the bits to the result vector register.
	tmp2 := m.compiler.AllocateVReg(ssa.TypeV128)
	dup := m.allocateInstr()
	dup.asVecDup(tmp2, operandNR(allOnesOrZero), vecArrangement2D)
	m.insert(dup)

	// Now that `tmp2` has either all bits one or zero depending on `rc`,
	// we can use bsl to select between `rn` and `rm`.
	ins := m.allocateInstr()
	ins.asVecRRRRewrite(vecOpBsl, tmp2, rn, rm, vecArrangement16B)
	m.insert(ins)

	// Finally, move the result to the destination register.
	mov2 := m.allocateInstr()
	mov2.asFpuMov128(rd, tmp2)
	m.insert(mov2)
}

func (m *machine) lowerAtomicRmw(si *ssa.Instruction) {
	ssaOp, size := si.AtomicRmwData()

	var op atomicRmwOp
	var negateArg bool
	var flipArg bool
	switch ssaOp {
	case ssa.AtomicRmwOpAdd:
		op = atomicRmwOpAdd
	case ssa.AtomicRmwOpSub:
		op = atomicRmwOpAdd
		negateArg = true
	case ssa.AtomicRmwOpAnd:
		op = atomicRmwOpClr
		flipArg = true
	case ssa.AtomicRmwOpOr:
		op = atomicRmwOpSet
	case ssa.AtomicRmwOpXor:
		op = atomicRmwOpEor
	case ssa.AtomicRmwOpXchg:
		op = atomicRmwOpSwp
	default:
		panic(fmt.Sprintf("unknown ssa atomic rmw op: %s", ssaOp))
	}

	addr, val := si.Arg2()
	addrDef, valDef := m.compiler.ValueDefinition(addr), m.compiler.ValueDefinition(val)
	rn := m.getOperand_NR(addrDef, extModeNone)
	rt := m.compiler.VRegOf(si.Return())
	rs := m.getOperand_NR(valDef, extModeNone)

	_64 := si.Return().Type().Bits() == 64
	var tmp regalloc.VReg
	if _64 {
		tmp = m.compiler.AllocateVReg(ssa.TypeI64)
	} else {
		tmp = m.compiler.AllocateVReg(ssa.TypeI32)
	}
	m.lowerAtomicRmwImpl(op, rn.nr(), rs.nr(), rt, tmp, size, negateArg, flipArg, _64)
}

func (m *machine) lowerAtomicRmwImpl(op atomicRmwOp, rn, rs, rt, tmp regalloc.VReg, size uint64, negateArg, flipArg, dst64bit bool) {
	switch {
	case negateArg:
		neg := m.allocateInstr()
		neg.asALU(aluOpSub, tmp, operandNR(xzrVReg), operandNR(rs), dst64bit)
		m.insert(neg)
	case flipArg:
		flip := m.allocateInstr()
		flip.asALU(aluOpOrn, tmp, operandNR(xzrVReg), operandNR(rs), dst64bit)
		m.insert(flip)
	default:
		tmp = rs
	}

	rmw := m.allocateInstr()
	rmw.asAtomicRmw(op, rn, tmp, rt, size)
	m.insert(rmw)
}

func (m *machine) lowerAtomicCas(si *ssa.Instruction) {
	addr, exp, repl := si.Arg3()
	size := si.AtomicTargetSize()

	addrDef, expDef, replDef := m.compiler.ValueDefinition(addr), m.compiler.ValueDefinition(exp), m.compiler.ValueDefinition(repl)
	rn := m.getOperand_NR(addrDef, extModeNone)
	rt := m.getOperand_NR(replDef, extModeNone)
	rs := m.getOperand_NR(expDef, extModeNone)
	tmp := m.compiler.AllocateVReg(si.Return().Type())

	_64 := si.Return().Type().Bits() == 64
	// rs is overwritten by CAS, so we need to move it to the result register before the instruction
	// in case when it is used somewhere else.
	mov := m.allocateInstr()
	if _64 {
		mov.asMove64(tmp, rs.nr())
	} else {
		mov.asMove32(tmp, rs.nr())
	}
	m.insert(mov)

	m.lowerAtomicCasImpl(rn.nr(), tmp, rt.nr(), size)

	mov2 := m.allocateInstr()
	rd := m.compiler.VRegOf(si.Return())
	if _64 {
		mov2.asMove64(rd, tmp)
	} else {
		mov2.asMove32(rd, tmp)
	}
	m.insert(mov2)
}

func (m *machine) lowerAtomicCasImpl(rn, rs, rt regalloc.VReg, size uint64) {
	cas := m.allocateInstr()
	cas.asAtomicCas(rn, rs, rt, size)
	m.insert(cas)
}

func (m *machine) lowerAtomicLoad(si *ssa.Instruction) {
	addr := si.Arg()
	size := si.AtomicTargetSize()

	addrDef := m.compiler.ValueDefinition(addr)
	rn := m.getOperand_NR(addrDef, extModeNone)
	rt := m.compiler.VRegOf(si.Return())

	m.lowerAtomicLoadImpl(rn.nr(), rt, size)
}

func (m *machine) lowerAtomicLoadImpl(rn, rt regalloc.VReg, size uint64) {
	ld := m.allocateInstr()
	ld.asAtomicLoad(rn, rt, size)
	m.insert(ld)
}

func (m *machine) lowerAtomicStore(si *ssa.Instruction) {
	addr, val := si.Arg2()
	size := si.AtomicTargetSize()

	addrDef := m.compiler.ValueDefinition(addr)
	valDef := m.compiler.ValueDefinition(val)
	rn := m.getOperand_NR(addrDef, extModeNone)
	rt := m.getOperand_NR(valDef, extModeNone)

	m.lowerAtomicStoreImpl(rn, rt, size)
}

func (m *machine) lowerAtomicStoreImpl(rn, rt operand, size uint64) {
	ld := m.allocateInstr()
	ld.asAtomicStore(rn, rt, size)
	m.insert(ld)
}

// copyToTmp copies the given regalloc.VReg to a temporary register. This is called before cbr to avoid the regalloc issue
// e.g. reload happening in the middle of the exit sequence which is not the path the normal path executes
func (m *machine) copyToTmp(v regalloc.VReg) regalloc.VReg {
	if v == execCtxArgVReg {
		return v // Reserved, so never reloaded.
	}
	typ := m.compiler.TypeOf(v)
	mov := m.allocateInstr()
	tmp := m.compiler.AllocateVReg(typ)
	if typ.IsInt() {
		mov.asMove64(tmp, v)
	} else {
		mov.asFpuMov128(tmp, v)
	}
	m.insert(mov)
	return tmp
}
