package wasm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/u32"
	"github.com/samyfodil/wazy/internal/wasmdebug"
)

// Module is a WebAssembly binary representation.
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#modules%E2%91%A8
//
// Differences from the specification:
// * NameSection is the only key ("name") decoded from the SectionIDCustom.
// * ExportSection is represented as a map for lookup convenience.
// * Code.GoFunc is contains any go `func`. It may be present when Code.Body is not.
type Module struct {
	// FunctionMayThrow is indexed by function index (imports first) and is false for a function that can
	// never throw a wasm exception, so a caller's try_table need not be ready to catch at its call. It is
	// set by validation when exception handling is enabled, and nil otherwise. See reachBuilder.
	FunctionMayThrow []bool
	// mayThrow collects FunctionMayThrow's inputs while the functions are validated.
	mayThrow *reachBuilder

	// FunctionTailCallsOut is indexed by function index (imports first) and true for a function a call
	// to which may return from another module's function: an import, or a function that makes, or
	// return_calls one that makes, a return_call that can leave the module (to an import, or through a
	// table or a reference). Such a call can come back with that module's context in place of the
	// caller's. Set by validation: a function past its end does not, and it is empty in a module with no
	// return_call, which is most. Nil where validation has not set it.
	FunctionTailCallsOut []bool
	// tailCallsOut collects FunctionTailCallsOut's inputs while the functions are validated, from the
	// first return_call on. See tailCalls.
	tailCallsOut *reachBuilder

	// FunctionCallEffects is indexed by local function index and holds what a call to the function may
	// change that its caller has cached, so the native compiler reloads only that after the call. See
	// callEffectsBuilder.
	FunctionCallEffects []CallEffects
	// callEffects collects FunctionCallEffects' inputs while the functions are validated.
	callEffects *callEffectsBuilder

	// FunctionNeedsEntryCheck is indexed by local function index and true for a function the native
	// compiler checks for preemption on entry. See entryCheckBuilder.
	FunctionNeedsEntryCheck []bool
	// FunctionCallWork is indexed by local function index and holds how much wasm code, in bytes, a call
	// to the function runs at most, when that is sure to be short, and zero otherwise. See
	// entryCheckBuilder.
	FunctionCallWork []uint32
	// FunctionEntryCheckWork is indexed by local function index and holds, for a function
	// FunctionNeedsEntryCheck names, how much wasm code, in bytes, a call to it runs before it reaches
	// another check, so the interpreter, which acts on only some checks, can tell how much one stands for.
	FunctionEntryCheckWork []uint32
	// ForeignFuncRefs is true when another module's function may reach this module's indirect calls,
	// which then check for preemption first, as calls to imports do. See Module.foreignFuncRefs.
	ForeignFuncRefs bool
	// entryChecks collects FunctionNeedsEntryCheck's, FunctionCallWork's and FunctionEntryCheckWork's
	// inputs while the functions are validated.
	entryChecks *entryCheckBuilder

	// TypeSection contains the unique FunctionType of functions imported or defined in this module.
	//
	// Note: Currently, there is no type ambiguity in the index as WebAssembly 1.0 only defines function type.
	// In the future, other types may be introduced to support CoreFeatures such as module linking.
	//
	// Note: In the Binary Format, this is SectionIDType.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#types%E2%91%A0%E2%91%A0
	TypeSection []FunctionType

	// ImportSection contains imported functions, tables, memories or globals required for instantiation
	// (Store.Instantiate).
	//
	// Note: there are no unique constraints relating to the two-level namespace of Import.Module and Import.Name.
	//
	// Note: In the Binary Format, this is SectionIDImport.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#import-section%E2%91%A0
	ImportSection []Import
	// ImportFunctionCount ImportGlobalCount ImportMemoryCount, and ImportTableCount are
	// the cached import count per ExternType set during decoding.
	ImportFunctionCount,
	ImportGlobalCount,
	ImportMemoryCount,
	ImportTableCount Index
	// ImportPerModule maps a module name to the list of Import to be imported from the module.
	// This is used to do fast import resolution during instantiation.
	ImportPerModule map[string][]*Import

	// FunctionSection contains the index in TypeSection of each function defined in this module.
	//
	// Note: The function Index space begins with imported functions and ends with those defined in this module.
	// For example, if there are two imported functions and one defined in this module, the function Index 3 is defined
	// in this module at FunctionSection[0].
	//
	// Note: FunctionSection is index correlated with the CodeSection. If given the same position, e.g. 2, a function
	// type is at TypeSection[FunctionSection[2]], while its locals and body are at CodeSection[2].
	//
	// Note: In the Binary Format, this is SectionIDFunction.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#function-section%E2%91%A0
	FunctionSection []Index

	// TableSection contains each table defined in this module.
	//
	// Note: The table Index space begins with imported tables and ends with those defined in this module.
	// For example, if there are two imported tables and one defined in this module, the table Index 3 is defined in
	// this module at TableSection[0].
	//
	// Note: Version 1.0 (20191205) of the WebAssembly spec allows at most one table definition per module, so the
	// length of the TableSection can be zero or one, and can only be one if there is no imported table.
	//
	// Note: In the Binary Format, this is SectionIDTable.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#table-section%E2%91%A0
	TableSection []Table

	// MemorySection contains each memory defined in this module.
	//
	// Note: The memory Index space begins with imported memories and ends with those defined in this module.
	// For example, if there are two imported memories and one defined in this module, the memory Index 3 is defined in
	// this module at MemorySection[0].
	//
	// Note: Version 1.0 (20191205) of the WebAssembly spec allows at most one memory definition per module, so the
	// length of the MemorySection can be zero or one, and can only be one if there is no imported memory, unless
	// api.CoreFeatureMultiMemory is enabled, in which case any number of memories may be declared or imported.
	//
	// Note: In the Binary Format, this is SectionIDMemory.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#memory-section%E2%91%A0
	MemorySection []Memory

	// TagSection contains each tag defined in this module for exception handling.
	//
	// Tag indexes are offset by any imported tags because the tag index begins with imports, followed by
	// ones defined in this module.
	//
	// Note: In the Binary Format, this is SectionIDTag.
	//
	// See https://github.com/WebAssembly/exception-handling/blob/main/proposals/exception-handling/Exceptions.md
	TagSection []Tag

	// ImportTagCount is the cached count of imported tags set during decoding.
	ImportTagCount Index

	// GlobalSection contains each global defined in this module.
	//
	// Global indexes are offset by any imported globals because the global index begins with imports, followed by
	// ones defined in this module. For example, if there are two imported globals and three defined in this module, the
	// global at index 3 is defined in this module at GlobalSection[0].
	//
	// Note: In the Binary Format, this is SectionIDGlobal.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#global-section%E2%91%A0
	GlobalSection []Global

	// ExportSection contains each export defined in this module.
	//
	// Note: In the Binary Format, this is SectionIDExport.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#exports%E2%91%A0
	ExportSection []Export
	// Exports maps a name to Export, and is convenient for fast look up of exported instances at runtime.
	// Each item of this map points to an element of ExportSection.
	Exports map[string]*Export

	// StartSection is the index of a function to call before returning from Store.Instantiate.
	//
	// Note: The index here is not the position in the FunctionSection, rather in the function index, which
	// begins with imported functions.
	//
	// Note: In the Binary Format, this is SectionIDStart.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#start-section%E2%91%A0
	StartSection *Index

	// Note: In the Binary Format, this is SectionIDElement.
	ElementSection []ElementSegment

	// CodeSection is index-correlated with FunctionSection and contains each
	// function's locals and body.
	//
	// When present, the HostFunctionSection of the same index must be nil.
	//
	// Note: In the Binary Format, this is SectionIDCode.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#code-section%E2%91%A0
	CodeSection []Code

	// Note: In the Binary Format, this is SectionIDData.
	DataSection []DataSegment

	// NameSection is set when the SectionIDCustom "name" was successfully decoded from the binary format.
	//
	// Note: This is the only SectionIDCustom defined in the WebAssembly 1.0 (20191205) Binary Format.
	// Others are skipped as they are not used in wazy.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#name-section%E2%91%A0
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#custom-section%E2%91%A0
	NameSection *NameSection

	// CustomSections are set when the SectionIDCustom other than "name" were successfully decoded from the binary format.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#custom-section%E2%91%A0
	CustomSections []*CustomSection

	// DataCountSection is the optional section and holds the number of data segments in the data section.
	//
	// Note: This may exist in WebAssembly 2.0 or WebAssembly 1.0 with CoreFeatureBulkMemoryOperations.
	// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/binary/modules.html#data-count-section
	// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/appendix/changes.html#bulk-memory-and-table-instructions
	DataCountSection *uint32

	// ID is the sha256 value of the source wasm plus the configurations which affect the runtime representation of
	// Wasm binary. This is only used for caching.
	ID ModuleID

	// IsHostModule true if this is the host module, false otherwise.
	IsHostModule bool

	// functionDefinitionSectionInitOnce guards FunctionDefinitionSection so that it is initialized exactly once.
	functionDefinitionSectionInitOnce sync.Once

	// FunctionDefinitionSection is a wazy-specific section.
	FunctionDefinitionSection []FunctionDefinition

	// MemoryDefinitionSection is a wazy-specific section.
	MemoryDefinitionSection []MemoryDefinition

	// DWARFLines is used to emit DWARF based stack trace. This is created from the multiple custom sections
	// as described in https://yurydelendik.github.io/webassembly-dwarf/, though it is not specified in the Wasm
	// specification: https://github.com/WebAssembly/debugging/issues/1
	DWARFLines *wasmdebug.DWARFLines

	// Tiering has a compiler that can compile the module's functions fast first, and recompile the ones
	// that turn out to be hot with its optimizer. It is part of the module's ID.
	Tiering bool
}

// ModuleID represents sha256 hash value uniquely assigned to Module.
type ModuleID = [sha256.Size]byte

// The wazy specific limitation described at RATIONALE.md.
// TL;DR; We multiply by 8 (to get offsets in bytes) and the multiplication result must be less than 32bit max
const (
	MaximumGlobals       = uint32(1 << 27)
	MaximumFunctionIndex = uint32(1 << 27)
	MaximumTableIndex    = uint32(1 << 27)
	// MaximumMemoryIndex is lower than its siblings above because each memory
	// occupies a 24-byte (not 8-byte) record in the native engine's opaque
	// module context, whose offsets are a signed 32-bit int: 1<<27 * 24
	// overflows that range, whereas 1<<25 * 24 = 768MiB stays safely inside
	// it. See "Number of memories in a module" in RATIONALE.md.
	MaximumMemoryIndex = uint32(1 << 25)
)

// AssignModuleID calculates a sha256 checksum on `wasm` and other args, and set Module.ID to the result.
// See the doc on Module.ID on what it's used for.
func (m *Module) AssignModuleID(wasm []byte, listeners []api.FunctionListener) {
	h := sha256.New()
	h.Write(wasm)
	// Use the pre-allocated space backed by m.ID below.

	// Write the existence of listeners to the checksum per function.
	for i, l := range listeners {
		binary.LittleEndian.PutUint32(m.ID[:], uint32(i))
		m.ID[4] = boolToByte(l != nil)
		h.Write(m.ID[:5])
	}
	if m.Tiering {
		h.Write([]byte("tiering"))
	}
	// Get checksum by passing the slice underlying m.ID.
	h.Sum(m.ID[:0])
}

func boolToByte(b bool) (ret byte) {
	if b {
		ret = 1
	}
	return
}

// typeOfFunction returns the wasm.FunctionType for the given function space index or nil.
func (m *Module) typeOfFunction(funcIdx Index) *FunctionType {
	typeIdx, ok := m.typeIndexOfFunction(funcIdx)
	if !ok {
		return nil
	}
	return &m.TypeSection[typeIdx]
}

// typeIndexOfFunction returns the type section index for the given function
// space index, or false if the index is out of range.
func (m *Module) typeIndexOfFunction(funcIdx Index) (Index, bool) {
	typeSectionLength, importedFunctionCount := uint32(len(m.TypeSection)), m.ImportFunctionCount
	if funcIdx < importedFunctionCount {
		// Imports are not exclusively functions. This is the current function index in the loop.
		cur := Index(0)
		for i := range m.ImportSection {
			imp := &m.ImportSection[i]
			if imp.Type != ExternTypeFunc {
				continue
			}
			if funcIdx == cur {
				if imp.DescFunc >= typeSectionLength {
					return 0, false
				}
				return imp.DescFunc, true
			}
			cur++
		}
	}

	funcSectionIdx := funcIdx - m.ImportFunctionCount
	if funcSectionIdx >= uint32(len(m.FunctionSection)) {
		return 0, false
	}
	typeIdx := m.FunctionSection[funcSectionIdx]
	if typeIdx >= typeSectionLength {
		return 0, false
	}
	return typeIdx, true
}

// Validate performs every validation check on m: cheap, module-structure
// checks plus the expensive per-function-body instruction walk. It is
// equivalent to ValidateStructure followed by ValidateFunctionBodies, in the
// same relative position the checks always ran in (so error precedence when a
// module has multiple defects is unchanged from before this method was
// split).
func (m *Module) Validate(enabledFeatures api.CoreFeatures) error {
	functions, globals, memories, tables, tags, err := m.validateBeforeFunctionBodies(enabledFeatures)
	if err != nil {
		return err
	}

	if m.CodeSection != nil {
		if err = m.validateFunctions(enabledFeatures, functions, globals, memories, tables, tags, MaximumFunctionIndex); err != nil {
			return err
		}
	} // No need to validate host functions as NewHostModule validates

	return m.validateAfterFunctionBodies(enabledFeatures, tables)
}

// ValidateStructure performs every Validate check *except* walking the
// instruction sequence of function bodies (see ValidateFunctionBodies for
// that part). This is the cheap, non-per-function-body portion of
// validation: module structure (imports/exports/globals/memory/table/tag
// consistency, start function shape, etc.), plus caching derived TypeSection
// metadata (FunctionType.CacheNumInUint64) that both engines read at compile
// and instantiation time regardless of whether function bodies are
// (re)validated.
//
// This is exported for wazy.Runtime.CompileModule, which calls it instead of
// Validate when the engine already holds a compiled artifact for this exact
// module (see the TRUST MODEL note at that call site): the opcode walk was
// already performed - and must have succeeded - the first time this
// byte-identical binary was compiled, but instantiation still needs the
// structural outputs of this pass on *this* freshly-decoded Module value.
func (m *Module) ValidateStructure(enabledFeatures api.CoreFeatures) error {
	_, _, _, tables, _, err := m.validateBeforeFunctionBodies(enabledFeatures)
	if err != nil {
		return err
	}
	return m.validateAfterFunctionBodies(enabledFeatures, tables)
}

// ValidateFunctionBodies walks the instruction sequence of every function
// body declared in the CodeSection: the expensive, per-opcode part of
// Validate. It is exported for symmetry with ValidateStructure and so
// callers/tests can exercise the split independently.
func (m *Module) ValidateFunctionBodies(enabledFeatures api.CoreFeatures) error {
	if m.CodeSection == nil {
		return nil
	}
	functions, globals, memories, tables, tags, err := m.AllDeclarations()
	if err != nil {
		return err
	}
	return m.validateFunctions(enabledFeatures, functions, globals, memories, tables, tags, MaximumFunctionIndex)
}

// validateBeforeFunctionBodies performs every Validate check that precedes
// the per-function-body opcode walk. It returns the AllDeclarations() results
// so Validate can feed them directly into validateFunctions without
// recomputing them.
func (m *Module) validateBeforeFunctionBodies(enabledFeatures api.CoreFeatures) (functions []Index, globals []GlobalType, memories []Memory, tables []Table, tags []Index, err error) {
	for i := range m.TypeSection {
		tp := &m.TypeSection[i]
		tp.CacheNumInUint64()
		tp.CanonicalIndex = Index(i)
	}
	// Canonicalization only decides anything for a concrete reference, which cannot exist without one of
	// these two proposals -- and it costs a map and a key per rec group, which every module before them
	// would otherwise pay on a path that used to be free.
	if enabledFeatures.IsEnabled(api.CoreFeatureTypedFunctionReferences | api.CoreFeatureGC) {
		CanonicalizeTypes(m.TypeSection)
	}

	if err = m.validateConcreteRefTypes(); err != nil {
		return
	}

	if err = m.validateTypeSection(enabledFeatures); err != nil {
		return
	}

	if err = m.validateStartSection(); err != nil {
		return
	}

	functions, globals, memories, tables, tags, err = m.AllDeclarations()
	if err != nil {
		return
	}

	if err = m.validateTableInitExprs(globals, uint32(len(functions))); err != nil {
		return
	}

	if err = m.validateImports(enabledFeatures); err != nil {
		return
	}

	if err = m.validateGlobals(globals, uint32(len(functions)), MaximumGlobals, enabledFeatures); err != nil {
		return
	}

	if err = m.validateMemory(memories, globals, enabledFeatures); err != nil {
		return
	}

	if err = m.validateExports(enabledFeatures, functions, globals, memories, tables, tags); err != nil {
		return
	}

	// Before the bodies, which index the type section by a tag's type.
	err = m.validateTagSection()
	return
}

// validateAfterFunctionBodies performs every Validate check that follows the
// per-function-body opcode walk. tables is threaded through from
// validateBeforeFunctionBodies to avoid recomputing AllDeclarations.
func (m *Module) validateAfterFunctionBodies(enabledFeatures api.CoreFeatures, tables []Table) error {
	if err := m.validateTable(enabledFeatures, tables, MaximumTableIndex); err != nil {
		return err
	}

	return m.validateDataCountSection()
}

func (m *Module) validateConcreteRefTypes() error {
	numTypes := uint32(len(m.TypeSection))
	for i, g := range m.GlobalSection {
		if vt := g.Type.ValType; vt.IsConcreteRef() && vt.TypeIndex() >= numTypes {
			return fmt.Errorf("unknown type %d in global[%d]", vt.TypeIndex(), i)
		}
	}
	for i, t := range m.TableSection {
		if vt := t.Type; vt.IsConcreteRef() && vt.TypeIndex() >= numTypes {
			return fmt.Errorf("unknown type %d in table[%d]", vt.TypeIndex(), i)
		}
	}
	for i, c := range m.CodeSection {
		for j, lt := range c.LocalTypes {
			if lt.IsConcreteRef() && lt.TypeIndex() >= numTypes {
				return fmt.Errorf("unknown type %d in func[%d].local[%d]", lt.TypeIndex(), i, j)
			}
		}
	}
	for i, e := range m.ElementSection {
		if vt := e.Type; vt.IsConcreteRef() && vt.TypeIndex() >= numTypes {
			return fmt.Errorf("unknown type %d in element[%d]", vt.TypeIndex(), i)
		}
	}
	return nil
}

func (m *Module) validateTableInitExprs(globals []GlobalType, numFuncs uint32) error {
	importedGlobals := globals[:m.ImportGlobalCount]
	for i, t := range m.TableSection {
		if !t.Type.IsNullable() && t.InitExpr == nil {
			return fmt.Errorf("type mismatch: non-nullable table[%d] requires an init expression", i)
		}
		if t.InitExpr != nil {
			if err := m.validateConstExpression(importedGlobals, numFuncs, t.InitExpr, t.Type); err != nil {
				return fmt.Errorf("table[%d] init: %w", i, err)
			}
		}
	}
	return nil
}

func (m *Module) validateTagSection() error {
	for i, tag := range m.TagSection {
		if tag.Type >= uint32(len(m.TypeSection)) {
			return fmt.Errorf("tag[%d] type index out of range", i)
		}
		ft := &m.TypeSection[tag.Type]
		if len(ft.Results) > 0 {
			return fmt.Errorf("tag[%d] type must have empty results, got %v", i, ft.Results)
		}
	}
	return nil
}

func (m *Module) validateStartSection() error {
	// Check the start function is valid.
	// TODO: this should be verified during decode so that errors have the correct source positions
	if m.StartSection != nil {
		startIndex := *m.StartSection
		ft := m.typeOfFunction(startIndex)
		if ft == nil { // TODO: move this check to decoder so that a module can never be decoded invalidly
			return fmt.Errorf("invalid start function: func[%d] has an invalid type", startIndex)
		}
		if len(ft.Params) > 0 || len(ft.Results) > 0 {
			return fmt.Errorf("invalid start function: func[%d] must have an empty (nullary) signature: %s", startIndex, ft)
		}
	}
	return nil
}

func (m *Module) validateGlobals(globals []GlobalType, numFuncts, maxGlobals uint32, enabledFeatures api.CoreFeatures) error {
	if uint32(len(globals)) > maxGlobals {
		return fmt.Errorf("too many globals in a module")
	}

	// Up to 2.0 a global's initializer could only name an imported global; from 3.0 it may name any global
	// declared before it. See resolveConstExprGlobalType.
	defined := readsDefinedGlobals(enabledFeatures)
	for i := range m.GlobalSection {
		visible := globals[:m.ImportGlobalCount]
		if defined {
			visible = globals[:m.ImportGlobalCount+Index(i)]
		}
		g := &m.GlobalSection[i]
		if err := m.validateConstExpression(visible, numFuncts, &g.Init, g.Type.ValType); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) validateFunctions(enabledFeatures api.CoreFeatures, functions []Index, globals []GlobalType, memories []Memory, tables []Table, tags []Index, maximumFunctionIndex uint32) error {
	if uint32(len(functions)) > maximumFunctionIndex {
		return fmt.Errorf("too many functions (%d) in a module", len(functions))
	}

	functionCount := m.SectionElementCount(SectionIDFunction)
	codeCount := m.SectionElementCount(SectionIDCode)
	if functionCount == 0 && codeCount == 0 {
		return nil
	}

	typeCount := m.SectionElementCount(SectionIDType)
	if codeCount != functionCount {
		return fmt.Errorf("code count (%d) != function count (%d)", codeCount, functionCount)
	}

	// A body may call a function after it, so every type index is checked before any body is walked.
	for idx, typeIndex := range m.FunctionSection {
		if typeIndex >= typeCount {
			return fmt.Errorf("invalid %s: type section index %d out of range", m.funcDesc(SectionIDFunction, Index(idx)), typeIndex)
		}
	}

	// The stacks and the reader are reused across functions, and across modules through validationStacks.
	vs := acquireStacks()
	defer releaseStacks(vs)
	br := &vs.br
	if vs.declared == nil {
		vs.declared = map[Index]struct{}{}
	}
	declaredFuncIndexes := vs.declared
	if err := m.addDeclaredFunctionIndexes(enabledFeatures, declaredFuncIndexes); err != nil {
		return err
	}
	var err error
	m.FunctionMayThrow = nil
	if enabledFeatures.IsEnabled(api.CoreFeatureExceptionHandling) {
		m.mayThrow = &reachBuilder{direct: make([]bool, len(functions)), imports: m.ImportFunctionCount}
	}
	m.FunctionNeedsEntryCheck, m.FunctionCallWork, m.FunctionEntryCheckWork = nil, nil, nil
	m.FunctionCallEffects = nil
	m.FunctionTailCallsOut, m.tailCallsOut = nil, nil
	m.callEffects = vs.callEffects.reset(m, uint32(len(functions)-len(m.FunctionSection)))
	m.ForeignFuncRefs = m.foreignFuncRefs(declaredFuncIndexes, functions, globals, tags)
	m.entryChecks = vs.entryChecks.reset(m, uint32(len(functions)-len(m.FunctionSection)))
	var legacy *legacyTranslator
	for idx := range m.FunctionSection {
		c := &m.CodeSection[idx]
		if c.GoFunc != nil {
			m.mayThrow.mark(Index(idx))
			m.callEffects.mark(Index(idx), callEffectsAll)
			continue
		}
		edges := len(m.entryChecks.edges)
		err = m.validateFunction(vs, enabledFeatures, Index(idx), functions, globals, memories, tables, tags, declaredFuncIndexes, br)
		if err == errLegacyExceptions {
			if legacy == nil {
				legacy = &legacyTranslator{m: m, tags: tags, features: enabledFeatures, br: br}
			}
			if err = legacy.translate(c, &m.TypeSection[m.FunctionSection[idx]]); err == nil {
				m.entryChecks.rewind(Index(idx), edges, uint32(len(c.Body)))
				err = m.validateFunction(vs, enabledFeatures, Index(idx), functions, globals, memories, tables, tags, declaredFuncIndexes, br)
			}
		}
		if err != nil {
			m.mayThrow, m.entryChecks, m.callEffects, m.tailCallsOut = nil, nil, nil, nil
			return fmt.Errorf("invalid %s: %w", m.funcDesc(SectionIDFunction, Index(idx)), err)
		}
	}
	m.FunctionNeedsEntryCheck, m.FunctionCallWork, m.FunctionEntryCheckWork = m.entryChecks.solve(declaredFuncIndexes)
	m.entryChecks = nil
	m.FunctionCallEffects = m.callEffects.solve()
	m.callEffects = nil
	m.FunctionTailCallsOut = noTailCallsOut
	if m.tailCallsOut != nil {
		m.FunctionTailCallsOut = m.tailCallsOut.solve()
		m.tailCallsOut = nil
	}
	if m.mayThrow != nil {
		m.FunctionMayThrow = m.mayThrow.solve()
		m.mayThrow = nil
	}
	return nil
}

// noTailCallsOut is FunctionTailCallsOut of a module with no return_call.
var noTailCallsOut = []bool{}

// tailCalls returns the builder of FunctionTailCallsOut, made when validation meets the first return_call
// of the module, whose function index space has n functions.
func (m *Module) tailCalls(n int) *reachBuilder {
	if m.tailCallsOut == nil {
		m.tailCallsOut = &reachBuilder{direct: make([]bool, n), imports: m.ImportFunctionCount}
	}
	return m.tailCallsOut
}

// declaredFunctionIndexes returns a set of function indexes that can be used as an immediate for OpcodeRefFunc instruction.
//
// The criteria for which function indexes can be available for that instruction is vague in the spec:
//
//   - "References: the list of function indices that occur in the module outside functions and can hence be used to form references inside them."
//   - https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/valid/conventions.html#contexts
//   - "Ref is the set funcidx(module with functions=ε, start=ε) , i.e., the set of function indices occurring in the module, except in its functions or start function."
//   - https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/valid/modules.html#valid-module
//
// To clarify, we reverse-engineer logic required to pass the WebAssembly Core specification 2.0 test suite:
// https://github.com/WebAssembly/spec/blob/d39195773112a22b245ffbe864bab6d1182ccb06/test/core/ref_func.wast#L78-L115
//
// To summarize, the function indexes OpcodeRefFunc can refer include:
//   - existing in an element section regardless of its mode (active, passive, declarative).
//   - defined as globals whose value type is ValueRefFunc.
//   - used as an exported function.
//
// See https://github.com/WebAssembly/reference-types/issues/31
// See https://github.com/WebAssembly/reference-types/issues/76
func (m *Module) declaredFunctionIndexes(enabledFeatures api.CoreFeatures) (map[Index]struct{}, error) {
	// Element segment entries dominate this set in any module with a function table, so size for them
	// up front rather than rehashing the map on the way up.
	n := len(m.ExportSection)
	for i := range m.ElementSection {
		n += len(m.ElementSection[i].Init)
	}
	ret := make(map[Index]struct{}, n)
	return ret, m.addDeclaredFunctionIndexes(enabledFeatures, ret)
}

// addDeclaredFunctionIndexes adds to ret what declaredFunctionIndexes returns.
func (m *Module) addDeclaredFunctionIndexes(enabledFeatures api.CoreFeatures, ret map[Index]struct{}) (err error) {
	for i := range m.ExportSection {
		exp := &m.ExportSection[i]
		if exp.Type == ExternTypeFunc {
			ret[exp.Index] = struct{}{}
		}
	}

	for i := range m.GlobalSection {
		g := &m.GlobalSection[i]

		_, initErr := constExprType(
			&g.Init,
			func(globalIndex Index) (ValueType, uint64, uint64, error) {
				vt, err := m.resolveConstExprGlobalType(enabledFeatures, SectionIDGlobal, Index(i), globalIndex)
				return vt, 0, 0, err
			},
			func(funcIndex Index) (Reference, error) {
				ret[funcIndex] = struct{}{}
				return 0, nil
			},
			constExprEnv{types: m.TypeSection, funcs: m},
		)

		if initErr != nil {
			err = fmt.Errorf("%s[%d] failed to initialize: %w", SectionIDName(SectionIDGlobal), i, initErr)
			return
		}
	}

	for i := range m.ElementSection {
		elem := &m.ElementSection[i]
		for _, v := range elem.Init {
			switch {
			case v == ElementInitNullReference, v&elementInitImportedGlobalReference != 0:
				// Neither a plain "ref.null" nor a "global.get" entry ever declares a function index.
			case v&elementInitExprReference != 0:
				// Rare path: fall back to the general evaluator over the stored expression, exactly as
				// before, since it may itself contain a ref.func (e.g. buried in an extended-const form).
				_, _ = constExprType(
					&elem.Exprs[v&^elementInitExprReference],
					func(globalIndex Index) (ValueType, uint64, uint64, error) {
						vt, err := m.resolveConstExprGlobalType(enabledFeatures, SectionIDElement, Index(i), globalIndex)
						return vt, 0, 0, err
					},
					func(funcIndex Index) (Reference, error) {
						ret[funcIndex] = struct{}{}
						return 0, nil
					},
					constExprEnv{types: m.TypeSection, funcs: m},
				)
			default:
				ret[v] = struct{}{}
			}
		}
	}
	return
}

func (m *Module) funcDesc(sectionID SectionID, sectionIndex Index) string {
	// Try to improve the error message by collecting any exports:
	var exportNames []string
	funcIdx := sectionIndex + m.ImportFunctionCount
	for i := range m.ExportSection {
		exp := &m.ExportSection[i]
		if exp.Index == funcIdx && exp.Type == ExternTypeFunc {
			exportNames = append(exportNames, fmt.Sprintf("%q", exp.Name))
		}
	}
	sectionIDName := SectionIDName(sectionID)
	if exportNames == nil {
		return fmt.Sprintf("%s[%d]", sectionIDName, sectionIndex)
	}
	sort.Strings(exportNames) // go map keys do not iterate consistently
	return fmt.Sprintf("%s[%d] export[%s]", sectionIDName, sectionIndex, strings.Join(exportNames, ","))
}

func (m *Module) validateMemory(memories []Memory, globals []GlobalType, enabledFeatures api.CoreFeatures) error {
	if len(memories) > int(MaximumMemoryIndex) {
		return fmt.Errorf("too many memories in a module: %d given with limit %d", len(memories), MaximumMemoryIndex)
	}
	// decodeMemorySection only rejects >1 *module-defined* memory; an imported
	// memory plus a module-defined one both land here, so the combined total
	// (imports + defined) needs its own multi-memory gate.
	if len(memories) > 1 {
		if err := enabledFeatures.RequireEnabled(api.CoreFeatureMultiMemory); err != nil {
			return fmt.Errorf("multiple memories are invalid as %w", err)
		}
	}

	var activeElementCount int
	for i := range m.DataSection {
		d := &m.DataSection[i]
		if !d.IsPassive() {
			activeElementCount++
		}
	}
	if activeElementCount > 0 && len(memories) == 0 {
		return fmt.Errorf("unknown memory")
	}

	// Constant expression can only reference imported globals.
	// https://github.com/WebAssembly/spec/blob/5900d839f38641989a9d8df2df4aee0513365d39/test/core/data.wast#L84-L91
	// An offset may name any global from 3.0 on, not just an imported one; see validateGlobals.
	visible := globals[:m.ImportGlobalCount]
	if readsDefinedGlobals(enabledFeatures) {
		visible = globals
	}
	for i := range m.DataSection {
		d := &m.DataSection[i]
		if !d.IsPassive() {
			if d.MemoryIndex >= uint32(len(memories)) {
				return fmt.Errorf("unknown memory %d for data segment", d.MemoryIndex)
			}
			// An active data segment's offset is given in the index type of the
			// memory it initializes: i64 for a 64-bit memory.
			if err := m.validateConstExpression(visible, 0, &d.OffsetExpression, memories[d.MemoryIndex].IndexType()); err != nil {
				return fmt.Errorf("calculate offset: %w", err)
			}
		}
	}
	return nil
}

func (m *Module) validateImports(enabledFeatures api.CoreFeatures) error {
	for i := range m.ImportSection {
		imp := &m.ImportSection[i]
		if imp.Module == "" {
			return fmt.Errorf("import[%d] has an empty module name", i)
		}
		switch imp.Type {
		case ExternTypeFunc:
			if u32.OutOfRange(imp.DescFunc, len(m.TypeSection)) {
				return fmt.Errorf("invalid import[%q.%q] function: type index out of range", imp.Module, imp.Name)
			}
		case ExternTypeGlobal:
			if !imp.DescGlobal.Mutable {
				continue
			}
			if err := enabledFeatures.RequireEnabled(api.CoreFeatureMutableGlobal); err != nil {
				return fmt.Errorf("invalid import[%q.%q] global: %w", imp.Module, imp.Name, err)
			}
		case ExternTypeTag:
			if u32.OutOfRange(imp.DescTag, len(m.TypeSection)) {
				return fmt.Errorf("invalid import[%q.%q] tag: type index out of range", imp.Module, imp.Name)
			}
			if len(m.TypeSection[imp.DescTag].Results) > 0 {
				return fmt.Errorf("invalid import[%q.%q] tag: tag types must have no results", imp.Module, imp.Name)
			}
		}
	}
	return nil
}

func (m *Module) validateExports(enabledFeatures api.CoreFeatures, functions []Index, globals []GlobalType, memories []Memory, tables []Table, tags []Index) error {
	for i := range m.ExportSection {
		exp := &m.ExportSection[i]
		index := exp.Index
		switch exp.Type {
		case ExternTypeFunc:
			if index >= uint32(len(functions)) {
				return fmt.Errorf("unknown function for export[%q]", exp.Name)
			}
		case ExternTypeGlobal:
			if index >= uint32(len(globals)) {
				return fmt.Errorf("unknown global for export[%q]", exp.Name)
			}
			if !globals[index].Mutable {
				continue
			}
			if err := enabledFeatures.RequireEnabled(api.CoreFeatureMutableGlobal); err != nil {
				return fmt.Errorf("invalid export[%q] global[%d]: %w", exp.Name, index, err)
			}
		case ExternTypeMemory:
			if index >= uint32(len(memories)) {
				return fmt.Errorf("memory for export[%q] out of range", exp.Name)
			}
		case ExternTypeTable:
			if index >= uint32(len(tables)) {
				return fmt.Errorf("table for export[%q] out of range", exp.Name)
			}
		case ExternTypeTag:
			if index >= uint32(len(tags)) {
				return fmt.Errorf("tag for export[%q] out of range", exp.Name)
			}
		}
	}
	return nil
}

func (m *Module) validateConstExpression(globals []GlobalType, numFuncs uint32, expr *ConstantExpression, expectedType ValueType) (err error) {
	typ, err := constExprType(
		expr,
		func(globalIndex Index) (ValueType, uint64, uint64, error) {
			if uint32(len(globals)) <= globalIndex {
				return 0, 0, 0, fmt.Errorf("global index out of range")
			}
			if globals[globalIndex].Mutable {
				return 0, 0, 0, errMutableConstExprGlobal(globalIndex)
			}
			return globals[globalIndex].ValType, 0, 0, nil
		},
		func(funcIndex Index) (Reference, error) {
			if funcIndex >= numFuncs {
				return 0, fmt.Errorf("ref.func index out of range [%d] with length %d", funcIndex, numFuncs-1)
			}
			return 0, nil
		},
		constExprEnv{types: m.TypeSection, funcs: m},
	)
	if err != nil {
		return err
	}
	if !isRefSubtypeOf(typ, expectedType, m.TypeSection) {
		return fmt.Errorf("const expression type mismatch expected %s but got %s", ValueTypeName(expectedType), ValueTypeName(typ))
	}
	return nil
}

func (m *Module) validateDataCountSection() (err error) {
	if m.DataCountSection != nil && int(*m.DataCountSection) != len(m.DataSection) {
		err = fmt.Errorf("data count section (%d) doesn't match the length of data section (%d)",
			*m.DataCountSection, len(m.DataSection))
	}
	return
}

func (m *ModuleInstance) buildTags(module *Module) {
	for i := range module.TagSection {
		tag := &module.TagSection[i]
		t := &TagInstance{
			Type: &module.TypeSection[tag.Type],
		}
		m.Tags[i+int(module.ImportTagCount)] = t
	}
}

func (m *ModuleInstance) buildGlobals(module *Module, funcRefResolver func(funcIndex Index) Reference) error {
	me := m.Engine
	engineOwnGlobal := me.OwnsGlobals()
	for i := Index(0); i < Index(len(module.GlobalSection)); i++ {
		gs := &module.GlobalSection[i]
		g := &GlobalInstance{}
		if engineOwnGlobal {
			g.Me = me
			g.Index = i + module.ImportGlobalCount
		}
		m.Globals[i+module.ImportGlobalCount] = g
		g.Type = gs.Type
		// Globals are built in order, so everything an initializer is allowed to name -- the imports, plus
		// every global declared before this one -- is already in place. Validation decides what is
		// allowed; this only has to make it reachable.
		if err := g.initialize(m.Globals[:i+module.ImportGlobalCount], &gs.Init, funcRefResolver,
			constExprEnv{types: module.TypeSection, inst: m, funcs: module}); err != nil {
			return fmt.Errorf("global[%d]: %w", i, err)
		}
	}
	return nil
}

// readsDefinedGlobals reports whether a constant expression may read a module-defined global. Up to 2.0
// it may read only an imported one; 3.0 lifted that as part of GC, not extended-const.
func readsDefinedGlobals(enabledFeatures api.CoreFeatures) bool {
	return enabledFeatures.IsEnabled(api.CoreFeatureGC)
}

func errMutableConstExprGlobal(idx Index) error {
	return fmt.Errorf("constant expression required: global.get %d of a mutable global", idx)
}

func (m *Module) resolveConstExprGlobalType(enabledFeatures api.CoreFeatures, sectionID SectionID, sectionIdx Index, idx Index) (ValueType, error) {
	if idx < m.ImportGlobalCount {
		// Imports are not exclusively globals. This is the current global index in the loop.
		cur := uint32(0)
		for i := range m.ImportSection {
			imp := &m.ImportSection[i]
			if imp.Type != ExternTypeGlobal {
				continue
			}
			if idx == cur {
				if imp.DescGlobal.Mutable {
					return 0, errMutableConstExprGlobal(idx)
				}
				return imp.DescGlobal.ValType, nil
			}
			cur++
		}

		// should not happen as idx < ImportGlobalCount
		return 0, fmt.Errorf("index %d not found in imported globals", idx)
	}

	if !readsDefinedGlobals(enabledFeatures) {
		return 0, fmt.Errorf("%s[%d] (global.get %d): out of range of imported globals", SectionIDName(sectionID), sectionIdx, idx)
	}

	defined := idx - m.ImportGlobalCount

	// A global's initializer sees only the globals declared before it.
	if sectionID == SectionIDGlobal && defined >= sectionIdx {
		return 0, fmt.Errorf("%s[%d] global %d out of range of initialized globals", SectionIDName(sectionID), sectionIdx, idx)
	}

	if defined >= uint32(len(m.GlobalSection)) {
		return 0, fmt.Errorf("%s[%d] (global.get %d): out of range of initialized globals", SectionIDName(sectionID), sectionIdx, idx)
	}

	g := &m.GlobalSection[defined].Type
	if g.Mutable {
		return 0, errMutableConstExprGlobal(idx)
	}
	return g.ValType, nil
}

func paramNames(localNames IndirectNameMap, funcIdx uint32, paramLen int) []string {
	for i := range localNames {
		nm := &localNames[i]
		// Only build parameter names if we have one for each.
		if nm.Index != funcIdx || len(nm.NameMap) < paramLen {
			continue
		}

		ret := make([]string, paramLen)
		for j := range nm.NameMap {
			p := &nm.NameMap[j]
			if int(p.Index) < paramLen {
				ret[p.Index] = p.Name
			}
		}
		return ret
	}
	return nil
}

func (m *ModuleInstance) buildMemory(module *Module, allocator api.MemoryAllocator, s *Store) error {
	// A 64-bit memory's declared minimum is bounded only by the specification's
	// 2^48-page ceiling at validation time -- the specification requires a
	// module declaring that much to be *valid*, so the embedder's far smaller
	// allocation limit cannot be applied there without rejecting conformant
	// modules. It is applied here instead, before anything is allocated, and
	// the sum is bounded the same way decodeMemorySection bounds a 32-bit
	// module's: one module must not be able to demand N times the configured
	// ceiling just by declaring N memories. Every memory counts against one
	// total, whatever its index type, so mixing the two cannot add the two
	// ceilings together; the total is bounded by the more permissive of them.
	aggregate := s.maxMemoryLimitPages()
	var total uint64
	for i := range module.MemorySection {
		memSec := &module.MemorySection[i]
		limit := s.memoryLimitPages(memSec)
		if memSec.Min > limit {
			return fmt.Errorf("memory[%d] minimum of %d pages (%s) exceeds the limit of %d pages (%s)",
				i, memSec.Min, PagesToUnitOfBytes(memSec.Min), limit, PagesToUnitOfBytes(limit))
		}
		// No overflow: total is at most aggregate here or the loop has already
		// returned, and Min is at most limit, which is at most aggregate.
		total += memSec.Min
		if total > aggregate {
			return fmt.Errorf("total memory minimum across %d memories (%d pages) exceeds %d pages",
				i+1, total, aggregate)
		}
	}

	idx := module.ImportMemoryCount
	for i := range module.MemorySection {
		memSec := &module.MemorySection[i]
		mem := NewMemoryInstance(memSec, allocator, m.Engine, s.memoryLimitPages(memSec))
		poolAuditHold(mem, m)
		mem.definition = &module.MemoryDefinitionSection[idx]
		mem.index = idx
		m.Memories[idx] = mem
		idx++
	}
	return nil
}

// Index is the offset in an index, not necessarily an absolute position in a Module section. This is because
// indexs are often preceded by a corresponding type in the Module.ImportSection.
//
// For example, the function index starts with any ExternTypeFunc in the Module.ImportSection followed by
// the Module.FunctionSection
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-index
type Index = uint32

// FunctionType is a possibly empty function signature.
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#function-types%E2%91%A0
type FunctionType struct {
	// Params are the possibly empty sequence of value types accepted by a function with this signature.
	Params []ValueType

	// Results are the possibly empty sequence of value types returned by a function with this signature.
	//
	// Note: In WebAssembly 1.0 (20191205), there can be at most one result.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#result-types%E2%91%A0
	Results []ValueType

	// string is cached as it is used both for String and key
	string string

	// ParamNumInUint64 is the number of uint64 values requires to represent the Wasm param type.
	ParamNumInUint64 int

	// ResultsNumInUint64 is the number of uint64 values requires to represent the Wasm result type.
	ResultNumInUint64 int

	// RecGroupSize is the size of the rec group this type belongs to.
	// Standalone types (not in an explicit rec group) have RecGroupSize 1.
	RecGroupSize int

	// RecGroupPosition is the 0-based position of this type within its rec group.
	RecGroupPosition int

	// CompositeKind says whether this is a function, struct or array type. Its zero value is
	// CompositeKindFunc, so every FunctionType built before the GC proposal stays a function type.
	CompositeKind CompositeKind

	// Fields are the struct fields when CompositeKind is CompositeKindStruct, or the single element type
	// when it is CompositeKindArray. Nil for function types.
	Fields []FieldType

	// Supertype is the index of the declared supertype, valid only when HasSupertype is set.
	Supertype Index

	// HasSupertype is set when the type was declared `sub $x` with a supertype.
	HasSupertype bool

	// Extensible is set when the type was declared `sub` without `final`, i.e. other types may name it as a
	// supertype. A plain comptype in the type section is implicitly final, which is this field's zero value.
	Extensible bool

	// CanonicalIndex is the index of the first type in this module structurally identical to this one, under
	// the iso-recursive rule. Set by CanonicalizeTypes; see there for why concrete references compare through
	// it rather than by their own index.
	CanonicalIndex Index

	// FieldSlots is where each field starts in a GCObject's flat word array, with one extra entry holding
	// the total. Every storage type occupies one word except v128, which takes two, so this is the identity
	// for all but a type with a vector field. Nil for a function type. See CacheFieldSlots.
	FieldSlots []uint32
}

// CacheFieldSlots computes FieldSlots. Call it once, while this type is exclusively owned -- the decoder does
// it as each type is read -- since the engines read it from guest execution on any number of goroutines.
func (f *FunctionType) CacheFieldSlots() {
	if f.CompositeKind == CompositeKindFunc || f.FieldSlots != nil {
		return
	}
	f.FieldSlots = make([]uint32, len(f.Fields)+1)
	var slot uint32
	for i, fd := range f.Fields {
		f.FieldSlots[i] = slot
		slot += SlotsForStorageType(fd.Type)
	}
	f.FieldSlots[len(f.Fields)] = slot
}

// SlotsForStorageType is how many uint64 words one value of a storage type occupies in a GCObject.
func SlotsForStorageType(st ValueType) uint32 {
	if st == ValueTypeV128 {
		return 2
	}
	return 1
}

// CompositeKind is the shape of a defined type: a function, a struct or an array.
type CompositeKind byte

const (
	CompositeKindFunc CompositeKind = iota
	CompositeKindStruct
	CompositeKindArray
)

// FieldType is a struct field or array element: a storage type plus mutability.
type FieldType struct {
	// Type is a ValueType, or one of the packed types ValueTypeI8 / ValueTypeI16.
	Type    ValueType
	Mutable bool
}

func (f *FunctionType) CacheNumInUint64() {
	if f.ParamNumInUint64 == 0 {
		for _, tp := range f.Params {
			f.ParamNumInUint64++
			if tp == ValueTypeV128 {
				f.ParamNumInUint64++
			}
		}
	}

	if f.ResultNumInUint64 == 0 {
		for _, tp := range f.Results {
			f.ResultNumInUint64++
			if tp == ValueTypeV128 {
				f.ResultNumInUint64++
			}
		}
	}
}

// EqualsSignature returns true if the function type has the same parameters and results.
func (f *FunctionType) EqualsSignature(params []ValueType, results []ValueType) bool {
	return slices.Equal(f.Params, params) && slices.Equal(f.Results, results)
}

// EqualsType returns true if the function types are structurally equal AND
// belong to the same rec group position/size (GC proposal type identity).
func (f *FunctionType) EqualsType(other *FunctionType) bool {
	if !f.EqualsSignature(other.Params, other.Results) {
		return false
	}
	if f.CompositeKind != other.CompositeKind || !slices.Equal(f.Fields, other.Fields) {
		return false
	}
	if f.HasSupertype != other.HasSupertype || (f.HasSupertype && f.Supertype != other.Supertype) ||
		f.Extensible != other.Extensible {
		return false
	}
	return f.RecGroupSize == other.RecGroupSize && f.RecGroupPosition == other.RecGroupPosition
}

// key gets the key for Store.typeIDs. e.g. "i32_v" for one i32 parameter and no (void) result.
//
// This never writes to f. A FunctionType is shared by every instance created from one CompiledModule, and key()
// is reached from guest execution -- internal/emscripten (*InvokeFunc).Call and table.LookupFunction both call it
// while wasm is running, on any number of goroutines. Caching here would be a data race on f.string (the shape of
// https://github.com/tetratelabs/wazero/issues/2520). Callers that own f exclusively -- the decoder, host module
// assembly -- call CacheKey first, which makes this a pure read from then on.
func (f *FunctionType) key() string {
	if f.string != "" {
		return f.string
	}
	return f.buildKey()
}

// CacheKey computes and stores key(), so later key()/String() calls are pure reads.
//
// Call this only while f is exclusively owned, i.e. before it is reachable from a second goroutine: during decode,
// or as a host FunctionType is constructed. It is a no-op once the key is set.
func (f *FunctionType) CacheKey() {
	if f.string == "" {
		f.string = f.buildKey()
	}
}

// buildKey generates the key. It appends into a stack buffer and converts once, so the only allocation is the
// returned string: a strings.Builder here cost two, since fmt.Fprintf's io.Writer forced the builder to the
// heap on top of its own buffer. 96 bytes covers any function type whose operands are numeric or plain
// reference types; a longer one just grows the append.
func (f *FunctionType) buildKey() string {
	var stack [96]byte
	buf := stack[:0]
	for _, b := range f.Params {
		buf = append(buf, ValueTypeName(b)...)
	}
	if len(f.Params) == 0 {
		buf = append(buf, "v_"...)
	} else {
		buf = append(buf, '_')
	}
	for _, b := range f.Results {
		buf = append(buf, ValueTypeName(b)...)
	}
	if len(f.Results) == 0 {
		buf = append(buf, 'v')
	}
	if f.RecGroupSize > 1 {
		buf = append(buf, "|rec"...)
		buf = strconv.AppendUint(buf, uint64(f.RecGroupPosition), 10)
		buf = append(buf, '/')
		buf = strconv.AppendUint(buf, uint64(f.RecGroupSize), 10)
	}
	buf = f.writeCompositeKey(buf, strconv.FormatUint(uint64(f.Supertype), 10), ValueTypeName)
	return string(buf)
}

// writeCompositeKey appends the parts of a key that only a GC type can have: the composite kind and its
// fields, the supertype, and whether the type is extensible. It writes nothing at all for a plain final
// function type, so pre-GC keys keep their exact historical spelling.
//
// super is how the supertype should be spelled -- a local index for a module-local key, a FunctionTypeID for
// the store-wide one -- and fieldName likewise renders a field's type. See structuralTypeKey.
func (f *FunctionType) writeCompositeKey(b []byte, super string, fieldName func(ValueType) string) []byte {
	if f.CompositeKind != CompositeKindFunc {
		b = append(b, '|')
		if f.CompositeKind == CompositeKindStruct {
			b = append(b, "struct"...)
		} else {
			b = append(b, "array"...)
		}
		for _, fd := range f.Fields {
			b = append(b, ' ')
			if fd.Mutable {
				b = append(b, "mut "...)
			}
			b = append(b, fieldName(fd.Type)...)
		}
	}
	if f.HasSupertype {
		b = append(b, "|sub"...)
		b = append(b, super...)
	}
	if f.Extensible {
		b = append(b, "|open"...)
	}
	return b
}

// String implements fmt.Stringer.
func (f *FunctionType) String() string {
	return f.key()
}

// Import is the binary representation of an import indicated by Type
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-import
type Import struct {
	Type ExternType
	// Module is the possibly empty primary namespace of this import
	Module string
	// Module is the possibly empty secondary namespace of this import
	Name string
	// DescFunc is the index in Module.TypeSection when Type equals ExternTypeFunc
	DescFunc Index
	// DescTable is the inlined Table when Type equals ExternTypeTable
	DescTable Table
	// DescMem is the inlined Memory when Type equals ExternTypeMemory
	DescMem *Memory
	// DescGlobal is the inlined GlobalType when Type equals ExternTypeGlobal
	DescGlobal GlobalType
	// DescTag is the type index when Type equals ExternTypeTag
	DescTag Index
	// IndexPerType has the index of this import per ExternType.
	IndexPerType Index
}

// Memory describes the limits of pages (64KB) in a memory.
type Memory struct {
	Min, Cap, Max uint64
	// IsMaxEncoded true if the Max is encoded in the original binary.
	IsMaxEncoded bool
	// IsShared true if the memory is shared for access from multiple agents.
	IsShared bool
	// IsMemory64 true if this memory is indexed by i64 instead of i32, per the
	// memory64 proposal. Its page counts are then bounded by Memory64LimitPages
	// rather than MemoryLimitPages.
	IsMemory64 bool

	// capHighWaterPages is the largest backing allocation any instance of this
	// memory has been observed to need. It starts at zero and is raised by
	// MemoryInstance.Grow whenever a Go fallback grow has to reallocate;
	// NewMemoryInstance then sizes the next instance's backing to it, so a
	// module that always grows to the same working set stops paying for that
	// reallocation and its copy after the first instantiation.
	//
	// This is a same-process hint, not module state: it never changes what the
	// module observes -- the logical size still starts at Min and growth is
	// still bounded by Max -- it is not serialized with the compilation cache,
	// and losing it only costs one reallocation.
	//
	// Read and written atomically, through the pointer MemoryInstance holds,
	// because one compiled module may be instantiated concurrently. Pages
	// rather than bytes, and 32 rather than 64 bits, so the atomics need no
	// alignment argument: a 64-bit field is only 4-byte aligned on GOARCH=386,
	// arm and wasm, where a misaligned 64-bit atomic panics (see
	// MemoryInstance.sizeBytes for the field that does have to fight this). A
	// page count that overflows uint32 is 256 TiB of backing, which no host
	// allocates. A plain field rather than atomic.Uint32 so that Memory stays
	// copyable, which the decoder relies on.
	capHighWaterPages uint32
}

// IndexType returns the value type of the addresses, sizes and lengths this
// memory is indexed by: ValueTypeI64 for a 64-bit memory, ValueTypeI32
// otherwise.
func (m *Memory) IndexType() ValueType {
	if m.IsMemory64 {
		return ValueTypeI64
	}
	return ValueTypeI32
}

// Validate ensures values assigned to Min, Cap and Max are within valid thresholds.
func (m *Memory) Validate(memoryLimitPages uint64) error {
	min, capacity, max := m.Min, m.Cap, m.Max

	if max > memoryLimitPages {
		return fmt.Errorf("max %d pages (%s) over limit of %d pages (%s)",
			max, PagesToUnitOfBytes(max), memoryLimitPages, PagesToUnitOfBytes(memoryLimitPages))
	} else if min > memoryLimitPages {
		return fmt.Errorf("min %d pages (%s) over limit of %d pages (%s)",
			min, PagesToUnitOfBytes(min), memoryLimitPages, PagesToUnitOfBytes(memoryLimitPages))
	} else if min > max {
		return fmt.Errorf("min %d pages (%s) > max %d pages (%s)",
			min, PagesToUnitOfBytes(min), max, PagesToUnitOfBytes(max))
	} else if capacity < min {
		return fmt.Errorf("capacity %d pages (%s) less than minimum %d pages (%s)",
			capacity, PagesToUnitOfBytes(capacity), min, PagesToUnitOfBytes(min))
	} else if capacity > memoryLimitPages {
		return fmt.Errorf("capacity %d pages (%s) over limit of %d pages (%s)",
			capacity, PagesToUnitOfBytes(capacity), memoryLimitPages, PagesToUnitOfBytes(memoryLimitPages))
	}
	return nil
}

// Tag represents an exception tag defined in the tag section.
// The Type field is an index into the TypeSection; the referenced function type
// must have empty results (tags carry parameters but produce no results).
type Tag struct {
	Type Index
}

type GlobalType struct {
	ValType ValueType
	Mutable bool
}

type Global struct {
	Type GlobalType
	Init ConstantExpression
}

// Export is the binary representation of an export indicated by Type
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-export
type Export struct {
	Type ExternType

	// Name is what the host refers to this definition as.
	Name string

	// Index is the index of the definition to export, the index is by Type
	// e.g. If ExternTypeFunc, this is a position in the function index.
	Index Index
}

// Code is an entry in the Module.CodeSection containing the locals and body of the function.
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-code
type Code struct {
	// LocalTypes are any function-scoped variables in insertion order.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-local
	LocalTypes []ValueType

	// Body is a sequence of expressions ending in OpcodeEnd
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-expr
	//
	// Note: the native engine sets this to nil once it has compiled the
	// module, from source or a cache, as it no longer needs it.
	Body []byte

	// GoFunc is non-nil when IsHostFunction and defined in go, either
	// api.GoFunction or api.GoModuleFunction. When present, LocalTypes and Body must
	// be nil.
	//
	// Note: This has no serialization format, so is not encodable.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#host-functions%E2%91%A2
	GoFunc interface{}

	// BodyOffsetInCodeSection is the offset of the beginning of the body in the code section.
	// This is used for DWARF based stack trace where a program counter represents an offset in code section.
	BodyOffsetInCodeSection uint64

	// BranchHints are what the module's branch hint section says about this function's if and br_if
	// instructions, in increasing Offset order.
	BranchHints []BranchHint
}

// BranchHint is an entry of the branch hint section, metadata.code.branch_hint: the if or br_if at Offset in
// Code.Body is likely to branch, or likely not to. Producers that know their hot paths emit it, and it shapes
// only where code is placed, never what it does.
//
// See https://github.com/WebAssembly/branch-hinting/blob/main/proposals/branch-hinting/Overview.md
type BranchHint struct {
	Offset uint32
	Likely bool
}

type DataSegment struct {
	OffsetExpression ConstantExpression
	Init             []byte
	Passive          bool
	// MemoryIndex is the index of the memory this (active) segment initializes.
	// Only nonzero when api.CoreFeatureMultiMemory is enabled.
	MemoryIndex Index
}

// IsPassive returns true if this data segment is "passive" in the sense that memory offset and
// index is determined at runtime and used by OpcodeMemoryInitName instruction in the bulk memory
// operations proposal.
//
// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/appendix/changes.html#bulk-memory-and-table-instructions
func (d *DataSegment) IsPassive() bool {
	return d.Passive
}

// NameSection represent the known custom name subsections defined in the WebAssembly Binary Format
//
// Note: This can be nil if no names were decoded for any reason including configuration.
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#name-section%E2%91%A0
type NameSection struct {
	// ModuleName is the symbolic identifier for a module. e.g. math
	//
	// Note: This can be empty for any reason including configuration.
	ModuleName string

	// FunctionNames is an association of a function index to its symbolic identifier. e.g. add
	//
	// * the key (idx) is in the function index, where module defined functions are preceded by imported ones.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#functions%E2%91%A7
	//
	// For example, assuming the below text format is the second import, you would expect FunctionNames[1] = "mul"
	//	(import "Math" "Mul" (func $mul (param $x f32) (param $y f32) (result f32)))
	//
	// Note: FunctionNames are only used for debugging. At runtime, functions are called based on raw numeric index.
	// Note: This can be nil for any reason including configuration.
	FunctionNames NameMap

	// LocalNames contains symbolic names for function parameters or locals that have one.
	//
	// Note: In the Text Format, function local names can inherit parameter
	// names from their type. Here are some examples:
	//  * (module (import (func (param $x i32) (param i32))) (func (type 0))) = [{0, {x,0}}]
	//  * (module (import (func (param i32) (param $y i32))) (func (type 0) (local $z i32))) = [0, [{y,1},{z,2}]]
	//  * (module (func (param $x i32) (local $y i32) (local $z i32))) = [{x,0},{y,1},{z,2}]
	//
	// Note: LocalNames are only used for debugging. At runtime, locals are called based on raw numeric index.
	// Note: This can be nil for any reason including configuration.
	LocalNames IndirectNameMap

	// ResultNames is a wazy-specific mechanism to store result names.
	ResultNames IndirectNameMap
}

// CustomSection contains the name and raw data of a custom section.
type CustomSection struct {
	Name string
	Data []byte
}

// NameMap associates an index with any associated names.
//
// Note: Often the index bridges multiple sections. For example, the function index starts with any
// ExternTypeFunc in the Module.ImportSection followed by the Module.FunctionSection
//
// Note: NameMap is unique by NameAssoc.Index, but NameAssoc.Name needn't be unique.
// Note: When encoding in the Binary format, this must be ordered by NameAssoc.Index
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-namemap
type NameMap []NameAssoc

type NameAssoc struct {
	Index Index
	Name  string
}

// IndirectNameMap associates an index with an association of names.
//
// Note: IndirectNameMap is unique by NameMapAssoc.Index, but NameMapAssoc.NameMap needn't be unique.
// Note: When encoding in the Binary format, this must be ordered by NameMapAssoc.Index
// https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#binary-indirectnamemap
type IndirectNameMap []NameMapAssoc

type NameMapAssoc struct {
	Index   Index
	NameMap NameMap
}

// AllDeclarations returns all declarations for functions, globals, memories, tables and tags in a module including imported ones.
func (m *Module) AllDeclarations() (functions []Index, globals []GlobalType, memories []Memory, tables []Table, tags []Index, err error) {
	// Size from the import counts the decoder already cached plus the local section lengths, so none of the
	// five appends below regrows. A count left zero by a hand-built Module only costs the old growth.
	if n := m.ImportFunctionCount + Index(len(m.FunctionSection)); n > 0 {
		functions = make([]Index, 0, n)
	}
	if n := m.ImportGlobalCount + Index(len(m.GlobalSection)); n > 0 {
		globals = make([]GlobalType, 0, n)
	}
	if n := m.ImportMemoryCount + Index(len(m.MemorySection)); n > 0 {
		memories = make([]Memory, 0, n)
	}
	if n := m.ImportTableCount + Index(len(m.TableSection)); n > 0 {
		tables = make([]Table, 0, n)
	}
	if n := m.ImportTagCount + Index(len(m.TagSection)); n > 0 {
		tags = make([]Index, 0, n)
	}
	for i := range m.ImportSection {
		imp := &m.ImportSection[i]
		switch imp.Type {
		case ExternTypeFunc:
			functions = append(functions, imp.DescFunc)
		case ExternTypeGlobal:
			globals = append(globals, imp.DescGlobal)
		case ExternTypeMemory:
			memories = append(memories, *imp.DescMem)
		case ExternTypeTable:
			tables = append(tables, imp.DescTable)
		case ExternTypeTag:
			tags = append(tags, imp.DescTag)
		}
	}

	functions = append(functions, m.FunctionSection...)
	for i := range m.GlobalSection {
		g := &m.GlobalSection[i]
		globals = append(globals, g.Type)
	}
	for i := range m.TagSection {
		t := &m.TagSection[i]
		tags = append(tags, t.Type)
	}
	memories = append(memories, m.MemorySection...)
	if m.TableSection != nil {
		tables = append(tables, m.TableSection...)
	}
	return
}

// SectionID identifies the sections of a Module in the WebAssembly 1.0 (20191205) Binary Format.
//
// Note: these are defined in the wasm package, instead of the binary package, as a key per section is needed regardless
// of format, and deferring to the binary type avoids confusion.
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#sections%E2%91%A0
type SectionID = byte

const (
	// SectionIDCustom includes the standard defined NameSection and possibly others not defined in the standard.
	SectionIDCustom SectionID = iota // don't add anything not in https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#sections%E2%91%A0
	SectionIDType
	SectionIDImport
	SectionIDFunction
	SectionIDTable
	SectionIDMemory
	SectionIDGlobal
	SectionIDExport
	SectionIDStart
	SectionIDElement
	SectionIDCode
	SectionIDData

	// SectionIDDataCount may exist in WebAssembly 2.0 or WebAssembly 1.0 with CoreFeatureBulkMemoryOperations enabled.
	//
	// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/binary/modules.html#data-count-section
	// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/appendix/changes.html#bulk-memory-and-table-instructions
	SectionIDDataCount

	// SectionIDTag is for exception handling tags.
	//
	// See https://github.com/WebAssembly/exception-handling/blob/main/proposals/exception-handling/Exceptions.md
	SectionIDTag SectionID = 13
)

// SectionIDName returns the canonical name of a module section.
// https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#sections%E2%91%A0
func SectionIDName(sectionID SectionID) string {
	switch sectionID {
	case SectionIDCustom:
		return "custom"
	case SectionIDType:
		return "type"
	case SectionIDImport:
		return "import"
	case SectionIDFunction:
		return "function"
	case SectionIDTable:
		return "table"
	case SectionIDMemory:
		return "memory"
	case SectionIDGlobal:
		return "global"
	case SectionIDExport:
		return "export"
	case SectionIDStart:
		return "start"
	case SectionIDElement:
		return "element"
	case SectionIDCode:
		return "code"
	case SectionIDData:
		return "data"
	case SectionIDDataCount:
		return "data_count"
	case SectionIDTag:
		return "tag"
	}
	return "unknown"
}

// ValueType represents a WebAssembly value type as a uint64.
//
// Layout:
//
//	bits  0-7:  kind byte (backward-compatible with api.ValueType)
//	bits  8-15: flags (nullability, concrete ref)
//	bits 32-63: type index (for concrete refs like (ref $3))
type ValueType uint64

const (
	flagNonNullable ValueType = 1 << 8
	flagConcreteRef ValueType = 1 << 9
)

const (
	ValueTypeI32       ValueType = 0x7f
	ValueTypeI64       ValueType = 0x7e
	ValueTypeF32       ValueType = 0x7d
	ValueTypeF64       ValueType = 0x7c
	ValueTypeV128      ValueType = 0x7b
	ValueTypeFuncref   ValueType = 0x70
	ValueTypeExternref ValueType = 0x6f
	ValueTypeExnref    ValueType = 0x69
)

// The abstract heap types added by the GC proposal, in their `ref null` (short) spelling. Like the pre-GC
// reference kinds above, each kind byte is the heap type's binary encoding, i.e. byte(0x80 + heapType).
const (
	ValueTypeNullExnref    ValueType = 0x74 // (ref null noexn)
	ValueTypeNullFuncref   ValueType = 0x73 // (ref null nofunc)
	ValueTypeNullExternref ValueType = 0x72 // (ref null noextern)
	ValueTypeNullref       ValueType = 0x71 // (ref null none)
	ValueTypeAnyref        ValueType = 0x6e
	ValueTypeEqref         ValueType = 0x6d
	ValueTypeI31ref        ValueType = 0x6c
	ValueTypeStructref     ValueType = 0x6b
	ValueTypeArrayref      ValueType = 0x6a
)

// The packed storage types of the GC proposal. These are valid only as a struct field or array element type,
// never as a value type, so they are rejected everywhere decodeValueType is used.
const (
	ValueTypeI8  ValueType = 0x78
	ValueTypeI16 ValueType = 0x77
)

// Kind returns the base type byte (bits 0-7).
func (v ValueType) Kind() byte { return byte(v) }

// IsRef returns true if this is a reference type (including non-nullable variants).
//
// 0x69..0x74 is exactly the set of abstract heap type encodings: exn, array, i31, struct, eq, any, extern, func,
// none, noextern, nofunc, noexn. Nothing else lives in that range -- the numeric kinds start at v128 (0x7b) --
// so one range test replaces a per-kind list that would now be twelve comparisons long.
func (v ValueType) IsRef() bool {
	k := v.Kind()
	return (k >= ValueTypeExnref.Kind() && k <= ValueTypeNullExnref.Kind()) || v&flagConcreteRef != 0
}

// IsNullable returns true if this reference type is nullable. Must only be called on ref types.
func (v ValueType) IsNullable() bool { return v.IsRef() && v&flagNonNullable == 0 }

// IsConcreteRef returns true if this is a concrete reference type with a type index.
func (v ValueType) IsConcreteRef() bool { return v&flagConcreteRef != 0 }

// TypeIndex returns the concrete type index (bits 32-63).
func (v ValueType) TypeIndex() uint32 { return uint32(v >> 32) }

// AsNonNullable returns a copy with the non-nullable flag set.
func (v ValueType) AsNonNullable() ValueType { return v | flagNonNullable }

// AsNullable returns a copy with the non-nullable flag cleared.
func (v ValueType) AsNullable() ValueType { return v &^ flagNonNullable }

// ValueTypeConcreteRef creates a concrete reference type with the given type index and nullability.
func ValueTypeConcreteRef(typeIndex uint32, nullable bool) ValueType {
	v := ValueTypeFuncref | flagConcreteRef | ValueType(typeIndex)<<32
	if !nullable {
		v |= flagNonNullable
	}
	return v
}

const (
	// RefPrefixNullable is the binary encoding prefix for nullable reference types (ref null <heaptype>).
	RefPrefixNullable byte = 0x63
	// RefPrefixNonNullable is the binary encoding prefix for non-nullable reference types (ref <heaptype>).
	RefPrefixNonNullable byte = 0x64
)

const (
	// HeapTypeFunc is the abstract heap type for function references.
	HeapTypeFunc int64 = -16
	// HeapTypeExtern is the abstract heap type for external references.
	HeapTypeExtern int64 = -17
	// HeapTypeExn is the abstract heap type for exception references.
	HeapTypeExn int64 = -23

	// The nine abstract heap types added by the GC proposal.
	HeapTypeNoExn    int64 = -12
	HeapTypeNoFunc   int64 = -13
	HeapTypeNoExtern int64 = -14
	HeapTypeNone     int64 = -15
	HeapTypeAny      int64 = -18
	HeapTypeEq       int64 = -19
	HeapTypeI31      int64 = -20
	HeapTypeStruct   int64 = -21
	HeapTypeArray    int64 = -22
)

// AbstractHeapTypeValueType maps an abstract heap type to the ValueType of its nullable reference, or returns
// false if ht is not a known abstract heap type. Every kind byte is byte(0x80+ht) by construction, so the map
// is a membership test plus that arithmetic.
func AbstractHeapTypeValueType(ht int64) (ValueType, bool) {
	switch ht {
	case HeapTypeFunc, HeapTypeExtern, HeapTypeExn,
		HeapTypeNoExn, HeapTypeNoFunc, HeapTypeNoExtern, HeapTypeNone,
		HeapTypeAny, HeapTypeEq, HeapTypeI31, HeapTypeStruct, HeapTypeArray:
		return ValueType(uint8(ht + 0x80)), true
	}
	return 0, false
}

// IsGCHeapType returns true if vt's kind is one of the abstract heap types the GC proposal adds. Used to gate
// them on api.CoreFeatureGC.
func (v ValueType) IsGCHeapType() bool {
	switch v.Kind() {
	case ValueTypeNullExnref.Kind(), ValueTypeNullFuncref.Kind(), ValueTypeNullExternref.Kind(),
		ValueTypeNullref.Kind(), ValueTypeAnyref.Kind(), ValueTypeEqref.Kind(), ValueTypeI31ref.Kind(),
		ValueTypeStructref.Kind(), ValueTypeArrayref.Kind():
		return true
	}
	return false
}

// ValueTypeName returns the name of a ValueType.
func ValueTypeName(t ValueType) string {
	if t.IsConcreteRef() {
		if t.IsNullable() {
			return fmt.Sprintf("(ref null %d)", t.TypeIndex())
		}
		return fmt.Sprintf("(ref %d)", t.TypeIndex())
	}
	switch t.AsNullable() {
	case ValueTypeI32:
		return "i32"
	case ValueTypeI64:
		return "i64"
	case ValueTypeF32:
		return "f32"
	case ValueTypeF64:
		return "f64"
	case ValueTypeV128:
		return "v128"
	case ValueTypeFuncref:
		if !t.IsNullable() {
			return "(ref func)"
		}
		return "funcref"
	case ValueTypeExternref:
		if !t.IsNullable() {
			return "(ref extern)"
		}
		return "externref"
	case ValueTypeExnref:
		if !t.IsNullable() {
			return "(ref exn)"
		}
		return "exnref"
	case ValueTypeI8:
		return "i8"
	case ValueTypeI16:
		return "i16"
	}
	if name, ok := gcRefNames[t.AsNullable()]; ok {
		if !t.IsNullable() {
			return "(ref " + name.heap + ")"
		}
		return name.short
	}
	return "unknown"
}

var gcRefNames = map[ValueType]struct{ heap, short string }{
	ValueTypeNullExnref:    {"noexn", "nullexnref"},
	ValueTypeNullFuncref:   {"nofunc", "nullfuncref"},
	ValueTypeNullExternref: {"noextern", "nullexternref"},
	ValueTypeNullref:       {"none", "nullref"},
	ValueTypeAnyref:        {"any", "anyref"},
	ValueTypeEqref:         {"eq", "eqref"},
	ValueTypeI31ref:        {"i31", "i31ref"},
	ValueTypeStructref:     {"struct", "structref"},
	ValueTypeArrayref:      {"array", "arrayref"},
}

func isReferenceValueType(vt ValueType) bool {
	return vt.IsRef()
}

// isRefSubtypeOf returns true if actual is a subtype of (or equal to) expected, over the reference type
// lattice: non-nullable is a subtype of nullable, concrete refs sit under the abstract top of their composite
// kind, and the GC abstract heap types form the hierarchy in gc.go.
//
// types is the type section the concrete indices in actual/expected refer to. See isHeapSubtype for when it
// may be nil.
func isRefSubtypeOf(actual, expected ValueType, types []FunctionType) bool {
	return valueTypeMatches(actual, expected, types)
}

// areRefTypesCompatible returns true if either type is a subtype of the other.
func areRefTypesCompatible(a, b ValueType, types []FunctionType) bool {
	return isRefSubtypeOf(a, b, types) || isRefSubtypeOf(b, a, types)
}

// ExternType is an alias of api.ExternType defined to simplify imports.
type ExternType = api.ExternType

const (
	ExternTypeFunc       = api.ExternTypeFunc
	ExternTypeFuncName   = api.ExternTypeFuncName
	ExternTypeTable      = api.ExternTypeTable
	ExternTypeTableName  = api.ExternTypeTableName
	ExternTypeMemory     = api.ExternTypeMemory
	ExternTypeMemoryName = api.ExternTypeMemoryName
	ExternTypeGlobal     = api.ExternTypeGlobal
	ExternTypeGlobalName = api.ExternTypeGlobalName
	ExternTypeTag        = ExternType(0x04)
	ExternTypeTagName    = "tag"
)

// ExternTypeName is an alias of api.ExternTypeName defined to simplify imports.
func ExternTypeName(t ExternType) string {
	if t == ExternTypeTag {
		return ExternTypeTagName
	}
	return api.ExternTypeName(t)
}
