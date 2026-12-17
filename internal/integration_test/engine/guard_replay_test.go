package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/guard_replay.wasm
var guardReplayWasm []byte

// TestGuardReplayLoad checks a load out of bounds traps, before the store
// after it, where the check of a later access of its address widens its
// check and the next check takes what it loads.
func TestGuardReplayLoad(t *testing.T) {
	ctx := context.Background()
	configs := map[string]wazy.RuntimeConfig{"interpreter": wazy.NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = wazy.NewRuntimeConfigCompiler().WithTiering(false)
	}
	for name, cfg := range configs {
		t.Run(name, func(t *testing.T) {
			r := wazy.NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			m, err := r.Instantiate(ctx, guardReplayWasm)
			require.NoError(t, err)

			_, err = m.ExportedFunction("f").Call(ctx)
			require.Error(t, err)
			require.Contains(t, err.Error(), "out of bounds memory access")
			require.Equal(t, uint64(0), m.ExportedGlobal("m").Get())
		})
	}
}
