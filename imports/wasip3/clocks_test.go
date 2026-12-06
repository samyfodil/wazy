package wasip3

import (
	"context"
	_ "embed"
	"errors"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

//go:embed testdata/wait.wasm
var waitWasm []byte

// The states a subtask reports.
const (
	subtaskReturned                = 2
	subtaskCancelledBeforeReturned = 4
)

func callWait(t *testing.T, ctx context.Context, d time.Duration, cancel bool) (uint32, time.Duration, error) {
	return callWaitOf(t, ctx, d, cancel, false)
}

// callWaitOf calls wait-until with d as the instant when until is set.
func callWaitOf(t *testing.T, ctx context.Context, d time.Duration, cancel, until bool) (uint32, time.Duration, error) {
	t.Helper()
	r := wazy.NewRuntime(context.Background())
	defer r.Close(context.Background())
	inst, err := component.Instantiate(context.Background(), r, waitWasm, With(Config{})...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(context.Background())
	start := time.Now()
	out, err := inst.Call(ctx, "wait", uint64(d), cancel, until)
	took := time.Since(start)
	if err != nil {
		return 0, took, err
	}
	return out[0].(uint32), took, nil
}

func TestWaitFor_Elapses(t *testing.T) {
	got, took, err := callWait(t, context.Background(), 30*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if got != subtaskReturned || took < 30*time.Millisecond {
		t.Fatalf("wait-for(30ms) = %d after %v, want %d after at least 30ms", got, took, subtaskReturned)
	}
}

func TestWaitFor_ZeroReturnsAtOnce(t *testing.T) {
	got, _, err := callWait(t, context.Background(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got != 100+subtaskReturned {
		t.Fatalf("wait-for(0) = %d, want %d (returned at once)", got, 100+subtaskReturned)
	}
}

func TestWaitFor_Cancelled(t *testing.T) {
	got, took, err := callWait(t, context.Background(), time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != subtaskCancelledBeforeReturned || took > 10*time.Second {
		t.Fatalf("cancelled wait-for(1h) = %d after %v, want %d at once", got, took, subtaskCancelledBeforeReturned)
	}
}

func TestWaitFor_ContextEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, took, err := callWait(t, ctx, time.Hour, false)
	if !errors.Is(err, context.DeadlineExceeded) || took > 10*time.Second {
		t.Fatalf("wait-for(1h) under a 50ms context = %v after %v, want the deadline", err, took)
	}
}

// The monotonic clock starts when the instance is made, so an instant 50ms on
// is at most 50ms away, and the start is already past.
func TestWaitUntil(t *testing.T) {
	got, _, err := callWaitOf(t, context.Background(), 50*time.Millisecond, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != subtaskReturned {
		t.Fatalf("wait-until(50ms) = %d, want %d (waited)", got, subtaskReturned)
	}
	got, _, err = callWaitOf(t, context.Background(), 0, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got != 100+subtaskReturned {
		t.Fatalf("wait-until(0) = %d, want %d (returned at once)", got, 100+subtaskReturned)
	}
}
