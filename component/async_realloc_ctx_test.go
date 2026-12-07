package component_test

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

//go:embed testdata/async_realloc_ctx.wasm
var asyncReallocCtxWasm []byte

// A result is stored through the caller's realloc run as a task of its
// own, whether an async import resolves it during the call or after it
// returned, or a sync import returns it: the realloc finds its context slot
// empty, not holding what its caller set.
func TestReallocRunsAsItsOwnTask(t *testing.T) {
	t.Run("later", func(t *testing.T) { reallocRunsAsItsOwnTask(t, "run-async", true) })
	t.Run("at once", func(t *testing.T) { reallocRunsAsItsOwnTask(t, "run-async", false) })
	t.Run("sync", func(t *testing.T) { reallocRunsAsItsOwnTask(t, "run-sync", false) })
}

func reallocRunsAsItsOwnTask(t *testing.T, export string, later bool) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var inst *component.Instance
	in, err := component.Instantiate(ctx, r, asyncReallocCtxWasm,
		component.WithInstanceHook(func(i *component.Instance) { inst = i }),
		component.WithAsyncImport("get", "",
			func(_ context.Context, _ []component.Value, call *component.AsyncCall) error {
				if !later {
					call.Resolve([]component.Value{[]byte("late")})
					return nil
				}
				post := inst.Hold()
				go post(func() error {
					call.Resolve([]component.Value{[]byte("late")})
					return nil
				})
				return nil
			},
			nil, []component.TypeDesc{component.ListDesc{Element: component.Prim("u8")}}),
		component.WithImport("get-sync", "",
			func(context.Context, []component.Value) ([]component.Value, error) {
				return []component.Value{[]byte("late")}, nil
			},
			nil, []component.TypeDesc{component.ListDesc{Element: component.Prim("u8")}}))
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer in.Close(ctx)
	res, err := in.Call(ctx, export)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if got, _ := res[0].([]byte); string(got) != "late" {
		t.Fatalf("%s = %#v, want \"late\"", export, res)
	}
}
