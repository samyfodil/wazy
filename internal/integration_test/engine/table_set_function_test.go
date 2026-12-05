package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

var (
	//go:embed testdata/table_set_function.wasm
	tableSetFunctionWasm []byte
	//go:embed testdata/table_set_function_other.wasm
	tableSetFunctionOtherWasm []byte
)

// TestTableSetFunction puts functions of another module, of a host module and of the table's own module into a
// table through api.Table.SetFunction, from outside any call and from a host function the guest called, and
// checks the guest calls what was put there, on each engine and with and without tiering.
func TestTableSetFunction(t *testing.T) {
	configs := map[string]wazy.RuntimeConfig{"interpreter": wazy.NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = wazy.NewRuntimeConfigCompiler().WithTiering(false)
		configs["tiered"] = wazy.NewRuntimeConfigCompiler().WithTiering(true)
	}
	for name, config := range configs {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r := wazy.NewRuntimeWithConfig(ctx, config.WithCoreFeatures(api.CoreFeaturesV3))
			defer r.Close(ctx)

			other, err := r.InstantiateWithConfig(ctx, tableSetFunctionOtherWasm, wazy.NewModuleConfig().WithName("other"))
			require.NoError(t, err)
			mul, neg := other.ExportedFunction("mul"), other.ExportedFunction("neg")

			var funcs api.Table
			var install api.Function
			_, err = r.NewHostModuleBuilder("host").
				NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
				if !funcs.SetFunction(uint32(stack[0]), install) {
					panic("SetFunction refused")
				}
			}), []api.ValueType{api.ValueTypeI32}, nil).Export("install").
				NewFunctionBuilder().WithGoFunction(api.GoFunc(func(_ context.Context, stack []uint64) {
				stack[0] = uint64(uint32(stack[0]) - uint32(stack[1]))
			}), []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}).Export("sub").
				Instantiate(ctx)
			require.NoError(t, err)

			mod, err := r.InstantiateWithConfig(ctx, tableSetFunctionWasm, wazy.NewModuleConfig().WithName("tables"))
			require.NoError(t, err)
			funcs = mod.ExportedTable("funcs")
			run, call, callTyped := mod.ExportedFunction("run"), mod.ExportedFunction("call"), mod.ExportedFunction("call_typed")
			sub := mod.ExportedFunction("sub") // the host's, re-exported

			callSlot := func(slot, a, b uint64) uint64 {
				res, err := call.Call(ctx, slot, a, b)
				require.NoError(t, err)
				return res[0]
			}

			t.Run("another module's function", func(t *testing.T) {
				require.True(t, funcs.SetFunction(0, mul))
				require.Equal(t, uint64(42), callSlot(0, 6, 7))
				require.Equal(t, "mul", funcs.Function(0).Definition().ExportNames()[0])
			})

			t.Run("a host function", func(t *testing.T) {
				require.True(t, funcs.SetFunction(1, sub))
				require.Equal(t, uint64(5), callSlot(1, 12, 7))
			})

			t.Run("from a host function the guest called", func(t *testing.T) {
				install = mul
				res, err := run.Call(ctx, 2, 3, 4)
				require.NoError(t, err)
				require.Equal(t, uint64(12), res[0])
				install = sub
				res, err = run.Call(ctx, 2, 3, 4)
				require.NoError(t, err)
				require.Equal(t, uint64(0xffffffff), res[0])
			})

			t.Run("what Function returned", func(t *testing.T) {
				require.True(t, funcs.SetFunction(2, funcs.Function(1)))
				require.Equal(t, uint64(1), callSlot(2, 3, 2))
			})

			t.Run("a function of another type traps where it is called", func(t *testing.T) {
				require.True(t, funcs.SetFunction(0, neg))
				_, err := call.Call(ctx, 0, 1, 2)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeIndirectCallTypeMismatch)
			})

			t.Run("a typed table takes only its type", func(t *testing.T) {
				typed := mod.ExportedTable("typed")
				require.False(t, typed.SetFunction(0, neg))
				require.True(t, typed.SetFunction(0, mul))
				res, err := callTyped.Call(ctx, 5, 5)
				require.NoError(t, err)
				require.Equal(t, uint64(25), res[0])
				require.Equal(t, "mul", typed.Function(0).Definition().ExportNames()[0])
			})

			t.Run("a nofunc table takes no function", func(t *testing.T) {
				none := mod.ExportedTable("none")
				require.False(t, none.SetFunction(0, neg))
				require.Nil(t, none.Function(0))
				_, err := mod.ExportedFunction("call_none").Call(ctx, 1, 2)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeNullReference)
				require.True(t, none.SetFunction(0, nil))
			})

			t.Run("nil clears", func(t *testing.T) {
				require.True(t, funcs.SetFunction(0, nil))
				require.Nil(t, funcs.Function(0))
				_, err := call.Call(ctx, 0, 1, 2)
				require.Error(t, err)
			})

			t.Run("refused", func(t *testing.T) {
				require.False(t, funcs.SetFunction(3, mul))                        // out of range
				require.False(t, mod.ExportedTable("externs").SetFunction(0, mul)) // not a function table
				r2 := wazy.NewRuntimeWithConfig(ctx, config)
				defer r2.Close(ctx)
				other2, err := r2.Instantiate(ctx, tableSetFunctionOtherWasm)
				require.NoError(t, err)
				require.False(t, funcs.SetFunction(0, other2.ExportedFunction("mul"))) // another runtime's
			})
		})
	}
}
