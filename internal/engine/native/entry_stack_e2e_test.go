package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestLeafCalledFromGoWithHugeSignature calls from Go a leaf whose frame is small enough to skip its stack
// check, with so many params and results that they fill the stack the call starts with. A caller's check keeps
// a margin below each callee for that, and the stack a call from Go starts with must too: the guard-page
// build (nativeapi.StackGuardCheckEnabled) caught the leaf's frame below it.
func TestLeafCalledFromGoWithHugeSignature(t *testing.T) {
	const n, live = 1000, 40
	var types []wasm.ValueType
	for range n {
		types = append(types, wasm.ValueTypeI64)
	}
	// Enough live at once to spill, and a constant for every other result, so the frame stays a leaf's.
	var body []byte
	for i := 8; i < 8+live; i++ {
		body = append(body, wasm.OpcodeLocalGet, 0x80|byte(i&0x7f), byte(i>>7))
	}
	for range live - 1 {
		body = append(body, wasm.OpcodeI64Mul)
	}
	for range n - 1 {
		body = append(body, wasm.OpcodeI64Const, 2)
	}
	body = append(body, wasm.OpcodeEnd)

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: types, Results: types}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
		ExportSection:   []wasm.Export{{Name: "f", Type: wasm.ExternTypeFunc, Index: 0}},
	}))
	require.NoError(t, err)

	args := make([]uint64, n)
	for i := range args {
		args[i] = uint64(i + 1)
	}
	want := uint64(1)
	for i := 8; i < 8+live; i++ {
		want *= args[i]
	}
	res, err := mod.ExportedFunction("f").Call(ctx, args...)
	require.NoError(t, err)
	require.Equal(t, want, res[0])
	for _, v := range res[1:] {
		require.Equal(t, uint64(2), v)
	}
}
