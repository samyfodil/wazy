package frontend

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasm/binary"
)

// derivedAddressWasm is internal/integration_test/engine/testdata/derived_address.wasm, built from
// the derived_address.wat beside it.
//
//go:embed testdata/derived_address.wasm
var derivedAddressWasm []byte

func TestCompiler_derivedSafeAddress(t *testing.T) {
	m, err := binary.DecodeModule(derivedAddressWasm, api.CoreFeaturesV2, 1, false, 0, false, false)
	require.NoError(t, err)
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	// The bounds checks left in each function: x + k needs none of its own when k plus its size is
	// within the 24 bytes the access through x proved.
	for i, checks := range map[int]int{0: 1, 1: 2, 2: 2, 3: 1, 5: 1} {
		b := ssa.NewBuilder()
		offset := nativeapi.NewModuleContextOffsetData(m, false)
		fc := NewFrontendCompiler(m, b, &offset, false, false)
		code := &m.CodeSection[i]
		fc.Init(wasm.Index(i), m.FunctionSection[i], &m.TypeSection[m.FunctionSection[i]], code.LocalTypes, code.Body, false, 0)
		fc.LowerToSSA()
		require.Equal(t, checks, strings.Count(fc.formatBuilder(), "memory_out_of_bounds"), "function %d", i)
	}
}

// recordStoresModule is a function that stores to the fields of a record at x, at offsets fields, each
// through an i32.add of x, as clang does, in a memory of one page with a maximum of maxPages.
func recordStoresModule(t *testing.T, maxPages uint64, fields ...byte) *wasm.Module {
	store := func(field byte) []byte {
		b := []byte{wasm.OpcodeLocalGet, 0}
		if field != 0 {
			b = append(b, wasm.OpcodeI32Const, field, wasm.OpcodeI32Add)
		}
		return append(b, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Store, 2, 0)
	}
	var body []byte
	for _, f := range fields {
		body = append(body, store(f)...)
	}
	body = append(body, wasm.OpcodeEnd)
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
		MemorySection:   []wasm.Memory{{Min: 1, Cap: 1, Max: maxPages, IsMaxEncoded: true}},
	}
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	return m
}

func TestCompiler_derivedSafeAddressRecord(t *testing.T) {
	// With a maximum below 4 GiB, an access through x proves x + 4 and x + 8 do not wrap, so every field
	// is checked through x, and the checks merge into one. At 4 GiB, x + 4 could wrap where x is in
	// bounds for 4 bytes, so each field keeps a check of its own. With no access through x itself, the
	// first field's address, x + 8, is the one the next is checked through.
	for _, tc := range []struct {
		maxPages uint64
		fields   []byte
		checks   int
	}{
		{1, []byte{0, 4, 8}, 1},
		{uint64(wasm.MemoryLimitPages), []byte{0, 4, 8}, 3},
		{1, []byte{8, 20}, 1},
		{uint64(wasm.MemoryLimitPages), []byte{8, 20}, 2},
	} {
		m := recordStoresModule(t, tc.maxPages, tc.fields...)
		b := ssa.NewBuilder()
		offset := nativeapi.NewModuleContextOffsetData(m, false)
		fc := NewFrontendCompiler(m, b, &offset, false, false)
		code := &m.CodeSection[0]
		fc.Init(0, 0, &m.TypeSection[0], code.LocalTypes, code.Body, false, 0)
		fc.LowerToSSA()
		b.RunPasses()
		require.Equal(t, tc.checks, returningPathChecks(fc.formatBuilder()), "max %d pages, fields %v", tc.maxPages, tc.fields)
	}
}

// returningPathChecks counts the bounds checks a call that returns goes through, in a function of one
// block or of an entry block whose merged check branches off to the replay of its accesses' own checks:
// the checks in the block that returns, and that branch.
func returningPathChecks(ssa string) int {
	blocks := strings.Split(ssa, "\n\nblk")
	for _, blk := range blocks {
		if strings.Contains(blk, "Jump blk_ret") {
			checks := strings.Count(blk, "memory_out_of_bounds")
			if !strings.HasPrefix(strings.TrimSpace(blk), "blk0") {
				checks += strings.Count(blocks[0], "Brnz")
			}
			return checks
		}
	}
	return -1
}
