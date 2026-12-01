package ssa

import (
	"fmt"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestPassLimitBoundsChecks(t *testing.T) {
	// build checks one address per ceiling against a memory length loaded in the entry block, after
	// extra, which may use the length, and returns the checks' exits and the length.
	build := func(ceils []uint64, extra func(b *builder, memLen Value), limitForm ...bool) (*builder, []*Instruction, Value) {
		b := NewBuilder().(*builder)
		entry := b.AllocateBasicBlock()
		ctx := entry.AddParam(b, TypeI64)
		var bases []Value
		for range ceils {
			bases = append(bases, entry.AddParam(b, TypeI32))
		}
		b.SetCurrentBlock(entry)
		memLen := b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()
		if extra != nil {
			extra(b, memLen)
		}
		var exits []*Instruction
		for i, ceil := range ceils {
			if i < len(limitForm) && limitForm[i] {
				exits = append(exits, insertLimitFormBoundsCheck(b, ctx, memLen, bases[i], ceil))
			} else {
				exits = append(exits, insertMemoryBoundsCheck(b, ctx, memLen, bases[i], ceil))
			}
		}
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(entry)
		passCalculateImmediateDominators(b)
		return b, exits, memLen
	}
	// eval computes v from the length and the checks' addresses, which are the entry's parameters after
	// the context.
	var eval func(b *builder, v Value, memLen uint64, bases []uint32) uint64
	eval = func(b *builder, v Value, memLen uint64, bases []uint32) uint64 {
		v = b.resolveAlias(v)
		instr := b.InstructionOfValue(v)
		if instr == nil {
			for i := range bases {
				if b.entryBlk().Param(i+1) == v {
					return uint64(bases[i])
				}
			}
			// Any other parameter is a length's, or a limit's, which every edge passes alike.
			for _, blk := range b.reversePostOrderedBasicBlocks {
				for i, p := range blk.params.View() {
					if p == v && !blk.EntryBlock() {
						return eval(b, blk.preds[0].branch.vs.View()[i], memLen, bases)
					}
				}
			}
			panic(fmt.Sprintf("unknown value %v", v))
		}
		switch instr.Opcode() {
		case OpcodeLoad:
			return memLen
		case OpcodeIconst:
			return instr.ConstantVal()
		case OpcodeUExtend:
			return eval(b, instr.Arg(), memLen, bases)
		case OpcodeIadd, OpcodeIsub:
			x, y := instr.Arg2()
			if instr.Opcode() == OpcodeIadd {
				return eval(b, x, memLen, bases) + eval(b, y, memLen, bases)
			}
			return eval(b, x, memLen, bases) - eval(b, y, memLen, bases)
		}
		panic(fmt.Sprintf("unexpected %v", instr.Opcode()))
	}
	// outOfBounds evaluates the condition of exit.
	outOfBounds := func(b *builder, exit *Instruction, memLen uint64, bases []uint32) bool {
		_, cond, _ := exit.ExitIfTrueWithCodeData()
		x, y, c := b.InstructionOfValue(b.resolveAlias(cond)).IcmpData()
		xv, yv := eval(b, x, memLen, bases), eval(b, y, memLen, bases)
		switch c {
		case IntegerCmpCondUnsignedLessThan:
			return xv < yv
		case IntegerCmpCondSignedLessThan:
			return int64(xv) < int64(yv)
		case IntegerCmpCondUnsignedGreaterThan:
			return xv > yv
		}
		panic(c)
	}
	// limited reports whether exit compares with a limit the pass made: in the first form, or in the
	// frontend's other, with the limit or the limit less a constant.
	limited := func(b *builder, exit *Instruction) bool {
		isLimit := func(v Value) bool {
			for _, l := range b.limitScratch.limitOfValue {
				if l.Valid() && l == b.resolveAlias(v) {
					return true
				}
			}
			return false
		}
		_, cond, _ := exit.ExitIfTrueWithCodeData()
		x, y, c := b.InstructionOfValue(b.resolveAlias(cond)).IcmpData()
		switch c {
		case IntegerCmpCondSignedLessThan:
			return isLimit(x)
		case IntegerCmpCondUnsignedGreaterThan:
			sub := b.InstructionOfValue(b.resolveAlias(y))
			return isLimit(y) || sub != nil && sub.opcode == OpcodeIsub && isLimit(sub.v)
		}
		return false
	}

	t.Run("exact at and around every length and address", func(t *testing.T) {
		ceils := []uint64{8, 4, 8, 1, 16, 8}
		b, exits, _ := build(ceils, nil)
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.True(t, limited(b, exit))
		}
		for _, memLen := range []uint64{0, 1, 3, 7, 8, 9, 16, 65536, 1 << 32} {
			for _, base := range []uint64{0, 1, 7, 8, 9, 65520, 65528, 65532, 65535, 65536, 1<<32 - 8, 1<<32 - 1} {
				bases := make([]uint32, len(ceils))
				for i := range bases {
					bases[i] = uint32(base)
				}
				for i, exit := range exits {
					require.Equal(t, base+ceils[i] > memLen, outOfBounds(b, exit, memLen, bases),
						"memLen %d base %d ceil %d", memLen, base, ceils[i])
				}
			}
		}
	})

	t.Run("the frontend's other form too, exact at and around every length and address", func(t *testing.T) {
		ceils := []uint64{8, 0x8e0730, 8, 4, 0x8e0760, 1}
		limitForm := []bool{true, false, false, true, false, true}
		b, exits, memLen := build(ceils, nil, limitForm...)
		passLimitBoundsChecksOpt(b)
		for i, exit := range exits {
			require.True(t, limited(b, exit))
			// That form stays, so that a loop keeps its subtraction hoisted.
			_, cond, _ := exit.ExitIfTrueWithCodeData()
			_, _, c := b.InstructionOfValue(cond).IcmpData()
			require.Equal(t, limitForm[i], c == IntegerCmpCondUnsignedGreaterThan)
		}
		// The length's only live use left is the limit.
		uses := map[Value]int{}
		for cur := b.entryBlk().rootInstr; cur != nil; cur = cur.next {
			b.forArgs(cur, func(v Value) { uses[v]++ })
		}
		var takers []Opcode
		for cur := b.entryBlk().rootInstr; cur != nil; cur = cur.next {
			if cur.sideEffect() == sideEffectNone && uses[cur.rValue] == 0 {
				continue
			}
			b.forArgs(cur, func(v Value) {
				if v == memLen {
					takers = append(takers, cur.opcode)
				}
			})
		}
		require.Equal(t, []Opcode{OpcodeIsub}, takers)
		for _, mem := range []uint64{0, 1, 3, 7, 8, 9, 65536, 0x8e0730, 0x8e0760, 1 << 32} {
			for _, base := range []uint64{0, 1, 7, 8, 9, 65528, 65532, 65535, 65536, 1<<32 - 8, 1<<32 - 1} {
				bases := make([]uint32, len(ceils))
				for i := range bases {
					bases[i] = uint32(base)
				}
				for i, exit := range exits {
					if limitForm[i] && mem < ceils[i] {
						continue // The minimum size covers the access where the frontend makes this form.
					}
					require.Equal(t, base+ceils[i] > mem, outOfBounds(b, exit, mem, bases),
						"memLen %d base %d ceil %d", mem, base, ceils[i])
				}
			}
		}
	})

	t.Run("a subtraction two checks share", func(t *testing.T) {
		var sub Value
		b, exits, _ := build([]uint64{8}, func(b *builder, memLen Value) {
			entry := b.entryBlk()
			ctx := entry.Param(0)
			k := b.AllocateInstruction().AsIconst64(8).Insert(b).Return()
			sub = b.AllocateInstruction().AsIsub(memLen, k).Insert(b).Return()
			for range 2 {
				ext := b.AllocateInstruction().AsUExtend(entry.AddParam(b, TypeI32), 32, 64).Insert(b).Return()
				cond := b.AllocateInstruction().AsIcmp(ext, sub, IntegerCmpCondUnsignedGreaterThan).Insert(b).Return()
				b.AllocateInstruction().AsExitIfTrueWithCode(ctx, cond, nativeapi.ExitCodeMemoryOutOfBounds).Insert(b)
			}
		})
		passLimitBoundsChecksOpt(b)
		require.True(t, limited(b, exits[0]))
		n := 0
		for cur := b.entryBlk().rootInstr; cur != nil; cur = cur.next {
			if isBoundsCheck(cur) {
				require.True(t, limited(b, cur))
				n++
			}
			b.forArgs(cur, func(v Value) { require.NotEqual(t, sub, v) })
		}
		require.Equal(t, 3, n)
	})

	t.Run("not where one subtraction is all that takes the length", func(t *testing.T) {
		var exits []*Instruction
		b, _, _ := build(nil, func(b *builder, memLen Value) {
			entry := b.entryBlk()
			k := b.AllocateInstruction().AsIconst64(8).Insert(b).Return()
			sub := b.AllocateInstruction().AsIsub(memLen, k).Insert(b).Return()
			for range 2 {
				ext := b.AllocateInstruction().AsUExtend(entry.AddParam(b, TypeI32), 32, 64).Insert(b).Return()
				cond := b.AllocateInstruction().AsIcmp(ext, sub, IntegerCmpCondUnsignedGreaterThan).Insert(b).Return()
				exits = append(exits, b.AllocateInstruction().AsExitIfTrueWithCode(entry.Param(0), cond, nativeapi.ExitCodeMemoryOutOfBounds).Insert(b))
			}
		})
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.False(t, limited(b, exit))
		}
	})

	t.Run("not where the subtraction has another use", func(t *testing.T) {
		b, exits, memLen := build([]uint64{8, 8}, nil, true, true)
		var sub Value
		for cur := b.entryBlk().rootInstr; cur != nil; cur = cur.next {
			if cur.opcode == OpcodeIsub {
				sub = cur.Return()
				break
			}
		}
		require.True(t, sub.Valid())
		b.AllocateInstruction().AsStore(OpcodeStore, sub, b.entryBlk().Param(0), 16).Insert(b)
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.False(t, limited(b, exit))
		}
		require.True(t, memLen.Valid())
	})

	t.Run("the most common ceiling compares with the limit alone", func(t *testing.T) {
		b, exits, memLen := build([]uint64{4, 8, 8, 1}, nil)
		passLimitBoundsChecksOpt(b)
		// memLen's load is followed by the limit, memLen - 8.
		load := b.InstructionOfValue(memLen)
		sub := load.next.next
		require.Equal(t, OpcodeIsub, sub.Opcode())
		x, y := sub.Arg2()
		require.Equal(t, memLen, x)
		require.Equal(t, uint64(8), b.InstructionOfValue(y).ConstantVal())
		for i, wantAdd := range []bool{true, false, false, true} {
			_, cond, _ := exits[i].ExitIfTrueWithCodeData()
			lim, end, _ := b.InstructionOfValue(cond).IcmpData()
			require.Equal(t, sub.Return(), lim)
			require.Equal(t, wantAdd, b.InstructionOfValue(end).Opcode() == OpcodeIadd, i)
		}
	})

	t.Run("a tie takes the lower ceiling", func(t *testing.T) {
		b, _, memLen := build([]uint64{8, 4, 8, 4}, nil)
		passLimitBoundsChecksOpt(b)
		_, y := b.InstructionOfValue(memLen).next.next.Arg2()
		require.Equal(t, uint64(4), b.InstructionOfValue(y).ConstantVal())
	})

	t.Run("not where the length has another use", func(t *testing.T) {
		b, exits, _ := build([]uint64{8, 8}, func(b *builder, memLen Value) {
			// memory.size, say.
			b.AllocateInstruction().AsStore(OpcodeStore, memLen, b.entryBlk().Param(0), 16).Insert(b)
		})
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.False(t, limited(b, exit))
		}
	})

	t.Run("a removed check's comparison is no use", func(t *testing.T) {
		b, exits, _ := build([]uint64{8, 8, 8}, nil)
		b.entryBlk().removeInstruction(exits[2])
		passLimitBoundsChecksOpt(b)
		require.True(t, limited(b, exits[0]))
		require.True(t, limited(b, exits[1]))
	})

	t.Run("not where no ceiling is shared", func(t *testing.T) {
		b, exits, _ := build([]uint64{8, 4}, nil)
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.False(t, limited(b, exit))
		}
	})

	t.Run("each length its own limit", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry := b.AllocateBasicBlock()
		ctx, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		len0 := b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()
		len1 := b.AllocateInstruction().AsLoad(ctx, 24, TypeI64).Insert(b).Return()
		var exits []*Instruction
		for _, c := range []struct {
			memLen Value
			ceil   uint64
		}{{len0, 4}, {len1, 8}, {len0, 4}, {len1, 8}} {
			exits = append(exits, insertMemoryBoundsCheck(b, ctx, c.memLen, base, c.ceil))
		}
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(entry)
		passCalculateImmediateDominators(b)
		passLimitBoundsChecksOpt(b)
		for i, want := range []Value{len0, len1, len0, len1} {
			_, cond, _ := exits[i].ExitIfTrueWithCodeData()
			lim, end, _ := b.InstructionOfValue(cond).IcmpData()
			x, _ := b.InstructionOfValue(lim).Arg2()
			require.Equal(t, want, x)
			require.Equal(t, OpcodeUExtend, b.InstructionOfValue(end).Opcode())
		}
	})

	// loop builds a loop whose header takes the memory length as a parameter, which the entry loads, and
	// each of backs back edges loads again, as after a call. The header checks heads against the parameter,
	// each back edge's block bodies against the length it loaded, all at the one address, the entry's
	// second parameter, in the frontend's other form where limitForm. extra may use the lengths, the
	// entry's first.
	type check struct {
		ceil      uint64
		limitForm bool
	}
	loop := func(heads, bodies []check, backs int, extra func(b *builder, lens []Value)) (*builder, []*Instruction, *basicBlock, []Value) {
		b := NewBuilder().(*builder)
		entry, header, exit := b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, base, cond := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		lens := []Value{b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()}
		b.AllocateInstruction().AsJump(ValuesNil.Append(&b.varLengthPool, lens[0]), header).Insert(b)
		b.Seal(entry)
		var exits []*Instruction
		checks := func(memLen Value, cs []check) {
			for _, c := range cs {
				if c.limitForm {
					exits = append(exits, insertLimitFormBoundsCheck(b, ctx, memLen, base, c.ceil))
				} else {
					exits = append(exits, insertMemoryBoundsCheck(b, ctx, memLen, base, c.ceil))
				}
			}
		}
		param := header.AddParam(b, TypeI64)
		b.SetCurrentBlock(header)
		checks(param, heads)
		brz := b.AllocateInstruction()
		brz.AsBrz(cond, ValuesNil, exit)
		b.InsertInstruction(brz)
		next := b.AllocateBasicBlock()
		b.AllocateInstruction().AsJump(ValuesNil, next).Insert(b)
		for k := range backs {
			body := next
			b.SetCurrentBlock(body)
			b.Seal(body)
			memLen := b.AllocateInstruction().AsLoad(ctx, 8, TypeI64).Insert(b).Return()
			lens = append(lens, memLen)
			checks(memLen, bodies)
			args := ValuesNil.Append(&b.varLengthPool, memLen)
			if k == backs-1 {
				b.AllocateInstruction().AsJump(args, header).Insert(b)
				break
			}
			b.AllocateInstruction().AsBrnz(cond, args, header).Insert(b)
			next = b.AllocateBasicBlock()
			b.AllocateInstruction().AsJump(ValuesNil, next).Insert(b)
		}
		b.Seal(header)
		b.SetCurrentBlock(exit)
		b.Seal(exit)
		if extra != nil {
			extra(b, lens)
		}
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		passCalculateImmediateDominators(b)
		return b, exits, header.(*basicBlock), lens
	}

	t.Run("a loop's length, a parameter a call loads again, exact at and around every length and address", func(t *testing.T) {
		heads := []check{{8, false}, {8, true}, {4, false}, {0x8e0730, false}}
		bodies := []check{{8, false}, {16, true}, {1, false}}
		b, exits, header, lens := loop(heads, bodies, 1, nil)
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.True(t, limited(b, exit))
		}
		// The header's parameter takes the limits of the lengths each edge loaded, which nothing else takes.
		for i, pred := range header.preds {
			arg := b.InstructionOfValue(pred.branch.vs.View()[0])
			require.Equal(t, OpcodeIsub, arg.opcode)
			x, y := arg.Arg2()
			require.Equal(t, lens[i], x)
			require.Equal(t, uint64(8), b.InstructionOfValue(y).ConstantVal())
		}
		ceils := append(heads, bodies...)
		for _, mem := range []uint64{0, 1, 3, 7, 8, 9, 16, 65536, 0x8e0730, 1 << 32} {
			for _, base := range []uint64{0, 1, 7, 8, 9, 65520, 65528, 65535, 65536, 1<<32 - 8, 1<<32 - 1} {
				for i, exit := range exits {
					if ceils[i].limitForm && mem < ceils[i].ceil {
						continue // The minimum size covers the access where the frontend makes this form.
					}
					require.Equal(t, base+ceils[i].ceil > mem, outOfBounds(b, exit, mem, []uint32{uint32(base)}),
						"memLen %d base %d ceil %d", mem, base, ceils[i].ceil)
				}
			}
		}
	})

	t.Run("not where a length of the loop's has another use", func(t *testing.T) {
		for i := range 2 {
			b, exits, _, _ := loop([]check{{8, false}, {8, false}, {8, false}}, []check{{8, false}}, 1, func(b *builder, lens []Value) {
				b.AllocateInstruction().AsStore(OpcodeStore, lens[i], b.entryBlk().Param(0), 16).Insert(b)
			})
			passLimitBoundsChecksOpt(b)
			for _, exit := range exits {
				require.False(t, limited(b, exit))
			}
		}
	})

	t.Run("only where more checks are at the ceiling than lengths are loaded", func(t *testing.T) {
		// Three loads: the entry's and two back edges'.
		for at, want := range map[int]bool{2: false, 3: false, 4: true} {
			heads := make([]check, at)
			for i := range heads {
				heads[i] = check{8, i%2 == 1}
			}
			b, exits, _, _ := loop(heads, nil, 2, nil)
			passLimitBoundsChecksOpt(b)
			for _, exit := range exits {
				require.Equal(t, want, limited(b, exit), at)
			}
		}
	})

	t.Run("not where the length is the function's parameter", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry := b.AllocateBasicBlock()
		ctx, memLen, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		exits := []*Instruction{insertMemoryBoundsCheck(b, ctx, memLen, base, 8), insertMemoryBoundsCheck(b, ctx, memLen, base, 8)}
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(entry)
		passCalculateImmediateDominators(b)
		passLimitBoundsChecksOpt(b)
		for _, exit := range exits {
			require.False(t, limited(b, exit))
		}
	})

	t.Run("a removed check's subtraction is no use", func(t *testing.T) {
		b, exits, _ := build([]uint64{8, 8, 8}, nil, true, true, true)
		b.entryBlk().removeInstruction(exits[2])
		passLimitBoundsChecksOpt(b)
		require.True(t, limited(b, exits[0]))
		require.True(t, limited(b, exits[1]))
	})

	t.Run("nothing to limit", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry := b.AllocateBasicBlock()
		ctx := entry.AddParam(b, TypeI64)
		b.SetCurrentBlock(entry)
		b.AllocateInstruction().AsExitIfTrueWithCode(ctx, entry.AddParam(b, TypeI32), nativeapi.ExitCodeMemoryOutOfBounds).Insert(b)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(entry)
		passCalculateImmediateDominators(b)
		passLimitBoundsChecksOpt(b)
		require.Equal(t, 0, len(b.limitScratch.checks))
	})
}

// insertLimitFormBoundsCheck inserts the frontend's check of an access the memory's minimum size covers:
// `zext(base) > memoryLen - ceil`.
func insertLimitFormBoundsCheck(b *builder, ctx, memoryLen, base Value, ceil uint64) *Instruction {
	ceilValue := b.AllocateInstruction().AsIconst64(ceil).Insert(b).Return()
	limit := b.AllocateInstruction().AsIsub(memoryLen, ceilValue).Insert(b).Return()
	extended := b.AllocateInstruction().AsUExtend(base, 32, 64).Insert(b).Return()
	condition := b.AllocateInstruction().AsIcmp(extended, limit, IntegerCmpCondUnsignedGreaterThan).Insert(b).Return()
	return b.AllocateInstruction().AsExitIfTrueWithCode(ctx, condition, nativeapi.ExitCodeMemoryOutOfBounds).Insert(b)
}
