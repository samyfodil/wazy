package ssa

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func insertMemoryBoundsCheck(b *builder, ctx, memoryLen, base Value, ceil uint64) *Instruction {
	ceilValue := b.AllocateInstruction().AsIconst64(ceil).Insert(b).Return()
	extended := b.AllocateInstruction().AsUExtend(base, 32, 64).Insert(b).Return()
	end := b.AllocateInstruction().AsIadd(extended, ceilValue).Insert(b).Return()
	condition := b.AllocateInstruction().AsIcmp(memoryLen, end, IntegerCmpCondUnsignedLessThan).Insert(b).Return()
	return b.AllocateInstruction().AsExitIfTrueWithCode(ctx, condition, nativeapi.ExitCodeMemoryOutOfBounds).Insert(b)
}

func countMemoryBoundsChecks(b *builder) int {
	count := 0
	for blk := b.blockIteratorBegin(); blk != nil; blk = b.blockIteratorNext() {
		for instr := blk.rootInstr; instr != nil; instr = instr.next {
			if _, _, _, ok := memoryBoundsCheckData(b, instr); ok {
				count++
			}
		}
	}
	return count
}

func TestPassDominatedMemoryBoundsElimination(t *testing.T) {
	t.Run("same block", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry := b.AllocateBasicBlock()
		ctx, memoryLen, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 8)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 4)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(entry)
		passCalculateImmediateDominators(b)

		passDominatedMemoryBoundsEliminationOpt(b)
		require.Equal(t, 1, countMemoryBoundsChecks(b))
	})

	t.Run("through alias in dominated block", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry, child := b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, memoryLen, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 8)
		b.AllocateInstruction().AsJump(ValuesNil, child).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(child)
		alias := b.allocateValue(TypeI32)
		b.alias(alias, base)
		insertMemoryBoundsCheck(b, ctx, memoryLen, alias, 4)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(child)
		passCalculateImmediateDominators(b)

		passDominatedMemoryBoundsEliminationOpt(b)
		require.Equal(t, 1, countMemoryBoundsChecks(b))
	})

	t.Run("non-dominating sibling", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry, checked, unchecked, merge := b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, memoryLen, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		brz := b.AllocateInstruction()
		brz.AsBrz(base, ValuesNil, checked)
		brz.Insert(b)
		b.AllocateInstruction().AsJump(ValuesNil, unchecked).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(checked)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 8)
		b.AllocateInstruction().AsJump(ValuesNil, merge).Insert(b)
		b.Seal(checked)
		b.SetCurrentBlock(unchecked)
		b.AllocateInstruction().AsJump(ValuesNil, merge).Insert(b)
		b.Seal(unchecked)
		b.SetCurrentBlock(merge)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 4)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(merge)
		passSortSuccessors(b)
		passCalculateImmediateDominators(b)

		passDominatedMemoryBoundsEliminationOpt(b)
		require.Equal(t, 2, countMemoryBoundsChecks(b))
	})

	t.Run("weaker dominating check", func(t *testing.T) {
		b := NewBuilder().(*builder)
		entry, child := b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, memoryLen, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 4)
		b.AllocateInstruction().AsJump(ValuesNil, child).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(child)
		insertMemoryBoundsCheck(b, ctx, memoryLen, base, 8)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(child)
		passCalculateImmediateDominators(b)

		passDominatedMemoryBoundsEliminationOpt(b)
		require.Equal(t, 2, countMemoryBoundsChecks(b))
	})

	t.Run("different memory, same base and ceil (multi-memory)", func(t *testing.T) {
		// A dominating check against one memory's length must never eliminate a
		// check against a DIFFERENT memory's length, even with the same base
		// address value and an equal-or-smaller ceil -- the two checks guard
		// different buffers. See memoryBoundsCheckData's memLen doc comment.
		b := NewBuilder().(*builder)
		entry, child := b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, memLen0, memLen1, base := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI32)
		b.SetCurrentBlock(entry)
		insertMemoryBoundsCheck(b, ctx, memLen0, base, 8)
		b.AllocateInstruction().AsJump(ValuesNil, child).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(child)
		insertMemoryBoundsCheck(b, ctx, memLen1, base, 4) // Different memory's length, smaller ceil.
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(child)
		passCalculateImmediateDominators(b)

		passDominatedMemoryBoundsEliminationOpt(b)
		require.Equal(t, 2, countMemoryBoundsChecks(b))
	})

	// twoBlocks checks an address in entry and again, for a smaller ceil, in a block entry dominates, each
	// computing its address and memory length with addr and length, and returns how many checks are left.
	twoBlocks := func(addr func(b *builder, x Value) Value, length func(b *builder, ctx Value) Value) int {
		b := NewBuilder().(*builder)
		entry, child := b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, x := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64)
		b.SetCurrentBlock(entry)
		insertMemoryBoundsCheck(b, ctx, length(b, ctx), addr(b, x), 8)
		b.AllocateInstruction().AsJump(ValuesNil, child).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(child)
		insertMemoryBoundsCheck(b, ctx, length(b, ctx), addr(b, x), 4)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(child)
		passCalculateImmediateDominators(b)
		passDominatedMemoryBoundsEliminationOpt(b)
		return countMemoryBoundsChecks(b)
	}
	wrap := func(b *builder, x Value) Value {
		return b.AllocateInstruction().AsIreduce(x, TypeI32).Insert(b).Return()
	}
	load := func(b *builder, from Value, off uint32) Value {
		return b.AllocateInstruction().AsLoad(from, off, TypeI64).MarkContextLoad().Insert(b).Return()
	}
	localLen := func(off uint32) func(b *builder, ctx Value) Value {
		return func(b *builder, ctx Value) Value { return load(b, ctx, off) }
	}

	t.Run("wraps of one value in two blocks", func(t *testing.T) {
		var memLen Value
		require.Equal(t, 1, twoBlocks(wrap, func(b *builder, ctx Value) Value {
			if !memLen.Valid() {
				memLen = load(b, ctx, 16)
			}
			return memLen
		}))
	})

	t.Run("length reloaded from one place", func(t *testing.T) {
		require.Equal(t, 1, twoBlocks(wrap, localLen(16)))
	})

	t.Run("imported memory's length reloaded through its instance", func(t *testing.T) {
		require.Equal(t, 1, twoBlocks(wrap, func(b *builder, ctx Value) Value { return load(b, load(b, ctx, 16), 8) }))
	})

	t.Run("lengths loaded from two places", func(t *testing.T) {
		offs := []uint32{16, 32}
		require.Equal(t, 2, twoBlocks(wrap, func(b *builder, ctx Value) Value {
			off := offs[0]
			offs = offs[1:]
			return load(b, ctx, off)
		}))
	})

	t.Run("wraps of two values", func(t *testing.T) {
		require.Equal(t, 2, twoBlocks(func(b *builder, x Value) Value {
			y := b.AllocateInstruction().AsIadd(x, b.AllocateInstruction().AsIconst64(0).Insert(b).Return()).Insert(b).Return()
			return wrap(b, y)
		}, localLen(16)))
	})

	// joined checks an address in entry against a length loaded there and again, for a smaller ceil, in a
	// loop whose header takes its length as a parameter: the one entry loaded, then what again makes in the
	// loop, and through a second parameter of a block in the loop where nested. It returns how many checks
	// are left.
	joinedIn := func(b *builder, first, again func(b *builder, ctx, x Value) Value, nested bool) int {
		entry, header, body, exit := b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, x := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64)
		// Parameters before and after the length, of its type and of another, are no part of its web.
		before, lenP, after := header.AddParam(b, TypeI32), header.AddParam(b, TypeI64), header.AddParam(b, TypeI64)
		b.SetCurrentBlock(entry)
		memLen := first(b, ctx, x)
		insertMemoryBoundsCheck(b, ctx, memLen, wrap(b, x), 8)
		args := func(l Value) Values {
			return ValuesNil.Append(&b.varLengthPool, wrap(b, x)).Append(&b.varLengthPool, l).Append(&b.varLengthPool, x)
		}
		b.AllocateInstruction().AsJump(args(memLen), header).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(header)
		insertMemoryBoundsCheck(b, ctx, lenP, wrap(b, x), 4)
		reloaded := again(b, ctx, x)
		if nested {
			bodyLen := body.AddParam(b, TypeI64)
			b.AllocateInstruction().AsBrnz(before, ValuesNil.Append(&b.varLengthPool, reloaded), body).Insert(b)
			b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)
			b.SetCurrentBlock(body)
			b.AllocateInstruction().AsJump(args(bodyLen), header).Insert(b)
		} else {
			b.AllocateInstruction().AsBrnz(before, args(reloaded), header).Insert(b)
			b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)
			b.SetCurrentBlock(body)
			b.AllocateInstruction().AsJump(ValuesNil, exit).Insert(b)
		}
		b.SetCurrentBlock(exit)
		b.AllocateInstruction().AsReturn(ValuesNil.Append(&b.varLengthPool, after)).Insert(b)
		b.Seal(header)
		b.Seal(body)
		b.Seal(exit)
		passDeadBlockEliminationOpt(b)
		passCalculateImmediateDominators(b)
		passDominatedMemoryBoundsEliminationOpt(b)
		return countMemoryBoundsChecks(b)
	}
	joined := func(first, again func(b *builder, ctx, x Value) Value, nested bool) int {
		return joinedIn(NewBuilder().(*builder), first, again, nested)
	}
	lenAt := func(off uint32) func(b *builder, ctx, x Value) Value {
		return func(b *builder, ctx, _ Value) Value { return load(b, ctx, off) }
	}
	importedLenAt := func(off uint32) func(b *builder, ctx, x Value) Value {
		return func(b *builder, ctx, _ Value) Value { return load(b, load(b, ctx, off), 8) }
	}

	t.Run("length a loop takes as a parameter", func(t *testing.T) {
		for _, nested := range []bool{false, true} {
			require.Equal(t, 1, joined(lenAt(16), lenAt(16), nested))
			require.Equal(t, 1, joined(importedLenAt(24), importedLenAt(24), nested))
		}
	})

	t.Run("parameter that takes another memory's length too", func(t *testing.T) {
		for _, nested := range []bool{false, true} {
			require.Equal(t, 2, joined(lenAt(16), lenAt(32), nested))
			require.Equal(t, 2, joined(lenAt(32), lenAt(16), nested))
			require.Equal(t, 2, joined(importedLenAt(24), importedLenAt(40), nested))
			require.Equal(t, 2, joined(lenAt(16), importedLenAt(16), nested))
		}
	})

	t.Run("the next function's parameters", func(t *testing.T) {
		b := NewBuilder().(*builder)
		require.Equal(t, 1, joinedIn(b, lenAt(16), lenAt(16), false))
		passDeadCodeEliminationOpt(b) // which every function runs, and Init counts on.
		b.Init(&Signature{})
		require.Equal(t, 2, joinedIn(b, lenAt(16), lenAt(32), false))
		passDeadCodeEliminationOpt(b)
		b.Init(&Signature{})
		require.Equal(t, 1, joinedIn(b, lenAt(16), lenAt(16), true))
	})

	t.Run("parameter that takes what is no length", func(t *testing.T) {
		param := func(_ *builder, _, x Value) Value { return x }
		sum := func(b *builder, ctx, x Value) Value {
			return b.AllocateInstruction().AsIadd(load(b, ctx, 16), x).Insert(b).Return()
		}
		plain := func(b *builder, ctx, _ Value) Value {
			return b.AllocateInstruction().AsLoad(ctx, 16, TypeI64).Insert(b).Return()
		}
		for _, nested := range []bool{false, true} {
			for _, other := range []func(b *builder, ctx, x Value) Value{param, sum, plain} {
				require.Equal(t, 2, joined(lenAt(16), other, nested))
				require.Equal(t, 2, joined(other, lenAt(16), nested))
			}
		}
	})

	// indexed checks wrap(x) for 0x8000 bytes in entry and then, in a block entry dominates, the address
	// at(x, index(v)) for ceil, and returns how many checks are left.
	indexed := func(at func(b *builder, x, i Value) Value, index func(b *builder, v Value) Value, ceil uint64) int {
		b := NewBuilder().(*builder)
		entry, child := b.AllocateBasicBlock(), b.AllocateBasicBlock()
		ctx, x, v := entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64), entry.AddParam(b, TypeI64)
		b.SetCurrentBlock(entry)
		memLen := load(b, ctx, 16)
		insertMemoryBoundsCheck(b, ctx, memLen, wrap(b, x), 0x8000)
		b.AllocateInstruction().AsJump(ValuesNil, child).Insert(b)
		b.Seal(entry)
		b.SetCurrentBlock(child)
		insertMemoryBoundsCheck(b, ctx, memLen, at(b, x, index(b, v)), ceil)
		b.AllocateInstruction().AsReturn(ValuesNil).Insert(b)
		b.Seal(child)
		passCalculateImmediateDominators(b)
		passDominatedMemoryBoundsEliminationOpt(b)
		return countMemoryBoundsChecks(b)
	}
	wrapOfSum := func(b *builder, x, i Value) Value {
		return wrap(b, b.AllocateInstruction().AsIadd(x, i).Insert(b).Return())
	}
	sumOfWraps := func(b *builder, x, i Value) Value {
		return b.AllocateInstruction().AsIadd(wrap(b, x), wrap(b, i)).Insert(b).Return()
	}
	masked := func(b *builder, v Value) Value {
		shifted := b.AllocateInstruction().AsUshr(v, b.AllocateInstruction().AsIconst64(8).Insert(b).Return()).Insert(b).Return()
		return b.AllocateInstruction().AsBand(shifted, b.AllocateInstruction().AsIconst64(0x3ff0).Insert(b).Return()).Insert(b).Return()
	}

	t.Run("masked index into a checked struct", func(t *testing.T) {
		require.Equal(t, 1, indexed(wrapOfSum, masked, 0x8000-0x3ff0))
		require.Equal(t, 1, indexed(sumOfWraps, masked, 0x8000-0x3ff0))
	})

	t.Run("masked index past a checked struct", func(t *testing.T) {
		require.Equal(t, 2, indexed(wrapOfSum, masked, 0x8000-0x3ff0+1))
		require.Equal(t, 2, indexed(sumOfWraps, masked, 0x8000-0x3ff0+1))
	})

	t.Run("unbounded index", func(t *testing.T) {
		require.Equal(t, 2, indexed(wrapOfSum, func(_ *builder, v Value) Value { return v }, 1))
		require.Equal(t, 2, indexed(sumOfWraps, func(_ *builder, v Value) Value { return v }, 1))
	})

	t.Run("loaded byte index", func(t *testing.T) {
		require.Equal(t, 1, indexed(wrapOfSum, func(b *builder, v Value) Value {
			return b.AllocateInstruction().AsExtLoad(OpcodeUload8, v, 0, true).Insert(b).Return()
		}, 0x8000-0xff))
	})
}

func TestBuilder_upperBound(t *testing.T) {
	b := NewBuilder().(*builder)
	blk := b.AllocateBasicBlock()
	x32, x64 := blk.AddParam(b, TypeI32), blk.AddParam(b, TypeI64)
	b.SetCurrentBlock(blk)
	c32 := func(v uint32) Value { return b.AllocateInstruction().AsIconst32(v).Insert(b).Return() }
	c64 := func(v uint64) Value { return b.AllocateInstruction().AsIconst64(v).Insert(b).Return() }
	ins := func(i *Instruction) Value { return i.Insert(b).Return() }
	for _, tc := range []struct {
		name string
		v    Value
		exp  uint64
	}{
		{"i32 param", x32, 0xffff_ffff},
		{"i64 param", x64, ^uint64(0)},
		{"negative i32 constant", c32(0xffff_fff0), 0xffff_fff0},
		{"and", ins(b.AllocateInstruction().AsBand(x32, c32(0xff0))), 0xff0},
		{"and of constant first", ins(b.AllocateInstruction().AsBand(c64(0x70), x64)), 0x70},
		{"i32 shift", ins(b.AllocateInstruction().AsUshr(x32, c32(12))), 0xf_ffff},
		{"i32 shift count masked", ins(b.AllocateInstruction().AsUshr(x32, c32(33))), 0x7fff_ffff},
		{"i64 shift", ins(b.AllocateInstruction().AsUshr(x64, c64(40))), 0xff_ffff},
		{"shift by a variable", ins(b.AllocateInstruction().AsUshr(x64, x64)), ^uint64(0)},
		{"sum", ins(b.AllocateInstruction().AsIadd(ins(b.AllocateInstruction().AsBand(x32, c32(0xff))), c32(1))), 0x100},
		{"sum that can wrap", ins(b.AllocateInstruction().AsIadd(x32, c32(1))), 0xffff_ffff},
		{"zero-extension", ins(b.AllocateInstruction().AsUExtend(x32, 32, 64)), 0xffff_ffff},
		{"zero-extension of a byte", ins(b.AllocateInstruction().AsUExtend(x32, 8, 64)), 0xff},
		{"wrap", ins(b.AllocateInstruction().AsIreduce(x64, TypeI32)), 0xffff_ffff},
		{"wrap of a small value", ins(b.AllocateInstruction().AsIreduce(ins(b.AllocateInstruction().AsUshr(x64, c64(60))), TypeI32)), 0xf},
		{"16-bit load", ins(b.AllocateInstruction().AsExtLoad(OpcodeUload16, x64, 0, false)), 0xffff},
		{"32-bit load", ins(b.AllocateInstruction().AsExtLoad(OpcodeUload32, x64, 0, true)), 0xffff_ffff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.exp, b.upperBound(tc.v, 0))
		})
	}
}

func TestBuilder_passes(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pass is the optimization pass to run.
		pass,
		// postPass is run after the pass is executed, and can be used to test a pass that depends on another pass.
		postPass func(b *builder)
		// setup creates the SSA function in the given *builder.
		// TODO: when we have the text SSA IR parser, we can eliminate this `setup`,
		// 	we could directly decode the *builder from the `before` string. I am still
		//  constantly changing the format, so let's keep setup for now.
		// `verifier` is executed after executing pass, and can be used to
		// do the additional verification of the state of SSA function in addition to `after` text result.
		setup func(*builder) (verifier func(t *testing.T))
		// before is the expected SSA function after `setup` is executed.
		before,
		// after is the expected output after optimization pass.
		after string
	}{
		{
			name: "dead block",
			pass: passDeadBlockEliminationOpt,
			setup: func(b *builder) func(*testing.T) {
				entry := b.AllocateBasicBlock()
				value := entry.AddParam(b, TypeI32)

				middle1, middle2 := b.AllocateBasicBlock(), b.AllocateBasicBlock()
				end := b.AllocateBasicBlock()

				b.SetCurrentBlock(entry)
				{
					brz := b.AllocateInstruction()
					brz.AsBrz(value, ValuesNil, middle1)
					b.InsertInstruction(brz)

					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, middle2)
					b.InsertInstruction(jmp)
				}

				b.SetCurrentBlock(middle1)
				{
					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, end)
					b.InsertInstruction(jmp)
				}

				b.SetCurrentBlock(middle2)
				{
					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, end)
					b.InsertInstruction(jmp)
				}

				{
					unreachable := b.AllocateBasicBlock()
					b.SetCurrentBlock(unreachable)
					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, end)
					b.InsertInstruction(jmp)
				}

				b.SetCurrentBlock(end)
				{
					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, middle1)
					b.InsertInstruction(jmp)
				}

				b.Seal(entry)
				b.Seal(middle1)
				b.Seal(middle2)
				b.Seal(end)
				return nil
			},
			before: `
blk0: (v0:i32)
	Brz v0, blk1
	Jump blk2

blk1: () <-- (blk0,blk3)
	Jump blk3

blk2: () <-- (blk0)
	Jump blk3

blk3: () <-- (blk1,blk2,blk4)
	Jump blk1

blk4: ()
	Jump blk3
`,
			after: `
blk0: (v0:i32)
	Brz v0, blk1
	Jump blk2

blk1: () <-- (blk0,blk3)
	Jump blk3

blk2: () <-- (blk0)
	Jump blk3

blk3: () <-- (blk1,blk2)
	Jump blk1
`,
		},
		{
			name: "redundant phis",
			pass: passRedundantPhiEliminationOpt,
			setup: func(b *builder) func(*testing.T) {
				entry, loopHeader, end := b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock()

				loopHeader.AddParam(b, TypeI32)
				var1 := b.DeclareVariable(TypeI32)

				b.SetCurrentBlock(entry)
				{
					constInst := b.AllocateInstruction()
					constInst.AsIconst32(0xff)
					b.InsertInstruction(constInst)
					iConst := constInst.Return()
					b.DefineVariable(var1, iConst, entry)

					jmp := b.AllocateInstruction()
					args := b.varLengthPool.Allocate(1)
					args = args.Append(&b.varLengthPool, iConst)
					jmp.AsJump(args, loopHeader)
					b.InsertInstruction(jmp)
				}
				b.Seal(entry)

				b.SetCurrentBlock(loopHeader)
				{
					// At this point, loop is not sealed, so PHI will be added to this header. However, the only
					// input to the PHI is iConst above, so there must be an alias to iConst from the PHI value.
					value := b.MustFindValue(var1)

					tmpInst := b.AllocateInstruction()
					tmpInst.AsIconst32(0xff)
					b.InsertInstruction(tmpInst)
					tmp := tmpInst.Return()

					args := b.varLengthPool.Allocate(0)
					args = args.Append(&b.varLengthPool, tmp)
					brz := b.AllocateInstruction()
					brz.AsBrz(value, args, loopHeader) // Loop to itself.
					b.InsertInstruction(brz)

					jmp := b.AllocateInstruction()
					jmp.AsJump(ValuesNil, end)
					b.InsertInstruction(jmp)
				}
				b.Seal(loopHeader)

				b.SetCurrentBlock(end)
				{
					ret := b.AllocateInstruction()
					ret.AsReturn(ValuesNil)
					b.InsertInstruction(ret)
				}

				// passRedundantPhiEliminationOpt requires the reverse post-order traversal to be calculated.
				passCalculateImmediateDominators(b)
				return nil
			},
			before: `
blk0: ()
	v1:i32 = Iconst_32 0xff
	Jump blk1, v1, v1

blk1: (v0:i32,v2:i32) <-- (blk0,blk1)
	v3:i32 = Iconst_32 0xff
	Brz v2, blk1, v3, v2
	Jump blk2

blk2: () <-- (blk1)
	Return
`,
			after: `
blk0: ()
	v1:i32 = Iconst_32 0xff
	Jump blk1, v1

blk1: (v0:i32) <-- (blk0,blk1)
	v3:i32 = Iconst_32 0xff
	Brz v1, blk1, v3
	Jump blk2

blk2: () <-- (blk1)
	Return
`,
		},
		{
			name: "dead code",
			pass: passDeadCodeEliminationOpt,
			setup: func(b *builder) func(*testing.T) {
				entry, end := b.AllocateBasicBlock(), b.AllocateBasicBlock()

				b.SetCurrentBlock(entry)
				iconstRefThriceInst := b.AllocateInstruction()
				iconstRefThriceInst.AsIconst32(3)
				b.InsertInstruction(iconstRefThriceInst)
				refThriceVal := iconstRefThriceInst.Return()

				// This has side effect.
				store := b.AllocateInstruction()
				store.AsStore(OpcodeStore, refThriceVal, refThriceVal, 0)
				b.InsertInstruction(store)

				iconstDeadInst := b.AllocateInstruction()
				iconstDeadInst.AsIconst32(0)
				b.InsertInstruction(iconstDeadInst)

				iconstRefOnceInst := b.AllocateInstruction()
				iconstRefOnceInst.AsIconst32(1)
				b.InsertInstruction(iconstRefOnceInst)
				refOnceVal := iconstRefOnceInst.Return()

				jmp := b.AllocateInstruction()
				jmp.AsJump(ValuesNil, end)
				b.InsertInstruction(jmp)

				b.SetCurrentBlock(end)
				aliasedRefOnceVal := b.allocateValue(refOnceVal.Type())
				b.alias(aliasedRefOnceVal, refOnceVal)

				add := b.AllocateInstruction()
				add.AsIadd(aliasedRefOnceVal, refThriceVal)
				b.InsertInstruction(add)

				addRes := add.Return()

				ret := b.AllocateInstruction()
				args := b.varLengthPool.Allocate(1)
				args = args.Append(&b.varLengthPool, addRes)
				ret.AsReturn(args)
				b.InsertInstruction(ret)
				return func(t *testing.T) {
					// Group IDs.
					const gid0, gid1, gid2 InstructionGroupID = 0, 1, 2
					require.Equal(t, gid0, iconstRefThriceInst.gid)
					require.Equal(t, gid0, store.gid)
					require.Equal(t, gid1, iconstDeadInst.gid)
					require.Equal(t, gid1, iconstRefOnceInst.gid)
					require.Equal(t, gid1, jmp.gid)
					// Different blocks have different gids.
					require.Equal(t, gid2, add.gid)
					require.Equal(t, gid2, ret.gid)

					// Dead or Alive...
					require.False(t, iconstDeadInst.live)
					require.True(t, iconstRefOnceInst.live)
					require.True(t, iconstRefThriceInst.live)
					require.True(t, add.live)
					require.True(t, jmp.live)
					require.True(t, ret.live)

					require.Equal(t, uint32(1), b.valuesInfo[refOnceVal.ID()].RefCount)
					require.Equal(t, uint32(1), b.valuesInfo[addRes.ID()].RefCount)
					require.Equal(t, uint32(3), b.valuesInfo[refThriceVal.ID()].RefCount)
				}
			},
			before: `
blk0: ()
	v0:i32 = Iconst_32 0x3
	Store v0, v0, 0x0
	v1:i32 = Iconst_32 0x0
	v2:i32 = Iconst_32 0x1
	Jump blk1

blk1: () <-- (blk0)
	v4:i32 = Iadd v3, v0
	Return v4
`,
			after: `
blk0: ()
	v0:i32 = Iconst_32 0x3
	Store v0, v0, 0x0
	v2:i32 = Iconst_32 0x1
	Jump blk1

blk1: () <-- (blk0)
	v4:i32 = Iadd v2, v0
	Return v4
`,
		},
		{
			name: "dead block parameters",
			pass: passDeadCodeEliminationOpt,
			setup: func(b *builder) func(*testing.T) {
				entry, loop, exit := b.AllocateBasicBlock(), b.AllocateBasicBlock(), b.AllocateBasicBlock()
				// x only goes around the loop and out to q, which nothing reads; n and y are read.
				x, n, y := loop.AddParam(b, TypeI64), loop.AddParam(b, TypeI32), loop.AddParam(b, TypeI64)
				exit.AddParam(b, TypeI64)
				iconst := func(c uint64, typ Type) Value {
					i := b.AllocateInstruction()
					if typ == TypeI64 {
						i.AsIconst64(c)
					} else {
						i.AsIconst32(uint32(c))
					}
					b.InsertInstruction(i)
					return i.Return()
				}
				jump := func(target BasicBlock, vs ...Value) {
					args := b.varLengthPool.Allocate(len(vs))
					for _, v := range vs {
						args = args.Append(&b.varLengthPool, v)
					}
					j := b.AllocateInstruction()
					j.AsJump(args, target)
					b.InsertInstruction(j)
				}

				b.SetCurrentBlock(entry)
				one, ten := iconst(1, TypeI64), iconst(10, TypeI32)
				jump(loop, one, ten, one)

				b.SetCurrentBlock(loop)
				x2 := iconst(0xffff8bcaee88, TypeI64)
				sub := b.AllocateInstruction()
				sub.AsIsub(n, iconst(1, TypeI32))
				b.InsertInstruction(sub)
				n2 := sub.Return()
				args := b.varLengthPool.Allocate(3)
				args = args.Append(&b.varLengthPool, x2)
				args = args.Append(&b.varLengthPool, n2)
				args = args.Append(&b.varLengthPool, y)
				brnz := b.AllocateInstruction()
				brnz.AsBrnz(n2, args, loop)
				b.InsertInstruction(brnz)
				jump(exit, x)

				b.SetCurrentBlock(exit)
				ret := b.AllocateInstruction()
				rets := b.varLengthPool.Allocate(1)
				rets = rets.Append(&b.varLengthPool, y)
				ret.AsReturn(rets)
				b.InsertInstruction(ret)
				return nil
			},
			before: `
blk0: ()
	v4:i64 = Iconst_64 0x1
	v5:i32 = Iconst_32 0xa
	Jump blk1, v4, v5, v4

blk1: (v0:i64,v1:i32,v2:i64) <-- (blk0,blk1)
	v6:i64 = Iconst_64 0xffff8bcaee88
	v7:i32 = Iconst_32 0x1
	v8:i32 = Isub v1, v7
	Brnz v8, blk1, v6, v8, v2
	Jump blk2, v0

blk2: (v3:i64) <-- (blk1)
	Return v2
`,
			after: `
blk0: ()
	v4:i64 = Iconst_64 0x1
	v5:i32 = Iconst_32 0xa
	Jump blk1, v5, v4

blk1: (v1:i32,v2:i64) <-- (blk0,blk1)
	v7:i32 = Iconst_32 0x1
	v8:i32 = Isub v1, v7
	Brnz v8, blk1, v8, v2
	Jump blk2

blk2: () <-- (blk1)
	Return v2
`,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuilder().(*builder)
			verifier := tc.setup(b)
			require.Equal(t, tc.before, b.Format())
			tc.pass(b)
			if verifier != nil {
				verifier(t)
			}
			if tc.postPass != nil {
				tc.postPass(b)
			}
			require.Equal(t, tc.after, b.Format())
		})
	}
}
