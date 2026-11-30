package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// A loop whose blocks each wrap one value defined before it leaves one wrap before the loop, which the
// others alias.
func TestLICMExtendsShareOne(t *testing.T) {
	b := NewBuilder().(*builder)
	pre, h, body, exit := b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	b.SetCurrentBlock(pre)
	x, c := pre.AddParam(b, TypeI64), pre.AddParam(b, TypeI32)
	b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)
	var wraps []Value
	b.SetCurrentBlock(h)
	wraps = append(wraps, b.AllocateInstruction().AsIreduce(x, TypeI32).Insert(b).Return())
	brz := b.AllocateInstruction()
	brz.AsBrz(c, ValuesNil, exit)
	brz.Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, body).Insert(b)
	b.SetCurrentBlock(body)
	wraps = append(wraps, b.AllocateInstruction().AsIreduce(x, TypeI32).Insert(b).Return())
	b.AllocateInstruction().AsJump(ValuesNil, h).Insert(b)
	b.SetCurrentBlock(exit)
	b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
	for _, blk := range []*basicBlock{pre, h, body, exit} {
		b.Seal(blk)
	}
	passSortSuccessors(b)
	passDeadBlockEliminationOpt(b)
	passCalculateImmediateDominators(b)

	passLoopInvariantCodeMotionOpt(b)

	n := 0
	for cur := pre.rootInstr; cur != nil; cur = cur.next {
		if cur.opcode == OpcodeIreduce {
			n++
		}
	}
	require.Equal(t, 1, n)
	require.Equal(t, b.resolveAlias(wraps[0]), b.resolveAlias(wraps[1]))
}
