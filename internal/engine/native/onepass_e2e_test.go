package native_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/engine/native"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestOnePassCallFirstKeepsParams calls a function whose body starts with a call, with more params live
// across it than there are callee-saved registers for, so that some are in caller-saved ones, which the
// callee, with eight locals of its own in them, overwrites.
func TestOnePassCallFirstKeepsParams(t *testing.T) {
	restore, ok := native.SetTieringForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i32 := wasm.ValueTypeI32
	params := []wasm.ValueType{i32, i32, i32, i32, i32, i32, i32, i32}
	clobber := []byte{}
	for i := byte(0); i < 8; i++ {
		clobber = append(clobber, wasm.OpcodeI32Const, 0x7f-i, wasm.OpcodeLocalSet, i)
	}
	for i := byte(0); i < 8; i++ {
		clobber = append(clobber, wasm.OpcodeLocalGet, i)
	}
	for range 7 {
		clobber = append(clobber, wasm.OpcodeI32Add)
	}
	clobber = append(clobber, wasm.OpcodeEnd)
	caller := []byte{wasm.OpcodeCall, 0, wasm.OpcodeDrop}
	for i := byte(0); i < 8; i++ {
		caller = append(caller, wasm.OpcodeLocalGet, i)
	}
	for range 7 {
		caller = append(caller, wasm.OpcodeI32Add)
	}
	caller = append(caller, wasm.OpcodeEnd)
	bin := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Results: []wasm.ValueType{i32}}, {Params: params, Results: []wasm.ValueType{i32}}},
		FunctionSection: []wasm.Index{0, 1},
		CodeSection:     []wasm.Code{{LocalTypes: params, Body: clobber}, {Body: caller}},
		ExportSection:   []wasm.Export{{Name: "f", Type: wasm.ExternTypeFunc, Index: 1}},
	})

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, bin)
	require.NoError(t, err)
	res, err := mod.ExportedFunction("f").Call(ctx, 1, 2, 3, 4, 5, 6, 7, 8)
	require.NoError(t, err)
	require.Equal(t, uint64(36), res[0])
}
