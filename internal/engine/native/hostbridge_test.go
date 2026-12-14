package native_test

import (
	"context"
	"io"
	"runtime"
	"runtime/trace"
	"strings"
	"sync"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

//go:noinline
func growStack(depth int) int {
	var buf [512]byte
	buf[depth%len(buf)] = byte(depth)
	if depth == 0 {
		return int(buf[0])
	}
	return growStack(depth-1) + int(buf[depth%len(buf)])
}

// TestHostBridge runs host functions through the host bridge while everything that walks or moves the
// goroutine stack under it happens: the stack grows and is copied, collections shrink it, the execution
// tracer unwinds it by frame pointers, runtime.Callers unwinds it by tables, and a host function calls
// back into the guest, so bridges nest. Every guest result is checked.
func TestHostBridge(t *testing.T) {
	if trace.Start(io.Discard) == nil {
		defer trace.Stop()
	}

	i32 := wasm.ValueTypeI32
	mod := &wasm.Module{
		ImportFunctionCount: 2,
		ImportSection: []wasm.Import{
			{Module: "host", Name: "h", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "host", Name: "g", Type: wasm.ExternTypeFunc, DescFunc: 0},
		},
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}, ParamNumInUint64: 1, ResultNumInUint64: 1}},
		FunctionSection: []wasm.Index{0, 0},
		ExportSection: []wasm.Export{
			{Name: "loop", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "leaf", Type: wasm.ExternTypeFunc, Index: 3},
		},
		CodeSection: []wasm.Code{
			// loop(n): acc += h(n) for n down to 1.
			{LocalTypes: []wasm.ValueType{i32}, Body: []byte{
				wasm.OpcodeLoop, 0x40,
				wasm.OpcodeLocalGet, 1, wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, 0, wasm.OpcodeI32Add, wasm.OpcodeLocalSet, 1,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Sub, wasm.OpcodeLocalTee, 0, wasm.OpcodeBrIf, 0,
				wasm.OpcodeEnd,
				wasm.OpcodeLocalGet, 1,
				wasm.OpcodeEnd,
			}},
			// leaf(x): g(x) + 1.
			{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, 1, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add, wasm.OpcodeEnd}},
		},
	}

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer func() { require.NoError(t, r.Close(ctx)) }()

	var failures sync.Map
	fail := func(msg string) { failures.Store(msg, true) }
	var n sync.Map // call counts, by module: each instance runs on one goroutine
	h := func(ctx context.Context, m api.Module, stack []uint64) {
		x := uint32(stack[0])
		v, _ := n.LoadOrStore(m, new(int))
		cnt := v.(*int)
		*cnt++
		switch *cnt % 16 {
		case 1:
			growStack(300)
		case 5:
			runtime.GC()
		case 9:
			pcs := make([]uintptr, 64)
			frames := runtime.CallersFrames(pcs[:runtime.Callers(0, pcs)])
			var seen bool
			for {
				f, more := frames.Next()
				seen = seen || strings.HasSuffix(f.Function, ".callWithStack")
				if !more {
					break
				}
			}
			if !seen {
				fail("runtime.Callers does not reach callWithStack")
			}
		case 13:
			leaf := m.ExportedFunction("leaf")
			res, err := leaf.Call(ctx, uint64(x))
			if err != nil {
				fail(err.Error())
			} else if uint32(res[0]) != 3*x+2 {
				fail("nested leaf result")
			}
			runtime.Gosched()
		}
		stack[0] = uint64(3*x + 1)
	}
	g := func(_ context.Context, stack []uint64) {
		growStack(100)
		stack[0] = uint64(3*uint32(stack[0]) + 1)
	}
	_, err := r.NewHostModuleBuilder("host").
		NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(h), []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}).Export("h").
		NewFunctionBuilder().WithGoFunction(api.GoFunc(g), []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}).Export("g").
		Instantiate(ctx)
	require.NoError(t, err)
	compiled, err := r.CompileModule(ctx, binaryencoding.EncodeModule(mod))
	require.NoError(t, err)

	const goroutines, rounds, iterations = 4, 20, 500
	var want uint32
	for i := uint32(1); i <= iterations; i++ {
		want += 3*i + 1
	}
	var wg sync.WaitGroup
	for range goroutines {
		inst, err := r.InstantiateModule(ctx, compiled, wazy.NewModuleConfig().WithName(""))
		require.NoError(t, err)
		wg.Add(1)
		go func() {
			defer wg.Done()
			loop := inst.ExportedFunction("loop")
			for range rounds {
				res, err := loop.Call(ctx, iterations)
				if err != nil {
					fail(err.Error())
					return
				}
				if uint32(res[0]) != want {
					fail("loop result")
				}
			}
		}()
	}
	wg.Wait()
	failures.Range(func(k, _ any) bool {
		t.Error(k)
		return true
	})
}

type addModuleFunc uint32

func (a addModuleFunc) Call(_ context.Context, _ api.Module, stack []uint64) {
	stack[0] = uint64(uint32(stack[0]) + uint32(a))
}

type addFunc uint32

func (a addFunc) Call(_ context.Context, stack []uint64) {
	stack[0] = uint64(uint32(stack[0]) + uint32(a))
}

// TestHostBridge_kinds runs each kind of host function hostDispatch tells apart: throwing into a guest
// that catches, which an engine with a try_table runs under a recover, and implementations of
// api.GoModuleFunction and api.GoFunction that are not func values.
func TestHostBridge_kinds(t *testing.T) {
	ctx := context.Background()
	i32 := wasm.ValueTypeI32
	unary := wasm.FunctionType{Params: []wasm.ValueType{i32}, ParamNumInUint64: 1}
	unaryResult := wasm.FunctionType{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}, ParamNumInUint64: 1, ResultNumInUint64: 1}

	t.Run("throw", func(t *testing.T) {
		r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV3))
		defer func() { require.NoError(t, r.Close(ctx)) }()
		var tag api.Tag
		throw := func(v uint64) {
			if v == 0 {
				return
			}
			exn, err := wazy.NewException(tag, v)
			if err != nil {
				panic(err)
			}
			panic(exn)
		}
		host, err := r.NewHostModuleBuilder("host").
			NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			throw(stack[0])
		}), []api.ValueType{api.ValueTypeI32}, nil).Export("mthrow").
			NewFunctionBuilder().WithGoFunction(api.GoFunc(func(_ context.Context, stack []uint64) {
			throw(stack[0])
		}), []api.ValueType{api.ValueTypeI32}, nil).Export("fthrow").
			ExportTag("e", api.ValueTypeI32).
			Instantiate(ctx)
		require.NoError(t, err)
		tag = host.ExportedTag("e")

		// catch(v): block (result i32) try_table (catch e 0) call host(v) end i32.const -1 return end
		catch := func(fn byte) wasm.Code {
			return wasm.Code{Body: []byte{
				wasm.OpcodeBlock, 0x7f, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 0, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, fn,
				wasm.OpcodeEnd, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeReturn,
				wasm.OpcodeEnd, wasm.OpcodeEnd,
			}}
		}
		guest, err := r.Instantiate(ctx, binaryencoding.EncodeModule(&wasm.Module{
			TypeSection: []wasm.FunctionType{unary, unaryResult},
			ImportSection: []wasm.Import{
				{Type: wasm.ExternTypeFunc, Module: "host", Name: "mthrow", DescFunc: 0},
				{Type: wasm.ExternTypeFunc, Module: "host", Name: "fthrow", DescFunc: 0},
				{Type: wasm.ExternTypeTag, Module: "host", Name: "e", DescTag: 0},
			},
			FunctionSection: []wasm.Index{1, 1},
			CodeSection:     []wasm.Code{catch(0), catch(1)},
			ExportSection: []wasm.Export{
				{Name: "mcatch", Type: wasm.ExternTypeFunc, Index: 2},
				{Name: "fcatch", Type: wasm.ExternTypeFunc, Index: 3},
			},
		}))
		require.NoError(t, err)
		for _, name := range []string{"mcatch", "fcatch"} {
			for _, v := range []uint64{0, 42} {
				res, err := guest.ExportedFunction(name).Call(ctx, v)
				require.NoError(t, err)
				want := uint32(v)
				if v == 0 {
					want = 0xffffffff
				}
				require.Equal(t, want, uint32(res[0]), "%s(%d)", name, v)
			}
		}
	})

	t.Run("not func values", func(t *testing.T) {
		r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
		defer func() { require.NoError(t, r.Close(ctx)) }()
		_, err := r.NewHostModuleBuilder("host").
			NewFunctionBuilder().WithGoModuleFunction(addModuleFunc(1), []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}).Export("madd").
			NewFunctionBuilder().WithGoFunction(addFunc(2), []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}).Export("fadd").
			Instantiate(ctx)
		require.NoError(t, err)
		guest, err := r.Instantiate(ctx, binaryencoding.EncodeModule(&wasm.Module{
			TypeSection: []wasm.FunctionType{unaryResult},
			ImportSection: []wasm.Import{
				{Type: wasm.ExternTypeFunc, Module: "host", Name: "madd", DescFunc: 0},
				{Type: wasm.ExternTypeFunc, Module: "host", Name: "fadd", DescFunc: 0},
			},
			FunctionSection: []wasm.Index{0},
			// adds(v): madd(fadd(v))
			CodeSection:   []wasm.Code{{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, 1, wasm.OpcodeCall, 0, wasm.OpcodeEnd}}},
			ExportSection: []wasm.Export{{Name: "adds", Type: wasm.ExternTypeFunc, Index: 2}},
		}))
		require.NoError(t, err)
		res, err := guest.ExportedFunction("adds").Call(ctx, 10)
		require.NoError(t, err)
		require.Equal(t, uint32(13), uint32(res[0]))
	})
}
