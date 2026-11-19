package native_test

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// tierModule has sum(n), the sum of 0..n-1 in a loop, and outer(x), which calls inner(x): x+1, or a trap
// for 7.
func tierModule() []byte {
	i32 := wasm.ValueTypeI32
	return binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}}},
		FunctionSection: []wasm.Index{0, 0, 0},
		CodeSection: []wasm.Code{
			{LocalTypes: []wasm.ValueType{i32, i32}, Body: []byte{
				wasm.OpcodeBlock, 0x40,
				wasm.OpcodeLoop, 0x40,
				wasm.OpcodeLocalGet, 1, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32GeS, wasm.OpcodeBrIf, 1,
				wasm.OpcodeLocalGet, 2, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Add, wasm.OpcodeLocalSet, 2,
				wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add, wasm.OpcodeLocalSet, 1,
				wasm.OpcodeBr, 0,
				wasm.OpcodeEnd,
				wasm.OpcodeEnd,
				wasm.OpcodeLocalGet, 2,
				wasm.OpcodeEnd,
			}},
			{Body: []byte{
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 7, wasm.OpcodeI32Eq,
				wasm.OpcodeIf, 0x40, wasm.OpcodeUnreachable, wasm.OpcodeEnd,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add,
				wasm.OpcodeEnd,
			}},
			{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, 1, wasm.OpcodeEnd}},
		},
		ExportSection: []wasm.Export{
			{Name: "sum", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "outer", Type: wasm.ExternTypeFunc, Index: 2},
		},
		NameSection: &wasm.NameSection{FunctionNames: wasm.NameMap{{Index: 0, Name: "sum"}, {Index: 1, Name: "inner"}, {Index: 2, Name: "outer"}}},
	})
}

// TestTierE2E calls functions until the optimizer has recompiled them, and checks they give the same
// results, and the same trap with the same frames, from their optimized code.
func TestTierE2E(t *testing.T) {
	restore, ok := native.SetTierUpForTest(2)
	if !ok {
		t.Skip("no tiering on this architecture")
	}
	defer restore()

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	before, _, _, _ := native.TierStats()
	mod, err := r.Instantiate(ctx, tierModule())
	require.NoError(t, err)

	sum, outer := mod.ExportedFunction("sum"), mod.ExportedFunction("outer")
	for range 5 {
		res, err := sum.Call(ctx, 1000)
		require.NoError(t, err)
		require.Equal(t, uint64(499500), res[0])
		res, err = outer.Call(ctx, 41)
		require.NoError(t, err)
		require.Equal(t, uint64(42), res[0])
	}
	after, _, _, _ := native.TierStats()
	require.Equal(t, int64(3), after-before)

	_, err = outer.Call(ctx, 7)
	require.Error(t, err)
	require.Equal(t, `wasm error: unreachable
wasm stack trace:
	.inner(i32) i32
	.outer(i32) i32`, err.Error())
}

// TestTierCacheE2E has one runtime tier functions up with a file cache, and checks that the next, with
// the same cache, starts with their optimized code.
func TestTierCacheE2E(t *testing.T) {
	restore, ok := native.SetTierUpForTest(2)
	if !ok {
		t.Skip("no tiering on this architecture")
	}
	defer restore()

	ctx := context.Background()
	dir := t.TempDir()
	run := func(calls int) (done, loaded int64) {
		cache, err := wazy.NewCompilationCacheWithDir(dir)
		require.NoError(t, err)
		r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithCompilationCache(cache))
		defer r.Close(ctx)
		done0, loaded0, _, _ := native.TierStats()
		mod, err := r.Instantiate(ctx, tierModule())
		require.NoError(t, err)
		sum, outer := mod.ExportedFunction("sum"), mod.ExportedFunction("outer")
		for range calls {
			res, err := sum.Call(ctx, 1000)
			require.NoError(t, err)
			require.Equal(t, uint64(499500), res[0])
			res, err = outer.Call(ctx, 41)
			require.NoError(t, err)
			require.Equal(t, uint64(42), res[0])
		}
		_, err = outer.Call(ctx, 7)
		require.Error(t, err)
		require.Equal(t, `wasm error: unreachable
wasm stack trace:
	.inner(i32) i32
	.outer(i32) i32`, err.Error())
		done1, loaded1, _, _ := native.TierStats()
		return done1 - done0, loaded1 - loaded0
	}
	done, loaded := run(5)
	require.Equal(t, int64(3), done)
	require.Equal(t, int64(0), loaded)
	done, loaded = run(5)
	require.Equal(t, int64(0), done)
	require.Equal(t, int64(3), loaded)
}

//go:embed testdata/osr.wasm
var osrWasm []byte

// TestTierOSRE2E calls functions once each, with loops long enough to tier up while they run, and checks
// that they give what they would have without moving, in the middle of a loop, to the loop's OSR entry.
func TestTierOSRE2E(t *testing.T) {
	restore, ok := native.SetTierUpForTest(100)
	if !ok {
		t.Skip("no tiering on this architecture")
	}
	defer restore()

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, osrWasm)
	require.NoError(t, err)

	osr := func() int64 {
		_, _, n, _ := native.TierStats()
		return n
	}

	before := osr()
	const n, p, f = 100_000, 7, 0.5
	var acc int64
	x, y := float32(1.5), 0.0
	mem := make([]uint32, 1<<14)
	for i := uint32(0); i < n; i++ {
		acc += int64(uint64(i*3)) + p
		x += 0.25
		y += f * float64(i&7)
		mem[(i*4&0xfffc)/4] = i
	}
	res, err := mod.ExportedFunction("single").Call(ctx, n, p, api.EncodeF64(f))
	require.NoError(t, err)
	require.Equal(t, float64(acc)+y+(float64(x)+float64(mem[10])), api.DecodeF64(res[0]))
	require.Equal(t, int64(1), osr()-before)

	before = osr()
	var s uint64
	for i := uint32(0); i < 3; i++ {
		for j := uint32(0); j < 1000; j++ {
			s += uint64(i ^ j)
		}
	}
	res, err = mod.ExportedFunction("nested").Call(ctx, 1000)
	require.NoError(t, err)
	require.Equal(t, s, res[0])
	require.Equal(t, int64(1), osr()-before)

	before = osr()
	res, err = mod.ExportedFunction("under").Call(ctx, 100_000)
	require.NoError(t, err)
	require.Equal(t, uint64(100_005), res[0])
	require.Equal(t, int64(0), osr()-before)
}
