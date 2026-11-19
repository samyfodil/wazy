package native_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/engine/native"
	"github.com/samyfodil/wazy/internal/leb128"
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

// TestOnePassDivByConst divides by constants, which the one-pass compiler does with shifts and
// multiplications, and checks the quotients and remainders against Go's for values around each divisor
// and the ends of the range, signed and unsigned.
func TestOnePassDivByConst(t *testing.T) {
	restore, ok := native.SetTieringForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	divisors32 := []uint32{1, 2, 3, 5, 6, 7, 10, 11, 13, 16, 24, 25, 100, 255, 256, 641, 1000, 1 << 30, 0x7fff_ffff, 0x8000_0000, 0x8000_0001, 0xffff_fffe, 0xffff_fff9, 0xffff_fff0}
	divisors64 := []uint64{1, 2, 3, 7, 10, 13, 1000, 1_000_000_007, 1 << 32, 0xf_ffff_ffff, 0x1234_5678_9abc_def0, 1 << 62, 1<<63 - 1, 1 << 63, 1<<63 + 1, 0xffff_ffff_ffff_fffe, 0xffff_ffff_ffff_fff9, 0xffff_ffff_ffff_ff00}
	type fn struct {
		d                 uint64
		is64, signed, rem bool
		name              string
	}
	var fns []fn
	m := &wasm.Module{TypeSection: []wasm.FunctionType{
		{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}},
		{Params: []wasm.ValueType{wasm.ValueTypeI64}, Results: []wasm.ValueType{wasm.ValueTypeI64}},
	}}
	ops := [2][2][2]wasm.Opcode{ // [is64][signed][rem]
		{{wasm.OpcodeI32DivU, wasm.OpcodeI32RemU}, {wasm.OpcodeI32DivS, wasm.OpcodeI32RemS}},
		{{wasm.OpcodeI64DivU, wasm.OpcodeI64RemU}, {wasm.OpcodeI64DivS, wasm.OpcodeI64RemS}},
	}
	b2i := map[bool]int{false: 0, true: 1}
	add := func(d uint64, is64, signed, rem bool) {
		body := []byte{wasm.OpcodeLocalGet, 0}
		typ := wasm.Index(0)
		if is64 {
			body = append(append(body, wasm.OpcodeI64Const), leb128.EncodeInt64(int64(d))...)
			typ = 1
		} else {
			body = append(append(body, wasm.OpcodeI32Const), leb128.EncodeInt32(int32(uint32(d)))...)
		}
		body = append(body, ops[b2i[is64]][b2i[signed]][b2i[rem]], wasm.OpcodeEnd)
		name := fmt.Sprintf("f%d", len(fns))
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: name, Type: wasm.ExternTypeFunc, Index: wasm.Index(len(fns))})
		m.FunctionSection = append(m.FunctionSection, typ)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: body})
		fns = append(fns, fn{d, is64, signed, rem, name})
	}
	for _, signed := range []bool{false, true} {
		for _, rem := range []bool{false, true} {
			for _, d := range divisors32 {
				add(uint64(d), false, signed, rem)
			}
			for _, d := range divisors64 {
				add(d, true, signed, rem)
			}
		}
	}

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	for _, f := range fns {
		max := uint64(0xffff_ffff)
		if f.is64 {
			max = ^uint64(0)
		}
		xs := []uint64{0, 1, 2, f.d - 1, f.d, f.d + 1, 2 * f.d, 3*f.d - 1, -f.d, -f.d + 1, -f.d - 1, max, max - 1, max / 2, max/2 + 1, max/2 + 2, 0x1234_5678_9abc_def0, 0xfedc_ba98_7654_3210}
		for _, x := range xs {
			x &= max
			var want uint64
			switch {
			case !f.signed && !f.rem:
				want = x / f.d
			case !f.signed:
				want = x % f.d
			case f.is64 && !f.rem:
				want = uint64(int64(x) / int64(f.d))
			case f.is64:
				want = uint64(int64(x) % int64(f.d))
			case !f.rem:
				want = uint64(uint32(int32(uint32(x)) / int32(uint32(f.d))))
			default:
				want = uint64(uint32(int32(uint32(x)) % int32(uint32(f.d))))
			}
			res, err := mod.ExportedFunction(f.name).Call(ctx, x)
			require.NoError(t, err)
			require.Equal(t, want, res[0]&max, "%#x %s %#x (64: %t, signed: %t)", x, map[bool]string{false: "/", true: "%"}[f.rem], f.d, f.is64, f.signed)
		}
	}
}

// TestOnePassCheckedAddresses accesses memory through a local the one-pass compiler has found in bounds
// already, where it must check again: further on, after the local changes, and after a join with a path
// that did not check.
func TestOnePassCheckedAddresses(t *testing.T) {
	restore, ok := native.SetTieringForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i32 := wasm.ValueTypeI32
	load := func(offset byte) []byte {
		return []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, offset, wasm.OpcodeDrop}
	}
	bodies := map[string][]byte{
		// p, then p+64: the second reaches further.
		"further": append(append(load(0), load(64)...), wasm.OpcodeEnd),
		// p, then p += 4, then p.
		"changed": append(append(load(0), wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 4, wasm.OpcodeI32Add, wasm.OpcodeLocalSet, 0),
			append(load(0), wasm.OpcodeEnd)...),
		// if c then p end, then p: the other way to the second load did not check.
		"joined": append(append([]byte{wasm.OpcodeLocalGet, 1, wasm.OpcodeIf, 0x40}, load(0)...),
			append([]byte{wasm.OpcodeEnd}, append(load(0), wasm.OpcodeEnd)...)...),
	}
	m := &wasm.Module{
		TypeSection:   []wasm.FunctionType{{Params: []wasm.ValueType{i32, i32}}},
		MemorySection: []wasm.Memory{{Min: 1}},
	}
	names := []string{"further", "changed", "joined"}
	for i, name := range names {
		m.FunctionSection = append(m.FunctionSection, 0)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: bodies[name]})
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: name, Type: wasm.ExternTypeFunc, Index: wasm.Index(i)})
	}

	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		p, c uint64
		trap bool
	}{
		{"further", 65536 - 68, 0, false},
		{"further", 65536 - 64, 0, true},
		{"changed", 65536 - 8, 0, false},
		{"changed", 65536 - 4, 0, true},
		{"joined", 65536, 0, true},
		{"joined", 65536 - 4, 1, false},
	} {
		_, err := mod.ExportedFunction(tc.name).Call(ctx, tc.p, tc.c)
		if tc.trap {
			require.Error(t, err, "%s %d", tc.name, tc.p)
			require.Contains(t, err.Error(), "out of bounds memory access")
		} else {
			require.NoError(t, err, "%s %d", tc.name, tc.p)
		}
	}
}
