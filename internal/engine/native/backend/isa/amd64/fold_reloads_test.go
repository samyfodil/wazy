package amd64

import (
	"strings"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestMachine_foldReloads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(m *machine, slot func(uint32) operand) []*instruction
		exp   string
	}{
		{
			name: "overwritten after",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, false),
					m.allocateInstr().asMovRR(rdxVReg, rcxVReg, false),
				}
			},
			exp: "add 16(%rsp), %eax\nmovl %edx, %ecx",
		},
		{
			name: "read after",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, false),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandReg(rcxVReg), rbxVReg, false),
					m.allocateInstr().asMovRR(rdxVReg, rcxVReg, false),
				}
			},
			exp: "movzx.lq 16(%rsp), %rcx\nadd %ecx, %eax\nsub %ecx, %ebx\nmovl %edx, %ecx",
		},
		{
			name: "block ends first",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asCmpRmiR(true, newOperandReg(rcxVReg), raxVReg, false),
				}
			},
			exp: "movzx.lq 16(%rsp), %rcx\ncmpl %ecx, %eax",
		},
		{
			name: "64-bit read of a 32-bit slot",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, true),
					m.allocateInstr().asMovRR(rdxVReg, rcxVReg, true),
				}
			},
			exp: "movzx.lq 16(%rsp), %rcx\nadd %rcx, %rax\nmovq %rdx, %rcx",
		},
		{
			name: "32-bit read of a 64-bit slot",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMov64MR(slot(24), rcxVReg),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeXor, newOperandReg(rcxVReg), raxVReg, false),
					m.allocateInstr().asImm(rcxVReg, 1, false),
				}
			},
			exp: "xor 24(%rsp), %eax\nmovl $1, %ecx",
		},
		{
			name: "multiplication into the reloaded register",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(32), r15VReg),
					m.allocateInstr().asImulImm(newOperandReg(r15VReg), 7, r15VReg, false),
				}
			},
			exp: "imul $7, 32(%rsp), %r15d",
		},
		{
			name: "a partial write does not end the value",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAnd, newOperandReg(rcxVReg), raxVReg, false),
					m.allocateInstr().asSetcc(condNZ, rcxVReg),
				}
			},
			exp: "movzx.lq 16(%rsp), %rcx\nand %ecx, %eax\nsetnz %rcx",
		},
		{
			name: "scalar float",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(8), xmm1VReg),
					m.allocateInstr().asXmmRmR(sseOpcodeMulsd, newOperandReg(xmm1VReg), xmm0VReg),
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(40), xmm1VReg),
				}
			},
			exp: "mulsd 8(%rsp), %xmm0\nmovsd 40(%rsp), %xmm1",
		},
		{
			name: "single precision from a double's slot",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(8), xmm1VReg),
					m.allocateInstr().asXmmRmR(sseOpcodeMulss, newOperandReg(xmm1VReg), xmm0VReg),
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(40), xmm1VReg),
				}
			},
			exp: "movsd 8(%rsp), %xmm1\nmulss %xmm1, %xmm0\nmovsd 40(%rsp), %xmm1",
		},
		{
			name: "three-operand float reading the register twice",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovss, slot(8), xmm1VReg),
					m.allocateInstr().asXmmRmRVex(sseOpcodeAddss, newOperandReg(xmm1VReg), xmm1VReg, xmm1VReg),
				}
			},
			exp: "movss 8(%rsp), %xmm1\nvaddss %xmm1, %xmm1, %xmm1",
		},
		{
			name: "copied elsewhere",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMov64MR(slot(104), r12VReg),
					m.allocateInstr().asMovRR(r12VReg, r15VReg, true),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeMul, slot(200), r15VReg, true),
					m.allocateInstr().asImm(r12VReg, 1, true),
				}
			},
			exp: "movq 104(%rsp), %r15\nimul 200(%rsp), %r15\nmovabsq $1, %r12",
		},
		{
			name: "copied elsewhere, then folded there",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMovzxRmR(extModeLQ, slot(16), rcxVReg),
					m.allocateInstr().asMovRR(rcxVReg, rdxVReg, false),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rdxVReg), raxVReg, false),
					m.allocateInstr().asImm(rcxVReg, 1, false),
					m.allocateInstr().asImm(rdxVReg, 1, false),
				}
			},
			exp: "add 16(%rsp), %eax\nmovl $1, %ecx\nmovl $1, %edx",
		},
		{
			name: "low half of a 64-bit slot copied",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMov64MR(slot(24), rcxVReg),
					m.allocateInstr().asMovRR(rcxVReg, rdxVReg, false),
					m.allocateInstr().asImm(rcxVReg, 1, false),
				}
			},
			exp: "movzx.lq 24(%rsp), %rdx\nmovl $1, %ecx",
		},
		{
			name: "copied and read after",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asMov64MR(slot(24), rcxVReg),
					m.allocateInstr().asMovRR(rcxVReg, rdxVReg, true),
					m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, true),
					m.allocateInstr().asImm(rcxVReg, 1, true),
				}
			},
			exp: "movq 24(%rsp), %rcx\nmovq %rcx, %rdx\nadd %rcx, %rax\nmovabsq $1, %rcx",
		},
		{
			name: "scalar float copied elsewhere",
			setup: func(m *machine, slot func(uint32) operand) []*instruction {
				return []*instruction{
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(8), xmm1VReg),
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovapd, newOperandReg(xmm1VReg), xmm2VReg),
					m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, slot(40), xmm1VReg),
				}
			},
			exp: "movsd 8(%rsp), %xmm2\nmovsd 40(%rsp), %xmm1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, m := newSetupWithMockContext()
			cur := m.allocateInstr().asUD2()
			m.rootInstr = cur
			slot := func(off uint32) operand { return newOperandMem(m.newAmodeImmReg(off, rspVReg)) }
			for _, i := range tc.setup(m, slot) {
				cur = linkInstr(cur, i)
			}
			linkInstr(cur, m.allocateInstr().asRet())
			m.foldReloads()
			var got []string
			for _, l := range strings.Split(strings.TrimSpace(m.Format()), "\n") {
				got = append(got, strings.TrimSpace(l))
			}
			require.Equal(t, "ud2\n"+tc.exp+"\nret", strings.Join(got, "\n"))
		})
	}
}

func TestMachine_dropDeadConstants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(m *machine) (body, consts []*instruction)
		// unlink takes the constants out of the list, as postRegAlloc does what follows a tail call.
		unlink bool
		exp    string
	}{
		{
			name: "overwritten by the next constant",
			setup: func(m *machine) ([]*instruction, []*instruction) {
				a, b := m.allocateInstr().asImm(rcxVReg, 1, false), m.allocateInstr().asImm(rcxVReg, 2, false)
				add := m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, false)
				return []*instruction{a, b, add}, []*instruction{a, b}
			},
			exp: "movl $2, %ecx\nadd %ecx, %eax",
		},
		{
			name: "read first",
			setup: func(m *machine) ([]*instruction, []*instruction) {
				a, b := m.allocateInstr().asImm(rcxVReg, 1, false), m.allocateInstr().asImm(rcxVReg, 2, false)
				add := m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, false)
				return []*instruction{a, add, b}, []*instruction{a, b}
			},
			exp: "movl $1, %ecx\nadd %ecx, %eax\nmovl $2, %ecx",
		},
		{
			name: "float",
			setup: func(m *machine) ([]*instruction, []*instruction) {
				a := m.allocateInstr().asZeros(xmm1VReg)
				b := m.allocateInstr().asXmmUnaryRmR(sseOpcodeMovsd, newOperandMem(m.newAmodeImmReg(8, rspVReg)), xmm1VReg)
				return []*instruction{a, b}, []*instruction{a, b}
			},
			exp: "movsd 8(%rsp), %xmm1",
		},
		{
			name: "scalar write keeps the upper lanes",
			setup: func(m *machine) ([]*instruction, []*instruction) {
				a := m.allocateInstr().asZeros(xmm1VReg)
				b := m.allocateInstr().asGprToXmm(sseOpcodeCvtsi2sd, newOperandReg(raxVReg), xmm1VReg, true)
				return []*instruction{a, b}, []*instruction{a}
			},
			exp: "xor %xmm1, %xmm1\ncvtsi2sd %rax, %xmm1",
		},
		{
			name: "unlinked after a tail call",
			setup: func(m *machine) ([]*instruction, []*instruction) {
				a, b := m.allocateInstr().asImm(rcxVReg, 1, false), m.allocateInstr().asImm(rcxVReg, 2, false)
				add := m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(rcxVReg), raxVReg, false)
				return []*instruction{a, b, add}, []*instruction{a, b}
			},
			unlink: true,
			exp:    "add %ecx, %eax",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, m := newSetupWithMockContext()
			cur := m.allocateInstr().asUD2()
			m.rootInstr = cur
			body, consts := tc.setup(m)
			for _, i := range body {
				cur = linkInstr(cur, i)
			}
			linkInstr(cur, m.allocateInstr().asRet())
			if tc.unlink {
				for _, c := range consts {
					linkInstr(c.prev, c.next)
				}
			}
			m.constBlockArgs = consts
			m.dropDeadConstants()
			var got []string
			for _, l := range strings.Split(strings.TrimSpace(m.Format()), "\n") {
				got = append(got, strings.TrimSpace(l))
			}
			require.Equal(t, "ud2\n"+tc.exp+"\nret", strings.Join(got, "\n"))
		})
	}
}
