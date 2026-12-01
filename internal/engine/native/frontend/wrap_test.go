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
// address is, needs neither a second truncation nor a zero-extension after it.
func TestCompiler_wrapOfExtend(t *testing.T) {
	for _, ext := range []byte{wasm.OpcodeI64ExtendI32U, wasm.OpcodeI64ExtendI32S} {
		body := []byte{
			wasm.OpcodeLocalGet, 0, wasm.OpcodeI32WrapI64, ext, wasm.OpcodeI32WrapI64,
			wasm.OpcodeI64Load, 3, 0, wasm.OpcodeDrop, wasm.OpcodeEnd,
		}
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
	}
}
