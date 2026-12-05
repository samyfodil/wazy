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

// TestLookupBeforeOutOfBoundsAccess has a loop look a key up at each turn, as a translation lookaside buffer
// does: it compares the tag at 16 with the key and returns -1 where they differ, and otherwise adds up the
// word at the address that 24 holds, n times. A miss returns -1 whatever the address holds, even one out of
// bounds, and a hit traps where the word is out of bounds.
func TestLookupBeforeOutOfBoundsAccess(t *testing.T) {
	const page = 65536
	i32, i64 := wasm.ValueTypeI32, wasm.ValueTypeI64
	// lookup(key i64, n i32) i64, with locals i i32 and sum i64.
	body := []byte{
		wasm.OpcodeLoop, 0x40,
		wasm.OpcodeI32Const, 16, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Ne,
		wasm.OpcodeIf, 0x40, wasm.OpcodeI64Const, 0x7f, wasm.OpcodeReturn, wasm.OpcodeEnd,
		wasm.OpcodeLocalGet, 3,
		wasm.OpcodeI32Const, 24, wasm.OpcodeI32Load, 2, 0, wasm.OpcodeI64Load, 3, 0,
		wasm.OpcodeI64Add, wasm.OpcodeLocalSet, 3,
		wasm.OpcodeLocalGet, 2, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add, wasm.OpcodeLocalTee, 2,
		wasm.OpcodeLocalGet, 1, wasm.OpcodeI32LtU, wasm.OpcodeBrIf, 0,
		wasm.OpcodeEnd,
		wasm.OpcodeLocalGet, 3, wasm.OpcodeEnd,
	}
	mod := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{i64, i32}, Results: []wasm.ValueType{i64}}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{LocalTypes: []wasm.ValueType{i32, i64}, Body: body}},
		MemorySection:   []wasm.Memory{{Min: 1, Max: 1, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{
			{Name: "lookup", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "m", Type: wasm.ExternTypeMemory},
		},
	})

	for _, tc := range []struct {
		name    string
		tiering bool
	}{{name: "optimized"}, {name: "tiering", tiering: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tc.tiering))
			defer r.Close(ctx)
			m, err := r.Instantiate(ctx, mod)
			require.NoError(t, err)
			mem := m.Memory()
			lookup := func(tag uint64, addr uint32) (int64, error) {
				require.True(t, mem.WriteUint64Le(16, tag))
				require.True(t, mem.WriteUint32Le(24, addr))
				res, err := m.ExportedFunction("lookup").Call(ctx, 0x5000, 3)
				if err != nil {
					return 0, err
				}
				return int64(res[0]), nil
			}
			require.True(t, mem.WriteUint64Le(100, 7))
			require.True(t, mem.WriteUint64Le(page-8, 5))

			for _, tc := range []struct {
				tag  uint64
				addr uint32
				want int64
			}{
				{0x5000, 100, 21},
				{0x5000, page - 8, 15},
				{0x5001, 100, -1},
				{0x5001, page - 4, -1},
				{0x5001, page, -1},
				{0x5001, 1<<32 - 1, -1},
			} {
				got, err := lookup(tc.tag, tc.addr)
				require.NoError(t, err, "tag %#x addr %#x", tc.tag, tc.addr)
				require.Equal(t, tc.want, got, "tag %#x addr %#x", tc.tag, tc.addr)
			}
			for _, addr := range []uint32{page - 7, page - 1, page, 1<<32 - 8, 1<<32 - 1} {
				_, err := lookup(0x5000, addr)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess, "addr %#x", addr)
			}
			// The function runs again after a trap, and a miss still does not trap.
			got, err := lookup(0x5001, page)
			require.NoError(t, err)
			require.Equal(t, int64(-1), got)
			got, err = lookup(0x5000, 100)
			require.NoError(t, err)
			require.Equal(t, int64(21), got)
		})
	}
}
