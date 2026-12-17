package ssa

import (
	"fmt"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

// guardTestFunc is a loop of two iterations whose body looks a key up: it compares the tag at 32 in the
// context with the key, and where they match goes on through a block that only jumps to one that loads
// through the 32-bit address at 40, which a bounds check opens, while a miss leaves the loop for good. The
// context holds the memory's length at 8 and its base at 16.
type guardTestFunc struct {
	b                     *builder
	ctx, key              Value
	memLen, memBase       Value
	header, guard, in     *basicBlock
	body, out, done       *basicBlock
	check, branch, onward *Instruction
}

// guardTestOpts varies guardTestFunc: brnz branches with Brnz rather than Brz, outFirst has the branch go out
// rather than on, store has a store come before the check, outLoops a miss go back to the loop's header,
// zeroKey the tag compare with zero, shifted with the key shifted right, bodyOut the body go out too where
// the count is 5, which it never is, and chain the address take that many additions more.
type guardTestOpts struct {
	brnz, outFirst, store, outLoops, zeroKey, shifted, bodyOut bool
	chain                                                      int
}

func newGuardTestFunc(o guardTestOpts) *guardTestFunc {
	b := NewBuilder().(*builder)
	f := &guardTestFunc{b: b}
	entry := b.AllocateBasicBlock().(*basicBlock)
	f.header, f.guard, f.in = b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	f.body, f.out, f.done = b.allocateBasicBlock(), b.allocateBasicBlock(), b.allocateBasicBlock()
	f.ctx, f.key = entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64)
	k := func(v uint64) Value { return b.AllocateInstruction().AsIconst64(v).Insert(b).Return() }

	b.SetCurrentBlock(entry)
	f.memLen = b.AllocateInstruction().AsLoad(f.ctx, 8, TypeI64).Insert(b).Return()
	f.memBase = b.AllocateInstruction().AsLoad(f.ctx, 16, TypeI64).Insert(b).Return()
	zero := k(0)
	b.AllocateInstruction().AsJump(b.varLengthPool.Allocate(1).Append(&b.varLengthPool, zero), f.header).Insert(b)

	i := f.header.AddParam(b, TypeI64)
	b.SetCurrentBlock(f.header)
	finished := b.AllocateInstruction().AsIcmp(i, k(2), IntegerCmpCondEqual).Insert(b).Return()
	b.AllocateInstruction().AsBrnz(finished, ValuesNil, f.done).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, f.guard).Insert(b)

	b.SetCurrentBlock(f.guard)
	tag := b.AllocateInstruction().AsLoad(f.ctx, 32, TypeI64).Insert(b).Return()
	key := f.key
	if o.zeroKey {
		key = k(0)
	} else if o.shifted {
		key = b.AllocateInstruction().AsUshr(f.key, k(12)).Insert(b).Return()
	}
	// The branch goes where the tag and the key differ, or where they do not, as Brnz or Brz takes it.
	cond := IntegerCmpCondNotEqual
	if o.brnz != o.outFirst {
		cond = IntegerCmpCondEqual
	}
	c := b.AllocateInstruction().AsIcmp(tag, key, cond).Insert(b).Return()
	first, second := f.in, f.out
	if o.outFirst {
		first, second = f.out, f.in
	}
	f.branch = b.AllocateInstruction()
	if o.brnz {
		f.branch.AsBrnz(c, ValuesNil, first)
	} else {
		f.branch.AsBrz(c, ValuesNil, first)
	}
	f.branch.Insert(b)
	f.onward = b.AllocateInstruction().AsJump(ValuesNil, second).Insert(b)

	b.SetCurrentBlock(f.in)
	b.AllocateInstruction().AsJump(ValuesNil, f.body).Insert(b)

	b.SetCurrentBlock(f.body)
	addend := b.AllocateInstruction().AsLoad(f.ctx, 40, TypeI64).Insert(b).Return()
	for range o.chain {
		addend = b.AllocateInstruction().AsIadd(addend, zero).Insert(b).Return()
	}
	if o.store {
		b.AllocateInstruction().AsStore(OpcodeStore, i, f.ctx, 48).Insert(b)
	}
	addr := b.AllocateInstruction().AsIreduce(addend, TypeI32).Insert(b).Return()
	f.check = insertMemoryBoundsCheck(b, f.ctx, f.memLen, addr, 8)
	f.check.sourceOffset = 77
	ext := b.AllocateInstruction().AsUExtend(addr, 32, 64).Insert(b).Return()
	at := b.AllocateInstruction().AsIadd(f.memBase, ext).Insert(b).Return()
	b.AllocateInstruction().AsLoad(at, 0, TypeI64).Insert(b)
	next := b.AllocateInstruction().AsIadd(i, k(1)).Insert(b).Return()
	if o.bodyOut {
		five := b.AllocateInstruction().AsIcmp(i, k(5), IntegerCmpCondEqual).Insert(b).Return()
		b.AllocateInstruction().AsBrnz(five, ValuesNil, f.out).Insert(b)
	}
	b.AllocateInstruction().AsJump(b.varLengthPool.Allocate(1).Append(&b.varLengthPool, next), f.header).Insert(b)

	b.SetCurrentBlock(f.out)
	if o.outLoops {
		b.AllocateInstruction().AsJump(b.varLengthPool.Allocate(1).Append(&b.varLengthPool, k(1)), f.header).Insert(b)
	} else {
		b.AllocateInstruction().AsReturn(b.varLengthPool.Allocate(1).Append(&b.varLengthPool, k(1))).Insert(b)
	}
	b.SetCurrentBlock(f.done)
	b.AllocateInstruction().AsReturn(b.varLengthPool.Allocate(1).Append(&b.varLengthPool, k(0))).Insert(b)
	for _, blk := range []*basicBlock{entry, f.header, f.guard, f.in, f.body, f.out, f.done} {
		b.Seal(blk)
	}
	passCalculateImmediateDominators(b)
	return f
}

// run interprets the function with the tag, the key, the address the lookup loads through and the memory's
// length, and returns how it ended: the value it returned, or a trap with its code and place in the source.
func (f *guardTestFunc) run(t *testing.T, tag, key uint64, addend, memLen uint32) string {
	const ctx, base = 1 << 50, 1 << 40
	b := f.b
	vals := map[Value]uint64{f.ctx: ctx, f.key: key}
	blk := b.entryBlk()
	for steps := 0; ; steps++ {
		require.True(t, steps < 100)
		var next *basicBlock
		var args []Value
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
			case OpcodeIreduce:
				r = uint64(uint32(arg(cur.v)))
			case OpcodeIadd:
				r = arg(cur.v) + arg(cur.v2)
			case OpcodeUshr:
				r = arg(cur.v) >> arg(cur.v2)
			case OpcodeBor:
				r = arg(cur.v) | arg(cur.v2)
			case OpcodeIcmp:
				x, y, cond := cur.IcmpData()
				var is bool
				switch cond {
				case IntegerCmpCondEqual:
					is = arg(x) == arg(y)
				case IntegerCmpCondNotEqual:
					is = arg(x) != arg(y)
				case IntegerCmpCondUnsignedLessThan:
					is = arg(x) < arg(y)
				default:
					t.Fatalf("unexpected %s", cur.Format(b))
				}
				if is {
					r = 1
				}
			case OpcodeLoad:
				ptr, offset, _ := cur.LoadData()
				switch at := arg(ptr) + uint64(offset); at {
				case ctx + 8:
					r = uint64(memLen)
				case ctx + 16:
					r = base
				case ctx + 32:
					r = tag
				case ctx + 40:
					r = uint64(addend)
				default:
					require.True(t, at >= base && at+8 <= base+uint64(memLen), "%s reads out of bounds", cur.Format(b))
				}
			case OpcodeStore:
			case OpcodeExitIfTrueWithCode:
				if _, c, code := cur.ExitIfTrueWithCodeData(); arg(c) != 0 {
					return fmt.Sprintf("trap %d at %d", code, cur.sourceOffset)
				}
			case OpcodeBrz, OpcodeBrnz:
				if (arg(cur.v) != 0) == (cur.opcode == OpcodeBrnz) {
					next, args = b.basicBlock(BasicBlockID(cur.rValue)), cur.vs.View()
				}
			case OpcodeJump:
				next, args = b.basicBlock(BasicBlockID(cur.rValue)), cur.vs.View()
			case OpcodeReturn:
				return fmt.Sprintf("return %d", arg(cur.vs.View()[0]))
			default:
				t.Fatalf("unexpected %s", cur.Format(b))
			}
			if cur.rValue.Valid() {
				vals[cur.rValue] = r
			}
		}
		require.NotNil(t, next, "%s ends without a branch", blk.Name())
		for i, p := range next.params.View() {
			vals[p] = vals[b.resolveAlias(args[i])]
		}
		blk = next
	}
}

// boundsChecks counts the checks that compare an address with the memory's length, which a stub's trap
// does not.
func (f *guardTestFunc) boundsChecks() (n int) {
	for _, blk := range f.b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if _, _, _, ok := memoryBoundsCheckData(f.b, cur); ok {
				n++
			}
		}
	}
	return
}

func TestPassGuardBoundsChecks(t *testing.T) {
	withMergeBoundsChecks(t, true)
	const memLen = 1 << 16
	for _, o := range []guardTestOpts{{}, {brnz: true}, {outFirst: true}, {brnz: true, outFirst: true}, {shifted: true}, {bodyOut: true}} {
		t.Run(fmt.Sprintf("%+v", o), func(t *testing.T) {
			key := uint64(0x5000)
			if o.shifted {
				key <<= 12
			}
			// before is how each run ended without the pass: a hit loads twice and returns 0, a miss returns 1
			// whatever the address, and a hit out of bounds traps at the check.
			cases := []struct {
				tag    uint64
				addend uint32
				want   string
			}{
				{0x5000, 64, "return 0"},
				{0x5001, 64, "return 1"},
				{0x5001, memLen, "return 1"},
				{0x5001, 1<<32 - 1, "return 1"},
				{0x5000, memLen - 7, "trap 4 at 77"},
				{0x5000, 1<<32 - 1, "trap 4 at 77"},
			}
			before := newGuardTestFunc(o)
			for _, c := range cases {
				require.Equal(t, c.want, before.run(t, c.tag, key, c.addend, memLen))
			}

			f := newGuardTestFunc(o)
			passGuardBoundsChecksOpt(f.b)
			require.Equal(t, 0, f.boundsChecks())
			for _, c := range cases {
				require.Equal(t, c.want, f.run(t, c.tag, key, c.addend, memLen), "tag %#x addend %#x", c.tag, c.addend)
			}

			// The branch is one, to the stub, on the miss or the check's failure, and the guard goes on to in
			// otherwise; the stub traps where there was no miss, then goes out.
			br := f.branch
			require.Equal(t, OpcodeBrnz, br.opcode)
			stub := f.b.basicBlock(BasicBlockID(br.rValue))
			either := f.b.InstructionOfValue(br.v)
			require.Equal(t, OpcodeBor, either.opcode)
			require.Equal(t, br.next, f.guard.currentInstr)
			require.Equal(t, f.in.id, BasicBlockID(f.guard.currentInstr.rValue))
			require.Equal(t, []*basicBlock{stub, f.in}, sortedSuccs(f.guard, stub))
			require.Equal(t, 1, len(f.in.preds))
			require.Equal(t, f.guard.currentInstr, f.in.preds[0].branch)

			exit := stub.rootInstr
			for exit != nil && exit.opcode != OpcodeExitIfTrueWithCode {
				exit = exit.next
			}
			require.NotNil(t, exit)
			require.Equal(t, SourceOffset(77), exit.sourceOffset)
			require.Equal(t, OpcodeJump, stub.currentInstr.opcode)
			require.Equal(t, f.out.id, BasicBlockID(stub.currentInstr.rValue))
			require.Equal(t, []*basicBlock{f.out}, stub.success)
			require.Equal(t, 1, len(stub.preds))
			require.Equal(t, f.guard, stub.preds[0].blk)
			require.Equal(t, br, stub.preds[0].branch)
			require.Equal(t, stub, f.out.preds[0].blk)
			require.Equal(t, stub.currentInstr, f.out.preds[0].branch)
			require.True(t, stub.sealed)

			require.Equal(t, f.guard, f.b.dominators[stub.id])
			if o.bodyOut {
				// The body goes out too, so out stays where the guard dominates it, not the stub.
				require.Equal(t, 2, len(f.out.preds))
				require.Equal(t, f.guard, f.b.dominators[f.out.id])
			} else {
				require.Equal(t, 1, len(f.out.preds))
				require.Equal(t, stub, f.b.dominators[f.out.id])
			}
			order := f.b.reversePostOrderedBasicBlocks
			for i, blk := range order {
				if blk == f.guard {
					require.Equal(t, stub, order[i+1])
				}
			}

			// What the check compares comes ahead of the branch, as the guard's.
			cond := f.b.InstructionOfValue(f.check.v2)
			in := false
			for cur := f.guard.rootInstr; cur != br; cur = cur.next {
				in = in || cur == cond
			}
			require.True(t, in)
			for cur := f.body.rootInstr; cur != nil; cur = cur.next {
				require.NotEqual(t, cond, cur)
			}
			if o.shifted {
				// The stub shifts the key for its own compare, which leaves the guard's the shift's only use.
				var shifts int
				for cur := stub.rootInstr; cur != nil; cur = cur.next {
					if cur.opcode == OpcodeUshr {
						shifts++
					}
				}
				require.Equal(t, 1, shifts)
			}
		})
	}
}

// sortedSuccs returns blk's successors with stub first.
func sortedSuccs(blk, stub *basicBlock) []*basicBlock {
	s := append([]*basicBlock(nil), blk.success...)
	if len(s) == 2 && s[1] == stub {
		s[0], s[1] = s[1], s[0]
	}
	return s
}

func TestPassGuardBoundsChecks_kept(t *testing.T) {
	for _, tc := range []struct {
		name  string
		o     guardTestOpts
		arm64 bool
		hint  func(f *guardTestFunc)
	}{
		{name: "amd64", arm64: false},
		{name: "a store before the check", o: guardTestOpts{store: true}, arm64: true},
		{name: "a miss stays in the loop", o: guardTestOpts{outLoops: true}, arm64: true},
		{name: "a compare with zero", o: guardTestOpts{zeroKey: true}, arm64: true},
		// The check compares the load, the additions, a reduction, an extension, the ceiling, the sum and
		// the comparison: six and the additions.
		{name: "an address of too many instructions", o: guardTestOpts{chain: guardBoundsMax - 5}, arm64: true},
		{name: "a hint that the lookup is what is rare", arm64: true, hint: func(f *guardTestFunc) { f.guard.unlikelySucc = f.in }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMergeBoundsChecks(t, tc.arm64)
			f := newGuardTestFunc(tc.o)
			if tc.hint != nil {
				tc.hint(f)
			}
			n := f.b.basicBlocksPool.Allocated()
			passGuardBoundsChecksOpt(f.b)
			require.Equal(t, 1, f.boundsChecks())
			require.Equal(t, n, f.b.basicBlocksPool.Allocated())
			require.Equal(t, f.check, guardedOrNil(f.body))
		})
	}

	t.Run("a hint that the miss is rare, though it stays in the loop", func(t *testing.T) {
		withMergeBoundsChecks(t, true)
		f := newGuardTestFunc(guardTestOpts{outLoops: true})
		f.guard.unlikelySucc = f.out
		passGuardBoundsChecksOpt(f.b)
		require.Equal(t, 0, f.boundsChecks())
		stub := f.b.basicBlock(BasicBlockID(f.branch.rValue))
		require.Equal(t, stub, f.guard.unlikelySucc)
		require.Equal(t, "return 0", f.run(t, 0x5000, 0x5000, 64, 1<<16))
		require.Equal(t, "trap 4 at 77", f.run(t, 0x5000, 0x5000, 1<<16, 1<<16))
		// The stub is the only way out, so it dominates it now.
		require.Equal(t, stub, f.b.dominators[f.out.id])
	})

	t.Run("an address of as many instructions as may move", func(t *testing.T) {
		withMergeBoundsChecks(t, true)
		f := newGuardTestFunc(guardTestOpts{chain: guardBoundsMax - 6})
		passGuardBoundsChecksOpt(f.b)
		require.Equal(t, 0, f.boundsChecks())
		require.Equal(t, "trap 4 at 77", f.run(t, 0x5000, 0x5000, 1<<16, 1<<16))
	})
}

func guardedOrNil(blk *basicBlock) *Instruction {
	for cur := blk.rootInstr; cur != nil; cur = cur.next {
		if isBoundsCheck(cur) {
			return cur
		}
	}
	return nil
}

// TestPassGuardBoundsChecks_afterReplay checks that a load only the widened check of a replay shows in
// bounds stays after the replay's branch, where the next check compares what it loads.
func TestPassGuardBoundsChecks_afterReplay(t *testing.T) {
	withMergeBoundsChecks(t, true)
	build := func() *replayTestFunc {
		f := newReplayTestFunc()
		a := f.b.AllocateInstruction().AsLoad(f.addr(f.memLen, f.p, 8, 8), 8, TypeI32).Insert(f.b).Return()
		f.load(a, 0)
		f.store(f.q, 0, f.k(1))
		f.load(f.p, 16)
		return f.done()
	}
	const memLen = 64
	for _, p := range []uint32{0, memLen - 24, memLen - 16, memLen - 8, memLen, 1<<32 - 1} {
		want := build().run(t, memLen, p, 0)
		f := build()
		passReplayBoundsChecksOpt(f.b)
		passMergeBoundsChecksOpt(f.b)
		passGuardBoundsChecksOpt(f.b)
		require.Equal(t, want, f.run(t, memLen, p, 0), "p %#x", p)
	}
}
