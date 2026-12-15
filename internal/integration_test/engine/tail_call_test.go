package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

var (
	//go:embed testdata/tail_listener.wasm
	tailListenerWasm []byte
	//go:embed testdata/tail_throw_provider.wasm
	tailThrowProviderWasm []byte
	//go:embed testdata/tail_throw.wasm
	tailThrowWasm []byte
)

func tailCallConfigs() map[string]wazy.RuntimeConfig {
	configs := map[string]wazy.RuntimeConfig{"interpreter": wazy.NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = wazy.NewRuntimeConfigCompiler()
	}
	for name, cfg := range configs {
		configs[name] = cfg.WithCoreFeatures(api.CoreFeaturesV3)
	}
	return configs
}

// tailCounts is a listener counting its calls, and those of is_odd and ind_odd.
type tailCounts struct{ before, after, abort, odd int }

func (c *tailCounts) NewFunctionListener(api.FunctionDefinition) api.FunctionListener { return c }

func (c *tailCounts) Before(_ context.Context, _ api.Module, def api.FunctionDefinition, _ []uint64, _ api.StackIterator) {
	c.before++
	if name := def.Name(); name == "is_odd" || name == "ind_odd" {
		c.odd++
	}
}

func (c *tailCounts) After(context.Context, api.Module, api.FunctionDefinition, []uint64) { c.after++ }

func (c *tailCounts) Abort(context.Context, api.Module, api.FunctionDefinition, error) { c.abort++ }

// TestTailCallListener checks a listener sees every function a tail call
// enters, and each Before has its After.
func TestTailCallListener(t *testing.T) {
	for name, cfg := range tailCallConfigs() {
		for _, fn := range []string{"run", "run_indirect"} {
			t.Run(name+"/"+fn, func(t *testing.T) {
				c := &tailCounts{}
				ctx := api.WithFunctionListenerFactory(context.Background(), c)
				r := wazy.NewRuntimeWithConfig(ctx, cfg)
				defer r.Close(ctx)
				m, err := r.Instantiate(ctx, tailListenerWasm)
				require.NoError(t, err)
				res, err := m.ExportedFunction(fn).Call(ctx, 1000)
				require.NoError(t, err)
				require.Equal(t, []uint64{1}, res)
				require.Equal(t, tailCounts{before: 1001, after: 1001, odd: 500}, *c)
			})
		}
	}
}

// TestTailCallLeavesHandlers checks what a tail-called function throws passes
// by the try_table around the tail call, whether the tail call replaces the
// frame or runs as a call: to an import, to another module's function, or
// with a listener.
func TestTailCallLeavesHandlers(t *testing.T) {
	for name, cfg := range tailCallConfigs() {
		for _, listened := range []bool{false, true} {
			sub := name
			if listened {
				sub += "/listened"
			}
			t.Run(sub, func(t *testing.T) {
				ctx := context.Background()
				if listened {
					ctx = api.WithFunctionListenerFactory(ctx, &tailCounts{})
				}
				r := wazy.NewRuntimeWithConfig(ctx, cfg)
				defer r.Close(ctx)
				_, err := r.InstantiateWithConfig(ctx, tailThrowProviderWasm, wazy.NewModuleConfig().WithName("p"))
				require.NoError(t, err)
				m, err := r.Instantiate(ctx, tailThrowWasm)
				require.NoError(t, err)
				for _, fn := range []string{"import", "other_module", "local", "local_ref"} {
					res, err := m.ExportedFunction(fn).Call(ctx)
					require.NoError(t, err, "%s listened=%v", fn, listened)
					require.Equal(t, []uint64{2}, res, "%s listened=%v", fn, listened)
				}
			})
		}
	}
}
