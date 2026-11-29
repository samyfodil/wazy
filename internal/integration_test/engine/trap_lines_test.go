package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/trap_lines.wasm
var trapLinesWasm []byte

// TestTrapLines traps out of bounds at each of two loads of one function, in a loop, and at the second
// of two fields read through one pointer, with debug info, and expects the source line the interpreter
// reports for each: every trap the optimizing compiler checks for exits through a place of its own, and
// the one-pass compiler's likewise, and checks of two places do not merge into one.
func TestTrapLines(t *testing.T) {
	ctx := context.Background()
	traps := []struct {
		fn   string
		args []uint64
		line string
	}{
		{"sum", []uint64{0xfffffff0, 0}, "trap_lines.rs:13"},
		{"sum", []uint64{0, 0xfffffff0}, "trap_lines.rs:14"},
		{"walk", []uint64{0, 8}, "trap_lines.rs:22"}, // From 8 bytes before memory's end.
		{"fields", []uint64{0}, "trap_lines.rs:31"},  // At 6 bytes before memory's end.
	}
	errs := func(config wazy.RuntimeConfig) []string {
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		m, err := r.Instantiate(ctx, trapLinesWasm)
		require.NoError(t, err)
		var out []string
		for _, tr := range traps {
			switch tr.fn {
			case "walk":
				tr.args[0] = uint64(m.Memory().Size() - 8)
			case "fields":
				tr.args[0] = uint64(m.Memory().Size() - 6)
			}
			_, err := m.ExportedFunction(tr.fn).Call(ctx, tr.args...)
			require.Error(t, err)
			out = append(out, err.Error())
		}
		return out
	}
	want := errs(wazy.NewRuntimeConfigInterpreter())
	for i, tr := range traps {
		require.Contains(t, want[i], "out of bounds memory access")
		require.Contains(t, want[i], tr.line)
	}
	if !platform.CompilerSupported() {
		t.Skip()
	}
	for _, tiering := range []bool{false, true} {
		require.Equal(t, want, errs(wazy.NewRuntimeConfigCompiler().WithTiering(tiering)), tiering)
	}
}
