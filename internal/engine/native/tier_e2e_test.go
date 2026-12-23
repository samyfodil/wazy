package native_test

import (
	"context"
	_ "embed"
	"math/bits"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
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
	direct := native.TierDirectCallsForTest()
	done, loaded = run(5)
	require.Equal(t, int64(0), done)
	require.Equal(t, int64(3), loaded)
	// The cache's functions come in together, so outer's call goes straight to inner's optimized code.
	require.Equal(t, int64(1), native.TierDirectCallsForTest()-direct)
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

// TestTierEntryBeforeOSR checks that a batch with both a function and an OSR entry for one of its loops
// puts the function's optimized code in place before it compiles the OSR entry, so that calls made in
// the meantime do not wait for it.
func TestTierEntryBeforeOSR(t *testing.T) {
	// A budget that never runs out: only the test asks for the optimizer.
	restore, ok := native.SetTierUpForTest(1 << 62)
	if !ok {
		t.Skip("no tiering on this architecture")
	}
	defer restore()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, tierModule())
	require.NoError(t, err)
	entryFirst, osrMade := native.TierUpThenOSRForTest(mod, 0, 1)
	require.True(t, osrMade)
	require.True(t, entryFirst)
}

// TestTierOSROptimizedE2E moves to OSR entries that the optimizer compiles with all it has: into a loop it
// unrolls, after a loop it lowers as no loop, and into a map it also has vector code for.
func TestTierOSROptimizedE2E(t *testing.T) {
	restore, ok := native.SetTierUpForTest(100)
	if !ok {
		t.Skip("no tiering on this architecture")
	}
	defer restore()
	var unrolled, popcounts int
	frontend.UnrollHook, frontend.PopcountLoopHook = func() { unrolled++ }, func() { popcounts++ }
	defer func() { frontend.UnrollHook, frontend.PopcountLoopHook = nil, nil }()

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, osrWasm)
	require.NoError(t, err)
	osr := func() int64 {
		_, _, n, _ := native.TierStats()
		return n
	}

	const n = 20_000
	var want uint64
	for i := uint32(0); i < n; i++ {
		for x := i*2654435761 | 1; x != 0; x >>= 1 {
			want += uint64(x)
		}
	}
	before := osr()
	res, err := mod.ExportedFunction("unrolled").Call(ctx, n)
	require.NoError(t, err)
	require.Equal(t, want, res[0])
	require.Equal(t, int64(1), osr()-before)
	// The function's own code and its OSR entry both unroll the inner loop.
	require.Equal(t, 2, unrolled)

	const m = 100_005
	want = 0
	for i := uint64(0); i < m; i++ {
		want += i * uint64(bits.OnesCount32(m))
	}
	before = osr()
	res, err = mod.ExportedFunction("afterpop").Call(ctx, m)
	require.NoError(t, err)
	require.Equal(t, want, res[0])
	require.Equal(t, int64(1), osr()-before)
	require.Equal(t, 2, popcounts)

	const rounds = 300
	v := uint32(0)
	for range rounds {
		v = v*3 + 1
	}
	before = osr()
	res, err = mod.ExportedFunction("vecmap").Call(ctx, rounds)
	require.NoError(t, err)
	require.Equal(t, uint64(v*1000), res[0])
	require.Equal(t, int64(1), osr()-before)
}

// TestTierUpLoopsE2E instantiates a module without calling it, and checks that the optimizer recompiles
// its function with a loop, and only that one, by itself, and that the function gives the same result
// from that code. With no room for eager recompiles, nothing is recompiled until asked.
func TestTierUpLoopsE2E(t *testing.T) {
	if !native.TieringSupported() {
		t.Skip("no tiering on this architecture")
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		bytes int
		want  bool
	}{{"eager", 1 << 20, true}, {"capped", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			defer native.SetTierEagerBytesForTest(tc.bytes)()
			r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
			defer r.Close(ctx)
			before, _, _, _ := native.TierStats()
			mod, err := r.Instantiate(ctx, tierModule())
			require.NoError(t, err)
			if tc.want {
				deadline := time.Now().Add(30 * time.Second)
				for !native.TierEntryForTest(mod, 0) {
					require.True(t, time.Now().Before(deadline), "sum was not recompiled")
					time.Sleep(time.Millisecond)
				}
				done, _, _, _ := native.TierStats()
				require.Equal(t, int64(1), done-before)
			} else {
				time.Sleep(20 * time.Millisecond)
				require.False(t, native.TierEntryForTest(mod, 0))
			}
			require.False(t, native.TierEntryForTest(mod, 1))
			require.False(t, native.TierEntryForTest(mod, 2))
			res, err := mod.ExportedFunction("sum").Call(ctx, 1000)
			require.NoError(t, err)
			require.Equal(t, uint64(499500), res[0])
		})
	}
}
