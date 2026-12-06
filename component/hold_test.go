package component_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

// holdGet is await_import.wasm's "get" import, completed by work held open
// with Hold and posted from another goroutine once release closes.
func holdGet(inst **component.Instance, release chan struct{}, post func(call *component.AsyncCall) func() error) component.Option {
	return component.WithAsyncImport("get", "",
		func(_ context.Context, _ []component.Value, call *component.AsyncCall) error {
			done := (*inst).Hold()
			go func() {
				<-release
				done(post(call))
			}()
			return nil
		},
		nil, []component.TypeDesc{component.PrimitiveDesc{Prim: "u32"}})
}

func instantiateHold(t *testing.T, release chan struct{}, post func(call *component.AsyncCall) func() error) *component.Instance {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	t.Cleanup(func() { r.Close(ctx) })
	var inst *component.Instance
	in, err := component.Instantiate(ctx, r, awaitImportWasm,
		holdGet(&inst, release, post),
		component.WithInstanceHook(func(i *component.Instance) { inst = i }))
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	if in != inst {
		t.Fatal("WithInstanceHook was not handed the Instance Instantiate returned")
	}
	return in
}

func resolve42(call *component.AsyncCall) func() error {
	return func() error {
		call.Resolve([]component.Value{uint32(42)})
		return nil
	}
}

// A plain Call waits for held work instead of trapping as deadlocked.
func TestHold_Call(t *testing.T) {
	release := make(chan struct{})
	inst := instantiateHold(t, release, resolve42)
	time.AfterFunc(20*time.Millisecond, func() { close(release) })
	res, err := inst.Call(context.Background(), "run-async")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if res[0].(uint32) != 42 {
		t.Fatalf("Call = %v, want [42]", res)
	}
}

// CallAsync's Await wakes for a post as it does for an external Resolve.
func TestHold_CallAsync(t *testing.T) {
	release := make(chan struct{})
	inst := instantiateHold(t, release, resolve42)
	p, err := inst.CallAsync(context.Background(), "run-async")
	if err != nil {
		t.Fatalf("CallAsync: %v", err)
	}
	select {
	case <-p.Done():
		t.Fatal("resolved before the held work posted")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	res, err := p.Await(context.Background())
	if err != nil {
		t.Fatalf("Await: %v", err)
	}
	if res[0].(uint32) != 42 {
		t.Fatalf("Await = %v, want [42]", res)
	}
}

// An error the posted work returns fails the call that was waiting.
func TestHold_PostedErrorFailsTheCall(t *testing.T) {
	release := make(chan struct{})
	boom := errors.New("boom")
	inst := instantiateHold(t, release, func(*component.AsyncCall) func() error {
		return func() error { return boom }
	})
	close(release)
	if _, err := inst.Call(context.Background(), "run-async"); !errors.Is(err, boom) {
		t.Fatalf("Call = %v, want %v", err, boom)
	}
}
