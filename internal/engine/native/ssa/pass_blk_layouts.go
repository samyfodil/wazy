package ssa

import (
	"fmt"
	"slices"
	"strings"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
)

// passLayoutBlocks implements Builder.LayoutBlocks. This re-organizes builder.reversePostOrderedBasicBlocks.
//
// TODO: there are tons of room for improvement here. e.g. LLVM has BlockPlacementPass using BlockFrequencyInfo,
// BranchProbabilityInfo, and LoopInfo to do a much better job. Also, if we have the profiling instrumentation
// like ball-larus algorithm, then we could do profile-guided optimization. Basically all of them are trying
// to maximize the fall-through opportunities which is most efficient.
//
// Here, fallthrough happens when a block ends with jump instruction whose target is the right next block in the
// builder.reversePostOrderedBasicBlocks.
//
// Currently, we just place blocks using the DFS reverse post-order of the dominator tree with the heuristics:
//  1. a split edge trampoline towards a loop header will be placed as a fallthrough.
//  2. we invert the brz and brnz if it makes the fallthrough more likely.
//  3. the blocks a branch hint says are rarely reached go after all the others (see moveColdBlocksLast), and so
//     do the ways out of a loop to code in none (see markLoopExitsUnlikely).
//
// The second heuristic is done in maybeInvertBranches function.
func passLayoutBlocks(b *builder) {
	// We might end up splitting critical edges which adds more basic blocks,
	// so we store the currently existing basic blocks in nonSplitBlocks temporarily.
	// That way we can iterate over the original basic blocks while appending new ones into reversePostOrderedBasicBlocks.
	nonSplitBlocks := b.blkStack[:0]
	hinted := b.unlikelyEdges
	if b.markLoopExitsUnlikely() {
		b.unlikelyEdges = true
	}
	if b.unlikelyEdges {
		for _, blk := range b.reversePostOrderedBasicBlocks {
			if blk.Valid() {
				nonSplitBlocks = append(nonSplitBlocks, blk)
			}
		}
		b.moveColdBlocksLast(nonSplitBlocks, !hinted)
		for i := 0; i+1 < len(nonSplitBlocks); i++ {
			_ = maybeInvertBranches(b, nonSplitBlocks[i], nonSplitBlocks[i+1])
		}
	} else {
		for i, blk := range b.reversePostOrderedBasicBlocks {
			if !blk.Valid() {
				continue
			}
			nonSplitBlocks = append(nonSplitBlocks, blk)
			if i != len(b.reversePostOrderedBasicBlocks)-1 {
				_ = maybeInvertBranches(b, blk, b.reversePostOrderedBasicBlocks[i+1])
			}
		}
	}

	var trampolines []*basicBlock
	for blk, idx := range b.predIndex {
		clear(idx)
		b.predIndexFree = append(b.predIndexFree, idx)
		delete(b.predIndex, blk)
	}

	// Reset the order slice since we update on the fly by splitting critical edges.
	b.reversePostOrderedBasicBlocks = b.reversePostOrderedBasicBlocks[:0]
	uninsertedTrampolines := b.blkStack2[:0]
	for _, blk := range nonSplitBlocks {
		for i := range blk.preds {
			if pred := blk.preds[i].blk; pred.visited == visitedPendingTrampoline {
				// Split edge trampolines must come before the destination.
				b.reversePostOrderedBasicBlocks = append(b.reversePostOrderedBasicBlocks, pred)
				pred.visited = 1 // mark as inserted.
			}
		}

		// Now that we've already added all the potential trampoline blocks incoming to this block,
		// we can add this block itself.
		b.reversePostOrderedBasicBlocks = append(b.reversePostOrderedBasicBlocks, blk)
		blk.visited = 1 // mark as inserted.

		if len(blk.success) < 2 {
			// There won't be critical edge originating from this block.
			continue
		} else if blk.currentInstr.opcode == OpcodeBrTable {
			// We don't split critical edges here, because at the construction site of BrTable, we already split the edges.
			continue
		}

		for sidx, succ := range blk.success {
			if !succ.ReturnBlock() && // If the successor is a return block, we need to split the edge any way because we need "epilogue" to be inserted.
				// Plus if there's no multiple incoming edges to this successor, (pred, succ) is not critical.
				len(succ.preds) < 2 {
				continue
			}

			// Otherwise, we are sure this is a critical edge. To modify the CFG, we need to find the predecessor info
			// from the successor.
			predInfo := b.predInfoOf(succ, blk)

			if predInfo == nil {
				// This must be a bug in somewhere around branch manipulation.
				panic("BUG: predecessor info not found while the successor exists in successors list")
			}

			if nativeapi.SSALoggingEnabled {
				fmt.Printf("trying to split edge from %d->%d at %s\n",
					blk.ID(), succ.ID(), predInfo.branch.Format(b))
			}

			trampoline := b.splitCriticalEdge(blk, succ, predInfo)
			// Update the successors slice because the target is no longer the original `succ`.
			blk.success[sidx] = trampoline

			if nativeapi.SSAValidationEnabled {
				trampolines = append(trampolines, trampoline)
			}

			if nativeapi.SSALoggingEnabled {
				fmt.Printf("edge split from %d->%d at %s as %d->%d->%d \n",
					blk.ID(), succ.ID(), predInfo.branch.Format(b),
					blk.ID(), trampoline.ID(), succ.ID())
			}

			fallthroughBranch := blk.currentInstr
			if fallthroughBranch.opcode == OpcodeJump && BasicBlockID(fallthroughBranch.rValue) == trampoline.id {
				// This can be lowered as fallthrough at the end of the block.
				b.reversePostOrderedBasicBlocks = append(b.reversePostOrderedBasicBlocks, trampoline)
				trampoline.visited = 1 // mark as inserted.
			} else {
				trampoline.visited = visitedPendingTrampoline
				uninsertedTrampolines = append(uninsertedTrampolines, trampoline)
			}
		}

		for _, trampoline := range uninsertedTrampolines {
			if target := trampoline.success[0]; target.visited == 1 || target.ReturnBlock() { // the target might be blk itself
				// The target is already placed, so we insert after the current block immediately.
				b.reversePostOrderedBasicBlocks = append(b.reversePostOrderedBasicBlocks, trampoline)
				trampoline.visited = 1 // mark as inserted.
			} // Otherwise it is placed right before its target, when the target is.
		}
		uninsertedTrampolines = uninsertedTrampolines[:0] // Reuse the stack for the next block.
	}

	if nativeapi.SSALoggingEnabled {
		var bs []string
		for _, blk := range b.reversePostOrderedBasicBlocks {
			bs = append(bs, blk.Name())
		}
		fmt.Println("ordered blocks: ", strings.Join(bs, ", "))
	}

	if nativeapi.SSAValidationEnabled {
		for _, trampoline := range trampolines {
			if trampoline.visited != 1 {
				panic("BUG: trampoline block not inserted: " + trampoline.formatHeader(b))
			}
			trampoline.validate(b)
		}
	}

	// Reuse the stack for the next iteration.
	b.blkStack2 = uninsertedTrampolines[:0]
}

// markLoopExitsUnlikely marks as unlikely, where no branch hint says otherwise, each edge from a block in a loop
// to one in no loop, and that leads to no loop, whose other edge stays in one, and reports whether it marked
// any. A loop runs its body more often than it leaves it for the end of the function, so the body stays together
// and those ways out, a loop of many exits laying them out among its body otherwise, go after it. A way on to
// another loop is no colder than that loop.
func (b *builder) markLoopExitsUnlikely() (marked bool) {
	inLoop, toLoop := b.loopSets()
	for _, blk := range b.reversePostOrderedBasicBlocks {
		if !blk.Valid() || !inLoop[blk.id] || blk.unlikelySucc != nil || len(blk.success) != 2 {
			continue
		}
		if exit := loopExit(blk.success[0], blk.success[1], inLoop, toLoop); exit != nil {
			blk.unlikelySucc, marked = exit, true
		}
	}
	return marked
}

// loopExit returns whichever of s0 and s1, the two ways on from a block in a loop, goes to no loop and leads
// to none where the other stays in one, or nil. See markLoopExitsUnlikely.
func loopExit(s0, s1 *basicBlock, inLoop, toLoop []bool) *basicBlock {
	if s0.ReturnBlock() || s1.ReturnBlock() || inLoop[s0.id] == inLoop[s1.id] {
		return nil
	}
	if inLoop[s0.id] {
		s0 = s1
	}
	if toLoop[s0.id] {
		return nil
	}
	return s0
}

// loopSets returns, by block ID, whether a block is in a loop, and whether it reaches a loop's header.
func (b *builder) loopSets() (inLoop, toLoop []bool) {
	n := b.basicBlocksPool.Allocated()
	if cap(b.inLoop) < n {
		b.inLoop = make([]bool, n)
	}
	inLoop = b.inLoop[:n]
	clear(inLoop)
	// A loop's body is its header and the blocks reaching a branch back to it without passing it. An outer
	// header comes before the headers inside its loop, and a walk back from a loop's latch stops at its header,
	// which dominates the body, so the walk of an inner loop finds its blocks already in a loop and stops.
	stack := b.blkStack3[:0]
	for _, h := range b.reversePostOrderedBasicBlocks {
		if !h.Valid() || !h.loopHeader || inLoop[h.id] {
			continue
		}
		inLoop[h.id] = true
		for i := range h.preds {
			if p := h.preds[i].blk; p.Valid() && !inLoop[p.id] && b.isDominatedBy(p, h) {
				inLoop[p.id] = true
				stack = append(stack, p)
			}
		}
		for len(stack) > 0 {
			blk := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for i := range blk.preds {
				if p := blk.preds[i].blk; p.Valid() && !inLoop[p.id] {
					inLoop[p.id] = true
					stack = append(stack, p)
				}
			}
		}
	}
	// toLoop is whether a block reaches a loop's header.
	if cap(b.toLoop) < n {
		b.toLoop = make([]bool, n)
	}
	toLoop = b.toLoop[:n]
	clear(toLoop)
	for _, h := range b.reversePostOrderedBasicBlocks {
		if h.Valid() && h.loopHeader && !toLoop[h.id] {
			toLoop[h.id] = true
			stack = append(stack, h)
		}
	}
	for len(stack) > 0 {
		blk := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for i := range blk.preds {
			if p := blk.preds[i].blk; p.Valid() && !toLoop[p.id] {
				toLoop[p.id] = true
				stack = append(stack, p)
			}
		}
	}
	b.blkStack3 = stack[:0]
	return inLoop, toLoop
}

// visitedPendingTrampoline is basicBlock.visited for a split edge trampoline waiting to be placed before its
// target. Whether a block is already placed is told by visited alone, not by comparing reverse post-order
// numbers, because moveColdBlocksLast places blocks out of that order.
const visitedPendingTrampoline = 3

// moveColdBlocksLast reorders order, the blocks the function keeps, so that the ones the entry can reach only
// through an edge MarkUnlikelyEdge marked come after all the others.
//
// The register allocator needs every block but the entry to come after one of its predecessors. Filtering the
// reverse post-order would not keep that: passCalculateImmediateDominators marks a block seen when it pushes
// it, not when it visits it, so a block can finish before a successor it reaches another way, and dropping the
// cold blocks can drop the only predecessor that came first. So the hot blocks are laid out by a depth-first
// walk of their own over the likely edges, and then each cold region by one from the unlikely edge into it. A
// depth-first walk puts every block after the one it was reached from.
//
// With keepOrder, where no branch hint asks for the hot blocks to follow the likely edges, they keep the order
// they have if that is valid (see partitionCold).
func (b *builder) moveColdBlocksLast(order []*basicBlock, keepOrder bool) {
	n := b.basicBlocksPool.Allocated()
	if cap(b.layoutSeen) < n {
		b.layoutSeen = make([]bool, n)
	}
	seen := b.layoutSeen[:n]
	clear(seen)

	laidOut := b.blkStack3[:0]
	entry := b.entryBlk()
	laidOut = b.layoutDepthFirst(laidOut, entry, seen, true)
	if keepOrder && b.partitionCold(order, seen) {
		b.blkStack3 = laidOut[:0]
		return
	}
	for i := 0; i < len(laidOut); i++ {
		if cold := laidOut[i].unlikelySucc; cold != nil && cold.Valid() && !cold.ReturnBlock() && !seen[cold.id] {
			laidOut = b.layoutDepthFirst(laidOut, cold, seen, false)
		}
	}
	if len(laidOut) == len(order) {
		copy(order, laidOut)
	} // else a block only a removed edge reached: keep the plain order, which is always valid.
	b.blkStack3 = laidOut[:0]
}

// partitionCold moves the blocks of order that are not hot, as hot tells, after the ones that are, each keeping
// its place among its own, and reports whether it did. It does not where a hot block would come before all of its
// predecessors, which it can where one that came before it was cold.
func (b *builder) partitionCold(order []*basicBlock, hot []bool) bool {
	parted := b.layoutParted[:0]
	for _, cold := range [2]bool{false, true} {
		for _, blk := range order {
			if hot[blk.id] != cold {
				parted = append(parted, blk)
			}
		}
	}
	b.layoutParted = parted[:0]
	if cap(b.layoutPlaced) < len(hot) {
		b.layoutPlaced = make([]bool, len(hot))
	}
	placed := b.layoutPlaced[:len(hot)]
	clear(placed)
	for i, blk := range parted {
		if i > 0 && !anyPlaced(blk, placed) {
			return false
		}
		placed[blk.id] = true
	}
	copy(order, parted)
	return true
}

func anyPlaced(blk *basicBlock, placed []bool) bool {
	for i := range blk.preds {
		if placed[blk.preds[i].blk.id] {
			return true
		}
	}
	return false
}

// layoutDepthFirst appends to laidOut, in reverse post-order, the blocks a depth-first walk from root reaches
// without passing a block already seen, or, when likelyOnly, an unlikely edge. The successors are walked last
// first so that, as in the reverse post-order passCalculateImmediateDominators builds, a block's first
// successor comes right after it.
func (b *builder) layoutDepthFirst(laidOut []*basicBlock, root *basicBlock, seen []bool, likelyOnly bool) []*basicBlock {
	start := len(laidOut)
	stack := append(b.layoutStack[:0], layoutFrame{blk: root, next: len(root.success)})
	seen[root.id] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.next == 0 {
			laidOut = append(laidOut, top.blk) // post-order, reversed below
			stack = stack[:len(stack)-1]
			continue
		}
		top.next--
		succ := top.blk.success[top.next]
		if succ.ReturnBlock() || !succ.Valid() || seen[succ.id] || (likelyOnly && succ == top.blk.unlikelySucc) {
			continue
		}
		seen[succ.id] = true
		stack = append(stack, layoutFrame{blk: succ, next: len(succ.success)})
	}
	b.layoutStack = stack[:0]
	slices.Reverse(laidOut[start:])
	return laidOut
}

// layoutFrame is a block on layoutDepthFirst's stack, and how many of its successors are left to walk.
type layoutFrame struct {
	blk  *basicBlock
	next int
}

// markFallthroughJumps finds the fallthrough jumps and marks them as such.
func (b *builder) markFallthroughJumps() {
	l := len(b.reversePostOrderedBasicBlocks) - 1
	for i, blk := range b.reversePostOrderedBasicBlocks {
		if i < l {
			cur := blk.currentInstr
			if cur.opcode == OpcodeJump && BasicBlockID(cur.rValue) == b.reversePostOrderedBasicBlocks[i+1].id {
				cur.AsFallthroughJump()
			}
		}
	}
}

// maybeInvertBranches inverts the branch instructions if it is likely possible to the fallthrough more likely with simple heuristics.
// nextInRPO is the next block in the reverse post-order.
//
// Returns true if the branch is inverted for testing purpose.
func maybeInvertBranches(b *builder, now *basicBlock, nextInRPO *basicBlock) bool {
	fallthroughBranch := now.currentInstr
	if fallthroughBranch == nil || fallthroughBranch.opcode == OpcodeBrTable {
		return false
	}

	condBranch := fallthroughBranch.prev
	if condBranch == nil || (condBranch.opcode != OpcodeBrnz && condBranch.opcode != OpcodeBrz) {
		return false
	}

	if len(fallthroughBranch.vs.View()) != 0 || len(condBranch.vs.View()) != 0 {
		// If either one of them has arguments, we don't invert the branches.
		return false
	}

	// So this block has two branches (a conditional branch followed by an unconditional branch) at the end.
	// We can invert the condition of the branch if it makes the fallthrough more likely.

	fallthroughTarget := b.basicBlock(BasicBlockID(fallthroughBranch.rValue))
	condTarget := b.basicBlock(BasicBlockID(condBranch.rValue))

	if fallthroughTarget.loopHeader {
		// First, if the tail's target is loopHeader, we don't need to do anything here,
		// because the edge is likely to be critical edge for complex loops (e.g. loop with branches inside it).
		// That means, we will split the edge in the end of LayoutBlocks function, and insert the trampoline block
		// right after this block, which will be fallthrough in any way.
		return false
	} else if condTarget.loopHeader {
		// On the other hand, if the condBranch's target is loopHeader, we invert the condition of the branch
		// so that we could get the fallthrough to the trampoline block.
		goto invert
	}

	if fallthroughTarget == nextInRPO {
		// Also, if the tail's target is the next block in the reverse post-order, we don't need to do anything here,
		// because if this is not critical edge, we would end up placing these two blocks adjacent to each other.
		// Even if it is the critical edge, we place the trampoline block right after this block, which will be fallthrough in any way.
		return false
	} else if condTarget == nextInRPO {
		// If the condBranch's target is the next block in the reverse post-order, we invert the condition of the branch
		// so that we could get the fallthrough to the block.
		goto invert
	} else {
		return false
	}

invert:
	for i := range fallthroughTarget.preds {
		pred := &fallthroughTarget.preds[i]
		if pred.branch == fallthroughBranch {
			pred.branch = condBranch
			break
		}
	}
	for i := range condTarget.preds {
		pred := &condTarget.preds[i]
		if pred.branch == condBranch {
			pred.branch = fallthroughBranch
			break
		}
	}

	condBranch.InvertBrx()
	condBranch.rValue = Value(fallthroughTarget.ID())
	fallthroughBranch.rValue = Value(condTarget.ID())
	if nativeapi.SSALoggingEnabled {
		fmt.Printf("inverting branches at %d->%d and %d->%d\n",
			now.ID(), fallthroughTarget.ID(), now.ID(), condTarget.ID())
	}

	return true
}

// splitCriticalEdge splits the critical edge between the given predecessor (`pred`) and successor (owning `predInfo`).
//
// - `pred` is the source of the critical edge,
// - `succ` is the destination of the critical edge,
// - `predInfo` is the predecessor info in the succ.preds slice which represents the critical edge.
//
// Why splitting critical edges is important? See following links:
//
//   - https://en.wikipedia.org/wiki/Control-flow_graph
//   - https://nickdesaulniers.github.io/blog/2023/01/27/critical-edge-splitting/
//
// The returned basic block is the trampoline block which is inserted to split the critical edge.
func (b *builder) splitCriticalEdge(pred, succ *basicBlock, predInfo *basicBlockPredecessorInfo) *basicBlock {
	// In the following, we convert the following CFG:
	//
	//     pred --(originalBranch)--> succ
	//
	// to the following CFG:
	//
	//     pred --(newBranch)--> trampoline --(originalBranch)-> succ
	//
	// where trampoline is a new basic block which is created to split the critical edge.

	trampoline := b.allocateBasicBlock()
	if int(trampoline.id) >= len(b.dominators) {
		b.dominators = append(b.dominators, make([]*basicBlock, trampoline.id+1)...)
	}
	b.dominators[trampoline.id] = pred

	originalBranch := predInfo.branch

	// Replace originalBranch with the newBranch.
	newBranch := b.AllocateInstruction()
	newBranch.opcode = originalBranch.opcode
	// newBranch takes originalBranch's place in pred, so it belongs to the same instruction
	// group: without this it would keep the zero gid and the backend would refuse to fuse
	// the preceding icmp into the conditional branch.
	newBranch.gid = originalBranch.gid
	newBranch.rValue = Value(trampoline.ID())
	switch originalBranch.opcode {
	case OpcodeJump:
	case OpcodeBrz, OpcodeBrnz:
		originalBranch.opcode = OpcodeJump // Trampoline consists of one unconditional branch.
		newBranch.v = originalBranch.v
		originalBranch.v = ValueInvalid
	default:
		panic("BUG: critical edge shouldn't be originated from br_table")
	}
	swapInstruction(pred, originalBranch, newBranch)

	// Replace the original branch with the new branch.
	trampoline.rootInstr = originalBranch
	trampoline.currentInstr = originalBranch
	trampoline.success = append(trampoline.success, succ) // Do not use []*basicBlock{pred} because we might have already allocated the slice.
	trampoline.preds = append(trampoline.preds,           // same as ^.
		basicBlockPredecessorInfo{blk: pred, branch: newBranch})
	b.Seal(trampoline)

	// Update the original branch to point to the trampoline.
	predInfo.blk = trampoline
	predInfo.branch = originalBranch

	if nativeapi.SSAValidationEnabled {
		trampoline.validate(b)
	}

	if len(trampoline.params.View()) > 0 {
		panic("trampoline should not have params")
	}

	// Assign the same order as the original block so that this will be placed before the actual destination.
	trampoline.reversePostOrder = pred.reversePostOrder
	return trampoline
}

// swapInstruction replaces `old` in the block `blk` with `New`.
func swapInstruction(blk *basicBlock, old, New *Instruction) {
	if blk.rootInstr == old {
		blk.rootInstr = New
		next := old.next
		New.next = next
		next.prev = New
	} else {
		if blk.currentInstr == old {
			blk.currentInstr = New
		}
		prev := old.prev
		prev.next, New.prev = New, prev
		if next := old.next; next != nil {
			New.next, next.prev = next, New
		}
	}
	old.prev, old.next = nil, nil
}

// predInfoOf returns the entry of succ.preds for the edge from pred. A block can have thousands of
// predecessors (every bounds check of a function may branch to one shared block), and every one of
// those edges is looked up here, so long lists are indexed once instead of scanned per edge.
func (b *builder) predInfoOf(succ, pred *basicBlock) *basicBlockPredecessorInfo {
	if len(succ.preds) <= 16 {
		for i := range succ.preds {
			if succ.preds[i].blk == pred {
				return &succ.preds[i]
			}
		}
		return nil
	}
	idx, ok := b.predIndex[succ]
	if !ok {
		if b.predIndex == nil {
			b.predIndex = make(map[*basicBlock]map[*basicBlock]int)
		}
		if n := len(b.predIndexFree); n > 0 {
			idx, b.predIndexFree = b.predIndexFree[n-1], b.predIndexFree[:n-1]
		} else {
			idx = make(map[*basicBlock]int, len(succ.preds))
		}
		for i := len(succ.preds) - 1; i >= 0; i-- {
			idx[succ.preds[i].blk] = i
		}
		b.predIndex[succ] = idx
	}
	if i, ok := idx[pred]; ok {
		return &succ.preds[i]
	}
	return nil
}
