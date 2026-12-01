package ssa

// passLimitBoundsChecksOpt makes the bounds checks against one memory length that add a ceiling to the
// address, `memLen < zext(base) + ceil`, compare with a limit instead, the length less the ceiling most
// of them have, computed once where the length is: `memLen - d < zext(base) + (ceil - d)`. A check at
// that ceiling adds nothing, and one at another adds the difference where it added its ceiling: an add,
// a compare and a branch become a compare and a branch for most of them. The frontend makes this form
// where the memory's minimum size does not cover the access, as for an imported memory.
//
// The comparison is signed, which keeps it exact for a length below the ceiling, as a memory whose
// minimum size is zero may have: the limit is then negative, and below every address. A 32-bit memory's
// length and addresses are within 2^33 of zero, so neither side overflows.
//
// The limit takes the length's place, so only where every use of the length is such a check: no more is
// live than before.
func passLimitBoundsChecksOpt(b *builder) {
	s := &b.limitScratch
	s.checks, s.limits = s.checks[:0], s.limits[:0]
	clear(s.limitOf)
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			_, _, ceil, ext, lenV, ok := memoryBoundsCheckParts(b, cur)
			if !ok {
				continue
			}
			cmp := b.InstructionOfValue(b.resolveAlias(cur.v2))
			if _, _, cond := cmp.IcmpData(); cond != IntegerCmpCondUnsignedLessThan {
				continue
			}
			lenV = b.resolveAlias(lenV)
			li, ok := s.limitOf[lenV.ID()]
			if !ok {
				if s.limitOf == nil {
					s.limitOf = map[ValueID]int{}
				}
				li = len(s.limits)
				s.limitOf[lenV.ID()] = li
				var ceils []ceilCount
				if li < cap(s.limits) {
					ceils = s.limits[:li+1][li].ceils[:0]
				}
				s.limits = append(s.limits, limitOf{lenV: lenV, limit: ValueInvalid, ceils: ceils})
			}
			s.limits[li].add(ceil)
			s.checks = append(s.checks, limitCheck{blk: blk, cmp: cmp, ext: ext, ceil: ceil, limit: li})
		}
	}
	if len(s.checks) == 0 {
		return
	}

	// A comparison two checks share counts once as a use: n then exceeds uses, and nothing changes.
	// The checks the passes before removed leave their comparisons, which use the length still and
	// nothing uses: a use counts where what uses it is used, or has an effect.
	if n := int(b.nextValueID); cap(s.uses) < n {
		s.uses = make([]int32, n)
	} else {
		s.uses = s.uses[:n]
		clear(s.uses)
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			b.forArgs(cur, func(v Value) { s.uses[v.ID()]++ })
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if cur.sideEffect() == sideEffectNone && (!cur.rValue.Valid() || s.uses[cur.rValue.ID()] == 0) {
				continue
			}
			b.forArgs(cur, func(v Value) {
				if li, ok := s.limitOf[v.ID()]; ok {
					s.limits[li].uses++
				}
			})
		}
	}

	clear(s.limitAt)
	for li := range s.limits {
		l := &s.limits[li]
		if def := b.InstructionOfValue(l.lenV); def != nil && l.count(l.d) >= 2 && l.uses == l.n {
			if s.limitAt == nil {
				s.limitAt = map[*Instruction]int{}
			}
			s.limitAt[def] = li
		}
	}
	if len(s.limitAt) == 0 {
		return
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if li, ok := s.limitAt[cur]; ok {
				l := &s.limits[li]
				d := b.insertBefore(blk, cur.next, b.AllocateInstruction().AsIconst64(l.d))
				l.limit = b.insertBefore(blk, cur.next.next, b.AllocateInstruction().AsIsub(l.lenV, d))
			}
		}
	}
	for _, c := range s.checks {
		l := &s.limits[c.limit]
		if !l.limit.Valid() {
			continue
		}
		end := c.ext
		if c.ceil != l.d {
			k := b.insertBefore(c.blk, c.cmp, b.AllocateInstruction().AsIconst64(c.ceil-l.d))
			end = b.insertBefore(c.blk, c.cmp, b.AllocateInstruction().AsIadd(c.ext, k))
		}
		c.cmp.v, c.cmp.v2, c.cmp.u1 = l.limit, end, uint64(IntegerCmpCondSignedLessThan)
	}
}

// forArgs calls f with each value instr takes, aliases resolved.
func (b *builder) forArgs(instr *Instruction, f func(v Value)) {
	v1, v2, v3, vs := instr.Args()
	for _, v := range [3]Value{v1, v2, v3} {
		if v.Valid() {
			f(b.resolveAlias(v))
		}
	}
	for _, v := range vs {
		if v.Valid() {
			f(b.resolveAlias(v))
		}
	}
}

// limitScratch is passLimitBoundsChecksOpt's: the checks it found and the lengths they compare with, by
// value in limitOf and by the instruction defining them in limitAt, and how many instructions take each
// value.
type limitScratch struct {
	checks  []limitCheck
	limits  []limitOf
	limitOf map[ValueID]int
	limitAt map[*Instruction]int
	uses    []int32
}

// limitCheck is a bounds check passLimitBoundsChecksOpt can compare with a limit: cmp, in blk, is
// `lenV < ext + ceil`, lenV being that of limits[limit].
type limitCheck struct {
	blk   *basicBlock
	cmp   *Instruction
	ext   Value
	ceil  uint64
	limit int
}

// limitOf is the limit of the n checks against lenV, which has uses live uses: lenV - d, d being the
// ceiling most of them have, where valid. ceils counts the checks at each ceiling, of which there are a
// few.
type limitOf struct {
	lenV, limit Value
	n, uses     int
	ceils       []ceilCount
	d           uint64
}

type ceilCount struct {
	ceil uint64
	n    int
}

// add counts a check at ceil, which becomes d if more checks have it than d, or as many and it is lower.
func (l *limitOf) add(ceil uint64) {
	l.n++
	i := 0
	for i < len(l.ceils) && l.ceils[i].ceil != ceil {
		i++
	}
	if i == len(l.ceils) {
		l.ceils = append(l.ceils, ceilCount{ceil: ceil})
	}
	l.ceils[i].n++
	if n, best := l.ceils[i].n, l.count(l.d); n > best || n == best && ceil < l.d {
		l.d = ceil
	}
}

// count is how many checks are at ceil.
func (l *limitOf) count(ceil uint64) int {
	for _, c := range l.ceils {
		if c.ceil == ceil {
			return c.n
		}
	}
	return 0
}
