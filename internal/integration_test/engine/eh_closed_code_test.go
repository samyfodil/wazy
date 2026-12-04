package adhoc

import (
	"context"
	_ "embed"
	"runtime"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/eh_closed_thrower.wasm
var ehClosedThrowerWasm []byte

//go:embed testdata/eh_closed_forwarder.wasm
var ehClosedForwarderWasm []byte

//go:embed testdata/eh_closed_catcher.wasm
var ehClosedCatcherWasm []byte

//go:embed testdata/eh_closed_own.wasm
var ehClosedOwnWasm []byte

// ehClosedConfigs are the engines a throw has to unwind the same way in: the compiler's, with optimized
// code from the start and with code tiered up as soon as it runs, and the interpreter's.
func ehClosedConfigs(t *testing.T, run func(t *testing.T, config wazy.RuntimeConfig)) {
	config := func(c wazy.RuntimeConfig) wazy.RuntimeConfig { return c.WithCoreFeatures(api.CoreFeaturesV3) }
	t.Run("interpreter", func(t *testing.T) { run(t, config(wazy.NewRuntimeConfigInterpreter())) })
	if !platform.CompilerSupported() {
		return
	}
	t.Run("optimizer", func(t *testing.T) { run(t, config(wazy.NewRuntimeConfigCompiler().WithTiering(false))) })
	t.Run("tiered", func(t *testing.T) {
		defer native.TierUpEagerlyForTesting(1)()
		run(t, config(wazy.NewRuntimeConfigCompiler().WithTiering(true)))
	})
}

// A closed module's code still runs where a module that imported its functions calls them, and a throw
// from there has to unwind its frames to reach the importer's catch. Closing the module used to make the
// compiler's unwinder lose them, so the exception escaped as uncaught.
func TestExceptionUnwindsThroughAClosedImport(t *testing.T) {
	ehClosedConfigs(t, func(t *testing.T, config wazy.RuntimeConfig) {
		ctx := context.Background()
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		for _, m := range []struct {
			name string
			bin  []byte
		}{{"thrower", ehClosedThrowerWasm}, {"forwarder", ehClosedForwarderWasm}} {
			_, err := r.InstantiateWithConfig(ctx, m.bin, wazy.NewModuleConfig().WithName(m.name))
			require.NoError(t, err)
		}
		catcher, err := r.InstantiateWithConfig(ctx, ehClosedCatcherWasm, wazy.NewModuleConfig().WithName("catcher"))
		require.NoError(t, err)
		run := catcher.ExportedFunction("run")
		for range 3 {
			res, err := run.Call(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{1}, res)
		}

		require.NoError(t, r.Module("forwarder").Close(ctx))
		runtime.GC()
		res, err := run.Call(ctx)
		require.NoError(t, err)
		require.Equal(t, []uint64{1}, res)
	})
}

// An instance keeps running its code after its CompiledModule closes, so a throw in it has to unwind its
// own frames still. Closing the CompiledModule used to make the compiler's unwinder lose them.
func TestExceptionUnwindsAfterItsCompiledModuleCloses(t *testing.T) {
	ehClosedConfigs(t, func(t *testing.T, config wazy.RuntimeConfig) {
		ctx := context.Background()
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		_, err := r.InstantiateWithConfig(ctx, ehClosedThrowerWasm, wazy.NewModuleConfig().WithName("thrower"))
		require.NoError(t, err)
		compiled, err := r.CompileModule(ctx, ehClosedOwnWasm)
		require.NoError(t, err)
		m, err := r.InstantiateModule(ctx, compiled, wazy.NewModuleConfig())
		require.NoError(t, err)
		run := m.ExportedFunction("run")
		for range 3 {
			res, err := run.Call(ctx)
			require.NoError(t, err)
			require.Equal(t, []uint64{1}, res)
		}

		require.NoError(t, compiled.Close(ctx))
		runtime.GC()
		res, err := run.Call(ctx)
		require.NoError(t, err)
		require.Equal(t, []uint64{1}, res)
	})
}
