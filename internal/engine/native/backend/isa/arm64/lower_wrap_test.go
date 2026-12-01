package arm64

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// wrapParams returns an i64 parameter in v1, an i32 one in v2, an i64 one in v3, and the wrap of the first in
// v4, read by refs instructions.
func wrapParams(ctx *mockCompiler, b ssa.Builder, refs uint32) (wrap *ssa.Instruction, y32, y64 ssa.Value) {
	blk := b.CurrentBlock()
	x := blk.AddParam(b, ssa.TypeI64)
	y32, y64 = blk.AddParam(b, ssa.TypeI32), blk.AddParam(b, ssa.TypeI64)
	for i, v := range []ssa.Value{x, y32, y64} {
		ctx.vRegMap[v] = intToVReg(i + 1)
		ctx.definitions[v] = backend.SSAValueDefinition{V: v}
	}
	wrap = b.AllocateInstruction().AsIreduce(x, ssa.TypeI32).Insert(b)
	ctx.vRegMap[wrap.Return()] = intToVReg(4)
	ctx.definitions[wrap.Return()] = backend.SSAValueDefinition{Instr: wrap, V: wrap.Return(), RefCount: refs}
	return wrap, y32, y64
}

func TestMachine_wrapReadAsW(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refs    uint32
		lower   func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, y64 ssa.Value)
		exp     string
		lowered bool
	}{
		{
			name: "add", refs: 1, exp: "add w6?, w1?, w2?", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerSubOrAdd(insertResult(ctx, b, b.AllocateInstruction().AsIadd(wrap, y32)), true)
			},
		},
		{
			name: "add of a wrap read elsewhere", refs: 2, exp: "add w6?, w4?, w2?",
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerSubOrAdd(insertResult(ctx, b, b.AllocateInstruction().AsIadd(wrap, y32)), true)
			},
		},
		{
			name: "subtracted", refs: 1, exp: "sub w6?, w2?, w1?", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerSubOrAdd(insertResult(ctx, b, b.AllocateInstruction().AsIsub(y32, wrap)), false)
			},
		},
		{
			name: "and", refs: 1, exp: "and w6?, w2?, w1?", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerBitwiseAluOp(insertResult(ctx, b, b.AllocateInstruction().AsBand(y32, wrap)), aluOpAnd, false)
			},
		},
		{
			name: "shifted", refs: 1, exp: "lsl w6?, w1?, w2?", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerShifts(insertResult(ctx, b, b.AllocateInstruction().AsIshl(wrap, y32)), extModeNone, aluOpLsl)
			},
		},
		{
			name: "shift amount", refs: 1, exp: "lsl w6?, w2?, w1?", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerShifts(insertResult(ctx, b, b.AllocateInstruction().AsIshl(y32, wrap)), extModeNone, aluOpLsl)
			},
		},
		{
			name: "compared", refs: 1, exp: "subs wzr, w2?, w1?\ncset x6?, lo", lowered: true,
			lower: func(m *machine, b ssa.Builder, ctx *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerIcmp(insertResult(ctx, b, b.AllocateInstruction().AsIcmp(y32, wrap, ssa.IntegerCmpCondUnsignedLessThan)))
			},
		},
		{
			name: "flags of a 32-bit comparison", refs: 1, exp: "subs wzr, w1?, w2?", lowered: true,
			lower: func(m *machine, _ ssa.Builder, _ *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerIcmpToFlag(wrap, y32, false)
			},
		},
		{
			// The comparison is 64 bits wide, and the wrap's zero upper half is what the extension reads.
			name: "flags of a 64-bit comparison", refs: 1, exp: "uxtw x6?, w4?\nsubs xzr, x6?, x3?",
			lower: func(m *machine, _ ssa.Builder, _ *mockCompiler, wrap, _, y64 ssa.Value) {
				m.lowerIcmpToFlag(wrap, y64, false)
			},
		},
		{
			name: "flags against a register holding the wrap", refs: 1, exp: "subs wzr, w2?, w9?",
			lower: func(m *machine, _ ssa.Builder, _ *mockCompiler, wrap, y32, _ ssa.Value) {
				m.lowerIcmpToFlagWith(y32, wrap, false, intToVReg(9))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			ctx.vRegCounter = 5
			wrap, y32, y64 := wrapParams(ctx, b, tc.refs)
			tc.lower(m, b, ctx, wrap.Return(), y32, y64)
			require.Equal(t, tc.exp, formatEmittedInstructionsInCurrentBlock(m))
			require.Equal(t, tc.lowered, wrap.Lowered())
		})
	}

	t.Run("wrap of a constant", func(t *testing.T) {
		ctx, b, m := newSetupWithMockContext()
		ctx.vRegCounter = 5
		_, y32, _ := wrapParams(ctx, b, 1)
		k := b.AllocateInstruction().AsIconst64(7).Insert(b)
		ctx.definitions[k.Return()] = backend.SSAValueDefinition{Instr: k, V: k.Return()}
		wrap := b.AllocateInstruction().AsIreduce(k.Return(), ssa.TypeI32).Insert(b)
		ctx.vRegMap[wrap.Return()] = intToVReg(8)
		ctx.definitions[wrap.Return()] = backend.SSAValueDefinition{Instr: wrap, V: wrap.Return(), RefCount: 1}
		m.lowerSubOrAdd(insertResult(ctx, b, b.AllocateInstruction().AsIadd(wrap.Return(), y32)), true)
		require.Equal(t, "add w6?, w8?, w2?", formatEmittedInstructionsInCurrentBlock(m))
		require.False(t, wrap.Lowered())
	})
}

// insertResult inserts instr, its result in the next virtual register.
func insertResult(ctx *mockCompiler, b ssa.Builder, instr *ssa.Instruction) *ssa.Instruction {
	b.InsertInstruction(instr)
	ctx.vRegMap[instr.Return()] = ctx.AllocateVReg(instr.Return().Type())
	return instr
}

func TestMachine_lowerWrapOfAddOrSub(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sub    bool
		k      *uint64
		refs   uint32
		to     ssa.Type
		exp    string
		folded bool
	}{
		{name: "add", refs: 1, to: ssa.TypeI32, exp: "add w6?, w1?, w2?", folded: true},
		{name: "sub", sub: true, refs: 1, to: ssa.TypeI32, exp: "sub w6?, w1?, w2?", folded: true},
		{name: "add of an immediate", k: u64(16), refs: 1, to: ssa.TypeI32, exp: "add w6?, w1?, #0x10", folded: true},
		{name: "add of a negative immediate", k: u64(^uint64(15)), refs: 1, to: ssa.TypeI32, exp: "sub w6?, w1?, #0x10", folded: true},
		{name: "sub of a negative immediate", sub: true, k: u64(^uint64(15)), refs: 1, to: ssa.TypeI32, exp: "add w6?, w1?, #0x10", folded: true},
		{name: "add of a constant whose low half is an immediate", k: u64(1<<32 | 16), refs: 1, to: ssa.TypeI32, exp: "add w6?, w1?, #0x10", folded: true},
		{name: "add of a constant that is no immediate", k: u64(0x12345), refs: 1, to: ssa.TypeI32, exp: "movz x7?, #0x2345, lsl 0\nmovk x7?, #0x1, lsl 16\nadd w6?, w1?, w7?", folded: true},
		{name: "add read elsewhere", refs: 2, to: ssa.TypeI32, exp: "mov w6?, w5?"},
		{name: "reduce to i64", refs: 1, to: ssa.TypeI64, exp: "mov x6?, x5?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			blk := b.CurrentBlock()
			x, y := blk.AddParam(b, ssa.TypeI64), blk.AddParam(b, ssa.TypeI64)
			ctx.vRegMap[x], ctx.vRegMap[y] = intToVReg(1), intToVReg(2)
			ctx.definitions[x], ctx.definitions[y] = backend.SSAValueDefinition{V: x}, backend.SSAValueDefinition{V: y}
			if tc.k != nil {
				k := b.AllocateInstruction().AsIconst64(*tc.k).Insert(b)
				ctx.definitions[k.Return()] = backend.SSAValueDefinition{Instr: k, V: k.Return()}
				y = k.Return()
			}
			op := b.AllocateInstruction()
			if tc.sub {
				op.AsIsub(x, y)
			} else {
				op.AsIadd(x, y)
			}
			b.InsertInstruction(op)
			ctx.vRegMap[op.Return()] = intToVReg(5)
			ctx.definitions[op.Return()] = backend.SSAValueDefinition{Instr: op, V: op.Return(), RefCount: tc.refs}
			wrap := b.AllocateInstruction().AsIreduce(op.Return(), tc.to).Insert(b)
			ctx.vRegMap[wrap.Return()] = intToVReg(6)
			ctx.vRegCounter = 6

			m.LowerInstr(wrap)
			require.Equal(t, tc.exp, formatEmittedInstructionsInCurrentBlock(m))
			require.Equal(t, tc.folded, op.Lowered())
		})
	}
}

func u64(v uint64) *uint64 { return &v }
