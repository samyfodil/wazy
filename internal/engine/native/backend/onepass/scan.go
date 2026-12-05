// Package onepass is what the machines' one-pass compilers share: reading a function's body, and the walk
// over it ahead of compiling it, which tells whether they take the function and what they need to know
// about it before they start.
package onepass

import (
	"fmt"

	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/wasm"
)

type (
	// Scan is a function body, read from PC, and what one walk over it found: whether the function calls
	// and uses its memory, how often each local is used, weighted by the loops it is in, whether each
	// loop, in the order they start, calls, and the constants that take more than one instruction in
	// the innermost loop they are in.
	Scan struct {
		Body []byte
		PC   int

		Calls, UsesMemory bool
		Weights           []int
		LoopCalls         []bool
		LoopConsts        []LoopConst
		// MemMin is the memory's declared minimum size in bytes, which it never shrinks below.
		MemMin uint64
		// ImportedMemory is whether the memory is imported, so that its base and length are behind its
		// instance rather than in the module context.
		ImportedMemory bool
		// Declined is why the walk left the function, if it did.
		Declined string

		mod        *wasm.Module
		localIndex wasm.Index
		typ        *wasm.FunctionType
		localTypes []wasm.ValueType
		// resultsInRegs is whether every result of a function of a type is in a register, and cheapConst
		// whether one instruction makes an integer constant: questions for the machine.
		resultsInRegs func(ft *wasm.FunctionType, typeIndex wasm.Index) bool
		cheapConst    func(v int64, is64 bool) bool
	}

	// LoopConst is a constant in loop Loop, counted in the order loops start, that takes more than one
	// instruction to make.
	LoopConst struct {
		Loop int
		Imm  int64
		Is64 bool
	}
)

// Run walks local function localIndex of mod, of type typ, with localTypes its params' and locals' types,
// and reports whether every instruction is one the compiler handles, with Declined saying why not.
func (s *Scan) Run(mod *wasm.Module, localIndex wasm.Index, typ *wasm.FunctionType, localTypes []wasm.ValueType,
	resultsInRegs func(*wasm.FunctionType, wasm.Index) bool, cheapConst func(int64, bool) bool,
) bool {
	s.mod, s.localIndex, s.typ, s.localTypes = mod, localIndex, typ, localTypes
	s.resultsInRegs, s.cheapConst = resultsInRegs, cheapConst
	s.Body, s.PC = mod.CodeSection[localIndex].Body, 0
	s.Calls, s.UsesMemory, s.MemMin, s.ImportedMemory, s.Declined = false, false, 0, false, ""
	s.Weights = s.Weights[:0]
	for range localTypes {
		s.Weights = append(s.Weights, 0)
	}
	s.LoopCalls, s.LoopConsts = s.LoopCalls[:0], s.LoopConsts[:0]
	ok := s.scan()
	s.PC = 0
	return ok
}

func (s *Scan) decline(why string, args ...any) bool {
	s.Declined = fmt.Sprintf(why, args...)
	return false
}

// KindOf returns how a value of type t is held: its width, and whether in a float register.
func KindOf(t wasm.ValueType) (is64, fp bool) {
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

// SupportedType is whether the one-pass compiler handles a value of type t.
func SupportedType(t wasm.ValueType) bool {
	switch t {
	case wasm.ValueTypeI32, wasm.ValueTypeI64, wasm.ValueTypeF32, wasm.ValueTypeF64:
		return true
	}
	return false
}

func (s *Scan) U32() (uint32, bool) {
	v, n, err := leb128.LoadUint32(s.Body[s.PC:])
	if err != nil {
		return 0, false
	}
	s.PC += int(n)
	return v, true
}

func (s *Scan) I32() (int32, bool) {
	v, n, err := leb128.LoadInt32(s.Body[s.PC:])
	if err != nil {
		return 0, false
	}
	s.PC += int(n)
	return v, true
}

func (s *Scan) I64() (int64, bool) {
	v, n, err := leb128.LoadInt64(s.Body[s.PC:])
	if err != nil {
		return 0, false
	}
	s.PC += int(n)
	return v, true
}

// BlockType reads a block type: no result, or one of a supported type.
func (s *Scan) BlockType() (results int, is64, fp, ok bool) {
	switch b := wasm.ValueType(s.Body[s.PC]); b {
	case 0x40:
		s.PC++
		return 0, false, false, true
	case wasm.ValueTypeI32, wasm.ValueTypeI64, wasm.ValueTypeF32, wasm.ValueTypeF64:
		s.PC++
		is64, fp := KindOf(b)
		return 1, is64, fp, true
	}
	return 0, false, false, false
}

// MemArg reads a load's or store's alignment and offset, which must be of memory 0.
func (s *Scan) MemArg() (offset uint32, ok bool) {
	align, ok := s.U32()
	if !ok || align&(1<<6) != 0 { // a memory index follows: multi-memory.
		return 0, false
	}
	return s.U32()
}

// scan walks the body once ahead of compiling it, to tell whether every instruction is one compile handles,
// and to weigh the locals: how often each is read or written, eight times as much for each loop it is in.
func (s *Scan) scan() bool {
	mod := s.mod
	if len(s.typ.Results) > 1 {
		return s.decline("results")
	}
	for _, t := range s.typ.Results {
		if !SupportedType(t) {
			return s.decline("result type")
		}
	}
	for _, t := range s.localTypes {
		if !SupportedType(t) {
			return s.decline("local type %#x", t)
		}
	}
	if !s.resultsInRegs(s.typ, s.mod.FunctionSection[s.localIndex]) {
		return s.decline("params")
	}
	var mem *wasm.Memory
	switch {
	case mod.ImportMemoryCount == 0 && len(mod.MemorySection) == 1:
		mem = &mod.MemorySection[0]
	case mod.ImportMemoryCount == 1 && len(mod.MemorySection) == 0:
		for i := range mod.ImportSection {
			if imp := &mod.ImportSection[i]; imp.Type == wasm.ExternTypeMemory {
				mem, s.ImportedMemory = imp.DescMem, true
			}
		}
	}
	memory := mem != nil && !mem.IsShared && !mem.IsMemory64
	if memory {
		s.MemMin = uint64(mem.Min) * 65536
	}
	weight := 1
	var open []int // per open block, the loop's index in loopCalls, or -1.
	for s.PC < len(s.Body) {
		op := s.Body[s.PC]
		s.PC++
		switch op {
		case wasm.OpcodeUnreachable, wasm.OpcodeNop, wasm.OpcodeReturn, wasm.OpcodeDrop, wasm.OpcodeSelect:
		case wasm.OpcodeBlock, wasm.OpcodeLoop, wasm.OpcodeIf:
			if _, _, _, ok := s.BlockType(); !ok {
				return s.decline("block type")
			}
			if op == wasm.OpcodeLoop {
				open = append(open, len(s.LoopCalls))
				s.LoopCalls = append(s.LoopCalls, false)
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
			if _, ok := s.U32(); !ok {
				return s.decline("bad immediate")
			}
		case wasm.OpcodeBrTable:
			n, ok := s.U32()
			if !ok {
				return s.decline("bad immediate")
			}
			for i := uint32(0); i <= n; i++ {
				if _, ok := s.U32(); !ok {
					return s.decline("bad immediate")
				}
			}
		case wasm.OpcodeCall:
			fi, ok := s.U32()
			if !ok {
				return s.decline("bad immediate")
			}
			ti := FuncType(mod, fi)
			ft := &mod.TypeSection[ti]
			if len(ft.Results) > 1 {
				return s.decline("callee signature")
			}
			for _, t := range ft.Params {
				if !SupportedType(t) {
					return s.decline("callee signature")
				}
			}
			for _, t := range ft.Results {
				if !SupportedType(t) {
					return s.decline("callee signature")
				}
			}
			if !s.resultsInRegs(ft, ti) {
				return s.decline("callee stack args")
			}
			s.Calls = true
			for _, l := range open {
				if l >= 0 {
					s.LoopCalls[l] = true
				}
			}
		case wasm.OpcodeCallIndirect:
			ti, ok := s.U32()
			if !ok {
				return s.decline("bad immediate")
			}
			table, ok := s.U32()
			if !ok || TableIs64(mod, table) {
				return s.decline("table kind")
			}
			if ti > 4095 { // its type ID is past an immediate offset: see callIndirect.
				return s.decline("type index")
			}
			for i := range mod.TypeSection {
				if mod.TypeSection[i].HasSupertype || mod.TypeSection[i].Extensible {
					return s.decline("subtypes")
				}
			}
			ft := &mod.TypeSection[ti]
			if len(ft.Results) > 1 || !s.resultsInRegs(ft, ti) {
				return s.decline("callee signature")
			}
			for _, t := range append(append([]wasm.ValueType{}, ft.Params...), ft.Results...) {
				if !SupportedType(t) {
					return s.decline("callee signature")
				}
			}
			s.Calls = true
			for _, l := range open {
				if l >= 0 {
					s.LoopCalls[l] = true
				}
			}
		case wasm.OpcodeMemoryGrow:
			if !memory || s.PC >= len(s.Body) || s.Body[s.PC] != 0 {
				return s.decline("memory kind")
			}
			s.PC++
			s.UsesMemory, s.Calls = true, true
			for _, l := range open {
				if l >= 0 {
					s.LoopCalls[l] = true
				}
			}
		case wasm.OpcodeLocalGet, wasm.OpcodeLocalSet, wasm.OpcodeLocalTee:
			i, ok := s.U32()
			if !ok {
				return s.decline("bad immediate")
			}
			s.Weights[i] += weight
		case wasm.OpcodeGlobalGet, wasm.OpcodeGlobalSet:
			i, ok := s.U32()
			if !ok {
				return s.decline("bad immediate")
			}
			var t wasm.ValueType
			if i < mod.ImportGlobalCount {
				t = ImportedGlobalType(mod, i)
			} else {
				t = mod.GlobalSection[i-mod.ImportGlobalCount].Type.ValType
			}
			if !SupportedType(t) {
				return s.decline("global type")
			}
		case wasm.OpcodeI32Load, wasm.OpcodeI64Load, wasm.OpcodeF32Load, wasm.OpcodeF64Load, wasm.OpcodeI32Load8S,
			wasm.OpcodeI32Load8U, wasm.OpcodeI32Load16S, wasm.OpcodeI32Load16U, wasm.OpcodeI64Load8S, wasm.OpcodeI64Load8U,
			wasm.OpcodeI64Load16S, wasm.OpcodeI64Load16U, wasm.OpcodeI64Load32S, wasm.OpcodeI64Load32U, wasm.OpcodeI32Store,
			wasm.OpcodeI64Store, wasm.OpcodeF32Store, wasm.OpcodeF64Store, wasm.OpcodeI32Store8, wasm.OpcodeI32Store16,
			wasm.OpcodeI64Store8, wasm.OpcodeI64Store16, wasm.OpcodeI64Store32:
			if !memory {
				return s.decline("memory kind")
			}
			if _, ok := s.MemArg(); !ok {
				return s.decline("bad immediate")
			}
			s.UsesMemory = true
		case wasm.OpcodeMemorySize:
			if !memory || s.PC >= len(s.Body) || s.Body[s.PC] != 0 {
				return s.decline("memory kind")
			}
			s.PC++
			s.UsesMemory = true
		case wasm.OpcodeI32Const:
			v, ok := s.I32()
			if !ok {
				return s.decline("bad immediate")
			}
			s.noteLoopConst(open, int64(uint32(v)), false)
		case wasm.OpcodeI64Const:
			v, ok := s.I64()
			if !ok {
				return s.decline("bad immediate")
			}
			s.noteLoopConst(open, v, true)
		case wasm.OpcodeF32Const:
			s.PC += 4
		case wasm.OpcodeF64Const:
			s.PC += 8
		case wasm.OpcodeMiscPrefix:
			sub, ok := s.U32()
			switch {
			case !ok:
				return s.decline("bad immediate")
			case sub <= uint32(wasm.OpcodeMiscI64TruncSatF64U):
			case sub == uint32(wasm.OpcodeMiscMemoryCopy) || sub == uint32(wasm.OpcodeMiscMemoryFill):
				if !memory {
					return s.decline("memory kind")
				}
				n := 2
				if sub == uint32(wasm.OpcodeMiscMemoryFill) {
					n = 1
				}
				for ; n > 0; n-- {
					if mi, ok := s.U32(); !ok || mi != 0 {
						return s.decline("memory index")
					}
				}
				s.UsesMemory, s.Calls = true, true
				for _, l := range open {
					if l >= 0 {
						s.LoopCalls[l] = true
					}
				}
			default:
				return s.decline("op 0xfc %#x", sub)
			}
		default:
			if !Numeric(op) {
				if (op == wasm.OpcodeMiscPrefix || op == wasm.OpcodeVecPrefix || op == wasm.OpcodeAtomicPrefix) && s.PC < len(s.Body) {
					return s.decline("op %#x %#x", op, s.Body[s.PC])
				}
				return s.decline("op %#x", op)
			}
		}
	}
	return true
}

// FuncType returns the type index of function fi, an import or a local one.
func FuncType(mod *wasm.Module, fi wasm.Index) wasm.Index {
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

// TableIs64 is whether table t has a 64-bit index.
func TableIs64(mod *wasm.Module, t wasm.Index) bool {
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

// ImportedGlobalType returns the type of the i-th imported global.
func ImportedGlobalType(mod *wasm.Module, i wasm.Index) wasm.ValueType {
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

// Numeric is whether op is an integer instruction with no immediate that compile handles.
func Numeric(op wasm.Opcode) bool {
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

// SkipImmediates moves past op's immediates.
func (s *Scan) SkipImmediates(op wasm.Opcode) {
	switch op {
	case wasm.OpcodeBr, wasm.OpcodeBrIf, wasm.OpcodeCall, wasm.OpcodeLocalGet, wasm.OpcodeLocalSet, wasm.OpcodeLocalTee,
		wasm.OpcodeGlobalGet, wasm.OpcodeGlobalSet:
		s.U32()
	case wasm.OpcodeCallIndirect:
		s.U32()
		s.U32()
	case wasm.OpcodeMemoryGrow:
		s.PC++
	case wasm.OpcodeBrTable:
		n, _ := s.U32()
		for i := uint32(0); i <= n; i++ {
			s.U32()
		}
	case wasm.OpcodeI32Const:
		s.I32()
	case wasm.OpcodeI64Const:
		s.I64()
	case wasm.OpcodeF32Const:
		s.PC += 4
	case wasm.OpcodeF64Const:
		s.PC += 8
	case wasm.OpcodeMemorySize:
		s.PC++
	case wasm.OpcodeMiscPrefix:
		switch sub, _ := s.U32(); sub {
		case uint32(wasm.OpcodeMiscMemoryCopy):
			s.PC += 2
		case uint32(wasm.OpcodeMiscMemoryFill):
			s.PC++
		}
	default:
		if op >= wasm.OpcodeI32Load && op <= wasm.OpcodeI64Store32 {
			s.MemArg()
		}
	}
}

// noteLoopConst has scan note constant imm, in the innermost of the open blocks that is a loop, if it
// takes more than one instruction to make.
func (s *Scan) noteLoopConst(open []int, imm int64, is64 bool) {
	if s.cheapConst(imm, is64) {
		return
	}
	for k := len(open) - 1; k >= 0; k-- {
		if open[k] >= 0 {
			s.LoopConsts = append(s.LoopConsts, LoopConst{Loop: open[k], Imm: imm, Is64: is64})
			return
		}
	}
}
