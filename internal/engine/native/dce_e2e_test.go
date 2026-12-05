package native_test

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// dead_params.wat has a loop parameter that nothing reads, and the same loop with its exit reading it.
//
//go:embed testdata/dead_params.wasm
var deadParamsWasm []byte

func TestDeadLoopParameters(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(false))
	defer r.Close(ctx)
	m, err := r.Instantiate(ctx, deadParamsWasm)
	require.NoError(t, err)
	res, err := m.ExportedFunction("dead").Call(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, []uint64{0}, res)
	res, err = m.ExportedFunction("live").Call(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, []uint64{15}, res)
}
