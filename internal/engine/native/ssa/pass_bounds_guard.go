package ssa

import "github.com/samyfodil/wazy/internal/engine/native/nativeapi"

// guardBoundsMax is the most instructions passGuardBoundsChecksOpt moves up for one check, and
// guardBoundsReach how far into its block it looks for one.
const (
	guardBoundsMax   = 12
	guardBoundsReach = 32
)

// passGuardBoundsChecksOpt makes the bounds check that opens a block part of the conditional branch the
// block is entered by, where the branch's other way leaves a loop for good, as a lookup that misses
// leaves it: what the check compares moves up ahead of the branch, which then goes, where its comparison
// sends it out or the check fails, to a block of its own after the others. That block traps where the
// comparison would have gone on to the check, and goes out as the branch did otherwise. The comparison and
// the branch of the way in become a conditional compare, as arm64 has them, with the check's.
//
// Nothing observable runs between the branch and the check, so a trap is the one the check had, at its
// place in the source. A load what the check compares takes is in bounds ahead of the branch as it was
// after it: no check of the block comes before it, so what showed it in bounds dominates the branch too,
// unless that is the branch itself, the widened check a replay branches on. No load moves ahead of that one.
//
// The blocks it makes take their places in the order and under the dominators the function has, each right
// after the block that branches to it, rather than those being computed again.
func passGuardBoundsChecksOpt(b *builder) {
	if !mergeBoundsChecks {
		return
	}
	n := b.basicBlocksPool.Allocated()
	stubs := b.guardStubs[:0]
	var inLoop, toLoop []bool
	for _, blk := range b.reversePostOrderedBasicBlocks {
		chk := guardedBoundsCheck(blk)
		if chk == nil {
			continue
		}
		in, guard := blk, (*basicBlock)(nil)
		for guard == nil {
			if len(in.preds) != 1 || len(in.params.View()) != 0 {
				break
			}
			if p := in.preds[0].blk; isForwarding(p) {
				in = p
			} else {
				guard = p
			}
		}
		if guard == nil || guard.yields() || guard.stretchCheck || len(guard.success) != 2 {
			continue
		}
		jmp := guard.currentInstr
		if jmp == nil || jmp.opcode != OpcodeJump || jmp.prev == nil {
			continue
		}
		br := jmp.prev
		if br.opcode != OpcodeBrz && br.opcode != OpcodeBrnz {
			continue
		}
		toIn := BasicBlockID(br.rValue) == in.id
		out := b.basicBlock(BasicBlockID(jmp.rValue))
		if !toIn {
			out = b.basicBlock(BasicBlockID(br.rValue))
		}
		if out == in {
			continue
		}
		if u := guard.unlikelySucc; u != nil {
			if u != out {
				continue
			}
		} else {
			if inLoop == nil {
				inLoop, toLoop = b.loopSets()
			}
			if !inLoop[guard.id] || loopExit(in, out, inLoop, toLoop) != out {
				continue
			}
		}
		cmp := b.InstructionOfValue(b.resolveAlias(br.v))
		if cmp == nil || cmp.opcode != OpcodeIcmp {
			continue
		}
		x, y, cond := cmp.IcmpData()
		if (cond == IntegerCmpCondEqual || cond == IntegerCmpCondNotEqual) && (isZero(b, x) || isZero(b, y)) {
			continue // A test against zero branches in one instruction already.
		}
		// out is where the branch goes where cond holds, or where it does not.
		if toIn == (br.opcode == OpcodeBrnz) {
			cond = cond.Inverted()
		}
		if s := b.guardBoundsCheck(guard, in, out, blk, chk, br, x, y, cond); s != nil {
			if len(stubs) < n {
				stubs = append(stubs, make([]*basicBlock, n-len(stubs))...)
			}
			stubs[guard.id] = s
		}
	}
	if len(stubs) != 0 {
		order := b.blkStack[:0]
		for _, blk := range b.reversePostOrderedBasicBlocks {
			order = append(order, blk)
			if int(blk.id) < len(stubs) && stubs[blk.id] != nil {
				order = append(order, stubs[blk.id])
			}
		}
		b.reversePostOrderedBasicBlocks = append(b.reversePostOrderedBasicBlocks[:0], order...)
		b.blkStack = order[:0]
		clear(stubs)
	}
	b.guardStubs = stubs[:0]
}

// guardedBoundsCheck returns the bounds check blk opens with, after only instructions without side effects,
// or nil.
func guardedBoundsCheck(blk *basicBlock) *Instruction {
	if blk.yields() || blk.stretchCheck || len(blk.params.View()) != 0 {
		return nil
	}
	cur := blk.rootInstr
	for i := 0; cur != nil && i < guardBoundsReach; i++ {
		if isBoundsCheck(cur) {
			return cur
		}
		if cur.sideEffect() != sideEffectNone {
			return nil
		}
		cur = cur.next
	}
	return nil
}

// readsMemory reports whether an instruction of op loads.
func readsMemory(op Opcode) bool {
	switch op {
	case OpcodeLoad, OpcodeUload8, OpcodeSload8, OpcodeUload16, OpcodeSload16, OpcodeUload32, OpcodeSload32,
		OpcodeLoadSplat, OpcodeVZeroExtLoad, OpcodeAtomicLoad:
		return true
	}
	return false
}

// isForwarding reports whether blk does nothing but jump on, taking no parameters.
func isForwarding(blk *basicBlock) bool {
	return blk.rootInstr != nil && blk.rootInstr == blk.currentInstr && blk.rootInstr.opcode == OpcodeJump &&
		len(blk.params.View()) == 0 && len(blk.success) == 1
}

// foldableCopy returns a copy of v, made in the current block, where v is a shift by a constant or an
// extension, which a comparison of a single use folds into its operand; v otherwise.
func (b *builder) foldableCopy(v Value) Value {
	def := b.InstructionOfValue(b.resolveAlias(v))
	if def == nil {
		return v
	}
	switch def.opcode {
	case OpcodeIshl, OpcodeUshr, OpcodeSshr:
		if k := b.InstructionOfValue(b.resolveAlias(def.v2)); k == nil || !k.Constant() {
			return v
		}
	case OpcodeUExtend, OpcodeSExtend:
	default:
		return v
	}
	cp := b.AllocateInstruction()
	id := cp.id
	*cp = *def
	cp.id, cp.prev, cp.next, cp.rValue = id, nil, nil, ValueInvalid
	b.InsertInstruction(cp)
	return cp.rValue
}

func isZero(b *builder, v Value) bool {
	def := b.InstructionOfValue(b.resolveAlias(v))
	return def != nil && def.Constant() && def.ConstantVal() == 0
}

// guardBoundsCheck makes chk, the bounds check blk opens with, part of br, the branch of guard that in, the
// first of the blocks that lead to blk, is entered by, and returns the block that it makes, or nil where it
// does not: where what chk compares takes more than guardBoundsMax instructions of blk, or is not
// comparisons. guard goes to out where `x cond y`.
func (b *builder) guardBoundsCheck(guard, in, out, blk *basicBlock, chk, br *Instruction, x, y Value, cond IntegerCmpCond) *basicBlock {
	oob := b.resolveAlias(chk.v2)
	if def := b.InstructionOfValue(oob); def == nil || (def.opcode != OpcodeIcmp && def.opcode != OpcodeBor) {
		return nil
	}
	moved := b.boundsMoves[:0]
	defer func() { b.boundsMoves = moved[:0] }()
	// before reports whether instr is one of those of blk ahead of chk.
	before := func(instr *Instruction) bool {
		for cur := blk.rootInstr; cur != chk; cur = cur.next {
			if cur == instr {
				return true
			}
		}
		return false
	}
	// visits counts the instructions walk has taken up, those whose operands it is still walking included.
	visits := 0
	var walk func(v Value) bool
	walk = func(v Value) bool {
		instr := b.InstructionOfValue(b.resolveAlias(v))
		if instr == nil || !before(instr) {
			return true
		}
		for _, m := range moved {
			if m == instr {
				return true
			}
		}
		if visits == guardBoundsMax || out.replaysBounds && readsMemory(instr.opcode) {
			return false
		}
		visits++
		v1, v2, v3, vs := instr.Args()
		if v1.Valid() && !walk(v1) || v2.Valid() && !walk(v2) || v3.Valid() && !walk(v3) {
			return false
		}
		for _, v := range vs {
			if !walk(v) {
				return false
			}
		}
		moved = append(moved, instr)
		return true
	}
	if !walk(oob) {
		return nil
	}
	// In the order blk had them, which keeps each after what it takes.
	for cur := blk.rootInstr; cur != chk; {
		next := cur.next
		for _, m := range moved {
			if m == cur {
				blk.removeInstruction(cur)
				guard.insertBeforeTerminator(cur)
				break
			}
		}
		cur = next
	}
	miss := b.insertBefore(guard, br, b.AllocateInstruction().AsIcmp(x, y, cond))
	or := b.AllocateInstruction()
	or.AsBor(miss, oob)
	either := b.insertBefore(guard, br, or)

	stub := b.allocateBasicBlock()
	currentBB, currentSourceOffset := b.currentBB, b.currentSourceOffset
	b.currentBB, b.currentSourceOffset = stub, SourceOffsetUnknown
	hit := b.AllocateInstruction().AsIcmp(b.foldableCopy(x), b.foldableCopy(y), cond.Inverted()).Insert(b).Return()
	b.AllocateInstruction().AsExitIfTrueWithCode(chk.v, hit, nativeapi.ExitCodeMemoryOutOfBounds).Insert(b).sourceOffset = chk.sourceOffset
	b.currentBB, b.currentSourceOffset = currentBB, currentSourceOffset
	blk.removeInstruction(chk)

	// The way out moves to the stub, and br goes there instead, where guard goes on to in otherwise.
	jmp := br.next
	var exit *Instruction
	if BasicBlockID(br.rValue) == in.id {
		exit = jmp
		guard.removeInstruction(jmp)
		toIn := b.AllocateInstruction().AsJump(ValuesNil, in)
		toIn.prev, br.next, guard.currentInstr = br, toIn, toIn
		in.preds[0].branch = toIn
	} else {
		exit = b.AllocateInstruction().AsJump(br.vs, out)
	}
	exit.prev, exit.next = stub.currentInstr, nil
	stub.currentInstr.next, stub.currentInstr = exit, exit
	for i := range out.preds {
		if p := &out.preds[i]; p.blk == guard {
			p.blk, p.branch = stub, exit
		}
	}
	stub.success = append(stub.success, out)
	br.AsBrnz(either, ValuesNil, stub)
	stub.preds = append(stub.preds, basicBlockPredecessorInfo{blk: guard, branch: br})
	for i, s := range guard.success {
		if s == out {
			guard.success[i] = stub
		}
	}
	if guard.unlikelySucc == out {
		guard.unlikelySucc = stub
	}
	b.Seal(stub)

	for len(b.dominators) < b.basicBlocksPool.Allocated() {
		b.dominators = append(b.dominators, nil)
	}
	b.dominators[stub.id] = guard
	if b.dominators[out.id] == guard {
		only := true
		for i := range out.preds {
			if p := out.preds[i].blk; p != stub && !b.isDominatedBy(p, out) {
				only = false
			}
		}
		if only {
			b.dominators[out.id] = stub
		}
	}
	return stub
}
