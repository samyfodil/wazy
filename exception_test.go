package wazy

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// thrower is the host module "env" of the exception tests: tags e and f, each carrying an i32, and
// throw(kind, v), which throws e(v) for kind 0, f(v) for kind 1, returns for kind 2, and throws again
// the exception in again for kind 3.
type thrower struct {
	e, f   api.Tag
	thrown api.Exception
	again  api.Exception
}

func (h *thrower) instantiate(ctx context.Context, t *testing.T, r Runtime) {
	mod, err := r.NewHostModuleBuilder("env").
		NewFunctionBuilder().
		WithGoFunction(api.GoFunc(func(_ context.Context, stack []uint64) {
			var tag api.Tag
			switch uint32(stack[0]) {
			case 0:
				tag = h.e
			case 1:
				tag = h.f
			case 2:
				return
			default:
				panic(h.again)
			}
			exn, err := NewException(tag, uint64(uint32(stack[1])))
			if err != nil {
				panic(err)
			}
			h.thrown = exn
			panic(exn)
		}), []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, nil).
		Export("throw").
		ExportTag("e", api.ValueTypeI32).
		ExportTag("f", api.ValueTypeI32).
		Instantiate(ctx)
	require.NoError(t, err)
	h.e, h.f = mod.ExportedTag("e"), mod.ExportedTag("f")
	require.NotNil(t, h.e)
	require.NotNil(t, h.f)
}

// exceptionGuest imports env's throw and tags and exports:
//
//	catch(k, v)     calls throw(k, v) in a try_table catching e: 1000+v if caught, -1 if throw returned
//	catch_all(k, v) the same with catch_all: 7 if anything was caught
//	rethrow(k, v)   catches e by reference and throws the reference again
//	outer(k, v)     catch, with the call to throw made by another function: 2000+v if caught
//	throw_e(v)      throws e(v) from wasm
//	own             a tag of its own, carrying an i32
func exceptionGuest() []byte {
	i32 := wasm.ValueTypeI32
	var (
		body = func(b ...byte) wasm.Code { return wasm.Code{Body: b} }
		call = []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeCall, 0}
		cat  = func(pre []byte, rest ...byte) []byte {
			return append(append(append([]byte{}, pre...), call...), rest...)
		}
	)
	m := &wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: []wasm.ValueType{i32, i32}},                                 // 0: throw, rethrow, inner
			{Params: []wasm.ValueType{i32}},                                      // 1: the tags, throw_e
			{Params: []wasm.ValueType{i32, i32}, Results: []wasm.ValueType{i32}}, // 2: catch, catch_all, outer
			{Results: []wasm.ValueType{i32, wasm.ValueTypeExnref}},               // 3: catch_ref's block
		},
		ImportSection: []wasm.Import{
			{Type: wasm.ExternTypeFunc, Module: "env", Name: "throw", DescFunc: 0},
			{Type: wasm.ExternTypeTag, Module: "env", Name: "e", DescTag: 1},
			{Type: wasm.ExternTypeTag, Module: "env", Name: "f", DescTag: 1},
		},
		FunctionSection: []wasm.Index{2, 2, 0, 0, 2, 1},
		TagSection:      []wasm.Tag{{Type: 1}},
		CodeSection: []wasm.Code{
			// catch: block (result i32) try_table (catch e 0) call end i32.const -1 return end 1000 add
			body(cat([]byte{wasm.OpcodeBlock, 0x7f, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 0, 0},
				wasm.OpcodeEnd, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeReturn, wasm.OpcodeEnd,
				wasm.OpcodeI32Const, 0xe8, 0x07, wasm.OpcodeI32Add, wasm.OpcodeEnd)...),
			// catch_all: block try_table (catch_all 0) call end i32.const -1 return end i32.const 7
			body(cat([]byte{wasm.OpcodeBlock, 0x40, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatchAll, 0},
				wasm.OpcodeEnd, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeReturn, wasm.OpcodeEnd,
				wasm.OpcodeI32Const, 7, wasm.OpcodeEnd)...),
			// rethrow: block (type 3) try_table (catch_ref e 0) call end return end throw_ref
			body(cat([]byte{wasm.OpcodeBlock, 3, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatchRef, 0, 0},
				wasm.OpcodeEnd, wasm.OpcodeReturn, wasm.OpcodeEnd, wasm.OpcodeThrowRef, wasm.OpcodeEnd)...),
			// inner: call
			body(append(append([]byte{}, call...), wasm.OpcodeEnd)...),
			// outer: catch, calling inner
			body(wasm.OpcodeBlock, 0x7f, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 0, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeCall, 4,
				wasm.OpcodeEnd, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeReturn, wasm.OpcodeEnd,
				wasm.OpcodeI32Const, 0xd0, 0x0f, wasm.OpcodeI32Add, wasm.OpcodeEnd),
			// throw_e
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeThrow, 0, wasm.OpcodeEnd),
		},
		ExportSection: []wasm.Export{
			{Name: "catch", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "catch_all", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "rethrow", Type: wasm.ExternTypeFunc, Index: 3},
			{Name: "outer", Type: wasm.ExternTypeFunc, Index: 5},
			{Name: "throw_e", Type: wasm.ExternTypeFunc, Index: 6},
			{Name: "own", Type: wasm.ExternTypeTag, Index: 2},
		},
	}
	return binaryencoding.EncodeModule(m)
}

// escaped is the exception err carries, which must be there.
func escaped(t *testing.T, err error) api.Exception {
	t.Helper()
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "uncaught exception"), err.Error())
	var exn api.Exception
	require.True(t, errors.As(err, &exn), err.Error())
	return exn
}

func TestHostThrownExceptions(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			var h thrower
			h.instantiate(ctx, t, r)
			mod, err := r.Instantiate(ctx, exceptionGuest())
			require.NoError(t, err)
			call := func(fn string, params ...uint64) ([]uint64, error) {
				return mod.ExportedFunction(fn).Call(ctx, params...)
			}

			res, err := call("catch", 0, 5)
			require.NoError(t, err)
			require.Equal(t, uint32(1005), uint32(res[0]))

			res, err = call("catch", 2, 5)
			require.NoError(t, err)
			require.Equal(t, ^uint32(0), uint32(res[0]))

			// f is not e: the try_table lets it through, and the call returns what the host threw.
			_, err = call("catch", 1, 6)
			exn := escaped(t, err)
			require.True(t, exn == h.thrown)
			require.True(t, exn.Tag() == h.f)
			require.Equal(t, []uint64{6}, exn.Params())

			for _, k := range []uint64{0, 1} {
				res, err = call("catch_all", k, 5)
				require.NoError(t, err)
				require.Equal(t, uint32(7), uint32(res[0]))
			}

			res, err = call("outer", 0, 3)
			require.NoError(t, err)
			require.Equal(t, uint32(2003), uint32(res[0]))

			// Caught by reference and thrown again, it is still the exception the host threw.
			_, err = call("rethrow", 0, 9)
			require.True(t, escaped(t, err) == h.thrown)

			// An exception wasm threw is the same exception each time it escapes, and the host can throw it.
			_, err = call("throw_e", 4)
			exn = escaped(t, err)
			require.True(t, exn.Tag() == h.e)
			require.Equal(t, []uint64{4}, exn.Params())
			h.again = exn
			res, err = call("catch", 3, 0)
			require.NoError(t, err)
			require.Equal(t, uint32(1004), uint32(res[0]))
			_, err = call("rethrow", 3, 0)
			require.True(t, escaped(t, err) == exn)

			own := mod.ExportedTag("own")
			require.NotNil(t, own)
			require.True(t, own != h.e)
			require.Equal(t, []api.ValueType{api.ValueTypeI32}, own.ParamTypes())
			require.Nil(t, mod.ExportedTag("catch"))
			require.Nil(t, mod.ExportedTag("missing"))
		})
	}
}

// TestHostThrownExceptionUncatchable throws where no module has a try_table, which the compiler calls host
// functions without recovering for.
func TestHostThrownExceptionUncatchable(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			var h thrower
			h.instantiate(ctx, t, r)
			mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(&wasm.Module{
				TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32}}},
				ImportSection:   []wasm.Import{{Type: wasm.ExternTypeFunc, Module: "env", Name: "throw", DescFunc: 0}},
				FunctionSection: []wasm.Index{0},
				CodeSection: []wasm.Code{{Body: []byte{
					wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeCall, 0, wasm.OpcodeEnd,
				}}},
				ExportSection: []wasm.Export{{Name: "call", Type: wasm.ExternTypeFunc, Index: 1}},
			}))
			require.NoError(t, err)
			for range 2 {
				_, err = mod.ExportedFunction("call").Call(ctx, 0, 8)
				exn := escaped(t, err)
				require.True(t, exn == h.thrown)
				require.Equal(t, []uint64{8}, exn.Params())
			}
		})
	}
}

func TestNewException(t *testing.T) {
	ctx := context.Background()
	r := NewRuntimeWithConfig(ctx, NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV3))
	defer r.Close(ctx)
	var h thrower
	h.instantiate(ctx, t, r)

	_, err := NewException(nil)
	require.Error(t, err)
	_, err = NewException(h.e)
	require.EqualError(t, err, "tag takes 1 values, not 0")

	params := []uint64{1}
	exn, err := NewException(h.e, params...)
	require.NoError(t, err)
	params[0] = 2
	require.Equal(t, []uint64{1}, exn.Params())
	require.True(t, exn.Tag() == h.e)
}

// TestExceptionV128Params throws a tag carrying a v128 and an i64, which take three words, from wasm and from
// the host.
func TestExceptionV128Params(t *testing.T) {
	const lo, hi, n = 0x1111111111111111, 0x2222222222222222, 7
	ctx := context.Background()
	v128 := []byte{wasm.OpcodeVecPrefix, wasm.OpcodeVecV128Const}
	v128 = binary.LittleEndian.AppendUint64(v128, lo)
	v128 = binary.LittleEndian.AppendUint64(v128, hi)
	// block (type 1) try_table (catch $t 0) <throw> end unreachable end
	// local.set 0 i64x2.extract_lane 1 local.get 0 i64.add
	catch := func(throw ...byte) []byte {
		b := []byte{wasm.OpcodeBlock, 1, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 0, 0}
		b = append(b, throw...)
		return append(b, wasm.OpcodeEnd, wasm.OpcodeUnreachable, wasm.OpcodeEnd,
			wasm.OpcodeLocalSet, 0, wasm.OpcodeVecPrefix, wasm.OpcodeVecI64x2ExtractLane, 1,
			wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Add, wasm.OpcodeEnd)
	}
	throw := append(append([]byte{}, v128...), wasm.OpcodeI64Const, n, wasm.OpcodeThrow, 0)
	local := []wasm.ValueType{wasm.ValueTypeI64}
	bin := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: []wasm.ValueType{wasm.ValueTypeV128, wasm.ValueTypeI64}},  // 0: $t
			{Results: []wasm.ValueType{wasm.ValueTypeV128, wasm.ValueTypeI64}}, // 1: the catch block
			{Results: []wasm.ValueType{wasm.ValueTypeI64}},                     // 2: wasm, host
			{}, // 3: env.throw, escape
		},
		ImportSection:   []wasm.Import{{Type: wasm.ExternTypeFunc, Module: "env", Name: "throw", DescFunc: 3}},
		TagSection:      []wasm.Tag{{Type: 0}},
		FunctionSection: []wasm.Index{2, 2, 3},
		CodeSection: []wasm.Code{
			{LocalTypes: local, Body: catch(throw...)},
			{LocalTypes: local, Body: catch(wasm.OpcodeCall, 0)},
			{Body: append(throw, wasm.OpcodeEnd)},
		},
		ExportSection: []wasm.Export{
			{Name: "wasm", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "host", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "escape", Type: wasm.ExternTypeFunc, Index: 3},
			{Name: "t", Type: wasm.ExternTypeTag, Index: 0},
		},
	})
	for name, cfg := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			var tag api.Tag
			_, err := r.NewHostModuleBuilder("env").NewFunctionBuilder().
				WithGoFunction(api.GoFunc(func(context.Context, []uint64) {
					exn, err := NewException(tag, lo, hi, n)
					if err != nil {
						panic(err)
					}
					panic(exn)
				}), nil, nil).Export("throw").Instantiate(ctx)
			require.NoError(t, err)
			mod, err := r.Instantiate(ctx, bin)
			require.NoError(t, err)
			tag = mod.ExportedTag("t")
			require.Equal(t, []api.ValueType{api.ValueType(wasm.ValueTypeV128), api.ValueTypeI64}, tag.ParamTypes())

			for _, fn := range []string{"wasm", "host"} {
				res, err := mod.ExportedFunction(fn).Call(ctx)
				require.NoError(t, err, fn)
				require.Equal(t, uint64(hi+n), res[0], fn)
			}
			_, err = mod.ExportedFunction("escape").Call(ctx)
			exn := escaped(t, err)
			require.True(t, exn.Tag() == tag)
			require.Equal(t, []uint64{lo, hi, n}, exn.Params())
		})
	}
}

// TestEscapedExceptionKeepsItsPayload lets an exception carrying an exnref escape, collects, and has the host
// throw it again: the exnref it carries must still name the exception it named.
func TestEscapedExceptionKeepsItsPayload(t *testing.T) {
	ctx := context.Background()
	exnref := wasm.ValueTypeExnref
	blockExnref := exnref.Kind()
	bin := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{
			{},                                 // 0: $inner, env.throw, wrap
			{Params: []wasm.ValueType{exnref}}, // 1: $outer
			{Params: []wasm.ValueType{wasm.ValueTypeI32}},  // 2: churn
			{Results: []wasm.ValueType{wasm.ValueTypeI32}}, // 3: unwrap
		},
		ImportSection:   []wasm.Import{{Type: wasm.ExternTypeFunc, Module: "env", Name: "throw", DescFunc: 0}},
		TagSection:      []wasm.Tag{{Type: 0}, {Type: 1}},
		FunctionSection: []wasm.Index{0, 2, 3},
		CodeSection: []wasm.Code{
			// wrap: block (result exnref) try_table (catch_ref $inner 0) throw $inner end unreachable end throw $outer
			{Body: []byte{
				wasm.OpcodeBlock, blockExnref, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatchRef, 0, 0,
				wasm.OpcodeThrow, 0, wasm.OpcodeEnd, wasm.OpcodeUnreachable, wasm.OpcodeEnd,
				wasm.OpcodeThrow, 1, wasm.OpcodeEnd,
			}},
			// churn(n): n exnrefs made and dropped, enough to collect
			{Body: []byte{
				wasm.OpcodeLoop, 0x40,
				wasm.OpcodeBlock, blockExnref, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatchAllRef, 0,
				wasm.OpcodeThrow, 0, wasm.OpcodeEnd, wasm.OpcodeUnreachable, wasm.OpcodeEnd, wasm.OpcodeDrop,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Sub, wasm.OpcodeLocalTee, 0,
				wasm.OpcodeBrIf, 0, wasm.OpcodeEnd, wasm.OpcodeEnd,
			}},
			// unwrap: catch $outer from env.throw, then throw_ref its exnref inside a try_table catching $inner:
			// 1 if that catches it
			{LocalTypes: []wasm.ValueType{exnref}, Body: []byte{
				wasm.OpcodeBlock, blockExnref, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 1, 0,
				wasm.OpcodeCall, 0, wasm.OpcodeEnd, wasm.OpcodeUnreachable, wasm.OpcodeEnd, wasm.OpcodeLocalSet, 0,
				wasm.OpcodeBlock, 0x40, wasm.OpcodeTryTable, 0x40, 1, wasm.CatchKindCatch, 0, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeThrowRef, wasm.OpcodeEnd, wasm.OpcodeI32Const, 0, wasm.OpcodeReturn,
				wasm.OpcodeEnd, wasm.OpcodeI32Const, 1, wasm.OpcodeEnd,
			}},
		},
		ExportSection: []wasm.Export{
			{Name: "wrap", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "churn", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "unwrap", Type: wasm.ExternTypeFunc, Index: 3},
		},
	})
	for name, cfg := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			var again api.Exception
			_, err := r.NewHostModuleBuilder("env").NewFunctionBuilder().
				WithGoFunction(api.GoFunc(func(context.Context, []uint64) { panic(again) }), nil, nil).
				Export("throw").Instantiate(ctx)
			require.NoError(t, err)
			mod, err := r.Instantiate(ctx, bin)
			require.NoError(t, err)

			_, err = mod.ExportedFunction("wrap").Call(ctx)
			again = escaped(t, err)
			live := mod.(*wasm.ModuleInstance).GCLiveObjects()
			_, err = mod.ExportedFunction("churn").Call(ctx, 5000)
			require.NoError(t, err)
			require.True(t, mod.(*wasm.ModuleInstance).GCLiveObjects() < live+5000, "nothing was collected")
			res, err := mod.ExportedFunction("unwrap").Call(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(1), res[0])
		})
	}
}
