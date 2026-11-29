package amd64

// threadJumps sends each jump to a block that only jumps on, an edge block register allocation left
// empty say, straight to where that block goes, and drops a jump to the code right after it. Both save
// an instruction on every pass over the edge: a loop's back edge often goes through such a block.
func (m *machine) threadJumps() {
	onward := m.threadTargets[:0]
	defer func() { m.threadTargets = onward[:0] }()
	at := func(l label) label {
		if int(l) < len(onward) {
			return onward[l]
		}
		return labelInvalid
	}
	// A label starts at its position's first instruction, which is a nop0 that may or may not carry it.
	// The last label starting at one is marked on it, for the time threadJumps runs.
	for l := label(0); l < m.nextLabel; l++ {
		if pos := m.labelPositionPool.Get(int(l)); pos != nil && pos.begin != nil {
			pos.begin.threadLabel = uint32(l) + 1
		}
	}
	defer func() {
		for l := label(0); l < m.nextLabel; l++ {
			if pos := m.labelPositionPool.Get(int(l)); pos != nil && pos.begin != nil {
				pos.begin.threadLabel = 0
			}
		}
	}()
	isLabel := func(cur *instruction) (label, bool) {
		return label(cur.threadLabel - 1), cur.threadLabel != 0
	}
	// A label whose next instruction, past other labels, is a jump, goes where that jump does.
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		if cur.kind != nop0 {
			continue
		}
		l, ok := isLabel(cur)
		if !ok {
			continue
		}
		next := cur.next
		for next != nil && next.kind == nop0 {
			next = next.next
		}
		if next != nil && next.kind == jmp && next.op1.kind == operandKindLabel {
			for int(l) >= len(onward) {
				onward = append(onward, labelInvalid)
			}
			onward[l] = next.op1.label()
		}
	}
	// final follows a label to the end of its chain of jumps, stopping on a cycle.
	final := func(l label) label {
		for hops := 0; hops < 8; hops++ {
			n := at(l)
			if n == labelInvalid || n == l {
				break
			}
			l = n
		}
		return l
	}
	// The jumps and conditional jumps, which every step below takes from here rather than walking the
	// whole function again.
	jumps, condJumps := m.threadJumpsBuf[:0], m.threadCondJumpsBuf[:0]
	for cur := m.rootInstr; cur != nil; cur = cur.next {
		if (cur.kind == jmp || cur.kind == jmpIf) && cur.op1.kind == operandKindLabel {
			if t := final(cur.op1.label()); t != cur.op1.label() {
				cur.op1 = newOperandLabel(t)
			}
			if cur.kind == jmp {
				jumps = append(jumps, cur)
			} else {
				condJumps = append(condJumps, cur)
			}
		}
	}
	for _, targets := range m.jmpTableTargets[:m.jmpTableTargetsNext] {
		for i, t := range targets {
			targets[i] = uint32(final(label(t)))
		}
	}
	// A jump to a label the next instructions are anyway is not needed. Dropping one can leave the jump
	// before it falling through to its target in turn, which taking them last first sees at once.
	for i := len(jumps) - 1; i >= 0; i-- {
		cur := jumps[i]
		for next := cur.next; next != nil && next.kind == nop0; next = next.next {
			if l, ok := isLabel(next); ok && l == cur.op1.label() {
				cur.kind = nop0
				cur.u1 = uint64(labelInvalid)
				break
			}
		}
	}
	// A conditional jump over an unconditional one, to the code right after both, becomes the opposite
	// conditional jump to where the unconditional one goes: a loop's back edge often falls through this
	// way, one jump shorter.
	for _, cur := range condJumps {
		j := cur.next
		if j == nil || j.kind != jmp || j.op1.kind != operandKindLabel {
			continue
		}
		for next := j.next; next != nil && next.kind == nop0; next = next.next {
			if l, ok := isLabel(next); ok && l == cur.op1.label() {
				cur.u1 = uint64(cond(cur.u1).invert())
				cur.op1 = j.op1
				j.kind = nop0
				j.u1 = uint64(labelInvalid)
				break
			}
		}
	}
	m.copyReturns(jumps)
	m.threadJumpsBuf, m.threadCondJumpsBuf = jumps[:0], condJumps[:0]
}

// copyReturns turns a jump to an epilogue, a few instructions ending in ret, into a copy of it: the
// path that jumped returns on its own, one jump shorter.
func (m *machine) copyReturns(jumps []*instruction) {
	const maxEpilogue = 8
	var epilogue [maxEpilogue]*instruction
	for _, cur := range jumps {
		if cur.kind != jmp {
			continue // dropped
		}
		pos := m.labelPositionPool.Get(int(cur.op1.label()))
		if pos == nil || pos.begin == nil {
			continue
		}
		n, returns := 0, false
	scan:
		for i := pos.begin; i != nil && n < maxEpilogue; i = i.next {
			switch i.kind {
			case nop0:
			case movRR, pop64, aluRmiR, xmmUnaryRmR:
				if !epilogueInstr(i) {
					break scan
				}
				epilogue[n] = i
				n++
			case ret:
				epilogue[n] = i
				n++
				returns = true
				break scan
			default:
				break scan
			}
		}
		if !returns {
			continue
		}
		prev, next := cur.prev, cur.next
		*cur = *epilogue[0]
		cur.prev, cur.next = prev, next
		for _, e := range epilogue[1:n] {
			c := m.allocateInstr()
			*c = *e
			c.prev, c.next = nil, nil
			cur = linkInstr(cur, c)
		}
		linkInstr(cur, next)
	}
}

// epilogueInstr reports whether i is one an epilogue is made of: rsp restored from rbp or moved up, or a
// register popped or restored from the stack.
func epilogueInstr(i *instruction) bool {
	switch i.kind {
	case movRR:
		return i.op1.reg() == rbpVReg && i.op2.reg() == rspVReg
	case aluRmiR:
		return i.op2.reg() == rspVReg
	case xmmUnaryRmR:
		return i.op1.kind == operandKindMem && i.op1.addressMode().kind() == amodeImmReg && i.op1.addressMode().base == rspVReg
	}
	return true
}
