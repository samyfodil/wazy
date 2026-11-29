package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// countdownLoop builds a function whose loop checks for preemption at its header, as the frontend
// emits it: the check's slow path yields and goes on into the body, which loops while the function's
// parameter is non-zero. It returns the header, the preheader and the slow path, and the body.
func countdownLoop(b *builder) (h, pre, slow, body *basicBlock) {
	pre = b.allocateBasicBlock()
	b.SetCurrentBlock(pre)
	execCtx, x := pre.AddParam(b, TypeI64), pre.AddParam(b, TypeI32)
	h, slow, body, exit := b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)

	b.SetCurrentBlock(h)
	requested := b.AllocateInstruction().AsPreemptRequested().Insert(b).Return()
	b.AllocateInstruction().AsBrnz(requested, ValuesNil, slow).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, body).Insert(b)

	b.SetCurrentBlock(slow)
	b.AllocateInstruction().AsYield(execCtx).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, body).Insert(b)

	b.SetCurrentBlock(body)
	b.AllocateInstruction().AsBrnz(x, ValuesNil, h).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)

	b.SetCurrentBlock(exit)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	for _, blk := range []*basicBlock{pre, h, slow, body, exit} {
		b.Seal(blk)
	}
	return h, pre, slow, body
}

func TestCountdown(t *testing.T) {
	b := NewBuilder().(*builder)
	h, pre, slow, body := countdownLoop(b)
	execCtx := pre.Param(0)
	yield := func(target BasicBlock, args Values) {
		b.AllocateInstruction().AsYield(execCtx).Insert(b)
		b.AllocateInstruction().AsJump(args, target).Insert(b)
	}
	require.True(t, b.Countdown(h, pre, slow, 7, yield))
	require.Equal(t, `
blk0: (v0:i64, v1:i32)
	v3:i32 = Iconst_32 0x8
	Jump blk1, v3

blk1: (v4:i32) <-- (blk0,blk3,blk5,blk6)
	v5:i32 = Iconst_32 0xffffffff
	v6:i32 = Iadd v4, v5
	Brz v6, blk5
	Jump blk3

blk2: ()
	Yield v0
	Jump blk3

blk3: () <-- (blk1)
	Brnz v1, blk1, v6
	Jump blk4

blk4: () <-- (blk3)
	Return

blk5: () <-- (blk1)
	v7:i32 = Iconst_32 0x8
	v8:i32 = PreemptRequested
	Brnz v8, blk6
	Jump blk1, v7

blk6: () <-- (blk5)
	Yield v0
	Jump blk1, v7
`, b.Format())

	// The refill, which runs once in so many iterations, does not keep the body from counting as run on
	// every one.
	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	passCalculateImmediateDominators(b)
	refill := b.basicBlock(5)
	require.True(t, refill.stretchCheck)
	require.False(t, h.stretchCheck)
	require.True(t, b.everyIteration(body, h))

	// A slow path no longer the check's alone, or a loop with no way back, is left as it is.
	b = NewBuilder().(*builder)
	h, pre, slow, _ = countdownLoop(b)
	slow.sealed = false
	slow.addPred(pre, &Instruction{opcode: OpcodeJump})
	require.False(t, b.Countdown(h, pre, slow, 7, yield))
	b = NewBuilder().(*builder)
	h, pre, slow, body = countdownLoop(b)
	removeEdge(body, h, body.rootInstr)
	require.False(t, b.Countdown(h, pre, slow, 7, yield))

	// Nor is a branch to it that is not the check's.
	b = NewBuilder().(*builder)
	h, pre, slow, _ = countdownLoop(b)
	h.rootInstr.next.v = pre.Param(1)
	require.False(t, b.Countdown(h, pre, slow, 7, yield))
	b = NewBuilder().(*builder)
	h, pre, slow, _ = countdownLoop(b)
	h.removeInstruction(h.currentInstr)
	require.False(t, b.Countdown(h, pre, slow, 7, yield))
}

// A dispatch loop whose cases each check for preemption on their way back runs only one of them an
// iteration: a case's checked back edge is not a refill.
func TestEveryIterationDispatch(t *testing.T) {
	b := NewBuilder().(*builder)
	pre := b.allocateBasicBlock()
	b.SetCurrentBlock(pre)
	execCtx, x := pre.AddParam(b, TypeI64), pre.AddParam(b, TypeI32)
	h, dispatch, exit := b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	cases := []*basicBlock{b.allocateBasicBlock(), b.allocateBasicBlock()}
	b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)

	b.SetCurrentBlock(h)
	b.AllocateInstruction().AsBrnz(x, ValuesNil, dispatch).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)
	b.SetCurrentBlock(dispatch)
	b.AllocateInstruction().AsBrnz(x, ValuesNil, cases[0]).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, cases[1]).Insert(b)
	blocks := []*basicBlock{pre, dispatch, exit}
	for _, c := range cases {
		slow := b.allocateBasicBlock()
		b.SetCurrentBlock(c)
		requested := b.AllocateInstruction().AsPreemptRequested().Insert(b).Return()
		b.AllocateInstruction().AsBrnz(requested, ValuesNil, slow).Insert(b)
		b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)
		b.SetCurrentBlock(slow)
		b.AllocateInstruction().AsYield(execCtx).Insert(b)
		b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)
		blocks = append(blocks, c, slow)
	}
	b.SetCurrentBlock(exit)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	for _, blk := range append(blocks, h) {
		b.Seal(blk)
	}

	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	passCalculateImmediateDominators(b)
	require.True(t, b.everyIteration(dispatch, h))
	for _, c := range cases {
		require.False(t, b.everyIteration(c, h))
	}
}

// A strip-mined loop's check for its next stretch, like a countdown's refill, does not keep a block
// the loop runs each time round from counting as run on every iteration.
func TestEveryIterationStripMined(t *testing.T) {
	b := NewBuilder().(*builder)
	pre := b.allocateBasicBlock()
	b.SetCurrentBlock(pre)
	execCtx := pre.AddParam(b, TypeI64)
	h, slow, body, latch, exit := b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	b.AllocateInstruction().AsJump(ValuesNil.Append(&b.varLengthPool, b.iconst(TypeI32, 0)), h).Insert(b)

	b.SetCurrentBlock(h)
	i := h.AddParam(b, TypeI32)
	requested := b.AllocateInstruction().AsPreemptRequested().Insert(b).Return()
	b.AllocateInstruction().AsBrnz(requested, ValuesNil, slow).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, body).Insert(b)

	b.SetCurrentBlock(slow)
	b.AllocateInstruction().AsYield(execCtx).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, body).Insert(b)

	// The loop tests its counter first, so the check for the next stretch is not the latch's.
	b.SetCurrentBlock(body)
	more := b.AllocateInstruction().AsIcmp(i, b.iconst(TypeI32, 1000), IntegerCmpCondUnsignedLessThan).Insert(b).Return()
	leave := b.AllocateInstruction()
	leave.AsBrz(more, ValuesNil, exit)
	b.InsertInstruction(leave)
	b.AllocateInstruction().AsJump(ValuesNil, latch).Insert(b)

	b.SetCurrentBlock(latch)
	next := b.AllocateInstruction().AsIadd(i, b.iconst(TypeI32, 1)).Insert(b).Return()
	b.AllocateInstruction().AsJump(ValuesNil.Append(&b.varLengthPool, next), h).Insert(b)

	b.SetCurrentBlock(exit)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	for _, blk := range []*basicBlock{pre, h, slow, body, latch, exit} {
		b.Seal(blk)
	}

	lc, ok := b.FindLoopCounter(h, pre)
	require.True(t, ok)
	yield := func(target BasicBlock, args Values) {
		b.AllocateInstruction().AsYield(execCtx).Insert(b)
		b.AllocateInstruction().AsJump(args, target).Insert(b)
	}
	require.True(t, b.StripMine(h, pre, body, lc, 64, yield))

	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	passCalculateImmediateDominators(b)
	var check *basicBlock
	for _, p := range h.preds {
		if p.blk.stretchCheck {
			require.Nil(t, check)
			check = p.blk
		}
	}
	require.NotNil(t, check)
	require.True(t, b.everyIteration(latch, h))
	check.stretchCheck = false
	require.False(t, b.everyIteration(latch, h))
}
