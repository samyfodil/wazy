package wasm

import (
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

const legacyFeatures = api.CoreFeaturesV2 | api.CoreFeatureExceptionHandling

// legacyModule has one function, of type 0, and a tag $e of type 1, (i32) -> ().
func legacyModule(result []ValueType, body ...byte) *Module {
	return &Module{
		TypeSection:     []FunctionType{{Results: result}, {Params: []ValueType{ValueTypeI32}}},
		FunctionSection: []Index{0},
		CodeSection:     []Code{{Body: body, BranchHints: []BranchHint{{Offset: 1}}}},
		TagSection:      []Tag{{Type: 1}},
	}
}

func TestLegacyExceptions_Translate(t *testing.T) {
	i32 := []ValueType{ValueTypeI32}
	for _, tc := range []struct {
		name       string
		result     []ValueType
		body, want []byte
		locals     []ValueType
		types      []FunctionType
		features   api.CoreFeatures
	}{
		{
			name:   "catch and catch_all, which rethrows",
			result: i32,
			// try (result i32) i32.const 1 throw $e catch $e catch_all i32.const 2 rethrow 0 end
			body: []byte{
				OpcodeLegacyTry, 0x7f, OpcodeI32Const, 1, OpcodeThrow, 0,
				OpcodeLegacyCatch, 0,
				OpcodeLegacyCatchAll, OpcodeI32Const, 2, OpcodeLegacyRethrow, 0,
				OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x7f,
				OpcodeBlock, byte(ValueTypeExnref),
				OpcodeBlock, 0x7f,
				OpcodeTryTable, 0x7f, 2, CatchKindCatch, 0, 0, CatchKindCatchAllRef, 1,
				OpcodeI32Const, 1, OpcodeThrow, 0,
				OpcodeEnd, OpcodeBr, 2,
				OpcodeEnd, OpcodeBlock, 2, OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd, OpcodeLocalSet, 0, OpcodeI32Const, 2, OpcodeLocalGet, 0, OpcodeThrowRef,
				OpcodeEnd, OpcodeEnd,
			},
			locals: []ValueType{ValueTypeExnref},
			types:  []FunctionType{{Params: i32, Results: i32}},
		},
		{
			name: "delegate to the caller past a catch_all",
			// try try i32.const 0 throw $e delegate 1 catch_all end
			body: []byte{
				OpcodeLegacyTry, 0x40, OpcodeLegacyTry, 0x40, OpcodeI32Const, 0, OpcodeThrow, 0,
				OpcodeLegacyDelegate, 1, OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, byte(ValueTypeExnref), OpcodeBlock, 0x40,
				OpcodeBlock, 0x40,
				OpcodeBlock, 0x40,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAll, 0,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAllRef, 4,
				OpcodeI32Const, 0, OpcodeThrow, 0,
				OpcodeEnd,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd,
				OpcodeEnd,
				OpcodeEnd, OpcodeReturn, OpcodeEnd, OpcodeThrowRef, OpcodeEnd,
			},
		},
		{
			name: "delegate into the try it is in, and a try without clauses",
			// try try i32.const 0 throw $e delegate 0 catch $e drop end try end
			body: []byte{
				OpcodeLegacyTry, 0x40, OpcodeLegacyTry, 0x40, OpcodeI32Const, 0, OpcodeThrow, 0,
				OpcodeLegacyDelegate, 0, OpcodeLegacyCatch, 0, OpcodeDrop, OpcodeEnd,
				OpcodeLegacyTry, 0x40, OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x40,
				OpcodeBlock, 0x7f,
				OpcodeTryTable, 0x40, 1, CatchKindCatch, 0, 0,
				OpcodeBlock, 0x40, OpcodeI32Const, 0, OpcodeThrow, 0, OpcodeEnd,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd, OpcodeDrop,
				OpcodeEnd,
				OpcodeBlock, 0x40, OpcodeEnd, OpcodeEnd,
			},
		},
		{
			name:   "delegate past a catch_all into a try_table",
			result: i32,
			// block (result i32) try_table (result i32) (catch $e 0)
			//   try (result i32) try (result i32) i32.const 42 throw $e delegate 1 catch_all i32.const 1 end
			// end end
			body: []byte{
				OpcodeBlock, 0x7f, OpcodeTryTable, 0x7f, 1, CatchKindCatch, 0, 0,
				OpcodeLegacyTry, 0x7f, OpcodeLegacyTry, 0x7f, OpcodeI32Const, 42, OpcodeThrow, 0,
				OpcodeLegacyDelegate, 1, OpcodeLegacyCatchAll, OpcodeI32Const, 1, OpcodeEnd,
				OpcodeEnd, OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x7f, OpcodeTryTable, 0x7f, 1, CatchKindCatch, 0, 0,
				OpcodeBlock, byte(ValueTypeExnref), OpcodeBlock, 0x7f,
				OpcodeBlock, 0x7f,
				OpcodeBlock, 0x40,
				OpcodeTryTable, 0x7f, 1, CatchKindCatchAll, 0,
				OpcodeTryTable, 0x7f, 1, CatchKindCatchAllRef, 4,
				OpcodeI32Const, 42, OpcodeThrow, 0,
				OpcodeEnd,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd, OpcodeI32Const, 1,
				OpcodeEnd,
				OpcodeEnd, OpcodeBr, 1, OpcodeEnd, OpcodeThrowRef,
				OpcodeEnd, OpcodeEnd, OpcodeEnd,
			},
		},
		{
			name:   "branches past the blocks a try becomes",
			result: i32,
			// block (result i32) try (result i32) i32.const 1 br_if 1 ... catch_all i32.const 2 i32.const 0 br_table 1 0 end end
			body: []byte{
				OpcodeBlock, 0x7f, OpcodeLegacyTry, 0x7f,
				OpcodeI32Const, 1, OpcodeI32Const, 1, OpcodeBrIf, 1, OpcodeI32Const, 0, OpcodeThrow, 0,
				OpcodeLegacyCatchAll, OpcodeI32Const, 2, OpcodeI32Const, 0, OpcodeBrTable, 1, 1, 0,
				OpcodeEnd, OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x7f, OpcodeBlock, 0x7f,
				OpcodeBlock, 0x40,
				OpcodeTryTable, 0x7f, 1, CatchKindCatchAll, 0,
				OpcodeI32Const, 1, OpcodeI32Const, 1, OpcodeBrIf, 3, OpcodeI32Const, 0, OpcodeThrow, 0,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd, OpcodeI32Const, 2, OpcodeI32Const, 0, OpcodeBrTable, 1, 1, 0,
				OpcodeEnd, OpcodeEnd, OpcodeEnd,
			},
		},
		{
			name: "br_on_null and br_on_cast past a try",
			// block (result nullref) try ref.null func br_on_null 2 drop ref.null any br_on_cast 1 any none drop
			// catch_all end ref.null none end drop
			body: []byte{
				OpcodeBlock, 0x71, OpcodeLegacyTry, 0x40,
				OpcodeRefNull, 0x70, OpcodeBrOnNull, 2, OpcodeDrop,
				OpcodeRefNull, 0x6e, OpcodeGCPrefix, OpcodeGCBrOnCast, 3, 1, 0x6e, 0x71, OpcodeDrop,
				OpcodeLegacyCatchAll, OpcodeEnd, OpcodeRefNull, 0x71, OpcodeEnd, OpcodeDrop, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x71, OpcodeBlock, 0x40,
				OpcodeBlock, 0x40,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAll, 0,
				OpcodeRefNull, 0x70, OpcodeBrOnNull, 4, OpcodeDrop,
				OpcodeRefNull, 0x6e, OpcodeGCPrefix, OpcodeGCBrOnCast, 3, 3, 0x6e, 0x71, OpcodeDrop,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd,
				OpcodeEnd, OpcodeRefNull, 0x71, OpcodeEnd, OpcodeDrop, OpcodeEnd,
			},
			features: api.CoreFeatureGC | api.CoreFeatureTypedFunctionReferences,
		},
		{
			name: "a GC instruction and a try_table catch_all in a try",
			// try i32.const 1 ref.i31 drop try_table (catch_all 0) end catch_all end
			body: []byte{
				OpcodeLegacyTry, 0x40,
				OpcodeI32Const, 1, OpcodeGCPrefix, OpcodeGCRefI31, OpcodeDrop,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAll, 0, OpcodeEnd,
				OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd,
			},
			want: []byte{
				OpcodeBlock, 0x40, OpcodeBlock, 0x40,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAll, 0,
				OpcodeI32Const, 1, OpcodeGCPrefix, OpcodeGCRefI31, OpcodeDrop,
				OpcodeTryTable, 0x40, 1, CatchKindCatchAll, 2, OpcodeEnd,
				OpcodeEnd, OpcodeBr, 1,
				OpcodeEnd,
				OpcodeEnd, OpcodeEnd,
			},
			features: api.CoreFeatureGC | api.CoreFeatureTypedFunctionReferences,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := legacyModule(tc.result, tc.body...)
			types := len(m.TypeSection)
			require.NoError(t, m.Validate(legacyFeatures|tc.features))
			require.Equal(t, tc.want, m.CodeSection[0].Body)
			require.Equal(t, tc.locals, m.CodeSection[0].LocalTypes)
			require.Nil(t, m.CodeSection[0].BranchHints)
			added := m.TypeSection[types:]
			require.Equal(t, len(tc.types), len(added))
			for i := range tc.types {
				require.True(t, added[i].EqualsSignature(tc.types[i].Params, tc.types[i].Results))
			}
		})
	}
}

func TestLegacyExceptions_Invalid(t *testing.T) {
	for _, tc := range []struct {
		name, err string
		body      []byte
	}{
		{"rethrow outside a catch", "invalid rethrow label", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyRethrow, 0, OpcodeEnd, OpcodeEnd}},
		{"rethrow of a block", "invalid rethrow label", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatchAll, OpcodeBlock, 0x40, OpcodeLegacyRethrow, 0, OpcodeEnd, OpcodeEnd, OpcodeEnd}},
		{"rethrow past the function", "unknown label 2", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatchAll, OpcodeLegacyRethrow, 2, OpcodeEnd, OpcodeEnd}},
		{"delegate past the function", "unknown label 1", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyDelegate, 1, OpcodeEnd}},
		{"delegate after catch", "delegate outside of a try", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatchAll, OpcodeLegacyDelegate, 0, OpcodeEnd}},
		{"delegate in a block", "delegate outside of a try", []byte{OpcodeLegacyTry, 0x40, OpcodeBlock, 0x40, OpcodeLegacyDelegate, 0, OpcodeEnd, OpcodeEnd}},
		{"catch after catch_all", "catch after catch_all", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatchAll, OpcodeLegacyCatch, 0, OpcodeEnd, OpcodeEnd}},
		{"catch in a block", "catch outside of a try", []byte{OpcodeLegacyTry, 0x40, OpcodeBlock, 0x40, OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd, OpcodeEnd}},
		{"catch in a try_table", "catch outside of a try", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40, 0, OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd, OpcodeEnd}},
		{"unknown tag", "unknown tag 1", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatch, 1, OpcodeEnd, OpcodeEnd}},
		{"branch past the function", "unknown label 2", []byte{OpcodeLegacyTry, 0x40, OpcodeBr, 2, OpcodeEnd, OpcodeEnd}},
		{"unknown catch kind", "invalid catch kind: 0x4", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40, 1, 4, 0, OpcodeEnd, OpcodeEnd, OpcodeEnd}},
		{"after the end", "instructions after the end of the function", []byte{OpcodeLegacyTry, 0x40, OpcodeEnd, OpcodeEnd, OpcodeNop}},
		{"no end", "function body must end with END opcode", []byte{OpcodeLegacyTry, 0x40, OpcodeEnd}},
		{"truncated immediate", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeI32Const, 0x80}},
		{"handler leaving too much", "too many results", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatch, 0, OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd}},
		{"block of an unknown type", "read block", []byte{OpcodeLegacyTry, 0x40, OpcodeBlock, 0x10}},
		{"try of an unknown type", "read block", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyTry, 0x10}},
		{"try_table of an unknown type", "read block", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x10}},
		{"truncated br_table", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeBrTable}},
		{"truncated GC opcode", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeGCPrefix}},
		{"truncated br_on_cast", "unexpected end of br_on_cast", []byte{OpcodeLegacyTry, 0x40, OpcodeGCPrefix, OpcodeGCBrOnCast}},
		{"truncated br_on_cast label", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeGCPrefix, OpcodeGCBrOnCast, 3}},
		{"truncated br_on_cast types", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeGCPrefix, OpcodeGCBrOnCast, 3, 0}},
		{"truncated try_table", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40}},
		{"try_table without its clauses", "unexpected end of try_table", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40, 1}},
		{"try_table catch without a tag", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40, 1, CatchKindCatch}},
		{"try_table catch_all without a label", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeTryTable, 0x40, 1, CatchKindCatchAll}},
		{"catch without a tag", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyCatch}},
		{"delegate without a label", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeLegacyTry, 0x40, OpcodeLegacyDelegate}},
		{"load without a memarg", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeI32Load}},
		{"truncated memarg", "EOF", []byte{OpcodeLegacyTry, 0x40, OpcodeI32Load, 0x80}},
		{"memarg without its memory", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeI32Load, memArgMultiMemoryFlag}},
		{"memarg without its offset", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeI32Load, 0}},
		{"select t without a count", "EOF", []byte{OpcodeLegacyTry, 0x40, OpcodeTypedSelect}},
		{"select t without its types", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeTypedSelect, 1}},
		{"select t without a heap type", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeTypedSelect, 1, 0x63}},
		{"prefix without an opcode", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeMiscPrefix}},
		{"truncated prefixed opcode", "EOF", []byte{OpcodeLegacyTry, 0x40, OpcodeMiscPrefix, 0x80}},
		{"lane access without a memarg", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeVecPrefix, OpcodeVecV128Load8Lane}},
		{"lane access without a lane", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeVecPrefix, OpcodeVecV128Load8Lane, 0, 0}},
		{"f32.const without its bits", "unexpected end of function body", []byte{OpcodeLegacyTry, 0x40, OpcodeF32Const, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := legacyModule(nil, tc.body...).Validate(legacyFeatures)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.err)
		})
	}
}

func TestLegacyExceptions_SkipInstruction(t *testing.T) {
	memarg := []byte{0x40 | 2, 1, 8} // align 4 in memory 1, offset 8
	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"call_indirect", []byte{OpcodeCallIndirect, 0x81, 0x01, 0}},
		{"load in another memory", append([]byte{OpcodeI32Load}, memarg...)},
		{"f32.const", []byte{OpcodeF32Const, 1, 2, 3, 4}},
		{"f64.const", []byte{OpcodeF64Const, 1, 2, 3, 4, 5, 6, 7, 8}},
		{"select t", []byte{OpcodeTypedSelect, 2, byte(ValueTypeI32), 0x63, 0x81, 0x01}},
		{"memory.init", []byte{OpcodeMiscPrefix, OpcodeMiscMemoryInit, 1, 0}},
		{"table.size", []byte{OpcodeMiscPrefix, OpcodeMiscTableSize, 0}},
		{"i32.trunc_sat_f32_s", []byte{OpcodeMiscPrefix, OpcodeMiscI32TruncSatF32S}},
		{"v128.const", append([]byte{OpcodeVecPrefix, OpcodeVecV128Const}, make([]byte, 16)...)},
		{"v128.load", append([]byte{OpcodeVecPrefix, OpcodeVecV128Load}, memarg...)},
		{"v128.load8_lane", append(append([]byte{OpcodeVecPrefix, OpcodeVecV128Load8Lane}, memarg...), 3)},
		{"i8x16.extract_lane_s", []byte{OpcodeVecPrefix, OpcodeVecI8x16ExtractLaneS, 3}},
		{"i32x4.add", []byte{OpcodeVecPrefix, 0xae, 0x01}},
		{"atomic.fence", []byte{OpcodeAtomicPrefix, OpcodeAtomicFence, 0}},
		{"i32.atomic.rmw.add", append([]byte{OpcodeAtomicPrefix, 0x1e}, memarg...)},
		{"an opcode past a byte", []byte{OpcodeMiscPrefix, 0x80, 0x02}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end, err := skipInstruction(append(tc.in, OpcodeEnd), 0)
			require.NoError(t, err)
			require.Equal(t, len(tc.in), end)
		})
	}
	for _, tc := range []struct {
		sub  uint32
		imms []byte
	}{
		{uint32(OpcodeGCStructNew), []byte{0x81, 0x01}},
		{uint32(OpcodeGCStructGet), []byte{1, 2}},
		{uint32(OpcodeGCRefTest), []byte{0x6f}},
		{uint32(OpcodeGCArrayLen), nil},
		{0x100, nil},
	} {
		end, err := skipGCImmediates(append(tc.imms, OpcodeEnd), 0, tc.sub)
		require.NoError(t, err)
		require.Equal(t, len(tc.imms), end)
	}
}

// TestLegacyExceptions_Analyses checks that what validation works out of a translated function is what
// it works out of the translation itself, though it walked the legacy body up to its try first.
func TestLegacyExceptions_Analyses(t *testing.T) {
	module := func(body []byte) *Module {
		return &Module{
			TypeSection:     []FunctionType{{}},
			FunctionSection: []Index{0, 0},
			CodeSection: []Code{
				{Body: body},
				{Body: []byte{OpcodeNop, OpcodeEnd}},
			},
		}
	}
	legacy := module([]byte{OpcodeCall, 1, OpcodeLegacyTry, 0x40, OpcodeLegacyCatchAll, OpcodeEnd, OpcodeEnd})
	require.NoError(t, legacy.Validate(legacyFeatures))
	translated := module(legacy.CodeSection[0].Body)
	require.NoError(t, translated.Validate(legacyFeatures))
	require.Equal(t, translated.FunctionCallWork, legacy.FunctionCallWork)
	require.Equal(t, translated.FunctionEntryCheckWork, legacy.FunctionEntryCheckWork)
}
