package native_test

import (
	"context"
	"os"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestModuleContextAfterCallE2E reads a module's own global and memory after each kind of call that can come
// back from another module's function, which runs with that module's context: an import called through a
// table, a function that return_calls out (directly, through a table or a reference), and a call a throw
// from the other module resumes at, which then also uses the execution context. Module b's global and
// memory hold other values than a's, so a context left as b's shows in the result. It also calls a
// function that takes the context registers for values of its own, which must give them back, and
// calls functions that catch a throw and then return_call out of the module.
func TestModuleContextAfterCallE2E(t *testing.T) {
	i32 := wasm.ValueTypeI32
	mutI32 := func(v int32) wasm.Global {
		return wasm.Global{Type: wasm.GlobalType{ValType: i32, Mutable: true}, Init: wasm.NewConstantExpressionFromI32(v)}
	}
	types := []wasm.FunctionType{{Results: []wasm.ValueType{i32}}, {}}
	// pressureThrow keeps more values live than there are registers to spare, so the context registers
	// hold others before it throws.
	var pressureThrow []byte
	for k := byte(0); k < 28; k++ {
		pressureThrow = append(pressureThrow, wasm.OpcodeI32Const, 0, wasm.OpcodeI64Load, 0, 4*k)
	}
	for k := 0; k < 27; k++ {
		pressureThrow = append(pressureThrow, wasm.OpcodeI64Add)
	}
	pressure := append(pressureThrow[:len(pressureThrow):len(pressureThrow)], wasm.OpcodeI32WrapI64, wasm.OpcodeEnd)
	pressureThrow = append(pressureThrow, wasm.OpcodeI32WrapI64, wasm.OpcodeGlobalSet, 1, wasm.OpcodeThrow, 0, wasm.OpcodeEnd)
	b := &wasm.Module{
		TypeSection:     types,
		FunctionSection: []wasm.Index{0, 0, 0},
		GlobalSection:   []wasm.Global{mutI32(1000), mutI32(0)},
		MemorySection:   []wasm.Memory{{Min: 1}},
		DataSection:     []wasm.DataSegment{{OffsetExpression: wasm.NewConstantExpressionFromI32(0), Init: []byte{0x40, 0, 0, 0}}},
		TagSection:      []wasm.Tag{{Type: 1}},
		CodeSection: []wasm.Code{
			{Body: []byte{wasm.OpcodeGlobalGet, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeThrow, 0, wasm.OpcodeEnd}},
			{Body: pressureThrow},
		},
		ExportSection: []wasm.Export{
			{Name: "get", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "throws", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "pressure_throws", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "tag", Type: wasm.ExternTypeTag, Index: 0},
		},
		NameSection: &wasm.NameSection{ModuleName: "b"},
	}

	// ownState adds a's global (7) and the word at 0 of its memory (5) to the value on the stack.
	ownState := []byte{
		wasm.OpcodeGlobalGet, 0, wasm.OpcodeI32Add,
		wasm.OpcodeI32Const, 0, wasm.OpcodeI32Load, 2, 0, wasm.OpcodeI32Add,
	}
	then := func(body ...byte) []byte { return append(append(body, ownState...), wasm.OpcodeEnd) }
	catching := func(call ...byte) []byte {
		body := []byte{
			wasm.OpcodeBlock, 0x40,
			wasm.OpcodeTryTable, 0x40, 1, 0x00, 0, 0, // catch tag 0, to the block
		}
		body = append(body, call...)
		body = append(body, wasm.OpcodeDrop, wasm.OpcodeEnd, wasm.OpcodeEnd)
		// memory.grow passes the execution context to Go.
		body = append(body, wasm.OpcodeI32Const, 0, wasm.OpcodeMemoryGrow, 0, wasm.OpcodeDrop, wasm.OpcodeI32Const, 0)
		return then(body...)
	}
	// catchThenTail catches what call throws and then return_calls out of the module, which must leave with
	// the callee's module context even though the catch makes the function save every callee-saved register.
	catchThenTail := func(call byte, tail ...byte) []byte {
		body := []byte{
			wasm.OpcodeBlock, 0x40,
			wasm.OpcodeTryTable, 0x40, 1, 0x00, 0, 0,
			wasm.OpcodeCall, call, wasm.OpcodeDrop,
			wasm.OpcodeEnd, wasm.OpcodeEnd,
		}
		return append(append(body, tail...), wasm.OpcodeEnd)
	}
	a := &wasm.Module{
		TypeSection: types,
		ImportSection: []wasm.Import{
			{Module: "b", Name: "get", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "b", Name: "throws", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "b", Name: "pressure_throws", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "b", Name: "tag", Type: wasm.ExternTypeTag, DescTag: 1},
		},
		ImportFunctionCount: 3,
		ImportTagCount:      1,
		FunctionSection:     []wasm.Index{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		GlobalSection:       []wasm.Global{mutI32(7)},
		MemorySection:       []wasm.Memory{{Min: 1}},
		DataSection:         []wasm.DataSegment{{OffsetExpression: wasm.NewConstantExpressionFromI32(0), Init: []byte{5, 0, 0, 0}}},
		TableSection:        []wasm.Table{{Type: wasm.RefTypeFuncref, Min: 1}},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.NewConstantExpressionFromI32(0), Type: wasm.RefTypeFuncref, Mode: wasm.ElementModeActive,
			Init: []wasm.Index{0},
		}},
		CodeSection: []wasm.Code{
			// 3: return_calls the import.
			{Body: []byte{wasm.OpcodeTailCallReturnCall, 0, wasm.OpcodeEnd}},
			// 4: return_calls it through the table.
			{Body: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeTailCallReturnCallIndirect, 0, 0, wasm.OpcodeEnd}},
			// 5: return_calls it through a reference.
			{Body: []byte{wasm.OpcodeRefFunc, 0, wasm.OpcodeReturnCallRef, 0, wasm.OpcodeEnd}},
			// 6: return_calls 3, which leaves.
			{Body: []byte{wasm.OpcodeTailCallReturnCall, 3, wasm.OpcodeEnd}},
			// 7: calls the import that throws.
			{Body: []byte{wasm.OpcodeCall, 1, wasm.OpcodeEnd}},
			{Body: then(wasm.OpcodeCall, 3)},
			{Body: then(wasm.OpcodeCall, 4)},
			{Body: then(wasm.OpcodeCall, 5)},
			{Body: then(wasm.OpcodeCall, 6)},
			{Body: then(wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 0, 0)},
			{Body: catching(wasm.OpcodeCall, 7)},
			{Body: catching(wasm.OpcodeCall, 1)},
			{Body: catching(wasm.OpcodeCall, 2)},
			// 16: makes no call, so it can take the context registers for its values.
			{Body: pressure},
			{Body: then(
				wasm.OpcodeCall, 16, wasm.OpcodeDrop,
				wasm.OpcodeI32Const, 0, wasm.OpcodeMemoryGrow, 0, wasm.OpcodeDrop, wasm.OpcodeI32Const, 0,
			)},
			// 18: catches a throw, then return_calls the import.
			{Body: catchThenTail(1, wasm.OpcodeTailCallReturnCall, 0)},
			// 19: calls the import that does not throw, then return_calls it through the table.
			{Body: catchThenTail(0, wasm.OpcodeI32Const, 0, wasm.OpcodeTailCallReturnCallIndirect, 0, 0)},
			// 20: catches a throw, then return_calls the import through a reference.
			{Body: catchThenTail(1, wasm.OpcodeRefFunc, 0, wasm.OpcodeReturnCallRef, 0)},
			{Body: then(wasm.OpcodeCall, 18)},
		},
		ExportSection: []wasm.Export{
			{Name: "tail_import", Type: wasm.ExternTypeFunc, Index: 8},
			{Name: "tail_table", Type: wasm.ExternTypeFunc, Index: 9},
			{Name: "tail_ref", Type: wasm.ExternTypeFunc, Index: 10},
			{Name: "tail_chain", Type: wasm.ExternTypeFunc, Index: 11},
			{Name: "table", Type: wasm.ExternTypeFunc, Index: 12},
			{Name: "catch_local", Type: wasm.ExternTypeFunc, Index: 13},
			{Name: "catch_import", Type: wasm.ExternTypeFunc, Index: 14},
			{Name: "catch_pressure", Type: wasm.ExternTypeFunc, Index: 15},
			{Name: "pressure", Type: wasm.ExternTypeFunc, Index: 17},
			{Name: "catch_tail_import", Type: wasm.ExternTypeFunc, Index: 18},
			{Name: "catch_tail_table", Type: wasm.ExternTypeFunc, Index: 19},
			{Name: "catch_tail_ref", Type: wasm.ExternTypeFunc, Index: 20},
			{Name: "catch_tail_then", Type: wasm.ExternTypeFunc, Index: 21},
		},
	}
	exp := map[string]uint64{
		"tail_import": 1012, "tail_table": 1012, "tail_ref": 1012, "tail_chain": 1012, "table": 1012,
		"catch_local": 12, "catch_import": 12, "catch_pressure": 12, "pressure": 12,
		"catch_tail_import": 1000, "catch_tail_table": 1000, "catch_tail_ref": 1000, "catch_tail_then": 1012,
	}

	ctx := context.Background()
	for name, want := range exp {
		t.Run(name, func(t *testing.T) {
			for _, cfg := range []wazy.RuntimeConfig{wazy.NewRuntimeConfigCompiler(), wazy.NewRuntimeConfigInterpreter()} {
				r := wazy.NewRuntimeWithConfig(ctx, cfg.WithCoreFeatures(api.CoreFeaturesV3))
				_, err := r.Instantiate(ctx, binaryencoding.EncodeModule(b))
				require.NoError(t, err)
				inst, err := r.Instantiate(ctx, binaryencoding.EncodeModule(a))
				require.NoError(t, err)
				res, err := inst.ExportedFunction(name).Call(ctx)
				require.NoError(t, err)
				require.Equal(t, []uint64{want}, res)
				require.NoError(t, r.Close(ctx))
			}
		})
	}
	if out := os.Getenv("CTXPIN_DUMP"); out != "" {
		require.NoError(t, os.WriteFile(out+"/a.wasm", binaryencoding.EncodeModule(a), 0o644))
		require.NoError(t, os.WriteFile(out+"/b.wasm", binaryencoding.EncodeModule(b), 0o644))
	}
}
