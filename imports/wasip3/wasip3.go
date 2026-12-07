// Package wasip3 is a host for the WASI 0.3 interfaces: wasi:cli,
// wasi:clocks, wasi:random, wasi:filesystem, wasi:sockets and wasi:http. A
// wasm32-wasip3 command runs end to end on it:
//
//	inst, err := component.Instantiate(ctx, r, wasm, wasip3.With(wasip3.Config{
//		Stdout: os.Stdout, Stderr: os.Stderr, Stdin: os.Stdin, Args: os.Args[1:],
//	})...)
//	...
//	err = wasip3.Run(ctx, inst)
//
// WASI 0.3 replaces wasi:io's streams and pollables with the component model's
// own stream<T> and future<T>, so stdio here is a stream<u8> each way and a
// wait is an async import that completes when its timer fires.
//
// Config.FS preopens directories for wasi:filesystem; Config.AllowTCP and
// Config.AllowUDP open the network to wasi:sockets; Config.HTTPClient sends
// wasi:http/client requests, and Handler serves a wasi:http/handler component
// as an http.Handler.
package wasip3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/sys"
)

// Config configures the host. Every field is optional.
type Config struct {
	// Stdout and Stderr receive the guest's output; nil discards it.
	Stdout, Stderr io.Writer
	// Stdin is what the guest reads; nil is empty.
	Stdin io.Reader

	// Args are the command-line arguments after the program name, which
	// get-arguments reports as "wazy".
	Args []string
	// Env holds "KEY=VALUE" pairs, as os.Environ returns them. An entry
	// with no "=" is skipped.
	Env []string
	// InitialCWD is what get-initial-cwd reports; empty is none.
	InitialCWD string

	// WallClock is the system clock; nil is time.Now.
	WallClock func() time.Time
	// Location is the guest's timezone; nil is none.
	Location *time.Location
	// HTTPClient sends the guest's wasi:http requests; nil is
	// http.DefaultClient.
	HTTPClient *http.Client
	// FS is the directories the guest's wasi:filesystem preopens: a
	// wazy.NewFSConfig() with mounts, WithReadOnlyDirMount among them. Nil
	// preopens none.
	FS wazy.FSConfig

	// AllowTCP and AllowUDP let the guest make TCP and UDP sockets; either
	// lets it resolve names. Without them each fails with access-denied.
	AllowTCP, AllowUDP bool
	// Dial makes a TCP socket's outgoing connections, from local if the
	// guest bound the socket first and from any address if local is nil; nil
	// dials with net.Dialer.
	Dial func(ctx context.Context, network, address string, local net.Addr) (net.Conn, error)
	// Listen binds a TCP socket; nil is net.ListenConfig.Listen without
	// Multipath TCP, on which Linux sets no hop limit.
	Listen func(network, address string) (net.Listener, error)
	// ListenPacket binds a UDP socket; nil is net.ListenPacket.
	ListenPacket func(network, address string) (net.PacketConn, error)
	// ResolveIP looks up a name's addresses; nil is
	// net.DefaultResolver.LookupNetIP.
	ResolveIP func(ctx context.Context, name string) ([]netip.Addr, error)
}

// versions are the WASI 0.3 releases whose interfaces this host serves: an
// import names the one its guest was built against.
var versions = []string{"0.3.0", "0.3.1", "0.3.2"}

// With returns the options that implement WASI 0.3 for a component. Each
// instance they make has a host of its own.
func With(cfg Config) []component.Option {
	return []component.Option{component.WithInstanceOptions(func() []component.Option {
		return newHost(cfg).options()
	})}
}

func (h *host) options() []component.Option {
	opts := []component.Option{
		component.WithInstanceHook(func(in *component.Instance) { h.inst = in }),
		component.WithHostState(handlerKey{}, &handlerState{x: h.http}),
	}
	opts = append(opts, h.http.dtors()...)
	opts = append(opts, h.fs.dtor())
	opts = append(opts, h.net.dtors()...)
	for _, v := range versions {
		opts = append(opts, h.httpOptions(v)...)
		opts = append(opts, h.fsOptions(v)...)
		opts = append(opts, h.net.sockOptions(v)...)
		opts = append(opts, h.cliOptions(v)...)
		opts = append(opts, h.clockOptions(v)...)
		opts = append(opts, randomOptions(v)...)
	}
	return opts
}

// Run calls the wasi:cli/run export of a command instantiated with With. It
// returns nil when the command succeeds, and a *sys.ExitError when it exits
// with a status or run returns an error.
func Run(ctx context.Context, inst *component.Instance) error {
	name := ""
	for _, e := range inst.InstanceExports() {
		if strings.HasPrefix(e, "wasi:cli/run@0.3.") {
			name = e
			break
		}
	}
	if name == "" {
		return errors.New("wasip3: the component exports no wasi:cli/run@0.3")
	}
	res, err := inst.CallExport(ctx, name, "run")
	if err != nil {
		var exit *sys.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 0 {
			return nil
		}
		return err
	}
	if len(res) != 1 {
		return fmt.Errorf("wasip3: run returned %d results", len(res))
	}
	if rv, ok := res[0].(component.ResultValue); !ok || rv.IsErr {
		return sys.NewExitError(1)
	}
	return nil
}

type host struct {
	cfg  Config
	inst *component.Instance

	start time.Time
	stdin *stdinReader
	http  *httpHost
	fs    *fsHost
	net   *netHost
}

func newHost(cfg Config) *host {
	if cfg.Stdout == nil {
		cfg.Stdout = io.Discard
	}
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}
	if cfg.WallClock == nil {
		cfg.WallClock = time.Now
	}
	h := &host{cfg: cfg, start: time.Now(), stdin: &stdinReader{r: cfg.Stdin}}
	h.http = &httpHost{h: h}
	h.fs = &fsHost{h: h, mounts: mountsOf(cfg.FS)}
	h.net = &netHost{h: h}
	return h
}

func iface(pkg, name, version string) string { return "wasi:" + pkg + "/" + name + "@" + version }
