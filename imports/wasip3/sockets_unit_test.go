package wasip3

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/samyfodil/wazy/component"
)

// sockErrOf is the error-code case a sockets result holds, or -1 for an
// ok result.
func sockErrOf(t *testing.T, res []component.Value) int {
	t.Helper()
	if len(res) != 1 {
		t.Fatalf("results %#v, want one", res)
	}
	r, ok := res[0].(component.ResultValue)
	if !ok {
		t.Fatalf("result %#v is not a result", res[0])
	}
	if !r.IsErr {
		return -1
	}
	return int(r.Payload.(component.VariantValue).Disc)
}

func newNetHost(cfg Config) *netHost { return &netHost{h: newHost(cfg)} }

// Every method traps on a handle that names no live socket, and on an
// argument the host did not lower from its declared type.
func TestSocketsMalformedArgs(t *testing.T) {
	ctx := context.Background()
	x := newNetHost(Config{AllowTCP: true, AllowUDP: true})
	dead := uint32(9)
	sync := map[string]component.HostFunc{
		"tcp bind":         x.tcpBind,
		"tcp listen":       x.tcpListen,
		"tcp send":         x.tcpSend,
		"tcp receive":      x.tcpReceive,
		"tcp local":        x.tcpLocalAddress,
		"tcp remote":       x.tcpRemoteAddress,
		"tcp is-listening": x.tcpIsListening,
		"tcp family":       x.tcpFamily,
		"tcp backlog":      x.tcpSetBacklog,
		"tcp get":          x.tcpGetOpt("hop-limit"),
		"tcp set":          x.tcpSetOpt("hop-limit"),
		"udp bind":         x.udpBindFunc,
		"udp connect":      x.udpConnect,
		"udp disconnect":   x.udpDisconnect,
		"udp local":        x.udpLocalAddress,
		"udp remote":       x.udpRemoteAddress,
		"udp family":       x.udpFamily,
		"udp get":          x.udpGetOpt("unicast-hop-limit"),
		"udp set":          x.udpSetOpt("unicast-hop-limit"),
	}
	for name, fn := range sync {
		if _, err := fn(ctx, []component.Value{dead, nil}); err == nil {
			t.Errorf("%s on a dead handle: no error", name)
		}
	}
	async := map[string]component.AsyncHostFunc{
		"tcp connect": x.tcpConnect,
		"udp send":    x.udpSend,
		"udp receive": x.udpReceive,
	}
	for name, fn := range async {
		if err := fn(ctx, []component.Value{dead, nil, nil}, nil); err == nil {
			t.Errorf("%s on a dead handle: no error", name)
		}
	}

	tcp := x.tcps.add(&tcpSocket{opts: defaultOpts()})
	udp := x.udps.add(&udpSocket{opts: defaultOpts()})
	for name, fn := range map[string]component.HostFunc{"tcp bind": x.tcpBind, "udp bind": x.udpBindFunc, "udp connect": x.udpConnect} {
		rep := tcp
		if name != "tcp bind" {
			rep = udp
		}
		if _, err := fn(ctx, []component.Value{rep, "junk"}); err == nil {
			t.Errorf("%s with a junk address: no error", name)
		}
	}
	if err := x.tcpConnect(ctx, []component.Value{tcp, "junk"}, nil); err == nil {
		t.Error("tcp connect with a junk address: no error")
	}
	if _, err := x.tcpSend(ctx, []component.Value{tcp, "junk"}); err == nil {
		t.Error("tcp send with junk data: no error")
	}
	if err := x.udpSend(ctx, []component.Value{udp, "junk", nil}, nil); err == nil {
		t.Error("udp send with junk data: no error")
	}
	if err := x.udpSend(ctx, []component.Value{udp, []byte("x"), "junk"}, nil); err == nil {
		t.Error("udp send to a junk address: no error")
	}
}

func TestSockAddrOfMalformed(t *testing.T) {
	v4 := []component.Value{uint32(127), uint32(0), uint32(0), uint32(1)}
	v6 := make([]component.Value, 8)
	for i := range v6 {
		v6[i] = uint32(0)
	}
	badV6 := append([]component.Value{"x"}, v6[1:]...)
	for name, v := range map[string]component.Value{
		"not a variant":   "x",
		"short record":    variant(familyIPv4, []component.Value{uint32(1)}),
		"short v4":        variant(familyIPv4, []component.Value{uint32(1), v4[:3]}),
		"v4 not u8":       variant(familyIPv4, []component.Value{uint32(1), []component.Value{"a", "b", "c", "d"}}),
		"short v6 record": variant(familyIPv6, []component.Value{uint32(1), uint32(0), v6}),
		"short v6":        variant(familyIPv6, []component.Value{uint32(1), uint32(0), v6[:7], uint32(0)}),
		"v6 not u16":      variant(familyIPv6, []component.Value{uint32(1), uint32(0), badV6, uint32(0)}),
		"no such family":  variant(2, []component.Value{uint32(1), v4}),
	} {
		if _, _, ok := sockAddrOf(v); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	ap, family, ok := sockAddrOf(variant(familyIPv6, []component.Value{uint32(80), uint32(0), v6, uint32(3)}))
	if !ok || family != familyIPv6 || ap.String() != "[::%3]:80" {
		t.Errorf("scoped v6: %v %d %v", ap, family, ok)
	}
}

func TestScopeID(t *testing.T) {
	for zone, want := range map[string]uint32{"": 0, "7": 7, "no-such-interface": 0} {
		if got := scopeID(zone); got != want {
			t.Errorf("scopeID(%q) = %d, want %d", zone, got, want)
		}
	}
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) == 0 {
		t.Skip("no interfaces to name")
	}
	if got := scopeID(ifs[0].Name); got != uint32(ifs[0].Index) {
		t.Errorf("scopeID(%q) = %d, want %d", ifs[0].Name, got, ifs[0].Index)
	}
}

type strAddr string

func (a strAddr) Network() string { return "x" }
func (a strAddr) String() string  { return string(a) }

func TestAddrPortOf(t *testing.T) {
	want := netip.MustParseAddrPort("10.0.0.1:5")
	for _, a := range []net.Addr{
		net.TCPAddrFromAddrPort(want), net.UDPAddrFromAddrPort(want), strAddr("10.0.0.1:5"),
	} {
		if got, ok := addrPortOf(a); !ok || got != want {
			t.Errorf("addrPortOf(%T) = %v %v", a, got, ok)
		}
	}
	for _, a := range []net.Addr{nil, strAddr("pipe")} {
		if _, ok := addrPortOf(a); ok {
			t.Errorf("addrPortOf(%#v) accepted", a)
		}
	}
	x := newNetHost(Config{})
	if got := sockErrOf(t, x.addrResult(strAddr("pipe"), familyIPv4)); got != int(sockInvalidState) {
		t.Errorf("addrResult of an unnamed address: %d", got)
	}
}

func TestSockCode(t *testing.T) {
	for _, c := range []struct {
		err  error
		want uint32
	}{
		{&net.OpError{Op: "set", Err: os.NewSyscallError("setsockopt", syscall.EOPNOTSUPP)}, sockNotSupported},
		{fmt.Errorf("x: %w", os.ErrDeadlineExceeded), sockTimeout},
		{context.DeadlineExceeded, sockTimeout},
		{net.ErrClosed, sockConnectionAborted},
		{errors.New("odd"), sockOther},
	} {
		if got := sockCode(c.err); got.Disc != c.want {
			t.Errorf("sockCode(%v) = %d, want %d", c.err, got.Disc, c.want)
		}
	}
	if got := sockCode(errors.New("odd")); got.Payload != "odd" {
		t.Errorf("other's message: %#v", got.Payload)
	}
}

func TestAnyAddrAndNetwork(t *testing.T) {
	if got := anyAddr(familyIPv6).String(); got != "[::]:0" {
		t.Errorf("anyAddr v6 = %s", got)
	}
	if got := anyAddr(familyIPv4).String(); got != "0.0.0.0:0" {
		t.Errorf("anyAddr v4 = %s", got)
	}
	if network("udp", familyIPv6) != "udp6" || network("tcp", familyIPv4) != "tcp4" {
		t.Error("network names")
	}
}

func TestClampInt(t *testing.T) {
	if clampInt(1<<40) != math.MaxInt32 || clampInt(5) != 5 {
		t.Error("clampInt")
	}
}

// failingConn fails every option set on it.
type failingConn struct {
	net.PacketConn
	err error
}

func (c failingConn) SetReadBuffer(int) error                     { return c.err }
func (c failingConn) SetWriteBuffer(int) error                    { return c.err }
func (c failingConn) SyscallConn() (syscall.RawConn, error)       { return nil, c.err }
func (c failingConn) LocalAddr() net.Addr                         { return strAddr("1.2.3.4:5") }
func (c failingConn) Close() error                                { return nil }
func (c failingConn) SetReadDeadline(time.Time) error             { return nil }
func (c failingConn) ReadFrom([]byte) (int, net.Addr, error)      { return 0, nil, c.err }
func (c failingConn) WriteTo([]byte, net.Addr) (n int, err error) { return 0, c.err }

type failingRawConn struct{ err error }

func (c failingRawConn) Control(func(uintptr)) error    { return c.err }
func (c failingRawConn) Read(func(uintptr) bool) error  { return c.err }
func (c failingRawConn) Write(func(uintptr) bool) error { return c.err }

func TestApplyFails(t *testing.T) {
	boom := errors.New("boom")
	o := defaultOpts()
	for name, set := range map[string]sockOpts{
		"receive buffer": {recvBuf: 1},
		"send buffer":    {sendBuf: 1},
		"hop limit":      {hopLimit: 1},
	} {
		if err := o.apply(failingConn{err: boom}, familyIPv4, set); err != boom {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := setHopLimit(failingRawConn{boom}, familyIPv6, 1); err != boom {
		t.Errorf("setHopLimit: %v", err)
	}

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := o.apply(c, familyIPv4, sockOpts{}); err == nil {
		t.Error("keep-alive on a closed connection: no error")
	}
}

func TestUDPOptionFailures(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	x := newNetHost(Config{AllowUDP: true, ListenPacket: func(string, string) (net.PacketConn, error) {
		return failingConn{err: boom}, nil
	}})
	// A buffer size set before binding is applied when the socket binds.
	s := &udpSocket{opts: defaultOpts(), set: sockOpts{recvBuf: 1}}
	if err := x.udpBind(s, anyAddr(familyIPv4)); err != boom {
		t.Errorf("bind applying options: %v", err)
	}
	rep := x.udps.add(&udpSocket{opts: defaultOpts(), conn: failingConn{err: boom}})
	res, err := x.udpSetOpt("receive-buffer-size")(ctx, []component.Value{rep, uint64(9)})
	if err != nil || sockErrOf(t, res) != int(sockOther) {
		t.Errorf("set on a bound socket that refuses it: %v %v", res, err)
	}

	x.h.cfg.ListenPacket = func(string, string) (net.PacketConn, error) { return nil, boom }
	rep = x.udps.add(&udpSocket{opts: defaultOpts()})
	res, err = x.udpConnect(ctx, []component.Value{rep, sockAddrValue(netip.MustParseAddrPort("127.0.0.1:9"), familyIPv4)})
	if err != nil || sockErrOf(t, res) != int(sockOther) {
		t.Errorf("connect that cannot bind: %v %v", res, err)
	}
}

// closeAll closes the sockets still live and skips the ones dropped.
func TestCloseAll(t *testing.T) {
	x := newNetHost(Config{})
	keep, drop := &tcpSocket{}, &tcpSocket{}
	x.tcps.add(keep)
	x.tcps.remove(x.tcps.add(drop))
	u, du := &udpSocket{}, &udpSocket{}
	x.udps.add(u)
	x.udps.remove(x.udps.add(du))
	x.closeAll()
	u.close()
	if keep.state != tcpClosed || !u.closed || drop.state == tcpClosed || du.closed {
		t.Errorf("closed: tcp %v/%v udp %v/%v", keep.state, drop.state, u.closed, du.closed)
	}
}

// flakyListener fails its first accepts, then is closed.
type flakyListener struct {
	net.Listener
	fails int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails > 0 {
		l.fails--
		return nil, syscall.EMFILE
	}
	return nil, net.ErrClosed
}

// One connection failing is not the listener ending: accept goes on.
func TestAcceptRetrying(t *testing.T) {
	l := &flakyListener{fails: 2}
	if _, err := acceptRetrying(l); !errors.Is(err, net.ErrClosed) || l.fails != 0 {
		t.Errorf("accept: %v after %d fails left", err, l.fails)
	}
}

func TestLookupErrOf(t *testing.T) {
	for _, c := range []struct {
		err  error
		want uint32
	}{
		{&net.DNSError{IsNotFound: true}, lookupNameUnresolvable},
		{&net.DNSError{IsTemporary: true}, lookupTemporaryFailure},
		{&net.DNSError{IsTimeout: true}, lookupTemporaryFailure},
		{&net.DNSError{}, lookupPermanentFailure},
		{errors.New("odd"), lookupOther},
	} {
		got := lookupErrOf(c.err)[0].(component.ResultValue).Payload.(component.VariantValue)
		if got.Disc != c.want {
			t.Errorf("lookupErrOf(%v) = %d, want %d", c.err, got.Disc, c.want)
		}
	}
}

func TestASCIIName(t *testing.T) {
	long := ""
	for range 5 {
		long += "a123456789012345678901234567890123456789012345678901234567890." // 62 + dot
	}
	for name, want := range map[string]string{
		"Example.COM.": "example.com",
		"bücher.test":  "xn--bcher-kva.test",
		"münchen.de":   "xn--mnchen-3ya.de",
		"例え.テスト":       "xn--r8jz45g.xn--zckzah",
		"ü":            "xn--tda",
		"":             "",
		".":            "",
		"a..b":         "",
		"\xff.test":    "",
		"sp ace.test":  "",
		long + "com":   "",
		"-lead.test":   "",
		"trail-.test":  "",
	} {
		got, ok := asciiName(name)
		if want == "" {
			if ok {
				t.Errorf("asciiName(%q) = %q, want refused", name, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("asciiName(%q) = %q %v, want %q", name, got, ok, want)
		}
	}
}

// RFC 3492 section 7.1's samples.
func TestPunycodeRFCSamples(t *testing.T) {
	for in, want := range map[string]string{
		"ليهمابتكلموشعربي؟": "egbpdaj6bu4bxfgehfvwxn",
		"他们为什么不说中文":         "ihqwcrb4cv8a8dqg056pqjye",
		"\u306A\u305C\u307F\u3093\u306A\u65E5\u672C\u8A9E\u3092\u8A71\u3057\u3066\u304F\u308C\u306A\u3044\u306E\u304B": "n8jok5ay5dzabd5bym9f0cm5685rrjetr6pdxa",
		"\u3072\u3068\u3064\u5C4B\u6839\u306E\u4E0B2":                                                                  "2-u9tlzr9756bt3uc0v",
		"-> $1.00 <-": "-> $1.00 <--",
	} {
		if got := punycode(in); got != want {
			t.Errorf("punycode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFamilyOf(t *testing.T) {
	for v, want := range map[component.Value]bool{familyIPv4: true, familyIPv6: true, uint32(2): false, "x": false} {
		if _, ok := familyOf(v); ok != want {
			t.Errorf("familyOf(%#v) = %v", v, ok)
		}
	}
}

func TestGetSetOpt(t *testing.T) {
	o, set := defaultOpts(), sockOpts{}
	for name, v := range map[string]component.Value{
		"keep-alive-enabled": true, "keep-alive-idle-time": uint64(1), "keep-alive-interval": uint64(2),
		"keep-alive-count": uint32(3), "hop-limit": uint32(4), "receive-buffer-size": uint64(5), "send-buffer-size": uint64(6),
	} {
		if !setOpt(&o, &set, name, v) {
			t.Errorf("set %s refused", name)
		}
		if got := getOpt(&o, name); !reflect.DeepEqual(got, v) {
			t.Errorf("get %s = %#v, want %#v", name, got, v)
		}
	}
	if !reflect.DeepEqual(set, sockOpts{hopLimit: 4, recvBuf: 5, sendBuf: 6}) {
		t.Errorf("marked set: %+v", set)
	}
	if getOpt(&o, "unicast-hop-limit") != uint32(4) {
		t.Error("unicast-hop-limit reads hop-limit")
	}
}

func TestCreateUnknownFamily(t *testing.T) {
	x := newNetHost(Config{AllowTCP: true, AllowUDP: true})
	for name, fn := range map[string]component.HostFunc{"tcp": x.tcpCreate, "udp": x.udpCreate} {
		res, err := fn(context.Background(), []component.Value{uint32(2)})
		if err != nil || sockErrOf(t, res) != int(sockNotSupported) {
			t.Errorf("%s create of family 2: %v %v", name, res, err)
		}
	}
}
