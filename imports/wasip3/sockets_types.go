package wasip3

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"

	"github.com/samyfodil/wazy/component"
)

// The tags wasi:sockets' resources are minted under.
const (
	tcpTag uint32 = 7
	udpTag uint32 = 8
)

// wasi:sockets/types error-code cases.
const (
	sockAccessDenied uint32 = iota
	sockNotSupported
	sockInvalidArgument
	sockOutOfMemory
	sockTimeout
	sockInvalidState
	sockAddressNotBindable
	sockAddressInUse
	sockRemoteUnreachable
	sockConnectionRefused
	sockConnectionBroken
	sockConnectionReset
	sockConnectionAborted
	sockDatagramTooLarge
	sockOther
)

// wasi:sockets/ip-name-lookup error-code cases.
const (
	lookupAccessDenied uint32 = iota
	lookupInvalidArgument
	lookupNameUnresolvable
	lookupTemporaryFailure
	lookupPermanentFailure
	lookupOther
)

// ip-address-family cases.
const (
	familyIPv4 uint32 = iota
	familyIPv6
)

// sockTypes is wasi:sockets' signatures, built once.
type sockTypes struct {
	tbl *component.TypeTable

	u8, u16, u32, u64, boolean, str, bytes component.TypeRef
	family, ipAddr, sockAddr, optSockAddr  component.TypeRef
	errorCode, lookupError                 component.TypeRef
	tcp, tcpBorrow, udp, udpBorrow         component.TypeRef

	ok, outcomeFuture, byteStream, tcpStream          component.TypeRef
	createTCP, createUDP, listenResult, receivePair   component.TypeRef
	addrResult, boolResult, durResult, u32Result      component.TypeRef
	u8Result, u64Result, datagramResult, lookupResult component.TypeRef
}

var sockTypesOnce = sync.OnceValue(func() *sockTypes {
	t := component.NewTypeTable()
	s := &sockTypes{
		tbl: t, u8: component.Prim("u8"), u16: component.Prim("u16"), u32: component.Prim("u32"),
		u64: component.Prim("u64"), boolean: component.Prim("bool"), str: component.Prim("string"),
	}
	s.bytes = t.List(s.u8)
	s.family = t.Enum("ipv4", "ipv6")
	v4 := t.Tuple(s.u8, s.u8, s.u8, s.u8)
	v6 := t.Tuple(s.u16, s.u16, s.u16, s.u16, s.u16, s.u16, s.u16, s.u16)
	s.ipAddr = t.Variant(component.VariantCaseSpec{Name: "ipv4", Type: v4}, component.VariantCaseSpec{Name: "ipv6", Type: v6})
	s.sockAddr = t.Variant(
		component.VariantCaseSpec{Name: "ipv4", Type: t.Record("port", s.u16, "address", v4)},
		component.VariantCaseSpec{Name: "ipv6", Type: t.Record("port", s.u16, "flow-info", s.u32, "address", v6, "scope-id", s.u32)},
	)
	s.optSockAddr = t.Option(s.sockAddr)
	optStr := t.Option(s.str)
	cases := func(names ...string) []component.VariantCaseSpec {
		out := make([]component.VariantCaseSpec, len(names))
		for i, n := range names {
			out[i] = component.VariantCaseSpec{Name: n}
		}
		out[len(out)-1].Type = optStr
		return out
	}
	s.errorCode = t.Variant(cases("access-denied", "not-supported", "invalid-argument", "out-of-memory", "timeout",
		"invalid-state", "address-not-bindable", "address-in-use", "remote-unreachable", "connection-refused",
		"connection-broken", "connection-reset", "connection-aborted", "datagram-too-large", "other")...)
	s.lookupError = t.Variant(cases("access-denied", "invalid-argument", "name-unresolvable",
		"temporary-resolver-failure", "permanent-resolver-failure", "other")...)
	s.tcp, s.tcpBorrow = t.Own(tcpTag), t.Borrow(tcpTag)
	s.udp, s.udpBorrow = t.Own(udpTag), t.Borrow(udpTag)
	s.ok = t.Result(component.TypeRef{}, s.errorCode)
	s.outcomeFuture = t.Future(s.ok)
	s.byteStream = t.Stream(s.u8)
	s.tcpStream = t.Stream(s.tcp)
	s.createTCP = t.Result(s.tcp, s.errorCode)
	s.createUDP = t.Result(s.udp, s.errorCode)
	s.listenResult = t.Result(s.tcpStream, s.errorCode)
	s.receivePair = t.Tuple(s.byteStream, s.outcomeFuture)
	s.addrResult = t.Result(s.sockAddr, s.errorCode)
	s.boolResult = t.Result(s.boolean, s.errorCode)
	s.durResult = t.Result(s.u64, s.errorCode)
	s.u32Result = t.Result(s.u32, s.errorCode)
	s.u8Result = t.Result(s.u8, s.errorCode)
	s.u64Result = t.Result(s.u64, s.errorCode)
	s.datagramResult = t.Result(t.Tuple(s.bytes, s.sockAddr), s.errorCode)
	s.lookupResult = t.Result(t.List(s.ipAddr), s.lookupError)
	return s
})

func sockErrResult(code uint32) component.Value { return errResult(variant(code, nil)) }

// sockCode is the error-code for err, from what the system reported.
func sockCode(err error) component.VariantValue {
	for _, m := range sockErrnos {
		if errors.Is(err, m.err) {
			return variant(m.code, nil)
		}
	}
	var ne net.Error
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &ne) && ne.Timeout():
		return variant(sockTimeout, nil)
	case errors.Is(err, net.ErrClosed):
		return variant(sockConnectionAborted, nil)
	}
	return variant(sockOther, err.Error())
}

func sockErr(err error) component.Value { return errResult(sockCode(err)) }

// ipAddrValue is a as an ip-address, an IPv4 one unmapped. A u8 or u16 is
// a uint32 to the ABI, as every unsigned integer narrower than 64 bits is.
func ipAddrValue(a netip.Addr) component.VariantValue {
	a = a.Unmap()
	if a.Is4() {
		b := a.As4()
		return variant(familyIPv4, []component.Value{uint32(b[0]), uint32(b[1]), uint32(b[2]), uint32(b[3])})
	}
	b := a.As16()
	words := make([]component.Value, 8)
	for i := range words {
		words[i] = uint32(b[2*i])<<8 | uint32(b[2*i+1])
	}
	return variant(familyIPv6, words)
}

// sockAddrValue is ap as an ip-socket-address of family: an IPv4 socket's
// addresses are unmapped, as Go may hold them in sixteen bytes.
func sockAddrValue(ap netip.AddrPort, family uint32) component.Value {
	a := ap.Addr()
	if family == familyIPv4 {
		a = a.Unmap()
	}
	addr := ipAddrValue(a)
	if a.Is4() {
		return variant(familyIPv4, []component.Value{uint32(ap.Port()), addr.Payload})
	}
	return variant(familyIPv6, []component.Value{uint32(ap.Port()), uint32(0), addr.Payload, scopeID(a.Zone())})
}

// scopeID is the interface index a zone names, by number or by name.
func scopeID(zone string) uint32 {
	if zone == "" {
		return 0
	}
	if n, err := strconv.ParseUint(zone, 10, 32); err == nil {
		return uint32(n)
	}
	if ifi, err := net.InterfaceByName(zone); err == nil {
		return uint32(ifi.Index)
	}
	return 0
}

// sockAddrOf is the address an ip-socket-address names, and its family.
func sockAddrOf(v component.Value) (netip.AddrPort, uint32, bool) {
	vv, ok := v.(component.VariantValue)
	rec, _ := vv.Payload.([]component.Value)
	if !ok || len(rec) < 2 {
		return netip.AddrPort{}, 0, false
	}
	port32, _ := rec[0].(uint32)
	port := uint16(port32)
	switch vv.Disc {
	case familyIPv4:
		b, ok := octets(rec[1])
		return netip.AddrPortFrom(netip.AddrFrom4(b), port), familyIPv4, ok
	case familyIPv6:
		if len(rec) != 4 {
			return netip.AddrPort{}, 0, false
		}
		words, _ := rec[2].([]component.Value)
		if len(words) != 8 {
			return netip.AddrPort{}, 0, false
		}
		var b [16]byte
		for i, w := range words {
			x, ok := w.(uint32)
			if !ok {
				return netip.AddrPort{}, 0, false
			}
			b[2*i], b[2*i+1] = byte(x>>8), byte(x)
		}
		a := netip.AddrFrom16(b)
		if scope, _ := rec[3].(uint32); scope != 0 {
			a = a.WithZone(strconv.FormatUint(uint64(scope), 10))
		}
		return netip.AddrPortFrom(a, port), familyIPv6, true
	}
	return netip.AddrPort{}, 0, false
}

func octets(v component.Value) ([4]byte, bool) {
	var b [4]byte
	vals, _ := v.([]component.Value)
	if len(vals) != 4 {
		return b, false
	}
	for i, x := range vals {
		o, ok := x.(uint32)
		if !ok {
			return b, false
		}
		b[i] = byte(o)
	}
	return b, true
}

// addrPortOf is the address a net.Addr names.
func addrPortOf(a net.Addr) (netip.AddrPort, bool) {
	switch a := a.(type) {
	case *net.TCPAddr:
		return a.AddrPort(), true
	case *net.UDPAddr:
		return a.AddrPort(), true
	case nil:
		return netip.AddrPort{}, false
	}
	ap, err := netip.ParseAddrPort(a.String())
	return ap, err == nil
}

// network is the Go network name of a family.
func network(proto string, family uint32) string {
	if family == familyIPv6 {
		return proto + "6"
	}
	return proto + "4"
}

// anyAddr is the unspecified address of family, port 0: what an implicit
// bind binds.
func anyAddr(family uint32) netip.AddrPort {
	if family == familyIPv6 {
		return netip.AddrPortFrom(netip.IPv6Unspecified(), 0)
	}
	return netip.AddrPortFrom(netip.IPv4Unspecified(), 0)
}

// checkAddr reports why ap, given as a socket of family's local or remote
// address, is invalid: a family other than the socket's, an IPv4-mapped
// IPv6 address, or one that is not unicast. A remote address must also name
// a host and a port.
func checkAddr(ap netip.AddrPort, family, addrFamily uint32, remote bool) bool {
	a := ap.Addr()
	switch {
	case addrFamily != family, a.Is4In6(), a.IsMulticast(), a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
		return false
	case remote && (a.IsUnspecified() || ap.Port() == 0):
		return false
	}
	return true
}
