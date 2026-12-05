package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestPassMergeBoundsChecks(t *testing.T) {
	withMergeBoundsChecks(t, true)
	// build makes a block that checks the address p, then the address chain additions of zero from p,
	// which the check after it compares. between, if not nil, runs between the two checks, and source is
	// the second check's place in the source, the first's being 1.
	build := func(chain int, source SourceOffset, between func(b *builder, ctx Value)) (*builder, *basicBlock) {
		b := NewBuilder().(*builder)
		blk := b.allocateBasicBlock()
		ctx, p := blk.AddParam(b, TypeI64), blk.AddParam(b, TypeI32)
		b.SetCurrentBlock(blk)
		memLen := b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()
		zero := b.AllocateInstruction().AsIconst32(0).Insert(b).Return()
		insertMemoryBoundsCheck(b, ctx, memLen, p, 8).sourceOffset = 1
		if between != nil {
			between(b, ctx)
		}
		q := p
		for range chain {
			q = b.AllocateInstruction().AsIadd(q, zero).Insert(b).Return()
		}
		insertMemoryBoundsCheck(b, ctx, memLen, q, 16).sourceOffset = source
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(blk)
		passCalculateImmediateDominators(b)
		return b, blk
	}
	checks := func(blk *basicBlock) (n int, first *Instruction) {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if isBoundsCheck(cur) {
				if n++; first == nil {
					first = cur
				}
			}
		}
		return
	}
	// The second check moves its ceiling, extension, sum and comparison up, and the additions.
	const own = 4

	t.Run("merged", func(t *testing.T) {
		b, blk := build(mergeBoundsCheckMax-own, 1, nil)
		passMergeBoundsChecksOpt(b)
		n, first := checks(blk)
		require.Equal(t, 1, n)
		require.Equal(t, SourceOffset(1), first.sourceOffset)
		either := b.InstructionOfValue(first.v2)
		require.Equal(t, OpcodeBor, either.opcode)
		// What the second compared comes ahead of the check, which is now last but for the return.
		require.Equal(t, OpcodeReturn, first.next.opcode)
	})

	for _, tc := range []struct {
		name    string
		chain   int
		source  SourceOffset
		between func(b *builder, ctx Value)
	}{
		{name: "more to move than may be", chain: mergeBoundsCheckMax - own + 1, source: 1},
		{name: "another place in the source", source: 2},
		{name: "a store between", source: 1, between: func(b *builder, ctx Value) {
			b.AllocateInstruction().AsStore(OpcodeStore, ctx, ctx, 32).Insert(b)
		}},
		{name: "a trap of another kind between", source: 1, between: func(b *builder, ctx Value) {
			c := b.AllocateInstruction().AsIcmp(ctx, ctx, IntegerCmpCondEqual).Insert(b).Return()
			b.AllocateInstruction().AsExitIfTrueWithCode(ctx, c, nativeapi.ExitCodeIntegerDivisionByZero).Insert(b)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, blk := build(tc.chain, tc.source, tc.between)
			passMergeBoundsChecksOpt(b)
			n, _ := checks(blk)
			require.Equal(t, 2, n)
		})
	}

	t.Run("an address loaded between", func(t *testing.T) {
		b := NewBuilder().(*builder)
		blk := b.allocateBasicBlock()
		ctx, p := blk.AddParam(b, TypeI64), blk.AddParam(b, TypeI32)
		b.SetCurrentBlock(blk)
		memLen := b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()
		insertMemoryBoundsCheck(b, ctx, memLen, p, 8).sourceOffset = 1
		q := b.AllocateInstruction().AsLoad(ctx, 40, TypeI32).Insert(b).Return()
		insertMemoryBoundsCheck(b, ctx, memLen, q, 8).sourceOffset = 1
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(blk)
		passCalculateImmediateDominators(b)
		passMergeBoundsChecksOpt(b)
		n, _ := checks(blk)
		require.Equal(t, 2, n)
	})

	t.Run("amd64", func(t *testing.T) {
		withMergeBoundsChecks(t, false)
		b, blk := build(0, 1, nil)
		passMergeBoundsChecksOpt(b)
		n, _ := checks(blk)
		require.Equal(t, 2, n)
	})
}

func withMergeBoundsChecks(t *testing.T, on bool) {
	was := mergeBoundsChecks
	mergeBoundsChecks = on
	t.Cleanup(func() { mergeBoundsChecks = was })
}
