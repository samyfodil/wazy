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
// limit already. A length that a loop or a join takes as a block parameter, as an imported memory's, which
// a call loads again, is one of a web: the values a parameter takes, and the parameter. The web carries
// limits in its place where every use of each is part of a check or an argument to another, each
// definition taking a subtraction of its own, so only where more checks are at the ceiling than that.
func passLimitBoundsChecksOpt(b *builder) {
	s := &b.limitScratch
	s.checks, s.limits, s.members = s.checks[:0], s.limits[:0], s.members[:0]
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			cond, ok := b.boundsCondition(cur)
			if !ok {
				continue
			}
			_, _, ceil, ext, lenV, ok := memoryBoundsConditionParts(b, cond)
			if !ok {
				continue
			}
			cmp := b.InstructionOfValue(b.resolveAlias(cond))
			user := cmp
			if _, end, cond := cmp.IcmpData(); cond == IntegerCmpCondUnsignedGreaterThan {
				user = b.InstructionOfValue(b.resolveAlias(end))
			}
			s.checks = append(s.checks, limitCheck{blk: blk, cmp: cmp, user: user, ext: ext, lenV: b.resolveAlias(lenV), ceil: ceil})
		}
	}
	if len(s.checks) == 0 {
		return
	}

	n := int(b.nextValueID)
	s.web = resetWeb(s.web, n)
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for i, p := range blk.params.View() {
			for _, pred := range blk.preds {
				s.union(p.ID(), b.resolveAlias(pred.branch.vs.View()[i]).ID())
			}
		}
	}
	clear(s.limitOf)
	for i := range s.checks {
		c := &s.checks[i]
		root := s.find(c.lenV.ID())
		li, ok := s.limitOf[root]
		if !ok {
			if s.limitOf == nil {
				s.limitOf = map[ValueID]int{}
			}
			li = len(s.limits)
			s.limitOf[root] = li
			var ceils []ceilCount
			if li < cap(s.limits) {
				ceils = s.limits[:li+1][li].ceils[:0]
			}
			s.limits = append(s.limits, limitOf{ceils: ceils})
		}
		s.limits[li].add(c.ceil)
		c.limit = li
	}

	// The checks the passes before removed leave their comparisons, and the subtractions those take,
	// which use the length still and nothing live uses: live counts the uses by what has an effect, or
	// what that takes, however far.
	clear(s.users)
	for _, c := range s.checks {
		if s.users == nil {
			s.users = map[*Instruction]limitUser{}
		}
		u := s.users[c.user]
		u.k++
		s.users[c.user] = u
	}
	s.taken, s.live = resetCounts(s.taken, n), resetCounts(s.live, n)
	stack := s.stack[:0]
	take := func(v Value) {
		if s.taken[v.ID()] == 0 {
			s.taken[v.ID()] = 1
			if def := b.InstructionOfValue(v); def != nil {
				stack = append(stack, def)
			}
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if u, ok := s.users[cur]; ok {
				u.blk = blk
				s.users[cur] = u
			}
			if cur.sideEffect() != sideEffectNone {
				b.forArgs(cur, take)
			}
		}
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		b.forArgs(cur, take)
	}
	s.stack = stack
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			// What returns more than one value, a call, has an effect.
			if cur.sideEffect() != sideEffectNone || cur.rValue.Valid() && s.taken[cur.rValue.ID()] != 0 {
				b.forArgs(cur, func(v Value) { s.live[v.ID()]++ })
			}
		}
	}

	// What takes a length for a check is a part of the checks against it: its comparison, or the
	// subtraction it compares with, where only checks' comparisons use that.
	for _, c := range s.checks {
		u, ok := s.users[c.user]
		if !ok || u.counted {
			continue
		}
		u.counted = true
		s.users[c.user] = u
		if c.user == c.cmp || s.live[c.user.rValue.ID()] == u.k {
			s.limits[c.limit].parts++
		}
	}

	// The web's values: where each is defined, and what takes them, which must be the parts, and the
	// arguments of its parameters.
	s.seen = resetCounts(s.seen, n)
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for i, p := range blk.params.View() {
			li, ok := s.limitOf[s.find(p.ID())]
			if !ok {
				continue
			}
			l := &s.limits[li]
			if blk.EntryBlock() {
				l.bad = true
			}
			s.member(b, p, li)
			for _, pred := range blk.preds {
				l.argUses++
				s.member(b, b.resolveAlias(pred.branch.vs.View()[i]), li)
			}
		}
	}
	for _, c := range s.checks {
		s.member(b, c.lenV, c.limit)
	}

	clear(s.limitAt)
	limited := false
	for li := range s.limits {
		l := &s.limits[li]
		at := l.count(l.d)
		l.ok = !l.bad && at > l.defs && l.parts >= 2 && l.liveUses == l.parts+l.argUses
		limited = limited || l.ok
	}
	if !limited {
		return
	}
	s.limitOfValue = resetValues(s.limitOfValue, n)
	for _, m := range s.members {
		if !s.limits[m.limit].ok {
			continue
		}
		if def := b.InstructionOfValue(m.v); def != nil {
			if s.limitAt == nil {
				s.limitAt = map[*Instruction]struct{}{}
			}
			s.limitAt[def] = struct{}{}
		} else {
			s.limitOfValue[m.v.ID()] = m.v
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for cur := blk.rootInstr; cur != nil; cur = cur.next {
			if _, ok := s.limitAt[cur]; !ok {
				continue
			}
			first, rest := cur.Returns()
			s.limitAfter(b, blk, cur, first)
			for _, v := range rest {
				s.limitAfter(b, blk, cur, v)
			}
		}
	}
	for _, blk := range b.reversePostOrderedBasicBlocks {
		for i, p := range blk.params.View() {
			if li, ok := s.limitOf[s.find(p.ID())]; !ok || !s.limits[li].ok {
				continue
			}
			for _, pred := range blk.preds {
				args := pred.branch.vs.View()
				args[i] = s.limitOfValue[b.resolveAlias(args[i]).ID()]
			}
		}
	}
	for _, c := range s.checks {
		l := &s.limits[c.limit]
		if !l.ok {
			continue
		}
		limit := s.limitOfValue[c.lenV.ID()]
		if c.user != c.cmp {
			// The frontend's form stays, which a loop may have its subtraction hoisted out of: it takes the
			// limit, less what more the check's ceiling is, which is the length less the ceiling still.
			if c.ceil == l.d {
				c.cmp.v2 = limit
			} else {
				k := b.insertBefore(s.users[c.user].blk, c.user, b.AllocateInstruction().AsIconst64(c.ceil-l.d))
				c.user.v, c.user.v2 = limit, k
			}
			continue
		}
		end := c.ext
		if c.ceil != l.d {
			k := b.insertBefore(c.blk, c.cmp, b.AllocateInstruction().AsIconst64(c.ceil-l.d))
			end = b.insertBefore(c.blk, c.cmp, b.AllocateInstruction().AsIadd(c.ext, k))
		}
		c.cmp.v, c.cmp.v2, c.cmp.u1 = limit, end, uint64(IntegerCmpCondSignedLessThan)
	}
}

// limitAfter inserts after def, in blk, the limit of v, which def returns, where v is of a web taking limits.
func (s *limitScratch) limitAfter(b *builder, blk *basicBlock, def *Instruction, v Value) {
	li, ok := s.limitOf[s.find(v.ID())]
	if !ok || !s.limits[li].ok {
		return
	}
	k := b.AllocateInstruction().AsIconst64(s.limits[li].d)
	d := b.insertBefore(blk, def.next, k)
	s.limitOfValue[v.ID()] = b.insertBefore(blk, k.next, b.AllocateInstruction().AsIsub(v, d))
}

// member counts v, once, as a value of the web of limits[li]: what takes it, and whether it is defined
// by an instruction, which the limit then takes a subtraction after.
func (s *limitScratch) member(b *builder, v Value, li int) {
	if s.seen[v.ID()] != 0 {
		return
	}
	s.seen[v.ID()] = 1
	l := &s.limits[li]
	l.liveUses += int(s.live[v.ID()])
	if b.InstructionOfValue(v) != nil {
		l.defs++
	}
	s.members = append(s.members, limitMember{v: v, limit: li})
}

// find is the value standing for v's web.
func (s *limitScratch) find(v ValueID) ValueID {
	for s.web[v] != v {
		s.web[v] = s.web[s.web[v]]
		v = s.web[v]
	}
	return v
}

func (s *limitScratch) union(a, b ValueID) {
	if a, b = s.find(a), s.find(b); a != b {
		s.web[a] = b
	}
}

// resetWeb returns web, or a slice in its place, of n values, each its own.
func resetWeb(web []ValueID, n int) []ValueID {
	if cap(web) < n {
		web = make([]ValueID, n)
	}
	web = web[:n]
	for i := range web {
		web[i] = ValueID(i)
	}
	return web
}

// resetValues returns values, or a slice in its place, of n invalid values.
func resetValues(values []Value, n int) []Value {
	if cap(values) < n {
		values = make([]Value, n)
	}
	values = values[:n]
	for i := range values {
		values[i] = ValueInvalid
	}
	return values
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

// limitScratch is passLimitBoundsChecksOpt's: the checks it found and the webs of lengths they compare
// with, by the value standing for each in limitOf and by the instructions defining its values in limitAt,
// which values what has an effect takes, however far, how many such instructions take each value, each
// check's part taking a length, and the limit standing for each of a web's values.
type limitScratch struct {
	checks       []limitCheck
	limits       []limitOf
	members      []limitMember
	limitOf      map[ValueID]int
	limitAt      map[*Instruction]struct{}
	users        map[*Instruction]limitUser
	taken, live  []int32
	seen         []int32
	stack        []*Instruction
	web          []ValueID
	limitOfValue []Value
}

// limitCheck is a bounds check passLimitBoundsChecksOpt can compare with a limit: cmp, in blk, is
// `lenV < ext + ceil`, or `ext > lenV - ceil`, lenV being of the web of limits[limit], which user takes.
type limitCheck struct {
	blk       *basicBlock
	cmp, user *Instruction
	ext, lenV Value
	ceil      uint64
	limit     int
}

// limitUser is how many checks a part taking a length is of, and the block it is in.
type limitUser struct {
	k       int32
	counted bool
	blk     *basicBlock
}

// limitMember is a value of the web of limits[limit].
type limitMember struct {
	v     Value
	limit int
}

// limitOf is the limit of the n checks against a web of lengths: each less d, d being the ceiling most of
// them have, where ok. ceils counts the checks at each ceiling, of which there are a few. parts is how many
// uses of the web's values are parts of the checks, argUses how many are arguments to its parameters, and
// liveUses how many there are; defs is how many of its values an instruction defines.
type limitOf struct {
	n, parts, argUses, liveUses, defs int
	ceils                             []ceilCount
	d                                 uint64
	bad, ok                           bool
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
