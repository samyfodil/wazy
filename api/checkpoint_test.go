package api_test

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// snapshotEngines are the runtimes the snapshot tests run on: the interpreter restores into a frame that
// is still running, and the compiler into any frame it captured.
func snapshotEngines() map[string]wazy.RuntimeConfig {
	return map[string]wazy.RuntimeConfig{
		"compiler":    wazy.NewRuntimeConfig().WithCoreFeatures(api.CoreFeaturesV3),
		"interpreter": wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3),
	}
}

func TestSnapshotNestedWasmInvocation(t *testing.T) {
	for name, cfg := range snapshotEngines() {
		t.Run(name, func(t *testing.T) { testSnapshotNestedWasmInvocation(t, cfg) })
	}
}

func testSnapshotNestedWasmInvocation(t *testing.T, cfg wazy.RuntimeConfig) {
	ctx := context.Background()

	rt := wazy.NewRuntimeWithConfig(ctx, cfg)
	defer rt.Close(ctx)

	sidechannel := 0

	b := rt.NewHostModuleBuilder("example")
	wazy.HostFunc1(b.NewFunctionBuilder(), func(ctx context.Context, mod api.Module, snapshotPtr uint32) int32 {
		defer func() {
			sidechannel = 10
		}()
		snapshot := api.GetSnapshotter(ctx).Snapshot()
		snapshots := ctx.Value(snapshotsKey{}).(*[]api.Snapshot)
		idx := len(*snapshots)
		*snapshots = append(*snapshots, snapshot)
		ok := mod.Memory().WriteUint32Le(snapshotPtr, uint32(idx))
		require.True(t, ok)

		_, err := mod.ExportedFunction("restore").Call(ctx, uint64(snapshotPtr))
		require.NoError(t, err)

		return 2
	}).Export("snapshot")
	wazy.HostProc1(b.NewFunctionBuilder(), func(ctx context.Context, mod api.Module, snapshotPtr uint32) {
		idx, ok := mod.Memory().ReadUint32Le(snapshotPtr)
		require.True(t, ok)
		snapshots := ctx.Value(snapshotsKey{}).(*[]api.Snapshot)
		snapshot := (*snapshots)[idx]

		snapshot.Restore([]uint64{12})
	}).Export("restore")
	_, err := b.Instantiate(ctx)
	require.NoError(t, err)

	mod, err := rt.Instantiate(ctx, snapshotWasm)
	require.NoError(t, err)

	var snapshots []api.Snapshot
	ctx = context.WithValue(ctx, snapshotsKey{}, &snapshots)
	ctx = api.WithSnapshotter(ctx)

	snapshotPtr := uint64(0)
	res, err := mod.ExportedFunction("snapshot").Call(ctx, snapshotPtr)
	require.NoError(t, err)
	// return value from restore
	require.Equal(t, uint64(12), res[0])
	// Host function defers within the call stack work fine
	require.Equal(t, 10, sidechannel)
}

func TestSnapshotMultipleWasmInvocations(t *testing.T) {
	for name, cfg := range snapshotEngines() {
		t.Run(name, func(t *testing.T) { testSnapshotMultipleWasmInvocations(t, cfg) })
	}
}

func testSnapshotMultipleWasmInvocations(t *testing.T, cfg wazy.RuntimeConfig) {
	ctx := context.Background()

	rt := wazy.NewRuntimeWithConfig(ctx, cfg)
	defer rt.Close(ctx)

	b := rt.NewHostModuleBuilder("example")
	wazy.HostFunc1(b.NewFunctionBuilder(), func(ctx context.Context, mod api.Module, snapshotPtr uint32) int32 {
		snapshot := api.GetSnapshotter(ctx).Snapshot()
		snapshots := ctx.Value(snapshotsKey{}).(*[]api.Snapshot)
		idx := len(*snapshots)
		*snapshots = append(*snapshots, snapshot)
		ok := mod.Memory().WriteUint32Le(snapshotPtr, uint32(idx))
		require.True(t, ok)

		return 0
	}).Export("snapshot")
	wazy.HostProc1(b.NewFunctionBuilder(), func(ctx context.Context, mod api.Module, snapshotPtr uint32) {
		idx, ok := mod.Memory().ReadUint32Le(snapshotPtr)
		require.True(t, ok)
		snapshots := ctx.Value(snapshotsKey{}).(*[]api.Snapshot)
		snapshot := (*snapshots)[idx]

		snapshot.Restore([]uint64{12})
	}).Export("restore")
	_, err := b.Instantiate(ctx)
	require.NoError(t, err)

	mod, err := rt.Instantiate(ctx, snapshotWasm)
	require.NoError(t, err)

	var snapshots []api.Snapshot
	ctx = context.WithValue(ctx, snapshotsKey{}, &snapshots)
	ctx = api.WithSnapshotter(ctx)

	snapshotPtr := uint64(0)
	res, err := mod.ExportedFunction("snapshot").Call(ctx, snapshotPtr)
	require.NoError(t, err)
	// snapshot returned zero
	require.Equal(t, uint64(0), res[0])

	// Fails, snapshot and restore are called from different wasm invocations. Currently, this
	// results in a panic.
	err = require.CapturePanic(func() {
		_, _ = mod.ExportedFunction("restore").Call(ctx, snapshotPtr)
	})
	require.EqualError(t, err, "unhandled snapshot restore, this generally indicates restore was called from a different "+
		"exported function invocation than snapshot")
}

//go:embed testdata/snapshot_restore.wasm
var snapshotRestoreWasm []byte

// TestSnapshotRestore covers where a restore resumes: after the host call the snapshot was taken in, with the
// stack that call would have returned, however often the snapshot is restored and however the call was made.
func TestSnapshotRestore(t *testing.T) {
	for name, cfg := range snapshotEngines() {
		t.Run(name, func(t *testing.T) {
			ctx := api.WithSnapshotter(context.Background())
			rt := wazy.NewRuntimeWithConfig(ctx, cfg)
			defer rt.Close(ctx)

			var snap api.Snapshot
			b := rt.NewHostModuleBuilder("example")
			wazy.HostFunc2(b.NewFunctionBuilder(), func(ctx context.Context, _ api.Module, a, b uint32) int32 {
				require.Equal(t, [2]uint32{7, 8}, [2]uint32{a, b})
				snap = api.GetSnapshotter(ctx).Snapshot()
				return 0
			}).Export("snap")
			wazy.HostFunc2(b.NewFunctionBuilder(), func(ctx context.Context, _ api.Module, a, b uint32) int32 {
				api.GetSnapshotter(ctx).Snapshot().Restore([]uint64{uint64(a + b)})
				return 0
			}).Export("snapnow")
			wazy.HostProc1(b.NewFunctionBuilder(), func(_ context.Context, _ api.Module, v uint32) {
				snap.Restore([]uint64{uint64(v - 1000 + 1)})
			}).Export("restore")
			_, err := b.Instantiate(ctx)
			require.NoError(t, err)
			mod, err := rt.Instantiate(ctx, snapshotRestoreWasm)
			require.NoError(t, err)

			for _, tc := range []struct {
				export string
				want   uint64
			}{
				// 1000 at first, then 1001 and 1002 from the two restores, and the global counts all three.
				{"twice", 1002 + 300},
				{"tail_indirect", 1000 + 15},
				{"tail_ref", 1000 + 15},
			} {
				res, err := mod.ExportedFunction(tc.export).Call(ctx)
				require.NoError(t, err, tc.export)
				require.Equal(t, []uint64{tc.want}, res, tc.export)
			}
		})
	}
}

// TestSnapshotRestoreNotInAHostCall covers a snapshot taken in a function listener, whose top frame is a wasm
// function rather than a host call: the interpreter has no call to return from, so the restore fails loudly.
func TestSnapshotRestoreNotInAHostCall(t *testing.T) {
	ctx := api.WithSnapshotter(context.Background())
	ctx = api.WithFunctionListenerFactory(ctx, api.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) api.FunctionListener {
		if def.Name() != "snapnow" {
			return nil
		}
		return api.FunctionListenerFunc(func(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ []uint64, _ api.StackIterator) {
			api.GetSnapshotter(ctx).Snapshot().Restore([]uint64{1})
		})
	}))
	rt := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3))
	defer rt.Close(ctx)

	b := rt.NewHostModuleBuilder("example")
	snap := func(context.Context, api.Module, uint32, uint32) int32 { return 0 }
	wazy.HostFunc2(b.NewFunctionBuilder(), snap).Export("snap")
	wazy.HostFunc2(b.NewFunctionBuilder(), snap).Export("snapnow")
	wazy.HostProc1(b.NewFunctionBuilder(), func(context.Context, api.Module, uint32) {}).Export("restore")
	_, err := b.Instantiate(ctx)
	require.NoError(t, err)
	mod, err := rt.Instantiate(ctx, snapshotRestoreWasm)
	require.NoError(t, err)

	// tail_indirect calls $tail_indirect, which tail calls snapnow: its listener sees both wasm frames. A
	// restore no frame takes goes on up, as one for an outer invocation does.
	err = require.CapturePanic(func() {
		_, _ = mod.ExportedFunction("tail_indirect").Call(ctx)
	})
	require.EqualError(t, err, "unhandled snapshot restore, this generally indicates restore was called from a different "+
		"exported function invocation than snapshot")
}
