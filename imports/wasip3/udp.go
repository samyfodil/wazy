package wasip3

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/samyfodil/wazy/component"
)

// udpSocket is a wasi:sockets udp-socket. Its "connection" is kept here,
// not in the system socket: connect only names the one peer send and
// receive then deal with, so it needs no new socket, and a disconnect can
// undo it.
type udpSocket struct {
	family uint32
	conn   net.PacketConn
	// peer is the connected peer, nil while there is none.
	peer   *netip.AddrPort
	closed bool
	opts   sockOpts
	set    sockOpts

	// in carries what the socket's reader takes off the system socket, a
	// datagram at a time, until done closes with the socket. The reader
	// starts with the first receive.
	in   chan datagram
	done chan struct{}
	// waiting are the receives not resolved yet, in the order they came.
	// While there are any, fetching stops the fetch that brings them the
	// reader's next datagram. kept are datagrams that came with no receive
	// waiting, for the receives after them.
	waiting  []*udpRecv
	fetching chan struct{}
	kept     []datagram
}

type datagram struct {
	p    []byte
	from netip.AddrPort
	err  error
}

func (s *udpSocket) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.conn != nil {
		s.conn.Close()
	}
	if s.done != nil {
		close(s.done)
	}
}

// startReader starts the goroutine that reads s's datagrams, if it has not.
func (s *udpSocket) startReader() {
	if s.in != nil {
		return
	}
	s.in, s.done = make(chan datagram), make(chan struct{})
	conn, in, done := s.conn, s.in, s.done
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			n, a, err := conn.ReadFrom(buf)
			d := datagram{err: err}
			if err == nil {
				d.p = bytes.Clone(buf[:n])
				d.from, _ = addrPortOf(a)
			}
			select {
			case in <- d:
			case <-done:
				return
			}
		}
	}()
}

// wanted reports whether a receive takes d: once s is connected, only what
// its peer sent.
func (s *udpSocket) wanted(d datagram) bool {
	return d.err != nil || s.peer == nil || sameAddr(d.from, *s.peer)
}

func (x *netHost) udp(v component.Value) (*udpSocket, error) {
	rep, _ := v.(uint32)
	s, ok := x.udps.get(rep)
	if !ok {
		return nil, fmt.Errorf("wasi:sockets: udp-socket %d is not live", rep)
	}
	return s, nil
}

func (x *netHost) listenPacket(network, address string) (net.PacketConn, error) {
	if l := x.h.cfg.ListenPacket; l != nil {
		return l(network, address)
	}
	return net.ListenPacket(network, address)
}

// bind binds s to ap, applying the options the guest set before.
func (x *netHost) udpBind(s *udpSocket, ap netip.AddrPort) error {
	c, err := x.listenPacket(network("udp", s.family), ap.String())
	if err != nil {
		return err
	}
	if err := s.opts.apply(c, s.family, s.set); err != nil {
		c.Close()
		return err
	}
	s.conn = c
	return nil
}

type regFunc func(name string, fn component.HostFunc, params []component.TypeRef, result *component.TypeRef) component.Option

type asyncFunc func(name string, fn component.AsyncHostFunc, params []component.TypeRef, result component.TypeRef) component.Option

func (x *netHost) udpOptions(reg regFunc, async asyncFunc) []component.Option {
	t := sockTypesOnce()
	b := t.udpBorrow
	opts := []component.Option{
		reg("[static]udp-socket.create", x.udpCreate, refs(t.family), &t.createUDP),
		reg("[method]udp-socket.bind", x.udpBindFunc, refs(b, t.sockAddr), &t.ok),
		reg("[method]udp-socket.connect", x.udpConnect, refs(b, t.sockAddr), &t.ok),
		reg("[method]udp-socket.disconnect", x.udpDisconnect, refs(b), &t.ok),
		async("[method]udp-socket.send", x.udpSend, refs(b, t.bytes, t.optSockAddr), t.ok),
		async("[method]udp-socket.receive", x.udpReceive, refs(b), t.datagramResult),
		reg("[method]udp-socket.get-local-address", x.udpLocalAddress, refs(b), &t.addrResult),
		reg("[method]udp-socket.get-remote-address", x.udpRemoteAddress, refs(b), &t.addrResult),
		reg("[method]udp-socket.get-address-family", x.udpFamily, refs(b), &t.family),
	}
	for _, o := range []struct {
		name   string
		typ    component.TypeRef
		result *component.TypeRef
	}{
		{"unicast-hop-limit", t.u8, &t.u8Result},
		{"receive-buffer-size", t.u64, &t.u64Result},
		{"send-buffer-size", t.u64, &t.u64Result},
	} {
		opts = append(opts,
			reg("[method]udp-socket.get-"+o.name, x.udpGetOpt(o.name), refs(b), o.result),
			reg("[method]udp-socket.set-"+o.name, x.udpSetOpt(o.name), refs(b, o.typ), &t.ok))
	}
	return opts
}

func (x *netHost) udpCreate(_ context.Context, args []component.Value) ([]component.Value, error) {
	if !x.h.cfg.AllowUDP {
		return []component.Value{sockErrResult(sockAccessDenied)}, nil
	}
	family, ok := familyOf(args[0])
	if !ok {
		return []component.Value{sockErrResult(sockNotSupported)}, nil
	}
	rep := x.udps.add(&udpSocket{family: family, opts: defaultOpts()})
	return okResult(x.h.inst.Resources().NewOwn(udpTag, rep)), nil
}

func (x *netHost) udpBindFunc(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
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
	case s.conn != nil:
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	if err := x.udpBind(s, ap); err != nil {
		return []component.Value{sockErr(err)}, nil
	}
	return okResult(nil), nil
}

// implicitBind binds s to a free port if it is not bound yet, as connect
// and send do.
func (x *netHost) implicitBind(s *udpSocket) error {
	if s.conn != nil {
		return nil
	}
	return x.udpBind(s, anyAddr(s.family))
}

func (x *netHost) udpConnect(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
	if err != nil {
		return nil, err
	}
	ap, family, err := sockAddrArg(args[1])
	if err != nil {
		return nil, err
	}
	if !checkAddr(ap, s.family, family, true) {
		return []component.Value{sockErrResult(sockInvalidArgument)}, nil
	}
	if err := x.implicitBind(s); err != nil {
		return []component.Value{sockErr(err)}, nil
	}
	s.peer = &ap
	return okResult(nil), nil
}

func (x *netHost) udpDisconnect(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
	if err != nil {
		return nil, err
	}
	if s.peer == nil {
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	s.peer = nil
	return okResult(nil), nil
}

// sameAddr reports whether a and b name one peer, however Go holds an IPv4
// address.
func sameAddr(a, b netip.AddrPort) bool {
	return a.Port() == b.Port() && a.Addr().Unmap() == b.Addr().Unmap()
}

func (x *netHost) udpSend(_ context.Context, args []component.Value, call *component.AsyncCall) error {
	s, err := x.udp(args[0])
	if err != nil {
		return err
	}
	data, ok := args[1].([]byte)
	if !ok {
		return fmt.Errorf("wasi:sockets: data is %T, not a list<u8>", args[1])
	}
	peer := s.peer
	var to netip.AddrPort
	if peer != nil {
		to = *peer
	}
	if args[2] != nil {
		ap, family, err := sockAddrArg(args[2])
		if err != nil {
			return err
		}
		if !checkAddr(ap, s.family, family, true) || peer != nil && !sameAddr(ap, *peer) {
			call.Resolve([]component.Value{sockErrResult(sockInvalidArgument)})
			return nil
		}
		to = ap
	} else if peer == nil {
		call.Resolve([]component.Value{sockErrResult(sockInvalidArgument)})
		return nil
	}
	if err := x.implicitBind(s); err != nil {
		call.Resolve([]component.Value{sockErr(err)})
		return nil
	}
	conn := s.conn
	post := x.h.inst.Hold()
	go func() {
		_, err := conn.WriteTo(data, net.UDPAddrFromAddrPort(to))
		post(func() error {
			if err != nil {
				call.Resolve([]component.Value{sockErr(err)})
			} else {
				call.Resolve(okResult(nil))
			}
			return nil
		})
	}()
	return nil
}

// maxDatagram is the most a UDP datagram can carry.
const maxDatagram = 1<<16 - 1

// udpReceive takes the next datagram, from the peer alone once the socket
// is connected. A datagram that comes in as the guest cancels the call is
// kept for the next receive, not lost.
func (x *netHost) udpReceive(_ context.Context, args []component.Value, call *component.AsyncCall) error {
	s, err := x.udp(args[0])
	if err != nil {
		return err
	}
	if s.conn == nil {
		call.Resolve([]component.Value{sockErrResult(sockInvalidState)})
		return nil
	}
	r := &udpRecv{s: s, call: call}
	for len(s.kept) > 0 {
		d := s.kept[0]
		s.kept = s.kept[1:]
		if s.wanted(d) {
			r.resolve(d)
			return nil
		}
	}
	s.startReader()
	s.waiting = append(s.waiting, r)
	call.OnCancel(func() {
		s.waiting = slices.DeleteFunc(s.waiting, func(w *udpRecv) bool { return w == r })
		call.ResolveCancelled()
		x.fetch(s)
	})
	x.fetch(s)
	return nil
}

type udpRecv struct {
	s    *udpSocket
	call *component.AsyncCall
}

func (r *udpRecv) resolve(d datagram) {
	if d.err != nil {
		r.call.Resolve([]component.Value{sockErr(d.err)})
		return
	}
	r.call.Resolve(okResult([]component.Value{d.p, sockAddrValue(d.from, r.s.family)}))
}

// fetch brings s's receives the reader's next datagram while any wait, and
// stops once none does.
func (x *netHost) fetch(s *udpSocket) {
	switch {
	case s.closed:
		return
	case len(s.waiting) == 0 && s.fetching != nil:
		close(s.fetching)
		s.fetching = nil
		return
	case len(s.waiting) == 0 || s.fetching != nil:
		return
	}
	stop := make(chan struct{})
	s.fetching = stop
	in, done := s.in, s.done
	post := x.h.inst.Hold()
	go func() {
		var d datagram
		got := false
		// A fetch stopped before it ran takes nothing: a datagram that came
		// in meanwhile stays with the reader for the next receive, which must
		// not find it already kept and complete at once.
		select {
		case <-stop:
		default:
			select {
			case d = <-in:
				got = true
			case <-stop:
			case <-done:
			}
		}
		post(func() error {
			if s.fetching == stop {
				s.fetching = nil
			}
			if got {
				x.deliver(s, d)
			}
			x.fetch(s)
			return nil
		})
	}()
}

// deliver gives d to the first receive waiting, if it wants d, or keeps it
// when none waits.
func (x *netHost) deliver(s *udpSocket, d datagram) {
	if len(s.waiting) == 0 {
		s.kept = append(s.kept, d)
		return
	}
	if !s.wanted(d) {
		return
	}
	r := s.waiting[0]
	s.waiting = s.waiting[1:]
	r.resolve(d)
}

func (x *netHost) udpLocalAddress(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
	if err != nil {
		return nil, err
	}
	if s.conn == nil {
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	return x.addrResult(s.conn.LocalAddr(), s.family), nil
}

func (x *netHost) udpRemoteAddress(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
	if err != nil {
		return nil, err
	}
	if s.peer == nil {
		return []component.Value{sockErrResult(sockInvalidState)}, nil
	}
	return okResult(sockAddrValue(*s.peer, s.family)), nil
}

func (x *netHost) udpFamily(_ context.Context, args []component.Value) ([]component.Value, error) {
	s, err := x.udp(args[0])
	if err != nil {
		return nil, err
	}
	return []component.Value{s.family}, nil
}

func (x *netHost) udpGetOpt(name string) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		s, err := x.udp(args[0])
		if err != nil {
			return nil, err
		}
		return okResult(getOpt(&s.opts, name)), nil
	}
}

func (x *netHost) udpSetOpt(name string) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		s, err := x.udp(args[0])
		if err != nil {
			return nil, err
		}
		o, set := s.opts, sockOpts{}
		if !setOpt(&o, &set, name, args[1]) {
			return []component.Value{sockErrResult(sockInvalidArgument)}, nil
		}
		if s.conn != nil {
			if err := o.apply(s.conn, s.family, set); err != nil {
				return []component.Value{sockErr(err)}, nil
			}
		}
		s.opts = o
		mergeSet(&s.set, set)
		return okResult(nil), nil
	}
}

// mergeSet marks on dst the options set marks.
func mergeSet(dst *sockOpts, set sockOpts) {
	if set.hopLimit != 0 {
		dst.hopLimit = set.hopLimit
	}
	if set.recvBuf != 0 {
		dst.recvBuf = set.recvBuf
	}
	if set.sendBuf != 0 {
		dst.sendBuf = set.sendBuf
	}
}
