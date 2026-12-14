package wasip3

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samyfodil/wazy/component"
)

type handlerKey struct{}

// leftoverLimit is how long Handler runs the work a guest left after its
// response while no request comes; what is still unfinished then waits for
// the next request.
var leftoverLimit = 30 * time.Second

// handlerState serializes the requests one instance serves: an instance runs
// one guest call at a time.
type handlerState struct {
	mu sync.Mutex
	x  *httpHost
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
// with no request until it finishes or for a limited time, and with the next
// request after that.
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
		err := st.x.serve(ctx, inst, w, r)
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
// request holding mu is done, until it finishes, leftoverLimit passes or a
// request comes.
func (st *handlerState) runLeftover(inst *component.Instance) {
	ctx, cancel := context.WithTimeout(context.Background(), leftoverLimit)
	st.leftover.Store(&cancel)
	go func() {
		defer cancel()
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.waiting.Load() == 0 {
			_ = inst.Drive(ctx, inst.Idle)
		}
	}()
}

func (x *httpHost) serve(ctx context.Context, inst *component.Instance, w http.ResponseWriter, r *http.Request) error {
	handler := ""
	for _, e := range inst.InstanceExports() {
		if strings.HasPrefix(e, "wasi:http/handler@0.3.") {
			handler = e
			break
		}
	}
	if handler == "" {
		return fmt.Errorf("wasip3: the component exports no wasi:http/handler@0.3")
	}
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
