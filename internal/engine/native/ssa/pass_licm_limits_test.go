package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// limitDispatchLoop builds a dispatch loop of more than smallLoopBlocks blocks whose cases each take a
// bounds-check limit, a length defined before the loop less the case's constant. It returns the
// preheader and the cases.
func limitDispatchLoop(b *builder, ks []uint64) (pre *basicBlock, cases []*basicBlock) {
	pre = b.allocateBasicBlock()
	b.SetCurrentBlock(pre)
	length, x := pre.AddParam(b, TypeI64), pre.AddParam(b, TypeI32)
	h, exit := b.allocateBasicBlock(), b.allocateBasicBlock()
	b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)

	blocks := []*basicBlock{pre, h, exit}
	b.SetCurrentBlock(h)
	next := b.allocateBasicBlock()
	leave := b.AllocateInstruction()
	leave.AsBrz(x, ValuesNil, exit)
	leave.Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, next).Insert(b)
	for i := 0; i < smallLoopBlocks; i++ {
		c := b.allocateBasicBlock()
		cases = append(cases, c)
		b.SetCurrentBlock(next)
		blocks = append(blocks, next, c)
		if i < smallLoopBlocks-1 {
			next = b.allocateBasicBlock()
			b.AllocateInstruction().AsBrnz(x, ValuesNil, c).Insert(b)
			b.AllocateInstruction().AsJump(ValuesNil, next).Insert(b)
		} else {
			b.AllocateInstruction().AsJump(ValuesNil, c).Insert(b)
		}
		b.SetCurrentBlock(c)
		k := b.AllocateInstruction().AsIconst64(ks[i%len(ks)]).Insert(b).Return()
		b.AllocateInstruction().AsIsub(length, k).Insert(b)
		b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)
	}
	b.SetCurrentBlock(exit)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	for _, blk := range blocks {
		b.Seal(blk)
	}
	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	passCalculateImmediateDominators(b)
	return pre, cases
}

func countIsubs(blk *basicBlock) (n int) {
	for cur := blk.rootInstr; cur != nil; cur = cur.next {
		if cur.opcode == OpcodeIsub {
			n++
		}
	}
	return
}

// A dispatch loop whose cases take one limit between them keeps it in a register across the loop; one
// whose cases take several, which would hold as many registers, takes each where it is used.
func TestLimitsOfDispatchLoopCases(t *testing.T) {
	b := NewBuilder().(*builder)
	pre, cases := limitDispatchLoop(b, []uint64{4})
	passLoopInvariantCodeMotionOpt(b)
	require.Equal(t, 1, countIsubs(pre))
	for _, c := range cases {
		require.Equal(t, 0, countIsubs(c))
	}

	b = NewBuilder().(*builder)
	pre, cases = limitDispatchLoop(b, []uint64{4, 8})
	passLoopInvariantCodeMotionOpt(b)
	require.Equal(t, 0, countIsubs(pre))
	for _, c := range cases {
		require.Equal(t, 1, countIsubs(c))
	}
}
