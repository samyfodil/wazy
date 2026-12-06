package wasip3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/samyfodil/wazy/component"
)

// httpHost is one instance's wasi:http: its resources' objects.
type httpHost struct {
	h         *host
	fields    table[*fields]
	requests  table[*message]
	responses table[*message]
	options   table[*requestOptions]
}

// message is a request or a response: its head, and a body not yet consumed.
type message struct {
	// A request's head.
	method        component.VariantValue
	scheme        component.Value // option<scheme>
	authority     component.Value // option<string>
	pathWithQuery component.Value // option<string>
	options       *requestOptions

	// A response's head.
	status uint32

	headers *fields
	body    *body
}

// body is a message's contents and trailers: what a guest supplied when it
// made the message, or what the host received.
type body struct {
	// A guest's: its stream, if any, and trailers future, and the future
	// new returned, through which the host reports how sending the body went.
	stream   *component.StreamReader
	trailers *component.FutureReader
	sent     *component.FutureWriter

	// The host's.
	r          io.ReadCloser
	hostTrails func() http.Header
}

type requestOptions struct {
	connect, firstByte, betweenBytes component.Value // option<duration>
	immutable                        bool
}

func (x *httpHost) own(tag, rep uint32) uint32 { return x.h.inst.Resources().NewOwn(tag, rep) }

func (x *httpHost) take(tag uint32, v component.Value) (uint32, error) {
	h, _ := v.(uint32)
	return x.h.inst.Resources().TakeOwn(tag, h)
}

func (x *httpHost) message(tbl *table[*message], v component.Value) (*message, error) {
	rep, _ := v.(uint32)
	m, ok := tbl.get(rep)
	if !ok {
		return nil, fmt.Errorf("wasi:http: message %d is not live", rep)
	}
	return m, nil
}

func (h *host) httpOptions(v string) []component.Option {
	x := h.http
	types := iface("http", "types", v)
	t := httpTypesOnce()
	reg := func(name string, fn component.HostFunc, params []component.TypeRef, result component.TypeRef) component.Option {
		return component.WithImportCustom(types, name, fn, t.fn(params, result), t.tbl.Resolver())
	}
	optStr, optScheme, optDur, optOwnOptions, optBody := t.optStr, t.optScheme, t.optDur, t.optOptions, t.optBody

	req := func(args []component.Value) (*message, error) { return x.message(&x.requests, args[0]) }
	resp := func(args []component.Value) (*message, error) { return x.message(&x.responses, args[0]) }
	setter := func(get func([]component.Value) (*message, error), set func(*message, component.Value) bool) component.HostFunc {
		return func(_ context.Context, args []component.Value) ([]component.Value, error) {
			m, err := get(args)
			if err != nil {
				return nil, err
			}
			return []component.Value{component.ResultValue{IsErr: !set(m, args[1])}}, nil
		}
	}
	getter := func(get func([]component.Value) (*message, error), val func(*message) component.Value) component.HostFunc {
		return func(_ context.Context, args []component.Value) ([]component.Value, error) {
			m, err := get(args)
			if err != nil {
				return nil, err
			}
			return []component.Value{val(m)}, nil
		}
	}
	headers := func(get func([]component.Value) (*message, error)) component.HostFunc {
		return func(_ context.Context, args []component.Value) ([]component.Value, error) {
			m, err := get(args)
			if err != nil {
				return nil, err
			}
			f := m.headers.clone()
			f.immutable = true
			return []component.Value{x.fields.add(f)}, nil
		}
	}
	opt := func(get func(*requestOptions) *component.Value) (component.HostFunc, component.HostFunc) {
		read := func(_ context.Context, args []component.Value) ([]component.Value, error) {
			o, err := x.option(args[0])
			if err != nil {
				return nil, err
			}
			return []component.Value{*get(o)}, nil
		}
		write := func(_ context.Context, args []component.Value) ([]component.Value, error) {
			o, err := x.option(args[0])
			if err != nil {
				return nil, err
			}
			if o.immutable {
				return []component.Value{component.ResultValue{IsErr: true, Payload: variant(optionsImmutable, nil)}}, nil
			}
			*get(o) = args[1]
			return []component.Value{component.ResultValue{}}, nil
		}
		return read, write
	}
	connGet, connSet := opt(func(o *requestOptions) *component.Value { return &o.connect })
	fbGet, fbSet := opt(func(o *requestOptions) *component.Value { return &o.firstByte })
	bbGet, bbSet := opt(func(o *requestOptions) *component.Value { return &o.betweenBytes })
	optErr := t.optionsResult

	return append(x.fieldsOptions(types),
		reg("[static]request.new", x.newMessage(&x.requests, requestTag, true),
			refs(t.fields, optBody, t.trailersFuture, optOwnOptions), t.requestAndSent),
		reg("[method]request.get-method", getter(req, func(m *message) component.Value { return m.method }), refs(t.bRequest), t.method),
		reg("[method]request.set-method", setter(req, func(m *message, v component.Value) bool {
			mv, ok := v.(component.VariantValue)
			if ok && mv.Disc == methodOther {
				s, _ := mv.Payload.(string)
				ok = validName(s)
			}
			if ok {
				m.method = mv
			}
			return ok
		}), refs(t.bRequest, t.method), t.ok),
		reg("[method]request.get-path-with-query", getter(req, func(m *message) component.Value { return m.pathWithQuery }), refs(t.bRequest), optStr),
		reg("[method]request.set-path-with-query", setter(req, func(m *message, v component.Value) bool {
			if s, ok := v.(string); ok && strings.ContainsAny(s, " \r\n\x00#") {
				return false
			}
			m.pathWithQuery = v
			return true
		}), refs(t.bRequest, optStr), t.ok),
		reg("[method]request.get-scheme", getter(req, func(m *message) component.Value { return m.scheme }), refs(t.bRequest), optScheme),
		reg("[method]request.set-scheme", setter(req, func(m *message, v component.Value) bool {
			m.scheme = v
			return true
		}), refs(t.bRequest, optScheme), t.ok),
		reg("[method]request.get-authority", getter(req, func(m *message) component.Value { return m.authority }), refs(t.bRequest), optStr),
		reg("[method]request.set-authority", setter(req, func(m *message, v component.Value) bool {
			if s, ok := v.(string); ok && strings.ContainsAny(s, " /?#\r\n\x00") {
				return false
			}
			m.authority = v
			return true
		}), refs(t.bRequest, optStr), t.ok),
		reg("[method]request.get-options", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			m, err := req(args)
			if err != nil {
				return nil, err
			}
			if m.options == nil {
				return []component.Value{nil}, nil
			}
			o := *m.options
			o.immutable = true
			return []component.Value{x.own(optionsTag, x.options.add(&o))}, nil
		}, refs(t.bRequest), optOwnOptions),
		reg("[method]request.get-headers", headers(req), refs(t.bRequest), t.fields),
		reg("[static]request.consume-body", x.consumeBody(&x.requests, requestTag), refs(t.request, t.outcomeFuture), t.consumed),

		reg("[constructor]request-options", func(context.Context, []component.Value) ([]component.Value, error) {
			return []component.Value{x.options.add(&requestOptions{})}, nil
		}, nil, t.options),
		reg("[method]request-options.get-connect-timeout", connGet, refs(t.bOptions), optDur),
		reg("[method]request-options.set-connect-timeout", connSet, refs(t.bOptions, optDur), optErr),
		reg("[method]request-options.get-first-byte-timeout", fbGet, refs(t.bOptions), optDur),
		reg("[method]request-options.set-first-byte-timeout", fbSet, refs(t.bOptions, optDur), optErr),
		reg("[method]request-options.get-between-bytes-timeout", bbGet, refs(t.bOptions), optDur),
		reg("[method]request-options.set-between-bytes-timeout", bbSet, refs(t.bOptions, optDur), optErr),
		reg("[method]request-options.clone", func(_ context.Context, args []component.Value) ([]component.Value, error) {
			o, err := x.option(args[0])
			if err != nil {
				return nil, err
			}
			c := *o
			c.immutable = false
			return []component.Value{x.options.add(&c)}, nil
		}, refs(t.bOptions), t.options),

		reg("[static]response.new", x.newMessage(&x.responses, responseTag, false),
			refs(t.fields, optBody, t.trailersFuture), t.messageAndSent),
		reg("[method]response.get-status-code", getter(resp, func(m *message) component.Value { return m.status }), refs(t.bResponse), t.u16),
		reg("[method]response.set-status-code", setter(resp, func(m *message, v component.Value) bool {
			s, _ := v.(uint32)
			if s < 100 || s > 999 {
				return false
			}
			m.status = s
			return true
		}), refs(t.bResponse, t.u16), t.ok),
		reg("[method]response.get-headers", headers(resp), refs(t.bResponse), t.fields),
		reg("[static]response.consume-body", x.consumeBody(&x.responses, responseTag), refs(t.response, t.outcomeFuture), t.consumed),

		component.WithAsyncImportCustom(iface("http", "client", v), "send", x.send,
			t.fn(refs(t.request), t.sendResult), t.tbl.Resolver()),
		component.WithResourceTag(types, "fields", fieldsTag),
		component.WithResourceTag(types, "request", requestTag),
		component.WithResourceTag(types, "request-options", optionsTag),
		component.WithResourceTag(types, "response", responseTag),
	)
}

func (x *httpHost) option(v component.Value) (*requestOptions, error) {
	rep, _ := v.(uint32)
	o, ok := x.options.get(rep)
	if !ok {
		return nil, fmt.Errorf("wasi:http: request-options %d is not live", rep)
	}
	return o, nil
}

// dtors release what the guest drops.
func (x *httpHost) dtors() []component.Option {
	return []component.Option{
		component.WithHostResourceDtor(fieldsTag, func(_ context.Context, rep uint32) error {
			x.fields.remove(rep)
			return nil
		}),
		component.WithHostResourceDtor(requestTag, func(_ context.Context, rep uint32) error {
			if m, ok := x.requests.remove(rep); ok {
				m.body.discard()
			}
			return nil
		}),
		component.WithHostResourceDtor(responseTag, func(_ context.Context, rep uint32) error {
			if m, ok := x.responses.remove(rep); ok {
				m.body.discard()
			}
			return nil
		}),
		component.WithHostResourceDtor(optionsTag, func(_ context.Context, rep uint32) error {
			x.options.remove(rep)
			return nil
		}),
	}
}

// discard drops a body no one will consume.
func (b *body) discard() {
	if b == nil {
		return
	}
	if b.stream != nil {
		b.stream.Close()
	}
	if b.trailers != nil {
		b.trailers.Close()
	}
	if b.sent != nil {
		settle(b.sent, errResult(internalError("the message was dropped unsent")))
	}
	if b.r != nil {
		b.r.Close()
	}
}

// newMessage is request.new or response.new: a message whose body is the
// guest's, and the future the host completes once the body is sent.
func (x *httpHost) newMessage(tbl *table[*message], tag uint32, isRequest bool) component.HostFunc {
	t := httpTypesOnce()
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		hrep, _ := args[0].(uint32)
		f, ok := x.fields.remove(hrep)
		if !ok {
			return nil, fmt.Errorf("wasi:http: fields %d is not live", hrep)
		}
		f.immutable = true
		trailers, ok := args[2].(*component.FutureReader)
		if !ok {
			return nil, fmt.Errorf("wasi:http: trailers is %T, not a future", args[2])
		}
		sentW, sentR, err := x.h.inst.NewFutureOf(&t.outcome, t.tbl.Resolver())
		if err != nil {
			return nil, err
		}
		b := &body{trailers: trailers, sent: sentW}
		if args[1] != nil {
			if b.stream, ok = args[1].(*component.StreamReader); !ok {
				return nil, fmt.Errorf("wasi:http: contents is %T, not a stream", args[1])
			}
		}
		m := &message{headers: f, body: b, status: 200, method: variant(0, nil)}
		if isRequest && args[3] != nil {
			orep, err := x.take(optionsTag, args[3])
			if err != nil {
				return nil, err
			}
			if m.options, ok = x.options.remove(orep); !ok {
				return nil, fmt.Errorf("wasi:http: request-options %d is not live", orep)
			}
		}
		return []component.Value{[]component.Value{x.own(tag, tbl.add(m)), sentR}}, nil
	}
}

// consumeBody is request.consume-body or response.consume-body: the body as
// a stream and a trailers future, and done, the guest's word on how reading
// it went.
func (x *httpHost) consumeBody(tbl *table[*message], tag uint32) component.HostFunc {
	t := httpTypesOnce()
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		rep, _ := args[0].(uint32)
		m, ok := tbl.remove(rep)
		if !ok {
			return nil, fmt.Errorf("wasi:http: message %d is not live", rep)
		}
		done, ok := args[1].(*component.FutureReader)
		if !ok {
			return nil, fmt.Errorf("wasi:http: res is %T, not a future", args[1])
		}
		b := m.body
		m.body = nil
		if b.r == nil {
			// The guest's own body, handed back: the guest's word on reading
			// it is how sending it went. Its trailers come through a future
			// of the host's, since a component may not read a future of
			// resources that it writes itself.
			done.Get(func(_ component.CopyResult, v component.Value) {
				if v == nil {
					v = component.ResultValue{}
				}
				settle(b.sent, v)
				done.Close()
			})
			stream := component.Value(b.stream)
			if b.stream == nil {
				w, r, err := x.h.inst.NewStreamOf(&t.u8, nil)
				if err != nil {
					return nil, err
				}
				w.Close()
				stream = r
			}
			tw, tr, err := x.h.inst.NewFutureOf(&t.trailers, t.tbl.Resolver())
			if err != nil {
				return nil, err
			}
			b.trailers.Get(func(res component.CopyResult, v component.Value) {
				b.trailers.Close()
				if v == nil && res == component.CopyDropped {
					tw.Close()
					return
				}
				settle(tw, v)
			})
			return []component.Value{[]component.Value{stream, tr}}, nil
		}
		done.Get(func(component.CopyResult, component.Value) { done.Close() })
		sw, sr, err := x.h.inst.NewStreamOf(&t.u8, nil)
		if err != nil {
			return nil, err
		}
		tw, tr, err := x.h.inst.NewFutureOf(&t.trailers, t.tbl.Resolver())
		if err != nil {
			return nil, err
		}
		p := &bodyPump{x: x, r: b.r, w: sw, trailers: tw, hostTrails: b.hostTrails}
		p.fill()
		return []component.Value{[]component.Value{sr, tr}}, nil
	}
}

// bodyPump writes a body the host received to a guest's stream, then its
// trailers to the guest's future.
type bodyPump struct {
	x          *httpHost
	r          io.ReadCloser
	w          *component.StreamWriter
	trailers   *component.FutureWriter
	hostTrails func() http.Header
	buf        []byte
}

func (p *bodyPump) fill() {
	post := p.x.h.inst.Hold()
	go func() {
		if p.buf == nil {
			p.buf = make([]byte, stdioChunk)
		}
		n, err := p.r.Read(p.buf)
		post(func() error {
			if n > 0 {
				p.offer(p.buf[:n], err)
			} else {
				p.end(err)
			}
			return nil
		})
	}()
}

func (p *bodyPump) offer(chunk []byte, err error) {
	p.w.WriteBytes(chunk, func(res component.CopyResult, n uint32) {
		switch {
		case res == component.CopyDropped:
			p.r.Close()
			settle(p.trailers, component.ResultValue{})
		case int(n) < len(chunk):
			p.offer(chunk[n:], err)
		case err != nil:
			p.end(err)
		default:
			p.fill()
		}
	})
}

func (p *bodyPump) end(err error) {
	p.w.Close()
	p.r.Close()
	if err != nil && err != io.EOF {
		settle(p.trailers, errResult(errorCodeOf(err)))
		return
	}
	var tr http.Header
	if p.hostTrails != nil {
		tr = p.hostTrails()
	}
	if len(tr) == 0 {
		settle(p.trailers, component.ResultValue{})
		return
	}
	// The future's own<fields> is a rep here: the copy to the guest mints its
	// handle.
	settle(p.trailers, component.ResultValue{Payload: p.x.fields.add(fieldsOf(tr, true))})
}

// errorCodeOf is the error-code for a failed exchange.
func errorCodeOf(err error) component.VariantValue {
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		if dns.IsNotFound {
			return variant(errDestinationNotFound, nil)
		}
		return variant(errDNSError, []component.Value{nil, nil})
	case errors.Is(err, syscall.ECONNREFUSED):
		return variant(errConnectionRefused, nil)
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return variant(errConnectionTimeout, nil)
	case errors.As(err, &op):
		return variant(errHTTPProtocolError, nil)
	}
	return internalError(err.Error())
}

// send is client.send: it sends the request with net/http, streaming its
// body from the guest, and resolves with the response once its head arrives.
func (x *httpHost) send(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
	rep, _ := args[0].(uint32)
	m, ok := x.requests.remove(rep)
	if !ok {
		return fmt.Errorf("wasi:http: request %d is not live", rep)
	}
	ctx, cancel := context.WithCancel(ctx)
	req, err := m.httpRequest(ctx)
	if err != nil {
		cancel()
		m.body.discard()
		call.Resolve([]component.Value{errResult(variant(errHTTPRequestURIInvalid, nil))})
		return nil
	}
	b := m.body
	if b.stream != nil {
		pr, pw := io.Pipe()
		req.Body = pr
		req.Trailer = http.Header{}
		x.sendBody(b, pw, req.Trailer)
	} else {
		x.sendTrailersOnly(b)
	}
	client := x.h.cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	client = m.options.client(client)
	// A cancel ends the exchange; the response, if one still arrives, is
	// no one's.
	cancelled := false
	call.OnCancel(func() {
		cancelled = true
		cancel()
		call.ResolveCancelled()
	})
	post := x.h.inst.Hold()
	go func() {
		resp, err := client.Do(req)
		post(func() error {
			if cancelled {
				if err == nil {
					resp.Body.Close()
				}
				return nil
			}
			if err != nil {
				cancel()
				call.Resolve([]component.Value{errResult(errorCodeOf(err))})
				return nil
			}
			r := &message{
				status: uint32(resp.StatusCode), headers: fieldsOf(resp.Header, true),
				body: &body{r: cancelOnClose{resp.Body, cancel}, hostTrails: func() http.Header { return resp.Trailer }},
			}
			call.Resolve([]component.Value{component.ResultValue{Payload: x.own(responseTag, x.responses.add(r))}})
			return nil
		})
	}()
	return nil
}

// cancelOnClose is a response body that releases its exchange's context
// once closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// sendBody copies the guest's body into pw, a chunk at a time off the
// scheduler, then its trailers into trailer, and reports how it went on the
// future request.new returned.
func (x *httpHost) sendBody(b *body, pw *io.PipeWriter, trailer http.Header) {
	buf := make([]byte, stdioChunk)
	var next func(component.CopyResult, uint32)
	finish := func(err error) {
		if err != nil {
			pw.CloseWithError(err)
			settle(b.sent, errResult(internalError(err.Error())))
			return
		}
		b.trailers.Get(func(_ component.CopyResult, v component.Value) {
			b.trailers.Close()
			rv, _ := v.(component.ResultValue)
			if rv.IsErr {
				pw.CloseWithError(errors.New("the guest failed the body"))
				settle(b.sent, component.ResultValue{})
				return
			}
			if rep, ok := rv.Payload.(uint32); ok {
				if f, ok := x.fields.remove(rep); ok {
					for k, vs := range f.header() {
						trailer[k] = vs
					}
				}
			}
			pw.Close()
			settle(b.sent, component.ResultValue{})
		})
	}
	next = func(res component.CopyResult, n uint32) {
		if n == 0 {
			if res == component.CopyDropped {
				finish(nil)
			} else {
				b.stream.ReadBytes(buf, next)
			}
			return
		}
		post := x.h.inst.Hold()
		chunk := buf[:n]
		go func() {
			_, err := pw.Write(chunk)
			post(func() error {
				switch {
				case err != nil:
					b.stream.Close()
					finish(err)
				case res == component.CopyDropped:
					finish(nil)
				default:
					b.stream.ReadBytes(buf, next)
				}
				return nil
			})
		}()
	}
	b.stream.ReadBytes(buf, next)
}

// sendTrailersOnly settles a bodyless request: its trailers, if any, have
// nowhere to go.
func (x *httpHost) sendTrailersOnly(b *body) {
	b.trailers.Get(func(_ component.CopyResult, v component.Value) {
		b.trailers.Close()
		if rv, ok := v.(component.ResultValue); ok {
			if rep, ok := rv.Payload.(uint32); ok {
				x.fields.remove(rep)
			}
		}
		settle(b.sent, component.ResultValue{})
	})
}

// client is c with o's timeouts.
func (o *requestOptions) client(c *http.Client) *http.Client {
	if o == nil || o.connect == nil && o.firstByte == nil {
		return c
	}
	base, ok := c.Transport.(*http.Transport)
	if c.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		return c
	}
	tr := base.Clone()
	if d, ok := o.connect.(uint64); ok {
		dialer := &net.Dialer{Timeout: time.Duration(d)}
		tr.DialContext = dialer.DialContext
	}
	if d, ok := o.firstByte.(uint64); ok {
		tr.ResponseHeaderTimeout = time.Duration(d)
	}
	cc := *c
	cc.Transport = tr
	return &cc
}

// httpRequest is m as net/http's request, without its body.
func (m *message) httpRequest(ctx context.Context) (*http.Request, error) {
	method := "GET"
	if m.method.Disc < methodOther {
		method = methods[m.method.Disc]
	} else if s, ok := m.method.Payload.(string); ok {
		method = s
	}
	scheme := "https"
	if sv, ok := m.scheme.(component.VariantValue); ok {
		switch sv.Disc {
		case 0:
			scheme = "http"
		case schemeOther:
			scheme, _ = sv.Payload.(string)
		}
	}
	authority, _ := m.authority.(string)
	if authority == "" {
		return nil, errors.New("no authority")
	}
	path, _ := m.pathWithQuery.(string)
	if path == "" {
		path = "/"
	}
	req, err := http.NewRequestWithContext(ctx, method, scheme+"://"+authority+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header = m.headers.header()
	return req, nil
}
