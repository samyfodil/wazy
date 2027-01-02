package wasm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/expctxkeys"
	"github.com/samyfodil/wazy/internal/internalapi"
	internalsys "github.com/samyfodil/wazy/internal/sys"
	"github.com/samyfodil/wazy/internal/u32"
	"github.com/samyfodil/wazy/internal/wasmruntime"
	"github.com/samyfodil/wazy/sys"
)

// nameToModuleShrinkThreshold is the size the nameToModule map can grow to
// before it starts to be monitored for shrinking.
// The capacity will never be smaller than this once the threshold is met.
const nameToModuleShrinkThreshold = 100

type (
	// Store is the runtime representation of "instantiated" Wasm module and objects.
	// Multiple modules can be instantiated within a single store, and each instance,
	// (e.g. function instance) can be referenced by other module instances in a Store via Module.ImportSection.
	//
	// Every type whose name ends with "Instance" suffix belongs to exactly one store.
	//
	// Note that store is not thread (concurrency) safe, meaning that using single Store
	// via multiple goroutines might result in race conditions. In that case, the invocation
	// and access to any methods and field of Store must be guarded by mutex.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#store%E2%91%A0
	Store struct {
		// moduleList ensures modules are closed in reverse initialization order.
		moduleList *ModuleInstance // guarded by mux

		// nameToModule holds the instantiated Wasm modules by module name from Instantiate.
		// It ensures no race conditions instantiating two modules of the same name.
		nameToModule map[string]*ModuleInstance // guarded by mux

		// nameToModuleCap tracks the growth of the nameToModule map in order to
		// track when to shrink it.
		nameToModuleCap int // guarded by mux

		// EnabledFeatures are read-only to allow optimizations.
		EnabledFeatures api.CoreFeatures

		// Engine is a global context for a Store which is in responsible for compilation and execution of Wasm modules.
		Engine Engine

		// MemoryLimitPages and Memory64LimitPages cap how many pages a memory
		// may actually occupy, for a memory indexed by i32 and by i64
		// respectively. They mirror the embedder's WithMemoryLimitPages and
		// WithMemory64LimitPages.
		//
		// The binary decoder already applies MemoryLimitPages to a 32-bit
		// memory's declared maximum, so that one only matters here as a
		// belt-and-braces check. A 64-bit memory is different: the spec lets a
		// module declare up to Memory64LimitPages (2^48) pages and requires
		// such a module to *validate*, so its declared limits cannot be capped
		// at decode time without rejecting conformant modules. The ceiling is
		// therefore applied at instantiation: a minimum over it fails to
		// instantiate, and a maximum over it simply stops growth earlier.
		//
		// Both are set by NewStore and are taken at face value: zero means no
		// memory may hold a page, matching what WithMemoryLimitPages(0)
		// already meant for a 32-bit memory by way of the decoder.
		MemoryLimitPages, Memory64LimitPages uint64

		// TableLimitElements caps how many entries a table may hold, mirroring
		// the embedder's WithTableLimitElements. A declared minimum over it, or
		// a module's minimums summed, fails instantiation, and table.grow past
		// it fails.
		TableLimitElements uint64

		// typeIDs maps each FunctionType.String() to a unique FunctionTypeID. This is used at runtime to
		// do type-checks on indirect function calls.
		typeIDs map[string]FunctionTypeID

		// typeSupers[id] is the FunctionTypeID of id's declared supertype, or NoFunctionTypeID when it has
		// none. IDs are handed out densely (see getFunctionTypeIDByKey), so this is indexed by ID directly.
		// It is what makes a runtime subtype check possible across module boundaries, where a module-local
		// type index means nothing: see TypeIDIsSubtypeOf.
		//
		// It is behind an atomic pointer because guest execution reads it without mux: an entry is written
		// before the slice header naming it is stored, and never changes afterwards.
		typeSupers atomic.Pointer[[]FunctionTypeID]

		// GC hands out the references guest code holds for struct and array instances, and for exceptions
		// (see ExceptionTable). It is per-Store because a reference crosses module instances. See GCHeap.
		GC GCHeap

		// gc is the stop-the-world handshake that reclaims what GC hands out. See gcController.
		gc gcController
		// reclaim drops the zombies of the store's ref groups; see reclaim.go.
		reclaim reclaimer
		// closedRoots are closed modules that hold references, for as long as they live: a frame of one may still
		// be running and read its globals and tables, so the collector scans them too. Guarded by mux.
		closedRoots []weak.Pointer[ModuleInstance]

		// functionMaxTypes represents the limit on the number of function types in a store.
		// Note: this is fixed to 2^27 but have this a field for testability.
		functionMaxTypes uint32

		// mux is used to guard the fields from concurrent access.
		mux sync.RWMutex
	}

	// ModuleInstance represents instantiated wasm module.
	// The difference from the spec is that in wazy, a ModuleInstance holds pointers
	// to the instances, rather than "addresses" (i.e. index to Store.Functions, Globals, etc) for convenience.
	//
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#syntax-moduleinst
	//
	// This implements api.Module.
	ModuleInstance struct {
		internalapi.WazyOnlyType

		ModuleName string
		Exports    map[string]*Export
		Globals    []*GlobalInstance
		Memories   []*MemoryInstance
		Tables     []*TableInstance
		Tags       []*TagInstance

		// heldMemories are memories this module does NOT own or import, but can
		// still run code against because it imported a function or a table from
		// the module that does. It registers as a holder of each (the same
		// registration a memory import performs) so none is recycled while this
		// module is alive, and releases them on Close. See holdMemoriesOf.
		heldMemories []*MemoryInstance

		// refGroup is the group of modules this one can hold references to functions with, nil until it
		// imports something that carries them. refLinks are those it imported from while instantiating,
		// for instantiate to join. See refGroup.
		refGroup *refGroup
		refLinks []*ModuleInstance
		// groupHeld are the memories m holds for its group; see holdForGroup. leftRefGroup is set, under
		// refGroupMu, when m closed or failed to instantiate in a group, and revoked when it closed: it is a
		// zombie until a reclaim drops it.
		groupHeld             []*MemoryInstance
		leftRefGroup, revoked bool

		// Tracked reports whether calls into this module register with the store's collector, so that a
		// reclaim can see their frames: it imports or exports something that carries references, or imports a
		// function from a module that is Tracked. See reclaim.go.
		Tracked bool

		// slotMux guards the CallSlots this module hands its callEngines: how many registered their own,
		// and the chunk the rest come from. See CallSlotFor.
		slotMux     sync.Mutex
		slotsSingly uint32
		slotChunk   *callSlotChunk
		slotNext    int

		// Engine implements function calls for this module.
		Engine ModuleEngine

		// TypeIDs is index-correlated with types and holds typeIDs which is uniquely assigned to a type by store.
		// This is necessary to achieve fast runtime type checking for indirect function calls at runtime.
		TypeIDs []FunctionTypeID

		// DataInstances holds data segments bytes of the module.
		// This is only used by bulk memory operations.
		//
		// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/runtime.html#data-instances
		DataInstances []DataInstance

		// ElementInstances holds the element instance, and each holds the references to either functions
		// or external objects (unimplemented).
		ElementInstances []ElementInstance

		// Sys is exposed for use in special imports such as WASI, assemblyscript.
		//
		// # Notes
		//
		//   - This is a part of ModuleInstance so that scope and Close is coherent.
		//   - This is not exposed outside this repository (as a host function
		//	  parameter) because we haven't thought through capabilities based
		//	  security implications.
		Sys *internalsys.Context

		// Closed is used both to guard moduleEngine.CloseWithExitCode and to store the exit code.
		//
		// The update value is closedType + exitCode << 32. This ensures an exit code of zero isn't mistaken for never closed.
		//
		// Note: Exclusively reading and updating this with atomics guarantees cross-goroutine observations.
		// See /RATIONALE.md
		Closed atomic.Uint64

		// CodeCloser is non-nil when the code should be closed after this module.
		CodeCloser api.Closer

		// s is the Store on which this module is instantiated.
		s *Store
		// prev and next hold the nodes in the linked list of ModuleInstance held by Store.
		prev, next *ModuleInstance
		// Source is a pointer to the Module from which this ModuleInstance derives.
		Source *Module

		// CloseNotifier is an experimental hook called once on close.
		CloseNotifier api.CloseNotifier
	}

	// DataInstance holds bytes corresponding to the data segment in a module.
	//
	// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/runtime.html#data-instances
	DataInstance = []byte
)

type (

	// GlobalInstance represents a global instance in a store.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#global-instances%E2%91%A0
	GlobalInstance struct {
		Type GlobalType
		// Val holds a 64-bit representation of the actual value.
		// If me is non-nil, the value will not be updated and the current value is stored in the module engine.
		Val uint64
		// ValHi is only used for vector type globals, and holds the higher bits of the vector.
		// If me is non-nil, the value will not be updated and the current value is stored in the module engine.
		ValHi uint64
		// Me is the module engine that owns this global instance.
		// The .Val and .ValHi fields are only valid when me is nil.
		// If me is non-nil, the value is stored in the module engine.
		Me    ModuleEngine
		Index Index
	}

	// TagInstance represents an instantiated exception handling tag.
	// Tags are compared by identity (pointer equality), not structural type equality.
	TagInstance struct {
		internalapi.WazyOnlyType
		// Type is the function type of this tag (params only; results must be empty).
		Type *FunctionType
	}

	// FunctionTypeID is a uniquely assigned integer for a function type.
	// This is wazy specific runtime object and specific to a store,
	// and used at runtime to do type-checks on indirect function calls.
	FunctionTypeID uint32
)

// The wazy specific limitations described at RATIONALE.md.
const maximumFunctionTypes = 1 << 27

// ExceptionTable returns the store-wide table naming live exceptions. Engines
// use it to turn an Exception into the exnref guest code holds, and back. See
// ExceptionTable.
func (m *ModuleInstance) ExceptionTable() ExceptionTable {
	return ExceptionTable{s: m.s}
}

// NoFunctionTypeID marks the absence of a supertype in Store.typeSupers. Real IDs are dense from zero and
// capped at functionMaxTypes (2^27), so the top of the range can never be one.
const NoFunctionTypeID = FunctionTypeID(math.MaxUint32)

// TypeIDIsSubtypeOf is Store.TypeIDIsSubtypeOf, reachable from the engines through a module instance.
func (m *ModuleInstance) TypeIDIsSubtypeOf(actual, target FunctionTypeID) bool {
	return m.s.TypeIDIsSubtypeOf(actual, target)
}

// GetFunctionTypeID is used by emscripten.
func (m *ModuleInstance) GetFunctionTypeID(t *FunctionType) FunctionTypeID {
	id, err := m.s.GetFunctionTypeID(t)
	if err != nil {
		// This is not recoverable in practice since the only error GetFunctionTypeID returns is
		// when there's too many function types in the store.
		panic(err)
	}
	return id
}

func (m *ModuleInstance) buildElementInstances(elements []ElementSegment) {
	m.ElementInstances = make([][]Reference, len(elements))
	for i := range elements {
		elm := &elements[i]
		// Any reference type can back a passive element segment under GC, not just funcref.
		if elm.Mode == ElementModePassive {
			// Only passive elements can be access as element instances.
			// See https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/syntax/modules.html#element-segments
			inst := make([]Reference, len(elm.Init))
			m.ElementInstances[i] = inst
			for j := range elm.Init {
				inst[j] = evaluateElementInitInModuleInstance(elm, j, m)
			}
		}
	}
}

func (m *ModuleInstance) applyElements(elems []ElementSegment) {
	for elemI := range elems {
		elem := &elems[elemI]
		if !elem.IsActive() ||
			// Per https://github.com/WebAssembly/spec/issues/1427 init can be no-op.
			len(elem.Init) == 0 {
			continue
		}
		offset := evaluateConstExprScalarInModuleInstance(&elem.OffsetExpr, m)

		table := m.Tables[elem.TableIndex]
		references := table.References
		// rangeOutOfBounds rather than a plain addition: a 64-bit table's offset
		// spans the whole uint64 range, so the sum can wrap into a value that
		// looks in bounds. It also keeps the offset out of an int, which is
		// negative for anything past MaxInt32 where an int is 32 bits wide.
		if rangeOutOfBounds(offset, uint64(len(elem.Init)), uint64(len(references))) {
			// ErrElementOffsetOutOfBounds is the error raised when the active element offset exceeds the table length.
			// Before CoreFeatureReferenceTypes, this was checked statically before instantiation, after the proposal,
			// this must be raised as runtime error (as in assert_trap in spectest), not even an instantiation error.
			// https://github.com/WebAssembly/spec/blob/d39195773112a22b245ffbe864bab6d1182ccb06/test/core/linking.wast#L264-L274
			//
			// In wazy, we ignore it since in any way, the instantiated module and engines are fine and can be used
			// for function invocations.
			return
		}

		if table.Type == RefTypeExternref {
			for i := 0; i < len(elem.Init); i++ {
				references[offset+uint64(i)] = Reference(0)
			}
		} else {
			for i := range elem.Init {
				references[offset+uint64(i)] = evaluateElementInitInModuleInstance(elem, i, m)
			}
		}
	}
}

// validateData ensures that data segments are valid in terms of memory boundary.
// Note: this is used only when bulk-memory/reference type feature is disabled.
func (m *ModuleInstance) validateData(data []DataSegment) (err error) {
	for i := range data {
		d := &data[i]
		if !d.IsPassive() {
			results, typ, err := evaluateConstExpr(
				&d.OffsetExpression,
				func(globalIndex Index) (ValueType, uint64, uint64, error) {
					if globalIndex >= Index(len(m.Globals)) {
						return 0, 0, 0, errors.New("global index out of range")
					}
					g := m.Globals[globalIndex]
					return g.Type.ValType, g.Val, g.ValHi, nil
				},
				func(funcIndex Index) (Reference, error) {
					return m.Engine.FunctionInstanceReference(funcIndex), nil
				},
				constExprEnv{},
			)
			if err != nil {
				return fmt.Errorf("%s[%d] failed to evaluate offset expression: %w", SectionIDName(SectionIDData), i, err)
			}
			if d.MemoryIndex >= uint32(len(m.Memories)) {
				return fmt.Errorf("%s[%d]: unknown memory %d", SectionIDName(SectionIDData), i, d.MemoryIndex)
			}
			mem := m.Memories[d.MemoryIndex]
			if expected := mem.indexType(); typ != expected {
				return fmt.Errorf("%s[%d] offset expression must return %s but was %s",
					SectionIDName(SectionIDData), i, ValueTypeName(expected), ValueTypeName(typ))
			}
			if rangeOutOfBounds(results[0], uint64(len(d.Init)), uint64(len(mem.Buffer))) {
				return fmt.Errorf("%s[%d]: out of bounds memory access", SectionIDName(SectionIDData), i)
			}
		}
	}
	return
}

// applyData uses the given data segments and mutate the memory according to the initial contents on it
// and populate the `DataInstances`. This is called after all the validation phase passes and out of
// bounds memory access error here is not a validation error, but rather a runtime error.
func (m *ModuleInstance) applyData(data []DataSegment) error {
	m.DataInstances = make([][]byte, len(data))
	for i := range data {
		d := &data[i]
		// An active segment is dropped once it is copied, as instantiation runs data.drop on it: only a
		// passive one is left for memory.init and array.new_data.
		if d.IsPassive() {
			m.DataInstances[i] = d.Init
		} else {
			offset := evaluateConstExprScalarInModuleInstance(&d.OffsetExpression, m)
			if d.MemoryIndex >= uint32(len(m.Memories)) {
				return fmt.Errorf("%s[%d]: unknown memory %d", SectionIDName(SectionIDData), i, d.MemoryIndex)
			}
			mem := m.Memories[d.MemoryIndex]
			if rangeOutOfBounds(offset, uint64(len(d.Init)), uint64(len(mem.Buffer))) {
				return fmt.Errorf("%s[%d]: out of bounds memory access", SectionIDName(SectionIDData), i)
			}
			copy(mem.Buffer[offset:], d.Init)
		}
	}
	return nil
}

// export is getExport for a caller that only needs to know whether the export is there. Instantiation looks up
// each start function this way and most modules export none, so a miss must not cost an error.
func (m *ModuleInstance) export(name string, et ExternType) *Export {
	if exp, ok := m.Exports[name]; ok && exp.Type == et {
		return exp
	}
	return nil
}

// GetExport returns an export of the given name and type or errs if not exported or the wrong type.
func (m *ModuleInstance) getExport(name string, et ExternType) (*Export, error) {
	exp, ok := m.Exports[name]
	if !ok {
		return nil, fmt.Errorf("%q is not exported in module %q", name, m.ModuleName)
	}
	if exp.Type != et {
		return nil, fmt.Errorf("export %q in module %q is a %s, not a %s", name, m.ModuleName, ExternTypeName(exp.Type), ExternTypeName(et))
	}
	return exp, nil
}

func NewStore(enabledFeatures api.CoreFeatures, engine Engine) *Store {
	return &Store{
		nameToModule:       map[string]*ModuleInstance{},
		nameToModuleCap:    nameToModuleShrinkThreshold,
		EnabledFeatures:    enabledFeatures,
		Engine:             engine,
		typeIDs:            map[string]FunctionTypeID{},
		functionMaxTypes:   maximumFunctionTypes,
		MemoryLimitPages:   uint64(MemoryLimitPages),
		Memory64LimitPages: uint64(MemoryLimitPages),
		TableLimitElements: TableLimitElements,
	}
}

// MaxAllocatablePages is the most pages any memory can occupy on this platform,
// whatever the embedder configures with WithMemoryLimitPages or
// WithMemory64LimitPages: a slice length is an int, and make rejects a larger
// one by panicking rather than returning. Clamping here turns a module that asks
// for more into a clean instantiation error.
//
// It is applied at instantiation rather than at decode because the
// specification requires a module declaring limits no host could satisfy to
// still be *valid* -- see the memory64 section of RATIONALE.md. That covers the
// 32-bit case too: a four-gibibyte memory is longer than any slice where an int
// is 32 bits wide (GOARCH=386, arm, wasm), and this is what turns it away
// before make can panic.
const MaxAllocatablePages = uint64(math.MaxInt) >> MemoryPageSizeInBits

// memoryLimitPages returns the page ceiling that applies to mem.
func (s *Store) memoryLimitPages(mem *Memory) uint64 {
	limit := s.MemoryLimitPages
	if mem.IsMemory64 {
		limit = s.Memory64LimitPages
	}
	return min(limit, MaxAllocatablePages)
}

// maxMemoryLimitPages is the more permissive of the two ceilings, and bounds
// what one module may claim across all of its memories whatever index types it
// mixes.
func (s *Store) maxMemoryLimitPages() uint64 {
	return max(s.memoryLimitPages(&Memory{}), s.memoryLimitPages(&Memory{IsMemory64: true}))
}

// Instantiate uses name instead of the Module.NameSection ModuleName as it allows instantiating the same module under
// different names safely and concurrently.
//
// * ctx: the default context used for function calls.
// * name: the name of the module.
// * sys: the system context, which will be closed (SysContext.Close) on ModuleInstance.Close.
//
// Note: Module.Validate must be called prior to instantiation.
func (s *Store) Instantiate(
	ctx context.Context,
	module *Module,
	name string,
	sys *internalsys.Context,
	typeIDs []FunctionTypeID,
) (*ModuleInstance, error) {
	// Instantiate the module and add it to the store so that other modules can import it.
	m, err := s.instantiate(ctx, module, name, sys, typeIDs)
	if err != nil {
		return nil, err
	}

	// Now that the instantiation is complete without error, add it.
	if err = s.registerModule(m); err != nil {
		_ = m.Close(ctx)
		return nil, err
	}
	return m, nil
}

func (s *Store) instantiate(
	ctx context.Context,
	module *Module,
	name string,
	sysCtx *internalsys.Context,
	typeIDs []FunctionTypeID,
) (m *ModuleInstance, err error) {
	m = &ModuleInstance{ModuleName: name, TypeIDs: typeIDs, Sys: sysCtx, s: s, Source: module}

	m.Tables = make([]*TableInstance, int(module.ImportTableCount)+len(module.TableSection))
	m.Memories = make([]*MemoryInstance, int(module.ImportMemoryCount)+len(module.MemorySection))
	m.Globals = make([]*GlobalInstance, int(module.ImportGlobalCount)+len(module.GlobalSection))
	m.Tags = make([]*TagInstance, int(module.ImportTagCount)+len(module.TagSection))
	m.Engine, err = s.Engine.NewModuleEngine(module, m)
	if err != nil {
		return nil, err
	}

	if err = m.resolveImports(ctx, module); err != nil {
		return nil, err
	}

	err = m.buildTables(module,
		// As of reference-types proposal, boundary check must be done after instantiation.
		s.EnabledFeatures.IsEnabled(api.CoreFeatureReferenceTypes), s.TableLimitElements)
	if err != nil {
		return nil, err
	}

	allocator, _ := ctx.Value(expctxkeys.MemoryAllocatorKey{}).(api.MemoryAllocator)

	if err = m.buildGlobals(module, m.Engine.FunctionInstanceReference); err != nil {
		return nil, err
	}
	m.buildTags(module)
	if err = m.buildMemory(module, allocator, s); err != nil {
		return nil, err
	}
	// Before anything that can run the module's code or store references to it: element segments, data
	// segments and the start function.
	if len(m.refLinks) > 0 {
		joined := m // a failing return sets m to nil
		defer func() {
			if err != nil {
				joined.leaveRefGroup(false)
			}
		}()
		if err = m.joinRefLinks(); err != nil {
			return nil, err
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if rtErr, ok := r.(*wasmruntime.Error); ok {
				m = nil
				err = rtErr
				return
			}
			panic(r)
		}
	}()
	m.Exports = module.Exports

	// As of reference types proposal, data segment validation must happen after instantiation,
	// and the side effect must persist even if there's out of bounds error after instantiation.
	// https://github.com/WebAssembly/spec/blob/d39195773112a22b245ffbe864bab6d1182ccb06/test/core/linking.wast#L395-L405
	if !s.EnabledFeatures.IsEnabled(api.CoreFeatureReferenceTypes) {
		if err = m.validateData(module.DataSection); err != nil {
			return nil, err
		}
	}

	// After engine creation, we can create the funcref element instances and initialize funcref type globals.
	m.buildElementInstances(module.ElementSection)

	// Per https://webassembly.github.io/spec/core/exec/modules.html#exec-instantiation, active element
	// segments are applied before active data segments: an out-of-bounds trap partway through data
	// segment application must not undo element segment writes that already landed (see linking.wast's
	// "assert_trap ... out of bounds memory access" followed by an assert_return that observes the
	// same module's earlier element segment write survived).
	m.applyElements(module.ElementSection)

	// Now all the validation passes, we are safe to mutate memory instances (possibly imported ones).
	if err = m.applyData(module.DataSection); err != nil {
		return nil, err
	}

	if !m.Tracked {
		m.Tracked = m.exportsCarryReferences(module)
	}
	m.Engine.DoneInstantiation()

	// Execute the start function.
	if module.StartSection != nil {
		funcIdx := *module.StartSection
		ce := m.Engine.NewFunction(funcIdx)
		_, err = ce.Call(ctx)
		if exitErr, ok := err.(*sys.ExitError); ok { // Don't wrap an exit error!
			return nil, exitErr
		} else if err != nil {
			return nil, fmt.Errorf("start %s failed: %w", module.funcDesc(SectionIDFunction, funcIdx), err)
		}
	}
	return
}

func (m *ModuleInstance) resolveImports(ctx context.Context, module *Module) (err error) {
	// Check if ctx contains an ImportResolver.
	resolveImport, _ := ctx.Value(expctxkeys.ImportResolverKey{}).(api.ImportResolver)

	for moduleName, imports := range module.ImportPerModule {
		var importedModule *ModuleInstance
		if resolveImport != nil {
			if v := resolveImport(moduleName); v != nil {
				switch mi := v.(type) {
				case *ModuleInstance:
					importedModule = mi
				case interface{ UnwrapModuleInstance() *ModuleInstance }:
					// A host module is a wrapper (wazy.hostModuleInstance) over its
					// *ModuleInstance; unwrap to the same object the store's own
					// module lookup would return for it. Lets the component graph
					// resolve a host module through the ImportResolver under a
					// stable key instead of its per-instantiation global name.
					importedModule = mi.UnwrapModuleInstance()
				default:
					return fmt.Errorf("import resolver returned an unsupported module type %T for %q", v, moduleName)
				}
			}
		}
		if importedModule == nil {
			importedModule, err = m.s.module(moduleName)
			if err != nil {
				return err
			}
		}

		// Importing a FUNCTION (or a table, which can carry funcrefs into it)
		// lets this module execute code that runs against the exporting
		// module's memory -- but only a MEMORY import used to register as a
		// holder of it, so the exporting module's close could pool a buffer
		// this module was about to run against. See issue #74.
		for _, i := range imports {
			if i.Type == ExternTypeFunc || i.Type == ExternTypeTable {
				if err = m.holdMemoriesOf(importedModule); err != nil {
					return err
				}
				break
			}
		}

		for _, i := range imports {
			var imported *Export
			imported, err = importedModule.getExport(i.Name, i.Type)
			if err != nil {
				return
			}

			switch i.Type {
			case ExternTypeFunc:
				expectedType := &module.TypeSection[i.DescFunc]
				src := importedModule.Source
				// typeIndexOfFunction walks the whole import section for an imported
				// callee, so resolve the type once rather than once here and once in
				// typeOfFunction, which is only needed to spell the error.
				actualTypeIdx, resolved := src.typeIndexOfFunction(imported.Index)
				matched := false
				if m.TypeIDs != nil && importedModule.TypeIDs != nil {
					// Use structural type IDs for comparison (handles concrete ref types across modules).
					// An exported function may also be of a *subtype* of the declared import type, which is
					// what makes a GC module importing at a supertype link.
					matched = resolved && m.TypeIDIsSubtypeOf(importedModule.TypeIDs[actualTypeIdx], m.TypeIDs[i.DescFunc])
				} else if resolved {
					actual := &src.TypeSection[actualTypeIdx]
					matched = actual.EqualsSignature(expectedType.Params, expectedType.Results)
				}
				if !matched {
					var actual *FunctionType
					if resolved {
						actual = &src.TypeSection[actualTypeIdx]
					}
					err = errorInvalidImport(i, fmt.Errorf("signature mismatch: %s != %s", expectedType, actual))
					return
				}

				m.Engine.ResolveImportedFunction(i.IndexPerType, i.DescFunc, imported.Index, importedModule.Engine)
			case ExternTypeTable:
				expected := i.DescTable
				importedTable := importedModule.Tables[imported.Index]
				if expected.Type != importedTable.Type {
					err = errorInvalidImport(i, fmt.Errorf("table type mismatch: %s != %s",
						RefTypeName(expected.Type), RefTypeName(importedTable.Type)))
					return
				}

				if expected.IsTable64 != importedTable.IsTable64 {
					err = errorIndexTypeMismatch(i, expected.IsTable64, importedTable.IsTable64)
					return
				}

				if uint64(expected.Min) > uint64(len(importedTable.References)) {
					err = errorMinSizeMismatch(i, uint64(expected.Min), uint64(importedTable.Min))
					return
				}

				if expected.Max != nil {
					expectedMax := *expected.Max
					if importedTable.Max == nil {
						err = errorNoMax(i, uint64(expectedMax))
						return
					} else if expectedMax < *importedTable.Max {
						err = errorMaxSizeMismatch(i, uint64(expectedMax), uint64(*importedTable.Max))
						return
					}
				}
				m.Tables[i.IndexPerType] = importedTable
			case ExternTypeMemory:
				expected := i.DescMem
				importedMemory := importedModule.Memories[imported.Index]

				if expected.IsMemory64 != importedMemory.IsMemory64 {
					err = errorIndexTypeMismatch(i, expected.IsMemory64, importedMemory.IsMemory64)
					return
				}

				if expected.Min > importedMemory.Pages64() {
					err = errorMinSizeMismatch(i, expected.Min, importedMemory.Min)
					return
				}

				if expected.Max < importedMemory.Max {
					err = errorMaxSizeMismatch(i, expected.Max, importedMemory.Max)
					return
				}

				if expected.IsShared != importedMemory.Shared {
					err = errorSharedMismatch(i, expected.IsShared, importedMemory.Shared)
					return
				}

				// Mark this memory as shared before handing it out, so its
				// owner's Close (ensureResourcesClosed) can never decide to
				// recycle Buffer into the linear-memory buffer pool while we
				// (a second, independent ModuleInstance) hold a live
				// reference to it. Both sides serialize on mem.Mux, so
				// exactly one of "the owner already committed to closing" or
				// "we already registered as an importer" is observed here --
				// see memory_pool.go's doc for the full race argument.
				importedMemory.Mux.Lock()
				alreadyClosed := importedMemory.ownerClosed
				if !alreadyClosed {
					// Register as a live importer; this importer's own Close
					// decrements. Skipped when the owner already committed to
					// closing, since the import fails just below and this
					// ModuleInstance never Closes to balance the increment.
					importedMemory.importers++
					poolAuditHold(importedMemory, m)
					// Under Mux, so that a grow either comes before the engine reads the memory or tells it.
					// It stays registered while it is reachable, closed or not, as its code can still run.
					m.Memories[i.IndexPerType] = importedMemory
					importedMemory.addImportLocked(m, i.IndexPerType)
					m.Engine.ResolveImportedMemory(i.IndexPerType, imported.Index, importedModule.Engine)
				}
				importedMemory.Mux.Unlock()
				if alreadyClosed {
					err = errorInvalidImport(i, fmt.Errorf("memory owner module was closed concurrently"))
					return
				}
			case ExternTypeGlobal:
				expected := i.DescGlobal
				importedGlobal := importedModule.Globals[imported.Index]

				if expected.Mutable != importedGlobal.Type.Mutable {
					err = errorInvalidImport(i, fmt.Errorf("mutability mismatch: %t != %t",
						expected.Mutable, importedGlobal.Type.Mutable))
					return
				}

				if expected.Mutable && expected.ValType != importedGlobal.Type.ValType ||
					// nil type section: the two value types come from different modules, so a concrete ref's
					// index in one means nothing in the other. They can only match exactly, as before GC.
					!expected.Mutable && !isRefSubtypeOf(importedGlobal.Type.ValType, expected.ValType, nil) {
					err = errorInvalidImport(i, fmt.Errorf("value type mismatch: %s != %s",
						ValueTypeName(expected.ValType), ValueTypeName(importedGlobal.Type.ValType)))
					return
				}
				m.Globals[i.IndexPerType] = importedGlobal
			case ExternTypeTag:
				expected := &module.TypeSection[i.DescTag]
				importedTag := importedModule.Tags[imported.Index]
				if !importedTag.Type.EqualsType(expected) {
					err = errorInvalidImport(i, fmt.Errorf("tag type mismatch: %s != %s",
						expected, importedTag.Type))
					return
				}
				m.Tags[i.IndexPerType] = importedTag
			}
		}
		// Once every import resolved: a reference crosses only through one that did.
		for _, i := range imports {
			if carriesReferences(module, i) {
				if src := importedModule.Source; src == nil || !src.IsHostModule {
					m.refLinks = append(m.refLinks, importedModule)
				}
				m.Tracked = true
				break
			}
			if i.Type == ExternTypeFunc && importedModule.Tracked {
				m.Tracked = true
			}
		}
	}
	return
}

func errorMinSizeMismatch(i *Import, expected, actual uint64) error {
	return errorInvalidImport(i, fmt.Errorf("minimum size mismatch: %d > %d", expected, actual))
}

func errorNoMax(i *Import, expected uint64) error {
	return errorInvalidImport(i, fmt.Errorf("maximum size mismatch: %d, but actual has no max", expected))
}

func errorMaxSizeMismatch(i *Import, expected, actual uint64) error {
	return errorInvalidImport(i, fmt.Errorf("maximum size mismatch: %d < %d", expected, actual))
}

func errorIndexTypeMismatch(i *Import, expected, actual bool) error {
	name := func(is64 bool) string {
		if is64 {
			return "i64"
		}
		return "i32"
	}
	return errorInvalidImport(i, fmt.Errorf("index type mismatch: expected %s, but actual has %s",
		name(expected), name(actual)))
}

func errorSharedMismatch(i *Import, expected, actual bool) error {
	return errorInvalidImport(i, fmt.Errorf("shared mismatch: expected %t, but actual has %t", expected, actual))
}

func errorInvalidImport(i *Import, err error) error {
	return fmt.Errorf("import %s[%s.%s]: %w", ExternTypeName(i.Type), i.Module, i.Name, err)
}

// initialize initializes the value of this global instance given the const expr and imported globals.
// funcRefResolver is called to get the actual funcref (engine specific) from the OpcodeRefFunc const expr.
//
// Global initialization constant expression can only reference the imported globals.
// See the note on https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#constant-expressions%E2%91%A0
func (g *GlobalInstance) initialize(importedGlobals []*GlobalInstance, expr *ConstantExpression, funcRefResolver func(funcIndex Index) Reference, env constExprEnv) error {
	result, _, err := evaluateConstExpr(
		expr,
		func(globalIndex Index) (ValueType, uint64, uint64, error) {
			g := importedGlobals[globalIndex]
			return g.Type.ValType, g.Val, g.ValHi, nil
		},
		func(funcIndex Index) (Reference, error) {
			return funcRefResolver(funcIndex), nil
		},
		env,
	)
	if err != nil {
		return err
	}
	switch len(result) {
	case 1:
		g.Val = result[0]
	case 2:
		g.Val, g.ValHi = result[0], result[1]
	}
	return nil
}

// String implements api.Global.
func (g *GlobalInstance) String() string {
	switch g.Type.ValType {
	case ValueTypeI32, ValueTypeI64:
		return fmt.Sprintf("global(%d)", g.Val)
	case ValueTypeF32:
		return fmt.Sprintf("global(%f)", api.DecodeF32(g.Val))
	case ValueTypeF64:
		return fmt.Sprintf("global(%f)", api.DecodeF64(g.Val))
	default:
		panic(fmt.Errorf("BUG: unknown value type %X", g.Type.ValType))
	}
}

func (g *GlobalInstance) Value() (uint64, uint64) {
	if g.Me != nil {
		return g.Me.GetGlobalValue(g.Index)
	}
	return g.Val, g.ValHi
}

func (g *GlobalInstance) SetValue(lo, hi uint64) {
	if g.Me != nil {
		g.Me.SetGlobalValue(g.Index, lo, hi)
	} else {
		g.Val, g.ValHi = lo, hi
	}
}

func (s *Store) GetFunctionTypeIDs(ts []FunctionType) ([]FunctionTypeID, error) {
	ret := make([]FunctionTypeID, len(ts))
	var err error
	ForEachRecGroup(ts, func(start, end int) {
		if err != nil {
			return
		}
		// A group whose single member is a plain function type is identified by its signature alone, which
		// keeps the key of every pre-GC type exactly what it always was.
		groupKey := ""
		if !isPlainFuncType(ts, start, end) {
			groupKey = RecGroupKey(ts, start, end, func(idx Index) string {
				if u32.OutOfRange(idx, len(ret)) {
					return fmt.Sprintf("?%d", idx)
				}
				return fmt.Sprintf("#tid=%d", ret[idx])
			})
		}
		for i := start; i < end; i++ {
			t := &ts[i]
			key := t.key()
			if groupKey != "" {
				key = fmt.Sprintf("%s@%d", groupKey, i-start)
			}
			// A supertype index is always below its subtype's (validateTypeSection enforces it), so the
			// supertype's ID is already in ret -- including when both sit in this same group.
			super := NoFunctionTypeID
			if t.HasSupertype && int(t.Supertype) < i {
				super = ret[t.Supertype]
			}
			var id FunctionTypeID
			if id, err = s.getFunctionTypeIDByKey(key, super); err != nil {
				return
			}
			ret[i] = id
		}
	})
	if err != nil {
		return nil, err
	}
	return ret, nil
}

// isPlainFuncType reports whether types[start:end] is a lone function type with nothing that makes its
// identity depend on anything but its own signature.
func isPlainFuncType(types []FunctionType, start, end int) bool {
	if end-start != 1 {
		return false
	}
	t := &types[start]
	return t.CompositeKind == CompositeKindFunc && !t.HasSupertype && !t.Extensible && !hasConcreteRef(t)
}

// TypeIDIsSubtypeOf reports whether a value whose runtime type is actual may be used where target is expected,
// by walking actual's declared supertype chain. Both engines reach this from ref.test / ref.cast, where the two
// IDs can come from different modules and so cannot be compared as type indices.
//
// It takes no lock. The chain is fixed once the types are registered, and a module cannot execute an
// instruction naming an ID its own instantiation did not register first, so the load below sees at least the
// entries that instantiation appended.
func (s *Store) TypeIDIsSubtypeOf(actual, target FunctionTypeID) bool {
	if actual == target {
		return true
	}
	supers := s.loadTypeSupers()
	// Bounded by the number of types: the chain is acyclic by construction (a supertype index is always below
	// its subtype's), but this is reached from guest execution, so do not depend on that for termination.
	for i := 0; i <= len(supers); i++ {
		if u32.OutOfRange(uint32(actual), len(supers)) {
			return false
		}
		actual = supers[actual]
		if actual == NoFunctionTypeID {
			return false
		}
		if actual == target {
			return true
		}
	}
	return false
}

// loadTypeSupers returns the supertype table, which is nil until the first type is registered.
func (s *Store) loadTypeSupers() []FunctionTypeID {
	if p := s.typeSupers.Load(); p != nil {
		return *p
	}
	return nil
}

func hasConcreteRef(ft *FunctionType) bool {
	for _, p := range ft.Params {
		if p.IsConcreteRef() {
			return true
		}
	}
	for _, r := range ft.Results {
		if r.IsConcreteRef() {
			return true
		}
	}
	return false
}

func (s *Store) GetFunctionTypeID(t *FunctionType) (FunctionTypeID, error) {
	return s.getFunctionTypeIDByKey(t.key(), NoFunctionTypeID)
}

// getFunctionTypeIDByKey interns key, recording super as the resulting ID's supertype. Callers that cannot have
// a supertype -- host modules, and the emscripten helper -- pass NoFunctionTypeID.
func (s *Store) getFunctionTypeIDByKey(key string, super FunctionTypeID) (FunctionTypeID, error) {
	s.mux.RLock()
	id, ok := s.typeIDs[key]
	s.mux.RUnlock()
	if !ok {
		s.mux.Lock()
		defer s.mux.Unlock()
		// Check again in case another goroutine has already added the type.
		if id, ok = s.typeIDs[key]; ok {
			return id, nil
		}
		l := len(s.typeIDs)
		if uint32(l) >= s.functionMaxTypes {
			return 0, fmt.Errorf("too many function types in a store")
		}
		id = FunctionTypeID(l)
		s.typeIDs[key] = id
		// The key encodes the supertype (see structuralTypeKey), so every module reaching this ID agrees on
		// what super is, and appending in ID order keeps the slice dense. Storing the header last is what
		// publishes the entry to the readers that take no lock; see TypeIDIsSubtypeOf.
		supers := append(s.loadTypeSupers(), super)
		s.typeSupers.Store(&supers)
	}
	return id, nil
}

// CloseWithExitCode implements the same method as documented on wazy.Runtime.
func (s *Store) CloseWithExitCode(ctx context.Context, exitCode uint32) error {
	s.mux.Lock()
	defer s.mux.Unlock()
	// Close modules in reverse initialization order.
	var errs []error
	for m := s.moduleList; m != nil; m = m.next {
		// If closing this module errs, proceed anyway to close the others.
		if err := m.closeWithExitCode(ctx, exitCode); err != nil {
			errs = append(errs, err)
		}
	}
	s.moduleList = nil
	s.nameToModule = nil
	s.nameToModuleCap = 0
	s.typeIDs = nil
	return errors.Join(errs...)
}

// holdMemoriesOf registers this module as a holder of every memory `other`
// can run code against, so those buffers are not recycled while this module can
// still run code against them -- which importing a function, or a table that can
// carry funcrefs, lets it do. Balanced by releaseHeldMemories on this module's
// Close.
//
// It is the same registration a memory import performs, for the case where no
// memory was imported at all: only the memory import used to do it, so a
// cross-module call through a function import ran against a memory nothing was
// holding. See issue #74. other's own holds count too: its code calls on into
// the modules it imports, and its hold on their memories ends when it closes.
func (m *ModuleInstance) holdMemoriesOf(other *ModuleInstance) error {
	for _, mems := range [2][]*MemoryInstance{other.Memories, other.heldMemories} {
		for _, mem := range mems {
			if mem == nil {
				continue
			}
			mem.Mux.Lock()
			// A memory other does not own outlives its owner's close while anything holds it.
			closed := mem.ownerClosed && (mem.ownerModuleEngine == other.Engine || mem.importers == 0)
			if !closed {
				mem.importers++
				poolAuditHold(mem, m)
			}
			mem.Mux.Unlock()
			if closed {
				return fmt.Errorf("module %q was closed concurrently", other.ModuleName)
			}
			m.heldMemories = append(m.heldMemories, mem)
		}
	}
	return nil
}
