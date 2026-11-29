package adhoc

import (
	"context"
	_ "embed"
	"math/rand"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/cmpchain.wasm
var cmpChainWasm []byte

// TestCmpChain runs ands and ors of comparisons, which arm64 chains with conditional compares, against the
// interpreter, on arguments around each comparison's edges.
func TestCmpChain(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	ctx := context.Background()
	mods := map[bool]api.Module{}
	for _, interp := range []bool{false, true} {
		// The optimizer's lowering is what this checks: no tiering, which starts with the fast compiler's.
		config := wazy.NewRuntimeConfigCompiler().WithTiering(false)
		if interp {
			config = wazy.NewRuntimeConfigInterpreter()
		}
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		m, err := r.Instantiate(ctx, cmpChainWasm)
		require.NoError(t, err)
		mods[interp] = m
	}
	vals := []uint64{
		0, 1, 2, 6, 7, 8, 30, 31, 32, 99, 100, 101, 999, 1000, 1001, 40000, 40001,
		api.EncodeI32(-1), api.EncodeI32(-5), api.EncodeI32(-6), api.EncodeI32(-40000), api.EncodeI32(-39999),
		0x7fffffff, 0x80000000, 0xffffffff, 1 << 32, 1<<63 - 1, 1 << 63, ^uint64(0), ^uint64(4), ^uint64(5),
	}
	rng := rand.New(rand.NewSource(1))
	for _, fn := range []string{"all9", "either", "mixed", "leftleaf", "shared", "pick", "branch", "loaded"} {
		n := len(mods[true].ExportedFunction(fn).Definition().ParamTypes())
		for i := 0; i < 20000; i++ {
			args := make([]uint64, n)
			// Mostly one value around a few others, so that long chains hold as well as fail.
			base := vals[rng.Intn(len(vals))]
			for k := range args {
				switch rng.Intn(4) {
				case 0:
					args[k] = vals[rng.Intn(len(vals))]
				case 1:
					args[k] = base
				default:
					args[k] = base + uint64(rng.Intn(5)) - 2
				}
			}
			if fn == "loaded" {
				// An address in memory, or near its end so that a load traps.
				args[0] = uint64(rng.Intn(64)) * 4
				if rng.Intn(4) == 0 {
					args[0] = 65536 - uint64(rng.Intn(12))
				}
			}
			want, werr := mods[true].ExportedFunction(fn).Call(ctx, args...)
			got, err := mods[false].ExportedFunction(fn).Call(ctx, args...)
			require.Equal(t, werr == nil, err == nil, "%s%#x: compiler %v, interpreter %v", fn, args, err, werr)
			require.Equal(t, want, got, "%s%#x", fn, args)
		}
	}
}
