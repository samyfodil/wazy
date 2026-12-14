package wasip3

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

// http3.wasm is testdata/http3/src/lib.rs, built with Rust 1.100's
// wasm32-wasip3 target: `cargo build --release --target wasm32-wasip3`.
//
//go:embed testdata/http3.wasm
var http3Wasm []byte

func serveHTTP3(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	t.Cleanup(func() { r.Close(ctx) })
	inst, err := component.Instantiate(ctx, r, http3Wasm, With(cfg)...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	t.Cleanup(func() { inst.Close(ctx) })
	srv := httptest.NewServer(Handler(inst))
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTP3_Echo(t *testing.T) {
	srv := serveHTTP3(t, Config{})
	for i := 0; i < 3; i++ {
		body := strings.NewReader("hello body")
		req, err := http.NewRequest("POST", srv.URL+"/echo?q=1", io.NopCloser(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Test", "abc")
		req.Trailer = http.Header{"X-Trailer": {"tv"}}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := `POST /echo?q=1 x-test=["abc"] body="hello body" trailer=["tv"]`
		if resp.StatusCode != 201 || string(got) != want {
			t.Fatalf("got %d %q, want 201 %q", resp.StatusCode, got, want)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/plain" {
			t.Errorf("content-type = %q", ct)
		}
		if d := resp.Trailer.Get("X-Done"); d != "yes" {
			t.Errorf("x-done trailer = %q (trailers %v)", d, resp.Trailer)
		}
	}
}

func TestHTTP3_Fetch(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/up" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(202)
		_, _ = io.WriteString(w, strings.Repeat("u", 300_000))
	}))
	defer up.Close()
	srv := serveHTTP3(t, Config{})
	req, err := http.NewRequest("GET", srv.URL+"/fetch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Upstream", up.URL+"/up")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 202 || string(got) != strings.Repeat("u", 300_000) {
		t.Fatalf("got %d, %d bytes: %.200q", resp.StatusCode, len(got), got)
	}
}

func TestHTTP3_Proxy(t *testing.T) {
	var gotMethod, gotBody, gotTrailer, gotProxied string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMethod, gotBody, gotTrailer, gotProxied = r.Method, string(b), r.Trailer.Get("X-Trailer"), r.Header.Get("X-Proxied")
		w.Header().Set("Trailer", "X-Up")
		w.Header().Set("X-Head", "h")
		w.WriteHeader(203)
		_, _ = io.WriteString(w, "from upstream")
		w.Header().Set("X-Up", "t")
	}))
	defer up.Close()
	srv := serveHTTP3(t, Config{})
	body := strings.Repeat("b", 200_000)
	req, err := http.NewRequest("PUT", srv.URL+"/proxy", io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Upstream", up.URL+"/somewhere")
	req.Trailer = http.Header{"X-Trailer": {"tv"}}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 203 || string(got) != "from upstream" || resp.Header.Get("X-Head") != "h" || resp.Trailer.Get("X-Up") != "t" {
		t.Fatalf("got %d %q, header %v, trailer %v", resp.StatusCode, got, resp.Header, resp.Trailer)
	}
	if gotMethod != "PUT" || gotBody != body || gotTrailer != "tv" || gotProxied != "1" {
		t.Fatalf("upstream saw %s, %d bytes, trailer %q, x-proxied %q", gotMethod, len(gotBody), gotTrailer, gotProxied)
	}
}

func TestHTTP3_Fields(t *testing.T) {
	srv := serveHTTP3(t, Config{})
	resp, err := http.Get(srv.URL + "/fields")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	want := `get=[[49], [50]]
has=true false
get-and-delete=[[49], [50]]
all=[("b", [120]), ("b", [121])] clone=[]
forbidden=Err(HeaderError::Forbidden)
bad-name=Err(HeaderError::InvalidSyntax)
bad-value=Err(HeaderError::InvalidSyntax)
from-list=Some(HeaderError::Forbidden)
immutable=Err(HeaderError::Immutable) Err(HeaderError::Immutable)
scheme=Some(Scheme::Http) authority=true
between=Some(7) Some(7) connect=None
options=Some(7) Err(RequestOptionsError::Immutable)
method=Err(()) Ok(()) Method::Other("PURGE")
path=Err(()) None
authority=Err(()) None
default-options=true
status=Err(()) Ok(()) 299
response-headers=Err(HeaderError::Immutable)
own-body="mine" Ok(Some([[49]])) Ok(())
no-body=[] Ok(true)`
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

// A request the upstream refuses fails handle with connection-refused, and
// the instance serves the next one.
func TestHTTP3_FetchRefused(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	addr := up.URL
	up.Close()
	srv := serveHTTP3(t, Config{})
	req, err := http.NewRequest("GET", srv.URL+"/fetch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Upstream", addr+"/up")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 500 || !strings.Contains(string(got), "connection-refused") {
		t.Fatalf("got %d %q, want 500 naming connection-refused", resp.StatusCode, got)
	}
	resp, err = http.Post(srv.URL+"/echo", "text/plain", strings.NewReader("again"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 || !strings.Contains(string(got), `body="again"`) {
		t.Fatalf("after the refusal: %d %q", resp.StatusCode, got)
	}
}

// Requests that arrive together are served one at a time, each whole.
func TestHTTP3_Concurrent(t *testing.T) {
	srv := serveHTTP3(t, Config{})
	errs := make(chan error, 16)
	for i := 0; i < cap(errs); i++ {
		go func() {
			body := strings.Repeat(string(rune('a'+i)), 1000+i)
			resp, err := http.Post(srv.URL+"/echo", "text/plain", strings.NewReader(body))
			if err != nil {
				errs <- err
				return
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil && !strings.Contains(string(got), `body="`+body+`"`) {
				err = fmt.Errorf("request %d got %d %.80q", i, resp.StatusCode, got)
			}
			errs <- err
		}()
	}
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// A client that hangs up mid-body costs the instance nothing: it serves the
// next request.
func TestHTTP3_ClientGone(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := strings.Repeat("u", 1<<20)
		for i := 0; i < 64; i++ {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	}))
	defer up.Close()
	srv := serveHTTP3(t, Config{})
	req, err := http.NewRequest("GET", srv.URL+"/proxy", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Upstream", up.URL+"/big")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = http.Post(srv.URL+"/echo", "text/plain", strings.NewReader("next"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 || !strings.Contains(string(got), `body="next"`) {
		t.Fatalf("after the hang-up: %d %q", resp.StatusCode, got)
	}
}

// Handler refuses an instance With did not make, and one with no handler.
func TestHandler_Refuses(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	bare, err := component.Instantiate(ctx, r, waitWasm, component.WithAsyncImport("wasi:clocks/monotonic-clock@0.3.2", "wait-for",
		func(context.Context, []component.Value, *component.AsyncCall) error { return nil }, []component.TypeDesc{component.PrimitiveDesc{Prim: "u64"}}, nil),
		component.WithAsyncImport("wasi:clocks/monotonic-clock@0.3.2", "wait-until",
			func(context.Context, []component.Value, *component.AsyncCall) error { return nil }, []component.TypeDesc{component.PrimitiveDesc{Prim: "u64"}}, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close(ctx)
	noHandler, err := component.Instantiate(ctx, r, waitWasm, With(Config{})...)
	if err != nil {
		t.Fatal(err)
	}
	defer noHandler.Close(ctx)
	for inst, want := range map[*component.Instance]string{bare: "not made with wasip3.With", noHandler: "exports no wasi:http/handler"} {
		w := httptest.NewRecorder()
		Handler(inst).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != 500 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("got %d %q, want 500 saying %q", w.Code, w.Body.String(), want)
		}
	}
}

// syncWriter is a guest's stderr a test reads while the guest writes it.
type syncWriter struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func serveLinger(t *testing.T) (*component.Instance, *httptest.Server, *syncWriter) {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	t.Cleanup(func() { r.Close(ctx) })
	stderr := &syncWriter{}
	inst, err := component.Instantiate(ctx, r, http3Wasm, With(Config{Stderr: stderr})...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	t.Cleanup(func() { inst.Close(ctx) })
	srv := httptest.NewServer(Handler(inst))
	t.Cleanup(srv.Close)
	return inst, srv, stderr
}

func getBody(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d %q %v", url, resp.StatusCode, b, err)
	}
	return string(b)
}

func echoOK(t *testing.T, url string, body io.Reader, want string) {
	t.Helper()
	resp, err := http.Post(url+"/echo", "text/plain", body)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 || !strings.Contains(string(got), want) {
		t.Fatalf("echo: %d %q, want 201 with %q", resp.StatusCode, got, want)
	}
}

// A task that carries on after its response does not hold the response
// back, and runs to its end with no request to carry it.
func TestHTTP3_Linger(t *testing.T) {
	_, srv, stderr := serveLinger(t)
	if got := getBody(t, srv.URL+"/linger"); got != "lingering\n" {
		t.Fatalf("body %q", got)
	}
	if s := stderr.String(); s != "" {
		t.Fatalf("stderr %q as the response ended: it waited for the task", s)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stderr.String(), "linger done") {
		if time.Now().After(deadline) {
			t.Fatal("the task left after the response never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	echoOK(t, srv.URL, strings.NewReader("after"), `body="after"`)
}

// Work a request left runs inside the next request's call, under its own
// call's context: the request's context, which ends with its response,
// would trap it there and leave the instance unusable (#166).
func TestHTTP3_LingerIntoNextRequest(t *testing.T) {
	_, srv, stderr := serveLinger(t)
	getBody(t, srv.URL+"/linger")
	pr, pw := io.Pipe()
	go func() {
		time.Sleep(3 * time.Second)
		_, _ = io.WriteString(pw, "late")
		pw.Close()
	}()
	echoOK(t, srv.URL, pr, `body="late"`)
	if !strings.Contains(stderr.String(), "linger done") {
		t.Fatalf("stderr %q: the left task did not run during the next request", stderr.String())
	}
	echoOK(t, srv.URL, strings.NewReader("again"), `body="again"`)
}

// A task that never ends holds up no request.
func TestHTTP3_LingerForever(t *testing.T) {
	// /spin's task never waits on the host, so only a check between its
	// steps stops it.
	for _, path := range []string{"/forever", "/spin"} {
		t.Run(path[1:], func(t *testing.T) {
			_, srv, _ := serveLinger(t)
			for i := 0; i < 3; i++ {
				start := time.Now()
				getBody(t, srv.URL+path)
				echoOK(t, srv.URL, strings.NewReader("next"), `body="next"`)
				if d := time.Since(start); d > 5*time.Second {
					t.Fatalf("round %d took %v", i, d)
				}
			}
			time.Sleep(time.Second)
			echoOK(t, srv.URL, strings.NewReader("later"), `body="later"`)
		})
	}
}

// Closing the instance stops the work left running after a response.
func TestHTTP3_LingerClose(t *testing.T) {
	for _, path := range []string{"/forever", "/spin"} {
		t.Run(path[1:], func(t *testing.T) {
			inst, srv, _ := serveLinger(t)
			getBody(t, srv.URL+path)
			done := make(chan error, 1)
			go func() { done <- inst.Close(context.Background()) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Close waited on the work left after the response")
			}
		})
	}
}

// Requests that come together while each leaves a task running never wait
// behind the leftover work of one before them.
func TestHTTP3_LingerConcurrent(t *testing.T) {
	inst, srv, _ := serveLinger(t)
	// Runs before srv.Close, which would wait on a stuck request.
	t.Cleanup(func() { inst.Close(context.Background()) })
	for round := 0; round < 200; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if resp, err := http.Get(srv.URL + "/forever"); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: a request waited behind leftover work no one stopped", round)
		}
	}
}
