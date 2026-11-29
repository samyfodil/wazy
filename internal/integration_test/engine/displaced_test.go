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

//go:embed testdata/displaced.wasm
var displacedWasm []byte

// TestDisplacedAccess runs loads and stores at displacements too large for arm64's own, which it
// reaches through a memory's base plus the displacement's multiples of 4096, against the interpreter:
// in a loop, in a straight line and across a memory.grow, at addresses that run off memory's end.
func TestDisplacedAccess(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	ctx := context.Background()
	mods := map[bool]api.Module{}
	for _, interp := range []bool{false, true} {
		config := wazy.NewRuntimeConfigCompiler().WithTiering(false)
		if interp {
			config = wazy.NewRuntimeConfigInterpreter()
		}
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		m, err := r.Instantiate(ctx, displacedWasm)
		require.NoError(t, err)
		mods[interp] = m
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 4000; i++ {
		fn := []string{"loop", "straight", "grow"}[rng.Intn(3)]
		// Small addresses, or ones whose accesses end near memory's end: 2 pages, more once grow ran.
		a := uint64(rng.Intn(4096))
		if rng.Intn(3) == 0 {
			a = uint64(65536 - 4096 + rng.Intn(8192))
		}
		args := []uint64{a}
		if fn != "straight" {
			args = append(args, uint64(1+rng.Intn(40)))
		}
		want, werr := mods[true].ExportedFunction(fn).Call(ctx, args...)
		got, err := mods[false].ExportedFunction(fn).Call(ctx, args...)
		require.Equal(t, werr == nil, err == nil, "%s%#x: compiler %v, interpreter %v", fn, args, err, werr)
		require.Equal(t, want, got, "%s%#x", fn, args)
	}
	want, _ := mods[true].Memory().Read(0, mods[true].Memory().Size())
	got, _ := mods[false].Memory().Read(0, mods[false].Memory().Size())
	require.Equal(t, want, got)
}
