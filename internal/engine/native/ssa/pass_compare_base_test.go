package ssa

import (
	"fmt"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// compareBaseTest builds comparisons of x and y, the parameters of a function, and tells what each compares
// after the pass against what it compared before.
type compareBaseTest struct {
	b    *builder
	x, y Value
	cmps []*Instruction
	want []func(x, y uint64) bool
}

func newCompareBaseTest() *compareBaseTest {
	b := NewBuilder().(*builder)
	entry := b.AllocateBasicBlock()
	f := &compareBaseTest{b: b}
	f.x, f.y = entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64)
	b.SetCurrentBlock(entry)
	return f
}

// eq compares v, x or y, with k for equality, or for inequality where ne, and returns the result.
func (f *compareBaseTest) eq(v Value, k uint64, ne bool) Value {
	c := IntegerCmpCondEqual
	if ne {
		c = IntegerCmpCondNotEqual
	}
	kv := f.b.AllocateInstruction().AsIconst64(k).Insert(f.b).Return()
	cmp := f.b.AllocateInstruction().AsIcmp(v, kv, c).Insert(f.b)
	f.cmps = append(f.cmps, cmp)
	isX := v == f.x
	f.want = append(f.want, func(x, y uint64) bool {
		if !isX {
			x = y
		}
		return (x == k) != ne
	})
	return cmp.Return()
}

// then ends the current block with a branch on c to a new block, which it returns, and a jump to
// another, which becomes the current one.
func (f *compareBaseTest) then(c Value) (taken *basicBlock) {
	b := f.b
	taken, next := b.allocateBasicBlock(), b.allocateBasicBlock()
	b.AllocateInstruction().AsBrnz(c, ValuesNil, taken).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, next).Insert(b)
	b.SetCurrentBlock(taken)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	b.SetCurrentBlock(next)
	return taken
}

func (f *compareBaseTest) run() {
	f.b.AllocateInstruction().AsReturn(ValuesNil).Insert(f.b)
	for blk := f.b.blockIteratorBegin(); blk != nil; blk = f.b.blockIteratorNext() {
		f.b.Seal(blk)
	}
	passCalculateImmediateDominators(f.b)
	passShareCompareBaseOpt(f.b)
}

// blockOf returns the block instr is in.
func (f *compareBaseTest) blockOf(instr *Instruction) *basicBlock {
	for _, blk := range f.b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if cur == instr {
				return blk
			}
		}
	}
	return nil
}

// eval computes v, of constants, differences and the parameters, checking that what computes it is in a
// block that dominates use, and before it there.
func (f *compareBaseTest) eval(t *testing.T, v Value, use *Instruction, x, y uint64) uint64 {
	v = f.b.resolveAlias(v)
	switch v {
	case f.x:
		return x
	case f.y:
		return y
	}
	def := f.b.InstructionOfValue(v)
	require.NotNil(t, def)
	defBlk, useBlk := f.blockOf(def), f.blockOf(use)
	require.NotNil(t, defBlk)
	if defBlk == useBlk {
		before := false
		for cur := use.prev; cur != nil; cur = cur.prev {
			before = before || cur == def
		}
		require.True(t, before, "%s is not before %s", def.Format(f.b), use.Format(f.b))
	} else {
		require.True(t, f.b.isDominatedBy(useBlk, defBlk), "%s does not dominate %s", def.Format(f.b), use.Format(f.b))
	}
	switch def.opcode {
	case OpcodeIconst:
		return def.ConstantVal()
	case OpcodeIsub:
		return f.eval(t, def.v, def, x, y) - f.eval(t, def.v2, def, x, y)
	}
	t.Fatalf("unexpected %s", def.Format(f.b))
	return 0
}

// check has every comparison give, for values at and around each constant, what it gave before the pass.
func (f *compareBaseTest) check(t *testing.T, around ...uint64) {
	var values []uint64
	for _, k := range append(around, 0, 1<<63, ^uint64(0)) {
		values = append(values, k)
		for _, d := range []uint64{1, 1 << 12, 1 << 16, 1 << 32} {
			values = append(values, k+d, k-d)
		}
	}
	for i, cmp := range f.cmps {
		for _, x := range values {
			for _, y := range []uint64{x, x + 1, around[0]} {
				l, r, c := cmp.IcmpData()
				got := f.eval(t, l, cmp, x, y) == f.eval(t, r, cmp, x, y)
				require.Equal(t, f.want[i](x, y), got != (c == IntegerCmpCondNotEqual), "comparison %d, x=%#x y=%#x", i, x, y)
			}
		}
	}
}

// shared tells, for each comparison, the constant it compares with now, and whether with the difference
// from another's constant rather than with the value itself.
func (f *compareBaseTest) shared() (s string) {
	for _, cmp := range f.cmps {
		l, r, _ := cmp.IcmpData()
		k := int64(f.b.InstructionOfValue(f.b.resolveAlias(r)).ConstantVal())
		if def := f.b.InstructionOfValue(f.b.resolveAlias(l)); def != nil && def.opcode == OpcodeIsub {
			s += fmt.Sprintf("diff%+d ", k)
		} else {
			s += fmt.Sprintf("%#x ", uint64(k))
		}
	}
	return
}

func TestPassShareCompareBase(t *testing.T) {
	const k = 0xffff_8bc2_cfa0

	t.Run("chain", func(t *testing.T) {
		// Each comparison is in a block the first dominates, but for the last, in the block of the one
		// before it: the first compares the difference with zero, the others with what their constants
		// differ by, either way.
		f := newCompareBaseTest()
		f.then(f.eq(f.x, k, false))
		f.then(f.eq(f.x, k+0x6c, false))
		f.then(f.eq(f.x, k-0x10, true))
		f.eq(f.x, k+0xffff, false)
		f.eq(f.x, k-0xffff, true)
		f.run()
		require.Equal(t, "diff+0 diff+108 diff-16 diff+65535 diff-65535 ", f.shared())
		f.check(t, k)

		// One difference serves them all, computed right before the first comparison.
		first := f.cmps[0]
		diff := f.b.InstructionOfValue(first.v)
		require.Equal(t, OpcodeIsub, diff.opcode)
		require.Equal(t, f.x, diff.v)
		require.Equal(t, uint64(k), f.b.InstructionOfValue(diff.v2).ConstantVal())
		require.Equal(t, diff, first.prev.prev)
		for _, cmp := range f.cmps {
			require.Equal(t, first.v, cmp.v)
		}
	})

	t.Run("a comparison alone", func(t *testing.T) {
		f := newCompareBaseTest()
		f.then(f.eq(f.x, k, false))
		f.then(f.eq(f.y, k+8, false))
		f.run()
		require.Equal(t, fmt.Sprintf("%#x %#x ", uint64(k), uint64(k+8)), f.shared())
		f.check(t, k)
	})

	t.Run("two values", func(t *testing.T) {
		// Each value's comparisons share that value's first.
		f := newCompareBaseTest()
		f.then(f.eq(f.x, k, false))
		f.then(f.eq(f.y, k+0x100, false))
		f.then(f.eq(f.x, k+8, true))
		f.then(f.eq(f.y, k+0x108, false))
		f.run()
		require.Equal(t, "diff+0 diff+0 diff+8 diff+8 ", f.shared())
		require.NotEqual(t, f.cmps[0].v, f.cmps[1].v)
		require.Equal(t, f.cmps[0].v, f.cmps[2].v)
		require.Equal(t, f.cmps[1].v, f.cmps[3].v)
		f.check(t, k, k+0x100)
	})

	t.Run("a constant too far from the first", func(t *testing.T) {
		// It is the first of those after it, which are near it.
		f := newCompareBaseTest()
		f.then(f.eq(f.x, k, false))
		f.then(f.eq(f.x, k+1<<16, false))
		f.then(f.eq(f.x, k+1<<16+4, false))
		f.then(f.eq(f.x, k, false))
		f.then(f.eq(f.x, k-0xffff, false))
		f.run()
		require.Equal(t, fmt.Sprintf("%#x diff+0 diff+4 diff+0 diff-65535 ", uint64(k)), f.shared())
		require.NotEqual(t, f.cmps[1].v, f.cmps[3].v)
		f.check(t, k, k+1<<16)
	})

	t.Run("a comparison the first does not dominate", func(t *testing.T) {
		// The block a branch goes to compares after the first, but so does the block after the branch,
		// which the first dominates and the branch's does not: it starts over.
		f := newCompareBaseTest()
		side := f.then(f.eq(f.y, 1, false))
		entry := f.b.currentBB
		f.b.SetCurrentBlock(side)
		ret := side.rootInstr
		side.rootInstr, side.currentInstr = nil, nil
		f.eq(f.x, k, false)
		f.eq(f.x, k+8, false)
		f.b.InsertInstruction(ret)
		f.b.SetCurrentBlock(entry)
		f.then(f.eq(f.x, k+16, false))
		f.then(f.eq(f.x, k+24, false))
		f.run()
		f.check(t, k)
		// The order of the blocks decides which pair comes first: each pair shares its own first.
		require.Equal(t, fmt.Sprintf("%#x diff+0 diff+8 diff+0 diff+8 ", uint64(1)), f.shared())
		require.NotEqual(t, f.cmps[1].v, f.cmps[3].v)
	})

	t.Run("what it leaves", func(t *testing.T) {
		f := newCompareBaseTest()
		b := f.b
		// Constants an operand holds: 32 bits, signed or not.
		f.then(f.eq(f.x, 0x7fff_ffff, false))
		f.then(f.eq(f.x, 0x7fff_fff0, false))
		f.then(f.eq(f.x, 0xffff_ffff, false))
		f.then(f.eq(f.x, 0xffff_fff0, false))
		f.then(f.eq(f.x, 0xffff_ffff_8000_0000, false))
		f.then(f.eq(f.x, 0xffff_ffff_8000_0010, false))
		narrow := len(f.cmps)
		// An order, a constant on the left, and a 32-bit value.
		kv := b.AllocateInstruction().AsIconst64(k).Insert(b).Return()
		lt := b.AllocateInstruction().AsIcmp(f.y, kv, IntegerCmpCondUnsignedLessThan).Insert(b)
		kv2 := b.AllocateInstruction().AsIconst64(k + 8).Insert(b).Return()
		lt2 := b.AllocateInstruction().AsIcmp(f.y, kv2, IntegerCmpCondSignedLessThan).Insert(b)
		left := b.AllocateInstruction().AsIcmp(kv, f.y, IntegerCmpCondEqual).Insert(b)
		left2 := b.AllocateInstruction().AsIcmp(kv2, f.y, IntegerCmpCondEqual).Insert(b)
		x32 := b.AllocateInstruction().AsIreduce(f.y, TypeI32).Insert(b).Return()
		k32 := b.AllocateInstruction().AsIconst32(0x8bc2_cfa0).Insert(b).Return()
		eq32 := b.AllocateInstruction().AsIcmp(x32, k32, IntegerCmpCondEqual).Insert(b)
		eq32b := b.AllocateInstruction().AsIcmp(x32, k32, IntegerCmpCondNotEqual).Insert(b)
		f.run()
		require.Equal(t, "0x7fffffff 0x7ffffff0 0xffffffff 0xfffffff0 0xffffffff80000000 0xffffffff80000010 ", f.shared())
		require.Equal(t, 6, narrow)
		require.Equal(t, [2]Value{f.y, kv}, [2]Value{lt.v, lt.v2})
		require.Equal(t, [2]Value{f.y, kv2}, [2]Value{lt2.v, lt2.v2})
		require.Equal(t, [2]Value{kv, f.y}, [2]Value{left.v, left.v2})
		require.Equal(t, [2]Value{kv2, f.y}, [2]Value{left2.v, left2.v2})
		require.Equal(t, [2]Value{x32, k32}, [2]Value{eq32.v, eq32.v2})
		require.Equal(t, [2]Value{x32, k32}, [2]Value{eq32b.v, eq32b.v2})
		for cur := b.entryBlk().rootInstr; cur != nil; cur = cur.next {
			require.NotEqual(t, OpcodeIsub, cur.opcode)
		}
	})

	t.Run("the least wide constants", func(t *testing.T) {
		// One past what 32 bits hold, either way.
		f := newCompareBaseTest()
		f.then(f.eq(f.x, 1<<32, false))
		f.then(f.eq(f.x, 1<<32+1, false))
		f.then(f.eq(f.y, 0xffff_ffff_7fff_ffff, false))
		f.then(f.eq(f.y, 0xffff_ffff_7fff_fff0, false))
		f.run()
		require.Equal(t, "diff+0 diff+1 diff+0 diff-15 ", f.shared())
		f.check(t, 1<<32, 0xffff_ffff_7fff_ffff)
	})

	t.Run("through an alias", func(t *testing.T) {
		f := newCompareBaseTest()
		alias := f.b.allocateValue(TypeI64)
		f.b.alias(alias, f.x)
		f.then(f.eq(f.x, k, false))
		kv := f.b.AllocateInstruction().AsIconst64(k + 4).Insert(f.b).Return()
		cmp := f.b.AllocateInstruction().AsIcmp(alias, kv, IntegerCmpCondEqual).Insert(f.b)
		f.run()
		require.Equal(t, f.cmps[0].v, cmp.v)
		require.Equal(t, uint64(4), f.b.InstructionOfValue(cmp.v2).ConstantVal())
	})
}
