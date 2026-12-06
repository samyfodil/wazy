package wasip3

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/component/componenttest"
	"github.com/samyfodil/wazy/sys"
)

func call(t *testing.T, h *componenttest.Harness, iface, name string, args ...component.Value) []component.Value {
	t.Helper()
	out, err := h.MustFunc(iface, name)(context.Background(), args)
	if err != nil {
		t.Fatalf("%s.%s: %v", iface, name, err)
	}
	return out
}

func TestHost_CLI(t *testing.T) {
	env := iface("cli", "environment", "0.3.2")
	h := componenttest.New(With(Config{InitialCWD: "/work"})...)
	if got := call(t, h, env, "get-initial-cwd")[0]; got != "/work" {
		t.Errorf("get-initial-cwd = %v", got)
	}
	if got := call(t, componenttest.New(With(Config{})...), env, "get-initial-cwd")[0]; got != nil {
		t.Errorf("get-initial-cwd with none = %v", got)
	}
	exit := iface("cli", "exit", "0.3.2")
	for _, tc := range []struct {
		name string
		arg  component.Value
		code uint32
	}{
		{"exit", component.ResultValue{}, 0},
		{"exit", component.ResultValue{IsErr: true}, 1},
		{"exit-with-code", uint32(7), 7},
	} {
		_, err := h.MustFunc(exit, tc.name)(context.Background(), []component.Value{tc.arg})
		var e *sys.ExitError
		if !errors.As(err, &e) || e.ExitCode() != tc.code {
			t.Errorf("%s(%v) = %v, want exit code %d", tc.name, tc.arg, err, tc.code)
		}
	}
	for _, name := range []string{"exit", "exit-with-code"} {
		if _, err := h.MustFunc(exit, name)(context.Background(), []component.Value{"x"}); err == nil || errors.As(err, new(*sys.ExitError)) {
			t.Errorf("%s(a string) = %v, want a type error", name, err)
		}
	}
}

func TestHost_Clocks(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip("no timezone database:", err)
	}
	mono, tz := iface("clocks", "monotonic-clock", "0.3.2"), iface("clocks", "timezone", "0.3.2")
	h := componenttest.New(With(Config{Location: tokyo})...)
	if got := call(t, h, mono, "get-resolution")[0]; got != uint64(1) {
		t.Errorf("get-resolution = %v", got)
	}
	if got := call(t, h, iface("clocks", "system-clock", "0.3.2"), "get-resolution")[0]; got != uint64(1) {
		t.Errorf("system get-resolution = %v", got)
	}
	when := []component.Value{int64(1_700_000_000), uint32(0)}
	if got := call(t, h, tz, "iana-id")[0]; got != "Asia/Tokyo" {
		t.Errorf("iana-id = %v", got)
	}
	if got := call(t, h, tz, "utc-offset", when)[0]; got != int64(9*time.Hour) {
		t.Errorf("utc-offset = %v", got)
	}
	if got := call(t, h, tz, "to-debug-string")[0]; got != "Asia/Tokyo" {
		t.Errorf("to-debug-string = %v", got)
	}
	if _, err := h.MustFunc(tz, "utc-offset")(context.Background(), []component.Value{"x"}); err == nil {
		t.Error("utc-offset of a string succeeded")
	}
	utc := componenttest.New(With(Config{})...)
	if got := call(t, utc, tz, "iana-id")[0]; got != nil {
		t.Errorf("iana-id with no location = %v", got)
	}
	if got := call(t, utc, tz, "utc-offset", when)[0]; got != nil {
		t.Errorf("utc-offset with no location = %v", got)
	}
	if got := call(t, utc, tz, "to-debug-string")[0]; got != "UTC" {
		t.Errorf("to-debug-string with no location = %v", got)
	}
}

func TestHost_Random(t *testing.T) {
	h := componenttest.New(With(Config{})...)
	secure, insecure := iface("random", "random", "0.3.2"), iface("random", "insecure", "0.3.2")
	for _, tc := range []struct {
		iface, name string
		ask         uint64
		want        int
	}{
		{secure, "get-random-bytes", 13, 13},
		{insecure, "get-insecure-random-bytes", 13, 13},
		{secure, "get-random-bytes", 1 << 40, maxRandomBytes},
	} {
		b, _ := call(t, h, tc.iface, tc.name, tc.ask)[0].([]byte)
		if len(b) != tc.want {
			t.Errorf("%s(%d) gave %d bytes, want %d", tc.name, tc.ask, len(b), tc.want)
		}
		if _, err := h.MustFunc(tc.iface, tc.name)(context.Background(), []component.Value{"x"}); err == nil {
			t.Errorf("%s of a string succeeded", tc.name)
		}
	}
	a, _ := call(t, h, insecure, "get-insecure-random-u64")[0].(uint64)
	b, _ := call(t, h, insecure, "get-insecure-random-u64")[0].(uint64)
	c, _ := call(t, h, secure, "get-random-u64")[0].(uint64)
	if a == b && b == c {
		t.Errorf("three u64s alike: %d", a)
	}
	seed, _ := call(t, h, iface("random", "insecure-seed", "0.3.2"), "get-insecure-seed")[0].([]component.Value)
	if len(seed) != 2 {
		t.Errorf("get-insecure-seed = %v", seed)
	}
	failing := func([]byte) (int, error) { return 0, errors.New("no entropy") }
	if _, err := randomBytes(failing)(context.Background(), []component.Value{uint64(1)}); err == nil {
		t.Error("random bytes from a failing source succeeded")
	}
	if _, err := randomU64(failing)(context.Background(), nil); err == nil {
		t.Error("a random u64 from a failing source succeeded")
	}
}

func TestErrorCodeOf(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}, "destination-not-found"},
		{&net.DNSError{Err: "server misbehaving", Name: "x"}, "DNS-error"},
		{fmt.Errorf("dial: %w", syscall.ECONNREFUSED), "connection-refused"},
		{os.ErrDeadlineExceeded, "connection-timeout"},
		{context.DeadlineExceeded, "connection-timeout"},
		{&net.OpError{Op: "read", Err: errors.New("reset")}, "HTTP-protocol-error"},
		{errors.New("something else"), "internal-error: something else"},
	} {
		if got := errorName(errorCodeOf(tc.err)); got != tc.want {
			t.Errorf("errorCodeOf(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
	if got := errorName(variant(999, nil)); got != "an unknown error-code" {
		t.Errorf("errorName(999) = %s", got)
	}
}

func TestHTTPRequestOf(t *testing.T) {
	for _, tc := range []struct {
		m    message
		want string
	}{
		{message{method: variant(2, nil), authority: "h:1", pathWithQuery: "/p?q"}, "POST https://h:1/p?q"},
		{message{method: variant(methodOther, "PURGE"), scheme: variant(0, nil), authority: "h"}, "PURGE http://h/"},
		{message{method: variant(0, nil), scheme: variant(schemeOther, "ftp"), authority: "h", pathWithQuery: "/f"}, "GET ftp://h/f"},
	} {
		tc.m.headers = &fields{}
		tc.m.headers.add("x-a", []byte("1"))
		req, err := tc.m.httpRequest(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", tc.want, err)
		}
		if got := req.Method + " " + req.URL.String(); got != tc.want || req.Header.Get("X-A") != "1" {
			t.Errorf("got %s %v, want %s", got, req.Header, tc.want)
		}
	}
	if _, err := (&message{headers: &fields{}}).httpRequest(context.Background()); err == nil {
		t.Error("a request with no authority was made")
	}
	if _, err := (&message{headers: &fields{}, authority: "h", pathWithQuery: "/\x7f%zz"}).httpRequest(context.Background()); err == nil {
		t.Error("a request with a bad path was made")
	}
}

func TestRequestOptionsClient(t *testing.T) {
	base := &http.Client{}
	if (*requestOptions)(nil).client(base) != base || (&requestOptions{}).client(base) != base {
		t.Error("no timeouts changed the client")
	}
	o := &requestOptions{connect: uint64(time.Second), firstByte: uint64(2 * time.Second)}
	c := o.client(base)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != 2*time.Second || tr.DialContext == nil || base.Transport != nil {
		t.Errorf("client with timeouts: %+v", c.Transport)
	}
	custom := &http.Client{Transport: roundTripper(nil)}
	if o.client(custom) != custom {
		t.Error("a transport that is not an *http.Transport was replaced")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFieldsOf(t *testing.T) {
	f := fieldsOf(http.Header{"Connection": {"close"}, "X-A": {"1", "2"}}, true)
	if !f.immutable || len(f.names) != 2 || f.names[0] != "x-a" || strings.Join([]string{string(f.values[0]), string(f.values[1])}, ",") != "1,2" {
		t.Errorf("fieldsOf = %+v", f)
	}
	var tbl table[int]
	if _, ok := tbl.get(0); ok {
		t.Error("rep 0 is live")
	}
	r := tbl.add(5)
	if _, ok := tbl.remove(r); !ok {
		t.Error("remove of a live rep failed")
	}
	if _, ok := tbl.get(r); ok {
		t.Error("a removed rep is live")
	}
	if r2 := tbl.add(6); r2 != r {
		t.Errorf("a freed rep was not reused: %d, then %d", r, r2)
	}
}

// A rep the host does not hold fails the call loudly: the engine hands host
// funcs only reps it minted, so one it does not hold is a host bug.
func TestHost_HTTPNotLive(t *testing.T) {
	h := componenttest.New(With(Config{})...)
	types := iface("http", "types", "0.3.2")
	dead := uint32(99)
	for name, args := range map[string][]component.Value{
		"[method]fields.get":                          {dead, "a"},
		"[method]fields.has":                          {dead, "a"},
		"[method]fields.set":                          {dead, "a", []component.Value{}},
		"[method]fields.delete":                       {dead, "a"},
		"[method]fields.get-and-delete":               {dead, "a"},
		"[method]fields.append":                       {dead, "a", []byte("1")},
		"[method]fields.copy-all":                     {dead},
		"[method]fields.clone":                        {dead},
		"[method]request.get-method":                  {dead},
		"[method]request.set-method":                  {dead, variant(0, nil)},
		"[method]request.get-headers":                 {dead},
		"[method]request.get-options":                 {dead},
		"[method]response.get-status-code":            {dead},
		"[method]response.get-headers":                {dead},
		"[method]request-options.get-connect-timeout": {dead},
		"[method]request-options.set-connect-timeout": {dead, nil},
		"[method]request-options.clone":               {dead},
		"[static]request.new":                         {dead, nil, nil, nil},
		"[static]request.consume-body":                {dead, nil},
		"[static]response.consume-body":               {dead, nil},
	} {
		if _, err := h.MustFunc(types, name)(context.Background(), args); err == nil || !strings.Contains(err.Error(), "not live") {
			t.Errorf("%s on a dead rep = %v, want not live", name, err)
		}
	}
	if _, err := h.MustFunc(types, "[static]fields.from-list")(context.Background(), []component.Value{[]component.Value{"not a pair"}}); err == nil {
		t.Error("from-list of a malformed entry succeeded")
	}
}
