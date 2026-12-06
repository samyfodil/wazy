package wasip3

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/sys"
)

// cli3.wasm is testdata/cli3/src/main.rs, built with Rust 1.100's
// wasm32-wasip3 target: `cargo build --release --target wasm32-wasip3`.
//
//go:embed testdata/cli3.wasm
var cli3Wasm []byte

func runCLI3(t *testing.T, cfg Config) (stdout, stderr string, err error) {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var out, errOut bytes.Buffer
	cfg.Stdout, cfg.Stderr = &out, &errOut
	inst, err := component.Instantiate(ctx, r, cli3Wasm, With(cfg)...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	err = Run(ctx, inst)
	return out.String(), errOut.String(), err
}

func TestCLI3_RunsACommand(t *testing.T) {
	input := bytes.Repeat([]byte("0123456789"), 20_000)
	var sum int
	for _, b := range input {
		sum += int(b)
	}
	start := time.Now()
	stdout, stderr, err := runCLI3(t, Config{
		Args:      []string{"a", "b c"},
		Env:       []string{"FOO=bar", "malformed"},
		Stdin:     bytes.NewReader(input),
		WallClock: func() time.Time { return time.Unix(1_700_000_000, 0) },
	})
	if err != nil {
		t.Fatalf("Run: %v\nstdout: %.300s\nstderr: %s", err, stdout, stderr)
	}
	if time.Since(start) < 30*time.Millisecond {
		t.Errorf("the guest's 30ms sleep took %v", time.Since(start))
	}
	want := `args=["a", "b c"]
FOO=Some("bar")
stdin len=200000 sum=` + itoa(sum) + `
slept=true
unix=1700000000
map=1
` + strings.Repeat("x", 200_000) + "\n"
	if stdout != want {
		t.Errorf("stdout = %.400q\nwant %.400q", stdout, want)
	}
	if stderr != "to stderr\n" {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestCLI3_ExitCode(t *testing.T) {
	_, _, err := runCLI3(t, Config{Args: []string{"3"}})
	var exit *sys.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("Run = %v, want exit code 3", err)
	}
	if _, _, err := runCLI3(t, Config{Args: []string{"0"}}); err != nil {
		t.Fatalf("exit(0): Run = %v, want nil", err)
	}
}

func itoa(n int) string {
	var b [20]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			return string(b[i:])
		}
	}
}

// One set of options makes instances that each have a host of their own.
func TestWith_EachInstanceItsOwnHost(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var outA, outB bytes.Buffer
	shared := &switchWriter{}
	opts := With(Config{Stdout: shared, WallClock: func() time.Time { return time.Unix(1_700_000_000, 0) }})
	a, err := component.Instantiate(ctx, r, cli3Wasm, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close(ctx)
	b, err := component.Instantiate(ctx, r, cli3Wasm, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	shared.w = &outA
	if err := Run(ctx, a); err != nil {
		t.Fatalf("Run(a): %v", err)
	}
	shared.w = &outB
	if err := Run(ctx, b); err != nil {
		t.Fatalf("Run(b): %v", err)
	}
	if outA.Len() == 0 || outA.String() != outB.String() {
		t.Fatalf("a wrote %.120q, b %.120q", outA.String(), outB.String())
	}
}

type switchWriter struct{ w *bytes.Buffer }

func (s *switchWriter) Write(p []byte) (int, error) { return s.w.Write(p) }
