package ssa

// passLimitBoundsChecksOpt makes the bounds checks against one memory length compare with a limit, the
// length less the ceiling most of them have, computed once where the length is. The frontend makes two
// forms. One is `memLen < zext(base) + ceil`, where the memory's minimum size does not cover the access, as
// for an imported memory: it becomes `memLen - d < zext(base) + (ceil - d)`, which at that ceiling adds
// nothing, and at another adds the difference where it added its ceiling. The other is `zext(base) > memLen
// - ceil`, where the minimum size does: it compares with the limit at that ceiling, and with the limit less
// the difference at another, so that it computes no subtraction, or the one it did. An add or a
// subtraction, a compare and a branch become a compare and a branch for most of them.
//
// The first form's comparison is signed, which keeps it exact for a length below the ceiling, as a memory
// whose minimum size is zero may have: the limit is then negative, and below every address. A 32-bit
// memory's length and addresses are within 2^33 of zero, so neither side overflows. The second's stays
// unsigned, as the minimum size keeps the length from being below the ceiling.
//
// The limit takes the length's place, so only where every use of the length is part of such a check: no
// more is live than before. Where one part takes it, one subtraction all the checks share, that is the
// limit already.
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
			user := cmp
			if _, end, cond := cmp.IcmpData(); cond == IntegerCmpCondUnsignedGreaterThan {
				user = b.InstructionOfValue(b.resolveAlias(end))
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
			s.checks = append(s.checks, limitCheck{blk: blk, cmp: cmp, user: user, ext: ext, ceil: ceil, limit: li})
		}
	}
	if len(s.checks) == 0 {
		return
	}

	// The checks the passes before removed leave their comparisons, which use the length still and
	// nothing uses: live counts the uses of what is used, or has an effect.
	n := int(b.nextValueID)
	s.uses, s.live = resetCounts(s.uses, n), resetCounts(s.live, n)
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
			b.forArgs(cur, func(v Value) { s.live[v.ID()]++ })
		}
	}

	// What takes a length for a check is a part of the checks against it: its comparison, or the
	// subtraction it compares with, where only checks' comparisons use that.
	clear(s.users)
	for _, c := range s.checks {
		if s.users == nil {
			s.users = map[*Instruction]int32{}
		}
		s.users[c.user]++
	}
	for _, c := range s.checks {
		k, ok := s.users[c.user]
		if !ok {
			continue
		}
		delete(s.users, c.user)
		if c.user == c.cmp || s.live[c.user.rValue.ID()] == k {
			s.limits[c.limit].parts++
		}
	}

	clear(s.limitAt)
	for li := range s.limits {
		l := &s.limits[li]
		def := b.InstructionOfValue(l.lenV)
		if def != nil && l.count(l.d) >= 2 && l.parts >= 2 && int(s.live[l.lenV.ID()]) == l.parts {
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
				l.blk = blk
			}
		}
	}
	for _, c := range s.checks {
		l := &s.limits[c.limit]
		if !l.limit.Valid() {
			continue
		}
		if c.user != c.cmp {
			// The frontend's form stays, which a loop may have its subtraction hoisted out of: it takes the
			// limit, less what more the check's ceiling is, which is the length less the ceiling still.
			if c.ceil == l.d {
				c.cmp.v2 = l.limit
			} else {
				k := b.insertBefore(l.blk, b.InstructionOfValue(l.limit).next, b.AllocateInstruction().AsIconst64(c.ceil-l.d))
				c.user.v, c.user.v2 = l.limit, k
			}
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

// resetCounts returns counts, or a slice in its place, of n zeros.
func resetCounts(counts []int32, n int) []int32 {
	if cap(counts) < n {
		return make([]int32, n)
	}
	counts = counts[:n]
	clear(counts)
	return counts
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
// value in limitOf and by the instruction defining them in limitAt, how many instructions take each value,
// and live ones, and how many checks each part taking a length is of.
type limitScratch struct {
	checks     []limitCheck
	limits     []limitOf
	limitOf    map[ValueID]int
	limitAt    map[*Instruction]int
	users      map[*Instruction]int32
	uses, live []int32
}

// limitCheck is a bounds check passLimitBoundsChecksOpt can compare with a limit: cmp, in blk, is
// `lenV < ext + ceil`, or `ext > lenV - ceil`, lenV being that of limits[limit], which user takes.
type limitCheck struct {
	blk       *basicBlock
	cmp, user *Instruction
	ext       Value
	ceil      uint64
	limit     int
}

// limitOf is the limit of the n checks against lenV, parts of whose uses are parts of theirs: lenV - d, d
// being the ceiling most of them have, where valid, in blk. ceils counts the
// checks at each ceiling, of which there are a few.
type limitOf struct {
	blk         *basicBlock
	lenV, limit Value
	n, parts    int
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
