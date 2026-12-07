package wasip3

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/samyfodil/wazy/component"
)

type tcpState uint8

const (
	tcpUnbound tcpState = iota
	tcpBound
	tcpConnecting
	tcpConnected
	tcpListening
	tcpClosed
)

// tcpSocket is a wasi:sockets tcp-socket. Go binds and listens in one call,
// so a bound socket already holds its listener: bind reports what binding
// does (address-in-use, the port it chose) when the guest binds. A bound
// socket that then connects closes that listener and dials from its
// address.
type tcpSocket struct {
	family         uint32
	state          tcpState
	l              net.Listener
	conn           net.Conn
	sent, received bool
	// opts are the options as set and defaulted; set marks the ones the
	// guest set, which are all a new connection is given beyond keep-alive.
	opts, set sockOpts
}

// sockOpts are a socket's options: kept as set, and applied to its
// connection or listener as Go can. What get reports is what was set; the
// interface lets an implementation round or ignore each of them.
type sockOpts struct {
	keepAlive        bool
	idle, interval   time.Duration
	count            uint32
	hopLimit         uint8
	recvBuf, sendBuf uint64
}

// defaultOpts are Linux's defaults, reported until the guest sets its own.
func defaultOpts() sockOpts {
	return sockOpts{idle: 2 * time.Hour, interval: 75 * time.Second, count: 9, hopLimit: 64, recvBuf: 1 << 17, sendBuf: 1 << 14}
}

type rawConner interface {
	SyscallConn() (syscall.RawConn, error)
}

// apply sets o on c, a connection or a listener. Only what the guest set is
// applied beyond keep-alive, which is always: Go turns it on by default.
func (o *sockOpts) apply(c any, family uint32, set sockOpts) error {
	if tc, ok := c.(*net.TCPConn); ok {
		if err := tc.SetKeepAliveConfig(net.KeepAliveConfig{Enable: o.keepAlive, Idle: o.idle, Interval: o.interval, Count: int(o.count)}); err != nil {
			return err
		}
	}
	type buffers interface {
		SetReadBuffer(int) error
		SetWriteBuffer(int) error
	}
	if b, ok := c.(buffers); ok {
		if set.recvBuf != 0 {
			if err := b.SetReadBuffer(clampInt(o.recvBuf)); err != nil {
				return err
			}
		}
		if set.sendBuf != 0 {
			if err := b.SetWriteBuffer(clampInt(o.sendBuf)); err != nil {
				return err
			}
		}
	}
	if rc, ok := c.(rawConner); ok && set.hopLimit != 0 {
		raw, err := rc.SyscallConn()
		if err != nil {
			return err
		}
		return setHopLimit(raw, family, o.hopLimit)
	}
	return nil
}

func clampInt(v uint64) int {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(v)
}

// netHost is the host of one instance's wasi:sockets.
type netHost struct {
	h    *host
	tcps table[*tcpSocket]
	udps table[*udpSocket]
}

func (x *netHost) tcp(v component.Value) (*tcpSocket, error) {
	rep, _ := v.(uint32)
	s, ok := x.tcps.get(rep)
	if !ok {
		return nil, fmt.Errorf("wasi:sockets: tcp-socket %d is not live", rep)
	}
	return s, nil
}

func (s *tcpSocket) close() {
	s.state = tcpClosed
	if s.l != nil {
		s.l.Close()
	}
	if s.conn != nil {
		s.conn.Close()
	}
}

// closeAll closes every socket the guest still holds, when its instance
// closes.
func (x *netHost) closeAll() {
	for i, live := range x.tcps.live {
		if live {
			x.tcps.items[i].close()
		}
	}
	for i, live := range x.udps.live {
		if live {
			x.udps.items[i].close()
		}
	}
}

func (x *netHost) dial(ctx context.Context, network, address string, local net.Addr) (net.Conn, error) {
	if d := x.h.cfg.Dial; d != nil {
		return d(ctx, network, address, local)
	}
	d := net.Dialer{LocalAddr: local, KeepAlive: -1}
	return d.DialContext(ctx, network, address)
}

func (x *netHost) listen(network, address string) (net.Listener, error) {
	if l := x.h.cfg.Listen; l != nil {
		return l(network, address)
	}
	// Go listens with Multipath TCP where it can, and Linux sets no hop
	// limit on a Multipath TCP listener: a guest asked for TCP.
	lc := net.ListenConfig{KeepAlive: -1}
	lc.SetMultipathTCP(false)
	return lc.Listen(context.Background(), network, address)
}

func (x *netHost) sockOptions(v string) []component.Option {
	t := sockTypesOnce()
	types := iface("sockets", "types", v)
	var reg regFunc = func(name string, fn component.HostFunc, params []component.TypeRef, result *component.TypeRef) component.Option {
		var res component.TypeRef
		if result != nil {
			res = *result
		}
		return component.WithImportCustom(types, name, fn, t.tbl.Func(params, res), t.tbl.Resolver())
	}
	var async asyncFunc = func(name string, fn component.AsyncHostFunc, params []component.TypeRef, result component.TypeRef) component.Option {
		return component.WithAsyncImportCustom(types, name, fn, t.tbl.Func(params, result), t.tbl.Resolver())
	}
	b := t.tcpBorrow
	opts := []component.Option{
		component.WithResourceTag(types, "tcp-socket", tcpTag),
		component.WithResourceTag(types, "udp-socket", udpTag),
		reg("[static]tcp-socket.create", x.tcpCreate, refs(t.family), &t.createTCP),
		reg("[method]tcp-socket.bind", x.tcpBind, refs(b, t.sockAddr), &t.ok),
		async("[method]tcp-socket.connect", x.tcpConnect, refs(b, t.sockAddr), t.ok),
		reg("[method]tcp-socket.listen", x.tcpListen, refs(b), &t.listenResult),
		reg("[method]tcp-socket.send", x.tcpSend, refs(b, t.byteStream), &t.outcomeFuture),
		reg("[method]tcp-socket.receive", x.tcpReceive, refs(b), &t.receivePair),
		reg("[method]tcp-socket.get-local-address", x.tcpLocalAddress, refs(b), &t.addrResult),
		reg("[method]tcp-socket.get-remote-address", x.tcpRemoteAddress, refs(b), &t.addrResult),
		reg("[method]tcp-socket.get-is-listening", x.tcpIsListening, refs(b), &t.boolean),
		reg("[method]tcp-socket.get-address-family", x.tcpFamily, refs(b), &t.family),
		reg("[method]tcp-socket.set-listen-backlog-size", x.tcpSetBacklog, refs(b, t.u64), &t.ok),
	}
	for _, o := range []struct {
		name   string
		typ    component.TypeRef
		result *component.TypeRef
	}{
		{"keep-alive-enabled", t.boolean, &t.boolResult},
		{"keep-alive-idle-time", t.u64, &t.durResult},
		{"keep-alive-interval", t.u64, &t.durResult},
		{"keep-alive-count", t.u32, &t.u32Result},
		{"hop-limit", t.u8, &t.u8Result},
		{"receive-buffer-size", t.u64, &t.u64Result},
		{"send-buffer-size", t.u64, &t.u64Result},
	} {
		opts = append(opts,
			reg("[method]tcp-socket.get-"+o.name, x.tcpGetOpt(o.name), refs(b), o.result),
			reg("[method]tcp-socket.set-"+o.name, x.tcpSetOpt(o.name), refs(b, o.typ), &t.ok))
	}
	opts = append(opts, x.udpOptions(reg, async)...)
	return append(opts, x.lookupOptions(v)...)
}

func (x *netHost) dtors() []component.Option {
	return []component.Option{
		component.WithHostResourceDtor(tcpTag, func(_ context.Context, rep uint32) error {
			if s, ok := x.tcps.remove(rep); ok {
				s.close()
			}
			return nil
		}),
		component.WithHostResourceDtor(udpTag, func(_ context.Context, rep uint32) error {
			if s, ok := x.udps.remove(rep); ok {
				s.close()
			}
			return nil
		}),
		component.WithCloseHook(x.closeAll),
	}
}

// familyOf is an ip-address-family argument, and whether it is one.
func familyOf(v component.Value) (uint32, bool) {
	f, ok := v.(uint32)
	return f, ok && (f == familyIPv4 || f == familyIPv6)
}

func (x *netHost) tcpCreate(_ context.Context, args []component.Value) ([]component.Value, error) {
	if !x.h.cfg.AllowTCP {
		return []component.Value{sockErrResult(sockAccessDenied)}, nil
	}
	family, ok := familyOf(args[0])
	if !ok {
		return []component.Value{sockErrResult(sockNotSupported)}, nil
	}
	rep := x.tcps.add(&tcpSocket{family: family, opts: defaultOpts()})
	return okResult(x.h.inst.Resources().NewOwn(tcpTag, rep)), nil
}

// sockAddrArg is an ip-socket-address argument; a malformed one is a bug in
// the call.
func sockAddrArg(v component.Value) (netip.AddrPort, uint32, error) {
	ap, family, ok := sockAddrOf(v)
	if !ok {
		return ap, 0, fmt.Errorf("wasi:sockets: %#v is not an ip-socket-address", v)
	}
	return ap, family, nil
}

func (x *netHost) tcpBind(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	ap, family, err := sockAddrArg(args[1])
	if err != nil {
		return nil, err
	}
	switch {
	case !checkAddr(ap, s.family, family, false):
		return []component.Value{sockErrResult(sockInvalidArgument)}, nil
	case s.state != tcpUnbound:
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	l, err := x.listen(network("tcp", s.family), ap.String())
	if err != nil {
		return []component.Value{sockErr(err)}, nil
	}
	s.l, s.state = l, tcpBound
	return okResult(nil), nil
}

// tcpConnect dials off the scheduler. A guest that cancels the call ends
// the dial, and the socket is then closed, as after any failed connect.
func (x *netHost) tcpConnect(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
	s, err := x.tcp(args[0])
	if err != nil {
		return err
	}
	ap, family, err := sockAddrArg(args[1])
	if err != nil {
		return err
	}
	switch {
	case !checkAddr(ap, s.family, family, true):
		call.Resolve([]component.Value{sockErrResult(sockInvalidArgument)})
		return nil
	case s.state != tcpUnbound && s.state != tcpBound:
		call.Resolve([]component.Value{sockErrResult(sockInvalidState)})
		return nil
	}
	var local net.Addr
	if s.l != nil {
		local = s.l.Addr()
		s.l.Close()
		s.l = nil
	}
	s.state = tcpConnecting
	dctx, cancel := context.WithCancel(ctx)
	cancelled := false
	call.OnCancel(func() {
		cancelled = true
		cancel()
		s.state = tcpClosed
		call.ResolveCancelled()
	})
	post := x.h.inst.Hold()
	go func() {
		c, err := x.dial(dctx, network("tcp", s.family), ap.String(), local)
		post(func() error {
			cancel()
			switch {
			case cancelled:
				if err == nil {
					c.Close()
				}
			case err != nil:
				s.state = tcpClosed
				call.Resolve([]component.Value{sockErr(err)})
			case s.state != tcpConnecting:
				// Dropped while connecting: nothing holds the connection.
				c.Close()
				call.Resolve([]component.Value{sockErrResult(sockInvalidState)})
			default:
				s.conn, s.state = c, tcpConnected
				// The guest's options were taken when it set them, before
				// there was a connection; one the connection refuses stays
				// as the system set it.
				_ = s.opts.apply(c, s.family, s.set)
				call.Resolve(okResult(nil))
			}
			return nil
		})
	}()
	return nil
}

// tcpListen streams the connections the socket accepts, one at a time: the
// next is accepted once the guest has taken the last.
func (x *netHost) tcpListen(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	switch s.state {
	case tcpUnbound:
		l, err := x.listen(network("tcp", s.family), anyAddr(s.family).String())
		if err != nil {
			return []component.Value{sockErr(err)}, nil
		}
		s.l = l
	case tcpBound:
	default:
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	s.state = tcpListening
	t := sockTypesOnce()
	sw, sr := newStream(x.h.inst, &t.tcp, t.tbl.Resolver())
	x.accept(s, s.l, sw)
	return okResult(sr), nil
}

func (x *netHost) accept(s *tcpSocket, l net.Listener, sw *component.StreamWriter) {
	post := x.h.inst.Hold()
	go func() {
		c, err := acceptRetrying(l)
		post(func() error {
			if err != nil {
				sw.Close()
				return nil
			}
			a := &tcpSocket{family: s.family, state: tcpConnected, conn: c, opts: s.opts, set: s.set}
			_ = a.opts.apply(c, a.family, a.set)
			rep := x.tcps.add(a)
			sw.Write([]component.Value{rep}, func(_ component.CopyResult, n uint32) {
				if n == 0 {
					x.tcps.remove(rep)
					c.Close()
					sw.Close()
					return
				}
				x.accept(s, l, sw)
			})
			return nil
		})
	}()
}

// acceptRetrying is l's next connection. An error other than l closing is
// one connection failing, which the guest never sees: accept goes on, after
// a pause that grows while errors repeat.
func acceptRetrying(l net.Listener) (net.Conn, error) {
	delay := 5 * time.Millisecond
	for {
		c, err := l.Accept()
		if err == nil || errors.Is(err, net.ErrClosed) {
			return c, err
		}
		time.Sleep(delay)
		delay = min(2*delay, time.Second)
	}
}

// sockOutcome is a future of how a send or receive went, completed by the
// returned func.
func (x *netHost) sockOutcome() (*component.FutureReader, func(err error)) {
	t := sockTypesOnce()
	fw, fr := newFuture(x.h.inst, &t.ok, t.tbl.Resolver())
	return fr, func(err error) {
		if err != nil {
			settle(fw, sockErr(err))
			return
		}
		settle(fw, component.ResultValue{})
	}
}

// failedOutcome is a future already settled with code.
func (x *netHost) failedOutcome(code uint32) *component.FutureReader {
	t := sockTypesOnce()
	fw, fr := newFuture(x.h.inst, &t.ok, t.tbl.Resolver())
	settle(fw, sockErrResult(code))
	return fr
}

// tcpSend writes what the guest sends to the connection, each write off the
// scheduler; the guest dropping the stream shuts the connection's write
// side, as shutdown(SHUT_WR) does.
func (x *netHost) tcpSend(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	r, ok := args[1].(*component.StreamReader)
	if !ok {
		return nil, fmt.Errorf("wasi:sockets: data is %T, not a stream", args[1])
	}
	if s.state != tcpConnected || s.sent {
		r.Close()
		return []component.Value{x.failedOutcome(sockInvalidState)}, nil
	}
	s.sent = true
	fr, done := x.sockOutcome()
	conn := s.conn
	drainAsync(r, func(p []byte, written func(error)) {
		post := x.h.inst.Hold()
		go func() {
			_, err := conn.Write(p)
			post(func() error {
				written(err)
				return nil
			})
		}()
	}, func(err error) {
		if err == nil {
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				err = cw.CloseWrite()
			}
		}
		done(err)
	})
	return []component.Value{fr}, nil
}

// tcpReceive streams what the peer sends until it shuts its write side; the
// guest dropping the stream shuts the connection's read side.
func (x *netHost) tcpReceive(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	t := sockTypesOnce()
	sw, sr := newStream(x.h.inst, &t.u8, nil)
	if s.state != tcpConnected || s.received {
		sw.Close()
		return []component.Value{[]component.Value{sr, x.failedOutcome(sockInvalidState)}}, nil
	}
	s.received = true
	fr, done := x.sockOutcome()
	conn := s.conn
	p := &pump{inst: x.h.inst, read: conn.Read, w: sw, end: func(err error) {
		if err == nil {
			if cr, ok := conn.(interface{ CloseRead() error }); ok {
				_ = cr.CloseRead()
			}
		}
		done(err)
	}}
	p.start()
	return []component.Value{[]component.Value{sr, fr}}, nil
}

func (x *netHost) addrResult(a net.Addr, family uint32) []component.Value {
	ap, ok := addrPortOf(a)
	if !ok {
		return []component.Value{sockErrResult(sockInvalidState)}
	}
	return okResult(sockAddrValue(ap, family))
}

func (x *netHost) tcpLocalAddress(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	switch s.state {
	case tcpBound, tcpListening:
		return x.addrResult(s.l.Addr(), s.family), nil
	case tcpConnected:
		return x.addrResult(s.conn.LocalAddr(), s.family), nil
	}
	return []component.Value{sockErrResult(sockInvalidState)}, nil
}

func (x *netHost) tcpRemoteAddress(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	if s.state != tcpConnected {
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	return x.addrResult(s.conn.RemoteAddr(), s.family), nil
}

func (x *netHost) tcpIsListening(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	return []component.Value{s.state == tcpListening}, nil
}

func (x *netHost) tcpFamily(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	return []component.Value{s.family}, nil
}

// tcpSetBacklog accepts any size but 0: Go sets the backlog itself, which
// the interface lets an implementation do.
func (x *netHost) tcpSetBacklog(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.tcp(args[0])
	if err != nil {
		return nil, err
	}
	switch v, _ := args[1].(uint64); {
	case v == 0:
		return []component.Value{sockErrResult(sockInvalidArgument)}, nil
	case s.state == tcpConnecting || s.state == tcpConnected:
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	return okResult(nil), nil
}

// getOpt is the option named name, as its getter reports it.
func getOpt(o *sockOpts, name string) component.Value {
	switch name {
	case "keep-alive-enabled":
		return o.keepAlive
	case "keep-alive-idle-time":
		return uint64(o.idle)
	case "keep-alive-interval":
		return uint64(o.interval)
	case "keep-alive-count":
		return o.count
	case "hop-limit", "unicast-hop-limit":
		return uint32(o.hopLimit)
	case "receive-buffer-size":
		return o.recvBuf
	}
	return o.sendBuf
}

// setOpt sets the option named name to v on o, and marks it set on set. It
// reports false for a value the option refuses: every one but
// keep-alive-enabled refuses 0.
func setOpt(o, set *sockOpts, name string, v component.Value) bool {
	switch name {
	case "keep-alive-enabled":
		o.keepAlive, _ = v.(bool)
		return true
	case "keep-alive-idle-time":
		d, _ := v.(uint64)
		o.idle = time.Duration(min(d, math.MaxInt64))
		return d != 0
	case "keep-alive-interval":
		d, _ := v.(uint64)
		o.interval = time.Duration(min(d, math.MaxInt64))
		return d != 0
	case "keep-alive-count":
		o.count, _ = v.(uint32)
		return o.count != 0
	case "hop-limit", "unicast-hop-limit":
		h, _ := v.(uint32)
		o.hopLimit = uint8(h)
		set.hopLimit = o.hopLimit
		return o.hopLimit != 0
	case "receive-buffer-size":
		o.recvBuf, _ = v.(uint64)
		set.recvBuf = o.recvBuf
		return o.recvBuf != 0
	}
	o.sendBuf, _ = v.(uint64)
	set.sendBuf = o.sendBuf
	return o.sendBuf != 0
}

func (x *netHost) tcpGetOpt(name string) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		s, err := x.tcp(args[0])
		if err != nil {
			return nil, err
		}
		return okResult(getOpt(&s.opts, name)), nil
	}
}

// tcpSetOpt sets an option, and applies it to the socket's connection or
// listener if it has one; a later connection gets it when it is made.
func (x *netHost) tcpSetOpt(name string) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		s, err := x.tcp(args[0])
		if err != nil {
			return nil, err
		}
		o, set := s.opts, sockOpts{}
		if !setOpt(&o, &set, name, args[1]) {
			return []component.Value{sockErrResult(sockInvalidArgument)}, nil
		}
		var live any
		switch {
		case s.conn != nil:
			live = s.conn
		case s.l != nil:
			live = s.l
		}
		if live != nil {
			if err := o.apply(live, s.family, set); err != nil {
				return []component.Value{sockErr(err)}, nil
			}
		}
		s.opts = o
		mergeSet(&s.set, set)
		return okResult(nil), nil
	}
}
