package amd64

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestMachine_insertStoreRegisterAt(t *testing.T) {
	for _, tc := range []struct {
		spillSlotSize int64
		expected      string
	}{
		{
			spillSlotSize: 16,
			expected: `
	ud2
	movsd %xmm1, 16(%rsp)
	mov.q %rax, 24(%rsp)
	ret
`,
		},
		{
			spillSlotSize: 160,
			expected: `
	ud2
	movsd %xmm1, 160(%rsp)
	mov.q %rax, 168(%rsp)
	ret
`,
		},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			ctx, _, m := newSetupWithMockContext()
			m.spillSlotSize = tc.spillSlotSize

			for _, after := range []bool{false, true} {
				var name string
				if after {
					name = "after"
				} else {
					name = "before"
				}
				t.Run(name, func(t *testing.T) {
					ctx.typeOf = map[regalloc.VRegID]ssa.Type{
						raxVReg.ID(): ssa.TypeI64, xmm1VReg.ID(): ssa.TypeF64,
					}
					i1, i2 := m.allocateInstr().asUD2(), m.allocateInstr().asRet()
					i1.next = i2
					i2.prev = i1

					if after {
						m.insertStoreRegisterAt(raxVReg, i1, after)
						m.insertStoreRegisterAt(xmm1VReg, i1, after)
					} else {
						m.insertStoreRegisterAt(xmm1VReg, i2, after)
						m.insertStoreRegisterAt(raxVReg, i2, after)
					}
					m.rootInstr = i1
					require.Equal(t, tc.expected, m.Format())
				})
			}
		})
	}
}

func TestMachine_insertReloadRegisterAt(t *testing.T) {
	for _, tc := range []struct {
		spillSlotSize int64
		expected      string
	}{
		{
			spillSlotSize: 16,
			expected: `
	ud2
	movq 16(%rsp), %rax
	movdqu 32(%rsp), %xmm1
	ret
`,
		},
		{
			spillSlotSize: 160,
			expected: `
	ud2
	movq 160(%rsp), %rax
	movdqu 176(%rsp), %xmm1
	ret
`,
		},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			ctx, _, m := newSetupWithMockContext()
			m.spillSlotSize = tc.spillSlotSize

			for _, after := range []bool{false, true} {
				var name string
				if after {
					name = "after"
				} else {
					name = "before"
				}
				t.Run(name, func(t *testing.T) {
					ctx.typeOf = map[regalloc.VRegID]ssa.Type{
						raxVReg.ID(): ssa.TypeI64, xmm1VReg.ID(): ssa.TypeV128,
					}
					i1, i2 := m.allocateInstr().asUD2(), m.allocateInstr().asRet()
					i1.next = i2
					i2.prev = i1

					if after {
						m.insertReloadRegisterAt(xmm1VReg, i1, after)
						m.insertReloadRegisterAt(raxVReg, i1, after)
					} else {
						m.insertReloadRegisterAt(raxVReg, i2, after)
						m.insertReloadRegisterAt(xmm1VReg, i2, after)
					}
					m.rootInstr = i1
					require.Equal(t, tc.expected, m.Format())
				})
			}
		})
	}
}

func TestMachine_getVRegSpillSlotOffsetFromSP(t *testing.T) {
	_, _, m := newSetupWithMockContext()

	// Each slot gets its natural alignment, so a wider one after a narrower one is padded
	// instead of straddling. Sizes are the ssa.Type sizes: 4 (i32/f32), 8 (i64/f64), 16 (v128).
	for _, tc := range []struct {
		id     regalloc.VRegID
		size   byte
		expOff int64
		expEnd int64
	}{
		{id: 1, size: 4, expOff: 0, expEnd: 4},
		{id: 2, size: 8, expOff: 8, expEnd: 16}, // padded past 4.
		{id: 3, size: 4, expOff: 16, expEnd: 20},
		{id: 4, size: 16, expOff: 32, expEnd: 48}, // padded past 20.
		{id: 5, size: 16, expOff: 48, expEnd: 64}, // already aligned: no padding.
		{id: 2, size: 8, expOff: 8, expEnd: 64},   // cached, and does not grow the region.
	} {
		require.Equal(t, tc.expOff, m.getVRegSpillSlotOffsetFromSP(tc.id, tc.size))
		require.Equal(t, tc.expEnd, m.spillSlotSize)
	}
}

func TestMachine_InsertMoveBefore(t *testing.T) {
	for _, tc := range []struct {
		src, dst regalloc.VReg
		expected string
	}{
		{
			src: raxVReg,
			dst: rdxVReg,
			expected: `
	ud2
	movq %rax, %rdx
	ret
`,
		},
		{
			src: xmm1VReg,
			dst: xmm2VReg,
			expected: `
	ud2
	movdqu %xmm1, %xmm2
	ret
`,
		},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			_, _, m := newSetupWithMockContext()
			i1, i2 := m.allocateInstr().asUD2(), m.allocateInstr().asRet()
			i1.next = i2
			i2.prev = i1

			m.insertMoveBefore(tc.dst, tc.src, i2)
			m.rootInstr = i1
			require.Equal(t, tc.expected, m.Format())
		})
	}
}

func TestMachineSwap(t *testing.T) {
	for _, tc := range []struct {
		x1, x2, tmp regalloc.VReg
		expected    string
	}{
		{
			x1:  r15VReg,
			x2:  raxVReg,
			tmp: rdiVReg,
			expected: `
	ud2
	xchg.q %r15, %rax
	exit_sequence %rsi
`,
		},
		{
			x1: r15VReg,
			x2: raxVReg,
			expected: `
	ud2
	xchg.q %r15, %rax
	exit_sequence %rsi
`,
		},
		{
			x1:  xmm1VReg,
			x2:  xmm12VReg,
			tmp: xmm11VReg,
			expected: `
	ud2
	movdqu %xmm1, %xmm11
	movdqu %xmm12, %xmm1
	movdqu %xmm11, %xmm12
	exit_sequence %rsi
`,
		},
		{
			x1: xmm1VReg,
			x2: xmm12VReg,
			// Tmp not given.
			expected: `
	ud2
	movsd %xmm1, (%rsp)
	movdqa %xmm12, %xmm1
	movsd (%rsp), %xmm12
	exit_sequence %rsi
`,
		},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			ctx, _, m := newSetupWithMockContext()

			ctx.typeOf = map[regalloc.VRegID]ssa.Type{
				r15VReg.ID(): ssa.TypeI64, raxVReg.ID(): ssa.TypeI64,
				xmm1VReg.ID(): ssa.TypeF64, xmm12VReg.ID(): ssa.TypeF64,
			}
			cur, i2 := m.allocateInstr().asUD2(), m.allocateExitSeq(rsiVReg)
			cur.next = i2
			i2.prev = cur

			m.swap(cur, tc.x1, tc.x2, tc.tmp)
			m.rootInstr = cur

			require.Equal(t, tc.expected, m.Format())

			m.encodeWithoutSSA(cur)
		})
	}
}

func TestMachine_ShareSpillSlot(t *testing.T) {
	ctx, _, m := newSetupWithMockContext()
	f := &regAllocFn{m: m}
	owner, v, remat, narrow := regalloc.VReg(100), regalloc.VReg(101), regalloc.VReg(102), regalloc.VReg(103)
	ctx.typeOf = map[regalloc.VRegID]ssa.Type{owner.ID(): ssa.TypeI64, v.ID(): ssa.TypeI64, remat.ID(): ssa.TypeI64, narrow.ID(): ssa.TypeI32}
	m.remat[remat.ID()] = 7

	require.True(t, f.ShareSpillSlot(v, owner))
	require.False(t, f.ShareSpillSlot(remat, owner), "a rematerialized value is never stored, so its reload would not find it")
	require.False(t, f.ShareSpillSlot(narrow, owner), "an i32 in an i64's slot leaves half of what the i64 reloads unwritten, "+
		"or sizes the slot so the i64 overwrites the next")
	require.False(t, f.ShareSpillSlot(owner, narrow))
	slot := m.getVRegSpillSlotOffsetFromSP(owner.ID(), 8)
	require.Equal(t, slot, m.getVRegSpillSlotOffsetFromSP(v.ID(), 8))
	require.NotEqual(t, slot, m.getVRegSpillSlotOffsetFromSP(remat.ID(), 8))

	m.Reset()
	require.NotEqual(t, m.getVRegSpillSlotOffsetFromSP(owner.ID(), 8), m.getVRegSpillSlotOffsetFromSP(v.ID(), 8),
		"the next function's values share nothing")
}
