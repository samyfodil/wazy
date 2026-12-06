package wasip3

import (
	"bytes"
	"context"
	_ "embed"
	"io"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

// cat3.wasm is testdata/cat3/src/main.rs, built as cli3.wasm is: it copies
// stdin to stdout.
//
//go:embed testdata/cat3.wasm
var cat3Wasm []byte

// BenchmarkCat moves 4 MiB through a guest, stdin to stdout.
func BenchmarkCat(b *testing.B) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	cache := component.NewCompileCache()
	input := bytes.Repeat([]byte("0123456789abcdef"), 4<<20/16)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		var n countWriter
		inst, err := component.Instantiate(ctx, r, cat3Wasm, append(With(Config{Stdin: bytes.NewReader(input), Stdout: &n}), component.WithCompileCache(cache))...)
		if err != nil {
			b.Fatal(err)
		}
		if err := Run(ctx, inst); err != nil {
			b.Fatal(err)
		}
		inst.Close(ctx)
		if int(n) != len(input) {
			b.Fatalf("copied %d bytes, want %d", n, len(input))
		}
	}
}

type countWriter int

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

var _ io.Writer = (*countWriter)(nil)
