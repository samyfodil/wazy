package wasip3

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"unicode/utf8"

	"github.com/samyfodil/wazy/component"
)

func (x *netHost) lookupOptions(v string) []component.Option {
	t := sockTypesOnce()
	return []component.Option{
		component.WithAsyncImportCustom(iface("sockets", "ip-name-lookup", v), "resolve-addresses", x.resolve,
			t.tbl.Func(refs(t.str), t.lookupResult), t.tbl.Resolver()),
	}
}

func lookupErr(code uint32, payload component.Value) []component.Value {
	return []component.Value{errResult(variant(code, payload))}
}

// resolve is resolve-addresses: an IP address is itself, and a name is
// looked up off the scheduler, its IPv4 answers unmapped.
func (x *netHost) resolve(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
	if !x.h.cfg.AllowTCP && !x.h.cfg.AllowUDP {
		call.Resolve(lookupErr(lookupAccessDenied, nil))
		return nil
	}
	name, _ := args[0].(string)
	if a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")); err == nil && a.Zone() == "" {
		call.Resolve(okResult([]component.Value{ipAddrValue(a)}))
		return nil
	}
	host, ok := asciiName(name)
	if !ok {
		call.Resolve(lookupErr(lookupInvalidArgument, nil))
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	cancelled := false
	call.OnCancel(func() {
		cancelled = true
		cancel()
		call.ResolveCancelled()
	})
	resolveIP := x.h.cfg.ResolveIP
	if resolveIP == nil {
		resolveIP = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", name)
		}
	}
	post := x.h.inst.Hold()
	go func() {
		addrs, err := resolveIP(ctx, host)
		post(func() error {
			cancel()
			switch {
			case cancelled:
			case err != nil:
				call.Resolve(lookupErrOf(err))
			case len(addrs) == 0:
				call.Resolve(lookupErr(lookupNameUnresolvable, nil))
			default:
				out := make([]component.Value, len(addrs))
				for i, a := range addrs {
					out[i] = ipAddrValue(a.WithZone(""))
				}
				call.Resolve(okResult(out))
			}
			return nil
		})
	}()
	return nil
}

func lookupErrOf(err error) []component.Value {
	var de *net.DNSError
	if errors.As(err, &de) {
		switch {
		case de.IsNotFound:
			return lookupErr(lookupNameUnresolvable, nil)
		case de.IsTemporary, de.IsTimeout:
			return lookupErr(lookupTemporaryFailure, nil)
		}
		return lookupErr(lookupPermanentFailure, nil)
	}
	return lookupErr(lookupOther, err.Error())
}

// asciiName is name as the ASCII host name a resolver looks up: lowercased,
// each label with anything but ASCII in it Punycode-encoded, as IDNA
// does. It reports false for a name no host has.
func asciiName(name string) (string, bool) {
	name = strings.TrimSuffix(name, ".")
	if name == "" || !utf8.ValidString(name) {
		return "", false
	}
	labels := strings.Split(strings.ToLower(name), ".")
	for i, l := range labels {
		if !isASCII(l) {
			labels[i] = "xn--" + punycode(l)
		}
		if !hostLabel(labels[i]) {
			return "", false
		}
	}
	host := strings.Join(labels, ".")
	return host, len(host) <= 253
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// hostLabel reports whether l can be a label of a host name: 1 to 63
// letters, digits, hyphens and underscores, not starting or ending with a
// hyphen.
func hostLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// punycode is s encoded as RFC 3492 specifies.
func punycode(s string) string {
	const (
		base, tmin, tmax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
	)
	digit := func(d int) byte {
		if d < 26 {
			return byte('a' + d)
		}
		return byte('0' + d - 26)
	}
	adapt := func(delta, points int, first bool) int {
		if first {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / points
		k := 0
		for delta > (base-tmin)*tmax/2 {
			delta /= base - tmin
			k += base
		}
		return k + (base-tmin+1)*delta/(delta+skew)
	}
	runes := []rune(s)
	var out []byte
	for _, r := range runes {
		if r < utf8.RuneSelf {
			out = append(out, byte(r))
		}
	}
	b := len(out)
	h := b
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := initialN, 0, initialBias
	for h < len(runes) {
		m := int(utf8.MaxRune) + 1
		for _, r := range runes {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range runes {
			if int(r) < n {
				delta++
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := k - bias
				switch {
				case t < tmin:
					t = tmin
				case t > tmax:
					t = tmax
				}
				if q < t {
					break
				}
				out = append(out, digit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, digit(q))
			bias = adapt(delta, h+1, h == b)
			delta = 0
			h++
		}
		delta++
		n++
	}
	return string(out)
}
