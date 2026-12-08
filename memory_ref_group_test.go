package wazy

import (
	"context"
	goruntime "runtime"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// refTableOwner is
//
//	(module (type $v (func)) (table (export "t") 1 funcref)
//	  (func (export "go") (call_indirect (type $v) (i32.const 0))))
var refTableOwner = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60,
	0x00, 0x00, 0x03, 0x02, 0x01, 0x00, 0x04, 0x04, 0x01, 0x70, 0x00, 0x01,
	0x07, 0x0a, 0x02, 0x01, 0x74, 0x01, 0x00, 0x02, 0x67, 0x6f, 0x00, 0x00,
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b,
}

// refIntoImportedTable is
//
//	(module (import "host" "block" (func $block)) (import "B" "t" (table 1 funcref)) (memory 1)
//	  (func $run (call $block) (i32.store (i32.const 0) (i32.const 1))) (elem (i32.const 0) func $run))
var refIntoImportedTable = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60,
	0x00, 0x00, 0x02, 0x16, 0x02, 0x04, 0x68, 0x6f, 0x73, 0x74, 0x05, 0x62,
	0x6c, 0x6f, 0x63, 0x6b, 0x00, 0x00, 0x01, 0x42, 0x01, 0x74, 0x01, 0x70,
	0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x05, 0x03, 0x01, 0x00, 0x01, 0x09,
	0x07, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x01, 0x01, 0x0a, 0x0d, 0x01, 0x0b,
	0x00, 0x10, 0x00, 0x41, 0x00, 0x41, 0x01, 0x36, 0x02, 0x00, 0x0b,
}

// refTableSetter is
//
//	(module (type $v (func)) (table 1 funcref)
//	  (func (export "set") (param funcref) (table.set (i32.const 0) (local.get 0)))
//	  (func (export "go") (call_indirect (type $v) (i32.const 0))))
var refTableSetter = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x60,
	0x00, 0x00, 0x60, 0x01, 0x70, 0x00, 0x03, 0x03, 0x02, 0x01, 0x00, 0x04,
	0x04, 0x01, 0x70, 0x00, 0x01, 0x07, 0x0c, 0x02, 0x03, 0x73, 0x65, 0x74,
	0x00, 0x00, 0x02, 0x67, 0x6f, 0x00, 0x01, 0x0a, 0x12, 0x02, 0x08, 0x00,
	0x41, 0x00, 0x20, 0x00, 0x26, 0x00, 0x0b, 0x07, 0x00, 0x41, 0x00, 0x11,
	0x00, 0x00, 0x0b,
}

// refPassedAsParam is
//
//	(module (import "host" "block" (func $block)) (import "E" "set" (func $set (param funcref))) (memory 1)
//	  (func $run (call $block) (i32.store (i32.const 0) (i32.const 1)))
//	  (func (export "give") (call $set (ref.func $run))) (elem declare func $run))
var refPassedAsParam = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x60,
	0x00, 0x00, 0x60, 0x01, 0x70, 0x00, 0x02, 0x16, 0x02, 0x04, 0x68, 0x6f,
	0x73, 0x74, 0x05, 0x62, 0x6c, 0x6f, 0x63, 0x6b, 0x00, 0x00, 0x01, 0x45,
	0x03, 0x73, 0x65, 0x74, 0x00, 0x01, 0x03, 0x03, 0x02, 0x00, 0x00, 0x05,
	0x03, 0x01, 0x00, 0x01, 0x07, 0x08, 0x01, 0x04, 0x67, 0x69, 0x76, 0x65,
	0x00, 0x03, 0x09, 0x05, 0x01, 0x03, 0x00, 0x01, 0x02, 0x0a, 0x14, 0x02,
	0x0b, 0x00, 0x10, 0x00, 0x41, 0x00, 0x41, 0x01, 0x36, 0x02, 0x00, 0x0b,
	0x06, 0x00, 0xd2, 0x02, 0x10, 0x01, 0x0b,
}

// refGlobalOwner is
//
//	(module (type $v (func)) (global (export "g") (mut funcref) (ref.null func)) (table 1 funcref)
//	  (func (export "go") (table.set (i32.const 0) (global.get 0)) (call_indirect (type $v) (i32.const 0))))
var refGlobalOwner = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60,
	0x00, 0x00, 0x03, 0x02, 0x01, 0x00, 0x04, 0x04, 0x01, 0x70, 0x00, 0x01,
	0x06, 0x06, 0x01, 0x70, 0x01, 0xd0, 0x70, 0x0b, 0x07, 0x0a, 0x02, 0x01,
	0x67, 0x03, 0x00, 0x02, 0x67, 0x6f, 0x00, 0x00, 0x0a, 0x0f, 0x01, 0x0d,
	0x00, 0x41, 0x00, 0x23, 0x00, 0x26, 0x00, 0x41, 0x00, 0x11, 0x00, 0x00,
	0x0b,
}

// refIntoImportedGlobal is
//
//	(module (import "host" "block" (func $block)) (import "G" "g" (global $g (mut funcref))) (memory 1)
//	  (func $run (call $block) (i32.store (i32.const 0) (i32.const 1)))
//	  (func (export "give") (global.set $g (ref.func $run))) (elem declare func $run))
var refIntoImportedGlobal = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60,
	0x00, 0x00, 0x02, 0x15, 0x02, 0x04, 0x68, 0x6f, 0x73, 0x74, 0x05, 0x62,
	0x6c, 0x6f, 0x63, 0x6b, 0x00, 0x00, 0x01, 0x47, 0x01, 0x67, 0x03, 0x70,
	0x01, 0x03, 0x03, 0x02, 0x00, 0x00, 0x05, 0x03, 0x01, 0x00, 0x01, 0x07,
	0x08, 0x01, 0x04, 0x67, 0x69, 0x76, 0x65, 0x00, 0x02, 0x09, 0x05, 0x01,
	0x03, 0x00, 0x01, 0x01, 0x0a, 0x14, 0x02, 0x0b, 0x00, 0x10, 0x00, 0x41,
	0x00, 0x41, 0x01, 0x36, 0x02, 0x00, 0x0b, 0x06, 0x00, 0xd2, 0x01, 0x24,
	0x00, 0x0b,
}

// refPassedThenTrap is
//
//	(module (import "host" "block" (func $block)) (import "E" "set" (func $set (param funcref))) (memory 1)
//	  (func $run (call $block) (i32.store (i32.const 0) (i32.const 1)))
//	  (func $start (call $set (ref.func $run)) unreachable) (elem declare func $run) (start $start))
var refPassedThenTrap = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x60,
	0x00, 0x00, 0x60, 0x01, 0x70, 0x00, 0x02, 0x16, 0x02, 0x04, 0x68, 0x6f,
	0x73, 0x74, 0x05, 0x62, 0x6c, 0x6f, 0x63, 0x6b, 0x00, 0x00, 0x01, 0x45,
	0x03, 0x73, 0x65, 0x74, 0x00, 0x01, 0x03, 0x03, 0x02, 0x00, 0x00, 0x05,
	0x03, 0x01, 0x00, 0x01, 0x08, 0x01, 0x03, 0x09, 0x05, 0x01, 0x03, 0x00,
	0x01, 0x02, 0x0a, 0x15, 0x02, 0x0b, 0x00, 0x10, 0x00, 0x41, 0x00, 0x41,
	0x01, 0x36, 0x02, 0x00, 0x0b, 0x07, 0x00, 0xd2, 0x02, 0x10, 0x01, 0x00,
	0x0b,
}

// exportsMemory is
//
//	(module (memory (export "mem") 1))
var exportsMemory = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x05, 0x03, 0x01, 0x00,
	0x01, 0x07, 0x07, 0x01, 0x03, 0x6d, 0x65, 0x6d, 0x02, 0x00,
}

// pokesImportedMemory is
//
//	(module (import "X" "mem" (memory 1)) (func (export "poke") (i32.store (i32.const 0) (i32.const 1))))
var pokesImportedMemory = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60,
	0x00, 0x00, 0x02, 0x0a, 0x01, 0x01, 0x58, 0x03, 0x6d, 0x65, 0x6d, 0x02,
	0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x07, 0x08, 0x01, 0x04, 0x70, 0x6f,
	0x6b, 0x65, 0x00, 0x00, 0x0a, 0x0b, 0x01, 0x09, 0x00, 0x41, 0x00, 0x41,
	0x01, 0x36, 0x02, 0x00, 0x0b,
}

func refGroupRuntimes() []struct {
	name string
	cfg  RuntimeConfig
} {
	return []struct {
		name string
		cfg  RuntimeConfig
	}{
		{"compiler", NewRuntimeConfig()},
		{"interpreter", NewRuntimeConfigInterpreter()},
	}
}

func newRefGroupRuntime(t *testing.T, cfg RuntimeConfig) (context.Context, Runtime) {
	ctx := context.Background()
	r := NewRuntimeWithConfig(ctx, cfg)
	t.Cleanup(func() { _ = r.Close(ctx) })
	_, err := r.NewHostModuleBuilder("host").NewFunctionBuilder().
		WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {}), nil, nil).
		Export("block").Instantiate(ctx)
	require.NoError(t, err)
	return ctx, r
}

// requireNotReachedFromClosed has holder call the closed module's function through the reference it holds,
// which traps. Without gc, a module instantiated first takes the closed one's buffer if it was pooled, and
// nothing may land in it. With gc, collections run first, and the reference must still trap rather than
// reach freed code.
func requireNotReachedFromClosed(ctx context.Context, t *testing.T, r Runtime, holder api.Module, gc bool) {
	t.Helper()
	requireCallFromHolder(ctx, t, r, holder, gc, wasmruntime.ErrRuntimeCallClosedModule)
}

// requireCallFromHolder is requireNotReachedFromClosed for a module that never closed, failing to
// instantiate instead, whose reference stays callable (want nil) and must still run against its own memory.
func requireCallFromHolder(ctx context.Context, t *testing.T, r Runtime, holder api.Module, gc bool, want error) {
	t.Helper()
	if gc {
		for range 3 {
			goruntime.GC()
		}
		_, err := holder.ExportedFunction("go").Call(ctx)
		requireErrorOrNil(t, err, want)
		return
	}
	survivor, err := r.InstantiateWithConfig(ctx, lateCallModule,
		NewModuleConfig().WithName("survivor").WithStartFunctions())
	require.NoError(t, err)
	mem := survivor.Memory()
	require.True(t, mem.Write(0, []byte{0xAA, 0xAA, 0xAA, 0xAA}))
	_, err = holder.ExportedFunction("go").Call(ctx)
	requireErrorOrNil(t, err, want)
	got, ok := mem.ReadUint32Le(0)
	require.True(t, ok)
	if got != 0xAAAAAAAA {
		t.Fatalf("a closed module's function, called through a reference another module held, wrote into another instance: got %#x", got)
	}
}

// A reference to a function crosses to another module through a table, a global or a function's
// parameter, and traps once its module closes. The module's memory stays for as long as a call may still be
// running its code -- here until the holder closes too, since nothing reclaims a group of two.
func TestReferenceToAClosedModuleTraps(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		for _, tc := range []struct {
			name       string
			holder     []byte
			holderName string
			leaker     []byte
			give       string
		}{
			{name: "imported table", holder: refTableOwner, holderName: "B", leaker: refIntoImportedTable},
			{name: "function parameter", holder: refTableSetter, holderName: "E", leaker: refPassedAsParam, give: "give"},
			{name: "imported global", holder: refGlobalOwner, holderName: "G", leaker: refIntoImportedGlobal, give: "give"},
		} {
			for _, gc := range []bool{false, true} {
				name := rt.name + "/" + tc.name + "/pool"
				if gc {
					name = rt.name + "/" + tc.name + "/gc"
				}
				t.Run(name, func(t *testing.T) {
					ctx, r := newRefGroupRuntime(t, rt.cfg)
					holder, err := r.InstantiateWithConfig(ctx, tc.holder, NewModuleConfig().WithName(tc.holderName))
					require.NoError(t, err)
					var leakerMem api.Memory
					func() {
						leaker, err := r.InstantiateWithConfig(ctx, tc.leaker, NewModuleConfig().WithName("leaker"))
						require.NoError(t, err)
						if tc.give != "" {
							_, err = leaker.ExportedFunction(tc.give).Call(ctx)
							require.NoError(t, err)
						}
						if !gc {
							leakerMem = leaker.Memory()
						}
						require.NoError(t, leaker.Close(ctx))
					}()

					requireNotReachedFromClosed(ctx, t, r, holder, gc)

					require.NoError(t, holder.Close(ctx))
					if !gc {
						require.Equal(t, uint32(0), leakerMem.Size(), "the closed module's memory outlived every module that could call it")
					}
				})
			}
		}
	}
}

// A start function handed its function to another module and trapped, so the instantiation failed. What a
// failed instantiation did stays done, so its reference was not revoked: it stays callable, and its module
// stays with it.
func TestReferenceKeepsAModuleThatFailedToInstantiate(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx, r := newRefGroupRuntime(t, rt.cfg)
			holder, err := r.InstantiateWithConfig(ctx, refTableSetter, NewModuleConfig().WithName("E"))
			require.NoError(t, err)
			_, err = r.InstantiateWithConfig(ctx, refPassedThenTrap, NewModuleConfig().WithName("leaker"))
			require.Error(t, err)

			requireCallFromHolder(ctx, t, r, holder, true, nil)
		})
	}
}

func requireErrorOrNil(t *testing.T, err, want error) {
	t.Helper()
	if want == nil {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, want)
	}
}

type recordingLinearMemory struct {
	buf   []byte
	freed bool
}

func (m *recordingLinearMemory) Reallocate(size uint64) []byte {
	if uint64(cap(m.buf)) < size {
		m.buf = append(m.buf[:cap(m.buf)], make([]byte, size-uint64(cap(m.buf)))...)
	}
	m.buf = m.buf[:size]
	return m.buf
}

func (m *recordingLinearMemory) Free() { m.freed = true }

// An allocator's memory was freed when its owner closed, though a module that imported it could still
// run against it.
func TestAllocatorMemoryOutlivesItsOwnerWhileImported(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx, r := newRefGroupRuntime(t, rt.cfg)
			var lm *recordingLinearMemory
			allocCtx := api.WithMemoryAllocator(ctx, api.MemoryAllocatorFunc(func(cap, max uint64) api.LinearMemory {
				lm = &recordingLinearMemory{buf: make([]byte, 0, cap)}
				return lm
			}))
			x, err := r.InstantiateWithConfig(allocCtx, exportsMemory, NewModuleConfig().WithName("X"))
			require.NoError(t, err)
			y, err := r.InstantiateWithConfig(ctx, pokesImportedMemory, NewModuleConfig().WithName("Y"))
			require.NoError(t, err)

			require.NoError(t, x.Close(ctx))
			require.False(t, lm.freed, "freed while a module that imported it was open")
			_, err = y.ExportedFunction("poke").Call(ctx)
			require.NoError(t, err)

			require.NoError(t, y.Close(ctx))
			require.True(t, lm.freed, "not freed once nothing held it")
		})
	}
}
