package backend_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/experimental"
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/isa/amd64"
	"github.com/samyfodil/wazy/internal/engine/native/backend/isa/arm64"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/engine/native/testcases"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

func TestMain(m *testing.M) {
	if !platform.CompilerSupports(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads) {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func newMachine() backend.Machine {
	switch runtime.GOARCH {
	case "arm64":
		return arm64.NewBackend()
	case "amd64":
		return amd64.NewBackend()
	default:
		panic("unsupported architecture")
	}
}

func TestE2E(t *testing.T) {
	const verbose = false

	type testCase struct {
		name                                   string
		m                                      *wasm.Module
		targetIndex                            uint32
		afterLoweringARM64, afterFinalizeARM64 string
		afterLoweringAMD64, afterFinalizeAMD64 string
	}

	for _, tc := range []testCase{
		{
			name: "empty", m: testcases.Empty.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "selects", m: testcases.Selects.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	subs xzr, x4, x5
	csel w0, w2, w3, eq
	subs wzr, w3, wzr
	csel x1, x4, x5, ne
	fcmp d2, d3
	fcsel s8, s0, s1, gt
	fcmp s0, s1
	fcsel d1, d2, d3, ne
	mov v0.16b, v8.16b
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "consts", m: testcases.Constants.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	movz x134?, #0x4050, lsl 48
	fmov d133?, x134?
	mov v1.16b, v133?.16b
	movz w135?, #0x4200, lsl 16
	fmov s132?, w135?
	mov v0.16b, v132?.16b
	orr x131?, xzr, #0x2
	mov x1, x131?
	orr w130?, wzr, #0x1
	mov x0, x130?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	movz x8, #0x4050, lsl 48
	fmov d1, x8
	movz w8, #0x4200, lsl 16
	fmov s0, w8
	orr x1, xzr, #0x2
	orr w0, wzr, #0x1
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "add sub params return", m: testcases.AddSubParamsReturn.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	add w132?, w130?, w131?
	sub w133?, w132?, w130?
	mov x0, x133?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	add w8, w2, w3
	sub w0, w8, w2
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "locals params", m: testcases.LocalsParams.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov v131?.16b, v0.16b
	mov v132?.16b, v1.16b
	add x133?, x130?, x130?
	sub x134?, x133?, x130?
	fadd s135?, s131?, s131?
	fsub s136?, s135?, s131?
	fmul s137?, s136?, s131?
	fdiv s138?, s137?, s131?
	fmax s139?, s138?, s131?
	fmin s140?, s139?, s131?
	fadd d141?, d132?, d132?
	fsub d142?, d141?, d132?
	fmul d143?, d142?, d132?
	fdiv d144?, d143?, d132?
	fmax d145?, d144?, d132?
	fmin d146?, d145?, d132?
	mov v1.16b, v146?.16b
	mov v0.16b, v140?.16b
	mov x0, x134?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	add x8, x2, x2
	sub x0, x8, x2
	fadd s8, s0, s0
	fsub s8, s8, s0
	fmul s8, s8, s0
	fdiv s8, s8, s0
	fmax s8, s8, s0
	fmin s0, s8, s0
	fadd d8, d1, d1
	fsub d8, d8, d1
	fmul d8, d8, d1
	fdiv d8, d8, d1
	fmax d8, d8, d1
	fmin d1, d8, d1
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "local_param_return", m: testcases.LocalParamReturn.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, xzr
	mov x1, x131?
	mov x0, x130?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x0, x2
	mov x1, xzr
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "swap_param_and_return", m: testcases.SwapParamAndReturn.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	mov x1, x130?
	mov x0, x131?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x1, x2
	mov x0, x3
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "swap_params_and_return", m: testcases.SwapParamsAndReturn.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	mov x1, x130?
	mov x0, x131?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x1, x2
	mov x0, x3
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "block_br", m: testcases.BlockBr.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
L1 (SSA Block: blk1):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
L1 (SSA Block: blk1):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "block_br_if", m: testcases.BlockBrIf.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	mov x131?, xzr
	cbnz w131?, L1
L2 (SSA Block: blk2):
	movz x132?, #0x3, lsl 0
	str w132?, [x128?]
	mov x133?, sp
	str x133?, [x128?, #0x38]
	adr x134?, #0x0
	str x134?, [x128?, #0x30]
	exit_sequence x128?
L1 (SSA Block: blk1):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x8, xzr
	cbnz w8, #0x34 (L1)
L2 (SSA Block: blk2):
	movz x8, #0x3, lsl 0
	str w8, [x22]
	mov x8, sp
	str x8, [x22, #0x38]
	adr x8, #0x0
	str x8, [x22, #0x30]
	exit_sequence x22
L1 (SSA Block: blk1):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "loop_counted", m: testcases.LoopCounted.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	load_const_block_arg x8, 0x0
	mov x8, xzr
L1 (SSA Block: blk1):
	ands wzr, w8, #0xfff
	b.eq #0x40, (L8)
L9:
L4 (SSA Block: blk4):
	add w8, w8, #0x1
	orr w9, wzr, #0x1
	cbnz w9, #-0x10 (L1)
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L6 (SSA Block: blk6):
	b #-0x20 (L1)
L5 (SSA Block: blk5):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L3 (SSA Block: blk3):
	yield x22
	b #-0x40 (L1)
L8:
	ldr x27, [x21]
	tbnz x27, #63, #-0x18 (L3)
	b #-0x44 (L9)
`,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	xor %rax, %rax
L1 (SSA Block: blk1):
	testl $4095, %eax
	jz L8
L9:
L4 (SSA Block: blk4):
	lea 1(%rax), %eax
	movl $1, %ecx
	testl %ecx, %ecx
	jnz L1
	movq %rbp, %rsp
	popq %rbp
	ret
L6 (SSA Block: blk6):
	jmp L1
L5 (SSA Block: blk5):
	movq %rbp, %rsp
	popq %rbp
	ret
L3 (SSA Block: blk3):
	yield *88(%r15)
	jmp L1
L8:
	testb $0x80, 7(%r13)
	jnz L3
	jmp L9
`,
		},
		{
			name: "loop_bounded", m: testcases.LoopBounded.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x30 (L6)
L7 (SSA Block: blk7):
	load_const_block_arg x8, 0x0
	mov x8, xzr
L1 (SSA Block: blk1):
L4 (SSA Block: blk4):
	add w8, w8, #0x1
	subs wzr, w8, #0x64
	b.lo #-0x8, (L1)
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L8 (SSA Block: blk8):
	b #-0x18 (L1)
L5 (SSA Block: blk5):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L6 (SSA Block: blk6):
	yield x22
	load_const_block_arg x8, 0x0
	mov x8, xzr
	b #-0x3c (L1)
`,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	testb $0x80, 7(%r13)
	jnz L6
L7 (SSA Block: blk7):
	xor %rax, %rax
L1 (SSA Block: blk1):
L4 (SSA Block: blk4):
	lea 1(%rax), %eax
	cmpl $100, %eax
	jb L1
	movq %rbp, %rsp
	popq %rbp
	ret
L8 (SSA Block: blk8):
	jmp L1
L5 (SSA Block: blk5):
	movq %rbp, %rsp
	popq %rbp
	ret
L6 (SSA Block: blk6):
	yield *88(%r15)
	xor %rax, %rax
	jmp L1
`,
		},
		{
			// Euclid's algorithm, two steps an iteration: the second division wants its dividend in rax,
			// where its divisor, the first's remainder, is; that moves to a free register, not the stack.
			name: "gcd", m: testcases.SingleFunctionModule(
				wasm.FunctionType{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}, ParamNumInUint64: 2, ResultNumInUint64: 1},
				[]byte{
					wasm.OpcodeBlock, 0x40,
					wasm.OpcodeLoop, 0x40,
					wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Eqz, wasm.OpcodeBrIf, 1,
					wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32RemU, wasm.OpcodeLocalSet, 0,
					wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Eqz,
					wasm.OpcodeIf, 0x40, wasm.OpcodeLocalGet, 1, wasm.OpcodeLocalSet, 0, wasm.OpcodeBr, 2, wasm.OpcodeEnd,
					wasm.OpcodeLocalGet, 1, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32RemU, wasm.OpcodeLocalSet, 1,
					wasm.OpcodeBr, 0,
					wasm.OpcodeEnd,
					wasm.OpcodeEnd,
					wasm.OpcodeLocalGet, 0,
					wasm.OpcodeEnd,
				}, nil),
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	mov x0, x2
	ldr x8, [x21]
	tbnz x8, #63, #0x80 (L12)
L13 (SSA Block: blk13):
	load_const_block_arg x8, 0x751
	movz w8, #0x751, lsl 0
L2 (SSA Block: blk2):
	sub w8, w8, #0x1
	cbz w8, #0x4c L10
L5 (SSA Block: blk5):
	cbz w3, #0x3c L14
L6 (SSA Block: blk6):
	udiv w9, w0, w3
	cbz w3, #0x80 L17
	msub w9, w9, w3, w0
	cbnz w9, #0x14 (L8)
L7 (SSA Block: blk7):
	mov x0, x3
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L8 (SSA Block: blk8):
L9 (SSA Block: blk9):
	udiv w10, w3, w9
	cbz w9, #0x60 L17
	msub w10, w10, w9, w3
	mov x3, x10
	mov x0, x9
	b #-0x40 (L2)
L14 (SSA Block: blk14):
L1 (SSA Block: blk1):
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L10 (SSA Block: blk10):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L11)
L15 (SSA Block: blk15):
	load_const_block_arg x8, 0x751
	movz w8, #0x751, lsl 0
	b #-0x5c (L2)
L11 (SSA Block: blk11):
	yield x22
	load_const_block_arg x8, 0x751
	movz w8, #0x751, lsl 0
	b #-0x74 (L2)
L12 (SSA Block: blk12):
	yield x22
	load_const_block_arg x8, 0x751
	movz w8, #0x751, lsl 0
	b #-0x8c (L2)
L17:
	movz x17, #0xa, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
`,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	pushq %rdx
	sub $16, %rsp
	mov.q %r15, (%rsp)
	movl %ecx, %eax
	testb $0x80, 7(%r13)
	jnz L12
L13 (SSA Block: blk13):
	movl $1873, %ecx
L2 (SSA Block: blk2):
	add $-1, %ecx
	jz L10
L5 (SSA Block: blk5):
	cmpl $0, %edi
	jz L14
L6 (SSA Block: blk6):
	defineUninitializedReg %rdx
	defineUninitializedReg %rbx
	testl %edi, %edi
	jz L17
	xor %rdx, %rdx
	cmpl $1, %edi
	jz L18
	divl %edi
L18:
	movq %rdx, %rax
	cmpl $0, %eax
	jnz L8
L7 (SSA Block: blk7):
	movl %edi, %eax
	add $16, %rsp
	popq %rdx
	movq %rbp, %rsp
	popq %rbp
	ret
L8 (SSA Block: blk8):
L9 (SSA Block: blk9):
	movq %rax, %rbx
	movq %rdi, %rax
	defineUninitializedReg %rdx
	defineUninitializedReg %rsi
	testl %ebx, %ebx
	jz L17
	xor %rdx, %rdx
	cmpl $1, %ebx
	jz L19
	divl %ebx
L19:
	movq %rdx, %rdi
	movl %ebx, %eax
	jmp L2
L14 (SSA Block: blk14):
L1 (SSA Block: blk1):
	add $16, %rsp
	popq %rdx
	movq %rbp, %rsp
	popq %rbp
	ret
L10 (SSA Block: blk10):
	testb $0x80, 7(%r13)
	jnz L11
L15 (SSA Block: blk15):
	movl $1873, %ecx
	jmp L2
L11 (SSA Block: blk11):
	movq (%rsp), %rcx
	yield *88(%rcx)
	movl $1873, %ecx
	jmp L2
L12 (SSA Block: blk12):
	movq (%rsp), %rcx
	yield *88(%rcx)
	movl $1873, %ecx
	jmp L2
L17:
	mov.q %rsp, 56(%r15)
	mov.q %rbp, 640(%r15)
	movl $10, %ebp
	mov.l %rbp, (%r15)
L20:
	lea L20, %rbp
	mov.q %rbp, 48(%r15)
	exit_sequence %r15
`,
		},
		{
			name: "loop_count_down", m: testcases.LoopCountDown.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x34 (L7)
L8 (SSA Block: blk8):
L2 (SSA Block: blk2):
	ands wzr, w2, #0xfff
	b.eq #0x40, (L10)
L11:
L5 (SSA Block: blk5):
L6 (SSA Block: blk6):
	sub w2, w2, #0x1
	b #-0xc (L2)
L1 (SSA Block: blk1):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L4 (SSA Block: blk4):
	yield x22
	b #-0x2c (L2)
L7 (SSA Block: blk7):
	yield x22
	b #-0x40 (L2)
L10:
	ldr x27, [x21]
	tbnz x27, #63, #-0x2c (L4)
	cbz w2, #-0x3c L1
	b #-0x48 (L11)
`,
			// The loop's test for zero moved into the island (L8), after the
			// preemption check: the masked test sees every zero.
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	testb $0x80, 7(%r13)
	jnz L7
L8 (SSA Block: blk8):
L2 (SSA Block: blk2):
	testl $4095, %ecx
	jz L10
L11:
L5 (SSA Block: blk5):
L6 (SSA Block: blk6):
	lea -1(%rcx), %ecx
	jmp L2
L1 (SSA Block: blk1):
	movq %rbp, %rsp
	popq %rbp
	ret
L4 (SSA Block: blk4):
	yield *88(%r15)
	jmp L2
L7 (SSA Block: blk7):
	yield *88(%r15)
	jmp L2
L10:
	testb $0x80, 7(%r13)
	jnz L4
	cmpl $0, %ecx
	jz L1
	jmp L11
`,
		},
		{
			name: "loop_br", m: testcases.LoopBr.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	ldr x137?, [x21]
	tbnz x137?, #63, L7
L8 (SSA Block: blk8):
	load_const_block_arg x132?, 0x4001
L1 (SSA Block: blk1):
	sub w134?, w132?, #0x1
	cbz w134?, (L5)
L4 (SSA Block: blk4):
	mov x132?, x134?
	b L1
L5 (SSA Block: blk5):
	ldr x138?, [x21]
	tbnz x138?, #63, L6
L9 (SSA Block: blk9):
	load_const_block_arg x132?, 0x4001
	b L1
L6 (SSA Block: blk6):
	yield x128?
	load_const_block_arg x132?, 0x4001
	b L1
L7 (SSA Block: blk7):
	yield x128?
	load_const_block_arg x132?, 0x4001
	b L1
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x38 (L7)
L8 (SSA Block: blk8):
	load_const_block_arg x8, 0x4001
	movz w8, #0x4001, lsl 0
L1 (SSA Block: blk1):
	sub w8, w8, #0x1
	cbnz w8, #-0x4 (L1)
L4 (SSA Block: blk4):
L5 (SSA Block: blk5):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L6)
L9 (SSA Block: blk9):
	load_const_block_arg x8, 0x4001
	movz w8, #0x4001, lsl 0
	b #-0x14 (L1)
L6 (SSA Block: blk6):
	yield x22
	load_const_block_arg x8, 0x4001
	movz w8, #0x4001, lsl 0
	b #-0x2c (L1)
L7 (SSA Block: blk7):
	yield x22
	load_const_block_arg x8, 0x4001
	movz w8, #0x4001, lsl 0
	b #-0x44 (L1)
`,
		},
		{
			name: "loop_with_param_results", m: testcases.LoopBrWithParamResults.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	mov x130?, x2
	ldr x140?, [x21]
	tbnz x140?, #63, L8
L9 (SSA Block: blk9):
	load_const_block_arg x134?, 0x2493
L1 (SSA Block: blk1):
	sub w136?, w134?, #0x1
	cbz w136?, (L6)
L4 (SSA Block: blk4):
	orr w141?, wzr, #0x1
	cbnz w141?, L10
	b L5
L10 (SSA Block: blk10):
	mov x134?, x136?
	b L1
L5 (SSA Block: blk5):
	mov x0, x130?
	ret
L6 (SSA Block: blk6):
	ldr x142?, [x21]
	tbnz x142?, #63, L7
L11 (SSA Block: blk11):
	load_const_block_arg x134?, 0x2493
	b L1
L7 (SSA Block: blk7):
	yield x128?
	load_const_block_arg x134?, 0x2493
	b L1
L8 (SSA Block: blk8):
	yield x128?
	load_const_block_arg x134?, 0x2493
	b L1
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x0, x2
	ldr x8, [x21]
	tbnz x8, #63, #0x5c (L8)
L9 (SSA Block: blk9):
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
L1 (SSA Block: blk1):
	sub w8, w8, #0x1
	cbz w8, #0x28 L6
L4 (SSA Block: blk4):
	orr w9, wzr, #0x1
	cbnz w9, #-0xc (L1)
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L10 (SSA Block: blk10):
	b #-0x1c (L1)
L5 (SSA Block: blk5):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L6 (SSA Block: blk6):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L7)
L11 (SSA Block: blk11):
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x38 (L1)
L7 (SSA Block: blk7):
	yield x22
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x50 (L1)
L8 (SSA Block: blk8):
	yield x22
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x68 (L1)
`,
		},
		{
			name: "loop_br_if", m: testcases.LoopBrIf.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	ldr x138?, [x21]
	tbnz x138?, #63, L8
L9 (SSA Block: blk9):
	load_const_block_arg x132?, 0x2493
L1 (SSA Block: blk1):
	sub w134?, w132?, #0x1
	cbz w134?, (L6)
L4 (SSA Block: blk4):
	orr w139?, wzr, #0x1
	cbnz w139?, L10
	b L5
L10 (SSA Block: blk10):
	mov x132?, x134?
	b L1
L5 (SSA Block: blk5):
	ret
L6 (SSA Block: blk6):
	ldr x140?, [x21]
	tbnz x140?, #63, L7
L11 (SSA Block: blk11):
	load_const_block_arg x132?, 0x2493
	b L1
L7 (SSA Block: blk7):
	yield x128?
	load_const_block_arg x132?, 0x2493
	b L1
L8 (SSA Block: blk8):
	yield x128?
	load_const_block_arg x132?, 0x2493
	b L1
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x5c (L8)
L9 (SSA Block: blk9):
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
L1 (SSA Block: blk1):
	sub w8, w8, #0x1
	cbz w8, #0x28 L6
L4 (SSA Block: blk4):
	orr w9, wzr, #0x1
	cbnz w9, #-0xc (L1)
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L10 (SSA Block: blk10):
	b #-0x1c (L1)
L5 (SSA Block: blk5):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L6 (SSA Block: blk6):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L7)
L11 (SSA Block: blk11):
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x38 (L1)
L7 (SSA Block: blk7):
	yield x22
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x50 (L1)
L8 (SSA Block: blk8):
	yield x22
	load_const_block_arg x8, 0x2493
	movz w8, #0x2493, lsl 0
	b #-0x68 (L1)
`,
		},
		{
			name: "block_block_br", m: testcases.BlockBlockBr.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
L1 (SSA Block: blk1):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
L1 (SSA Block: blk1):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "if_without_else", m: testcases.IfWithoutElse.Module,
			// Note: The block of "b L4" seems redundant, but it is needed when we need to insert return value preparations.
			// So we cannot have the general optimization on this kind of redundant branch elimination before register allocations.
			// Instead, we can do it during the code generation phase where we actually resolve the label offsets.
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x131?, xzr
	cbz w131?, (L2)
L1 (SSA Block: blk1):
	b L3
L2 (SSA Block: blk2):
L3 (SSA Block: blk3):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x8, xzr
	cbz w8, #0x4 L2
L1 (SSA Block: blk1):
L2 (SSA Block: blk2):
L3 (SSA Block: blk3):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "if_else", m: testcases.IfElse.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x131?, xzr
	cbz w131?, (L2)
L1 (SSA Block: blk1):
L3 (SSA Block: blk3):
	ret
L2 (SSA Block: blk2):
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x8, xzr
	cbz w8, #0x10 L2
L1 (SSA Block: blk1):
L3 (SSA Block: blk3):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L2 (SSA Block: blk2):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "single_predecessor_local_refs", m: testcases.SinglePredecessorLocalRefs.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x131?, xzr
	cbz w131?, (L2)
L1 (SSA Block: blk1):
	mov x130?, xzr
	mov x0, x130?
	ret
L2 (SSA Block: blk2):
L3 (SSA Block: blk3):
	mov x130?, xzr
	mov x0, x130?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x8, xzr
	cbz w8, #0x14 L2
L1 (SSA Block: blk1):
	mov x0, xzr
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L2 (SSA Block: blk2):
L3 (SSA Block: blk3):
	mov x0, xzr
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "multi_predecessor_local_ref", m: testcases.MultiPredecessorLocalRef.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	cbz w130?, (L2)
L1 (SSA Block: blk1):
	mov x132?, x130?
	b L3
L2 (SSA Block: blk2):
	mov x132?, x131?
L3 (SSA Block: blk3):
	mov x0, x132?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x0, x2
	cbnz w0, #0x8 (L3)
L1 (SSA Block: blk1):
L2 (SSA Block: blk2):
	mov x0, x3
L3 (SSA Block: blk3):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "reference_value_from_unsealed_block", m: testcases.ReferenceValueFromUnsealedBlock.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
L1 (SSA Block: blk1):
L4 (SSA Block: blk4):
	mov x0, x130?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x0, x2
L1 (SSA Block: blk1):
L4 (SSA Block: blk4):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "reference_value_from_unsealed_block2", m: testcases.ReferenceValueFromUnsealedBlock2.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	mov x130?, x2
	ldr x139?, [x21]
	tbnz x139?, #63, L9
L10 (SSA Block: blk10):
	load_const_block_arg x133?, 0x1c72
L1 (SSA Block: blk1):
	sub w135?, w133?, #0x1
	cbz w135?, (L7)
L4 (SSA Block: blk4):
	cbnz w130?, L11
	b L6
L11 (SSA Block: blk11):
	mov x133?, x135?
	b L1
L6 (SSA Block: blk6):
	mov x136?, xzr
	mov x0, x136?
	ret
L7 (SSA Block: blk7):
	ldr x140?, [x21]
	tbnz x140?, #63, L8
L12 (SSA Block: blk12):
	load_const_block_arg x133?, 0x1c72
	b L1
L8 (SSA Block: blk8):
	yield x128?
	load_const_block_arg x133?, 0x1c72
	b L1
L9 (SSA Block: blk9):
	yield x128?
	load_const_block_arg x133?, 0x1c72
	b L1
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x54 (L9)
L10 (SSA Block: blk10):
	load_const_block_arg x8, 0x1c72
	movz w8, #0x1c72, lsl 0
L1 (SSA Block: blk1):
	sub w8, w8, #0x1
	cbz w8, #0x20 L7
L4 (SSA Block: blk4):
	cbnz w2, #-0x8 (L1)
	b #0x8 (L6)
L11 (SSA Block: blk11):
	b #-0x10 (L1)
L6 (SSA Block: blk6):
	mov x0, xzr
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L7 (SSA Block: blk7):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L8)
L12 (SSA Block: blk12):
	load_const_block_arg x8, 0x1c72
	movz w8, #0x1c72, lsl 0
	b #-0x30 (L1)
L8 (SSA Block: blk8):
	yield x22
	load_const_block_arg x8, 0x1c72
	movz w8, #0x1c72, lsl 0
	b #-0x48 (L1)
L9 (SSA Block: blk9):
	yield x22
	load_const_block_arg x8, 0x1c72
	movz w8, #0x1c72, lsl 0
	b #-0x60 (L1)
`,
		},
		{
			name: "reference_value_from_unsealed_block3", m: testcases.ReferenceValueFromUnsealedBlock3.Module,
			// TODO: we should be able to invert cbnz in so that L2 can end with fallthrough. investigate builder.LayoutBlocks function.
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	mov x130?, x2
	ldr x140?, [x21]
	tbnz x140?, #63, L9
L10 (SSA Block: blk10):
	mov x133?, x130?
	load_const_block_arg x134?, 0x1112
L1 (SSA Block: blk1):
	sub w136?, w134?, #0x1
	cbz w136?, (L7)
L4 (SSA Block: blk4):
	cbnz w133?, L11
	b L6
L11 (SSA Block: blk11):
	ret
L6 (SSA Block: blk6):
	mov x134?, x136?
	load_const_block_arg x133?, 0x1
	b L1
L7 (SSA Block: blk7):
	ldr x141?, [x21]
	tbnz x141?, #63, L8
L12 (SSA Block: blk12):
	mov x142?, x133?
	mov x133?, x142?
	load_const_block_arg x134?, 0x1112
	b L1
L8 (SSA Block: blk8):
	yield x128?
	mov x143?, x133?
	mov x133?, x143?
	load_const_block_arg x134?, 0x1112
	b L1
L9 (SSA Block: blk9):
	yield x128?
	mov x133?, x130?
	load_const_block_arg x134?, 0x1112
	b L1
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x21]
	tbnz x8, #63, #0x50 (L9)
L10 (SSA Block: blk10):
	load_const_block_arg x8, 0x1112
	movz w8, #0x1112, lsl 0
L1 (SSA Block: blk1):
	sub w8, w8, #0x1
	cbz w8, #0x1c L7
L4 (SSA Block: blk4):
	cbz w2, #0x10 L6
L11 (SSA Block: blk11):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L6 (SSA Block: blk6):
	load_const_block_arg x2, 0x1
	orr w2, wzr, #0x1
	b #-0x1c (L1)
L7 (SSA Block: blk7):
	ldr x8, [x21]
	tbnz x8, #63, #0xc (L8)
L12 (SSA Block: blk12):
	load_const_block_arg x8, 0x1112
	movz w8, #0x1112, lsl 0
	b #-0x2c (L1)
L8 (SSA Block: blk8):
	yield x22
	load_const_block_arg x8, 0x1112
	movz w8, #0x1112, lsl 0
	b #-0x44 (L1)
L9 (SSA Block: blk9):
	yield x22
	load_const_block_arg x8, 0x1112
	movz w8, #0x1112, lsl 0
	b #-0x5c (L1)
`,
		},
		{
			name: "call", m: testcases.Call.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	bl f1
	mov x128?, x0
	mov x2, x128?
	movz w129?, #0x5, lsl 0
	mov x3, x129?
	bl f2
	mov x130?, x0
	mov x2, x130?
	bl f3
	mov x131?, x0
	mov x132?, x1
	mov x1, x132?
	mov x0, x131?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	bl f1
	mov x2, x0
	movz w3, #0x5, lsl 0
	bl f2
	mov x2, x0
	bl f3
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "call_many_params", m: testcases.CallManyParams.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x2
	mov x129?, x3
	mov v130?.16b, v0.16b
	mov v131?.16b, v1.16b
	mov x2, x128?
	mov x3, x129?
	mov v0.16b, v130?.16b
	mov v1.16b, v131?.16b
	mov x4, x128?
	mov x5, x129?
	mov v2.16b, v130?.16b
	mov v3.16b, v131?.16b
	mov x6, x128?
	mov x7, x129?
	mov v4.16b, v130?.16b
	mov v5.16b, v131?.16b
	str w128?, [sp, #-0xd0]
	str x129?, [sp, #-0xc8]
	mov v6.16b, v130?.16b
	mov v7.16b, v131?.16b
	str w128?, [sp, #-0xc0]
	str x129?, [sp, #-0xb8]
	str s130?, [sp, #-0xb0]
	str d131?, [sp, #-0xa8]
	str w128?, [sp, #-0xa0]
	str x129?, [sp, #-0x98]
	str s130?, [sp, #-0x90]
	str d131?, [sp, #-0x88]
	str w128?, [sp, #-0x80]
	str x129?, [sp, #-0x78]
	str s130?, [sp, #-0x70]
	str d131?, [sp, #-0x68]
	str w128?, [sp, #-0x60]
	str x129?, [sp, #-0x58]
	str s130?, [sp, #-0x50]
	str d131?, [sp, #-0x48]
	str w128?, [sp, #-0x40]
	str x129?, [sp, #-0x38]
	str s130?, [sp, #-0x30]
	str d131?, [sp, #-0x28]
	str w128?, [sp, #-0x20]
	str x129?, [sp, #-0x18]
	str s130?, [sp, #-0x10]
	str d131?, [sp, #-0x8]
	bl f1
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x8, x2
	mov x9, x3
	mov v8.16b, v0.16b
	mov v9.16b, v1.16b
	mov x4, x8
	mov x5, x9
	mov v2.16b, v8.16b
	mov v3.16b, v9.16b
	mov x6, x8
	mov x7, x9
	mov v4.16b, v8.16b
	mov v5.16b, v9.16b
	str w8, [sp, #-0xd0]
	str x9, [sp, #-0xc8]
	mov v6.16b, v8.16b
	mov v7.16b, v9.16b
	str w8, [sp, #-0xc0]
	str x9, [sp, #-0xb8]
	str s8, [sp, #-0xb0]
	str d9, [sp, #-0xa8]
	str w8, [sp, #-0xa0]
	str x9, [sp, #-0x98]
	str s8, [sp, #-0x90]
	str d9, [sp, #-0x88]
	str w8, [sp, #-0x80]
	str x9, [sp, #-0x78]
	str s8, [sp, #-0x70]
	str d9, [sp, #-0x68]
	str w8, [sp, #-0x60]
	str x9, [sp, #-0x58]
	str s8, [sp, #-0x50]
	str d9, [sp, #-0x48]
	str w8, [sp, #-0x40]
	str x9, [sp, #-0x38]
	str s8, [sp, #-0x30]
	str d9, [sp, #-0x28]
	str w8, [sp, #-0x20]
	str x9, [sp, #-0x18]
	str s8, [sp, #-0x10]
	str d9, [sp, #-0x8]
	bl f1
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "call_many_returns", m: testcases.CallManyReturns.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x2
	mov x129?, x3
	mov v130?.16b, v0.16b
	mov v131?.16b, v1.16b
	mov x2, x128?
	mov x3, x129?
	mov v0.16b, v130?.16b
	mov v1.16b, v131?.16b
	bl f1
	mov x132?, x0
	mov x133?, x1
	mov v134?.16b, v0.16b
	mov v135?.16b, v1.16b
	mov x136?, x2
	mov x137?, x3
	mov v138?.16b, v2.16b
	mov v139?.16b, v3.16b
	mov x140?, x4
	mov x141?, x5
	mov v142?.16b, v4.16b
	mov v143?.16b, v5.16b
	mov x144?, x6
	mov x145?, x7
	mov v146?.16b, v6.16b
	mov v147?.16b, v7.16b
	ldr w148?, [sp, #-0xc0]
	ldr x149?, [sp, #-0xb8]
	ldr s150?, [sp, #-0xb0]
	ldr d151?, [sp, #-0xa8]
	ldr w152?, [sp, #-0xa0]
	ldr x153?, [sp, #-0x98]
	ldr s154?, [sp, #-0x90]
	ldr d155?, [sp, #-0x88]
	ldr w156?, [sp, #-0x80]
	ldr x157?, [sp, #-0x78]
	ldr s158?, [sp, #-0x70]
	ldr d159?, [sp, #-0x68]
	ldr w160?, [sp, #-0x60]
	ldr x161?, [sp, #-0x58]
	ldr s162?, [sp, #-0x50]
	ldr d163?, [sp, #-0x48]
	ldr w164?, [sp, #-0x40]
	ldr x165?, [sp, #-0x38]
	ldr s166?, [sp, #-0x30]
	ldr d167?, [sp, #-0x28]
	ldr w168?, [sp, #-0x20]
	ldr x169?, [sp, #-0x18]
	ldr s170?, [sp, #-0x10]
	ldr d171?, [sp, #-0x8]
	str d171?, [#ret_space, #0xb8]
	str s170?, [#ret_space, #0xb0]
	str x169?, [#ret_space, #0xa8]
	str w168?, [#ret_space, #0xa0]
	str d167?, [#ret_space, #0x98]
	str s166?, [#ret_space, #0x90]
	str x165?, [#ret_space, #0x88]
	str w164?, [#ret_space, #0x80]
	str d163?, [#ret_space, #0x78]
	str s162?, [#ret_space, #0x70]
	str x161?, [#ret_space, #0x68]
	str w160?, [#ret_space, #0x60]
	str d159?, [#ret_space, #0x58]
	str s158?, [#ret_space, #0x50]
	str x157?, [#ret_space, #0x48]
	str w156?, [#ret_space, #0x40]
	str d155?, [#ret_space, #0x38]
	str s154?, [#ret_space, #0x30]
	str x153?, [#ret_space, #0x28]
	str w152?, [#ret_space, #0x20]
	str d151?, [#ret_space, #0x18]
	str s150?, [#ret_space, #0x10]
	str x149?, [#ret_space, #0x8]
	str w148?, [#ret_space, #0x0]
	mov v7.16b, v147?.16b
	mov v6.16b, v146?.16b
	mov x7, x145?
	mov x6, x144?
	mov v5.16b, v143?.16b
	mov v4.16b, v142?.16b
	mov x5, x141?
	mov x4, x140?
	mov v3.16b, v139?.16b
	mov v2.16b, v138?.16b
	mov x3, x137?
	mov x2, x136?
	mov v1.16b, v135?.16b
	mov v0.16b, v134?.16b
	mov x1, x133?
	mov x0, x132?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	orr x27, xzr, #0xc0
	sub sp, sp, x27
	stp x30, x27, [sp, #-0x10]!
	sub sp, sp, #0x30
	stp x19, x20, [sp]
	stp q18, q19, [sp, #0x10]
	orr x27, xzr, #0x30
	str x27, [sp, #-0x10]!
	bl f1
	ldr w8, [sp, #-0xc0]
	ldr x9, [sp, #-0xb8]
	ldr s8, [sp, #-0xb0]
	ldr d9, [sp, #-0xa8]
	ldr w10, [sp, #-0xa0]
	ldr x11, [sp, #-0x98]
	ldr s10, [sp, #-0x90]
	ldr d11, [sp, #-0x88]
	ldr w12, [sp, #-0x80]
	ldr x13, [sp, #-0x78]
	ldr s12, [sp, #-0x70]
	ldr d13, [sp, #-0x68]
	ldr w14, [sp, #-0x60]
	ldr x15, [sp, #-0x58]
	ldr s14, [sp, #-0x50]
	ldr d15, [sp, #-0x48]
	ldr w16, [sp, #-0x40]
	ldr x17, [sp, #-0x38]
	ldr s16, [sp, #-0x30]
	ldr d17, [sp, #-0x28]
	ldr w19, [sp, #-0x20]
	ldr x20, [sp, #-0x18]
	ldr s18, [sp, #-0x10]
	ldr d19, [sp, #-0x8]
	str d19, [sp, #0x108]
	str s18, [sp, #0x100]
	str x20, [sp, #0xf8]
	str w19, [sp, #0xf0]
	str d17, [sp, #0xe8]
	str s16, [sp, #0xe0]
	str x17, [sp, #0xd8]
	str w16, [sp, #0xd0]
	str d15, [sp, #0xc8]
	str s14, [sp, #0xc0]
	str x15, [sp, #0xb8]
	str w14, [sp, #0xb0]
	str d13, [sp, #0xa8]
	str s12, [sp, #0xa0]
	str x13, [sp, #0x98]
	str w12, [sp, #0x90]
	str d11, [sp, #0x88]
	str s10, [sp, #0x80]
	str x11, [sp, #0x78]
	str w10, [sp, #0x70]
	str d9, [sp, #0x68]
	str s8, [sp, #0x60]
	str x9, [sp, #0x58]
	str w8, [sp, #0x50]
	add sp, sp, #0x10
	ldp x19, x20, [sp]
	ldp q18, q19, [sp, #0x10]
	add sp, sp, #0x30
	ldr x30, [sp], #0x10
	add sp, sp, #0xc0
	ret
`,
		},
		{
			name: "integer_extensions",
			m:    testcases.IntegerExtensions.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	sxtw x132?, w130?
	uxtw x133?, w130?
	sxtb x134?, w131?
	sxth x135?, w131?
	sxtw x136?, w131?
	sxtb w137?, w130?
	sxth w138?, w130?
	mov x6, x138?
	mov x5, x137?
	mov x4, x136?
	mov x3, x135?
	mov x2, x134?
	mov x1, x133?
	mov x0, x132?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	sxtw x0, w2
	uxtw x1, w2
	sxtb x8, w3
	sxth x9, w3
	sxtw x4, w3
	sxtb w5, w2
	sxth w6, w2
	mov x3, x9
	mov x2, x8
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "integer bit counts", m: testcases.IntegerBitCounts.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x131?, x3
	clz w132?, w130?
	rbit w145?, w130?
	clz w133?, w145?
	fmov d142?, x130?
	cnt v143?.16b, v142?.16b
	uaddlv h144?, v143?.8b
	mov x134?, v144?.d[0]
	clz x135?, x131?
	rbit x141?, x131?
	clz x136?, x141?
	fmov d138?, x131?
	cnt v139?.16b, v138?.16b
	uaddlv h140?, v139?.8b
	mov x137?, v140?.d[0]
	mov x5, x137?
	mov x4, x136?
	mov x3, x135?
	mov x2, x134?
	mov x1, x133?
	mov x0, x132?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	clz w0, w2
	rbit w8, w2
	clz w1, w8
	fmov d8, x2
	cnt v8.16b, v8.16b
	uaddlv h8, v8.8b
	mov x2, v8.d[0]
	clz x8, x3
	rbit x9, x3
	clz x4, x9
	fmov d8, x3
	cnt v8.16b, v8.16b
	uaddlv h8, v8.8b
	mov x5, v8.d[0]
	mov x3, x8
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "float_comparisons",
			m:    testcases.FloatComparisons.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	orr x27, xzr, #0x20
	sub sp, sp, x27
	stp x30, x27, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	fcmp s0, s1
	cset x0, eq
	fcmp s0, s1
	cset x1, ne
	fcmp s0, s1
	cset x2, mi
	fcmp s0, s1
	cset x3, gt
	fcmp s0, s1
	cset x4, ls
	fcmp s0, s1
	cset x5, ge
	fcmp d2, d3
	cset x6, eq
	fcmp d2, d3
	cset x7, ne
	fcmp d2, d3
	cset x8, mi
	fcmp d2, d3
	cset x9, gt
	fcmp d2, d3
	cset x10, ls
	fcmp d2, d3
	cset x11, ge
	str w11, [sp, #0x38]
	str w10, [sp, #0x30]
	str w9, [sp, #0x28]
	str w8, [sp, #0x20]
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	add sp, sp, #0x20
	ret
`,
		},
		{
			name: "float_conversions",
			m:    testcases.FloatConversions.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	fcmp d0, d0
	b.vs #0x164, (L2)
	movz x8, #0xc3e0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.lt #0x184, (L3)
	movz x8, #0x43e0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.ge #0x174, (L3)
	fcvtzs x0, d0
	fcmp s1, s1
	b.vs #0x138, (L2)
	movz w8, #0xdf00, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.lt #0x158, (L3)
	movz w8, #0x5f00, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.ge #0x148, (L3)
	fcvtzs x1, s1
	fcmp d0, d0
	b.vs #0x10c, (L2)
	movz x8, #0x20, lsl 16
	movk x8, #0xc1e0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.le #0x128, (L3)
	movz x8, #0x41e0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.ge #0x118, (L3)
	fcvtzs w2, d0
	fcmp s1, s1
	b.vs #0xdc, (L2)
	movz w8, #0xcf00, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.lt #0xfc, (L3)
	movz w8, #0x4f00, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.ge #0xec, (L3)
	fcvtzs w3, s1
	fcmp d0, d0
	b.vs #0xb0, (L2)
	fmov d8, #-1
	fcmp d0, d8
	b.le #0xd4, (L3)
	movz x8, #0x43f0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.ge #0xc4, (L3)
	fcvtzu x4, d0
	fcmp s1, s1
	b.vs #0x88, (L2)
	fmov s8, #-1
	fcmp s1, s8
	b.le #0xac, (L3)
	movz w8, #0x5f80, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.ge #0x9c, (L3)
	fcvtzu x5, s1
	fcmp d0, d0
	b.vs #0x60, (L2)
	fmov d8, #-1
	fcmp d0, d8
	b.le #0x84, (L3)
	movz x8, #0x41f0, lsl 48
	fmov d8, x8
	fcmp d0, d8
	b.ge #0x74, (L3)
	fcvtzu w6, d0
	fcmp s1, s1
	b.vs #0x38, (L2)
	fmov s8, #-1
	fcmp s1, s8
	b.le #0x5c, (L3)
	movz w8, #0x4f80, lsl 16
	fmov s8, w8
	fcmp s1, s8
	b.ge #0x4c, (L3)
	fcvtzu w7, s1
	fcvt s0, d0
	fcvt d1, s1
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L2:
	movz x17, #0xc, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
L3:
	movz x17, #0xb, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
`,
		},
		{
			name: "nontrapping_float_conversions",
			m:    testcases.NonTrappingFloatConversions.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	fcvtzs x0, d0
	fcvtzs x1, s1
	fcvtzs w2, d0
	fcvtzs w3, s1
	fcvtzu x4, d0
	fcvtzu x5, s1
	fcvtzu w6, d0
	fcvtzu w7, s1
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "many_middle_values",
			m:    testcases.ManyMiddleValues.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov v131?.16b, v0.16b
	movz w213?, #0xd2, lsl 0
	madd w133?, w130?, w213?, wzr
	fmov s212?, #1
	fmul s135?, s131?, s212?
	fmov s211?, #2
	fmul s137?, s131?, s211?
	fmov s210?, #3
	fmul s139?, s131?, s210?
	fmov s209?, #4
	fmul s141?, s131?, s209?
	fmov s208?, #5
	fmul s143?, s131?, s208?
	fmov s207?, #6
	fmul s145?, s131?, s207?
	fmov s206?, #7
	fmul s147?, s131?, s206?
	fmov s205?, #8
	fmul s149?, s131?, s205?
	fmov s204?, #9
	fmul s151?, s131?, s204?
	fmov s203?, #10
	fmul s153?, s131?, s203?
	fmov s202?, #11
	fmul s155?, s131?, s202?
	fmov s201?, #12
	fmul s157?, s131?, s201?
	fmov s200?, #13
	fmul s159?, s131?, s200?
	fmov s199?, #14
	fmul s161?, s131?, s199?
	fmov s198?, #15
	fmul s163?, s131?, s198?
	fmov s197?, #16
	fmul s165?, s131?, s197?
	fmov s196?, #17
	fmul s167?, s131?, s196?
	fmov s195?, #18
	fmul s169?, s131?, s195?
	fmov s194?, #19
	fmul s171?, s131?, s194?
	fmov s193?, #20
	fmul s173?, s131?, s193?
	fadd s174?, s171?, s173?
	fadd s175?, s169?, s174?
	fadd s176?, s167?, s175?
	fadd s177?, s165?, s176?
	fadd s178?, s163?, s177?
	fadd s179?, s161?, s178?
	fadd s180?, s159?, s179?
	fadd s181?, s157?, s180?
	fadd s182?, s155?, s181?
	fadd s183?, s153?, s182?
	fadd s184?, s151?, s183?
	fadd s185?, s149?, s184?
	fadd s186?, s147?, s185?
	fadd s187?, s145?, s186?
	fadd s188?, s143?, s187?
	fadd s189?, s141?, s188?
	fadd s190?, s139?, s189?
	fadd s191?, s137?, s190?
	fadd s192?, s135?, s191?
	mov v0.16b, v192?.16b
	mov x0, x133?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	sub sp, sp, #0x30
	stp q18, q19, [sp]
	str q20, [sp, #0x20]
	orr x27, xzr, #0x30
	str x27, [sp, #-0x10]!
	movz w8, #0xd2, lsl 0
	madd w0, w2, w8, wzr
	fmov s8, #1
	fmul s8, s0, s8
	fmov s9, #2
	fmul s9, s0, s9
	fmov s10, #3
	fmul s10, s0, s10
	fmov s11, #4
	fmul s11, s0, s11
	fmov s12, #5
	fmul s12, s0, s12
	fmov s13, #6
	fmul s13, s0, s13
	fmov s14, #7
	fmul s14, s0, s14
	fmov s15, #8
	fmul s15, s0, s15
	fmov s16, #9
	fmul s16, s0, s16
	fmov s17, #10
	fmul s17, s0, s17
	fmov s7, #11
	fmul s7, s0, s7
	fmov s6, #12
	fmul s6, s0, s6
	fmov s5, #13
	fmul s5, s0, s5
	fmov s4, #14
	fmul s4, s0, s4
	fmov s3, #15
	fmul s3, s0, s3
	fmov s2, #16
	fmul s2, s0, s2
	fmov s1, #17
	fmul s1, s0, s1
	fmov s18, #18
	fmul s18, s0, s18
	fmov s19, #19
	fmul s19, s0, s19
	fmov s20, #20
	fmul s0, s0, s20
	fadd s0, s19, s0
	fadd s0, s18, s0
	fadd s1, s1, s0
	fadd s2, s2, s1
	fadd s3, s3, s2
	fadd s4, s4, s3
	fadd s5, s5, s4
	fadd s6, s6, s5
	fadd s7, s7, s6
	fadd s17, s17, s7
	fadd s16, s16, s17
	fadd s15, s15, s16
	fadd s14, s14, s15
	fadd s13, s13, s14
	fadd s12, s12, s13
	fadd s11, s11, s12
	fadd s10, s10, s11
	fadd s9, s9, s10
	fadd s0, s8, s9
	add sp, sp, #0x10
	ldp q18, q19, [sp]
	ldr q20, [sp, #0x20]
	add sp, sp, #0x30
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "imported_function_call", m: testcases.ImportedFunctionCall.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x2
	ldr x133?, [x21]
	tbnz x133?, #63, L1
L3 (SSA Block: blk3):
L2 (SSA Block: blk2):
	str x23, [x22, #0x8]
	ldr x130?, [x23, #0x8]
	ldr x131?, [x23, #0x10]
	mov x134?, x23
	mov x23, x131?
	mov x2, x128?
	mov x3, x128?
	bl x130?
	mov x23, x134?
	mov x132?, x0
	mov x0, x132?
	ret
L1 (SSA Block: blk1):
	yield x22
	b L2
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	ldr x8, [x21]
	tbnz x8, #63, #0x3c (L1)
L3 (SSA Block: blk3):
L2 (SSA Block: blk2):
	str x23, [x22, #0x8]
	ldr x8, [x23, #0x8]
	ldr x9, [x23, #0x10]
	mov x10, x23
	str x10, [sp, #0x10]
	mov x23, x9
	mov x9, x2
	mov x3, x9
	bl x8
	ldr x8, [sp, #0x10]
	mov x23, x8
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L1 (SSA Block: blk1):
	yield x22
	b #-0x48 (L2)
`,
		},
		{
			name: "memory_fill_memclr", m: testcases.MemoryFillMemclr.Module,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	sub $128, %rsp
	movdqu %xmm8, (%rsp)
	movdqu %xmm9, 16(%rsp)
	movdqu %xmm10, 32(%rsp)
	movdqu %xmm11, 48(%rsp)
	movdqu %xmm12, 64(%rsp)
	movdqu %xmm13, 80(%rsp)
	movdqu %xmm14, 96(%rsp)
	movdqu %xmm15, 112(%rsp)
	pushq %rdx
	sub $16, %rsp
	mov.q %r15, (%rsp)
	movabsq $1024, %rbx
	movq 16(%r14), %rax
	lea (%rcx,%rbx,1), %rdx
	cmpq %rdx, %rax
	jb L2
	movq 8(%r14), %rax
	lea (%rax,%rcx,1), %rax
	defineUninitializedReg %xmm0
	defineUninitializedReg %xmm1
	defineUninitializedReg %xmm2
	defineUninitializedReg %xmm3
	defineUninitializedReg %xmm4
	defineUninitializedReg %xmm5
	defineUninitializedReg %xmm6
	defineUninitializedReg %xmm7
	defineUninitializedReg %xmm8
	defineUninitializedReg %xmm9
	defineUninitializedReg %xmm10
	defineUninitializedReg %xmm11
	defineUninitializedReg %xmm12
	defineUninitializedReg %xmm13
	defineUninitializedReg %xmm14
	defineUninitializedReg %xmm15
	defineUninitializedReg %rdx
	pxor %xmm15, %xmm15
	callq *728(%r15)
	nop_use_reg %xmm0
	nop_use_reg %xmm1
	nop_use_reg %xmm2
	nop_use_reg %xmm3
	nop_use_reg %xmm4
	nop_use_reg %xmm5
	nop_use_reg %xmm6
	nop_use_reg %xmm7
	nop_use_reg %xmm8
	nop_use_reg %xmm9
	nop_use_reg %xmm10
	nop_use_reg %xmm11
	nop_use_reg %xmm12
	nop_use_reg %xmm13
	nop_use_reg %xmm14
	nop_use_reg %xmm15
	nop_use_reg %rdx
	add $16, %rsp
	popq %rdx
	movdqu (%rsp), %xmm8
	movdqu 16(%rsp), %xmm9
	movdqu 32(%rsp), %xmm10
	movdqu 48(%rsp), %xmm11
	movdqu 64(%rsp), %xmm12
	movdqu 80(%rsp), %xmm13
	movdqu 96(%rsp), %xmm14
	movdqu 112(%rsp), %xmm15
	add $128, %rsp
	movq %rbp, %rsp
	popq %rbp
	ret
L2:
	mov.q %rsp, 56(%r15)
	mov.q %rbp, 640(%r15)
	movl $4, %ebp
	mov.l %rbp, (%r15)
L3:
	lea L3, %rbp
	mov.q %rbp, 48(%r15)
	exit_sequence %r15
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	orr w8, wzr, #0x400
	uxtw x1, w8
	uxtw x8, w2
	ldr x9, [x23, #0x10]
	add x10, x8, x1
	subs xzr, x9, x10
	b.lo #0x20, (L2)
	ldr x9, [x23, #0x8]
	add x0, x9, x8
	ldr x8, [x22, #0x2d8]
	bl x8
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L2:
	movz x17, #0x4, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
`,
		},
		{
			name: "memory_load_basic", m: testcases.MemoryLoadBasic.Module,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	sub $16, %rsp
	mov.q %r15, (%rsp)
	movq 16(%r14), %rax
	lea -4(%rax), %rax
	cmpq %rax, %rcx
	jnbe L2
	movq 8(%r14), %rax
	movzx.lq (%rax,%rcx,1), %rax
	movq %rbp, %rsp
	popq %rbp
	ret
L2:
	mov.q %rsp, 56(%r15)
	mov.q %rbp, 640(%r15)
	movl $4, %ebp
	mov.l %rbp, (%r15)
L3:
	lea L3, %rbp
	mov.q %rbp, 48(%r15)
	exit_sequence %r15
`,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x128?, x22
	mov x129?, x23
	mov x130?, x2
	uxtw x132?, w130?
	ldr x133?, [x129?, #0x10]
	sub x134?, x133?, #0x4
	subs xzr, x132?, x134?
	b.hi L2
	ldr x136?, [x129?, #0x8]
	ldr w138?, [x136?, x132?]
	mov x0, x138?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	uxtw x8, w2
	ldr x9, [x23, #0x10]
	sub x9, x9, #0x4
	subs xzr, x8, x9
	b.hi #0x18, (L2)
	ldr x9, [x23, #0x8]
	ldr w0, [x9, x8]
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L2:
	movz x17, #0x4, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
`,
		},
		{
			name: "memory_stores", m: testcases.MemoryStores.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ldr x8, [x23, #0x8]
	str w2, [x8]
	str x3, [x8, #0x8]
	str s0, [x8, #0x10]
	str d1, [x8, #0x18]
	strb w2, [x8, #0x20]
	strh w2, [x8, #0x28]
	strb w3, [x8, #0x30]
	strh w3, [x8, #0x38]
	str w3, [x8, #0x40]
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "globals_mutable[0]",
			m:    testcases.GlobalsMutable.Module,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	ldr w128?, [x23, #0x10]
	ldr x129?, [x23, #0x20]
	ldr s130?, [x23, #0x30]
	ldr d131?, [x23, #0x40]
	bl f1
	ldr w132?, [x23, #0x10]
	ldr x133?, [x23, #0x20]
	ldr s134?, [x23, #0x30]
	ldr d135?, [x23, #0x40]
	mov v3.16b, v135?.16b
	mov v2.16b, v134?.16b
	mov x3, x133?
	mov x2, x132?
	mov v1.16b, v131?.16b
	mov v0.16b, v130?.16b
	mov x1, x129?
	mov x0, x128?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	orr x27, xzr, #0x20
	str x27, [sp, #-0x30]!
	ldr w0, [x23, #0x10]
	str w0, [sp, #0x28]
	ldr x1, [x23, #0x20]
	str x1, [sp, #0x20]
	ldr s0, [x23, #0x30]
	str s0, [sp, #0x18]
	ldr d1, [x23, #0x40]
	str d1, [sp, #0x10]
	bl f1
	ldr w2, [x23, #0x10]
	ldr x3, [x23, #0x20]
	ldr s2, [x23, #0x30]
	ldr d3, [x23, #0x40]
	ldr d1, [sp, #0x10]
	ldr s0, [sp, #0x18]
	ldr x1, [sp, #0x20]
	ldr w0, [sp, #0x28]
	add sp, sp, #0x30
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name:        "globals_mutable[1]",
			m:           testcases.GlobalsMutable.Module,
			targetIndex: 1,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x129?, x23
	orr w137?, wzr, #0x1
	str w137?, [x129?, #0x10]
	orr x136?, xzr, #0x2
	str x136?, [x129?, #0x20]
	fmov s135?, #3
	str s135?, [x129?, #0x30]
	fmov d134?, #4
	str d134?, [x129?, #0x40]
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	orr w8, wzr, #0x1
	str w8, [x23, #0x10]
	orr x8, xzr, #0x2
	str x8, [x23, #0x20]
	fmov s8, #3
	str s8, [x23, #0x30]
	fmov d8, #4
	str d8, [x23, #0x40]
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name:        "br_table",
			m:           testcases.BrTable.Module,
			targetIndex: 0,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
	mov x130?, x2
	mov x137?, x130?
	br_table_sequence w137?, table_index=0, bounded
L7 (SSA Block: blk7):
	b L6
L8 (SSA Block: blk8):
L5 (SSA Block: blk5):
	orr w131?, wzr, #0xc
	mov x0, x131?
	ret
L9 (SSA Block: blk9):
L4 (SSA Block: blk4):
	movz w132?, #0xd, lsl 0
	mov x0, x132?
	ret
L10 (SSA Block: blk10):
L3 (SSA Block: blk3):
	orr w133?, wzr, #0xe
	mov x0, x133?
	ret
L11 (SSA Block: blk11):
L2 (SSA Block: blk2):
	orr w134?, wzr, #0xf
	mov x0, x134?
	ret
L12 (SSA Block: blk12):
L1 (SSA Block: blk1):
	orr w135?, wzr, #0x10
	mov x0, x135?
	ret
L13 (SSA Block: blk13):
L6 (SSA Block: blk6):
	movz w136?, #0xb, lsl 0
	mov x0, x136?
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	br_table_sequence w2, table_index=0, bounded
L7 (SSA Block: blk7):
	b #0x54 (L6)
L8 (SSA Block: blk8):
L5 (SSA Block: blk5):
	orr w0, wzr, #0xc
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L9 (SSA Block: blk9):
L4 (SSA Block: blk4):
	movz w0, #0xd, lsl 0
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L10 (SSA Block: blk10):
L3 (SSA Block: blk3):
	orr w0, wzr, #0xe
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L11 (SSA Block: blk11):
L2 (SSA Block: blk2):
	orr w0, wzr, #0xf
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L12 (SSA Block: blk12):
L1 (SSA Block: blk1):
	orr w0, wzr, #0x10
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L13 (SSA Block: blk13):
L6 (SSA Block: blk6):
	movz w0, #0xb, lsl 0
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "VecShuffle",
			m:    testcases.VecShuffle.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	sub sp, sp, #0x20
	stp q29, q30, [sp]
	orr x27, xzr, #0x20
	str x27, [sp, #-0x10]!
	mov v29.16b, v0.16b
	mov v30.16b, v1.16b
	ldr q8, L2 ;; pooled const 0706050403020100 1f1e1d1c1b1a1918
	tbl v0.16b, { v29.16b, v30.16b }, v8.16b
	add sp, sp, #0x10
	ldp q29, q30, [sp]
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	ret
L2:
	data.const128 0706050403020100 1f1e1d1c1b1a1918
`,
		},
		{
			name: "AtomicRmwAdd",
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	sub $16, %rsp
	mov.q %r15, (%rsp)
	movl %ecx, %eax
	movl %edi, %ebx
	movl %esi, %ecx
	movq %r8, %rdi
	movq %r9, %rsi
	movq %r10, %r8
	movq %r11, %r9
	movq 8(%r14), %r10
	lock xadd.b %rax, (%r10)
	movzx.bl %rax, %rax
	movabsq $8, %r11
	testq $1, %r11
	jnz L2
	lock xadd.w %rbx, 8(%r10)
	movzx.wl %rbx, %rbx
	movabsq $16, %r11
	testq $3, %r11
	jnz L2
	lock xadd.l %rcx, 16(%r10)
	lock xadd.b %rdi, 24(%r10)
	movzx.bq %rdi, %rdi
	movabsq $32, %r11
	testq $1, %r11
	jnz L2
	lock xadd.w %rsi, 32(%r10)
	movzx.wq %rsi, %rsi
	movabsq $40, %r11
	testq $3, %r11
	jnz L2
	lock xadd.l %r8, 40(%r10)
	movzx.lq %r8, %r8
	movabsq $48, %r11
	testq $7, %r11
	jnz L2
	lock xadd.q %r9, 48(%r10)
	movq %rbp, %rsp
	popq %rbp
	ret
L2:
	mov.q %rsp, 56(%r15)
	mov.q %rbp, 640(%r15)
	movl $23, %ebp
	mov.l %rbp, (%r15)
L3:
	lea L3, %rbp
	mov.q %rbp, 48(%r15)
	exit_sequence %r15
`,
			m: testcases.AtomicRmwAdd.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	orr x27, xzr, #0x10
	sub sp, sp, x27
	stp x30, x27, [sp, #-0x10]!
	orr x27, xzr, #0x10
	str x27, [sp, #-0x20]!
	ldr x8, [sp, #0x30]
	ldr x9, [x23, #0x8]
	mov x10, xzr
	add x10, x9, w10 UXTW
	ldaddalb w2, w0, x10
	orr w10, wzr, #0x8
	uxtw x10, w10
	ands xzr, x10, #0x1
	b.ne #0x9c, (L2)
	orr w10, wzr, #0x8
	add x10, x9, w10 UXTW
	ldaddalh w3, w1, x10
	orr w10, wzr, #0x10
	uxtw x10, w10
	ands xzr, x10, #0x3
	b.ne #0x80, (L2)
	orr w10, wzr, #0x10
	add x10, x9, w10 UXTW
	ldaddal w4, w2, x10
	orr w10, wzr, #0x18
	add x10, x9, w10 UXTW
	ldaddalb w5, w3, x10
	orr w10, wzr, #0x20
	uxtw x10, w10
	ands xzr, x10, #0x1
	b.ne #0x58, (L2)
	orr w10, wzr, #0x20
	add x10, x9, w10 UXTW
	ldaddalh w6, w4, x10
	movz w10, #0x28, lsl 0
	uxtw x10, w10
	ands xzr, x10, #0x3
	b.ne #0x3c, (L2)
	movz w10, #0x28, lsl 0
	add x10, x9, w10 UXTW
	ldaddal w7, w5, x10
	orr w10, wzr, #0x30
	uxtw x10, w10
	ands xzr, x10, #0x7
	b.ne #0x20, (L2)
	orr w10, wzr, #0x30
	add x9, x9, w10 UXTW
	ldaddal x8, x6, x9
	add sp, sp, #0x20
	ldr x30, [sp], #0x10
	add sp, sp, #0x10
	ret
L2:
	movz x17, #0x17, lsl 0
	str w17, [x22]
	mov x17, sp
	str x17, [x22, #0x38]
	adr x17, #0x0
	str x17, [x22, #0x30]
	exit_sequence x22
`,
		},
		{
			name: "icmp_and_zero",
			m:    testcases.IcmpAndZero.Module,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	testl %edi, %ecx
	jnz L2
L1 (SSA Block: blk1):
	movl $1, %eax
	movq %rbp, %rsp
	popq %rbp
	ret
L2 (SSA Block: blk2):
	xor %rax, %rax
	movq %rbp, %rsp
	popq %rbp
	ret
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	ands wzr, w2, w3
	b.ne #0x14, (L2)
L1 (SSA Block: blk1):
	orr w0, wzr, #0x1
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L2 (SSA Block: blk2):
	mov x0, xzr
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			name: "tail_recursive_fibonacci",
			m:    testcases.FibonacciTailRecursive.Module,
			afterFinalizeAMD64: `
L0 (SSA Block: blk0):
	pushq %rbp
	movq %rsp, %rbp
	movl %edi, %eax
	movl %esi, %edi
	testb $0x80, 7(%r13)
	jnz L1
L9 (SSA Block: blk9):
L2 (SSA Block: blk2):
	cmpl $0, %ecx
	jnz L4
L3 (SSA Block: blk3):
	movq %rbp, %rsp
	popq %rbp
	ret
L4 (SSA Block: blk4):
	cmpl $1, %ecx
	jnz L7
L6 (SSA Block: blk6):
L8 (SSA Block: blk8):
	movl %edi, %eax
L5 (SSA Block: blk5):
	movq %rbp, %rsp
	popq %rbp
	ret
L7 (SSA Block: blk7):
	lea -1(%rcx), %ecx
	lea (%rax,%rdi,1), %esi
	movq %rbp, %rsp
	popq %rbp
	tailCall f0
L1 (SSA Block: blk1):
	yield *88(%r15)
	jmp L2
`,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
	mov x0, x3
	mov x3, x4
	ldr x8, [x21]
	tbnz x8, #63, #0x34 (L1)
L9 (SSA Block: blk9):
L2 (SSA Block: blk2):
	cbz w2, #0x10 L5
L3 (SSA Block: blk3):
L4 (SSA Block: blk4):
	subs wzr, w2, #0x1
	b.ne #0x14, (L7)
L6 (SSA Block: blk6):
L8 (SSA Block: blk8):
	mov x0, x3
L5 (SSA Block: blk5):
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
L7 (SSA Block: blk7):
	sub w2, w2, #0x1
	add w4, w0, w3
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	b f0
L1 (SSA Block: blk1):
	yield x22
	b #-0x40 (L2)
`,
		},
		{
			name: "try_table_catch_all_empty", m: testcases.TryTableCatchAllEmpty.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	str xzr, [sp, #-0x10]!
L4 (SSA Block: blk4):
	movz w0, #0x2a, lsl 0
	add sp, sp, #0x10
	ldr x30, [sp], #0x10
	ret
`,
			afterLoweringARM64: `
L0 (SSA Block: blk0):
L4 (SSA Block: blk4):
	movz w130?, #0x2a, lsl 0
	mov x0, x130?
	ret
`,
		},
		{
			name: "try_table_catch_all_throw", m: testcases.TryTableCatchAllThrow.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	sub sp, sp, #0x130
	stp x19, x20, [sp]
	stp x21, x22, [sp, #0x10]
	stp x23, x24, [sp, #0x20]
	stp x25, x26, [sp, #0x30]
	str x28, [sp, #0x40]
	stp q18, q19, [sp, #0x50]
	stp q20, q21, [sp, #0x70]
	stp q22, q23, [sp, #0x90]
	stp q24, q25, [sp, #0xb0]
	stp q26, q27, [sp, #0xd0]
	stp q28, q29, [sp, #0xf0]
	stp q30, q31, [sp, #0x110]
	movz x27, #0x140, lsl 0
	str x27, [sp, #-0x20]!
	mov x0, x22
L4 (SSA Block: blk4):
	str x0, [sp, #0x10]
	str x23, [x0, #0x8]
	ldr x8, [x0, #0x2a0]
	mov x1, xzr
	bl x8
	mov x1, x0
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2a8]
	mov x0, x8
	bl x9
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2c0]
	cbnz w9, #0x34 (L3)
L5 (SSA Block: blk5):
	movz x9, #0x3, lsl 0
	str w9, [x8]
	mov x9, sp
	str x9, [x8, #0x38]
	adr x9, #0x0
	str x9, [x8, #0x30]
	exit_sequence x8
L3 (SSA Block: blk3):
	mov x9, xzr
	str x9, [x8, #0x2c0]
L6 (SSA Block: blk6):
L1 (SSA Block: blk1):
	movz w0, #0x2a, lsl 0
	add sp, sp, #0x20
	ldp x19, x20, [sp]
	ldp x21, x22, [sp, #0x10]
	ldp x23, x24, [sp, #0x20]
	ldp x25, x26, [sp, #0x30]
	ldr x28, [sp, #0x40]
	ldp q18, q19, [sp, #0x50]
	ldp q20, q21, [sp, #0x70]
	ldp q22, q23, [sp, #0x90]
	ldp q24, q25, [sp, #0xb0]
	ldp q26, q27, [sp, #0xd0]
	ldp q28, q29, [sp, #0xf0]
	ldp q30, q31, [sp, #0x110]
	add sp, sp, #0x130
	ldr x30, [sp], #0x10
	ret
`,
		},
		{
			// Exercises tags with 5 i32 parameters: verifies that the two-phase
			// throw (throwAlloc + throw) correctly passes all 5 params through the
			// Exception heap object, and the catch handler reads all 5 via the
			// exceptionParamsPtr pointer.
			name: "try_table_catch_many_param_throw", m: testcases.TryTableCatchManyParamThrow.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	sub sp, sp, #0x130
	stp x19, x20, [sp]
	stp x21, x22, [sp, #0x10]
	stp x23, x24, [sp, #0x20]
	stp x25, x26, [sp, #0x30]
	str x28, [sp, #0x40]
	stp q18, q19, [sp, #0x50]
	stp q20, q21, [sp, #0x70]
	stp q22, q23, [sp, #0x90]
	stp q24, q25, [sp, #0xb0]
	stp q26, q27, [sp, #0xd0]
	stp q28, q29, [sp, #0xf0]
	stp q30, q31, [sp, #0x110]
	movz x27, #0x160, lsl 0
	str x27, [sp, #-0x40]!
	mov x0, x22
L4 (SSA Block: blk4):
	str x23, [sp, #0x30]
	str w6, [sp, #0x28]
	str w5, [sp, #0x24]
	str w4, [sp, #0x20]
	str w3, [sp, #0x1c]
	str w2, [sp, #0x18]
	str x0, [sp, #0x10]
	str x23, [x0, #0x8]
	ldr x8, [x0, #0x2a0]
	mov x1, xzr
	bl x8
	mov x1, x0
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2b8]
	ldr w10, [sp, #0x18]
	str w10, [x9]
	ldr w10, [sp, #0x1c]
	str w10, [x9, #0x8]
	ldr w10, [sp, #0x20]
	str w10, [x9, #0x10]
	ldr w10, [sp, #0x24]
	str w10, [x9, #0x18]
	ldr w10, [sp, #0x28]
	str w10, [x9, #0x20]
	ldr x9, [x8, #0x2a8]
	mov x0, x8
	bl x9
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2c0]
	cbnz w9, #0x34 (L3)
L5 (SSA Block: blk5):
	movz x9, #0x3, lsl 0
	str w9, [x8]
	mov x9, sp
	str x9, [x8, #0x38]
	adr x9, #0x0
	str x9, [x8, #0x30]
	exit_sequence x8
L3 (SSA Block: blk3):
	mov x9, xzr
	str x9, [x8, #0x2c0]
	ldr x9, [sp, #0x30]
	ldr x10, [x9, #0x8]
	ldr x11, [x8, #0x2c8]
	subs xzr, x10, x11
	b.ne #0x5c, (L7)
L6 (SSA Block: blk6):
	ldr x8, [x8, #0x2b8]
	ldr w0, [x8]
	ldr w1, [x8, #0x8]
	ldr w2, [x8, #0x10]
	ldr w3, [x8, #0x18]
	ldr w4, [x8, #0x20]
L1 (SSA Block: blk1):
	add sp, sp, #0x40
	ldp x19, x20, [sp]
	ldp x21, x22, [sp, #0x10]
	ldp x23, x24, [sp, #0x20]
	ldp x25, x26, [sp, #0x30]
	ldr x28, [sp, #0x40]
	ldp q18, q19, [sp, #0x50]
	ldp q20, q21, [sp, #0x70]
	ldp q22, q23, [sp, #0x90]
	ldp q24, q25, [sp, #0xb0]
	ldp q26, q27, [sp, #0xd0]
	ldp q28, q29, [sp, #0xf0]
	ldp q30, q31, [sp, #0x110]
	add sp, sp, #0x130
	ldr x30, [sp], #0x10
	ret
L7 (SSA Block: blk7):
	str x9, [x8, #0x8]
	ldr x1, [x8, #0x2b0]
	ldr x9, [x8, #0x2a8]
	mov x0, x8
	bl x9
	movz x8, #0x3, lsl 0
	ldr x9, [sp, #0x10]
	str w8, [x9]
	mov x8, sp
	str x8, [x9, #0x38]
	adr x8, #0x0
	str x8, [x9, #0x30]
	exit_sequence x9
`,
		},
		{
			name: "try_table_catch_throw", m: testcases.TryTableCatchThrow.Module,
			afterFinalizeARM64: `
L0 (SSA Block: blk0):
	stp x30, xzr, [sp, #-0x10]!
	sub sp, sp, #0x130
	stp x19, x20, [sp]
	stp x21, x22, [sp, #0x10]
	stp x23, x24, [sp, #0x20]
	stp x25, x26, [sp, #0x30]
	str x28, [sp, #0x40]
	stp q18, q19, [sp, #0x50]
	stp q20, q21, [sp, #0x70]
	stp q22, q23, [sp, #0x90]
	stp q24, q25, [sp, #0xb0]
	stp q26, q27, [sp, #0xd0]
	stp q28, q29, [sp, #0xf0]
	stp q30, q31, [sp, #0x110]
	movz x27, #0x140, lsl 0
	str x27, [sp, #-0x20]!
	mov x0, x22
L4 (SSA Block: blk4):
	stp x0, x23, [sp, #0x10]
	str x23, [x0, #0x8]
	ldr x8, [x0, #0x2a0]
	mov x1, xzr
	bl x8
	mov x1, x0
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2a8]
	mov x0, x8
	bl x9
	ldr x8, [sp, #0x10]
	ldr x9, [x8, #0x2c0]
	cbnz w9, #0x34 (L3)
L5 (SSA Block: blk5):
	movz x9, #0x3, lsl 0
	str w9, [x8]
	mov x9, sp
	str x9, [x8, #0x38]
	adr x9, #0x0
	str x9, [x8, #0x30]
	exit_sequence x8
L3 (SSA Block: blk3):
	mov x9, xzr
	str x9, [x8, #0x2c0]
	ldr x9, [sp, #0x18]
	ldr x10, [x9, #0x8]
	ldr x11, [x8, #0x2c8]
	subs xzr, x10, x11
	b.ne #0x48, (L7)
L6 (SSA Block: blk6):
L1 (SSA Block: blk1):
	movz w0, #0x17, lsl 0
	add sp, sp, #0x20
	ldp x19, x20, [sp]
	ldp x21, x22, [sp, #0x10]
	ldp x23, x24, [sp, #0x20]
	ldp x25, x26, [sp, #0x30]
	ldr x28, [sp, #0x40]
	ldp q18, q19, [sp, #0x50]
	ldp q20, q21, [sp, #0x70]
	ldp q22, q23, [sp, #0x90]
	ldp q24, q25, [sp, #0xb0]
	ldp q26, q27, [sp, #0xd0]
	ldp q28, q29, [sp, #0xf0]
	ldp q30, q31, [sp, #0x110]
	add sp, sp, #0x130
	ldr x30, [sp], #0x10
	ret
L7 (SSA Block: blk7):
	str x9, [x8, #0x8]
	ldr x1, [x8, #0x2b0]
	ldr x9, [x8, #0x2a8]
	mov x0, x8
	bl x9
	movz x8, #0x3, lsl 0
	ldr x9, [sp, #0x10]
	str w8, [x9]
	mov x8, sp
	str x8, [x9, #0x38]
	adr x8, #0x0
	str x8, [x9, #0x30]
	exit_sequence x9
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var exp string
			switch runtime.GOARCH {
			case "arm64":
				exp = tc.afterFinalizeARM64
			case "amd64":
				if tc.afterFinalizeAMD64 != "" {
					exp = tc.afterFinalizeAMD64
				} else {
					t.Skip()
				}
			default:
				t.Fail()
			}

			err := tc.m.Validate(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads | api.CoreFeatureTailCall | api.CoreFeatureExceptionHandling)
			require.NoError(t, err)

			ssab := ssa.NewBuilder()
			offset := nativeapi.NewModuleContextOffsetData(tc.m, false)
			fc := frontend.NewFrontendCompiler(tc.m, ssab, &offset, false, false)
			fc.SetInlineLeaves(false) // the call cases pin how a call is lowered.
			fc.SetVecMap(false)
			fc.SetUnrollLoops(false) // the loop cases pin how a loop is lowered.
			machine := newMachine()
			machine.DisableStackCheck()
			be := backend.NewCompiler(context.Background(), machine, ssab)

			// Lowers the Wasm to SSA.
			typeIndex := tc.m.FunctionSection[tc.targetIndex]
			code := &tc.m.CodeSection[tc.targetIndex]
			fc.Init(tc.targetIndex, typeIndex, &tc.m.TypeSection[typeIndex], code.LocalTypes, code.Body, false, 0)
			fc.LowerToSSA()
			if verbose {
				fmt.Println("============ SSA before passes ============")
				fmt.Println(ssab.Format())
			}

			// Need to run passes before lowering to machine code.
			ssab.RunPasses()
			if verbose {
				fmt.Println("============ SSA after passes ============")
				fmt.Println(ssab.Format())
			}

			// Lowers the SSA to ISA specific code.
			be.Lower()
			if verbose {
				fmt.Println("============ lowering result ============")
				fmt.Println(be.Format())
			}

			switch runtime.GOARCH {
			case "arm64":
				if tc.afterLoweringARM64 != "" {
					require.Equal(t, tc.afterLoweringARM64, be.Format())
				}
			case "amd64":
				if tc.afterLoweringAMD64 != "" {
					require.Equal(t, tc.afterLoweringAMD64, be.Format())
				}
			default:
				t.Fail()
			}

			be.RegAlloc()
			if verbose {
				fmt.Println("============ regalloc result ============")
				fmt.Println(be.Format())
			}

			err = be.Finalize(context.Background())
			require.NoError(t, err)
			if verbose {
				fmt.Println("============ finalization result ============")
				fmt.Println(be.Format())
			}

			require.Equal(t, exp, be.Format())
		})
	}
}
