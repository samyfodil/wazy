package ssa

// Countdown makes the loop headed by header, entered from preheader, check for
// preemption once every period iterations rather than on each, for a loop with no
// counter of its own to test (see MaskPreemptCheck) or strip-mine (see StripMine).
// slow is the slow path of the loop's check, whose block the countdown takes over.
//
// The loop carries a new header parameter, k, which it counts down: the check's
// block tests k-1 instead, and the back edges pass k-1 on. When it reaches zero, a
// refill block makes the check and returns to the header with period+1, so the
// body runs period times between two checks:
//
//	preheader: k = period+1
//	check:     k' = k-1; refill if k' == 0; on into the body, which loops with k'
//	refill:    yield if preemption is requested; loop with period+1
//
// The first check comes after period iterations, so the caller makes the loop
// check on entry or counts on a check made before it. yield is as for StripMine.
// Countdown changes nothing and returns false when the loop does not have that
// shape.
func (b *builder) Countdown(header, preheader, slow BasicBlock, period uint64, yield func(target BasicBlock, args Values)) bool {
	h, pre, s := header.(*basicBlock), preheader.(*basicBlock), slow.(*basicBlock)
	entry := loopEntry(h, pre)
	if entry == nil || len(s.preds) != 1 || len(h.preds) < 2 {
		return false
	}
	blk, br := s.preds[0].blk, s.preds[0].branch
	jump := blk.currentInstr
	if jump == nil || jump.opcode != OpcodeJump || jump.prev != br || br.opcode != OpcodeBrnz {
		return false
	}
	check := b.InstructionOfValue(br.v)
	if check == nil || check.opcode != OpcodePreemptRequested {
		return false
	}

	saved := b.currentBB
	defer func() { b.currentBB = saved }()

	// The check, and the slow path it had, go: the refill block makes it now.
	blk.removeInstruction(check)
	blk.removeInstruction(br)
	removeEdge(blk, s, br)
	detachDead(s)

	pre.removeInstruction(entry)
	b.currentBB = pre
	k0 := b.iconst(TypeI32, period+1)
	pre.appendRaw(entry)
	entry.addArgumentBranchInst(b, k0)

	k := h.AddParam(b, TypeI32)
	refill, yieldBlk := b.allocateBasicBlock(), b.allocateBasicBlock()
	blk.removeInstruction(jump)
	b.currentBB = blk
	next := b.AllocateInstruction().AsIadd(k, b.iconst(TypeI32, widthMask(TypeI32))).Insert(b).Return()
	toRefill := b.AllocateInstruction()
	toRefill.AsBrz(next, ValuesNil, refill)
	toRefill.Insert(b)
	blk.appendRaw(jump)
	for _, p := range h.preds {
		if p.branch != entry {
			p.branch.addArgumentBranchInst(b, next)
		}
	}

	b.currentBB = refill
	refill.stretchCheck = true
	params := h.params.View()
	var args Values
	for _, p := range params[:len(params)-1] {
		args = args.Append(&b.varLengthPool, p)
	}
	args = args.Append(&b.varLengthPool, b.iconst(TypeI32, period+1))
	requested := b.AllocateInstruction().AsPreemptRequested().Insert(b).Return()
	b.AllocateInstruction().AsBrnz(requested, ValuesNil, yieldBlk).Insert(b)
	h.sealed = false
	b.AllocateInstruction().AsJump(b.copyValues(args), h).Insert(b)
	b.currentBB = yieldBlk
	yield(h, b.copyValues(args))
	h.sealed = true

	b.Seal(refill)
	b.Seal(yieldBlk)
	return true
}

// detachDead removes the edges out of blk once it has no predecessors left, so
// that the blocks it went to no longer count it as one of theirs.
func detachDead(blk *basicBlock) {
	if len(blk.preds) != 0 {
		return
	}
	for _, succ := range blk.success {
		for i := range succ.preds {
			if succ.preds[i].blk == blk {
				succ.preds = append(succ.preds[:i], succ.preds[i+1:]...)
				break
			}
		}
	}
	blk.success = blk.success[:0]
}
