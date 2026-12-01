package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// TestTableOfFixedLength runs every bounds check against a table whose maximum is its minimum, which compiles to
// one against a constant, at and around its length: in the module defining it, and in one importing it.
func TestTableOfFixedLength(t *testing.T) {
	const n = 3
	fixed := uint64(n)
	misc := func(op wasm.OpcodeMisc, imm ...byte) []byte {
		return append([]byte{wasm.OpcodeMiscPrefix, op}, imm...)
	}
	cat := func(parts ...[]byte) []byte {
		var b []byte
		for _, p := range parts {
			b = append(b, p...)
		}
		return append(b, wasm.OpcodeEnd)
	}
	get := func(i byte) []byte { return []byte{wasm.OpcodeLocalGet, i} }
	user := func(m *wasm.Module, first wasm.Index) *wasm.Module {
		m.TypeSection = []wasm.FunctionType{
			{Results: []wasm.ValueType{wasm.ValueTypeI32}},
			{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}},
			{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32, wasm.ValueTypeI32}},
		}
		m.FunctionSection = append(m.FunctionSection, 1, 0, 0, 2)
		m.CodeSection = append(m.CodeSection,
			wasm.Code{Body: cat(get(0), []byte{wasm.OpcodeCallIndirect, 0, 0})},
			wasm.Code{Body: cat(misc(wasm.OpcodeMiscTableSize, 0))},
			wasm.Code{Body: cat([]byte{wasm.OpcodeRefNull, byte(wasm.RefTypeFuncref), wasm.OpcodeI32Const, 1}, misc(wasm.OpcodeMiscTableGrow, 0))},
			wasm.Code{Body: cat(get(0), get(1), get(2), misc(wasm.OpcodeMiscTableCopy, 0, 0))},
		)
		for i, name := range []string{"call", "size", "grow", "copy"} {
			m.ExportSection = append(m.ExportSection, wasm.Export{Name: name, Type: wasm.ExternTypeFunc, Index: first + wasm.Index(i)})
		}
		return m
	}

	definer := user(&wasm.Module{
		FunctionSection: []wasm.Index{0, 0, 0},
		CodeSection: []wasm.Code{
			{Body: cat([]byte{wasm.OpcodeI32Const, 10})},
			{Body: cat([]byte{wasm.OpcodeI32Const, 11})},
			{Body: cat([]byte{wasm.OpcodeI32Const, 12})},
		},
		TableSection: []wasm.Table{{Type: wasm.RefTypeFuncref, Min: n, Max: &fixed}},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.ConstantExpression{Data: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeEnd}},
			Type:       wasm.RefTypeFuncref, Mode: wasm.ElementModeActive, Init: []wasm.Index{0, 1, 2},
		}},
		ExportSection: []wasm.Export{{Name: "t", Type: wasm.ExternTypeTable, Index: 0}},
	}, 3)
	importer := user(&wasm.Module{
		ImportSection: []wasm.Import{{
			Module: "definer", Name: "t", Type: wasm.ExternTypeTable,
			DescTable: wasm.Table{Type: wasm.RefTypeFuncref, Min: n, Max: &fixed},
		}},
		ImportTableCount: 1,
	}, 0)

	more := uint64(n + 1)
	growable := user(&wasm.Module{
		TableSection: []wasm.Table{{Type: wasm.RefTypeFuncref, Min: n, Max: &more}},
	}, 0)

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)

	// A table that can grow has its length loaded, whatever it was to begin with.
	t.Run("growable", func(t *testing.T) {
		mod, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(growable), wazy.NewModuleConfig().WithName("growable"))
		require.NoError(t, err)
		call := func(name string, args ...uint64) uint64 {
			res, err := mod.ExportedFunction(name).Call(ctx, args...)
			require.NoError(t, err)
			if len(res) == 0 {
				return 0
			}
			return res[0]
		}
		require.Equal(t, uint64(n), call("size"))
		require.Equal(t, uint64(n), call("grow"))
		require.Equal(t, uint64(n+1), call("size"))
		call("copy", n+1, 0, 0)
	})
	for _, m := range []struct {
		name string
		m    *wasm.Module
	}{{"definer", definer}, {"importer", importer}} {
		mod, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(m.m), wazy.NewModuleConfig().WithName(m.name))
		require.NoError(t, err)
		t.Run(m.name, func(t *testing.T) {
			call := func(name string, args ...uint64) ([]uint64, error) {
				return mod.ExportedFunction(name).Call(ctx, args...)
			}
			for i := range uint64(n) {
				res, err := call("call", i)
				require.NoError(t, err)
				require.Equal(t, 10+i, res[0])
			}
			for _, i := range []uint64{n, n + 1, 0xffff_ffff} {
				_, err := call("call", i)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeInvalidTableAccess)
			}

			res, err := call("size")
			require.NoError(t, err)
			require.Equal(t, uint64(n), res[0])
			res, err = call("grow")
			require.NoError(t, err)
			require.Equal(t, uint64(0xffff_ffff), res[0])

			for _, c := range []struct {
				dst, src, len uint64
				ok            bool
			}{
				// Onto itself, so that the importer finds the table as it was.
				{0, 0, n, true},
				{1, 1, n - 1, true},
				{n, 0, 0, true},
				{0, n, 0, true},
				{1, 0, n, false},
				{0, 1, n, false},
				{n + 1, 0, 0, false},
				{0, n + 1, 0, false},
			} {
				_, err := call("copy", c.dst, c.src, c.len)
				if c.ok {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, wasmruntime.ErrRuntimeInvalidTableAccess)
				}
			}
		})
	}
}
