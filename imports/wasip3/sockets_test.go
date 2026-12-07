package wasip3

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

// net3.wasm is testdata/net3/src/main.rs, built as cli3.wasm is.
//
//go:embed testdata/net3.wasm
var net3Wasm []byte

// net3RawOut is what net3 prints in raw mode.
//
//go:embed testdata/net3/raw.txt
var net3RawOut string

// echoServers starts a TCP and a UDP echo server on loopback.
func echoServers(t *testing.T) (tcp, udp string) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(buf[:n], from)
		}
	}()
	return l.Addr().String(), pc.LocalAddr().String()
}

// testResolver answers the names net3 looks up, each its own way.
func testResolver(ctx context.Context, name string) ([]netip.Addr, error) {
	switch name {
	case "wazy.test":
		return []netip.Addr{netip.MustParseAddr("::ffff:192.0.2.1"), netip.MustParseAddr("2001:db8::1")}, nil
	case "xn--bcher-kva.test", "a_b.test":
		return []netip.Addr{netip.MustParseAddr("192.0.2.2")}, nil
	case "empty.test":
		return nil, nil
	case "temp.test":
		return nil, &net.DNSError{Err: "try again", Name: name, IsTemporary: true}
	case "perm.test":
		return nil, &net.DNSError{Err: "refused", Name: name}
	case "odd.test":
		return nil, errors.New("odd")
	case "slow.test":
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func runNet3(t *testing.T, cfg Config) (string, error) {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var out, errOut bytes.Buffer
	cfg.Stdout, cfg.Stderr = &out, &errOut
	inst, err := component.Instantiate(ctx, r, net3Wasm, With(cfg)...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	err = Run(ctx, inst)
	if errOut.Len() > 0 {
		t.Logf("stderr: %s", errOut.String())
	}
	return out.String(), err
}

func TestNet3(t *testing.T) {
	tcp, udp := echoServers(t)
	got, err := runNet3(t, Config{Args: []string{tcp, udp, "std"}, AllowTCP: true, AllowUDP: true, ResolveIP: testResolver})
	if err != nil {
		t.Fatalf("Run: %v\nstdout: %s", err, got)
	}
	want := `peer matches: true
local is loopback: true
echoed: hello over tcp
listener port chosen: true
accepted from client: true
server read: ping
client read: pong
eof after close: true
ttl: 17
refused: Err(ConnectionRefused)
in use: Err(AddrInUse)
udp echoed: hello over udp from echo: true
udp peer matches: true
udp connected echo: connected
udp local: between from v: true
resolved: [192.0.2.1:80, [2001:db8::1]:80]
literal: [10.1.2.3:7]
unknown: Err(Uncategorized)
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// rawConfig is net3 raw's network: a dial to 192.0.2.9:9 waits until it is
// cancelled and one to 192.0.2.8:8 fails, nothing binds port 1, a UDP
// socket bound to port 2 fails every read, and no IPv6 UDP socket binds
// implicitly.
func rawConfig(tcp, udp string) Config {
	return Config{
		Args: []string{tcp, udp, "raw"}, AllowTCP: true, AllowUDP: true, ResolveIP: testResolver,
		Dial: func(ctx context.Context, network, address string, local net.Addr) (net.Conn, error) {
			switch address {
			case "192.0.2.9:9":
				<-ctx.Done()
				return nil, ctx.Err()
			case "192.0.2.8:8":
				return nil, errors.New("no route")
			}
			d := net.Dialer{LocalAddr: local}
			return d.DialContext(ctx, network, address)
		},
		Listen: func(network, address string) (net.Listener, error) {
			if strings.HasSuffix(address, ":1") {
				return nil, errors.New("port 1 is refused")
			}
			var lc net.ListenConfig
			lc.SetMultipathTCP(false)
			return lc.Listen(context.Background(), network, address)
		},
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			switch {
			case strings.HasSuffix(address, ":1"):
				return nil, errors.New("port 1 is refused")
			case address == "[::]:0":
				return nil, errors.New("no implicit bind")
			case strings.HasSuffix(address, ":2"):
				c, err := net.ListenPacket(network, "127.0.0.1:0")
				return unreadable{c}, err
			}
			return net.ListenPacket(network, address)
		},
	}
}

// unreadable is a socket every read of which fails.
type unreadable struct{ net.PacketConn }

func (unreadable) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, errors.New("unreadable")
}

func TestNet3_Raw(t *testing.T) {
	tcp, udp := echoServers(t)
	got, err := runNet3(t, rawConfig(tcp, udp))
	if err != nil {
		t.Fatalf("Run: %v\nstdout: %s", err, got)
	}
	if got != net3RawOut {
		t.Fatalf("got:\n%s\nwant:\n%s", got, net3RawOut)
	}
}

// Without AllowTCP or AllowUDP a guest makes no socket and resolves no name.
func TestNet3_Denied(t *testing.T) {
	got, err := runNet3(t, Config{Args: []string{"127.0.0.1:1", "127.0.0.1:1", "denied"}, ResolveIP: testResolver})
	if err != nil {
		t.Fatalf("Run: %v\nstdout: %s", err, got)
	}
	want := `tcp: Err(ErrorCode::AccessDenied)
udp: Err(ErrorCode::AccessDenied)
lookup: Err(ErrorCode::AccessDenied)
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
