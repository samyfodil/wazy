package wazy

import (
	"context"
	"errors"
	goruntime "runtime"
	"testing"
	"time"
	"weak"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
	"github.com/samyfodil/wazy/sys"
)

var (
	// (module (import "host" "block" (func $block)) (import "caller" "t" (table 2 funcref)) (memory 1 1)
	//   (func $run (call $block) (i32.store (i32.const 0) (i32.const 42))) (elem (i32.const 0) func $run))
	blockingStorerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{}},
		ImportSection: []wasm.Import{
			{Module: "host", Name: "block", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "caller", Name: "t", Type: wasm.ExternTypeTable, DescTable: wasm.Table{Min: 2, Type: wasm.RefTypeFuncref}},
		},
		MemorySection:   []wasm.Memory{{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{Body: []byte{
			wasm.OpcodeCall, 0,
			wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 42, wasm.OpcodeI32Store, 2, 0, wasm.OpcodeEnd,
		}}},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.NewConstantExpressionFromI32(0), TableIndex: 0, Init: []wasm.Index{1},
			Type: wasm.RefTypeFuncref, Mode: wasm.ElementModeActive,
		}},
	})

	// (module (import "host" "jump" (func $jump)) (type $r (func (result i32))) (table (export "t") 2 funcref)
	//   (func (export "go") (result i32) (local $r i32)
	//     (if (i32.eqz (local.tee $r (call_indirect (type $r) (i32.const 0)))) (then (call $jump)))
	//     (local.get $r)))
	jumpingCallerModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{}, {Results: []wasm.ValueType{wasm.ValueTypeI32}}},
		ImportSection: []wasm.Import{
			{Module: "host", Name: "jump", Type: wasm.ExternTypeFunc, DescFunc: 0},
		},
		TableSection:    []wasm.Table{{Min: 2, Type: wasm.RefTypeFuncref}},
		FunctionSection: []wasm.Index{1},
		CodeSection: []wasm.Code{{
			LocalTypes: []wasm.ValueType{wasm.ValueTypeI32},
			Body: []byte{
				wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 1, 0,
				wasm.OpcodeLocalTee, 0, wasm.OpcodeI32Eqz,
				wasm.OpcodeIf, 0x40, wasm.OpcodeCall, 0, wasm.OpcodeEnd,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeEnd,
			},
		}},
		ExportSection: []wasm.Export{
			{Name: "t", Type: wasm.ExternTypeTable, Index: 0},
			{Name: "go", Type: wasm.ExternTypeFunc, Index: 1},
		},
	})

	// (module (import "host" "snap" (func $snap (result i32))) (import "caller" "t" (table 2 funcref))
	//   (memory 1 1)
	//   (func $run (result i32) (local $r i32)
	//     (local.set $r (call $snap))
	//     (i32.store (i32.const 0) (i32.add (local.get $r) (i32.const 40)))
	//     (local.get $r))
	//   (elem (i32.const 0) func $run))
	snapshottingModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{Results: []wasm.ValueType{wasm.ValueTypeI32}}},
		ImportSection: []wasm.Import{
			{Module: "host", Name: "snap", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "caller", Name: "t", Type: wasm.ExternTypeTable, DescTable: wasm.Table{Min: 2, Type: wasm.RefTypeFuncref}},
		},
		MemorySection:   []wasm.Memory{{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{
			LocalTypes: []wasm.ValueType{wasm.ValueTypeI32},
			Body: []byte{
				wasm.OpcodeCall, 0, wasm.OpcodeLocalSet, 0,
				wasm.OpcodeI32Const, 0, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 40, wasm.OpcodeI32Add,
				wasm.OpcodeI32Store, 2, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeEnd,
			},
		}},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.NewConstantExpressionFromI32(0), TableIndex: 0, Init: []wasm.Index{1},
			Type: wasm.RefTypeFuncref, Mode: wasm.ElementModeActive,
		}},
	})

	// (module (import "host" "snap" (func $snap (result i32))) (import "host" "jump" (func $jump))
	//   (import "caller" "t" (table 2 funcref)) (memory 1 1)
	//   (func $run (result i32) (local $r i32)
	//     (local.set $r (call $snap))
	//     (if (i32.eqz (local.get $r)) (then (call $jump)))
	//     (i32.store (i32.const 0) (i32.add (local.get $r) (i32.const 40)))
	//     (local.get $r))
	//   (elem (i32.const 0) func $run))
	snapshotJumpingModule = binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{{Results: []wasm.ValueType{wasm.ValueTypeI32}}, {}},
		ImportSection: []wasm.Import{
			{Module: "host", Name: "snap", Type: wasm.ExternTypeFunc, DescFunc: 0},
			{Module: "host", Name: "jump", Type: wasm.ExternTypeFunc, DescFunc: 1},
			{Module: "caller", Name: "t", Type: wasm.ExternTypeTable, DescTable: wasm.Table{Min: 2, Type: wasm.RefTypeFuncref}},
		},
		MemorySection:   []wasm.Memory{{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{{
			LocalTypes: []wasm.ValueType{wasm.ValueTypeI32},
			Body: []byte{
				wasm.OpcodeCall, 0, wasm.OpcodeLocalSet, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Eqz, wasm.OpcodeIf, 0x40, wasm.OpcodeCall, 1, wasm.OpcodeEnd,
				wasm.OpcodeI32Const, 0, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 40, wasm.OpcodeI32Add,
				wasm.OpcodeI32Store, 2, 0,
				wasm.OpcodeLocalGet, 0, wasm.OpcodeEnd,
			},
		}},
		ElementSection: []wasm.ElementSegment{{
			OffsetExpr: wasm.NewConstantExpressionFromI32(0), TableIndex: 0, Init: []wasm.Index{2},
			Type: wasm.RefTypeFuncref, Mode: wasm.ElementModeActive,
		}},
	})
)

// reclaimBound is how many closed modules a churn may leave alive: a reclaim runs once a group has 64 zombies,
// and more may close while it does.
const reclaimBound = 128

// churnReclaims closes n instances of storerModule whose function went into slot 1 of caller's table, which is
// what asks for reclaims, and returns the closed instances.
func churnReclaims(ctx context.Context, t *testing.T, r Runtime, caller api.Module, n int) []weak.Pointer[wasm.ModuleInstance] {
	t.Helper()
	compiled, err := r.CompileModule(ctx, storerModule)
	require.NoError(t, err)
	tbl := caller.ExportedTable("t")
	closed := make([]weak.Pointer[wasm.ModuleInstance], 0, n)
	for range n {
		m, err := r.InstantiateModule(ctx, compiled, NewModuleConfig().WithName(""))
		require.NoError(t, err)
		require.True(t, tbl.SetFunction(1, m.ExportedFunction("store")))
		require.NoError(t, m.Close(ctx))
		closed = append(closed, weak.Make(m.(*wasm.ModuleInstance)))
	}
	return closed
}

// waitReclaimed collects garbage until at most reclaimBound of closed are alive. Reclaims run on a goroutine
// of their own, so it polls.
func waitReclaimed(t *testing.T, closed []weak.Pointer[wasm.ModuleInstance]) {
	t.Helper()
	live := 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		goruntime.GC()
		live = 0
		for _, p := range closed {
			if p.Value() != nil {
				live++
			}
		}
		if live <= reclaimBound {
			return
		}
	}
	t.Fatalf("%d of %d closed modules are still alive", live, len(closed))
}

// A long-lived module whose host installs short-lived modules' functions in its table and closes them again
// keeps none of them: unkernel's JIT does this once per block.
func TestReclaimDropsClosedModules(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, rt.cfg)
			defer r.Close(ctx)

			caller, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
			require.NoError(t, err)
			compiled, err := r.CompileModule(ctx, storerModule)
			require.NoError(t, err)
			tbl := caller.ExportedTable("t")
			call := caller.ExportedFunction("call")

			const n = 1000
			closed := make([]weak.Pointer[wasm.ModuleInstance], 0, n)
			for range n {
				m, err := r.InstantiateModule(ctx, compiled, NewModuleConfig().WithName(""))
				require.NoError(t, err)
				require.True(t, tbl.SetFunction(0, m.ExportedFunction("store")))
				_, err = call.Call(ctx)
				require.NoError(t, err)
				require.NoError(t, m.Close(ctx))
				closed = append(closed, weak.Make(m.(*wasm.ModuleInstance)))
			}
			_, err = call.Call(ctx)
			require.ErrorIs(t, err, wasmruntime.ErrRuntimeCallClosedModule)
			waitReclaimed(t, closed)

			// What was dropped left its reference behind, revoked.
			for range 3 {
				goruntime.GC()
			}
			_, err = call.Call(ctx)
			require.ErrorIs(t, err, wasmruntime.ErrRuntimeCallClosedModule)
		})
	}
}

// A call already running a module's code when the module closes finishes, however many reclaims run
// meanwhile, and the module goes once the call has left it.
func TestReclaimKeepsAModuleARunningCallIsIn(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, rt.cfg)
			defer r.Close(ctx)

			entered, release := make(chan struct{}), make(chan struct{})
			_, err := r.NewHostModuleBuilder("host").NewFunctionBuilder().
				WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
					close(entered)
					<-release
				}), nil, nil).
				Export("block").Instantiate(ctx)
			require.NoError(t, err)
			caller, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
			require.NoError(t, err)
			blocked, err := r.InstantiateWithConfig(ctx, blockingStorerModule, NewModuleConfig().WithName("blocked"))
			require.NoError(t, err)
			mem := blocked.Memory()

			done := make(chan error, 1)
			go func() {
				_, err := caller.ExportedFunction("call").Call(ctx)
				done <- err
			}()
			<-entered
			require.NoError(t, blocked.Close(ctx))
			waitReclaimed(t, churnReclaims(ctx, t, r, caller, 500))

			// Had a reclaim dropped the module, its memory would be back in the pool for this one.
			survivor, err := r.InstantiateWithConfig(ctx, memoryOwnerModule, NewModuleConfig().WithName("survivor"))
			require.NoError(t, err)
			require.True(t, survivor.Memory().WriteUint32Le(0, 0xAAAAAAAA))
			require.Equal(t, uint32(65536), mem.Size())

			close(release)
			require.NoError(t, <-done)
			got, ok := mem.ReadUint32Le(0)
			require.True(t, ok)
			require.Equal(t, uint32(42), got)
			got, ok = survivor.Memory().ReadUint32Le(0)
			require.True(t, ok)
			require.Equal(t, uint32(0xAAAAAAAA), got)

			// The call left: the next reclaims drop the module, and with it its memory.
			for deadline := time.Now().Add(10 * time.Second); mem.Size() != 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the module outlived the call that was running it")
				}
				churnReclaims(ctx, t, r, caller, 100)
			}
		})
	}
}

// A snapshot taken in a frame of a module runs that frame again when restored, from a frame it called or, on
// the compiler, after it returned and only the snapshot holds it: a reclaim must keep the module either way.
func TestReclaimKeepsAModuleASnapshotIsIn(t *testing.T) {
	for _, shape := range []struct {
		name   string
		module []byte
		// interpreter is whether the interpreter can restore it: its frames run on nested Go calls, so it
		// cannot resume one whose Go call has returned.
		interpreter bool
	}{
		{"live frame", snapshotJumpingModule, true},
		{"returned frame", snapshottingModule, false},
	} {
		for _, rt := range refGroupRuntimes() {
			// Without a compiler, the compiler's runtime is the interpreter.
			interpreted := rt.name == "interpreter" || !platform.CompilerSupported()
			if interpreted && !shape.interpreter {
				continue
			}
			t.Run(shape.name+"/"+rt.name, func(t *testing.T) {
				ctx := api.WithSnapshotter(context.Background())
				r := NewRuntimeWithConfig(ctx, rt.cfg)
				defer r.Close(ctx)

				var snap api.Snapshot
				var snapper api.Module
				var mem api.Memory
				var caller api.Module
				b := r.NewHostModuleBuilder("host")
				b.NewFunctionBuilder().
					WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
						snap = api.GetSnapshotter(ctx).Snapshot()
						stack[0] = 0
					}), nil, []api.ValueType{api.ValueTypeI32}).
					Export("snap")
				b.NewFunctionBuilder().
					WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, _ []uint64) {
						// The frame that took snap has returned; only the snapshot holds it now.
						require.NoError(t, snapper.Close(ctx))
						snapper = nil
						waitReclaimed(t, churnReclaims(ctx, t, r, caller, 500))
						require.Equal(t, uint32(65536), mem.Size())
						snap.Restore([]uint64{1})
					}), nil, nil).
					Export("jump")
				_, err := b.Instantiate(ctx)
				require.NoError(t, err)
				caller, err = r.InstantiateWithConfig(ctx, jumpingCallerModule, NewModuleConfig().WithName("caller"))
				require.NoError(t, err)
				snapper, err = r.InstantiateWithConfig(ctx, shape.module, NewModuleConfig().WithName("snapper"))
				require.NoError(t, err)
				mem = snapper.Memory()

				res, err := caller.ExportedFunction("go").Call(ctx)
				require.NoError(t, err)
				require.Equal(t, []uint64{1}, res)
				got, ok := mem.ReadUint32Le(0)
				require.True(t, ok)
				require.Equal(t, uint32(41), got)
			})
		}
	}
}

// A reclaim drops a module from its group, not from the Go references to it: a module that imported one of
// its functions still calls it, against its memory, and a host holding one of its functions finds it closed,
// as before.
func TestReclaimLeavesImportsOfAModule(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, rt.cfg)
			defer r.Close(ctx)

			caller, err := r.InstantiateWithConfig(ctx, tableCallerModule, NewModuleConfig().WithName("caller"))
			require.NoError(t, err)
			inner, err := r.InstantiateWithConfig(ctx, storerModule, NewModuleConfig().WithName("inner"))
			require.NoError(t, err)
			require.True(t, caller.ExportedTable("t").SetFunction(0, inner.ExportedFunction("store")))
			importer, err := r.InstantiateWithConfig(ctx, storeCallerModule, NewModuleConfig().WithName("importer"))
			require.NoError(t, err)
			mem, held := inner.Memory(), inner.ExportedFunction("store")
			require.NoError(t, inner.Close(ctx))
			waitReclaimed(t, churnReclaims(ctx, t, r, caller, 500))

			_, err = importer.ExportedFunction("store").Call(ctx)
			require.NoError(t, err)
			got, ok := mem.ReadUint32Le(0)
			require.True(t, ok)
			require.Equal(t, uint32(42), got)

			_, err = held.Call(ctx)
			require.Error(t, err)
			_, err = caller.ExportedFunction("call").Call(ctx)
			require.ErrorIs(t, err, wasmruntime.ErrRuntimeCallClosedModule)
		})
	}
}

// (module (import "host" "block" (func $block)) (table (export "t") 1 funcref)
//
//	(func (export "run") (call $block) (call_indirect (i32.const 0))))
var blockingTableCallerModule = binaryencoding.EncodeModule(&wasm.Module{
	TypeSection:     []wasm.FunctionType{{}},
	ImportSection:   []wasm.Import{{Module: "host", Name: "block", Type: wasm.ExternTypeFunc, DescFunc: 0}},
	TableSection:    []wasm.Table{{Min: 1, Type: wasm.RefTypeFuncref}},
	FunctionSection: []wasm.Index{0},
	CodeSection: []wasm.Code{{Body: []byte{
		wasm.OpcodeCall, 0, wasm.OpcodeI32Const, 0, wasm.OpcodeCallIndirect, 0, 0, wasm.OpcodeEnd,
	}}},
	ExportSection: []wasm.Export{
		{Name: "t", Type: wasm.ExternTypeTable, Index: 0},
		{Name: "run", Type: wasm.ExternTypeFunc, Index: 1},
	},
})

// A call that reaches a revoked reference after its own module closed ends with that module's exit error,
// as one that its module's close stopped anywhere else does.
func TestRevokedCallInAClosedModuleEndsWithItsExitError(t *testing.T) {
	for _, rt := range refGroupRuntimes() {
		t.Run(rt.name, func(t *testing.T) {
			ctx := context.Background()
			r := NewRuntimeWithConfig(ctx, rt.cfg)
			defer r.Close(ctx)

			entered, release := make(chan struct{}), make(chan struct{})
			_, err := r.NewHostModuleBuilder("host").NewFunctionBuilder().
				WithGoFunction(api.GoFunc(func(context.Context, []uint64) {
					close(entered)
					<-release
				}), nil, nil).Export("block").Instantiate(ctx)
			require.NoError(t, err)
			caller, err := r.InstantiateWithConfig(ctx, blockingTableCallerModule, NewModuleConfig().WithName("caller"))
			require.NoError(t, err)
			inner, err := r.InstantiateWithConfig(ctx, storerModule, NewModuleConfig().WithName("inner"))
			require.NoError(t, err)
			require.True(t, caller.ExportedTable("t").SetFunction(0, inner.ExportedFunction("store")))

			done := make(chan error, 1)
			go func() {
				_, err := caller.ExportedFunction("run").Call(ctx)
				done <- err
			}()
			<-entered
			require.NoError(t, inner.Close(ctx))
			require.NoError(t, caller.CloseWithExitCode(ctx, 3))
			close(release)
			err = <-done
			var exit *sys.ExitError
			require.True(t, errors.As(err, &exit), "got %v", err)
			require.Equal(t, uint32(3), exit.ExitCode())
		})
	}
}
