package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestBuilder_resolveAlias(t *testing.T) {
	b := NewBuilder().(*builder)
	v1 := b.allocateValue(TypeI32)
	v2 := b.allocateValue(TypeI32)
	v3 := b.allocateValue(TypeI32)
	v4 := b.allocateValue(TypeI32)
	v5 := b.allocateValue(TypeI32)

	b.alias(v1, v2)
	b.alias(v2, v3)
	b.alias(v3, v4)
	b.alias(v4, v5)
	require.Equal(t, v5, b.resolveAlias(v1))
	require.Equal(t, v5, b.resolveAlias(v2))
	require.Equal(t, v5, b.resolveAlias(v3))
	require.Equal(t, v5, b.resolveAlias(v4))
	require.Equal(t, v5, b.resolveAlias(v5))
}

// TestBuilder_variableDefinitions exercises the per-block windows into builder.varDefs: a
// definition is private to its block, survives a Variable being declared after the block
// already has a window, and is gone once the block is recycled for the next function.
func TestBuilder_variableDefinitions(t *testing.T) {
	b := NewBuilder().(*builder)
	blk1, blk2 := b.AllocateBasicBlock().(*basicBlock), b.AllocateBasicBlock().(*basicBlock)

	v1 := b.DeclareVariable(TypeI32)
	val1 := b.allocateValue(TypeI32)
	b.DefineVariable(v1, val1, blk1)

	got, ok := b.lastDefinition(blk1, v1)
	require.True(t, ok)
	require.Equal(t, val1, got)
	_, ok = b.lastDefinition(blk2, v1)
	require.False(t, ok)

	// Widening blk1's window for a later Variable must not lose the earlier definition.
	v2 := b.DeclareVariable(TypeI64)
	val2 := b.allocateValue(TypeI64)
	b.DefineVariable(v2, val2, blk1)

	got, ok = b.lastDefinition(blk1, v1)
	require.True(t, ok)
	require.Equal(t, val1, got)
	got, ok = b.lastDefinition(blk1, v2)
	require.True(t, ok)
	require.Equal(t, val2, got)
	_, ok = b.lastDefinition(blk2, v2)
	require.False(t, ok)

	resetBasicBlock(blk1)
	_, ok = b.lastDefinition(blk1, v1)
	require.False(t, ok)
}

// A block is on the current one's linear path when the current one is reached from it alone, through
// sealed blocks of one predecessor each.
func TestBuilder_OnLinearPath(t *testing.T) {
	b := constructGraphFromEdges(edgesCase{0: {1, 3}, 1: {2}, 2: {3}, 3: {4}})
	for id := range 4 {
		b.Seal(b.basicBlocksPool.View(id))
	}
	from := func(cur int, blk BasicBlockID) bool {
		b.SetCurrentBlock(b.basicBlocksPool.View(cur))
		return b.OnLinearPath(blk)
	}
	require.True(t, from(2, 2))
	require.True(t, from(2, 1))
	require.True(t, from(2, 0))
	require.False(t, from(1, 2))
	// Block 3 is reached from block 0 and from block 2.
	require.True(t, from(3, 3))
	require.False(t, from(3, 2))
	require.False(t, from(3, 0))
	// Block 4 is not sealed: another predecessor may come.
	require.True(t, from(4, 4))
	require.False(t, from(4, 3))
}
