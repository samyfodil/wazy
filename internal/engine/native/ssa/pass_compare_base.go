package ssa

// passShareCompareBaseOpt makes the comparisons of one 64-bit value for equality with constants too wide
// to be an operand share the first's: that one computes the value less its constant, which it compares
// with zero, and those it dominates compare the difference with their constant less the first's, where
// that is of 16 bits either way. A chain of comparisons with addresses of one region, as a jump through a register that
// code translated from another machine's makes of the targets it knows, then builds one wide constant
// rather than one a comparison.
func passShareCompareBaseOpt(b *builder) {
	bases := b.compareBases[:0]
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if cur.opcode != OpcodeIcmp {
				continue
			}
			x, y, cond := cur.IcmpData()
			if cond != IntegerCmpCondEqual && cond != IntegerCmpCondNotEqual {
				continue
			}
			k := b.InstructionOfValue(b.resolveAlias(y))
			if k == nil || k.opcode != OpcodeIconst || !wideCompareConstant(k.ConstantVal()) {
				continue
			}
			x = b.resolveAlias(x)
			i := 0
			for i < len(bases) && bases[i].x != x {
				i++
			}
			if i == len(bases) {
				bases = append(bases, compareBase{x: x})
			}
			base := &bases[i]
			d := k.ConstantVal() - base.k
			if base.cmp == nil || blk != base.blk && !b.isDominatedBy(blk, base.blk) || d >= 1<<16 && -d >= 1<<16 {
				*base = compareBase{x: x, blk: blk, cmp: cur, k: k.ConstantVal(), diff: ValueInvalid}
				continue
			}
			if !base.diff.Valid() {
				k0 := b.insertBefore(base.blk, base.cmp, b.AllocateInstruction().AsIconst64(base.k))
				base.diff = b.insertBefore(base.blk, base.cmp, b.AllocateInstruction().AsIsub(x, k0))
				base.cmp.v = base.diff
				base.cmp.v2 = b.insertBefore(base.blk, base.cmp, b.AllocateInstruction().AsIconst64(0))
			}
			cur.v = base.diff
			cur.v2 = b.insertBefore(blk, cur, b.AllocateInstruction().AsIconst64(d))
		}
	}
	b.compareBases = bases[:0]
}

// wideCompareConstant reports whether k takes more than a comparison's operand, or one instruction ahead
// of it, on either machine: it is no 32-bit integer, signed or not.
func wideCompareConstant(k uint64) bool {
	return k>>32 != 0 && int64(k) != int64(int32(k))
}

// compareBase is the comparison cmp, in blk, of x with the wide constant k, and x less k once a comparison
// that cmp dominates takes it.
type compareBase struct {
	x    Value
	blk  *basicBlock
	cmp  *Instruction
	k    uint64
	diff Value
}
