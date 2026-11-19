package arm64

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/wasm"
)

// Compile compiles a local function straight from its wasm body to machine code, with no SSA, no
// lowering pass and no register allocation: one walk over the body emits instructions on real registers,
// which the usual prologue, epilogue, trap islands and encoder then finish. It returns false, having
// emitted nothing the caller keeps, for a function using anything it does not handle; the optimizing
// compiler takes that one.
//
// The model: operand stack entries stay symbolic (a constant, a local, a register or a frame slot) until an
// instruction needs them in a register. Locals live in registers, the most used first, or in frame slots.
// At every block, loop and if, the operand stack is spilled to frame slots, so that every edge into a join
// finds the values below it in the same place; a block's result travels in opJoin.
func (m *machine) Compile(ctx context.Context, mod *wasm.Module, localIndex wasm.Index, offsets *nativeapi.ModuleContextOffsetData) bool {
	o := &m.onePass
	o.reset(m, mod, localIndex, offsets)
	if !o.scan() {
		return false
	}
	typeIndex := mod.FunctionSection[localIndex]
	m.currentABI = m.compiler.GetFunctionABI(onePassSignature(o.typ, ssa.SignatureID(typeIndex)))
	m.nextLabel = 1 // label 0 is the function's one label position: see finish.
	// Every register is a real one from the start: the lowering helpers must not take a virtual one for a
	// temporary, as they do ahead of register allocation (see lowerFpuConst64).
	m.regAllocStarted = true
	if !o.compile() {
		return false
	}
	o.finish()
	if err := m.Encode(ctx); err != nil {
		return false
	}
	if nativeapi.PrintFinalizedMachineCode && nativeapi.PrintEnabledIndex(ctx) {
		fmt.Printf("[[[one-pass %s]]]\n", nativeapi.GetCurrentFunctionName(ctx))
		for i := m.rootInstr; i != nil; i = i.next {
			if i.kind != nop0 || i.nop0Label() != labelInvalid {
				fmt.Println("\t" + i.String())
			}
		}
	}
	return true
}

// OnePassDeclined is why the one-pass compiler last left a function, for WAZY_ONEPASS=v with one worker.
var OnePassDeclined string

type (
	onePass struct {
		m       *machine
		mod     *wasm.Module
		offsets *nativeapi.ModuleContextOffsetData
		typ     *wasm.FunctionType
		// localIndex is the function's index among the module's own.
		localIndex wasm.Index
		// localTypes is every local's type, the params first.
		localTypes []wasm.ValueType
		body       []byte
		pc         int

		// From scan: whether the function calls, uses its memory, how often (weighted by loop depth)
		// each local is read or written, and whether each loop, in the order they start, makes a call.
		calls, usesMemory bool
		// sourceInfo is whether the module has debug information, for which every instruction's code is
		// mapped back to it and every trap site has its own exit; src is the instruction being compiled.
		sourceInfo bool
		src        ssa.SourceOffset
		weights    []int
		loopCalls  []bool
		// memMin is the memory's declared minimum size in bytes, which it never shrinks below.
		memMin uint64

		locals []opLocal
		stack  []opEntry
		ctrl   []opCtrl
		// free is the temporaries not holding a stack entry.
		free regBits
		// slots is how many 8-byte frame slots the function has handed out.
		slots       int64
		calleeSaved regBits
		root, tail  *instruction
		unreachable bool
		// memValid is whether opMemBase and opMemLen hold the memory's base and length here: a call
		// may grow the memory, which moves it.
		memValid bool
		// limit is the access size whose bound opLimit holds, the memory's length less it, or 0.
		limit uint64
		// loops counts the loops started so far, to index loopCalls.
		loops int
		// fused is set when the comparison just compiled left its outcome in the flags, as fusedCond,
		// for the br_if or if right after it to branch on, instead of a register; or, for an eqz, the
		// operand in fusedReg, which the branch tests for zero.
		fused     bool
		fusedCond cond
		fusedReg  regalloc.RealReg
		fusedIs64 bool
		// deadDepth counts the blocks opened while unreachable, whose ends close nothing that was compiled.
		deadDepth int
		order     []int
		moves     []opMove
		// loopConsts is, from scan, every constant in a loop that takes more than one instruction to make,
		// with the innermost loop it is in. hoisted is those the loops being compiled made once ahead of
		// themselves, in a spare register: one no local has.
		loopConsts []loopConst
		hoisted    []hoistedConst
		spare      regBits
		// checked is the locals an access found in bounds since the last label, each with the most it
		// reached: memory only grows, so an access as far through the same local needs no check until the
		// local changes, or another way in joins.
		checked []checkedAddr
		regBuf  []regalloc.VReg
		// osrStubs is the labels of the moves to OSR entries, emitted after the function's code: see
		// osrStub.
		osrStubs []label
	}

	checkedAddr struct {
		local int64
		ceil  uint64
	}

	loopConst struct {
		loop int
		imm  int64
		is64 bool
	}

	hoistedConst struct {
		imm  int64
		is64 bool
		reg  regalloc.RealReg
	}

	// opLocal is where a local lives: a register, or else a frame slot. Every local has its slot, where
	// one in a caller-saved register goes while the function calls.
	opLocal struct {
		is64, fp bool
		reg      regalloc.RealReg
		slot     int64
	}

	opKind byte

	// opEntry is a value on the operand stack.
	opEntry struct {
		kind opKind
		// is64 is the value's width; fp whether it is a float, held in a float register.
		is64, fp bool
		reg      regalloc.RealReg
		imm      int64
		// idx is the local of an opLocalRef, the slot of an opSlot.
		idx int64
	}

	opCtrlKind byte

	// opCtrl is an open block, loop, if or the function body.
	opCtrl struct {
		kind opCtrlKind
		// height is the operand stack height at the start of the block.
		height int
		// results is 0 or 1; resultIs64 and resultFP the kind of the one result.
		results              int
		resultIs64, resultFP bool
		end                  label
		// header is where a branch to a loop goes; elseLabel is where an if goes when its condition
		// is false.
		header, elseLabel label
		hasElse           bool
		// reached is whether anything branches to end, which must then be placed; memStale whether a
		// branch to it may find the memory registers stale; memAtIf is memValid where an if branched
		// to its else.
		reached, memStale, memAtIf bool
		// hoisted is how many constants were hoisted before this loop's own.
		hoisted int
	}

	// opMove is a call argument on its way into its register.
	opMove struct {
		dst regalloc.RealReg
		e   opEntry
	}
)

const (
	opConst opKind = iota
	opReg
	opLocalRef
	opSlot
)

const (
	ctrlFunc opCtrlKind = iota
	ctrlBlock
	ctrlLoop
	ctrlIf
)

var (
	// onePassTemps hold stack entries. A call's arguments may be in them: see call.
	onePassTemps = []regalloc.RealReg{x0, x2, x3, x4, x5, x6, x7, x8, x29, x30}
	// onePassCalleeSavedLocals and onePassCallerSavedLocals are the registers locals take. A function
	// that calls takes the callee-saved ones first, which no call takes from it; one that does not, the
	// caller-saved ones, which its prologue does not save. The memory's base and length take the last
	// two callee-saved registers in a function that uses its memory.
	onePassCalleeSavedLocals = []regalloc.RealReg{x19, x20, x24, x25, x26}
	onePassCallerSavedLocals = []regalloc.RealReg{x9, x10, x11, x12, x13, x14, x15}
	// onePassFTemps and onePassFloatLocals are the same for floats. A float local takes a callee-saved
	// register, saved once in the prologue.
	onePassFTemps      = []regalloc.RealReg{v0, v2, v3, v4, v5, v6, v7, v8, v9, v10, v11, v12, v13, v14, v15}
	onePassFloatLocals = []regalloc.RealReg{v18, v19, v20, v21, v22, v23, v24, v25, v26, v27, v28, v29, v30, v31}

	opMemBase, opMemLen = x26VReg, x25VReg
	// opLimit holds nothing but the bound of the last access checked (see onePass.limit); opScratch
	// is for everything else.
	opLimit, opScratch = x16VReg, x17VReg
	// opJoin and opFJoin are where a value crosses a branch to the block that takes it.
	opJoin, opFJoin = x1, v1
	// opFScratch is the float scratch register.
	opFScratch = v17VReg
)

// kindOf returns how a value of type t is held: its width, and whether in a float register.
func kindOf(t wasm.ValueType) (is64, fp bool) {
	switch t {
	case wasm.ValueTypeI64:
		return true, false
	case wasm.ValueTypeF32:
		return false, true
	case wasm.ValueTypeF64:
		return true, true
	}
	return false, false
}

func isFloat(r regalloc.RealReg) bool { return r >= v0 && r <= v31 }

// join is where a value of the given kind crosses a branch.
func join(fp bool) regalloc.RealReg {
	if fp {
		return opFJoin
	}
	return opJoin
}

// regBits is a set of registers.
type regBits uint64

func (b regBits) has(r regalloc.RealReg) bool { return b&(1<<r) != 0 }

func (b regBits) add(r regalloc.RealReg) regBits { return b | 1<<r }

func (b regBits) remove(r regalloc.RealReg) regBits { return b &^ (1 << r) }

func (o *onePass) reset(m *machine, mod *wasm.Module, localIndex wasm.Index, offsets *nativeapi.ModuleContextOffsetData) {
	o.m, o.mod, o.offsets = m, mod, offsets
	o.typ, o.localIndex = &mod.TypeSection[mod.FunctionSection[localIndex]], localIndex
	code := &mod.CodeSection[localIndex]
	o.localTypes = append(append(o.localTypes[:0], o.typ.Params...), code.LocalTypes...)
	o.body, o.pc = code.Body, 0
	o.sourceInfo, o.src = mod.DWARFLines != nil, ssa.SourceOffsetUnknown
	o.calls, o.usesMemory = false, false
	o.weights = o.weights[:0]
	for range o.localTypes {
		o.weights = append(o.weights, 0)
	}
	o.loopCalls = o.loopCalls[:0]
	o.loopConsts, o.hoisted, o.checked, o.osrStubs = o.loopConsts[:0], o.hoisted[:0], o.checked[:0], o.osrStubs[:0]
	o.locals, o.stack, o.ctrl = o.locals[:0], o.stack[:0], o.ctrl[:0]
	o.slots, o.calleeSaved = 0, 0
	o.root, o.tail = nil, nil
	o.unreachable, o.deadDepth, o.loops, o.fused, o.limit = false, 0, 0, false, 0
}

func (o *onePass) decline(why string, args ...any) bool {
	OnePassDeclined = fmt.Sprintf(why, args...)
	return false
}

// supportedType is whether the one-pass compiler handles a value of type t.
func supportedType(t wasm.ValueType) bool {
	switch t {
	case wasm.ValueTypeI32, wasm.ValueTypeI64, wasm.ValueTypeF32, wasm.ValueTypeF64:
		return true
	}
	return false
}

func (o *onePass) u32() (uint32, bool) {
	v, n, err := leb128.LoadUint32(o.body[o.pc:])
	if err != nil {
		return 0, false
	}
	o.pc += int(n)
	return v, true
}

func (o *onePass) i32() (int32, bool) {
	v, n, err := leb128.LoadInt32(o.body[o.pc:])
	if err != nil {
		return 0, false
	}
	o.pc += int(n)
	return v, true
}

func (o *onePass) i64() (int64, bool) {
	v, n, err := leb128.LoadInt64(o.body[o.pc:])
	if err != nil {
		return 0, false
	}
	o.pc += int(n)
	return v, true
}

// blockType reads a block type: no result, or one of a supported type.
func (o *onePass) blockType() (results int, is64, fp, ok bool) {
	switch b := wasm.ValueType(o.body[o.pc]); b {
	case 0x40:
		o.pc++
		return 0, false, false, true
	case wasm.ValueTypeI32, wasm.ValueTypeI64, wasm.ValueTypeF32, wasm.ValueTypeF64:
		o.pc++
		is64, fp := kindOf(b)
		return 1, is64, fp, true
	}
	return 0, false, false, false
}

// memArg reads a load's or store's alignment and offset, which must be of memory 0.
func (o *onePass) memArg() (offset uint32, ok bool) {
	align, ok := o.u32()
	if !ok || align&(1<<6) != 0 { // a memory index follows: multi-memory.
		return 0, false
	}
	return o.u32()
}

// scan walks the body once ahead of compiling it, to tell whether every instruction is one compile handles,
// and to weigh the locals: how often each is read or written, eight times as much for each loop it is in.
func (o *onePass) scan() bool {
	mod := o.mod
	if len(o.typ.Results) > 1 {
		return o.decline("results")
	}
	for _, t := range o.typ.Results {
		if !supportedType(t) {
			return o.decline("result type")
		}
	}
	for _, t := range o.localTypes {
		if !supportedType(t) {
			return o.decline("local type %#x", t)
		}
	}
	if !o.regsOnly(o.typ, o.mod.FunctionSection[o.localIndex]) {
		return o.decline("params")
	}
	memory := mod.ImportMemoryCount == 0 && len(mod.MemorySection) == 1 && !mod.MemorySection[0].IsShared && !mod.MemorySection[0].IsMemory64
	if memory {
		o.memMin = uint64(mod.MemorySection[0].Min) * 65536
	}
	weight := 1
	var open []int // per open block, the loop's index in loopCalls, or -1.
	for o.pc < len(o.body) {
		op := o.body[o.pc]
		o.pc++
		switch op {
		case wasm.OpcodeUnreachable, wasm.OpcodeNop, wasm.OpcodeReturn, wasm.OpcodeDrop, wasm.OpcodeSelect:
		case wasm.OpcodeBlock, wasm.OpcodeLoop, wasm.OpcodeIf:
			if _, _, _, ok := o.blockType(); !ok {
				return o.decline("block type")
			}
			if op == wasm.OpcodeLoop {
				open = append(open, len(o.loopCalls))
				o.loopCalls = append(o.loopCalls, false)
				if weight < 1<<20 {
					weight *= 8
				}
			} else {
				open = append(open, -1)
			}
		case wasm.OpcodeElse:
		case wasm.OpcodeEnd:
			if n := len(open); n > 0 {
				if open[n-1] >= 0 && weight > 1 {
					weight /= 8
				}
				open = open[:n-1]
			}
		case wasm.OpcodeBr, wasm.OpcodeBrIf:
			if _, ok := o.u32(); !ok {
				return o.decline("bad immediate")
			}
		case wasm.OpcodeBrTable:
			n, ok := o.u32()
			if !ok {
				return o.decline("bad immediate")
			}
			for i := uint32(0); i <= n; i++ {
				if _, ok := o.u32(); !ok {
					return o.decline("bad immediate")
				}
			}
		case wasm.OpcodeCall:
			fi, ok := o.u32()
			if !ok {
				return o.decline("bad immediate")
			}
			ti := funcType(mod, fi)
			ft := &mod.TypeSection[ti]
			if len(ft.Results) > 1 {
				return o.decline("callee signature")
			}
			for _, t := range ft.Params {
				if !supportedType(t) {
					return o.decline("callee signature")
				}
			}
			for _, t := range ft.Results {
				if !supportedType(t) {
					return o.decline("callee signature")
				}
			}
			if !o.regsOnly(ft, ti) {
				return o.decline("callee stack args")
			}
			o.calls = true
			for _, l := range open {
				if l >= 0 {
					o.loopCalls[l] = true
				}
			}
		case wasm.OpcodeCallIndirect:
			ti, ok := o.u32()
			if !ok {
				return o.decline("bad immediate")
			}
			table, ok := o.u32()
			if !ok || tableIs64(mod, table) {
				return o.decline("table kind")
			}
			if ti > 4095 { // its type ID is past an immediate offset: see callIndirect.
				return o.decline("type index")
			}
			for i := range mod.TypeSection {
				if mod.TypeSection[i].HasSupertype || mod.TypeSection[i].Extensible {
					return o.decline("subtypes")
				}
			}
			ft := &mod.TypeSection[ti]
			if len(ft.Results) > 1 || !o.regsOnly(ft, ti) {
				return o.decline("callee signature")
			}
			for _, t := range append(append([]wasm.ValueType{}, ft.Params...), ft.Results...) {
				if !supportedType(t) {
					return o.decline("callee signature")
				}
			}
			o.calls = true
			for _, l := range open {
				if l >= 0 {
					o.loopCalls[l] = true
				}
			}
		case wasm.OpcodeMemoryGrow:
			if !memory || o.pc >= len(o.body) || o.body[o.pc] != 0 {
				return o.decline("memory kind")
			}
			o.pc++
			o.usesMemory, o.calls = true, true
			for _, l := range open {
				if l >= 0 {
					o.loopCalls[l] = true
				}
			}
		case wasm.OpcodeLocalGet, wasm.OpcodeLocalSet, wasm.OpcodeLocalTee:
			i, ok := o.u32()
			if !ok {
				return o.decline("bad immediate")
			}
			o.weights[i] += weight
		case wasm.OpcodeGlobalGet, wasm.OpcodeGlobalSet:
			i, ok := o.u32()
			if !ok {
				return o.decline("bad immediate")
			}
			var t wasm.ValueType
			if i < mod.ImportGlobalCount {
				t = importedGlobalType(mod, i)
			} else {
				t = mod.GlobalSection[i-mod.ImportGlobalCount].Type.ValType
			}
			if !supportedType(t) {
				return o.decline("global type")
			}
		case wasm.OpcodeI32Load, wasm.OpcodeI64Load, wasm.OpcodeF32Load, wasm.OpcodeF64Load, wasm.OpcodeI32Load8S,
			wasm.OpcodeI32Load8U, wasm.OpcodeI32Load16S, wasm.OpcodeI32Load16U, wasm.OpcodeI64Load8S, wasm.OpcodeI64Load8U,
			wasm.OpcodeI64Load16S, wasm.OpcodeI64Load16U, wasm.OpcodeI64Load32S, wasm.OpcodeI64Load32U, wasm.OpcodeI32Store,
			wasm.OpcodeI64Store, wasm.OpcodeF32Store, wasm.OpcodeF64Store, wasm.OpcodeI32Store8, wasm.OpcodeI32Store16,
			wasm.OpcodeI64Store8, wasm.OpcodeI64Store16, wasm.OpcodeI64Store32:
			if !memory {
				return o.decline("memory kind")
			}
			if _, ok := o.memArg(); !ok {
				return o.decline("bad immediate")
			}
			o.usesMemory = true
		case wasm.OpcodeMemorySize:
			if !memory || o.pc >= len(o.body) || o.body[o.pc] != 0 {
				return o.decline("memory kind")
			}
			o.pc++
			o.usesMemory = true
		case wasm.OpcodeI32Const:
			v, ok := o.i32()
			if !ok {
				return o.decline("bad immediate")
			}
			o.noteLoopConst(open, int64(uint32(v)), false)
		case wasm.OpcodeI64Const:
			v, ok := o.i64()
			if !ok {
				return o.decline("bad immediate")
			}
			o.noteLoopConst(open, v, true)
		case wasm.OpcodeF32Const:
			o.pc += 4
		case wasm.OpcodeF64Const:
			o.pc += 8
		case wasm.OpcodeMiscPrefix:
			sub, ok := o.u32()
			switch {
			case !ok:
				return o.decline("bad immediate")
			case sub <= uint32(wasm.OpcodeMiscI64TruncSatF64U):
			case sub == uint32(wasm.OpcodeMiscMemoryCopy) || sub == uint32(wasm.OpcodeMiscMemoryFill):
				if !memory {
					return o.decline("memory kind")
				}
				n := 2
				if sub == uint32(wasm.OpcodeMiscMemoryFill) {
					n = 1
				}
				for ; n > 0; n-- {
					if mi, ok := o.u32(); !ok || mi != 0 {
						return o.decline("memory index")
					}
				}
				o.usesMemory, o.calls = true, true
				for _, l := range open {
					if l >= 0 {
						o.loopCalls[l] = true
					}
				}
			default:
				return o.decline("op 0xfc %#x", sub)
			}
		default:
			if !onePassNumeric(op) {
				if (op == wasm.OpcodeMiscPrefix || op == wasm.OpcodeVecPrefix || op == wasm.OpcodeAtomicPrefix) && o.pc < len(o.body) {
					return o.decline("op %#x %#x", op, o.body[o.pc])
				}
				return o.decline("op %#x", op)
			}
		}
	}
	return true
}

// regsOnly is whether every result of a function of type ft is in a register: params may be on the stack.
func (o *onePass) regsOnly(ft *wasm.FunctionType, typeIndex wasm.Index) bool {
	abi := o.m.compiler.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(typeIndex)))
	return abi.RetStackSize == 0
}

// funcType returns the type index of function fi, an import or a local one.
func funcType(mod *wasm.Module, fi wasm.Index) wasm.Index {
	if fi >= mod.ImportFunctionCount {
		return mod.FunctionSection[fi-mod.ImportFunctionCount]
	}
	var n wasm.Index
	for k := range mod.ImportSection {
		if imp := &mod.ImportSection[k]; imp.Type == wasm.ExternTypeFunc {
			if n == fi {
				return imp.DescFunc
			}
			n++
		}
	}
	return 0
}

// tableIs64 is whether table t has a 64-bit index.
func tableIs64(mod *wasm.Module, t wasm.Index) bool {
	var n wasm.Index
	for k := range mod.ImportSection {
		if imp := &mod.ImportSection[k]; imp.Type == wasm.ExternTypeTable {
			if n == t {
				return imp.DescTable.IsTable64
			}
			n++
		}
	}
	if i := int(t - n); i < len(mod.TableSection) {
		return mod.TableSection[i].IsTable64
	}
	return true
}

// importedGlobalType returns the type of the i-th imported global.
func importedGlobalType(mod *wasm.Module, i wasm.Index) wasm.ValueType {
	var n wasm.Index
	for k := range mod.ImportSection {
		imp := &mod.ImportSection[k]
		if imp.Type != wasm.ExternTypeGlobal {
			continue
		}
		if n == i {
			return imp.DescGlobal.ValType
		}
		n++
	}
	return 0
}

// onePassNumeric is whether op is an integer instruction with no immediate that compile handles.
func onePassNumeric(op wasm.Opcode) bool {
	switch {
	case op >= wasm.OpcodeF32Eq && op <= wasm.OpcodeF64Ge:
		return true
	case op >= wasm.OpcodeF32Abs && op <= wasm.OpcodeF64Copysign:
		return true
	case op >= wasm.OpcodeI32TruncF32S && op <= wasm.OpcodeF64ReinterpretI64:
		return true
	case op >= wasm.OpcodeI32Eqz && op <= wasm.OpcodeI64GeU:
		return true
	case op >= wasm.OpcodeI32Clz && op <= wasm.OpcodeI64Rotr:
		return true
	case op == wasm.OpcodeI32WrapI64, op == wasm.OpcodeI64ExtendI32S, op == wasm.OpcodeI64ExtendI32U:
		return true
	case op >= wasm.OpcodeI32Extend8S && op <= wasm.OpcodeI64Extend32S:
		return true
	}
	return false
}

// emit appends i to the function's instructions.
func (o *onePass) emit(i *instruction) {
	o.tail = linkInstr(o.tail, i)
}

// lowering empties the queue the machine's lowering helpers append to, which the machine's own code only
// empties before it uses it, ahead of a helper whose instructions flushPending then moves.
func (o *onePass) lowering() {
	o.m.pendingInstructions = o.m.pendingInstructions[:0]
}

// flushPending moves what the machine's lowering helpers queued into the function's instructions.
func (o *onePass) flushPending() {
	for _, i := range o.m.pendingInstructions {
		o.emit(i)
	}
	o.m.pendingInstructions = o.m.pendingInstructions[:0]
}

func (o *onePass) newLabel() label {
	l := o.m.nextLabel
	o.m.nextLabel++
	return l
}

// place puts label l at the current end of the function.
func (o *onePass) place(l label) {
	nop := o.m.allocateInstr()
	nop.asNop0WithLabel(l)
	pos := o.m.labelPositionPool.GetOrAllocate(int(l))
	pos.begin, pos.end = nop, nop
	o.emit(nop)
	o.limit = 0 // another way in may have left opLimit otherwise.
	o.checked = o.checked[:0]
}

func (o *onePass) br(l label) {
	b := o.m.allocateInstr()
	b.asBr(l)
	o.emit(b)
}

func (o *onePass) condBr(c cond, l label, is64 bool) {
	b := o.m.allocateInstr()
	b.asCondBr(c, l, is64)
	o.emit(b)
}

func vreg(r regalloc.RealReg) regalloc.VReg {
	if r == xzr {
		return xzrVReg
	}
	return regInfo.RealRegToVReg[r]
}

func slotOffset(k int64) int64 { return 16 + 8*k }

func (o *onePass) newSlot() int64 {
	o.slots++
	return o.slots - 1
}

// load emits a load of size bits from base+off into dst, off a multiple of the size.
func (o *onePass) load(dst regalloc.VReg, base regalloc.VReg, off int64, bits byte) {
	a := o.m.amodePool.Allocate()
	*a = addressMode{kind: addressModeKindRegUnsignedImm12, rn: base, imm: off}
	o.loadMode(dst, a, bits)
}

// loadMode emits a load of size bits from a into dst, an integer or a float register.
func (o *onePass) loadMode(dst regalloc.VReg, a *addressMode, bits byte) {
	i := o.m.allocateInstr()
	if dst.RegType() == regalloc.RegTypeFloat {
		i.asFpuLoad(dst, a, bits)
	} else {
		i.asULoad(dst, a, bits)
	}
	o.emit(i)
}

func (o *onePass) store(src regalloc.VReg, base regalloc.VReg, off int64, bits byte) {
	a := o.m.amodePool.Allocate()
	*a = addressMode{kind: addressModeKindRegUnsignedImm12, rn: base, imm: off}
	i := o.m.allocateInstr()
	i.asStore(operandNR(src), a, bits)
	o.emit(i)
}

func (o *onePass) mov(dst, src regalloc.VReg) {
	if dst == src {
		return
	}
	i := o.m.allocateInstr()
	switch {
	case dst.RegType() == regalloc.RegTypeFloat && src.RegType() == regalloc.RegTypeFloat:
		i.asFpuMov64(dst, src)
	case dst.RegType() == regalloc.RegTypeFloat: // from xzr: a zero.
		i.asFpuMovFromInt(dst, operandNR(src), true)
	default:
		i.asMove64(dst, src)
	}
	o.emit(i)
}

// mov32 clears the upper half of r.
func (o *onePass) mov32(r regalloc.RealReg) {
	i := o.m.allocateInstr()
	i.asMove32(vreg(r), vreg(r))
	o.emit(i)
}

// constant puts c in dst, a float's bits for a float register.
func (o *onePass) constant(dst regalloc.VReg, c int64, is64 bool) {
	o.lowering()
	if dst.RegType() == regalloc.RegTypeFloat {
		switch {
		case c == 0:
			o.mov(dst, xzrVReg)
			return
		case is64:
			o.m.lowerFpuConst64(dst, uint64(c))
		default:
			o.m.lowerFpuConst32(dst, uint64(uint32(c)))
		}
		o.flushPending()
		return
	}
	if is64 {
		o.m.lowerConstantI64(dst, c)
	} else {
		o.m.lowerConstantI32(dst, int32(c))
	}
	o.flushPending()
}

// alu emits rd = rn op rm.
func (o *onePass) alu(op aluOp, rd regalloc.VReg, rn, rm operand, is64 bool) {
	i := o.m.allocateInstr()
	i.asALU(op, rd, rn, rm, is64)
	o.emit(i)
}

func isTemp(r regalloc.RealReg) bool {
	for _, t := range onePassTemps {
		if t == r {
			return true
		}
	}
	for _, t := range onePassFTemps {
		if t == r {
			return true
		}
	}
	return false
}

// temp takes a free temporary, a float register for fp, spilling the deepest stack entry in one if there
// is none free.
func (o *onePass) temp(fp bool) regalloc.RealReg {
	temps := onePassTemps
	if fp {
		temps = onePassFTemps
	}
	for _, r := range temps {
		if o.free.has(r) {
			o.free = o.free.remove(r)
			return r
		}
	}
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg && e.fp == fp {
			r := e.reg
			o.spillEntry(e)
			o.free = o.free.remove(r)
			return r
		}
	}
	panic("BUG: one-pass compiler ran out of temporaries")
}

// release frees r if it is a temporary.
func (o *onePass) release(r regalloc.RealReg) {
	if isTemp(r) {
		o.free = o.free.add(r)
	}
}

// resetTemps frees every temporary no stack entry holds: at a join, nothing else is live in one.
func (o *onePass) resetTemps() {
	o.free = 0
	for _, r := range onePassTemps {
		o.free = o.free.add(r)
	}
	for _, r := range onePassFTemps {
		o.free = o.free.add(r)
	}
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg {
			o.free = o.free.remove(e.reg)
		}
	}
}

// spillEntry stores e, held in a register, into a frame slot of its own.
func (o *onePass) spillEntry(e *opEntry) {
	k := o.newSlot()
	r := o.read(*e)
	o.store(vreg(r), spVReg, slotOffset(k), 64)
	o.release(r)
	*e = opEntry{kind: opSlot, is64: e.is64, fp: e.fp, idx: k}
}

// spillAll spills every stack entry but constants and those already in slots, ahead of control flow
// joining (see Compile).
func (o *onePass) spillAll() {
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg || e.kind == opLocalRef {
			o.spillEntry(e)
		}
	}
}

// spillLocalRefs materializes the stack's references to local l, about to change.
func (o *onePass) spillLocalRefs(l int64) {
	o.checked = slices.DeleteFunc(o.checked, func(c checkedAddr) bool { return c.local == l })
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opLocalRef && e.idx == l {
			r := o.temp(e.fp)
			o.into(vreg(r), *e)
			*e = opEntry{kind: opReg, is64: e.is64, fp: e.fp, reg: r}
		}
	}
}

// read returns a register holding e's value, which may be one the caller must not write (a local's
// register, or xzr): the caller releases it when done.
func (o *onePass) read(e opEntry) regalloc.RealReg {
	switch e.kind {
	case opReg:
		return e.reg
	case opLocalRef:
		if l := &o.locals[e.idx]; l.reg != regalloc.RealRegInvalid {
			return l.reg
		}
		r := o.temp(e.fp)
		o.load(vreg(r), spVReg, slotOffset(o.locals[e.idx].slot), 64)
		return r
	case opSlot:
		r := o.temp(e.fp)
		o.load(vreg(r), spVReg, slotOffset(e.idx), 64)
		return r
	default:
		if e.imm == 0 && !e.fp {
			return xzr
		}
		if r := o.hoistedReg(e); r != regalloc.RealRegInvalid {
			return r
		}
		r := o.temp(e.fp)
		o.constant(vreg(r), e.imm, e.is64)
		return r
	}
}

// noteLoopConst has scan note constant imm, in the innermost of the open blocks that is a loop, if it
// takes more than one instruction to make.
func (o *onePass) noteLoopConst(open []int, imm int64, is64 bool) {
	if cheapConst(imm, is64) {
		return
	}
	for k := len(open) - 1; k >= 0; k-- {
		if open[k] >= 0 {
			o.loopConsts = append(o.loopConsts, loopConst{loop: open[k], imm: imm, is64: is64})
			return
		}
	}
}

// cheapConst is whether one instruction makes integer constant v.
func cheapConst(v int64, is64 bool) bool {
	if !is64 {
		w := uint32(v)
		return w&0xffff_0000 == 0 || w&0xffff == 0 || ^w&0xffff_0000 == 0 || ^w&0xffff == 0 || isBitMaskImmediate(uint64(w), false)
	}
	return const16bitAligned(v) >= 0 || const16bitAligned(^v) >= 0 || isBitMaskImmediate(uint64(v), true)
}

// hoistConsts makes the constants of loop k, the k-th to start, in spare registers ahead of it, as many as
// there are spare: only callee-saved ones, which a call keeps, if the loop calls.
func (o *onePass) hoistConsts(k int, calls bool) {
	for _, c := range o.loopConsts {
		if c.loop != k || o.hoistedReg(opEntry{kind: opConst, imm: c.imm, is64: c.is64}) != regalloc.RealRegInvalid {
			continue
		}
		// A caller-saved register first, which costs the prologue nothing, where no call takes it.
		reg := regalloc.RealRegInvalid
		if !calls {
			for _, r := range onePassCallerSavedLocals {
				if o.spare.has(r) {
					reg = r
					break
				}
			}
		}
		for _, r := range onePassCalleeSavedLocals {
			if reg == regalloc.RealRegInvalid && o.spare.has(r) {
				reg = r
			}
		}
		if reg == regalloc.RealRegInvalid {
			return
		}
		o.spare = o.spare.remove(reg)
		if reg >= x19 {
			o.calleeSaved = o.calleeSaved.add(reg)
		}
		o.constant(vreg(reg), c.imm, c.is64)
		o.hoisted = append(o.hoisted, hoistedConst{imm: c.imm, is64: c.is64, reg: reg})
	}
}

// hoistedReg returns the register a loop being compiled keeps constant e in, or RealRegInvalid.
func (o *onePass) hoistedReg(e opEntry) regalloc.RealReg {
	if e.fp {
		return regalloc.RealRegInvalid
	}
	for _, h := range o.hoisted {
		if h.imm == e.imm && h.is64 == e.is64 {
			return h.reg
		}
	}
	return regalloc.RealRegInvalid
}

// writable returns a register holding e's value that the caller may overwrite.
func (o *onePass) writable(e opEntry) regalloc.RealReg {
	r := o.read(e)
	if isTemp(r) {
		return r
	}
	t := o.temp(e.fp)
	o.mov(vreg(t), vreg(r))
	return t
}

// into puts e's value in register dst, releasing what held it.
func (o *onePass) into(dst regalloc.VReg, e opEntry) {
	switch e.kind {
	case opConst:
		if r := o.hoistedReg(e); r != regalloc.RealRegInvalid {
			o.mov(dst, vreg(r))
		} else {
			o.constant(dst, e.imm, e.is64)
		}
	case opSlot:
		o.load(dst, spVReg, slotOffset(e.idx), 64)
	case opLocalRef:
		if l := &o.locals[e.idx]; l.reg == regalloc.RealRegInvalid {
			o.load(dst, spVReg, slotOffset(l.slot), 64)
		} else {
			o.mov(dst, vreg(l.reg))
		}
	default:
		o.mov(dst, vreg(e.reg))
		o.release(e.reg)
	}
}

func (o *onePass) push(e opEntry) { o.stack = append(o.stack, e) }

func (o *onePass) pop() opEntry {
	e := o.stack[len(o.stack)-1]
	o.stack = o.stack[:len(o.stack)-1]
	return e
}

func (o *onePass) pushReg(r regalloc.RealReg, is64 bool) {
	o.push(opEntry{kind: opReg, is64: is64, fp: isFloat(r), reg: r})
}

// assignLocals gives the locals their homes, the heaviest the registers, and moves the params there.
func (o *onePass) assignLocals() {
	callee := onePassCalleeSavedLocals
	if o.usesMemory {
		callee = callee[:3]
	}
	var regs []regalloc.RealReg
	if o.calls {
		regs = append(append(regs, callee...), onePassCallerSavedLocals...)
	} else {
		regs = append(append(regs, onePassCallerSavedLocals...), callee...)
	}
	order := o.order[:0]
	for i := range o.localTypes {
		order = append(order, i)
	}
	o.order = order
	// A stable sort by weight, heaviest first, so that the result depends on nothing but the body.
	for i := 1; i < len(order); i++ {
		for k := i; k > 0 && o.weights[order[k]] > o.weights[order[k-1]]; k-- {
			order[k], order[k-1] = order[k-1], order[k]
		}
	}
	for _, t := range o.localTypes {
		is64, fp := kindOf(t)
		o.locals = append(o.locals, opLocal{is64: is64, fp: fp, reg: regalloc.RealRegInvalid, slot: o.newSlot()})
	}
	ints, floats := 0, 0
	for _, i := range order {
		l := &o.locals[i]
		if o.weights[i] == 0 {
			continue
		}
		switch {
		case l.fp && floats < len(onePassFloatLocals):
			l.reg = onePassFloatLocals[floats]
			floats++
		case !l.fp && ints < len(regs):
			l.reg = regs[ints]
			ints++
		default:
			continue
		}
		if (l.reg >= x19 && l.reg <= x26) || l.reg >= v18 {
			o.calleeSaved = o.calleeSaved.add(l.reg)
		}
	}
	o.spare = 0
	for _, r := range callee {
		o.spare = o.spare.add(r)
	}
	for _, r := range onePassCallerSavedLocals {
		o.spare = o.spare.add(r)
	}
	for i := range o.locals {
		if r := o.locals[i].reg; r != regalloc.RealRegInvalid && !o.locals[i].fp {
			o.spare = o.spare.remove(r)
		}
	}
	// Params come where the ABI puts them (the context pointers take the first two places), which no
	// home is.
	abi := o.m.currentABI
	for i := range o.typ.Params {
		arg := &abi.Args[2+i]
		l := &o.locals[i]
		if arg.Kind == backend.ABIArgKindStack {
			// Above the return address, at an offset the frame decides: see LowerParams.
			dst := tmpRegVReg
			if l.fp {
				dst = opFScratch
			}
			if l.reg != regalloc.RealRegInvalid {
				dst = vreg(l.reg)
			}
			a := o.m.amodePool.Allocate()
			*a = addressMode{kind: addressModeKindArgStackSpace, rn: spVReg, imm: arg.Offset}
			ld := o.m.allocateInstr()
			if l.fp {
				ld.asFpuLoad(dst, a, arg.Type.Bits())
			} else {
				ld.asULoad(dst, a, arg.Type.Bits())
			}
			o.emit(ld)
			o.m.unresolvedAddressModes = append(o.m.unresolvedAddressModes, ld)
			if l.reg == regalloc.RealRegInvalid {
				o.store(dst, spVReg, slotOffset(l.slot), 64)
			}
			continue
		}
		if l.reg != regalloc.RealRegInvalid {
			o.mov(vreg(l.reg), arg.Reg)
		} else {
			o.store(arg.Reg, spVReg, slotOffset(l.slot), 64)
		}
	}
	// The other locals start at zero.
	for i := len(o.typ.Params); i < len(o.locals); i++ {
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid {
			o.mov(vreg(l.reg), xzrVReg)
		} else {
			o.store(xzrVReg, spVReg, slotOffset(l.slot), 64)
		}
	}
}

// retarget has the last instruction, which put a temporary's value in from, put it in to instead, if
// it is one that only writes from: the value goes straight into a local's register.
func (o *onePass) retarget(from, to regalloc.RealReg) bool {
	i := o.tail
	switch i.kind {
	case aluRRR, aluRRRR, aluRRImm12, aluRRBitmaskImm, aluRRImmShift, aluRRRShift, aluRRRExtend, bitRR,
		uLoad8, sLoad8, uLoad16, sLoad16, uLoad32, sLoad32, uLoad64, mov64, mov32, extend, cSel, cSet,
		fpuRR, fpuRRR, fpuLoad32, fpuLoad64, fpuMov64, fpuCSel, fpuToInt, intToFpu, fpuMovFromInt, movFromVec:
	default:
		return false
	}
	if i.rd.RealReg() != from {
		return false
	}
	i.rd = vreg(to)
	return true
}

// ensureMemory has the memory's base and length in their registers.
func (o *onePass) ensureMemory() {
	if o.memValid {
		return
	}
	off := o.offsets.MemoryOffset(0).I64()
	o.load(opMemBase, moduleCtxArgVReg, off, 64)
	o.load(opMemLen, moduleCtxArgVReg, off+8, 64)
	o.memValid, o.limit = true, 0
}

// preemptCheck yields if the goroutine is asked to: see ssa.OpcodePreemptRequested and ssa.OpcodeYield.
func (o *onePass) preemptCheck() {
	o.load(opScratch, preemptVReg, 0, 64)
	skip := o.newLabel()
	o.condBr(registerAsSignBitCond(opScratch, false), skip, true)
	y := o.m.allocateInstr()
	y.asYield(execCtxArgVReg)
	o.emit(y)
	o.place(skip)
}

func (o *onePass) trap(c cond, code nativeapi.ExitCode, is64 bool) {
	o.condBr(c, o.trapIsland(code), is64)
}

// trapIsland returns the label of the island a trap with code exits through: one of its own where traps
// map back to their source.
func (o *onePass) trapIsland(code nativeapi.ExitCode) label {
	if o.sourceInfo {
		return o.m.newTrapIsland(code, o.src)
	}
	return o.m.getOrCreateTrapIsland(code)
}

func (o *onePass) compile() bool {
	m := o.m
	root := m.allocateNop()
	o.root, o.tail = root, root
	o.resetTemps()

	o.assignLocals()
	if o.usesMemory {
		o.calleeSaved = o.calleeSaved.add(x25).add(x26)
		o.memValid = false
		o.ensureMemory()
	}
	if o.calls && nativeapi.LoopYield {
		o.preemptCheck()
	}
	o.tierCount(-1)
	f := opCtrl{kind: ctrlFunc, results: len(o.typ.Results), end: o.newLabel()}
	if f.results > 0 {
		f.resultIs64, f.resultFP = kindOf(o.typ.Results[0])
	}
	o.ctrl = append(o.ctrl, f)

	o.pc = 0
	for o.pc < len(o.body) {
		op := o.body[o.pc]
		if o.sourceInfo {
			o.src = ssa.SourceOffset(o.pc) + ssa.SourceOffset(o.mod.CodeSection[o.localIndex].BodyOffsetInCodeSection)
		}
		o.pc++
		if o.unreachable {
			o.skip(op)
			continue
		}
		if o.sourceInfo {
			o.emit(o.m.allocateInstr().asEmitSourceOffsetInfo(o.src))
		}
		if !o.op(op) {
			return o.decline("op %#x in compile", op)
		}
	}
	for _, l := range o.osrStubs {
		o.osrStub(l)
	}
	return true
}

// skip walks over op in unreachable code, which emits nothing until the end or else that closes the
// block it became unreachable in.
func (o *onePass) skip(op wasm.Opcode) {
	switch op {
	case wasm.OpcodeBlock, wasm.OpcodeLoop, wasm.OpcodeIf:
		o.blockType()
		o.deadDepth++
		if op == wasm.OpcodeLoop {
			o.loops++
		}
	case wasm.OpcodeElse:
		if o.deadDepth == 0 {
			o.elseOp()
		}
	case wasm.OpcodeEnd:
		if o.deadDepth > 0 {
			o.deadDepth--
		} else {
			o.endOp()
		}
	default:
		o.skipImmediates(op)
	}
}

// skipImmediates moves past op's immediates.
func (o *onePass) skipImmediates(op wasm.Opcode) {
	switch op {
	case wasm.OpcodeBr, wasm.OpcodeBrIf, wasm.OpcodeCall, wasm.OpcodeLocalGet, wasm.OpcodeLocalSet, wasm.OpcodeLocalTee,
		wasm.OpcodeGlobalGet, wasm.OpcodeGlobalSet:
		o.u32()
	case wasm.OpcodeCallIndirect:
		o.u32()
		o.u32()
	case wasm.OpcodeMemoryGrow:
		o.pc++
	case wasm.OpcodeBrTable:
		n, _ := o.u32()
		for i := uint32(0); i <= n; i++ {
			o.u32()
		}
	case wasm.OpcodeI32Const:
		o.i32()
	case wasm.OpcodeI64Const:
		o.i64()
	case wasm.OpcodeF32Const:
		o.pc += 4
	case wasm.OpcodeF64Const:
		o.pc += 8
	case wasm.OpcodeMemorySize:
		o.pc++
	case wasm.OpcodeMiscPrefix:
		switch sub, _ := o.u32(); sub {
		case uint32(wasm.OpcodeMiscMemoryCopy):
			o.pc += 2
		case uint32(wasm.OpcodeMiscMemoryFill):
			o.pc++
		}
	default:
		if op >= wasm.OpcodeI32Load && op <= wasm.OpcodeI64Store32 {
			o.memArg()
		}
	}
}

// carry moves what a branch to frame t carries, the top of the stack, into opJoin.
func (o *onePass) carry(t *opCtrl, keep bool) {
	if t.kind == ctrlLoop || t.results == 0 {
		return
	}
	j := vreg(join(t.resultFP))
	if keep {
		e := o.stack[len(o.stack)-1]
		if e.kind == opReg {
			o.mov(j, vreg(e.reg))
			return
		}
		o.into(j, e)
		return
	}
	o.into(j, o.pop())
}

// target returns frame depth's label, noting what reaches it.
func (o *onePass) target(depth uint32) (*opCtrl, label) {
	t := &o.ctrl[len(o.ctrl)-1-int(depth)]
	if t.kind == ctrlLoop {
		return t, t.header
	}
	t.reached = true
	if !o.memValid {
		t.memStale = true
	}
	return t, t.end
}

func (o *onePass) elseOp() {
	f := &o.ctrl[len(o.ctrl)-1]
	if !o.unreachable {
		if f.results > 0 {
			o.into(vreg(join(f.resultFP)), o.pop())
		}
		f.reached = true
		if !o.memValid {
			f.memStale = true
		}
		o.br(f.end)
	}
	o.stack = o.stack[:f.height]
	o.resetTemps()
	o.place(f.elseLabel)
	f.hasElse = true
	o.memValid = f.memAtIf
	o.unreachable = false
}

func (o *onePass) endOp() {
	f := o.ctrl[len(o.ctrl)-1]
	o.ctrl = o.ctrl[:len(o.ctrl)-1]
	if f.kind == ctrlLoop {
		for _, h := range o.hoisted[f.hoisted:] {
			o.spare = o.spare.add(h.reg)
		}
		o.hoisted = o.hoisted[:f.hoisted]
	}
	fallsThrough := !o.unreachable
	if fallsThrough && f.results > 0 {
		o.into(vreg(join(f.resultFP)), o.pop())
	}
	o.stack = o.stack[:f.height]
	o.resetTemps()
	memValid := !fallsThrough || o.memValid
	if f.kind == ctrlIf && !f.hasElse {
		o.place(f.elseLabel)
		fallsThrough = true
		memValid = memValid && f.memAtIf
	}
	if f.reached || f.kind == ctrlFunc {
		o.place(f.end)
		memValid = memValid && !f.memStale
	}
	o.memValid = memValid
	o.unreachable = !(fallsThrough || f.reached)
	if f.kind == ctrlFunc {
		if f.results > 0 {
			o.mov(o.m.currentABI.Rets[0].Reg, vreg(join(f.resultFP)))
		}
		r := o.m.allocateInstr()
		r.asRet()
		o.emit(r)
		o.unreachable = true
		return
	}
	if f.results > 0 && !o.unreachable {
		r := o.temp(f.resultFP)
		o.mov(vreg(r), vreg(join(f.resultFP)))
		o.pushReg(r, f.resultIs64)
	}
}

func (o *onePass) op(op wasm.Opcode) bool {
	m := o.m
	switch op {
	case wasm.OpcodeNop:
	case wasm.OpcodeUnreachable:
		o.br(o.trapIsland(nativeapi.ExitCodeUnreachable))
		o.unreachable = true
	case wasm.OpcodeBlock, wasm.OpcodeLoop:
		results, is64, fp, _ := o.blockType()
		o.spillAll()
		o.resetTemps()
		f := opCtrl{kind: ctrlBlock, height: len(o.stack), results: results, resultIs64: is64, resultFP: fp, end: o.newLabel()}
		if op == wasm.OpcodeLoop {
			calls := o.loopCalls[o.loops]
			o.loops++
			if o.usesMemory && !calls {
				// Nothing in the loop moves the memory, so its registers hold all the way round.
				o.ensureMemory()
			}
			f.kind, f.header, f.hoisted = ctrlLoop, o.newLabel(), len(o.hoisted)
			o.hoistConsts(o.loops-1, calls)
			o.place(f.header)
			if calls {
				o.memValid = false
			}
			if nativeapi.LoopYield {
				o.preemptCheck()
			}
			// A loop with nothing on the stack under it can move to its OSR entry: see tierCount.
			loop := -1
			if len(o.stack) == 0 && len(o.locals) <= 4095 {
				loop = o.loops - 1
			}
			o.tierCount(loop)
		}
		o.ctrl = append(o.ctrl, f)
	case wasm.OpcodeIf:
		results, is64, fp, _ := o.blockType()
		c, c64, r := o.condition()
		o.spillAll()
		f := opCtrl{kind: ctrlIf, height: len(o.stack), results: results, resultIs64: is64, resultFP: fp, end: o.newLabel(), elseLabel: o.newLabel(), memAtIf: o.memValid}
		o.condBr(invert(c), f.elseLabel, c64)
		o.release(r)
		o.resetTemps()
		o.ctrl = append(o.ctrl, f)
	case wasm.OpcodeElse:
		o.elseOp()
	case wasm.OpcodeEnd:
		o.endOp()
	case wasm.OpcodeBr:
		d, _ := o.u32()
		t, l := o.target(d)
		o.carry(t, false)
		o.br(l)
		o.unreachable = true
	case wasm.OpcodeBrIf:
		d, _ := o.u32()
		c, c64, r := o.condition()
		t, l := o.target(d)
		o.carry(t, true)
		o.condBr(c, l, c64)
		o.release(r)
	case wasm.OpcodeBrTable:
		o.brTable()
	case wasm.OpcodeReturn:
		f := &o.ctrl[0]
		if f.results > 0 {
			o.into(vreg(join(f.resultFP)), o.pop())
		}
		f.reached = true
		o.br(f.end)
		o.unreachable = true
	case wasm.OpcodeCall:
		fi, _ := o.u32()
		o.call(fi)
	case wasm.OpcodeCallIndirect:
		ti, _ := o.u32()
		table, _ := o.u32()
		o.callIndirect(ti, table)
	case wasm.OpcodeMemoryGrow:
		o.pc++
		o.memoryGrow()
	case wasm.OpcodeDrop:
		if e := o.pop(); e.kind == opReg {
			o.release(e.reg)
		}
	case wasm.OpcodeSelect:
		c, c64, rc := o.condition()
		b, a := o.pop(), o.pop()
		if o.selectIntoLocal(a, b, c, c64, rc) {
			break
		}
		f := o.flagOf(c, c64)
		o.release(rc)
		ra, rb := o.read(a), o.read(b)
		d := o.temp(a.fp)
		cs := m.allocateInstr()
		if a.fp {
			cs.asFpuCSel(vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), f, a.is64)
		} else {
			cs.asCSel(vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), f, true)
		}
		o.emit(cs)
		o.release(ra)
		o.release(rb)
		o.pushReg(d, a.is64)
	case wasm.OpcodeLocalGet:
		i, _ := o.u32()
		o.push(opEntry{kind: opLocalRef, is64: o.locals[i].is64, fp: o.locals[i].fp, idx: int64(i)})
	case wasm.OpcodeLocalSet, wasm.OpcodeLocalTee:
		i, _ := o.u32()
		o.spillLocalRefs(int64(i))
		e := o.pop()
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid {
			if e.kind == opReg && o.retarget(e.reg, l.reg) {
				o.release(e.reg)
			} else {
				o.into(vreg(l.reg), e)
			}
		} else {
			r := o.read(e)
			o.store(vreg(r), spVReg, slotOffset(l.slot), 64)
			o.release(r)
		}
		if op == wasm.OpcodeLocalTee {
			o.push(opEntry{kind: opLocalRef, is64: o.locals[i].is64, fp: o.locals[i].fp, idx: int64(i)})
		}
	case wasm.OpcodeGlobalGet:
		i, _ := o.u32()
		off := o.offsets.GlobalInstanceOffset(i).I64()
		is64, fp := kindOf(o.globalType(i))
		d := o.temp(fp)
		bits := byte(32)
		if is64 {
			bits = 64
		}
		if i < o.mod.ImportGlobalCount {
			o.load(opScratch, moduleCtxArgVReg, off, 64)
			o.load(vreg(d), opScratch, 0, bits)
		} else {
			o.load(vreg(d), moduleCtxArgVReg, off, bits)
		}
		o.pushReg(d, is64)
	case wasm.OpcodeGlobalSet:
		i, _ := o.u32()
		off := o.offsets.GlobalInstanceOffset(i).I64()
		e := o.pop()
		r := o.read(e)
		bits := byte(32)
		if is64, _ := kindOf(o.globalType(i)); is64 {
			bits = 64
		}
		if i < o.mod.ImportGlobalCount {
			o.load(opScratch, moduleCtxArgVReg, off, 64)
			o.store(vreg(r), opScratch, 0, bits)
		} else {
			o.store(vreg(r), moduleCtxArgVReg, off, bits)
		}
		o.release(r)
	case wasm.OpcodeI32Const:
		v, _ := o.i32()
		o.push(opEntry{kind: opConst, imm: int64(uint32(v))})
	case wasm.OpcodeI64Const:
		v, _ := o.i64()
		o.push(opEntry{kind: opConst, is64: true, imm: v})
	case wasm.OpcodeF32Const:
		o.push(opEntry{kind: opConst, fp: true, imm: int64(binary.LittleEndian.Uint32(o.body[o.pc:]))})
		o.pc += 4
	case wasm.OpcodeF64Const:
		o.push(opEntry{kind: opConst, fp: true, is64: true, imm: int64(binary.LittleEndian.Uint64(o.body[o.pc:]))})
		o.pc += 8
	case wasm.OpcodeMemorySize:
		o.pc++
		o.ensureMemory()
		d := o.temp(false)
		i := m.allocateInstr()
		i.asALUShift(aluOpLsr, vreg(d), operandNR(opMemLen), operandShiftImm(16), true)
		o.emit(i)
		o.pushReg(d, false)
	case wasm.OpcodeMiscPrefix:
		sub, _ := o.u32()
		switch sub {
		case uint32(wasm.OpcodeMiscMemoryCopy):
			o.pc += 2
			o.memoryCopy()
		case uint32(wasm.OpcodeMiscMemoryFill):
			o.pc++
			o.memoryFill()
		default:
			o.truncSat(sub)
		}
	default:
		switch {
		case op >= wasm.OpcodeI32Load && op <= wasm.OpcodeI64Load32U:
			o.loadOp(op)
		case op >= wasm.OpcodeI32Store && op <= wasm.OpcodeI64Store32:
			o.storeOp(op)
		case (op >= wasm.OpcodeF32Eq && op <= wasm.OpcodeF64Ge) || (op >= wasm.OpcodeF32Abs && op <= wasm.OpcodeF64Copysign) ||
			(op >= wasm.OpcodeI32TruncF32S && op <= wasm.OpcodeF64ReinterpretI64 && op != wasm.OpcodeI64ExtendI32S && op != wasm.OpcodeI64ExtendI32U && op != wasm.OpcodeI32WrapI64):
			o.float(op)
		default:
			return o.numeric(op)
		}
	}
	return true
}

func (o *onePass) brTable() {
	m := o.m
	n, _ := o.u32()
	c := o.pop()
	r := o.read(c)
	o.mov(opScratch, vreg(r))
	o.release(r)
	if m.jmpTableTargetsNext == len(m.jmpTableTargets) {
		m.jmpTableTargets = append(m.jmpTableTargets, nil)
	}
	index := m.jmpTableTargetsNext
	m.jmpTableTargetsNext++
	targets := m.jmpTableTargets[index][:0]
	carried := false
	for i := uint32(0); i <= n; i++ {
		d, _ := o.u32()
		t, l := o.target(d)
		if !carried {
			o.carry(t, true)
			carried = true
		}
		targets = append(targets, uint32(l))
	}
	m.jmpTableTargets[index] = targets
	seq := m.allocateInstr()
	if len(targets)-1 <= 0xfff {
		seq.asBoundedBrTableSequence(opScratch, index, len(targets))
	} else {
		// Past what the bounded sequence checks itself: an index past the last goes to the last, the
		// default.
		o.constant(tmpRegVReg, int64(len(targets)-1), false)
		o.alu(aluOpSubS, xzrVReg, operandNR(opScratch), operandNR(tmpRegVReg), false)
		cs := m.allocateInstr()
		cs.asCSel(opScratch, operandNR(tmpRegVReg), operandNR(opScratch), hs, false)
		o.emit(cs)
		seq.asBrTableSequence(opScratch, index, len(targets))
	}
	o.emit(seq)
	o.unreachable = true
}

func (o *onePass) globalType(i wasm.Index) wasm.ValueType {
	if i < o.mod.ImportGlobalCount {
		return importedGlobalType(o.mod, i)
	}
	return o.mod.GlobalSection[i-o.mod.ImportGlobalCount].Type.ValType
}

// access bounds checks an access of size bytes at the address on top of the stack plus offset, and returns
// its addressing mode, and a temporary to release after the access, or RealRegInvalid.
func (o *onePass) access(offset uint32, size int64, bits byte) (*addressMode, regalloc.RealReg) {
	o.ensureMemory()
	e := o.pop()
	ceil := uint64(offset) + uint64(size)
	a := o.m.amodePool.Allocate()
	if e.kind == opConst {
		at := uint64(uint32(e.imm)) + uint64(offset)
		if at+uint64(size) > o.memMin {
			o.constant(opScratch, int64(at+uint64(size)), true)
			o.alu(aluOpSubS, xzrVReg, operandNR(opScratch), operandNR(opMemLen), true)
			o.trap(hi.asCond(), nativeapi.ExitCodeMemoryOutOfBounds, true)
		}
		if offsetFitsInAddressModeKindRegUnsignedImm12(bits, int64(at)) {
			*a = addressMode{kind: addressModeKindRegUnsignedImm12, rn: opMemBase, imm: int64(at)}
		} else {
			o.constant(opScratch, int64(at), true)
			*a = addressMode{kind: addressModeKindRegReg, rn: opMemBase, rm: opScratch, extOp: extendOpUXTX}
		}
		return a, regalloc.RealRegInvalid
	}
	r := o.read(e)
	switch {
	case e.kind == opLocalRef && o.wasChecked(e.idx, ceil):
	case ceil <= o.memMin:
		// The length is at least the declared minimum, so length-ceil cannot wrap: the address is in
		// bounds if it is no more than that. opLimit keeps it for the next access of the same size.
		if o.limit != ceil {
			if imm, ok := asImm12Operand(ceil); ok {
				o.alu(aluOpSub, opLimit, operandNR(opMemLen), imm, true)
			} else {
				o.constant(opLimit, int64(ceil), true)
				o.alu(aluOpSub, opLimit, operandNR(opMemLen), operandNR(opLimit), true)
			}
			o.limit = ceil
		}
		o.alu(aluOpSubS, xzrVReg, operandNR(opLimit), operandER(vreg(r), extendOpUXTW, 64), true)
		o.trap(lo.asCond(), nativeapi.ExitCodeMemoryOutOfBounds, true)
	default:
		o.constant(opScratch, int64(ceil), true)
		o.alu(aluOpAdd, opScratch, operandNR(opScratch), operandER(vreg(r), extendOpUXTW, 64), true)
		o.alu(aluOpSubS, xzrVReg, operandNR(opScratch), operandNR(opMemLen), true)
		o.trap(hi.asCond(), nativeapi.ExitCodeMemoryOutOfBounds, true)
	}
	if e.kind == opLocalRef {
		o.noteChecked(e.idx, ceil)
	}
	if offset == 0 {
		*a = addressMode{kind: addressModeKindRegExtended, rn: opMemBase, rm: vreg(r), extOp: extendOpUXTW}
		return a, r
	}
	o.alu(aluOpAdd, opScratch, operandNR(opMemBase), operandER(vreg(r), extendOpUXTW, 64), true)
	o.release(r)
	switch off := int64(offset); {
	case offsetFitsInAddressModeKindRegUnsignedImm12(bits, off):
		*a = addressMode{kind: addressModeKindRegUnsignedImm12, rn: opScratch, imm: off}
	case offsetFitsInAddressModeKindRegSignedImm9(off):
		*a = addressMode{kind: addressModeKindRegSignedImm9, rn: opScratch, imm: off}
	default:
		o.constant(tmpRegVReg, off, true)
		*a = addressMode{kind: addressModeKindRegReg, rn: opScratch, rm: tmpRegVReg, extOp: extendOpUXTX}
	}
	return a, regalloc.RealRegInvalid
}

// wasChecked is whether an access through local l since the last label reached ceil.
func (o *onePass) wasChecked(l int64, ceil uint64) bool {
	for _, c := range o.checked {
		if c.local == l && c.ceil >= ceil {
			return true
		}
	}
	return false
}

// noteChecked records that local l is in bounds as an address up to ceil.
func (o *onePass) noteChecked(l int64, ceil uint64) {
	for k := range o.checked {
		if c := &o.checked[k]; c.local == l {
			c.ceil = max(c.ceil, ceil)
			return
		}
	}
	o.checked = append(o.checked, checkedAddr{local: l, ceil: ceil})
}

func (o *onePass) loadOp(op wasm.Opcode) {
	offset, _ := o.memArg()
	var bits byte
	signed, is64, fp := false, false, false
	switch op {
	case wasm.OpcodeI32Load:
		bits = 32
	case wasm.OpcodeI64Load:
		bits, is64 = 64, true
	case wasm.OpcodeF32Load:
		bits, fp = 32, true
	case wasm.OpcodeF64Load:
		bits, is64, fp = 64, true, true
	case wasm.OpcodeI32Load8S, wasm.OpcodeI32Load8U:
		bits, signed = 8, op == wasm.OpcodeI32Load8S
	case wasm.OpcodeI32Load16S, wasm.OpcodeI32Load16U:
		bits, signed = 16, op == wasm.OpcodeI32Load16S
	case wasm.OpcodeI64Load8S, wasm.OpcodeI64Load8U:
		bits, signed, is64 = 8, op == wasm.OpcodeI64Load8S, true
	case wasm.OpcodeI64Load16S, wasm.OpcodeI64Load16U:
		bits, signed, is64 = 16, op == wasm.OpcodeI64Load16S, true
	case wasm.OpcodeI64Load32S, wasm.OpcodeI64Load32U:
		bits, signed, is64 = 32, op == wasm.OpcodeI64Load32S, true
	}
	mode, held := o.access(offset, int64(bits/8), bits)
	d := o.temp(fp)
	if signed {
		i := o.m.allocateInstr()
		i.asSLoad(vreg(d), mode, bits)
		o.emit(i)
	} else {
		o.loadMode(vreg(d), mode, bits)
	}
	if held != regalloc.RealRegInvalid {
		o.release(held)
	}
	if signed && !is64 {
		// A sign-extending load extends to 64 bits; an i32 keeps its upper half clear.
		o.mov32(d)
	}
	o.pushReg(d, is64)
}

func (o *onePass) storeOp(op wasm.Opcode) {
	offset, _ := o.memArg()
	var bits byte
	switch op {
	case wasm.OpcodeI32Store, wasm.OpcodeI64Store32, wasm.OpcodeF32Store:
		bits = 32
	case wasm.OpcodeI64Store, wasm.OpcodeF64Store:
		bits = 64
	case wasm.OpcodeI32Store8, wasm.OpcodeI64Store8:
		bits = 8
	default:
		bits = 16
	}
	v := o.pop()
	rv := o.read(v)
	mode, held := o.access(offset, int64(bits/8), bits)
	i := o.m.allocateInstr()
	i.asStore(operandNR(vreg(rv)), mode, bits)
	o.emit(i)
	o.release(rv)
	if held != regalloc.RealRegInvalid {
		o.release(held)
	}
}

// call calls function fi, a local one or an import, whose arguments are on top of the stack.
func (o *onePass) call(fi wasm.Index) {
	m := o.m
	ti := funcType(o.mod, fi)
	ft := &o.mod.TypeSection[ti]
	abi := m.compiler.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(ti)))
	o.beforeCall(ft, abi)
	o.argMoves()
	if fi >= o.mod.ImportFunctionCount {
		saved := int64(-1)
		if out := o.mod.FunctionTailCallsOut; out == nil || int(fi) < len(out) && out[fi] {
			saved = o.newSlot()
			o.store(moduleCtxArgVReg, spVReg, slotOffset(saved), 64)
		}
		c := m.allocateInstr()
		c.asCall(ssa.FuncRef(fi), abi)
		o.emit(c)
		if saved >= 0 {
			o.load(moduleCtxArgVReg, spVReg, slotOffset(saved), 64)
		}
		grows := true
		if effects := o.mod.FunctionCallEffects; int(fi-o.mod.ImportFunctionCount) < len(effects) {
			grows = effects[fi-o.mod.ImportFunctionCount]&wasm.CallEffectGrowMemory != 0
		}
		o.afterCall(ft, abi, grows)
		return
	}
	// An import: its code and module context come from this module's, which goes in the execution
	// context in case the import is a Go function. See prepareCall in the frontend.
	fnOff, ctxOff, _ := o.offsets.ImportedFunctionOffset(fi)
	o.load(opScratch, moduleCtxArgVReg, fnOff.I64(), 64)
	o.switchContext(func() { o.load(moduleCtxArgVReg, moduleCtxArgVReg, ctxOff.I64(), 64) }, abi)
	o.afterCall(ft, abi, true)
}

// callIndirect calls the function at the index on top of the stack in table, which must be of type ti,
// with the arguments under it. See prepareCallIndirect in the frontend.
func (o *onePass) callIndirect(ti, table wasm.Index) {
	m := o.m
	ft := &o.mod.TypeSection[ti]
	abi := m.compiler.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(ti)))
	r := o.read(o.pop())
	// opScratch = table; tmp = its length; the index past it traps.
	o.load(opScratch, moduleCtxArgVReg, o.offsets.TableOffset(int(table)).I64(), 64)
	o.load(tmpRegVReg, opScratch, 8, 32)
	o.alu(aluOpSubS, xzrVReg, operandNR(vreg(r)), operandNR(tmpRegVReg), false)
	o.trap(hs.asCond(), nativeapi.ExitCodeTableOutOfBounds, false)
	// opScratch = the *functionInstance at the index, which a null element leaves nil.
	o.load(opScratch, opScratch, 0, 64)
	a := m.amodePool.Allocate()
	*a = addressMode{kind: addressModeKindRegScaledExtended, rn: opScratch, rm: vreg(r), extOp: extendOpUXTW}
	o.loadMode(opScratch, a, 64)
	o.release(r)
	o.trap(registerAsRegZeroCond(opScratch), nativeapi.ExitCodeIndirectCallNullPointer, true)
	// Its type against the expected one.
	o.load(tmpRegVReg, opScratch, nativeapi.FunctionInstanceTypeIDOffset, 32)
	o.load(opLimit, moduleCtxArgVReg, o.offsets.TypeIDs1stElement.I64(), 64)
	o.limit = 0
	o.load(opLimit, opLimit, int64(ti)*4, 32) // scan leaves a type index past the immediate's reach.
	o.alu(aluOpSubS, xzrVReg, operandNR(tmpRegVReg), operandNR(opLimit), false)
	o.trap(ne.asCond(), nativeapi.ExitCodeIndirectCallTypeMismatch, false)
	o.beforeCall(ft, abi)
	o.argMoves()
	o.switchContext(func() {
		o.load(moduleCtxArgVReg, opScratch, nativeapi.FunctionInstanceModuleContextOpaquePtrOffset, 64)
		o.load(opScratch, opScratch, nativeapi.FunctionInstanceExecutableOffset, 64)
	}, abi)
	o.afterCall(ft, abi, true)
}

// switchContext calls the code at opScratch with the module context set by load, which may read opScratch:
// this function's own goes in the execution context for a Go function to find, and back after the call.
func (o *onePass) switchContext(load func(), abi *backend.FunctionABI) {
	m := o.m
	o.store(moduleCtxArgVReg, execCtxArgVReg, nativeapi.ExecutionContextOffsetCallerModuleContextPtr.I64(), 64)
	saved := o.newSlot()
	o.store(moduleCtxArgVReg, spVReg, slotOffset(saved), 64)
	load()
	c := m.allocateInstr()
	c.asCallIndirect(opScratch, abi)
	o.emit(c)
	o.load(moduleCtxArgVReg, spVReg, slotOffset(saved), 64)
}

// beforeCall takes the arguments of a call of type ft off the stack into o.moves, for argMoves to put where
// abi says, and moves what the call would overwrite out of its way: every temporary, and every local in a
// caller-saved register, which goes to its slot.
func (o *onePass) beforeCall(ft *wasm.FunctionType, abi *backend.FunctionABI) {
	m := o.m
	n := len(ft.Params)
	args := o.stack[len(o.stack)-n:]
	o.stack = o.stack[:len(o.stack)-n]
	o.saveCallerSaved()
	// The arguments that go on the stack first, below this function's stack pointer, where the callee's
	// prologue takes them (see callerGenVRegToFunctionArg): before the register moves overwrite any
	// register they are in.
	slots := int64(abi.AlignedArgResultStackSlotSize())
	o.moves = o.moves[:0]
	for i, e := range args {
		arg := &abi.Args[2+i]
		if arg.Kind == backend.ABIArgKindReg {
			o.moves = append(o.moves, opMove{dst: arg.Reg.RealReg(), e: e})
			continue
		}
		r := o.read(e)
		o.lowering()
		a := m.resolveAddressModeForOffset(arg.Offset-slots, arg.Type.Bits(), spVReg, true)
		o.flushPending()
		st := m.allocateInstr()
		st.asStore(operandNR(vreg(r)), a, arg.Type.Bits())
		o.emit(st)
		o.release(r)
	}
	if m.maxRequiredStackSizeForCalls < slots+16 {
		m.maxRequiredStackSizeForCalls = slots + 16
	}
}

// saveCallerSaved spills the temporaries on the stack and stores the caller-saved locals in their slots.
func (o *onePass) saveCallerSaved() {
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg {
			o.spillEntry(e)
		}
	}
	for i := range o.locals {
		if l := &o.locals[i]; l.reg >= x9 && l.reg <= x15 {
			o.store(vreg(l.reg), spVReg, slotOffset(l.slot), 64)
		}
	}
}

// restoreCallerSaved puts the caller-saved locals back after a call, which may have moved the memory if
// grows.
func (o *onePass) restoreCallerSaved(grows bool) {
	for i := range o.locals {
		if l := &o.locals[i]; l.reg >= x9 && l.reg <= x15 {
			o.load(vreg(l.reg), spVReg, slotOffset(l.slot), 64)
		}
	}
	if grows {
		o.memValid = false
	}
	o.limit = 0
	o.resetTemps()
}

// afterCall restores what beforeCall moved, and pushes the call's result.
func (o *onePass) afterCall(ft *wasm.FunctionType, abi *backend.FunctionABI, grows bool) {
	o.restoreCallerSaved(grows)
	if len(ft.Results) == 1 {
		r := abi.Rets[0].Reg.RealReg()
		o.free = o.free.remove(r)
		is64, _ := kindOf(ft.Results[0])
		o.pushReg(r, is64)
	}
}

// goCallABI is the ABI of a call with three integer arguments and at most one integer result in registers
// from x0, which the memmove and memory.grow calls use.
var goCallABI = func() *backend.FunctionABI {
	abi := &backend.FunctionABI{}
	abi.Init(&ssa.Signature{Params: []ssa.Type{ssa.TypeI64, ssa.TypeI64, ssa.TypeI64}, Results: []ssa.Type{ssa.TypeI64}},
		intParamResultRegs, floatParamResultRegs)
	return abi
}()

// memoryGrow grows the memory by the page count on top of the stack: see lowerMemoryGrowCall.
func (o *onePass) memoryGrow() {
	pages := o.pop()
	o.saveCallerSaved()
	o.into(x2VReg, pages)
	o.mov32(x2) // the page count is an i32, which the trampoline takes zero-extended.
	o.store(moduleCtxArgVReg, execCtxArgVReg, nativeapi.ExecutionContextOffsetCallerModuleContextPtr.I64(), 64)
	o.mov(x0VReg, execCtxArgVReg)
	o.mov(x1VReg, xzrVReg)
	o.load(opScratch, execCtxArgVReg, nativeapi.ExecutionContextOffsetMemoryGrowTrampolineAddress.I64(), 64)
	if o.m.maxRequiredStackSizeForCalls < 16 {
		o.m.maxRequiredStackSizeForCalls = 16
	}
	c := o.m.allocateInstr()
	c.asCallIndirect(opScratch, goCallABI)
	o.emit(c)
	o.restoreCallerSaved(true)
	o.free = o.free.remove(x0)
	o.mov32(x0)
	o.pushReg(x0, false)
}

// bulkRange bounds checks n bytes from the address in at, and returns the address of the first in a
// temporary.
func (o *onePass) bulkRange(at, n regalloc.RealReg) regalloc.RealReg {
	o.ensureMemory()
	o.mov(tmpRegVReg, vreg(at))
	o.mov32(tmp)
	o.alu(aluOpAdd, tmpRegVReg, operandNR(tmpRegVReg), operandER(vreg(n), extendOpUXTW, 64), true)
	o.alu(aluOpSubS, xzrVReg, operandNR(tmpRegVReg), operandNR(opMemLen), true)
	o.trap(hi.asCond(), nativeapi.ExitCodeMemoryOutOfBounds, true)
	d := o.temp(false)
	o.alu(aluOpAdd, vreg(d), operandNR(opMemBase), operandER(vreg(at), extendOpUXTW, 64), true)
	return d
}

// memoryCopy is memory.copy within the memory, by the Go runtime's memmove: see callMemmove.
func (o *onePass) memoryCopy() {
	n, src, dst := o.pop(), o.pop(), o.pop()
	o.saveCallerSaved()
	rn, rs, rd := o.read(n), o.read(src), o.read(dst)
	da := o.bulkRange(rd, rn)
	sa := o.bulkRange(rs, rn)
	// x0 = dst, x1 = src, x2 = n, none of which a temporary holding them is: see onePassTemps.
	o.mov(opScratch, vreg(sa))
	o.mov(tmpRegVReg, vreg(rn))
	o.mov32(tmp)
	o.mov(x0VReg, vreg(da))
	o.mov(x1VReg, opScratch)
	o.mov(x2VReg, tmpRegVReg)
	o.load(opScratch, execCtxArgVReg, nativeapi.ExecutionContextOffsetMemmoveAddress.I64(), 64)
	if o.m.maxRequiredStackSizeForCalls < 16 {
		o.m.maxRequiredStackSizeForCalls = 16
	}
	c := o.m.allocateInstr()
	c.asCallIndirect(opScratch, goCallABI)
	o.emit(c)
	o.restoreCallerSaved(false)
}

// memoryFill is memory.fill: eight bytes at a time, then one.
func (o *onePass) memoryFill() {
	m := o.m
	n, v, at := o.pop(), o.pop(), o.pop()
	rn, rv, ra := o.read(n), o.read(v), o.read(at)
	p := o.bulkRange(ra, rn)
	o.release(ra)
	// opScratch = the count left; tmp = the byte, in all eight.
	o.mov(opScratch, vreg(rn))
	o.mov32(x17)
	o.release(rn)
	o.alu(aluOpAnd, tmpRegVReg, operandNR(vreg(rv)), operandNR(vreg(rv)), false)
	i := m.allocateInstr()
	i.asALUBitmaskImm(aluOpAnd, tmpRegVReg, tmpRegVReg, 0xff, true)
	o.emit(i)
	o.release(rv)
	for _, sh := range []byte{8, 16, 32} {
		o.alu(aluOpOrr, tmpRegVReg, operandNR(tmpRegVReg), operandSR(tmpRegVReg, sh, shiftOpLSL), true)
	}
	words, bytes, done := o.newLabel(), o.newLabel(), o.newLabel()
	o.place(words)
	o.alu(aluOpSubS, opScratch, operandNR(opScratch), operandImm12(8, 0), true)
	o.condBr(lo.asCond(), bytes, true)
	st := m.allocateInstr()
	st.asStore(operandNR(tmpRegVReg), addressModePreOrPostIndex(m, vreg(p), 8, false), 64)
	o.emit(st)
	o.br(words)
	o.place(bytes)
	o.alu(aluOpAdd, opScratch, operandNR(opScratch), operandImm12(8, 0), true)
	tail := o.newLabel()
	o.place(tail)
	o.condBr(registerAsRegZeroCond(opScratch), done, true)
	sb := m.allocateInstr()
	sb.asStore(operandNR(tmpRegVReg), addressModePreOrPostIndex(m, vreg(p), 1, false), 8)
	o.emit(sb)
	o.alu(aluOpSub, opScratch, operandNR(opScratch), operandImm12(1, 0), true)
	o.br(tail)
	o.place(done)
	o.release(p)
}

// argMoves moves the call arguments in o.moves into their registers, in an order where none overwrites
// another's source before it is read; a cycle goes through the scratch register.
func (o *onePass) argMoves() {
	src := func(e opEntry) regalloc.RealReg {
		switch e.kind {
		case opReg:
			return e.reg
		case opLocalRef:
			return o.locals[e.idx].reg
		}
		return regalloc.RealRegInvalid
	}
	moves := o.moves
	for len(moves) > 0 {
		progress := false
		for i := 0; i < len(moves); i++ {
			mv := moves[i]
			blocked := false
			for k := range moves {
				if k != i && src(moves[k].e) == mv.dst {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			if src(mv.e) != mv.dst {
				o.into(vreg(mv.dst), mv.e)
			}
			moves = append(moves[:i], moves[i+1:]...)
			i--
			progress = true
		}
		if !progress {
			// Every remaining move's destination is another's source: take one source out of the way.
			mv := &moves[0]
			scratch := tmp
			if mv.e.fp {
				scratch = v17
			}
			o.mov(vreg(scratch), vreg(src(mv.e)))
			mv.e = opEntry{kind: opReg, is64: mv.e.is64, fp: mv.e.fp, reg: scratch}
		}
	}
}

// onePassSignature is the SSA signature of a wasm function type, the context pointers first.
func onePassSignature(ft *wasm.FunctionType, id ssa.SignatureID) *ssa.Signature {
	sig := &ssa.Signature{ID: id, WasmFunction: true, Params: []ssa.Type{ssa.TypeI64, ssa.TypeI64}}
	for _, t := range ft.Params {
		sig.Params = append(sig.Params, onePassSSAType(t))
	}
	for _, t := range ft.Results {
		sig.Results = append(sig.Results, onePassSSAType(t))
	}
	return sig
}

func onePassSSAType(t wasm.ValueType) ssa.Type {
	switch t {
	case wasm.ValueTypeI64:
		return ssa.TypeI64
	case wasm.ValueTypeF32:
		return ssa.TypeF32
	case wasm.ValueTypeF64:
		return ssa.TypeF64
	}
	return ssa.TypeI32
}

// branchNext is whether the next instruction is a br_if or an if, which can branch on the flags.
func (o *onePass) branchNext() bool {
	if o.pc >= len(o.body) {
		return false
	}
	next := o.body[o.pc]
	return next == wasm.OpcodeBrIf || next == wasm.OpcodeIf || next == wasm.OpcodeSelect
}

// flagOf returns the flag condition that holds where c does, comparing the register of a register
// condition with zero to set the flags.
func (o *onePass) flagOf(c cond, is64 bool) condFlag {
	switch c.kind() {
	case condKindCondFlagSet:
		return c.flag()
	case condKindRegisterZero:
		o.alu(aluOpSubS, xzrVReg, operandNR(c.register()), operandNR(xzrVReg), is64)
		return eq
	default:
		o.alu(aluOpSubS, xzrVReg, operandNR(c.register()), operandNR(xzrVReg), is64)
		return ne
	}
}

// selectBranchMinCost is the least work, as workCost counts it, selectIntoLocal branches around: below it, a
// conditional select does it for less than a branch the predictor might miss. See frontend.sinkSelect.
const selectBranchMinCost = 5

// workCost is what computing the temporary r took, back to the last label, counted as frontend.sinkCost
// does: a multiplication four, other integer arithmetic one, and anything else nothing further.
func (o *onePass) workCost(r regalloc.RealReg) int {
	if !isTemp(r) {
		return 0
	}
	need, cost := regBits(0).add(r), 0
	for i, n := o.tail, 0; i != nil && need != 0 && cost < selectBranchMinCost && n < 64; i, n = i.prev, n+1 {
		if i.kind == nop0 && i.nop0Label() != labelInvalid {
			break
		}
		def := regalloc.RealRegInvalid
		for _, d := range i.Defs(&o.regBuf) {
			if need.has(d.RealReg()) {
				def = d.RealReg()
			}
		}
		if def == regalloc.RealRegInvalid {
			continue
		}
		need = need.remove(def)
		switch i.kind {
		case aluRRRR:
			cost += 4
		case aluRRR, aluRRImm12, aluRRBitmaskImm, aluRRImmShift, aluRRRShift, aluRRRExtend:
			cost++
		default:
			continue
		}
		for _, u := range i.Uses(&o.regBuf) {
			if isTemp(u.RealReg()) {
				need = need.add(u.RealReg())
			}
		}
	}
	return cost
}

// selectIntoLocal compiles `local.set x (select v1 v2 c)`, or local.tee, where one of v1 and v2 is x's
// value, as a branch around the update of x by the other: a loop carrying x then waits on c only where
// the branch predictor misses it, rather than on every iteration, as it does on a conditional select's
// operands. It reports false, having done nothing, for any other select.
func (o *onePass) selectIntoLocal(a, b opEntry, c cond, c64 bool, rc regalloc.RealReg) bool {
	if o.pc >= len(o.body) {
		return false
	}
	op := o.body[o.pc]
	if op != wasm.OpcodeLocalSet && op != wasm.OpcodeLocalTee {
		return false
	}
	pc := o.pc
	o.pc++
	x, _ := o.u32()
	isX := func(e opEntry) bool { return e.kind == opLocalRef && e.idx == int64(x) }
	var work opEntry
	var when cond
	switch {
	case isX(b) && !isX(a):
		work, when = a, c
	case isX(a) && !isX(b):
		work, when = b, invert(c)
	default:
		o.pc = pc
		return false
	}
	if work.kind != opReg || o.workCost(work.reg) < selectBranchMinCost {
		o.pc = pc
		return false
	}
	o.spillLocalRefs(int64(x))
	r := o.read(work)
	skip := o.newLabel()
	o.condBr(invert(when), skip, c64)
	if l := &o.locals[x]; l.reg != regalloc.RealRegInvalid {
		o.mov(vreg(l.reg), vreg(r))
	} else {
		o.store(vreg(r), spVReg, slotOffset(l.slot), 64)
	}
	o.place(skip)
	o.release(r)
	o.release(rc)
	if op == wasm.OpcodeLocalTee {
		o.push(opEntry{kind: opLocalRef, is64: o.locals[x].is64, fp: o.locals[x].fp, idx: int64(x)})
	}
	return true
}

// condition pops a branch's condition and returns what branches when it is non-zero, and the register
// to release once the branch is emitted.
func (o *onePass) condition() (c cond, is64 bool, r regalloc.RealReg) {
	if o.fused {
		o.fused = false
		if o.fusedReg != regalloc.RealRegInvalid {
			return registerAsRegZeroCond(vreg(o.fusedReg)), o.fusedIs64, o.fusedReg
		}
		return o.fusedCond, true, regalloc.RealRegInvalid
	}
	r = o.read(o.pop())
	return registerAsRegNotZeroCond(vreg(r)), false, r
}

// invert returns the condition that holds when c does not.
func invert(c cond) cond {
	switch c.kind() {
	case condKindCondFlagSet:
		return c.flag().invert().asCond()
	case condKindRegisterZero:
		return registerAsRegNotZeroCond(c.register())
	case condKindRegisterNotZero:
		return registerAsRegZeroCond(c.register())
	}
	panic("BUG: no inverse for a sign-bit condition")
}

// numeric compiles an integer instruction with no immediate.
func (o *onePass) numeric(op wasm.Opcode) bool {
	m := o.m
	switch op {
	case wasm.OpcodeI32Eqz, wasm.OpcodeI64Eqz:
		a := o.pop()
		r := o.read(a)
		if o.branchNext() {
			// The branch tests the operand itself, the other way round.
			o.fused, o.fusedReg, o.fusedIs64 = true, r, op == wasm.OpcodeI64Eqz
			return true
		}
		o.alu(aluOpSubS, xzrVReg, operandNR(vreg(r)), operandNR(xzrVReg), op == wasm.OpcodeI64Eqz)
		o.release(r)
		d := o.temp(false)
		cs := m.allocateInstr()
		cs.asCSet(vreg(d), false, eq)
		o.emit(cs)
		o.pushReg(d, false)
		return true
	case wasm.OpcodeI32Clz, wasm.OpcodeI64Clz, wasm.OpcodeI32Ctz, wasm.OpcodeI64Ctz:
		is64 := op == wasm.OpcodeI64Clz || op == wasm.OpcodeI64Ctz
		r := o.writable(o.pop())
		if op == wasm.OpcodeI32Ctz || op == wasm.OpcodeI64Ctz {
			i := m.allocateInstr()
			i.asBitRR(bitOpRbit, vreg(r), vreg(r), is64)
			o.emit(i)
		}
		i := m.allocateInstr()
		i.asBitRR(bitOpClz, vreg(r), vreg(r), is64)
		o.emit(i)
		o.pushReg(r, is64)
		return true
	case wasm.OpcodeI32Popcnt, wasm.OpcodeI64Popcnt:
		is64 := op == wasm.OpcodeI64Popcnt
		r := o.writable(o.pop())
		if !is64 {
			o.mov32(r)
		}
		// fmov d16, x; cnt v16.16b, v16.16b; uaddlv h16, v16.8b; mov x, v16.d[0]: see lowerPopcnt.
		ins := m.allocateInstr()
		ins.asFpuMovFromInt(v16VReg, operandNR(vreg(r)), true)
		o.emit(ins)
		cnt := m.allocateInstr()
		cnt.asVecMisc(vecOpCnt, v16VReg, operandNR(v16VReg), vecArrangement16B)
		o.emit(cnt)
		add := m.allocateInstr()
		add.asVecLanes(vecOpUaddlv, v16VReg, operandNR(v16VReg), vecArrangement8B)
		o.emit(add)
		mov := m.allocateInstr()
		mov.asMovFromVec(vreg(r), operandNR(v16VReg), vecArrangementD, vecIndex(0), false)
		o.emit(mov)
		o.pushReg(r, is64)
		return true
	case wasm.OpcodeI32WrapI64, wasm.OpcodeI64ExtendI32U:
		r := o.writable(o.pop())
		o.mov32(r)
		o.pushReg(r, op == wasm.OpcodeI64ExtendI32U)
		return true
	case wasm.OpcodeI64ExtendI32S, wasm.OpcodeI32Extend8S, wasm.OpcodeI32Extend16S, wasm.OpcodeI64Extend8S,
		wasm.OpcodeI64Extend16S, wasm.OpcodeI64Extend32S:
		var from byte
		switch op {
		case wasm.OpcodeI32Extend8S, wasm.OpcodeI64Extend8S:
			from = 8
		case wasm.OpcodeI32Extend16S, wasm.OpcodeI64Extend16S:
			from = 16
		default:
			from = 32
		}
		is64 := op != wasm.OpcodeI32Extend8S && op != wasm.OpcodeI32Extend16S
		to := byte(32)
		if is64 {
			to = 64
		}
		r := o.writable(o.pop())
		i := m.allocateInstr()
		i.asExtend(vreg(r), vreg(r), from, to, true)
		o.emit(i)
		o.pushReg(r, is64)
		return true
	}

	is64 := (op >= wasm.OpcodeI64Eqz && op <= wasm.OpcodeI64GeU) || (op >= wasm.OpcodeI64Clz && op <= wasm.OpcodeI64Rotr)
	b, a := o.pop(), o.pop()

	if c, ok := onePassCmp(op); ok {
		ra := o.read(a)
		rm, rb := o.rmOperand(b)
		o.alu(aluOpSubS, xzrVReg, operandNR(vreg(ra)), rm, is64)
		o.release(ra)
		o.release(rb)
		if o.branchNext() {
			o.fused, o.fusedCond, o.fusedReg = true, c.asCond(), regalloc.RealRegInvalid
			return true
		}
		d := o.temp(false)
		cs := m.allocateInstr()
		cs.asCSet(vreg(d), false, c)
		o.emit(cs)
		o.pushReg(d, false)
		return true
	}

	switch op {
	case wasm.OpcodeI32Add, wasm.OpcodeI64Add, wasm.OpcodeI32Sub, wasm.OpcodeI64Sub:
		aop := aluOpAdd
		if op == wasm.OpcodeI32Sub || op == wasm.OpcodeI64Sub {
			aop = aluOpSub
		}
		ra := o.read(a)
		rm, rb := o.rmOperand(b)
		d := o.dest(ra)
		o.alu(aop, vreg(d), operandNR(vreg(ra)), rm, is64)
		o.done(ra, d)
		o.release(rb)
		o.pushReg(d, is64)
	case wasm.OpcodeI32And, wasm.OpcodeI64And, wasm.OpcodeI32Or, wasm.OpcodeI64Or, wasm.OpcodeI32Xor, wasm.OpcodeI64Xor:
		var aop aluOp
		switch op {
		case wasm.OpcodeI32And, wasm.OpcodeI64And:
			aop = aluOpAnd
		case wasm.OpcodeI32Or, wasm.OpcodeI64Or:
			aop = aluOpOrr
		default:
			aop = aluOpEor
		}
		ra := o.read(a)
		d := o.dest(ra)
		if b.kind == opConst && isBitMaskImmediate(o.immOf(b), is64) {
			i := m.allocateInstr()
			i.asALUBitmaskImm(aop, vreg(d), vreg(ra), o.immOf(b), is64)
			o.emit(i)
		} else {
			rb := o.read(b)
			o.alu(aop, vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), is64)
			o.release(rb)
		}
		o.done(ra, d)
		o.pushReg(d, is64)
	case wasm.OpcodeI32Mul, wasm.OpcodeI64Mul:
		ra, rb := o.read(a), o.read(b)
		d := o.dest(ra)
		i := m.allocateInstr()
		i.asALURRRR(aluOpMAdd, vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), xzrVReg, is64)
		o.emit(i)
		o.done(ra, d)
		o.release(rb)
		o.pushReg(d, is64)
	case wasm.OpcodeI32Shl, wasm.OpcodeI64Shl, wasm.OpcodeI32ShrS, wasm.OpcodeI64ShrS, wasm.OpcodeI32ShrU,
		wasm.OpcodeI64ShrU, wasm.OpcodeI32Rotr, wasm.OpcodeI64Rotr, wasm.OpcodeI32Rotl, wasm.OpcodeI64Rotl:
		var aop aluOp
		switch op {
		case wasm.OpcodeI32Shl, wasm.OpcodeI64Shl:
			aop = aluOpLsl
		case wasm.OpcodeI32ShrS, wasm.OpcodeI64ShrS:
			aop = aluOpAsr
		case wasm.OpcodeI32ShrU, wasm.OpcodeI64ShrU:
			aop = aluOpLsr
		default:
			aop = aluOpRotR
		}
		rotl := op == wasm.OpcodeI32Rotl || op == wasm.OpcodeI64Rotl
		ra := o.read(a)
		d := o.dest(ra)
		width := int64(32)
		if is64 {
			width = 64
		}
		if b.kind == opConst && aop != aluOpRotR {
			i := m.allocateInstr()
			i.asALUShift(aop, vreg(d), operandNR(vreg(ra)), operandShiftImm(byte(b.imm&(width-1))), is64)
			o.emit(i)
		} else {
			rb := o.read(b)
			amount := vreg(rb)
			if rotl {
				o.alu(aluOpSub, opScratch, operandNR(xzrVReg), operandNR(vreg(rb)), is64)
				amount = opScratch
			}
			o.alu(aop, vreg(d), operandNR(vreg(ra)), operandNR(amount), is64)
			o.release(rb)
		}
		o.done(ra, d)
		o.pushReg(d, is64)
	case wasm.OpcodeI32DivS, wasm.OpcodeI64DivS, wasm.OpcodeI32DivU, wasm.OpcodeI64DivU,
		wasm.OpcodeI32RemS, wasm.OpcodeI64RemS, wasm.OpcodeI32RemU, wasm.OpcodeI64RemU:
		signed := op == wasm.OpcodeI32DivS || op == wasm.OpcodeI64DivS || op == wasm.OpcodeI32RemS || op == wasm.OpcodeI64RemS
		rem := op == wasm.OpcodeI32RemS || op == wasm.OpcodeI64RemS || op == wasm.OpcodeI32RemU || op == wasm.OpcodeI64RemU
		if b.kind == opConst && !signed && o.immOf(b) != 0 {
			o.udivConst(a, o.immOf(b), is64, rem)
			break
		}
		if d := o.signedImm(b); b.kind == opConst && signed && d != 0 && d != -1 {
			o.sdivConst(a, d, is64, rem)
			break
		}
		ra, rb := o.read(a), o.read(b)
		o.trap(registerAsRegZeroCond(vreg(rb)), nativeapi.ExitCodeIntegerDivisionByZero, is64)
		if signed && !rem {
			// The quotient of the most negative value by -1 overflows: cmn rb, #1; ccmp ra, #1, #0, eq; b.vs.
			o.alu(aluOpAddS, xzrVReg, operandNR(vreg(rb)), operandImm12(1, 0), is64)
			cc := m.allocateInstr()
			cc.asCCmpImm(operandNR(vreg(ra)), 1, eq, 0, is64)
			o.emit(cc)
			o.trap(vs.asCond(), nativeapi.ExitCodeIntegerOverflow, is64)
		}
		dop := aluOpUDiv
		if signed {
			dop = aluOpSDiv
		}
		d := o.temp(false)
		o.alu(dop, vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), is64)
		if rem {
			// d = ra - d*rb
			i := m.allocateInstr()
			i.asALURRRR(aluOpMSub, vreg(d), operandNR(vreg(d)), operandNR(vreg(rb)), vreg(ra), is64)
			o.emit(i)
		}
		o.release(ra)
		o.release(rb)
		o.pushReg(d, is64)
	default:
		return false
	}
	return true
}

// udivConst divides a, unsigned, by d, a constant other than zero, or takes its remainder, with shifts
// and multiplications: a divide instruction takes several times as long. See frontend.lowerDivByConst.
func (o *onePass) udivConst(a opEntry, d uint64, is64, rem bool) {
	ra := o.read(a)
	r := o.temp(false)
	o.udivRegs(r, ra, d, is64, rem)
	o.release(ra)
	o.pushReg(r, is64)
}

// sdivConst divides a, signed, by d, a constant neither zero nor minus one, sign-extended, or takes its
// remainder: see udivConst.
func (o *onePass) sdivConst(a opEntry, d int64, is64, rem bool) {
	width := uint64(32)
	if is64 {
		width = 64
	}
	ad := uint64(d)
	if d < 0 {
		ad = -ad
	}
	if !is64 {
		ad = uint64(uint32(ad))
	}
	ra := o.read(a)
	r := o.temp(false)
	switch {
	case ad == 1 && rem:
		o.mov(vreg(r), xzrVReg)
	case ad == 1 && d < 0:
		o.alu(aluOpSub, vreg(r), operandNR(xzrVReg), operandNR(vreg(ra)), is64)
	case ad == 1:
		o.mov(vreg(r), vreg(ra))
	case ad&(ad-1) == 0:
		// A shift rounds towards minus infinity, so a negative x is biased by |d|-1 first, to round
		// towards zero instead.
		n := uint64(bits.TrailingZeros64(ad))
		o.shift(aluOpAsr, opScratch, vreg(ra), width-1, is64)
		o.shift(aluOpLsr, opScratch, opScratch, width-n, is64)
		o.alu(aluOpAdd, vreg(r), operandNR(vreg(ra)), operandNR(opScratch), is64)
		if rem {
			i := o.m.allocateInstr()
			i.asALUBitmaskImm(aluOpAnd, vreg(r), vreg(r), ad-1, is64)
			o.emit(i)
			o.alu(aluOpSub, vreg(r), operandNR(vreg(r)), operandNR(opScratch), is64)
		} else {
			o.shift(aluOpAsr, vreg(r), vreg(r), n, is64)
			if d < 0 {
				o.alu(aluOpSub, vreg(r), operandNR(xzrVReg), operandNR(vreg(r)), is64)
			}
		}
	case !is64:
		// The high half of x times d's magic number, corrected by x when their signs disagree, shifted,
		// and one more when negative to round towards zero (Warren, "Hacker's Delight", 10-4).
		mg, sh := nativeapi.MagicS32(int32(d))
		ext := o.m.allocateInstr()
		ext.asExtend(vreg(r), vreg(ra), 32, 64, true)
		o.emit(ext)
		o.constant(tmpRegVReg, int64(mg), true)
		o.mul(aluOpMAdd, vreg(r), vreg(r), tmpRegVReg, xzrVReg, true)
		if d > 0 && mg < 0 || d < 0 && mg > 0 {
			o.shift(aluOpAsr, vreg(r), vreg(r), 32, true)
			aop := aluOpAdd
			if d < 0 {
				aop = aluOpSub
			}
			o.alu(aop, vreg(r), operandNR(vreg(r)), operandNR(vreg(ra)), false)
			if sh > 0 {
				o.shift(aluOpAsr, vreg(r), vreg(r), uint64(sh), false)
			}
		} else {
			o.shift(aluOpAsr, vreg(r), vreg(r), 32+uint64(sh), true)
		}
		o.shift(aluOpLsr, opScratch, vreg(r), 31, false)
		o.alu(aluOpAdd, vreg(r), operandNR(vreg(r)), operandNR(opScratch), false)
		if rem {
			o.constant(tmpRegVReg, d, false)
			o.mul(aluOpMSub, vreg(r), vreg(r), tmpRegVReg, vreg(ra), false)
		}
	default:
		// |x| divided by |d|, unsigned, then the signs: a quotient is negative when exactly one of them
		// is, and a remainder takes the dividend's sign.
		sign := o.temp(false)
		o.shift(aluOpAsr, vreg(sign), vreg(ra), 63, true)
		o.alu(aluOpEor, vreg(r), operandNR(vreg(ra)), operandNR(vreg(sign)), true)
		o.alu(aluOpSub, vreg(r), operandNR(vreg(r)), operandNR(vreg(sign)), true)
		q := o.temp(false)
		o.udivRegs(q, r, ad, true, rem)
		if !rem && d < 0 {
			o.alu(aluOpOrn, vreg(sign), operandNR(xzrVReg), operandNR(vreg(sign)), true)
		}
		o.alu(aluOpEor, vreg(r), operandNR(vreg(q)), operandNR(vreg(sign)), true)
		o.alu(aluOpSub, vreg(r), operandNR(vreg(r)), operandNR(vreg(sign)), true)
		o.release(q)
		o.release(sign)
	}
	o.release(ra)
	o.pushReg(r, is64)
}

// udivRegs puts in r the unsigned quotient, or remainder, of x by d, a constant other than zero, using
// opScratch and tmpRegVReg. r is not x.
func (o *onePass) udivRegs(r, x regalloc.RealReg, d uint64, is64, rem bool) {
	switch {
	case d == 1 && rem:
		o.mov(vreg(r), xzrVReg)
	case d == 1:
		o.mov(vreg(r), vreg(x))
	case d&(d-1) == 0 && rem:
		i := o.m.allocateInstr()
		i.asALUBitmaskImm(aluOpAnd, vreg(r), vreg(x), d-1, is64)
		o.emit(i)
	case d&(d-1) == 0:
		o.shift(aluOpLsr, vreg(r), vreg(x), uint64(bits.TrailingZeros64(d)), is64)
	case !is64:
		// For a 32-bit x and M = ⌈2^64/d⌉, x/d is the high half of x·M, and x mod d the high half of the
		// low half times d (Lemire, Kaser and Kurz, "Faster Remainder by Direct Computation", 2019).
		mv := o.m.allocateInstr()
		mv.asMove32(vreg(r), vreg(x))
		o.emit(mv)
		o.constant(tmpRegVReg, int64(^uint64(0)/d+1), true)
		if rem {
			o.mul(aluOpMAdd, vreg(r), vreg(r), tmpRegVReg, xzrVReg, true)
			o.constant(tmpRegVReg, int64(d), true)
		}
		o.mul(aluOpUMulH, vreg(r), vreg(r), tmpRegVReg, xzrVReg, true)
	case d > 1<<63:
		// The quotient is one when x reaches d and zero otherwise.
		o.constant(tmpRegVReg, int64(d), true)
		o.alu(aluOpSubS, opScratch, operandNR(vreg(x)), operandNR(tmpRegVReg), true)
		cs := o.m.allocateInstr()
		if rem {
			cs.asCSel(vreg(r), operandNR(opScratch), operandNR(vreg(x)), hs, true)
		} else {
			cs.asCSet(vreg(r), false, hs)
		}
		o.emit(cs)
	default:
		// Granlund and Montgomery's round-up method: with s = ⌈log2 d⌉ and m = ⌊2^(64+s)/d⌋ - 2^64 + 1,
		// t = mulhi(m, x) and the quotient is (t + (x-t)/2) >> (s-1).
		sh := uint64(bits.Len64(d - 1))
		quo, _ := bits.Div64(1<<sh-d, 0, d)
		o.constant(tmpRegVReg, int64(quo+1), true)
		o.mul(aluOpUMulH, vreg(r), vreg(x), tmpRegVReg, xzrVReg, true)
		o.alu(aluOpSub, opScratch, operandNR(vreg(x)), operandNR(vreg(r)), true)
		o.shift(aluOpLsr, opScratch, opScratch, 1, true)
		o.alu(aluOpAdd, vreg(r), operandNR(vreg(r)), operandNR(opScratch), true)
		o.shift(aluOpLsr, vreg(r), vreg(r), sh-1, true)
		if rem {
			o.constant(tmpRegVReg, int64(d), true)
			o.mul(aluOpMSub, vreg(r), vreg(r), tmpRegVReg, vreg(x), true)
		}
	}
}

// mul emits rd = ra + rn*rm, or ra - rn*rm, or the high half of rn*rm, by aop.
func (o *onePass) mul(aop aluOp, rd, rn, rm, ra regalloc.VReg, is64 bool) {
	i := o.m.allocateInstr()
	i.asALURRRR(aop, rd, operandNR(rn), operandNR(rm), ra, is64)
	o.emit(i)
}

// shift emits rd = rn shifted by n, by aop.
func (o *onePass) shift(aop aluOp, rd, rn regalloc.VReg, n uint64, is64 bool) {
	i := o.m.allocateInstr()
	i.asALUShift(aop, rd, operandNR(rn), operandShiftImm(byte(n)), is64)
	o.emit(i)
}

// signedImm is a constant entry's value, an i32's sign-extended.
func (o *onePass) signedImm(e opEntry) int64 {
	if e.is64 {
		return e.imm
	}
	return int64(int32(e.imm))
}

// immOf is a constant entry's value, an i32's zero-extended.
func (o *onePass) immOf(e opEntry) uint64 {
	if e.is64 {
		return uint64(e.imm)
	}
	return uint64(uint32(e.imm))
}

// rmOperand returns e as an add/sub/compare's second operand: an immediate where it fits, and the register
// to release after, or RealRegInvalid.
func (o *onePass) rmOperand(e opEntry) (operand, regalloc.RealReg) {
	if e.kind == opConst {
		if op, ok := asImm12Operand(o.immOf(e)); ok {
			return op, regalloc.RealRegInvalid
		}
	}
	r := o.read(e)
	return operandNR(vreg(r)), r
}

// dest returns where an instruction reading ra puts its result: ra itself when the entry owned it.
func (o *onePass) dest(ra regalloc.RealReg) regalloc.RealReg {
	if isTemp(ra) {
		return ra
	}
	return o.temp(isFloat(ra))
}

// done releases ra once the instruction reading it has written d, unless d is ra.
func (o *onePass) done(ra, d regalloc.RealReg) {
	if ra != d {
		o.release(ra)
	}
}

// onePassCmp returns the condition a comparison op tests for, after cmp a, b.
func onePassCmp(op wasm.Opcode) (condFlag, bool) {
	switch op {
	case wasm.OpcodeI32Eq, wasm.OpcodeI64Eq:
		return eq, true
	case wasm.OpcodeI32Ne, wasm.OpcodeI64Ne:
		return ne, true
	case wasm.OpcodeI32LtS, wasm.OpcodeI64LtS:
		return lt, true
	case wasm.OpcodeI32LtU, wasm.OpcodeI64LtU:
		return lo, true
	case wasm.OpcodeI32GtS, wasm.OpcodeI64GtS:
		return gt, true
	case wasm.OpcodeI32GtU, wasm.OpcodeI64GtU:
		return hi, true
	case wasm.OpcodeI32LeS, wasm.OpcodeI64LeS:
		return le, true
	case wasm.OpcodeI32LeU, wasm.OpcodeI64LeU:
		return ls, true
	case wasm.OpcodeI32GeS, wasm.OpcodeI64GeS:
		return ge, true
	case wasm.OpcodeI32GeU, wasm.OpcodeI64GeU:
		return hs, true
	}
	return 0, false
}

// finish hands the instructions to what finishes every function: the frame, the prologue and epilogue,
// the trap islands and the constant pool.
func (o *onePass) finish() {
	m := o.m
	pos := m.labelPositionPool.GetOrAllocate(0)
	pos.begin, pos.end = o.root, o.tail
	m.orderedSSABlockLabelPos = append(m.orderedSSABlockLabelPos[:0], pos)
	m.rootInstr = o.root
	m.spillSlotSize = (o.slots*8 + 15) &^ 15
	m.clobberedRegs = m.clobberedRegs[:0]
	for _, r := range onePassCalleeSavedLocals {
		if o.calleeSaved.has(r) {
			m.clobberedRegs = append(m.clobberedRegs, vreg(r))
		}
	}
	for _, r := range onePassFloatLocals {
		if o.calleeSaved.has(r) {
			m.clobberedRegs = append(m.clobberedRegs, vreg(r))
		}
	}
	m.ctxPinned = true
	m.regAllocStarted = true
	m.setupPrologue()
	m.postRegAlloc()
	o.tierRedirect()
	m.emitTrapIslands()
	m.emitFpConstPool()
}

// tierSlot loads the address of the function's tier slot, and returns the register and the offset that
// reach byte field of it: see nativeapi.ModuleContextOffsetData.TierTable.
func (o *onePass) tierSlot(field int64) (regalloc.VReg, int64) {
	o.load(opScratch, moduleCtxArgVReg, o.offsets.TierTable.I64(), 64)
	off := int64(o.localIndex)*32 + field
	if off > 4095*8 {
		o.constant(tmpRegVReg, off, true)
		o.alu(aluOpAdd, opScratch, operandNR(opScratch), operandNR(tmpRegVReg), true)
		off = 0
	}
	return opScratch, off
}

// tierCount counts the function's budget down by one, at its entry and at each loop header, and asks
// for the optimizer once it runs out: it names the function in the execution context and yields, the
// way a preemption check does. At the header of loop, the loop-th to start, counted from zero, it also
// names the loop, and moves to the loop's OSR entry once there is one: see osrStub. loop is -1 at the
// entry, and at a loop that cannot move.
func (o *onePass) tierCount(loop int) {
	base, off := o.tierSlot(8)
	o.load(tmpRegVReg, base, off, 64)
	o.alu(aluOpSub, tmpRegVReg, operandNR(tmpRegVReg), operandImm12(1, 0), true)
	o.store(tmpRegVReg, base, off, 64)
	skip := o.newLabel()
	o.condBr(registerAsSignBitCond(tmpRegVReg, false), skip, true)
	o.constant(tmpRegVReg, int64(o.localIndex)+1, true)
	o.store(tmpRegVReg, execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpRequest.I64(), 64)
	o.store(moduleCtxArgVReg, execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpModuleContextPtr.I64(), 64)
	if loop >= 0 {
		o.constant(tmpRegVReg, int64(loop)+1, true)
		o.store(tmpRegVReg, execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpLoop.I64(), 64)
	}
	y := o.m.allocateInstr()
	y.asYield(execCtxArgVReg)
	o.emit(y)
	if loop >= 0 {
		// The slot's OSR entry, if any, is a pointer to its address and its loop, which change together.
		base, off := o.tierSlot(16)
		o.load(tmpRegVReg, base, off, 64)
		o.condBr(registerAsRegZeroCond(tmpRegVReg), skip, true)
		o.load(opScratch, tmpRegVReg, 8, 64)
		o.constant(opLimit, int64(loop)+1, true)
		o.alu(aluOpSubS, xzrVReg, operandNR(opScratch), operandNR(opLimit), true)
		o.condBr(ne.asCond(), skip, true)
		stub := o.newLabel()
		o.osrStubs = append(o.osrStubs, stub)
		o.br(stub)
	}
	o.place(skip)
}

// osrStub moves the function, at the header of a loop, to the loop's OSR entry, whose record tmpRegVReg
// holds: it leaves every local in the execution context's OSR buffer, for the entry to read, and goes
// there in place of this function, as a tail call, so that the entry returns to this function's caller.
func (o *onePass) osrStub(l label) {
	o.place(l)
	o.load(opScratch, execCtxArgVReg, nativeapi.ExecutionContextOffsetOSRBuffer.I64(), 64)
	for i := range o.locals {
		loc := &o.locals[i]
		src := vreg(loc.reg)
		if loc.reg == regalloc.RealRegInvalid {
			o.load(opLimit, spVReg, slotOffset(loc.slot), 64)
			src = opLimit
		}
		o.store(src, opScratch, int64(8*i), 64)
	}
	o.load(opScratch, tmpRegVReg, 0, 64)
	j := o.m.allocateInstr()
	j.asTailCallIndirect(opScratch, nil)
	o.emit(j)
	// postRegAlloc puts the epilogue ahead of the tail call, and drops what follows it up to a ret; the nop
	// after it stays, as the end of the function's code.
	r := o.m.allocateInstr()
	r.asRet()
	o.emit(r)
	o.emit(o.m.allocateNop())
}

// tierRedirect puts ahead of the prologue a jump to the function's optimized code, once its tier slot
// has one. Only the scratch registers change on the way, so the optimized code is entered exactly as
// this one would have been.
func (o *onePass) tierRedirect() {
	m := o.m
	root := m.rootInstr
	first := root.next
	o.tail = root
	base, off := o.tierSlot(0)
	o.load(tmpRegVReg, base, off, 64)
	cont := o.newLabel()
	o.condBr(registerAsRegZeroCond(tmpRegVReg), cont, true)
	j := m.allocateInstr()
	j.asTailCallIndirect(tmpRegVReg, nil)
	o.emit(j)
	o.place(cont)
	linkInstr(o.tail, first)
}

// float compiles a float instruction: arithmetic, a comparison or a conversion.
func (o *onePass) float(op wasm.Opcode) {
	m := o.m
	switch {
	case op >= wasm.OpcodeF32Eq && op <= wasm.OpcodeF64Ge:
		is64 := op >= wasm.OpcodeF64Eq
		b, a := o.pop(), o.pop()
		ra, rb := o.read(a), o.read(b)
		c := m.allocateInstr()
		c.asFpuCmp(operandNR(vreg(ra)), operandNR(vreg(rb)), is64)
		o.emit(c)
		o.release(ra)
		o.release(rb)
		// What the integer compare flags mean for an unordered pair, NaN: see condFlagFromSSAFloatCmpCond.
		cf := [...]condFlag{eq, ne, mi, gt, ls, ge}[(op-wasm.OpcodeF32Eq)%6]
		if o.branchNext() {
			o.fused, o.fusedCond, o.fusedReg = true, cf.asCond(), regalloc.RealRegInvalid
			return
		}
		d := o.temp(false)
		cs := m.allocateInstr()
		cs.asCSet(vreg(d), false, cf)
		o.emit(cs)
		o.pushReg(d, false)
	case op >= wasm.OpcodeF32Abs && op <= wasm.OpcodeF64Copysign:
		is64 := op >= wasm.OpcodeF64Abs
		k := op - wasm.OpcodeF32Abs
		if is64 {
			k = op - wasm.OpcodeF64Abs
		}
		switch k {
		case 0, 1, 2, 3, 4, 5, 6: // abs, neg, ceil, floor, trunc, nearest, sqrt
			uop := [...]fpuUniOp{fpuUniOpAbs, fpuUniOpNeg, fpuUniOpRoundPlus, fpuUniOpRoundMinus, fpuUniOpRoundZero, fpuUniOpRoundNearest, fpuUniOpSqrt}[k]
			r := o.writable(o.pop())
			i := m.allocateInstr()
			i.asFpuRR(uop, vreg(r), operandNR(vreg(r)), is64)
			o.emit(i)
			o.pushReg(r, is64)
		case 13: // copysign: the sign bit from b, the rest from a. See lowerFcopysignImpl.
			b, a := o.pop(), o.pop()
			ra := o.writable(a)
			rb := o.read(b)
			if is64 {
				o.constant(opScratch, math.MinInt64, true)
			} else {
				o.constant(opScratch, math.MinInt32, false)
			}
			mask := m.allocateInstr()
			mask.asFpuMovFromInt(opFScratch, operandNR(opScratch), is64)
			o.emit(mask)
			vbit := m.allocateInstr()
			vbit.asVecRRRRewrite(vecOpBit, vreg(ra), operandNR(vreg(rb)), operandNR(opFScratch), vecArrangement8B)
			o.emit(vbit)
			o.release(rb)
			o.pushReg(ra, is64)
		default: // add, sub, mul, div, min, max
			bop := [...]fpuBinOp{fpuBinOpAdd, fpuBinOpSub, fpuBinOpMul, fpuBinOpDiv, fpuBinOpMin, fpuBinOpMax}[k-7]
			b, a := o.pop(), o.pop()
			ra, rb := o.read(a), o.read(b)
			d := o.dest(ra)
			i := m.allocateInstr()
			i.asFpuRRR(bop, vreg(d), operandNR(vreg(ra)), operandNR(vreg(rb)), is64)
			o.emit(i)
			o.done(ra, d)
			o.release(rb)
			o.pushReg(d, is64)
		}
	case op >= wasm.OpcodeI32TruncF32S && op <= wasm.OpcodeI64TruncF64U:
		dst64 := op >= wasm.OpcodeI64TruncF32S
		k := op - wasm.OpcodeI32TruncF32S
		if dst64 {
			k = op - wasm.OpcodeI64TruncF32S
		}
		signed, src64 := k%2 == 0, k >= 2
		o.truncate(signed, src64, dst64, false)
	case op >= wasm.OpcodeF32ConvertI32S && op <= wasm.OpcodeF64PromoteF32:
		switch op {
		case wasm.OpcodeF32DemoteF64, wasm.OpcodeF64PromoteF32:
			r := o.writable(o.pop())
			uop := fpuUniOpCvt64To32
			if op == wasm.OpcodeF64PromoteF32 {
				uop = fpuUniOpCvt32To64
			}
			i := m.allocateInstr()
			i.asFpuRR(uop, vreg(r), operandNR(vreg(r)), op == wasm.OpcodeF64PromoteF32)
			o.emit(i)
			o.pushReg(r, op == wasm.OpcodeF64PromoteF32)
		default:
			dst64 := op >= wasm.OpcodeF64ConvertI32S
			k := op - wasm.OpcodeF32ConvertI32S
			if dst64 {
				k = op - wasm.OpcodeF64ConvertI32S
			}
			signed, src64 := k%2 == 0, k >= 2
			a := o.pop()
			r := o.read(a)
			d := o.temp(true)
			i := m.allocateInstr()
			i.asIntToFpu(vreg(d), operandNR(vreg(r)), signed, src64, dst64)
			o.emit(i)
			o.release(r)
			o.pushReg(d, dst64)
		}
	default: // reinterpret: see lowerBitcast.
		a := o.pop()
		r := o.read(a)
		var d regalloc.RealReg
		i := m.allocateInstr()
		switch op {
		case wasm.OpcodeI32ReinterpretF32, wasm.OpcodeI64ReinterpretF64:
			d = o.temp(false)
			arr := vecArrangementS
			if op == wasm.OpcodeI64ReinterpretF64 {
				arr = vecArrangementD
			}
			i.asMovFromVec(vreg(d), operandNR(vreg(r)), arr, vecIndex(0), false)
		default:
			d = o.temp(true)
			i.asFpuMovFromInt(vreg(d), operandNR(vreg(r)), op == wasm.OpcodeF64ReinterpretI64)
		}
		o.emit(i)
		o.release(r)
		o.pushReg(d, op == wasm.OpcodeI64ReinterpretF64 || op == wasm.OpcodeF64ReinterpretI64)
	}
}

// truncSat compiles a saturating float-to-integer truncation, the 0xfc prefix's first eight.
func (o *onePass) truncSat(sub uint32) {
	signed, src64, dst64 := sub%2 == 0, sub%4 >= 2, sub >= 4
	o.truncate(signed, src64, dst64, true)
}

// truncate converts the float on top of the stack to an integer: one that traps for a NaN or a value the
// integer cannot hold, as lowerFpuToInt does, or a saturating one, which is what fcvtz does by itself.
func (o *onePass) truncate(signed, src64, dst64, saturating bool) {
	m := o.m
	a := o.pop()
	r := o.read(a)
	if !saturating {
		cmp := func(y regalloc.VReg) {
			c := m.allocateInstr()
			c.asFpuCmp(operandNR(vreg(r)), operandNR(y), src64)
			o.emit(c)
		}
		cmp(vreg(r))
		o.trap(vs.asCond(), nativeapi.ExitCodeInvalidConversionToInteger, false)
		lo, loInclusive, hi := fpuToIntBounds(signed, src64, dst64)
		for _, b := range [2]struct {
			v    float64
			cond condFlag
		}{{lo, gt}, {hi, lt}} {
			if b.cond == gt && loInclusive {
				b.cond = ge
			}
			if src64 {
				o.constant(opFScratch, int64(math.Float64bits(b.v)), true)
			} else {
				o.constant(opFScratch, int64(math.Float32bits(float32(b.v))), false)
			}
			cmp(opFScratch)
			o.trap(b.cond.invert().asCond(), nativeapi.ExitCodeIntegerOverflow, false)
		}
	}
	d := o.temp(false)
	i := m.allocateInstr()
	i.asFpuToInt(vreg(d), operandNR(vreg(r)), signed, src64, dst64)
	o.emit(i)
	o.release(r)
	o.pushReg(d, dst64)
}
