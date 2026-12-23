package frontend

import (
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/wasm"
)

// inlineLeafMaxBody is the largest function body, in bytes, inlineLeaf copies into a caller, and
// inlineSelfMaxBody the largest inlineSelf copies into the function itself.
const (
	inlineLeafMaxBody = 160
	inlineSelfMaxBody = 64
)

const (
	leafUnknown byte = iota
	leafYes
	leafNo
)

// isInlinableLeaf reports whether a call to the function fnIndex can be lowered as its body: a small
// local function of straight-line code, which makes no call and has no control flow, so the body
// needs nothing from the frame a call would give it.
func (c *Compiler) isInlinableLeaf(fnIndex uint32) bool {
	if !c.inlineLeaves || c.needListener || c.needSourceOffsetInfo || fnIndex < c.m.ImportFunctionCount {
		return false
	}
	i := fnIndex - c.m.ImportFunctionCount
	if int(i) >= len(c.m.CodeSection) || i >= nativeapi.MaxInlinedCallee {
		return false
	}
	if n := len(c.m.CodeSection); len(c.leafKinds) != n {
		if cap(c.leafKinds) < n {
			c.leafKinds = make([]byte, n)
		} else {
			c.leafKinds = c.leafKinds[:n]
			clear(c.leafKinds)
		}
	}
	if c.leafKinds[i] == leafUnknown {
		c.leafKinds[i] = leafNo
		if code := &c.m.CodeSection[i]; code.GoFunc == nil {
			if ok, _ := inlinableBody(code.Body, inlineLeafMaxBody, false, 0, 0); ok {
				c.leafKinds[i] = leafYes
			}
		}
	}
	return c.leafKinds[i] == leafYes
}

// inlinableBody reports whether body is at most maxLen bytes of local, constant, non-trapping numeric,
// single-memory load and store, drop, select and global.get instructions, closed by its end. With control,
// it may also have blocks, ifs, branches, returns and calls of local functions, those numbered from
// imports up, and it counts the calls of the function self. The only trap such a body can raise itself
// is an out-of-bounds memory access.
func inlinableBody(body []byte, maxLen int, control bool, imports, self uint32) (ok bool, selfCalls int) {
	if len(body) > maxLen {
		return false, 0
	}
	for pc := 0; pc < len(body); pc++ {
		op := body[pc]
		var n uint64
		var err error
		switch {
		case op == wasm.OpcodeEnd:
			if pc == len(body)-1 {
				return true, selfCalls
			}
			if !control {
				return false, 0
			}
		case control && (op == wasm.OpcodeBlock || op == wasm.OpcodeIf):
			_, n, err = leb128.LoadInt33AsInt64(body[pc+1:])
		case control && (op == wasm.OpcodeElse || op == wasm.OpcodeReturn || op == wasm.OpcodeNop):
		case control && (op == wasm.OpcodeBr || op == wasm.OpcodeBrIf):
			_, n, err = leb128.LoadUint32(body[pc+1:])
		case control && op == wasm.OpcodeCall:
			var f uint32
			if f, n, err = leb128.LoadUint32(body[pc+1:]); f < imports {
				return false, 0 // A host call exits to Go from where the unwinder sees no copy.
			} else if f == self {
				selfCalls++
			}
		case op == wasm.OpcodeLocalGet, op == wasm.OpcodeLocalSet, op == wasm.OpcodeLocalTee, op == wasm.OpcodeGlobalGet:
			_, n, err = leb128.LoadUint32(body[pc+1:])
		case op == wasm.OpcodeI32Const:
			_, n, err = leb128.LoadInt32(body[pc+1:])
		case op == wasm.OpcodeI64Const:
			_, n, err = leb128.LoadInt64(body[pc+1:])
		case op == wasm.OpcodeF32Const:
			n = 4
		case op == wasm.OpcodeF64Const:
			n = 8
		case wasm.OpcodeI32Load <= op && op <= wasm.OpcodeI64Store32:
			var align uint32
			if align, n, err = leb128.LoadUint32(body[pc+1:]); err != nil || align&0x40 != 0 {
				return false, 0 // a memory index follows: multi-memory.
			}
			var m uint64
			_, m, err = leb128.LoadUint64(body[pc+1+int(n):])
			n += m
		case op == wasm.OpcodeDrop, op == wasm.OpcodeSelect:
		case wasm.OpcodeI32DivS <= op && op <= wasm.OpcodeI32RemU, wasm.OpcodeI64DivS <= op && op <= wasm.OpcodeI64RemU,
			wasm.OpcodeI32TruncF32S <= op && op <= wasm.OpcodeI32TruncF64U, wasm.OpcodeI64TruncF32S <= op && op <= wasm.OpcodeI64TruncF64U:
			// Their traps are raised by the backend, which knows nothing of inlining: see memoryOutOfBoundsCode.
			return false, 0
		case wasm.OpcodeI32Eqz <= op && op <= wasm.OpcodeI64Extend32S:
		default:
			return false, 0
		}
		if err != nil {
			return false, 0
		}
		pc += int(n)
	}
	return false, 0
}

// inlineLeaf lowers a call to the function fnIndex, which isInlinableLeaf accepted, as its body: the
// arguments on the stack become the callee's parameters, and its results are left in their place.
func (c *Compiler) inlineLeaf(fnIndex uint32) {
	i := fnIndex - c.m.ImportFunctionCount
	code := &c.m.CodeSection[i]
	typ := &c.m.TypeSection[c.m.FunctionSection[i]]
	builder := c.ssaBuilder
	state := c.state()

	body, pc, locals := c.wasmFunctionBody, state.pc, c.wasmLocalToVariable
	c.wasmLocalToVariable = c.inlineLocals[:0]
	args := state.values[len(state.values)-len(typ.Params):]
	for j, t := range typ.Params {
		v := builder.DeclareVariable(WasmTypeToSSAType(t))
		builder.DefineVariableInCurrentBB(v, args[j])
		c.setWasmLocalVariable(wasm.Index(j), v)
	}
	state.values = state.values[:len(state.values)-len(typ.Params)]
	for j, t := range code.LocalTypes {
		st := WasmTypeToSSAType(t)
		v := builder.DeclareVariable(st)
		builder.DefineVariableInCurrentBB(v, zeroOf(builder, st))
		c.setWasmLocalVariable(wasm.Index(len(typ.Params)+j), v)
	}

	c.wasmFunctionBody = code.Body
	outer := c.inlinedCallee
	c.inlinedCallee = i + 1
	for state.pc = 0; state.pc < len(code.Body)-1; {
		c.lowerCurrentOpcode()
		c.syncKnownSafeBounds()
	}
	c.inlinedCallee = outer

	c.inlineLocals = c.wasmLocalToVariable
	c.wasmFunctionBody, state.pc, c.wasmLocalToVariable = body, pc, locals
}

// isInlinableSelf reports whether a call of the function being compiled to itself can be lowered as a
// copy of its body: a small body of the code inlinableBody accepts with control. A copy's own calls of
// the function are copies in turn, ssa.MaxInlinedFrames deep for a body with at most two of them (seven
// copies of fib's, against three for one level), one deep otherwise, and the calls of the innermost
// copies stay calls: fib makes eight calls where it made two. A backtrace through one has a frame for
// each copy (see ssa.Instruction.MarkInlinedCall).
func (c *Compiler) isInlinableSelf(fnIndex uint32) bool {
	if !c.inlineLeaves || c.needListener || c.needSourceOffsetInfo ||
		fnIndex != c.m.ImportFunctionCount+c.wasmLocalFunctionIndex || c.wasmLocalFunctionIndex >= nativeapi.MaxInlinedCallee {
		return false
	}
	if c.selfInlinable == leafUnknown {
		c.selfInlinable = leafNo
		if code := &c.m.CodeSection[c.wasmLocalFunctionIndex]; code.GoFunc == nil {
			if ok, calls := inlinableBody(code.Body, inlineSelfMaxBody, true, c.m.ImportFunctionCount, fnIndex); ok {
				c.selfInlinable, c.selfInlineDepth = leafYes, 1
				if calls <= 2 {
					c.selfInlineDepth = ssa.MaxInlinedFrames
				}
			}
		}
	}
	return c.selfInlinable == leafYes && c.selfDepth < c.selfInlineDepth
}

// inlineSelf lowers a call of the function being compiled to itself, which isInlinableSelf accepted, as
// its body: the arguments on the stack become the copy's parameters, and the body lowers inside a block
// that leaves its results where the call's would be.
func (c *Compiler) inlineSelf(fnIndex uint32) {
	i := fnIndex - c.m.ImportFunctionCount
	code := &c.m.CodeSection[i]
	typ := &c.m.TypeSection[c.m.FunctionSection[i]]
	builder := c.ssaBuilder
	state := c.state()

	// Each depth has its own locals: a copy inside this one, or a leaf inlined in it, must not reuse
	// the variables of this copy's.
	depth := c.selfDepth
	locals := c.wasmLocalToVariable
	c.wasmLocalToVariable = c.selfLocals[depth][:0]
	args := state.values[len(state.values)-len(typ.Params):]
	for j, t := range typ.Params {
		v := builder.DeclareVariable(WasmTypeToSSAType(t))
		builder.DefineVariableInCurrentBB(v, args[j])
		c.setWasmLocalVariable(wasm.Index(j), v)
	}
	state.values = state.values[:len(state.values)-len(typ.Params)]
	for j, t := range code.LocalTypes {
		st := WasmTypeToSSAType(t)
		v := builder.DeclareVariable(st)
		builder.DefineVariableInCurrentBB(v, zeroOf(builder, st))
		c.setWasmLocalVariable(wasm.Index(len(typ.Params)+j), v)
	}

	followingBlk := builder.AllocateBasicBlock()
	c.addBlockParamsFromWasmTypes(typ.Results, followingBlk)
	c.inlineResults[depth] = wasm.FunctionType{Results: typ.Results}
	state.ctrlPush(controlFrame{
		kind:                         controlFrameKindBlock,
		originalStackLenWithoutParam: len(state.values),
		followingBlock:               followingBlk,
		blockType:                    &c.inlineResults[depth],
	})

	pc, hintAt := state.pc, c.branchHintAt
	outerCallee, outerBase := c.inlinedCallee, c.inlineBase
	c.branchHintAt = 0
	c.inlinedCallee, c.inlineBase, c.selfDepth = i+1, len(state.controlFrames), depth+1
	for state.pc = 0; state.pc < len(code.Body); {
		c.lowerCurrentOpcode()
		c.syncKnownSafeBounds()
	}
	c.inlinedCallee, c.inlineBase, c.selfDepth = outerCallee, outerBase, depth
	state.pc, c.branchHintAt = pc, hintAt

	c.selfLocals[depth] = c.wasmLocalToVariable
	c.wasmLocalToVariable = locals
}

func zeroOf(b ssa.Builder, t ssa.Type) ssa.Value {
	instr := b.AllocateInstruction()
	switch t {
	case ssa.TypeI32:
		instr.AsIconst32(0)
	case ssa.TypeI64:
		instr.AsIconst64(0)
	case ssa.TypeF32:
		instr.AsF32const(0)
	case ssa.TypeF64:
		instr.AsF64const(0)
	default:
		instr.AsVconst(0, 0)
	}
	return instr.Insert(b).Return()
}

// memoryOutOfBoundsCode is the exit code of a failed memory bounds check. Inside a body inlineLeaf is
// lowering it carries the callee, so the trap's backtrace can still show the frame a call would have
// had: see callEngine.addInlinedFrame.
func (c *Compiler) memoryOutOfBoundsCode() nativeapi.ExitCode {
	// The copies around the innermost function, which is one itself unless it is a leaf.
	copies := c.selfDepth
	if c.inlinedCallee == c.wasmLocalFunctionIndex+1 {
		copies--
	}
	return nativeapi.ExitCodeMemoryOutOfBounds | nativeapi.ExitCode(c.inlinedCallee)<<8 |
		nativeapi.ExitCode(copies)<<nativeapi.InlinedFramesShift
}

// foldInlined simplifies an add, or or mul of a constant 0 or 1 inside a body inlineLeaf is lowering.
// Producers fold those themselves, so nothing else looks for them, but an inlined body meets its
// arguments as constants: compiler-rt's __multi3 multiplies by a high word C code passes as 0.
func (c *Compiler) foldInlined(op wasm.Opcode, x, y ssa.Value) (ssa.Value, bool) {
	if c.inlinedCallee == 0 {
		return ssa.ValueInvalid, false
	}
	isConst := func(v ssa.Value, k uint64) bool {
		instr := c.ssaBuilder.InstructionOfValue(v)
		return instr != nil && instr.Opcode() == ssa.OpcodeIconst && instr.ConstantVal() == k
	}
	switch op {
	case wasm.OpcodeI32Add, wasm.OpcodeI64Add, wasm.OpcodeI32Or, wasm.OpcodeI64Or:
		if isConst(x, 0) {
			return y, true
		}
		if isConst(y, 0) {
			return x, true
		}
	case wasm.OpcodeI32Mul, wasm.OpcodeI64Mul:
		switch {
		case isConst(x, 0):
			return x, true
		case isConst(y, 0):
			return y, true
		case isConst(x, 1):
			return y, true
		case isConst(y, 1):
			return x, true
		}
	}
	return ssa.ValueInvalid, false
}
