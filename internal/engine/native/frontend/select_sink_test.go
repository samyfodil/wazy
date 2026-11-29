package frontend

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestSinkCost(t *testing.T) {
	b := ssa.NewBuilder()
	b.SetCurrentBlock(b.AllocateBasicBlock())
	ins := func() *ssa.Instruction { return b.AllocateInstruction() }
	x := ins().AsIconst32(1).Insert(b).Return()
	y := ins().AsIconst32(2).Insert(b).Return()
	add := ins().AsIadd(x, y).Insert(b).Return()
	mul := ins().AsImul(x, y).Insert(b).Return()
	addMul := ins().AsIadd(mul, x).Insert(b).Return()
	square := ins().AsIadd(add, add).Insert(b).Return()

	require.Equal(t, 0, sinkCost(b, x, 0))
	require.Equal(t, 1, sinkCost(b, add, 0))
	require.Equal(t, 5, sinkCost(b, addMul, 0))
	// An operand used twice is walked once, as sinkSelect does.
	require.Equal(t, 2, sinkCost(b, square, 0))
	// It stops counting once it has enough.
	require.Equal(t, selectSinkMinCost, sinkCost(b, add, selectSinkMinCost))
	require.Equal(t, 5, sinkCost(b, addMul, 4))
}
