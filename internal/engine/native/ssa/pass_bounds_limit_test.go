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
	build := func(ceils []uint64, extra func(b *builder, memLen Value)) (*builder, []*Instruction, Value) {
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
			exits = append(exits, insertMemoryBoundsCheck(b, ctx, memLen, bases[i], ceil))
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
		}
		panic(c)
	}
	limited := func(b *builder, exit *Instruction) bool {
		_, cond, _ := exit.ExitIfTrueWithCodeData()
		_, _, c := b.InstructionOfValue(b.resolveAlias(cond)).IcmpData()
		return c == IntegerCmpCondSignedLessThan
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
