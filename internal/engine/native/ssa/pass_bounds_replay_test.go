package ssa

import (
	"fmt"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// replayTestFunc builds a function of one block that accesses memory through the 32-bit addresses p and q,
// its parameters after the context, which holds the memory's length at 8, its base at 16, and another
// memory's length at 24. Each check has a source offset of its own, counted from 100.
type replayTestFunc struct {
	b                *builder
	ctx, p, q        Value
	memLen, otherLen Value
	memBase          Value
	checks           []*Instruction
}

func newReplayTestFunc() *replayTestFunc {
	b := NewBuilder().(*builder)
	entry := b.AllocateBasicBlock()
	f := &replayTestFunc{b: b}
	f.ctx, f.p, f.q = entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32), entry.AddParam(b, TypeI32)
	b.SetCurrentBlock(entry)
	f.memLen = b.AllocateInstruction().AsLoad(f.ctx, 8, TypeI64).Insert(b).Return()
	f.memBase = b.AllocateInstruction().AsLoad(f.ctx, 16, TypeI64).Insert(b).Return()
	f.otherLen = b.AllocateInstruction().AsLoad(f.ctx, 24, TypeI64).Insert(b).Return()
	return f
}

// addr checks size bytes at offset from base against memLen, and returns the address of base in the memory.
func (f *replayTestFunc) addr(memLen, base Value, offset uint32, size uint64) Value {
	check := insertMemoryBoundsCheck(f.b, f.ctx, memLen, base, uint64(offset)+size)
	check.sourceOffset = SourceOffset(100 + len(f.checks))
	f.checks = append(f.checks, check)
	ext := f.b.AllocateInstruction().AsUExtend(base, 32, 64).Insert(f.b).Return()
	return f.b.AllocateInstruction().AsIadd(f.memBase, ext).Insert(f.b).Return()
}

func (f *replayTestFunc) store(base Value, offset uint32, v Value) {
	f.b.AllocateInstruction().AsStore(OpcodeStore, v, f.addr(f.memLen, base, offset, 8), offset).Insert(f.b)
}

func (f *replayTestFunc) load(base Value, offset uint32) Value {
	return f.b.AllocateInstruction().AsLoad(f.addr(f.memLen, base, offset, 8), offset, TypeI64).Insert(f.b).Return()
}

func (f *replayTestFunc) k(v uint64) Value {
	return f.b.AllocateInstruction().AsIconst64(v).Insert(f.b).Return()
}

// barrier is an instruction a replay does not copy: a trap of another kind, where v is zero.
func (f *replayTestFunc) barrier(v Value) {
	zero := f.b.AllocateInstruction().AsIcmp(v, f.k(0), IntegerCmpCondEqual).Insert(f.b).Return()
	f.b.AllocateInstruction().AsExitIfTrueWithCode(f.ctx, zero, nativeapi.ExitCodeIntegerDivisionByZero).Insert(f.b)
}

func (f *replayTestFunc) done() *replayTestFunc {
	f.b.AllocateInstruction().AsReturn(ValuesNil).Insert(f.b)
	f.b.Seal(f.b.entryBlk())
	passCalculateImmediateDominators(f.b)
	return f
}

// run interprets the function, and returns what it did that can be observed: its stores in order, and
// how it ended, a trap telling its code and its place in the source.
func (f *replayTestFunc) run(t *testing.T, memLen uint64, p, q uint32) string {
	const base, otherLen = 1 << 40, 12
	b := f.b
	mem := map[uint64]uint64{}
	vals := map[Value]uint64{f.ctx: 1 << 50, f.p: uint64(p), f.q: uint64(q)}
	trace := ""
	blk := b.entryBlk()
	for steps := 0; ; steps++ {
		require.True(t, steps < 100)
		var next *basicBlock
		for cur := blk.rootInstr; cur != nil && next == nil; cur = cur.next {
			arg := func(v Value) uint64 {
				got, ok := vals[b.resolveAlias(v)]
				require.True(t, ok, "%s uses a value not computed", cur.Format(b))
				return got
			}
			var r uint64
			switch cur.opcode {
			case OpcodeIconst:
				r = cur.ConstantVal()
			case OpcodeUExtend:
				r = uint64(uint32(arg(cur.v)))
			case OpcodeIadd:
				r = arg(cur.v) + arg(cur.v2)
			case OpcodeIsub:
				r = arg(cur.v) - arg(cur.v2)
			case OpcodeBor:
				r = arg(cur.v) | arg(cur.v2)
			case OpcodeIcmp:
				x, y, cond := cur.IcmpData()
				var is bool
				switch cond {
				case IntegerCmpCondEqual:
					is = arg(x) == arg(y)
				case IntegerCmpCondUnsignedLessThan:
					is = arg(x) < arg(y)
				case IntegerCmpCondUnsignedGreaterThan:
					is = arg(x) > arg(y)
				case IntegerCmpCondUnsignedGreaterThanOrEqual:
					is = arg(x) >= arg(y)
				case IntegerCmpCondSignedLessThan:
					is = int64(arg(x)) < int64(arg(y))
				default:
					t.Fatalf("unexpected %s", cur.Format(b))
				}
				if is {
					r = 1
				}
			case OpcodeLoad:
				ptr, offset, _ := cur.LoadData()
				switch at := arg(ptr) + uint64(offset); at {
				case 1<<50 + 8:
					r = memLen
				case 1<<50 + 16:
					r = base
				case 1<<50 + 24:
					r = otherLen
				default:
					require.True(t, at >= base && at+8 <= base+memLen, "%s reads out of bounds", cur.Format(b))
					r = mem[at] + at
				}
			case OpcodeStore:
				v, ptr, offset, _ := cur.StoreData()
				at := arg(ptr) + uint64(offset)
				require.True(t, at >= base && at+8 <= base+memLen, "%s writes out of bounds", cur.Format(b))
				mem[at] = arg(v)
				trace += fmt.Sprintf("[%d]=%d ", at-base, arg(v))
			case OpcodeExitIfTrueWithCode:
				if _, c, code := cur.ExitIfTrueWithCodeData(); arg(c) != 0 {
					return trace + fmt.Sprintf("trap %d at %d", code, cur.sourceOffset)
				}
			case OpcodeExitWithCode:
				_, code := cur.ExitWithCodeData()
				return trace + fmt.Sprintf("trap %d at %d", code, cur.sourceOffset)
			case OpcodeBrnz:
				if arg(cur.v) != 0 {
					next = b.basicBlock(BasicBlockID(cur.rValue))
				}
			case OpcodeJump:
				next = b.basicBlock(BasicBlockID(cur.rValue))
			case OpcodeReturn:
				return trace + "return"
			default:
				t.Fatalf("unexpected %s", cur.Format(b))
			}
			if cur.rValue.Valid() {
				vals[cur.rValue] = r
			}
		}
		require.NotNil(t, next, "%s ends without a branch", blk.Name())
		blk = next
	}
}

// replays returns the replay blocks of the function, in the order of the blocks.
func (f *replayTestFunc) replays() (blks []*basicBlock) {
	for blk := f.b.blockIteratorBegin(); blk != nil; blk = f.b.blockIteratorNext() {
		if blk.replaysBounds {
			blks = append(blks, blk)
		}
	}
	return
}

// hotChecks counts the bounds checks that trap outside the replays, and the branches to those.
func (f *replayTestFunc) hotChecks() (traps, branches int) {
	for _, blk := range f.b.reversePostOrderedBasicBlocks {
		if blk.replaysBounds {
			continue
		}
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if isBoundsCheck(cur) {
				traps++
			} else if _, ok := f.b.boundsCondition(cur); ok {
				branches++
			}
		}
	}
	return
}

func TestPassReplayBoundsChecks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(f *replayTestFunc)
		// replays is how many replays the pass makes, and traps how many checks still trap where none failed.
		replays, traps int
	}{
		{
			name: "pair",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(11))
				f.store(f.p, 8, f.k(22))
			},
			replays: 1,
		},
		{
			name: "three stores",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.store(f.p, 8, f.k(2))
				f.store(f.p, 16, f.k(3))
			},
			replays: 1,
		},
		{
			name: "three stores, one below the first's ceiling",
			build: func(f *replayTestFunc) {
				f.store(f.p, 8, f.k(1))
				f.store(f.p, 0, f.k(2))
				f.store(f.p, 16, f.k(3))
			},
			replays: 1,
		},
		{
			name: "a load of what was stored, stored again",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(5))
				v := f.b.AllocateInstruction().AsIadd(f.load(f.p, 0), f.k(1)).Insert(f.b).Return()
				f.store(f.p, 8, v)
				// What the checked part computed is still there after it.
				f.store(f.q, 0, v)
			},
			replays: 1, traps: 1,
		},
		{
			name: "another address checked between",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.store(f.q, 0, f.k(2))
				f.store(f.p, 8, f.k(3))
				f.store(f.q, 8, f.k(4))
			},
			// The check of q is copied with the rest, and is the first of a part of its own.
			replays: 2,
		},
		{
			name: "two parts",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.store(f.p, 8, f.k(2))
				f.barrier(f.memBase)
				f.store(f.q, 8, f.k(3))
				f.store(f.q, 16, f.k(4))
			},
			replays: 2,
		},
		{
			name: "a load after a store",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.store(f.q, 0, f.load(f.p, 8))
			},
			replays: 1, traps: 1,
		},
		{
			name: "a trap of another kind between",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.barrier(f.memBase)
				f.store(f.p, 8, f.k(2))
			},
			traps: 2,
		},
		{
			name: "a lower ceiling after",
			build: func(f *replayTestFunc) {
				f.store(f.p, 8, f.k(1))
				f.store(f.p, 0, f.k(2))
			},
			traps: 2,
		},
		{
			name: "another address",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.store(f.q, 8, f.k(2))
			},
			traps: 2,
		},
		{
			name: "another memory",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				f.addr(f.otherLen, f.p, 8, 8)
			},
			traps: 2,
		},
		{
			name: "too far apart",
			build: func(f *replayTestFunc) {
				f.store(f.p, 0, f.k(1))
				v := f.k(1)
				for range replayBoundsMax {
					v = f.b.AllocateInstruction().AsIadd(v, v).Insert(f.b).Return()
				}
				f.store(f.p, 8, v)
			},
			traps: 2,
		},
	} {
		for _, limit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, limit=%v", tc.name, limit), func(t *testing.T) {
				want, got := newReplayTestFunc(), newReplayTestFunc()
				tc.build(want)
				tc.build(got)
				want.done()
				got.done()
				passReplayBoundsChecksOpt(got.b)
				if limit {
					passLimitBoundsChecksOpt(got.b)
				}

				require.Equal(t, tc.replays, len(got.replays()))
				traps, branches := got.hotChecks()
				require.Equal(t, tc.traps, traps)
				require.Equal(t, tc.replays, branches)
				require.Equal(t, 1+2*tc.replays, len(got.b.reversePostOrderedBasicBlocks))

				// Every length around the accesses, with each address at, before and past its end, and at
				// the end of the 32-bit space.
				for memLen := uint64(0); memLen <= 48; memLen += 4 {
					for _, p := range []uint32{0, 4, 8, 12, 16, 20, 24, 32, 40, 44, 48, 1<<32 - 8, 1<<32 - 1} {
						for _, q := range []uint32{0, 8, 16, 24, 28, 32, 40, 48, 1<<32 - 16} {
							require.Equal(t, want.run(t, memLen, p, q), got.run(t, memLen, p, q), "memLen=%d p=%d q=%d", memLen, p, q)
						}
					}
				}
			})
		}
	}

	t.Run("blocks", func(t *testing.T) {
		f := newReplayTestFunc()
		f.store(f.p, 0, f.k(11))
		f.store(f.p, 8, f.k(22))
		b := f.b
		entry, ret := b.entryBlk(), b.allocateBasicBlock()
		b.AllocateInstruction().AsJump(ValuesNil, ret).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(ret)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(ret)
		passCalculateImmediateDominators(b)
		passReplayBoundsChecksOpt(b)

		require.Equal(t, 1, len(f.replays()))
		replay := f.replays()[0]
		require.Equal(t, 2, len(entry.success))
		require.Equal(t, replay, entry.success[0])
		rest := entry.success[1]
		require.Equal(t, replay, entry.unlikelySucc)
		require.Equal(t, []*basicBlock{entry, rest, ret, replay}, b.reversePostOrderedBasicBlocks)
		require.Equal(t, OpcodeJump, entry.Tail().opcode)
		require.Equal(t, OpcodeBrnz, entry.Tail().prev.opcode)
		_, _, ceil, _, _, ok := memoryBoundsConditionParts(b, entry.Tail().prev.v)
		require.True(t, ok)
		require.Equal(t, uint64(16), ceil)

		// The block that follows took the way out, and the edge with it.
		require.Equal(t, []*basicBlock{ret}, rest.success)
		require.Equal(t, 1, len(ret.preds))
		require.Equal(t, rest, ret.preds[0].blk)
		require.Equal(t, rest.Tail(), ret.preds[0].branch)
		require.Equal(t, entry, rest.singlePred)
		require.Equal(t, entry, b.dominators[rest.id])
		require.Equal(t, entry, b.dominators[replay.id])
		require.Equal(t, rest, b.dominators[ret.id])
		require.Equal(t, 0, len(replay.success))
		stores := 0
		for cur := rest.rootInstr; cur != nil; cur = cur.next {
			require.False(t, isBoundsCheck(cur))
			if cur.opcode == OpcodeStore {
				stores++
			}
		}
		require.Equal(t, 2, stores)

		// The replay checks the first access as it was, stores, and traps as the second did.
		var effects []*Instruction
		for cur := replay.rootInstr; cur != nil; cur = cur.next {
			if cur.sideEffect() != sideEffectNone {
				effects = append(effects, cur)
			}
		}
		require.Equal(t, 3, len(effects))
		_, _, ceil, _, _, ok = memoryBoundsCheckParts(b, effects[0])
		require.True(t, ok)
		require.Equal(t, uint64(8), ceil)
		require.Equal(t, SourceOffset(100), effects[0].sourceOffset)
		require.Equal(t, OpcodeStore, effects[1].opcode)
		require.Equal(t, OpcodeExitWithCode, effects[2].opcode)
		_, code := effects[2].ExitWithCodeData()
		require.Equal(t, nativeapi.ExitCodeMemoryOutOfBounds, code)
		require.Equal(t, SourceOffset(101), effects[2].sourceOffset)
		require.Nil(t, effects[2].next)
	})

	// requireOrderAndDominators checks the order of the blocks and their dominators, as the pass left
	// them, against the function's edges and against computing both again.
	requireOrderAndDominators := func(t *testing.T, b *builder, blocks int) {
		order := append([]*basicBlock{}, b.reversePostOrderedBasicBlocks...)
		require.Equal(t, blocks, len(order))
		at, doms := map[*basicBlock]int{}, map[*basicBlock]*basicBlock{}
		for i, blk := range order {
			require.Equal(t, int32(i), blk.reversePostOrder)
			at[blk], doms[blk] = i, b.dominators[blk.id]
		}
		require.Equal(t, blocks, len(at))
		hot := true
		for i, blk := range order {
			// The replays come after all the others.
			require.True(t, hot || blk.replaysBounds)
			hot = !blk.replaysBounds
			for _, succ := range blk.success {
				// Each edge goes forward, or back to a block that dominates where it comes from.
				require.True(t, at[succ] > i || b.isDominatedBy(blk, succ), "%s to %s", blk.Name(), succ.Name())
			}
			for _, pred := range blk.preds {
				require.True(t, b.isDominatedBy(pred.blk, doms[blk]), "%s from %s", blk.Name(), pred.blk.Name())
			}
		}
		for _, blk := range order {
			blk.visited = 0
		}
		passCalculateImmediateDominators(b)
		require.Equal(t, blocks, len(b.reversePostOrderedBasicBlocks))
		for _, blk := range order {
			require.Equal(t, doms[blk], b.dominators[blk.id], "%s", blk.Name())
		}
	}
	pair := func(f *replayTestFunc, base Value) {
		f.store(base, 0, f.k(uint64(len(f.checks))))
		f.store(base, 8, f.k(uint64(len(f.checks))))
	}

	t.Run("blocks of a branch and a join", func(t *testing.T) {
		// Entry, both sides and the join each widen, the left side twice: what each block dominated,
		// the last of what it became does.
		build := func() *replayTestFunc {
			f := newReplayTestFunc()
			b := f.b
			entry, left, right, join := b.entryBlk(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
			pair(f, f.p)
			b.AllocateInstruction().AsBrnz(f.q, ValuesNil, left).Insert(b)
			b.AllocateInstruction().AsJump(ValuesNil, right).Insert(b)
			b.SetCurrentBlock(left)
			pair(f, f.q)
			f.barrier(f.memLen)
			pair(f, f.p)
			b.AllocateInstruction().AsJump(ValuesNil, join).Insert(b)
			b.SetCurrentBlock(right)
			pair(f, f.q)
			b.AllocateInstruction().AsJump(ValuesNil, join).Insert(b)
			b.SetCurrentBlock(join)
			f.store(f.p, 16, f.k(7))
			f.store(f.p, 24, f.k(8))
			b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
			for _, blk := range []*basicBlock{entry, left, right, join} {
				b.Seal(blk)
			}
			passCalculateImmediateDominators(b)
			return f
		}
		want, got := build(), build()
		passReplayBoundsChecksOpt(got.b)
		require.Equal(t, 5, len(got.replays()))
		traps, branches := got.hotChecks()
		require.Equal(t, 0, traps)
		require.Equal(t, 5, branches)
		for memLen := uint64(0); memLen <= 48; memLen += 4 {
			for _, p := range []uint32{0, 4, 8, 16, 20, 24, 32, 40, 1<<32 - 8} {
				for _, q := range []uint32{0, 8, 16, 28, 32, 40, 1<<32 - 16} {
					require.Equal(t, want.run(t, memLen, p, q), got.run(t, memLen, p, q), "memLen=%d p=%d q=%d", memLen, p, q)
				}
			}
		}
		requireOrderAndDominators(t, got.b, 4+2*5)
	})

	t.Run("blocks of a loop", func(t *testing.T) {
		// The header and the body, which widens twice, keep the loop: the edge back comes from the
		// last of what the body became, and the header's rest dominates the body and the way out.
		f := newReplayTestFunc()
		b := f.b
		entry, header, body, exit := b.entryBlk(), b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
		latch := b.allocateBasicBlock()
		b.AllocateInstruction().AsJump(ValuesNil, header).Insert(b)
		b.SetCurrentBlock(header)
		pair(f, f.p)
		b.AllocateInstruction().AsBrnz(f.q, ValuesNil, body).Insert(b)
		b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)
		b.SetCurrentBlock(body)
		pair(f, f.q)
		f.barrier(f.memLen)
		pair(f, f.p)
		b.AllocateInstruction().AsJump(ValuesNil, latch).Insert(b)
		b.SetCurrentBlock(latch)
		b.AllocateInstruction().AsJump(ValuesNil, header).Insert(b)
		b.SetCurrentBlock(exit)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		for _, blk := range []*basicBlock{entry, header, body, latch, exit} {
			b.Seal(blk)
		}
		passCalculateImmediateDominators(b)
		require.True(t, header.loopHeader)
		passReplayBoundsChecksOpt(b)
		require.Equal(t, 3, len(f.replays()))
		headerRest := header.success[1]
		require.Equal(t, headerRest, b.dominators[body.id])
		require.Equal(t, headerRest, b.dominators[exit.id])
		require.Equal(t, 2, len(header.preds))
		require.Equal(t, entry, header.preds[0].blk)
		require.Equal(t, latch, header.preds[1].blk)
		bodyRest := latch.preds[0].blk
		require.Equal(t, bodyRest, b.dominators[latch.id])
		require.Equal(t, body, b.dominators[b.dominators[bodyRest.id].id])
		requireOrderAndDominators(t, b, 5+2*3)
		require.True(t, header.loopHeader)
	})

	t.Run("limit", func(t *testing.T) {
		// Two pairs leave two checks at each ceiling: the branches compare with the limit as the traps do.
		f := newReplayTestFunc()
		f.store(f.p, 0, f.k(1))
		f.store(f.p, 8, f.k(2))
		f.barrier(f.memBase)
		f.store(f.q, 0, f.k(3))
		f.store(f.q, 8, f.k(4))
		f.done()
		passReplayBoundsChecksOpt(f.b)
		passLimitBoundsChecksOpt(f.b)
		checks := 0
		for _, blk := range f.b.reversePostOrderedBasicBlocks {
			for cur := blk.rootInstr; cur != nil; cur = cur.next {
				cond, ok := f.b.boundsCondition(cur)
				if !ok {
					continue
				}
				checks++
				x, _, c := f.b.InstructionOfValue(cond).IcmpData()
				require.Equal(t, IntegerCmpCondSignedLessThan, c)
				require.NotEqual(t, f.memLen, x)
			}
		}
		require.Equal(t, 4, checks)
	})
}
