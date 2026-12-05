package arm64

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestMachine_resolveAddressingMode(t *testing.T) {
	m := NewBackend().(*machine)
	t.Run("imm12/arg", func(t *testing.T) {
		i := &instruction{}
		amode := m.amodePool.Allocate()
		*amode = addressMode{
			kind: addressModeKindArgStackSpace,
			rn:   spVReg,
			imm:  128,
		}
		i.asULoad(x17VReg, amode, 64)
		m.resolveAddressingMode(1024, 0, i)
		require.Equal(t, addressModeKindRegUnsignedImm12, i.getAmode().kind)
		require.Equal(t, int64(128+1024), i.getAmode().imm)
	})
	t.Run("imm12/result", func(t *testing.T) {
		i := &instruction{}
		amode := m.amodePool.Allocate()
		*amode = addressMode{
			kind: addressModeKindResultStackSpace,
			rn:   spVReg,
			imm:  128,
		}
		i.asULoad(x17VReg, amode, 64)
		m.resolveAddressingMode(0, 256, i)
		require.Equal(t, addressModeKindRegUnsignedImm12, i.getAmode().kind)
		require.Equal(t, int64(128+256), i.getAmode().imm)
	})

	t.Run("tmp reg", func(t *testing.T) {
		root := &instruction{kind: udf}
		i := &instruction{prev: root}
		amode := m.amodePool.Allocate()
		*amode = addressMode{
			kind: addressModeKindResultStackSpace,
			rn:   spVReg,
		}
		i.asULoad(x17VReg, amode, 64)
		m.resolveAddressingMode(0, 0x40000001, i)

		m.rootInstr = root
		require.Equal(t, `
	udf
	movz x27, #0x1, lsl 0
	movk x27, #0x4000, lsl 16
	ldr x17, [sp, x27]
`, m.Format())
	})
}

func TestMachine_clobberedRegSlotSize(t *testing.T) {
	m := &machine{clobberedRegs: make([]regalloc.VReg, 10)}
	require.Equal(t, int64(160), m.clobberedRegSlotSize())
}

func TestMachine_frameSize(t *testing.T) {
	m := &machine{clobberedRegs: make([]regalloc.VReg, 10), spillSlotSize: 16 * 8}
	require.Equal(t, int64(16*18), m.frameSize())
}

func TestMachine_requiredStackSize(t *testing.T) {
	m := &machine{
		clobberedRegs: make([]regalloc.VReg, 10), spillSlotSize: 16 * 8,
		maxRequiredStackSizeForCalls: 320,
	}
	// H7-followup: MARGIN is no longer part of requiredStackSize()'s
	// immediate (it is reserved by biasing the stored stackBottomPtr
	// check-limit instead, see call_engine.go), so the expected value here
	// drops from 16*18+320+MARGIN(512)+32=1152 to 16*18+320+32=640.
	require.Equal(t, int64(16*18)+int64(320)+32, m.requiredStackSize())
}

func TestMachine_arg0OffsetFromSP(t *testing.T) {
	m := &machine{clobberedRegs: make([]regalloc.VReg, 10), spillSlotSize: 16 * 8}
	require.Equal(t, int64(16*18)+32, m.arg0OffsetFromSP())
}

func TestMachine_ret0OffsetFromSP(t *testing.T) {
	m := &machine{
		clobberedRegs: make([]regalloc.VReg, 10), spillSlotSize: 16 * 8,
		currentABI: &backend.FunctionABI{ArgStackSize: 180},
	}
	require.Equal(t, int64(16*18)+32+180, m.ret0OffsetFromSP())
}

func TestMachine_getVRegSpillSlotOffsetFromSP(t *testing.T) {
	m := &machine{spillSlots: make(map[regalloc.VRegID]int64)}
	id := regalloc.VRegID(1)
	offset := m.getVRegSpillSlotOffsetFromSP(id, 8)
	require.Equal(t, int64(16), offset)
	require.Equal(t, int64(8), m.spillSlotSize)
	_, ok := m.spillSlots[id]
	require.True(t, ok)

	// A slot is aligned to its own size, so the 16-byte one skips the 8 left over
	// by the first: an unaligned offset would lose the scaled unsigned-imm12 form.
	id = 100
	offset = m.getVRegSpillSlotOffsetFromSP(id, 16)
	require.Equal(t, int64(16+16), offset)
	require.Equal(t, int64(32), m.spillSlotSize)
	_, ok = m.spillSlots[id]
	require.True(t, ok)

	// A 4-byte slot fits at the next 4-byte boundary, and the 8-byte slot after it
	// is padded back up to 8. Every returned offset stays a multiple of its size.
	require.Equal(t, int64(16+32), m.getVRegSpillSlotOffsetFromSP(101, 4))
	require.Equal(t, int64(36), m.spillSlotSize)
	require.Equal(t, int64(16+40), m.getVRegSpillSlotOffsetFromSP(102, 8))
	require.Equal(t, int64(48), m.spillSlotSize)

	// Repeating a lookup must return the same slot, not allocate another.
	require.Equal(t, int64(16+40), m.getVRegSpillSlotOffsetFromSP(102, 8))
	require.Equal(t, int64(48), m.spillSlotSize)
}

func Test_condBrReaches(t *testing.T) {
	cbz, tbnz := registerAsRegZeroCond(x1VReg), registerAsSignBitCond(x1VReg, true)
	require.True(t, condBrReaches(cbz, 1<<20-4))
	require.False(t, condBrReaches(cbz, 1<<20))
	require.True(t, condBrReaches(cbz, -1<<20))
	require.True(t, condBrReaches(tbnz, 1<<15-4))
	require.False(t, condBrReaches(tbnz, 1<<15))
	require.True(t, condBrReaches(tbnz, -1<<15))
	require.False(t, condBrReaches(tbnz, -1<<15-4))
}

func TestMachine_insertConditionalJumpTrampoline(t *testing.T) {
	for _, tc := range []struct {
		name                string
		cond                cond
		atEnd, last         bool
		expBefore, expAfter string
	}{
		{
			name: "flag, mid-block",
			cond: eq.asCond(),
			expBefore: `
L100:
	b.eq L12345
	udf
L200:
	exit_sequence x0
`,
			expAfter: `
L100:
	b.ne L10000000
	b L12345
L10000000:
	udf
L200:
	exit_sequence x0
`,
		},
		{
			name:  "cbz, block end",
			cond:  registerAsRegZeroCond(x1VReg),
			atEnd: true,
			expBefore: `
L100:
	cbz w1, (L12345)
L200:
	exit_sequence x0
`,
			expAfter: `
L100:
	cbnz w1, L10000000
	b L12345
L10000000:
L200:
	exit_sequence x0
`,
		},
		{
			name:  "tbnz, block end",
			cond:  registerAsSignBitCond(x1VReg, true),
			atEnd: true,
			expBefore: `
L100:
	tbnz x1, #63, L12345
L200:
	exit_sequence x0
`,
			expAfter: `
L100:
	tbz x1, #63, L10000000
	b L12345
L10000000:
L200:
	exit_sequence x0
`,
		},
		{
			// The last instruction of the function: there is nothing after it to relink.
			name:  "cbnz, function end",
			cond:  registerAsRegNotZeroCond(x1VReg),
			atEnd: true, last: true,
			expBefore: `
L100:
	cbnz w1, L12345
`,
			expAfter: `
L100:
	cbz w1, (L10000000)
	b L12345
L10000000:
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewBackend().(*machine)
			m.maxSSABlockID, m.nextLabel = 0, 10000000

			cbr := m.allocateInstr()
			cbr.asCondBr(tc.cond, 12345, false)
			pos := m.labelPositionPool.GetOrAllocate(100)
			pos.begin, pos.end = cbr, cbr
			if !tc.atEnd {
				end := m.allocateInstr()
				end.asUDF()
				pos.end = linkInstr(cbr, end)
			}
			if !tc.last {
				exit := m.allocateInstr()
				exit.asExitSequence(x0VReg)
				nextPos := m.labelPositionPool.GetOrAllocate(200)
				nextPos.begin = exit
				linkInstr(pos.end, exit)
			}
			m.rootInstr = cbr
			require.Equal(t, tc.expBefore, m.Format())

			m.insertConditionalJumpTrampoline(cbr, pos)
			require.Equal(t, tc.expAfter, m.Format())
			if tc.atEnd {
				require.Equal(t, label(10000000), pos.end.nop0Label())
			}
		})
	}
}

func TestMachine_threadJump(t *testing.T) {
	_, b, m := newSetupWithMockContext()
	block := func(l label, body ...*instruction) {
		pos := m.labelPositionPool.GetOrAllocate(int(l))
		pos.sb = b.AllocateBasicBlock()
		pos.begin = m.allocateInstr()
		pos.begin.asNop0WithLabel(l)
		cur := pos.begin
		for _, i := range body {
			cur = linkInstr(cur, i)
		}
		pos.end = cur
	}
	br := func(l label) *instruction {
		i := m.allocateInstr()
		i.asBr(l)
		return i
	}
	ret := func() *instruction {
		i := m.allocateInstr()
		i.asRet()
		return i
	}
	block(1, br(2))
	block(2, br(3))
	block(3, ret())
	block(4, br(4))
	block(6)
	for l := label(10); l < 15; l++ {
		block(l, br(l+1))
	}
	block(15, ret())
	m.labelPositionPool.GetOrAllocate(20)

	for _, tc := range []struct{ from, to label }{
		{1, 3}, {2, 3}, {3, 3}, {4, 4}, {6, 6}, {10, 14}, {20, 20}, {30, 30}, {labelReturn, labelReturn},
	} {
		require.Equal(t, tc.to, m.threadJump(tc.from), tc.from)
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
