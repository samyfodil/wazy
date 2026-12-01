package frontend

import (
	"regexp"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// What an access proves before an if without an else holds after it, the empty else being one of the
// paths there: the same access again needs no check where both arms join, and where the else is the only
// path, one further along goes through the first one's address.
func TestCompiler_boundsAcrossIfWithoutElse(t *testing.T) {
	body := func(then byte, off byte) []byte {
		return []byte{
			wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeDrop,
			wasm.OpcodeLocalGet, 1, wasm.OpcodeIf, 0x40, then, wasm.OpcodeEnd,
			wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Load, 3, off, wasm.OpcodeDrop,
			wasm.OpcodeEnd,
		}
	}
	text := lowerI64I32(t, body(wasm.OpcodeNop, 0), false)
	require.Equal(t, 1, strings.Count(text, "memory_out_of_bounds"), text)

	text = lowerI64I32(t, body(wasm.OpcodeUnreachable, 8), true)
	first := regexp.MustCompile(`= Load (v\d+), 0x0\n`).FindStringSubmatch(text)
	require.NotNil(t, first, text)
	require.Equal(t, 1, strings.Count(text, "= Load "+first[1]+", 0x8\n"), text)
}

// lowerI64I32 lowers body as a function of an i64 and an i32 with a memory of its own.
func lowerI64I32(t *testing.T, body []byte, sharesAddress bool) string {
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI64, wasm.ValueTypeI32}, ParamNumInUint64: 2}},
		MemorySection:   []wasm.Memory{{Min: 1}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
	}
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, false, false)
	fc.SetSharesDisplacedAddress(sharesAddress)
	fc.Init(0, 0, &m.TypeSection[0], nil, body, false, 0)
	fc.LowerToSSA()
	return fc.formatBuilder()
}
