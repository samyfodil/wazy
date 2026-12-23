package ssa

import "github.com/samyfodil/wazy/internal/engine/native/nativeapi"

// replayBoundsMax is the most instructions passReplayBoundsChecksOpt copies for one check.
const replayBoundsMax = 48

// passReplayBoundsChecksOpt makes the bounds checks of one address and memory that stores run between
// one check of the greatest ceiling, at the first: a pair of fields stored through one pointer then costs
// one check. A store is observable, so the check cannot simply trap for an access after it, as
// passWidenMemoryBoundsOpt has it where nothing is. Where it fails the block branches instead to a copy of
// what ran from the first check up to the last, with every check as it was, which ends in the last one's
// trap: that check is the one that failed, unless one before it trapped first. The stores before the
// access that is out of bounds land, and the trap is the one that access had, at its place in the source.
// Past the branch the block goes on in a block of its own, without those checks.
//
// The blocks it makes take their places in the order and under the dominators the function has, rather
// than those being computed again: the rest of a block right after it, which it dominates in its place,
// and the copies after every other block, where nothing falls through to them.
func passReplayBoundsChecksOpt(b *builder) {
	order := b.reversePostOrderedBasicBlocks
	hot, replays := b.blkStack[:0], b.blkStack2[:0]
	for i, blk := range order {
		if len(replays) != 0 {
			hot = append(hot, blk)
		}
		if blk.yields() || blk.stretchCheck {
			continue
		}
		tail := blk
		for {
			rest, replay := b.replayBoundsChecks(tail)
			if rest == nil {
				break
			}
			if len(replays) == 0 {
				hot = append(hot, order[:i+1]...)
				clear(b.replayTails)
			}
			hot, replays = append(hot, rest), append(replays, replay)
			for len(b.dominators) < b.basicBlocksPool.Allocated() {
				b.dominators = append(b.dominators, nil)
			}
			b.dominators[replay.id], b.dominators[rest.id] = tail, tail
			tail = rest
		}
		if tail != blk {
			if b.replayTails == nil {
				b.replayTails = map[*basicBlock]*basicBlock{}
			}
			b.replayTails[blk] = tail
		}
	}
	if len(replays) != 0 {
		// What a block dominated through its end, the last of what it became does.
		for _, blk := range order {
			if tail, ok := b.replayTails[b.dominators[blk.id]]; ok && b.dominators[blk.id] != blk {
				b.dominators[blk.id] = tail
			}
		}
		order = append(append(order[:0], hot...), replays...)
		for i, blk := range order {
			blk.reversePostOrder = int32(i)
		}
		b.reversePostOrderedBasicBlocks = order
	}
	b.blkStack, b.blkStack2 = hot[:0], replays[:0]
}

// replayable reports whether instr can be part of what passReplayBoundsChecksOpt copies: a store to
// memory, a bounds check, or what has no effect, of one result at most.
func replayable(instr *Instruction) bool {
	if len(instr.vs.View()) != 0 || len(instr.rValues.View()) != 0 {
		return false
	}
	switch instr.opcode {
	case OpcodeStore, OpcodeIstore8, OpcodeIstore16, OpcodeIstore32:
		return true
	}
	return isBoundsCheck(instr) || instr.sideEffect() == sideEffectNone
}

// replayBoundsChecks widens the first check of blk that checks after it allow, and returns the block
// that the rest of blk then is and the copy it made, or nil where it widened none.
func (b *builder) replayBoundsChecks(blk *basicBlock) (rest, replay *basicBlock) {
	for first := blk.rootInstr; first != nil; first = first.next {
		base, memLen, ceil, ext, lenV, ok := memoryBoundsCheckParts(b, first)
		if !ok {
			continue
		}
		var last *Instruction
		top := ceil
		cur := first.next
		for n := 0; cur != nil && n < replayBoundsMax && replayable(cur); cur, n = cur.next, n+1 {
			if curBase, curLen, curCeil, _, _, ok := memoryBoundsCheckParts(b, cur); ok && curBase == base && curLen == memLen && curCeil > top {
				last, top = cur, curCeil
			}
		}
		// Every block ends with more than a check.
		if last == nil || last.next == nil {
			continue
		}
		return b.replayFrom(blk, first, last, replayedCheck{base: base, memLen: memLen, ext: ext, lenV: lenV, ceil: ceil, top: top})
	}
	return nil, nil
}

// replayedCheck is the check passReplayBoundsChecksOpt widens: of base for ceil bytes against memLen,
// comparing ext with lenV, and for top bytes once widened.
type replayedCheck struct {
	base      ValueID
	memLen    memoryID
	ext, lenV Value
	ceil, top uint64
}

// replayFrom ends blk at first, a bounds check, with a branch on the check widened to c.top: to a copy of
// what ran from first up to last, the check of that ceiling, where it fails, and to the rest of blk
// otherwise, and returns both.
func (b *builder) replayFrom(blk *basicBlock, first, last *Instruction, c replayedCheck) (rest, replay *basicBlock) {
	replay, rest = b.allocateBasicBlock(), b.allocateBasicBlock()
	ctx := first.v
	// A source offset is each instruction's own here, not the one the frontend stopped at.
	currentBB, currentSourceOffset := b.currentBB, b.currentSourceOffset
	b.currentSourceOffset = SourceOffsetUnknown
	oob := func(ceil uint64) Value {
		k := b.AllocateInstruction().AsIconst64(ceil).Insert(b).Return()
		end := b.AllocateInstruction().AsIadd(c.ext, k).Insert(b).Return()
		return b.AllocateInstruction().AsIcmp(c.lenV, end, IntegerCmpCondUnsignedLessThan).Insert(b).Return()
	}
	same := func(instr *Instruction) (ceil uint64, ok bool) {
		base, memLen, ceil, _, _, ok := memoryBoundsCheckParts(b, instr)
		return ceil, ok && base == c.base && memLen == c.memLen
	}

	b.currentBB = replay
	copies := b.replayCopies[:0]
	copyOf := func(v Value) Value {
		if !v.Valid() {
			return v
		}
		v = b.resolveAlias(v)
		for _, cp := range copies {
			if cp.of == v {
				return cp.v
			}
		}
		return v
	}
	b.AllocateInstruction().AsExitIfTrueWithCode(ctx, oob(c.ceil), nativeapi.ExitCodeMemoryOutOfBounds).Insert(b).sourceOffset = first.sourceOffset
	for cur := first.next; cur != last; {
		next := cur.next
		if ceil, ok := same(cur); ok {
			b.AllocateInstruction().AsExitIfTrueWithCode(ctx, oob(ceil), nativeapi.ExitCodeMemoryOutOfBounds).Insert(b).sourceOffset = cur.sourceOffset
			blk.removeInstruction(cur)
			cur = next
			continue
		}
		cp := b.AllocateInstruction()
		id := cp.id
		*cp = *cur
		cp.id, cp.prev, cp.next, cp.rValue = id, nil, nil, ValueInvalid
		cp.v, cp.v2, cp.v3 = copyOf(cur.v), copyOf(cur.v2), copyOf(cur.v3)
		b.InsertInstruction(cp)
		if cur.rValue.Valid() {
			copies = append(copies, replayCopy{of: cur.rValue, v: cp.rValue})
		}
		cur = next
	}
	b.replayCopies = copies[:0]
	exit := b.AllocateInstruction()
	exit.AsExitWithCode(ctx, nativeapi.ExitCodeMemoryOutOfBounds)
	b.InsertInstruction(exit)
	exit.sourceOffset = last.sourceOffset
	blk.removeInstruction(last)

	rest.rootInstr, rest.currentInstr = first.next, blk.currentInstr
	first.next.prev = nil
	blk.currentInstr = first.prev
	if first.prev != nil {
		first.prev.next = nil
	} else {
		blk.rootInstr = nil
	}
	// Copied, not handed over: each block keeps the capacity it grew, which the next function's block of
	// the same ID starts with.
	rest.success = append(rest.success[:0], blk.success...)
	blk.success = blk.success[:0]
	for _, succ := range rest.success {
		for i := range succ.preds {
			if succ.preds[i].blk == blk {
				succ.preds[i].blk = rest
			}
		}
	}
	rest.unlikelySucc, blk.unlikelySucc = blk.unlikelySucc, replay

	b.currentBB = blk
	b.AllocateInstruction().AsBrnz(oob(c.top), ValuesNil, replay).Insert(b)
	b.AllocateInstruction().AsJump(ValuesNil, rest).Insert(b)
	b.Seal(replay)
	b.Seal(rest)
	replay.replaysBounds = true
	b.currentBB, b.currentSourceOffset = currentBB, currentSourceOffset
	return rest, replay
}

// replayCopy is the value v that a copy passReplayBoundsChecksOpt made returns in place of of.
type replayCopy struct {
	of, v Value
}

// boundsCondition returns the condition of instr where it is a memory bounds check: one that traps, or
// the branch to a replay passReplayBoundsChecksOpt made of one.
func (b *builder) boundsCondition(instr *Instruction) (Value, bool) {
	switch {
	case isBoundsCheck(instr):
		return instr.v2, true
	case instr.opcode == OpcodeBrnz && b.basicBlock(BasicBlockID(instr.rValue)).replaysBounds:
		return instr.v, true
	}
	return ValueInvalid, false
}
