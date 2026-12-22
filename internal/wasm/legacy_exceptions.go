package wasm

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/leb128"
)

// errLegacyExceptions is what function validation returns at the first instruction of the legacy
// exception-handling proposal it meets: try, catch, catch_all, rethrow or delegate. Such a body is
// translated to try_table and throw_ref, and validated again.
var errLegacyExceptions = errors.New("legacy exception handling instruction")

// legacyTranslator rewrites function bodies that use the legacy exception-handling instructions into
// the exnref form, as binaryen's wasm-opt --translate-to-exnref does, so both engines have one
// exception path. A first walk records each try's catch clauses, rethrows and delegates, which a
// try_table must know up front, and a second writes the body:
//
//	try bt B catch $t H1 catch_all H2 end
//
// becomes
//
//	block bt
//	  block (param P) (result exnref)
//	    block (param P) (result T exnref)
//	      try_table bt (catch_ref $t 0) (catch_all_ref 1) B end
//	      br 2
//	    end
//	    local.set $exn  block (param T) (result R) H1 end  br 1
//	  end
//	  local.set $exn  H2
//	end
//
// where rethrow is local.get $exn, throw_ref, and a clause no rethrow names uses catch or catch_all
// and keeps no exnref. try B delegate l is a try_table whose catch_all_ref goes to a block opened
// at the start of the innermost body, at or outside label l, that catches or delegates, and throws
// the exception again at that block's end; that is the function's body, which rethrows to the
// caller, when no such body exists. A delegate that would rethrow into the body it is already in
// is a plain block, as is a try with no clause.
type legacyTranslator struct {
	m        *Module
	tags     []Index
	features api.CoreFeatures
	br       *bytes.Reader

	body    []byte
	results []ValueType
	tries   []legacyTry
	frames  []legacyFrame
	out     []byte
	scratch []ValueType

	// emit is unset for the first walk, set for the second.
	emit bool
	// next is the index in tries of the next try or try_table the second walk opens.
	next int32
	// labels is how many labels are open in out.
	labels int
	// funcPad is set when a delegate rethrows to the caller.
	funcPad bool
	// exnBase is the first exnref local, and exnLocals how many there are: one per nesting depth of
	// the tries a rethrow names.
	exnBase, exnLocals uint32
}

// legacyTry is a legacy try, or a try_table, of the body being translated.
type legacyTry struct {
	clauses []legacyClause
	// outer is the innermost try or try_table whose body holds this one, or -1.
	outer int32
	// delegateTo is, for a try ending in delegate, the try or try_table whose body the exception is
	// thrown again in, or -1 for the caller. The first walk sets it to the innermost one at or
	// outside the delegate's label, and the second to the innermost of those that handles.
	delegateTo int32
	// depth is how many legacy tries hold this one: the exnref local its catch clauses use.
	depth uint32
	// padLabel is the output label that delegates to this body branch to.
	padLabel int
	tryTable bool
	delegate bool
	// handles is set when an exception thrown in the body is caught or delegated there.
	handles bool
	// pad is set when a delegate throws an exception again in this body.
	pad bool
}

type legacyClause struct {
	tag Index
	all bool
	// ref is set when a rethrow names the clause: its exnref is kept in a local.
	ref bool
}

type legacyFrame struct {
	bt *FunctionType
	// try is the index in tries of a try or try_table, -1 for any other block and the function.
	try int32
	// label is the output label a branch to this frame takes.
	label int
	// clause is the catch clause whose handler is being walked.
	clause   int
	catching bool
}

// translate rewrites code, whose body uses the legacy exception-handling instructions, to try_table
// and throw_ref.
func (x *legacyTranslator) translate(code *Code, ft *FunctionType) error {
	x.body, x.results = code.Body, ft.Results
	x.tries, x.funcPad, x.exnLocals = x.tries[:0], false, 0
	x.exnBase = uint32(len(ft.Params) + len(code.LocalTypes))
	x.emit = false
	if err := x.walk(); err != nil {
		return err
	}
	for i := range x.tries {
		t := &x.tries[i]
		switch {
		case t.tryTable:
		case t.delegate:
			target := x.handler(t.delegateTo)
			if x.handler(t.outer) != target {
				t.handles = true
				if target < 0 {
					x.funcPad = true
				} else {
					x.tries[target].pad = true
				}
			}
			t.delegateTo = target
		default:
			t.handles = len(t.clauses) > 0
		}
	}
	x.emit, x.out = true, make([]byte, 0, len(x.body)+len(x.body)/4)
	if err := x.walk(); err != nil {
		return err
	}
	code.Body = x.out
	locals := code.LocalTypes[:len(code.LocalTypes):len(code.LocalTypes)]
	for range x.exnLocals {
		locals = append(locals, ValueTypeExnref)
	}
	code.LocalTypes = locals
	// The hints locate instructions by their offset in the body they were given for.
	code.BranchHints = nil
	return nil
}

// handler returns the innermost of try t and the tries whose bodies hold it that handles, or -1.
func (x *legacyTranslator) handler(t int32) int32 {
	for t >= 0 && !x.tries[t].handles {
		t = x.tries[t].outer
	}
	return t
}

// innermostBody returns the innermost try or try_table, at or outside frame i, whose body is open.
func (x *legacyTranslator) innermostBody(i int) int32 {
	for ; i >= 0; i-- {
		if f := &x.frames[i]; f.try >= 0 && !f.catching {
			return f.try
		}
	}
	return -1
}

func (x *legacyTranslator) walk() error {
	body := x.body
	x.frames = append(x.frames[:0], legacyFrame{try: -1})
	x.labels, x.next = 1, 0
	if x.emit && x.funcPad {
		x.out = append(x.out, OpcodeBlock, byte(ValueTypeExnref), OpcodeBlock)
		x.appendBlockType(nil, x.results)
		x.labels = 3
	}
	for pc := 0; pc < len(body); {
		if len(x.frames) == 0 {
			return errors.New("instructions after the end of the function")
		}
		start, op := pc, body[pc]
		var err error
		switch op {
		case OpcodeBlock, OpcodeLoop, OpcodeIf:
			var bt *FunctionType
			if bt, pc, err = x.blockType(pc + 1); err != nil {
				return err
			}
			x.copy(start, pc)
			x.labels++
			x.push(-1, bt)
		case OpcodeLegacyTry:
			var bt *FunctionType
			if bt, pc, err = x.blockType(pc + 1); err != nil {
				return err
			}
			x.openTry(bt, body[start+1:pc])
		case OpcodeTryTable:
			pc, err = x.tryTable(pc)
		case OpcodeLegacyCatch, OpcodeLegacyCatchAll:
			pc, err = x.catch(pc)
		case OpcodeLegacyDelegate:
			pc, err = x.delegate(pc)
		case OpcodeLegacyRethrow:
			var f *legacyFrame
			if f, pc, err = x.label(pc + 1); err != nil {
				return err
			}
			if f.try < 0 || !f.catching {
				return errors.New("invalid rethrow label")
			}
			t := &x.tries[f.try]
			if x.emit {
				x.out = append(x.out, OpcodeLocalGet)
				x.out = append(x.out, leb128.EncodeUint32(x.exnBase+t.depth)...)
				x.out = append(x.out, OpcodeThrowRef)
			} else {
				t.clauses[len(t.clauses)-1].ref = true
				x.exnLocals = max(x.exnLocals, t.depth+1)
			}
		case OpcodeEnd:
			x.end()
			pc++
		case OpcodeBr, OpcodeBrIf, OpcodeBrOnNull, OpcodeBrOnNonNull:
			x.copy(pc, pc+1)
			pc, err = x.branch(pc + 1)
		case OpcodeBrTable:
			var n uint32
			if n, pc, err = x.u32(pc + 1); err != nil {
				return err
			}
			x.copy(start, pc)
			for i := uint32(0); i <= n && err == nil; i++ {
				pc, err = x.branch(pc)
			}
		case OpcodeGCPrefix:
			var sub uint32
			if sub, pc, err = x.u32(pc + 1); err != nil {
				return err
			}
			if sub > 0xff || byte(sub) != OpcodeGCBrOnCast && byte(sub) != OpcodeGCBrOnCastFail {
				pc, err = skipGCImmediates(body, pc, sub)
				x.copy(start, pc)
				break
			}
			if pc >= len(body) {
				return errors.New("unexpected end of br_on_cast")
			}
			x.copy(start, pc+1)
			if pc, err = x.branch(pc + 1); err != nil {
				return err
			}
			start = pc
			if pc, err = skipLEB(body, pc); err == nil {
				pc, err = skipLEB(body, pc)
			}
			x.copy(start, pc)
		default:
			pc, err = skipInstruction(body, pc)
			x.copy(start, pc)
		}
		if err != nil {
			return err
		}
	}
	if len(x.frames) != 0 {
		return errors.New("function body must end with END opcode")
	}
	return nil
}

func (x *legacyTranslator) copy(from, to int) {
	if x.emit {
		x.out = append(x.out, x.body[from:to]...)
	}
}

func (x *legacyTranslator) push(try int32, bt *FunctionType) *legacyFrame {
	x.frames = append(x.frames, legacyFrame{try: try, bt: bt, label: x.labels - 1})
	return &x.frames[len(x.frames)-1]
}

func (x *legacyTranslator) open(bt []byte) {
	x.out = append(x.out, OpcodeBlock)
	x.out = append(x.out, bt...)
	x.labels++
}

func (x *legacyTranslator) close() {
	x.out = append(x.out, OpcodeEnd)
	x.labels--
}

// branchTo appends the depth of the output label to.
func (x *legacyTranslator) branchTo(to int) {
	x.out = append(x.out, leb128.EncodeUint32(uint32(x.labels-1-to))...)
}

// newTry returns the index in tries of the try or try_table opening now.
func (x *legacyTranslator) newTry(tryTable bool) int32 {
	if x.emit {
		x.next++
		return x.next - 1
	}
	var depth uint32
	for i := range x.frames {
		if t := x.frames[i].try; t >= 0 && !x.tries[t].tryTable {
			depth++
		}
	}
	x.tries = append(x.tries, legacyTry{outer: x.innermostBody(len(x.frames) - 1), delegateTo: -1, depth: depth, tryTable: tryTable})
	return int32(len(x.tries) - 1)
}

func (x *legacyTranslator) openTry(bt *FunctionType, btBytes []byte) {
	t := x.newTry(false)
	if !x.emit {
		x.push(t, bt)
		return
	}
	info := &x.tries[t]
	switch {
	case !info.handles:
		x.open(btBytes)
		x.push(t, bt)
	case info.delegate:
		pad := x.padLabel(info.delegateTo)
		x.out = append(x.out, OpcodeTryTable)
		x.out = append(x.out, btBytes...)
		x.out = append(x.out, 1, CatchKindCatchAllRef)
		x.branchTo(pad)
		x.labels++
		x.push(t, bt)
		x.openPad(info, bt, btBytes)
	default:
		x.open(btBytes)
		outer := x.labels - 1
		n := len(info.clauses)
		for i := n - 1; i >= 0; i-- {
			x.out = append(x.out, OpcodeBlock)
			x.appendBlockType(bt.Params, x.landing(info.clauses[i]))
			x.labels++
		}
		x.out = append(x.out, OpcodeTryTable)
		x.out = append(x.out, btBytes...)
		x.out = append(x.out, leb128.EncodeUint32(uint32(n))...)
		for i, c := range info.clauses {
			switch {
			case c.all && c.ref:
				x.out = append(x.out, CatchKindCatchAllRef)
			case c.all:
				x.out = append(x.out, CatchKindCatchAll)
			case c.ref:
				x.out = append(x.out, CatchKindCatchRef)
			default:
				x.out = append(x.out, CatchKindCatch)
			}
			if !c.all {
				x.out = append(x.out, leb128.EncodeUint32(c.tag)...)
			}
			x.out = append(x.out, leb128.EncodeUint32(uint32(i))...)
		}
		x.labels++
		x.push(t, bt).label = outer
		x.openPad(info, bt, btBytes)
	}
}

// landing returns the results of the block catch clause c lands on: the tag's values, then the
// exnref if a rethrow names the clause.
func (x *legacyTranslator) landing(c legacyClause) []ValueType {
	x.scratch = x.scratch[:0]
	if !c.all {
		x.scratch = append(x.scratch, x.m.TypeSection[x.tags[c.tag]].Params...)
	}
	if c.ref {
		x.scratch = append(x.scratch, ValueTypeExnref)
	}
	return x.scratch
}

func (x *legacyTranslator) padLabel(t int32) int {
	if t < 0 {
		return 1
	}
	return x.tries[t].padLabel
}

// openPad opens, if a delegate throws an exception again in the body of info, the block it branches
// to, and in it a block of the body's type.
func (x *legacyTranslator) openPad(info *legacyTry, bt *FunctionType, btBytes []byte) {
	if !info.pad {
		return
	}
	x.out = append(x.out, OpcodeBlock)
	x.scratch = append(x.scratch[:0], ValueTypeExnref)
	x.appendBlockType(bt.Params, x.scratch)
	x.labels++
	info.padLabel = x.labels - 1
	x.open(btBytes)
}

// closePad closes what openPad opened: the body's results go to the output label exit, and an
// exception delegated to the pad is thrown again.
func (x *legacyTranslator) closePad(info *legacyTry, exit int) {
	if !info.pad {
		return
	}
	x.close()
	x.out = append(x.out, OpcodeBr)
	x.branchTo(exit)
	x.close()
	x.out = append(x.out, OpcodeThrowRef)
}

func (x *legacyTranslator) tryTable(pc int) (int, error) {
	start := pc
	bt, pc, err := x.blockType(pc + 1)
	if err != nil {
		return 0, err
	}
	btBytes := x.body[start+1 : pc]
	var n uint32
	if n, pc, err = x.u32(pc); err != nil {
		return 0, err
	}
	x.copy(start, pc)
	for range n {
		if pc >= len(x.body) {
			return 0, errors.New("unexpected end of try_table")
		}
		kind := x.body[pc]
		start = pc
		pc++
		switch kind {
		case CatchKindCatch, CatchKindCatchRef:
			if pc, err = skipLEB(x.body, pc); err != nil {
				return 0, err
			}
		case CatchKindCatchAll, CatchKindCatchAllRef:
		default:
			return 0, fmt.Errorf("invalid catch kind: %#x", kind)
		}
		x.copy(start, pc)
		if pc, err = x.branch(pc); err != nil {
			return 0, err
		}
	}
	t := x.newTry(true)
	if !x.emit {
		x.tries[t].handles = n > 0
	}
	x.labels++
	x.push(t, bt)
	if x.emit {
		x.openPad(&x.tries[t], bt, btBytes)
	}
	return pc, nil
}

func (x *legacyTranslator) catch(pc int) (int, error) {
	f := &x.frames[len(x.frames)-1]
	if f.try < 0 || x.tries[f.try].tryTable {
		return 0, errors.New("catch outside of a try")
	}
	info := &x.tries[f.try]
	all := x.body[pc] == OpcodeLegacyCatchAll
	pc++
	if !x.emit {
		if n := len(info.clauses); n > 0 && info.clauses[n-1].all {
			return 0, errors.New("catch after catch_all")
		}
		c := legacyClause{all: all}
		if !all {
			var err error
			if c.tag, pc, err = x.u32(pc); err != nil {
				return 0, err
			}
			if c.tag >= uint32(len(x.tags)) {
				return 0, fmt.Errorf("unknown tag %d", c.tag)
			}
		}
		info.clauses = append(info.clauses, c)
		f.catching = true
		return pc, nil
	}
	if !all {
		var err error
		if pc, err = skipLEB(x.body, pc); err != nil {
			return 0, err
		}
	}
	if !f.catching {
		x.closePad(info, f.label)
		x.close()
		x.out = append(x.out, OpcodeBr)
		x.branchTo(f.label)
		f.catching = true
	} else {
		x.endHandler(f)
		f.clause++
	}
	c := info.clauses[f.clause]
	x.close()
	if c.ref {
		x.out = append(x.out, OpcodeLocalSet)
		x.out = append(x.out, leb128.EncodeUint32(x.exnBase+info.depth)...)
	}
	if f.clause < len(info.clauses)-1 {
		x.out = append(x.out, OpcodeBlock)
		x.scratch = x.scratch[:0]
		if !c.all {
			x.scratch = append(x.scratch, x.m.TypeSection[x.tags[c.tag]].Params...)
		}
		x.appendBlockType(x.scratch, f.bt.Results)
		x.labels++
	}
	return pc, nil
}

// endHandler ends the handler of the clause f is in, unless it is the last, which falls through to the
// end of the try.
func (x *legacyTranslator) endHandler(f *legacyFrame) {
	if f.clause < len(x.tries[f.try].clauses)-1 {
		x.close()
		x.out = append(x.out, OpcodeBr)
		x.branchTo(f.label)
	}
}

func (x *legacyTranslator) delegate(pc int) (int, error) {
	f := x.frames[len(x.frames)-1]
	if f.try < 0 || x.tries[f.try].tryTable || f.catching {
		return 0, errors.New("delegate outside of a try")
	}
	l, pc, err := x.u32(pc + 1)
	if err != nil {
		return 0, err
	}
	x.frames = x.frames[:len(x.frames)-1]
	target := len(x.frames) - 1 - int(l)
	if l >= uint32(len(x.frames)) {
		return 0, fmt.Errorf("unknown label %d", l)
	}
	info := &x.tries[f.try]
	if !x.emit {
		info.delegate = true
		info.delegateTo = x.innermostBody(target)
		return pc, nil
	}
	if info.handles {
		x.closePad(info, f.label)
	}
	x.close()
	return pc, nil
}

func (x *legacyTranslator) end() {
	f := x.frames[len(x.frames)-1]
	x.frames = x.frames[:len(x.frames)-1]
	if !x.emit {
		return
	}
	switch {
	case f.try >= 0 && f.catching:
		x.endHandler(&f)
	case f.try >= 0:
		x.closePad(&x.tries[f.try], f.label)
	case len(x.frames) == 0 && x.funcPad:
		x.close()
		x.out = append(x.out, OpcodeReturn)
		x.close()
		x.out = append(x.out, OpcodeThrowRef)
	}
	x.close()
}

// label reads the label immediate at pc, and returns its frame and where the immediate ends.
func (x *legacyTranslator) label(pc int) (*legacyFrame, int, error) {
	l, pc, err := x.u32(pc)
	if err != nil {
		return nil, 0, err
	}
	if l >= uint32(len(x.frames)) {
		return nil, 0, fmt.Errorf("unknown label %d", l)
	}
	return &x.frames[len(x.frames)-1-int(l)], pc, nil
}

// branch reads the label immediate at pc and writes it for the output's labels.
func (x *legacyTranslator) branch(pc int) (int, error) {
	f, pc, err := x.label(pc)
	if err == nil && x.emit {
		x.branchTo(f.label)
	}
	return pc, err
}

func (x *legacyTranslator) u32(pc int) (uint32, int, error) {
	if pc >= len(x.body) {
		return 0, 0, errors.New("unexpected end of function body")
	}
	v, n, err := leb128.LoadUint32(x.body[pc:])
	return v, pc + int(n), err
}

func (x *legacyTranslator) blockType(pc int) (*FunctionType, int, error) {
	bt, n, err := decodeBlockTypeFast(x.m.TypeSection, x.body, uint64(pc), x.features, x.br)
	if err != nil {
		return nil, 0, fmt.Errorf("read block: %w", err)
	}
	return bt, pc + int(n), nil
}

// appendBlockType appends the block type of params to results: a value type where one will do,
// else the index of a function type, which is added to the type section if it has none.
func (x *legacyTranslator) appendBlockType(params, results []ValueType) {
	if len(params) == 0 {
		switch {
		case len(results) == 0:
			x.out = append(x.out, 0x40)
			return
		case len(results) == 1:
			if _, ok := fastBlockType(byte(results[0])); ok && results[0] < 0x80 {
				x.out = append(x.out, byte(results[0]))
				return
			}
		}
	}
	x.out = append(x.out, leb128.EncodeInt64(int64(x.m.functionTypeIndex(params, results)))...)
}

// functionTypeIndex returns the index of a final function type of params to results in its own rec
// group, which it appends to the type section if there is none.
func (m *Module) functionTypeIndex(params, results []ValueType) Index {
	for i := range m.TypeSection {
		t := &m.TypeSection[i]
		if t.CompositeKind == CompositeKindFunc && t.RecGroupSize <= 1 && !t.HasSupertype && !t.Extensible &&
			t.EqualsSignature(params, results) {
			return Index(i)
		}
	}
	i := Index(len(m.TypeSection))
	m.TypeSection = append(m.TypeSection, FunctionType{
		Params:         slices.Clone(params),
		Results:        slices.Clone(results),
		RecGroupSize:   1,
		CanonicalIndex: i,
	})
	t := &m.TypeSection[i]
	t.CacheNumInUint64()
	t.CacheKey()
	return i
}

func skipLEB(body []byte, pc int) (int, error) {
	for ; pc < len(body); pc++ {
		if body[pc] < 0x80 {
			return pc + 1, nil
		}
	}
	return 0, errors.New("unexpected end of function body")
}

func skipLEBs(body []byte, pc, n int) (int, error) {
	var err error
	for ; n > 0 && err == nil; n-- {
		pc, err = skipLEB(body, pc)
	}
	return pc, err
}

func skipBytes(body []byte, pc, n int) (int, error) {
	if pc+n > len(body) {
		return 0, errors.New("unexpected end of function body")
	}
	return pc + n, nil
}

func skipMemArg(body []byte, pc int) (int, error) {
	if pc >= len(body) {
		return 0, errors.New("unexpected end of function body")
	}
	align, n, err := leb128.LoadUint32(body[pc:])
	if err != nil {
		return 0, err
	}
	pc += int(n)
	if align&memArgMultiMemoryFlag != 0 {
		if pc, err = skipLEB(body, pc); err != nil {
			return 0, err
		}
	}
	return skipLEB(body, pc)
}

// skipInstruction returns where the instruction at body[pc] ends, for one that neither opens nor
// closes a block, nor names a label.
func skipInstruction(body []byte, pc int) (int, error) {
	op := body[pc]
	pc++
	switch {
	case op == OpcodeCall, op == OpcodeTailCallReturnCall, op == OpcodeThrow, op == OpcodeCallRef,
		op == OpcodeReturnCallRef, OpcodeLocalGet <= op && op <= OpcodeTableSet, op == OpcodeMemorySize,
		op == OpcodeMemoryGrow, op == OpcodeI32Const, op == OpcodeI64Const, op == OpcodeRefNull, op == OpcodeRefFunc:
		return skipLEB(body, pc)
	case op == OpcodeCallIndirect, op == OpcodeTailCallReturnCallIndirect:
		return skipLEBs(body, pc, 2)
	case OpcodeI32Load <= op && op <= OpcodeI64Store32:
		return skipMemArg(body, pc)
	case op == OpcodeF32Const:
		return skipBytes(body, pc, 4)
	case op == OpcodeF64Const:
		return skipBytes(body, pc, 8)
	case op == OpcodeTypedSelect:
		n, num, err := leb128.LoadUint32(body[min(pc, len(body)):])
		if err != nil {
			return 0, err
		}
		pc += int(num)
		for range n {
			if pc >= len(body) {
				return 0, errors.New("unexpected end of function body")
			}
			pc++
			if b := body[pc-1]; b == 0x63 || b == 0x64 {
				if pc, err = skipLEB(body, pc); err != nil {
					return 0, err
				}
			}
		}
		return pc, nil
	case op == OpcodeMiscPrefix, op == OpcodeVecPrefix, op == OpcodeAtomicPrefix:
		if pc >= len(body) {
			return 0, errors.New("unexpected end of function body")
		}
		sub, n, err := leb128.LoadUint32(body[pc:])
		if err != nil {
			return 0, err
		}
		pc += int(n)
		switch {
		case sub > 0xff:
		case op == OpcodeMiscPrefix:
			switch byte(sub) {
			case OpcodeMiscMemoryInit, OpcodeMiscMemoryCopy, OpcodeMiscTableInit, OpcodeMiscTableCopy:
				return skipLEBs(body, pc, 2)
			case OpcodeMiscDataDrop, OpcodeMiscMemoryFill, OpcodeMiscElemDrop, OpcodeMiscTableGrow,
				OpcodeMiscTableSize, OpcodeMiscTableFill:
				return skipLEB(body, pc)
			}
		case op == OpcodeVecPrefix:
			switch {
			case sub <= OpcodeVecV128Store, sub == OpcodeVecV128Load32zero, sub == OpcodeVecV128Load64zero:
				return skipMemArg(body, pc)
			case sub == OpcodeVecV128Const, sub == OpcodeVecV128i8x16Shuffle:
				return skipBytes(body, pc, 16)
			case OpcodeVecI8x16ExtractLaneS <= sub && sub <= OpcodeVecF64x2ReplaceLane:
				return skipBytes(body, pc, 1)
			case OpcodeVecV128Load8Lane <= sub && sub <= OpcodeVecV128Store64Lane:
				if pc, err = skipMemArg(body, pc); err != nil {
					return 0, err
				}
				return skipBytes(body, pc, 1)
			}
		default:
			if byte(sub) == OpcodeAtomicFence {
				return skipBytes(body, pc, 1)
			}
			return skipMemArg(body, pc)
		}
	}
	return pc, nil
}

// skipGCImmediates returns where the immediates of GC instruction sub, from body[pc], end.
func skipGCImmediates(body []byte, pc int, sub uint32) (int, error) {
	if sub > 0xff {
		return pc, nil
	}
	switch byte(sub) {
	case OpcodeGCStructNew, OpcodeGCStructNewDefault, OpcodeGCArrayNew, OpcodeGCArrayNewDefault,
		OpcodeGCArrayGet, OpcodeGCArrayGetS, OpcodeGCArrayGetU, OpcodeGCArraySet, OpcodeGCArrayFill,
		OpcodeGCRefTest, OpcodeGCRefTestNull, OpcodeGCRefCast, OpcodeGCRefCastNull:
		return skipLEB(body, pc)
	case OpcodeGCStructGet, OpcodeGCStructGetS, OpcodeGCStructGetU, OpcodeGCStructSet, OpcodeGCArrayNewFixed,
		OpcodeGCArrayNewData, OpcodeGCArrayNewElem, OpcodeGCArrayCopy, OpcodeGCArrayInitData, OpcodeGCArrayInitElem:
		return skipLEBs(body, pc, 2)
	}
	return pc, nil
}
