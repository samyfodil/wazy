// Package vswago measures the boundary between Go and the guest on wazy and on
// wago: a guest that calls host functions in a loop, and Go calling a guest
// export. Each runtime is measured with each of its host-function APIs.
package vswago

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/wago-org/wago"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
)

var (
	//go:embed testdata/hostcalls.wasm
	guest []byte
	//go:embed testdata/single.wasm
	single []byte
)

// loops is how many host calls one call of an export makes.
const loops = 1000

var exports = []string{"nop", "add", "add64", "mix", "wide", "read", "write", "mixed"}

// The host functions, the same on every runtime and API.

func hostAdd(a, b int32) int32 { return a + b*3 }

func hostAdd64(a, b int64) int64 { return a + b*3 }

func hostMix(a int64, f float64, c int32) int64 { return a*31 + int64(f) + int64(c) }

func hostWide(a, b, c, d int32, e, f, g, h int64) int64 {
	return int64(a) + int64(b) + int64(c) + int64(d) + (e ^ f) + g>>1 + h&7
}

func hostRead(mem []byte, ptr, n uint32) int32 {
	var s int32
	for _, b := range mem[ptr : ptr+n] {
		s += int32(b)
	}
	return s
}

func hostWrite(mem []byte, ptr, n uint32, seed int32) {
	for i := range mem[ptr : ptr+n] {
		mem[ptr+uint32(i)] = byte(seed + int32(i))
	}
}

// seed is what every instance's memory starts with, so read has data.
func seed(mem []byte) {
	for i := range 2048 {
		mem[i] = byte(i * 7)
	}
}

// reference is what each export returns, computed in Go over a memory seeded
// the same way.
func reference(export string, n int32) uint64 {
	mem := make([]byte, 65536)
	seed(mem)
	var acc32 int32
	var acc64 int64
	switch export {
	case "nop":
		return 0
	case "add":
		for ; n > 0; n-- {
			acc32 = hostAdd(acc32, n)
		}
	case "add64":
		for ; n > 0; n-- {
			acc64 = hostAdd64(acc64, int64(n))
		}
		return uint64(acc64)
	case "mix":
		for ; n > 0; n-- {
			acc64 = hostMix(acc64, float64(n), n)
		}
		return uint64(acc64)
	case "wide":
		for ; n > 0; n-- {
			acc64 = hostWide(n, n, n, n, acc64, acc64, acc64, acc64)
		}
		return uint64(acc64)
	case "read":
		for ; n > 0; n-- {
			acc32 += hostRead(mem, uint32(n&15)<<6, 64)
		}
	case "write":
		for ; n > 0; n-- {
			hostWrite(mem, uint32(n&15)<<6, 64, n)
		}
		acc32 = int32(binary.LittleEndian.Uint32(mem))
	case "mixed":
		for ; n > 0; n-- {
			hostWrite(mem, 1024, 64, n)
			var sum int32
			for i := range 64 {
				sum = sum*31 + int32(mem[1024+i])
			}
			acc32 = hostAdd(acc32, sum)
			acc32 ^= hostRead(mem, 1024, 64)
		}
	}
	return uint64(uint32(acc32))
}

// instance is the guest instantiated on one runtime with one host API.
type instance interface {
	// call calls export with n.
	call(export string, n uint64) uint64
	// caller is the fastest way the runtime offers to call export again and
	// again from one goroutine.
	caller(tb testing.TB, export string) func(n uint64) uint64
	close()
}

var setups = []struct {
	name string
	new  func(testing.TB) instance
}{
	{"wazy/typed", func(tb testing.TB) instance { return newWazy(tb, true) }},
	{"wazy/raw", func(tb testing.TB) instance { return newWazy(tb, false) }},
	{"wago/typed", func(tb testing.TB) instance { return newWago(tb, true) }},
	{"wago/raw", func(tb testing.TB) instance { return newWago(tb, false) }},
}

func TestHostCallsMatchTheReference(t *testing.T) {
	for _, s := range setups {
		for _, e := range exports {
			t.Run(s.name+"/"+e, func(t *testing.T) {
				in := s.new(t)
				defer in.close()
				want := reference(e, 100)
				if got := in.call(e, 100); got != want {
					t.Errorf("%s(100) = %#x, want %#x", e, got, want)
				}
				// Every export gives the same again, as write overwrites
				// what it wrote.
				if got := in.caller(t, e)(100); got != want {
					t.Errorf("%s(100) through caller = %#x, want %#x", e, got, want)
				}
			})
		}
	}
}

// BenchmarkHostCalls reports ns per host call: each op is one call of an
// export that makes loops host calls.
func BenchmarkHostCalls(b *testing.B) {
	for _, e := range exports {
		for _, s := range setups {
			b.Run(e+"/"+s.name, func(b *testing.B) {
				in := s.new(b)
				defer in.close()
				call := in.caller(b, e)
				// Warm up, so a tiering runtime times the code it settles on.
				for range 200 {
					call(loops)
				}
				for b.Loop() {
					call(loops)
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*loops), "ns/call")
			})
		}
	}
}

// BenchmarkGoToGuest times Go calling an export that returns its argument.
func BenchmarkGoToGuest(b *testing.B) {
	for _, s := range setups {
		if s.name == "wazy/raw" || s.name == "wago/raw" {
			continue // the host API does not change this direction
		}
		b.Run(s.name[:4], func(b *testing.B) {
			in := s.new(b)
			defer in.close()
			call := in.caller(b, "id")
			for i := range uint64(20000) {
				call(i)
			}
			for i := uint64(0); b.Loop(); i++ {
				if call(i) != i {
					b.Fatal("id")
				}
			}
		})
	}
}

type wazyInstance struct {
	ctx context.Context
	r   wazy.Runtime
	mod api.Module
	fns map[string]api.Function
}

func newWazy(tb testing.TB, typed bool) instance {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	env := r.NewHostModuleBuilder("env")
	const i32, i64, f64 = api.ValueTypeI32, api.ValueTypeI64, api.ValueTypeF64
	var nops int
	if typed {
		wazy.HostProc0(env.NewFunctionBuilder(), func(context.Context, api.Module) { nops++ }).Export("nop")
		wazy.HostFunc2(env.NewFunctionBuilder(), func(_ context.Context, _ api.Module, a, b int32) int32 {
			return hostAdd(a, b)
		}).Export("add")
		wazy.HostFunc2(env.NewFunctionBuilder(), func(_ context.Context, _ api.Module, a, b int64) int64 {
			return hostAdd64(a, b)
		}).Export("add64")
		wazy.HostFunc3(env.NewFunctionBuilder(), func(_ context.Context, _ api.Module, a int64, f float64, c int32) int64 {
			return hostMix(a, f, c)
		}).Export("mix")
		wazy.HostFunc8(env.NewFunctionBuilder(), func(_ context.Context, _ api.Module, a, b, c, d int32, e, f, g, h int64) int64 {
			return hostWide(a, b, c, d, e, f, g, h)
		}).Export("wide")
		wazy.HostFunc2(env.NewFunctionBuilder(), func(_ context.Context, m api.Module, ptr, n uint32) int32 {
			return hostRead(memOf(m), ptr, n)
		}).Export("read")
		wazy.HostProc3(env.NewFunctionBuilder(), func(_ context.Context, m api.Module, ptr, n uint32, seed int32) {
			hostWrite(memOf(m), ptr, n, seed)
		}).Export("write")
	} else {
		fn := func(f api.GoModuleFunc, params, results []api.ValueType) wazy.HostFunctionBuilder {
			return env.NewFunctionBuilder().WithGoModuleFunction(f, params, results)
		}
		fn(func(context.Context, api.Module, []uint64) { nops++ }, nil, nil).Export("nop")
		fn(func(_ context.Context, _ api.Module, s []uint64) {
			s[0] = uint64(uint32(hostAdd(int32(s[0]), int32(s[1]))))
		}, []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("add")
		fn(func(_ context.Context, _ api.Module, s []uint64) {
			s[0] = uint64(hostAdd64(int64(s[0]), int64(s[1])))
		}, []api.ValueType{i64, i64}, []api.ValueType{i64}).Export("add64")
		fn(func(_ context.Context, _ api.Module, s []uint64) {
			s[0] = uint64(hostMix(int64(s[0]), math.Float64frombits(s[1]), int32(s[2])))
		}, []api.ValueType{i64, f64, i32}, []api.ValueType{i64}).Export("mix")
		fn(func(_ context.Context, _ api.Module, s []uint64) {
			s[0] = uint64(hostWide(int32(s[0]), int32(s[1]), int32(s[2]), int32(s[3]),
				int64(s[4]), int64(s[5]), int64(s[6]), int64(s[7])))
		}, []api.ValueType{i32, i32, i32, i32, i64, i64, i64, i64}, []api.ValueType{i64}).Export("wide")
		fn(func(_ context.Context, m api.Module, s []uint64) {
			s[0] = uint64(uint32(hostRead(memOf(m), uint32(s[0]), uint32(s[1]))))
		}, []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("read")
		fn(func(_ context.Context, m api.Module, s []uint64) {
			hostWrite(memOf(m), uint32(s[0]), uint32(s[1]), int32(s[2]))
		}, []api.ValueType{i32, i32, i32}, nil).Export("write")
	}
	if _, err := env.Instantiate(ctx); err != nil {
		tb.Fatal(err)
	}
	mod, err := r.Instantiate(ctx, guest)
	if err != nil {
		tb.Fatal(err)
	}
	seed(memOf(mod))
	in := &wazyInstance{ctx: ctx, r: r, mod: mod, fns: map[string]api.Function{}}
	for _, e := range append([]string{"id"}, exports...) {
		in.fns[e] = mod.ExportedFunction(e)
	}
	return in
}

// memOf is m's whole memory, as the host functions index it directly.
func memOf(m api.Module) []byte {
	b, ok := m.Memory().Read(0, m.Memory().Size())
	if !ok {
		panic("memory")
	}
	return b
}

func (w *wazyInstance) call(export string, n uint64) uint64 {
	return w.caller(nil, export)(n)
}

func (w *wazyInstance) caller(_ testing.TB, export string) func(uint64) uint64 {
	fn, ctx := w.fns[export], w.ctx
	stack := make([]uint64, 1)
	wide := export == "add64" || export == "mix" || export == "wide"
	return func(n uint64) uint64 {
		stack[0] = n
		if err := fn.CallWithStack(ctx, stack); err != nil {
			panic(err)
		}
		if wide {
			return stack[0]
		}
		return uint64(uint32(stack[0]))
	}
}

func (w *wazyInstance) close() { w.r.Close(w.ctx) }

type wagoInstance struct {
	inst    *wago.Instance
	session *wago.PreparedSession
}

func newWago(tb testing.TB, typed bool) instance {
	compiled, err := wago.Compile(nil, guest)
	if err != nil {
		tb.Fatal(err)
	}
	imports := wago.NewImports()
	var nops int
	// wago has typed lanes for a few scalar signatures, these three among
	// them; the rest take a HostCall either way.
	if typed {
		imports.HostFunc("env", "nop", func() { nops++ })
		imports.HostFunc("env", "add", func(a, b int32) int32 { return hostAdd(a, b) })
		imports.HostFunc("env", "add64", func(a, b int64) int64 { return hostAdd64(a, b) })
	} else {
		imports.HostFunc("env", "nop", func(wago.HostCall) { nops++ })
		imports.HostFunc("env", "add", func(c wago.HostCall) {
			c.SetI32(0, hostAdd(c.I32(0), c.I32(1)))
		}).Params(wago.ValI32, wago.ValI32).Results(wago.ValI32)
		imports.HostFunc("env", "add64", func(c wago.HostCall) {
			c.SetI64(0, hostAdd64(c.I64(0), c.I64(1)))
		}).Params(wago.ValI64, wago.ValI64).Results(wago.ValI64)
	}
	imports.HostFunc("env", "mix", func(c wago.HostCall) {
		c.SetI64(0, hostMix(c.I64(0), c.F64(1), c.I32(2)))
	}).Params(wago.ValI64, wago.ValF64, wago.ValI32).Results(wago.ValI64)
	imports.HostFunc("env", "wide", func(c wago.HostCall) {
		c.SetI64(0, hostWide(c.I32(0), c.I32(1), c.I32(2), c.I32(3), c.I64(4), c.I64(5), c.I64(6), c.I64(7)))
	}).Params(wago.ValI32, wago.ValI32, wago.ValI32, wago.ValI32, wago.ValI64, wago.ValI64, wago.ValI64, wago.ValI64).
		Results(wago.ValI64)
	imports.HostFunc("env", "read", func(caller wago.Caller, c wago.HostCall) {
		c.SetI32(0, hostRead(caller.Memory(), uint32(c.I32(0)), uint32(c.I32(1))))
	}).Params(wago.ValI32, wago.ValI32).Results(wago.ValI32)
	imports.HostFunc("env", "write", func(caller wago.Caller, c wago.HostCall) {
		hostWrite(caller.Memory(), uint32(c.I32(0)), uint32(c.I32(1)), c.I32(2))
	}).Params(wago.ValI32, wago.ValI32, wago.ValI32)
	inst, err := wago.Instantiate(compiled, wago.InstantiateOptions{Imports: imports})
	if err != nil {
		tb.Fatal(err)
	}
	init := make([]byte, 2048)
	seed(init)
	if !inst.Write(0, init) {
		tb.Fatal("seeding memory")
	}
	return &wagoInstance{inst: inst}
}

func (w *wagoInstance) call(export string, n uint64) uint64 {
	out, err := w.inst.Invoke(export, n)
	if err != nil {
		panic(fmt.Errorf("%s: %w", export, err))
	}
	return result(export, out)
}

// caller holds a PreparedSession, wago's way to call one export repeatedly.
func (w *wagoInstance) caller(tb testing.TB, export string) func(uint64) uint64 {
	fn, err := w.inst.WasmFunc(export)
	if err != nil {
		tb.Fatal(err)
	}
	if w.session, err = fn.OpenSession(); err != nil {
		tb.Fatal(err)
	}
	s := w.session
	return func(n uint64) uint64 {
		out, err := s.Invoke1(n)
		if err != nil {
			panic(fmt.Errorf("%s: %w", export, err))
		}
		return result(export, out)
	}
}

func result(export string, out []uint64) uint64 {
	if export == "add64" || export == "mix" || export == "wide" {
		return out[0]
	}
	return uint64(uint32(out[0]))
}

func (w *wagoInstance) close() {
	if w.session != nil {
		w.session.Close()
	}
	w.inst.Close()
}

// singleImport is the add loop of a guest with no import but add: n calls
// of add through each runtime's fastest repeated-call path.
func singleImport(tb testing.TB, runtime string) (call func(n uint64) uint64, closeFn func()) {
	if runtime == "wazy" {
		ctx := context.Background()
		r := wazy.NewRuntime(ctx)
		env := r.NewHostModuleBuilder("env")
		wazy.HostFunc2(env.NewFunctionBuilder(), func(_ context.Context, _ api.Module, a, b int32) int32 {
			return hostAdd(a, b)
		}).Export("add")
		if _, err := env.Instantiate(ctx); err != nil {
			tb.Fatal(err)
		}
		mod, err := r.Instantiate(ctx, single)
		if err != nil {
			tb.Fatal(err)
		}
		in := &wazyInstance{ctx: ctx, r: r, mod: mod, fns: map[string]api.Function{"add": mod.ExportedFunction("add")}}
		return in.caller(tb, "add"), in.close
	}
	compiled, err := wago.Compile(nil, single)
	if err != nil {
		tb.Fatal(err)
	}
	imports := wago.NewImports()
	imports.HostFunc("env", "add", func(a, b int32) int32 { return hostAdd(a, b) })
	inst, err := wago.Instantiate(compiled, wago.InstantiateOptions{Imports: imports})
	if err != nil {
		tb.Fatal(err)
	}
	in := &wagoInstance{inst: inst}
	return in.caller(tb, "add"), in.close
}

func TestSingleImportMatchesTheReference(t *testing.T) {
	for _, rt := range []string{"wazy", "wago"} {
		call, closeFn := singleImport(t, rt)
		if got, want := call(100), reference("add", 100); got != want {
			t.Errorf("%s: add(100) = %#x, want %#x", rt, got, want)
		}
		closeFn()
	}
}

// BenchmarkSingleImport reports ns per host call for the guest with one
// import, wago's best case.
func BenchmarkSingleImport(b *testing.B) {
	for _, rt := range []string{"wazy", "wago"} {
		b.Run(rt, func(b *testing.B) {
			call, closeFn := singleImport(b, rt)
			defer closeFn()
			for range 200 {
				call(loops)
			}
			for b.Loop() {
				call(loops)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*loops), "ns/call")
		})
	}
}
