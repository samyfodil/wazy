package wasm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/u32"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

type ConstantExpression struct {
	Data []byte
}

// evaluateConstExprFast attempts to evaluate a single-instruction constant expression -- the
// overwhelmingly common case: i32.const/i64.const/f32.const/f64.const/global.get/ref.func/ref.null/
// v128.const immediately followed by end -- without allocating the general evaluator's operand/type
// stacks below. ok is false whenever data doesn't match one of these single-instruction forms (a
// multi-instruction extended-const sequence, or any decode issue at all, however minor); the caller must
// then fall back to the general evaluator, which independently re-derives the exact same result or error
// (byte-for-byte identical messages) for that rarer case, so no behavior is ever duplicated or risked
// diverging here: this function only ever "commits" to a result once it has fully confirmed the match.
func evaluateConstExprFast(
	data []byte,
	globalResolver func(globalIndex Index) (ValueType, uint64, uint64, error),
	funcRefResolver func(funcIndex Index) (Reference, error),
	env constExprEnv,
) (lo, hi uint64, typ ValueType, ok bool, err error) {
	if len(data) < 3 {
		return 0, 0, 0, false, nil
	}
	switch data[0] {
	case OpcodeI32Const:
		v, n, derr := leb128.LoadInt32(data[1:])
		if derr != nil {
			return 0, 0, 0, false, nil
		}
		pc := 1 + n
		if pc >= uint64(len(data)) || data[pc] != OpcodeEnd || pc+1 != uint64(len(data)) {
			return 0, 0, 0, false, nil
		}
		return uint64(uint32(v)), 0, ValueTypeI32, true, nil
	case OpcodeI64Const:
		v, n, derr := leb128.LoadInt64(data[1:])
		if derr != nil {
			return 0, 0, 0, false, nil
		}
		pc := 1 + n
		if pc >= uint64(len(data)) || data[pc] != OpcodeEnd || pc+1 != uint64(len(data)) {
			return 0, 0, 0, false, nil
		}
		return uint64(v), 0, ValueTypeI64, true, nil
	case OpcodeF32Const:
		if len(data) != 6 || data[5] != OpcodeEnd { // 1 opcode + 4 bytes + end.
			return 0, 0, 0, false, nil
		}
		return uint64(binary.LittleEndian.Uint32(data[1:5])), 0, ValueTypeF32, true, nil
	case OpcodeF64Const:
		if len(data) != 10 || data[9] != OpcodeEnd { // 1 opcode + 8 bytes + end.
			return 0, 0, 0, false, nil
		}
		return binary.LittleEndian.Uint64(data[1:9]), 0, ValueTypeF64, true, nil
	case OpcodeGlobalGet:
		v, n, derr := leb128.LoadUint32(data[1:])
		if derr != nil {
			return 0, 0, 0, false, nil
		}
		pc := 1 + n
		if pc >= uint64(len(data)) || data[pc] != OpcodeEnd || pc+1 != uint64(len(data)) {
			return 0, 0, 0, false, nil
		}
		gTyp, gLo, gHi, gErr := globalResolver(Index(v))
		if gErr != nil {
			return 0, 0, 0, true, gErr
		}
		if gTyp != ValueTypeV128 {
			gHi = 0
		}
		return gLo, gHi, gTyp, true, nil
	case OpcodeRefNull:
		var valType ValueType
		switch data[1] {
		case RefTypeFuncref.Kind():
			valType = RefTypeFuncref
		case RefTypeExternref.Kind():
			valType = RefTypeExternref
		case ValueTypeExnref.Kind():
			valType = ValueTypeExnref
		default:
			if vt := ValueType(data[1]); vt.IsGCHeapType() {
				valType = vt
				break
			}
			// Concrete type index (typed refs): rare: let the general evaluator handle it.
			return 0, 0, 0, false, nil
		}
		if len(data) != 3 || data[2] != OpcodeEnd {
			return 0, 0, 0, false, nil
		}
		return 0, 0, valType, true, nil
	case OpcodeRefFunc:
		v, n, derr := leb128.LoadUint32(data[1:])
		if derr != nil {
			return 0, 0, 0, false, nil
		}
		pc := 1 + n
		if pc >= uint64(len(data)) || data[pc] != OpcodeEnd || pc+1 != uint64(len(data)) {
			return 0, 0, 0, false, nil
		}
		ref, rErr := funcRefResolver(Index(v))
		if rErr != nil {
			return 0, 0, 0, true, rErr
		}
		return uint64(ref), 0, env.refFuncType(Index(v)), true, nil
	case OpcodeVecPrefix:
		if len(data) != 19 || data[1] != OpcodeVecV128Const || data[18] != OpcodeEnd { // 1 + 1 + 16 + 1.
			return 0, 0, 0, false, nil
		}
		return binary.LittleEndian.Uint64(data[2:10]), binary.LittleEndian.Uint64(data[10:18]), ValueTypeV128, true, nil
	default:
		return 0, 0, 0, false, nil
	}
}

// constExprEnv is what a constant expression needs beyond its own bytes and the two resolvers: the type
// section, to know how many operands a struct.new takes, and the module instance to allocate against. Only
// the GC proposal's constant instructions use either, and a caller that just wants the expression's type --
// every validation-time one -- leaves inst nil.
//
// funcs is the module the expression is in, so that ref.func has its precise type, (ref $t), as it does in a
// function body. Without it ref.func is a funcref, which a GC instruction that takes a typed function
// reference refuses. importFuncTypes, when set, is the type index of each imported function, for a caller
// typing many references: finding an import's type otherwise walks the import section.
type constExprEnv struct {
	types           []FunctionType
	inst            *ModuleInstance
	funcs           *Module
	importFuncTypes []Index
}

// refFuncType is the type of ref.func funcIndex.
func (env constExprEnv) refFuncType(funcIndex Index) ValueType {
	m := env.funcs
	if m == nil {
		return ValueTypeFuncref
	}
	if funcIndex < Index(len(env.importFuncTypes)) {
		if t := env.importFuncTypes[funcIndex]; t < Index(len(m.TypeSection)) {
			return ValueTypeConcreteRef(t, false)
		}
		return ValueTypeFuncref
	}
	if t, ok := m.typeIndexOfFunction(funcIndex); ok {
		return ValueTypeConcreteRef(t, false)
	}
	return ValueTypeFuncref
}

// importFuncTypes is the type index of each function m imports.
func (m *Module) importFuncTypes() []Index {
	if m.ImportFunctionCount == 0 {
		return nil
	}
	ret := make([]Index, 0, m.ImportFunctionCount)
	for i := range m.ImportSection {
		if imp := &m.ImportSection[i]; imp.Type == ExternTypeFunc {
			ret = append(ret, imp.DescFunc)
		}
	}
	return ret
}

// constExprType is the type evaluateConstExpr returns, or its error, without making a slice of the value.
func constExprType(e *ConstantExpression, globalResolver func(globalIndex Index) (ValueType, uint64, uint64, error), funcRefResolver func(funcIndex Index) (Reference, error), env constExprEnv) (ValueType, error) {
	if _, _, typ, ok, err := evaluateConstExprFast(e.Data, globalResolver, funcRefResolver, env); ok {
		return typ, err
	}
	_, typ, err := evaluateConstExpr(e, globalResolver, funcRefResolver, env)
	return typ, err
}

func evaluateConstExpr(e *ConstantExpression, globalResolver func(globalIndex Index) (ValueType, uint64, uint64, error), funcRefResolver func(funcIndex Index) (Reference, error), env constExprEnv) ([]uint64, ValueType, error) {
	if lo, hi, typ, ok, err := evaluateConstExprFast(e.Data, globalResolver, funcRefResolver, env); ok {
		if err != nil {
			return nil, 0, err
		}
		if typ == ValueTypeV128 {
			return []uint64{lo, hi}, typ, nil
		}
		return []uint64{lo}, typ, nil
	}

	var stack []uint64
	var typeStack []ValueType
	var pc uint64
	data := e.Data
	for {
		if pc >= uint64(len(data)) {
			return nil, 0, io.ErrUnexpectedEOF
		}
		opCode := data[pc]
		pc++
		switch opCode {
		case OpcodeI32Const:
			v, n, err := leb128.LoadInt32(data[pc:])
			if err != nil {
				return nil, 0, fmt.Errorf("read i32: %w", err)
			}
			pc += n
			stack = append(stack, uint64(uint32(v)))
			typeStack = append(typeStack, ValueTypeI32)
		case OpcodeI64Const:
			v, n, err := leb128.LoadInt64(data[pc:])
			if err != nil {
				return nil, 0, fmt.Errorf("read i64: %w", err)
			}
			pc += n
			stack = append(stack, uint64(v))
			typeStack = append(typeStack, ValueTypeI64)
		case OpcodeF32Const:
			if len(data[pc:]) < 4 {
				return nil, 0, io.ErrUnexpectedEOF
			}
			v := binary.LittleEndian.Uint32(data[pc:])
			pc += 4
			stack = append(stack, uint64(v))
			typeStack = append(typeStack, ValueTypeF32)
		case OpcodeF64Const:
			if len(data[pc:]) < 8 {
				return nil, 0, io.ErrUnexpectedEOF
			}
			v := binary.LittleEndian.Uint64(data[pc:])
			pc += 8
			stack = append(stack, uint64(v))
			typeStack = append(typeStack, ValueTypeF64)
		case OpcodeGlobalGet:
			v, n, err := leb128.LoadUint32(data[pc:])
			if err != nil {
				return nil, 0, fmt.Errorf("read index of global: %w", err)
			}
			pc += n
			typ, lo, hi, err := globalResolver(Index(v))
			if err != nil {
				return nil, 0, err
			}
			switch typ {
			case ValueTypeV128:
				stack = append(stack, lo, hi)
			default:
				stack = append(stack, lo)
			}
			typeStack = append(typeStack, typ)
		case OpcodeGCPrefix:
			if pc >= uint64(len(data)) {
				return nil, 0, io.ErrUnexpectedEOF
			}
			gcOp := data[pc]
			pc++
			n, typ, err := evalGCConstExpr(gcOp, data[pc:], &stack, &typeStack, env)
			if err != nil {
				return nil, 0, err
			}
			pc += n
			typeStack = append(typeStack, typ)
		case OpcodeRefNull:
			// Reference types are opaque 64bit pointer at runtime.
			if pc >= uint64(len(data)) {
				return nil, 0, fmt.Errorf("read reference type for ref.null: %w", io.ErrShortBuffer)
			}
			b := data[pc]
			var valType ValueType
			switch b {
			case RefTypeFuncref.Kind():
				valType = RefTypeFuncref
				pc++
			case RefTypeExternref.Kind():
				valType = RefTypeExternref
				pc++
			case ValueTypeExnref.Kind():
				valType = ValueTypeExnref
				pc++
			default:
				if vt := ValueType(b); vt.IsGCHeapType() {
					valType = vt
					pc++
					break
				}
				// Concrete type index encoded as LEB128.
				typeIdx, n, err := leb128.LoadUint32(data[pc:])
				if err != nil {
					return nil, 0, fmt.Errorf("invalid type for ref.null: 0x%x", b)
				}
				pc += n
				valType = ValueTypeConcreteRef(typeIdx, true)
			}
			stack = append(stack, 0)
			typeStack = append(typeStack, valType)
		case OpcodeRefFunc:
			v, n, err := leb128.LoadUint32(data[pc:])
			if err != nil {
				return nil, 0, fmt.Errorf("read i32: %w", err)
			}
			pc += n
			ref, err := funcRefResolver(Index(v))
			if err != nil {
				return nil, 0, err
			}
			stack = append(stack, uint64(ref))
			typeStack = append(typeStack, env.refFuncType(Index(v)))
		case OpcodeVecPrefix:
			if data[pc] != OpcodeVecV128Const {
				return nil, 0, fmt.Errorf("invalid vector opcode for const expression: %#x", data[pc-1])
			}
			pc++
			if len(data[pc:]) < 16 {
				return nil, 0, fmt.Errorf("%s needs 16 bytes but was %d bytes", OpcodeVecV128ConstName, len(data[pc:]))
			}
			lo := binary.LittleEndian.Uint64(data[pc:])
			pc += 8
			hi := binary.LittleEndian.Uint64(data[pc:])
			pc += 8
			stack = append(stack, lo, hi)
			typeStack = append(typeStack, ValueTypeV128)
		case OpcodeI32Add:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i32.add")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI32 || v2 != ValueTypeI32 {
				return nil, 0, fmt.Errorf("type mismatch on i32.add: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, uint64(uint32(a)+uint32(b)))
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI32)
		case OpcodeI32Sub:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i32.sub")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI32 || v2 != ValueTypeI32 {
				return nil, 0, fmt.Errorf("type mismatch on i32.sub: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, uint64(uint32(a)-uint32(b)))
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI32)
		case OpcodeI32Mul:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i32.mul")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI32 || v2 != ValueTypeI32 {
				return nil, 0, fmt.Errorf("type mismatch on i32.mul: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, uint64(uint32(a)*uint32(b)))
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI32)
		case OpcodeI64Add:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i64.add")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI64 || v2 != ValueTypeI64 {
				return nil, 0, fmt.Errorf("type mismatch on i64.add: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, a+b)
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI64)
		case OpcodeI64Sub:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i64.sub")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI64 || v2 != ValueTypeI64 {
				return nil, 0, fmt.Errorf("type mismatch on i64.sub: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, a-b)
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI64)
		case OpcodeI64Mul:
			if len(typeStack) < 2 {
				return nil, 0, errors.New("stack underflow on i64.mul")
			}
			v1 := typeStack[len(typeStack)-1]
			v2 := typeStack[len(typeStack)-2]
			if v1 != ValueTypeI64 || v2 != ValueTypeI64 {
				return nil, 0, fmt.Errorf("type mismatch on i64.mul: %s, %s", ValueTypeName(v2), ValueTypeName(v1))
			}
			b, a := stack[len(stack)-1], stack[len(stack)-2]
			stack = stack[:len(stack)-2]
			stack = append(stack, a*b)
			typeStack = typeStack[:len(typeStack)-2]
			typeStack = append(typeStack, ValueTypeI64)
		case OpcodeEnd:
			if len(typeStack) != 1 {
				return nil, 0, errors.New("stack has more than one value at end of constant expression")
			}
			return stack, typeStack[0], nil
		default:
			return nil, 0, fmt.Errorf("invalid opcode for const expression: 0x%x", opCode)
		}
	}
}

// evaluateConstExprScalarInModuleInstance is evaluateConstExprInModuleInstance for the callers that
// only ever read the first result -- every active segment offset. The fast path already has it as a
// scalar, so this skips the one-element []uint64 that would otherwise be heap-allocated per segment,
// per instantiate. Errors are ignored exactly as evaluateConstExprInModuleInstance ignores them;
// neither resolver below can return one.
func evaluateConstExprScalarInModuleInstance(e *ConstantExpression, m *ModuleInstance) uint64 {
	if lo, _, _, ok, err := evaluateConstExprFast(e.Data,
		func(globalIndex Index) (ValueType, uint64, uint64, error) {
			g := m.Globals[globalIndex]
			return g.Type.ValType, g.Val, g.ValHi, nil
		},
		func(funcIndex Index) (Reference, error) {
			return m.Engine.FunctionInstanceReference(funcIndex), nil
		},
		constExprEnv{}, // only the value is read
	); ok {
		if err != nil {
			return 0
		}
		return lo
	}
	if v := evaluateConstExprInModuleInstance(e, m); len(v) > 0 {
		return v[0]
	}
	return 0
}

func evaluateConstExprInModuleInstance(e *ConstantExpression, m *ModuleInstance) []uint64 {
	v, err := evaluateConstExprInModuleInstanceErr(e, m)
	if err != nil {
		panic(err)
	}
	return v
}

func evaluateConstExprInModuleInstanceErr(e *ConstantExpression, m *ModuleInstance) ([]uint64, error) {
	env := constExprEnv{inst: m}
	if m.Source != nil {
		env.types, env.funcs = m.Source.TypeSection, m.Source
	}
	v, _, err := evaluateConstExpr(
		e,
		func(globalIndex Index) (ValueType, uint64, uint64, error) {
			g := m.Globals[globalIndex]
			return g.Type.ValType, g.Val, g.ValHi, nil
		},
		func(funcIndex Index) (Reference, error) {
			return m.Engine.FunctionInstanceReference(funcIndex), nil
		},
		env,
	)
	return v, err
}

// evaluateElementInit evaluates ElementSegment.Init[i] (see that field's doc for the encoding),
// resolving global/function references via the given callbacks exactly as evaluateConstExpr would for
// the equivalent full constant expression -- but without needing to allocate or re-parse one for the
// overwhelmingly common plain-function-index, ref.null, and global.get cases.
func evaluateElementInit(
	e *ElementSegment, i int,
	globalResolver func(globalIndex Index) (ValueType, uint64, uint64, error),
	funcRefResolver func(funcIndex Index) (Reference, error),
	env constExprEnv,
) (Reference, ValueType, error) {
	v := e.Init[i]
	switch {
	case v == ElementInitNullReference:
		return 0, e.Type, nil
	case v&elementInitImportedGlobalReference != 0:
		typ, lo, _, err := globalResolver(v &^ elementInitImportedGlobalReference)
		if err != nil {
			return 0, 0, err
		}
		return Reference(lo), typ, nil
	case v&elementInitExprReference != 0:
		vals, typ, err := evaluateConstExpr(&e.Exprs[v&^elementInitExprReference], globalResolver, funcRefResolver, env)
		if err != nil {
			return 0, 0, err
		}
		return Reference(vals[0]), typ, nil
	default:
		ref, err := funcRefResolver(v)
		if err != nil {
			return 0, 0, err
		}
		if env.inst != nil {
			// Instantiating: the entry was validated, and only its value is read.
			return ref, ValueTypeFuncref, nil
		}
		return ref, env.refFuncType(v), nil
	}
}

// evaluateElementInitInModuleInstance evaluates ElementSegment.Init[i] against a live ModuleInstance,
// mirroring evaluateConstExprInModuleInstance's resolver wiring and error-ignoring semantics (errors are
// not expected here: Init entries are validated up front by validateTable before instantiation ever
// reaches this point).
func evaluateElementInitInModuleInstance(e *ElementSegment, i int, m *ModuleInstance) Reference {
	env := constExprEnv{inst: m}
	if m.Source != nil {
		env.types, env.funcs = m.Source.TypeSection, m.Source
	}
	ref, _, err := evaluateElementInit(
		e, i,
		func(globalIndex Index) (ValueType, uint64, uint64, error) {
			g := m.Globals[globalIndex]
			return g.Type.ValType, g.Val, g.ValHi, nil
		},
		func(funcIndex Index) (Reference, error) {
			return m.Engine.FunctionInstanceReference(funcIndex), nil
		},
		env,
	)
	if err != nil {
		panic(err)
	}
	return ref
}

func NewConstantExpressionFromOpcode(
	opcode byte, opData []byte,
) ConstantExpression {
	data := make([]byte, 0, 3+len(opData)) // 2 for opcode and optional vec prefix, 1 for end
	if opcode == OpcodeVecV128Const {
		data = append(data, OpcodeVecPrefix)
	}
	data = append(data, opcode)
	data = append(data, opData...)
	data = append(data, OpcodeEnd)
	return ConstantExpression{Data: data}
}

func NewConstantExpressionFromI32(val int32) ConstantExpression {
	return NewConstantExpressionFromOpcode(OpcodeI32Const, leb128.EncodeInt32(val))
}

func NewConstantExpressionFromI64(val int64) ConstantExpression {
	return NewConstantExpressionFromOpcode(OpcodeI64Const, leb128.EncodeInt64(val))
}

// evalGCConstExpr evaluates one of the GC proposal's constant instructions, reading its immediates from data
// and pushing its result onto stack. It returns how many immediate bytes it consumed and the type of the
// value pushed; the caller appends that to the type stack.
//
// When env.inst is nil the caller only wants types, so nothing is allocated and the pushed value is a
// placeholder -- which is exactly what validation needs, since a constant expression's type is fixed by its
// immediates, not by what it would allocate.
func evalGCConstExpr(op OpcodeGC, data []byte, stack *[]uint64, typeStack *[]ValueType, env constExprEnv) (uint64, ValueType, error) {
	name := GCInstructionName(op)
	// operands checks that the top of the type stack is wants, each operand a subtype of its want, then
	// removes them from both stacks and returns their words in push order. An operand that is not checked
	// here is a value the guest picked for a type it did not have: an i64.const read back as an externref
	// names whatever the host or the GC heap keeps at that number.
	//
	// The type stack holds one entry per value and the value stack one word per slot, so a v128 operand
	// takes one entry and two words.
	operands := func(wants ...ValueType) ([]uint64, error) {
		ts := *typeStack
		if len(wants) > len(ts) {
			return nil, fmt.Errorf("%s: expected %d operands but the stack has %d", name, len(wants), len(ts))
		}
		have := ts[len(ts)-len(wants):]
		words := 0
		for i, want := range wants {
			if !valueTypeMatches(have[i], want, env.types) {
				return nil, fmt.Errorf("%s: expected %s but got %s", name, ValueTypeName(want), ValueTypeName(have[i]))
			}
			words += int(SlotsForStorageType(want))
		}
		s := *stack
		if words > len(s) {
			return nil, fmt.Errorf("%s: expected %d operand words but the stack has %d", name, words, len(s))
		}
		got := s[len(s)-words:]
		*stack = s[:len(s)-words]
		*typeStack = ts[:len(ts)-len(wants)]
		return got, nil
	}

	switch op {
	case OpcodeGCRefI31:
		v, err := operands(ValueTypeI32)
		if err != nil {
			return 0, 0, err
		}
		*stack = append(*stack, EncodeI31(uint32(v[0])))
		return 0, ValueTypeI31ref.AsNonNullable(), nil

	case OpcodeGCAnyConvertExtern, OpcodeGCExternConvertAny:
		from, to := ValueTypeExternref, ValueTypeAnyref
		if op == OpcodeGCExternConvertAny {
			from, to = ValueTypeAnyref, ValueTypeExternref
		}
		ts := *typeStack
		if len(ts) > 0 && !ts[len(ts)-1].IsNullable() && ts[len(ts)-1].IsRef() {
			// The conversion is bijective, so it carries nullability across, as the function-body
			// validator does.
			to = to.AsNonNullable()
		}
		v, err := operands(from)
		if err != nil {
			return 0, 0, err
		}
		*stack = append(*stack, v[0])
		return 0, to, nil
	}

	typeIndex, n, err := leb128.LoadUint32(data)
	if err != nil {
		return 0, 0, fmt.Errorf("read type index for %s: %w", name, err)
	}
	read := n

	kind := CompositeKindArray
	if op == OpcodeGCStructNew || op == OpcodeGCStructNewDefault {
		kind = CompositeKindStruct
	}
	if u32.OutOfRange(typeIndex, len(env.types)) {
		return read, 0, fmt.Errorf("%s: unknown type %d", name, typeIndex)
	}
	t := &env.types[typeIndex]
	if t.CompositeKind != kind {
		return read, 0, fmt.Errorf("%s: type %d is not a %s type", name, typeIndex, map[CompositeKind]string{CompositeKindStruct: "struct", CompositeKindArray: "array"}[kind])
	}
	var elem ValueType
	if kind == CompositeKindArray {
		elem = t.Fields[0].Type
	}

	// wants are the operand types in push order, and mode what RunGC is asked to do.
	var wants []ValueType
	var mode uint64
	switch op {
	case OpcodeGCStructNewDefault:
		mode = GCStructNewDefault
		for i, f := range t.Fields {
			if !isDefaultable(f.Type) {
				return read, 0, fmt.Errorf("%s: field %d of type %d has no default value", name, i, typeIndex)
			}
		}
	case OpcodeGCStructNew:
		mode = GCStructNew
		for _, f := range t.Fields {
			wants = append(wants, unpackedType(f.Type))
		}
	case OpcodeGCArrayNewDefault:
		if !isDefaultable(elem) {
			return read, 0, fmt.Errorf("%s: the element of type %d has no default value", name, typeIndex)
		}
		mode, wants = GCArrayNewDefault, []ValueType{ValueTypeI32}
	case OpcodeGCArrayNew:
		// The initial element, then the i32 length.
		mode, wants = GCArrayNew, []ValueType{unpackedType(elem), ValueTypeI32}
	case OpcodeGCArrayNewFixed:
		mode = GCArrayNewFixed
		count, n2, err := leb128.LoadUint32(data[read:])
		if err != nil {
			return read, 0, fmt.Errorf("read element count for %s: %w", name, err)
		}
		read += n2
		if int(count) > len(*typeStack) {
			return read, 0, fmt.Errorf("%s: expected %d operands but the stack has %d", name, count, len(*typeStack))
		}
		wants = make([]ValueType, count)
		for i := range wants {
			wants[i] = unpackedType(elem)
		}
	default:
		return read, 0, fmt.Errorf("%s is not supported in a constant expression", name)
	}

	ops, err := operands(wants...)
	if err != nil {
		return read, 0, err
	}
	var ref uint64
	if env.inst != nil {
		var gcErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					if rtErr, ok := r.(*wasmruntime.Error); ok {
						gcErr = rtErr
						return
					}
					panic(r)
				}
			}()
			switch mode {
			case GCStructNew, GCArrayNewFixed:
				ref = RunGC(env.inst, mode, uint64(typeIndex), 0, 0, 0, 0, ops)
			case GCArrayNew:
				// The operands were pushed as (init..., length), the init being one word or, for a
				// vector element, its low half then its high half.
				elemSlots := int(SlotsForStorageType(elem))
				var initHi uint64
				if elemSlots == 2 {
					initHi = ops[1]
				}
				ref = RunGC(env.inst, mode, uint64(typeIndex), ops[elemSlots], ops[0], initHi, 0, nil)
			case GCArrayNewDefault:
				ref = RunGC(env.inst, mode, uint64(typeIndex), ops[0], 0, 0, 0, nil)
			default:
				ref = RunGC(env.inst, mode, uint64(typeIndex), 0, 0, 0, 0, nil)
			}
		}()
		if gcErr != nil {
			return read, 0, gcErr
		}
	}
	*stack = append(*stack, ref)
	return read, ValueTypeConcreteRef(typeIndex, false), nil
}
