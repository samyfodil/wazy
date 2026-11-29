package amd64

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func Test_asImm32(t *testing.T) {
	v, ok := asImm32(0xffffffff, true)
	require.True(t, ok)
	require.Equal(t, uint32(0xffffffff), v)

	v, ok = asImm32(0xffffffff, false)
	require.False(t, ok)
	require.Equal(t, uint32(0), v)

	v, ok = asImm32(0x80000000, true)
	require.True(t, ok)
	require.Equal(t, uint32(0x80000000), v)

	v, ok = asImm32(0x80000000, false)
	require.False(t, ok)
	require.Equal(t, uint32(0), v)

	v, ok = asImm32(0xffffffff<<1, true)
	require.False(t, ok)
	require.Equal(t, uint32(0), v)
}

func TestMachine_getOperand_Reg(t *testing.T) {
	for _, tc := range []struct {
		name         string
		setup        func(*mockCompiler, ssa.Builder, *machine) backend.SSAValueDefinition
		exp          operand
		instructions []string
	}{
		{
			name: "block param",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				ctx.vRegMap[1234] = raxVReg
				return backend.SSAValueDefinition{V: 1234, Instr: nil}
			},
			exp: newOperandReg(raxVReg),
		},

		{
			name: "const instr",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				instr := builder.AllocateInstruction()
				instr.AsIconst32(0xf00000f)
				builder.InsertInstruction(instr)
				ctx.vRegCounter = 99
				return backend.SSAValueDefinition{Instr: instr}
			},
			exp:          newOperandReg(regalloc.VReg(100).SetRegType(regalloc.RegTypeInt)),
			instructions: []string{"movl $251658255, %r100d?"},
		},
		{
			name: "non const instr (single-return)",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				c := builder.AllocateInstruction()
				sig := &ssa.Signature{Results: []ssa.Type{ssa.TypeI64}}
				builder.DeclareSignature(sig)
				c.AsCall(ssa.FuncRef(0), sig, ssa.ValuesNil)
				builder.InsertInstruction(c)
				r := c.Return()
				ctx.vRegMap[r] = regalloc.VReg(50)
				return backend.SSAValueDefinition{V: r}
			},
			exp: newOperandReg(regalloc.VReg(50)),
		},
		{
			name: "non const instr (multi-return)",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				c := builder.AllocateInstruction()
				sig := &ssa.Signature{Results: []ssa.Type{ssa.TypeI64, ssa.TypeF64, ssa.TypeF64}}
				builder.DeclareSignature(sig)
				c.AsCall(ssa.FuncRef(0), sig, ssa.ValuesNil)
				builder.InsertInstruction(c)
				_, rs := c.Returns()
				ctx.vRegMap[rs[1]] = regalloc.VReg(50)
				return backend.SSAValueDefinition{V: rs[1]}
			},
			exp: newOperandReg(regalloc.VReg(50)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			def := tc.setup(ctx, b, m)
			actual := m.getOperand_Reg(def)
			require.Equal(t, tc.exp, actual)
			require.Equal(t, strings.Join(tc.instructions, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

func TestMachine_getOperand_Imm32_Reg(t *testing.T) {
	for _, tc := range []struct {
		name         string
		setup        func(*mockCompiler, ssa.Builder, *machine) backend.SSAValueDefinition
		exp          operand
		instructions []string
	}{
		{
			name: "block param falls back to getOperand_Reg",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				ctx.vRegMap[1234] = raxVReg
				return backend.SSAValueDefinition{V: 1234, Instr: nil}
			},
			exp: newOperandReg(raxVReg),
		},
		{
			name: "const imm 32",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				instr := builder.AllocateInstruction()
				instr.AsIconst32(0xf00000f)
				builder.InsertInstruction(instr)
				ctx.vRegCounter = 99
				ctx.currentGID = 0xff // const can be merged anytime, regardless of the group id.
				return backend.SSAValueDefinition{Instr: instr}
			},
			exp: newOperandImm32(0xf00000f),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			def := tc.setup(ctx, b, m)
			actual := m.getOperand_Imm32_Reg(def)
			require.Equal(t, tc.exp, actual)
			require.Equal(t, strings.Join(tc.instructions, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

func Test_machine_getOperand_Mem_Imm32_Reg(t *testing.T) {
	_, _, m := newSetupWithMockContext()
	defer func() {
		runtime.KeepAlive(m)
	}()
	newAmodeImmReg := m.newAmodeImmReg

	for _, tc := range []struct {
		name         string
		setup        func(*mockCompiler, ssa.Builder, *machine) backend.SSAValueDefinition
		exp          operand
		instructions []string
	}{
		{
			name: "block param falls back to getOperand_Imm32_Reg",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				ctx.vRegMap[1234] = raxVReg
				return backend.SSAValueDefinition{V: 1234, Instr: nil}
			},
			exp: newOperandReg(raxVReg),
		},
		{
			name: "amode with block param",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				blk := builder.CurrentBlock()
				ptr := blk.AddParam(builder, ssa.TypeI64)
				ctx.vRegMap[ptr] = raxVReg
				ctx.definitions[ptr] = backend.SSAValueDefinition{V: ptr}
				instr := builder.AllocateInstruction()
				instr.AsLoad(ptr, 123, ssa.TypeI64).Insert(builder)
				return backend.SSAValueDefinition{Instr: instr}
			},
			exp: newOperandMem(newAmodeImmReg(123, raxVReg)),
		},
		{
			name: "amode with iconst",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				iconst := builder.AllocateInstruction().AsIconst64(456).Insert(builder)
				instr := builder.AllocateInstruction()
				instr.AsLoad(iconst.Return(), 123, ssa.TypeI64).Insert(builder)
				ctx.definitions[iconst.Return()] = backend.SSAValueDefinition{Instr: iconst}
				return backend.SSAValueDefinition{Instr: instr}
			},
			instructions: []string{
				"movabsq $579, %r1?", // r1 := 123+456
			},
			exp: newOperandMem(newAmodeImmReg(0, regalloc.VReg(1).SetRegType(regalloc.RegTypeInt))),
		},
		{
			name: "amode with iconst and extend",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				iconst := builder.AllocateInstruction().AsIconst32(0xffffff).Insert(builder)
				uextend := builder.AllocateInstruction().AsUExtend(iconst.Return(), 32, 64).Insert(builder)

				instr := builder.AllocateInstruction()
				instr.AsLoad(uextend.Return(), 123, ssa.TypeI64).Insert(builder)

				ctx.definitions[uextend.Return()] = backend.SSAValueDefinition{Instr: uextend}
				ctx.definitions[iconst.Return()] = backend.SSAValueDefinition{Instr: iconst}

				return backend.SSAValueDefinition{Instr: instr}
			},
			instructions: []string{
				fmt.Sprintf("movabsq $%d, %%r1?", 0xffffff+123),
			},
			exp: newOperandMem(newAmodeImmReg(0, regalloc.VReg(1).SetRegType(regalloc.RegTypeInt))),
		},
		{
			name: "amode with iconst and extend",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				iconst := builder.AllocateInstruction().AsIconst32(456).Insert(builder)
				uextend := builder.AllocateInstruction().AsUExtend(iconst.Return(), 32, 64).Insert(builder)

				instr := builder.AllocateInstruction()
				instr.AsLoad(uextend.Return(), 123, ssa.TypeI64).Insert(builder)

				ctx.definitions[uextend.Return()] = backend.SSAValueDefinition{Instr: uextend}
				ctx.definitions[iconst.Return()] = backend.SSAValueDefinition{Instr: iconst}

				return backend.SSAValueDefinition{Instr: instr}
			},
			instructions: []string{
				fmt.Sprintf("movabsq $%d, %%r1?", 456+123),
			},
			exp: newOperandMem(newAmodeImmReg(0, regalloc.VReg(1).SetRegType(regalloc.RegTypeInt))),
		},
		{
			name: "amode with iconst and add",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				p := builder.CurrentBlock().AddParam(builder, ssa.TypeI64)
				iconst := builder.AllocateInstruction().AsIconst64(456).Insert(builder)
				iadd := builder.AllocateInstruction().AsIadd(iconst.Return(), p).Insert(builder)

				instr := builder.AllocateInstruction()
				instr.AsLoad(iadd.Return(), 789, ssa.TypeI64).Insert(builder)

				ctx.vRegMap[p] = raxVReg
				ctx.definitions[p] = backend.SSAValueDefinition{V: p}
				ctx.definitions[iconst.Return()] = backend.SSAValueDefinition{Instr: iconst}
				ctx.definitions[iadd.Return()] = backend.SSAValueDefinition{Instr: iadd}

				return backend.SSAValueDefinition{Instr: instr}
			},
			exp: newOperandMem(newAmodeImmReg(456+789, raxVReg)),
		},
		{
			name: "amode with iconst, block param and add",
			setup: func(ctx *mockCompiler, builder ssa.Builder, m *machine) backend.SSAValueDefinition {
				iconst1 := builder.AllocateInstruction().AsIconst64(456).Insert(builder)
				iconst2 := builder.AllocateInstruction().AsIconst64(123).Insert(builder)
				iadd := builder.AllocateInstruction().AsIadd(iconst1.Return(), iconst2.Return()).Insert(builder)

				instr := builder.AllocateInstruction()
				instr.AsLoad(iadd.Return(), 789, ssa.TypeI64).Insert(builder)

				ctx.definitions[iconst1.Return()] = backend.SSAValueDefinition{Instr: iconst1}
				ctx.definitions[iconst2.Return()] = backend.SSAValueDefinition{Instr: iconst2}
				ctx.definitions[iadd.Return()] = backend.SSAValueDefinition{Instr: iadd}

				return backend.SSAValueDefinition{Instr: instr}
			},
			instructions: []string{
				fmt.Sprintf("movabsq $%d, %%r1?", 123+456+789),
			},
			exp: newOperandMem(newAmodeImmReg(0, regalloc.VReg(1).SetRegType(regalloc.RegTypeInt))),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			def := tc.setup(ctx, b, m)
			actual := m.getOperand_Mem_Imm32_Reg(def)
			if tc.exp.kind == operandKindMem {
				require.Equal(t, tc.exp.addressMode(), actual.addressMode())
			} else {
				require.Equal(t, tc.exp, actual)
			}
			require.Equal(t, strings.Join(tc.instructions, "\n"), formatEmittedInstructionsInCurrentBlock(m))
		})
	}
}

func TestMachine_lowerExitWithCode(t *testing.T) {
	_, _, m := newSetupWithMockContext()
	m.nextLabel = 1
	m.lowerExitWithCode(r15VReg, nativeapi.ExitCodeUnreachable)
	m.insert(m.allocateInstr().asUD2())
	m.FlushPendingInstructions()
	m.rootInstr = m.perBlockHead
	require.Equal(t, `
	mov.q %rsp, 56(%r15)
	mov.q %rbp, 640(%r15)
	movl $3, %ebp
	mov.l %rbp, (%r15)
L1:
	lea L1, %rbp
	mov.q %rbp, 48(%r15)
	exit_sequence %r15
L2:
	ud2
`, m.Format())
}

// A trap whose source offset is tracked branches to an island of its own, so that its address maps back
// to it; the others share one per exit code.
func TestMachine_lowerExitIfTrueWithCodeShared(t *testing.T) {
	ctx, b, m := newSetupWithMockContext()
	m.nextLabel = 1
	p := b.CurrentBlock().AddParam(b, ssa.TypeI32)
	ctx.vRegMap[p] = raxVReg
	for _, src := range []ssa.SourceOffset{10, 20, ssa.SourceOffsetUnknown, ssa.SourceOffsetUnknown} {
		m.lowerExitIfTrueWithCodeShared(p, nativeapi.ExitCodeUnreachable, src)
	}
	m.FlushPendingInstructions()
	m.rootInstr = m.perBlockHead
	require.Equal(t, `
	testl %eax, %eax
	jnz L1
	testl %eax, %eax
	jnz L2
	testl %eax, %eax
	jnz L3
	testl %eax, %eax
	jnz L3
`, m.Format())
	require.Equal(t, []trapIsland{
		{code: nativeapi.ExitCodeUnreachable, l: 1, src: 10},
		{code: nativeapi.ExitCodeUnreachable, l: 2, src: 20},
		{code: nativeapi.ExitCodeUnreachable, l: 3, src: ssa.SourceOffsetUnknown},
	}, m.trapIslands)
}

// A yield, keeping 32 bytes below the frame, leaves a function that makes no call
// a leaf, whose stack check can go; in one with the reserved context slot, it
// reloads the execution context from there.
func TestMachine_lowerYield(t *testing.T) {
	ctx, b, m := newSetupWithMockContext()
	p := b.CurrentBlock().AddParam(b, ssa.TypeI64)
	ctx.vRegMap[p] = raxVReg
	m.insert(m.allocateNop()) // as a block opens with its label
	m.lowerYield(b.AllocateInstruction().AsYield(p).Insert(b))
	m.FlushPendingInstructions()
	m.rootInstr = m.perBlockHead
	require.Equal(t, `
	yield *88(%rax)
`, m.Format())
	require.Equal(t, int64(0), m.maxRequiredStackSizeForCalls)
	require.True(t, m.canSkipStackBoundsCheck())

	m.reloadYieldContexts()
	require.Equal(t, `
	movq (%rsp), %r1?
	yield *88(%r1?)
`, m.Format())
}

func Test_machine_lowerAluRmiROp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typ      ssa.Type
		op       aluRmiROpcode
		konst    bool // y is a constant rather than a second block param.
		konstVal uint64
		exp      string
	}{
		{
			name: "i64 add reg+reg is one LEA",
			typ:  ssa.TypeI64, op: aluRmiROpcodeAdd,
			exp: `
	lea (%rax,%rcx,1), %rdx
`,
		},
		{
			name: "i64 add reg+imm is one LEA",
			typ:  ssa.TypeI64, op: aluRmiROpcodeAdd, konst: true, konstVal: 5,
			exp: `
	lea 5(%rax), %rdx
`,
		},
		{
			name: "i32 add reg+reg is one LEA",
			typ:  ssa.TypeI32, op: aluRmiROpcodeAdd,
			exp: `
	lea (%rax,%rcx,1), %edx
`,
		},
		{
			// The sign bit of an i32 immediate is allowed here (unlike the i64 case): the
			// disp32 sign-extends to 64 bits, but truncating the result back to 32 undoes it.
			name: "i32 add reg+negative imm is one LEA",
			typ:  ssa.TypeI32, op: aluRmiROpcodeAdd, konst: true, konstVal: 0xffffffff,
			exp: `
	lea -1(%rax), %edx
`,
		},
		{
			name: "i64 sub keeps the copy-in/copy-out form",
			typ:  ssa.TypeI64, op: aluRmiROpcodeSub,
			exp: `
	movq %rax, %r1?
	sub %rcx, %r1?
	movq %r1?, %rdx
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			x := b.CurrentBlock().AddParam(b, tc.typ)
			ctx.vRegMap[x] = raxVReg
			ctx.typeOf[raxVReg.ID()] = tc.typ

			var y ssa.Value
			if tc.konst {
				c := b.AllocateInstruction()
				if tc.typ == ssa.TypeI32 {
					c.AsIconst32(uint32(tc.konstVal))
				} else {
					c.AsIconst64(tc.konstVal)
				}
				b.InsertInstruction(c)
				y = c.Return()
				ctx.definitions[y] = backend.SSAValueDefinition{Instr: c}
			} else {
				y = b.CurrentBlock().AddParam(b, tc.typ)
			}
			ctx.vRegMap[y] = rcxVReg
			ctx.vRegMap[0] = rdxVReg // The result.

			instr := &ssa.Instruction{}
			if tc.op == aluRmiROpcodeAdd {
				instr.AsIadd(x, y)
			} else {
				instr.AsIsub(x, y)
			}
			m.lowerAluRmiROp(instr, tc.op)
			m.FlushPendingInstructions()
			m.rootInstr = m.perBlockHead
			require.Equal(t, tc.exp, m.Format())
		})
	}
}

func Test_machine_lowerClz(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*mockCompiler, ssa.Builder, *machine) backend.SSAValueDefinition
		cpuFlags platform.CpuFeatureFlags
		typ      ssa.Type
		exp      string
	}{
		{
			name:     "no extra flags (64)",
			cpuFlags: 0,
			typ:      ssa.TypeI64,
			exp: `
	testq %rax, %rax
	jnz L1
	movabsq $64, %r1?
	jmp L2
L1:
	bsrq %rax, %r1?
	xor $63, %r1?
L2:
	movq %r1?, %rcx
`,
		},
		{
			name:     "ABM (64)",
			cpuFlags: platform.CpuFeatureAmd64ABM,
			typ:      ssa.TypeI64,
			exp: `
	lzcntq %rax, %rcx
`,
		},
		{
			name:     "no extra flags (32)",
			cpuFlags: 0,
			typ:      ssa.TypeI32,
			exp: `
	testl %eax, %eax
	jnz L1
	movl $32, %r1d?
	jmp L2
L1:
	bsrl %eax, %r1d?
	xor $31, %r1d?
L2:
	movq %r1?, %rcx
`,
		},
		{
			name:     "ABM (32)",
			cpuFlags: platform.CpuFeatureAmd64ABM,
			typ:      ssa.TypeI32,
			exp: `
	lzcntl %eax, %ecx
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			m.nextLabel = 1
			p := b.CurrentBlock().AddParam(b, tc.typ)
			m.cpuFeatures = tc.cpuFlags

			ctx.vRegMap[p] = raxVReg
			ctx.definitions[p] = backend.SSAValueDefinition{V: p}
			ctx.vRegMap[0] = rcxVReg
			instr := &ssa.Instruction{}
			instr.AsClz(p)
			m.lowerClz(instr)
			m.FlushPendingInstructions()
			m.rootInstr = m.perBlockHead
			require.Equal(t, tc.exp, m.Format())
		})
	}
}

func TestMachine_lowerCtz(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*mockCompiler, ssa.Builder, *machine) backend.SSAValueDefinition
		cpuFlags platform.CpuFeatureFlags
		typ      ssa.Type
		exp      string
	}{
		{
			name:     "no extra flags (64)",
			cpuFlags: 0,
			typ:      ssa.TypeI64,
			exp: `
	testq %rax, %rax
	jnz L1
	movabsq $64, %r1?
	jmp L2
L1:
	bsfq %rax, %r1?
L2:
	movq %r1?, %rcx
`,
		},
		{
			name:     "ABM (64)",
			cpuFlags: platform.CpuFeatureAmd64BMI1,
			typ:      ssa.TypeI64,
			exp: `
	tzcntq %rax, %rcx
`,
		},
		{
			name:     "no extra flags (32)",
			cpuFlags: 0,
			typ:      ssa.TypeI32,
			exp: `
	testl %eax, %eax
	jnz L1
	movl $32, %r1d?
	jmp L2
L1:
	bsfl %eax, %r1d?
L2:
	movq %r1?, %rcx
`,
		},
		{
			name:     "ABM (32)",
			cpuFlags: platform.CpuFeatureAmd64BMI1,
			typ:      ssa.TypeI32,
			exp: `
	tzcntl %eax, %ecx
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			m.nextLabel = 1
			p := b.CurrentBlock().AddParam(b, tc.typ)
			m.cpuFeatures = tc.cpuFlags

			ctx.vRegMap[p] = raxVReg
			ctx.definitions[p] = backend.SSAValueDefinition{V: p}
			ctx.vRegMap[0] = rcxVReg
			instr := &ssa.Instruction{}
			instr.AsCtz(p)
			m.lowerCtz(instr)
			m.FlushPendingInstructions()
			m.rootInstr = m.perBlockHead
			require.Equal(t, tc.exp, m.Format())
		})
	}
}

// A branch on an add of a constant right before it takes the flag the add sets; one with anything in
// between, or an add that is not of a constant that fits, tests the sum as usual.
func Test_machine_lowerAddConstToFlag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		typ     ssa.Type
		konst   uint64
		noConst bool
		apart   bool
		exp     string
	}{
		{
			name: "i32 countdown", typ: ssa.TypeI32, konst: 0xffffffff,
			exp: `
	movq %rax, %r1?
	add $-1, %r1d?
	movq %r1?, %rdx
`,
		},
		{
			name: "i64", typ: ssa.TypeI64, konst: 2,
			exp: `
	movq %rax, %r1?
	add $2, %r1?
	movq %r1?, %rdx
`,
		},
		{name: "i64 constant too wide", typ: ssa.TypeI64, konst: 1 << 40},
		{name: "not a constant", typ: ssa.TypeI32, noConst: true},
		{name: "not right before the branch", typ: ssa.TypeI32, konst: 1, apart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, b, m := newSetupWithMockContext()
			x := b.CurrentBlock().AddParam(b, tc.typ)
			ctx.vRegMap[x] = raxVReg
			ctx.typeOf[raxVReg.ID()] = tc.typ
			var y ssa.Value
			if tc.noConst {
				y = b.CurrentBlock().AddParam(b, tc.typ)
			} else {
				c := b.AllocateInstruction()
				if tc.typ == ssa.TypeI32 {
					c.AsIconst32(uint32(tc.konst))
				} else {
					c.AsIconst64(tc.konst)
				}
				b.InsertInstruction(c)
				y = c.Return()
				ctx.definitions[y] = backend.SSAValueDefinition{Instr: c}
			}
			ctx.vRegMap[y] = rcxVReg
			add := b.AllocateInstruction().AsIadd(x, y)
			b.InsertInstruction(add)
			sum := add.Return()
			ctx.vRegMap[sum] = rdxVReg
			ctx.definitions[sum] = backend.SSAValueDefinition{Instr: add}
			if tc.apart {
				b.InsertInstruction(b.AllocateInstruction().AsIconst32(0))
			}
			br := b.AllocateInstruction()
			br.AsBrz(sum, ssa.ValuesNil, b.AllocateBasicBlock())
			b.InsertInstruction(br)

			ok := m.lowerAddConstToFlag(ctx.definitions[sum], br)
			require.Equal(t, tc.exp != "", ok)
			require.Equal(t, ok, add.Lowered())
			if ok {
				m.FlushPendingInstructions()
				m.rootInstr = m.perBlockHead
				require.Equal(t, tc.exp, m.Format())
			}
		})
	}
}

func TestMachine_threadJump(t *testing.T) {
	_, b, m := newSetupWithMockContext()
	block := func(l label, body ...*instruction) {
		pos := m.labelPositionPool.GetOrAllocate(int(l))
		pos.sb = b.AllocateBasicBlock()
		pos.begin = m.allocateInstr().asNop0WithLabel(l)
		cur := pos.begin
		for _, i := range body {
			cur = linkInstr(cur, i)
		}
		pos.end = cur
	}
	jmp := func(l label) *instruction { return m.allocateInstr().asJmp(newOperandLabel(l)) }
	block(1, jmp(2))
	block(2, jmp(3))
	block(3, m.allocateInstr().asRet())
	block(4, jmp(4))
	block(5, m.allocateInstr().asJmp(newOperandReg(raxVReg)))
	block(6)
	for l := label(10); l < 15; l++ {
		block(l, jmp(l+1))
	}
	block(15, m.allocateInstr().asRet())
	m.labelPositionPool.GetOrAllocate(20)

	for _, tc := range []struct{ from, to label }{
		{1, 3}, {2, 3}, {3, 3}, {4, 4}, {5, 5}, {6, 6}, {10, 14}, {20, 20}, {30, 30}, {labelReturn, labelReturn},
	} {
		require.Equal(t, tc.to, m.threadJump(tc.from), tc.from)
	}
}
