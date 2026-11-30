package wasm

import (
	"fmt"
	"math"
	"sync"
	"unsafe"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/u32"
)

// Table describes the limits of elements and its type in a table.
type Table struct {
	Min      uint64
	Max      *uint64
	Type     RefType
	InitExpr *ConstantExpression
	// IsTable64 is true when this table is indexed by i64 instead of i32, per
	// the memory64 proposal.
	IsTable64 bool
}

// IndexType returns the value type of the indexes, sizes and lengths this
// table is indexed by: ValueTypeI64 for a 64-bit table, ValueTypeI32 otherwise.
func (t *Table) IndexType() ValueType {
	if t.IsTable64 {
		return ValueTypeI64
	}
	return ValueTypeI32
}

// RefType is a reference type used for table elements.
type RefType = ValueType

const (
	// RefTypeFuncref represents a reference to a function.
	RefTypeFuncref = ValueTypeFuncref
	// RefTypeExternref represents a reference to a host object, which is not currently supported in wazy.
	RefTypeExternref = ValueTypeExternref
)

func RefTypeName(t RefType) (ret string) {
	switch t {
	case RefTypeFuncref:
		ret = "funcref"
	case RefTypeExternref:
		ret = "externref"
	default:
		ret = fmt.Sprintf("unknown(0x%x)", t)
	}
	return
}

// ElementMode represents a mode of element segment which is either active, passive or declarative.
//
// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/syntax/modules.html#element-segments
type ElementMode = byte

const (
	// ElementModeActive is the mode which requires the runtime to initialize table with the contents in .Init field combined with OffsetExpr.
	ElementModeActive ElementMode = iota
	// ElementModePassive is the mode which doesn't require the runtime to initialize table, and only used with OpcodeTableInitName.
	ElementModePassive
	// ElementModeDeclarative is introduced in reference-types proposal which can be used to declare function indexes used by OpcodeRefFunc.
	ElementModeDeclarative
)

// ElementSegment are initialization instructions for a TableInstance
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#syntax-elem
type ElementSegment struct {
	// OffsetExpr returns the table element offset to apply to Init indices.
	// Note: This can be validated prior to instantiation unless it includes OpcodeGlobalGet (an imported global).
	OffsetExpr ConstantExpression

	// TableIndex is the table's index to which this element segment is applied.
	// Note: This is used if and only if the Mode is active.
	TableIndex Index

	// Followings are set/used regardless of the Mode.

	// Init holds, per table element, a compact encoding of the expression that produces its reference,
	// avoiding a heap-allocated ConstantExpression (plus a LEB128 round-trip) per entry for the
	// overwhelmingly common case of large all-funcref tables (e.g. TinyGo's function table can have
	// thousands of entries). Each entry is one of:
	//
	//   - a plain function index (the "ref.func $idx" case): the entry itself, with neither of the two
	//     high flag bits below set, and not equal to ElementInitNullReference.
	//   - ElementInitNullReference: a "ref.null" entry whose own encoded heap type matched this segment's
	//     Type exactly at decode time (the standard, unambiguous shape real producers emit). Its value is
	//     always the null reference (0) and its type is this segment's Type.
	//   - a global index tagged with elementInitImportedGlobalReference (the "global.get $idx" case):
	//     mask the flag off to recover the index. The type/value is still resolved dynamically through
	//     the same global-resolver callback evaluateConstExpr would have used, so no type information
	//     needs to be cached here.
	//   - an index into Exprs tagged with elementInitExprReference: the rare-path fallback for anything
	//     the three forms above can't represent -- extended-const arithmetic, a mismatched or
	//     concrete/typed "ref.null", or any other decodable expression. Mask the flag off to index Exprs.
	//
	// Function and global indices are both bounded by 1<<27 (MaximumFunctionIndex / MaximumGlobals), so
	// the top 5 bits of the uint32 are always free for the two flags/sentinel above without ambiguity:
	// the largest possible flagged value, elementInitImportedGlobalReference|(1<<27-1), is still far
	// below ElementInitNullReference (every bit set), and elementInitExprReference (bit 30) is never set
	// alongside elementInitImportedGlobalReference (bit 31) by construction.
	Init []Index

	// Exprs holds the rare-path ConstantExpression for entries in Init tagged with
	// elementInitExprReference. This is nil unless the segment actually contains such an entry.
	Exprs []ConstantExpression

	// Type holds the type of this element segment, which is the RefType in WebAssembly 2.0.
	Type RefType

	// Mode is the mode of this element segment.
	Mode ElementMode
}

const (
	// ElementInitNullReference is the ElementSegment.Init sentinel for a "ref.null" entry whose heap type
	// matches the segment's declared Type. See ElementSegment.Init's doc for the full encoding scheme.
	ElementInitNullReference = Index(math.MaxUint32)

	// elementInitImportedGlobalReference flags an ElementSegment.Init entry as a global index (used by a
	// "global.get" entry) rather than a plain function index (used by "ref.func"). Global indices are
	// bounded by MaximumGlobals (1<<27), so bit 31 is always free to use as a flag.
	elementInitImportedGlobalReference = Index(1) << 31

	// elementInitExprReference flags an ElementSegment.Init entry as an index into ElementSegment.Exprs:
	// the rare-path fallback for anything a plain function/global index can't represent.
	elementInitExprReference = Index(1) << 30
)

// IsActive returns true if the element segment is "active" mode which requires the runtime to initialize table
// with the contents in .Init field.
func (e *ElementSegment) IsActive() bool {
	return e.Mode == ElementModeActive
}

// FuncIndex returns (Init[i], true) if that entry is a plain "ref.func" function index, or (0, false) if
// it is a "ref.null", "global.get", or Exprs-backed entry. This is used by the test binary encoder, which
// only supports encoding plain-funcref active element segments.
func (e *ElementSegment) FuncIndex(i int) (Index, bool) {
	v := e.Init[i]
	if v == ElementInitNullReference || v&elementInitImportedGlobalReference != 0 || v&elementInitExprReference != 0 {
		return 0, false
	}
	return v, true
}

// CompactElementInit converts a single decoded element-vector entry (expr) into ElementSegment's compact
// Init representation, appending to exprs and returning the corresponding tagged index when the entry
// doesn't fit one of the compact forms. See ElementSegment.Init's doc for the full encoding this
// implements. This is used by the binary decoder for element segments whose entries are full const-expr
// vectors (element section prefixes 4-7); the plain function-index vectors (prefixes 0-3) never need
// this, since every entry there is already known at decode time to be a bare function index.
//
// elemType is the segment's declared Type: a "ref.null" entry is only compacted to
// ElementInitNullReference when elemType is exactly the bare nullable RefTypeFuncref or RefTypeExternref
// constant and the entry's own encoded heap type matches it (the standard shape real producers emit).
// Comparing full RefType equality here -- not just the Kind() byte -- matters: evaluateElementInit
// reports the sentinel's type as elemType itself, and for any other elemType (a non-nullable variant, a
// concrete/typed ref, one sharing a Kind() byte by coincidence, etc.) validateTable's default case would
// then compare elemType against itself and trivially "pass" a comparison that should have compared the
// null's *actual* (always bare, always nullable) type against elemType instead. Anything else --
// including such a mismatch, a concrete/typed ref.null, or any other decodable-but-non-standard
// expression (e.g. an extended-const arithmetic sequence) -- is preserved byte-for-byte in exprs so
// downstream evaluation and validation behave exactly as if this compaction never happened.
func CompactElementInit(expr ConstantExpression, elemType RefType, exprs []ConstantExpression) (Index, []ConstantExpression) {
	if data := expr.Data; len(data) >= 3 && data[len(data)-1] == OpcodeEnd {
		switch data[0] {
		case OpcodeRefFunc:
			if idx, n, err := leb128.LoadUint32(data[1:]); err == nil && int(n) == len(data)-2 && idx < uint32(elementInitExprReference) {
				return Index(idx), exprs
			}
		case OpcodeGlobalGet:
			if idx, n, err := leb128.LoadUint32(data[1:]); err == nil && int(n) == len(data)-2 && idx < uint32(elementInitExprReference) {
				return Index(idx) | elementInitImportedGlobalReference, exprs
			}
		case OpcodeRefNull:
			if len(data) == 3 && (elemType == RefTypeFuncref && data[1] == RefTypeFuncref.Kind() ||
				elemType == RefTypeExternref && data[1] == RefTypeExternref.Kind()) {
				return ElementInitNullReference, exprs
			}
		}
	}
	exprs = append(exprs, expr)
	return Index(len(exprs)-1) | elementInitExprReference, exprs
}

// NewElementInitGlobalGet returns the ElementSegment.Init entry equivalent to a "global.get $idx" entry
// (the compact form CompactElementInit produces for one). This is primarily useful for tests exercising
// CompactElementInit/decodeElementConstExprVector's output directly, since the flag bit it sets is
// otherwise a package-private implementation detail of ElementSegment.Init's encoding.
func NewElementInitGlobalGet(idx Index) Index {
	return idx | elementInitImportedGlobalReference
}

// TableInstance represents a table of (RefTypeFuncref) elements in a module.
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#table-instances%E2%91%A0
type TableInstance struct {
	// References holds references whose type is either RefTypeFuncref or RefTypeExternref (unsupported).
	//
	// Currently, only function references are supported.
	References []Reference

	// Min is the minimum (function) elements in this table and cannot grow to accommodate ElementSegment.
	Min uint64

	// Max if present is the maximum (function) elements in this table, or nil if unbounded.
	Max *uint64

	// IsTable64 is true when this table is indexed by i64 instead of i32.
	IsTable64 bool

	// limit is the most entries Grow lets this table reach: the store's TableLimitElements when
	// the table was built.
	limit uint64

	// Type is either RefTypeFuncref or RefTypeExternRef.
	Type RefType

	// HoldsFunctions is whether every entry is a function reference: Type is funcref or a subtype of it.
	HoldsFunctions bool

	// The following is only used when the table is exported.

	// involvingModuleInstances is a set of module instances which are involved in the table instance.
	// This is critical for safety purpose because once a table is imported, it can hold any reference to
	// any function in the owner and importing module instances. Therefore, these module instance,
	// transitively the compiled modules, must be alive as long as the table instance is alive.
	involvingModuleInstances []*ModuleInstance
	// involvingModuleInstancesMutex is a mutex to protect involvingModuleInstances.
	involvingModuleInstancesMutex sync.RWMutex
}

// ElementInstance represents an element instance in a module.
//
// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/runtime.html#element-instances
type ElementInstance = []Reference

// Reference is the runtime representation of RefType which is either RefTypeFuncref or RefTypeExternref.
type Reference = uint64

// TableLimitElements is the default ceiling on how many entries one table may hold. It is the limit V8
// and SpiderMonkey apply, so no module that runs in a browser is refused, and it holds a table to 80MB
// of host heap. A table lives outside every linear memory, so nothing else bounds it: without this a
// single table.grow could ask for 2^32-1 entries.
const TableLimitElements = 10_000_000

// MaxTableLimitElements is the highest table limit an embedder may configure. A table's size stays
// below math.MaxUint32, which table.grow returns for failure, and has to be a length make can give a
// slice of References, which on a 32-bit platform is lower still.
const MaxTableLimitElements = uint64(min(math.MaxUint32-1, math.MaxInt/unsafe.Sizeof(Reference(0))))

// validateTable ensures any ElementSegment is valid. This caches results via Module.validatedActiveElementSegments.
// Note: limitsType are validated by decoders, so not re-validated here.
func (m *Module) validateTable(enabledFeatures api.CoreFeatures, tables []Table, maximumTableIndex uint32) error {
	if len(tables) > int(maximumTableIndex) {
		return fmt.Errorf("too many tables in a module: %d given with limit %d", len(tables), maximumTableIndex)
	}

	importedTableCount := m.ImportTableCount

	// Create bounds checks as these can err prior to instantiation
	funcCount := m.ImportFunctionCount + m.SectionElementCount(SectionIDFunction)
	globalsCount := m.ImportGlobalCount + m.SectionElementCount(SectionIDGlobal)
	// Typing a segment's references to imports looks each up, so the import types are gathered once.
	funcEnv := constExprEnv{types: m.TypeSection, funcs: m, importFuncTypes: m.importFuncTypes()}

	// Now, we have to figure out which table elements can be resolved before instantiation and also fail early if there
	// are any imported globals that are known to be invalid by their declarations.
	for i := range m.ElementSection {
		elem := &m.ElementSection[i]
		idx := Index(i)
		initCount := uint32(len(elem.Init))

		// Any offset applied is to the element, not the function index: validate here if the funcidx is sound.
		for ei := range elem.Init {
			_, initType, err := evaluateElementInit(
				elem, ei,
				func(globalIndex Index) (ValueType, uint64, uint64, error) {
					if globalIndex >= Index(globalsCount) {
						return 0, 0, 0, fmt.Errorf("%s[%d].init[%d] global index %d out of range", SectionIDName(SectionIDElement), idx, ei, globalIndex)
					}
					vt, err := m.resolveConstExprGlobalType(enabledFeatures, SectionIDElement, idx, globalIndex)
					return vt, 0, 0, err
				},
				func(funcIndex Index) (Reference, error) {
					if funcIndex >= Index(funcCount) {
						return 0, fmt.Errorf("%s[%d].init[%d] func index %d out of range", SectionIDName(SectionIDElement), idx, ei, funcIndex)
					}
					return 0, nil
				},
				funcEnv,
			)
			if err != nil {
				return err
			}

			// ref.func has its precise type, (ref $t), so a segment of a concrete type takes only functions
			// of that type or a subtype: call_ref through one trusts it.
			if !isRefSubtypeOf(initType, elem.Type, m.TypeSection) {
				return fmt.Errorf("%s[%d].init[%d] must be %s but was %s",
					SectionIDName(SectionIDElement), idx, ei, ValueTypeName(elem.Type), ValueTypeName(initType))
			}
		}

		if elem.IsActive() {
			if u32.OutOfRange(elem.TableIndex, len(tables)) {
				return fmt.Errorf("unknown table %d as active element target", elem.TableIndex)
			}

			t := tables[elem.TableIndex]
			if !isRefSubtypeOf(elem.Type, t.Type, m.TypeSection) {
				return fmt.Errorf("element type mismatch: table has %s but element has %s",
					RefTypeName(t.Type), RefTypeName(elem.Type),
				)
			}

			hasGlobalRef := false

			offsetExprResults, offsetExprType, err := evaluateConstExpr(
				&elem.OffsetExpr,
				func(globalIndex Index) (ValueType, uint64, uint64, error) {
					hasGlobalRef = true

					if globalIndex >= Index(globalsCount) {
						return 0, 0, 0, fmt.Errorf("%s[%d] global index %d out of range", SectionIDName(SectionIDElement), idx, globalIndex)
					}

					vt, err := m.resolveConstExprGlobalType(enabledFeatures, SectionIDElement, idx, globalIndex)
					if err != nil {
						return 0, 0, 0, err
					}

					// An active element segment's offset is given in the index
					// type of the table it initializes: i64 for a 64-bit table.
					if expected := t.IndexType(); vt != expected {
						return 0, 0, 0, fmt.Errorf("%s[%d] (global.get %d): import[%d].global.ValType != %s",
							SectionIDName(SectionIDElement), idx, globalIndex, i, ValueTypeName(expected))
					}
					return vt, 0, 0, nil
				},
				func(funcIndex Index) (Reference, error) {
					return 0, nil
				},
				constExprEnv{types: m.TypeSection},
			)
			if err != nil {
				return fmt.Errorf("%s[%d] couldn't evaluate offset expression: %w", SectionIDName(SectionIDElement), idx, err)
			}
			if expected := t.IndexType(); offsetExprType != expected {
				return fmt.Errorf("%s[%d] offset expression must return %s but was %s",
					SectionIDName(SectionIDElement), idx, ValueTypeName(expected), ValueTypeName(offsetExprType))
			}

			if !enabledFeatures.IsEnabled(api.CoreFeatureReferenceTypes) && !hasGlobalRef && elem.TableIndex >= importedTableCount {
				if err = checkSegmentBounds(t.Min, offsetExprResults[0], uint64(initCount), idx); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// buildTable returns TableInstances if the module defines or imports a table.
//   - importedTables: returned as `tables` unmodified.
//   - importedGlobals: include all instantiated, imported globals.
//
// If the result `init` is non-nil, it is the `tableInit` parameter of Engine.NewModuleEngine.
//
// Note: An error is only possible when an ElementSegment.OffsetExpr is out of range of the TableInstance.Min.
func (m *ModuleInstance) buildTables(module *Module, skipBoundCheck bool, limit uint64) (err error) {
	// A table's declared minimum is bounded only by its index type at validation time -- the
	// specification requires a module declaring more entries than any host could allocate to still be
	// *valid* -- so the embedder's limit is applied here, before anything is allocated. The sum is
	// bounded too, as buildMemory bounds memories': one module must not claim N times the limit just by
	// declaring N tables.
	var total uint64
	for i := range module.TableSection {
		tsec := &module.TableSection[i]
		if tsec.Min > limit {
			return fmt.Errorf("table[%d] minimum of %d entries exceeds the limit of %d", i, tsec.Min, limit)
		}
		// No overflow: total is at most limit here or the loop has already returned.
		total += tsec.Min
		if total > limit {
			return fmt.Errorf("total table minimum across %d tables (%d entries) exceeds %d", i+1, total, limit)
		}
	}

	idx := module.ImportTableCount
	for i := range module.TableSection {
		tsec := &module.TableSection[i]
		t := &TableInstance{
			References: make([]Reference, tsec.Min), Min: tsec.Min, Max: tsec.Max,
			Type: tsec.Type, IsTable64: tsec.IsTable64, limit: limit,
			HoldsFunctions: isRefSubtypeOf(tsec.Type, RefTypeFuncref, module.TypeSection),
		}
		if tsec.InitExpr != nil {
			initVals := evaluateConstExprInModuleInstance(tsec.InitExpr, m)
			if len(initVals) > 0 && initVals[0] != 0 {
				initRef := Reference(initVals[0])
				for j := range t.References {
					t.References[j] = initRef
				}
			}
		}
		m.Tables[idx] = t
		idx++
	}

	if !skipBoundCheck {
		for elemI := range module.ElementSection { // Do not loop over the value since elementSegments is a slice of value.
			elem := &module.ElementSection[elemI]
			table := m.Tables[elem.TableIndex]
			// Not narrowed to a uint32: a 64-bit table's offset spans the whole
			// u64 range, and truncating it would turn an out-of-bounds segment
			// into an accepted one.
			offset := evaluateConstExprInModuleInstance(&elem.OffsetExpr, m)[0]
			// Check to see if we are out-of-bounds
			if err = checkSegmentBounds(table.Min, offset, uint64(len(elem.Init)), Index(elemI)); err != nil {
				return
			}
		}
	}
	return
}

// checkSegmentBounds fails if the capacity needed for an ElementSegment.Init is larger than limitsType.Min
//
// WebAssembly 1.0 (20191205) doesn't forbid growing to accommodate element segments, and spectests are inconsistent.
// For example, the spectests enforce elements within Table limitsType.Min, but ignore Import.DescTable min. What this
// means is we have to delay offset checks on imported tables until we link to them.
// e.g. https://github.com/WebAssembly/spec/blob/wg-1.0/test/core/elem.wast#L117 wants pass on min=0 for import
// e.g. https://github.com/WebAssembly/spec/blob/wg-1.0/test/core/elem.wast#L142 wants fail on min=0 module-defined
// checkSegmentBounds fails when an element segment of initCount entries at
// offset does not fit within a table of min entries. offset is taken as a whole
// uint64 -- a 64-bit table's spans that entire range, and a 32-bit table's is a
// zero-extended i32, so a negative one reads as a large positive -- and the sum
// is carry-checked so it cannot wrap back into range.
func checkSegmentBounds(min, offset, initCount uint64, idx Index) error {
	if rangeOutOfBounds(offset, initCount, min) {
		return fmt.Errorf("%s[%d].init exceeds min table size", SectionIDName(SectionIDElement), idx)
	}
	return nil
}

// Grow appends the `initialRef` by `delta` times into the References slice.
// Returns -1 if the operation is not valid, otherwise the old length of the table.
//
// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/instructions.html#xref-syntax-instructions-syntax-instr-table-mathsf-table-grow-x
func (t *TableInstance) Grow(delta uint32, initialRef Reference) (currentLen uint32) {
	currentLen = uint32(len(t.References))
	if delta == 0 {
		return
	}

	// Compared as uint64 throughout: a table declared with an i64 index type may
	// have a maximum anywhere in the u64 range, and reading one at or above 2^63
	// as a signed integer would make it negative -- so every growth would fail.
	// currentLen and delta are both bounded by 2^32-1, so their sum cannot
	// overflow.
	if newLen := uint64(currentLen) + uint64(delta); //
	newLen > t.limit || (t.Max != nil && newLen > *t.Max) {
		return 0xffffffff // = -1 in signed 32-bit integer.
	}

	t.References = append(t.References, make([]Reference, delta)...)
	if initialRef == 0 {
		return
	}

	// Uses the copy trick for faster filling the new region with the initial value.
	// https://github.com/golang/go/blob/go1.24.0/src/slices/slices.go#L514-L517
	newRegion := t.References[currentLen:]
	newRegion[0] = initialRef
	for i := 1; i < len(newRegion); i *= 2 {
		copy(newRegion[i:], newRegion[:i])
	}
	return
}

// Grow64 is Grow for a table with an i64 index type, whose delta and result are
// i64. A table never holds more than math.MaxUint32 entries whatever its index
// type, so any delta past that simply fails.
func (t *TableInstance) Grow64(delta uint64, initialRef Reference) (currentLen uint64) {
	currentLen = uint64(len(t.References))
	if delta == 0 {
		return
	}
	if delta > math.MaxUint32 {
		return ^uint64(0) // = -1 in signed 64-bit integer.
	}
	if res := t.Grow(uint32(delta), initialRef); res == 0xffffffff {
		return ^uint64(0)
	} else {
		return uint64(res)
	}
}

// indexType returns the value type this table's indexes, sizes and lengths are
// given in: ValueTypeI64 for a 64-bit table, ValueTypeI32 otherwise.
func (t *TableInstance) indexType() ValueType {
	if t.IsTable64 {
		return ValueTypeI64
	}
	return ValueTypeI32
}
