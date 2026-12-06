package backend_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/engine/native/testcases"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestAliasedRegisterIsI64 lowers an i64 shift of a zero-extended i32, whose extend the backend gives
// its operand's register, and checks that register is typed i64. A temporary copied from it takes its
// type, and holds the shifted value: a 32-bit move or spill of it drops the bits shifted past 32.
func TestAliasedRegisterIsI64(t *testing.T) {
	m := testcases.SingleFunctionModule(
		wasm.FunctionType{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI64}, Results: []wasm.ValueType{wasm.ValueTypeI64}},
		[]byte{
			wasm.OpcodeLocalGet, 0,
			wasm.OpcodeI32Const, 0xff, 0xff, 0x03,
			wasm.OpcodeI32And,
			wasm.OpcodeI64ExtendI32U,
			wasm.OpcodeLocalGet, 1,
			wasm.OpcodeI64Shl,
			wasm.OpcodeEnd,
		}, nil)
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	ssab := ssa.NewBuilder()
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := frontend.NewFrontendCompiler(m, ssab, &offset, false, false)
	be := backend.NewCompiler(context.Background(), newMachine(), ssab)
	code := &m.CodeSection[0]
	fc.Init(0, m.FunctionSection[0], &m.TypeSection[0], code.LocalTypes, code.Body, false, 0)
	fc.LowerToSSA()
	ssab.RunPasses()
	be.Lower()

	var ext *ssa.Instruction
	for blk := ssab.BlockIteratorBegin(); blk != nil; blk = ssab.BlockIteratorNext() {
		for cur := blk.Root(); cur != nil; cur = cur.Next() {
			if cur.Opcode() == ssa.OpcodeUExtend {
				ext = cur
			}
		}
	}
	require.NotNil(t, ext)
	r := be.VRegOf(ext.Return())
	require.Equal(t, be.VRegOf(ext.Arg()), r, "the extend should share its operand's register")
	require.Equal(t, ssa.TypeI64, be.TypeOf(r))
}
