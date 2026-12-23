package native

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/expctxkeys"
	"github.com/samyfodil/wazy/internal/filecache"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/version"
	"github.com/samyfodil/wazy/internal/wasm"
)

type (
	compiledModuleWithCount struct {
		*compiledModule
		refCount int
	}
	// engine implements wasm.Engine.
	engine struct {
		wazyVersion     string
		fileCache       filecache.Cache
		compiledModules map[wasm.ModuleID]*compiledModuleWithCount
		// codeRanges is where the code of every compiled module is mapped, sorted by start address and
		// guarded by mux. See codeRange.
		codeRanges []codeRange
		mux        sync.RWMutex
		// catches is whether any module compiled here has a try_table, so an exception a host function
		// throws could be caught: calls to host functions recover only then.
		catches atomic.Bool
		// sharedFunctions is compiled functions shared by all modules.
		sharedFunctions *sharedFunctions
		// setFinalizer defaults to runtime.SetFinalizer, but overridable for tests.
		setFinalizer func(obj interface{}, finalizer interface{})

		// stackPools holds pooled wasm-execution stack buffers (see
		// (*callEngine).callWithStack and stack_pool.go), shared by every
		// moduleEngine/callEngine created from this engine (i.e. per
		// Runtime), so recycling amortizes across every module and every
		// goroutine calling into it, not just one. sync.Pool is itself
		// goroutine-safe, so no extra locking is needed here.
		stackPools [stackPoolNumClasses]sync.Pool

		// enabledFeatures is the runtime's feature set, kept so calls know whether to register with the
		// collector. See collectorEnabled.
		enabledFeatures api.CoreFeatures

		// tierMu guards the optimizer's queue of hot functions, tierPending, and whether its worker is
		// running. See tierWorker.
		tierMu      sync.Mutex
		tierPending []tierJob
		tierRunning bool
		// tierClosed is set by Close, after which nothing is queued; tierWG waits for the worker.
		tierClosed bool
		tierWG     sync.WaitGroup
	}

	// codeRange is a stretch of a compiled module's code, its executable or a segment of its optimized
	// code. It holds the module weakly: the code stays mapped for as long as the module is reachable (see
	// executablesFinalizer), and stays findable by address for exactly as long, whether or not the module
	// has been deleted from the engine. A frame of its code can be on a stack long after that: an importer
	// still calls it, or an instance runs while its CompiledModule is closed.
	codeRange struct {
		start, end uintptr
		cm         weak.Pointer[compiledModule]
	}

	sharedFunctions struct {
		// The compiled trampolines executable.
		executable []byte
		// memoryGrowAddress is the address of memory.grow builtin function.
		memoryGrowAddress *byte
		// checkModuleExitCodeAddress is the address of the trampoline preemption checks
		// return to Go through. See nativeapi.ExitCodeCheckModuleExitCode.
		checkModuleExitCodeAddress *byte
		// stackGrowAddress is the address of growing stack builtin function.
		stackGrowAddress *byte
		// tableGrowAddress is the address of table.grow builtin function.
		tableGrowAddress *byte
		// refFuncAddress is the address of ref.func builtin function.
		refFuncAddress *byte
		// memoryWait32Address is the address of memory.wait32 builtin function
		memoryWait32Address *byte
		// memoryWait64Address is the address of memory.wait64 builtin function
		memoryWait64Address *byte
		// memoryNotifyAddress is the address of memory.notify builtin function
		memoryNotifyAddress *byte
		// throwAllocTrampolineAddress is the address of the throw-alloc trampoline:
		// phase 1 of throw, which allocates the Exception heap object.
		throwAllocTrampolineAddress *byte
		// throwTrampolineAddress is the address of the throw/throw_ref trampoline function.
		throwTrampolineAddress *byte
		// throwTransferRegisterRestoreAddress is the address of the tiny
		// callable blob (backend.Machine.CompileThrowTransferRegisterRestore)
		// that restores callee-saved registers from
		// native.executionContext.savedRegisters as part of a throw-time
		// control transfer; see (*callEngine).handleThrow.
		throwTransferRegisterRestoreAddress *byte
		// gcCheckAddress is the address of the GC runtime type check trampoline. See nativeapi.ExitCodeGCCheck.
		gcCheckAddress *byte
		// closedModuleAddress is the trampoline a revoked function reference calls. See moduleEngine.Revoke.
		closedModuleAddress *byte
		listenerTrampolines listenerTrampolines
	}

	listenerTrampolines = map[*wasm.FunctionType]struct {
		executable []byte
		before     *byte
		after      *byte
	}

	// compiledModule is a compiled variant of a wasm.Module and ready to be used for instantiation.
	compiledModule struct {
		*executables
		// functionOffsets maps a local function index to the offset in the executable.
		functionOffsets []int
		parent          *engine
		module          *wasm.Module
		// funcrefSlots assigns a dense slot to each local function a funcref can name, so a
		// moduleEngine memoizes one functionInstance per slot and finds it by index rather than
		// by scanning. Built once per compiled module, lazily; see funcrefSlotsOf.
		funcrefSlots              map[wasm.Index]uint32
		funcrefSlotsOnce          sync.Once
		listeners                 []api.FunctionListener
		listenerBeforeTrampolines []*byte
		listenerAfterTrampolines  []*byte

		// The followings are only available for non host modules.

		offsets         nativeapi.ModuleContextOffsetData
		sharedFunctions *sharedFunctions
		sourceMap       sourceMap
		// tryTableInfo stores per-try_table metadata (catch clauses,
		// local count) indexed by try_table ID assigned during compilation.
		tryTableInfo []nativeapi.TryTableInfo
		// ehTables holds, per local function index, that function's
		// exception side table (PC-range entries for its try_tables, sorted
		// in encounter/compile order -- see nativeapi.EhEntry). Offsets are
		// rebased to absolute addresses once cm.executable is finalized,
		// exactly like sourceMap.
		ehTables [][]nativeapi.EhEntry
		// functionFrameSizes holds, per local function index, that
		// function's fixed-frame size (backend.Machine.FrameSize) as of
		// compile time. Used on amd64 to recover a throw-time ancestor
		// frame's SP from its FP (see nativeapi.ThrowFrame).
		functionFrameSizes []int64

		// tier is the module's tiering, made by tierSlots.
		tier     *tierState
		tierOnce sync.Once
	}

	executables struct {
		executable         []byte
		entryPreambles     []byte
		entryPreamblesPtrs []*byte
		// segment is the one mapping mapCode put executable and entryPreambles in, or nil where each
		// has its own, as from the file cache.
		segment []byte
		// unmapped is the code compileModule left on the heap for mapCode, nil once mapped.
		unmapped *unmappedCode
		// mapped is set once mapCode succeeds; a failure leaves it unset so the next instantiation
		// retries.
		mapped atomic.Bool
		mapMu  sync.Mutex
		// tierSegments are the segments the optimizer put hot functions' code in. See tierUpFunctions.
		tierSegments [][]byte
	}

	// unmappedCode is a compiled module's machine code, relocated, and its entry preambles, each at
	// its offset in preambles.
	unmappedCode struct {
		executable      []byte
		preambles       []byte
		preambleOffsets []int
	}
)

// sourceMap is a mapping from the offset of the executable to the offset of the original wasm binary.
type sourceMap struct {
	// executableOffsets is a sorted list of offsets of the executable. This is index-correlated with wasmBinaryOffsets,
	// in other words executableOffsets[i] is the offset of the executable which corresponds to the offset of a Wasm
	// binary pointed by wasmBinaryOffsets[i].
	executableOffsets []uintptr
	// wasmBinaryOffsets is the counterpart of executableOffsets.
	wasmBinaryOffsets []uint64
}

var _ wasm.Engine = (*engine)(nil)

// collectorEnabled reports whether this engine's calls register with the store's collector. Compiled code
// does not depend on it: a collection parks a call through the preemption check every loop has (see
// callEngine.RequestPark).
func (e *engine) collectorEnabled() bool {
	return wasm.CollectorEnabled(e.enabledFeatures)
}

// NewEngine returns the implementation of wasm.Engine.
func NewEngine(ctx context.Context, enabledFeatures api.CoreFeatures, fc filecache.Cache) wasm.Engine {
	e := &engine{
		compiledModules: make(map[wasm.ModuleID]*compiledModuleWithCount),
		setFinalizer:    runtime.SetFinalizer,
		fileCache:       fc,
		wazyVersion:     version.GetWazyVersion(),
		enabledFeatures: enabledFeatures,
	}
	e.compileSharedFunctions()
	return e
}

// HasCompiledModule implements wasm.Engine.
func (e *engine) HasCompiledModule(module *wasm.Module, listeners []api.FunctionListener) (bool, error) {
	if nativeapi.PerfMapEnabled {
		nativeapi.PerfMap.Lock()
		defer nativeapi.PerfMap.Unlock()
	}
	_, ok, err := e.getCompiledModule(module, listeners)
	if ok {
		releaseFunctionBodies(module)
	}
	return ok, err
}

// releaseFunctionBodies drops module's function bodies once this engine has
// native code for it, from a compile or from either cache. Nothing reads them
// after that, and for a large module they are tens of megabytes, kept alive
// for as long as the CompiledModule is. A module whose compiled code is
// deleted can't be instantiated again, so it never needs them back.
func releaseFunctionBodies(module *wasm.Module) {
	if module.IsHostModule || tiers(module) {
		return
	}
	for i := range module.CodeSection {
		module.CodeSection[i].Body = nil
	}
}

// CompileModule implements wasm.Engine.
func (e *engine) CompileModule(ctx context.Context, module *wasm.Module, listeners []api.FunctionListener) (err error) {
	// Deferred first so that it runs last, after a recovered panic has set err.
	defer func() {
		if err == nil {
			releaseFunctionBodies(module)
		}
	}()

	// The compiler asserts with panics rather than threading errors through
	// every tree-matching site, so a shape it cannot lower arrives here as a
	// panic. The module reaching this point has already passed validation, so
	// such a panic says wazy is incomplete, not that the wasm is bad -- and
	// letting it escape would take down a host that is only guilty of
	// compiling somebody else's module. Turn it into an error the caller can
	// reject the module with, the way the call path already does for traps.
	defer func() {
		if r := recover(); r != nil {
			err = compilePanicError(module, r)
		}
	}()

	if nativeapi.PerfMapEnabled {
		nativeapi.PerfMap.Lock()
		defer nativeapi.PerfMap.Unlock()
	}

	if _, ok, err := e.getCompiledModule(module, listeners); ok { // cache hit!
		return nil
	} else if err != nil {
		return err
	}

	if nativeapi.DeterministicCompilationVerifierEnabled {
		ctx = nativeapi.NewDeterministicCompilationVerifierContext(ctx, len(module.CodeSection))
	}
	cm, err := e.compileModule(ctx, module, listeners)
	if err != nil {
		return err
	}
	if cm, err = e.addCompiledModule(module, cm); err != nil {
		return err
	}

	if nativeapi.DeterministicCompilationVerifierEnabled {
		for i := 0; i < nativeapi.DeterministicCompilationVerifyingIter; i++ {
			_, err := e.compileModule(ctx, module, listeners)
			if err != nil {
				return err
			}
		}
	}

	if len(listeners) > 0 {
		cm.listeners = listeners
		cm.listenerBeforeTrampolines = make([]*byte, len(module.TypeSection))
		cm.listenerAfterTrampolines = make([]*byte, len(module.TypeSection))
		for i := range module.TypeSection {
			typ := &module.TypeSection[i]
			before, after := e.getListenerTrampolineForType(typ)
			cm.listenerBeforeTrampolines[i] = before
			cm.listenerAfterTrampolines[i] = after
		}
	}
	return nil
}

// compileEntryPreambles returns the entry preamble of each of m's types, one after another, and where
// each starts.
func (u *compileUnit) compileEntryPreambles(m *wasm.Module) (preambles []byte, offsets []int) {
	if len(m.TypeSection) == 0 {
		return nil, nil
	}
	offsets = make([]int, len(m.TypeSection))
	buf := u.preambles[:0]
	for i := range offsets {
		var sig ssa.Signature
		sig, u.sigTypes = frontend.AppendSignature(u.sigTypes[:0], &m.TypeSection[i])
		u.be.Init()
		offsets[i] = len(buf)
		buf = append(buf, u.machine.CompileEntryPreamble(&sig)...)
		align := 15 & -len(buf) // Align 16-bytes boundary.
		buf = append(buf, make([]byte, align)...)
	}
	u.preambles = buf
	return slices.Clone(buf), offsets
}

// preambleAlignment aligns where the entry preambles start in the segment they share with the
// executable, as much as any code is compiled to expect.
const preambleAlignment = 64

// mapCode maps the machine code compileModule left on the heap, the first time the module is
// instantiated, so that a module compiled only to be validated or cached costs no mappings. The code
// and the entry preambles share one.
func (cm *compiledModule) mapCode() error {
	if cm.mapped.Load() {
		return nil
	}
	cm.mapMu.Lock()
	defer cm.mapMu.Unlock()
	if u := cm.unmapped; u != nil {
		if err := cm.mapUnmapped(u); err != nil {
			return err
		}
	}
	cm.mapped.Store(true)
	return nil
}

// mmapCodeSegment is platform.MmapCodeSegment, a variable so a test can make mapCode fail.
var mmapCodeSegment = platform.MmapCodeSegment

var (
	pageSize = os.Getpagesize()
	// codeSegments counts the segments colorOffset has placed code in.
	codeSegments atomic.Uint64
)

// colorOffset is where in a segment of its own, which starts on a page, to put size bytes of code:
// a multiple of 64 that differs from one segment to the next, within what the last page leaves
// over, so that it maps no more pages. Code that starts on a page starts in the same few
// instruction-cache sets and branch-predictor entries as all other such code, so small modules
// called one after another, such as an emulator's compiled blocks, would evict each other.
func colorOffset(size int) int {
	slots := ((size+pageSize-1)/pageSize*pageSize - size) / 64
	if slots == 0 {
		return 0
	}
	return int(codeSegments.Add(1)*0x9e3779b97f4a7c15>>32%uint64(slots+1)) * 64
}

func (cm *compiledModule) mapUnmapped(u *unmappedCode) error {
	n := len(u.executable)
	at := n
	if len(u.preambles) > 0 {
		at = (n + preambleAlignment - 1) &^ (preambleAlignment - 1)
	}
	off := colorOffset(at + len(u.preambles))
	segment, err := mmapCodeSegment(off + at + len(u.preambles))
	if err != nil {
		return err
	}
	code := segment[off:]
	copy(code, u.executable)
	copy(code[at:], u.preambles)
	if err = platform.MprotectCodeSegment(segment); err != nil {
		if uerr := platform.MunmapCodeSegment(segment); uerr != nil {
			panic(uerr)
		}
		return err
	}
	executable := code[:n:n]
	base := uintptr(unsafe.Pointer(&executable[0]))
	for i := range cm.sourceMap.executableOffsets {
		cm.sourceMap.executableOffsets[i] += base
	}
	var preambles []byte
	var ptrs []*byte
	if len(u.preambles) > 0 {
		preambles = code[at:]
		ptrs = make([]*byte, len(u.preambleOffsets))
		for i, off := range u.preambleOffsets {
			ptrs[i] = &preambles[off]
		}
	}
	if nativeapi.PerfMapEnabled { // compileModule maps the code at once, under the lock CompileModule holds.
		nativeapi.PerfMap.Flush(base, cm.functionOffsets)
		for i, off := range u.preambleOffsets {
			end := len(u.preambles)
			if i+1 < len(u.preambleOffsets) {
				end = u.preambleOffsets[i+1]
			}
			nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(ptrs[i])),
				uint64(end-off), fmt.Sprintf("entry_preamble::type=%s", cm.module.TypeSection[i].String()))
		}
	}

	e := cm.parent
	e.mux.Lock()
	defer e.mux.Unlock()
	cm.segment, cm.executable, cm.entryPreambles, cm.entryPreamblesPtrs, cm.unmapped = segment, executable, preambles, ptrs, nil
	rebaseEhTables(cm)
	e.addCodeRange(executable, cm)
	return nil
}

// compileUnit is the state one goroutine needs to compile functions: a Machine, its ssa.Builder,
// and the backend.Compiler binding the two.
type compileUnit struct {
	machine backend.Machine
	builder ssa.Builder
	be      backend.Compiler
	fe      *frontend.Compiler
	// code, rels, srcs, eh and ehClauses are the arenas keepCode, keepRels, keepSrcs and keepEh append to.
	code      []byte
	rels      []backend.RelocationInfo
	srcs      []backend.SourceOffsetInfo
	eh        []nativeapi.EhEntry
	ehClauses []nativeapi.EhClause
	// preambles and sigTypes are compileEntryPreambles' scratch.
	preambles []byte
	sigTypes  []ssa.Type
}

// keepCode, keepRels and keepSrcs append a function's code, relocations and source offsets to the unit's
// arenas, returning where they are there. The arenas are emptied when the unit is acquired, so what they
// return holds until the unit compiles another module.
func (u *compileUnit) keepCode(b []byte) []byte {
	at := len(u.code)
	u.code = append(u.code, b...)
	return u.code[at:len(u.code):len(u.code)]
}

func (u *compileUnit) keepRels(r []backend.RelocationInfo) []backend.RelocationInfo {
	at := len(u.rels)
	u.rels = append(u.rels, r...)
	return u.rels[at:len(u.rels):len(u.rels)]
}

// keepEh resolves the pending exception entries of the function be has just compiled, whose body is
// bodyLen bytes, into the unit's arenas.
func (u *compileUnit) keepEh(pending []frontend.EhPendingEntry, bodyLen int) []nativeapi.EhEntry {
	if len(pending) == 0 {
		return nil
	}
	at := len(u.eh)
	u.eh, u.ehClauses = buildEhEntries(pending, u.be.CompiledBlockOffsets(), int64(bodyLen), u.eh, u.ehClauses)
	if len(u.eh) == at {
		return nil
	}
	return u.eh[at:len(u.eh):len(u.eh)]
}

// emptyArenas empties the unit's arenas, for another module.
func (u *compileUnit) emptyArenas() {
	u.code, u.rels, u.srcs = u.code[:0], u.rels[:0], u.srcs[:0]
	clear(u.eh)
	u.eh, u.ehClauses = u.eh[:0], u.ehClauses[:0]
}

func (u *compileUnit) keepSrcs(s []backend.SourceOffsetInfo) []backend.SourceOffsetInfo {
	if len(s) == 0 {
		return nil
	}
	at := len(u.srcs)
	u.srcs = append(u.srcs, s...)
	return u.srcs[at:len(u.srcs):len(u.srcs)]
}

// frontend returns the unit's frontend compiler, ready to lower m's functions.
func (u *compileUnit) frontend(m *wasm.Module, offsets *nativeapi.ModuleContextOffsetData, withListener, needSourceInfo bool) *frontend.Compiler {
	if u.fe == nil {
		u.fe = frontend.NewFrontendCompiler(m, u.builder, offsets, withListener, needSourceInfo)
	} else {
		u.fe.Reuse(m, u.builder, offsets, withListener, needSourceInfo)
	}
	return u.fe
}

// compileUnits recycles compileUnits across modules. All three components hold nativeapi.Pool
// pages (instructions, labels, blocks) that their Reset keeps for the next function, so a unit
// that has already compiled a module starts the next one with those pages warm instead of
// growing them again. Nothing in a unit is engine-specific -- newMachine takes no arguments --
// so one process-wide pool serves every Runtime, including the common case of a Runtime that
// compiles a single module and is thrown away.
var compileUnits sync.Pool

// acquireCompileUnit returns a unit ready to compile a module. Per-function state is reset by
// backend.Compiler.Init before each function; InitModule drops what only holds within one module.
func acquireCompileUnit() *compileUnit {
	if u, ok := compileUnits.Get().(*compileUnit); ok {
		u.be.InitModule()
		u.emptyArenas()
		return u
	}
	machine := newMachine()
	builder := ssa.NewBuilder()
	// NewCompiler discards the context, and a unit outlives any single compilation anyway.
	return &compileUnit{machine: machine, builder: builder, be: backend.NewCompiler(context.Background(), machine, builder)}
}

// releaseCompileUnit returns u to compileUnits, keeping nothing of the module it compiled alive.
func releaseCompileUnit(u *compileUnit) {
	if u.fe != nil {
		u.fe.Release()
	}
	compileUnits.Put(u)
}

func (e *engine) compileModule(ctx context.Context, module *wasm.Module, listeners []api.FunctionListener) (*compiledModule, error) {
	if module.IsHostModule {
		return e.compileHostModule(ctx, module, listeners)
	}

	withListener := len(listeners) > 0
	cm := &compiledModule{
		offsets: nativeapi.NewModuleContextOffsetData(module, withListener), parent: e, module: module,
		executables: &executables{},
	}

	importedFns, localFns := int(module.ImportFunctionCount), len(module.FunctionSection)
	if localFns == 0 {
		return cm, nil
	}

	unit := acquireCompileUnit()
	defer releaseCompileUnit(unit)
	machine := unit.machine

	relocator, err := newEngineRelocator(machine, importedFns, localFns)
	if err != nil {
		return nil, err
	}

	needSourceInfo := module.DWARFLines != nil

	preambles, preambleOffsets := unit.compileEntryPreambles(module)
	cm.functionOffsets = make([]int, localFns)
	cm.ehTables = make([][]nativeapi.EhEntry, localFns)
	cm.functionFrameSizes = make([]int64, localFns)

	var indexes []int
	if nativeapi.DeterministicCompilationVerifierEnabled {
		// The compilation must be deterministic regardless of the order of functions being compiled.
		indexes = nativeapi.DeterministicCompilationVerifierRandomizeIndexes(ctx)
	}

	// Functions are compiled by workers, the calling goroutine with its unit among them, each taking the
	// next function in order, largest first: the largest is what a module waits for longest, so it starts
	// at once and the rest fill in around it. Their results are added to the relocator in index order once
	// all are done, which keeps the executable's layout independent of who compiled what when.
	workers := compileWorkers(ctx, module)
	order := compileOrder(module, indexes, workers)
	type compiledFunc struct {
		fctx        context.Context
		body        []byte
		relsPerFunc []backend.RelocationInfo
		offsPerFunc []backend.SourceOffsetInfo
		ehEntries   []nativeapi.EhEntry
		frameSize   int64
	}
	compiledFuncs := make([]compiledFunc, len(module.CodeSection))
	// The first function that fails stops the rest; how the caller's context ends is not this one's business.
	var failed atomic.Bool
	var failure error
	var failureOnce sync.Once

	// Try-table IDs are baked into compiled machine code, so all workers must share one table to keep them
	// unique across the module.
	var sharedTTM *frontend.SharedTryTableMetadata
	if workers > 1 {
		sharedTTM = frontend.NewSharedTryTableMetadata()
	}
	var next atomic.Uint32
	work := func(unit *compileUnit) {
		ssaBuilder, be := unit.builder, unit.be
		fe := unit.frontend(module, &cm.offsets, withListener, needSourceInfo)
		if sharedTTM != nil {
			fe = fe.WithTryTableMetadata(sharedTTM)
		}
		for !failed.Load() {
			k := int(next.Add(1)) - 1
			if k >= len(order) {
				break
			}
			i := order[k]
			fidx := wasm.Index(i + importedFns)
			fctx := functionContext(ctx, module, i, fidx)
			needListener := len(listeners) > i && listeners[i] != nil
			body, relsPerFunc, pendingEh, frameSize, err := e.compileLocalWasmFunction(fctx, module, wasm.Index(i), fe, ssaBuilder, be, needListener, &cm.offsets, true, -1)
			if err != nil {
				failureOnce.Do(func() { failure = fmt.Errorf("compile function %d/%d: %v", i, len(module.CodeSection)-1, err) })
				failed.Store(true)
				return
			}
			// The body, the relocations, the source offsets and the block layout exception entries are resolved
			// against belong to the backend, which reuses them for the next function: what is kept of them goes
			// to the unit's arenas, which are kept until the module is put together.
			compiledFuncs[i] = compiledFunc{
				fctx, unit.keepCode(body), unit.keepRels(relsPerFunc), unit.keepSrcs(be.SourceOffsetInfo()),
				unit.keepEh(pendingEh, len(body)), frameSize,
			}
		}
		if sharedTTM == nil {
			cm.tryTableInfo = frontend.CopyTryTables(fe.TryTableMetadata())
		}
	}
	var wg sync.WaitGroup
	// The workers' units are released once the module is put together from their arenas.
	units := make([]*compileUnit, workers-1)
	defer func() {
		for _, u := range units {
			if u != nil {
				releaseCompileUnit(u)
			}
		}
	}()
	for w := range workers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := acquireCompileUnit()
			units[w] = u
			work(u)
		}()
	}
	work(unit)
	wg.Wait()
	if failure != nil {
		return nil, failure
	}
	if sharedTTM != nil {
		cm.tryTableInfo = frontend.CopyTryTables(sharedTTM.Table())
	}
	var ehN, clauseN int
	for i := range compiledFuncs {
		for _, e := range compiledFuncs[i].ehEntries {
			ehN, clauseN = ehN+1, clauseN+len(e.Clauses)
		}
	}
	relocator.reserveEh(ehN, clauseN)
	for i := range compiledFuncs {
		fn := &compiledFuncs[i]
		relocator.appendFunction(fn.fctx, module, cm, i, wasm.Index(i+importedFns), fn.body, fn.relsPerFunc, fn.offsPerFunc, fn.ehEntries, fn.frameSize)
	}

	executable := make([]byte, relocator.totalSize)
	for i, b := range relocator.bodies {
		copy(executable[cm.functionOffsets[i]:], b)
	}
	relocator.resolveRelocations(machine, executable, importedFns)
	cm.unmapped = &unmappedCode{executable: executable, preambles: preambles, preambleOffsets: preambleOffsets}
	cm.sharedFunctions = e.sharedFunctions
	if nativeapi.PerfMapEnabled {
		if err := cm.mapCode(); err != nil {
			return nil, err
		}
	}
	e.setFinalizer(cm.executables, executablesFinalizer)
	return cm, nil
}

// parallelCompileBytesPerWorker is how much wasm code past a module's largest function, in bytes, takes one
// more worker to compile without compileWorkers being asked: about what the worker's start costs to make up.
const parallelCompileBytesPerWorker = 2 << 10

// compileWorkers returns how many goroutines compile module's functions: as many as ctx asks for, if it
// does, and otherwise one for each parallelCompileBytesPerWorker the module has past its largest function,
// up to GOMAXPROCS. A module is ready once its largest function is, which one worker compiles while the
// others take the rest.
func compileWorkers(ctx context.Context, module *wasm.Module) int {
	n := len(module.CodeSection)
	if w, ok := ctx.Value(expctxkeys.CompilationWorkers{}).(int); ok {
		return max(1, min(w, n))
	}
	total, largest := 0, 0
	for i := range module.CodeSection {
		size := len(module.CodeSection[i].Body)
		total += size
		largest = max(largest, size)
	}
	return max(1, min(n, runtime.GOMAXPROCS(0), 1+(total-largest)/parallelCompileBytesPerWorker))
}

// compileOrder returns the order module's functions are compiled in: indexes if given, the deterministic
// compilation verifier's; the largest first when workers share them; and their own otherwise.
func compileOrder(module *wasm.Module, indexes []int, workers int) []int {
	if indexes != nil {
		return indexes
	}
	order := make([]int, len(module.CodeSection))
	for i := range order {
		order[i] = i
	}
	if workers > 1 {
		slices.SortStableFunc(order, func(a, b int) int {
			return len(module.CodeSection[b].Body) - len(module.CodeSection[a].Body)
		})
	}
	return order
}

func functionContext(ctx context.Context, module *wasm.Module, fnum int, fidx wasm.Index) context.Context {
	if nativeapi.NeedFunctionNameInContext {
		def := module.FunctionDefinition(fidx)
		name := def.DebugName()
		if len(def.ExportNames()) > 0 {
			name = def.ExportNames()[0]
		}
		ctx = nativeapi.SetCurrentFunctionName(ctx, fnum, fmt.Sprintf("[%d/%d]%s", fnum, len(module.CodeSection)-1, name))
	}
	return ctx
}

type engineRelocator struct {
	bodies                      [][]byte
	refToBinaryOffset           []int
	rels                        []backend.RelocationInfo
	totalSize                   int // Total binary size of the executable.
	trampolineInterval          int
	callTrampolineIslandSize    int
	callTrampolineIslandOffsets []int // Holds the offsets of trampoline islands.
	// eh and ehClauses are what cm.ehTables is carved from.
	eh        []nativeapi.EhEntry
	ehClauses []nativeapi.EhClause
}

// reserveEh makes room for entries exception entries with clauses catch clauses between them.
func (r *engineRelocator) reserveEh(entries, clauses int) {
	r.eh = slices.Grow(r.eh, entries)
	r.ehClauses = slices.Grow(r.ehClauses, clauses)
}

func newEngineRelocator(
	machine backend.Machine,
	importedFns, localFns int,
) (r engineRelocator, err error) {
	// Trampoline relocation related variables.
	r.trampolineInterval, r.callTrampolineIslandSize, err = machine.CallTrampolineIslandInfo(localFns)
	r.refToBinaryOffset = make([]int, importedFns+localFns)
	r.bodies = make([][]byte, 0, localFns)
	return
}

func (r *engineRelocator) resolveRelocations(machine backend.Machine, executable []byte, importedFns int) {
	// Resolve relocations for local function calls.
	if len(r.rels) > 0 {
		machine.ResolveRelocations(r.refToBinaryOffset, importedFns, executable, r.rels, r.callTrampolineIslandOffsets)
	}
}

func (r *engineRelocator) appendFunction(
	ctx context.Context,
	module *wasm.Module,
	cm *compiledModule,
	fnum int, fidx wasm.Index,
	body []byte,
	relsPerFunc []backend.RelocationInfo,
	offsPerFunc []backend.SourceOffsetInfo,
	ehEntries []nativeapi.EhEntry,
	frameSize int64,
) {
	// Align 16-bytes boundary -- or 32 when the amd64 backend is avoiding Intel
	// erratum SKX102, since its NOP padding is computed against code-buffer
	// offsets and only equals the final address modulo 32 if every function
	// starts on a 32-byte boundary. See amd64/jcc_erratum.go.
	//
	// This is the compile-side layout only: a cache hit replays the
	// functionOffsets it was serialized with, and the padding decision is part
	// of the cache key (fileCacheKey hashes platform.CpuFeatures), so the two
	// can never disagree.
	align := functionAlignmentMask()
	r.totalSize = (r.totalSize + align) &^ align
	cm.functionOffsets[fnum] = r.totalSize

	needSourceInfo := module.DWARFLines != nil
	if needSourceInfo {
		// At the beginning of the function, we add the offset of the function body so that
		// we can resolve the source location of the call site of before listener call.
		cm.sourceMap.executableOffsets = append(cm.sourceMap.executableOffsets, uintptr(r.totalSize))
		cm.sourceMap.wasmBinaryOffsets = append(cm.sourceMap.wasmBinaryOffsets, module.CodeSection[fnum].BodyOffsetInCodeSection)

		for _, info := range offsPerFunc {
			cm.sourceMap.executableOffsets = append(cm.sourceMap.executableOffsets, uintptr(r.totalSize)+uintptr(info.ExecutableOffset))
			cm.sourceMap.wasmBinaryOffsets = append(cm.sourceMap.wasmBinaryOffsets, uint64(info.SourceOffset))
		}
	}

	// Rebase this function's exception side-table entries from
	// function-relative to executable-relative (module-relative) offsets,
	// same pattern as the source map above; a further absolute-address
	// rebase happens once cm.executable's base address is known (see
	// mapCode, mirroring sourceMap.executableOffsets there).
	if len(ehEntries) > 0 {
		first := len(r.eh)
		for _, e := range ehEntries {
			at := len(r.ehClauses)
			for _, c := range e.Clauses {
				c.LandingPad += uintptr(r.totalSize)
				r.ehClauses = append(r.ehClauses, c)
			}
			r.eh = append(r.eh, nativeapi.EhEntry{
				StartOffset: e.StartOffset + uintptr(r.totalSize),
				EndOffset:   e.EndOffset + uintptr(r.totalSize),
				Clauses:     r.ehClauses[at:len(r.ehClauses):len(r.ehClauses)],
				TryTableID:  e.TryTableID,
			})
		}
		cm.ehTables[fnum] = r.eh[first:len(r.eh):len(r.eh)]
	}
	cm.functionFrameSizes[fnum] = frameSize

	fref := frontend.FunctionIndexToFuncRef(fidx)
	r.refToBinaryOffset[fref] = r.totalSize

	// At this point, relocation offsets are relative to the start of the function body,
	// so we adjust it to the start of the executable.
	r.rels = slices.Grow(r.rels, len(relsPerFunc))
	for _, rel := range relsPerFunc {
		rel.Offset += int64(r.totalSize)
		r.rels = append(r.rels, rel)
	}

	r.totalSize += len(body)
	r.bodies = append(r.bodies, body)
	if nativeapi.PrintMachineCodeHexPerFunction {
		fmt.Printf("[[[machine code for %s]]]\n%s\n\n", nativeapi.GetCurrentFunctionName(ctx), hex.EncodeToString(body))
	}

	if r.callTrampolineIslandSize > 0 {
		// If the total size exceeds the trampoline interval, we need to add a trampoline island.
		if r.totalSize/r.trampolineInterval > len(r.callTrampolineIslandOffsets) {
			r.callTrampolineIslandOffsets = append(r.callTrampolineIslandOffsets, r.totalSize)
			r.totalSize += r.callTrampolineIslandSize
		}
	}
}

// functionAlignmentMask returns the mask that rounds a function's offset in the
// executable up to its required alignment.
//
// 16 bytes is the default, and stays the default everywhere the JCC-erratum
// workaround is not in force -- including arm64, deliberately: its instructions
// are a fixed 4 bytes wide and it has no DSB erratum to dodge, so 32-byte
// function alignment there would only grow every module for nothing.
func functionAlignmentMask() int {
	if platform.JCCErratumWorkaroundEnabled() {
		return 31
	}
	return 15
}

// onePassTaken and onePassDeclined count the functions the fast compiler took and left.
var onePassTaken, onePassDeclined atomic.Int64

// OnePassStats returns how many functions the one-pass compiler took and left so far.
func OnePassStats() (taken, declined int64) { return onePassTaken.Load(), onePassDeclined.Load() }

// fastCompiler is a backend.Compiler whose machine is a backend.FastCompiler.
type fastCompiler interface {
	CompileFast(ctx context.Context, m *wasm.Module, localIndex wasm.Index, offsets *nativeapi.ModuleContextOffsetData) ([]byte, []backend.RelocationInfo, bool)
	FastDeclined() string
}

func (e *engine) compileLocalWasmFunction(
	ctx context.Context,
	module *wasm.Module,
	localFunctionIndex wasm.Index,
	fe *frontend.Compiler,
	ssaBuilder ssa.Builder,
	be backend.Compiler,
	needListener bool,
	offsets *nativeapi.ModuleContextOffsetData,
	onePass bool,
	osrLoop int,
) (body []byte, rels []backend.RelocationInfo, pendingEh []frontend.EhPendingEntry, frameSize int64, err error) {
	// body and rels are be's, good until it compiles the next function.
	if onePass && tiers(module) && !needListener && localFunctionIndex >= nativeapi.FastCompileFirst && localFunctionIndex < nativeapi.FastCompileEnd {
		if op, ok := be.(fastCompiler); ok {
			if _, rels, ok := op.CompileFast(ctx, module, localFunctionIndex, offsets); ok {
				onePassTaken.Add(1)
				if nativeapi.PrintTiering {
					fmt.Fprintf(os.Stderr, "onepass take %d %d\n", localFunctionIndex, len(module.CodeSection[localFunctionIndex].Body))
				}
				return be.Buf(), rels, nil, be.FrameSize(), nil
			}
			onePassDeclined.Add(1)
			if nativeapi.PrintTiering {
				fmt.Fprintf(os.Stderr, "onepass leave %d %d %s\n", localFunctionIndex, len(module.CodeSection[localFunctionIndex].Body), op.FastDeclined())
			}
		}
	}
	typIndex := module.FunctionSection[localFunctionIndex]
	typ := &module.TypeSection[typIndex]
	codeSeg := &module.CodeSection[localFunctionIndex]

	// Initializes both frontend and backend compilers.
	fe.Init(localFunctionIndex, typIndex, typ, codeSeg.LocalTypes, codeSeg.Body, needListener, codeSeg.BodyOffsetInCodeSection)
	if osrLoop >= 0 {
		fe.SetOSRLoop(osrLoop)
	}
	be.Init()

	// Lower Wasm to SSA.
	fe.LowerToSSA()
	if nativeapi.PrintSSA && nativeapi.PrintEnabledIndex(ctx) {
		fmt.Printf("[[[SSA for %s]]]%s\n", nativeapi.GetCurrentFunctionName(ctx), ssaBuilder.Format())
	}

	if nativeapi.DeterministicCompilationVerifierEnabled {
		nativeapi.VerifyOrSetDeterministicCompilationContextValue(ctx, "SSA", ssaBuilder.Format())
	}

	// Run SSA-level optimization passes.
	ssaBuilder.RunPasses()

	if nativeapi.PrintOptimizedSSA && nativeapi.PrintEnabledIndex(ctx) {
		fmt.Printf("[[[Optimized SSA for %s]]]%s\n", nativeapi.GetCurrentFunctionName(ctx), ssaBuilder.Format())
	}

	if nativeapi.DeterministicCompilationVerifierEnabled {
		nativeapi.VerifyOrSetDeterministicCompilationContextValue(ctx, "Optimized SSA", ssaBuilder.Format())
	}

	// Tell the backend whether this function needs the reserved per-frame
	// execCtx/moduleCtx slots (P3.0): only functions containing a
	// try_table with catch clauses accumulate pending EH entries during
	// lowering, and only those pay the extra 2 frame words + 2 prologue
	// stores. Must be set before be.Compile(), which reserves the frame
	// space (RegAlloc) and emits the stores (PostRegAlloc).
	be.SetHasEHContext(len(fe.PendingEhEntries()) > 0)

	// Now our ssaBuilder contains the necessary information to further lower them to
	// machine code.
	original, rels, err := be.Compile(ctx)
	if err != nil {
		return nil, nil, nil, 0, fmt.Errorf("ssa->machine code: %v", err)
	}

	frameSize = be.FrameSize()

	return original, rels, fe.PendingEhEntries(), frameSize, nil
}

// rebaseEhTables adds the executable's base address to every offset in
// cm.ehTables, turning the executable-relative offsets built by
// buildEhEntries/appendFunction (or read back, still executable-relative,
// from the file cache -- see engine_cache.go) into absolute addresses.
// Mirrors the sourceMap.executableOffsets rebase right above its call site.
func rebaseEhTables(cm *compiledModule) {
	if len(cm.executable) == 0 {
		return
	}
	base := uintptr(unsafe.Pointer(&cm.executable[0]))
	for _, entries := range cm.ehTables {
		for i := range entries {
			e := &entries[i]
			e.StartOffset += base
			e.EndOffset += base
			for j := range e.Clauses {
				e.Clauses[j].LandingPad += base
			}
		}
	}
}

// buildEhEntries resolves a function's pending exception side-table entries
// (recorded by the frontend while lowering try_tables, frontend.EhPendingEntry)
// into nativeapi.EhEntry values with function-body-relative offsets, using
// the post-compile block layout (backend.Compiler.CompiledBlockOffsets, in
// final code-layout order) and the function's total compiled body length.
// The entries are appended to out and their clauses to slab, and both are
// returned.
func buildEhEntries(pending []frontend.EhPendingEntry, blockOffsets []backend.CompiledBlockOffset, bodyLen int64,
	out []nativeapi.EhEntry, slab []nativeapi.EhClause,
) ([]nativeapi.EhEntry, []nativeapi.EhClause) {
	for _, p := range pending {
		at := len(slab)
		unreachableEntry := false
		for _, pc := range p.Clauses {
			off, ok := compiledBlockOffset(blockOffsets, pc.HandlerBlkID)
			if !ok {
				// The handler block was eliminated as dead code: this
				// try_table (and hence its whole body) is unreachable, so
				// nothing can ever throw into it. Skip the whole entry.
				unreachableEntry = true
				break
			}
			slab = append(slab, nativeapi.EhClause{Kind: pc.Kind, TagIndex: pc.TagIndex, LandingPad: uintptr(off)})
		}
		if unreachableEntry {
			slab = slab[:at]
			continue
		}
		clauses := slab[at:len(slab):len(slab)]

		// Walk the ordered block layout once, coalescing contiguous runs of
		// blocks whose ID falls in [BodyBlkIDStart, BodyBlkIDEnd) into
		// (start,end) ranges. A non-contiguous body (if block layout didn't
		// keep it together) simply produces multiple EhEntry values here,
		// all sharing the same Clauses/TryTableID.
		inRun := false
		var runStart int64
		flush := func(end int64) {
			if inRun {
				out = append(out, nativeapi.EhEntry{
					StartOffset: uintptr(runStart),
					EndOffset:   uintptr(end),
					Clauses:     clauses,
					TryTableID:  p.TryTableID,
				})
				inRun = false
			}
		}
		for _, bo := range blockOffsets {
			if bo.BlockID >= p.BodyBlkIDStart && bo.BlockID < p.BodyBlkIDEnd {
				if !inRun {
					inRun = true
					runStart = bo.Offset
				}
			} else {
				flush(bo.Offset)
			}
		}
		flush(bodyLen)
	}
	return out, slab
}

// compiledBlockOffset is where the block id starts in the compiled body, if the body has it. A linear
// search costs no more than the walk of the layout buildEhEntries makes for every entry anyway.
func compiledBlockOffset(blockOffsets []backend.CompiledBlockOffset, id ssa.BasicBlockID) (int64, bool) {
	for _, bo := range blockOffsets {
		if bo.BlockID == id {
			return bo.Offset, true
		}
	}
	return 0, false
}

func (e *engine) compileHostModule(ctx context.Context, module *wasm.Module, listeners []api.FunctionListener) (*compiledModule, error) {
	unit := acquireCompileUnit()
	defer releaseCompileUnit(unit)
	machine, be := unit.machine, unit.be

	num := len(module.CodeSection)
	cm := &compiledModule{module: module, listeners: listeners, executables: &executables{}}
	cm.functionOffsets = make([]int, num)
	totalSize := 0 // Total binary size of the executable.
	bodies := make([][]byte, num)
	var sig ssa.Signature
	for i := range module.CodeSection {
		totalSize = (totalSize + 15) &^ 15
		cm.functionOffsets[i] = totalSize

		typIndex := module.FunctionSection[i]
		typ := &module.TypeSection[typIndex]

		// We can relax until the index fits together in ExitCode as we do in nativeapi.ExitCodeCallGoModuleFunctionWithIndex.
		// However, 1 << 16 should be large enough for a real use case.
		const hostFunctionNumMaximum = 1 << 16
		if i >= hostFunctionNumMaximum {
			return nil, fmt.Errorf("too many host functions (maximum %d)", hostFunctionNumMaximum)
		}

		sig.ID = ssa.SignatureID(typIndex) // This is important since we reuse the `machine` which caches the ABI based on the SignatureID.
		sig.Params = append(sig.Params[:0],
			ssa.TypeI64, // First argument must be exec context.
			ssa.TypeI64, // The second argument is the moduleContextOpaque of this host module.
		)
		for _, t := range typ.Params {
			sig.Params = append(sig.Params, frontend.WasmTypeToSSAType(t))
		}

		sig.Results = sig.Results[:0]
		for _, t := range typ.Results {
			sig.Results = append(sig.Results, frontend.WasmTypeToSSAType(t))
		}

		c := &module.CodeSection[i]
		if c.GoFunc == nil {
			panic("BUG: GoFunc must be set for host module")
		}

		withListener := len(listeners) > 0 && listeners[i] != nil
		var exitCode nativeapi.ExitCode
		fn := c.GoFunc
		switch fn.(type) {
		case api.GoModuleFunction:
			exitCode = nativeapi.ExitCodeCallGoModuleFunctionWithIndex(i, withListener)
		case api.GoFunction:
			exitCode = nativeapi.ExitCodeCallGoFunctionWithIndex(i, withListener)
		}

		be.Init()
		machine.CompileGoFunctionTrampoline(exitCode, &sig, true)
		if err := be.Finalize(ctx); err != nil {
			return nil, err
		}
		body := be.TakeBuf()

		if nativeapi.PerfMapEnabled {
			name := module.FunctionDefinition(wasm.Index(i)).DebugName()
			nativeapi.PerfMap.AddModuleEntry(i,
				int64(totalSize),
				uint64(len(body)),
				fmt.Sprintf("trampoline:%s", name))
		}

		bodies[i] = body
		totalSize += len(body)
	}

	if totalSize == 0 {
		// Empty module.
		return cm, nil
	}

	// Allocate executable memory and then copy the generated machine code.
	executable, err := platform.MmapCodeSegment(totalSize)
	if err != nil {
		panic(err)
	}
	cm.executable = executable

	for i, b := range bodies {
		offset := cm.functionOffsets[i]
		copy(executable[offset:], b)
	}

	if nativeapi.PerfMapEnabled {
		nativeapi.PerfMap.Flush(uintptr(unsafe.Pointer(&executable[0])), cm.functionOffsets)
	}

	if err = platform.MprotectCodeSegment(executable); err != nil {
		return nil, err
	}
	e.setFinalizer(cm.executables, executablesFinalizer)
	return cm, nil
}

// Close implements wasm.Engine.
func (e *engine) Close() (err error) {
	e.stopTiering()
	e.mux.Lock()
	defer e.mux.Unlock()
	e.compiledModules = nil
	e.sharedFunctions = nil
	return nil
}

// CompiledModuleCount implements wasm.Engine.
func (e *engine) CompiledModuleCount() uint32 {
	e.mux.RLock()
	defer e.mux.RUnlock()
	return uint32(len(e.compiledModules))
}

// DeleteCompiledModule implements wasm.Engine.
func (e *engine) DeleteCompiledModule(m *wasm.Module) {
	e.mux.Lock()
	defer e.mux.Unlock()
	cm, ok := e.compiledModules[m.ID]
	if !ok {
		return
	}
	cm.refCount--
	if cm.refCount > 0 {
		return
	}
	cm.closeTier()
	delete(e.compiledModules, m.ID)
}

// addCodeRange makes code, which cm's code is mapped at, findable by address. Ranges whose module has
// been collected go first: their code is unmapped, and a new mapping may reuse its addresses. The engine's
// mux is held.
func (e *engine) addCodeRange(code []byte, cm *compiledModule) {
	for _, t := range cm.ehTables {
		if len(t) > 0 {
			e.catches.Store(true)
			break
		}
	}
	e.codeRanges = slices.DeleteFunc(e.codeRanges, func(r codeRange) bool { return r.cm.Value() == nil })
	start := uintptr(unsafe.Pointer(&code[0]))
	i := sort.Search(len(e.codeRanges), func(i int) bool { return e.codeRanges[i].start > start })
	e.codeRanges = slices.Insert(e.codeRanges, i, codeRange{start: start, end: start + uintptr(len(code)), cm: weak.Make(cm)})
}

// compiledModuleOfAddr returns the compiled module whose code holds addr, or nil.
func (e *engine) compiledModuleOfAddr(addr uintptr) *compiledModule {
	e.mux.RLock()
	defer e.mux.RUnlock()
	i := sort.Search(len(e.codeRanges), func(i int) bool { return e.codeRanges[i].start > addr }) - 1
	if i < 0 || addr >= e.codeRanges[i].end {
		return nil
	}
	return e.codeRanges[i].cm.Value()
}

// visitCodeOwners calls visit with the compiled module whose code each of words points into, if any.
func (e *engine) visitCodeOwners(words []uintptr, visit func(owner any)) {
	e.mux.RLock()
	defer e.mux.RUnlock()
	for _, addr := range words {
		i := sort.Search(len(e.codeRanges), func(i int) bool { return e.codeRanges[i].start > addr }) - 1
		if i < 0 || addr >= e.codeRanges[i].end {
			continue
		}
		if cm := e.codeRanges[i].cm.Value(); cm != nil {
			visit(cm)
		}
	}
}

// NewModuleEngine implements wasm.Engine.
func (e *engine) NewModuleEngine(m *wasm.Module, mi *wasm.ModuleInstance) (wasm.ModuleEngine, error) {
	me := &moduleEngine{gcEnabled: e.collectorEnabled(), closedModuleAddress: e.sharedFunctions.closedModuleAddress}

	// Note: imported functions are resolved in moduleEngine.ResolveImportedFunction.
	me.importedFunctions = make([]importedFunction, m.ImportFunctionCount)

	compiled, ok := e.getCompiledModuleFromMemory(m, false)
	if !ok {
		return nil, errors.New("source module must be compiled before instantiation")
	}
	if err := compiled.mapCode(); err != nil {
		return nil, err
	}
	me.parent = compiled
	me.module = mi
	me.listeners = compiled.listeners

	if m.IsHostModule {
		me.opaque = buildHostModuleOpaque(mi, compiled.listeners)
		me.opaquePtr = &me.opaque[0]
	} else {
		if size := compiled.offsets.TotalSize; size != 0 {
			opaque := newAlignedOpaque(size)
			me.opaque = opaque
			me.opaquePtr = &opaque[0]
			// Written now rather than with the rest of the context, in DoneInstantiation: a module that
			// fails to instantiate can still leave its functions in an imported table, and they read it.
			binary.LittleEndian.PutUint64(opaque[compiled.offsets.TierTable:], uint64(uintptr(unsafe.Pointer(&compiled.tierSlots()[0]))))
		}
	}
	return me, nil
}

func (e *engine) compileSharedFunctions() {
	unit := acquireCompileUnit()
	defer releaseCompileUnit(unit)
	machine, be := unit.machine, unit.be

	var sizes [15]int
	var trampolines []byte

	addTrampoline := func(i int, buf []byte) {
		trampolines = append(trampolines, buf...)
		align := 15 & -len(trampolines) // Align 16-bytes boundary.
		trampolines = append(trampolines, make([]byte, align)...)
		sizes[i] = len(buf) + align
	}

	be.Init()
	addTrampoline(0,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeGrowMemory, &ssa.Signature{
			// The page delta and result are i64 whatever the memory's index type;
			// see frontend's memoryGrowSig.
			Params:  []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI32 /* memory index */, ssa.TypeI64 /* pages */},
			Results: []ssa.Type{ssa.TypeI64},
		}, false))

	be.Init()
	addTrampoline(1,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeTableGrow, &ssa.Signature{
			Params:  []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI32 /* table index */, ssa.TypeI64 /* num */, ssa.TypeI64 /* ref */},
			Results: []ssa.Type{ssa.TypeI64},
		}, false))

	be.Init()
	addTrampoline(2, machine.CompileYieldTrampoline())

	be.Init()
	addTrampoline(3,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeRefFunc, &ssa.Signature{
			Params:  []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI32 /* function index */},
			Results: []ssa.Type{ssa.TypeI64}, // returns the function reference.
		}, false))

	be.Init()
	addTrampoline(4, machine.CompileStackGrowCallSequence())

	be.Init()
	addTrampoline(5,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeMemoryWait32, &ssa.Signature{
			// exec context, memory index, timeout, expected, addr
			Params: []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI64, ssa.TypeI32, ssa.TypeI64},
			// Returns the status.
			Results: []ssa.Type{ssa.TypeI32},
		}, false))

	be.Init()
	addTrampoline(6,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeMemoryWait64, &ssa.Signature{
			// exec context, memory index, timeout, expected, addr
			Params: []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64},
			// Returns the status.
			Results: []ssa.Type{ssa.TypeI32},
		}, false))

	be.Init()
	addTrampoline(7,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeMemoryNotify, &ssa.Signature{
			// exec context, memory index, count, addr
			Params: []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI32, ssa.TypeI64},
			// Returns the number notified.
			Results: []ssa.Type{ssa.TypeI32},
		}, false))

	be.Init()
	addTrampoline(8,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeThrowAlloc, &ssa.Signature{
			// exec context, tag index → exnref
			Params:  []ssa.Type{ssa.TypeI64, ssa.TypeI64},
			Results: []ssa.Type{ssa.TypeI64},
		}, false))

	be.Init()
	addTrampoline(9,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeThrow, &ssa.Signature{
			// exec context, exnref
			Params:  []ssa.Type{ssa.TypeI64, ssa.TypeI64},
			Results: []ssa.Type{},
		}, false))

	be.Init()
	addTrampoline(12, machine.CompileThrowTransferRegisterRestore())

	be.Init()
	addTrampoline(13,
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeGCCheck, &ssa.Signature{
			// exec context, then the mode and five operands of wasm.RunGC: see gcSig.
			Params: []ssa.Type{
				ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64,
			},
			Results: []ssa.Type{ssa.TypeI64},
		}, false))

	be.Init()
	addTrampoline(14,
		// Called in place of any function of a closed module, whatever its type: it reads only the exec and
		// module contexts every callee is passed, and never returns. See moduleEngine.Revoke.
		machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeCallClosedModule, &ssa.Signature{
			Params: []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI64 /* module context */},
		}, true))

	fns := &sharedFunctions{
		executable:          mmapExecutable(trampolines),
		listenerTrampolines: make(listenerTrampolines),
	}
	e.setFinalizer(fns, sharedFunctionsFinalizer)

	offset := 0
	fns.memoryGrowAddress = &fns.executable[offset]
	offset += sizes[0]
	fns.tableGrowAddress = &fns.executable[offset]
	offset += sizes[1]
	fns.checkModuleExitCodeAddress = &fns.executable[offset]
	offset += sizes[2]
	fns.refFuncAddress = &fns.executable[offset]
	offset += sizes[3]
	fns.stackGrowAddress = &fns.executable[offset]
	offset += sizes[4]
	fns.memoryWait32Address = &fns.executable[offset]
	offset += sizes[5]
	fns.memoryWait64Address = &fns.executable[offset]
	offset += sizes[6]
	fns.memoryNotifyAddress = &fns.executable[offset]
	offset += sizes[7]
	fns.throwAllocTrampolineAddress = &fns.executable[offset]
	offset += sizes[8]
	fns.throwTrampolineAddress = &fns.executable[offset]
	offset += sizes[9]
	fns.throwTransferRegisterRestoreAddress = &fns.executable[offset]
	offset += sizes[12]
	fns.gcCheckAddress = &fns.executable[offset]
	offset += sizes[13]
	fns.closedModuleAddress = &fns.executable[offset]

	if nativeapi.PerfMapEnabled {
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.memoryGrowAddress)), uint64(sizes[0]), "memory_grow_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.tableGrowAddress)), uint64(sizes[1]), "table_grow_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.checkModuleExitCodeAddress)), uint64(sizes[2]), "check_module_exit_code_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.refFuncAddress)), uint64(sizes[3]), "ref_func_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.stackGrowAddress)), uint64(sizes[4]), "stack_grow_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.memoryWait32Address)), uint64(sizes[5]), "memory_wait32_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.memoryWait64Address)), uint64(sizes[6]), "memory_wait64_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.memoryNotifyAddress)), uint64(sizes[7]), "memory_notify_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.throwAllocTrampolineAddress)), uint64(sizes[8]), "throw_alloc_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.throwTrampolineAddress)), uint64(sizes[9]), "throw_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.throwTransferRegisterRestoreAddress)), uint64(sizes[12]), "throw_transfer_register_restore")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.gcCheckAddress)), uint64(sizes[13]), "gc_check_trampoline")
		nativeapi.PerfMap.AddEntry(uintptr(unsafe.Pointer(fns.closedModuleAddress)), uint64(sizes[14]), "closed_module_trampoline")
	}

	e.sharedFunctions = fns
}

func sharedFunctionsFinalizer(sf *sharedFunctions) {
	if err := platform.MunmapCodeSegment(sf.executable); err != nil {
		panic(err)
	}
	for _, f := range sf.listenerTrampolines {
		if err := platform.MunmapCodeSegment(f.executable); err != nil {
			panic(err)
		}
	}

	sf.executable = nil
	sf.listenerTrampolines = nil
}

func executablesFinalizer(exec *executables) {
	for _, s := range exec.tierSegments {
		if err := platform.MunmapCodeSegment(s); err != nil {
			panic(err)
		}
	}
	exec.tierSegments = nil
	if exec.segment != nil {
		if err := platform.MunmapCodeSegment(exec.segment); err != nil {
			panic(err)
		}
		exec.segment, exec.executable, exec.entryPreambles, exec.entryPreamblesPtrs = nil, nil, nil, nil
		return
	}
	if len(exec.executable) > 0 {
		if err := platform.MunmapCodeSegment(exec.executable); err != nil {
			panic(err)
		}
	}
	exec.executable = nil

	if len(exec.entryPreambles) > 0 {
		if err := platform.MunmapCodeSegment(exec.entryPreambles); err != nil {
			panic(err)
		}
	}
	exec.entryPreambles = nil
	exec.entryPreamblesPtrs = nil
}

func mmapExecutable(src []byte) []byte {
	executable, err := platform.MmapCodeSegment(len(src))
	if err != nil {
		panic(err)
	}

	copy(executable, src)

	if err = platform.MprotectCodeSegment(executable); err != nil {
		panic(err)
	}
	return executable
}

// funcrefSlotsOf returns the dense funcref slot map for this module, building it on first use.
//
// The set is every local function an element segment initializes a table with, plus every exported
// one: between them they cover the indexes a funcref is taken of in bulk. Anything else -- a
// ref.func naming a function reachable only through a global -- falls back to the scan, which is
// correct and, being a handful, fast. Deliberately not the spec's full declared-function set:
// that is computed during validation, which a compilation-cache hit skips.
func (cm *compiledModule) funcrefSlotsOf() map[wasm.Index]uint32 {
	cm.funcrefSlotsOnce.Do(func() {
		src := cm.module
		imported := src.ImportFunctionCount
		slots := make(map[wasm.Index]uint32)
		add := func(idx wasm.Index) {
			if idx < imported {
				return // an imported function's reference is its opaque-context entry, not a slot
			}
			if _, dup := slots[idx]; !dup {
				slots[idx] = uint32(len(slots))
			}
		}
		for i := range src.ElementSection {
			// Init is not a list of plain indexes: it encodes ref.null and the global.get
			// and const-expr forms in the high bits, which FuncIndex filters out. Only a
			// plain index names a local function up front; the rest resolve at
			// instantiation and reach the fallback.
			seg := &src.ElementSection[i]
			for j := range seg.Init {
				if idx, ok := seg.FuncIndex(j); ok {
					add(idx)
				}
			}
		}
		for i := range src.ExportSection {
			if exp := &src.ExportSection[i]; exp.Type == wasm.ExternTypeFunc {
				add(exp.Index)
			}
		}
		if len(slots) > 0 {
			cm.funcrefSlots = slots
		}
	})
	return cm.funcrefSlots
}

func (cm *compiledModule) functionIndexOf(addr uintptr) wasm.Index {
	if f := cm.tierFuncOf(addr); f != nil {
		return f.index
	}
	addr -= uintptr(unsafe.Pointer(&cm.executable[0]))
	offset := cm.functionOffsets
	index := sort.Search(len(offset), func(i int) bool {
		return offset[i] > int(addr)
	})
	index--
	if index < 0 {
		panic("BUG")
	}
	return wasm.Index(index)
}

func (e *engine) getListenerTrampolineForType(functionType *wasm.FunctionType) (before, after *byte) {
	e.mux.Lock()
	defer e.mux.Unlock()

	trampoline, ok := e.sharedFunctions.listenerTrampolines[functionType]
	if !ok {
		unit := acquireCompileUnit()
		defer releaseCompileUnit(unit)
		machine, be := unit.machine, unit.be

		var executable []byte
		beforeSig, afterSig := frontend.SignatureForListener(functionType)

		be.Init()
		buf := machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeCallListenerBefore, beforeSig, false)
		executable = append(executable, buf...)

		align := 15 & -len(executable) // Align 16-bytes boundary.
		executable = append(executable, make([]byte, align)...)
		offset := len(executable)

		be.Init()
		buf = machine.CompileGoFunctionTrampoline(nativeapi.ExitCodeCallListenerAfter, afterSig, false)
		executable = append(executable, buf...)

		trampoline.executable = mmapExecutable(executable)
		trampoline.before = &trampoline.executable[0]
		trampoline.after = &trampoline.executable[offset]

		e.sharedFunctions.listenerTrampolines[functionType] = trampoline
	}
	return trampoline.before, trampoline.after
}

func (cm *compiledModule) getSourceOffset(pc uintptr) uint64 {
	offsets, wasmOffsets := cm.sourceMap.executableOffsets, cm.sourceMap.wasmBinaryOffsets
	if f := cm.tierFuncOf(pc); f != nil {
		offsets, wasmOffsets = f.sourceOffsets, f.wasmOffsets
	}
	if len(offsets) == 0 {
		return 0
	}

	index := sort.Search(len(offsets), func(i int) bool {
		return offsets[i] >= pc
	})

	index--
	if index < 0 {
		return 0
	}
	return wasmOffsets[index]
}

// compilePanicError turns a panic raised while compiling into an error naming
// the module, keeping the stack so a wazy bug is still debuggable from a report.
// A runtime error is re-raised: those signal a broken invariant in the compiler
// itself rather than a shape it declined to lower, and hiding one behind a
// returned error would turn a bug into a silently rejected module.
func compilePanicError(module *wasm.Module, recovered interface{}) error {
	if rte, ok := recovered.(runtime.Error); ok {
		panic(rte)
	}
	var name string
	if module.NameSection != nil {
		name = module.NameSection.ModuleName
	}
	return fmt.Errorf("wazy failed to compile module %q: %v\n%s", name, recovered, debug.Stack())
}
