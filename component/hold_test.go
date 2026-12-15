package component_test

import (
	"context"
	"errors"
	"strings"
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
	boom := errors.New("boom")
	for name, call := range map[string]func(*component.Instance) error{
		"Call": func(inst *component.Instance) error {
			_, err := inst.Call(context.Background(), "run-async")
			return err
		},
		"CallAsync": func(inst *component.Instance) error {
			_, err := callAsync(context.Background(), inst, "run-async")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			inst := instantiateHold(t, release, func(*component.AsyncCall) func() error {
				return func() error { return boom }
			})
			time.AfterFunc(10*time.Millisecond, func() { close(release) })
			if err := call(inst); !errors.Is(err, boom) {
				t.Fatalf("%s = %v, want %v", name, err, boom)
			}
		})
	}
}

func TestDrive(t *testing.T) {
	inst := instantiateHold(t, make(chan struct{}), resolve42)
	ctx := context.Background()
	if err := inst.Drive(ctx, func() bool { return true }); err != nil {
		t.Fatalf("Drive, done at once: %v", err)
	}
	if err := inst.Drive(ctx, func() bool { return false }); err == nil || !strings.Contains(err.Error(), "deadlock") {
		t.Fatalf("Drive with nothing to run = %v, want a deadlock", err)
	}

	post := inst.Hold()
	finished := false
	time.AfterFunc(10*time.Millisecond, func() { post(func() error { finished = true; return nil }) })
	if err := inst.Drive(ctx, func() bool { return finished }); err != nil || !finished {
		t.Fatalf("Drive until held work finished = %v (finished %v)", err, finished)
	}

	boom := errors.New("boom")
	post = inst.Hold()
	go post(func() error { return boom })
	if err := inst.Drive(ctx, func() bool { return false }); !errors.Is(err, boom) {
		t.Fatalf("Drive = %v, want the posted %v", err, boom)
	}

	post = inst.Hold()
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := inst.Drive(short, func() bool { return false }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Drive under an ending context = %v, want the deadline", err)
	}
	post(func() error { return nil })
	if err := inst.Drive(ctx, func() bool { return true }); err != nil {
		t.Fatalf("Drive after the context ended: %v", err)
	}
	if !inst.Idle() {
		t.Fatalf("Idle() = false after Drive completed, want true")
	}
}

// Close stops a Drive running on another goroutine, and a Drive after Close
// is refused.
func TestDrive_Close(t *testing.T) {
	inst := instantiateHold(t, make(chan struct{}), resolve42)
	ctx := context.Background()
	running := make(chan struct{})
	post := inst.Hold()
	inst.Hold() // never posted: Drive waits on it
	errc := make(chan error, 1)
	go func() { errc <- inst.Drive(ctx, func() bool { return false }) }()
	post(func() error { close(running); return nil })
	<-running
	if err := inst.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("Drive stopped by Close = %v, want it closed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drive still ran after Close")
	}
	if err := inst.Drive(ctx, func() bool { return true }); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Drive after Close = %v, want refused", err)
	}
}

// Drive is for between calls: a host call inside the instance is refused.
func TestDrive_FromInside(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var inst *component.Instance
	var inside error
	in, err := component.Instantiate(ctx, r, awaitImportWasm,
		component.WithInstanceHook(func(i *component.Instance) { inst = i }),
		component.WithAsyncImport("get", "",
			func(ctx context.Context, _ []component.Value, call *component.AsyncCall) error {
				inside = inst.Drive(ctx, func() bool { return true })
				go inst.Hold()(func() error {
					call.Resolve([]component.Value{uint32(1)})
					return nil
				})
				return nil
			},
			nil, []component.TypeDesc{component.PrimitiveDesc{Prim: "u32"}}))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	if _, err := in.Call(ctx, "run-async"); err != nil {
		t.Fatal(err)
	}
	if inside == nil || !strings.Contains(inside.Error(), "inside the instance") {
		t.Fatalf("Drive from a host call = %v, want a refusal", inside)
	}
}

// Once a guest traps, Drive refuses the instance as a call does.
func TestDrive_AfterTrap(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	in, err := component.Instantiate(ctx, r, awaitImportWasm,
		component.WithAsyncImport("get", "",
			func(context.Context, []component.Value, *component.AsyncCall) error { return errors.New("host failed") },
			nil, []component.TypeDesc{component.PrimitiveDesc{Prim: "u32"}}))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	if _, err := in.Call(ctx, "run-async"); err == nil {
		t.Fatal("a failing import did not fail the call")
	}
	if err := in.Drive(ctx, func() bool { return true }); err == nil || !strings.Contains(err.Error(), "cannot enter") {
		t.Fatalf("Drive after a trap = %v, want a refusal", err)
	}
}
