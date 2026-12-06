package wasip3

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/samyfodil/wazy/component"
)

func (h *host) clockOptions(v string) []component.Option {
	mono := iface("clocks", "monotonic-clock", v)
	sys := iface("clocks", "system-clock", v)
	tz := iface("clocks", "timezone", v)
	u64 := []component.TypeDesc{component.PrimitiveDesc{Prim: "u64"}}

	inst := component.NewTypeTable()
	instant := inst.Record("seconds", component.Prim("s64"), "nanoseconds", component.Prim("u32"))
	sysNowFD := inst.Func(nil, instant)
	offsetFD := inst.Func([]component.TypeRef{instant}, inst.Option(component.Prim("s64")))

	return []component.Option{
		component.WithImport(mono, "now", h.monotonicNow, nil, u64),
		component.WithImport(mono, "get-resolution", resolution, nil, u64),
		component.WithAsyncImport(mono, "wait-until", h.waitUntil, u64, nil),
		component.WithAsyncImport(mono, "wait-for", h.waitFor, u64, nil),

		component.WithImportCustom(sys, "now", h.systemNow, sysNowFD, inst.Resolver()),
		component.WithImport(sys, "get-resolution", resolution, nil, u64),

		component.WithImport(tz, "iana-id", h.ianaID,
			nil, []component.TypeDesc{component.OptionDesc{Element: component.Prim("string")}}),
		component.WithImportCustom(tz, "utc-offset", h.utcOffset, offsetFD, inst.Resolver()),
		component.WithImport(tz, "to-debug-string", h.tzDebug,
			nil, []component.TypeDesc{component.PrimitiveDesc{Prim: "string"}}),
	}
}

// mark is the monotonic clock: nanoseconds since the host was made.
func (h *host) mark() uint64 { return uint64(time.Since(h.start)) }

func (h *host) monotonicNow(context.Context, []component.Value) ([]component.Value, error) {
	return []component.Value{h.mark()}, nil
}

func resolution(context.Context, []component.Value) ([]component.Value, error) {
	return []component.Value{uint64(1)}, nil
}

func (h *host) waitUntil(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
	when, ok := args[0].(uint64)
	if !ok {
		return fmt.Errorf("wait-until: when is %T, not a u64", args[0])
	}
	h.wait(ctx, time.Duration(when-min(when, h.mark())), call)
	return nil
}

func (h *host) waitFor(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
	d, ok := args[0].(uint64)
	if !ok {
		return fmt.Errorf("wait-for: how-long is %T, not a u64", args[0])
	}
	h.wait(ctx, time.Duration(min(d, 1<<63-1)), call)
	return nil
}

// wait completes call after d, or as cancelled if the guest cancels it first.
// The call fails with ctx's error if ctx ends first.
func (h *host) wait(ctx context.Context, d time.Duration, call *component.AsyncCall) {
	if d <= 0 {
		call.Resolve(nil)
		return
	}
	post := h.inst.Hold()
	// The timer, the context and a cancel race to end the wait: the first
	// to claim it does.
	var once sync.Once
	claim := func() (won bool) {
		once.Do(func() { won = true })
		return won
	}
	var stopCtx func() bool
	timer := time.AfterFunc(d, func() {
		if claim() {
			post(func() error {
				stopCtx()
				call.Resolve(nil)
				return nil
			})
		}
	})
	stopCtx = context.AfterFunc(ctx, func() {
		if claim() {
			timer.Stop()
			post(ctx.Err)
		}
	})
	call.OnCancel(func() {
		if claim() {
			timer.Stop()
			stopCtx()
			call.ResolveCancelled()
			post(func() error { return nil })
		}
	})
}

func (h *host) systemNow(context.Context, []component.Value) ([]component.Value, error) {
	now := h.cfg.WallClock()
	return []component.Value{[]component.Value{now.Unix(), uint32(now.Nanosecond())}}, nil
}

func (h *host) ianaID(context.Context, []component.Value) ([]component.Value, error) {
	if h.cfg.Location == nil {
		return []component.Value{nil}, nil
	}
	return []component.Value{h.cfg.Location.String()}, nil
}

func (h *host) utcOffset(_ context.Context, args []component.Value) ([]component.Value, error) {
	if h.cfg.Location == nil {
		return []component.Value{nil}, nil
	}
	rec, ok := args[0].([]component.Value)
	if !ok || len(rec) != 2 {
		return nil, fmt.Errorf("utc-offset: when is %T, not an instant", args[0])
	}
	sec, _ := rec[0].(int64)
	nsec, _ := rec[1].(uint32)
	_, off := time.Unix(sec, int64(nsec)).In(h.cfg.Location).Zone()
	return []component.Value{int64(off) * int64(time.Second)}, nil
}

func (h *host) tzDebug(context.Context, []component.Value) ([]component.Value, error) {
	if h.cfg.Location == nil {
		return []component.Value{"UTC"}, nil
	}
	return []component.Value{h.cfg.Location.String()}, nil
}
