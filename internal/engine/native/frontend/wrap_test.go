package frontend

import (
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// Loads from one i64 wrapped to an address each time share one wrap, which the bounds checks after are
// keyed by; a function lowered later by the same compiler wraps again.
func TestCompiler_wrapReused(t *testing.T) {
	var body []byte
	for _, off := range []byte{0, 8, 16} {
		body = append(body, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32WrapI64, wasm.OpcodeI64Load, 3, off, wasm.OpcodeDrop)
	}
	body = append(body, wasm.OpcodeEnd)
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI64}, ParamNumInUint64: 1}},
		MemorySection:   []wasm.Memory{{Min: 1, Max: 1}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
	}
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, false, false)
	for range 2 {
		fc.Init(0, 0, &m.TypeSection[0], nil, body, false, 0)
		fc.LowerToSSA()
		text := fc.formatBuilder()
		require.Equal(t, 1, strings.Count(text, "= Ireduce "), text)
		fc.ssaBuilder.RunPasses()
	}
}

// A wrap of an extension from 32 bits is the value extended: an i32 widened and narrowed again, as an
// address is, needs neither a second truncation nor a zero-extension after it. The operand of
// i64.extend32_s is an i64, so the wrap of that extension is the wrap of the operand, the parameter v2.
func TestCompiler_wrapOfExtend(t *testing.T) {
	for _, ext := range [][]byte{
		{wasm.OpcodeI32WrapI64, wasm.OpcodeI64ExtendI32U},
		{wasm.OpcodeI32WrapI64, wasm.OpcodeI64ExtendI32S},
		{wasm.OpcodeI64Extend32S},
		{wasm.OpcodeI64Extend32S, wasm.OpcodeI64Extend32S},
	} {
		body := append(append([]byte{wasm.OpcodeLocalGet, 0}, ext...),
			wasm.OpcodeI32WrapI64, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeDrop, wasm.OpcodeEnd)
		m := &wasm.Module{
			TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI64}, ParamNumInUint64: 1}},
			MemorySection:   []wasm.Memory{{Min: 1, Max: 1}},
			FunctionSection: []wasm.Index{0},
			CodeSection:     []wasm.Code{{Body: body}},
		}
		require.NoError(t, m.Validate(api.CoreFeaturesV2))
		offset := nativeapi.NewModuleContextOffsetData(m, false)
		fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, false, false)
		fc.Init(0, 0, &m.TypeSection[0], nil, body, false, 0)
		fc.LowerToSSA()
		text := fc.formatBuilder()
		require.Equal(t, 1, strings.Count(text, "= Ireduce "), text)
		require.Equal(t, 1, strings.Count(text, "= Ireduce v2\n"), text)
	}
}

// A wrap serves the blocks its own dominates through single predecessors, such as what follows a br_if,
// and not a block it reaches on one path of several, such as where an if's arms join.
func TestCompiler_wrapReusedOnLinearPath(t *testing.T) {
	load := func(off byte) []byte {
		return []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32WrapI64, wasm.OpcodeI64Load, 3, off, wasm.OpcodeDrop}
	}
	cond := []byte{wasm.OpcodeLocalGet, 1}
	var afterBrIf []byte
	afterBrIf = append(append(append(afterBrIf, load(0)...), cond...), wasm.OpcodeBrIf, 0)
	afterBrIf = append(append(afterBrIf, load(8)...), wasm.OpcodeEnd)
	require.Equal(t, 1, strings.Count(lowerI64I32(t, afterBrIf, false), "= Ireduce "))

	var afterIf []byte
	afterIf = append(append(afterIf, cond...), wasm.OpcodeIf, 0x40)
	afterIf = append(append(afterIf, load(0)...), wasm.OpcodeEnd)
	afterIf = append(append(afterIf, load(8)...), wasm.OpcodeEnd)
	require.Equal(t, 2, strings.Count(lowerI64I32(t, afterIf, false), "= Ireduce "))
}
