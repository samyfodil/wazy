package wazy

import (
	"context"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// (module (import "B" "run" (func $run)) (func (export "go") (call $run)))
// Deliberately declares NO memory of its own: that is the point.
var callsBModule = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
	0x02, 0x09, 0x01,
	0x01, 'B',
	0x03, 'r', 'u', 'n',
	0x00, 0x00,
	0x03, 0x02, 0x01, 0x00,
	0x07, 0x06, 0x01,
	0x02, 'g', 'o', 0x00, 0x01,
	0x0a, 0x06, 0x01,
	0x04, 0x00,
	0x10, 0x00, // call $run
	0x0b,
}

// Only a MEMORY import used to register as a holder of the exporting module's
// memory. Importing a FUNCTION gets you the same reach -- A's call executes B's
// code against B's memory -- with nothing holding it, so closing B while that
// call ran pooled the buffer under it.
//
// Deterministic: the survivor reads B's write, no race detector needed.
func TestCrossModuleCallHoldsTheCalleesMemory(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, tc.cfg)
			defer r.Close(ctx)

			entered, release := make(chan struct{}), make(chan struct{})
			_, err := r.NewHostModuleBuilder("host").NewFunctionBuilder().
				WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
					close(entered)
					<-release
				}), nil, nil).
				Export("block").Instantiate(ctx)
			require.NoError(t, err)

			// B owns the memory and does the store.
			b, err := r.InstantiateWithConfig(ctx, lateCallModule,
				NewModuleConfig().WithName("B"))
			require.NoError(t, err)

			// A imports B.run and nothing else.
			a, err := r.InstantiateWithConfig(ctx, callsBModule,
				NewModuleConfig().WithName("A"))
			require.NoError(t, err)

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = a.ExportedFunction("go").Call(ctx)
			}()

			<-entered
			require.NoError(t, b.Close(ctx)) // B closes while its code runs, via A

			survivor, err := r.InstantiateWithConfig(ctx, lateCallModule,
				NewModuleConfig().WithName("survivor").WithStartFunctions())
			require.NoError(t, err)
			mem := survivor.Memory()
			require.True(t, mem.Write(0, []byte{0xAA, 0xAA, 0xAA, 0xAA}))

			close(release)
			wg.Wait()

			got, ok := mem.ReadUint32Le(0)
			require.True(t, ok)
			if got != 0xAAAAAAAA {
				t.Fatalf("a call reached through a function import wrote into another live instance: got %#x, want 0xAAAAAAAA", got)
			}
		})
	}
}

// (module (import "C" "run" (func $run)) (func (export "run") (call $run)))
var forwardsToCModule = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
	0x02, 0x09, 0x01,
	0x01, 'C',
	0x03, 'r', 'u', 'n',
	0x00, 0x00,
	0x03, 0x02, 0x01, 0x00,
	0x07, 0x07, 0x01,
	0x03, 'r', 'u', 'n', 0x00, 0x01,
	0x0a, 0x06, 0x01,
	0x04, 0x00,
	0x10, 0x00, // call $run
	0x0b,
}

// A reaches C's code through B, so it must hold C's memory too: B's hold on it
// ends when B closes, and then C's close pooled the buffer under A's call.
func TestCrossModuleCallHoldsMemoriesTwoImportsAway(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, tc.cfg)
			defer r.Close(ctx)

			entered, release := make(chan struct{}), make(chan struct{})
			_, err := r.NewHostModuleBuilder("host").NewFunctionBuilder().
				WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
					close(entered)
					<-release
				}), nil, nil).
				Export("block").Instantiate(ctx)
			require.NoError(t, err)

			c, err := r.InstantiateWithConfig(ctx, lateCallModule, NewModuleConfig().WithName("C"))
			require.NoError(t, err)
			b, err := r.InstantiateWithConfig(ctx, forwardsToCModule, NewModuleConfig().WithName("B"))
			require.NoError(t, err)
			a, err := r.InstantiateWithConfig(ctx, callsBModule, NewModuleConfig().WithName("A"))
			require.NoError(t, err)

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = a.ExportedFunction("go").Call(ctx)
			}()

			<-entered
			require.NoError(t, b.Close(ctx))
			require.NoError(t, c.Close(ctx))

			survivor, err := r.InstantiateWithConfig(ctx, lateCallModule,
				NewModuleConfig().WithName("survivor").WithStartFunctions())
			require.NoError(t, err)
			mem := survivor.Memory()
			require.True(t, mem.Write(0, []byte{0xAA, 0xAA, 0xAA, 0xAA}))

			close(release)
			wg.Wait()

			got, ok := mem.ReadUint32Le(0)
			require.True(t, ok)
			if got != 0xAAAAAAAA {
				t.Fatalf("a call reached through two function imports wrote into another live instance: got %#x, want 0xAAAAAAAA", got)
			}
		})
	}
}

// A table SetFunction put a function in can call it after its module closes, so
// no memory that function's code runs against may go back to the pool for
// another instance to get: whether its module owns the memory, imports it, or
// imports the function that uses it. Each case closes its modules in the order
// that reaches a different release: the owner's, the last importer's, and the
// last holder's.
func TestSetFunctionHoldsTheFunctionsMemory(t *testing.T) {
	cases := []struct {
		name string
		// modules are instantiated in order, under these names, then closed in
		// order; the last one's "store" goes in the table.
		modules []namedModule
	}{
		{"owned", []namedModule{{"storer", storerModule}}},
		{"imported", []namedModule{{"owner", memoryOwnerModule}, {"storer", memoryImporterModule}}},
		{"held", []namedModule{{"inner", storerModule}, {"storer", storeCallerModule}}},
	}
	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	} {
		for _, c := range cases {
			t.Run(tc.name+"/"+c.name, func(t *testing.T) {
				ctx := context.Background()
				r := NewRuntimeWithConfig(ctx, tc.cfg)
				defer r.Close(ctx)

				caller, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
				require.NoError(t, err)
				var mods []api.Module
				for _, nm := range c.modules {
					m, err := r.InstantiateWithConfig(ctx, nm.bin, NewModuleConfig().WithName(nm.name))
					require.NoError(t, err)
					mods = append(mods, m)
				}
				require.True(t, caller.ExportedTable("t").SetFunction(0, mods[len(mods)-1].ExportedFunction("store")))
				for _, m := range mods {
					require.NoError(t, m.Close(ctx))
				}

				// Every memory here is one page with a maximum of one, so the
				// pool hands a released buffer to the next one-page memory.
				survivor, err := r.InstantiateWithConfig(ctx, memoryOwnerModule, NewModuleConfig().WithName("survivor"))
				require.NoError(t, err)
				mem := survivor.Memory()
				require.True(t, mem.WriteUint32Le(0, 0xAAAAAAAA))

				// Only the table reaches the closed modules now. A collection
				// also empties the pool, so it comes after the survivor took
				// any buffer it was going to.
				goruntime.GC()
				goruntime.GC()

				_, err = caller.ExportedFunction("call").Call(ctx)
				require.NoError(t, err)
				got, ok := mem.ReadUint32Le(0)
				require.True(t, ok)
				if got != 0xAAAAAAAA {
					t.Fatalf("a closed module's function, called through a table, wrote into another live instance: got %#x", got)
				}
			})
		}
	}
}

type namedModule struct {
	name string
	bin  []byte
}

var (
	// (module (table (export "t") 2 funcref) (global $g (mut funcref) (ref.null func))
	//   (func (export "call") (call_indirect (i32.const 0)))
	//   (func (export "call1") (call_indirect (i32.const 1)))
	//   (func (export "copy") (table.copy (i32.const 1) (i32.const 0) (i32.const 1)))
	//   (func (export "save") (global.set $g (table.get (i32.const 0))))
	//   (func (export "restore") (table.set (i32.const 1) (global.get $g))))
	tableCallerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{}},
		TableSection:    []wasm.Table{{Min: 2, Type: wasm.RefTypeFuncref}},
		FunctionSection: []wasm.Index{0, 0, 0, 0, 0},
		GlobalSection: []wasm.Global{{
			Type: wasm.GlobalType{ValType: wasm.ValueTypeFuncref, Mutable: true},
			Init: wasm.NewConstantExpressionFromOpcode(wasm.OpcodeRefNull, []byte{wasm.ValueTypeFuncref.Kind()}),
		}},
		CodeSection: []wasm.Code{
			{Body: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 0, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeI32Const, 1, wasm.OpcodeCallIndirect, 0, 0, wasm.OpcodeEnd}},
			{Body: []byte{
				wasm.OpcodeI32Const, 1, wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 1,
				wasm.OpcodeMiscPrefix, byte(wasm.OpcodeMiscTableCopy), 0, 0, wasm.OpcodeEnd,
			}},
			{Body: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeTableGet, 0, wasm.OpcodeGlobalSet, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeI32Const, 1, wasm.OpcodeGlobalGet, 0, wasm.OpcodeTableSet, 0, wasm.OpcodeEnd}},
		},
		ExportSection: []wasm.Export{
			{Name: "t", Type: wasm.ExternTypeTable, Index: 0},
			{Name: "call", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "call1", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "copy", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "save", Type: wasm.ExternTypeFunc, Index: 3},
			{Name: "restore", Type: wasm.ExternTypeFunc, Index: 4},
		},
	})
	// (module (memory 1 1) (func (export "store") (i32.store (i32.const 0) (i32.const 42))))
	storerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{}},
		MemorySection:   []wasm.Memory{{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{Body: []byte{
			wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 42, wasm.OpcodeI32Store, 2, 0, wasm.OpcodeEnd,
		}}},
		ExportSection: []wasm.Export{{Name: "store", Type: wasm.ExternTypeFunc, Index: 0}},
	})
	// (module (memory (export "mem") 1 1))
	memoryOwnerModule = binaryencoding.EncodeModule(&wasm.Module{
		MemorySection: []wasm.Memory{{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{{Name: "mem", Type: wasm.ExternTypeMemory, Index: 0}},
	})
	// (module (import "owner" "mem" (memory 1 1))
	//   (func (export "store") (i32.store (i32.const 0) (i32.const 42))))
	memoryImporterModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{}},
		ImportSection: []wasm.Import{{
			Type: wasm.ExternTypeMemory, Module: "owner", Name: "mem",
			DescMem: &wasm.Memory{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true},
		}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{Body: []byte{
			wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 42, wasm.OpcodeI32Store, 2, 0, wasm.OpcodeEnd,
		}}},
		ExportSection: []wasm.Export{{Name: "store", Type: wasm.ExternTypeFunc, Index: 0}},
	})
	// (module (import "inner" "store" (func $s)) (func (export "store") (call $s)))
	storeCallerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{}},
		ImportSection:   []wasm.Import{{Type: wasm.ExternTypeFunc, Module: "inner", Name: "store", DescFunc: 0}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeCall, 0, wasm.OpcodeEnd}}},
		ExportSection:   []wasm.Export{{Name: "store", Type: wasm.ExternTypeFunc, Index: 1}},
	})
)

func TestSetFunctionRefusesAClosedModulesFunction(t *testing.T) {
	ctx := context.Background()
	r := NewRuntime(ctx)
	defer r.Close(ctx)

	c, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
	require.NoError(t, err)
	// Without a memory of its own, nothing but the module itself says it closed.
	other, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("other"))
	require.NoError(t, err)
	call := other.ExportedFunction("call")
	require.NoError(t, other.Close(ctx))
	require.False(t, c.ExportedTable("t").SetFunction(0, call))
	require.Nil(t, c.ExportedTable("t").Function(0))
}

// The table's module holds the memory of a module whose function SetFunction
// stored in it, so an allocator's memory is freed once both have closed, not
// when its owner does.
func TestSetFunctionFreesAnAllocatorsMemoryWithTheTable(t *testing.T) {
	ctx := context.Background()
	r := NewRuntime(ctx)
	defer r.Close(ctx)

	c, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
	require.NoError(t, err)
	var freed atomic.Bool
	actx := api.WithMemoryAllocator(ctx, api.MemoryAllocatorFunc(func(capacity, max uint64) api.LinearMemory {
		return &flaggedLinearMemory{buf: make([]byte, 0, max), freed: &freed}
	}))
	s, err := r.InstantiateWithConfig(actx, storerModule, NewModuleConfig().WithName("storer"))
	require.NoError(t, err)
	require.True(t, c.ExportedTable("t").SetFunction(0, s.ExportedFunction("store")))
	require.NoError(t, s.Close(ctx))
	require.False(t, freed.Load())
	_, err = c.ExportedFunction("call").Call(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Close(ctx))
	require.True(t, freed.Load())
}

// The guest can copy the entry SetFunction wrote, into another entry or a
// global, before the host overwrites it and closes the module: the copy must
// still reach the module's code and its own memory.
func TestSetFunctionKeepsTheModuleForACopy(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	} {
		for _, c := range []struct{ name, copy, restore string }{
			{"entry", "copy", ""},
			{"global", "save", "restore"},
		} {
			t.Run(tc.name+"/"+c.name, func(t *testing.T) {
				ctx := context.Background()
				r := NewRuntimeWithConfig(ctx, tc.cfg)
				defer r.Close(ctx)

				caller, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
				require.NoError(t, err)
				s, err := r.InstantiateWithConfig(ctx, storerModule, NewModuleConfig().WithName("storer"))
				require.NoError(t, err)
				tbl := caller.ExportedTable("t")
				require.True(t, tbl.SetFunction(0, s.ExportedFunction("store")))
				_, err = caller.ExportedFunction(c.copy).Call(ctx)
				require.NoError(t, err)
				require.True(t, tbl.SetFunction(0, nil))
				require.NoError(t, s.Close(ctx))

				survivor, err := r.InstantiateWithConfig(ctx, memoryOwnerModule, NewModuleConfig().WithName("survivor"))
				require.NoError(t, err)
				mem := survivor.Memory()
				require.True(t, mem.WriteUint32Le(0, 0xAAAAAAAA))

				s = nil
				goruntime.GC()
				goruntime.GC()

				if c.restore != "" {
					_, err = caller.ExportedFunction(c.restore).Call(ctx)
					require.NoError(t, err)
				}
				_, err = caller.ExportedFunction("call1").Call(ctx)
				require.NoError(t, err)
				got, ok := mem.ReadUint32Le(0)
				require.True(t, ok)
				if got != 0xAAAAAAAA {
					t.Fatalf("a copy of a closed module's function wrote into another live instance: got %#x", got)
				}
			})
		}
	}
}

type flaggedLinearMemory struct {
	buf   []byte
	freed *atomic.Bool
}

func (m *flaggedLinearMemory) Reallocate(size uint64) []byte {
	if size > uint64(cap(m.buf)) {
		return nil
	}
	m.buf = m.buf[:size]
	return m.buf
}

func (m *flaggedLinearMemory) Free() { m.freed.Store(true) }

var (
	// (module (memory (export "mem") 1))
	growableOwnerModule = binaryencoding.EncodeModule(&wasm.Module{
		MemorySection: []wasm.Memory{{Min: 1, Cap: 1, Max: 64, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{{Name: "mem", Type: wasm.ExternTypeMemory, Index: 0}},
	})
	// (module (import "owner" "mem" (memory 1 64))
	//   (func (export "load") (param i32) (result i32) (i32.load (local.get 0))))
	loaderModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}}},
		ImportSection: []wasm.Import{{
			Type: wasm.ExternTypeMemory, Module: "owner", Name: "mem",
			DescMem: &wasm.Memory{Min: 1, Cap: 1, Max: 64, IsMaxEncoded: true},
		}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{Body: []byte{
			wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, 0, wasm.OpcodeEnd,
		}}},
		ExportSection: []wasm.Export{{Name: "load", Type: wasm.ExternTypeFunc, Index: 0}},
	})
	// (module (type $l (func (param i32) (result i32))) (table (export "t") 1 funcref)
	//   (func (export "call") (param i32) (result i32) (call_indirect (type $l) (local.get 0) (i32.const 0))))
	loadCallerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}}},
		TableSection:    []wasm.Table{{Min: 1, Type: wasm.RefTypeFuncref}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{Body: []byte{
			wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 0, 0, wasm.OpcodeEnd,
		}}},
		ExportSection: []wasm.Export{
			{Name: "t", Type: wasm.ExternTypeTable, Index: 0},
			{Name: "call", Type: wasm.ExternTypeFunc, Index: 0},
		},
	})
)

// (module (import "loader" "load" (func $l (param i32) (result i32)))
//
//	(func (export "call") (param i32) (result i32) (call $l (local.get 0))))
var loadImporterModule = binaryencoding.EncodeModule(&wasm.Module{
	TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}}},
	ImportSection:   []wasm.Import{{Type: wasm.ExternTypeFunc, Module: "loader", Name: "load", DescFunc: 0}},
	FunctionSection: []wasm.Index{0},
	CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeCall, 0, wasm.OpcodeEnd}}},
	ExportSection:   []wasm.Export{{Name: "call", Type: wasm.ExternTypeFunc, Index: 1}},
})

// A module that imports a memory keeps its base and length where its code reads them, and a grow writes
// them. Its code can still run after it closes, through a table or a module that imports its functions, so a
// grow after the close must reach it too: the grow here moves the memory, so a stale base reads the old copy
// and a stale length traps.
func TestClosedImporterSeesItsMemoryGrow(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	} {
		for _, via := range []string{"table", "import"} {
			t.Run(tc.name+"/"+via, func(t *testing.T) {
				ctx := context.Background()
				r := NewRuntimeWithConfig(ctx, tc.cfg)
				defer r.Close(ctx)

				owner, err := r.InstantiateWithConfig(ctx, growableOwnerModule, NewModuleConfig().WithName("owner"))
				require.NoError(t, err)
				loader, err := r.InstantiateWithConfig(ctx, loaderModule, NewModuleConfig().WithName("loader"))
				require.NoError(t, err)
				var caller api.Module
				if via == "table" {
					caller, err = r.InstantiateWithConfig(ctx, loadCallerModule, NewModuleConfig().WithName("caller"))
					require.NoError(t, err)
					require.True(t, caller.ExportedTable("t").SetFunction(0, loader.ExportedFunction("load")))
				} else {
					caller, err = r.InstantiateWithConfig(ctx, loadImporterModule, NewModuleConfig().WithName("caller"))
					require.NoError(t, err)
				}
				require.NoError(t, loader.Close(ctx))

				mem := owner.Memory()
				require.True(t, mem.WriteUint32Le(0, 0x11111111))
				_, ok := mem.Grow(8)
				require.True(t, ok)
				require.True(t, mem.WriteUint32Le(0, 0x22222222))
				require.True(t, mem.WriteUint32Le(4*65536, 0x33333333))
				goruntime.GC()

				call := caller.ExportedFunction("call")
				for _, c := range []struct{ at, want uint64 }{{0, 0x22222222}, {4 * 65536, 0x33333333}} {
					res, err := call.Call(ctx, c.at)
					require.NoError(t, err)
					require.Equal(t, c.want, res[0])
				}
			})
		}
	}
}
