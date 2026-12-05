package amd64

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/backend/onepass"
	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/wasm"
)

// Compile compiles a local function straight from its wasm body to machine code, with no SSA, no
// lowering pass and no register allocation: one walk over the body emits instructions on real registers,
// which the usual prologue, epilogue, trap islands and encoder then finish. It returns false, having
// emitted nothing the caller keeps, for a function using anything it does not handle; the optimizing
// compiler takes that one.
//
// The model is arm64's (see its Compile): operand stack entries stay symbolic until an instruction needs
// them in a register, locals live in registers or frame slots, the stack is spilled at every block, loop
// and if, and a block's result travels in opJoin. What x86 adds: most instructions overwrite their first
// operand and set the flags, division takes rdx:rax, and a variable shift takes its count in cl.
func (m *machine) Compile(ctx context.Context, mod *wasm.Module, localIndex wasm.Index, offsets *nativeapi.ModuleContextOffsetData) bool {
	o := &m.onePass
	o.reset(m, mod, localIndex, offsets)
	if !o.Run(mod, localIndex, o.typ, o.localTypes, o.regsOnly, cheapConst) {
		return false
	}
	typeIndex := mod.FunctionSection[localIndex]
	m.currentABI = m.c.GetFunctionABI(onePassSignature(o.typ, ssa.SignatureID(typeIndex)))
	m.nextLabel = 1 // label 0 is the function's one label position: see finish.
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

// Declined implements backend.FastCompiler.
func (m *machine) Declined() string { return m.onePass.Declined }

type (
	onePass struct {
		// Scan is the body, and what the walk over it ahead of compiling it found.
		onepass.Scan

		m       *machine
		mod     *wasm.Module
		offsets *nativeapi.ModuleContextOffsetData
		typ     *wasm.FunctionType
		// localIndex is the function's index among the module's own.
		localIndex wasm.Index
		// localTypes is every local's type, the params first.
		localTypes []wasm.ValueType

		// sourceInfo is whether the module has debug information, for which every instruction's code is
		// mapped back to it; src is the instruction being compiled.
		sourceInfo bool
		src        ssa.SourceOffset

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
		// memValid is whether opMemBase holds the memory's base here: a call may grow the memory, which
		// moves it.
		memValid bool
		// memLenSlot is the frame slot an imported memory's length is copied to with its base, for the
		// bounds checks to compare against as they do a memory's own in the module context.
		memLenSlot int64
		// loops counts the loops started so far, to index LoopCalls.
		loops int
		// fused is set when the comparison just compiled left its outcome in the flags, as fusedCond, for
		// the br_if, if or select right after it.
		fused     bool
		fusedCond cond
		// deadDepth counts the blocks opened while unreachable, whose ends close nothing that was compiled.
		deadDepth int
		order     []int
		moves     []opMove
		// osrStubs is the labels of the moves to OSR entries, emitted after the function's code: see
		// osrStub.
		osrStubs []label
		// goCall is set while compiling a call of Go's memmove: see callTakes.
		goCall bool
		// checked is the locals an access found in bounds since the last label, each with the most it
		// reached: memory only grows, so an access as far through the same local needs no check until the
		// local changes, or another way in joins.
		checked []checkedAddr
		// hoisted is the constants of LoopConsts the loops being compiled made once ahead of themselves, in
		// a spare register: one no local has.
		hoisted []hoistedConst
		spare   regBits
		regBuf  []regalloc.VReg
	}

	checkedAddr struct {
		local int64
		ceil  uint64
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
		// branch to it may find opMemBase stale; memAtIf is memValid where an if branched to its else.
		reached, memStale, memAtIf bool
		// hoisted is how many constants were hoisted before this loop's own.
		hoisted int
	}

	// opMove is a call argument on its way into its register.
	opMove struct {
		dst regalloc.RealReg
		e   opEntry
	}

	// regBits is a set of registers.
	regBits uint64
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
	// onePassTemps hold stack entries, in the order they are taken. rdx, which the ABI has callees keep,
	// is one because division takes it, and last: a function that uses it saves it.
	onePassTemps = []regalloc.RealReg{rcx, r9, r10, rdx}
	// onePassLocals are the registers locals take, all of which a call takes: a function that calls
	// keeps its locals in their slots around it. r12, which calls keep, is the memory's base in a function
	// that uses its memory, and else a local's.
	onePassLocals = []regalloc.RealReg{rbx, rsi, rdi, r8}
	// onePassFTemps and onePassFloatLocals are the same for floats. A float local takes a register calls
	// keep, saved once in the prologue.
	onePassFTemps      = []regalloc.RealReg{xmm1, xmm2, xmm3, xmm4, xmm5, xmm6}
	onePassFloatLocals = []regalloc.RealReg{xmm8, xmm9, xmm10, xmm11, xmm12, xmm13, xmm14}

	opMemBase = r12VReg
	// opScratch is for whatever lasts no longer than one instruction's lowering.
	opScratch = r11VReg
	// opJoin and opFJoin are where a value crosses a branch to the block that takes it; between branches
	// they are scratch too.
	opJoin, opFJoin = rax, xmm0
)

func (b regBits) has(r regalloc.RealReg) bool { return b&(1<<r) != 0 }

func (b regBits) add(r regalloc.RealReg) regBits { return b | 1<<r }

func (b regBits) remove(r regalloc.RealReg) regBits { return b &^ (1 << r) }

func isFloat(r regalloc.RealReg) bool { return r >= xmm0 && r <= xmm15 }

// join is where a value of the given kind crosses a branch.
func join(fp bool) regalloc.RealReg {
	if fp {
		return opFJoin
	}
	return opJoin
}

func vreg(r regalloc.RealReg) regalloc.VReg { return regInfo.RealRegToVReg[r] }

func (o *onePass) reset(m *machine, mod *wasm.Module, localIndex wasm.Index, offsets *nativeapi.ModuleContextOffsetData) {
	o.m, o.mod, o.offsets = m, mod, offsets
	o.typ, o.localIndex = &mod.TypeSection[mod.FunctionSection[localIndex]], localIndex
	code := &mod.CodeSection[localIndex]
	o.localTypes = append(append(o.localTypes[:0], o.typ.Params...), code.LocalTypes...)
	o.sourceInfo, o.src = mod.DWARFLines != nil, ssa.SourceOffsetUnknown
	o.locals, o.stack, o.ctrl, o.osrStubs, o.checked = o.locals[:0], o.stack[:0], o.ctrl[:0], o.osrStubs[:0], o.checked[:0]
	o.hoisted = o.hoisted[:0]
	o.slots, o.calleeSaved = 0, 0
	o.root, o.tail = nil, nil
	o.unreachable, o.deadDepth, o.loops, o.fused = false, 0, 0, false
}

func (o *onePass) decline(why string, args ...any) bool {
	o.Declined = fmt.Sprintf(why, args...)
	return false
}

// regsOnly is whether every result of a function of type ft is in a register: params may be on the stack.
func (o *onePass) regsOnly(ft *wasm.FunctionType, typeIndex wasm.Index) bool {
	abi := o.m.c.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(typeIndex)))
	return abi.RetStackSize == 0
}

// cheapConst is whether an instruction can take integer constant v as its immediate.
func cheapConst(v int64, is64 bool) bool {
	return !is64 || v == int64(int32(v))
}

// emit appends i to the function's instructions.
func (o *onePass) emit(i *instruction) {
	o.tail = linkInstr(o.tail, i)
}

func (o *onePass) newLabel() label {
	l := o.m.nextLabel
	o.m.nextLabel++
	return l
}

// place puts label l at the current end of the function.
func (o *onePass) place(l label) {
	nop := o.m.allocateInstr().asNop0WithLabel(l)
	pos := o.m.labelPositionPool.GetOrAllocate(int(l))
	pos.begin, pos.end = nop, nop
	o.emit(nop)
	o.checked = o.checked[:0]
}

func (o *onePass) jmp(l label) {
	o.emit(o.m.allocateInstr().asJmp(newOperandLabel(l)))
}

func (o *onePass) jmpIf(c cond, l label) {
	o.emit(o.m.allocateInstr().asJmpIf(c, newOperandLabel(l)))
}

func (o *onePass) newSlot() int64 {
	o.slots++
	return o.slots - 1
}

// slot addresses frame slot k.
func (o *onePass) slot(k int64) *amode {
	return o.m.newAmodeImmReg(uint32(8*k), rspVReg)
}

// mem addresses base+off.
func (o *onePass) mem(base regalloc.VReg, off int64) *amode {
	return o.m.newAmodeImmReg(uint32(off), base)
}

// load emits a load of size bits from a into dst, an integer register, zero-extended, or a float one.
func (o *onePass) load(dst regalloc.VReg, a *amode, bits byte) {
	i := o.m.allocateInstr()
	switch {
	case dst.RegType() == regalloc.RegTypeFloat && bits == 32:
		i.asXmmUnaryRmR(sseOpcodeMovss, newOperandMem(a), dst)
	case dst.RegType() == regalloc.RegTypeFloat:
		i.asXmmUnaryRmR(sseOpcodeMovsd, newOperandMem(a), dst)
	case bits == 64:
		i.asMov64MR(newOperandMem(a), dst)
	default:
		i.asMovzxRmR(extModeLQ, newOperandMem(a), dst)
	}
	o.emit(i)
}

// store emits a store of the low size bits of src at a.
func (o *onePass) store(src regalloc.VReg, a *amode, bits byte) {
	i := o.m.allocateInstr()
	switch {
	case src.RegType() == regalloc.RegTypeFloat && bits == 32:
		i.asXmmMovRM(sseOpcodeMovss, src, newOperandMem(a))
	case src.RegType() == regalloc.RegTypeFloat:
		i.asXmmMovRM(sseOpcodeMovsd, src, newOperandMem(a))
	default:
		i.asMovRM(src, newOperandMem(a), bits/8)
	}
	o.emit(i)
}

func (o *onePass) mov(dst, src regalloc.VReg) {
	if dst == src {
		return
	}
	i := o.m.allocateInstr()
	switch {
	case dst.RegType() == regalloc.RegTypeFloat && src.RegType() == regalloc.RegTypeFloat:
		i.asXmmUnaryRmR(sseOpcodeMovapd, newOperandReg(src), dst)
	case dst.RegType() == regalloc.RegTypeFloat:
		i.asGprToXmm(sseOpcodeMovq, newOperandReg(src), dst, true)
	default:
		i.asMovRR(src, dst, true)
	}
	o.emit(i)
}

// zext clears the upper half of r, as a movzx, which postRegAlloc keeps where a move to itself goes.
func (o *onePass) zext(r regalloc.RealReg) {
	o.emit(o.m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(r)), vreg(r)))
}

// constant puts c in dst, a float's bits for a float register. It leaves the flags as they are. A float's
// bits go through rax, which no argument is in and nothing outlives an instruction in: opScratch may be
// holding a call's last integer argument, or a br_table's index.
func (o *onePass) constant(dst regalloc.VReg, c int64, is64 bool) {
	if dst.RegType() == regalloc.RegTypeFloat {
		if c == 0 {
			o.emit(o.m.allocateInstr().asXmmRmR(sseOpcodeXorps, newOperandReg(dst), dst))
			return
		}
		o.emit(o.m.allocateInstr().asImm(raxVReg, uint64(c), is64))
		op := sseOpcodeMovd
		if is64 {
			op = sseOpcodeMovq
		}
		o.emit(o.m.allocateInstr().asGprToXmm(op, newOperandReg(raxVReg), dst, is64))
		return
	}
	if !is64 {
		c = int64(uint32(c))
	}
	o.emit(o.m.allocateInstr().asImm(dst, uint64(c), is64 && c != int64(uint32(c))))
}

func isTemp(r regalloc.RealReg) bool {
	return slices.Contains(onePassTemps, r) || slices.Contains(onePassFTemps, r)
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
			o.take(r)
			return r
		}
	}
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg && e.fp == fp {
			r := e.reg
			o.spillEntry(e)
			o.take(r)
			return r
		}
	}
	panic("BUG: one-pass compiler ran out of temporaries")
}

// take marks temporary r in use: rdx, which callees keep, gets saved in the prologue.
func (o *onePass) take(r regalloc.RealReg) {
	o.free = o.free.remove(r)
	if r == rdx {
		o.calleeSaved = o.calleeSaved.add(rdx)
	}
}

// claim takes temporary r for an instruction that needs it, moving the stack entry in it, if any, to
// another.
func (o *onePass) claim(r regalloc.RealReg) {
	if !o.free.has(r) {
		for k := range o.stack {
			if e := &o.stack[k]; e.kind == opReg && e.reg == r {
				t := o.temp(e.fp)
				o.mov(vreg(t), vreg(r))
				e.reg = t
			}
		}
	}
	o.take(r)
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
	o.store(vreg(r), o.slot(k), 64)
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

// read returns a register holding e's value, which may be one the caller must not write (a local's): the
// caller releases it when done.
func (o *onePass) read(e opEntry) regalloc.RealReg {
	switch e.kind {
	case opReg:
		return e.reg
	case opLocalRef:
		if l := &o.locals[e.idx]; l.reg != regalloc.RealRegInvalid {
			return l.reg
		}
		r := o.temp(e.fp)
		o.load(vreg(r), o.slot(o.locals[e.idx].slot), 64)
		return r
	case opSlot:
		r := o.temp(e.fp)
		o.load(vreg(r), o.slot(e.idx), 64)
		return r
	default:
		if r := o.hoistedReg(e); r != regalloc.RealRegInvalid {
			return r
		}
		r := o.temp(e.fp)
		o.constant(vreg(r), e.imm, e.is64)
		return r
	}
}

// operand returns e as an instruction's source operand: an immediate where one fits, a frame slot, or a
// register, and the register to release after, or RealRegInvalid.
func (o *onePass) operand(e opEntry) (operand, regalloc.RealReg) {
	switch e.kind {
	case opConst:
		if !e.fp && cheapConst(e.imm, e.is64) {
			return newOperandImm32(uint32(e.imm)), regalloc.RealRegInvalid
		}
		if r := o.hoistedReg(e); r != regalloc.RealRegInvalid {
			return newOperandReg(vreg(r)), regalloc.RealRegInvalid
		}
	case opSlot:
		return newOperandMem(o.slot(e.idx)), regalloc.RealRegInvalid
	case opLocalRef:
		if l := &o.locals[e.idx]; l.reg == regalloc.RealRegInvalid {
			return newOperandMem(o.slot(l.slot)), regalloc.RealRegInvalid
		}
	}
	r := o.read(e)
	return newOperandReg(vreg(r)), r
}

// regOrMem is operand for an instruction that takes no immediate.
func (o *onePass) regOrMem(e opEntry) (operand, regalloc.RealReg) {
	if rm, r := o.operand(e); rm.kind != operandKindImm32 {
		return rm, r
	}
	r := o.read(e)
	return newOperandReg(vreg(r)), r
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
		o.load(dst, o.slot(e.idx), 64)
	case opLocalRef:
		if l := &o.locals[e.idx]; l.reg == regalloc.RealRegInvalid {
			o.load(dst, o.slot(l.slot), 64)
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
	regs := onePassLocals
	if !o.UsesMemory {
		regs = append(regs[:len(regs):len(regs)], r12)
	}
	order := o.order[:0]
	for i := range o.localTypes {
		order = append(order, i)
	}
	o.order = order
	// A stable sort by weight, heaviest first, so that the result depends on nothing but the body.
	for i := 1; i < len(order); i++ {
		for k := i; k > 0 && o.Weights[order[k]] > o.Weights[order[k-1]]; k-- {
			order[k], order[k-1] = order[k-1], order[k]
		}
	}
	for _, t := range o.localTypes {
		is64, fp := onepass.KindOf(t)
		o.locals = append(o.locals, opLocal{is64: is64, fp: fp, reg: regalloc.RealRegInvalid, slot: o.newSlot()})
	}
	ints, floats := 0, 0
	for _, i := range order {
		l := &o.locals[i]
		if o.Weights[i] == 0 {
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
		if l.reg == r12 || l.fp {
			o.calleeSaved = o.calleeSaved.add(l.reg)
		}
	}
	o.spare = 0
	for _, r := range regs {
		o.spare = o.spare.add(r)
	}
	for i := range o.locals {
		if r := o.locals[i].reg; r != regalloc.RealRegInvalid && !o.locals[i].fp {
			o.spare = o.spare.remove(r)
		}
	}
	// Params come where the ABI puts them (the context pointers take the first two places), which may be
	// other params' homes: those in slots go first, then the moves into registers, as a call's arguments.
	abi := o.m.currentABI
	o.moves = o.moves[:0]
	for i := range o.typ.Params {
		arg := &abi.Args[2+i]
		l := &o.locals[i]
		switch {
		case arg.Kind == backend.ABIArgKindStack:
		case l.reg == regalloc.RealRegInvalid:
			o.store(arg.Reg, o.slot(l.slot), 64)
		default:
			o.moves = append(o.moves, opMove{dst: l.reg, e: opEntry{kind: opReg, is64: l.is64, fp: l.fp, reg: arg.Reg.RealReg()}})
		}
	}
	o.argMoves()
	// The params on the stack, above the return address and the caller's rbp (see LowerParams), go to
	// their homes after the moves, which they may be the sources of.
	for i := range o.typ.Params {
		arg := &abi.Args[2+i]
		if arg.Kind != backend.ABIArgKindStack {
			continue
		}
		// An i32 is zero-extended: a caller may have stored only its four bytes.
		a, bits := o.m.newAmodeImmRBPReg(uint32(arg.Offset+16)), arg.Type.Bits()
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid {
			o.load(vreg(l.reg), a, bits)
		} else {
			o.load(opScratch, a, bits)
			o.store(opScratch, o.slot(l.slot), 64)
		}
	}
	for i := range o.typ.Params {
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid && !l.is64 && !l.fp {
			o.zext(l.reg) // an i32 has its upper half clear, which addressing counts on.
		}
	}
	o.resetTemps()
	// The other locals start at zero.
	for i := len(o.typ.Params); i < len(o.locals); i++ {
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid {
			o.constant(vreg(l.reg), 0, false)
		} else {
			o.constant(opScratch, 0, false)
			o.store(opScratch, o.slot(l.slot), 64)
		}
	}
}

// ensureMemory has the memory's base in opMemBase.
func (o *onePass) ensureMemory() {
	if o.memValid {
		return
	}
	if o.ImportedMemory {
		o.load(opMemBase, o.mem(moduleCtxArgVReg, o.offsets.MemoryOffset(0).I64()), 64)
		o.load(opScratch, o.mem(opMemBase, int64(memoryInstanceSizeOffset)), 64)
		o.store(opScratch, o.slot(o.memLenSlot), 64)
		o.load(opMemBase, o.mem(opMemBase, int64(memoryInstanceBufOffset)), 64)
	} else {
		o.load(opMemBase, o.mem(moduleCtxArgVReg, o.offsets.MemoryOffset(0).I64()), 64)
	}
	o.memValid = true
}

var (
	memoryInstanceBufOffset     = wasm.MemoryInstanceBufferOffset()
	_, memoryInstanceSizeOffset = wasm.MemoryInstanceNativeGrowOffsets()
)

// memLen addresses the memory's length, which for an imported memory is good while memValid is.
func (o *onePass) memLen() *amode {
	if o.ImportedMemory {
		return o.slot(o.memLenSlot)
	}
	return o.mem(moduleCtxArgVReg, o.offsets.MemoryOffset(0).I64()+8)
}

// preemptCheck yields if the goroutine is asked to: see ssa.OpcodePreemptRequested and ssa.OpcodeYield.
func (o *onePass) preemptCheck() {
	o.emit(o.m.allocateInstr().asPreemptCheck(o.m.preemptWordTop()))
	skip := o.newLabel()
	o.jmpIf(condZ, skip)
	o.yield()
	o.place(skip)
}

func (o *onePass) yield() {
	o.emit(o.m.allocateInstr().asYield(o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetCheckModuleExitCodeTrampolineAddress.I64())))
}

func (o *onePass) trap(c cond, code nativeapi.ExitCode) {
	o.jmpIf(c, o.trapIsland(code))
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
	if o.UsesMemory {
		o.calleeSaved = o.calleeSaved.add(r12)
		if o.ImportedMemory {
			o.memLenSlot = o.newSlot()
		}
		o.memValid = false
		o.ensureMemory()
	}
	if o.Calls && nativeapi.LoopYield {
		o.preemptCheck()
	}
	o.tierCount(-1)
	f := opCtrl{kind: ctrlFunc, results: len(o.typ.Results), end: o.newLabel()}
	if f.results > 0 {
		f.resultIs64, f.resultFP = onepass.KindOf(o.typ.Results[0])
	}
	o.ctrl = append(o.ctrl, f)

	o.PC = 0
	for o.PC < len(o.Body) {
		op := o.Body[o.PC]
		if o.sourceInfo {
			o.src = ssa.SourceOffset(o.PC) + ssa.SourceOffset(o.mod.CodeSection[o.localIndex].BodyOffsetInCodeSection)
		}
		o.PC++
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
		o.BlockType()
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
		o.SkipImmediates(op)
	}
}

// carry moves what a branch to frame t carries, the top of the stack, into its join register.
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
		o.jmp(f.end)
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
		o.emit(o.m.allocateInstr().asRet())
		o.unreachable = true
		return
	}
	if f.results > 0 && !o.unreachable {
		r := o.temp(f.resultFP)
		o.mov(vreg(r), vreg(join(f.resultFP)))
		o.pushReg(r, f.resultIs64)
	}
}

// condition pops a branch's condition and returns the flags that hold where it is not zero.
func (o *onePass) condition() cond {
	if o.fused {
		o.fused = false
		return o.fusedCond
	}
	e := o.pop()
	r := o.read(e)
	o.emit(o.m.allocateInstr().asCmpRmiR(false, newOperandReg(vreg(r)), vreg(r), false))
	o.release(r)
	return condNZ
}

// branchNext is whether the next instruction is a br_if, an if or a select, which can take the flags.
func (o *onePass) branchNext() bool {
	if o.PC >= len(o.Body) {
		return false
	}
	next := o.Body[o.PC]
	return next == wasm.OpcodeBrIf || next == wasm.OpcodeIf || next == wasm.OpcodeSelect
}

func (o *onePass) op(op wasm.Opcode) bool {
	m := o.m
	switch op {
	case wasm.OpcodeNop:
	case wasm.OpcodeUnreachable:
		o.jmp(o.trapIsland(nativeapi.ExitCodeUnreachable))
		o.unreachable = true
	case wasm.OpcodeBlock, wasm.OpcodeLoop:
		results, is64, fp, _ := o.BlockType()
		o.spillAll()
		o.resetTemps()
		f := opCtrl{kind: ctrlBlock, height: len(o.stack), results: results, resultIs64: is64, resultFP: fp, end: o.newLabel()}
		if op == wasm.OpcodeLoop {
			calls := o.LoopCalls[o.loops]
			o.loops++
			if o.UsesMemory && !calls {
				// Nothing in the loop moves the memory, so its base holds all the way round.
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
			if len(o.stack) == 0 {
				loop = o.loops - 1
			}
			o.tierCount(loop)
		}
		o.ctrl = append(o.ctrl, f)
	case wasm.OpcodeIf:
		results, is64, fp, _ := o.BlockType()
		c := o.condition()
		o.spillAll()
		f := opCtrl{kind: ctrlIf, height: len(o.stack), results: results, resultIs64: is64, resultFP: fp, end: o.newLabel(), elseLabel: o.newLabel(), memAtIf: o.memValid}
		o.jmpIf(c.invert(), f.elseLabel)
		o.resetTemps()
		o.ctrl = append(o.ctrl, f)
	case wasm.OpcodeElse:
		o.elseOp()
	case wasm.OpcodeEnd:
		o.endOp()
	case wasm.OpcodeBr:
		d, _ := o.U32()
		t, l := o.target(d)
		o.carry(t, false)
		o.jmp(l)
		o.unreachable = true
	case wasm.OpcodeBrIf:
		d, _ := o.U32()
		c := o.condition()
		t, l := o.target(d)
		o.carry(t, true)
		o.jmpIf(c, l)
	case wasm.OpcodeBrTable:
		o.brTable()
	case wasm.OpcodeReturn:
		f := &o.ctrl[0]
		if f.results > 0 {
			o.into(vreg(join(f.resultFP)), o.pop())
		}
		f.reached = true
		o.jmp(f.end)
		o.unreachable = true
	case wasm.OpcodeCall:
		fi, _ := o.U32()
		o.call(fi)
	case wasm.OpcodeCallIndirect:
		ti, _ := o.U32()
		table, _ := o.U32()
		o.callIndirect(ti, table)
	case wasm.OpcodeDrop:
		if e := o.pop(); e.kind == opReg {
			o.release(e.reg)
		}
	case wasm.OpcodeSelect:
		c := o.condition()
		b, a := o.pop(), o.pop()
		if o.selectIntoLocal(a, b, c) {
			break
		}
		if a.fp {
			// The flags pick between two floats by a branch: no move of a float takes a condition.
			d := o.writable(b)
			skip := o.newLabel()
			o.jmpIf(c.invert(), skip)
			o.into(vreg(d), a)
			o.place(skip)
			o.pushReg(d, a.is64)
			break
		}
		d := o.writable(b)
		rm, r := o.regOrMem(a)
		o.emit(m.allocateInstr().asCmove(c, rm, vreg(d), a.is64))
		o.release(r)
		o.pushReg(d, a.is64)
	case wasm.OpcodeLocalGet:
		i, _ := o.U32()
		o.push(opEntry{kind: opLocalRef, is64: o.locals[i].is64, fp: o.locals[i].fp, idx: int64(i)})
	case wasm.OpcodeLocalSet, wasm.OpcodeLocalTee:
		i, _ := o.U32()
		o.spillLocalRefs(int64(i))
		e := o.pop()
		if l := &o.locals[i]; l.reg != regalloc.RealRegInvalid {
			o.into(vreg(l.reg), e)
		} else {
			r := o.read(e)
			o.store(vreg(r), o.slot(l.slot), 64)
			o.release(r)
		}
		if op == wasm.OpcodeLocalTee {
			o.push(opEntry{kind: opLocalRef, is64: o.locals[i].is64, fp: o.locals[i].fp, idx: int64(i)})
		}
	case wasm.OpcodeGlobalGet:
		i, _ := o.U32()
		off := o.offsets.GlobalInstanceOffset(i).I64()
		is64, fp := onepass.KindOf(o.globalType(i))
		d := o.temp(fp)
		bits := byte(32)
		if is64 {
			bits = 64
		}
		if i < o.mod.ImportGlobalCount {
			o.load(opScratch, o.mem(moduleCtxArgVReg, off), 64)
			o.load(vreg(d), o.mem(opScratch, 0), bits)
		} else {
			o.load(vreg(d), o.mem(moduleCtxArgVReg, off), bits)
		}
		o.pushReg(d, is64)
	case wasm.OpcodeGlobalSet:
		i, _ := o.U32()
		off := o.offsets.GlobalInstanceOffset(i).I64()
		r := o.read(o.pop())
		bits := byte(32)
		if is64, _ := onepass.KindOf(o.globalType(i)); is64 {
			bits = 64
		}
		if i < o.mod.ImportGlobalCount {
			o.load(opScratch, o.mem(moduleCtxArgVReg, off), 64)
			o.store(vreg(r), o.mem(opScratch, 0), bits)
		} else {
			o.store(vreg(r), o.mem(moduleCtxArgVReg, off), bits)
		}
		o.release(r)
	case wasm.OpcodeI32Const:
		v, _ := o.I32()
		o.push(opEntry{kind: opConst, imm: int64(uint32(v))})
	case wasm.OpcodeI64Const:
		v, _ := o.I64()
		o.push(opEntry{kind: opConst, is64: true, imm: v})
	case wasm.OpcodeF32Const:
		o.push(opEntry{kind: opConst, fp: true, imm: int64(binary.LittleEndian.Uint32(o.Body[o.PC:]))})
		o.PC += 4
	case wasm.OpcodeF64Const:
		o.push(opEntry{kind: opConst, fp: true, is64: true, imm: int64(binary.LittleEndian.Uint64(o.Body[o.PC:]))})
		o.PC += 8
	case wasm.OpcodeMemorySize:
		o.PC++
		if o.ImportedMemory {
			o.ensureMemory()
		}
		d := o.temp(false)
		o.load(vreg(d), o.memLen(), 64)
		o.emit(m.allocateInstr().asShiftR(shiftROpShiftRightLogical, newOperandImm32(16), vreg(d), true))
		o.pushReg(d, false)
	case wasm.OpcodeMemoryGrow:
		o.PC++
		o.memoryGrow()
	case wasm.OpcodeMiscPrefix:
		sub, _ := o.U32()
		switch sub {
		case uint32(wasm.OpcodeMiscMemoryCopy):
			o.PC += 2
			o.memoryCopy()
		case uint32(wasm.OpcodeMiscMemoryFill):
			o.PC++
			o.memoryFill()
		default:
			o.truncate(sub%2 == 0, sub%4 >= 2, sub >= 4, true)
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
	n, _ := o.U32()
	r := o.read(o.pop())
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(r)), opScratch))
	o.release(r)
	if m.jmpTableTargetsNext == len(m.jmpTableTargets) {
		m.jmpTableTargets = append(m.jmpTableTargets, nil)
	}
	index := m.jmpTableTargetsNext
	m.jmpTableTargetsNext++
	targets := m.jmpTableTargets[index][:0]
	carried := false
	for i := uint32(0); i <= n; i++ {
		d, _ := o.U32()
		t, l := o.target(d)
		if !carried {
			o.carry(t, true)
			carried = true
		}
		targets = append(targets, uint32(l))
	}
	m.jmpTableTargets[index] = targets
	// An index past the last goes to the last, the default. Every temporary is free: nothing below the
	// carried value, now in its join register, outlives the jump.
	o.emit(m.allocateInstr().asImm(rcxVReg, uint64(n), false))
	o.emit(m.allocateInstr().asCmpRmiR(true, newOperandReg(rcxVReg), opScratch, false))
	o.emit(m.allocateInstr().asCmove(condNB, newOperandReg(rcxVReg), opScratch, false))
	nop, tableLabel := m.allocateBrTarget()
	o.emit(m.allocateInstr().asLEA(newOperandLabel(tableLabel), rdxVReg, true))
	o.take(rdx)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandMem(m.newAmodeRegRegShift(0, rdxVReg, opScratch, 3)), rdxVReg, true))
	o.emit(m.allocateInstr().asJmp(newOperandReg(rdxVReg)))
	o.emit(nop)
	o.emit(m.allocateInstr().asJmpTableSequence(index, len(targets)))
	o.unreachable = true
}

func (o *onePass) globalType(i wasm.Index) wasm.ValueType {
	if i < o.mod.ImportGlobalCount {
		return onepass.ImportedGlobalType(o.mod, i)
	}
	return o.mod.GlobalSection[i-o.mod.ImportGlobalCount].Type.ValType
}

// access bounds checks an access of size bytes at the address on top of the stack plus offset, and returns
// its address, and a temporary to release after the access, or RealRegInvalid.
func (o *onePass) access(offset uint32, size int64) (*amode, regalloc.RealReg) {
	m := o.m
	o.ensureMemory()
	e := o.pop()
	ceil := uint64(offset) + uint64(size)
	if e.kind == opConst {
		at := uint64(uint32(e.imm)) + uint64(offset)
		if at+uint64(size) > o.MemMin {
			o.constant(opScratch, int64(at+uint64(size)), true)
			o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.memLen()), opScratch, true))
			o.trap(condNBE, nativeapi.ExitCodeMemoryOutOfBounds)
		}
		if at <= math.MaxInt32 {
			return o.mem(opMemBase, int64(at)), regalloc.RealRegInvalid
		}
		o.constant(opScratch, int64(at), true)
		return m.newAmodeRegRegShift(0, opMemBase, opScratch, 0), regalloc.RealRegInvalid
	}
	r := o.read(e)
	switch {
	case e.kind == opLocalRef && o.wasChecked(e.idx, ceil):
	case ceil <= math.MaxInt32:
		// The address is an i32, its upper half clear in its register: past the end if it and ceil are.
		o.emit(m.allocateInstr().asLEA(newOperandMem(o.mem(vreg(r), int64(ceil))), opScratch, true))
		o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.memLen()), opScratch, true))
		o.trap(condNBE, nativeapi.ExitCodeMemoryOutOfBounds)
	default:
		o.constant(opScratch, int64(ceil), true)
		o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(vreg(r)), opScratch, true))
		o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.memLen()), opScratch, true))
		o.trap(condNBE, nativeapi.ExitCodeMemoryOutOfBounds)
	}
	if e.kind == opLocalRef {
		o.noteChecked(e.idx, ceil)
	}
	if offset <= math.MaxInt32 {
		return m.newAmodeRegRegShift(offset, opMemBase, vreg(r), 0), r
	}
	o.constant(opScratch, int64(offset), true)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(vreg(r)), opScratch, true))
	o.release(r)
	return m.newAmodeRegRegShift(0, opMemBase, opScratch, 0), regalloc.RealRegInvalid
}

func (o *onePass) loadOp(op wasm.Opcode) {
	offset, _ := o.MemArg()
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
	a, held := o.access(offset, int64(bits/8))
	d := o.temp(fp)
	i := o.m.allocateInstr()
	switch {
	case fp || bits == 64:
		o.load(vreg(d), a, bits)
		i = nil
	case signed:
		ext := [...]extMode{8: extModeBL, 16: extModeWL, 32: extModeLQ}[bits]
		if is64 {
			ext = [...]extMode{8: extModeBQ, 16: extModeWQ, 32: extModeLQ}[bits]
		}
		i.asMovsxRmR(ext, newOperandMem(a), vreg(d))
	default:
		ext := [...]extMode{8: extModeBQ, 16: extModeWQ, 32: extModeLQ}[bits]
		i.asMovzxRmR(ext, newOperandMem(a), vreg(d))
	}
	if i != nil {
		o.emit(i)
	}
	if held != regalloc.RealRegInvalid {
		o.release(held)
	}
	o.pushReg(d, is64)
}

func (o *onePass) storeOp(op wasm.Opcode) {
	offset, _ := o.MemArg()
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
	rv := o.read(o.pop())
	a, held := o.access(offset, int64(bits/8))
	o.store(vreg(rv), a, bits)
	o.release(rv)
	if held != regalloc.RealRegInvalid {
		o.release(held)
	}
}

// call calls function fi, a local one or an import, whose arguments are on top of the stack.
func (o *onePass) call(fi wasm.Index) {
	m := o.m
	ti := onepass.FuncType(o.mod, fi)
	ft := &o.mod.TypeSection[ti]
	abi := m.c.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(ti)))
	o.beforeCall(ft, abi)
	o.argMoves()
	if fi >= o.mod.ImportFunctionCount {
		saved := int64(-1)
		if out := o.mod.FunctionTailCallsOut; out == nil || int(fi) < len(out) && out[fi] {
			saved = o.newSlot()
			o.store(moduleCtxArgVReg, o.slot(saved), 64)
		}
		o.emit(m.allocateInstr().asCall(ssa.FuncRef(fi), abi))
		if saved >= 0 {
			o.load(moduleCtxArgVReg, o.slot(saved), 64)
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
	o.load(rdxVReg, o.mem(moduleCtxArgVReg, fnOff.I64()), 64)
	o.take(rdx)
	o.switchContext(func() { o.load(moduleCtxArgVReg, o.mem(moduleCtxArgVReg, ctxOff.I64()), 64) }, abi)
	o.afterCall(ft, abi, true)
}

// callIndirect calls the function at the index on top of the stack in table, which must be of type ti,
// with the arguments under it. See prepareCallIndirect in the frontend. The checks, ahead of the
// arguments' moves, use opScratch and opJoin, which no stack entry is in, and the function instance goes
// in a frame slot until the call.
func (o *onePass) callIndirect(ti, table wasm.Index) {
	m := o.m
	ft := &o.mod.TypeSection[ti]
	abi := m.c.GetFunctionABI(onePassSignature(ft, ssa.SignatureID(ti)))
	r := o.read(o.pop())
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(r)), opScratch))
	o.release(r)
	o.load(raxVReg, o.mem(moduleCtxArgVReg, o.offsets.TableOffset(int(table)).I64()), 64)
	o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.mem(raxVReg, 8)), opScratch, false))
	o.trap(condNB, nativeapi.ExitCodeTableOutOfBounds)
	o.load(raxVReg, o.mem(raxVReg, 0), 64)
	o.emit(m.allocateInstr().asMov64MR(newOperandMem(m.newAmodeRegRegShift(0, raxVReg, opScratch, 3)), opScratch))
	o.emit(m.allocateInstr().asCmpRmiR(false, newOperandReg(opScratch), opScratch, true))
	o.trap(condZ, nativeapi.ExitCodeIndirectCallNullPointer)
	o.load(raxVReg, o.mem(moduleCtxArgVReg, o.offsets.TypeIDs1stElement.I64()), 64)
	o.load(raxVReg, o.mem(raxVReg, int64(ti)*4), 32)
	o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.mem(opScratch, nativeapi.FunctionInstanceTypeIDOffset)), raxVReg, false))
	o.trap(condNZ, nativeapi.ExitCodeIndirectCallTypeMismatch)
	fi := o.newSlot()
	o.store(opScratch, o.slot(fi), 64)
	o.beforeCall(ft, abi)
	o.argMoves()
	o.load(rdxVReg, o.slot(fi), 64)
	o.take(rdx)
	o.switchContext(func() {
		o.load(moduleCtxArgVReg, o.mem(rdxVReg, nativeapi.FunctionInstanceModuleContextOpaquePtrOffset), 64)
		o.load(rdxVReg, o.mem(rdxVReg, nativeapi.FunctionInstanceExecutableOffset), 64)
	}, abi)
	o.afterCall(ft, abi, true)
}

// switchContext calls the code in rdx with the module context set by load, which may read rdx: this
// function's own goes in the execution context for a Go function to find, and back after the call.
func (o *onePass) switchContext(load func(), abi *backend.FunctionABI) {
	o.store(moduleCtxArgVReg, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetCallerModuleContextPtr.I64()), 64)
	saved := o.newSlot()
	o.store(moduleCtxArgVReg, o.slot(saved), 64)
	load()
	o.emit(o.m.allocateInstr().asCallIndirect(newOperandReg(rdxVReg), abi))
	o.load(moduleCtxArgVReg, o.slot(saved), 64)
}

// beforeCall takes the arguments of a call of type ft off the stack into o.moves, for argMoves to put where
// abi says, and moves what the call would overwrite out of its way: every temporary, and every local in a
// register the call takes, which goes to its slot. The arguments are all in registers: see regsOnly.
func (o *onePass) beforeCall(ft *wasm.FunctionType, abi *backend.FunctionABI) {
	n := len(ft.Params)
	args := o.stack[len(o.stack)-n:]
	o.stack = o.stack[:len(o.stack)-n]
	o.saveCallerSaved()
	// The arguments that go on the stack first, below the stack pointer, which postRegAlloc moves down
	// over them around the call (see callerGenVRegToFunctionArg): before the register moves overwrite
	// any register they are in.
	slots := int64(abi.AlignedArgResultStackSlotSize())
	o.moves = o.moves[:0]
	for i, e := range args {
		arg := &abi.Args[2+i]
		if arg.Kind == backend.ABIArgKindReg {
			o.moves = append(o.moves, opMove{dst: arg.Reg.RealReg(), e: e})
			continue
		}
		a := o.m.newAmodeImmReg(uint32(arg.Offset-slots), rspVReg)
		switch {
		case e.kind == opReg:
			o.store(vreg(e.reg), a, 64)
			o.release(e.reg)
		case e.kind == opLocalRef && o.locals[e.idx].reg != regalloc.RealRegInvalid:
			o.store(vreg(o.locals[e.idx].reg), a, 64)
		default:
			// A float's bits go through opScratch as well as an integer's.
			o.into(opScratch, e)
			o.store(opScratch, a, 64)
		}
	}
	// A function that calls checks its stack bounds in its prologue: see canSkipStackBoundsCheck.
	o.m.maxRequiredStackSizeForCalls = max(o.m.maxRequiredStackSizeForCalls, slots+16)
}

// saveCallerSaved spills the temporaries on the stack and stores the locals in registers calls take in
// their slots.
func (o *onePass) saveCallerSaved() {
	for k := range o.stack {
		if e := &o.stack[k]; e.kind == opReg {
			o.spillEntry(e)
		}
	}
	for i := range o.locals {
		if l := &o.locals[i]; o.callTakes(l.reg) {
			o.store(vreg(l.reg), o.slot(l.slot), 64)
		}
	}
}

// callTakes is whether the call being compiled overwrites local register r: Go's memmove, unlike a wasm
// function, takes every float register.
func (o *onePass) callTakes(r regalloc.RealReg) bool {
	return slices.Contains(onePassLocals, r) || o.goCall && slices.Contains(onePassFloatLocals, r)
}

// restoreCallerSaved puts the locals back after a call, which may have moved the memory if grows.
func (o *onePass) restoreCallerSaved(grows bool) {
	for i := range o.locals {
		if l := &o.locals[i]; o.callTakes(l.reg) {
			o.load(vreg(l.reg), o.slot(l.slot), 64)
		}
	}
	if grows {
		o.memValid = false
	}
	o.resetTemps()
}

// afterCall restores what beforeCall moved, and pushes the call's result, from its register to a
// temporary: the result registers are the join registers.
func (o *onePass) afterCall(ft *wasm.FunctionType, abi *backend.FunctionABI, grows bool) {
	o.restoreCallerSaved(grows)
	if len(ft.Results) == 1 {
		is64, fp := onepass.KindOf(ft.Results[0])
		d := o.temp(fp)
		o.mov(vreg(d), abi.Rets[0].Reg)
		if !is64 && !fp {
			o.zext(d)
		}
		o.pushReg(d, is64)
	}
}

// argMoves moves the call arguments in o.moves into their registers, in an order where none overwrites
// another's source before it is read; a cycle goes through rdx, or opFScratch, neither an argument's.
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
			scratch := rdx
			if mv.e.fp {
				scratch = xmm15
				o.calleeSaved = o.calleeSaved.add(xmm15)
			} else {
				o.take(rdx)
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

// onePassCmp returns the condition a comparison op tests for, after cmp a, b.
func onePassCmp(op wasm.Opcode) (cond, bool) {
	k := op - wasm.OpcodeI32Eq
	is64 := false
	if op >= wasm.OpcodeI64Eq {
		k, is64 = op-wasm.OpcodeI64Eq, true
	}
	return [...]cond{condZ, condNZ, condL, condB, condNLE, condNBE, condLE, condBE, condNL, condNB}[k], is64
}

// numeric compiles an integer instruction with no immediate.
func (o *onePass) numeric(op wasm.Opcode) bool {
	m := o.m
	switch {
	case op == wasm.OpcodeI32Eqz || op == wasm.OpcodeI64Eqz:
		r := o.read(o.pop())
		is64 := op == wasm.OpcodeI64Eqz
		o.emit(m.allocateInstr().asCmpRmiR(false, newOperandReg(vreg(r)), vreg(r), is64))
		o.release(r)
		o.flagsResult(condZ)
	case op >= wasm.OpcodeI32Eq && op <= wasm.OpcodeI32GeU || op >= wasm.OpcodeI64Eq && op <= wasm.OpcodeI64GeU:
		c, is64 := onePassCmp(op)
		b, a := o.pop(), o.pop()
		ra := o.read(a)
		rm, rb := o.operand(b)
		o.emit(m.allocateInstr().asCmpRmiR(true, rm, vreg(ra), is64))
		o.release(ra)
		o.release(rb)
		o.flagsResult(c)
	case op == wasm.OpcodeI32Add || op == wasm.OpcodeI64Add, op == wasm.OpcodeI32Sub || op == wasm.OpcodeI64Sub,
		op == wasm.OpcodeI32Mul || op == wasm.OpcodeI64Mul, op == wasm.OpcodeI32And || op == wasm.OpcodeI64And,
		op == wasm.OpcodeI32Or || op == wasm.OpcodeI64Or, op == wasm.OpcodeI32Xor || op == wasm.OpcodeI64Xor:
		is64 := op >= wasm.OpcodeI64Clz
		aop := map[wasm.Opcode]aluRmiROpcode{
			wasm.OpcodeI32Add: aluRmiROpcodeAdd, wasm.OpcodeI64Add: aluRmiROpcodeAdd, wasm.OpcodeI32Sub: aluRmiROpcodeSub,
			wasm.OpcodeI64Sub: aluRmiROpcodeSub, wasm.OpcodeI32Mul: aluRmiROpcodeMul, wasm.OpcodeI64Mul: aluRmiROpcodeMul,
			wasm.OpcodeI32And: aluRmiROpcodeAnd, wasm.OpcodeI64And: aluRmiROpcodeAnd, wasm.OpcodeI32Or: aluRmiROpcodeOr,
			wasm.OpcodeI64Or: aluRmiROpcodeOr, wasm.OpcodeI32Xor: aluRmiROpcodeXor, wasm.OpcodeI64Xor: aluRmiROpcodeXor,
		}[op]
		b, a := o.pop(), o.pop()
		if aop == aluRmiROpcodeAdd && o.leaAdd(a, b, is64) {
			break
		}
		d, t := o.overwrite(a)
		rm, rb := o.operand(b)
		o.emit(m.allocateInstr().asAluRmiR(aop, rm, vreg(d), is64))
		o.release(rb)
		o.result(d, t, is64)
	case op >= wasm.OpcodeI32Shl && op <= wasm.OpcodeI32Rotr || op >= wasm.OpcodeI64Shl && op <= wasm.OpcodeI64Rotr:
		is64 := op >= wasm.OpcodeI64Shl
		k := op - wasm.OpcodeI32Shl
		if is64 {
			k = op - wasm.OpcodeI64Shl
		}
		sop := [...]shiftROp{shiftROpShiftLeft, shiftROpShiftRightArithmetic, shiftROpShiftRightLogical, shiftROpRotateLeft, shiftROpRotateRight}[k]
		b, a := o.pop(), o.pop()
		if b.kind == opConst {
			d, t := o.overwrite(a)
			mask := int64(31)
			if is64 {
				mask = 63
			}
			o.emit(m.allocateInstr().asShiftR(sop, newOperandImm32(uint32(b.imm&mask)), vreg(d), is64))
			o.result(d, t, is64)
			break
		}
		// The count goes in cl: neither the value nor anything on the stack may stay in rcx.
		if a.kind == opReg && a.reg == rcx && !(b.kind == opReg && b.reg == rcx) {
			o.take(rcx)
			t := o.temp(false)
			o.mov(vreg(t), rcxVReg)
			a.reg = t
			o.release(rcx)
		}
		if !(b.kind == opReg && b.reg == rcx) {
			o.claim(rcx)
			o.into(rcxVReg, b)
		}
		d := o.writable(a)
		if d == rcx {
			t := o.temp(false)
			o.mov(vreg(t), rcxVReg)
			d = t
		}
		o.emit(m.allocateInstr().asShiftR(sop, newOperandReg(rcxVReg), vreg(d), is64))
		o.release(rcx)
		o.pushReg(d, is64)
	case op >= wasm.OpcodeI32DivS && op <= wasm.OpcodeI32RemU || op >= wasm.OpcodeI64DivS && op <= wasm.OpcodeI64RemU:
		o.divRem(op)
	case op == wasm.OpcodeI32Clz || op == wasm.OpcodeI64Clz, op == wasm.OpcodeI32Ctz || op == wasm.OpcodeI64Ctz,
		op == wasm.OpcodeI32Popcnt || op == wasm.OpcodeI64Popcnt:
		is64 := op >= wasm.OpcodeI64Clz
		var uop unaryRmROpcode
		var feature platform.CpuFeatureFlags
		switch op {
		case wasm.OpcodeI32Clz, wasm.OpcodeI64Clz:
			uop, feature = unaryRmROpcodeLzcnt, platform.CpuFeatureAmd64ABM
		case wasm.OpcodeI32Ctz, wasm.OpcodeI64Ctz:
			uop, feature = unaryRmROpcodeTzcnt, platform.CpuFeatureAmd64BMI1
		default:
			uop, feature = unaryRmROpcodePopcnt, platform.CpuFeatureAmd64POPCNT
		}
		rm, r := o.regOrMem(o.pop())
		d := o.temp(false)
		if !m.cpuFeatures.Has(feature) {
			// bsr and bsf, which lzcnt and tzcnt extend, set ZF and leave no result for zero, which gets
			// one by cmov: bits for ctz, and for clz what turns into bits on the xor that makes bsr's
			// index a count.
			bits := int64(32)
			if is64 {
				bits = 64
			}
			bop, zero := unaryRmROpcodeBsf, bits
			if uop == unaryRmROpcodeLzcnt {
				bop, zero = unaryRmROpcodeBsr, 2*bits-1
			}
			o.emit(m.allocateInstr().asUnaryRmR(bop, rm, vreg(d), is64))
			o.constant(opScratch, zero, false)
			o.emit(m.allocateInstr().asCmove(condZ, newOperandReg(opScratch), vreg(d), is64))
			if bop == unaryRmROpcodeBsr {
				o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeXor, newOperandImm32(uint32(bits-1)), vreg(d), is64))
			}
		} else {
			o.emit(m.allocateInstr().asUnaryRmR(uop, rm, vreg(d), is64))
		}
		o.release(r)
		o.pushReg(d, is64)
	case op == wasm.OpcodeI32WrapI64 || op == wasm.OpcodeI64ExtendI32U:
		e := o.pop()
		d := o.temp(false)
		rm, r := o.operand(e)
		if rm.kind == operandKindImm32 {
			o.constant(vreg(d), int64(uint32(e.imm)), false)
		} else {
			o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, rm, vreg(d)))
		}
		o.release(r)
		o.pushReg(d, op == wasm.OpcodeI64ExtendI32U)
	case op == wasm.OpcodeI64ExtendI32S || op >= wasm.OpcodeI32Extend8S && op <= wasm.OpcodeI64Extend32S:
		ext, is64 := extModeLQ, true
		switch op {
		case wasm.OpcodeI32Extend8S:
			ext, is64 = extModeBL, false
		case wasm.OpcodeI32Extend16S:
			ext, is64 = extModeWL, false
		case wasm.OpcodeI64Extend8S:
			ext = extModeBQ
		case wasm.OpcodeI64Extend16S:
			ext = extModeWQ
		}
		r := o.read(o.pop())
		d := o.temp(false)
		o.emit(m.allocateInstr().asMovsxRmR(ext, newOperandReg(vreg(r)), vreg(d)))
		o.release(r)
		o.pushReg(d, is64)
	default:
		return false
	}
	return true
}

// flagsResult leaves the flags condition c for the branch or select right after, or else pushes it as 0
// or 1.
func (o *onePass) flagsResult(c cond) {
	if o.branchNext() {
		o.fused, o.fusedCond = true, c
		return
	}
	d := o.temp(false)
	o.emit(o.m.allocateInstr().asSetcc(c, vreg(d)))
	o.emit(o.m.allocateInstr().asMovzxRmR(extModeBQ, newOperandReg(vreg(d)), vreg(d)))
	o.pushReg(d, false)
}

// divRem divides, or takes the remainder: rdx:rax by a register, through idivRemSequence, which traps on
// division by zero and on the quotient that overflows. rax is the join register, free here; rdx is
// claimed from whatever stack entry is in it.
func (o *onePass) divRem(op wasm.Opcode) {
	m := o.m
	is64 := op >= wasm.OpcodeI64DivS
	k := op - wasm.OpcodeI32DivS
	if is64 {
		k = op - wasm.OpcodeI64DivS
	}
	signed, isDiv := k == 0 || k == 2, k < 2
	b, a := o.pop(), o.pop()
	if b.kind == opConst {
		if d := immOf(b); !signed && d != 0 {
			o.udivConst(a, d, is64, !isDiv)
			return
		}
		if d := signedImm(b); signed && d != 0 && d != -1 {
			o.sdivConst(a, d, is64, !isDiv)
			return
		}
	}
	o.claim(rdx)
	o.into(raxVReg, a)
	o.take(rdx) // into releases a's register, which may be rdx.
	divisor := o.read(b)
	if divisor == rdx {
		o.mov(opScratch, rdxVReg)
		divisor = r11
	}
	tmp := r11
	if divisor == r11 {
		tmp = o.temp(false)
	}
	ctx := regalloc.VRegInvalid
	if o.sourceInfo {
		ctx = execCtxArgVReg
	} else {
		m.getOrCreateTrapIsland(nativeapi.ExitCodeIntegerDivisionByZero)
		if signed && isDiv {
			m.getOrCreateTrapIsland(nativeapi.ExitCodeIntegerOverflow)
		}
	}
	o.emit(m.allocateInstr().asIdivRemSequence(ctx, vreg(divisor), vreg(tmp), isDiv, signed, is64))
	o.release(divisor)
	if tmp != r11 {
		o.release(tmp)
	}
	d := o.temp(false)
	if isDiv {
		o.mov(vreg(d), raxVReg)
	} else {
		o.mov(vreg(d), rdxVReg)
	}
	o.release(rdx)
	o.pushReg(d, is64)
}

func (o *onePass) finish() {
	m := o.m
	pos := m.labelPositionPool.GetOrAllocate(0)
	pos.begin, pos.end = o.root, o.tail
	m.orderedSSABlockLabelPos = append(m.orderedSSABlockLabelPos[:0], pos)
	m.rootInstr = o.root
	m.spillSlotSize = (o.slots*8 + 15) &^ 15
	m.clobberedRegs = m.clobberedRegs[:0]
	for _, r := range []regalloc.RealReg{rdx, r12, xmm8, xmm9, xmm10, xmm11, xmm12, xmm13, xmm14, xmm15} {
		if o.calleeSaved.has(r) {
			m.clobberedRegs = append(m.clobberedRegs, vreg(r))
		}
	}
	m.ctxPinned = true
	m.setupPrologue()
	m.postRegAlloc()
	o.tierRedirect()
	m.emitTrapIslands()
}

// tierSlot returns the address of byte field of the function's tier slot, loading the table's into
// base: see nativeapi.ModuleContextOffsetData.TierTable.
func (o *onePass) tierSlot(base regalloc.VReg, field int64) *amode {
	o.load(base, o.mem(moduleCtxArgVReg, o.offsets.TierTable.I64()), 64)
	return o.mem(base, int64(o.localIndex)*32+field)
}

// tierCount counts the function's budget down by one, at its entry and at each loop header, and asks
// for the optimizer once it runs out: see arm64's. At the header of loop, the loop-th to start, counted
// from zero, it also names the loop, and moves to the loop's OSR entry once there is one: see osrStub.
// loop is -1 at the entry, and at a loop that cannot move.
func (o *onePass) tierCount(loop int) {
	m := o.m
	// rax, a join register, holds nothing here, at the entry or at a loop's header.
	budget := o.tierSlot(opScratch, 8)
	o.load(raxVReg, budget, 64)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(1), raxVReg, true))
	o.store(raxVReg, budget, 64)
	skip := o.newLabel()
	o.jmpIf(condNS, skip)
	o.constant(opScratch, int64(o.localIndex)+1, true)
	o.store(opScratch, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpRequest.I64()), 64)
	o.store(moduleCtxArgVReg, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpModuleContextPtr.I64()), 64)
	if loop >= 0 {
		o.constant(opScratch, int64(loop)+1, true)
		o.store(opScratch, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetTierUpLoop.I64()), 64)
	}
	o.yield()
	if loop >= 0 {
		// The slot's OSR entry, if any, is a pointer to its address and its loop, which change together.
		o.load(r9VReg, o.tierSlot(opScratch, 16), 64)
		o.emit(m.allocateInstr().asCmpRmiR(false, newOperandReg(r9VReg), r9VReg, true))
		o.jmpIf(condZ, skip)
		o.constant(opScratch, int64(loop)+1, true)
		o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.mem(r9VReg, 8)), opScratch, true))
		o.jmpIf(condNZ, skip)
		stub := o.newLabel()
		o.osrStubs = append(o.osrStubs, stub)
		o.jmp(stub)
	}
	o.place(skip)
}

// osrStub moves the function, at the header of a loop, to the loop's OSR entry, whose record r9 holds: it
// leaves every local in the execution context's OSR buffer, for the entry to read, and goes there in place
// of this function, as a tail call, so that the entry returns to this function's caller.
func (o *onePass) osrStub(l label) {
	o.place(l)
	o.load(opScratch, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetOSRBuffer.I64()), 64)
	for i := range o.locals {
		loc := &o.locals[i]
		src := vreg(loc.reg)
		if loc.reg == regalloc.RealRegInvalid {
			o.load(raxVReg, o.slot(loc.slot), 64)
			src = raxVReg
		}
		o.store(src, o.mem(opScratch, int64(8*i)), 64)
	}
	o.load(r9VReg, o.mem(r9VReg, 0), 64)
	o.emit(o.m.allocateInstr().asTailCallReturnCallIndirect(newOperandReg(r9VReg), nil))
	// postRegAlloc puts the epilogue ahead of the tail call, and drops what follows it up to a ret; the nop
	// after it stays, as the end of the function's code.
	o.emit(o.m.allocateInstr().asRet())
	o.emit(o.m.allocateNop())
}

// tierRedirect puts ahead of the prologue a jump to the function's optimized code, once its tier slot
// has one. Only rax changes on the way, which a wasm function takes nothing in: its contexts come in r15
// and r14, and its params after the two places the ABI keeps for them. So the optimized code is entered
// exactly as this one would have been.
func (o *onePass) tierRedirect() {
	m := o.m
	root := m.rootInstr
	first := root.next
	o.tail = root
	o.load(raxVReg, o.tierSlot(raxVReg, 0), 64)
	o.emit(m.allocateInstr().asCmpRmiR(false, newOperandReg(raxVReg), raxVReg, true))
	cont := o.newLabel()
	o.jmpIf(condZ, cont)
	o.emit(m.allocateInstr().asJmp(newOperandReg(raxVReg)))
	o.place(cont)
	linkInstr(o.tail, first)
}

// floatCmp returns the flags that hold after ucomis for comparison k, counted from eq, of a and b, which
// it may swap, and a second condition both of which must hold for eq, either of which for ne.
func floatCmp(k wasm.Opcode, a, b opEntry) (opEntry, opEntry, cond, cond) {
	switch k {
	case 0: // eq: ordered and equal.
		return a, b, condNP, condZ
	case 1: // ne: unordered or not equal.
		return a, b, condP, condNZ
	case 2: // lt is gt swapped, which is false for unordered pairs, as is ge.
		return b, a, condNBE, condInvalid
	case 3:
		return a, b, condNBE, condInvalid
	case 4:
		return b, a, condNB, condInvalid
	default:
		return a, b, condNB, condInvalid
	}
}

// float compiles a float instruction: arithmetic, a comparison or a conversion.
func (o *onePass) float(op wasm.Opcode) {
	m := o.m
	switch {
	case op >= wasm.OpcodeF32Eq && op <= wasm.OpcodeF64Ge:
		is64 := op >= wasm.OpcodeF64Eq
		b, a := o.pop(), o.pop()
		a, b, c1, c2 := floatCmp((op-wasm.OpcodeF32Eq)%6, a, b)
		ra := o.read(a)
		rm, rb := o.operand(b)
		cmp := sseOpcodeUcomiss
		if is64 {
			cmp = sseOpcodeUcomisd
		}
		o.emit(m.allocateInstr().asXmmCmpRmR(cmp, rm, vreg(ra)))
		o.release(ra)
		o.release(rb)
		if c2 == condInvalid {
			o.flagsResult(c1)
			return
		}
		d := o.temp(false)
		o.emit(m.allocateInstr().asSetcc(c1, vreg(d)))
		o.emit(m.allocateInstr().asSetcc(c2, opScratch))
		aop := aluRmiROpcodeAnd
		if c1 == condP {
			aop = aluRmiROpcodeOr
		}
		o.emit(m.allocateInstr().asAluRmiR(aop, newOperandReg(opScratch), vreg(d), false))
		o.emit(m.allocateInstr().asMovzxRmR(extModeBQ, newOperandReg(vreg(d)), vreg(d)))
		o.pushReg(d, false)
	case op >= wasm.OpcodeF32Abs && op <= wasm.OpcodeF64Copysign:
		is64 := op >= wasm.OpcodeF64Abs
		k := op - wasm.OpcodeF32Abs
		if is64 {
			k = op - wasm.OpcodeF64Abs
		}
		sign := int64(math.MinInt32) & 0xffffffff
		andOp, orOp, xorOp := sseOpcodeAndps, sseOpcodeOrps, sseOpcodeXorps
		if is64 {
			sign, andOp, orOp, xorOp = math.MinInt64, sseOpcodeAndpd, sseOpcodeOrpd, sseOpcodeXorpd
		}
		switch k {
		case 0, 1: // abs, neg: clear or flip the sign bit.
			d := o.writable(o.pop())
			mask := o.temp(true)
			if k == 0 {
				o.constant(vreg(mask), ^sign, is64)
				o.emit(m.allocateInstr().asXmmRmR(andOp, newOperandReg(vreg(mask)), vreg(d)))
			} else {
				o.constant(vreg(mask), sign, is64)
				o.emit(m.allocateInstr().asXmmRmR(xorOp, newOperandReg(vreg(mask)), vreg(d)))
			}
			o.release(mask)
			o.pushReg(d, is64)
		case 2, 3, 4, 5: // ceil, floor, trunc, nearest
			mode := [...]roundingMode{roundingModeUp, roundingModeDown, roundingModeZero, roundingModeNearest}[k-2]
			rop := sseOpcodeRoundss
			if is64 {
				rop = sseOpcodeRoundsd
			}
			rm, r := o.operand(o.pop())
			d := o.temp(true)
			o.emit(m.allocateInstr().asXmmUnaryRmRImm(rop, uint8(mode), rm, vreg(d)))
			o.release(r)
			o.pushReg(d, is64)
		case 6: // sqrt
			sop := sseOpcodeSqrtss
			if is64 {
				sop = sseOpcodeSqrtsd
			}
			rm, r := o.operand(o.pop())
			d := o.temp(true)
			o.emit(m.allocateInstr().asXmmUnaryRmR(sop, rm, vreg(d)))
			o.release(r)
			o.pushReg(d, is64)
		case 11, 12: // min, max: see xmmMinMaxSeq.
			b, a := o.pop(), o.pop()
			d := o.writable(b)
			ra := o.read(a)
			o.emit(m.allocateInstr().asXmmMinMaxSeq(k == 11, is64, newOperandReg(vreg(ra)), vreg(d)))
			o.release(ra)
			o.pushReg(d, is64)
		case 13: // copysign: the sign bit from b, the rest from a.
			b, a := o.pop(), o.pop()
			d := o.writable(a)
			t := o.writable(b)
			mask := o.temp(true)
			o.constant(vreg(mask), sign, is64)
			o.emit(m.allocateInstr().asXmmRmR(andOp, newOperandReg(vreg(mask)), vreg(t)))
			o.constant(vreg(mask), ^sign, is64)
			o.emit(m.allocateInstr().asXmmRmR(andOp, newOperandReg(vreg(mask)), vreg(d)))
			o.emit(m.allocateInstr().asXmmRmR(orOp, newOperandReg(vreg(t)), vreg(d)))
			o.release(mask)
			o.release(t)
			o.pushReg(d, is64)
		default: // add, sub, mul, div
			bop := [...]sseOpcode{sseOpcodeAddss, sseOpcodeSubss, sseOpcodeMulss, sseOpcodeDivss}[k-7]
			if is64 {
				bop = [...]sseOpcode{sseOpcodeAddsd, sseOpcodeSubsd, sseOpcodeMulsd, sseOpcodeDivsd}[k-7]
			}
			b, a := o.pop(), o.pop()
			d, t := o.overwrite(a)
			rm, rb := o.operand(b)
			o.emit(m.allocateInstr().asXmmRmR(bop, rm, vreg(d)))
			o.release(rb)
			o.result(d, t, is64)
		}
	case op >= wasm.OpcodeI32TruncF32S && op <= wasm.OpcodeI64TruncF64U:
		dst64 := op >= wasm.OpcodeI64TruncF32S
		k := op - wasm.OpcodeI32TruncF32S
		if dst64 {
			k = op - wasm.OpcodeI64TruncF32S
		}
		o.truncate(k%2 == 0, k >= 2, dst64, false)
	case op == wasm.OpcodeF32DemoteF64 || op == wasm.OpcodeF64PromoteF32:
		cop := sseOpcodeCvtsd2ss
		if op == wasm.OpcodeF64PromoteF32 {
			cop = sseOpcodeCvtss2sd
		}
		rm, r := o.operand(o.pop())
		d := o.temp(true)
		o.emit(m.allocateInstr().asXmmUnaryRmR(cop, rm, vreg(d)))
		o.release(r)
		o.pushReg(d, op == wasm.OpcodeF64PromoteF32)
	case op >= wasm.OpcodeF32ConvertI32S && op <= wasm.OpcodeF64ConvertI64U:
		dst64 := op >= wasm.OpcodeF64ConvertI32S
		k := op - wasm.OpcodeF32ConvertI32S
		if dst64 {
			k = op - wasm.OpcodeF64ConvertI32S
		}
		signed, src64 := k%2 == 0, k >= 2
		cop := sseOpcodeCvtsi2ss
		if dst64 {
			cop = sseOpcodeCvtsi2sd
		}
		r := o.read(o.pop())
		d := o.temp(true)
		switch {
		case signed:
			o.emit(m.allocateInstr().asGprToXmm(cop, newOperandReg(vreg(r)), vreg(d), src64))
		case !src64:
			// An unsigned i32 is a non-negative i64.
			o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(r)), opScratch))
			o.emit(m.allocateInstr().asGprToXmm(cop, newOperandReg(opScratch), vreg(d), true))
		default:
			t := o.temp(false)
			o.emit(m.allocateInstr().asCvtUint64ToFloatSeq(vreg(r), vreg(d), opScratch, vreg(t), dst64))
			o.release(t)
		}
		o.release(r)
		o.pushReg(d, dst64)
	default: // reinterpret: see lowerBitcast.
		is64 := op == wasm.OpcodeI64ReinterpretF64 || op == wasm.OpcodeF64ReinterpretI64
		mop := sseOpcodeMovd
		if is64 {
			mop = sseOpcodeMovq
		}
		r := o.read(o.pop())
		var d regalloc.RealReg
		if op == wasm.OpcodeI32ReinterpretF32 || op == wasm.OpcodeI64ReinterpretF64 {
			d = o.temp(false)
			o.emit(m.allocateInstr().asXmmToGpr(mop, vreg(r), vreg(d), is64))
		} else {
			d = o.temp(true)
			o.emit(m.allocateInstr().asGprToXmm(mop, newOperandReg(vreg(r)), vreg(d), is64))
		}
		o.release(r)
		o.pushReg(d, is64)
	}
}

// truncate converts the float on top of the stack to an integer: one that traps for a NaN or a value the
// integer cannot hold, or a saturating one. See cvtFloatToSintSeq and cvtFloatToUintSeq, which exit
// through the execution context themselves.
func (o *onePass) truncate(signed, src64, dst64, saturating bool) {
	m := o.m
	r := o.read(o.pop())
	d := o.temp(false)
	x := o.temp(true)
	if signed {
		o.emit(m.allocateCvtFloatToSintSeq(execCtxArgVReg, vreg(r), vreg(d), opScratch, vreg(x), src64, dst64, saturating))
	} else {
		x2 := o.temp(true)
		o.emit(m.allocateCvtFloatToUintSeq(execCtxArgVReg, vreg(r), vreg(d), opScratch, vreg(x), vreg(x2), src64, dst64, saturating))
		o.release(x2)
	}
	o.release(x)
	o.release(r)
	if !dst64 {
		o.zext(d)
	}
	o.pushReg(d, dst64)
}

// goCallABI is the ABI of a call with three integer arguments and at most one integer result in registers
// from rax, which the memmove and memory.grow calls use.
var goCallABI = func() *backend.FunctionABI {
	abi := &backend.FunctionABI{}
	abi.Init(&ssa.Signature{Params: []ssa.Type{ssa.TypeI64, ssa.TypeI64, ssa.TypeI64}, Results: []ssa.Type{ssa.TypeI64}},
		intArgResultRegs, floatArgResultRegs)
	return abi
}()

// memoryGrow calls the memory-grow trampoline, as the frontend's memory.grow: it takes the execution
// context, the memory's index and the page count, in rax, rbx and rcx, and returns the old size or -1.
func (o *onePass) memoryGrow() {
	m := o.m
	pages := o.pop()
	o.saveCallerSaved()
	o.into(rcxVReg, pages)
	o.zext(rcx) // the page count is an i32, which the trampoline takes as an i64.
	o.store(moduleCtxArgVReg, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetCallerModuleContextPtr.I64()), 64)
	o.mov(raxVReg, execCtxArgVReg)
	o.constant(rbxVReg, 0, false)
	o.load(opScratch, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetMemoryGrowTrampolineAddress.I64()), 64)
	o.m.maxRequiredStackSizeForCalls = max(o.m.maxRequiredStackSizeForCalls, 16)
	o.emit(m.allocateInstr().asCallIndirect(newOperandReg(opScratch), goCallABI))
	o.restoreCallerSaved(true)
	d := o.temp(false)
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(raxVReg), vreg(d)))
	o.pushReg(d, false)
}

// bulkRange bounds checks the n bytes at address at, both i32s, and returns a temporary holding their
// address in the memory.
func (o *onePass) bulkRange(at, n regalloc.RealReg) regalloc.RealReg {
	m := o.m
	o.ensureMemory()
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(at)), opScratch))
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandReg(vreg(n)), opScratch, true))
	o.emit(m.allocateInstr().asCmpRmiR(true, newOperandMem(o.memLen()), opScratch, true))
	o.trap(condNBE, nativeapi.ExitCodeMemoryOutOfBounds)
	d := o.temp(false)
	o.emit(m.allocateInstr().asLEA(newOperandMem(m.newAmodeRegRegShift(0, opMemBase, vreg(at), 0)), vreg(d), true))
	return d
}

// memoryCopy calls Go's memmove, which takes the destination, source and count in rax, rbx and rcx, and
// may overwrite rdx and every float register: see lowerCall.
func (o *onePass) memoryCopy() {
	m := o.m
	n, src, dst := o.pop(), o.pop(), o.pop()
	o.goCall = true
	o.saveCallerSaved()
	for _, r := range []regalloc.RealReg{rdx, xmm8, xmm9, xmm10, xmm11, xmm12, xmm13, xmm14, xmm15} {
		o.calleeSaved = o.calleeSaved.add(r)
	}
	rn, rd := o.read(n), o.read(dst)
	da := o.bulkRange(rd, rn)
	o.release(rd)
	rs := o.read(src)
	sa := o.bulkRange(rs, rn)
	o.release(rs)
	// The registers read may be any of the three arguments': they go through slots.
	k := o.newSlot()
	o.store(vreg(sa), o.slot(k), 64)
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(rn)), opScratch))
	o.mov(raxVReg, vreg(da))
	o.load(rbxVReg, o.slot(k), 64)
	o.mov(rcxVReg, opScratch)
	o.load(opScratch, o.mem(execCtxArgVReg, nativeapi.ExecutionContextOffsetMemmoveAddress.I64()), 64)
	o.m.maxRequiredStackSizeForCalls = max(o.m.maxRequiredStackSizeForCalls, 16)
	o.emit(m.allocateInstr().asCallIndirect(newOperandReg(opScratch), goCallABI))
	o.restoreCallerSaved(false)
	o.goCall = false
}

// memoryFill stores the byte n times from the address, eight at a time and then one at a time.
func (o *onePass) memoryFill() {
	m := o.m
	n, v, at := o.pop(), o.pop(), o.pop()
	rn, rv, ra := o.read(n), o.read(v), o.read(at)
	p := o.bulkRange(ra, rn)
	o.release(ra)
	// opScratch = the count left; rax = the byte, in all eight.
	o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(rn)), opScratch))
	o.release(rn)
	o.emit(m.allocateInstr().asMovzxRmR(extModeBQ, newOperandReg(vreg(rv)), raxVReg))
	o.release(rv)
	t := o.temp(false)
	o.constant(vreg(t), 0x0101010101010101, true)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeMul, newOperandReg(vreg(t)), raxVReg, true))
	o.release(t)
	words, bytes, tail, done := o.newLabel(), o.newLabel(), o.newLabel(), o.newLabel()
	o.place(words)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(8), opScratch, true))
	o.jmpIf(condB, bytes)
	o.store(raxVReg, o.mem(vreg(p), 0), 64)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandImm32(8), vreg(p), true))
	o.jmp(words)
	o.place(bytes)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandImm32(8), opScratch, true))
	o.place(tail)
	o.emit(m.allocateInstr().asCmpRmiR(false, newOperandReg(opScratch), opScratch, true))
	o.jmpIf(condZ, done)
	o.store(raxVReg, o.mem(vreg(p), 0), 8)
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeAdd, newOperandImm32(1), vreg(p), true))
	o.emit(m.allocateInstr().asAluRmiR(aluRmiROpcodeSub, newOperandImm32(1), opScratch, true))
	o.jmp(tail)
	o.place(done)
	o.release(p)
}

// signedImm is a constant entry's value, an i32's sign-extended.
func signedImm(e opEntry) int64 {
	if e.is64 {
		return e.imm
	}
	return int64(int32(e.imm))
}

// immOf is a constant entry's value, an i32's zero-extended.
func immOf(e opEntry) uint64 {
	if e.is64 {
		return uint64(e.imm)
	}
	return uint64(uint32(e.imm))
}

func (o *onePass) shiftImm(op shiftROp, n uint64, r regalloc.VReg, is64 bool) {
	o.emit(o.m.allocateInstr().asShiftR(op, newOperandImm32(uint32(n)), r, is64))
}

func (o *onePass) alu(op aluRmiROpcode, src, dst regalloc.VReg, is64 bool) {
	o.emit(o.m.allocateInstr().asAluRmiR(op, newOperandReg(src), dst, is64))
}

// mulConst multiplies r by d, through opScratch if d is no immediate.
func (o *onePass) mulConst(r regalloc.VReg, d uint64, is64 bool) {
	if !is64 || d <= math.MaxInt32 {
		o.emit(o.m.allocateInstr().asImulImm(newOperandReg(r), uint32(d), r, is64))
		return
	}
	o.constant(opScratch, int64(d), true)
	o.alu(aluRmiROpcodeMul, opScratch, r, true)
}

// offRdx takes rdx for an instruction that writes it, and returns r, a register the caller owns, moved
// off it if it was there.
func (o *onePass) offRdx(r regalloc.RealReg) regalloc.RealReg {
	o.claim(rdx)
	if r != rdx {
		return r
	}
	t := o.temp(false)
	o.mov(vreg(t), rdxVReg)
	return t
}

// udivConst divides a, unsigned, by d, a constant other than zero, or takes its remainder, with shifts
// and multiplications: a divide instruction takes several times as long. See frontend.lowerDivByConst.
func (o *onePass) udivConst(a opEntry, d uint64, is64, rem bool) {
	m := o.m
	width := uint64(32)
	if is64 {
		width = 64
	}
	switch {
	case d == 1 && rem:
		if e := a; e.kind == opReg {
			o.release(e.reg)
		}
		o.push(opEntry{kind: opConst, is64: is64})
		return
	case d == 1:
		o.push(a)
		return
	case d&(d-1) == 0:
		// A remainder keeps the low bits, which two shifts do whatever the mask's width.
		r := o.writable(a)
		n := uint64(bits.TrailingZeros64(d))
		if rem {
			o.shiftImm(shiftROpShiftLeft, width-n, vreg(r), is64)
			o.shiftImm(shiftROpShiftRightLogical, width-n, vreg(r), is64)
		} else {
			o.shiftImm(shiftROpShiftRightLogical, n, vreg(r), is64)
		}
		o.pushReg(r, is64)
		return
	case d > 1<<(width-1):
		// The quotient is one when x reaches d and zero otherwise.
		x := o.read(a)
		r := o.temp(false)
		if rem {
			o.mov(vreg(r), vreg(x))
			o.mov(opScratch, vreg(x))
			o.constant(raxVReg, int64(d), is64)
			o.alu(aluRmiROpcodeSub, raxVReg, opScratch, is64)
			o.emit(m.allocateInstr().asCmove(condNB, newOperandReg(opScratch), vreg(r), is64))
		} else {
			o.constant(opScratch, int64(d), is64)
			o.emit(m.allocateInstr().asCmpRmiR(true, newOperandReg(opScratch), vreg(x), is64))
			o.emit(m.allocateInstr().asSetcc(condNB, vreg(r)))
			o.emit(m.allocateInstr().asMovzxRmR(extModeBQ, newOperandReg(vreg(r)), vreg(r)))
		}
		o.release(x)
		o.pushReg(r, is64)
		return
	case !is64:
		// Granlund and Montgomery's round-up method, with l = ⌈log2 d⌉ and m = ⌊2^(32+l)/d⌋ - 2^32 + 1:
		// t = x·m >> 32, which one 64-bit multiplication makes, and the quotient is (t + (x-t)/2) >> (l-1).
		x := o.read(a)
		r := o.temp(false)
		l := uint64(bits.Len64(d - 1))
		mg := uint64(1)<<(32+l)/d - 1<<32 + 1
		o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(x)), vreg(r)))
		o.mulConst(vreg(r), mg, true)
		o.shiftImm(shiftROpShiftRightLogical, 32, vreg(r), true)
		o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(x)), opScratch))
		o.alu(aluRmiROpcodeSub, vreg(r), opScratch, true)
		o.shiftImm(shiftROpShiftRightLogical, 1, opScratch, true)
		o.alu(aluRmiROpcodeAdd, opScratch, vreg(r), true)
		o.shiftImm(shiftROpShiftRightLogical, l-1, vreg(r), true)
		if rem {
			o.emit(m.allocateInstr().asImulImm(newOperandReg(vreg(r)), uint32(d), opScratch, false))
			o.mov(vreg(r), vreg(x))
			o.alu(aluRmiROpcodeSub, opScratch, vreg(r), false)
		}
		o.release(x)
		o.pushReg(r, false)
		return
	}
	x := o.offRdx(o.writable(a))
	r := o.udiv64(x, d, rem)
	o.pushReg(r, true)
}

// udiv64 returns a temporary holding the unsigned quotient, or remainder, of x by d, a constant neither a
// power of two nor above 2^63, by Granlund and Montgomery's round-up method: with s = ⌈log2 d⌉ and
// m = ⌊2^(64+s)/d⌋ - 2^64 + 1, t = mulhi(m, x) and the quotient is (t + (x-t)/2) >> (s-1). rdx is taken,
// for mul, and x is a temporary other than rdx, which it consumes.
func (o *onePass) udiv64(x regalloc.RealReg, d uint64, rem bool) regalloc.RealReg {
	m := o.m
	sh := uint64(bits.Len64(d - 1))
	quo, _ := bits.Div64(1<<sh-d, 0, d)
	o.mov(raxVReg, vreg(x))
	o.constant(opScratch, int64(quo+1), true)
	o.emit(m.allocateInstr().asMulHi(newOperandReg(opScratch), false, true))
	o.mov(opScratch, vreg(x))
	o.alu(aluRmiROpcodeSub, rdxVReg, opScratch, true)
	o.shiftImm(shiftROpShiftRightLogical, 1, opScratch, true)
	o.alu(aluRmiROpcodeAdd, opScratch, rdxVReg, true)
	o.shiftImm(shiftROpShiftRightLogical, sh-1, rdxVReg, true)
	if !rem {
		o.release(x)
		return rdx
	}
	o.mulConst(rdxVReg, d, true)
	o.alu(aluRmiROpcodeSub, rdxVReg, vreg(x), true)
	o.release(rdx)
	return x
}

// sdivConst divides a, signed, by d, a constant neither zero nor minus one, sign-extended, or takes its
// remainder: see udivConst.
func (o *onePass) sdivConst(a opEntry, d int64, is64, rem bool) {
	m := o.m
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
	switch {
	case ad == 1 && rem:
		if a.kind == opReg {
			o.release(a.reg)
		}
		o.push(opEntry{kind: opConst, is64: is64})
	case ad == 1:
		// d is 1: -1 is excluded.
		o.push(a)
	case ad&(ad-1) == 0:
		// A shift rounds towards minus infinity, so a negative x is biased by |d|-1 first, to round
		// towards zero instead.
		x := o.read(a)
		r := o.temp(false)
		n := uint64(bits.TrailingZeros64(ad))
		o.mov(opScratch, vreg(x))
		o.shiftImm(shiftROpShiftRightArithmetic, width-1, opScratch, is64)
		o.shiftImm(shiftROpShiftRightLogical, width-n, opScratch, is64)
		o.mov(vreg(r), vreg(x))
		o.alu(aluRmiROpcodeAdd, opScratch, vreg(r), is64)
		if rem {
			o.shiftImm(shiftROpShiftLeft, width-n, vreg(r), is64)
			o.shiftImm(shiftROpShiftRightLogical, width-n, vreg(r), is64)
			o.alu(aluRmiROpcodeSub, opScratch, vreg(r), is64)
		} else {
			o.shiftImm(shiftROpShiftRightArithmetic, n, vreg(r), is64)
			if d < 0 {
				o.emit(m.allocateInstr().asNeg(newOperandReg(vreg(r)), is64))
			}
		}
		o.release(x)
		o.pushReg(r, is64)
	case !is64:
		// The high half of x times d's magic number, corrected by x when their signs disagree, shifted,
		// and one more when negative to round towards zero (Warren, "Hacker's Delight", 10-4).
		x := o.read(a)
		r := o.temp(false)
		mg, sh := nativeapi.MagicS32(int32(d))
		o.emit(m.allocateInstr().asMovsxRmR(extModeLQ, newOperandReg(vreg(x)), vreg(r)))
		o.emit(m.allocateInstr().asImulImm(newOperandReg(vreg(r)), uint32(mg), vreg(r), true))
		if d > 0 && mg < 0 || d < 0 && mg > 0 {
			o.shiftImm(shiftROpShiftRightArithmetic, 32, vreg(r), true)
			aop := aluRmiROpcodeAdd
			if d < 0 {
				aop = aluRmiROpcodeSub
			}
			o.alu(aop, vreg(x), vreg(r), false)
			if sh > 0 {
				o.shiftImm(shiftROpShiftRightArithmetic, uint64(sh), vreg(r), false)
			}
		} else {
			o.shiftImm(shiftROpShiftRightArithmetic, 32+uint64(sh), vreg(r), true)
		}
		o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(r)), opScratch))
		o.shiftImm(shiftROpShiftRightLogical, 31, opScratch, false)
		o.alu(aluRmiROpcodeAdd, opScratch, vreg(r), false)
		if rem {
			o.emit(m.allocateInstr().asImulImm(newOperandReg(vreg(r)), uint32(d), opScratch, false))
			o.emit(m.allocateInstr().asMovzxRmR(extModeLQ, newOperandReg(vreg(x)), vreg(r)))
			o.alu(aluRmiROpcodeSub, opScratch, vreg(r), false)
		}
		o.release(x)
		o.pushReg(r, false)
	default:
		// |x| divided by |d|, unsigned, then the signs: a quotient is negative when exactly one of them
		// is, and a remainder takes the dividend's sign.
		x := o.offRdx(o.read(a))
		sign := o.temp(false)
		o.mov(vreg(sign), vreg(x))
		o.shiftImm(shiftROpShiftRightArithmetic, 63, vreg(sign), true)
		r := o.temp(false)
		o.mov(vreg(r), vreg(x))
		o.release(x)
		o.alu(aluRmiROpcodeXor, vreg(sign), vreg(r), true)
		o.alu(aluRmiROpcodeSub, vreg(sign), vreg(r), true)
		var q regalloc.RealReg
		if ad > 1<<63 {
			// |d| is 2^63, a power of two: handled above. Anything larger is no |int64|.
			panic("BUG")
		}
		q = o.udiv64(r, ad, rem)
		if !rem && d < 0 {
			o.emit(m.allocateInstr().asNot(newOperandReg(vreg(sign)), true))
		}
		o.alu(aluRmiROpcodeXor, vreg(sign), vreg(q), true)
		o.alu(aluRmiROpcodeSub, vreg(sign), vreg(q), true)
		o.release(sign)
		o.pushReg(q, true)
	}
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

// hoistConsts makes the constants of loop k, the k-th to start, in spare registers ahead of it, as many as
// there are spare: only r12, which a call keeps, if the loop calls.
func (o *onePass) hoistConsts(k int, calls bool) {
	for _, c := range o.LoopConsts {
		if c.Loop != k || o.hoistedReg(opEntry{kind: opConst, imm: c.Imm, is64: c.Is64}) != regalloc.RealRegInvalid {
			continue
		}
		// A caller-saved register first, which costs the prologue nothing, where no call takes it.
		reg := regalloc.RealRegInvalid
		if !calls {
			for _, r := range onePassLocals {
				if o.spare.has(r) {
					reg = r
					break
				}
			}
		}
		if reg == regalloc.RealRegInvalid && o.spare.has(r12) {
			reg = r12
			o.calleeSaved = o.calleeSaved.add(r12)
		}
		if reg == regalloc.RealRegInvalid {
			return
		}
		o.spare = o.spare.remove(reg)
		o.constant(vreg(reg), c.Imm, c.Is64)
		o.hoisted = append(o.hoisted, hoistedConst{imm: c.Imm, is64: c.Is64, reg: reg})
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

// selectBranchMinCost is the least work, as workCost counts it, selectIntoLocal branches around: below it, a
// conditional move does it for less than a branch the predictor might miss. See frontend.sinkSelect.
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
		// x86's two-operand instructions read their destination as well, so Defs leaves it out.
		def := regalloc.RealRegInvalid
		switch {
		case (i.kind == aluRmiR || i.kind == shiftR) && i.op2.kind == operandKindReg:
			def = i.op2.reg().RealReg()
		case (i.kind == not || i.kind == neg) && i.op1.kind == operandKindReg:
			def = i.op1.reg().RealReg()
		default:
			for _, d := range i.Defs(&o.regBuf) {
				def = d.RealReg()
			}
		}
		if def == regalloc.RealRegInvalid || !need.has(def) {
			continue
		}
		need = need.remove(def)
		switch {
		case i.kind == imulImm, i.kind == aluRmiR && aluRmiROpcode(i.u1) == aluRmiROpcodeMul:
			cost += 4
		case i.kind == aluRmiR, i.kind == shiftR, i.kind == lea, i.kind == not, i.kind == neg:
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
// value, as a branch around the move of the other into x, when that other took work enough to make
// skipping it worth a branch: see frontend.sinkSelect. c is the flags' condition for v1.
func (o *onePass) selectIntoLocal(a, b opEntry, c cond) bool {
	if o.PC >= len(o.Body) {
		return false
	}
	op := o.Body[o.PC]
	if op != wasm.OpcodeLocalSet && op != wasm.OpcodeLocalTee {
		return false
	}
	pc := o.PC
	o.PC++
	x, _ := o.U32()
	isX := func(e opEntry) bool { return e.kind == opLocalRef && e.idx == int64(x) }
	var work opEntry
	var when cond
	switch {
	case isX(b) && !isX(a):
		work, when = a, c
	case isX(a) && !isX(b):
		work, when = b, c.invert()
	default:
		o.PC = pc
		return false
	}
	if work.kind != opReg || o.workCost(work.reg) < selectBranchMinCost {
		o.PC = pc
		return false
	}
	// Nothing on the way to the branch writes the flags: moves and loads only.
	o.spillLocalRefs(int64(x))
	skip := o.newLabel()
	o.jmpIf(when.invert(), skip)
	if l := &o.locals[x]; l.reg != regalloc.RealRegInvalid {
		o.mov(vreg(l.reg), vreg(work.reg))
	} else {
		o.store(vreg(work.reg), o.slot(l.slot), 64)
	}
	o.place(skip)
	o.release(work.reg)
	if op == wasm.OpcodeLocalTee {
		o.push(opEntry{kind: opLocalRef, is64: o.locals[x].is64, fp: o.locals[x].fp, idx: int64(x)})
	}
	return true
}

// overwriteTarget is where overwrite had an instruction put its result: local, if not -1, and then
// whether a local.tee rather than a local.set took it there.
type overwriteTarget struct {
	local int64
	tee   bool
}

// overwrite returns the register an instruction that overwrites a's value is to write: a's local's own,
// when a is a local in a register and a local.set or local.tee of it comes next, which it then takes the
// place of, or else a temporary holding a's value. result pushes what the instruction made.
func (o *onePass) overwrite(a opEntry) (regalloc.RealReg, overwriteTarget) {
	if a.kind == opLocalRef && o.locals[a.idx].reg != regalloc.RealRegInvalid && o.nextSets(a.idx) {
		tee := o.Body[o.PC] == wasm.OpcodeLocalTee
		o.PC++
		o.U32()
		// Whatever on the stack reads the local reads it before the instruction changes it.
		o.spillLocalRefs(a.idx)
		return o.locals[a.idx].reg, overwriteTarget{local: a.idx, tee: tee}
	}
	return o.writable(a), overwriteTarget{local: -1}
}

// nextSets is whether the next instruction is a local.set or local.tee of local l.
func (o *onePass) nextSets(l int64) bool {
	if o.PC >= len(o.Body) || o.Body[o.PC] != wasm.OpcodeLocalSet && o.Body[o.PC] != wasm.OpcodeLocalTee {
		return false
	}
	pc := o.PC
	o.PC++
	x, _ := o.U32()
	o.PC = pc
	return int64(x) == l
}

// result pushes the value an instruction left in d, the register overwrite returned with t.
func (o *onePass) result(d regalloc.RealReg, t overwriteTarget, is64 bool) {
	switch {
	case t.local < 0:
		o.pushReg(d, is64)
	case t.tee:
		o.push(opEntry{kind: opLocalRef, is64: is64, fp: isFloat(d), idx: t.local})
	}
}

// leaAdd compiles a + b, where a is a local in a register, which an add would have to copy first, as a
// lea into a temporary: b's own, if b is in one. It reports whether a and b are such.
func (o *onePass) leaAdd(a, b opEntry, is64 bool) bool {
	if a.kind != opLocalRef || o.locals[a.idx].reg == regalloc.RealRegInvalid {
		return false
	}
	if o.nextSets(a.idx) {
		// overwrite adds in place.
		return false
	}
	base := vreg(o.locals[a.idx].reg)
	var am *amode
	d := regalloc.RealRegInvalid
	switch {
	case b.kind == opConst && cheapConst(b.imm, is64):
		am = o.mem(base, b.imm)
	case b.kind == opReg:
		am, d = o.m.newAmodeRegRegShift(0, base, vreg(b.reg), 0), b.reg
	case b.kind == opLocalRef && o.locals[b.idx].reg != regalloc.RealRegInvalid:
		am = o.m.newAmodeRegRegShift(0, base, vreg(o.locals[b.idx].reg), 0)
	default:
		return false
	}
	if d == regalloc.RealRegInvalid {
		d = o.temp(false)
	}
	o.emit(o.m.allocateInstr().asLEA(newOperandMem(am), vreg(d), is64))
	o.pushReg(d, is64)
	return true
}
