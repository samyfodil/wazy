package native_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// TestBoundsAcrossGrowingCalls has a loop call what grows the memory between accesses through one address:
// the loop takes the memory's length as a parameter, which a check before the loop still stands for, and
// an access past the length the function started with is in bounds once the memory has grown, and traps
// until then.
func TestBoundsAcrossGrowingCalls(t *testing.T) {
	const page = 65536
	i32 := wasm.ValueTypeI32
	// walk(p, pages, n) reads the word at p, then n times grows the memory by pages and adds the words at
	// p and at p+page to what it read.
	walk := []byte{
		wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeLocalSet, 3,
		wasm.OpcodeLoop, 0x40,
		wasm.OpcodeLocalGet, 1, wasm.OpcodeCall, 1, wasm.OpcodeDrop,
		wasm.OpcodeLocalGet, 3, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeI64Add, wasm.OpcodeLocalSet, 3,
		wasm.OpcodeLocalGet, 3, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 0x80, 0x80, 0x04, wasm.OpcodeI64Add, wasm.OpcodeLocalSet, 3,
		wasm.OpcodeLocalGet, 2, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Sub, wasm.OpcodeLocalTee, 2, wasm.OpcodeBrIf, 0,
		wasm.OpcodeEnd,
		wasm.OpcodeLocalGet, 3, wasm.OpcodeEnd,
	}
	grow := []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeMemoryGrow, 0, wasm.OpcodeEnd}
	funcs := func(m *wasm.Module) *wasm.Module {
		m.TypeSection = []wasm.FunctionType{
			{Params: []wasm.ValueType{i32, i32, i32}, Results: []wasm.ValueType{wasm.ValueTypeI64}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}},
		}
		m.FunctionSection = []wasm.Index{0, 1}
		m.CodeSection = []wasm.Code{{Body: walk, LocalTypes: []wasm.ValueType{wasm.ValueTypeI64}}, {Body: grow}}
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: "walk", Type: wasm.ExternTypeFunc, Index: 0})
		return m
	}
	owner := funcs(&wasm.Module{
		MemorySection: []wasm.Memory{{Min: 1, Max: 8, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{{Name: "m", Type: wasm.ExternTypeMemory}},
	})
	importer := funcs(&wasm.Module{
		ImportSection:     []wasm.Import{{Module: "owner", Name: "m", Type: wasm.ExternTypeMemory, DescMem: &wasm.Memory{Max: 8, IsMaxEncoded: true}}},
		ImportMemoryCount: 1,
	})

	for _, tiering := range []bool{false, true} {
		for _, imported := range []bool{false, true} {
			t.Run(fmt.Sprintf("tiering=%v, imported=%v", tiering, imported), func(t *testing.T) {
				ctx := context.Background()
				// start returns the function over a memory of one page, the word at p being 5.
				start := func(p uint32) (walk func(pages, n uint64) (uint64, error), mem api.Memory) {
					r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tiering))
					t.Cleanup(func() { r.Close(ctx) })
					own, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(owner), wazy.NewModuleConfig().WithName("owner"))
					require.NoError(t, err)
					mod := own
					if imported {
						mod, err = r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(importer), wazy.NewModuleConfig().WithName("importer"))
						require.NoError(t, err)
					}
					require.True(t, own.Memory().WriteUint64Le(p, 5))
					return func(pages, n uint64) (uint64, error) {
						res, err := mod.ExportedFunction("walk").Call(ctx, uint64(p), pages, n)
						if err != nil {
							return 0, err
						}
						return res[0], nil
					}, own.Memory()
				}

				// The memory grows before the first access past its first page, and that page reads zero.
				walk, mem := start(16)
				got, err := walk(1, 3)
				require.NoError(t, err)
				require.Equal(t, uint64(5+3*5), got)
				require.Equal(t, uint32(4*page), mem.Size())
				// What is past the first page is the memory's now: a call that grows nothing reads it.
				require.True(t, mem.WriteUint64Le(16+page, 7))
				got, err = walk(0, 2)
				require.NoError(t, err)
				require.Equal(t, uint64(5+2*(5+7)), got)

				// Nothing grows: the access past the page traps, after the ones in it.
				walk, mem = start(16)
				_, err = walk(0, 1)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
				require.Equal(t, uint32(page), mem.Size())

				// The word at p is the page's last: one more page covers the second access, wherever in
				// it, and none leaves it out of bounds.
				walk, mem = start(page - 8)
				got, err = walk(1, 1)
				require.NoError(t, err)
				require.Equal(t, uint64(10), got)
				require.Equal(t, uint32(2*page), mem.Size())
				walk, mem = start(page - 8)
				_, err = walk(0, 1)
				require.ErrorIs(t, err, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
				require.Equal(t, uint32(page), mem.Size())
			})
		}
	}
}
