package native_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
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
	restore, ok := native.SetTierUpForTest(1 << 40)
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
// and the ends of the range, signed and unsigned: the dividend a local, and a temporary with three more
// held under it, which on amd64 puts it in rdx, which mul and div write.
func TestOnePassDivByConst(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	divisors32 := []uint32{1, 2, 3, 5, 6, 7, 10, 11, 13, 16, 24, 25, 100, 255, 256, 641, 1000, 1 << 30, 0x7fff_ffff, 0x8000_0000, 0x8000_0001, 0xffff_fffe, 0xffff_fff9, 0xffff_fff0}
	divisors64 := []uint64{1, 2, 3, 7, 10, 13, 1000, 1_000_000_007, 1 << 32, 0xf_ffff_ffff, 0x1234_5678_9abc_def0, 1 << 62, 1<<63 - 1, 1 << 63, 1<<63 + 1, 0xffff_ffff_ffff_fffe, 0xffff_ffff_ffff_fff9, 0xffff_ffff_ffff_ff00}
	type fn struct {
		d                       uint64
		is64, signed, rem, held bool
		name                    string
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
	add := func(d uint64, is64, signed, rem, held bool) {
		constOp, addOp, mulOp := wasm.OpcodeI32Const, wasm.OpcodeI32Add, wasm.OpcodeI32Mul
		typ := wasm.Index(0)
		if is64 {
			constOp, addOp, mulOp, typ = wasm.OpcodeI64Const, wasm.OpcodeI64Add, wasm.OpcodeI64Mul, 1
		}
		x := []byte{wasm.OpcodeLocalGet, 0}
		if held {
			// Three 0s, x+0, then the quotient added to the 0s under it.
			x = nil
			for range 3 {
				x = append(x, wasm.OpcodeLocalGet, 0, constOp, 0, mulOp)
			}
			x = append(x, wasm.OpcodeLocalGet, 0, constOp, 0, addOp)
		}
		body := append(x, constOp)
		if is64 {
			body = append(body, leb128.EncodeInt64(int64(d))...)
		} else {
			body = append(body, leb128.EncodeInt32(int32(uint32(d)))...)
		}
		body = append(body, ops[b2i[is64]][b2i[signed]][b2i[rem]])
		if held {
			body = append(body, addOp, addOp, addOp)
		}
		body = append(body, wasm.OpcodeEnd)
		name := fmt.Sprintf("f%d", len(fns))
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: name, Type: wasm.ExternTypeFunc, Index: wasm.Index(len(fns))})
		m.FunctionSection = append(m.FunctionSection, typ)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: body})
		fns = append(fns, fn{d, is64, signed, rem, held, name})
	}
	for _, held := range []bool{false, true} {
		for _, signed := range []bool{false, true} {
			for _, rem := range []bool{false, true} {
				for _, d := range divisors32 {
					add(uint64(d), false, signed, rem, held)
				}
				for _, d := range divisors64 {
					add(d, true, signed, rem, held)
				}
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
			require.Equal(t, want, res[0]&max, "%#x %s %#x (64: %t, signed: %t, held: %t)", x, map[bool]string{false: "/", true: "%"}[f.rem], f.d, f.is64, f.signed, f.held)
		}
	}
}

// TestOnePassCheckedAddresses accesses memory through a local the one-pass compiler has found in bounds
// already, where it must check again: further on, after the local changes, and after a join with a path
// that did not check.
func TestOnePassCheckedAddresses(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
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

// TestOnePassSelectIntoLocal sets a local to a select between its own value and one that took a
// multiplication to make, which the one-pass compiler does by a branch around the move of the other:
// with the local either operand, set and teed, in a register and in a frame slot, and the condition
// either way.
func TestOnePassSelectIntoLocal(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i64 := wasm.ValueTypeI64
	const k1, k2 = 0x9e37_79b9, 31
	// heavy is (p0 * k1 + p1) * k2, work enough to branch around.
	heavy := []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const}
	heavy = append(append(heavy, leb128.EncodeInt64(k1)...), wasm.OpcodeI64Mul, wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Add,
		wasm.OpcodeI64Const, k2, wasm.OpcodeI64Mul)
	cond := []byte{wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Const, 0, wasm.OpcodeI64Ne}
	type fn struct {
		name                  string
		localFirst, tee, slot bool
	}
	var fns []fn
	m := &wasm.Module{TypeSection: []wasm.FunctionType{{Params: []wasm.ValueType{i64, i64}, Results: []wasm.ValueType{i64}}}}
	for _, localFirst := range []bool{false, true} {
		for _, tee := range []bool{false, true} {
			for _, slot := range []bool{false, true} {
				// x is local 2, starting as p0. In a slot, the five locals after it, used more, take the
				// registers.
				x := byte(2)
				locals := []wasm.ValueType{i64}
				body := []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalSet, x}
				if slot {
					for d := byte(3); d < 8; d++ {
						locals = append(locals, i64)
						for range 6 {
							body = append(body, wasm.OpcodeLocalGet, d, wasm.OpcodeDrop)
						}
					}
				}
				if localFirst {
					body = append(append(append(body, wasm.OpcodeLocalGet, x), heavy...), cond...)
				} else {
					body = append(append(append(body, heavy...), wasm.OpcodeLocalGet, x), cond...)
				}
				body = append(body, wasm.OpcodeSelect)
				if tee {
					body = append(body, wasm.OpcodeLocalTee, x, wasm.OpcodeI64Const, 1, wasm.OpcodeI64Add, wasm.OpcodeLocalGet, x, wasm.OpcodeI64Add)
				} else {
					body = append(body, wasm.OpcodeLocalSet, x, wasm.OpcodeLocalGet, x)
				}
				body = append(body, wasm.OpcodeEnd)
				f := fn{fmt.Sprintf("f%d", len(fns)), localFirst, tee, slot}
				m.ExportSection = append(m.ExportSection, wasm.Export{Name: f.name, Type: wasm.ExternTypeFunc, Index: wasm.Index(len(fns))})
				m.FunctionSection = append(m.FunctionSection, 0)
				m.CodeSection = append(m.CodeSection, wasm.Code{Body: body, LocalTypes: locals})
				fns = append(fns, f)
			}
		}
	}

	taken, _ := native.OnePassStats()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	now, _ := native.OnePassStats()
	require.Equal(t, int64(len(fns)), now-taken)
	for _, f := range fns {
		for _, p := range [][2]uint64{{7, 0}, {7, 3}, {1 << 40, 1}, {^uint64(0), 0}, {^uint64(0), ^uint64(0)}} {
			h := (p[0]*k1 + p[1]) * k2
			x := p[0]
			if c := p[1] != 0; c != f.localFirst {
				x = h
			}
			want := x
			if f.tee {
				want = 2*x + 1
			}
			res, err := mod.ExportedFunction(f.name).Call(ctx, p[0], p[1])
			require.NoError(t, err)
			require.Equal(t, want, res[0], "%+v %v", f, p)
		}
	}
}

// TestOnePassHoistedConsts runs loops on constants too wide for an instruction's immediate, which the
// one-pass compiler makes once ahead of the loop in a spare register: in a loop that calls, which keeps
// them only in a register calls keep, in nested loops sharing one, and in a loop after a loop whose
// registers it takes over.
func TestOnePassHoistedConsts(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i64 := wasm.ValueTypeI64
	const k1, k2 = 0x9e37_79b9_7f4a_7c15, 0xc2b2_ae3d_27d4_eb4f
	c := func(k uint64) []byte { return append([]byte{wasm.OpcodeI64Const}, leb128.EncodeInt64(int64(k))...) }
	// step is acc = (acc ^ i) * k + i, with acc local 1 and i local 2.
	step := func(k uint64, call bool) []byte {
		b := append([]byte{wasm.OpcodeLocalGet, 1, wasm.OpcodeLocalGet, 2, wasm.OpcodeI64Xor}, c(k)...)
		b = append(b, wasm.OpcodeI64Mul, wasm.OpcodeLocalGet, 2, wasm.OpcodeI64Add)
		if call {
			b = append(b, wasm.OpcodeCall, 0)
		}
		return append(b, wasm.OpcodeLocalSet, 1)
	}
	// loop runs inner n times, counting with local 2 from zero.
	loop := func(inner ...byte) []byte {
		b := []byte{wasm.OpcodeI64Const, 0, wasm.OpcodeLocalSet, 2, wasm.OpcodeLoop, 0x40}
		b = append(append(b, inner...), wasm.OpcodeLocalGet, 2, wasm.OpcodeI64Const, 1, wasm.OpcodeI64Add, wasm.OpcodeLocalTee, 2,
			wasm.OpcodeLocalGet, 0, wasm.OpcodeI64LtU, wasm.OpcodeBrIf, 0, wasm.OpcodeEnd)
		return b
	}
	end := []byte{wasm.OpcodeLocalGet, 1, wasm.OpcodeEnd}
	bodies := [][]byte{
		{wasm.OpcodeLocalGet, 0, wasm.OpcodeEnd}, // the identity, which the calls call.
		append(loop(step(k1, false)...), end...),
		append(loop(step(k1, true)...), end...),
		// The outer loop counts with local 3 and runs the inner one three times.
		append(append([]byte{wasm.OpcodeI64Const, 0, wasm.OpcodeLocalSet, 3, wasm.OpcodeLoop, 0x40}, loop(append(step(k1, false), step(k2, false)...)...)...),
			append([]byte{wasm.OpcodeLocalGet, 1}, append(c(k1), wasm.OpcodeI64Mul, wasm.OpcodeLocalSet, 1, wasm.OpcodeLocalGet, 3, wasm.OpcodeI64Const, 1,
				wasm.OpcodeI64Add, wasm.OpcodeLocalTee, 3, wasm.OpcodeI64Const, 3, wasm.OpcodeI64LtU, wasm.OpcodeBrIf, 0, wasm.OpcodeEnd)...)...),
		append(append(loop(step(k1, false)...), loop(step(k2, true)...)...), end...),
	}
	bodies[3] = append(bodies[3], end...)
	m := &wasm.Module{TypeSection: []wasm.FunctionType{{Params: []wasm.ValueType{i64}, Results: []wasm.ValueType{i64}}}}
	for i, b := range bodies {
		m.FunctionSection = append(m.FunctionSection, 0)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: b, LocalTypes: []wasm.ValueType{i64, i64, i64}})
		m.ExportSection = append(m.ExportSection, wasm.Export{Name: fmt.Sprintf("f%d", i), Type: wasm.ExternTypeFunc, Index: wasm.Index(i)})
	}

	taken, _ := native.OnePassStats()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	now, _ := native.OnePassStats()
	require.Equal(t, int64(len(bodies)), now-taken)

	run := func(acc, n uint64, k uint64) uint64 {
		for i := uint64(0); i < max(n, 1); i++ {
			acc = (acc^i)*k + i
		}
		return acc
	}
	for _, n := range []uint64{1, 2, 100} {
		want := []uint64{
			n,
			run(0, n, k1),
			run(0, n, k1),
			func() uint64 {
				acc := uint64(0)
				for range 3 {
					for i := uint64(0); i < n; i++ {
						acc = (acc^i)*k1 + i
						acc = (acc^i)*k2 + i
					}
					acc *= k1
				}
				return acc
			}(),
			run(run(0, n, k1), n, k2),
		}
		for i := range bodies {
			res, err := mod.ExportedFunction(fmt.Sprintf("f%d", i)).Call(ctx, n)
			require.NoError(t, err)
			require.Equal(t, want[i], res[0], "f%d n=%d", i, n)
		}
	}
}

// TestOnePassStackParams calls, from one function the one-pass compiler takes to another, with more
// params of each kind than there are registers for, so that some go on the stack: as locals, results of
// arithmetic and constants, and the callee reads its own from the stack.
func TestOnePassStackParams(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	kinds := []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI64, wasm.ValueTypeF32, wasm.ValueTypeF64}
	var params []wasm.ValueType
	for range 5 {
		params = append(params, kinds...)
	}
	// callee is the sum of its params, as f64s, each times its place counting from one.
	var callee []byte
	for k, p := range params {
		callee = append(callee, wasm.OpcodeLocalGet, byte(k))
		switch p {
		case wasm.ValueTypeI32:
			callee = append(callee, wasm.OpcodeF64ConvertI32S)
		case wasm.ValueTypeI64:
			callee = append(callee, wasm.OpcodeF64ConvertI64S)
		case wasm.ValueTypeF32:
			callee = append(callee, wasm.OpcodeF64PromoteF32)
		}
		callee = append(callee, wasm.OpcodeF64Const)
		callee = binary.LittleEndian.AppendUint64(callee, math.Float64bits(float64(k+1)))
		callee = append(callee, wasm.OpcodeF64Mul)
		if k > 0 {
			callee = append(callee, wasm.OpcodeF64Add)
		}
	}
	callee = append(callee, wasm.OpcodeEnd)
	// caller passes param k as it is, plus one, or the constant 7k, by k mod 3, and adds its last param
	// to what comes back.
	var caller []byte
	one := func(p wasm.ValueType) []byte {
		switch p {
		case wasm.ValueTypeI32:
			return []byte{wasm.OpcodeI32Const, 1, wasm.OpcodeI32Add}
		case wasm.ValueTypeI64:
			return []byte{wasm.OpcodeI64Const, 1, wasm.OpcodeI64Add}
		case wasm.ValueTypeF32:
			return binary.LittleEndian.AppendUint32([]byte{wasm.OpcodeF32Const}, math.Float32bits(1))
		}
		return binary.LittleEndian.AppendUint64([]byte{wasm.OpcodeF64Const}, math.Float64bits(1))
	}
	for k, p := range params {
		switch k % 3 {
		case 0:
			caller = append(caller, wasm.OpcodeLocalGet, byte(k))
		case 1:
			caller = append(append(caller, wasm.OpcodeLocalGet, byte(k)), one(p)...)
			if p == wasm.ValueTypeF32 {
				caller = append(caller, wasm.OpcodeF32Add)
			} else if p == wasm.ValueTypeF64 {
				caller = append(caller, wasm.OpcodeF64Add)
			}
		default:
			switch p {
			case wasm.ValueTypeI32:
				caller = append(append(caller, wasm.OpcodeI32Const), leb128.EncodeInt32(int32(7*k))...)
			case wasm.ValueTypeI64:
				caller = append(append(caller, wasm.OpcodeI64Const), leb128.EncodeInt64(int64(7*k))...)
			case wasm.ValueTypeF32:
				caller = binary.LittleEndian.AppendUint32(append(caller, wasm.OpcodeF32Const), math.Float32bits(float32(7*k)))
			default:
				caller = binary.LittleEndian.AppendUint64(append(caller, wasm.OpcodeF64Const), math.Float64bits(float64(7*k)))
			}
		}
	}
	caller = append(caller, wasm.OpcodeCall, 0, wasm.OpcodeLocalGet, byte(len(params)-1), wasm.OpcodeF64Add, wasm.OpcodeEnd)
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: params, Results: []wasm.ValueType{wasm.ValueTypeF64}}},
		FunctionSection: []wasm.Index{0, 0},
		CodeSection:     []wasm.Code{{Body: callee}, {Body: caller}},
		ExportSection: []wasm.Export{
			{Name: "callee", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "caller", Type: wasm.ExternTypeFunc, Index: 1},
		},
	}

	taken, _ := native.OnePassStats()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	now, _ := native.OnePassStats()
	require.Equal(t, int64(2), now-taken)

	// Param k is -3k-1, as its type has it, so that i32s are negative, and their upper halves matter.
	args, vals := make([]uint64, len(params)), make([]float64, len(params))
	for k, p := range params {
		v := float64(-3*k - 1)
		vals[k] = v
		switch p {
		case wasm.ValueTypeI32:
			args[k] = uint64(uint32(int32(v)))
		case wasm.ValueTypeI64:
			args[k] = uint64(int64(v))
		case wasm.ValueTypeF32:
			args[k] = uint64(math.Float32bits(float32(v)))
		default:
			args[k] = math.Float64bits(v)
		}
	}
	sum := func(vs []float64) float64 {
		s := 0.0
		for k, v := range vs {
			s += v * float64(k+1)
		}
		return s
	}
	res, err := mod.ExportedFunction("callee").Call(ctx, args...)
	require.NoError(t, err)
	require.Equal(t, sum(vals), math.Float64frombits(res[0]))

	passed := make([]float64, len(vals))
	for k, v := range vals {
		passed[k] = []float64{v, v + 1, float64(7 * k)}[k%3]
	}
	res, err = mod.ExportedFunction("caller").Call(ctx, args...)
	require.NoError(t, err)
	require.Equal(t, sum(passed)+vals[len(vals)-1], math.Float64frombits(res[0]))
}

// TestOnePassStackParamsInSlots calls with more params than there are registers for, every one the result
// of an instruction, as TinyGo's netip.AddrFrom16 takes its 16 bytes: they fill every temporary, so the
// deepest are spilled to slots, the first to go on the stack among them, and that one must get there with no
// temporary free and none left on the operand stack to spill.
func TestOnePassStackParamsInSlots(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	const n = 17
	i32 := wasm.ValueTypeI32
	params := make([]wasm.ValueType, n)
	for k := range params {
		params[k] = i32
	}
	// callee is the sum of its params, each times its place counting from one.
	var callee []byte
	for k := range n {
		callee = append(callee, wasm.OpcodeLocalGet, byte(k), wasm.OpcodeI32Const, byte(k+1), wasm.OpcodeI32Mul)
		if k > 0 {
			callee = append(callee, wasm.OpcodeI32Add)
		}
	}
	callee = append(callee, wasm.OpcodeEnd)
	// caller passes its param plus 56, then the 16 bytes at its param.
	caller := []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const, 56, wasm.OpcodeI32Add}
	for k := range n - 1 {
		caller = append(caller, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load8U, 0, byte(k))
	}
	caller = append(caller, wasm.OpcodeCall, 0, wasm.OpcodeEnd)
	bytes := make([]byte, n-1)
	for k := range bytes {
		bytes[k] = byte(3*k + 200)
	}
	m := &wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: params, Results: []wasm.ValueType{i32}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}},
		},
		FunctionSection: []wasm.Index{0, 1},
		MemorySection:   []wasm.Memory{{Min: 1}},
		CodeSection:     []wasm.Code{{Body: callee}, {Body: caller}},
		ExportSection:   []wasm.Export{{Name: "caller", Type: wasm.ExternTypeFunc, Index: 1}},
	}

	taken, _ := native.OnePassStats()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	now, _ := native.OnePassStats()
	require.Equal(t, int64(2), now-taken)
	require.True(t, mod.Memory().Write(100, bytes))

	want := uint32(100 + 56)
	for k, b := range bytes {
		want += uint32(k+2) * uint32(b)
	}
	res, err := mod.ExportedFunction("caller").Call(ctx, 100)
	require.NoError(t, err)
	require.Equal(t, uint64(want), res[0])
}

// TestOnePassFarSlots runs a function with more locals than a load's immediate offset reaches the slots
// of, as Zig's test runner has, and an access at an offset too far for one either.
func TestOnePassFarSlots(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	const locals, far, mid, zero = 5000, 4999, 4500, 4000
	get := func(i uint32) []byte { return append([]byte{wasm.OpcodeLocalGet}, leb128.EncodeUint32(i)...) }
	set := func(i uint32) []byte { return append([]byte{wasm.OpcodeLocalSet}, leb128.EncodeUint32(i)...) }
	memarg := append([]byte{3}, leb128.EncodeUint32(40000)...)
	var body []byte
	add := func(b ...[]byte) {
		for _, x := range b {
			body = append(body, x...)
		}
	}
	// far = 3x; mid = far+1; memory[zero+40000] = mid; the result is far + memory[zero+40000] + zero.
	add(get(0), []byte{wasm.OpcodeI64Const, 3, wasm.OpcodeI64Mul}, set(far))
	add(get(far), []byte{wasm.OpcodeI64Const, 1, wasm.OpcodeI64Add}, set(mid))
	add(get(zero), []byte{wasm.OpcodeI32WrapI64}, get(mid), []byte{wasm.OpcodeI64Store}, memarg)
	add(get(far), get(zero), []byte{wasm.OpcodeI32WrapI64, wasm.OpcodeI64Load}, memarg)
	add([]byte{wasm.OpcodeI64Add}, get(zero), []byte{wasm.OpcodeI64Add, wasm.OpcodeEnd})

	localTypes := make([]wasm.ValueType, locals-1)
	for i := range localTypes {
		localTypes[i] = wasm.ValueTypeI64
	}
	i64 := wasm.ValueTypeI64
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{i64}, Results: []wasm.ValueType{i64}}},
		FunctionSection: []wasm.Index{0},
		MemorySection:   []wasm.Memory{{Min: 1}},
		CodeSection:     []wasm.Code{{Body: body, LocalTypes: localTypes}},
		ExportSection:   []wasm.Export{{Name: "f", Type: wasm.ExternTypeFunc, Index: 0}},
	}

	taken, _ := native.OnePassStats()
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(m))
	require.NoError(t, err)
	now, _ := native.OnePassStats()
	require.Equal(t, int64(1), now-taken)

	for _, x := range []int64{1, -3, 1 << 40} {
		res, err := mod.ExportedFunction("f").Call(ctx, uint64(x))
		require.NoError(t, err)
		require.Equal(t, uint64(6*x+1), res[0], "x=%d", x)
	}
}

// TestOnePassZeroBeforeImmediate adds, subtracts and compares a constant zero and a constant the
// instruction takes as an immediate. arm64 holds the zero in the zero register, which is register 31, and
// register 31 before an immediate is the stack pointer.
func TestOnePassZeroBeforeImmediate(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i32, i64 := wasm.ValueTypeI32, wasm.ValueTypeI64
	for _, tc := range []struct {
		name   string
		result wasm.ValueType
		body   []byte
		want   uint64
	}{
		{"i64.add", i64, []byte{wasm.OpcodeI64Const, 0, wasm.OpcodeI64Const, 1, wasm.OpcodeI64Add}, 1},
		{"i32.sub", i32, []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 5, wasm.OpcodeI32Sub}, uint64(uint32(0xfffffffb))},
		{"i64.lt_u", i32, []byte{wasm.OpcodeI64Const, 0, wasm.OpcodeI64Const, 5, wasm.OpcodeI64LtU}, 1},
		{"i32.gt_s", i32, []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 5, wasm.OpcodeI32GtS}, 0},
		{"i32.lt_u if", i32, []byte{
			wasm.OpcodeI32Const, 0, wasm.OpcodeI32Const, 5, wasm.OpcodeI32LtU,
			wasm.OpcodeIf, byte(i32), wasm.OpcodeI32Const, 7, wasm.OpcodeElse, wasm.OpcodeI32Const, 9, wasm.OpcodeEnd,
		}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := binaryencoding.EncodeModule(&wasm.Module{
				TypeSection:     []wasm.FunctionType{{Results: []wasm.ValueType{tc.result}}},
				FunctionSection: []wasm.Index{0},
				CodeSection:     []wasm.Code{{Body: append(tc.body, wasm.OpcodeEnd)}},
				ExportSection:   []wasm.Export{{Name: "f", Type: wasm.ExternTypeFunc, Index: 0}},
			})
			ctx := context.Background()
			r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
			defer r.Close(ctx)
			mod, err := r.Instantiate(ctx, bin)
			require.NoError(t, err)
			res, err := mod.ExportedFunction("f").Call(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, res[0])
		})
	}
}

// TestOnePassImportedMemory runs one-pass code on a memory another module exports: its accesses, size and
// growth, and the memory growing under it, by memory.grow and by a call that grows it, so that its base
// and length are reloaded from the memory's instance.
func TestOnePassImportedMemory(t *testing.T) {
	restore, ok := native.SetTierUpForTest(1 << 40)
	if !ok {
		t.Skip("no one-pass compiler on this architecture")
	}
	defer restore()

	i32, i64 := wasm.ValueTypeI32, wasm.ValueTypeI64
	ctx := context.Background()
	r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler())
	defer r.Close(ctx)
	env, err := r.InstantiateWithConfig(ctx, binaryencoding.EncodeModule(&wasm.Module{
		MemorySection: []wasm.Memory{{Min: 1, Max: 4, IsMaxEncoded: true}},
		ExportSection: []wasm.Export{{Name: "memory", Type: wasm.ExternTypeMemory, Index: 0}},
	}), wazy.NewModuleConfig().WithName("env"))
	require.NoError(t, err)
	mem := env.Memory()
	_, err = r.NewHostModuleBuilder("host").NewFunctionBuilder().
		WithGoFunction(api.GoFunc(func(context.Context, []uint64) { mem.Grow(1) }), nil, nil).Export("grow").
		Instantiate(ctx)
	require.NoError(t, err)

	const pageEnd = 65536
	loadAfterGrowCall := []byte{
		wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeDrop, wasm.OpcodeCall, 0,
		wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeEnd,
	}
	before := func() int64 { taken, _ := native.OnePassStats(); return taken }()
	_, declinedBefore := native.OnePassStats()
	mod, err := r.Instantiate(ctx, binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: []wasm.ValueType{i32, i64}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i64}},
			{Results: []wasm.ValueType{i32}},
			{Params: []wasm.ValueType{i32}, Results: []wasm.ValueType{i32}},
			{},
			{Params: []wasm.ValueType{i32, i32}, Results: []wasm.ValueType{i64}},
		},
		ImportSection: []wasm.Import{
			{Module: "host", Name: "grow", Type: wasm.ExternTypeFunc, DescFunc: 4},
			{Module: "env", Name: "memory", Type: wasm.ExternTypeMemory, DescMem: &wasm.Memory{Min: 1, Max: 4, IsMaxEncoded: true}},
		},
		ImportFunctionCount: 1,
		ImportMemoryCount:   1,
		FunctionSection:     []wasm.Index{0, 1, 2, 3, 5},
		CodeSection: []wasm.Code{
			{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeI64Store, 3, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Load, 3, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeMemorySize, 0, wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeMemoryGrow, 0, wasm.OpcodeEnd}},
			{Body: loadAfterGrowCall},
		},
		ExportSection: []wasm.Export{
			{Name: "store", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "load", Type: wasm.ExternTypeFunc, Index: 2},
			{Name: "size", Type: wasm.ExternTypeFunc, Index: 3},
			{Name: "grow", Type: wasm.ExternTypeFunc, Index: 4},
			{Name: "loadAfterGrowCall", Type: wasm.ExternTypeFunc, Index: 5},
		},
	}))
	require.NoError(t, err)
	taken, declined := native.OnePassStats()
	require.Equal(t, int64(5), taken-before)
	require.Equal(t, declinedBefore, declined)

	call := func(name string, args ...uint64) (uint64, error) {
		res, err := mod.ExportedFunction(name).Call(ctx, args...)
		if err != nil || len(res) == 0 {
			return 0, err
		}
		return res[0], nil
	}
	oob := func(name string, args ...uint64) {
		_, err := call(name, args...)
		require.Error(t, err, "%s %v", name, args)
		require.Contains(t, err.Error(), "out of bounds memory access")
	}
	returns := func(name string, want uint64, args ...uint64) {
		got, err := call(name, args...)
		require.NoError(t, err, "%s %v", name, args)
		require.Equal(t, want, got, "%s %v", name, args)
	}

	_, err = call("store", 8, 0x1122334455667788)
	require.NoError(t, err)
	returns("load", 0x1122334455667788, 8)
	v, _ := mem.ReadUint64Le(8)
	require.Equal(t, uint64(0x1122334455667788), v)
	returns("size", 1)
	oob("load", pageEnd-4)

	returns("grow", 1, 1)
	returns("size", 2)
	_, err = call("store", pageEnd, 42)
	require.NoError(t, err)
	returns("load", 42, pageEnd)
	oob("load", 2*pageEnd-4)

	mem.Grow(1)
	returns("size", 3)
	returns("load", 0, 2*pageEnd)

	// The second load is past the end until the call grows the memory.
	returns("loadAfterGrowCall", 0, 8, 3*pageEnd+8)
	returns("size", 4)
	oob("loadAfterGrowCall", 0, 4*pageEnd)
}
