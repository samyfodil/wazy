package wasm

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// A GC instruction in a constant expression checks its operands as the function-body validator does. An
// unchecked operand lets a guest pick the bits of a reference: (extern.convert_any (i64.const X)) or a
// struct.new field fed an i64 reads back as externref X, which the host takes for a pointer it handed out.
func TestEvalGCConstExpr_operandTypes(t *testing.T) {
	types := []FunctionType{
		{CompositeKind: CompositeKindStruct, Fields: []FieldType{{Type: ValueTypeExternref}}},               // 0: struct { externref }
		{CompositeKind: CompositeKindArray, Fields: []FieldType{{Type: ValueTypeExternref}}},                // 1: array externref
		{CompositeKind: CompositeKindStruct, Fields: []FieldType{{Type: RefTypeExternref.AsNonNullable()}}}, // 2: struct { (ref extern) }
	}
	eval := func(data ...byte) (ValueType, error) {
		_, typ, err := evaluateConstExpr(&ConstantExpression{Data: data},
			func(Index) (ValueType, uint64, uint64, error) { return 0, 0, 0, nil },
			func(Index) (Reference, error) { return 0, nil },
			constExprEnv{types: types})
		return typ, err
	}
	const gc = OpcodeGCPrefix

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"extern.convert_any of an i64", []byte{OpcodeI64Const, 5, gc, OpcodeGCExternConvertAny, OpcodeEnd}},
		{"any.convert_extern of an i64", []byte{OpcodeI64Const, 5, gc, OpcodeGCAnyConvertExtern, OpcodeEnd}},
		{"ref.i31 of an i64", []byte{OpcodeI64Const, 5, gc, OpcodeGCRefI31, OpcodeEnd}},
		{"struct.new with an i64 externref field", []byte{OpcodeI64Const, 5, gc, OpcodeGCStructNew, 0, OpcodeEnd}},
		{"array.new with an i64 element", []byte{OpcodeI64Const, 5, OpcodeI32Const, 1, gc, OpcodeGCArrayNew, 1, OpcodeEnd}},
		{"array.new_fixed with an i64 element", []byte{OpcodeI64Const, 5, gc, OpcodeGCArrayNewFixed, 1, 1, OpcodeEnd}},
		{"array.new_default with an i64 length", []byte{OpcodeI64Const, 5, gc, OpcodeGCArrayNewDefault, 1, OpcodeEnd}},
		{"struct.new with no operand", []byte{gc, OpcodeGCStructNew, 0, OpcodeEnd}},
		{"array.new_fixed with too few operands", []byte{OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCArrayNewFixed, 1, 2, OpcodeEnd}},
		{"struct.new of an array type", []byte{OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCStructNew, 1, OpcodeEnd}},
		{"array.new_fixed of a struct type", []byte{OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCArrayNewFixed, 0, 1, OpcodeEnd}},
		{"struct.new_default of a non-nullable field", []byte{gc, OpcodeGCStructNewDefault, 2, OpcodeEnd}},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := eval(tc.data...)
			require.Error(t, err)
		})
	}

	t.Run("extern.convert_any keeps a non-null operand non-null", func(t *testing.T) {
		typ, err := eval(OpcodeI32Const, 5, gc, OpcodeGCRefI31, gc, OpcodeGCExternConvertAny, OpcodeEnd)
		require.NoError(t, err)
		require.Equal(t, RefTypeExternref.AsNonNullable(), typ)
	})
	t.Run("any.convert_extern keeps a nullable operand nullable", func(t *testing.T) {
		typ, err := eval(OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCAnyConvertExtern, OpcodeEnd)
		require.NoError(t, err)
		require.Equal(t, ValueTypeAnyref, typ)
	})
	t.Run("struct.new takes a converted reference", func(t *testing.T) {
		_, err := eval(OpcodeI32Const, 5, gc, OpcodeGCRefI31, gc, OpcodeGCExternConvertAny, gc, OpcodeGCStructNew, 0, OpcodeEnd)
		require.NoError(t, err)
	})
	t.Run("struct.new takes a non-null reference for a non-nullable field", func(t *testing.T) {
		_, err := eval(OpcodeI32Const, 5, gc, OpcodeGCRefI31, gc, OpcodeGCExternConvertAny, gc, OpcodeGCStructNew, 2, OpcodeEnd)
		require.NoError(t, err)
	})
	t.Run("struct.new rejects a nullable reference for a non-nullable field", func(t *testing.T) {
		_, err := eval(OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCStructNew, 2, OpcodeEnd)
		require.Error(t, err)
	})
	t.Run("array.new_fixed takes its elements", func(t *testing.T) {
		_, err := eval(OpcodeRefNull, ValueTypeExternref.Kind(), OpcodeRefNull, ValueTypeExternref.Kind(), gc, OpcodeGCArrayNewFixed, 1, 2, OpcodeEnd)
		require.NoError(t, err)
	})
}
