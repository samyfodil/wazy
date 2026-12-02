package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// TestStoresBeforeOutOfBoundsAccess has functions store through one address at rising offsets, which one
// bounds check then covers, at addresses where each of the accesses in turn is the first out of bounds:
// the stores before it land, it traps, and nothing after it is stored. The memory is the module's own,
// whose minimum size covers the offsets, and one it imports with no minimum, as a module made at run time
// imports its maker's.
func TestStoresBeforeOutOfBoundsAccess(t *testing.T) {
	const page = 65536
	i32 := []wasm.ValueType{wasm.ValueTypeI32}
	var stores, storeLoad []byte
	store := func(body []byte, offset uint32, v int64) []byte {
		body = append(body, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const)
		body = append(body, leb128.EncodeInt64(v)...)
		return append(append(body, wasm.OpcodeI64Store, 3), leb128.EncodeUint32(offset)...)
	}
	// stores writes 0x11, 0x22, 0x33 and 0x44 at offsets 0, 8, 16 and 24.
	for i := range 4 {
		stores = store(stores, uint32(8*i), int64(0x11*(i+1)))
	}
	stores = append(stores, wasm.OpcodeEnd)
	// storeLoad writes 0x55 at offset 0, and what it reads at offset 8 at offset 16.
	storeLoad = store(storeLoad, 0, 0x55)
	storeLoad = append(storeLoad, wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 8, wasm.OpcodeI64Store, 3, 16, wasm.OpcodeEnd)
	funcs := func(m *wasm.Module) *wasm.Module {
		m.TypeSection = []wasm.FunctionType{{Params: i32}}
		m.FunctionSection = []wasm.Index{0, 0}
		m.CodeSection = []wasm.Code{{Body: stores}, {Body: storeLoad}}
		m.ExportSection = append(m.ExportSection,
			wasm.Export{Name: "stores", Type: wasm.ExternTypeFunc, Index: 0},
			wasm.Export{Name: "storeLoad", Type: wasm.ExternTypeFunc, Index: 1})
		return m
	}
	owner := funcs(&wasm.Module{
		MemorySection: []wasm.Memory{{Min: 1, Max: 1, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{{Name: "m", Type: wasm.ExternTypeMemory}},
	})
	importer := funcs(&wasm.Module{
		ImportSection:     []wasm.Import{{Module: "owner", Name: "m", Type: wasm.ExternTypeMemory, DescMem: &wasm.Memory{Max: 1, IsMaxEncoded: true}}},
		ImportMemoryCount: 1,
	})

	for _, tc := range []struct {
		name    string
		tiering bool
	}{{name: "optimized"}, {name: "tiering", tiering: true}} {
		for _, imported := range []bool{false, true} {
			name := tc.name + ", own memory"
			if imported {
				name = tc.name + ", imported memory"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tc.tiering))
				defer r.Close(ctx)
				own, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(owner), wazy.NewModuleConfig().WithName("owner"))
				require.NoError(t, err)
				mod := own
				if imported {
					mod, err = r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(importer), wazy.NewModuleConfig().WithName("importer"))
					require.NoError(t, err)
				}
				mem := own.Memory()
				// tail is the memory's last 40 bytes, as five words, after a call that starts from them holding
				// their own index.
				tail := func(fn string, addr uint32) (words [5]uint64, err error) {
					for i := range uint32(5) {
						require.True(t, mem.WriteUint64Le(page-40+8*i, uint64(i)))
					}
					_, err = mod.ExportedFunction(fn).Call(ctx, uint64(addr))
					for i := range uint32(5) {
						v, ok := mem.ReadUint64Le(page - 40 + 8*i)
						require.True(t, ok)
						words[i] = v
					}
					return
				}
				oob := func(err error) {
					t.Helper()
					require.ErrorIs(t, err, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
				}

				words, err := tail("stores", page-32)
				require.NoError(t, err)
				require.Equal(t, [5]uint64{0, 0x11, 0x22, 0x33, 0x44}, words)

				// One access past the end at a time: the fourth, the third, the second.
				words, err = tail("stores", page-24)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 0x11, 0x22, 0x33}, words)
				words, err = tail("stores", page-16)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 2, 0x11, 0x22}, words)
				words, err = tail("stores", page-8)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 2, 3, 0x11}, words)

				// The first access itself: nothing is stored, whether it straddles the end, starts at it, or
				// is at the end of the address space, where adding an offset to the address wraps in 32 bits.
				for _, addr := range []uint32{page - 7, page - 1, page, page + 8, 1<<32 - 24, 1<<32 - 8, 1<<32 - 1} {
					words, err = tail("stores", addr)
					oob(err)
					require.Equal(t, [5]uint64{0, 1, 2, 3, 4}, words)
				}

				words, err = tail("storeLoad", page-24)
				require.NoError(t, err)
				require.Equal(t, [5]uint64{0, 1, 0x55, 3, 3}, words)
				// The load is out of bounds after the store, then the store after the load, then the first.
				words, err = tail("storeLoad", page-8)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 2, 3, 0x55}, words)
				words, err = tail("storeLoad", page-16)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 2, 0x55, 4}, words)
				words, err = tail("storeLoad", page-4)
				oob(err)
				require.Equal(t, [5]uint64{0, 1, 2, 3, 4}, words)
			})
		}
	}
}
