package wazy

import (
	"bytes"
	"context"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/table"
)

func identityConfigs() map[string]RuntimeConfig {
	configs := map[string]RuntimeConfig{"interpreter": NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = NewRuntimeConfigCompiler()
	}
	for name, c := range configs {
		configs[name] = c.WithCoreFeatures(api.CoreFeaturesV3)
	}
	return configs
}

// definer exports f, a function of type () -> (), and r, which returns ref.func f.
var definer = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	1, 8, 2, 0x60, 0, 0, 0x60, 0, 1, 0x70, // types: () -> (), () -> funcref
	3, 3, 2, 0, 1, // functions
	7, 9, 2, 1, 'f', 0, 0, 1, 'r', 0, 1, // exports f and r
	10, 9, 2, 2, 0, 0x0b, 4, 0, 0xd2, 0, 0x0b, // f: nothing; r: ref.func 0
}

// importer imports f from "definer", re-exports it as f2, and exports r, which returns ref.func of the import.
var importer = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	1, 8, 2, 0x60, 0, 0, 0x60, 0, 1, 0x70,
	2, 13, 1, 7, 'd', 'e', 'f', 'i', 'n', 'e', 'r', 1, 'f', 0, 0, // import definer.f
	3, 2, 1, 1,
	7, 10, 2, 2, 'f', '2', 0, 0, 1, 'r', 0, 1,
	10, 6, 1, 4, 0, 0xd2, 0, 0x0b, // r: ref.func 0 (the import)
}

// A function has one funcref however many modules import it: ref.func of an import gives the reference
// the defining module gives, so a host comparing references sees the same function.
func TestFuncref_importSharesTheDefinersReference(t *testing.T) {
	ctx := context.Background()
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			def, err := r.InstantiateWithConfig(ctx, definer, NewModuleConfig().WithName("definer"))
			require.NoError(t, err)
			imp, err := r.InstantiateWithConfig(ctx, importer, NewModuleConfig().WithName("importer"))
			require.NoError(t, err)
			want, err := def.ExportedFunction("r").Call(ctx)
			require.NoError(t, err)
			got, err := imp.ExportedFunction("r").Call(ctx)
			require.NoError(t, err)
			require.NotEqual(t, uint64(0), want[0])
			require.Equal(t, want[0], got[0])
		})
	}
}

// externGlobal exports g, an immutable externref global initialized to extern.convert_any (ref.i31 5).
var externGlobal = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	6, 10, 1, 0x6f, 0, 0x41, 5, 0xfb, 28, 0xfb, 27, 0x0b,
	7, 5, 1, 1, 'g', 3, 0,
}

// extern.convert_any in a constant expression keeps its operand: only the static type changes, so the
// global holds the i31 made external, not null.
func TestConstExpr_externConvertAnyKeepsTheValue(t *testing.T) {
	ctx := context.Background()
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			mod, err := r.Instantiate(ctx, externGlobal)
			require.NoError(t, err)
			g := mod.ExportedGlobal("g").Get()
			require.NotEqual(t, uint64(0), g)
		})
	}
}

// nonNullExternGlobal is externGlobal with the global typed (ref extern): the conversion of a non-null i31
// is non-null, so the module is valid.
var nonNullExternGlobal = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	6, 11, 1, 0x64, 0x6f, 0, 0x41, 5, 0xfb, 28, 0xfb, 27, 0x0b,
	7, 5, 1, 1, 'g', 3, 0,
}

func TestConstExpr_externConvertAnyKeepsNonNullability(t *testing.T) {
	ctx := context.Background()
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			mod, err := r.Instantiate(ctx, nonNullExternGlobal)
			require.NoError(t, err)
			require.NotEqual(t, uint64(0), mod.ExportedGlobal("g").Get())
		})
	}
}

// forgedExternGlobal initializes an externref global to extern.convert_any (i64.const 5): a reference the
// guest made up, which validation rejects.
var forgedExternGlobal = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	6, 8, 1, 0x6f, 0, 0x42, 5, 0xfb, 27, 0x0b,
}

func TestConstExpr_cannotForgeAReference(t *testing.T) {
	ctx := context.Background()
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			_, err := r.CompileModule(ctx, forgedExternGlobal)
			require.Error(t, err)
		})
	}
}

// threeFuncs exports a, b and c, each () -> i32 returning 1, 2 and 3.
var threeFuncs = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	1, 5, 1, 0x60, 0, 1, 0x7f,
	3, 4, 3, 0, 0, 0,
	7, 13, 3, 1, 'a', 0, 0, 1, 'b', 0, 1, 1, 'c', 0, 2,
	10, 16, 3, 4, 0, 0x41, 1, 0x0b, 4, 0, 0x41, 2, 0x0b, 4, 0, 0x41, 3, 0x0b,
}

// tableOfC imports a, b and c from "three" and exports t, a table holding only c.
var tableOfC = []byte{
	0, 'a', 's', 'm', 1, 0, 0, 0,
	1, 5, 1, 0x60, 0, 1, 0x7f,
	2, 31, 3,
	5, 't', 'h', 'r', 'e', 'e', 1, 'a', 0, 0,
	5, 't', 'h', 'r', 'e', 'e', 1, 'b', 0, 0,
	5, 't', 'h', 'r', 'e', 'e', 1, 'c', 0, 0,
	4, 4, 1, 0x70, 0, 1,
	7, 5, 1, 1, 't', 1, 0,
	9, 7, 1, 0, 0x41, 0, 0x0b, 1, 2,
}

// A table entry for an imported function is found as that function: looking up c calls c, not another import.
func TestLookupFunction_importedFunctionInATable(t *testing.T) {
	ctx := context.Background()
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config)
			defer r.Close(ctx)
			_, err := r.InstantiateWithConfig(ctx, threeFuncs, NewModuleConfig().WithName("three"))
			require.NoError(t, err)
			imp, err := r.InstantiateWithConfig(ctx, tableOfC, NewModuleConfig().WithName("importer"))
			require.NoError(t, err)
			f := table.LookupFunction(imp, 0, 0, nil, []api.ValueType{api.ValueTypeI32})
			got, err := f.Call(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(3), got[0])
		})
	}
}

// wrongTypeInElem is
//
//	(type $t1 (func (result externref)))
//	(type $t2 (func (result i64)))
//	(table $tab 1 (ref null $t1))
//	(func $f1 (type $t1) (ref.null extern))
//	(func $f2 (type $t2) (i64.const 0x4141414140))
//	(elem (table $tab) (i32.const 0) (ref $t1) (ref.func $f2))
//	(func (export "go") (result externref)
//	  (call_ref $t1 (ref.as_non_null (table.get $tab (i32.const 0)))))
//
// which no validator accepts: $f2 is not a $t1.
var wrongTypeInElem = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x09, 0x02, 0x60,
	0x00, 0x01, 0x6f, 0x60, 0x00, 0x01, 0x7e, 0x03, 0x04, 0x03, 0x00, 0x01,
	0x00, 0x04, 0x05, 0x01, 0x63, 0x00, 0x00, 0x01, 0x07, 0x06, 0x01, 0x02,
	0x67, 0x6f, 0x00, 0x02, 0x09, 0x0c, 0x01, 0x06, 0x00, 0x41, 0x00, 0x0b,
	0x64, 0x00, 0x01, 0xd2, 0x01, 0x0b, 0x0a, 0x1a, 0x03, 0x04, 0x00, 0xd0,
	0x6f, 0x0b, 0x09, 0x00, 0x42, 0xc0, 0x82, 0x85, 0x8a, 0x94, 0x08, 0x0b,
	0x09, 0x00, 0x41, 0x00, 0x25, 0x00, 0xd4, 0x14, 0x00, 0x0b,
}

// An element segment of a concrete function type takes only functions of that type. call_ref through the
// table trusts the segment's type, so a $f2 let in returns its i64 as the externref the caller expects.
func TestElem_refFuncOfAnotherTypeIsRejected(t *testing.T) {
	ctx := context.Background()
	rightType := bytes.Clone(wrongTypeInElem)
	i := bytes.Index(rightType, []byte{0xd2, 1, 0x0b})
	require.True(t, i > 0)
	rightType[i+1] = 0 // ref.func $f1
	for name, config := range identityConfigs() {
		t.Run(name, func(t *testing.T) {
			r := NewRuntimeWithConfig(ctx, config.WithCoreFeatures(api.CoreFeaturesV3))
			defer r.Close(ctx)
			_, err := r.CompileModule(ctx, wrongTypeInElem)
			require.Error(t, err)
			require.Contains(t, err.Error(), "must be (ref 0) but was (ref 1)")

			mod, err := r.Instantiate(ctx, rightType)
			require.NoError(t, err)
			got, err := mod.ExportedFunction("go").Call(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(0), got[0])
		})
	}
}
