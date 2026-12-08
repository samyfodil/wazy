package gc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

//go:embed testdata/closedroot.wasm
var closedRootWasm []byte

// TestCollectorScansAClosedModule closes a module while a call of its own is blocked, then has another module
// churn the heap. The blocked call reads what only its module's global names once it resumes, so a collection
// must count the globals of a module that closed while it may still run.
func TestCollectorScansAClosedModule(t *testing.T) {
	forEachEngine(t, func(t *testing.T, config wazy.RuntimeConfig) {
		ctx := context.Background()
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)

		entered, release := make(chan struct{}), make(chan struct{})
		reported := make(chan uint32, 1)
		b := r.NewHostModuleBuilder("host")
		b.NewFunctionBuilder().
			WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
				close(entered)
				<-release
			}), nil, nil).
			Export("block")
		b.NewFunctionBuilder().
			WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
				reported <- api.DecodeU32(stack[0])
			}), []api.ValueType{api.ValueTypeI32}, nil).
			Export("report")
		_, err := b.Instantiate(ctx)
		require.NoError(t, err)

		compiled, err := r.CompileModule(ctx, closedRootWasm)
		require.NoError(t, err)
		keeper, err := r.InstantiateModule(ctx, compiled, wazy.NewModuleConfig().WithName("keeper"))
		require.NoError(t, err)
		churner, err := r.InstantiateModule(ctx, compiled, wazy.NewModuleConfig().WithName("churner"))
		require.NoError(t, err)

		_, err = keeper.ExportedFunction("keep").Call(ctx, 7)
		require.NoError(t, err)
		// A call's stack is scanned whole, so a later call that runs on the same pooled one would still show
		// the struct: these overwrite where keep left it.
		_, err = keeper.ExportedFunction("churn").Call(ctx, 16)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			_, err := keeper.ExportedFunction("block_report").Call(ctx)
			done <- err
		}()
		<-entered
		require.NoError(t, keeper.Close(ctx))

		const churn = 200_000
		_, err = churner.ExportedFunction("churn").Call(ctx, churn)
		require.NoError(t, err)
		require.True(t, churner.(*wasm.ModuleInstance).GCLiveObjects() < churn/2, "nothing was collected")

		close(release)
		// The call ends with the module's exit error, since it closed meanwhile, but only after reporting.
		err = <-done
		select {
		case got := <-reported:
			require.Equal(t, uint32(7), got)
		default:
			t.Fatalf("the call ended without reading the struct back: %v", err)
		}
	})
}
