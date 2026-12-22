package wazy

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestLegacyExceptions runs what the legacy exception-handling suite leaves out: a try with params, a tag
// of two values rethrown, a delegate past a catch_all into a try_table, and branches out of loops, bodies
// and handlers past the blocks a try becomes.
func TestLegacyExceptions(t *testing.T) {
	i32, i64 := wasm.ValueTypeI32, wasm.ValueTypeI64
	bin := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Results: []wasm.ValueType{i32}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}},
			{Params: []wasm.ValueType{i32, i64}},
			{Params: []wasm.ValueType{i32}},
		},
		TagSection:      []wasm.Tag{{Type: 3}, {Type: 2}}, // $e (i32), $pair (i32 i64)
		FunctionSection: []wasm.Index{1, 1, 0, 1, 1, 0, 0},
		CodeSection: []wasm.Code{
			// local.get 0 try (param i32) (result i32) i32.const 1 i32.add throw $e catch $e i32.const 10 i32.mul end
			{Body: []byte{
				wasm.OpcodeLocalGet, 0, wasm.OpcodeLegacyTry, 1,
				wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add, wasm.OpcodeThrow, 0,
				wasm.OpcodeLegacyCatch, 0, wasm.OpcodeI32Const, 10, wasm.OpcodeI32Mul,
				wasm.OpcodeEnd, wasm.OpcodeEnd,
			}},
			// try (result i32)
			//   try (result i32) local.get 0 i64.const 7 throw $pair catch $pair drop drop rethrow 0 catch_all i32.const -1 end
			// catch $pair i32.wrap_i64 i32.add end
			{Body: []byte{
				wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeLegacyTry, 0x7f,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const, 7, wasm.OpcodeThrow, 1,
				wasm.OpcodeLegacyCatch, 1, wasm.OpcodeDrop, wasm.OpcodeDrop, wasm.OpcodeLegacyRethrow, 0,
				wasm.OpcodeLegacyCatchAll, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeEnd,
				wasm.OpcodeLegacyCatch, 1, wasm.OpcodeI32WrapI64, wasm.OpcodeI32Add, wasm.OpcodeEnd,
				wasm.OpcodeEnd,
			}},
			// block (result i32) try_table (result i32) (catch $e 0)
			//   try (result i32) try (result i32) i32.const 42 throw $e delegate 1 catch_all i32.const -1 end
			// end end
			{Body: []byte{
				wasm.OpcodeBlock, 0x7f, wasm.OpcodeTryTable, 0x7f, 1, wasm.CatchKindCatch, 0, 0,
				wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeI32Const, 42, wasm.OpcodeThrow, 0,
				wasm.OpcodeLegacyDelegate, 1, wasm.OpcodeLegacyCatchAll, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeEnd,
				wasm.OpcodeEnd, wasm.OpcodeEnd, wasm.OpcodeEnd,
			}},
			// block (result i32) try (result i32)
			//   loop local.get 0 i32.const 1 i32.sub local.tee 0 br_if 0 end i32.const 5 throw $e
			// catch $e i32.const 100 i32.add i32.const 0 br_table 1 1
			// catch_all i32.const -1 end end
			{Body: []byte{
				wasm.OpcodeBlock, 0x7f, wasm.OpcodeLegacyTry, 0x7f,
				wasm.OpcodeLoop, 0x40, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Sub,
				wasm.OpcodeLocalTee, 0, wasm.OpcodeBrIf, 0, wasm.OpcodeEnd,
				wasm.OpcodeI32Const, 5, wasm.OpcodeThrow, 0,
				wasm.OpcodeLegacyCatch, 0, wasm.OpcodeI32Const, 0xe4, 0, wasm.OpcodeI32Add,
				wasm.OpcodeI32Const, 0, wasm.OpcodeBrTable, 1, 1, 1,
				wasm.OpcodeLegacyCatchAll, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeEnd, wasm.OpcodeEnd, wasm.OpcodeEnd,
			}},
			// try (result i32) i32.const 3 local.get 0 br_if 0 drop i32.const 9 throw $e catch $e end
			{Body: []byte{
				wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeI32Const, 3, wasm.OpcodeLocalGet, 0, wasm.OpcodeBrIf, 0,
				wasm.OpcodeDrop, wasm.OpcodeI32Const, 9, wasm.OpcodeThrow, 0, wasm.OpcodeLegacyCatch, 0,
				wasm.OpcodeEnd, wasm.OpcodeEnd,
			}},
			// try (result i32) try (result i32) try (result i32)
			//   try (result i32) i32.const 0 throw $e delegate 0
			// end catch_all i32.const 2 end catch_all i32.const 1 end
			legacyDelegateThrough(0),
			// The same, delegating past the clauseless try and the catch_all around it.
			legacyDelegateThrough(2),
		},
		ExportSection: []wasm.Export{
			{Name: "params", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "pair", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "past_catch_all", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "branches", Type: wasm.ExternTypeFunc, Index: 3},
			{Name: "br_try", Type: wasm.ExternTypeFunc, Index: 4},
			{Name: "to_clauseless", Type: wasm.ExternTypeFunc, Index: 5},
			{Name: "past_handler", Type: wasm.ExternTypeFunc, Index: 6},
		},
	})
	ctx := context.Background()
	for name, cfg := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, cfg)
			defer r.Close(ctx)
			mod, err := r.Instantiate(ctx, bin)
			require.NoError(t, err)
			for _, tc := range []struct {
				name     string
				arg, out uint64
			}{
				{"params", 4, 50},
				{"pair", 5, 12},
				{"past_catch_all", 0, 42},
				{"branches", 3, 105},
				{"br_try", 1, 3},
				{"br_try", 0, 9},
				{"to_clauseless", 0, 2},
				{"past_handler", 0, 1},
			} {
				f := mod.ExportedFunction(tc.name)
				var args []uint64
				if len(f.Definition().ParamTypes()) > 0 {
					args = []uint64{tc.arg}
				}
				out, err := f.Call(ctx, args...)
				require.NoError(t, err, tc.name)
				require.Equal(t, []uint64{tc.out}, out, tc.name)
			}
		})
	}
}

// legacyDelegateThrough returns a body whose innermost try throws and delegates to label l: 0 is a try
// without clauses, inside one whose catch_all returns 2, inside one whose catch_all returns 1.
func legacyDelegateThrough(l byte) wasm.Code {
	return wasm.Code{Body: []byte{
		wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeLegacyTry, 0x7f,
		wasm.OpcodeLegacyTry, 0x7f, wasm.OpcodeI32Const, 0, wasm.OpcodeThrow, 0, wasm.OpcodeLegacyDelegate, l,
		wasm.OpcodeEnd,
		wasm.OpcodeLegacyCatchAll, wasm.OpcodeI32Const, 2, wasm.OpcodeEnd,
		wasm.OpcodeLegacyCatchAll, wasm.OpcodeI32Const, 1, wasm.OpcodeEnd,
		wasm.OpcodeEnd,
	}}
}
