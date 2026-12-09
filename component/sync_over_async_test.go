package component_test

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

var (
	//go:embed testdata/sync_over_async.wasm
	syncOverAsyncWasm []byte
	//go:embed testdata/sync_over_async_plain.wasm
	syncOverAsyncPlainWasm []byte
)

// syncOverAsync instantiates wasm with get as its async "get" import.
func syncOverAsync(t *testing.T, wasm []byte, get func(inst *component.Instance, call *component.AsyncCall) error) *component.Instance {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	t.Cleanup(func() { r.Close(ctx) })
	var inst *component.Instance
	in, err := component.Instantiate(ctx, r, wasm,
		component.WithInstanceHook(func(i *component.Instance) { inst = i }),
		component.WithAsyncImport("get", "",
			func(_ context.Context, _ []component.Value, call *component.AsyncCall) error { return get(inst, call) },
			nil, []component.TypeDesc{component.PrimitiveDesc{Prim: "u32"}}))
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	t.Cleanup(func() { in.Close(ctx) })
	return in
}

// The three ways a sync lowering can block: a sync lift's own task, a
// callback lift's task, and a sync lift in an instance with no tasks at all.
// stuck is how a call that nothing will ever resolve fails.
var syncOverAsyncCases = []struct {
	name, export, stuck string
	wasm                *[]byte
}{
	{"sync task", "run", `host import "get" "": cannot block a synchronous task`, &syncOverAsyncWasm},
	{"callback task", "run-async", "deadlock", &syncOverAsyncWasm},
	{"no task", "run", "deadlock", &syncOverAsyncPlainWasm},
}

// How a host resolves the call: at once, from a Defer, and from work held
// open with Hold and posted from another goroutine.
var resolveSyncOverAsync = map[string]func(*component.Instance, *component.AsyncCall) error{
	"at once": func(_ *component.Instance, call *component.AsyncCall) error {
		call.Resolve([]component.Value{uint32(7)})
		return nil
	},
	"deferred": func(_ *component.Instance, call *component.AsyncCall) error {
		call.Defer(func() { call.Resolve([]component.Value{uint32(7)}) })
		return nil
	},
	"held": func(inst *component.Instance, call *component.AsyncCall) error {
		post := inst.Hold()
		time.AfterFunc(10*time.Millisecond, func() {
			post(func() error {
				call.Resolve([]component.Value{uint32(7)})
				return nil
			})
		})
		return nil
	},
}

// A guest may lower an async import synchronously: the call blocks until the
// host resolves it, at once or later.
func TestSyncLowerOfAsyncImport(t *testing.T) {
	for _, c := range syncOverAsyncCases {
		for how, get := range resolveSyncOverAsync {
			t.Run(c.name+"/"+how, func(t *testing.T) {
				inst := syncOverAsync(t, *c.wasm, get)
				res, err := inst.Call(context.Background(), c.export)
				if err != nil {
					t.Fatalf("Call: %v", err)
				}
				if res[0].(uint32) != 7 {
					t.Fatalf("Call = %v, want [7]", res)
				}
			})
		}
	}
}

// What fails the import fails the call that blocked on it.
func TestSyncLowerOfAsyncImport_Fails(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range syncOverAsyncCases {
		for _, tc := range []struct {
			how  string
			get  func(*component.Instance, *component.AsyncCall) error
			want string
		}{
			{"import error", func(*component.Instance, *component.AsyncCall) error { return boom }, "boom"},
			{"cancelled unasked", func(_ *component.Instance, call *component.AsyncCall) error {
				call.ResolveCancelled()
				return nil
			}, "without a prior subtask.cancel"},
			{"never resolves", func(*component.Instance, *component.AsyncCall) error { return nil }, c.stuck},
			{"posted error", func(inst *component.Instance, _ *component.AsyncCall) error {
				go inst.Hold()(func() error { return boom })
				return nil
			}, "boom"},
		} {
			t.Run(c.name+"/"+tc.how, func(t *testing.T) {
				inst := syncOverAsync(t, *c.wasm, tc.get)
				_, err := inst.Call(context.Background(), c.export)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Call = %v, want an error containing %q", err, tc.want)
				}
			})
		}
	}
}

func callAsync(ctx context.Context, inst *component.Instance, export string) ([]component.Value, error) {
	p, err := inst.CallAsync(ctx, export)
	if err != nil {
		return nil, err
	}
	return p.Await(ctx)
}

// Under CallAsync the host may complete an import from any goroutine, and a
// guest that lowered it synchronously waits for that as for any other way.
func TestSyncLowerOfAsyncImport_CallAsync(t *testing.T) {
	ways := map[string]func(*component.Instance, *component.AsyncCall) error{
		"external": func(_ *component.Instance, call *component.AsyncCall) error {
			time.AfterFunc(10*time.Millisecond, func() { call.Resolve([]component.Value{uint32(7)}) })
			return nil
		},
	}
	for how, get := range resolveSyncOverAsync {
		ways[how] = get
	}
	for how, get := range ways {
		t.Run(how, func(t *testing.T) {
			inst := syncOverAsync(t, syncOverAsyncWasm, get)
			res, err := callAsync(context.Background(), inst, "run-async")
			if err != nil {
				t.Fatalf("CallAsync: %v", err)
			}
			if res[0].(uint32) != 7 {
				t.Fatalf("CallAsync = %v, want [7]", res)
			}
			if err := inst.Drive(context.Background(), func() bool { return false }); err == nil || !strings.Contains(err.Error(), "deadlock") {
				t.Fatalf("Drive after the call = %v, want a deadlock: the call let go of its hold", err)
			}
		})
	}
}

// Under CallAsync, what fails the import fails the call; a call nothing
// resolves fails once its context ends, and a Resolve after that is dropped.
func TestSyncLowerOfAsyncImport_CallAsyncFails(t *testing.T) {
	boom := errors.New("boom")
	late := make(chan *component.AsyncCall, 1)
	for _, tc := range []struct {
		how  string
		get  func(*component.Instance, *component.AsyncCall) error
		want error
		msg  string
	}{
		{"import error", func(*component.Instance, *component.AsyncCall) error { return boom }, boom, ""},
		{"posted error", func(inst *component.Instance, _ *component.AsyncCall) error {
			post := inst.Hold()
			time.AfterFunc(10*time.Millisecond, func() { post(func() error { return boom }) })
			return nil
		}, boom, ""},
		{"cancelled unasked", func(_ *component.Instance, call *component.AsyncCall) error {
			time.AfterFunc(10*time.Millisecond, call.ResolveCancelled)
			return nil
		}, nil, "without a prior subtask.cancel"},
		{"never resolves", func(_ *component.Instance, call *component.AsyncCall) error {
			late <- call
			return nil
		}, context.DeadlineExceeded, ""},
	} {
		t.Run(tc.how, func(t *testing.T) {
			inst := syncOverAsync(t, syncOverAsyncWasm, tc.get)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, err := callAsync(ctx, inst, "run-async")
			if tc.want != nil && !errors.Is(err, tc.want) || err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("CallAsync = %v, want %v %q", err, tc.want, tc.msg)
			}
		})
	}
	(<-late).Resolve([]component.Value{uint32(7)})
}
