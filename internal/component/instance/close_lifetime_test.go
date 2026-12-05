package instance

import (
	"context"
	_ "embed"
	"path"
	"strings"
	"testing"

	wazy "github.com/samyfodil/wazy"
)

// The tests in this file pin the two lifetime invariants the nested-instance
// teardown path (graph.go's closeSubs / instantiateNestedInstances' failClose,
// and Instance.Close's own subInstances loop) silently depends on. Both were
// established by inspection while chasing a teardown crash; encoding them here
// keeps a future refactor from re-opening the question:
//
//  1. A failed instantiation NEVER hands the caller an *Instance. graph.go's
//     error paths close the sub-Instances they already built (closeSubs /
//     failClose) and then return through fail(), which returns a nil
//     *Instance. If any error path ever returned a non-nil Instance alongside
//     its error, a caller that closes what it is given (the wast harness's
//     `if inst != nil { inst.Close(ctx) }`, and every "close it anyway"
//     embedder) would close each sub a second time.
//
//  2. Instance.Close is idempotent all the way down the tree. Nothing is
//     returned to a pool, handed to the store, or reaped twice, so even if
//     invariant 1 were ever broken the second walk would be inert.
func loadAsyncWastComponent(t *testing.T, suite, file string) []byte {
	t.Helper()
	requireFetched(t, wastAsyncFS, path.Join("testdata", "wast-async", suite))
	b, err := wastAsyncFS.ReadFile(path.Join("testdata", "wast-async", suite, file))
	if err != nil {
		t.Fatalf("read %s/%s: %v", suite, file, err)
	}
	return b
}

// TestInstantiateFailureReturnsNoInstance pins invariant 1 on the only
// vendored suite whose components genuinely fail to instantiate. A non-nil
// *Instance here would mean the caller can Close a tree whose sub-Instances
// graph.go already closed on its way out.
func TestInstantiateFailureReturnsNoInstance(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)

	for _, file := range []string{"dont-block-start.0.wasm", "dont-block-start.1.wasm"} {
		inst, err := Instantiate(ctx, r, loadAsyncWastComponent(t, "dont-block-start", file))
		if err == nil {
			if inst != nil {
				inst.Close(ctx)
			}
			t.Fatalf("%s: Instantiate succeeded, want failure", file)
		}
		if inst != nil {
			t.Fatalf("%s: Instantiate returned a non-nil *Instance (%p) alongside %v; graph.go already closed its sub-Instances, so the caller would double-close them", file, inst, err)
		}
	}
}

//go:embed testdata/start_parks_thread.wasm
var startParksThreadWasm []byte

// TestInstantiateFailureReapsParkedThreads: a start function that parks a guest
// thread and then traps fails instantiation, and the failure must not leave
// that thread's goroutine behind.
func TestInstantiateFailureReapsParkedThreads(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)

	before := numGoroutineStable(t)
	for range 3 {
		inst, err := Instantiate(ctx, r, startParksThreadWasm)
		if err == nil || inst != nil {
			t.Fatalf("Instantiate = %v, %v; want nil and the start function's trap", inst, err)
		}
	}
	if after := numGoroutineStable(t); after > before {
		t.Fatalf("goroutine count after 3 failed instantiations = %d, want <= %d (a parked thread was left behind)", after, before)
	}
}

// TestCloseIsIdempotentAcrossACompositionTree pins invariant 2 on a real
// two-sub-Instance composition that has actually run (and trapped) guest code,
// so Close has parked tasks to reap, core modules to close and two
// sub-Instances to recurse into. Closing three times must be indistinguishable
// from closing once -- no error, no panic, no leaked goroutine, and the
// subInstances slice (written once at bind time, never mutated) untouched.
func TestCloseIsIdempotentAcrossACompositionTree(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)

	const suite = "trap-if-sync-and-waitable-set"
	inst, err := Instantiate(ctx, r, loadAsyncWastComponent(t, suite, suite+".0.wasm"))
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	// $Tester instantiates exactly two nested components ($c and $main), so
	// Close's subInstances loop really does walk a two-entry tree here.
	if len(inst.subInstances) != 2 {
		t.Fatalf("len(subInstances) = %d, want 2 ($c and $main)", len(inst.subInstances))
	}
	subs := append([]*Instance(nil), inst.subInstances...)
	for i, s := range subs {
		if s == nil {
			t.Fatalf("subInstances[%d] is nil straight out of Instantiate", i)
		}
	}

	before := numGoroutineStable(t)

	// Trap an export. This spawns real goroutines (the thread.new-indirect
	// thread, $c's blocks-forever task) and strands them parked; the trap
	// path's own reapParkedGoroutines (stackful_task.go) must already have
	// unwound every one of them by the time the failing Call returns, leaving
	// Close nothing to reap.
	if _, err := inst.Call(ctx, "join-during-sync-future-read"); err == nil {
		t.Fatal("join-during-sync-future-read succeeded, want a trap")
	} else if !strings.Contains(err.Error(), "waitable cannot be used synchronously while added to a waitable set") {
		t.Fatalf("unexpected trap: %v", err)
	}
	if n := len(inst.sched.parked); n != 0 {
		t.Fatalf("%d task(s) still parked after the trap returned, want 0 (the invoke path's reap must not leave goroutine-backed work behind)", n)
	}
	if after := numGoroutineStable(t); after > before {
		t.Fatalf("goroutine count after the trap = %d, want <= %d (the trap path leaked a goroutine)", after, before)
	}

	for i := 1; i <= 3; i++ {
		if err := inst.Close(ctx); err != nil {
			t.Fatalf("Close #%d: %v", i, err)
		}
	}
	if after := numGoroutineStable(t); after > before {
		t.Fatalf("goroutine count after Close = %d, want <= %d (a parked goroutine survived teardown)", after, before)
	}

	if len(inst.subInstances) != len(subs) {
		t.Fatalf("len(subInstances) = %d after Close, want %d (Close must not mutate it)", len(inst.subInstances), len(subs))
	}
	for i := range subs {
		if inst.subInstances[i] != subs[i] {
			t.Fatalf("subInstances[%d] = %p after Close, want %p", i, inst.subInstances[i], subs[i])
		}
	}
}
