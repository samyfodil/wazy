package regalloc

import (
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/testing/require"
)

type (
	_allocator  = Allocator[*mockInstr, *mockBlock, *mockFunction]
	_state      = state[*mockInstr, *mockBlock, *mockFunction]
	_vrState    = vrState[*mockInstr, *mockBlock, *mockFunction]
	_blockState = blockState[*mockInstr, *mockBlock, *mockFunction]
)

var (
	_newAllocator = NewAllocator[*mockInstr, *mockBlock, *mockFunction]
	_resetVrState = resetVrState[*mockInstr, *mockBlock, *mockFunction]
)

func TestAllocator_livenessAnalysis(t *testing.T) {
	const realRegID, realRegID2 = 50, 100
	realReg, realReg2 := FromRealReg(realRegID, RegTypeInt), FromRealReg(realRegID2, RegTypeInt)
	phiVReg := VReg(12345).SetRegType(RegTypeInt)

	type exp struct {
		liveIns []VRegID
	}

	for _, tc := range []struct {
		name  string
		setup func() *mockFunction
		exps  map[int]*exp
	}{
		{
			name: "single block",
			setup: func() *mockFunction {
				return newMockFunction(
					newMockBlock(0,
						newMockInstr().def(1),
						newMockInstr().use(1).def(2),
					).entry(),
				)
			},
			exps: map[int]*exp{
				0: {},
			},
		},
		{
			name: "single block with real reg",
			setup: func() *mockFunction {
				realVReg := FromRealReg(10, RegTypeInt)
				param := VReg(1)
				ret := VReg(2)
				blk := newMockBlock(0,
					newMockInstr().def(param).use(realVReg),
					newMockInstr().def(ret).use(param, param),
					newMockInstr().def(realVReg).use(ret),
				).entry()
				blk.blockParam(param)
				return newMockFunction(blk)
			},
			exps: map[int]*exp{
				0: {},
			},
		},
		{
			name: "straight",
			// b0 -> b1 -> b2
			setup: func() *mockFunction {
				b0 := newMockBlock(0,
					newMockInstr().def(1000, 1, 2),
					newMockInstr().use(1000),
					newMockInstr().use(1, 2).def(3),
				).entry()
				b1 := newMockBlock(1,
					newMockInstr().def(realReg),
					newMockInstr().use(3).def(4, 5),
					newMockInstr().use(realReg),
				)
				b2 := newMockBlock(2,
					newMockInstr().use(3, 4, 5),
				)
				b2.addPred(b1)
				b1.addPred(b0)
				return newMockFunction(b0, b1, b2)
			},
			exps: map[int]*exp{
				0: {},
				1: {
					liveIns: []VRegID{3},
				},
				2: {liveIns: []VRegID{3, 4, 5}},
			},
		},
		{
			name: "diamond",
			//  0   v1000<-, v1<-, v2<-
			// / \
			// 1   2
			// \ /
			//  3
			setup: func() *mockFunction {
				b0 := newMockBlock(0,
					newMockInstr().def(1000),
					newMockInstr().def(1),
					newMockInstr().def(2),
				).entry()
				b1 := newMockBlock(1,
					newMockInstr().def(realReg).use(1),
					newMockInstr().use(realReg),
					newMockInstr().def(realReg2),
					newMockInstr().use(realReg2),
					newMockInstr().def(realReg),
					newMockInstr().use(realReg),
				)
				b2 := newMockBlock(2,
					newMockInstr().use(2, realReg2),
				)
				b3 := newMockBlock(3,
					newMockInstr().use(1000),
				)
				b3.addPred(b1)
				b3.addPred(b2)
				b1.addPred(b0)
				b2.addPred(b0)
				return newMockFunction(b0, b1, b2, b3)
			},
			exps: map[int]*exp{
				0: {},
				1: {liveIns: []VRegID{1000, 1}},
				2: {
					liveIns: []VRegID{1000, 2},
				},
				3: {
					liveIns: []VRegID{1000},
				},
			},
		},

		{
			name: "phis",
			//   0
			// /  \
			// 1   \
			// |   |
			// 2   3
			//  \ /
			//   4  use v5 (phi node) defined at both 1 and 3.
			setup: func() *mockFunction {
				b0 := newMockBlock(0,
					newMockInstr().def(1000, 2000, 3000),
				).entry()
				b1 := newMockBlock(1,
					newMockInstr().def(phiVReg).use(2000),
				)
				b2 := newMockBlock(2)
				b3 := newMockBlock(3,
					newMockInstr().def(phiVReg).use(1000),
				)
				b4 := newMockBlock(
					4, newMockInstr().use(phiVReg, 3000),
				)
				b4.addPred(b2)
				b4.addPred(b3)
				b3.addPred(b0)
				b2.addPred(b1)
				b1.addPred(b0)
				return newMockFunction(b0, b1, b2, b3, b4)
			},
			exps: map[int]*exp{
				0: {},
				1: {
					liveIns: []VRegID{2000, 3000},
				},
				2: {
					liveIns: []VRegID{phiVReg.ID(), 3000},
				},
				3: {
					liveIns: []VRegID{1000, 3000},
				},
				4: {
					liveIns: []VRegID{phiVReg.ID(), 3000},
				},
			},
		},

		{
			name: "loop",
			// 0 -> 1 -> 2
			//      ^    |
			//      |    v
			//      4 <- 3 -> 5
			setup: func() *mockFunction {
				b0 := newMockBlock(0,
					newMockInstr().def(1),
					newMockInstr().def(phiVReg).use(1),
				).entry()
				b1 := newMockBlock(1,
					newMockInstr().def(9999),
				)
				b1.blockParam(phiVReg)
				b2 := newMockBlock(2,
					newMockInstr().def(100).use(phiVReg, 9999),
				)
				b3 := newMockBlock(3,
					newMockInstr().def(54321),
					newMockInstr().use(100),
				)
				b4 := newMockBlock(4,
					newMockInstr().def(phiVReg).use(54321).
						// Make sure this is the PHI defining instruction.
						asCopy(),
				)
				b5 := newMockBlock(
					5, newMockInstr().use(54321),
				)
				b1.addPred(b0)
				b1.addPred(b4)
				b2.addPred(b1)
				b3.addPred(b2)
				b4.addPred(b3)
				b5.addPred(b3)
				b1.loop(b2, b3, b4, b5)
				f := newMockFunction(b0, b1, b2, b3, b4, b5)
				f.loopNestingForestRoots(b1)
				return f
			},
			exps: map[int]*exp{
				0: {
					liveIns: []VRegID{},
				},
				1: {
					liveIns: []VRegID{phiVReg.ID()},
				},
				2: {
					liveIns: []VRegID{phiVReg.ID(), 9999},
				},
				3: {
					liveIns: []VRegID{100},
				},
				4: {
					liveIns: []VRegID{54321},
				},
				5: {liveIns: []VRegID{54321}},
			},
		},
		{
			name: "multiple pass alive",
			setup: func() *mockFunction {
				v := VReg(9999)
				b0 := newMockBlock(0, newMockInstr().def(v)).entry()

				b1, b2, b3, b4, b5, b6 := newMockBlock(1), newMockBlock(2),
					newMockBlock(3, newMockInstr().use(v)),
					newMockBlock(4), newMockBlock(5), newMockBlock(6)

				b1.addPred(b0)
				b4.addPred(b0)
				b2.addPred(b1)
				b5.addPred(b2)
				b2.addPred(b5)
				b6.addPred(b2)
				b3.addPred(b6)
				b3.addPred(b4)
				f := newMockFunction(b0, b1, b2, b4, b5, b6, b3)
				f.loopNestingForestRoots(b2)
				return f
			},
			exps: map[int]*exp{
				0: {},
				1: {
					liveIns: []VRegID{9999},
				},
				2: {
					liveIns: []VRegID{9999},
				},
				3: {
					liveIns: []VRegID{9999},
				},
				4: {
					liveIns: []VRegID{9999},
				},
				5: {},
				6: {
					liveIns: []VRegID{9999},
				},
			},
		},
		{
			//           -----+
			//           v    |
			// 0 -> 1 -> 2 -> 3 -> 4
			//      ^    |
			//      +----+
			name: "Fig. 9.2 in paper",
			setup: func() *mockFunction {
				b0 := newMockBlock(0,
					newMockInstr().def(99999),
					newMockInstr().def(phiVReg).use(111).asCopy(),
				).entry()
				b1 := newMockBlock(1, newMockInstr().use(99999))
				b1.blockParam(phiVReg)
				b2 := newMockBlock(2, newMockInstr().def(88888).use(phiVReg, phiVReg))
				b3 := newMockBlock(3, newMockInstr().def(phiVReg).use(88888).asCopy())
				b4 := newMockBlock(4)
				b1.addPred(b0)
				b1.addPred(b2)
				b2.addPred(b1)
				b2.addPred(b3)
				b3.addPred(b2)
				b4.addPred(b3)

				b1.loop(b2)
				b2.loop(b3)
				f := newMockFunction(b0, b1, b2, b3, b4)
				f.loopNestingForestRoots(b1)
				return f
			},
			exps: map[int]*exp{
				0: {
					liveIns: []VRegID{111},
				},
				1: {
					liveIns: []VRegID{99999, phiVReg.ID()},
				},
				2: {
					liveIns: []VRegID{99999, phiVReg.ID()},
				},
				3: {
					liveIns: []VRegID{99999, phiVReg.ID(), 88888},
				},
				4: {},
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			f := tc.setup()
			a := _newAllocator(&RegisterInfo{
				RealRegName: func(r RealReg) string {
					return fmt.Sprintf("r%d", r)
				},
			})
			a.livenessAnalysis(f)
			for blockID := 0; blockID <= a.blockStates.MaxIDEncountered(); blockID++ {
				actual := a.blockStates.Get(blockID)
				if actual == nil {
					continue
				}
				t.Run(fmt.Sprintf("block_id=%d", blockID), func(t *testing.T) {
					exp := tc.exps[blockID]
					// The live-ins propagated down the loop nesting forest live in their own range.
					all := append(append([]*_vrState{}, a.liveIns(actual)...), a.loopLiveIns(actual)...)
					if len(exp.liveIns) == 0 {
						require.Zero(t, len(all), "live ins")
					} else {
						var actuals []VRegID
						for _, s := range all {
							actuals = append(actuals, s.v.ID())
						}
						sort.Slice(actuals, func(i, j int) bool {
							return actuals[i] < actuals[j]
						})
						sort.Slice(exp.liveIns, func(i, j int) bool {
							return exp.liveIns[i] < exp.liveIns[j]
						})
						require.Equal(t, exp.liveIns, actuals, "live ins")
					}
				})
			}
		})
	}
}

func TestAllocator_livenessAnalysis_copy(t *testing.T) {
	f := newMockFunction(
		newMockBlock(0,
			newMockInstr().def(1),
			newMockInstr().use(1).def(2).asCopy(),
		).entry(),
	)
	a := _newAllocator(&RegisterInfo{})
	a.livenessAnalysis(f)
}

// TestAllocator_livenessAnalysis_records requires liveness to record each block's instructions, from
// the last, as allocBlock replays them: uses, calls and copies with what they define.
func TestAllocator_livenessAnalysis_records(t *testing.T) {
	v := func(id VRegID) VReg { return VReg(id).SetRegType(RegTypeInt) }
	b0 := newMockBlock(0,
		newMockInstr().def(v(1)),
		newMockInstr().use(v(1)).def(v(2)).asCopy(),
	).entry()
	call, indirect := newMockInstr().use(v(2)).asCall(), newMockInstr().use(v(1), v(2)).asIndirectCall()
	b1 := newMockBlock(1, call, indirect)
	b1.addPred(b0)
	f := newMockFunction(b0, b1)
	a := _newAllocator(&RegisterInfo{})
	a.livenessAnalysis(f)

	type rec struct {
		uses                 []VReg
		call, indirect, copy bool
		def                  VReg
	}
	recorded := func(id int32) (out []rec) {
		info := a.getOrAllocateBlockState(id)
		begin := info.instrUsesBegin
		for _, r := range a.instrs[info.instrsBegin:info.instrsEnd] {
			out = append(out, rec{uses: a.instrUses[begin:r.usesEnd], call: r.call, indirect: r.indirect, copy: r.copy, def: r.def})
			begin = r.usesEnd
		}
		return
	}
	require.Equal(t, []rec{
		{uses: []VReg{v(1), v(2)}, call: true, indirect: true},
		{uses: []VReg{v(2)}, call: true},
	}, recorded(1))
	require.Equal(t, []rec{
		{uses: []VReg{v(1)}, copy: true, def: v(2)},
		{uses: []VReg{}, def: v(1)},
	}, recorded(0))
}

func Test_findOrSpillAllocatable_prefersSpill(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		a := &_allocator{}
		s := &_state{regsInUse: newRegInUseSet[*mockInstr, *mockBlock, *mockFunction]()}
		s.regsInUse.add(RealReg(1), &_vrState{v: VReg(2222222)})
		got := a.findOrSpillAllocatable(s, []RealReg{3}, 0, 3)
		require.Equal(t, RealReg(3), got)
	})
	t.Run("preferred but in use", func(t *testing.T) {
		a := &_allocator{}
		s := &_state{vrStates: nativeapi.NewIDedPool[_vrState](_resetVrState)}
		s.regsInUse.add(RealReg(3), &_vrState{v: VReg(1).SetRealReg(3)})
		got := a.findOrSpillAllocatable(s, []RealReg{3, 4}, 0, 3)
		require.Equal(t, RealReg(4), got)
	})
	t.Run("preferred but forbidden", func(t *testing.T) {
		a := &_allocator{}
		s := &_state{vrStates: nativeapi.NewIDedPool[_vrState](_resetVrState)}
		got := a.findOrSpillAllocatable(s, []RealReg{3, 4}, RegSet(0).add(3), 3)
		require.Equal(t, RealReg(4), got)
	})
}

func TestAllocator_loopTreeDFS_leavesOutOwnLiveIns(t *testing.T) {
	// A loop header with three forest children: each gets what is live into the loop, but not what is
	// among its own live-ins already, and nothing twice.
	loop, c0, c1, c2 := newMockBlock(0), newMockBlock(1), newMockBlock(2), newMockBlock(3)
	loop.loop(c0, c1, c2)
	f := newMockFunction(loop, c0, c1, c2)

	a := _newAllocator(&RegisterInfo{})
	v := &_vrState{v: VReg(4444).SetRegType(RegTypeInt), loopMark: -1}
	w := &_vrState{v: VReg(5555).SetRegType(RegTypeInt), loopMark: -1}
	loopState := a.getOrAllocateBlockState(0)
	a.liveInsBuf = append(a.liveInsBuf, v, w, w)
	a.firstUseBuf = append(a.firstUseBuf, -1, -1, -1)
	loopState.liveInsBegin, loopState.liveInsEnd = 0, 2
	loopState.loopLiveInsBegin, loopState.loopLiveInsEnd = 2, 3
	for _, id := range []int32{1, 2, 3} {
		a.getOrAllocateBlockState(id)
	}
	// c1 has w among its own live-ins.
	c1State := a.blockStates.Get(2)
	c1State.liveInsBegin, c1State.liveInsEnd = 1, 2
	a.loopTreeDFS(f, loop)

	require.Equal(t, []*_vrState{v, w}, a.loopLiveIns(a.blockStates.Get(1)))
	require.Equal(t, []*_vrState{v}, a.loopLiveIns(c1State))
	require.Equal(t, []*_vrState{v, w}, a.loopLiveIns(a.blockStates.Get(3)))
	require.Equal(t, len(a.liveInsBuf), len(a.firstUseBuf))
	require.False(t, v.spilled)
}

func TestAllocator_computeLoopDepths(t *testing.T) {
	// 1 is a loop's header, holding 2, the header of a loop holding 3, and 4, after that loop; 5 is after
	// both and 6 heads a loop of its own: 0 -> 1 -> 2 -> 3 -> 4 -> 5 -> 6 -> 7.
	b := make([]*mockBlock, 8)
	for i := range b {
		b[i] = newMockBlock(int32(i))
	}
	b[2].loop(b[3])
	b[1].loop(b[2], b[4])
	b[6].loop(b[7])
	f := newMockFunction(b...)
	f.loopNestingForestRoots(b[1], b[6])

	a := _newAllocator(&RegisterInfo{})
	a.computeLoopDepths(f)

	require.Equal(t, []uint8{0, 1, 2, 2, 1, 0, 1, 1}, a.loopDepth)
	blocksOf := func(h int32) []int32 {
		r := a.loopBlocksOf[h]
		ret := slices.Clone(a.loopBlocks[r[0]:r[1]])
		slices.Sort(ret)
		return ret
	}
	require.Equal(t, []int32{1, 2, 3, 4}, blocksOf(1))
	require.Equal(t, []int32{2, 3}, blocksOf(2))
	require.Equal(t, []int32{6, 7}, blocksOf(6))
	require.Equal(t, 3, len(a.loopBlocksOf))
}

func Test_regInUseSet_reset(t *testing.T) {
	var rs regInUseSet[*mockInstr, *mockBlock, *mockFunction]
	for _, r := range []RealReg{0, 1, 31, 32, 63} {
		rs.add(r, &_vrState{v: VReg(1000 + VReg(r))})
	}
	rs.remove(31)
	rs.reset()
	require.Zero(t, rs.mask)
	for r := RealReg(0); r < 64; r++ {
		require.Nil(t, rs.get(r), "r%d", r)
	}
}

func Test_regInUseSet_clearVRegs(t *testing.T) {
	var rs regInUseSet[*mockInstr, *mockBlock, *mockFunction]
	held := make([]*_vrState, 0, 3)
	for _, r := range []RealReg{2, 30, 63} {
		vs := &_vrState{v: VReg(1000 + VReg(r)), r: r}
		held = append(held, vs)
		rs.add(r, vs)
	}
	rs.clearVRegs()
	require.Zero(t, rs.mask)
	for r := RealReg(0); r < 64; r++ {
		require.Nil(t, rs.get(r), "r%d", r)
	}
	for _, vs := range held {
		require.Equal(t, RealRegInvalid, vs.r)
	}
}

func Test_recordReload_listsEachSpillOnce(t *testing.T) {
	a := &_allocator{}
	f, blk := newMockFunction(), newMockBlock(0)
	first, second := &_vrState{v: VReg(3333)}, &_vrState{v: VReg(4444)}
	a.recordReload(f, first, blk)
	a.recordReload(f, first, blk)
	a.recordReload(f, second, blk)
	// scheduleSpills walks this list instead of every VRegID, so a value reloaded twice must appear once.
	require.Equal(t, []*_vrState{first, second}, a.spills)
	require.True(t, first.spilled)
	require.True(t, second.spilled)
}

func TestAllocator_scheduleSpill_definitionDominatesReloads(t *testing.T) {
	// Only a miscompile reloads a value where its definition does not dominate: the walk up the dominator
	// tree from the reloads then reaches the entry without meeting the definition, and must panic there,
	// as a tier-up compile recovers from a panic but not from a loop.
	entry, def, use := newMockBlock(0).entry(), newMockBlock(1), newMockBlock(2)
	def.idom, use.idom = entry, entry
	a := _newAllocator(&RegisterInfo{})
	vs := &_vrState{v: VReg(100).SetRegType(RegTypeInt), defBlk: def, lca: use, r: RealRegInvalid}
	err := require.CapturePanic(func() { a.scheduleSpill(newMockFunction(entry, def, use), vs) })
	require.Contains(t, err.Error(), "does not dominate its reloads")
}

func TestAllocator_preloadLoopLiveIns_frees(t *testing.T) {
	// setup gives the loop header blk regs to allocate and live-ins with their next-use distances from
	// it, those with a register in it.
	setup := func(blk *mockBlock, regs []RealReg, live []*_vrState, dists []int32) (*_allocator, *_blockState) {
		a := _newAllocator(&RegisterInfo{AllocatableRegisters: [NumRegType][]RealReg{RegTypeInt: regs}})
		a.state.reset()
		header := a.getOrAllocateBlockState(blk.id)
		header.liveInsBegin, header.liveInsEnd = 0, int32(len(live))
		a.liveInsBuf = append(a.liveInsBuf[:0], live...)
		a.distBuf = append(a.distBuf[:0], dists...)
		for _, vs := range live {
			if vs.r != RealRegInvalid {
				a.state.useRealReg(vs.r, vs)
			}
		}
		return &a, header
	}
	val := func(id VReg, r RealReg) *_vrState {
		return &_vrState{v: id.SetRegType(RegTypeInt), r: r}
	}
	t.Run("an outer loop's parameter goes, the header's stays", func(t *testing.T) {
		// Every register is taken: the loop's temporaries need two, which the values it does not use give
		// from the last register down.
		blk := newMockBlock(1)
		used, mine, dead, outer := val(1, 1), val(2, 2), val(4, 4), val(5, 5)
		mine.isPhi, mine.defBlk = true, blk
		outer.isPhi, outer.defBlk = true, newMockBlock(0)
		a, header := setup(blk, []RealReg{1, 2, 4, 5}, []*_vrState{used, mine, outer}, []int32{4, 0, loopExitDistance + 3})
		a.state.useRealReg(4, dead)
		a.preloadLoopLiveIns(nil, nil, blk, header, 0)
		require.Equal(t, RealRegInvalid, outer.r)
		require.Equal(t, RealRegInvalid, dead.r)
		require.Equal(t, RealReg(1), used.r)
		require.Equal(t, RealReg(2), mine.r)
	})
	t.Run("the header's parameters take registers", func(t *testing.T) {
		// One register holds a value the loop does not use and the rest are free: enough for the loop's
		// temporaries, until the header's three parameters take three of them.
		regs := make([]RealReg, 0, loopFreeRegs+3)
		for r := RealReg(1); len(regs) < cap(regs); r++ {
			regs = append(regs, r)
		}
		blk := newMockBlock(1)
		unused := val(1, 1)
		live, dists := []*_vrState{unused}, []int32{loopExitDistance}
		for i := range 3 {
			p := val(VReg(10+i), RealRegInvalid)
			p.isPhi, p.defBlk = true, blk
			live, dists = append(live, p), append(dists, 1)
		}
		a, header := setup(blk, regs, live, dists)
		a.preloadLoopLiveIns(nil, nil, blk, header, 0)
		require.Equal(t, RealRegInvalid, unused.r)

		// Without them, it keeps its register.
		unused = val(1, 1)
		a, header = setup(blk, regs, []*_vrState{unused}, []int32{loopExitDistance})
		a.preloadLoopLiveIns(nil, nil, blk, header, 0)
		require.Equal(t, RealReg(1), unused.r)
	})
}

func TestAllocator_edgesOf(t *testing.T) {
	b0, b1, b2 := newMockBlock(0), newMockBlock(1), newMockBlock(2)
	b1.addPred(b0)
	b2.addPred(b0)
	b2.addPred(b1)
	b2.succs = append(b2.succs, nil) // The return block.
	f := newMockFunction(b0, b1, b2)

	a := _newAllocator(&RegisterInfo{})
	st := func(b *mockBlock) *blockState[*mockInstr, *mockBlock, *mockFunction] {
		return a.getOrAllocateBlockState(b.ID())
	}
	type e = edge[*mockInstr, *mockBlock, *mockFunction]
	succs, preds := a.edgesOf(f, b0, st(b0))
	require.Equal(t, []e{{blk: b1, st: st(b1)}, {blk: b2, st: st(b2)}}, succs)
	require.Equal(t, 0, len(preds))
	succs, preds = a.edgesOf(f, b2, st(b2))
	require.Equal(t, []e{{}}, succs)
	require.Equal(t, []e{{blk: b0, st: st(b0)}, {blk: b1, st: st(b1)}}, preds)

	// They are recorded once: the CFG does not change while it is allocated.
	b0.succs = nil
	succs, _ = a.edgesOf(f, b0, st(b0))
	require.Equal(t, 2, len(succs))
	// Appending to what one returns does not overwrite the next block's.
	grown := append(succs, e{blk: b2})
	require.Equal(t, b2, grown[2].blk)
	_, preds = a.edgesOf(f, b2, st(b2))
	require.Equal(t, b0, preds[0].blk)
}

func TestAllocator_Reserve(t *testing.T) {
	a := _newAllocator(&RegisterInfo{
		AllocatableRegisters: [NumRegType][]RealReg{RegTypeInt: {1, 2, 3, 4, 5}},
		CalleeSavedRegisters: NewRegSet(2, 4),
	})
	require.Equal(t, []RealReg{1, 2, 3, 4, 5}, a.allRegs[RegTypeInt])
	require.Equal(t, []RealReg{1, 3, 5, 2, 4}, a.leafRegs[RegTypeInt])

	a.Reserve(NewRegSet(2, 5))
	require.Equal(t, []RealReg{1, 3, 4}, a.allRegs[RegTypeInt])
	require.Equal(t, []RealReg{1, 3, 4}, a.leafRegs[RegTypeInt])
	require.Equal(t, NewRegSet(1, 3, 4), a.allocatableSet)

	a.Reserve(0)
	require.Equal(t, []RealReg{1, 2, 3, 4, 5}, a.allRegs[RegTypeInt])
	require.Equal(t, []RealReg{1, 3, 5, 2, 4}, a.leafRegs[RegTypeInt])
	require.Equal(t, NewRegSet(1, 2, 3, 4, 5), a.allocatableSet)
}

func TestAllocator_determineCalleeSavedRealRegs(t *testing.T) {
	realRegToVReg := make([]VReg, 6)
	for r := range realRegToVReg {
		realRegToVReg[r] = FromRealReg(RealReg(r), RegTypeInt)
	}
	a := _newAllocator(&RegisterInfo{
		AllocatableRegisters:    [NumRegType][]RealReg{RegTypeInt: {1, 2, 3, 4, 5}},
		CalleeSavedRegisters:    NewRegSet(2, 3, 4, 5),
		CalleeSavedArgRegisters: NewRegSet(4, 5),
		RealRegToVReg:           realRegToVReg,
	})
	f := newMockFunction()

	a.state.allocatedRegSet = NewRegSet(1, 2, 4, 5)
	a.state.writtenRegSet = NewRegSet(5)
	a.determineCalleeSavedRealRegs(f)
	require.Equal(t, []VReg{realRegToVReg[2], realRegToVReg[5]}, f.clobbered)

	// A function a throw may resume saves every callee-saved register, written or not.
	a.releaseCalleeSavedRegs(RealRegInvalid)
	a.determineCalleeSavedRealRegs(f)
	require.Equal(t, []VReg{realRegToVReg[2], realRegToVReg[3], realRegToVReg[4], realRegToVReg[5]}, f.clobbered)

	// But not the reserved ones, which the backend keeps: an epilogue restoring one would undo what the
	// backend set it to for a tail call.
	a.Reserve(NewRegSet(4, 5))
	a.determineCalleeSavedRealRegs(f)
	require.Equal(t, []VReg{realRegToVReg[2], realRegToVReg[3]}, f.clobbered)
}

func Test_feedTarget(t *testing.T) {
	v, p, q := &_vrState{v: VReg(10)}, &_vrState{v: VReg(11)}, &_vrState{v: VReg(12)}
	for _, tc := range []struct {
		name               string
		feeds, feeds2, exp *_vrState
		many               bool
	}{
		{name: "none"},
		{name: "itself", feeds: v},
		{name: "one", feeds: p, exp: p},
		{name: "itself first", feeds: v, feeds2: p, exp: p},
		{name: "itself second", feeds: p, feeds2: v, exp: p},
		{name: "two", feeds: p, feeds2: q},
		{name: "more", feeds: v, feeds2: p, many: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v.feeds, v.feeds2, v.feedsMany = tc.feeds, tc.feeds2, tc.many
			require.Equal(t, tc.exp, feedTarget(v))
		})
	}
}

func TestAllocator_recordFeed_many(t *testing.T) {
	a := _newAllocator(&RegisterInfo{})
	blk := newMockBlock(0)
	src := VReg(10).SetRegType(RegTypeInt)
	for i, dst := range []VReg{11, 12, 11, 13} {
		a.recordFeed(blk, dst.SetRegType(RegTypeInt), 1, []VReg{src})
		vs := a.state.getVRegState(src.ID())
		require.Equal(t, i == 3, vs.feedsMany, "after the copy into v%d", dst)
	}
	require.Equal(t, 1, len(a.feeders))
}

// Test_liveWhereDefined_sameBlock covers what rules two values out of one slot before any dominance
// question: two parameters of one block are both defined on each edge into it, and a value copied into
// another of a parameter's block's parameters is live where the copy into the parameter defines it.
func Test_liveWhereDefined_sameBlock(t *testing.T) {
	a := _newAllocator(&RegisterInfo{})
	f, h, k := newMockFunction(), newMockBlock(1), newMockBlock(2)
	p := &_vrState{v: VReg(10), isPhi: true, defBlk: h}
	q := &_vrState{v: VReg(11), isPhi: true, defBlk: h}
	d := &_vrState{v: VReg(12), isPhi: true, defBlk: k}
	other := &_vrState{v: VReg(13), isPhi: true, defBlk: k}
	require.True(t, a.liveWhereDefined(f, p, q), "parameters of one block")

	p.feeds, p.feeds2 = p, other
	require.True(t, a.liveWhereDefined(f, p, d), "copied into another parameter of d's block")

	p.feeds2, p.feedsMany = d, true
	require.True(t, a.liveWhereDefined(f, p, d), "copied into more values than are recorded")
}

func Test_slotRoot(t *testing.T) {
	a, p, d := &_vrState{v: VReg(10)}, &_vrState{v: VReg(11)}, &_vrState{v: VReg(12)}
	require.Equal(t, d, slotRoot(d))
	a.slotOf, p.slotOf = p, d
	require.Equal(t, d, slotRoot(a))
	require.Equal(t, d, slotRoot(p))
}
