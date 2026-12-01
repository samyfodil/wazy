package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// TestImportedMemoryGrows has a module read a memory it imports, through a module that re-exports it, after
// every kind of grow: by the importer, by the owner within the capacity it has and past it, which moves the
// memory, and by the host. The importer keeps the memory's base and length in its own module context. It
// imports it alone, which one-pass compiles under tiering, and as the second of two memories.
func TestImportedMemoryGrows(t *testing.T) {
	const page = 65536
	limits := func() *wasm.Memory { return &wasm.Memory{Min: 1, Max: 16, IsMaxEncoded: true} }
	i32 := []wasm.ValueType{wasm.ValueTypeI32}
	memarg := func(mem byte) []byte {
		if mem == 0 {
			return []byte{2, 0}
		}
		return []byte{2 | 0x40, mem, 0}
	}
	body := func(b ...byte) wasm.Code { return wasm.Code{Body: append(b, wasm.OpcodeEnd)} }
	types := []wasm.FunctionType{
		{Params: i32, Results: i32},
		{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32}},
		{Results: i32},
	}
	funcs := func(m *wasm.Module, mem byte) *wasm.Module {
		m.TypeSection = types
		m.FunctionSection = []wasm.Index{0, 1, 0, 2}
		m.CodeSection = []wasm.Code{
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeMemoryGrow, mem),
			body(append([]byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Store}, memarg(mem)...)...),
			body(append([]byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load}, memarg(mem)...)...),
			body(wasm.OpcodeMemorySize, mem),
		}
		for i, name := range []string{"grow", "store", "load", "size"} {
			m.ExportSection = append(m.ExportSection, wasm.Export{Name: name, Type: wasm.ExternTypeFunc, Index: wasm.Index(i)})
		}
		return m
	}
	importMem := func(module string) wasm.Import {
		return wasm.Import{Module: module, Name: "m", Type: wasm.ExternTypeMemory, DescMem: limits()}
	}
	owner := funcs(&wasm.Module{MemorySection: []wasm.Memory{*limits()}}, 0)
	owner.ExportSection = append(owner.ExportSection, wasm.Export{Name: "m", Type: wasm.ExternTypeMemory})
	reexporter := &wasm.Module{
		ImportSection:     []wasm.Import{importMem("owner")},
		ImportMemoryCount: 1,
		ExportSection:     []wasm.Export{{Name: "m", Type: wasm.ExternTypeMemory}},
	}
	other := &wasm.Module{
		MemorySection: []wasm.Memory{*limits()},
		ExportSection: []wasm.Export{{Name: "m", Type: wasm.ExternTypeMemory}},
	}
	alone := funcs(&wasm.Module{ImportSection: []wasm.Import{importMem("reexporter")}, ImportMemoryCount: 1}, 0)
	second := funcs(&wasm.Module{ImportSection: []wasm.Import{importMem("other"), importMem("reexporter")}, ImportMemoryCount: 2}, 1)

	for _, tc := range []struct {
		name     string
		importer *wasm.Module
		tiering  bool
	}{
		{name: "alone", importer: alone, tiering: true},
		{name: "alone, optimized", importer: alone},
		{name: "second", importer: second, tiering: true},
		{name: "second, optimized", importer: second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			config := wazy.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV2 | api.CoreFeatureMultiMemory).WithTiering(tc.tiering)
			r := wazy.NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			instantiate := func(name string, m *wasm.Module) api.Module {
				mod, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(m), wazy.NewModuleConfig().WithName(name))
				require.NoError(t, err)
				return mod
			}
			call := func(mod api.Module, name string, args ...uint64) (uint64, error) {
				res, err := mod.ExportedFunction(name).Call(ctx, args...)
				if err != nil || len(res) == 0 {
					return 0, err
				}
				return res[0], nil
			}
			must := func(mod api.Module, name string, args ...uint64) uint64 {
				res, err := call(mod, name, args...)
				require.NoError(t, err)
				return res
			}

			own := instantiate("owner", owner)
			instantiate("other", other)
			// The owner grows within its capacity in its own code, which an importer must not miss: it
			// gets capacity to spare before anything imports it.
			require.Equal(t, uint64(1), must(own, "grow", 1))
			require.Equal(t, uint64(2), must(own, "grow", 1))
			instantiate("reexporter", reexporter)
			imp := instantiate("importer", tc.importer)

			pages := uint64(3)
			check := func() {
				t.Helper()
				require.Equal(t, pages, must(imp, "size"))
				for _, at := range []uint64{0, pages*page - 4} {
					must(own, "store", at, at^0x5a5a5a5a)
					require.Equal(t, uint64(uint32(at^0x5a5a5a5a)), must(imp, "load", at))
					must(imp, "store", at, at^0xa5a5a5a5)
					require.Equal(t, uint64(uint32(at^0xa5a5a5a5)), must(own, "load", at))
				}
				for _, at := range []uint64{pages*page - 3, pages * page} {
					_, err := call(imp, "load", at)
					require.ErrorIs(t, err, wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
				}
			}
			check()
			byOwner := func(n uint64) func() { return func() { require.Equal(t, pages, must(own, "grow", n)) } }
			byHost := func() {
				prev, ok := own.Memory().Grow(1)
				require.True(t, ok)
				require.Equal(t, uint32(pages), prev)
			}
			var moved, stayed int
			for _, grow := range []func(){
				byOwner(1),
				byOwner(2),
				byOwner(1),
				func() { require.Equal(t, pages, must(imp, "grow", 1)) },
				byHost,
				byOwner(1),
			} {
				before, _ := own.Memory().Read(0, 1)
				grow()
				after, _ := own.Memory().Read(0, 1)
				if &before[0] != &after[0] {
					moved++
				} else {
					stayed++
				}
				pages = uint64(own.Memory().Size() / page)
				check()
			}
			require.Equal(t, uint64(10), pages)
			require.True(t, moved > 0 && stayed > 0)
		})
	}
}

// TestImportedMemoryGrowsForFailedImporter has a module whose start function traps after it put its function
// in another module's table: the function stays callable, and still reads the memory it imported after the
// memory grows and moves.
func TestImportedMemoryGrowsForFailedImporter(t *testing.T) {
	limits := wasm.Memory{Min: 1, Max: 16, IsMaxEncoded: true}
	one := uint64(1)
	i32 := []wasm.ValueType{wasm.ValueTypeI32}
	load := wasm.FunctionType{Params: i32, Results: i32}
	body := func(b ...byte) wasm.Code { return wasm.Code{Body: append(b, wasm.OpcodeEnd)} }
	owner := &wasm.Module{
		TypeSection:     []wasm.FunctionType{load, {Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32}}},
		FunctionSection: []wasm.Index{0, 1, 0},
		CodeSection: []wasm.Code{
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeMemoryGrow, 0),
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Store, 2, 0),
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 0, 0),
		},
		MemorySection: []wasm.Memory{limits},
		TableSection:  []wasm.Table{{Type: wasm.RefTypeFuncref, Min: 1, Max: &one}},
		ExportSection: []wasm.Export{
			{Name: "grow", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "store", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "call", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "m", Type: wasm.ExternTypeMemory},
			{Name: "t", Type: wasm.ExternTypeTable},
		},
	}
	start := wasm.Index(1)
	failing := &wasm.Module{
		TypeSection: []wasm.FunctionType{load, {}},
		ImportSection: []wasm.Import{
			{Module: "owner", Name: "m", Type: wasm.ExternTypeMemory, DescMem: &limits},
			{Module: "owner", Name: "t", Type: wasm.ExternTypeTable, DescTable: wasm.Table{Type: wasm.RefTypeFuncref, Min: 1, Max: &one}},
		},
		ImportMemoryCount: 1,
		ImportTableCount:  1,
		FunctionSection:   []wasm.Index{0, 1},
		CodeSection: []wasm.Code{
			body(wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, 0),
			body(wasm.OpcodeUnreachable),
		},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.ConstantExpression{Data: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeEnd}},
			Type:       wasm.RefTypeFuncref, Mode: wasm.ElementModeActive, Init: []wasm.Index{0},
		}},
		StartSection: &start,
	}

	for _, tiering := range []bool{true, false} {
		ctx := context.Background()
		r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tiering))
		own, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(owner), wazy.NewModuleConfig().WithName("owner"))
		require.NoError(t, err)
		_, err = r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(failing), wazy.NewModuleConfig().WithName("failing"))
		require.ErrorIs(t, err, wasmruntime.ErrRuntimeUnreachable)

		call := func(name string, args ...uint64) uint64 {
			res, err := own.ExportedFunction(name).Call(ctx, args...)
			require.NoError(t, err)
			if len(res) == 0 {
				return 0
			}
			return res[0]
		}
		before, _ := own.Memory().Read(0, 1)
		require.Equal(t, uint64(1), call("grow", 7))
		after, _ := own.Memory().Read(0, 1)
		require.True(t, &before[0] != &after[0])
		const at = 8*65536 - 4
		call("store", at, 0x5a5a5a5a)
		require.Equal(t, uint64(0x5a5a5a5a), call("call", at))
		require.NoError(t, r.Close(ctx))
	}
}
