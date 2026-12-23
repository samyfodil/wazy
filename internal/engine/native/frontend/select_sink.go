package frontend

import (
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/wasm"
)

// selectSinkMinCost is the least work, a multiply counting four and any other arithmetic one, sinkSelect
// branches around: below it, a select does it for less than a branch the predictor might miss.
const selectSinkMinCost = 5

// sinkSelect lowers `local.set x (select v1 v2 cond)`, where one of v1 and v2 is x's value and the other
// is the result of pure integer arithmetic in the current block nothing else uses, as a branch around
// that arithmetic: x keeps its value unless cond picks the other, and only then is it computed. A
// conditional update of a local, such as a hash folded in for each bit set, then costs nothing where it
// does not happen, and a loop it is in waits on the work only when it does. It reports false, and does
// nothing, for any other select.
func (c *Compiler) sinkSelect(cond, v1, v2 ssa.Value) (ssa.Value, bool) {
	state := c.state()
	body := c.wasmFunctionBody
	pc := state.pc + 1
	if c.inlinedCallee != 0 || pc >= len(body) || body[pc] != wasm.OpcodeLocalSet && body[pc] != wasm.OpcodeLocalTee {
		return ssa.ValueInvalid, false
	}
	if t := v1.Type(); t != ssa.TypeI32 && t != ssa.TypeI64 {
		return ssa.ValueInvalid, false
	}
	idx, _, err := leb128.LoadUint32(body[pc+1:])
	if err != nil || int(idx) >= len(c.wasmLocalToVariable) {
		return ssa.ValueInvalid, false
	}
	builder := c.ssaBuilder
	cur := builder.FindValueInLinearPath(c.localVariable(idx))
	var work, keep ssa.Value
	workWhenTrue := true
	switch {
	case !cur.Valid():
		return ssa.ValueInvalid, false
	case cur == v2:
		work, keep = v1, v2
	case cur == v1:
		work, keep, workWhenTrue = v2, v1, false
	default:
		return ssa.ValueInvalid, false
	}

	if sinkCost(builder, work, 0) < selectSinkMinCost {
		return ssa.ValueInvalid, false
	}

	// What a later instruction could still take a value from: the stack, the locals, and the block's
	// instructions. The work takes an instruction along only when nothing else does.
	blk := builder.CurrentBlock()
	s := &c.sink
	s.reset(builder)
	held, inBlock, uses := s.held, s.inBlock, s.uses
	held[cond], held[keep] = true, true
	for _, v := range state.values {
		held[v] = true
	}
	for _, variable := range c.wasmLocalToVariable {
		if v := builder.FindValueInLinearPath(variable); v.Valid() {
			held[v] = true
		}
	}
	for instr := blk.Root(); instr != nil; instr = instr.Next() {
		inBlock[instr] = true
		a1, a2, a3, vs := instr.Args()
		for _, v := range [...]ssa.Value{a1, a2, a3} {
			if v.Valid() {
				uses[v]++
			}
		}
		for _, v := range vs {
			uses[v]++
		}
	}
	s.walk(work, 0) // The select it goes to is not in the block yet.
	if s.cost < selectSinkMinCost {
		return ssa.ValueInvalid, false
	}

	moved := s.moved[:0]
	for instr := blk.Root(); instr != nil; instr = instr.Next() {
		if s.tree[instr] {
			moved = append(moved, instr)
		}
	}
	s.moved = moved
	workBlk, join := builder.AllocateBasicBlock(), builder.AllocateBasicBlock()
	result := join.AddParam(builder, work.Type())
	skip := builder.AllocateInstruction()
	if workWhenTrue {
		skip.AsBrz(cond, c.allocateVarLengthValues(1, keep), join)
	} else {
		skip.AsBrnz(cond, c.allocateVarLengthValues(1, keep), join)
	}
	builder.InsertInstruction(skip)
	c.insertJumpToBlock(ssa.ValuesNil, workBlk)

	c.finalizeKnownSafeBoundsAtTheEndOfBlock(blk.ID())
	builder.SetCurrentBlock(workBlk)
	builder.Seal(workBlk)
	c.initializeCurrentBlockKnownBounds()
	for _, instr := range moved {
		builder.MoveToCurrentBlock(instr, blk)
	}
	c.insertJumpToBlock(c.allocateVarLengthValues(1, work), join)

	c.finalizeKnownSafeBoundsAtTheEndOfBlock(workBlk.ID())
	builder.SetCurrentBlock(join)
	builder.Seal(join)
	c.initializeCurrentBlockKnownBounds()
	return result, true
}

// selectSink is sinkSelect's scratch, kept from one select to the next. held is what a later instruction
// could still take a value from, inBlock the block's instructions, uses how many of them take each value,
// and tree the arithmetic the work is computed by, which costs cost.
type selectSink struct {
	builder ssa.Builder
	held    map[ssa.Value]bool
	inBlock map[*ssa.Instruction]bool
	uses    map[ssa.Value]int
	tree    map[*ssa.Instruction]bool
	cost    int
	moved   []*ssa.Instruction
}

func (s *selectSink) reset(builder ssa.Builder) {
	if s.held == nil {
		s.held, s.inBlock, s.uses, s.tree = map[ssa.Value]bool{}, map[*ssa.Instruction]bool{}, map[ssa.Value]int{}, map[*ssa.Instruction]bool{}
	}
	clear(s.held)
	clear(s.inBlock)
	clear(s.uses)
	clear(s.tree)
	s.builder, s.cost = builder, 0
}

// emptied is s holding nothing of the function it last looked at, for a pooled Compiler.
func (s selectSink) emptied() selectSink {
	if s.held != nil {
		clear(s.held)
		clear(s.inBlock)
		clear(s.uses)
		clear(s.tree)
	}
	clear(s.moved[:cap(s.moved)])
	return selectSink{held: s.held, inBlock: s.inBlock, uses: s.uses, tree: s.tree, moved: s.moved[:0]}
}

// walk adds v's arithmetic to tree where v has users uses and nothing else holds it.
func (s *selectSink) walk(v ssa.Value, users int) {
	instr := s.builder.InstructionOfValue(v)
	if instr == nil || !s.inBlock[instr] || s.tree[instr] || s.held[v] || s.uses[v] != users {
		return // A leaf: computed either way.
	}
	switch instr.Opcode() {
	case ssa.OpcodeImul:
		s.cost += 4
	case ssa.OpcodeIadd, ssa.OpcodeIsub, ssa.OpcodeBand, ssa.OpcodeBor, ssa.OpcodeBxor,
		ssa.OpcodeIshl, ssa.OpcodeUshr, ssa.OpcodeSshr, ssa.OpcodeRotl, ssa.OpcodeRotr:
		s.cost++
	default:
		return
	}
	s.tree[instr] = true
	x, y := instr.Arg2()
	if x == y {
		s.walk(x, 2)
	} else {
		s.walk(x, 1)
		s.walk(y, 1)
	}
}

// sinkCost adds to cost what the arithmetic v is computed by could come to, counting it as sinkSelect
// does but without asking where each instruction is or what else uses it, up to selectSinkMinCost: when
// not even that comes to enough, sinkSelect need not find out.
func sinkCost(builder ssa.Builder, v ssa.Value, cost int) int {
	instr := builder.InstructionOfValue(v)
	if instr == nil || cost >= selectSinkMinCost {
		return cost
	}
	switch instr.Opcode() {
	case ssa.OpcodeImul:
		cost += 4
	case ssa.OpcodeIadd, ssa.OpcodeIsub, ssa.OpcodeBand, ssa.OpcodeBor, ssa.OpcodeBxor,
		ssa.OpcodeIshl, ssa.OpcodeUshr, ssa.OpcodeSshr, ssa.OpcodeRotl, ssa.OpcodeRotr:
		cost++
	default:
		return cost
	}
	x, y := instr.Arg2()
	cost = sinkCost(builder, x, cost)
	if x != y {
		cost = sinkCost(builder, y, cost)
	}
	return cost
}
