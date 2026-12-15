package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/active_data.wasm
var activeDataWasm []byte

// TestActiveDataDropped checks an active data segment is dropped once
// instantiation copies it, in both engines: memory.init of any byte of it
// traps, as it does after data.drop.
func TestActiveDataDropped(t *testing.T) {
	ctx := context.Background()
	configs := map[string]wazy.RuntimeConfig{"interpreter": wazy.NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = wazy.NewRuntimeConfigCompiler()
	}
	for name, cfg := range configs {
		t.Run(name, func(t *testing.T) {
			r := wazy.NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			m, err := r.Instantiate(ctx, activeDataWasm)
			require.NoError(t, err)
			init := m.ExportedFunction("init")

			_, err = init.Call(ctx, 0, 1)
			require.Error(t, err)
			require.Contains(t, err.Error(), "out of bounds memory access")
			res, err := init.Call(ctx, 0, 0)
			require.NoError(t, err)
			require.Equal(t, []uint64{0}, res)
			res, err = init.Call(ctx, 1, 1)
			require.NoError(t, err)
			require.Equal(t, []uint64{0x42}, res)
		})
	}
}
