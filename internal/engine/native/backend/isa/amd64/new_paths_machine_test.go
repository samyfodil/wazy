package amd64

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// asBnot initializes instr as `v = Bnot x`.
//
// The SSA layer has no AsBnot constructor because nothing in the wasm frontend
// emits OpcodeBnot today, and the fields of ssa.Instruction are unexported, so a
// test outside that package cannot set the opcode directly. AsExtLoad is the one
// exported initializer that takes the opcode as a parameter, and it writes
// exactly the two fields the Bnot lowering reads: the opcode and the argument
// (i.v, returned by Arg()). Its offset argument lands in a field Bnot ignores.
func asBnot(instr *ssa.Instruction, x ssa.Value) {
	instr.AsExtLoad(ssa.OpcodeBnot, x, 0, x.Type() == ssa.TypeI64)
}

// TestMachine_LowerInstr_Bnot covers the OpcodeBnot lowering: NOT is expressed as
// XOR against an all-ones immediate, because the `not` instruction kind is not
// wired into the register allocator's def/use tables.
//
// The expected sequence follows from the lowering's three steps: copy the operand
// into a temp (copyTo always moves the full 64 bits), XOR it with $-1 at the
// operand's own width, then copy the temp to the destination. The operand width
// is what makes the middle instruction print as a 32- or 64-bit register.
func TestMachine_LowerInstr_Bnot(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  ssa.Type
		exp  []string
	}{
		{
			name: "i64",
			typ:  ssa.TypeI64,
			exp: []string{
				"movq %rax, %r100?",
				"xor $-1, %r100?",
				"movq %r100?, %rcx",
			},
		},
		{
			// The 32-bit XOR is enough for an i32: writing a 32-bit register
			// zeroes bits 63:32, and the backend keeps i32 values zero-extended.
			name: "i32",
			typ:  ssa.TypeI32,
			exp: []string{
				"movq %rax, %r100?",
				"xor $-1, %r100d?",
				"movq %r100?, %rcx",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			ctx.vRegCounter = 99

			x := b.CurrentBlock().AddParam(b, tc.typ)
			ctx.vRegMap[x] = raxVReg
			ctx.definitions[x] = backend.SSAValueDefinition{V: x}
			ctx.typeOf[raxVReg.ID()] = tc.typ
			// An instruction that was not inserted into a block has no return
			// value assigned, so its Return() is ssa.ValueInvalid.
			ctx.vRegMap[ssa.ValueInvalid] = rcxVReg

			instr := b.AllocateInstruction()
			asBnot(instr, x)
			m.LowerInstr(instr)

			require.Equal(t, strings.Join(tc.exp, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

// TestMachine_lowerBnot_nonInteger pins the guard that rejects a Bnot on a
// non-integer type: without it the lowering would emit an integer XOR against a
// vector or float register.
func TestMachine_lowerBnot_nonInteger(t *testing.T) {
	ctx, b, m := newSetupWithMockContext()

	x := b.CurrentBlock().AddParam(b, ssa.TypeF64)
	ctx.vRegMap[x] = xmm0VReg
	ctx.definitions[x] = backend.SSAValueDefinition{V: x}

	instr := b.AllocateInstruction()
	asBnot(instr, x)

	err := require.CapturePanic(func() { m.LowerInstr(instr) })
	require.EqualError(t, err, "BUG: Bnot on a non-integer type")
}

// TestMachine_LowerInstr_IcmpImm covers the OpcodeIcmpImm lowering and, above
// all, its immediate-range handling.
//
// x64 CMP takes at most a 32-bit immediate and sign-extends it to the operand
// size (Intel SDM Vol.2A, CMP: "81 /7 id CMP r/m64, imm32" — imm32 is sign
// extended to 64 bits). So the immediate form is only usable when the value
// survives that sign extension. For a 32-bit compare every 32-bit pattern does;
// for a 64-bit compare only values in [0, 2^31) do, and everything else has to
// be materialized into a register first. Getting this wrong is silent: `cmpq
// $0x80000000, %rax` would compare against -2147483648.
func TestMachine_LowerInstr_IcmpImm(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  ssa.Type
		imm  uint64
		cond ssa.IntegerCmpCond
		exp  []string
	}{
		{
			name: "i32/eq/0",
			typ:  ssa.TypeI32,
			imm:  0,
			cond: ssa.IntegerCmpCondEqual,
			exp: []string{
				"cmpl $0, %eax",
				"setz %r100?",
				"movzx.bq %r100?, %rcx",
			},
		},
		{
			// 0xffffffff is a valid 32-bit compare immediate: it is the whole
			// operand, no sign extension is involved at this width.
			name: "i32/signed lt/-1",
			typ:  ssa.TypeI32,
			imm:  0xffffffff,
			cond: ssa.IntegerCmpCondSignedLessThan,
			exp: []string{
				"cmpl $-1, %eax",
				"setl %r100?",
				"movzx.bq %r100?, %rcx",
			},
		},
		{
			// The largest immediate a 64-bit CMP can carry: 2^31-1 sign-extends
			// to itself.
			name: "i64/signed lt/2^31-1",
			typ:  ssa.TypeI64,
			imm:  0x7fffffff,
			cond: ssa.IntegerCmpCondSignedLessThan,
			exp: []string{
				"cmpq $2147483647, %rax",
				"setl %r100?",
				"movzx.bq %r100?, %rcx",
			},
		},
		{
			// One past that: 2^31 does not survive sign extension, so it must be
			// materialized. This is the case an imm32 would silently corrupt.
			name: "i64/unsigned lt/2^31",
			typ:  ssa.TypeI64,
			imm:  0x80000000,
			cond: ssa.IntegerCmpCondUnsignedLessThan,
			exp: []string{
				"movabsq $2147483648, %r100?",
				"cmpq %r100?, %rax",
				"setb %r101?",
				"movzx.bq %r101?, %rcx",
			},
		},
		{
			// Wider than 32 bits: no imm32 encoding exists at all.
			name: "i64/ne/2^32",
			typ:  ssa.TypeI64,
			imm:  0x100000000,
			cond: ssa.IntegerCmpCondNotEqual,
			exp: []string{
				"movabsq $4294967296, %r100?",
				"cmpq %r100?, %rax",
				"setnz %r101?",
				"movzx.bq %r101?, %rcx",
			},
		},
		{
			// All ones: the 64-bit CMP sign-extends imm32 0xffffffff to -1.
			name: "i64/eq/all ones",
			typ:  ssa.TypeI64,
			imm:  ^uint64(0),
			cond: ssa.IntegerCmpCondEqual,
			exp: []string{
				"cmpq $-1, %rax",
				"setz %r100?",
				"movzx.bq %r100?, %rcx",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			ctx.vRegCounter = 99

			x := b.CurrentBlock().AddParam(b, tc.typ)
			ctx.vRegMap[x] = raxVReg
			ctx.definitions[x] = backend.SSAValueDefinition{V: x}
			ctx.vRegMap[ssa.ValueInvalid] = rcxVReg

			instr := b.AllocateInstruction()
			instr.AsIcmpImm(x, tc.imm, tc.cond)
			m.LowerInstr(instr)

			require.Equal(t, strings.Join(tc.exp, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

// TestMachine_LowerInstr_Ireduce covers the Ireduce lowering, including the
// newly added i64 destination.
//
// Narrowing to i32 is a 32-bit move, which zeroes the upper half and so drops it
// as Ireduce requires. Narrowing to i64 keeps every bit, so it degenerates into a
// 64-bit move — and because the source operand may have been folded into a
// memory operand, that move has a register form and a load form.
func TestMachine_LowerInstr_Ireduce(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns the value to reduce.
		setup   func(*mockCompiler, ssa.Builder, *machine) ssa.Value
		dstType ssa.Type
		exp     []string
	}{
		{
			name: "i64 to i32",
			setup: func(ctx *mockCompiler, b ssa.Builder, m *machine) ssa.Value {
				x := b.CurrentBlock().AddParam(b, ssa.TypeI64)
				ctx.vRegMap[x] = raxVReg
				ctx.definitions[x] = backend.SSAValueDefinition{V: x}
				return x
			},
			dstType: ssa.TypeI32,
			exp:     []string{"movzx.lq %rax, %rcx"},
		},
		{
			name: "i64 to i64 (register)",
			setup: func(ctx *mockCompiler, b ssa.Builder, m *machine) ssa.Value {
				x := b.CurrentBlock().AddParam(b, ssa.TypeI64)
				ctx.vRegMap[x] = raxVReg
				ctx.definitions[x] = backend.SSAValueDefinition{V: x}
				return x
			},
			dstType: ssa.TypeI64,
			exp:     []string{"movq %rax, %rcx"},
		},
		{
			// getOperand_Mem_Reg folds a single-use load into a memory operand,
			// which the i64 arm has to load from rather than move between
			// registers.
			name: "i64 to i64 (folded load)",
			setup: func(ctx *mockCompiler, b ssa.Builder, m *machine) ssa.Value {
				ptr := b.CurrentBlock().AddParam(b, ssa.TypeI64)
				ctx.vRegMap[ptr] = raxVReg
				ctx.definitions[ptr] = backend.SSAValueDefinition{V: ptr}

				load := b.AllocateInstruction().AsLoad(ptr, 123, ssa.TypeI64).Insert(b)
				x := load.Return()
				ctx.definitions[x] = backend.SSAValueDefinition{V: x, Instr: load}
				return x
			},
			dstType: ssa.TypeI64,
			exp:     []string{"movq 123(%rax), %rcx"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			ctx.vRegCounter = 99

			x := tc.setup(ctx, b, m)
			instr := b.AllocateInstruction().AsIreduce(x, tc.dstType).Insert(b)
			ctx.vRegMap[instr.Return()] = rcxVReg

			m.LowerInstr(instr)

			require.Equal(t, strings.Join(tc.exp, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

// The Ireduce lowering's guards against a widening or non-integer reduce are no
// longer reachable from this package: AsIreduce rejects both at construction, and
// the fields it sets are unexported, so there is no way to hand LowerInstr a
// malformed one. They stay as defence in depth; TestAsIreduce in the ssa package
// covers the rejection that now happens first.

// TestInstruction_encode_bnotAndIcmpImm pins the machine code behind the two
// lowerings above, which the Format()-level tests cannot see.
//
// Both lowerings lean on x64 sign-extending a short immediate to the operand
// size, and both would be silently wrong if the encoder picked a different form.
// Every expected byte string below was taken from the Intel SDM encoding of the
// instruction and cross-checked against GNU as (`as` + `objdump -d`).
func TestInstruction_encode_bnotAndIcmpImm(t *testing.T) {
	for _, tc := range []struct {
		setup      func(*instruction)
		want       string
		wantFormat string
	}{
		{
			// Bnot, 64-bit: XOR r/m64, imm8 = REX.W + 83 /6 ib, the imm8 0xff
			// sign-extended to 0xffff_ffff_ffff_ffff.
			// REX.W=48, 83, ModRM mod=11 reg=/6 rm=rcx(001) -> f1, ib=ff.
			setup:      func(i *instruction) { i.asAluRmiR(aluRmiROpcodeXor, newOperandImm32(0xffffffff), rcxVReg, true) },
			wantFormat: "xor $-1, %rcx",
			want:       "4883f1ff",
		},
		{
			// Bnot, 32-bit: XOR r/m32, imm8 = 83 /6 ib, imm8 sign-extended to
			// 0xffffffff. No REX byte is needed for %ecx.
			setup:      func(i *instruction) { i.asAluRmiR(aluRmiROpcodeXor, newOperandImm32(0xffffffff), rcxVReg, false) },
			wantFormat: "xor $-1, %ecx",
			want:       "83f1ff",
		},
		{
			// Same with an extended register, to pin REX.B: REX.W|REX.B=49 /
			// REX.B=41, then 83 /6 with rm=r15(111) -> f7.
			setup:      func(i *instruction) { i.asAluRmiR(aluRmiROpcodeXor, newOperandImm32(0xffffffff), r15VReg, true) },
			wantFormat: "xor $-1, %r15",
			want:       "4983f7ff",
		},
		{
			setup:      func(i *instruction) { i.asAluRmiR(aluRmiROpcodeXor, newOperandImm32(0xffffffff), r15VReg, false) },
			wantFormat: "xor $-1, %r15d",
			want:       "4183f7ff",
		},
		{
			// IcmpImm, immediate that fits: CMP r/m64, imm8 = REX.W + 83 /7 ib.
			// The imm8 0xff is sign-extended to -1 across the full 64 bits,
			// which is what makes the immediate form usable here at all.
			setup:      func(i *instruction) { i.asCmpRmiR(true, newOperandImm32(0xffffffff), rdiVReg, true) },
			wantFormat: "cmpq $-1, %rdi",
			want:       "4883ffff",
		},
		{
			setup:      func(i *instruction) { i.asCmpRmiR(true, newOperandImm32(0xffffffff), rdiVReg, false) },
			wantFormat: "cmpl $-1, %edi",
			want:       "83ffff",
		},
		{
			// The largest immediate the 64-bit compare can carry:
			// CMP r/m64, imm32 = REX.W + 81 /7 id, id little-endian 7fffffff.
			setup:      func(i *instruction) { i.asCmpRmiR(true, newOperandImm32(0x7fffffff), rdiVReg, true) },
			wantFormat: "cmpq $2147483647, %rdi",
			want:       "4881ffffffff7f",
		},
		{
			setup:      func(i *instruction) { i.asCmpRmiR(true, newOperandImm32(0x7fffffff), rdiVReg, false) },
			wantFormat: "cmpl $2147483647, %edi",
			want:       "81ffffffff7f",
		},
	} {
		tc := tc
		t.Run(tc.wantFormat, func(t *testing.T) {
			i := &instruction{}
			tc.setup(i)

			require.Equal(t, tc.wantFormat, i.String())

			mc := &mockCompiler{}
			m := &machine{c: mc}
			i.encode(m.c)
			require.Equal(t, tc.want, hex.EncodeToString(mc.buf))
		})
	}
}

// TestMachine_LowerInstr_exitIfTrueWithCode_sourceOffset is the amd64 half of
// the arm64 test of the same name: sharing one exit sequence per trap kind
// costs the per-site trap address a DWARF stack trace maps back to source, so a
// site carrying a source offset keeps its sequence inline. The finalize goldens
// cannot cover this, being built without source offsets.
func TestMachine_LowerInstr_exitIfTrueWithCode_sourceOffset(t *testing.T) {
	lower := func(t *testing.T, offset ssa.SourceOffset) *machine {
		t.Helper()
		ctx, b, m := newSetupWithMockContext()
		m.maxSSABlockID, m.nextLabel = 1, 1
		ctx.vRegCounter = 10
		ctx.typeOf[raxVReg.ID()] = ssa.TypeI64

		blk := b.CurrentBlock()
		execCtx := blk.AddParam(b, ssa.TypeI64)
		c := blk.AddParam(b, ssa.TypeI32)
		ctx.vRegMap[execCtx], ctx.vRegMap[c] = raxVReg, rcxVReg
		ctx.definitions[execCtx] = backend.SSAValueDefinition{V: execCtx}
		ctx.definitions[c] = backend.SSAValueDefinition{V: c}

		b.SetCurrentSourceOffset(offset)
		instr := b.AllocateInstruction()
		instr.AsExitIfTrueWithCode(execCtx, c, nativeapi.ExitCodeUnreachable)
		b.InsertInstruction(instr)
		require.Equal(t, offset, instr.SourceOffset())

		m.LowerInstr(instr)
		return m
	}

	t.Run("no source offset shares an island", func(t *testing.T) {
		m := lower(t, ssa.SourceOffset(-1))
		require.Equal(t, 1, len(m.trapIslands))
		require.False(t, strings.Contains(formatEmittedInstructionsInCurrentBlock(m), "exit_sequence"))
	})

	t.Run("source offset gets an island of its own", func(t *testing.T) {
		m := lower(t, ssa.SourceOffset(0x1234))
		require.Equal(t, 1, len(m.trapIslands))
		require.Equal(t, ssa.SourceOffset(0x1234), m.trapIslands[0].src)
		require.False(t, strings.Contains(formatEmittedInstructionsInCurrentBlock(m), "exit_sequence"))
	})
}

// TestMachine_LowerInstr_Icmp_cmpMemImm covers a single-use load compared with a constant, which
// compares in memory, and the comparisons that must not.
func TestMachine_LowerInstr_Icmp_cmpMemImm(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    ssa.Opcode
		typ   ssa.Type
		imm   uint64
		cond  ssa.IntegerCmpCond
		twice bool
		exp   string
	}{
		{name: "byte eq", op: ssa.OpcodeUload8, typ: ssa.TypeI32, imm: 114, cond: ssa.IntegerCmpCondEqual, exp: "cmpb $114, 8(%rax)\nsetz %r100?"},
		{name: "byte unsigned gt", op: ssa.OpcodeUload8, typ: ssa.TypeI64, imm: 200, cond: ssa.IntegerCmpCondUnsignedGreaterThan, exp: "cmpb $200, 8(%rax)\nsetnbe %r100?"},
		{name: "byte signed lt", op: ssa.OpcodeUload8, typ: ssa.TypeI32, imm: 5, cond: ssa.IntegerCmpCondSignedLessThan, exp: "cmpl $5, %edx\nsetl %r100?"},
		{name: "byte against 256", op: ssa.OpcodeUload8, typ: ssa.TypeI32, imm: 256, cond: ssa.IntegerCmpCondEqual, exp: "cmpl $256, %edx\nsetz %r100?"},
		{name: "i32 signed lt", op: ssa.OpcodeLoad, typ: ssa.TypeI32, imm: 0xffffffff, cond: ssa.IntegerCmpCondSignedLessThan, exp: "cmpl $-1, 8(%rax)\nsetl %r100?"},
		{name: "i64 eq", op: ssa.OpcodeLoad, typ: ssa.TypeI64, imm: 7, cond: ssa.IntegerCmpCondEqual, exp: "cmpq $7, 8(%rax)\nsetz %r100?"},
		{name: "i64 against 2^31", op: ssa.OpcodeLoad, typ: ssa.TypeI64, imm: 1 << 31, cond: ssa.IntegerCmpCondEqual, exp: "movabsq $2147483648, %r100?\ncmpq %r100?, %rdx\nsetz %r101?"},
		{name: "load read twice", op: ssa.OpcodeLoad, typ: ssa.TypeI32, imm: 7, cond: ssa.IntegerCmpCondEqual, twice: true, exp: "cmpl $7, %edx\nsetz %r100?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			ctx.vRegCounter = 99

			ptr := b.CurrentBlock().AddParam(b, ssa.TypeI64)
			ctx.vRegMap[ptr] = raxVReg
			ctx.definitions[ptr] = backend.SSAValueDefinition{V: ptr}

			load := b.AllocateInstruction()
			if tc.op == ssa.OpcodeLoad {
				load.AsLoad(ptr, 8, tc.typ)
			} else {
				load.AsExtLoad(tc.op, ptr, 8, tc.typ == ssa.TypeI64)
			}
			load.Insert(b)
			x := load.Return()
			ctx.vRegMap[x] = rdxVReg
			def := backend.SSAValueDefinition{V: x, Instr: load}
			if tc.twice {
				def.RefCount = 2
			}
			ctx.definitions[x] = def

			k := b.AllocateInstruction()
			if tc.typ == ssa.TypeI32 {
				k.AsIconst32(uint32(tc.imm))
			} else {
				k.AsIconst64(tc.imm)
			}
			k.Insert(b)
			y := k.Return()
			ctx.definitions[y] = backend.SSAValueDefinition{V: y, Instr: k}

			icmp := b.AllocateInstruction().AsIcmp(x, y, tc.cond).Insert(b)
			ctx.vRegMap[icmp.Return()] = rcxVReg
			m.LowerInstr(icmp)

			got := strings.Split(formatEmittedInstructionsInCurrentBlock(m), "\n")
			require.Equal(t, tc.exp, strings.Join(got[:len(got)-1], "\n"))
		})
	}
}

// TestMachine_LowerInstr_exitWithCode has a trap that is not conditional branch to the island a conditional
// one of its code shares, in place of an exit sequence of its own, and to an island of its own where its
// place in the source is tracked, which the island then stands for. A function with no island yet that
// does not pin the execution context exits in place, as its first island would cost it a frame slot.
func TestMachine_LowerInstr_exitWithCode(t *testing.T) {
	// lower lowers three unconditional traps, after a conditional one if conditional, and returns the
	// exit sequences and the branches they lowered to.
	lower := func(t *testing.T, offset ssa.SourceOffset, conditional, pinned bool) (*machine, int, string) {
		t.Helper()
		ctx, b, m := newSetupWithMockContext()
		m.maxSSABlockID, m.nextLabel = 1, 1
		ctx.vRegCounter = 10
		ctx.typeOf[raxVReg.ID()] = ssa.TypeI64

		blk := b.CurrentBlock()
		execCtx := blk.AddParam(b, ssa.TypeI64)
		c := blk.AddParam(b, ssa.TypeI32)
		ctx.vRegMap[execCtx], ctx.vRegMap[c] = raxVReg, rcxVReg
		ctx.definitions[execCtx] = backend.SSAValueDefinition{V: execCtx}
		ctx.definitions[c] = backend.SSAValueDefinition{V: c}

		m.ctxPinned = pinned
		if conditional {
			b.SetCurrentSourceOffset(ssa.SourceOffsetUnknown)
			cond := b.AllocateInstruction()
			cond.AsExitIfTrueWithCode(execCtx, c, nativeapi.ExitCodeUnreachable)
			b.InsertInstruction(cond)
			m.LowerInstr(cond)
		}
		for _, code := range []nativeapi.ExitCode{nativeapi.ExitCodeUnreachable, nativeapi.ExitCodeMemoryOutOfBounds, nativeapi.ExitCodeUnreachable} {
			b.SetCurrentSourceOffset(offset)
			instr := b.AllocateInstruction()
			instr.AsExitWithCode(execCtx, code)
			b.InsertInstruction(instr)
			require.Equal(t, offset, instr.SourceOffset())
			m.LowerInstr(instr)
		}
		emitted := formatEmittedInstructionsInCurrentBlock(m)
		var jumps []string
		for _, line := range strings.Split(emitted, "\n") {
			if strings.HasPrefix(line, "jmp L") {
				jumps = append(jumps, line)
			}
		}
		slices.Sort(jumps)
		return m, strings.Count(emitted, "exit_sequence"), strings.Join(jumps, ", ")
	}

	t.Run("no source offset shares its code's island", func(t *testing.T) {
		m, exits, jumps := lower(t, ssa.SourceOffsetUnknown, true, false)
		require.Equal(t, []trapIsland{
			{code: nativeapi.ExitCodeUnreachable, l: 1, src: ssa.SourceOffsetUnknown},
			{code: nativeapi.ExitCodeMemoryOutOfBounds, l: 2, src: ssa.SourceOffsetUnknown},
		}, m.trapIslands)
		require.Zero(t, exits)
		require.Equal(t, "jmp L1, jmp L1, jmp L2", jumps)
	})

	t.Run("no island yet exits in place", func(t *testing.T) {
		m, exits, jumps := lower(t, ssa.SourceOffsetUnknown, false, false)
		require.Zero(t, len(m.trapIslands))
		require.Equal(t, 3, exits)
		require.Equal(t, "", jumps)
	})

	t.Run("pinned context takes the first island", func(t *testing.T) {
		m, exits, jumps := lower(t, ssa.SourceOffsetUnknown, false, true)
		require.Equal(t, []trapIsland{
			{code: nativeapi.ExitCodeUnreachable, l: 1, src: ssa.SourceOffsetUnknown},
			{code: nativeapi.ExitCodeMemoryOutOfBounds, l: 2, src: ssa.SourceOffsetUnknown},
		}, m.trapIslands)
		require.Zero(t, exits)
		require.Equal(t, "jmp L1, jmp L1, jmp L2", jumps)
	})

	t.Run("source offset gets an island of its own", func(t *testing.T) {
		m, exits, jumps := lower(t, ssa.SourceOffset(0x1234), true, false)
		require.Zero(t, exits)
		require.Equal(t, []trapIsland{
			{code: nativeapi.ExitCodeUnreachable, l: 1, src: ssa.SourceOffsetUnknown},
			{code: nativeapi.ExitCodeUnreachable, l: 2, src: 0x1234},
			{code: nativeapi.ExitCodeMemoryOutOfBounds, l: 3, src: 0x1234},
			{code: nativeapi.ExitCodeUnreachable, l: 4, src: 0x1234},
		}, m.trapIslands)
		require.Equal(t, "jmp L2, jmp L3, jmp L4", jumps)
	})
}
