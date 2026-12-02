package native_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// TestUnconditionalTraps has functions reach each of two unreachable instructions, a division by zero and
// an access out of bounds, in a function that calls another first and in one that calls none: each trap
// is its own, and the function runs again after it.
func TestUnconditionalTraps(t *testing.T) {
	const page = 65536
	i32 := wasm.ValueTypeI32
	// body is f(sel, x): unreachable at sel 0 and 1, 100/x at 2, the word at x at 3, and x otherwise.
	body := func(call bool) (b []byte) {
		if call {
			b = append(b, wasm.OpcodeLocalGet, 1, wasm.OpcodeCall, 2, wasm.OpcodeLocalSet, 1)
		}
		at := func(sel byte, then ...byte) {
			b = append(b, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, sel, wasm.OpcodeI32Eq, wasm.OpcodeIf, 0x40)
			b = append(append(b, then...), wasm.OpcodeEnd)
		}
		at(0, wasm.OpcodeUnreachable)
		at(1, wasm.OpcodeUnreachable)
		at(2, wasm.OpcodeI32Const, 0xe4, 0x00, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32DivU, wasm.OpcodeReturn)
		at(3, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Load, 2, 0, wasm.OpcodeReturn)
		return append(b, wasm.OpcodeLocalGet, 1, wasm.OpcodeEnd)
	}
	mod := &wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: []wasm.ValueType{i32, i32}, Results: []wasm.ValueType{i32}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}},
		},
		FunctionSection: []wasm.Index{0, 0, 1},
		CodeSection:     []wasm.Code{{Body: body(false)}, {Body: body(true)}, {Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeEnd}}},
		MemorySection:   []wasm.Memory{{Min: 1, Max: 1, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{
			{Name: "leaf", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "calls", Type: wasm.ExternTypeFunc, Index: 1},
		},
	}
	for _, tiering := range []bool{false, true} {
		for _, name := range []string{"leaf", "calls"} {
			t.Run(fmt.Sprintf("%s, tiering=%v", name, tiering), func(t *testing.T) {
				ctx := context.Background()
				r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tiering))
				defer r.Close(ctx)
				m, err := r.Instantiate(ctx, binaryencoding.EncodeModule(mod))
				require.NoError(t, err)
				f := m.ExportedFunction(name)
				for range 3 {
					for _, tc := range []struct {
						sel, x uint64
						err    error
						want   uint64
					}{
						{sel: 0, err: wasmruntime.ErrRuntimeUnreachable},
						{sel: 4, x: 9, want: 9},
						{sel: 1, err: wasmruntime.ErrRuntimeUnreachable},
						{sel: 2, x: 0, err: wasmruntime.ErrRuntimeIntegerDivideByZero},
						{sel: 2, x: 7, want: 14},
						{sel: 3, x: page - 3, err: wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess},
						{sel: 3, x: page - 4, want: 0},
						{sel: 1, x: 5, err: wasmruntime.ErrRuntimeUnreachable},
					} {
						res, err := f.Call(ctx, tc.sel, tc.x)
						if tc.err != nil {
							require.ErrorIs(t, err, tc.err)
							continue
						}
						require.NoError(t, err)
						require.Equal(t, tc.want, res[0])
					}
				}
			})
		}
	}
}
