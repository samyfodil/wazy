package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/engine/native/testcases"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// TestDispatchLoop runs, optimized, a loop carrying more values than there are registers, each trip
// changing one and passing the others back to themselves.
func TestDispatchLoop(t *testing.T) {
	runLoop(t, testcases.DispatchLoop, testcases.DispatchLoopResult)
}

// TestLoopReadsStart runs, optimized, a loop whose values start as values it reads on every trip, so none
// may share a stack slot with the value it starts as.
func TestLoopReadsStart(t *testing.T) {
	runLoop(t, testcases.LoopReadsStart, testcases.LoopReadsStartResult)
}

// TestLoopExitReadsParams runs, optimized, a loop whose exits pass on its values or others, after which
// both are read, so what an exit passes may not share a stack slot with the loop's value.
func TestLoopExitReadsParams(t *testing.T) {
	runLoop(t, testcases.LoopExitReadsParams, testcases.LoopExitReadsParamsResult)
}

func runLoop(t *testing.T, tc testcases.TestCase, want func(uint32) uint64) {
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(false))
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(tc.Module))
	require.NoError(t, err)
	f := mod.ExportedFunction(testcases.ExportedFunctionName)
	for _, n := range []uint32{1, 2, 6, 7, 8, 47, 48, 49, 1000, 100_003} {
		res, err := f.Call(ctx, uint64(n))
		require.NoError(t, err)
		require.Equal(t, want(n), res[0], n)
	}
}
