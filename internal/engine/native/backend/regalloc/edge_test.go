package regalloc

import (
	"math/rand/v2"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// edgeFixture is a block jumping to succ, whose start is allocated, after a run of copies into succ's
// parameters as moveVarEdges sequences them, and constants loaded into the rest.
type edgeFixture struct {
	a          *_allocator
	f          *mockFunction
	blk, succ  *mockBlock
	succSt     *_blockState
	instrs     []*mockInstr
	recs       []instrRecord
	phis       []*_vrState
	src        map[*_vrState]*_vrState
	constant   map[*_vrState]bool
	nextID     VRegID
	regs       []RealReg
	regContent map[RealReg]*_vrState
}

func newEdgeFixture(regs []RealReg) *edgeFixture {
	a := _newAllocator(&RegisterInfo{AllocatableRegisters: [NumRegType][]RealReg{RegTypeInt: regs}})
	a.state.reset()
	x := &edgeFixture{
		a: &a, f: &mockFunction{}, blk: newMockBlock(0), succ: newMockBlock(1), regs: regs, nextID: 1000,
		src: map[*_vrState]*_vrState{}, constant: map[*_vrState]bool{},
	}
	x.succSt = a.getOrAllocateBlockState(1)
	x.succSt.startFromPredIndex = 0
	a.state.currentBlockID = 0
	return x
}

func (x *edgeFixture) value() *_vrState {
	x.nextID++
	return x.a.state.getOrAllocateVRegState(VReg(x.nextID).SetRegType(RegTypeInt))
}

func (x *edgeFixture) phi() *_vrState {
	p := x.value()
	p.isPhi, p.defBlk = true, x.succ
	x.phis = append(x.phis, p)
	return p
}

// build lays out the block: its label, the copies passing each phi its src, sequenced as moveVarEdges
// sequences them, the constants, then the jump. A value is used where the copies read it, and a value in
// liveOut lives out of the block.
func (x *edgeFixture) build(liveOut []*_vrState) {
	s := &x.a.state
	copyInstr := func(dst, src *_vrState) {
		x.instrs = append(x.instrs, newMockInstr().use(src.v).def(dst.v).asCopy())
	}
	x.instrs = append(x.instrs, newMockInstr())
	type pass struct{ src, dst *_vrState }
	var pending, self []pass
	for _, p := range x.phis {
		switch {
		case x.constant[p]:
		case x.src[p] == p:
			self = append(self, pass{p, p})
		default:
			pending = append(pending, pass{x.src[p], p})
		}
	}
	for len(pending) > 0 {
		var rest []pass
		for i, e := range pending {
			read := false
			for _, o := range pending[i+1:] {
				read = read || o.src == e.dst
			}
			for _, o := range rest {
				read = read || o.src == e.dst
			}
			if read {
				rest = append(rest, e)
				continue
			}
			copyInstr(e.dst, e.src)
		}
		if len(rest) == len(pending) {
			aside := x.value()
			copyInstr(aside, rest[0].dst)
			for i := range rest {
				if rest[i].src == rest[0].dst {
					rest[i].src = aside
				}
			}
		}
		pending = rest
	}
	for _, e := range self {
		copyInstr(e.dst, e.src)
	}
	for _, p := range x.phis {
		if x.constant[p] {
			x.instrs = append(x.instrs, newMockInstr().def(p.v))
		}
	}
	x.instrs = append(x.instrs, newMockInstr())
	x.blk = newMockBlock(0, x.instrs...)

	a := x.a
	a.useBuf, a.useEnds = a.useBuf[:0], a.useEnds[:0]
	for i, in := range x.instrs {
		for _, u := range in.uses {
			st := s.getVRegState(u.ID())
			st.lastUse, st.lastUseUpdatedAtBlockID = programCounter(i), 0
		}
		a.useBuf = append(a.useBuf, in.uses...)
		a.useEnds = append(a.useEnds, int32(len(a.useBuf)))
	}
	for _, v := range liveOut {
		v.lastUse, v.lastUseUpdatedAtBlockID = programCounterLiveOut, 0
	}
	x.recs = x.recs[:0]
	for i := len(x.instrs) - 1; i >= 0; i-- {
		in := x.instrs[i]
		rec := instrRecord{copy: in.isCopy, usesEnd: a.useEnds[i]}
		if len(in.defs) == 1 {
			rec.def = in.defs[0]
		}
		x.recs = append(x.recs, rec)
	}
	x.regContent = map[RealReg]*_vrState{}
	s.regsInUse.range_(func(r RealReg, v *_vrState) { x.regContent[r] = v })
}

// resolve runs the edge out of the block the way allocBlock does, and reports whether resolveEdge took it.
func (x *edgeFixture) resolve(t *testing.T) bool {
	at, end := x.a.edgeRun(0, edge[*mockInstr, *mockBlock, *mockFunction]{blk: x.succ, st: x.succSt}, x.recs)
	require.Equal(t, 1, at)
	if !x.a.resolveEdge(x.f, x.blk, edge[*mockInstr, *mockBlock, *mockFunction]{blk: x.succ, st: x.succSt}, x.instrs[at], at, end, x.recs) {
		return false
	}
	for i := at; i < end; i++ {
		x.a.passOnEdge(x.succ, x.instrs[i], &x.recs[len(x.recs)-1-i], x.a.usesAt(i))
	}
	return true
}

// check runs what resolve inserted on a machine of x's registers, every value in its own slot, and
// requires that it leave every register succ starts with a value in holding it, the slot of every
// parameter succ starts without on the stack holding what it is passed, and the copies doing nothing.
func (x *edgeFixture) check(t *testing.T) {
	reg := map[RealReg]*_vrState{}
	for r, v := range x.regContent {
		reg[r] = v
	}
	slot := map[VRegID]*_vrState{}
	byID := func(id VRegID) *_vrState { return x.a.state.getVRegState(id) }
	allocatable := func(v VReg) {
		require.True(t, v.RealReg() >= x.regs[0] && v.RealReg() <= x.regs[len(x.regs)-1], "register %d", v.RealReg())
	}
	for _, op := range x.f.inserted {
		allocatable(op.a)
		switch op.kind {
		case 'm', 'x':
			// Nothing moves a register to itself.
			allocatable(op.b)
			require.NotEqual(t, op.a.RealReg(), op.b.RealReg())
		case 's':
			// Nothing stores a slot's own value back to it.
			had, ok := slot[op.a.ID()]
			if !ok {
				had = byID(op.a.ID())
			}
			require.NotEqual(t, had, reg[op.a.RealReg()])
		}
		switch op.kind {
		case 'm':
			reg[op.a.RealReg()] = reg[op.b.RealReg()]
		case 'x':
			reg[op.a.RealReg()], reg[op.b.RealReg()] = reg[op.b.RealReg()], reg[op.a.RealReg()]
		case 's':
			slot[op.a.ID()] = reg[op.a.RealReg()]
		case 'r':
			v, ok := slot[op.a.ID()]
			if !ok {
				v = byID(op.a.ID())
			}
			reg[op.a.RealReg()] = v
		}
	}
	x.succSt.startRegs.range_(func(r RealReg, v *_vrState) {
		if x.constant[v] {
			require.False(t, x.a.state.regsInUse.has(r), "a constant's register is left free")
			return
		}
		want := v
		if v.isPhi {
			want = x.src[v]
		}
		require.Equal(t, want.v, reg[r].v, "register %d", r)
		require.Equal(t, v, x.a.state.regsInUse.get(r))
	})
	require.Equal(t, x.succSt.startRegs.mask&^x.constRegs(), x.a.state.regsInUse.mask)
	for _, p := range x.phis {
		if x.constant[p] || !p.desiredLoc.stack() {
			continue
		}
		got, ok := slot[p.v.ID()]
		if !ok {
			got = p
		}
		require.Equal(t, x.src[p].v, got.v, "slot of v%d", p.v.ID())
	}
	for _, in := range x.instrs {
		if in.isCopy {
			require.Equal(t, in.uses[0].RealReg(), in.defs[0].RealReg())
		}
	}
}

func (x *edgeFixture) constRegs() (m uint64) {
	x.succSt.startRegs.range_(func(r RealReg, v *_vrState) {
		if x.constant[v] {
			m |= 1 << r
		}
	})
	return
}

// start puts v where succ starts with it: in r, or, with RealRegInvalid, on the stack.
func (x *edgeFixture) start(v *_vrState, r RealReg) {
	if r != RealRegInvalid {
		x.succSt.startRegs.add(r, v)
		v.desiredLoc = newDesiredLocReg(r)
	} else if v.isPhi {
		v.desiredLoc = desiredLocStack
	}
}

func TestAllocator_resolveEdge_random(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 5))
	var resolved, swaps, tmps int
	for range 20000 {
		var regs []RealReg
		for r := RealReg(1); r <= RealReg(2+rng.IntN(6)); r++ {
			regs = append(regs, r)
		}
		x := newEdgeFixture(regs)
		for range 1 + rng.IntN(len(regs)+2) {
			x.phi()
		}
		pool := append([]*_vrState{}, x.phis...)
		for range rng.IntN(len(regs) + 1) {
			pool = append(pool, x.value())
		}
		rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
		for i, r := range regs {
			if i < len(pool) && rng.IntN(4) > 0 {
				x.a.state.useRealReg(r, pool[i])
			}
		}
		for _, p := range x.phis {
			if rng.IntN(6) == 0 {
				x.constant[p] = true
			} else {
				x.src[p] = pool[rng.IntN(len(pool))]
			}
		}
		// succ starts with a register each for some of the parameters and of the other values, and every
		// parameter without one on the stack.
		perm := rng.Perm(len(regs))
		order := rng.Perm(len(pool))
		k := 0
		var liveOut []*_vrState
		for _, i := range order {
			v := pool[i]
			if k < len(regs) && rng.IntN(3) > 0 {
				x.start(v, regs[perm[k]])
				k++
				if !v.isPhi {
					liveOut = append(liveOut, v)
				}
			} else {
				x.start(v, RealRegInvalid)
			}
		}
		x.build(liveOut)
		if !x.resolve(t) {
			// Declining changes nothing.
			require.Equal(t, 0, len(x.f.inserted))
			after := map[RealReg]*_vrState{}
			x.a.state.regsInUse.range_(func(r RealReg, v *_vrState) { after[r] = v })
			require.Equal(t, x.regContent, after)
			for _, p := range x.phis {
				require.True(t, p.edgeSrc == nil && p.edge == 0)
			}
			require.Equal(t, 0, len(x.a.edgeDefs))
			continue
		}
		resolved++
		for _, op := range x.f.inserted {
			switch op.kind {
			case 'x':
				swaps++
			case 'm':
				if !x.succSt.startRegs.has(op.a.RealReg()) {
					tmps++
				}
			}
		}
		x.check(t)
	}
	// Most edges are resolved, and some need a swap or a free register to break a cycle.
	require.True(t, resolved > 12000, "%d resolved", resolved)
	require.True(t, swaps > 0)
	require.True(t, tmps > 0)
}

func TestAllocator_resolveEdge_declines(t *testing.T) {
	t.Run("a register holding itself", func(t *testing.T) {
		x := newEdgeFixture([]RealReg{1, 2})
		p, v := x.phi(), x.value()
		x.a.state.useRealReg(1, v)
		rs := &x.a.state.realRegStates[2]
		rs.v = FromRealReg(2, RegTypeInt)
		x.a.state.useRealReg(2, rs)
		x.src[p] = v
		x.start(p, 2)
		x.build(nil)
		require.False(t, x.resolve(t))
		require.Equal(t, 0, len(x.f.inserted))
	})
	t.Run("a slot to slot move with no register free", func(t *testing.T) {
		x := newEdgeFixture([]RealReg{1})
		p, q, v := x.phi(), x.phi(), x.value()
		x.src[p], x.src[q] = v, q
		x.start(p, RealRegInvalid)
		x.start(q, 1)
		x.build(nil)
		require.False(t, x.resolve(t))

		// With a register free, the value goes through it.
		x = newEdgeFixture([]RealReg{1, 2})
		p, q, v = x.phi(), x.phi(), x.value()
		x.src[p], x.src[q] = v, q
		x.start(p, RealRegInvalid)
		x.start(q, 1)
		x.build(nil)
		require.True(t, x.resolve(t))
		x.check(t)
		require.Equal(t, []byte{'r', 's', 'r'}, kinds(x.f.inserted))
	})
	t.Run("a float cycle with no register to break it", func(t *testing.T) {
		a := _newAllocator(&RegisterInfo{AllocatableRegisters: [NumRegType][]RealReg{RegTypeFloat: {1, 2}}})
		a.state.reset()
		v1 := a.state.getOrAllocateVRegState(VReg(1001).SetRegType(RegTypeFloat))
		v2 := a.state.getOrAllocateVRegState(VReg(1002).SetRegType(RegTypeFloat))
		swap := []edgeMove[*mockInstr, *mockBlock, *mockFunction]{{val: v1, dst: v1, from: 1, to: 2}, {val: v2, dst: v2, from: 2, to: 1}}
		require.False(t, a.edgeSafe(swap, nil, NewRegSet(1, 2)))
		a = _newAllocator(&RegisterInfo{AllocatableRegisters: [NumRegType][]RealReg{RegTypeFloat: {1, 2, 3}}})
		require.True(t, a.edgeSafe(swap, nil, NewRegSet(1, 2)))
	})
}

func kinds(ops []mockOp) (k []byte) {
	for _, op := range ops {
		k = append(k, op.kind)
	}
	return
}

// layout makes instrs the block's, as livenessAnalysis and allocBlock record them.
func (x *edgeFixture) layout(instrs ...*mockInstr) {
	a := x.a
	x.instrs = instrs
	a.useBuf, a.useEnds = a.useBuf[:0], a.useEnds[:0]
	for i, in := range instrs {
		for _, u := range in.uses {
			if st := a.state.getVRegState(u.ID()); st.lastUse != programCounterLiveOut {
				st.lastUse, st.lastUseUpdatedAtBlockID = programCounter(i), 0
			}
		}
		a.useBuf = append(a.useBuf, in.uses...)
		a.useEnds = append(a.useEnds, int32(len(a.useBuf)))
	}
	x.recs = x.recs[:0]
	for i := len(instrs) - 1; i >= 0; i-- {
		in := instrs[i]
		rec := instrRecord{copy: in.isCopy, call: in.isCall, multiDef: len(in.defs) > 1, usesEnd: a.useEnds[i]}
		if len(in.defs) == 1 {
			rec.def = in.defs[0]
		}
		x.recs = append(x.recs, rec)
	}
}

func TestAllocator_edgeRun(t *testing.T) {
	type e = edge[*mockInstr, *mockBlock, *mockFunction]
	run := func(x *edgeFixture) (int, int) { return x.a.edgeRun(0, e{blk: x.succ, st: x.succSt}, x.recs) }
	label, jump := newMockInstr, newMockInstr
	cp := func(dst, src VReg) *mockInstr { return newMockInstr().use(src).def(dst).asCopy() }

	t.Run("the edge", func(t *testing.T) {
		// A copy aside, the copies into the parameters, a constant into the last: the edge is resolved
		// ahead of the first copy, and the copies end at the constant.
		x := newEdgeFixture([]RealReg{1})
		p, q, c, v, aside := x.phi(), x.phi(), x.phi(), x.value(), x.value()
		x.layout(label(), cp(aside.v, p.v), cp(p.v, q.v), cp(q.v, aside.v), cp(p.v, v.v), newMockInstr().def(c.v), jump())
		at, end := run(x)
		require.Equal(t, 1, at)
		require.Equal(t, 5, end)

		x.succSt.startFromPredIndex = -1
		at, _ = run(x)
		require.Equal(t, -1, at)
	})
	t.Run("the return block", func(t *testing.T) {
		x := newEdgeFixture([]RealReg{1})
		x.layout(label(), jump())
		at, _ := x.a.edgeRun(0, e{}, x.recs)
		require.Equal(t, -1, at)
	})
	t.Run("a block of only its label", func(t *testing.T) {
		x := newEdgeFixture([]RealReg{1})
		x.layout(label())
		at, _ := run(x)
		require.Equal(t, -1, at)

		// Nor is the label ever where the edge is resolved.
		c := x.phi()
		x.layout(label(), newMockInstr().def(c.v), jump())
		at, end := run(x)
		require.Equal(t, 1, at)
		require.Equal(t, 1, end)
	})
	t.Run("the run stops at what is not a copy into the successor", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mid  func(x *edgeFixture) *mockInstr
		}{
			{"a copy into a value the run does not read", func(x *edgeFixture) *mockInstr {
				return cp(x.value().v, x.value().v)
			}},
			{"a copy into a value live out", func(x *edgeFixture) *mockInstr {
				v := x.value()
				v.lastUse, v.lastUseUpdatedAtBlockID = programCounterLiveOut, 0
				return cp(v.v, x.value().v)
			}},
			{"a copy into another block's parameter", func(x *edgeFixture) *mockInstr {
				v := x.value()
				v.isPhi, v.defBlk = true, x.blk
				return cp(v.v, x.value().v)
			}},
			{"a copy from a register", func(x *edgeFixture) *mockInstr {
				return cp(x.phi().v, FromRealReg(1, RegTypeInt))
			}},
			{"a copy into a register", func(x *edgeFixture) *mockInstr {
				return cp(FromRealReg(1, RegTypeInt), x.value().v)
			}},
			{"a copy into a value used before it", func(x *edgeFixture) *mockInstr {
				v := x.value()
				v.lastUse, v.lastUseUpdatedAtBlockID = 0, 0
				return cp(v.v, x.value().v)
			}},
			{"an instruction not a copy", func(x *edgeFixture) *mockInstr {
				return newMockInstr().use(x.value().v).def(x.value().v)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				x := newEdgeFixture([]RealReg{1})
				p, q := x.phi(), x.phi()
				x.layout(label(), tc.mid(x), cp(p.v, x.value().v), cp(q.v, x.value().v), jump())
				at, end := run(x)
				require.Equal(t, 2, at)
				require.Equal(t, 4, end)
			})
		}
	})
	t.Run("the trailing instructions", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tail func(x *edgeFixture) *mockInstr
		}{
			{"a call", func(x *edgeFixture) *mockInstr { return newMockInstr().asCall() }},
			{"two definitions", func(x *edgeFixture) *mockInstr { return newMockInstr().def(x.value().v, x.value().v) }},
			{"a use", func(x *edgeFixture) *mockInstr { return newMockInstr().use(x.value().v) }},
			{"a register written", func(x *edgeFixture) *mockInstr { return newMockInstr().def(FromRealReg(1, RegTypeInt)) }},
			{"a value defined", func(x *edgeFixture) *mockInstr { return newMockInstr().def(x.value().v) }},
			{"another block's parameter defined", func(x *edgeFixture) *mockInstr {
				v := x.value()
				v.isPhi, v.defBlk = true, x.blk
				return newMockInstr().def(v.v)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Past it, there is nothing to resolve the edge ahead of but the jump.
				x := newEdgeFixture([]RealReg{1})
				p := x.phi()
				x.layout(label(), cp(p.v, x.value().v), tc.tail(x), jump())
				at, end := run(x)
				require.Equal(t, 3, at)
				require.Equal(t, 3, end)
			})
		}
	})
}

func TestAllocator_resolveEdge_slots(t *testing.T) {
	t.Run("a value spilled to the slot of the parameter passed it", func(t *testing.T) {
		// It is there already, so nothing stores it, and it is marked spilled, for its definition to
		// store it. The parameter in a register is reloaded from the slot it shares, and not stored back.
		x := newEdgeFixture([]RealReg{1})
		p, q, v, w := x.phi(), x.phi(), x.value(), x.value()
		v.slotOf, w.slotOf = p, q
		x.src[p], x.src[q] = v, w
		x.start(p, RealRegInvalid)
		x.start(q, 1)
		x.build(nil)
		require.True(t, x.resolve(t))
		require.Equal(t, []byte{'r'}, kinds(x.f.inserted))
		require.True(t, v.spilled && w.spilled)
		require.Nil(t, q.phiDefInstList)
	})
	t.Run("a parameter passed itself", func(t *testing.T) {
		x := newEdgeFixture([]RealReg{1})
		q := x.phi()
		x.a.state.useRealReg(1, q)
		x.src[q] = q
		x.start(q, 1)
		x.build(nil)
		require.True(t, x.resolve(t))
		require.Equal(t, 0, len(x.f.inserted))
		require.Nil(t, q.phiDefInstList)
	})
	t.Run("a parameter passed another value", func(t *testing.T) {
		// Its copy defines it, so it is stored after that if it spills.
		x := newEdgeFixture([]RealReg{1})
		q, v := x.phi(), x.value()
		x.src[q] = v
		x.start(q, 1)
		x.build(nil)
		require.True(t, x.resolve(t))
		require.NotNil(t, q.phiDefInstList)
		require.Equal(t, x.instrs[1], q.phiDefInstList.instr)
		require.Equal(t, RealReg(1), q.phiDefInstList.v.RealReg())
	})
}
