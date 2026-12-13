package native

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/internalapi"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmdebug"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

type (
	// moduleEngine implements wasm.ModuleEngine.
	moduleEngine struct {
		// opaquePtr equals &opaque[0].
		opaquePtr *byte
		parent    *compiledModule
		module    *wasm.ModuleInstance
		opaque    moduleContextOpaque
		// funcrefs is the dense funcref memo, one slot per wasm.Module.FuncrefSlots entry, built
		// once by funcrefsOnce. See localFuncref.
		funcrefs     []functionInstance
		funcrefsOnce sync.Once
		// localFunctionInstances is the head of the fallback ref.func memo list, used only for an
		// index the module never declared a slot for. See localFuncref; a module that never
		// executes ref.func never allocates a node.
		localFunctionInstances atomic.Pointer[funcrefNode]
		// funcrefsBuilt is set once funcrefs is published, so Revoke knows whether there is a slice to revoke.
		funcrefsBuilt atomic.Bool
		// revoked is set when the module closes: every functionInstance it hands out from then on, and every
		// one it handed out before, calls the closed-module trampoline instead of its code. See Revoke.
		revoked atomic.Bool
		// tombMu guards the fallback list's growth once revoked, and tomb, which takes the nodes added after
		// the module left its group. See Bury.
		tombMu sync.Mutex
		tomb   *tombstone
		// closedModuleAddress is the closed-module trampoline, the engine's, kept here because a host module or
		// one without code has no sharedFunctions of its own.
		closedModuleAddress *byte
		importedFunctions   []importedFunction
		listeners           []api.FunctionListener
		// gcEnabled is whether calls into this module register with the store's collector: the runtime
		// enables the GC proposal or exception handling, or the module is Tracked (see wasm.ModuleInstance).
		// NewFunction gives each callEngine of such a module its execution.
		gcEnabled bool
	}

	functionInstance struct {
		executable             *byte
		moduleContextOpaquePtr *byte
		typeID                 wasm.FunctionTypeID
		indexInModule          wasm.Index
	}

	// funcrefNode is one memoized ref.func result. Its fi is addressed by the guest as a funcref, so
	// a node is never moved or freed while its module engine lives.
	funcrefNode struct {
		fi   functionInstance
		next *funcrefNode
	}

	// tombstone is what a closed module leaves its group when the module itself goes: the functionInstances
	// its references point at. A table, a global or a host may still hold one, so each must stay readable,
	// and calls the closed-module trampoline. Their context pointers keep the module's opaque context, and
	// nothing else of it, alive.
	tombstone struct {
		funcrefs []functionInstance
		nodes    *funcrefNode
		late     []*funcrefNode
	}

	importedFunction struct {
		me            *moduleEngine
		indexInModule wasm.Index
	}

	// moduleContextOpaque is the opaque byte slice of Module instance specific contents whose size
	// is only Wasm-compile-time known, hence dynamic. Its contents are basically the pointers to the module instance,
	// specific objects as well as functions. This is sometimes called "VMContext" in other Wasm runtimes.
	//
	// Internally, the buffer is structured as follows:
	//
	// 	type moduleContextOpaque struct {
	// 	    moduleInstance                            *wasm.ModuleInstance
	// 	    memories                                  [# of memories]memoryRecord (optional)
	// 	    importedFunctions                         [# of importedFunctions]functionInstance
	//      importedGlobals                           []ImportedGlobal       (optional)
	//      localGlobals                              []Global               (optional)
	//      typeIDsBegin                              &wasm.ModuleInstance.TypeIDs[0]  (optional)
	//      tables                                    []*wasm.TableInstance  (optional)
	// 	    beforeListenerTrampolines1stElement       **byte                 (optional)
	// 	    afterListenerTrampolines1stElement        **byte                 (optional)
	//      dataInstances1stElement                   []wasm.DataInstance    (optional)
	//      elementInstances1stElement                []wasm.ElementInstance (optional)
	// 	}
	//
	//  // memoryRecord is one per entry in the module's memory index space
	//  // (imports first, then module-defined). See nativeapi.MemoryOffset.
	//  type memoryRecord struct {
	// 		base, len uint64
	// 		*wasm.MemoryInstance
	//  }
	//
	//  type ImportedGlobal struct {
	// 		*Global
	// 		_ uint64 // padding
	//  }
	//
	//  type Global struct {
	// 		Val, ValHi uint64
	//  }
	//
	// See nativeapi.NewModuleContextOffsetData for the details of the offsets.
	//
	// Note that for host modules, the structure is entirely different. See buildHostModuleOpaque.
	moduleContextOpaque []byte
)

func newAlignedOpaque(size int) moduleContextOpaque {
	// Check if the size is a multiple of 16.
	if size%16 != 0 {
		panic("size must be a multiple of 16")
	}
	buf := make([]byte, size+16)
	// Align the buffer to 16 bytes.
	rem := uintptr(unsafe.Pointer(&buf[0])) % 16
	buf = buf[16-rem:]
	return buf
}

func (m *moduleEngine) setupOpaque() {
	inst := m.module
	offsets := &m.parent.offsets
	opaque := m.opaque

	binary.LittleEndian.PutUint64(opaque[offsets.ModuleInstanceOffset:],
		uint64(uintptr(unsafe.Pointer(m.module))),
	)

	if offsets.MemoriesBegin >= 0 {
		for i := range inst.Memories {
			if wasm.Index(i) >= inst.Source.ImportMemoryCount {
				m.putMemory(wasm.Index(i))
			}
			// Note: imported memories are resolved in ResolveImportedMemory.
		}
	}

	// Note: imported functions are resolved in ResolveImportedFunction.

	if globalOffset := offsets.GlobalsBegin; globalOffset >= 0 {
		for i, g := range inst.Globals {
			if i < int(inst.Source.ImportGlobalCount) {
				importedME := g.Me.(*moduleEngine)
				offset := importedME.parent.offsets.GlobalInstanceOffset(g.Index)
				importedMEOpaque := importedME.opaque
				binary.LittleEndian.PutUint64(opaque[globalOffset:],
					uint64(uintptr(unsafe.Pointer(&importedMEOpaque[offset]))))
			} else {
				binary.LittleEndian.PutUint64(opaque[globalOffset:], g.Val)
				binary.LittleEndian.PutUint64(opaque[globalOffset+8:], g.ValHi)
			}
			globalOffset += 16
		}
	}

	if tableOffset := offsets.TablesBegin; tableOffset >= 0 {
		// First we write the first element's address of typeIDs.
		if len(inst.TypeIDs) > 0 {
			binary.LittleEndian.PutUint64(opaque[offsets.TypeIDs1stElement:], uint64(uintptr(unsafe.Pointer(&inst.TypeIDs[0]))))
		}

		// Then we write the table addresses.
		for _, table := range inst.Tables {
			binary.LittleEndian.PutUint64(opaque[tableOffset:], uint64(uintptr(unsafe.Pointer(table))))
			tableOffset += 8
		}
	}

	if tagOffset := offsets.TagsBegin; tagOffset >= 0 {
		for _, tag := range inst.Tags {
			binary.LittleEndian.PutUint64(opaque[tagOffset:],
				uint64(uintptr(unsafe.Pointer(tag))))
			tagOffset += 8
		}
	}

	if beforeListenerOffset := offsets.BeforeListenerTrampolines1stElement; beforeListenerOffset >= 0 {
		binary.LittleEndian.PutUint64(opaque[beforeListenerOffset:], uint64(uintptr(unsafe.Pointer(&m.parent.listenerBeforeTrampolines[0]))))
	}
	if afterListenerOffset := offsets.AfterListenerTrampolines1stElement; afterListenerOffset >= 0 {
		binary.LittleEndian.PutUint64(opaque[afterListenerOffset:], uint64(uintptr(unsafe.Pointer(&m.parent.listenerAfterTrampolines[0]))))
	}
	if len(inst.DataInstances) > 0 {
		binary.LittleEndian.PutUint64(opaque[offsets.DataInstances1stElement:], uint64(uintptr(unsafe.Pointer(&inst.DataInstances[0]))))
	}
	if len(inst.ElementInstances) > 0 {
		binary.LittleEndian.PutUint64(opaque[offsets.ElementInstances1stElement:], uint64(uintptr(unsafe.Pointer(&inst.ElementInstances[0]))))
	}
}

// NewFunction implements wasm.ModuleEngine.
func (m *moduleEngine) NewFunction(index wasm.Index) api.Function {
	if nativeapi.PrintMachineCodeHexPerFunctionDisassemblable {
		panic("When PrintMachineCodeHexPerFunctionDisassemblable enabled, functions must not be called")
	}

	localIndex := index
	if importedFnCount := m.module.Source.ImportFunctionCount; index < importedFnCount {
		imported := &m.importedFunctions[index]
		f := imported.me.NewFunction(imported.indexInModule)
		if h, ok := f.(*hostFunction); ok {
			// A host module has no module context for a reference to carry: the one a table holds to
			// a host function is the importing module's slot for it.
			h.owner, h.ref = m.module, m.FunctionInstanceReference(index)
		}
		return f
	} else {
		localIndex -= importedFnCount
	}

	if source := m.module.Source; source.IsHostModule {
		// For host modules, we need to look up the GoFunction from the CodeSection.
		def := source.FunctionDefinition(localIndex)
		goF := source.CodeSection[localIndex].GoFunc
		switch typed := goF.(type) {
		case api.GoFunction:
			// GoFunction doesn't need looked up module.
			return &hostFunction{def: def, g: goFunctionAsGoModuleFunction(typed)}
		case api.GoModuleFunction:
			return &hostFunction{def: def, lookedUpModule: m.module, g: typed}
		default:
			panic(fmt.Sprintf("unexpected GoFunc type: %T", goF))
		}
	}

	src := m.module.Source
	typIndex := src.FunctionSection[localIndex]
	typ := src.TypeSection[typIndex]
	sizeOfParamResultSlice := typ.ResultNumInUint64
	if ps := typ.ParamNumInUint64; ps > sizeOfParamResultSlice {
		sizeOfParamResultSlice = ps
	}
	p := m.parent
	offset := p.functionOffsets[localIndex]

	ce := &callEngine{
		indexInModule:          index,
		executable:             &p.executable[offset],
		parent:                 m,
		preambleExecutable:     p.entryPreamblesPtrs[typIndex],
		sizeOfParamResultSlice: sizeOfParamResultSlice,
		requiredParams:         typ.ParamNumInUint64,
		numberOfResults:        typ.ResultNumInUint64,
	}

	// Make this callEngine's in-flight slot visible to the memories it can run
	// against, so a close can tell whether it is mid-call. See wasm.CallSlot.
	ce.slot = m.module.CallSlotFor(&ce.ownSlot)
	if m.gcEnabled {
		ce.gcExec = m.module.NewGCExecution()
	}

	sharedFunctions := p.sharedFunctions
	ce.execCtx.memoryGrowTrampolineAddress = sharedFunctions.memoryGrowAddress
	ce.execCtx.stackGrowCallTrampolineAddress = sharedFunctions.stackGrowAddress
	ce.execCtx.checkModuleExitCodeTrampolineAddress = sharedFunctions.checkModuleExitCodeAddress
	ce.execCtx.tableGrowTrampolineAddress = sharedFunctions.tableGrowAddress
	ce.execCtx.refFuncTrampolineAddress = sharedFunctions.refFuncAddress
	ce.execCtx.memoryWait32TrampolineAddress = sharedFunctions.memoryWait32Address
	ce.execCtx.memoryWait64TrampolineAddress = sharedFunctions.memoryWait64Address
	ce.execCtx.memoryNotifyTrampolineAddress = sharedFunctions.memoryNotifyAddress
	ce.execCtx.throwAllocTrampolineAddress = sharedFunctions.throwAllocTrampolineAddress
	ce.execCtx.throwTrampolineAddress = sharedFunctions.throwTrampolineAddress
	ce.execCtx.gcCheckTrampolineAddress = sharedFunctions.gcCheckAddress
	ce.execCtx.memmoveAddress = memmovPtr
	ce.execCtx.memclrAddress = memclrPtr
	ce.execCtx.hostBridgeAddress = hostBridgeAddress
	ce.init()
	return ce
}

// GetGlobalValue implements the same method as documented on wasm.ModuleEngine.
func (m *moduleEngine) GetGlobalValue(i wasm.Index) (lo, hi uint64) {
	offset := m.parent.offsets.GlobalInstanceOffset(i)
	buf := m.opaque[offset:]
	if i < m.module.Source.ImportGlobalCount {
		panic("GetGlobalValue should not be called for imported globals")
	}
	return binary.LittleEndian.Uint64(buf), binary.LittleEndian.Uint64(buf[8:])
}

// SetGlobalValue implements the same method as documented on wasm.ModuleEngine.
func (m *moduleEngine) SetGlobalValue(i wasm.Index, lo, hi uint64) {
	offset := m.parent.offsets.GlobalInstanceOffset(i)
	buf := m.opaque[offset:]
	if i < m.module.Source.ImportGlobalCount {
		panic("GetGlobalValue should not be called for imported globals")
	}
	binary.LittleEndian.PutUint64(buf, lo)
	binary.LittleEndian.PutUint64(buf[8:], hi)
}

// OwnsGlobals implements the same method as documented on wasm.ModuleEngine.
func (m *moduleEngine) OwnsGlobals() bool { return true }

// MemoryGrown implements wasm.ModuleEngine.
func (m *moduleEngine) MemoryGrown(index wasm.Index) {
	m.putMemory(index)
}

// putMemory writes the index-th memory's buffer pointer, length and instance to the opaque buffer, whether
// the module defines the memory or imports it: see wasm.MemoryInstance's importedBy.
func (m *moduleEngine) putMemory(index wasm.Index) {
	mem := m.module.Memories[index]
	offset := m.parent.offsets.MemoryOffset(int(index))

	s := mem.ByteSize()
	var b uint64
	if data := unsafe.SliceData(mem.Buffer); data != nil {
		b = uint64(uintptr(unsafe.Pointer(data)))
	}
	binary.LittleEndian.PutUint64(m.opaque[offset:], b)
	binary.LittleEndian.PutUint64(m.opaque[offset+8:], s)
	binary.LittleEndian.PutUint64(m.opaque[offset+16:], uint64(uintptr(unsafe.Pointer(mem))))
}

// ResolveImportedFunction implements wasm.ModuleEngine.
func (m *moduleEngine) ResolveImportedFunction(index, descFunc, indexInImportedModule wasm.Index, importedModuleEngine wasm.ModuleEngine) {
	executableOffset, moduleCtxOffset, typeIDOffset := m.parent.offsets.ImportedFunctionOffset(index)
	importedME := importedModuleEngine.(*moduleEngine)

	if int(indexInImportedModule) < len(importedME.importedFunctions) {
		imported := &importedME.importedFunctions[indexInImportedModule]
		m.ResolveImportedFunction(index, descFunc, imported.indexInModule, imported.me)
		return // Recursively resolve the imported function.
	}

	offset := importedME.parent.functionOffsets[indexInImportedModule-wasm.Index(len(importedME.importedFunctions))]
	typeID := m.module.TypeIDs[descFunc]
	executable := &importedME.parent.executable[offset]
	// Write functionInstance.
	binary.LittleEndian.PutUint64(m.opaque[executableOffset:], uint64(uintptr(unsafe.Pointer(executable))))
	binary.LittleEndian.PutUint64(m.opaque[moduleCtxOffset:], uint64(uintptr(unsafe.Pointer(importedME.opaquePtr))))
	binary.LittleEndian.PutUint32(m.opaque[typeIDOffset:], uint32(typeID))
	// The slot is a functionInstance, which a table can hold: LookupFunction reads its indexInModule.
	binary.LittleEndian.PutUint32(m.opaque[typeIDOffset+4:], indexInImportedModule)

	// Write importedFunction so that it can be used by NewFunction.
	m.importedFunctions[index] = importedFunction{me: importedME, indexInModule: indexInImportedModule}
}

// ResolveImportedMemory implements wasm.ModuleEngine.
func (m *moduleEngine) ResolveImportedMemory(index, _ wasm.Index, _ wasm.ModuleEngine) {
	m.putMemory(index)
}

// DoneInstantiation implements wasm.ModuleEngine.
func (m *moduleEngine) DoneInstantiation() {
	// A Tracked module's calls register even without the collector, so a reclaim can find their frames.
	if m.module.Tracked {
		m.gcEnabled = true
	}
	if !m.module.Source.IsHostModule {
		m.setupOpaque()
	}
}

// TypeIDOfReference implements wasm.ModuleEngine. A funcref is the address of the callee's functionInstance
// in some module's opaque context, so its type is a plain field read.
func (m *moduleEngine) TypeIDOfReference(ref wasm.Reference) wasm.FunctionTypeID {
	return nativeapi.PtrFromUintptr[functionInstance](uintptr(ref)).typeID
}

// FunctionInstanceReference implements wasm.ModuleEngine.
func (m *moduleEngine) FunctionInstanceReference(funcIndex wasm.Index) wasm.Reference {
	if funcIndex < m.module.Source.ImportFunctionCount {
		// The defining module's reference, not this module's import slot: one function has one funcref
		// however many modules import it, so a host handed two can tell they are the same.
		imp := &m.importedFunctions[funcIndex]
		return imp.me.FunctionInstanceReference(imp.indexInModule)
	}
	return m.localFuncref(funcIndex)
}

// localFuncref memoizes one functionInstance per local function index a funcref is taken of.
// Materializing one per execution allocated per instruction and appended to a module-lifetime slice
// that was never trimmed, so a guest looping on ref.func grew the engine without bound; that append
// also raced when two goroutines called into one instance.
//
// The memo is a dense table indexed by wasm.Module.FuncrefSlots, filled in full on first use. It
// used to be a prepend-only list scanned linearly, on the reasoning that a module takes a handful of
// distinct funcrefs (a TinyGo module exporting ~90 functions takes 8) -- true of every module in
// wazy's own suite, and false of any module with a real indirect-call table. Instantiation takes a
// reference for every element-segment entry in turn, so a scan makes that quadratic: a 6.5 MB Rust
// module with a 593-entry table spent ~176k node visits, ~175us, per instantiate. The table is keyed
// by the declared-function set rather than by function index so the cost is one slot per function a
// funcref can name, not per function in the module.
//
// A funcref is a bare uintptr the GC does not trace, so an address handed to the guest must never
// move afterwards: funcrefs is allocated once at its final size and never grown or reallocated, and
// the slice keeps its elements' pointer fields reachable.
//
// An index with no slot -- a module validated by a path that left FuncrefSlots nil -- still works,
// via the fallback list below. That list is never the quadratic case: it only ever sees indexes the
// dense table did not claim.
func (m *moduleEngine) localFuncref(funcIndex wasm.Index) wasm.Reference {
	if slot, ok := m.parent.funcrefSlotsOf()[funcIndex]; ok {
		m.funcrefsOnce.Do(m.buildFuncrefs)
		return wasm.Reference(uintptr(unsafe.Pointer(&m.funcrefs[slot])))
	}
	return m.localFuncrefSlow(funcIndex)
}

// buildFuncrefs fills every declared slot at once. Instantiation asks for all of them in a row, so
// filling on demand would only add a per-slot published-yet check to the same total work.
func (m *moduleEngine) buildFuncrefs() {
	p, src := m.parent, m.module.Source
	slots := p.funcrefSlotsOf()
	fis := make([]functionInstance, len(slots))
	for funcIndex, slot := range slots {
		localIndex := funcIndex - src.ImportFunctionCount
		fis[slot] = functionInstance{
			executable:             &p.executable[p.functionOffsets[localIndex]],
			moduleContextOpaquePtr: m.opaquePtr,
			typeID:                 m.module.TypeIDs[src.FunctionSection[localIndex]],
			indexInModule:          funcIndex,
		}
	}
	m.funcrefs = fis
	m.funcrefsBuilt.Store(true)
	// Revoke stores revoked and then reads funcrefsBuilt; this does the opposite. Whichever runs second
	// revokes the slice.
	if m.revoked.Load() {
		m.revokeAll(fis)
	}
}

// localFuncrefSlow is the pre-table memo, kept for indexes the module declared no slot for.
func (m *moduleEngine) localFuncrefSlow(funcIndex wasm.Index) wasm.Reference {
	for {
		head := m.localFunctionInstances.Load()
		for n := head; n != nil; n = n.next {
			if n.fi.indexInModule == funcIndex {
				return wasm.Reference(uintptr(unsafe.Pointer(&n.fi)))
			}
		}
		if m.revoked.Load() {
			return m.revokedFuncrefSlow(funcIndex)
		}
		p, src := m.parent, m.module.Source
		localIndex := funcIndex - src.ImportFunctionCount
		n := &funcrefNode{next: head, fi: functionInstance{
			executable:             &p.executable[p.functionOffsets[localIndex]],
			moduleContextOpaquePtr: m.opaquePtr,
			typeID:                 m.module.TypeIDs[src.FunctionSection[localIndex]],
			indexInModule:          funcIndex,
		}}
		// A racing writer that prepended first is handled by looping: the rescan may find it added
		// this very index, in which case that node wins and this one is dropped, so one index keeps
		// yielding one reference.
		if m.localFunctionInstances.CompareAndSwap(head, n) {
			// Revoke may have walked the list before this node joined it.
			if m.revoked.Load() {
				m.revokeOne(&n.fi)
			}
			return wasm.Reference(uintptr(unsafe.Pointer(&n.fi)))
		}
	}
}

// revokedFuncrefSlow is localFuncrefSlow for a closed module: under tombMu, so the node lands where Bury
// looks, and already revoked.
func (m *moduleEngine) revokedFuncrefSlow(funcIndex wasm.Index) wasm.Reference {
	m.tombMu.Lock()
	defer m.tombMu.Unlock()
	head := m.localFunctionInstances.Load()
	for n := head; n != nil; n = n.next {
		if n.fi.indexInModule == funcIndex {
			return wasm.Reference(uintptr(unsafe.Pointer(&n.fi)))
		}
	}
	src := m.module.Source
	localIndex := funcIndex - src.ImportFunctionCount
	n := &funcrefNode{fi: functionInstance{
		executable:             m.closedModuleAddress,
		moduleContextOpaquePtr: m.opaquePtr,
		typeID:                 m.module.TypeIDs[src.FunctionSection[localIndex]],
		indexInModule:          funcIndex,
	}}
	if t := m.tomb; t != nil {
		t.late = append(t.late, n)
	} else {
		n.next = head
		m.localFunctionInstances.Store(n)
	}
	return wasm.Reference(uintptr(unsafe.Pointer(&n.fi)))
}

// Revoke implements wasm.ModuleEngine. Each functionInstance's executable becomes the closed-module
// trampoline, so a call through any reference to this module's functions traps from now on, while a call
// already in one runs on. Only references change: a module that imports one of these functions calls it
// through its own copy of the code address, as before.
func (m *moduleEngine) Revoke() {
	m.revoked.Store(true)
	if m.funcrefsBuilt.Load() {
		m.revokeAll(m.funcrefs)
	}
	m.tombMu.Lock()
	defer m.tombMu.Unlock()
	for n := m.localFunctionInstances.Load(); n != nil; n = n.next {
		m.revokeOne(&n.fi)
	}
}

func (m *moduleEngine) revokeAll(fis []functionInstance) {
	for i := range fis {
		m.revokeOne(&fis[i])
	}
}

// revokeOne points fi at the closed-module trampoline. Compiled code reads executable with a plain load at
// every indirect call, so the store is atomic.
func (m *moduleEngine) revokeOne(fi *functionInstance) {
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&fi.executable)), unsafe.Pointer(m.closedModuleAddress))
}

// isRevoked reports whether fi is a revoked reference.
func (m *moduleEngine) isRevoked(fi *functionInstance) bool {
	return atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&fi.executable))) == unsafe.Pointer(m.closedModuleAddress)
}

// Bury implements wasm.ModuleEngine. It builds every funcref this module can name, so none is made after the
// tombstone is taken, and returns the functionInstances a reference may point at.
func (m *moduleEngine) Bury() any {
	m.funcrefsOnce.Do(m.buildFuncrefs)
	m.tombMu.Lock()
	defer m.tombMu.Unlock()
	t := &tombstone{funcrefs: m.funcrefs, nodes: m.localFunctionInstances.Load()}
	m.tomb = t
	return t
}

// CodeOwner implements wasm.ModuleEngine: the compiled module whose code this instance runs.
func (m *moduleEngine) CodeOwner() any { return m.parent }

// LookupFunction implements wasm.ModuleEngine.
func (m *moduleEngine) LookupFunction(t *wasm.TableInstance, typeId wasm.FunctionTypeID, tableOffset wasm.Index) (*wasm.ModuleInstance, wasm.Index) {
	if tableOffset >= uint32(len(t.References)) || !t.HoldsFunctions {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}
	rawPtr := t.References[tableOffset]
	if rawPtr == 0 {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}

	tf := nativeapi.PtrFromUintptr[functionInstance](uintptr(rawPtr))
	if tf.typeID != typeId && !m.module.TypeIDIsSubtypeOf(tf.typeID, typeId) {
		panic(wasmruntime.ErrRuntimeIndirectCallTypeMismatch)
	}
	// A revoked reference's module may be gone: its opaque context outlives it, not what that points at.
	if m.isRevoked(tf) {
		panic(wasmruntime.ErrRuntimeCallClosedModule)
	}
	return moduleInstanceFromOpaquePtr(tf.moduleContextOpaquePtr), tf.indexInModule
}

func moduleInstanceFromOpaquePtr(ptr *byte) *wasm.ModuleInstance {
	return *(**wasm.ModuleInstance)(unsafe.Pointer(ptr))
}

type hostFunction struct {
	internalapi.WazyOnly
	def            *wasm.FunctionDefinition
	lookedUpModule *wasm.ModuleInstance
	// ref is the reference a table holds to the function, which is owner's slot for it, if it was imported.
	owner *wasm.ModuleInstance
	ref   wasm.Reference
	g     api.GoModuleFunction
}

// goFunctionAsGoModuleFunction converts api.GoFunction to api.GoModuleFunction which ignores the api.Module argument.
func goFunctionAsGoModuleFunction(g api.GoFunction) api.GoModuleFunction {
	return api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		g.Call(ctx, stack)
	})
}

// Definition implements api.Function.
func (f *hostFunction) Definition() api.FunctionDefinition { return f.def }

// FunctionReference implements wasm.FunctionReferencer.
func (f *hostFunction) FunctionReference() (*wasm.ModuleInstance, wasm.Reference) {
	return f.owner, f.ref
}

// Call implements api.Function.
func (f *hostFunction) Call(ctx context.Context, params ...uint64) ([]uint64, error) {
	typ := f.def.Functype
	stackSize := typ.ParamNumInUint64
	rn := typ.ResultNumInUint64
	if rn > stackSize {
		stackSize = rn
	}
	stack := make([]uint64, stackSize)
	copy(stack, params)
	return stack[:rn], f.CallWithStack(ctx, stack)
}

// CallWithStack implements api.Function.
func (f *hostFunction) CallWithStack(ctx context.Context, stack []uint64) (err error) {
	defer func() {
		if r := recover(); r != nil {
			builder := wasmdebug.NewErrorBuilder()
			err = builder.FromRecovered(r)
		}
	}()
	f.g.Call(ctx, f.lookedUpModule, stack)
	return nil
}
