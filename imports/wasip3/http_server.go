package wasip3

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/samyfodil/wazy/component"
)

type handlerKey struct{}

// handlerState serializes the requests one instance serves: an instance runs
// one guest call at a time.
type handlerState struct {
	mu sync.Mutex
	x  *httpHost
	// handler is the wasi:http/handler export, found on the first request.
	handler string
	// waiting counts the requests waiting for mu or holding it, and leftover
	// stops the goroutine running the last response's leftover work: a
	// request takes the instance from it.
	waiting  atomic.Int32
	leftover atomic.Pointer[context.CancelFunc]
}

// Handler serves HTTP with inst's wasi:http/handler, an instance made with
// With. It serves one request at a time, streaming each body both ways; a
// server that wants more at once gives each its own instance. A guest task
// that carries on after its response, as one freeing what it wrote, runs on
// with no request until it finishes, and within the next request's call once
// one comes.
func Handler(inst *component.Instance) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, _ := inst.HostState(handlerKey{}).(*handlerState)
		if st == nil {
			http.Error(w, "wasip3: the instance was not made with wasip3.With", http.StatusInternalServerError)
			return
		}
		st.waiting.Add(1)
		if stop := st.leftover.Swap(nil); stop != nil {
			(*stop)()
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		defer st.waiting.Add(-1)
		// A hang-up cancels the guest's call only while it makes the
		// response: its task may outlive the response, and r's context ends
		// with it.
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		hangUp := context.AfterFunc(r.Context(), cancel)
		err := st.serve(ctx, inst, w, r)
		hangUp()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		if !inst.Idle() {
			st.runLeftover(inst)
		}
	})
}

// runLeftover runs inst's leftover work on another goroutine, once the
// request holding mu is done, until it finishes, a request comes or inst
// closes.
//
// The goroutine publishes its stop only once it holds mu, and looks at
// waiting again after: a request counts itself in waiting before it takes
// leftover, so it either finds this stop or is seen here. Publishing before
// taking mu would let a request that came in between, finding nothing to
// stop, wait on mu behind a Drive no one stops, as the stop of a later
// response's goroutine overwrote this one's.
func (st *handlerState) runLeftover(inst *component.Instance) {
	go func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.waiting.Load() != 0 {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st.leftover.Store(&cancel)
		defer st.leftover.CompareAndSwap(&cancel, nil)
		if st.waiting.Load() != 0 {
			return
		}
		// ctx is checked between steps as well: a task that never waits on
		// the host would otherwise never let Drive see it end.
		_ = inst.Drive(ctx, func() bool { return ctx.Err() != nil || inst.Idle() })
	}()
}

func (st *handlerState) serve(ctx context.Context, inst *component.Instance, w http.ResponseWriter, r *http.Request) error {
	if st.handler == "" {
		for _, e := range inst.InstanceExports() {
			if strings.HasPrefix(e, "wasi:http/handler@0.3.") {
				st.handler = e
				break
			}
		}
		if st.handler == "" {
			return fmt.Errorf("wasip3: the component exports no wasi:http/handler@0.3")
		}
	}
	x, handler := st.x, st.handler
	m := incoming(r)
	resources := inst.ResourcesFor(handler)
	handle := resources.NewOwn(requestTag, x.requests.add(m))
	res, err := inst.CallExport(ctx, handler, "handle", handle)
	if err != nil {
		return fmt.Errorf("wasip3: handle: %w", err)
	}
	rv, _ := res[0].(component.ResultValue)
	if rv.IsErr {
		code, _ := rv.Payload.(component.VariantValue)
		return fmt.Errorf("wasip3: handle failed: %s", errorName(code))
	}
	h, _ := rv.Payload.(uint32)
	rep, err := resources.TakeOwn(responseTag, h)
	if err != nil {
		return fmt.Errorf("wasip3: handle's response: %w", err)
	}
	resp, ok := x.responses.remove(rep)
	if !ok {
		return fmt.Errorf("wasip3: handle's response %d is not live", rep)
	}
	for k, vs := range resp.headers.header() {
		w.Header()[k] = vs
	}
	w.WriteHeader(int(resp.status))
	return x.writeBody(ctx, inst, w, resp.body)
}

// incoming is r as a request the guest receives, its body read as the guest
// takes it.
func incoming(r *http.Request) *message {
	m := &message{headers: fieldsOf(r.Header, true), authority: r.Host, pathWithQuery: r.URL.RequestURI()}
	m.method = variant(methodOther, r.Method)
	for i, name := range methods {
		if r.Method == name {
			m.method = variant(uint32(i), nil)
		}
	}
	m.scheme = variant(0, nil)
	if r.TLS != nil {
		m.scheme = variant(1, nil)
	}
	m.body = &body{r: r.Body, hostTrails: func() http.Header { return r.Trailer }}
	return m
}

// writeBody streams a response's body to w as the guest writes it, then its
// trailers, running the guest until both are done.
func (x *httpHost) writeBody(ctx context.Context, inst *component.Instance, w http.ResponseWriter, b *body) error {
	if b.r != nil {
		// A response the guest passed on unread, from client.send.
		defer b.r.Close()
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, stdioChunk)
		for {
			n, err := b.r.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return nil
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
		}
		for k, vs := range b.hostTrails() {
			w.Header()[http.TrailerPrefix+k] = vs
		}
		return nil
	}
	flusher, _ := w.(http.Flusher)
	done := false
	finish := func(err error) {
		if err != nil {
			settle(b.sent, errResult(internalError(err.Error())))
			done = true
			return
		}
		x.takeTrailers(b, func(h http.Header) {
			for k, vs := range h {
				w.Header()[http.TrailerPrefix+k] = vs
			}
		}, func(bool) { done = true })
	}
	if b.stream == nil {
		finish(nil)
	} else {
		drain(b.stream, func(p []byte) error {
			if _, err := w.Write(p); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}, finish)
	}
	if err := inst.Drive(ctx, func() bool { return done }); err != nil {
		return fmt.Errorf("wasip3: the response body: %w", err)
	}
	return nil
}
