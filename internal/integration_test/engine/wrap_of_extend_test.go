package adhoc

import (
	"context"
	"math"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestWrapOfExtend32 wraps extensions from 32 bits back to an i32 and reads the i32 where its upper bits
// would show. The operand of i64.extend32_s is an i64, and the optimizer once took it for the wrap, so an
// unsigned conversion of the i32 converted the whole i64.
func TestWrapOfExtend32(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	type fn struct {
		name   string
		ops    []byte
		result wasm.ValueType
		want   func(x uint64) uint64
	}
	f32 := func(x uint64) uint64 { return uint64(math.Float32bits(float32(uint32(x)))) }
	f64 := func(x uint64) uint64 { return math.Float64bits(float64(uint32(x))) }
	fns := []fn{
		{"f32", []byte{wasm.OpcodeI64Extend32S, wasm.OpcodeI32WrapI64, wasm.OpcodeF32ConvertI32U}, wasm.ValueTypeF32, f32},
		{"f64", []byte{wasm.OpcodeI64Extend32S, wasm.OpcodeI32WrapI64, wasm.OpcodeF64ConvertI32U}, wasm.ValueTypeF64, f64},
		{
			"i64",
			[]byte{wasm.OpcodeI64Extend32S, wasm.OpcodeI32WrapI64, wasm.OpcodeI64ExtendI32U},
			wasm.ValueTypeI64,
			func(x uint64) uint64 { return uint64(uint32(x)) },
		},
		{"twice", []byte{
			wasm.OpcodeI64Extend32S, wasm.OpcodeI64Extend32S, wasm.OpcodeI32WrapI64, wasm.OpcodeF32ConvertI32U,
		}, wasm.ValueTypeF32, f32},
		{
			"from 16 bits",
			[]byte{wasm.OpcodeI64Extend16S, wasm.OpcodeI32WrapI64, wasm.OpcodeF64ConvertI32U},
			wasm.ValueTypeF64,
			func(x uint64) uint64 { return math.Float64bits(float64(uint32(int16(x)))) },
		},
		{
			"from 8 bits",
			[]byte{wasm.OpcodeI64Extend8S, wasm.OpcodeI32WrapI64, wasm.OpcodeF64ConvertI32U},
			wasm.ValueTypeF64,
			func(x uint64) uint64 { return math.Float64bits(float64(uint32(int8(x)))) },
		},
		{"of an i32", []byte{
			wasm.OpcodeI32WrapI64, wasm.OpcodeI64ExtendI32U, wasm.OpcodeI64Extend32S, wasm.OpcodeI32WrapI64,
			wasm.OpcodeF64ConvertI32U,
		}, wasm.ValueTypeF64, f64},
	}
	m := &wasm.Module{}
	for i, f := range fns {
		m.TypeSection = append(m.TypeSection, wasm.FunctionType{
			Params: []wasm.ValueType{wasm.ValueTypeI64}, Results: []wasm.ValueType{f.result},
		})
		m.FunctionSection = append(m.FunctionSection, wasm.Index(i))
		body := append(append([]byte{wasm.OpcodeLocalGet, 0}, f.ops...), wasm.OpcodeEnd)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: body})
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: f.name, Type: wasm.ExternTypeFunc, Index: wasm.Index(i)})
	}
	bin := binaryencoding.EncodeModule(m)

	ctx := context.Background()
	for _, cfg := range []struct {
		name string
		cfg  wazy.RuntimeConfig
	}{
		{"optimizer", wazy.NewRuntimeConfigCompiler().WithTiering(false)},
		{"tiered", wazy.NewRuntimeConfigCompiler()},
		{"interpreter", wazy.NewRuntimeConfigInterpreter()},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			r := wazy.NewRuntimeWithConfig(ctx, cfg.cfg)
			defer r.Close(ctx)
			mod, err := r.Instantiate(ctx, bin)
			require.NoError(t, err)
			for _, f := range fns {
				for _, x := range []uint64{
					0x9292_9292_9292_9292, 0xffff_ffff_ffff_ffff, 0x0000_0001_0000_0000, 0xffff_ffff_8000_0000,
					0x0000_0000_7fff_ffff, 0x1234_5678_0000_0001,
				} {
					res, err := mod.ExportedFunction(f.name).Call(ctx, x)
					require.NoError(t, err)
					require.Equal(t, f.want(x), res[0], "%s(%#x)", f.name, x)
				}
			}
		})
	}
}
