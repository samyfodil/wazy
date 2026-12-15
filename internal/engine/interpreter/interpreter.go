package interpreter

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/expctxkeys"
	"github.com/samyfodil/wazy/internal/filecache"
	"github.com/samyfodil/wazy/internal/internalapi"
	"github.com/samyfodil/wazy/internal/moremath"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasmdebug"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// callStackCeiling is the maximum WebAssembly call frame stack height. This allows wazy to raise
// wasm.ErrCallStackOverflow instead of overflowing the Go runtime.
//
// The default value should suffice for most use cases. Those wishing to change this can via `go build -ldflags`.
var callStackCeiling = 2000

type compiledFunctionWithCount struct {
	funcs    []compiledFunction
	refCount int
}

// engine is an interpreter implementation of wasm.Engine
type engine struct {
	// requireCacheHit is set for a read-only compilation cache, which this
	// engine can never hit, see CompileModule.
	requireCacheHit   bool
	enabledFeatures   api.CoreFeatures
	compiledFunctions map[wasm.ModuleID]*compiledFunctionWithCount // guarded by mutex.
	mux               sync.Mutex
}

func NewEngine(_ context.Context, enabledFeatures api.CoreFeatures, fc filecache.Cache) wasm.Engine {
	return &engine{
		requireCacheHit:   filecache.ReadOnly(fc),
		enabledFeatures:   enabledFeatures,
		compiledFunctions: map[wasm.ModuleID]*compiledFunctionWithCount{},
	}
}

// Close implements the same method as documented on wasm.Engine.
func (e *engine) Close() (err error) {
	e.mux.Lock()
	defer e.mux.Unlock()
	clear(e.compiledFunctions)
	return
}

// CompiledModuleCount implements the same method as documented on wasm.Engine.
func (e *engine) CompiledModuleCount() uint32 {
	e.mux.Lock()
	defer e.mux.Unlock()
	return uint32(len(e.compiledFunctions))
}

// DeleteCompiledModule implements the same method as documented on wasm.Engine.
func (e *engine) DeleteCompiledModule(m *wasm.Module) {
	e.deleteCompiledFunctions(m)
}

func (e *engine) deleteCompiledFunctions(module *wasm.Module) {
	e.mux.Lock()
	defer e.mux.Unlock()
	cf, ok := e.compiledFunctions[module.ID]
	if !ok {
		return
	}
	cf.refCount--
	if cf.refCount > 0 {
		return
	}
	delete(e.compiledFunctions, module.ID)
}

func (e *engine) addCompiledFunctions(module *wasm.Module, fs []compiledFunction) {
	e.mux.Lock()
	defer e.mux.Unlock()
	if c, ok := e.compiledFunctions[module.ID]; ok {
		c.refCount++
		return
	}
	e.compiledFunctions[module.ID] = &compiledFunctionWithCount{funcs: fs, refCount: 1}
}

func (e *engine) getCompiledFunctions(module *wasm.Module, increaseRefCount bool) (fs []compiledFunction, ok bool) {
	e.mux.Lock()
	defer e.mux.Unlock()
	cf, ok := e.compiledFunctions[module.ID]
	if ok {
		fs = cf.funcs
		if increaseRefCount {
			cf.refCount++
		}
	}
	return
}

// moduleEngine implements wasm.ModuleEngine
type moduleEngine struct {
	// codes are the compiled functions in a module instances.
	// The index is module instance-scoped.
	functions []function

	// parentEngine holds *engine from which this module engine is created from.
	parentEngine *engine

	// module is the instance this engine runs.
	module *wasm.ModuleInstance
	// refs are what the funcrefs of the local functions point at, one per local function. See funcrefCell.
	refs []funcrefCell
}

// funcrefCell is what a funcref to a local function points at. It is apart from the function so that a
// closed module's references can outlive the module: Revoke sets revoked, after which a call through one
// traps, and Bury, once no frame of the module is left, drops fn and with it the module.
type funcrefCell struct {
	fn      *function
	typeID  wasm.FunctionTypeID
	revoked atomic.Bool
}

// cellFromUintptr resurrects the *funcrefCell a funcref is the address of, from a table or a ref.func.
func cellFromUintptr(ptr uintptr) *funcrefCell {
	// The double pointer keeps the race detector's checkptr from flagging the conversion; see
	// functionFromUintptr's history in wazero.
	wrapped := &ptr
	return *(**funcrefCell)(unsafe.Pointer(wrapped))
}

// callable returns the function c names for a call from m that expects type expected, trapping as
// call_indirect does if its type does not match, and if its module has closed.
func (c *funcrefCell) callable(m *wasm.ModuleInstance, expected wasm.FunctionTypeID) *function {
	if c.typeID != expected && !m.TypeIDIsSubtypeOf(c.typeID, expected) {
		panic(wasmruntime.ErrRuntimeIndirectCallTypeMismatch)
	}
	return c.callableAnyType()
}

// callableAnyType is callable for call_ref, whose operand validation has typed.
func (c *funcrefCell) callableAnyType() *function {
	if c.revoked.Load() {
		panic(wasmruntime.ErrRuntimeCallClosedModule)
	}
	return c.fn
}

// GetGlobalValue implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) GetGlobalValue(wasm.Index) (lo, hi uint64) {
	panic("BUG: GetGlobalValue should never be called on interpreter mode")
}

// SetGlobalValue implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) SetGlobalValue(idx wasm.Index, lo, hi uint64) {
	panic("BUG: SetGlobalValue should never be called on interpreter mode")
}

// OwnsGlobals implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) OwnsGlobals() bool { return false }

// MemoryGrown implements wasm.ModuleEngine.
func (e *moduleEngine) MemoryGrown(wasm.Index) {}

// Revoke implements wasm.ModuleEngine. Every funcref is to a cell of refs, made at instantiation, so revoking
// those covers the references made later too.
func (e *moduleEngine) Revoke() {
	for i := range e.refs {
		e.refs[i].revoked.Store(true)
	}
}

// Bury implements wasm.ModuleEngine. It cuts the cells loose from the functions, which keep the module
// alive; a reclaim calls it once no execution is running the module's code, and no call reads fn of a
// revoked cell.
func (e *moduleEngine) Bury() any {
	for i := range e.refs {
		e.refs[i].fn = nil
	}
	return e.refs
}

// CodeOwner implements wasm.ModuleEngine. A frame names its function, and that its module's engine.
func (e *moduleEngine) CodeOwner() any { return e }

// restorable is implemented by panic values that can restore callEngine state.
// Both *snapshot (snapshotter API) and *thrownException (exception handling)
// implement this interface.
type restorable interface {
	// canRestore unwinds ce.frames to callerFrameCount and checks whether a
	// handler exists at that depth. If no handler is found, the caller
	// re-panics and the next outer callWithUnwind unwinds further.
	canRestore(ce *callEngine, callerFrameCount int) bool
	// doRestore restores the callEngine state to the given stack frame depth.
	doRestore(ce *callEngine, callerFrameCount int)
}

// thrownException is the panic value for wasm exception propagation.
type thrownException struct {
	exception *wasm.Exception
	// Fields populated by canRestore for doRestore.
	clause *exceptionTableCatchClause
	values []uint64
}

func (t *thrownException) canRestore(ce *callEngine, callerFrameCount int) bool {
	ce.frames = ce.frames[:callerFrameCount]
	frame := &ce.frames[callerFrameCount-1]
	t.clause, t.values = searchExceptionTable(t.exception, frame)
	return t.clause != nil
}

func (t *thrownException) doRestore(ce *callEngine, callerFrameCount int) {
	frame := &ce.frames[callerFrameCount-1]
	ce.applyExceptionHandler(frame, t.clause, t.values)
	t.clause, t.values = nil, nil
}

// callEngine holds context per moduleEngine.Call, and shared across all the
// function calls originating from the same moduleEngine.Call execution.
//
// This implements api.Function.
type callEngine struct {
	internalapi.WazyOnlyType

	// slot records whether this callEngine is inside a top-level call, on its
	// own cache line rather than in a counter every caller shares, so
	// concurrent calls to one module do not serialize on it. Registered with
	// the module's memories in newCallEngine; see wasm.CallSlot.
	slot *wasm.CallSlot
	// ownSlot is the slot when the module registers this callEngine's own; see
	// wasm.ModuleInstance.CallSlotFor.
	ownSlot wasm.CallSlot

	// checks counts the units of loop and entry checks run since the last call to check. See checkEvery.
	checks uint32

	// stack contains the operands.
	// Note that all the values are represented as uint64.
	stack []uint64

	// frames are the function call stack.
	//
	// This is a value slice (not []*callFrame): pushFrame/popFrame append/
	// truncate by value so pushing a frame no longer heap-allocates. Any
	// *callFrame taken from this slice (e.g. via &ce.frames[i]) is only valid
	// until the next operation that can append to ce.frames, since that
	// append may grow and relocate the backing array.
	frames []callFrame

	// buffers is what stack and frames came from while a call holds pooled
	// ones, and releases counts the calls that gave them back, up to
	// buffersReleasesBeforeKeep; from then on a handle keeps its slices
	// between calls. See acquireBuffers.
	buffers  *callBuffers
	releases uint8

	// f is the initial function for this call engine.
	f *function

	// stackiterator for Listeners to walk frames and stack.
	stackIterator stackIterator

	// gcExec is this engine's registration with the store's collector, nil unless its calls register. It is
	// taken on the first such call and kept for the next.
	gcExec *wasm.GCExecution

	// inFlight is set while a call runs on this engine. Host code may re-enter
	// the same api.Function (the Component Model permits reentrance, and binds
	// each export to one handle). A nested call on this engine would grow the
	// stack a host function beneath it is still writing its results through,
	// so call runs it on a fresh engine instead.
	inFlight bool
}

// ScanGCRoots implements wasm.GCRoots. Every operand and local this call holds lives in one flat []uint64, so
// the whole of it is offered to the collector, which decides what looks like a reference. That is all of it up to
// its capacity: the results a finished call has popped into its caller's slice are still there while it waits
// out a collection to unregister.
func (ce *callEngine) ScanGCRoots(visit func(uint64)) bool {
	for _, v := range ce.stack[:cap(ce.stack)] {
		visit(v)
	}
	return true
}

// RequestPark implements wasm.GCRoots. The interpreter reads its pause flag at every parking point.
func (*callEngine) RequestPark() {}

// ScanCodeRoots implements wasm.CodeRoots: the module engine of every frame.
func (ce *callEngine) ScanCodeRoots(visit func(owner any)) {
	scanFrames(ce.frames, visit)
}

func scanFrames(frames []callFrame, visit func(owner any)) {
	for i := range frames {
		if f := frames[i].f; f != nil {
			visit(f.moduleInstance.Engine.CodeOwner())
		}
	}
}

// matchCatchClause checks whether a single catch clause matches the given exception.
// Returns whether it matched and the values to push onto the stack. The caller
// only copies them onto the operand stack (see applyExceptionHandler) and never
// retains or writes them, so a plain catch hands over exn.Values itself.
func matchCatchClause(exnRefOf func(*wasm.Exception) uint64, kind byte, clauseTag *wasm.TagInstance, exn *wasm.Exception) (matched bool, values []uint64) {
	switch kind {
	case wasm.CatchKindCatch:
		if exn.TagInstance == clauseTag {
			return true, exn.Values
		}
	case wasm.CatchKindCatchRef:
		if exn.TagInstance == clauseTag {
			// Sized exactly: clone-then-append would grow and copy a second time.
			values = make([]uint64, len(exn.Values)+1)
			copy(values, exn.Values)
			values[len(exn.Values)] = exnRefOf(exn)
			return true, values
		}
	case wasm.CatchKindCatchAll:
		return true, nil
	case wasm.CatchKindCatchAllRef:
		return true, []uint64{exnRefOf(exn)}
	}
	return false, nil
}

// searchExceptionTable searches the compiled function's static exception table
// for a handler matching the given exception at the current PC. Returns the
// matched clause and catch values, or nil if no handler matches. Searches
// backwards so inner try_tables (which have higher indices) are checked first.
// This function is pure — it does not modify callEngine state.
func searchExceptionTable(exn *wasm.Exception, frame *callFrame) (*exceptionTableCatchClause, []uint64) {
	table := frame.f.parent.exceptionTable
	if len(table) == 0 || tailCallAsCall(frame) {
		return nil, nil
	}
	pc := frame.pc
	for i := len(table) - 1; i >= 0; i-- {
		entry := &table[i]
		if pc < entry.startPC || pc >= entry.endPC {
			continue
		}
		for j := range entry.clauses {
			clause := &entry.clauses[j]
			var clauseTag *wasm.TagInstance
			if clause.kind == wasm.CatchKindCatch || clause.kind == wasm.CatchKindCatchRef {
				clauseTag = frame.f.moduleInstance.Tags[clause.tagIndex]
			}
			matched, values := matchCatchClause(frame.f.moduleInstance.ExceptionTable().Ref, clause.kind, clauseTag, exn)
			if matched {
				return clause, values
			}
		}
	}
	return nil, nil
}

// applyExceptionHandler applies a matched exception table clause to the callEngine state.
func (ce *callEngine) applyExceptionHandler(frame *callFrame, clause *exceptionTableCatchClause, values []uint64) {
	ce.stack = ce.stack[:frame.base-frame.f.funcType.ParamNumInUint64+clause.targetStackDepth]
	ce.stack = append(ce.stack, values...)
	frame.pc = clause.targetPC
}

// callWithUnwind calls the target function with support for stack unwinding
// (exception handling and snapshot restores). Returns true if the frame was
// unwound (caller should refresh frame/body and continue the loop).
// Returns false on normal return (caller should do pc++).
//
// unwindable is whether an unwind can land in the calling frame, i.e. whether that frame's
// function has an exception table or the snapshotter is active. It is passed in rather than
// re-derived here because it is a property of the frame, not of this call, so the caller can
// hold it in a register instead of walking ce.frames -> f -> parent -> exceptionTable and
// loading the snapshotter latch on every call (I9).
func (ce *callEngine) callWithUnwind(ctx context.Context, m *wasm.ModuleInstance, tf *function, unwindable bool) bool {
	// Short-circuit: skip defer/recover overhead when neither exception
	// handlers nor the snapshotter are active for the calling frame.
	if !unwindable {
		ce.callFunction(ctx, m, tf)
		return false
	}

	callerFrameCount := len(ce.frames)
	caught := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if exn, ok := r.(*wasm.Exception); ok { // thrown by a host function
					r = &thrownException{exception: exn}
				}
				if v, ok := r.(restorable); ok && v.canRestore(ce, callerFrameCount) {
					v.doRestore(ce, callerFrameCount)
					// A host function's panic skipped the LeaveGo after its call, leaving this execution
					// parked for collections while it runs on.
					ce.gcExec.LeaveGo()
					caught = true
					return
				}
				panic(r)
			}
		}()
		ce.callFunction(ctx, m, tf)
	}()
	return caught
}

func (e *moduleEngine) newCallEngine(compiled *function) *callEngine {
	ce := &callEngine{f: compiled}
	// Make this callEngine's in-flight slot visible to the memories it can run
	// against, so a close can tell whether it is mid-call. See wasm.CallSlot.
	ce.slot = compiled.moduleInstance.CallSlotFor(&ce.ownSlot)
	return ce
}

// callBuffers is a callEngine's operand stack and frames, pooled across handles.
type callBuffers struct {
	stack  []uint64
	frames []callFrame
}

var callBuffersPool = sync.Pool{New: func() any {
	return &callBuffers{stack: make([]uint64, 0, 64), frames: make([]callFrame, 0, 8)}
}}

const (
	// buffersReleasesBeforeKeep matches the native engine's stackReleasesBeforeKeep: a handle is often dropped
	// after a few calls, mod.ExportedFunction(name).Call(ctx) after one, and one that kept its slices would
	// leave them to the GC and the next handle to grow its own from nothing.
	buffersReleasesBeforeKeep = 64
	// maxPooledFrames bounds the frames a pooled buffer may hold, since giving one back clears all of it so the
	// pool pins no module's functions.
	maxPooledFrames = 64
)

// acquireBuffers gives a call that holds no slices pooled ones, which releaseBuffers gives back when the call
// returns.
func (ce *callEngine) acquireBuffers() {
	b := callBuffersPool.Get().(*callBuffers)
	ce.buffers, ce.stack, ce.frames = b, b.stack, b.frames
}

// releaseBuffers is the end of a call that acquireBuffers served: unless this handle has given its slices back
// often enough to keep them, they go back to the pool.
func (ce *callEngine) releaseBuffers() {
	if ce.releases == buffersReleasesBeforeKeep {
		ce.buffers = nil
		return
	}
	ce.releases++
	b := ce.buffers
	stack, frames := ce.stack, ce.frames
	ce.buffers, ce.stack, ce.frames = nil, nil, nil
	if cap(frames) > maxPooledFrames {
		return // the frames grew too far to clear cheaply
	}
	clear(frames[:cap(frames)])
	b.stack, b.frames = stack[:0], frames[:0]
	callBuffersPool.Put(b)
}

func (ce *callEngine) pushValue(v uint64) {
	ce.stack = append(ce.stack, v)
}

func (ce *callEngine) pushValues(v []uint64) {
	ce.stack = append(ce.stack, v...)
}

func (ce *callEngine) popValue() (v uint64) {
	// No need to check stack bound
	// as we can assume that all the operations
	// are valid thanks to validateFunction
	// at module validation phase
	// and interpreterir translation
	// before compilation.
	stackTopIndex := len(ce.stack) - 1
	v = ce.stack[stackTopIndex]
	ce.stack = ce.stack[:stackTopIndex]
	return
}

func (ce *callEngine) popValues(v []uint64) {
	stackTopIndex := len(ce.stack) - len(v)
	copy(v, ce.stack[stackTopIndex:])
	ce.stack = ce.stack[:stackTopIndex]
}

// peekValues peeks api.ValueType values from the stack and returns them.
func (ce *callEngine) peekValues(count int) []uint64 {
	if count == 0 {
		return nil
	}
	stackLen := len(ce.stack)
	return ce.stack[stackLen-count : stackLen]
}

// drop discards the values selected by an inclusiveRange packed with AsU64. raw below 1<<32 is the
// hot shape -- nothing to drop, or a plain truncation of the top raw values -- and needs no decode.
func (ce *callEngine) drop(raw uint64) {
	if raw>>32 == 0 {
		ce.stack = ce.stack[:uint64(len(ce.stack))-raw]
		return
	}
	start, end := int32(raw>>32), int32(uint32(raw))
	newStack := ce.stack[:int32(len(ce.stack))-1-end]
	newStack = append(newStack, ce.stack[int32(len(ce.stack))-start:]...)
	ce.stack = newStack
}

func (ce *callEngine) pushFrame(frame callFrame) {
	if callStackCeiling <= len(ce.frames) {
		panic(wasmruntime.ErrRuntimeStackOverflow)
	}
	ce.frames = append(ce.frames, frame)
}

func (ce *callEngine) popFrame() (frame callFrame) {
	// No need to check stack bound as we can assume that all the operations are valid thanks to validateFunction at
	// module validation phase and interpreterir translation before compilation.
	oneLess := len(ce.frames) - 1
	frame = ce.frames[oneLess]
	ce.frames = ce.frames[:oneLess]
	return
}

type callFrame struct {
	// pc is the program counter representing the current position in code.body.
	pc uint64
	// f is the compiled function used in this function frame.
	f *function
	// base index in the frame of this function, used to detect the count of
	// values on the stack.
	base int
}

// lazyModule is shared by the not-yet-lowered functions of one module compiled
// with api.WithInterpreterLazyLowering. It owns the IR compiler, which is not
// safe for concurrent use, so mux serialises lowering across goroutines.
type lazyModule struct {
	mux      sync.Mutex
	compiler *compiler
	engine   *engine
	// pending counts functions not lowered yet; the compiler is dropped when it
	// reaches zero so a fully warmed module retains no more than an eager one.
	pending int
}

// lazyFunction is the per-function lowering state. It rides in
// compiledFunction.hostFn so the eager path's layout and checks are those of a
// plain wasm function: no field, no flag.
type lazyFunction struct {
	module *lazyModule
	once   sync.Once
	// lowered is set, after the body is written, once lowering succeeds. Calls
	// test it inline, so a warmed function skips the out-of-line lower call;
	// the atomic store publishes the body to goroutines that load it.
	lowered   atomic.Bool
	err       error
	codeIndex int
}

type compiledFunction struct {
	source *wasm.Module
	body   []unionOperation
	// sideTable holds the variable-length uint64 payloads moved out of
	// unionOperation (I8): BrTable targets/ranges, V128Shuffle lanes, and
	// tail-call [dropDepth,label]. An op that needs one stores its index here in
	// U3. Kept parallel to body so body stays a dense 32-B/op array.
	sideTable           [][]uint64
	exceptionTable      []exceptionTableEntry
	listener            api.FunctionListener
	offsetsInWasmBinary []uint64
	// hostFn is the host function's Go function, or a *lazyFunction for a
	// function compiled with lazy lowering, whose body is lowered by lower on
	// the first call. Nil for an eagerly lowered wasm function, so that path's
	// call does one nil test, as it did before lazy lowering existed.
	hostFn interface{}
	// goModuleFn and goFn are hostFn settled into its one concrete shape at instantiation (H8),
	// so a host call dispatches on a nil check instead of a runtime.interfaceSwitch. Exactly one
	// is ever non-nil, and only for a host function.
	goModuleFn api.GoModuleFunction
	goFn       api.GoFunction
	// gcEnabled mirrors the engine's feature set, so a call knows whether to register itself with the
	// store's collector without reaching back through the module.
	gcEnabled bool
	index     wasm.Index
}

type function struct {
	funcType       *wasm.FunctionType
	moduleInstance *wasm.ModuleInstance
	typeID         wasm.FunctionTypeID
	parent         *compiledFunction
	// ref is the cell a funcref to this function points at, the defining module's even in an importer's copy.
	ref *funcrefCell
}

type snapshot struct {
	stack  []uint64
	frames []callFrame

	ret []uint64

	ce *callEngine
	// roots offers the frames to a reclaim for as long as the snapshot lives: restoring it runs them again.
	roots *wasm.CodeRootsHandle
}

// Snapshot implements the same method as documented on api.Snapshotter. It is taken in a host function, whose
// frame is the top one: restoring it returns from that host call.
func (ce *callEngine) Snapshot() api.Snapshot {
	s := &snapshot{
		stack:  slices.Clone(ce.stack),
		frames: slices.Clone(ce.frames),
		ce:     ce,
	}
	s.roots = &wasm.CodeRootsHandle{Scan: func(visit func(owner any)) { scanFrames(s.frames, visit) }}
	ce.f.moduleInstance.TrackCodeRoots(s.roots)
	return s
}

// Restore implements the same method as documented on api.Snapshot.
func (s *snapshot) Restore(ret []uint64) {
	s.ret = ret
	panic(s)
}

// canRestore reports whether this unwind has reached the Go call running the frame that called the host
// function the snapshot was taken in. The interpreter runs each frame in a Go call of its own, so a restore
// can only land in one still running: the same function, at the same depth, on the same stack base. Its
// position in that function is the snapshot's, which restoreLocked puts back.
func (s *snapshot) canRestore(ce *callEngine, callerFrameCount int) bool {
	n := len(s.frames) - 1
	if s.ce != ce || n < 1 || callerFrameCount != n {
		return false
	}
	if host := s.frames[n].f.parent; host.goModuleFn == nil && host.goFn == nil {
		return false // not taken in a host function: there is no call to return from
	}
	cur, at := ce.frames[n-1], s.frames[n-1]
	return cur.f == at.f && cur.base == at.base
}

func (s *snapshot) doRestore(_ *callEngine, _ int) {
	// The call may still count as parked, in the host function that restored: no scan may read the stack
	// and frames being swapped.
	s.ce.f.moduleInstance.ExcludeCollections(s.restoreLocked)
}

// restoreLocked puts back the snapshot's stack and frames as the host function's call would have left them
// had it returned ret. They are copies, so the snapshot can be restored again.
func (s *snapshot) restoreLocked() {
	ce := s.ce
	n := len(s.frames) - 1
	typ := s.frames[n].f.funcType
	params, results := typ.ParamNumInUint64, typ.ResultNumInUint64

	// The host function's parameters and results share the stack's top words, results first, and the
	// return drops whatever the parameters had over them. See callGoFuncWithStack.
	stack := slices.Clone(s.stack)
	copy(stack[len(stack)-max(params, results):], s.ret)
	if params > results {
		stack = stack[:len(stack)-(params-results)]
	}
	ce.stack = stack
	ce.frames = slices.Clone(s.frames[:n])

	// The caller goes on after the call: past it, or out of the frame for a tail call that ran as a plain one.
	frame := &ce.frames[n-1]
	switch op := &frame.f.parent.body[frame.pc]; op.Kind {
	case operationKindTailCallReturnCallIndirect, operationKindReturnCallRef:
		us := frame.f.parent.sideTable[op.U3]
		ce.drop(us[0])
		frame.pc = us[1]
	default:
		frame.pc++
	}
}

// Error implements the same method on error.
func (s *snapshot) Error() string {
	return "unhandled snapshot restore, this generally indicates restore was called from a different " +
		"exported function invocation than snapshot"
}

// stackIterator implements api.StackIterator.
type stackIterator struct {
	stack   []uint64
	frames  []callFrame
	started bool
	fn      *function
	pc      uint64
}

func (si *stackIterator) reset(stack []uint64, frames []callFrame, f *function) {
	si.fn = f
	si.pc = 0
	si.stack = stack
	si.frames = frames
	si.started = false
}

func (si *stackIterator) clear() {
	si.stack = nil
	si.frames = nil
	si.started = false
	si.fn = nil
}

// Next implements the same method as documented on api.StackIterator.
func (si *stackIterator) Next() bool {
	if !si.started {
		si.started = true
		return true
	}

	if len(si.frames) == 0 {
		return false
	}

	frame := si.frames[len(si.frames)-1]
	si.stack = si.stack[:frame.base]
	si.fn = frame.f
	si.pc = frame.pc
	si.frames = si.frames[:len(si.frames)-1]
	return true
}

// Function implements the same method as documented on
// api.StackIterator.
func (si *stackIterator) Function() api.InternalFunction {
	return internalFunction{si.fn}
}

// ProgramCounter implements the same method as documented on
// api.StackIterator.
func (si *stackIterator) ProgramCounter() api.ProgramCounter {
	return api.ProgramCounter(si.pc)
}

// internalFunction implements api.InternalFunction.
type internalFunction struct{ *function }

// Definition implements the same method as documented on
// api.InternalFunction.
func (f internalFunction) Definition() api.FunctionDefinition {
	return f.definition()
}

// SourceOffsetForPC implements the same method as documented on
// api.InternalFunction.
func (f internalFunction) SourceOffsetForPC(pc api.ProgramCounter) uint64 {
	offsetsMap := f.parent.offsetsInWasmBinary
	if uint64(pc) < uint64(len(offsetsMap)) {
		return offsetsMap[pc]
	}
	return 0
}

// interpreter mode doesn't maintain call frames in the stack, so pass the zero size to the IR.
const callFrameStackSize = 0

// HasCompiledModule implements the same method as documented on wasm.Engine.
//
// The interpreter engine only ever caches in memory (there is no file cache
// counterpart to native's), so this is just the same in-memory lookup
// CompileModule itself does on a cache hit, exposed so callers can make that
// check before CompileModule (see wasm.Engine.HasCompiledModule's docs on the
// reference-acquisition contract this establishes).
func (e *engine) HasCompiledModule(module *wasm.Module, _ []api.FunctionListener) (bool, error) {
	_, ok := e.getCompiledFunctions(module, true)
	return ok, nil
}

// CompileModule implements the same method as documented on wasm.Engine.
func (e *engine) CompileModule(ctx context.Context, module *wasm.Module, listeners []api.FunctionListener) error {
	// The interpreter has no persistent form to load, so a cache that only
	// serves hits can't serve one.
	if e.requireCacheHit && !module.IsHostModule {
		return filecache.ErrUnsupported
	}
	if _, ok := e.getCompiledFunctions(module, true); ok { // cache hit!
		return nil
	}

	funcs := make([]compiledFunction, len(module.FunctionSection))
	irCompiler, err := newCompiler(e.enabledFeatures, callFrameStackSize, module)
	if err != nil {
		return err
	}
	for _, lsn := range listeners {
		if lsn != nil {
			irCompiler.listened = true
			break
		}
	}
	var lazy *lazyModule
	if api.GetInterpreterLazyLowering(ctx) {
		lazy = &lazyModule{compiler: irCompiler, engine: e}
	}
	imported := module.ImportFunctionCount
	for i := range module.CodeSection {
		var lsn api.FunctionListener
		if i < len(listeners) {
			lsn = listeners[i]
		}

		compiled := &funcs[i]
		// If this is the host function, there's nothing to do as the runtime representation of
		// host function in interpreter is its Go function itself as opposed to Wasm functions,
		// which need to be compiled down to
		if codeSeg := &module.CodeSection[i]; codeSeg.GoFunc != nil {
			compiled.hostFn = codeSeg.GoFunc
			switch fn := codeSeg.GoFunc.(type) {
			case api.GoModuleFunction:
				compiled.goModuleFn = fn
			case api.GoFunction:
				compiled.goFn = fn
			}
		} else if lazy != nil {
			// The module was fully validated before reaching the engine, so
			// deferring lowering defers no validation error.
			compiled.hostFn = &lazyFunction{module: lazy, codeIndex: i}
			lazy.pending++
		} else {
			ir, err := irCompiler.Next()
			if err != nil {
				return err
			}
			err = e.lowerIR(ir, compiled)
			if err != nil {
				def := module.FunctionDefinition(uint32(i) + module.ImportFunctionCount)
				return fmt.Errorf("failed to lower func[%s] to interpreterir: %w", def.DebugName(), err)
			}
		}
		compiled.source = module
		compiled.gcEnabled = wasm.CollectorEnabled(e.enabledFeatures)
		compiled.listener = lsn
		compiled.index = imported + uint32(i)
	}
	e.addCompiledFunctions(module, funcs)
	return nil
}

// lower lowers a lazily compiled function body on its first call. It is safe to
// call from several goroutines at once: once makes one of them lower while the
// others wait, and the shared compiler is guarded by the module mutex. Lowering
// cannot fail on a validated module; if it ever does, the error is kept and
// raised on every call rather than running an empty body.
//
// Kept out of line so the caller's check stays a nil test and a flag load.
//
//go:noinline
func (c *compiledFunction) lower() {
	l := c.hostFn.(*lazyFunction)
	l.once.Do(func() {
		m := l.module
		m.mux.Lock()
		defer m.mux.Unlock()
		ir, err := m.compiler.CompileFunction(l.codeIndex)
		if err == nil {
			err = m.engine.lowerIR(ir, c)
		}
		if err != nil {
			def := c.source.FunctionDefinition(c.index)
			l.err = fmt.Errorf("failed to lower func[%s] to interpreterir: %w", def.DebugName(), err)
		}
		if m.pending--; m.pending == 0 {
			m.compiler = nil
		}
		if l.err == nil {
			l.lowered.Store(true)
		}
	})
	if l.err != nil {
		panic(l.err)
	}
}

// NewModuleEngine implements the same method as documented on wasm.Engine.
func (e *engine) NewModuleEngine(module *wasm.Module, instance *wasm.ModuleInstance) (wasm.ModuleEngine, error) {
	me := &moduleEngine{
		parentEngine: e,
		module:       instance,
		functions:    make([]function, len(module.FunctionSection)+int(module.ImportFunctionCount)),
	}

	codes, ok := e.getCompiledFunctions(module, false)
	if !ok {
		return nil, errors.New("source module must be compiled before instantiation")
	}

	me.refs = make([]funcrefCell, len(codes))
	for i := range codes {
		c := &codes[i]
		offset := i + int(module.ImportFunctionCount)
		typeIndex := module.FunctionSection[i]
		typeID := instance.TypeIDs[typeIndex]
		me.functions[offset] = function{
			moduleInstance: instance,
			typeID:         typeID,
			funcType:       &module.TypeSection[typeIndex],
			parent:         c,
			ref:            &me.refs[i],
		}
		me.refs[i].fn = &me.functions[offset]
		me.refs[i].typeID = typeID
	}
	return me, nil
}

// lowerIR lowers the interpreterir operations to engine friendly struct.
func (e *engine) lowerIR(ir *compilationResult, ret *compiledFunction) error {
	// Copy the body from the result.
	ret.body = slices.Clone(ir.Operations)
	// Clone the side table's outer slice (ir.SideTable is reused/reset per
	// function in Next()); the inner []uint64 entries are freshly made per
	// function so sharing their backing is safe, matching how ret.body shares
	// operand backing with ir.Operations. Label resolution below mutates these
	// entries in place.
	ret.sideTable = slices.Clone(ir.SideTable)
	// Also copy the offsets if necessary.
	if offsets := ir.IROperationSourceOffsetsInWasmBinary; len(offsets) > 0 {
		ret.offsetsInWasmBinary = slices.Clone(offsets)
	}

	labelAddressResolutions := [labelKindNum][]uint64{}

	// First, we iterate all labels, and resolve the address.
	for i := range ret.body {
		op := &ret.body[i]
		switch op.Kind {
		case operationKindLabel:
			label := label(op.U1)
			address := uint64(i)

			kind, fid := label.Kind(), label.FrameID()
			frameToAddresses := labelAddressResolutions[label.Kind()]
			// Expand the slice if necessary.
			if diff := fid - len(frameToAddresses) + 1; diff > 0 {
				frameToAddresses = append(frameToAddresses, make([]uint64, diff)...)
			}
			frameToAddresses[fid] = address
			labelAddressResolutions[kind] = frameToAddresses
		}
	}

	// Then resolve the label as the index to the body.
	for i := range ret.body {
		op := &ret.body[i]
		switch op.Kind {
		case operationKindBr:
			e.setLabelAddress(&op.U1, label(op.U1), labelAddressResolutions)
		case operationKindBrIf:
			e.setLabelAddress(&op.U1, label(op.U1), labelAddressResolutions)
			e.setLabelAddress(&op.U2, label(op.U2), labelAddressResolutions)
		case operationKindBrTable:
			us := ret.sideTable[op.U3]
			for j := 0; j < len(us); j += 2 {
				target := us[j]
				e.setLabelAddress(&us[j], label(target), labelAddressResolutions)
			}
		case operationKindTailCallReturnCallIndirect:
			us := ret.sideTable[op.U3]
			e.setLabelAddress(&us[1], label(us[1]), labelAddressResolutions)
		case operationKindBrOnNull:
			e.setLabelAddress(&op.U1, label(op.U1), labelAddressResolutions)
			e.setLabelAddress(&op.U2, label(op.U2), labelAddressResolutions)
		case operationKindBrOnNonNull:
			e.setLabelAddress(&op.U1, label(op.U1), labelAddressResolutions)
			e.setLabelAddress(&op.U2, label(op.U2), labelAddressResolutions)
		case operationKindReturnCallRef:
			us := ret.sideTable[op.U3]
			e.setLabelAddress(&us[1], label(us[1]), labelAddressResolutions)
		}
	}

	// Specialize generic ALU/compare/load/store ops into monomorphic Kinds, and
	// precompute the global-is-V128 flag, so the hot dispatch loop in
	// callNativeFunc never re-branches on B1/g.Type after already switching on
	// Kind (I6/I11 of the interpreter tier-2 optimizations). This runs once per
	// compiled function, not per execution, so the extra pass over the body is
	// not performance sensitive.
	//
	// Contract: this pass is the ONLY place the generic Add/Sub/Mul/Eq/Ne/Lt/Gt/
	// Le/Ge/Div/Rem/Load/Load8/Load16/Load32/Store Kinds are turned into their
	// specialized variants, and CompileModule always runs it, so those generic
	// Kinds never reach the dispatch switch. Their generic cases were therefore
	// deleted from callNativeFunc; callNativeFuncRare panics defensively if one
	// is ever dispatched (which would mean a body skipped this pass). Every
	// (B1[,B2]) combination the compiler can emit MUST be handled below: an
	// unhandled combination would leave the op generic and trip that panic. The
	// switch bodies of the specialized cases are kept bit-identical to the old
	// generic inner-switch branches they replaced.
	for i := range ret.body {
		op := &ret.body[i]
		switch op.Kind {
		case operationKindGlobalGet, operationKindGlobalSet:
			// Precompute whether this global is a V128 so dispatch can branch on
			// op.B3 instead of dereferencing g.Type on every access.
			op.B3 = ir.Globals[op.U1].ValType == wasm.ValueTypeV128
		case operationKindAdd:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindAddI32
			case unsignedTypeI64:
				op.Kind = operationKindAddI64
			case unsignedTypeF32:
				op.Kind = operationKindAddF32
			case unsignedTypeF64:
				op.Kind = operationKindAddF64
			}
		case operationKindSub:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindSubI32
			case unsignedTypeI64:
				op.Kind = operationKindSubI64
			case unsignedTypeF32:
				op.Kind = operationKindSubF32
			case unsignedTypeF64:
				op.Kind = operationKindSubF64
			}
		case operationKindMul:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindMulI32
			case unsignedTypeI64:
				op.Kind = operationKindMulI64
			case unsignedTypeF32:
				op.Kind = operationKindMulF32
			case unsignedTypeF64:
				op.Kind = operationKindMulF64
			}
		case operationKindEq:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindEqI32
			case unsignedTypeI64:
				op.Kind = operationKindEqI64
			case unsignedTypeF32:
				op.Kind = operationKindEqF32
			case unsignedTypeF64:
				op.Kind = operationKindEqF64
			}
		case operationKindNe:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindNeI32
			case unsignedTypeI64:
				op.Kind = operationKindNeI64
			case unsignedTypeF32:
				op.Kind = operationKindNeF32
			case unsignedTypeF64:
				op.Kind = operationKindNeF64
			}
		case operationKindLt:
			switch signedType(op.B1) {
			case signedTypeInt32:
				op.Kind = operationKindLtS32
			case signedTypeUint32:
				op.Kind = operationKindLtU32
			case signedTypeInt64:
				op.Kind = operationKindLtS64
			case signedTypeUint64:
				op.Kind = operationKindLtU64
			case signedTypeFloat32:
				op.Kind = operationKindLtF32
			case signedTypeFloat64:
				op.Kind = operationKindLtF64
			}
		case operationKindGt:
			switch signedType(op.B1) {
			case signedTypeInt32:
				op.Kind = operationKindGtS32
			case signedTypeUint32:
				op.Kind = operationKindGtU32
			case signedTypeInt64:
				op.Kind = operationKindGtS64
			case signedTypeUint64:
				op.Kind = operationKindGtU64
			case signedTypeFloat32:
				op.Kind = operationKindGtF32
			case signedTypeFloat64:
				op.Kind = operationKindGtF64
			}
		case operationKindLe:
			switch signedType(op.B1) {
			case signedTypeInt32:
				op.Kind = operationKindLeS32
			case signedTypeUint32:
				op.Kind = operationKindLeU32
			case signedTypeInt64:
				op.Kind = operationKindLeS64
			case signedTypeUint64:
				op.Kind = operationKindLeU64
			case signedTypeFloat32:
				op.Kind = operationKindLeF32
			case signedTypeFloat64:
				op.Kind = operationKindLeF64
			}
		case operationKindGe:
			switch signedType(op.B1) {
			case signedTypeInt32:
				op.Kind = operationKindGeS32
			case signedTypeUint32:
				op.Kind = operationKindGeU32
			case signedTypeInt64:
				op.Kind = operationKindGeS64
			case signedTypeUint64:
				op.Kind = operationKindGeU64
			case signedTypeFloat32:
				op.Kind = operationKindGeF32
			case signedTypeFloat64:
				op.Kind = operationKindGeF64
			}
		case operationKindDiv:
			switch signedType(op.B1) {
			case signedTypeInt32:
				op.Kind = operationKindDivS32
			case signedTypeUint32:
				op.Kind = operationKindDivU32
			case signedTypeInt64:
				op.Kind = operationKindDivS64
			case signedTypeUint64:
				op.Kind = operationKindDivU64
			case signedTypeFloat32:
				op.Kind = operationKindDivF32
			case signedTypeFloat64:
				op.Kind = operationKindDivF64
			}
		case operationKindRem:
			switch signedInt(op.B1) {
			case signedInt32:
				op.Kind = operationKindRemS32
			case signedInt64:
				op.Kind = operationKindRemS64
			case signedUint32:
				op.Kind = operationKindRemU32
			case signedUint64:
				op.Kind = operationKindRemU64
			}
		case operationKindLoad:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindLoadI32
			case unsignedTypeI64:
				op.Kind = operationKindLoadI64
			case unsignedTypeF32:
				op.Kind = operationKindLoadF32
			case unsignedTypeF64:
				op.Kind = operationKindLoadF64
			}
		case operationKindLoad8:
			switch signedInt(op.B1) {
			case signedInt32:
				op.Kind = operationKindLoad8S32
			case signedInt64:
				op.Kind = operationKindLoad8S64
			case signedUint32:
				op.Kind = operationKindLoad8U32
			case signedUint64:
				op.Kind = operationKindLoad8U64
			}
		case operationKindLoad16:
			switch signedInt(op.B1) {
			case signedInt32:
				op.Kind = operationKindLoad16S32
			case signedInt64:
				op.Kind = operationKindLoad16S64
			case signedUint32:
				op.Kind = operationKindLoad16U32
			case signedUint64:
				op.Kind = operationKindLoad16U64
			}
		case operationKindLoad32:
			if op.B1 == 1 { // Signed.
				op.Kind = operationKindLoad32S
			} else {
				op.Kind = operationKindLoad32U
			}
		case operationKindStore:
			switch unsignedType(op.B1) {
			case unsignedTypeI32:
				op.Kind = operationKindStoreI32
			case unsignedTypeI64:
				op.Kind = operationKindStoreI64
			case unsignedTypeF32:
				op.Kind = operationKindStoreF32
			case unsignedTypeF64:
				op.Kind = operationKindStoreF64
			}
		}
	}

	// Resolve exception table entries (translate labels to PC).
	if len(ir.PendingExceptionTable) > 0 {
		ret.exceptionTable = make([]exceptionTableEntry, len(ir.PendingExceptionTable))
		for i, pe := range ir.PendingExceptionTable {
			contLabel := newLabel(labelKindContinuation, pe.continuationFrameID)
			var endPC uint64
			e.setLabelAddress(&endPC, contLabel, labelAddressResolutions)

			clauses := make([]exceptionTableCatchClause, len(pe.clauses))
			for j, clause := range pe.clauses {
				var targetPC uint64
				e.setLabelAddress(&targetPC, clause.targetLabel, labelAddressResolutions)
				clauses[j] = exceptionTableCatchClause{
					kind:             clause.kind,
					tagIndex:         clause.tagIndex,
					targetPC:         targetPC,
					targetStackDepth: clause.targetStackDepth,
				}
			}

			ret.exceptionTable[i] = exceptionTableEntry{
				startPC: uint64(pe.startOpIndex),
				endPC:   endPC,
				clauses: clauses,
			}
		}
	}

	compactBody(ret)
	fuseChecks(ret)

	return nil
}

// fuseChecks turns a br or br_if into a loop into one that runs the loop's
// check itself and lands past it, which spares each iteration a dispatch. The
// check stays at the header for the way into the loop, and for the branches
// left alone. It runs after compactBody, which leaves a branch to a loop
// pointing at the check rather than at the label before it.
func fuseChecks(ret *compiledFunction) {
	body := ret.body
	toCheck := func(target uint64) bool {
		return target < uint64(len(body)) && body[target].Kind == operationKindBuiltinFunctionCheckExitCode
	}
	for i := range body {
		op := &body[i]
		switch {
		case op.Kind == operationKindBr && toCheck(op.U1):
			op.Kind, op.U1 = operationKindBrCheck, op.U1+1
		case op.Kind == operationKindBrIf && toCheck(op.U1):
			op.Kind, op.U1 = operationKindBrIfCheck, op.U1+1
		}
	}
}

// compactBody deletes the operations that dispatch to nothing and rewrites every
// body index into the compacted space (F8). Two kinds go:
//
//   - labels, the branch anchors the compiler leaves behind. Execution treats one
//     as a bare pc++, but reaching it still costs a whole dispatch iteration, and
//     they are 5-15% of the operations a loop or a recursive call executes.
//   - a br whose target is the next surviving operation, i.e. one that jumps
//     where control was already going. These appear once the labels between the
//     br and its target are gone (4% of fib_rec's dispatches).
//
// A deleted operation's address maps to the next surviving one -- exactly where
// control reached from it anyway -- so the mapping is order preserving and every
// [startPC, endPC) range keeps the operations it contained. A br to a return
// target keeps math.MaxUint64 and is never deleted: it ends the function rather
// than falling through.
//
// This must run last: it consumes the body indices the passes above resolved.
func compactBody(ret *compiledFunction) {
	// remap serves both passes. Backwards it holds, for each index, the OLD index
	// of the first operation at or after it that survives -- so i survives exactly
	// when remap[i] == i -- and going backwards means everything after i is
	// already settled when i is judged, collapsing a br->br->label chain in one
	// pass with no fixpoint. The forward pass then overwrites each slot in place
	// with i's NEW index, which for a deleted i is the next survivor's. The extra
	// slot maps a target of len(body) to the new end; both are past the loop
	// guard, which ends the function either way.
	remap := make([]uint64, len(ret.body)+1)
	remap[len(ret.body)] = uint64(len(ret.body))
	for i := len(ret.body) - 1; i >= 0; i-- {
		op := &ret.body[i]
		if op.Kind == operationKindLabel ||
			(op.Kind == operationKindBr && op.U1 > uint64(i) && op.U1 != math.MaxUint64 &&
				remap[op.U1] == remap[i+1]) {
			remap[i] = remap[i+1]
		} else {
			remap[i] = uint64(i)
		}
	}

	body := ret.body[:0]
	offsets := ret.offsetsInWasmBinary[:0]
	haveOffsets := len(ret.offsetsInWasmBinary) != 0
	for i := range ret.body {
		survives := remap[i] == uint64(i)
		remap[i] = uint64(len(body))
		if !survives {
			continue
		}
		// Compacting in place is safe: len(body) <= i always, so this only ever
		// overwrites a slot already read.
		body = append(body, ret.body[i])
		if haveOffsets {
			offsets = append(offsets, ret.offsetsInWasmBinary[i])
		}
	}
	remap[len(ret.body)] = uint64(len(body))
	if len(body) == len(ret.body) {
		return // nothing died; nothing to rewrite
	}
	ret.body = body
	if haveOffsets {
		ret.offsetsInWasmBinary = offsets
	}

	// setLabelAddress leaves math.MaxUint64 for a return target, which is not a
	// body index and must survive untouched.
	retarget := func(p *uint64) {
		if *p != math.MaxUint64 {
			*p = remap[*p]
		}
	}
	for i := range ret.body {
		op := &ret.body[i]
		switch op.Kind {
		case operationKindBr:
			retarget(&op.U1)
		case operationKindBrIf, operationKindBrOnNull, operationKindBrOnNonNull:
			retarget(&op.U1)
			retarget(&op.U2)
		case operationKindBrTable:
			us := ret.sideTable[op.U3]
			for j := 0; j < len(us); j += 2 { // odd entries are drop ranges
				retarget(&us[j])
			}
		case operationKindTailCallReturnCallIndirect, operationKindReturnCallRef:
			retarget(&ret.sideTable[op.U3][1])
		}
	}
	for i := range ret.exceptionTable {
		entry := &ret.exceptionTable[i]
		retarget(&entry.startPC)
		retarget(&entry.endPC)
		for j := range entry.clauses {
			retarget(&entry.clauses[j].targetPC)
		}
	}
}

func (e *engine) setLabelAddress(op *uint64, label label, labelAddressResolutions [labelKindNum][]uint64) {
	if label.IsReturnTarget() {
		// Jmp to the end of the possible binary.
		*op = math.MaxUint64
	} else {
		*op = labelAddressResolutions[label.Kind()][label.FrameID()]
	}
}

// ResolveImportedFunction implements wasm.ModuleEngine.
func (e *moduleEngine) ResolveImportedFunction(index, descFunc, indexInImportedModule wasm.Index, importedModuleEngine wasm.ModuleEngine) {
	imported := importedModuleEngine.(*moduleEngine)
	e.functions[index] = imported.functions[indexInImportedModule]
}

// ResolveImportedMemory implements wasm.ModuleEngine.
func (e *moduleEngine) ResolveImportedMemory(index, indexInImportedModule wasm.Index, importedModuleEngine wasm.ModuleEngine) {
}

// DoneInstantiation implements wasm.ModuleEngine.
func (e *moduleEngine) DoneInstantiation() {}

// TypeIDOfReference implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) TypeIDOfReference(ref wasm.Reference) wasm.FunctionTypeID {
	return cellFromUintptr(uintptr(ref)).typeID
}

// FunctionInstanceReference implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) FunctionInstanceReference(funcIndex wasm.Index) wasm.Reference {
	// An imported function's entry is a copy of the defining module's, cell included: one function has one
	// funcref however many modules import it, so a host handed two can tell they are the same.
	return wasm.Reference(uintptr(unsafe.Pointer(e.functions[funcIndex].ref)))
}

// NewFunction implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) NewFunction(index wasm.Index) (ce api.Function) {
	// Note: The input parameters are pre-validated, so a compiled function is only absent on close. Updates to
	// code on close aren't locked, neither is this read.
	compiled := &e.functions[index]
	return e.newCallEngine(compiled)
}

// LookupFunction implements the same method as documented on wasm.ModuleEngine.
func (e *moduleEngine) LookupFunction(t *wasm.TableInstance, typeId wasm.FunctionTypeID, tableOffset wasm.Index) (*wasm.ModuleInstance, wasm.Index) {
	if tableOffset >= uint32(len(t.References)) {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}
	rawPtr := t.References[tableOffset]
	if rawPtr == 0 {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}

	tf := cellFromUintptr(uintptr(rawPtr)).callable(e.module, typeId)
	return tf.moduleInstance, tf.parent.index
}

// FunctionReference implements wasm.FunctionReferencer.
func (ce *callEngine) FunctionReference() (*wasm.ModuleInstance, wasm.Reference) {
	return ce.f.moduleInstance, wasm.Reference(uintptr(unsafe.Pointer(ce.f.ref)))
}

// Definition implements the same method as documented on api.Function.
func (ce *callEngine) Definition() api.FunctionDefinition {
	return ce.f.definition()
}

func (f *function) definition() api.FunctionDefinition {
	compiled := f.parent
	return compiled.source.FunctionDefinition(compiled.index)
}

// Call implements the same method as documented on api.Function.
func (ce *callEngine) Call(ctx context.Context, params ...uint64) (results []uint64, err error) {
	ft := ce.f.funcType
	if n := ft.ParamNumInUint64; n != len(params) {
		return nil, fmt.Errorf("expected %d params, but passed %d", n, len(params))
	}
	if ce.inFlight {
		return ce.reentrant(ctx, params, nil)
	}
	return ce.call(ctx, params, nil)
}

// CallWithStack implements the same method as documented on api.Function.
func (ce *callEngine) CallWithStack(ctx context.Context, stack []uint64) error {
	params, results, err := wasm.SplitCallStack(ce.f.funcType, stack)
	if err != nil {
		return err
	}
	if ce.inFlight {
		_, err = ce.reentrant(ctx, params, results)
	} else {
		_, err = ce.call(ctx, params, results)
	}
	return err
}

// reentrant runs a call on a fresh engine, ce having one in flight already.
// Call and CallWithStack test inFlight themselves rather than call: one more
// return there pushes its defers off Go's open-coded path onto the defer stack.
func (ce *callEngine) reentrant(ctx context.Context, params, results []uint64) ([]uint64, error) {
	nested := &callEngine{f: ce.f}
	nested.slot = ce.f.moduleInstance.CallSlotFor(&nested.ownSlot)
	return nested.call(ctx, params, results)
}

// checkEvery is how many units of checks run between two that call check. A loop's check is one unit, and
// so is a function's entry check unless the code it bounds is longer than a loop body: see entryCheckUnits.
const checkEvery = 1024

// check is what a loop or entry check does once checkEvery units of them ran:
// end the call if the module closed or the call's context is done. The
// interpreter is Go code, so the scheduler preempts it without help, and
// nothing between the checks needs to look at the context; see
// wasm.FailCanceled for how it ends the call.
func (ce *callEngine) check(ctx context.Context, m *wasm.ModuleInstance) {
	ce.checks = 0
	// A module compiled without the GC proposal has no parking points of its own, so a reclaim waiting for a
	// call of a Tracked one is answered here.
	if ce.gcExec.PauseRequested() {
		ce.gcExec.Safepoint()
	}
	if err := m.FailIfClosed(); err != nil {
		panic(err)
	}
	if done := ctx.Done(); done != nil {
		select {
		case <-done:
			wasm.FailCanceled(ctx)
		default:
		}
	}
}

// bulkCheckMin is the size, in bytes or table entries, from which a bulk
// operation checks every time rather than once in checkEvery, as a back edge does: one
// that large can take as long as the iterations between two of a loop's checks,
// and a loop around it, which counts it as one, would otherwise run that much
// longer before it stopped. A smaller one still counts toward the next check, since
// validation counts it as a few bytes of code and a call tree could make many.
const bulkCheckMin = 1 << 16

func (ce *callEngine) checkBulk(ctx context.Context, m *wasm.ModuleInstance, size uint64) {
	if ce.checks++; size >= bulkCheckMin || ce.checks >= checkEvery {
		ce.check(ctx, m)
	}
}

func (ce *callEngine) call(ctx context.Context, params, results []uint64) (_ []uint64, err error) {
	m := ce.f.moduleInstance

	if expctxkeys.SnapshotterEnabled.Load() && ctx.Value(expctxkeys.EnableSnapshotterKey{}) != nil {
		ctx = context.WithValue(ctx, expctxkeys.SnapshotterKey{}, ce)
	}

	// A handle with no slices of its own takes pooled ones for this call. A call that finds some is either one
	// whose handle keeps them, or a host function's re-entry into the handle's own call, which must not give
	// them back from under the outer one.
	if cap(ce.stack) == 0 {
		ce.acquireBuffers()
		defer ce.releaseBuffers() // Registered first, so it runs after recoverOnCall is done with the slices.
	}

	// Before registering, so a collection under way when this call joins sees the parameters.
	ce.pushValues(params)
	if ce.f.parent.gcEnabled || m.Tracked {
		if ce.gcExec == nil {
			ce.gcExec = m.NewGCExecution()
		}
		ce.gcExec.Prepare(ce, nil)
		defer ce.gcExec.Unregister()
	}

	ce.inFlight = true
	defer func() {
		ce.inFlight = false
		// If the module closed during the call, and the call didn't err for another reason, set an ExitError.
		if err == nil {
			err = m.FailIfClosed()
		}
		// TODO: ^^ Will not fail if the function was imported from a closed module.

		if v := recover(); v != nil {
			// A call through a reference to a closed module's function that its own module's close
			// stopped ends with the exit error, as the compiler's does.
			if v == wasmruntime.ErrRuntimeCallClosedModule {
				if closed := m.FailIfClosed(); closed != nil {
					v = closed
				}
			}
			err = ce.recoverOnCall(ctx, m, v)
		}
	}()

	// This loop indexes mem.Buffer directly and never checks whether the
	// module was closed, so a concurrent close must not recycle the buffer
	// until we are done with it. See MemoryInstance.callers.
	ce.slot.Enter()
	// Right after the slot's store, so the two share the fence a collection's handshake needs.
	if ce.gcExec != nil {
		ce.gcExec.Activate()
	}
	defer m.ExitCall(ce.slot)

	// Refuse a call that arrives after the module closed. Enter above is a
	// sequentially consistent store and this is the paired load, against a
	// close that sets Closed and then scans the slots -- so either the close
	// sees this call in flight and defers releasing the memory, or this call
	// sees the close and does not run. Without it, a handle taken before the
	// close still executes, against a buffer already back in the pool.
	if m.Closed.Load() != 0 {
		return nil, m.FailIfClosed()
	}

	ce.callFunction(ctx, m, ce.f)

	// This returns a safe copy of the results, instead of a slice view. If we
	// returned a re-slice, the caller could accidentally or purposefully
	// corrupt the stack of subsequent calls.
	ft := ce.f.funcType
	if results == nil && ft.ResultNumInUint64 > 0 {
		results = make([]uint64, ft.ResultNumInUint64)
	}
	ce.popValues(results)
	return results, nil
}

// functionListenerInvocation captures arguments needed to perform function
// listener invocations when unwinding the call stack.
type functionListenerInvocation struct {
	api.FunctionListener
	def api.FunctionDefinition
}

// recoverOnCall takes the recovered value `recoverOnCall`, and wraps it
// with the call frame stack traces. Also, reset the state of callEngine
// so that it can be used for the subsequent calls.
func (ce *callEngine) recoverOnCall(ctx context.Context, m *wasm.ModuleInstance, v interface{}) (err error) {
	if s, ok := v.(*snapshot); ok {
		// A snapshot that wasn't handled was created by a different call engine possibly from a nested wasm invocation,
		// let it propagate up to be handled by the caller.
		panic(s)
	}

	// An exception that reached the top level uncaught is the call's error.
	if t, ok := v.(*thrownException); ok {
		v = t.exception
	}
	if exn, ok := v.(*wasm.Exception); ok {
		m.ExceptionTable().Escape(exn)
	}

	builder := wasmdebug.NewErrorBuilder()
	frameCount := len(ce.frames)
	functionListeners := make([]functionListenerInvocation, 0, 16)

	if frameCount > wasmdebug.MaxFrames {
		frameCount = wasmdebug.MaxFrames
	}
	for i := 0; i < frameCount; i++ {
		frame := ce.popFrame()
		f := frame.f
		def := f.definition()
		var sources []string
		if parent := frame.f.parent; parent.body != nil && len(parent.offsetsInWasmBinary) > 0 {
			sources = parent.source.DWARFLines.Line(parent.offsetsInWasmBinary[frame.pc])
		}
		builder.AddFrame(def.DebugName(), def.ParamTypes(), def.ResultTypes(), sources)
		if f.parent.listener != nil {
			functionListeners = append(functionListeners, functionListenerInvocation{
				FunctionListener: f.parent.listener,
				def:              def,
			})
		}
	}

	err = builder.FromRecovered(v)
	for i := range functionListeners {
		functionListeners[i].Abort(ctx, m, functionListeners[i].def, err)
	}

	// Allows the reuse of CallEngine.
	ce.stack, ce.frames = ce.stack[:0], ce.frames[:0]
	return
}

func (ce *callEngine) callFunction(ctx context.Context, m *wasm.ModuleInstance, f *function) {
	if fn := f.parent.hostFn; fn != nil {
		l, lazy := fn.(*lazyFunction)
		if !lazy {
			ce.callGoFuncWithStack(ctx, m, f)
			return
		}
		if !l.lowered.Load() {
			f.parent.lower()
		}
	}
	if lsn := f.parent.listener; lsn != nil {
		ce.callNativeFuncWithListener(ctx, m, f, lsn)
	} else {
		ce.callNativeFunc(ctx, m, f)
	}
}

func (ce *callEngine) callGoFunc(ctx context.Context, m *wasm.ModuleInstance, f *function, stack []uint64) {
	typ := f.funcType
	lsn := f.parent.listener
	if lsn != nil {
		params := stack[:typ.ParamNumInUint64]
		ce.stackIterator.reset(ce.stack, ce.frames, f)
		lsn.Before(ctx, m, f.definition(), params, &ce.stackIterator)
		ce.stackIterator.clear()
	}
	ce.pushFrame(callFrame{f: f, base: len(ce.stack)})

	// A host function can block for as long as it likes, and its wasm stack does not move while it does, so
	// this call is a parking point too. Without it a collection would wait on an execution that is never
	// going to reach a loop header.
	ce.gcExec.EnterGo()
	if fn := f.parent.goModuleFn; fn != nil {
		fn.Call(ctx, m, stack)
	} else if fn := f.parent.goFn; fn != nil {
		fn.Call(ctx, stack)
	}
	ce.gcExec.LeaveGo()

	ce.popFrame()
	if lsn != nil {
		// TODO: This doesn't get the error due to use of panic to propagate them.
		results := stack[:typ.ResultNumInUint64]
		lsn.After(ctx, m, f.definition(), results)
	}
}

// memoryAt returns moduleInst.Memories[idx]. idx 0 is special-cased to return the
// already-resident mem0 pointer, avoiding a slice bounds check and load for
// the overwhelmingly common case of a module with at most one memory. The
// Memories slice header is reached through moduleInst rather than passed in so
// that loading it stays inside the multi-memory branch (I14).
func memoryAt(moduleInst *wasm.ModuleInstance, mem0 *wasm.MemoryInstance, idx uint64) *wasm.MemoryInstance {
	if idx == 0 {
		return mem0
	}
	return moduleInst.Memories[idx]
}

func (ce *callEngine) callNativeFunc(ctx context.Context, m *wasm.ModuleInstance, f *function) {
	moduleInst := f.moduleInstance
	me := moduleInst.Engine.(*moduleEngine)
	// mem0 lets memoryAt skip the slice bounds check and load for memory index
	// 0, the overwhelmingly common case (a module with at most one memory).
	var mem0 *wasm.MemoryInstance
	if memories := moduleInst.Memories; len(memories) > 0 {
		mem0 = memories[0]
	}
	// I14: everything else the module owns -- Memories, Globals, Tables, TypeIDs, DataInstances,
	// ElementInstances -- is reached through moduleInst rather than hoisted into a local. As
	// locals their slice headers stayed live across the whole 240-arm switch, so the loop head
	// re-materialised six of them per instruction executed; behind one pointer the ptr/len loads
	// happen only in the arms that actually index them.
	ce.pushFrame(callFrame{f: f, base: len(ce.stack)})
	// Take frame's address only after the push: ce.frames is a value slice, so
	// pushing can grow and relocate its backing array. Any nested call below
	// (Call/CallIndirect/CallRef/ReturnCallRef/tail-call-to-other-module) can
	// itself push frames, so frame is re-taken from ce.frames after each one.
	frame := &ce.frames[len(ce.frames)-1]
	body := frame.f.parent.body
	// I3: pc is a local (register) mirror of frame.pc so the hot dispatch loop
	// reads/advances a value instead of touching heap memory every instruction.
	// The loop guard indexes directly against len(body) (rather than a separate
	// bodyLen variable) so the compiler proves body[pc] is in bounds and drops
	// the per-instruction bounds check: a separate length variable would be an
	// independent phi across the loop back-edge that the prover can't tie back to
	// len(body).
	//
	// Sync policy: pc is authoritative between operations; frame.pc is only
	// guaranteed current immediately after a sync. We store pc back to frame.pc
	// ("frame.pc = pc") before any operation that can be observed via frame.pc:
	// (1) ops that trap/panic (unreachable, memory load/store, div/rem, trunc
	// float->int, ref.as_non_null, and the rare-op group) so a fault reports the
	// faulting instruction's pc exactly as before; (2) calls into wasm (so a
	// snapshot clone, an exception-table search in an unwinding callee, and a
	// stack trace all see this frame's pc); (3) throw/throw_ref (searchExceptionTable
	// reads frame.pc). We reload pc from frame.pc after anything that changes it
	// (exception handler application, tail-call resetPc, snapshot restore). The
	// common ALU / comparison / const / local / global-get / branch path never
	// touches frame.pc.
	pc := frame.pc
	// A function's entry check is its first operation. Running it here spares
	// each call a dispatch; a tail call back to the start still dispatches it.
	if len(body) != 0 && body[0].Kind == operationKindBuiltinFunctionCheckExitCode {
		if ce.checks += uint32(body[0].U1); ce.checks >= checkEvery {
			ce.check(ctx, m) // frame.pc is already 0
		}
		pc = 1
	}
	// I9: whether an unwind can land in this frame is a property of the function the frame is
	// running, so it is computed here instead of on every call. snapshotEnabled cannot go from
	// false to true while this frame runs: a ctx already carrying EnableSnapshotterKey means the
	// latch was set before the call began, and ctx does not change under us. unwindable is
	// refreshed wherever a tail call swaps frame.f.
	snapshotEnabled := expctxkeys.SnapshotterEnabled.Load() && ctx.Value(expctxkeys.EnableSnapshotterKey{}) != nil
	unwindable := snapshotEnabled || len(f.parent.exceptionTable) != 0
	// I12: a func literal, not ce.popValue, deliberately. The inliner caps a callee
	// inlined into a "big" function at cost 20 and the method costs 23, so every one
	// of the ~190 pops below was a real CALL. inlineCostOK doubles that cap for a
	// callee with a ClosureParent, which admits this copy; it is only ever called
	// directly, so it neither escapes nor allocates. Keep it in step with popValue.
	popValue := func() (v uint64) {
		i := len(ce.stack) - 1
		v = ce.stack[i]
		ce.stack = ce.stack[:i]
		return
	}
	for pc < uint64(len(body)) {
		op := &body[pc]
		// TODO: add description of each operation/case
		// on, for example, how many args are used,
		// how the stack is modified, etc.
		switch op.Kind {
		case operationKindLabel:
			// Labels are branch anchors left in the body by the compiler; they
			// are pure no-ops at runtime (pc lands on them by fall-through or as
			// a branch target -- e.g. a loop header, every iteration). Handle
			// them inline as a single pc++ instead of letting them fall to the
			// default arm, which dispatches a full non-inlined callNativeFuncRare
			// call that then matches no case and returns (I5).
			pc++
		case operationKindBuiltinFunctionCheckExitCode:
			if ce.checks += uint32(op.U1); ce.checks >= checkEvery {
				frame.pc = pc // sync: check may panic
				ce.check(ctx, m)
			}
			pc++
		case operationKindUnreachable:
			frame.pc = pc // sync: trap
			panic(wasmruntime.ErrRuntimeUnreachable)
		case operationKindBr:
			pc = op.U1
		case operationKindBrIf:
			if popValue() > 0 {
				// A branch whose target needs no stack adjustment packs to 0 (see
				// inclusiveRange.AsU64), which is the common case for a loop back-edge.
				// drop costs 65 against the inliner's cap for this function, so testing
				// here is what keeps that case from paying for a CALL. Same below.
				if op.U3 != 0 {
					ce.drop(op.U3)
				}
				pc = op.U1
			} else {
				pc = op.U2
			}
		case operationKindBrCheck:
			if ce.checks++; ce.checks >= checkEvery {
				frame.pc = op.U1 - 1 // sync: check may panic, as the loop's own would
				ce.check(ctx, m)
			}
			pc = op.U1
		case operationKindBrIfCheck:
			if popValue() > 0 {
				if op.U3 != 0 {
					ce.drop(op.U3)
				}
				if ce.checks++; ce.checks >= checkEvery {
					frame.pc = op.U1 - 1 // sync: check may panic, as the loop's own would
					ce.check(ctx, m)
				}
				pc = op.U1
			} else {
				pc = op.U2
			}
		case operationKindBrTable:
			us := frame.f.parent.sideTable[op.U3]
			v := popValue()
			defaultAt := uint64(len(us))/2 - 1
			if v > defaultAt {
				v = defaultAt
			}
			v *= 2
			if d := us[v+1]; d != 0 {
				ce.drop(d)
			}
			pc = us[v]
		case operationKindCall:
			frame.pc = pc // sync: callee may snapshot/throw/trap; traces read this frame's pc
			frameUnwound := ce.callWithUnwind(ctx, f.moduleInstance, &me.functions[op.U1], unwindable)
			// Re-take frame regardless of frameUnwound: the callee (or
			// anything it called) may have grown ce.frames and relocated its
			// backing array, staling any pointer taken before the call.
			frame = &ce.frames[len(ce.frames)-1]
			if frameUnwound {
				pc = frame.pc // reload: handler set frame.pc to the catch target
				body = frame.f.parent.body
				continue
			}
			pc++
		case operationKindCallIndirect:
			frame.pc = pc // sync: functionForOffset/callee may trap/throw/snapshot
			offset := popValue()
			table := moduleInst.Tables[op.U2]
			tf := ce.functionForOffset(table, offset, moduleInst.TypeIDs[op.U1])

			frameUnwound := ce.callWithUnwind(ctx, f.moduleInstance, tf, unwindable)
			frame = &ce.frames[len(ce.frames)-1]
			if frameUnwound {
				pc = frame.pc // reload: handler set frame.pc to the catch target
				body = frame.f.parent.body
				continue
			}
			pc++
		case operationKindDrop:
			ce.drop(op.U1)
			pc++
		// local.get and local.set. The V128 halves are separate Kinds (I13) because whether the
		// target is a vector is settled when the operation is built, and these two arms are the
		// hottest in the switch: a per-instruction test of op.B3 was pure loss for scalar locals.
		case operationKindPick:
			ce.pushValue(ce.stack[len(ce.stack)-1-int(op.U1)])
			pc++
		case operationKindPickV128:
			index := len(ce.stack) - 1 - int(op.U1)
			ce.pushValue(ce.stack[index])
			ce.pushValue(ce.stack[index+1])
			pc++
		case operationKindSet:
			index := len(ce.stack) - 1 - int(op.U1)
			ce.stack[index] = popValue()
			pc++
		case operationKindSetV128:
			lowIndex := len(ce.stack) - 1 - int(op.U1)
			hi, lo := popValue(), popValue()
			ce.stack[lowIndex], ce.stack[lowIndex+1] = lo, hi
			pc++
		case operationKindGlobalGet:
			g := moduleInst.Globals[op.U1]
			ce.pushValue(g.Val)
			if op.B3 { // V128; precomputed at lowering time (I11) to avoid deref'ing g.Type here.
				ce.pushValue(g.ValHi)
			}
			pc++
		case operationKindGlobalSet:
			g := moduleInst.Globals[op.U1]
			if op.B3 { // V128; precomputed at lowering time (I11) to avoid deref'ing g.Type here.
				g.ValHi = popValue()
			}
			g.Val = popValue()
			pc++
		// I10: these Load*/Store* cases inline the bounds check instead of going through
		// popMemoryOffset+MemoryInstance.ReadXxx/WriteXxx: popMemoryOffset's own
		// "offset > math.MaxUint32" check is subsumed by the single "ea+N >
		// len(Buffer)" check below, because len(mem.Buffer) can never
		// exceed 1<<32 (MemoryLimitPages * MemoryPageSize) and N >= 1, so any ea
		// >= 1<<32 already fails ea+N > len(Buffer). ea itself cannot overflow
		// uint64: op.U2 (the static offset immediate) and the truncated dynamic
		// base are both <= math.MaxUint32, so their sum is <= ~2^33.
		//
		// Both bounds hold because these Kinds only ever address a memory with
		// an i32 index type: WithMemoryLimitPages caps such a memory at 65536
		// pages, and the memarg offset of an instruction naming one is validated
		// to fit in 32 bits. A memory with an i64 index type breaks both, which
		// is why its loads and stores go to operationKindLoadMem64 and
		// operationKindStoreMem64 instead, where the arithmetic is carry-checked.
		case operationKindLoadI32, operationKindLoadF32:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+4 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(binary.LittleEndian.Uint32(mem.Buffer[ea:])))
			pc++
		case operationKindLoadI64, operationKindLoadF64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+8 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(binary.LittleEndian.Uint64(mem.Buffer[ea:]))
			pc++
		case operationKindLoad8S32:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+1 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(uint32(int8(mem.Buffer[ea]))))
			pc++
		case operationKindLoad8S64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+1 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(int8(mem.Buffer[ea])))
			pc++
		case operationKindLoad8U32, operationKindLoad8U64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+1 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(mem.Buffer[ea]))
			pc++
		case operationKindLoad16S32:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+2 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(uint32(int16(binary.LittleEndian.Uint16(mem.Buffer[ea:])))))
			pc++
		case operationKindLoad16S64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+2 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(int16(binary.LittleEndian.Uint16(mem.Buffer[ea:]))))
			pc++
		case operationKindLoad16U32, operationKindLoad16U64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+2 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(binary.LittleEndian.Uint16(mem.Buffer[ea:])))
			pc++
		case operationKindLoad32S:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+4 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(int32(binary.LittleEndian.Uint32(mem.Buffer[ea:]))))
			pc++
		case operationKindLoad32U:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+4 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(binary.LittleEndian.Uint32(mem.Buffer[ea:])))
			pc++
		case operationKindStoreI32, operationKindStoreF32:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := popValue()
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+4 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			binary.LittleEndian.PutUint32(mem.Buffer[ea:], uint32(val))
			pc++
		case operationKindStoreI64, operationKindStoreF64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := popValue()
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+8 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			binary.LittleEndian.PutUint64(mem.Buffer[ea:], val)
			pc++
		case operationKindStore8:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := byte(popValue())
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+1 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			mem.Buffer[ea] = val
			pc++
		case operationKindStore16:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := uint16(popValue())
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+2 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			binary.LittleEndian.PutUint16(mem.Buffer[ea:], val)
			pc++
		case operationKindStore32:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := uint32(popValue())
			ea := op.U2 + uint64(uint32(popValue()))
			if ea+4 > uint64(len(mem.Buffer)) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			binary.LittleEndian.PutUint32(mem.Buffer[ea:], val)
			pc++
		case operationKindLoadMem64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			ea := mem64EffectiveAddr(mem, op.U2, popValue(), uint64(op.B2))
			b := mem.Buffer[ea:]
			switch memLoadShape(op.B1) {
			case memLoadShape32:
				ce.pushValue(uint64(binary.LittleEndian.Uint32(b)))
			case memLoadShape64:
				ce.pushValue(binary.LittleEndian.Uint64(b))
			case memLoadShape8S32:
				ce.pushValue(uint64(uint32(int8(b[0]))))
			case memLoadShape8S64:
				ce.pushValue(uint64(int8(b[0])))
			case memLoadShape8U:
				ce.pushValue(uint64(b[0]))
			case memLoadShape16S32:
				ce.pushValue(uint64(uint32(int16(binary.LittleEndian.Uint16(b)))))
			case memLoadShape16S64:
				ce.pushValue(uint64(int16(binary.LittleEndian.Uint16(b))))
			case memLoadShape16U:
				ce.pushValue(uint64(binary.LittleEndian.Uint16(b)))
			case memLoadShape32S:
				ce.pushValue(uint64(int32(binary.LittleEndian.Uint32(b))))
			case memLoadShape32U:
				ce.pushValue(uint64(binary.LittleEndian.Uint32(b)))
			}
			pc++
		case operationKindStoreMem64:
			frame.pc = pc // sync: OOB trap
			mem := memoryAt(moduleInst, mem0, op.U3)
			val := popValue()
			ea := mem64EffectiveAddr(mem, op.U2, popValue(), uint64(op.B2))
			switch op.B2 {
			case 1:
				mem.Buffer[ea] = byte(val)
			case 2:
				binary.LittleEndian.PutUint16(mem.Buffer[ea:], uint16(val))
			case 4:
				binary.LittleEndian.PutUint32(mem.Buffer[ea:], uint32(val))
			case 8:
				binary.LittleEndian.PutUint64(mem.Buffer[ea:], val)
			}
			pc++
		case operationKindMemorySize:
			// Pages64 rather than Pages: a 64-bit memory can hold more than the
			// 65536 pages a uint32 page count tops out at, and for an i32 memory
			// the two agree.
			ce.pushValue(moduleInst.Memories[op.U1].Pages64())
			pc++
		case operationKindMemoryGrow:
			mem := moduleInst.Memories[op.U1]
			n := popValue()
			if !mem.IsMemory64 {
				n = uint64(uint32(n))
			}
			if res, ok := mem.Grow64(n); !ok {
				if mem.IsMemory64 {
					ce.pushValue(^uint64(0)) // = -1 in signed 64-bit integer.
				} else {
					ce.pushValue(uint64(0xffffffff)) // = -1 in signed 32-bit integer.
				}
			} else {
				ce.pushValue(res)
			}
			pc++
		case operationKindConstI32, operationKindConstI64,
			operationKindConstF32, operationKindConstF64:
			ce.pushValue(op.U1)
			pc++
		case operationKindEqI32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) == uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindEqI64:
			v2, v1 := popValue(), popValue()
			if v1 == v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindEqF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v2)) == math.Float32frombits(uint32(v1)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindEqF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v2) == math.Float64frombits(v1) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindNeI32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) != uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindNeI64:
			v2, v1 := popValue(), popValue()
			if v1 != v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindNeF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v2)) != math.Float32frombits(uint32(v1)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindNeF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v2) != math.Float64frombits(v1) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindEqz:
			v := popValue()
			if unsignedInt(op.B1) == unsignedInt32 {
				v = uint64(uint32(v))
			}
			if v == 0 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtS32:
			v2, v1 := popValue(), popValue()
			if int32(v1) < int32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtU32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) < uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtS64:
			v2, v1 := popValue(), popValue()
			if int64(v1) < int64(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtU64:
			v2, v1 := popValue(), popValue()
			if v1 < v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v1)) < math.Float32frombits(uint32(v2)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLtF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v1) < math.Float64frombits(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtS32:
			v2, v1 := popValue(), popValue()
			if int32(v1) > int32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtU32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) > uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtS64:
			v2, v1 := popValue(), popValue()
			if int64(v1) > int64(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtU64:
			v2, v1 := popValue(), popValue()
			if v1 > v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v1)) > math.Float32frombits(uint32(v2)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGtF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v1) > math.Float64frombits(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeS32:
			v2, v1 := popValue(), popValue()
			if int32(v1) <= int32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeU32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) <= uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeS64:
			v2, v1 := popValue(), popValue()
			if int64(v1) <= int64(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeU64:
			v2, v1 := popValue(), popValue()
			if v1 <= v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v1)) <= math.Float32frombits(uint32(v2)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindLeF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v1) <= math.Float64frombits(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeS32:
			v2, v1 := popValue(), popValue()
			if int32(v1) >= int32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeU32:
			v2, v1 := popValue(), popValue()
			if uint32(v1) >= uint32(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeS64:
			v2, v1 := popValue(), popValue()
			if int64(v1) >= int64(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeU64:
			v2, v1 := popValue(), popValue()
			if v1 >= v2 {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeF32:
			v2, v1 := popValue(), popValue()
			if math.Float32frombits(uint32(v1)) >= math.Float32frombits(uint32(v2)) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindGeF64:
			v2, v1 := popValue(), popValue()
			if math.Float64frombits(v1) >= math.Float64frombits(v2) {
				ce.pushValue(1)
			} else {
				ce.pushValue(0)
			}
			pc++
		case operationKindAddI32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(uint64(uint32(v1) + uint32(v2)))
			pc++
		case operationKindAddI64:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(v1 + v2)
			pc++
		case operationKindAddF32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(addFloat32bits(uint32(v1), uint32(v2)))
			pc++
		case operationKindAddF64:
			v2 := popValue()
			v1 := popValue()
			v := math.Float64frombits(v1) + math.Float64frombits(v2)
			ce.pushValue(math.Float64bits(v))
			pc++
		case operationKindSubI32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(uint64(uint32(v1) - uint32(v2)))
			pc++
		case operationKindSubI64:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(v1 - v2)
			pc++
		case operationKindSubF32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(subFloat32bits(uint32(v1), uint32(v2)))
			pc++
		case operationKindSubF64:
			v2 := popValue()
			v1 := popValue()
			v := math.Float64frombits(v1) - math.Float64frombits(v2)
			ce.pushValue(math.Float64bits(v))
			pc++
		case operationKindMulI32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(uint64(uint32(v1) * uint32(v2)))
			pc++
		case operationKindMulI64:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(v1 * v2)
			pc++
		case operationKindMulF32:
			v2 := popValue()
			v1 := popValue()
			ce.pushValue(mulFloat32bits(uint32(v1), uint32(v2)))
			pc++
		case operationKindMulF64:
			v2 := popValue()
			v1 := popValue()
			v := math.Float64frombits(v2) * math.Float64frombits(v1)
			ce.pushValue(math.Float64bits(v))
			pc++
		case operationKindClz:
			v := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(bits.LeadingZeros32(uint32(v))))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(bits.LeadingZeros64(v)))
			}
			pc++
		case operationKindCtz:
			v := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(bits.TrailingZeros32(uint32(v))))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(bits.TrailingZeros64(v)))
			}
			pc++
		case operationKindPopcnt:
			v := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(bits.OnesCount32(uint32(v))))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(bits.OnesCount64(v)))
			}
			pc++
		case operationKindDivS32:
			frame.pc = pc // sync: divide-by-zero / overflow trap
			v2, v1 := popValue(), popValue()
			d := int32(v2)
			n := int32(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			if n == math.MinInt32 && d == -1 {
				panic(wasmruntime.ErrRuntimeIntegerOverflow)
			}
			ce.pushValue(uint64(uint32(n / d)))
			pc++
		case operationKindDivU32:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := uint32(v2)
			n := uint32(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(uint64(n / d))
			pc++
		case operationKindDivS64:
			frame.pc = pc // sync: divide-by-zero / overflow trap
			v2, v1 := popValue(), popValue()
			d := int64(v2)
			n := int64(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			if n == math.MinInt64 && d == -1 {
				panic(wasmruntime.ErrRuntimeIntegerOverflow)
			}
			ce.pushValue(uint64(n / d))
			pc++
		case operationKindDivU64:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := v2
			n := v1
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(n / d)
			pc++
		case operationKindDivF32:
			// Float division never traps (IEEE 754: div-by-zero yields Inf/NaN), so
			// unlike the integer variants above this doesn't need a frame.pc sync.
			v2, v1 := popValue(), popValue()
			ce.pushValue(divFloat32bits(uint32(v1), uint32(v2)))
			pc++
		case operationKindDivF64:
			// Float division never traps; see operationKindDivF32.
			v2, v1 := popValue(), popValue()
			ce.pushValue(math.Float64bits(math.Float64frombits(v1) / math.Float64frombits(v2)))
			pc++
		case operationKindRemS32:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := int32(v2)
			n := int32(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(uint64(uint32(n % d)))
			pc++
		case operationKindRemU32:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := uint32(v2)
			n := uint32(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(uint64(n % d))
			pc++
		case operationKindRemS64:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := int64(v2)
			n := int64(v1)
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(uint64(n % d))
			pc++
		case operationKindRemU64:
			frame.pc = pc // sync: divide-by-zero trap
			v2, v1 := popValue(), popValue()
			d := v2
			n := v1
			if d == 0 {
				panic(wasmruntime.ErrRuntimeIntegerDivideByZero)
			}
			ce.pushValue(n % d)
			pc++
		case operationKindAnd:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(uint32(v2) & uint32(v1)))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(v2 & v1))
			}
			pc++
		case operationKindOr:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(uint32(v2) | uint32(v1)))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(v2 | v1))
			}
			pc++
		case operationKindXor:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(uint32(v2) ^ uint32(v1)))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(v2 ^ v1))
			}
			pc++
		case operationKindShl:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(uint32(v1) << (uint32(v2) % 32)))
			} else {
				// unsignedInt64
				ce.pushValue(v1 << (v2 % 64))
			}
			pc++
		case operationKindShr:
			v2 := popValue()
			v1 := popValue()
			switch signedInt(op.B1) {
			case signedInt32:
				ce.pushValue(uint64(uint32(int32(v1) >> (uint32(v2) % 32))))
			case signedInt64:
				ce.pushValue(uint64(int64(v1) >> (v2 % 64)))
			case signedUint32:
				ce.pushValue(uint64(uint32(v1) >> (uint32(v2) % 32)))
			case signedUint64:
				ce.pushValue(v1 >> (v2 % 64))
			}
			pc++
		case operationKindRotl:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(bits.RotateLeft32(uint32(v1), int(v2))))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(bits.RotateLeft64(v1, int(v2))))
			}
			pc++
		case operationKindRotr:
			v2 := popValue()
			v1 := popValue()
			if op.B1 == 0 {
				// unsignedInt32
				ce.pushValue(uint64(bits.RotateLeft32(uint32(v1), -int(v2))))
			} else {
				// unsignedInt64
				ce.pushValue(uint64(bits.RotateLeft64(v1, -int(v2))))
			}
			pc++
		case operationKindAbs:
			if op.B1 == 0 {
				// float32
				const mask uint32 = 1 << 31
				ce.pushValue(uint64(uint32(popValue()) &^ mask))
			} else {
				// float64
				const mask uint64 = 1 << 63
				ce.pushValue(popValue() &^ mask)
			}
			pc++
		case operationKindNeg:
			if op.B1 == 0 {
				// float32
				v := -math.Float32frombits(uint32(popValue()))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := -math.Float64frombits(popValue())
				ce.pushValue(math.Float64bits(v))
			}
			pc++
		case operationKindCeil:
			if op.B1 == 0 {
				// float32
				v := moremath.WasmCompatCeilF32(math.Float32frombits(uint32(popValue())))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := moremath.WasmCompatCeilF64(math.Float64frombits(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
			pc++
		case operationKindFloor:
			if op.B1 == 0 {
				// float32
				v := moremath.WasmCompatFloorF32(math.Float32frombits(uint32(popValue())))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := moremath.WasmCompatFloorF64(math.Float64frombits(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
			pc++
		case operationKindTrunc:
			if op.B1 == 0 {
				// float32
				v := moremath.WasmCompatTruncF32(math.Float32frombits(uint32(popValue())))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := moremath.WasmCompatTruncF64(math.Float64frombits(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
			pc++
		case operationKindNearest:
			if op.B1 == 0 {
				// float32
				f := math.Float32frombits(uint32(popValue()))
				ce.pushValue(uint64(math.Float32bits(moremath.WasmCompatNearestF32(f))))
			} else {
				// float64
				f := math.Float64frombits(popValue())
				ce.pushValue(math.Float64bits(moremath.WasmCompatNearestF64(f)))
			}
			pc++
		case operationKindSqrt:
			if op.B1 == 0 {
				// float32
				v := math.Sqrt(float64(math.Float32frombits(uint32(popValue()))))
				ce.pushValue(uint64(math.Float32bits(float32(v))))
			} else {
				// float64
				v := math.Sqrt(math.Float64frombits(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
			pc++
		case operationKindMin:
			if op.B1 == 0 {
				// float32
				ce.pushValue(wasmCompatMin32bits(uint32(popValue()), uint32(popValue())))
			} else {
				v2 := math.Float64frombits(popValue())
				v1 := math.Float64frombits(popValue())
				ce.pushValue(math.Float64bits(moremath.WasmCompatMin64(v1, v2)))
			}
			pc++
		case operationKindMax:
			if op.B1 == 0 {
				ce.pushValue(wasmCompatMax32bits(uint32(popValue()), uint32(popValue())))
			} else {
				// float64
				v2 := math.Float64frombits(popValue())
				v1 := math.Float64frombits(popValue())
				ce.pushValue(math.Float64bits(moremath.WasmCompatMax64(v1, v2)))
			}
			pc++
		case operationKindCopysign:
			if op.B1 == 0 {
				// float32
				v2 := uint32(popValue())
				v1 := uint32(popValue())
				const signbit = 1 << 31
				ce.pushValue(uint64(v1&^signbit | v2&signbit))
			} else {
				// float64
				v2 := popValue()
				v1 := popValue()
				const signbit = 1 << 63
				ce.pushValue(v1&^signbit | v2&signbit)
			}
			pc++
		case operationKindThrow:
			frame.pc = pc // sync: searchExceptionTable reads frame.pc; unwinding trace too
			tagIndex := uint32(op.U1)
			tag := moduleInst.Tags[tagIndex]
			paramCount := tag.ValueCount()
			params := make([]uint64, paramCount)
			for i := paramCount - 1; i >= 0; i-- {
				params[i] = popValue()
			}
			exn := &wasm.Exception{TagInstance: tag, Values: params}
			if clause, values := searchExceptionTable(exn, frame); clause != nil {
				ce.applyExceptionHandler(frame, clause, values)
				pc = frame.pc // reload: handler set frame.pc to the catch target
				continue
			}
			panic(&thrownException{exception: exn})

		case operationKindThrowRef:
			frame.pc = pc // sync: null-ref trap / searchExceptionTable / unwinding trace
			v := popValue()
			if v == 0 {
				panic(wasmruntime.ErrRuntimeNullReference) // throw_ref on null exnref traps
			}
			exn, ok := f.moduleInstance.ExceptionTable().Lookup(v)
			if !ok {
				// An exnref this store never handed out. Guest code cannot forge one, so this means a handle
				// from another store; resolving it would be a wild pointer. See wasm.ExceptionTable.
				panic(wasmruntime.ErrRuntimeNullReference)
			}
			if clause, values := searchExceptionTable(exn, frame); clause != nil {
				ce.applyExceptionHandler(frame, clause, values)
				pc = frame.pc // reload: handler set frame.pc to the catch target
				continue
			}
			panic(&thrownException{exception: exn})

		case operationKindTailCallReturnCall:
			f := &me.functions[op.U1]
			ce.dropForTailCall(frame, f)
			body = ce.resetPc(frame, f)
			pc = frame.pc // reload: resetPc reset pc to 0 for the reused frame
			unwindable = snapshotEnabled || len(frame.f.parent.exceptionTable) != 0

		case operationKindTailCallReturnCallIndirect:
			frame.pc = pc // sync: functionForOffset/callee may trap/throw/snapshot
			offset := popValue()
			table := moduleInst.Tables[op.U2]
			tf := ce.functionForOffset(table, offset, moduleInst.TypeIDs[op.U1])

			// We are allowing proper tail calls only across functions that belong to the same
			// module; for indirect calls, we have to enforce it at run-time.
			// For details, see internal/engine/RATIONALE.md
			if tf.moduleInstance != f.moduleInstance {
				// Revert to a normal call.
				frameUnwound := ce.callWithUnwind(ctx, f.moduleInstance, tf, unwindable)
				frame = &ce.frames[len(ce.frames)-1]
				if frameUnwound {
					pc = frame.pc // reload: handler set frame.pc to the catch target
					body = frame.f.parent.body
					continue
				}
				// Return
				us := frame.f.parent.sideTable[op.U3]
				ce.drop(us[0])
				// Jump to the function frame (return)
				pc = us[1]
				continue
			}

			ce.dropForTailCall(frame, tf)
			body = ce.resetPc(frame, tf)
			pc = frame.pc // reload: resetPc reset pc to 0 for the reused frame
			unwindable = snapshotEnabled || len(frame.f.parent.exceptionTable) != 0

		case operationKindCallRef:
			frame.pc = pc // sync: null-ref trap / callee may throw/trap/snapshot
			ref := popValue()
			if ref == 0 {
				panic(wasmruntime.ErrRuntimeNullReference)
			}
			tf := cellFromUintptr(uintptr(ref)).callableAnyType()

			frameUnwound := ce.callWithUnwind(ctx, f.moduleInstance, tf, unwindable)
			frame = &ce.frames[len(ce.frames)-1]
			if frameUnwound {
				pc = frame.pc // reload: handler set frame.pc to the catch target
				body = frame.f.parent.body
				continue
			}
			pc++

		case operationKindReturnCallRef:
			frame.pc = pc // sync: null-ref trap / callee may throw/trap/snapshot
			ref := popValue()
			if ref == 0 {
				panic(wasmruntime.ErrRuntimeNullReference)
			}
			tf := cellFromUintptr(uintptr(ref)).callableAnyType()

			if tf.moduleInstance != f.moduleInstance {
				frameUnwound := ce.callWithUnwind(ctx, f.moduleInstance, tf, unwindable)
				frame = &ce.frames[len(ce.frames)-1]
				if frameUnwound {
					pc = frame.pc // reload: handler set frame.pc to the catch target
					body = frame.f.parent.body
					continue
				}
				us := frame.f.parent.sideTable[op.U3]
				ce.drop(us[0])
				pc = us[1]
				continue
			}

			ce.dropForTailCall(frame, tf)
			body = ce.resetPc(frame, tf)
			pc = frame.pc // reload: resetPc reset pc to 0 for the reused frame
			unwindable = snapshotEnabled || len(frame.f.parent.exceptionTable) != 0

		case operationKindBrOnNull:
			ref := popValue()
			if ref == 0 {
				if op.U3 != 0 {
					ce.drop(op.U3)
				}
				pc = op.U1
			} else {
				ce.pushValue(ref)
				pc = op.U2
			}

		case operationKindBrOnNonNull:
			ref := popValue()
			if ref != 0 {
				if op.U3 != 0 {
					ce.drop(op.U3)
				}
				ce.pushValue(ref)
				pc = op.U1
			} else {
				pc = op.U2
			}

		default:
			// SIMD/v128, atomics, and bulk memory/table ops: see callNativeFuncRare.
			frame.pc = pc // sync: rare ops can trap (OOB mem/table, atomics); cold path
			ce.callNativeFuncRare(ctx, m, op, frame, moduleInst, me)
			pc++
		}
	}
	ce.popFrame()
}

// callNativeFuncRare handles the cold opcodes split out of callNativeFunc's main
// dispatch switch: SIMD/v128, atomics, bulk memory/table operations, select,
// conversions/extends, and ref.as_non_null. These account for the majority of
// the switch by node count but are rarely executed (or, for select/conversions,
// just cold relative to the specialized ALU/compare/load/store cases) in
// practice, so moving them here keeps callNativeFunc small enough for the
// compiler to inline its hot-path helpers (popValue, pushValue, drop, etc.)
// into the dispatch loop. pc++ for these ops is done once by the caller.
func (ce *callEngine) callNativeFuncRare(ctx context.Context, m *wasm.ModuleInstance, op *unionOperation, frame *callFrame, moduleInst *wasm.ModuleInstance, me *moduleEngine) {
	// popValue: a func literal for the same reason as in callNativeFunc (I12) -- this function is
	// "big" too, and the ~240 pops below were all real CALLs.
	popValue := func() (v uint64) {
		i := len(ce.stack) - 1
		v = ce.stack[i]
		ce.stack = ce.stack[:i]
		return
	}
	memories := moduleInst.Memories
	tables := moduleInst.Tables
	dataInstances := moduleInst.DataInstances
	elementInstances := moduleInst.ElementInstances
	switch op.Kind {
	// Select, conversions, extends, and reinterprets: pure value ops with no
	// data-dependent memory access. Moved out of callNativeFunc's hot dispatch
	// switch (which already syncs frame.pc before delegating here, covering
	// the ones that can trap) purely to keep that function's node count under
	// the inliner's "big function" threshold; see the budget note atop this
	// file's I6/I10/I11 changes. These are not hot for typical numeric/loop
	// code, unlike the specialized ALU/compare/load/store cases kept above.
	case operationKindSelect:
		c := popValue()
		if op.B3 { // Target is vector.
			x2Hi, x2Lo := popValue(), popValue()
			if c == 0 {
				_, _ = popValue(), popValue() // discard the x1's lo and hi bits.
				ce.pushValue(x2Lo)
				ce.pushValue(x2Hi)
			}
		} else {
			v2 := popValue()
			if c == 0 {
				_ = popValue()
				ce.pushValue(v2)
			}
		}
	case operationKindRefAsNonNull:
		ref := popValue()
		if ref == 0 {
			panic(wasmruntime.ErrRuntimeNullReference)
		}
		ce.pushValue(ref)
	case operationKindI32WrapFromI64:
		ce.pushValue(uint64(uint32(popValue())))
	case operationKindITruncFromF:
		if op.B1 == 0 {
			// float32
			switch signedInt(op.B2) {
			case signedInt32:
				v := math.Trunc(float64(math.Float32frombits(uint32(popValue()))))
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						v = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < math.MinInt32 || v > math.MaxInt32 {
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing sources.
						if v < 0 {
							v = math.MinInt32
						} else {
							v = math.MaxInt32
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(uint32(int32(v))))
			case signedInt64:
				v := math.Trunc(float64(math.Float32frombits(uint32(popValue()))))
				res := int64(v)
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						res = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < math.MinInt64 || v >= math.MaxInt64 {
					// Note: math.MaxInt64 is rounded up to math.MaxInt64+1 in 64-bit float representation,
					// and that's why we use '>=' not '>' to check overflow.
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing sources.
						if v < 0 {
							res = math.MinInt64
						} else {
							res = math.MaxInt64
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(res))
			case signedUint32:
				v := math.Trunc(float64(math.Float32frombits(uint32(popValue()))))
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						v = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < 0 || v > math.MaxUint32 {
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							v = 0
						} else {
							v = math.MaxUint32
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(uint32(v)))
			case signedUint64:
				v := math.Trunc(float64(math.Float32frombits(uint32(popValue()))))
				res := uint64(v)
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						res = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < 0 || v >= math.MaxUint64 {
					// Note: math.MaxUint64 is rounded up to math.MaxUint64+1 in 64-bit float representation,
					// and that's why we use '>=' not '>' to check overflow.
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							res = 0
						} else {
							res = math.MaxUint64
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(res)
			}
		} else {
			// float64
			switch signedInt(op.B2) {
			case signedInt32:
				v := math.Trunc(math.Float64frombits(popValue()))
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						v = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < math.MinInt32 || v > math.MaxInt32 {
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							v = math.MinInt32
						} else {
							v = math.MaxInt32
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(uint32(int32(v))))
			case signedInt64:
				v := math.Trunc(math.Float64frombits(popValue()))
				res := int64(v)
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						res = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < math.MinInt64 || v >= math.MaxInt64 {
					// Note: math.MaxInt64 is rounded up to math.MaxInt64+1 in 64-bit float representation,
					// and that's why we use '>=' not '>' to check overflow.
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							res = math.MinInt64
						} else {
							res = math.MaxInt64
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(res))
			case signedUint32:
				v := math.Trunc(math.Float64frombits(popValue()))
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						v = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < 0 || v > math.MaxUint32 {
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							v = 0
						} else {
							v = math.MaxUint32
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(uint64(uint32(v)))
			case signedUint64:
				v := math.Trunc(math.Float64frombits(popValue()))
				res := uint64(v)
				if math.IsNaN(v) { // NaN cannot be compared with themselves, so we have to use IsNaN
					if op.B3 {
						// non-trapping conversion must cast nan to zero.
						res = 0
					} else {
						panic(wasmruntime.ErrRuntimeInvalidConversionToInteger)
					}
				} else if v < 0 || v >= math.MaxUint64 {
					// Note: math.MaxUint64 is rounded up to math.MaxUint64+1 in 64-bit float representation,
					// and that's why we use '>=' not '>' to check overflow.
					if op.B3 {
						// non-trapping conversion must "saturate" the value for overflowing source.
						if v < 0 {
							res = 0
						} else {
							res = math.MaxUint64
						}
					} else {
						panic(wasmruntime.ErrRuntimeIntegerOverflow)
					}
				}
				ce.pushValue(res)
			}
		}
	case operationKindFConvertFromI:
		switch signedInt(op.B1) {
		case signedInt32:
			if op.B2 == 0 {
				// float32
				v := float32(int32(popValue()))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := float64(int32(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
		case signedInt64:
			if op.B2 == 0 {
				// float32
				v := float32(int64(popValue()))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := float64(int64(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
		case signedUint32:
			if op.B2 == 0 {
				// float32
				v := float32(uint32(popValue()))
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := float64(uint32(popValue()))
				ce.pushValue(math.Float64bits(v))
			}
		case signedUint64:
			if op.B2 == 0 {
				// float32
				v := float32(popValue())
				ce.pushValue(uint64(math.Float32bits(v)))
			} else {
				// float64
				v := float64(popValue())
				ce.pushValue(math.Float64bits(v))
			}
		}
	case operationKindF32DemoteFromF64:
		v := float32(math.Float64frombits(popValue()))
		ce.pushValue(uint64(math.Float32bits(v)))
	case operationKindF64PromoteFromF32:
		v := float64(math.Float32frombits(uint32(popValue())))
		ce.pushValue(math.Float64bits(v))
	case operationKindExtend:
		if op.B1 == 1 {
			// Signed.
			v := int64(int32(popValue()))
			ce.pushValue(uint64(v))
		} else {
			v := uint64(uint32(popValue()))
			ce.pushValue(v)
		}
	case operationKindSignExtend32From8:
		v := uint32(int8(popValue()))
		ce.pushValue(uint64(v))
	case operationKindSignExtend32From16:
		v := uint32(int16(popValue()))
		ce.pushValue(uint64(v))
	case operationKindSignExtend64From8:
		v := int64(int8(popValue()))
		ce.pushValue(uint64(v))
	case operationKindSignExtend64From16:
		v := int64(int16(popValue()))
		ce.pushValue(uint64(v))
	case operationKindSignExtend64From32:
		v := int64(int32(popValue()))
		ce.pushValue(uint64(v))
	case operationKindMemoryInit:
		dataInstance := dataInstances[op.U1]
		mem := memories[op.U2]
		copySize := popValue()
		ce.checkBulk(ctx, m, copySize)
		inDataOffset := popValue()
		inMemoryOffset := popValue()
		// rangeOutOfBounds rather than a plain addition: a 64-bit memory's
		// destination offset spans the whole uint64 range, so the sum can wrap
		// around to a value that looks in bounds.
		if rangeOutOfBounds(inDataOffset, copySize, uint64(len(dataInstance))) ||
			rangeOutOfBounds(inMemoryOffset, copySize, uint64(len(mem.Buffer))) {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		} else if copySize != 0 {
			copy(mem.Buffer[inMemoryOffset:inMemoryOffset+copySize], dataInstance[inDataOffset:])
		}
	case operationKindDataDrop:
		dataInstances[op.U1] = nil
	case operationKindMemoryCopy:
		dstMem, srcMem := memories[op.U1], memories[op.U2]
		dstLen, srcLen := uint64(len(dstMem.Buffer)), uint64(len(srcMem.Buffer))
		copySize := popValue()
		ce.checkBulk(ctx, m, copySize)
		sourceOffset := popValue()
		destinationOffset := popValue()
		if rangeOutOfBounds(sourceOffset, copySize, srcLen) ||
			rangeOutOfBounds(destinationOffset, copySize, dstLen) {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		} else if copySize != 0 {
			copy(dstMem.Buffer[destinationOffset:],
				srcMem.Buffer[sourceOffset:sourceOffset+copySize])
		}
	case operationKindMemoryFill:
		mem := memories[op.U1]
		fillSize := popValue()
		ce.checkBulk(ctx, m, fillSize)
		value := byte(popValue())
		offset := popValue()
		if rangeOutOfBounds(offset, fillSize, uint64(len(mem.Buffer))) {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		} else if fillSize != 0 {
			// Uses the copy trick for faster filling the buffer with the value.
			// https://github.com/golang/go/blob/go1.24.0/src/bytes/bytes.go#L664-L673
			buf := mem.Buffer[offset : offset+fillSize]
			if value == 0 {
				clear(buf)
			} else {
				buf[0] = value
				for i := 1; i < len(buf); {
					chunk := min(i, 8192)
					i += copy(buf[i:], buf[:chunk])
				}
			}
		}
	case operationKindTableInit:
		elementInstance := elementInstances[op.U1]
		copySize := popValue()
		ce.checkBulk(ctx, m, copySize)
		inElementOffset := popValue()
		inTableOffset := popValue()
		table := tables[op.U2]
		// rangeOutOfBounds rather than a plain addition: a 64-bit table's offset
		// spans the whole uint64 range, so the sum can wrap into a value that
		// looks in bounds.
		if rangeOutOfBounds(inElementOffset, copySize, uint64(len(elementInstance))) ||
			rangeOutOfBounds(inTableOffset, copySize, uint64(len(table.References))) {
			panic(wasmruntime.ErrRuntimeInvalidTableAccess)
		} else if copySize != 0 {
			copy(table.References[inTableOffset:inTableOffset+copySize], elementInstance[inElementOffset:])
		}
	case operationKindElemDrop:
		elementInstances[op.U1] = nil
	case operationKindTableCopy:
		srcTable, dstTable := tables[op.U1].References, tables[op.U2].References
		copySize := popValue()
		ce.checkBulk(ctx, m, copySize)
		sourceOffset := popValue()
		destinationOffset := popValue()
		if rangeOutOfBounds(sourceOffset, copySize, uint64(len(srcTable))) ||
			rangeOutOfBounds(destinationOffset, copySize, uint64(len(dstTable))) {
			panic(wasmruntime.ErrRuntimeInvalidTableAccess)
		} else if copySize != 0 {
			copy(dstTable[destinationOffset:], srcTable[sourceOffset:sourceOffset+copySize])
		}
	case operationKindRefFunc:
		ce.pushValue(uint64(me.FunctionInstanceReference(wasm.Index(op.U1))))
	case operationKindRefTest:
		ref := ce.stack[len(ce.stack)-1]
		if op.B1 == 0 {
			popValue() // the plain form consumes its operand; br_on_cast's leaves it in place
		}
		ce.pushValue(wasm.RunGC(ce.f.moduleInstance, wasm.GCCheckRefTest, ref, op.U1, 0, 0, 0, nil))
	case operationKindGCSafepoint:
		if ce.gcExec.PauseRequested() {
			ce.gcExec.Safepoint()
		}
	case operationKindGC:
		ce.execGC(ctx, m, op)
	case operationKindRefCast:
		// The value stays on the stack: a successful cast only narrows its static type, and a failed one
		// traps inside RunGCCheck.
		wasm.RunGC(ce.f.moduleInstance, wasm.GCCheckRefCast, ce.stack[len(ce.stack)-1], op.U1, 0, 0, 0, nil)
	case operationKindTableGet:
		table := tables[op.U1]

		offset := popValue()
		if offset >= uint64(len(table.References)) {
			panic(wasmruntime.ErrRuntimeInvalidTableAccess)
		}

		ce.pushValue(uint64(table.References[offset]))
	case operationKindTableSet:
		table := tables[op.U1]
		ref := popValue()

		offset := popValue()
		if offset >= uint64(len(table.References)) {
			panic(wasmruntime.ErrRuntimeInvalidTableAccess)
		}

		table.References[offset] = ref // externrefs are opaque uint64.
	case operationKindTableSize:
		table := tables[op.U1]
		ce.pushValue(uint64(len(table.References)))
	case operationKindTableGrow:
		table := tables[op.U1]
		num, ref := popValue(), popValue()
		if table.IsTable64 {
			ce.pushValue(table.Grow64(num, ref))
		} else {
			ce.pushValue(uint64(table.Grow(uint32(num), ref)))
		}
	case operationKindTableFill:
		table := tables[op.U1]
		num := popValue()
		ce.checkBulk(ctx, m, num)
		ref := popValue()
		offset := popValue()
		if rangeOutOfBounds(offset, num, uint64(len(table.References))) {
			panic(wasmruntime.ErrRuntimeInvalidTableAccess)
		} else if num > 0 {
			// Uses the copy trick for faster filling the region with the value.
			// https://github.com/golang/go/blob/go1.24.0/src/slices/slices.go#L514-L517
			targetRegion := table.References[offset : offset+num]
			targetRegion[0] = ref
			for i := 1; i < len(targetRegion); i *= 2 {
				copy(targetRegion[i:], targetRegion[:i])
			}
		}
	case operationKindV128Const:
		lo, hi := op.U1, op.U2
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Add:
		yHigh, yLow := popValue(), popValue()
		xHigh, xLow := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			ce.pushValue(
				uint64(uint8(xLow>>8)+uint8(yLow>>8))<<8 | uint64(uint8(xLow)+uint8(yLow)) |
					uint64(uint8(xLow>>24)+uint8(yLow>>24))<<24 | uint64(uint8(xLow>>16)+uint8(yLow>>16))<<16 |
					uint64(uint8(xLow>>40)+uint8(yLow>>40))<<40 | uint64(uint8(xLow>>32)+uint8(yLow>>32))<<32 |
					uint64(uint8(xLow>>56)+uint8(yLow>>56))<<56 | uint64(uint8(xLow>>48)+uint8(yLow>>48))<<48,
			)
			ce.pushValue(
				uint64(uint8(xHigh>>8)+uint8(yHigh>>8))<<8 | uint64(uint8(xHigh)+uint8(yHigh)) |
					uint64(uint8(xHigh>>24)+uint8(yHigh>>24))<<24 | uint64(uint8(xHigh>>16)+uint8(yHigh>>16))<<16 |
					uint64(uint8(xHigh>>40)+uint8(yHigh>>40))<<40 | uint64(uint8(xHigh>>32)+uint8(yHigh>>32))<<32 |
					uint64(uint8(xHigh>>56)+uint8(yHigh>>56))<<56 | uint64(uint8(xHigh>>48)+uint8(yHigh>>48))<<48,
			)
		case shapeI16x8:
			ce.pushValue(
				uint64(uint16(xLow>>16+yLow>>16))<<16 | uint64(uint16(xLow)+uint16(yLow)) |
					uint64(uint16(xLow>>48+yLow>>48))<<48 | uint64(uint16(xLow>>32+yLow>>32))<<32,
			)
			ce.pushValue(
				uint64(uint16(xHigh>>16)+uint16(yHigh>>16))<<16 | uint64(uint16(xHigh)+uint16(yHigh)) |
					uint64(uint16(xHigh>>48)+uint16(yHigh>>48))<<48 | uint64(uint16(xHigh>>32)+uint16(yHigh>>32))<<32,
			)
		case shapeI32x4:
			ce.pushValue(uint64(uint32(xLow>>32)+uint32(yLow>>32))<<32 | uint64(uint32(xLow)+uint32(yLow)))
			ce.pushValue(uint64(uint32(xHigh>>32)+uint32(yHigh>>32))<<32 | uint64(uint32(xHigh)+uint32(yHigh)))
		case shapeI64x2:
			ce.pushValue(xLow + yLow)
			ce.pushValue(xHigh + yHigh)
		case shapeF32x4:
			ce.pushValue(
				addFloat32bits(uint32(xLow), uint32(yLow)) | addFloat32bits(uint32(xLow>>32), uint32(yLow>>32))<<32,
			)
			ce.pushValue(
				addFloat32bits(uint32(xHigh), uint32(yHigh)) | addFloat32bits(uint32(xHigh>>32), uint32(yHigh>>32))<<32,
			)
		case shapeF64x2:
			ce.pushValue(math.Float64bits(math.Float64frombits(xLow) + math.Float64frombits(yLow)))
			ce.pushValue(math.Float64bits(math.Float64frombits(xHigh) + math.Float64frombits(yHigh)))
		}
	case operationKindV128Sub:
		yHigh, yLow := popValue(), popValue()
		xHigh, xLow := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			ce.pushValue(
				uint64(uint8(xLow>>8)-uint8(yLow>>8))<<8 | uint64(uint8(xLow)-uint8(yLow)) |
					uint64(uint8(xLow>>24)-uint8(yLow>>24))<<24 | uint64(uint8(xLow>>16)-uint8(yLow>>16))<<16 |
					uint64(uint8(xLow>>40)-uint8(yLow>>40))<<40 | uint64(uint8(xLow>>32)-uint8(yLow>>32))<<32 |
					uint64(uint8(xLow>>56)-uint8(yLow>>56))<<56 | uint64(uint8(xLow>>48)-uint8(yLow>>48))<<48,
			)
			ce.pushValue(
				uint64(uint8(xHigh>>8)-uint8(yHigh>>8))<<8 | uint64(uint8(xHigh)-uint8(yHigh)) |
					uint64(uint8(xHigh>>24)-uint8(yHigh>>24))<<24 | uint64(uint8(xHigh>>16)-uint8(yHigh>>16))<<16 |
					uint64(uint8(xHigh>>40)-uint8(yHigh>>40))<<40 | uint64(uint8(xHigh>>32)-uint8(yHigh>>32))<<32 |
					uint64(uint8(xHigh>>56)-uint8(yHigh>>56))<<56 | uint64(uint8(xHigh>>48)-uint8(yHigh>>48))<<48,
			)
		case shapeI16x8:
			ce.pushValue(
				uint64(uint16(xLow>>16)-uint16(yLow>>16))<<16 | uint64(uint16(xLow)-uint16(yLow)) |
					uint64(uint16(xLow>>48)-uint16(yLow>>48))<<48 | uint64(uint16(xLow>>32)-uint16(yLow>>32))<<32,
			)
			ce.pushValue(
				uint64(uint16(xHigh>>16)-uint16(yHigh>>16))<<16 | uint64(uint16(xHigh)-uint16(yHigh)) |
					uint64(uint16(xHigh>>48)-uint16(yHigh>>48))<<48 | uint64(uint16(xHigh>>32)-uint16(yHigh>>32))<<32,
			)
		case shapeI32x4:
			ce.pushValue(uint64(uint32(xLow>>32-yLow>>32))<<32 | uint64(uint32(xLow)-uint32(yLow)))
			ce.pushValue(uint64(uint32(xHigh>>32-yHigh>>32))<<32 | uint64(uint32(xHigh)-uint32(yHigh)))
		case shapeI64x2:
			ce.pushValue(xLow - yLow)
			ce.pushValue(xHigh - yHigh)
		case shapeF32x4:
			ce.pushValue(
				subFloat32bits(uint32(xLow), uint32(yLow)) | subFloat32bits(uint32(xLow>>32), uint32(yLow>>32))<<32,
			)
			ce.pushValue(
				subFloat32bits(uint32(xHigh), uint32(yHigh)) | subFloat32bits(uint32(xHigh>>32), uint32(yHigh>>32))<<32,
			)
		case shapeF64x2:
			ce.pushValue(math.Float64bits(math.Float64frombits(xLow) - math.Float64frombits(yLow)))
			ce.pushValue(math.Float64bits(math.Float64frombits(xHigh) - math.Float64frombits(yHigh)))
		}
	case operationKindV128Load:
		mem := memories[op.U3]
		offset := ce.popMemoryOffset(op)
		switch op.B1 {
		case v128LoadType128:
			// One bounds check over the whole sixteen bytes, for the same
			// reason operationKindV128Store does it that way.
			buf, ok := mem.Read64(offset, 16)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(binary.LittleEndian.Uint64(buf))
			ce.pushValue(binary.LittleEndian.Uint64(buf[8:]))
		case v128LoadType8x8s:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(
				uint64(uint16(int8(data[3])))<<48 | uint64(uint16(int8(data[2])))<<32 | uint64(uint16(int8(data[1])))<<16 | uint64(uint16(int8(data[0]))),
			)
			ce.pushValue(
				uint64(uint16(int8(data[7])))<<48 | uint64(uint16(int8(data[6])))<<32 | uint64(uint16(int8(data[5])))<<16 | uint64(uint16(int8(data[4]))),
			)
		case v128LoadType8x8u:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(
				uint64(data[3])<<48 | uint64(data[2])<<32 | uint64(data[1])<<16 | uint64(data[0]),
			)
			ce.pushValue(
				uint64(data[7])<<48 | uint64(data[6])<<32 | uint64(data[5])<<16 | uint64(data[4]),
			)
		case v128LoadType16x4s:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(
				uint64(int16(binary.LittleEndian.Uint16(data[2:])))<<32 |
					uint64(uint32(int16(binary.LittleEndian.Uint16(data)))),
			)
			ce.pushValue(
				uint64(uint32(int16(binary.LittleEndian.Uint16(data[6:]))))<<32 |
					uint64(uint32(int16(binary.LittleEndian.Uint16(data[4:])))),
			)
		case v128LoadType16x4u:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(
				uint64(binary.LittleEndian.Uint16(data[2:]))<<32 | uint64(binary.LittleEndian.Uint16(data)),
			)
			ce.pushValue(
				uint64(binary.LittleEndian.Uint16(data[6:]))<<32 | uint64(binary.LittleEndian.Uint16(data[4:])),
			)
		case v128LoadType32x2s:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(int32(binary.LittleEndian.Uint32(data))))
			ce.pushValue(uint64(int32(binary.LittleEndian.Uint32(data[4:]))))
		case v128LoadType32x2u:
			data, ok := mem.Read64(offset, 8)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(binary.LittleEndian.Uint32(data)))
			ce.pushValue(uint64(binary.LittleEndian.Uint32(data[4:])))
		case v128LoadType8Splat:
			v, ok := mem.ReadByteAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			v8 := uint64(v)<<56 | uint64(v)<<48 | uint64(v)<<40 | uint64(v)<<32 |
				uint64(v)<<24 | uint64(v)<<16 | uint64(v)<<8 | uint64(v)
			ce.pushValue(v8)
			ce.pushValue(v8)
		case v128LoadType16Splat:
			v, ok := mem.ReadUint16LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			v4 := uint64(v)<<48 | uint64(v)<<32 | uint64(v)<<16 | uint64(v)
			ce.pushValue(v4)
			ce.pushValue(v4)
		case v128LoadType32Splat:
			v, ok := mem.ReadUint32LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			vv := uint64(v)<<32 | uint64(v)
			ce.pushValue(vv)
			ce.pushValue(vv)
		case v128LoadType64Splat:
			lo, ok := mem.ReadUint64LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(lo)
			ce.pushValue(lo)
		case v128LoadType32zero:
			lo, ok := mem.ReadUint32LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(lo))
			ce.pushValue(0)
		case v128LoadType64zero:
			lo, ok := mem.ReadUint64LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(lo)
			ce.pushValue(0)
		}
	case operationKindV128LoadLane:
		mem := memories[op.U3]
		hi, lo := popValue(), popValue()
		offset := ce.popMemoryOffset(op)
		switch op.B1 {
		case 8:
			b, ok := mem.ReadByteAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if op.B2 < 8 {
				s := op.B2 << 3
				lo = (lo & ^(0xff << s)) | uint64(b)<<s
			} else {
				s := (op.B2 - 8) << 3
				hi = (hi & ^(0xff << s)) | uint64(b)<<s
			}
		case 16:
			b, ok := mem.ReadUint16LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if op.B2 < 4 {
				s := op.B2 << 4
				lo = (lo & ^(0xff_ff << s)) | uint64(b)<<s
			} else {
				s := (op.B2 - 4) << 4
				hi = (hi & ^(0xff_ff << s)) | uint64(b)<<s
			}
		case 32:
			b, ok := mem.ReadUint32LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if op.B2 < 2 {
				s := op.B2 << 5
				lo = (lo & ^(0xff_ff_ff_ff << s)) | uint64(b)<<s
			} else {
				s := (op.B2 - 2) << 5
				hi = (hi & ^(0xff_ff_ff_ff << s)) | uint64(b)<<s
			}
		case 64:
			b, ok := mem.ReadUint64LeAt(offset)
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if op.B2 == 0 {
				lo = b
			} else {
				hi = b
			}
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Store:
		mem := memories[op.U3]
		hi, lo := popValue(), popValue()
		offset := ce.popMemoryOffset(op)
		// One bounds check over the whole sixteen bytes, before either half is
		// written: a store that traps must not have mutated memory, and against
		// a 64-bit memory checking the halves separately would let offset+8
		// carry out of a uint64 and land the upper half somewhere else.
		buf, ok := mem.Read64(offset, 16)
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		binary.LittleEndian.PutUint64(buf, lo)
		binary.LittleEndian.PutUint64(buf[8:], hi)
	case operationKindV128StoreLane:
		mem := memories[op.U3]
		hi, lo := popValue(), popValue()
		offset := ce.popMemoryOffset(op)
		var ok bool
		switch op.B1 {
		case 8:
			if op.B2 < 8 {
				ok = mem.WriteByteAt(offset, byte(lo>>(op.B2*8)))
			} else {
				ok = mem.WriteByteAt(offset, byte(hi>>((op.B2-8)*8)))
			}
		case 16:
			if op.B2 < 4 {
				ok = mem.WriteUint16LeAt(offset, uint16(lo>>(op.B2*16)))
			} else {
				ok = mem.WriteUint16LeAt(offset, uint16(hi>>((op.B2-4)*16)))
			}
		case 32:
			if op.B2 < 2 {
				ok = mem.WriteUint32LeAt(offset, uint32(lo>>(op.B2*32)))
			} else {
				ok = mem.WriteUint32LeAt(offset, uint32(hi>>((op.B2-2)*32)))
			}
		case 64:
			if op.B2 == 0 {
				ok = mem.WriteUint64LeAt(offset, lo)
			} else {
				ok = mem.WriteUint64LeAt(offset, hi)
			}
		}
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
	case operationKindV128ReplaceLane:
		v := popValue()
		hi, lo := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			if op.B2 < 8 {
				s := op.B2 << 3
				lo = (lo & ^(0xff << s)) | uint64(byte(v))<<s
			} else {
				s := (op.B2 - 8) << 3
				hi = (hi & ^(0xff << s)) | uint64(byte(v))<<s
			}
		case shapeI16x8:
			if op.B2 < 4 {
				s := op.B2 << 4
				lo = (lo & ^(0xff_ff << s)) | uint64(uint16(v))<<s
			} else {
				s := (op.B2 - 4) << 4
				hi = (hi & ^(0xff_ff << s)) | uint64(uint16(v))<<s
			}
		case shapeI32x4, shapeF32x4:
			if op.B2 < 2 {
				s := op.B2 << 5
				lo = (lo & ^(0xff_ff_ff_ff << s)) | uint64(uint32(v))<<s
			} else {
				s := (op.B2 - 2) << 5
				hi = (hi & ^(0xff_ff_ff_ff << s)) | uint64(uint32(v))<<s
			}
		case shapeI64x2, shapeF64x2:
			if op.B2 == 0 {
				lo = v
			} else {
				hi = v
			}
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128ExtractLane:
		hi, lo := popValue(), popValue()
		var v uint64
		switch op.B1 {
		case shapeI8x16:
			var u8 byte
			if op.B2 < 8 {
				u8 = byte(lo >> (op.B2 * 8))
			} else {
				u8 = byte(hi >> ((op.B2 - 8) * 8))
			}
			if op.B3 {
				// sign-extend.
				v = uint64(uint32(int8(u8)))
			} else {
				v = uint64(u8)
			}
		case shapeI16x8:
			var u16 uint16
			if op.B2 < 4 {
				u16 = uint16(lo >> (op.B2 * 16))
			} else {
				u16 = uint16(hi >> ((op.B2 - 4) * 16))
			}
			if op.B3 {
				// sign-extend.
				v = uint64(uint32(int16(u16)))
			} else {
				v = uint64(u16)
			}
		case shapeI32x4, shapeF32x4:
			if op.B2 < 2 {
				v = uint64(uint32(lo >> (op.B2 * 32)))
			} else {
				v = uint64(uint32(hi >> ((op.B2 - 2) * 32)))
			}
		case shapeI64x2, shapeF64x2:
			if op.B2 == 0 {
				v = lo
			} else {
				v = hi
			}
		}
		ce.pushValue(v)
	case operationKindV128Splat:
		v := popValue()
		var hi, lo uint64
		switch op.B1 {
		case shapeI8x16:
			v8 := uint64(byte(v))<<56 | uint64(byte(v))<<48 | uint64(byte(v))<<40 | uint64(byte(v))<<32 |
				uint64(byte(v))<<24 | uint64(byte(v))<<16 | uint64(byte(v))<<8 | uint64(byte(v))
			hi, lo = v8, v8
		case shapeI16x8:
			v4 := uint64(uint16(v))<<48 | uint64(uint16(v))<<32 | uint64(uint16(v))<<16 | uint64(uint16(v))
			hi, lo = v4, v4
		case shapeI32x4, shapeF32x4:
			v2 := uint64(uint32(v))<<32 | uint64(uint32(v))
			lo, hi = v2, v2
		case shapeI64x2, shapeF64x2:
			lo, hi = v, v
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Swizzle:
		idxHi, idxLo := popValue(), popValue()
		baseHi, baseLo := popValue(), popValue()
		var newVal [16]byte
		for i := 0; i < 16; i++ {
			var id byte
			if i < 8 {
				id = byte(idxLo >> (i * 8))
			} else {
				id = byte(idxHi >> ((i - 8) * 8))
			}
			if id < 8 {
				newVal[i] = byte(baseLo >> (id * 8))
			} else if id < 16 {
				newVal[i] = byte(baseHi >> ((id - 8) * 8))
			}
		}
		ce.pushValue(binary.LittleEndian.Uint64(newVal[:8]))
		ce.pushValue(binary.LittleEndian.Uint64(newVal[8:]))
	case operationKindV128Shuffle:
		xHi, xLo, yHi, yLo := popValue(), popValue(), popValue(), popValue()
		var newVal [16]byte
		for i, l := range frame.f.parent.sideTable[op.U3] {
			if l < 8 {
				newVal[i] = byte(yLo >> (l * 8))
			} else if l < 16 {
				newVal[i] = byte(yHi >> ((l - 8) * 8))
			} else if l < 24 {
				newVal[i] = byte(xLo >> ((l - 16) * 8))
			} else if l < 32 {
				newVal[i] = byte(xHi >> ((l - 24) * 8))
			}
		}
		ce.pushValue(binary.LittleEndian.Uint64(newVal[:8]))
		ce.pushValue(binary.LittleEndian.Uint64(newVal[8:]))
	case operationKindV128AnyTrue:
		hi, lo := popValue(), popValue()
		if hi != 0 || lo != 0 {
			ce.pushValue(1)
		} else {
			ce.pushValue(0)
		}
	case operationKindV128AllTrue:
		hi, lo := popValue(), popValue()
		var ret bool
		switch op.B1 {
		case shapeI8x16:
			ret = (uint8(lo) != 0) && (uint8(lo>>8) != 0) && (uint8(lo>>16) != 0) && (uint8(lo>>24) != 0) &&
				(uint8(lo>>32) != 0) && (uint8(lo>>40) != 0) && (uint8(lo>>48) != 0) && (uint8(lo>>56) != 0) &&
				(uint8(hi) != 0) && (uint8(hi>>8) != 0) && (uint8(hi>>16) != 0) && (uint8(hi>>24) != 0) &&
				(uint8(hi>>32) != 0) && (uint8(hi>>40) != 0) && (uint8(hi>>48) != 0) && (uint8(hi>>56) != 0)
		case shapeI16x8:
			ret = (uint16(lo) != 0) && (uint16(lo>>16) != 0) && (uint16(lo>>32) != 0) && (uint16(lo>>48) != 0) &&
				(uint16(hi) != 0) && (uint16(hi>>16) != 0) && (uint16(hi>>32) != 0) && (uint16(hi>>48) != 0)
		case shapeI32x4:
			ret = (uint32(lo) != 0) && (uint32(lo>>32) != 0) &&
				(uint32(hi) != 0) && (uint32(hi>>32) != 0)
		case shapeI64x2:
			ret = (lo != 0) &&
				(hi != 0)
		}
		if ret {
			ce.pushValue(1)
		} else {
			ce.pushValue(0)
		}
	case operationKindV128BitMask:
		// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#bitmask-extraction
		hi, lo := popValue(), popValue()
		var res uint64
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 8; i++ {
				if int8(lo>>(i*8)) < 0 {
					res |= 1 << i
				}
			}
			for i := 0; i < 8; i++ {
				if int8(hi>>(i*8)) < 0 {
					res |= 1 << (i + 8)
				}
			}
		case shapeI16x8:
			for i := 0; i < 4; i++ {
				if int16(lo>>(i*16)) < 0 {
					res |= 1 << i
				}
			}
			for i := 0; i < 4; i++ {
				if int16(hi>>(i*16)) < 0 {
					res |= 1 << (i + 4)
				}
			}
		case shapeI32x4:
			for i := 0; i < 2; i++ {
				if int32(lo>>(i*32)) < 0 {
					res |= 1 << i
				}
			}
			for i := 0; i < 2; i++ {
				if int32(hi>>(i*32)) < 0 {
					res |= 1 << (i + 2)
				}
			}
		case shapeI64x2:
			if int64(lo) < 0 {
				res |= 0b01
			}
			if int(hi) < 0 {
				res |= 0b10
			}
		}
		ce.pushValue(res)
	case operationKindV128And:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		ce.pushValue(x1Lo & x2Lo)
		ce.pushValue(x1Hi & x2Hi)
	case operationKindV128Not:
		hi, lo := popValue(), popValue()
		ce.pushValue(^lo)
		ce.pushValue(^hi)
	case operationKindV128Or:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		ce.pushValue(x1Lo | x2Lo)
		ce.pushValue(x1Hi | x2Hi)
	case operationKindV128Xor:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		ce.pushValue(x1Lo ^ x2Lo)
		ce.pushValue(x1Hi ^ x2Hi)
	case operationKindV128Bitselect:
		// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#bitwise-select
		cHi, cLo := popValue(), popValue()
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		// v128.or(v128.and(v1, c), v128.and(v2, v128.not(c)))
		ce.pushValue((x1Lo & cLo) | (x2Lo & (^cLo)))
		ce.pushValue((x1Hi & cHi) | (x2Hi & (^cHi)))
	case operationKindV128AndNot:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		ce.pushValue(x1Lo & (^x2Lo))
		ce.pushValue(x1Hi & (^x2Hi))
	case operationKindV128Shl:
		s := popValue()
		hi, lo := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			s = s % 8
			lo = uint64(uint8(lo<<s)) |
				uint64(uint8((lo>>8)<<s))<<8 |
				uint64(uint8((lo>>16)<<s))<<16 |
				uint64(uint8((lo>>24)<<s))<<24 |
				uint64(uint8((lo>>32)<<s))<<32 |
				uint64(uint8((lo>>40)<<s))<<40 |
				uint64(uint8((lo>>48)<<s))<<48 |
				uint64(uint8((lo>>56)<<s))<<56
			hi = uint64(uint8(hi<<s)) |
				uint64(uint8((hi>>8)<<s))<<8 |
				uint64(uint8((hi>>16)<<s))<<16 |
				uint64(uint8((hi>>24)<<s))<<24 |
				uint64(uint8((hi>>32)<<s))<<32 |
				uint64(uint8((hi>>40)<<s))<<40 |
				uint64(uint8((hi>>48)<<s))<<48 |
				uint64(uint8((hi>>56)<<s))<<56
		case shapeI16x8:
			s = s % 16
			lo = uint64(uint16(lo<<s)) |
				uint64(uint16((lo>>16)<<s))<<16 |
				uint64(uint16((lo>>32)<<s))<<32 |
				uint64(uint16((lo>>48)<<s))<<48
			hi = uint64(uint16(hi<<s)) |
				uint64(uint16((hi>>16)<<s))<<16 |
				uint64(uint16((hi>>32)<<s))<<32 |
				uint64(uint16((hi>>48)<<s))<<48
		case shapeI32x4:
			s = s % 32
			lo = uint64(uint32(lo<<s)) | uint64(uint32((lo>>32)<<s))<<32
			hi = uint64(uint32(hi<<s)) | uint64(uint32((hi>>32)<<s))<<32
		case shapeI64x2:
			s = s % 64
			lo = lo << s
			hi = hi << s
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Shr:
		s := popValue()
		hi, lo := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			s = s % 8
			if op.B3 { // signed
				lo = uint64(uint8(int8(lo)>>s)) |
					uint64(uint8(int8(lo>>8)>>s))<<8 |
					uint64(uint8(int8(lo>>16)>>s))<<16 |
					uint64(uint8(int8(lo>>24)>>s))<<24 |
					uint64(uint8(int8(lo>>32)>>s))<<32 |
					uint64(uint8(int8(lo>>40)>>s))<<40 |
					uint64(uint8(int8(lo>>48)>>s))<<48 |
					uint64(uint8(int8(lo>>56)>>s))<<56
				hi = uint64(uint8(int8(hi)>>s)) |
					uint64(uint8(int8(hi>>8)>>s))<<8 |
					uint64(uint8(int8(hi>>16)>>s))<<16 |
					uint64(uint8(int8(hi>>24)>>s))<<24 |
					uint64(uint8(int8(hi>>32)>>s))<<32 |
					uint64(uint8(int8(hi>>40)>>s))<<40 |
					uint64(uint8(int8(hi>>48)>>s))<<48 |
					uint64(uint8(int8(hi>>56)>>s))<<56
			} else {
				lo = uint64(uint8(lo)>>s) |
					uint64(uint8(lo>>8)>>s)<<8 |
					uint64(uint8(lo>>16)>>s)<<16 |
					uint64(uint8(lo>>24)>>s)<<24 |
					uint64(uint8(lo>>32)>>s)<<32 |
					uint64(uint8(lo>>40)>>s)<<40 |
					uint64(uint8(lo>>48)>>s)<<48 |
					uint64(uint8(lo>>56)>>s)<<56
				hi = uint64(uint8(hi)>>s) |
					uint64(uint8(hi>>8)>>s)<<8 |
					uint64(uint8(hi>>16)>>s)<<16 |
					uint64(uint8(hi>>24)>>s)<<24 |
					uint64(uint8(hi>>32)>>s)<<32 |
					uint64(uint8(hi>>40)>>s)<<40 |
					uint64(uint8(hi>>48)>>s)<<48 |
					uint64(uint8(hi>>56)>>s)<<56
			}
		case shapeI16x8:
			s = s % 16
			if op.B3 { // signed
				lo = uint64(uint16(int16(lo)>>s)) |
					uint64(uint16(int16(lo>>16)>>s))<<16 |
					uint64(uint16(int16(lo>>32)>>s))<<32 |
					uint64(uint16(int16(lo>>48)>>s))<<48
				hi = uint64(uint16(int16(hi)>>s)) |
					uint64(uint16(int16(hi>>16)>>s))<<16 |
					uint64(uint16(int16(hi>>32)>>s))<<32 |
					uint64(uint16(int16(hi>>48)>>s))<<48
			} else {
				lo = uint64(uint16(lo)>>s) |
					uint64(uint16(lo>>16)>>s)<<16 |
					uint64(uint16(lo>>32)>>s)<<32 |
					uint64(uint16(lo>>48)>>s)<<48
				hi = uint64(uint16(hi)>>s) |
					uint64(uint16(hi>>16)>>s)<<16 |
					uint64(uint16(hi>>32)>>s)<<32 |
					uint64(uint16(hi>>48)>>s)<<48
			}
		case shapeI32x4:
			s = s % 32
			if op.B3 {
				lo = uint64(uint32(int32(lo)>>s)) | uint64(uint32(int32(lo>>32)>>s))<<32
				hi = uint64(uint32(int32(hi)>>s)) | uint64(uint32(int32(hi>>32)>>s))<<32
			} else {
				lo = uint64(uint32(lo)>>s) | uint64(uint32(lo>>32)>>s)<<32
				hi = uint64(uint32(hi)>>s) | uint64(uint32(hi>>32)>>s)<<32
			}
		case shapeI64x2:
			s = s % 64
			if op.B3 { // signed
				lo = uint64(int64(lo) >> s)
				hi = uint64(int64(hi) >> s)
			} else {
				lo = lo >> s
				hi = hi >> s
			}

		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Cmp:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		var result []bool
		switch op.B1 {
		case v128CmpTypeI8x16Eq:
			result = []bool{
				byte(x1Lo>>0) == byte(x2Lo>>0), byte(x1Lo>>8) == byte(x2Lo>>8),
				byte(x1Lo>>16) == byte(x2Lo>>16), byte(x1Lo>>24) == byte(x2Lo>>24),
				byte(x1Lo>>32) == byte(x2Lo>>32), byte(x1Lo>>40) == byte(x2Lo>>40),
				byte(x1Lo>>48) == byte(x2Lo>>48), byte(x1Lo>>56) == byte(x2Lo>>56),
				byte(x1Hi>>0) == byte(x2Hi>>0), byte(x1Hi>>8) == byte(x2Hi>>8),
				byte(x1Hi>>16) == byte(x2Hi>>16), byte(x1Hi>>24) == byte(x2Hi>>24),
				byte(x1Hi>>32) == byte(x2Hi>>32), byte(x1Hi>>40) == byte(x2Hi>>40),
				byte(x1Hi>>48) == byte(x2Hi>>48), byte(x1Hi>>56) == byte(x2Hi>>56),
			}
		case v128CmpTypeI8x16Ne:
			result = []bool{
				byte(x1Lo>>0) != byte(x2Lo>>0), byte(x1Lo>>8) != byte(x2Lo>>8),
				byte(x1Lo>>16) != byte(x2Lo>>16), byte(x1Lo>>24) != byte(x2Lo>>24),
				byte(x1Lo>>32) != byte(x2Lo>>32), byte(x1Lo>>40) != byte(x2Lo>>40),
				byte(x1Lo>>48) != byte(x2Lo>>48), byte(x1Lo>>56) != byte(x2Lo>>56),
				byte(x1Hi>>0) != byte(x2Hi>>0), byte(x1Hi>>8) != byte(x2Hi>>8),
				byte(x1Hi>>16) != byte(x2Hi>>16), byte(x1Hi>>24) != byte(x2Hi>>24),
				byte(x1Hi>>32) != byte(x2Hi>>32), byte(x1Hi>>40) != byte(x2Hi>>40),
				byte(x1Hi>>48) != byte(x2Hi>>48), byte(x1Hi>>56) != byte(x2Hi>>56),
			}
		case v128CmpTypeI8x16LtS:
			result = []bool{
				int8(x1Lo>>0) < int8(x2Lo>>0), int8(x1Lo>>8) < int8(x2Lo>>8),
				int8(x1Lo>>16) < int8(x2Lo>>16), int8(x1Lo>>24) < int8(x2Lo>>24),
				int8(x1Lo>>32) < int8(x2Lo>>32), int8(x1Lo>>40) < int8(x2Lo>>40),
				int8(x1Lo>>48) < int8(x2Lo>>48), int8(x1Lo>>56) < int8(x2Lo>>56),
				int8(x1Hi>>0) < int8(x2Hi>>0), int8(x1Hi>>8) < int8(x2Hi>>8),
				int8(x1Hi>>16) < int8(x2Hi>>16), int8(x1Hi>>24) < int8(x2Hi>>24),
				int8(x1Hi>>32) < int8(x2Hi>>32), int8(x1Hi>>40) < int8(x2Hi>>40),
				int8(x1Hi>>48) < int8(x2Hi>>48), int8(x1Hi>>56) < int8(x2Hi>>56),
			}
		case v128CmpTypeI8x16LtU:
			result = []bool{
				byte(x1Lo>>0) < byte(x2Lo>>0), byte(x1Lo>>8) < byte(x2Lo>>8),
				byte(x1Lo>>16) < byte(x2Lo>>16), byte(x1Lo>>24) < byte(x2Lo>>24),
				byte(x1Lo>>32) < byte(x2Lo>>32), byte(x1Lo>>40) < byte(x2Lo>>40),
				byte(x1Lo>>48) < byte(x2Lo>>48), byte(x1Lo>>56) < byte(x2Lo>>56),
				byte(x1Hi>>0) < byte(x2Hi>>0), byte(x1Hi>>8) < byte(x2Hi>>8),
				byte(x1Hi>>16) < byte(x2Hi>>16), byte(x1Hi>>24) < byte(x2Hi>>24),
				byte(x1Hi>>32) < byte(x2Hi>>32), byte(x1Hi>>40) < byte(x2Hi>>40),
				byte(x1Hi>>48) < byte(x2Hi>>48), byte(x1Hi>>56) < byte(x2Hi>>56),
			}
		case v128CmpTypeI8x16GtS:
			result = []bool{
				int8(x1Lo>>0) > int8(x2Lo>>0), int8(x1Lo>>8) > int8(x2Lo>>8),
				int8(x1Lo>>16) > int8(x2Lo>>16), int8(x1Lo>>24) > int8(x2Lo>>24),
				int8(x1Lo>>32) > int8(x2Lo>>32), int8(x1Lo>>40) > int8(x2Lo>>40),
				int8(x1Lo>>48) > int8(x2Lo>>48), int8(x1Lo>>56) > int8(x2Lo>>56),
				int8(x1Hi>>0) > int8(x2Hi>>0), int8(x1Hi>>8) > int8(x2Hi>>8),
				int8(x1Hi>>16) > int8(x2Hi>>16), int8(x1Hi>>24) > int8(x2Hi>>24),
				int8(x1Hi>>32) > int8(x2Hi>>32), int8(x1Hi>>40) > int8(x2Hi>>40),
				int8(x1Hi>>48) > int8(x2Hi>>48), int8(x1Hi>>56) > int8(x2Hi>>56),
			}
		case v128CmpTypeI8x16GtU:
			result = []bool{
				byte(x1Lo>>0) > byte(x2Lo>>0), byte(x1Lo>>8) > byte(x2Lo>>8),
				byte(x1Lo>>16) > byte(x2Lo>>16), byte(x1Lo>>24) > byte(x2Lo>>24),
				byte(x1Lo>>32) > byte(x2Lo>>32), byte(x1Lo>>40) > byte(x2Lo>>40),
				byte(x1Lo>>48) > byte(x2Lo>>48), byte(x1Lo>>56) > byte(x2Lo>>56),
				byte(x1Hi>>0) > byte(x2Hi>>0), byte(x1Hi>>8) > byte(x2Hi>>8),
				byte(x1Hi>>16) > byte(x2Hi>>16), byte(x1Hi>>24) > byte(x2Hi>>24),
				byte(x1Hi>>32) > byte(x2Hi>>32), byte(x1Hi>>40) > byte(x2Hi>>40),
				byte(x1Hi>>48) > byte(x2Hi>>48), byte(x1Hi>>56) > byte(x2Hi>>56),
			}
		case v128CmpTypeI8x16LeS:
			result = []bool{
				int8(x1Lo>>0) <= int8(x2Lo>>0), int8(x1Lo>>8) <= int8(x2Lo>>8),
				int8(x1Lo>>16) <= int8(x2Lo>>16), int8(x1Lo>>24) <= int8(x2Lo>>24),
				int8(x1Lo>>32) <= int8(x2Lo>>32), int8(x1Lo>>40) <= int8(x2Lo>>40),
				int8(x1Lo>>48) <= int8(x2Lo>>48), int8(x1Lo>>56) <= int8(x2Lo>>56),
				int8(x1Hi>>0) <= int8(x2Hi>>0), int8(x1Hi>>8) <= int8(x2Hi>>8),
				int8(x1Hi>>16) <= int8(x2Hi>>16), int8(x1Hi>>24) <= int8(x2Hi>>24),
				int8(x1Hi>>32) <= int8(x2Hi>>32), int8(x1Hi>>40) <= int8(x2Hi>>40),
				int8(x1Hi>>48) <= int8(x2Hi>>48), int8(x1Hi>>56) <= int8(x2Hi>>56),
			}
		case v128CmpTypeI8x16LeU:
			result = []bool{
				byte(x1Lo>>0) <= byte(x2Lo>>0), byte(x1Lo>>8) <= byte(x2Lo>>8),
				byte(x1Lo>>16) <= byte(x2Lo>>16), byte(x1Lo>>24) <= byte(x2Lo>>24),
				byte(x1Lo>>32) <= byte(x2Lo>>32), byte(x1Lo>>40) <= byte(x2Lo>>40),
				byte(x1Lo>>48) <= byte(x2Lo>>48), byte(x1Lo>>56) <= byte(x2Lo>>56),
				byte(x1Hi>>0) <= byte(x2Hi>>0), byte(x1Hi>>8) <= byte(x2Hi>>8),
				byte(x1Hi>>16) <= byte(x2Hi>>16), byte(x1Hi>>24) <= byte(x2Hi>>24),
				byte(x1Hi>>32) <= byte(x2Hi>>32), byte(x1Hi>>40) <= byte(x2Hi>>40),
				byte(x1Hi>>48) <= byte(x2Hi>>48), byte(x1Hi>>56) <= byte(x2Hi>>56),
			}
		case v128CmpTypeI8x16GeS:
			result = []bool{
				int8(x1Lo>>0) >= int8(x2Lo>>0), int8(x1Lo>>8) >= int8(x2Lo>>8),
				int8(x1Lo>>16) >= int8(x2Lo>>16), int8(x1Lo>>24) >= int8(x2Lo>>24),
				int8(x1Lo>>32) >= int8(x2Lo>>32), int8(x1Lo>>40) >= int8(x2Lo>>40),
				int8(x1Lo>>48) >= int8(x2Lo>>48), int8(x1Lo>>56) >= int8(x2Lo>>56),
				int8(x1Hi>>0) >= int8(x2Hi>>0), int8(x1Hi>>8) >= int8(x2Hi>>8),
				int8(x1Hi>>16) >= int8(x2Hi>>16), int8(x1Hi>>24) >= int8(x2Hi>>24),
				int8(x1Hi>>32) >= int8(x2Hi>>32), int8(x1Hi>>40) >= int8(x2Hi>>40),
				int8(x1Hi>>48) >= int8(x2Hi>>48), int8(x1Hi>>56) >= int8(x2Hi>>56),
			}
		case v128CmpTypeI8x16GeU:
			result = []bool{
				byte(x1Lo>>0) >= byte(x2Lo>>0), byte(x1Lo>>8) >= byte(x2Lo>>8),
				byte(x1Lo>>16) >= byte(x2Lo>>16), byte(x1Lo>>24) >= byte(x2Lo>>24),
				byte(x1Lo>>32) >= byte(x2Lo>>32), byte(x1Lo>>40) >= byte(x2Lo>>40),
				byte(x1Lo>>48) >= byte(x2Lo>>48), byte(x1Lo>>56) >= byte(x2Lo>>56),
				byte(x1Hi>>0) >= byte(x2Hi>>0), byte(x1Hi>>8) >= byte(x2Hi>>8),
				byte(x1Hi>>16) >= byte(x2Hi>>16), byte(x1Hi>>24) >= byte(x2Hi>>24),
				byte(x1Hi>>32) >= byte(x2Hi>>32), byte(x1Hi>>40) >= byte(x2Hi>>40),
				byte(x1Hi>>48) >= byte(x2Hi>>48), byte(x1Hi>>56) >= byte(x2Hi>>56),
			}
		case v128CmpTypeI16x8Eq:
			result = []bool{
				uint16(x1Lo>>0) == uint16(x2Lo>>0), uint16(x1Lo>>16) == uint16(x2Lo>>16),
				uint16(x1Lo>>32) == uint16(x2Lo>>32), uint16(x1Lo>>48) == uint16(x2Lo>>48),
				uint16(x1Hi>>0) == uint16(x2Hi>>0), uint16(x1Hi>>16) == uint16(x2Hi>>16),
				uint16(x1Hi>>32) == uint16(x2Hi>>32), uint16(x1Hi>>48) == uint16(x2Hi>>48),
			}
		case v128CmpTypeI16x8Ne:
			result = []bool{
				uint16(x1Lo>>0) != uint16(x2Lo>>0), uint16(x1Lo>>16) != uint16(x2Lo>>16),
				uint16(x1Lo>>32) != uint16(x2Lo>>32), uint16(x1Lo>>48) != uint16(x2Lo>>48),
				uint16(x1Hi>>0) != uint16(x2Hi>>0), uint16(x1Hi>>16) != uint16(x2Hi>>16),
				uint16(x1Hi>>32) != uint16(x2Hi>>32), uint16(x1Hi>>48) != uint16(x2Hi>>48),
			}
		case v128CmpTypeI16x8LtS:
			result = []bool{
				int16(x1Lo>>0) < int16(x2Lo>>0), int16(x1Lo>>16) < int16(x2Lo>>16),
				int16(x1Lo>>32) < int16(x2Lo>>32), int16(x1Lo>>48) < int16(x2Lo>>48),
				int16(x1Hi>>0) < int16(x2Hi>>0), int16(x1Hi>>16) < int16(x2Hi>>16),
				int16(x1Hi>>32) < int16(x2Hi>>32), int16(x1Hi>>48) < int16(x2Hi>>48),
			}
		case v128CmpTypeI16x8LtU:
			result = []bool{
				uint16(x1Lo>>0) < uint16(x2Lo>>0), uint16(x1Lo>>16) < uint16(x2Lo>>16),
				uint16(x1Lo>>32) < uint16(x2Lo>>32), uint16(x1Lo>>48) < uint16(x2Lo>>48),
				uint16(x1Hi>>0) < uint16(x2Hi>>0), uint16(x1Hi>>16) < uint16(x2Hi>>16),
				uint16(x1Hi>>32) < uint16(x2Hi>>32), uint16(x1Hi>>48) < uint16(x2Hi>>48),
			}
		case v128CmpTypeI16x8GtS:
			result = []bool{
				int16(x1Lo>>0) > int16(x2Lo>>0), int16(x1Lo>>16) > int16(x2Lo>>16),
				int16(x1Lo>>32) > int16(x2Lo>>32), int16(x1Lo>>48) > int16(x2Lo>>48),
				int16(x1Hi>>0) > int16(x2Hi>>0), int16(x1Hi>>16) > int16(x2Hi>>16),
				int16(x1Hi>>32) > int16(x2Hi>>32), int16(x1Hi>>48) > int16(x2Hi>>48),
			}
		case v128CmpTypeI16x8GtU:
			result = []bool{
				uint16(x1Lo>>0) > uint16(x2Lo>>0), uint16(x1Lo>>16) > uint16(x2Lo>>16),
				uint16(x1Lo>>32) > uint16(x2Lo>>32), uint16(x1Lo>>48) > uint16(x2Lo>>48),
				uint16(x1Hi>>0) > uint16(x2Hi>>0), uint16(x1Hi>>16) > uint16(x2Hi>>16),
				uint16(x1Hi>>32) > uint16(x2Hi>>32), uint16(x1Hi>>48) > uint16(x2Hi>>48),
			}
		case v128CmpTypeI16x8LeS:
			result = []bool{
				int16(x1Lo>>0) <= int16(x2Lo>>0), int16(x1Lo>>16) <= int16(x2Lo>>16),
				int16(x1Lo>>32) <= int16(x2Lo>>32), int16(x1Lo>>48) <= int16(x2Lo>>48),
				int16(x1Hi>>0) <= int16(x2Hi>>0), int16(x1Hi>>16) <= int16(x2Hi>>16),
				int16(x1Hi>>32) <= int16(x2Hi>>32), int16(x1Hi>>48) <= int16(x2Hi>>48),
			}
		case v128CmpTypeI16x8LeU:
			result = []bool{
				uint16(x1Lo>>0) <= uint16(x2Lo>>0), uint16(x1Lo>>16) <= uint16(x2Lo>>16),
				uint16(x1Lo>>32) <= uint16(x2Lo>>32), uint16(x1Lo>>48) <= uint16(x2Lo>>48),
				uint16(x1Hi>>0) <= uint16(x2Hi>>0), uint16(x1Hi>>16) <= uint16(x2Hi>>16),
				uint16(x1Hi>>32) <= uint16(x2Hi>>32), uint16(x1Hi>>48) <= uint16(x2Hi>>48),
			}
		case v128CmpTypeI16x8GeS:
			result = []bool{
				int16(x1Lo>>0) >= int16(x2Lo>>0), int16(x1Lo>>16) >= int16(x2Lo>>16),
				int16(x1Lo>>32) >= int16(x2Lo>>32), int16(x1Lo>>48) >= int16(x2Lo>>48),
				int16(x1Hi>>0) >= int16(x2Hi>>0), int16(x1Hi>>16) >= int16(x2Hi>>16),
				int16(x1Hi>>32) >= int16(x2Hi>>32), int16(x1Hi>>48) >= int16(x2Hi>>48),
			}
		case v128CmpTypeI16x8GeU:
			result = []bool{
				uint16(x1Lo>>0) >= uint16(x2Lo>>0), uint16(x1Lo>>16) >= uint16(x2Lo>>16),
				uint16(x1Lo>>32) >= uint16(x2Lo>>32), uint16(x1Lo>>48) >= uint16(x2Lo>>48),
				uint16(x1Hi>>0) >= uint16(x2Hi>>0), uint16(x1Hi>>16) >= uint16(x2Hi>>16),
				uint16(x1Hi>>32) >= uint16(x2Hi>>32), uint16(x1Hi>>48) >= uint16(x2Hi>>48),
			}
		case v128CmpTypeI32x4Eq:
			result = []bool{
				uint32(x1Lo>>0) == uint32(x2Lo>>0), uint32(x1Lo>>32) == uint32(x2Lo>>32),
				uint32(x1Hi>>0) == uint32(x2Hi>>0), uint32(x1Hi>>32) == uint32(x2Hi>>32),
			}
		case v128CmpTypeI32x4Ne:
			result = []bool{
				uint32(x1Lo>>0) != uint32(x2Lo>>0), uint32(x1Lo>>32) != uint32(x2Lo>>32),
				uint32(x1Hi>>0) != uint32(x2Hi>>0), uint32(x1Hi>>32) != uint32(x2Hi>>32),
			}
		case v128CmpTypeI32x4LtS:
			result = []bool{
				int32(x1Lo>>0) < int32(x2Lo>>0), int32(x1Lo>>32) < int32(x2Lo>>32),
				int32(x1Hi>>0) < int32(x2Hi>>0), int32(x1Hi>>32) < int32(x2Hi>>32),
			}
		case v128CmpTypeI32x4LtU:
			result = []bool{
				uint32(x1Lo>>0) < uint32(x2Lo>>0), uint32(x1Lo>>32) < uint32(x2Lo>>32),
				uint32(x1Hi>>0) < uint32(x2Hi>>0), uint32(x1Hi>>32) < uint32(x2Hi>>32),
			}
		case v128CmpTypeI32x4GtS:
			result = []bool{
				int32(x1Lo>>0) > int32(x2Lo>>0), int32(x1Lo>>32) > int32(x2Lo>>32),
				int32(x1Hi>>0) > int32(x2Hi>>0), int32(x1Hi>>32) > int32(x2Hi>>32),
			}
		case v128CmpTypeI32x4GtU:
			result = []bool{
				uint32(x1Lo>>0) > uint32(x2Lo>>0), uint32(x1Lo>>32) > uint32(x2Lo>>32),
				uint32(x1Hi>>0) > uint32(x2Hi>>0), uint32(x1Hi>>32) > uint32(x2Hi>>32),
			}
		case v128CmpTypeI32x4LeS:
			result = []bool{
				int32(x1Lo>>0) <= int32(x2Lo>>0), int32(x1Lo>>32) <= int32(x2Lo>>32),
				int32(x1Hi>>0) <= int32(x2Hi>>0), int32(x1Hi>>32) <= int32(x2Hi>>32),
			}
		case v128CmpTypeI32x4LeU:
			result = []bool{
				uint32(x1Lo>>0) <= uint32(x2Lo>>0), uint32(x1Lo>>32) <= uint32(x2Lo>>32),
				uint32(x1Hi>>0) <= uint32(x2Hi>>0), uint32(x1Hi>>32) <= uint32(x2Hi>>32),
			}
		case v128CmpTypeI32x4GeS:
			result = []bool{
				int32(x1Lo>>0) >= int32(x2Lo>>0), int32(x1Lo>>32) >= int32(x2Lo>>32),
				int32(x1Hi>>0) >= int32(x2Hi>>0), int32(x1Hi>>32) >= int32(x2Hi>>32),
			}
		case v128CmpTypeI32x4GeU:
			result = []bool{
				uint32(x1Lo>>0) >= uint32(x2Lo>>0), uint32(x1Lo>>32) >= uint32(x2Lo>>32),
				uint32(x1Hi>>0) >= uint32(x2Hi>>0), uint32(x1Hi>>32) >= uint32(x2Hi>>32),
			}
		case v128CmpTypeI64x2Eq:
			result = []bool{x1Lo == x2Lo, x1Hi == x2Hi}
		case v128CmpTypeI64x2Ne:
			result = []bool{x1Lo != x2Lo, x1Hi != x2Hi}
		case v128CmpTypeI64x2LtS:
			result = []bool{int64(x1Lo) < int64(x2Lo), int64(x1Hi) < int64(x2Hi)}
		case v128CmpTypeI64x2GtS:
			result = []bool{int64(x1Lo) > int64(x2Lo), int64(x1Hi) > int64(x2Hi)}
		case v128CmpTypeI64x2LeS:
			result = []bool{int64(x1Lo) <= int64(x2Lo), int64(x1Hi) <= int64(x2Hi)}
		case v128CmpTypeI64x2GeS:
			result = []bool{int64(x1Lo) >= int64(x2Lo), int64(x1Hi) >= int64(x2Hi)}
		case v128CmpTypeF32x4Eq:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) == math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) == math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) == math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) == math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF32x4Ne:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) != math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) != math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) != math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) != math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF32x4Lt:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) < math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) < math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) < math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) < math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF32x4Gt:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) > math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) > math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) > math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) > math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF32x4Le:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) <= math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) <= math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) <= math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) <= math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF32x4Ge:
			result = []bool{
				math.Float32frombits(uint32(x1Lo>>0)) >= math.Float32frombits(uint32(x2Lo>>0)),
				math.Float32frombits(uint32(x1Lo>>32)) >= math.Float32frombits(uint32(x2Lo>>32)),
				math.Float32frombits(uint32(x1Hi>>0)) >= math.Float32frombits(uint32(x2Hi>>0)),
				math.Float32frombits(uint32(x1Hi>>32)) >= math.Float32frombits(uint32(x2Hi>>32)),
			}
		case v128CmpTypeF64x2Eq:
			result = []bool{
				math.Float64frombits(x1Lo) == math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) == math.Float64frombits(x2Hi),
			}
		case v128CmpTypeF64x2Ne:
			result = []bool{
				math.Float64frombits(x1Lo) != math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) != math.Float64frombits(x2Hi),
			}
		case v128CmpTypeF64x2Lt:
			result = []bool{
				math.Float64frombits(x1Lo) < math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) < math.Float64frombits(x2Hi),
			}
		case v128CmpTypeF64x2Gt:
			result = []bool{
				math.Float64frombits(x1Lo) > math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) > math.Float64frombits(x2Hi),
			}
		case v128CmpTypeF64x2Le:
			result = []bool{
				math.Float64frombits(x1Lo) <= math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) <= math.Float64frombits(x2Hi),
			}
		case v128CmpTypeF64x2Ge:
			result = []bool{
				math.Float64frombits(x1Lo) >= math.Float64frombits(x2Lo),
				math.Float64frombits(x1Hi) >= math.Float64frombits(x2Hi),
			}
		}

		var retLo, retHi uint64
		laneNum := len(result)
		switch laneNum {
		case 16:
			for i, b := range result {
				if b {
					if i < 8 {
						retLo |= 0xff << (i * 8)
					} else {
						retHi |= 0xff << ((i - 8) * 8)
					}
				}
			}
		case 8:
			for i, b := range result {
				if b {
					if i < 4 {
						retLo |= 0xffff << (i * 16)
					} else {
						retHi |= 0xffff << ((i - 4) * 16)
					}
				}
			}
		case 4:
			for i, b := range result {
				if b {
					if i < 2 {
						retLo |= 0xffff_ffff << (i * 32)
					} else {
						retHi |= 0xffff_ffff << ((i - 2) * 32)
					}
				}
			}
		case 2:
			if result[0] {
				retLo = ^uint64(0)
			}
			if result[1] {
				retHi = ^uint64(0)
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128AddSat:
		x2hi, x2Lo := popValue(), popValue()
		x1hi, x1Lo := popValue(), popValue()

		var retLo, retHi uint64

		// Lane-wise addition while saturating the overflowing values.
		// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#saturating-integer-addition
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 16; i++ {
				var v, w byte
				if i < 8 {
					v, w = byte(x1Lo>>(i*8)), byte(x2Lo>>(i*8))
				} else {
					v, w = byte(x1hi>>((i-8)*8)), byte(x2hi>>((i-8)*8))
				}

				var uv uint64
				if op.B3 { // signed
					if subbed := int64(int8(v)) + int64(int8(w)); subbed < math.MinInt8 {
						uv = uint64(byte(0x80))
					} else if subbed > math.MaxInt8 {
						uv = uint64(byte(0x7f))
					} else {
						uv = uint64(byte(int8(subbed)))
					}
				} else {
					if subbed := int64(v) + int64(w); subbed < 0 {
						uv = uint64(byte(0))
					} else if subbed > math.MaxUint8 {
						uv = uint64(byte(0xff))
					} else {
						uv = uint64(byte(subbed))
					}
				}

				if i < 8 { // first 8 lanes are on lower 64bits.
					retLo |= uv << (i * 8)
				} else {
					retHi |= uv << ((i - 8) * 8)
				}
			}
		case shapeI16x8:
			for i := 0; i < 8; i++ {
				var v, w uint16
				if i < 4 {
					v, w = uint16(x1Lo>>(i*16)), uint16(x2Lo>>(i*16))
				} else {
					v, w = uint16(x1hi>>((i-4)*16)), uint16(x2hi>>((i-4)*16))
				}

				var uv uint64
				if op.B3 { // signed
					if added := int64(int16(v)) + int64(int16(w)); added < math.MinInt16 {
						uv = uint64(uint16(0x8000))
					} else if added > math.MaxInt16 {
						uv = uint64(uint16(0x7fff))
					} else {
						uv = uint64(uint16(int16(added)))
					}
				} else {
					if added := int64(v) + int64(w); added < 0 {
						uv = uint64(uint16(0))
					} else if added > math.MaxUint16 {
						uv = uint64(uint16(0xffff))
					} else {
						uv = uint64(uint16(added))
					}
				}

				if i < 4 { // first 4 lanes are on lower 64bits.
					retLo |= uv << (i * 16)
				} else {
					retHi |= uv << ((i - 4) * 16)
				}
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128SubSat:
		x2hi, x2Lo := popValue(), popValue()
		x1hi, x1Lo := popValue(), popValue()

		var retLo, retHi uint64

		// Lane-wise subtraction while saturating the overflowing values.
		// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#saturating-integer-subtraction
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 16; i++ {
				var v, w byte
				if i < 8 {
					v, w = byte(x1Lo>>(i*8)), byte(x2Lo>>(i*8))
				} else {
					v, w = byte(x1hi>>((i-8)*8)), byte(x2hi>>((i-8)*8))
				}

				var uv uint64
				if op.B3 { // signed
					if subbed := int64(int8(v)) - int64(int8(w)); subbed < math.MinInt8 {
						uv = uint64(byte(0x80))
					} else if subbed > math.MaxInt8 {
						uv = uint64(byte(0x7f))
					} else {
						uv = uint64(byte(int8(subbed)))
					}
				} else {
					if subbed := int64(v) - int64(w); subbed < 0 {
						uv = uint64(byte(0))
					} else if subbed > math.MaxUint8 {
						uv = uint64(byte(0xff))
					} else {
						uv = uint64(byte(subbed))
					}
				}

				if i < 8 {
					retLo |= uv << (i * 8)
				} else {
					retHi |= uv << ((i - 8) * 8)
				}
			}
		case shapeI16x8:
			for i := 0; i < 8; i++ {
				var v, w uint16
				if i < 4 {
					v, w = uint16(x1Lo>>(i*16)), uint16(x2Lo>>(i*16))
				} else {
					v, w = uint16(x1hi>>((i-4)*16)), uint16(x2hi>>((i-4)*16))
				}

				var uv uint64
				if op.B3 { // signed
					if subbed := int64(int16(v)) - int64(int16(w)); subbed < math.MinInt16 {
						uv = uint64(uint16(0x8000))
					} else if subbed > math.MaxInt16 {
						uv = uint64(uint16(0x7fff))
					} else {
						uv = uint64(uint16(int16(subbed)))
					}
				} else {
					if subbed := int64(v) - int64(w); subbed < 0 {
						uv = uint64(uint16(0))
					} else if subbed > math.MaxUint16 {
						uv = uint64(uint16(0xffff))
					} else {
						uv = uint64(uint16(subbed))
					}
				}

				if i < 4 {
					retLo |= uv << (i * 16)
				} else {
					retHi |= uv << ((i - 4) * 16)
				}
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Mul:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		switch op.B1 {
		case shapeI16x8:
			retHi = uint64(uint16(x1hi)*uint16(x2hi)) | (uint64(uint16(x1hi>>16)*uint16(x2hi>>16)) << 16) |
				(uint64(uint16(x1hi>>32)*uint16(x2hi>>32)) << 32) | (uint64(uint16(x1hi>>48)*uint16(x2hi>>48)) << 48)
			retLo = uint64(uint16(x1lo)*uint16(x2lo)) | (uint64(uint16(x1lo>>16)*uint16(x2lo>>16)) << 16) |
				(uint64(uint16(x1lo>>32)*uint16(x2lo>>32)) << 32) | (uint64(uint16(x1lo>>48)*uint16(x2lo>>48)) << 48)
		case shapeI32x4:
			retHi = uint64(uint32(x1hi)*uint32(x2hi)) | (uint64(uint32(x1hi>>32)*uint32(x2hi>>32)) << 32)
			retLo = uint64(uint32(x1lo)*uint32(x2lo)) | (uint64(uint32(x1lo>>32)*uint32(x2lo>>32)) << 32)
		case shapeI64x2:
			retHi = x1hi * x2hi
			retLo = x1lo * x2lo
		case shapeF32x4:
			retHi = mulFloat32bits(uint32(x1hi), uint32(x2hi)) | mulFloat32bits(uint32(x1hi>>32), uint32(x2hi>>32))<<32
			retLo = mulFloat32bits(uint32(x1lo), uint32(x2lo)) | mulFloat32bits(uint32(x1lo>>32), uint32(x2lo>>32))<<32
		case shapeF64x2:
			retHi = math.Float64bits(math.Float64frombits(x1hi) * math.Float64frombits(x2hi))
			retLo = math.Float64bits(math.Float64frombits(x1lo) * math.Float64frombits(x2lo))
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Div:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		if op.B1 == shapeF64x2 {
			retHi = math.Float64bits(math.Float64frombits(x1hi) / math.Float64frombits(x2hi))
			retLo = math.Float64bits(math.Float64frombits(x1lo) / math.Float64frombits(x2lo))
		} else {
			retHi = divFloat32bits(uint32(x1hi), uint32(x2hi)) | divFloat32bits(uint32(x1hi>>32), uint32(x2hi>>32))<<32
			retLo = divFloat32bits(uint32(x1lo), uint32(x2lo)) | divFloat32bits(uint32(x1lo>>32), uint32(x2lo>>32))<<32
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Neg:
		hi, lo := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			lo = uint64(-byte(lo)) | (uint64(-byte(lo>>8)) << 8) |
				(uint64(-byte(lo>>16)) << 16) | (uint64(-byte(lo>>24)) << 24) |
				(uint64(-byte(lo>>32)) << 32) | (uint64(-byte(lo>>40)) << 40) |
				(uint64(-byte(lo>>48)) << 48) | (uint64(-byte(lo>>56)) << 56)
			hi = uint64(-byte(hi)) | (uint64(-byte(hi>>8)) << 8) |
				(uint64(-byte(hi>>16)) << 16) | (uint64(-byte(hi>>24)) << 24) |
				(uint64(-byte(hi>>32)) << 32) | (uint64(-byte(hi>>40)) << 40) |
				(uint64(-byte(hi>>48)) << 48) | (uint64(-byte(hi>>56)) << 56)
		case shapeI16x8:
			hi = uint64(-uint16(hi)) | (uint64(-uint16(hi>>16)) << 16) |
				(uint64(-uint16(hi>>32)) << 32) | (uint64(-uint16(hi>>48)) << 48)
			lo = uint64(-uint16(lo)) | (uint64(-uint16(lo>>16)) << 16) |
				(uint64(-uint16(lo>>32)) << 32) | (uint64(-uint16(lo>>48)) << 48)
		case shapeI32x4:
			hi = uint64(-uint32(hi)) | (uint64(-uint32(hi>>32)) << 32)
			lo = uint64(-uint32(lo)) | (uint64(-uint32(lo>>32)) << 32)
		case shapeI64x2:
			hi = -hi
			lo = -lo
		case shapeF32x4:
			hi = uint64(math.Float32bits(-math.Float32frombits(uint32(hi)))) |
				(uint64(math.Float32bits(-math.Float32frombits(uint32(hi>>32)))) << 32)
			lo = uint64(math.Float32bits(-math.Float32frombits(uint32(lo)))) |
				(uint64(math.Float32bits(-math.Float32frombits(uint32(lo>>32)))) << 32)
		case shapeF64x2:
			hi = math.Float64bits(-math.Float64frombits(hi))
			lo = math.Float64bits(-math.Float64frombits(lo))
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Sqrt:
		hi, lo := popValue(), popValue()
		if op.B1 == shapeF64x2 {
			hi = math.Float64bits(math.Sqrt(math.Float64frombits(hi)))
			lo = math.Float64bits(math.Sqrt(math.Float64frombits(lo)))
		} else {
			hi = uint64(math.Float32bits(float32(math.Sqrt(float64(math.Float32frombits(uint32(hi))))))) |
				(uint64(math.Float32bits(float32(math.Sqrt(float64(math.Float32frombits(uint32(hi>>32))))))) << 32)
			lo = uint64(math.Float32bits(float32(math.Sqrt(float64(math.Float32frombits(uint32(lo))))))) |
				(uint64(math.Float32bits(float32(math.Sqrt(float64(math.Float32frombits(uint32(lo>>32))))))) << 32)
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Abs:
		hi, lo := popValue(), popValue()
		switch op.B1 {
		case shapeI8x16:
			lo = uint64(i8Abs(byte(lo))) | (uint64(i8Abs(byte(lo>>8))) << 8) |
				(uint64(i8Abs(byte(lo>>16))) << 16) | (uint64(i8Abs(byte(lo>>24))) << 24) |
				(uint64(i8Abs(byte(lo>>32))) << 32) | (uint64(i8Abs(byte(lo>>40))) << 40) |
				(uint64(i8Abs(byte(lo>>48))) << 48) | (uint64(i8Abs(byte(lo>>56))) << 56)
			hi = uint64(i8Abs(byte(hi))) | (uint64(i8Abs(byte(hi>>8))) << 8) |
				(uint64(i8Abs(byte(hi>>16))) << 16) | (uint64(i8Abs(byte(hi>>24))) << 24) |
				(uint64(i8Abs(byte(hi>>32))) << 32) | (uint64(i8Abs(byte(hi>>40))) << 40) |
				(uint64(i8Abs(byte(hi>>48))) << 48) | (uint64(i8Abs(byte(hi>>56))) << 56)
		case shapeI16x8:
			hi = uint64(i16Abs(uint16(hi))) | (uint64(i16Abs(uint16(hi>>16))) << 16) |
				(uint64(i16Abs(uint16(hi>>32))) << 32) | (uint64(i16Abs(uint16(hi>>48))) << 48)
			lo = uint64(i16Abs(uint16(lo))) | (uint64(i16Abs(uint16(lo>>16))) << 16) |
				(uint64(i16Abs(uint16(lo>>32))) << 32) | (uint64(i16Abs(uint16(lo>>48))) << 48)
		case shapeI32x4:
			hi = uint64(i32Abs(uint32(hi))) | (uint64(i32Abs(uint32(hi>>32))) << 32)
			lo = uint64(i32Abs(uint32(lo))) | (uint64(i32Abs(uint32(lo>>32))) << 32)
		case shapeI64x2:
			if int64(hi) < 0 {
				hi = -hi
			}
			if int64(lo) < 0 {
				lo = -lo
			}
		case shapeF32x4:
			hi = hi &^ (1<<31 | 1<<63)
			lo = lo &^ (1<<31 | 1<<63)
		case shapeF64x2:
			hi = hi &^ (1 << 63)
			lo = lo &^ (1 << 63)
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Popcnt:
		hi, lo := popValue(), popValue()
		var retLo, retHi uint64
		for i := 0; i < 16; i++ {
			var v byte
			if i < 8 {
				v = byte(lo >> (i * 8))
			} else {
				v = byte(hi >> ((i - 8) * 8))
			}

			var cnt uint64
			for i := 0; i < 8; i++ {
				if (v>>i)&0b1 != 0 {
					cnt++
				}
			}

			if i < 8 {
				retLo |= cnt << (i * 8)
			} else {
				retHi |= cnt << ((i - 8) * 8)
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Min:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		switch op.B1 {
		case shapeI8x16:
			if op.B3 { // signed
				retLo = uint64(i8MinS(uint8(x1lo>>8), uint8(x2lo>>8)))<<8 | uint64(i8MinS(uint8(x1lo), uint8(x2lo))) |
					uint64(i8MinS(uint8(x1lo>>24), uint8(x2lo>>24)))<<24 | uint64(i8MinS(uint8(x1lo>>16), uint8(x2lo>>16)))<<16 |
					uint64(i8MinS(uint8(x1lo>>40), uint8(x2lo>>40)))<<40 | uint64(i8MinS(uint8(x1lo>>32), uint8(x2lo>>32)))<<32 |
					uint64(i8MinS(uint8(x1lo>>56), uint8(x2lo>>56)))<<56 | uint64(i8MinS(uint8(x1lo>>48), uint8(x2lo>>48)))<<48
				retHi = uint64(i8MinS(uint8(x1hi>>8), uint8(x2hi>>8)))<<8 | uint64(i8MinS(uint8(x1hi), uint8(x2hi))) |
					uint64(i8MinS(uint8(x1hi>>24), uint8(x2hi>>24)))<<24 | uint64(i8MinS(uint8(x1hi>>16), uint8(x2hi>>16)))<<16 |
					uint64(i8MinS(uint8(x1hi>>40), uint8(x2hi>>40)))<<40 | uint64(i8MinS(uint8(x1hi>>32), uint8(x2hi>>32)))<<32 |
					uint64(i8MinS(uint8(x1hi>>56), uint8(x2hi>>56)))<<56 | uint64(i8MinS(uint8(x1hi>>48), uint8(x2hi>>48)))<<48
			} else {
				retLo = uint64(i8MinU(uint8(x1lo>>8), uint8(x2lo>>8)))<<8 | uint64(i8MinU(uint8(x1lo), uint8(x2lo))) |
					uint64(i8MinU(uint8(x1lo>>24), uint8(x2lo>>24)))<<24 | uint64(i8MinU(uint8(x1lo>>16), uint8(x2lo>>16)))<<16 |
					uint64(i8MinU(uint8(x1lo>>40), uint8(x2lo>>40)))<<40 | uint64(i8MinU(uint8(x1lo>>32), uint8(x2lo>>32)))<<32 |
					uint64(i8MinU(uint8(x1lo>>56), uint8(x2lo>>56)))<<56 | uint64(i8MinU(uint8(x1lo>>48), uint8(x2lo>>48)))<<48
				retHi = uint64(i8MinU(uint8(x1hi>>8), uint8(x2hi>>8)))<<8 | uint64(i8MinU(uint8(x1hi), uint8(x2hi))) |
					uint64(i8MinU(uint8(x1hi>>24), uint8(x2hi>>24)))<<24 | uint64(i8MinU(uint8(x1hi>>16), uint8(x2hi>>16)))<<16 |
					uint64(i8MinU(uint8(x1hi>>40), uint8(x2hi>>40)))<<40 | uint64(i8MinU(uint8(x1hi>>32), uint8(x2hi>>32)))<<32 |
					uint64(i8MinU(uint8(x1hi>>56), uint8(x2hi>>56)))<<56 | uint64(i8MinU(uint8(x1hi>>48), uint8(x2hi>>48)))<<48
			}
		case shapeI16x8:
			if op.B3 { // signed
				retLo = uint64(i16MinS(uint16(x1lo), uint16(x2lo))) |
					uint64(i16MinS(uint16(x1lo>>16), uint16(x2lo>>16)))<<16 |
					uint64(i16MinS(uint16(x1lo>>32), uint16(x2lo>>32)))<<32 |
					uint64(i16MinS(uint16(x1lo>>48), uint16(x2lo>>48)))<<48
				retHi = uint64(i16MinS(uint16(x1hi), uint16(x2hi))) |
					uint64(i16MinS(uint16(x1hi>>16), uint16(x2hi>>16)))<<16 |
					uint64(i16MinS(uint16(x1hi>>32), uint16(x2hi>>32)))<<32 |
					uint64(i16MinS(uint16(x1hi>>48), uint16(x2hi>>48)))<<48
			} else {
				retLo = uint64(i16MinU(uint16(x1lo), uint16(x2lo))) |
					uint64(i16MinU(uint16(x1lo>>16), uint16(x2lo>>16)))<<16 |
					uint64(i16MinU(uint16(x1lo>>32), uint16(x2lo>>32)))<<32 |
					uint64(i16MinU(uint16(x1lo>>48), uint16(x2lo>>48)))<<48
				retHi = uint64(i16MinU(uint16(x1hi), uint16(x2hi))) |
					uint64(i16MinU(uint16(x1hi>>16), uint16(x2hi>>16)))<<16 |
					uint64(i16MinU(uint16(x1hi>>32), uint16(x2hi>>32)))<<32 |
					uint64(i16MinU(uint16(x1hi>>48), uint16(x2hi>>48)))<<48
			}
		case shapeI32x4:
			if op.B3 { // signed
				retLo = uint64(i32MinS(uint32(x1lo), uint32(x2lo))) |
					uint64(i32MinS(uint32(x1lo>>32), uint32(x2lo>>32)))<<32
				retHi = uint64(i32MinS(uint32(x1hi), uint32(x2hi))) |
					uint64(i32MinS(uint32(x1hi>>32), uint32(x2hi>>32)))<<32
			} else {
				retLo = uint64(i32MinU(uint32(x1lo), uint32(x2lo))) |
					uint64(i32MinU(uint32(x1lo>>32), uint32(x2lo>>32)))<<32
				retHi = uint64(i32MinU(uint32(x1hi), uint32(x2hi))) |
					uint64(i32MinU(uint32(x1hi>>32), uint32(x2hi>>32)))<<32
			}
		case shapeF32x4:
			retHi = wasmCompatMin32bits(uint32(x1hi), uint32(x2hi)) |
				wasmCompatMin32bits(uint32(x1hi>>32), uint32(x2hi>>32))<<32
			retLo = wasmCompatMin32bits(uint32(x1lo), uint32(x2lo)) |
				wasmCompatMin32bits(uint32(x1lo>>32), uint32(x2lo>>32))<<32
		case shapeF64x2:
			retHi = math.Float64bits(moremath.WasmCompatMin64(
				math.Float64frombits(x1hi),
				math.Float64frombits(x2hi),
			))
			retLo = math.Float64bits(moremath.WasmCompatMin64(
				math.Float64frombits(x1lo),
				math.Float64frombits(x2lo),
			))
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Max:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		switch op.B1 {
		case shapeI8x16:
			if op.B3 { // signed
				retLo = uint64(i8MaxS(uint8(x1lo>>8), uint8(x2lo>>8)))<<8 | uint64(i8MaxS(uint8(x1lo), uint8(x2lo))) |
					uint64(i8MaxS(uint8(x1lo>>24), uint8(x2lo>>24)))<<24 | uint64(i8MaxS(uint8(x1lo>>16), uint8(x2lo>>16)))<<16 |
					uint64(i8MaxS(uint8(x1lo>>40), uint8(x2lo>>40)))<<40 | uint64(i8MaxS(uint8(x1lo>>32), uint8(x2lo>>32)))<<32 |
					uint64(i8MaxS(uint8(x1lo>>56), uint8(x2lo>>56)))<<56 | uint64(i8MaxS(uint8(x1lo>>48), uint8(x2lo>>48)))<<48
				retHi = uint64(i8MaxS(uint8(x1hi>>8), uint8(x2hi>>8)))<<8 | uint64(i8MaxS(uint8(x1hi), uint8(x2hi))) |
					uint64(i8MaxS(uint8(x1hi>>24), uint8(x2hi>>24)))<<24 | uint64(i8MaxS(uint8(x1hi>>16), uint8(x2hi>>16)))<<16 |
					uint64(i8MaxS(uint8(x1hi>>40), uint8(x2hi>>40)))<<40 | uint64(i8MaxS(uint8(x1hi>>32), uint8(x2hi>>32)))<<32 |
					uint64(i8MaxS(uint8(x1hi>>56), uint8(x2hi>>56)))<<56 | uint64(i8MaxS(uint8(x1hi>>48), uint8(x2hi>>48)))<<48
			} else {
				retLo = uint64(i8MaxU(uint8(x1lo>>8), uint8(x2lo>>8)))<<8 | uint64(i8MaxU(uint8(x1lo), uint8(x2lo))) |
					uint64(i8MaxU(uint8(x1lo>>24), uint8(x2lo>>24)))<<24 | uint64(i8MaxU(uint8(x1lo>>16), uint8(x2lo>>16)))<<16 |
					uint64(i8MaxU(uint8(x1lo>>40), uint8(x2lo>>40)))<<40 | uint64(i8MaxU(uint8(x1lo>>32), uint8(x2lo>>32)))<<32 |
					uint64(i8MaxU(uint8(x1lo>>56), uint8(x2lo>>56)))<<56 | uint64(i8MaxU(uint8(x1lo>>48), uint8(x2lo>>48)))<<48
				retHi = uint64(i8MaxU(uint8(x1hi>>8), uint8(x2hi>>8)))<<8 | uint64(i8MaxU(uint8(x1hi), uint8(x2hi))) |
					uint64(i8MaxU(uint8(x1hi>>24), uint8(x2hi>>24)))<<24 | uint64(i8MaxU(uint8(x1hi>>16), uint8(x2hi>>16)))<<16 |
					uint64(i8MaxU(uint8(x1hi>>40), uint8(x2hi>>40)))<<40 | uint64(i8MaxU(uint8(x1hi>>32), uint8(x2hi>>32)))<<32 |
					uint64(i8MaxU(uint8(x1hi>>56), uint8(x2hi>>56)))<<56 | uint64(i8MaxU(uint8(x1hi>>48), uint8(x2hi>>48)))<<48
			}
		case shapeI16x8:
			if op.B3 { // signed
				retLo = uint64(i16MaxS(uint16(x1lo), uint16(x2lo))) |
					uint64(i16MaxS(uint16(x1lo>>16), uint16(x2lo>>16)))<<16 |
					uint64(i16MaxS(uint16(x1lo>>32), uint16(x2lo>>32)))<<32 |
					uint64(i16MaxS(uint16(x1lo>>48), uint16(x2lo>>48)))<<48
				retHi = uint64(i16MaxS(uint16(x1hi), uint16(x2hi))) |
					uint64(i16MaxS(uint16(x1hi>>16), uint16(x2hi>>16)))<<16 |
					uint64(i16MaxS(uint16(x1hi>>32), uint16(x2hi>>32)))<<32 |
					uint64(i16MaxS(uint16(x1hi>>48), uint16(x2hi>>48)))<<48
			} else {
				retLo = uint64(i16MaxU(uint16(x1lo), uint16(x2lo))) |
					uint64(i16MaxU(uint16(x1lo>>16), uint16(x2lo>>16)))<<16 |
					uint64(i16MaxU(uint16(x1lo>>32), uint16(x2lo>>32)))<<32 |
					uint64(i16MaxU(uint16(x1lo>>48), uint16(x2lo>>48)))<<48
				retHi = uint64(i16MaxU(uint16(x1hi), uint16(x2hi))) |
					uint64(i16MaxU(uint16(x1hi>>16), uint16(x2hi>>16)))<<16 |
					uint64(i16MaxU(uint16(x1hi>>32), uint16(x2hi>>32)))<<32 |
					uint64(i16MaxU(uint16(x1hi>>48), uint16(x2hi>>48)))<<48
			}
		case shapeI32x4:
			if op.B3 { // signed
				retLo = uint64(i32MaxS(uint32(x1lo), uint32(x2lo))) |
					uint64(i32MaxS(uint32(x1lo>>32), uint32(x2lo>>32)))<<32
				retHi = uint64(i32MaxS(uint32(x1hi), uint32(x2hi))) |
					uint64(i32MaxS(uint32(x1hi>>32), uint32(x2hi>>32)))<<32
			} else {
				retLo = uint64(i32MaxU(uint32(x1lo), uint32(x2lo))) |
					uint64(i32MaxU(uint32(x1lo>>32), uint32(x2lo>>32)))<<32
				retHi = uint64(i32MaxU(uint32(x1hi), uint32(x2hi))) |
					uint64(i32MaxU(uint32(x1hi>>32), uint32(x2hi>>32)))<<32
			}
		case shapeF32x4:
			retHi = wasmCompatMax32bits(uint32(x1hi), uint32(x2hi)) |
				wasmCompatMax32bits(uint32(x1hi>>32), uint32(x2hi>>32))<<32
			retLo = wasmCompatMax32bits(uint32(x1lo), uint32(x2lo)) |
				wasmCompatMax32bits(uint32(x1lo>>32), uint32(x2lo>>32))<<32
		case shapeF64x2:
			retHi = math.Float64bits(moremath.WasmCompatMax64(
				math.Float64frombits(x1hi),
				math.Float64frombits(x2hi),
			))
			retLo = math.Float64bits(moremath.WasmCompatMax64(
				math.Float64frombits(x1lo),
				math.Float64frombits(x2lo),
			))
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128AvgrU:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		switch op.B1 {
		case shapeI8x16:
			retLo = uint64(i8RoundingAverage(uint8(x1lo>>8), uint8(x2lo>>8)))<<8 | uint64(i8RoundingAverage(uint8(x1lo), uint8(x2lo))) |
				uint64(i8RoundingAverage(uint8(x1lo>>24), uint8(x2lo>>24)))<<24 | uint64(i8RoundingAverage(uint8(x1lo>>16), uint8(x2lo>>16)))<<16 |
				uint64(i8RoundingAverage(uint8(x1lo>>40), uint8(x2lo>>40)))<<40 | uint64(i8RoundingAverage(uint8(x1lo>>32), uint8(x2lo>>32)))<<32 |
				uint64(i8RoundingAverage(uint8(x1lo>>56), uint8(x2lo>>56)))<<56 | uint64(i8RoundingAverage(uint8(x1lo>>48), uint8(x2lo>>48)))<<48
			retHi = uint64(i8RoundingAverage(uint8(x1hi>>8), uint8(x2hi>>8)))<<8 | uint64(i8RoundingAverage(uint8(x1hi), uint8(x2hi))) |
				uint64(i8RoundingAverage(uint8(x1hi>>24), uint8(x2hi>>24)))<<24 | uint64(i8RoundingAverage(uint8(x1hi>>16), uint8(x2hi>>16)))<<16 |
				uint64(i8RoundingAverage(uint8(x1hi>>40), uint8(x2hi>>40)))<<40 | uint64(i8RoundingAverage(uint8(x1hi>>32), uint8(x2hi>>32)))<<32 |
				uint64(i8RoundingAverage(uint8(x1hi>>56), uint8(x2hi>>56)))<<56 | uint64(i8RoundingAverage(uint8(x1hi>>48), uint8(x2hi>>48)))<<48
		case shapeI16x8:
			retLo = uint64(i16RoundingAverage(uint16(x1lo), uint16(x2lo))) |
				uint64(i16RoundingAverage(uint16(x1lo>>16), uint16(x2lo>>16)))<<16 |
				uint64(i16RoundingAverage(uint16(x1lo>>32), uint16(x2lo>>32)))<<32 |
				uint64(i16RoundingAverage(uint16(x1lo>>48), uint16(x2lo>>48)))<<48
			retHi = uint64(i16RoundingAverage(uint16(x1hi), uint16(x2hi))) |
				uint64(i16RoundingAverage(uint16(x1hi>>16), uint16(x2hi>>16)))<<16 |
				uint64(i16RoundingAverage(uint16(x1hi>>32), uint16(x2hi>>32)))<<32 |
				uint64(i16RoundingAverage(uint16(x1hi>>48), uint16(x2hi>>48)))<<48
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Pmin:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		if op.B1 == shapeF32x4 {
			if flt32(math.Float32frombits(uint32(x2lo)), math.Float32frombits(uint32(x1lo))) {
				retLo = x2lo & 0x00000000_ffffffff
			} else {
				retLo = x1lo & 0x00000000_ffffffff
			}
			if flt32(math.Float32frombits(uint32(x2lo>>32)), math.Float32frombits(uint32(x1lo>>32))) {
				retLo |= x2lo & 0xffffffff_00000000
			} else {
				retLo |= x1lo & 0xffffffff_00000000
			}
			if flt32(math.Float32frombits(uint32(x2hi)), math.Float32frombits(uint32(x1hi))) {
				retHi = x2hi & 0x00000000_ffffffff
			} else {
				retHi = x1hi & 0x00000000_ffffffff
			}
			if flt32(math.Float32frombits(uint32(x2hi>>32)), math.Float32frombits(uint32(x1hi>>32))) {
				retHi |= x2hi & 0xffffffff_00000000
			} else {
				retHi |= x1hi & 0xffffffff_00000000
			}
		} else {
			if flt64(math.Float64frombits(x2lo), math.Float64frombits(x1lo)) {
				retLo = x2lo
			} else {
				retLo = x1lo
			}
			if flt64(math.Float64frombits(x2hi), math.Float64frombits(x1hi)) {
				retHi = x2hi
			} else {
				retHi = x1hi
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Pmax:
		x2hi, x2lo := popValue(), popValue()
		x1hi, x1lo := popValue(), popValue()
		var retLo, retHi uint64
		if op.B1 == shapeF32x4 {
			if flt32(math.Float32frombits(uint32(x1lo)), math.Float32frombits(uint32(x2lo))) {
				retLo = x2lo & 0x00000000_ffffffff
			} else {
				retLo = x1lo & 0x00000000_ffffffff
			}
			if flt32(math.Float32frombits(uint32(x1lo>>32)), math.Float32frombits(uint32(x2lo>>32))) {
				retLo |= x2lo & 0xffffffff_00000000
			} else {
				retLo |= x1lo & 0xffffffff_00000000
			}
			if flt32(math.Float32frombits(uint32(x1hi)), math.Float32frombits(uint32(x2hi))) {
				retHi = x2hi & 0x00000000_ffffffff
			} else {
				retHi = x1hi & 0x00000000_ffffffff
			}
			if flt32(math.Float32frombits(uint32(x1hi>>32)), math.Float32frombits(uint32(x2hi>>32))) {
				retHi |= x2hi & 0xffffffff_00000000
			} else {
				retHi |= x1hi & 0xffffffff_00000000
			}
		} else {
			if flt64(math.Float64frombits(x1lo), math.Float64frombits(x2lo)) {
				retLo = x2lo
			} else {
				retLo = x1lo
			}
			if flt64(math.Float64frombits(x1hi), math.Float64frombits(x2hi)) {
				retHi = x2hi
			} else {
				retHi = x1hi
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Ceil:
		hi, lo := popValue(), popValue()
		if op.B1 == shapeF32x4 {
			lo = uint64(math.Float32bits(moremath.WasmCompatCeilF32(math.Float32frombits(uint32(lo))))) |
				(uint64(math.Float32bits(moremath.WasmCompatCeilF32(math.Float32frombits(uint32(lo>>32))))) << 32)
			hi = uint64(math.Float32bits(moremath.WasmCompatCeilF32(math.Float32frombits(uint32(hi))))) |
				(uint64(math.Float32bits(moremath.WasmCompatCeilF32(math.Float32frombits(uint32(hi>>32))))) << 32)
		} else {
			lo = math.Float64bits(moremath.WasmCompatCeilF64(math.Float64frombits(lo)))
			hi = math.Float64bits(moremath.WasmCompatCeilF64(math.Float64frombits(hi)))
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Floor:
		hi, lo := popValue(), popValue()
		if op.B1 == shapeF32x4 {
			lo = uint64(math.Float32bits(moremath.WasmCompatFloorF32(math.Float32frombits(uint32(lo))))) |
				(uint64(math.Float32bits(moremath.WasmCompatFloorF32(math.Float32frombits(uint32(lo>>32))))) << 32)
			hi = uint64(math.Float32bits(moremath.WasmCompatFloorF32(math.Float32frombits(uint32(hi))))) |
				(uint64(math.Float32bits(moremath.WasmCompatFloorF32(math.Float32frombits(uint32(hi>>32))))) << 32)
		} else {
			lo = math.Float64bits(moremath.WasmCompatFloorF64(math.Float64frombits(lo)))
			hi = math.Float64bits(moremath.WasmCompatFloorF64(math.Float64frombits(hi)))
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Trunc:
		hi, lo := popValue(), popValue()
		if op.B1 == shapeF32x4 {
			lo = uint64(math.Float32bits(moremath.WasmCompatTruncF32(math.Float32frombits(uint32(lo))))) |
				(uint64(math.Float32bits(moremath.WasmCompatTruncF32(math.Float32frombits(uint32(lo>>32))))) << 32)
			hi = uint64(math.Float32bits(moremath.WasmCompatTruncF32(math.Float32frombits(uint32(hi))))) |
				(uint64(math.Float32bits(moremath.WasmCompatTruncF32(math.Float32frombits(uint32(hi>>32))))) << 32)
		} else {
			lo = math.Float64bits(moremath.WasmCompatTruncF64(math.Float64frombits(lo)))
			hi = math.Float64bits(moremath.WasmCompatTruncF64(math.Float64frombits(hi)))
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Nearest:
		hi, lo := popValue(), popValue()
		if op.B1 == shapeF32x4 {
			lo = uint64(math.Float32bits(moremath.WasmCompatNearestF32(math.Float32frombits(uint32(lo))))) |
				(uint64(math.Float32bits(moremath.WasmCompatNearestF32(math.Float32frombits(uint32(lo>>32))))) << 32)
			hi = uint64(math.Float32bits(moremath.WasmCompatNearestF32(math.Float32frombits(uint32(hi))))) |
				(uint64(math.Float32bits(moremath.WasmCompatNearestF32(math.Float32frombits(uint32(hi>>32))))) << 32)
		} else {
			lo = math.Float64bits(moremath.WasmCompatNearestF64(math.Float64frombits(lo)))
			hi = math.Float64bits(moremath.WasmCompatNearestF64(math.Float64frombits(hi)))
		}
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128Extend:
		hi, lo := popValue(), popValue()
		var origin uint64
		if op.B3 { // use lower 64 bits
			origin = lo
		} else {
			origin = hi
		}

		signed := op.B2 == 1

		var retHi, retLo uint64
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 8; i++ {
				v8 := byte(origin >> (i * 8))

				var v16 uint16
				if signed {
					v16 = uint16(int8(v8))
				} else {
					v16 = uint16(v8)
				}

				if i < 4 {
					retLo |= uint64(v16) << (i * 16)
				} else {
					retHi |= uint64(v16) << ((i - 4) * 16)
				}
			}
		case shapeI16x8:
			for i := 0; i < 4; i++ {
				v16 := uint16(origin >> (i * 16))

				var v32 uint32
				if signed {
					v32 = uint32(int16(v16))
				} else {
					v32 = uint32(v16)
				}

				if i < 2 {
					retLo |= uint64(v32) << (i * 32)
				} else {
					retHi |= uint64(v32) << ((i - 2) * 32)
				}
			}
		case shapeI32x4:
			v32Lo := uint32(origin)
			v32Hi := uint32(origin >> 32)
			if signed {
				retLo = uint64(int32(v32Lo))
				retHi = uint64(int32(v32Hi))
			} else {
				retLo = uint64(v32Lo)
				retHi = uint64(v32Hi)
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128ExtMul:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		var x1, x2 uint64
		if op.B3 { // use lower 64 bits
			x1, x2 = x1Lo, x2Lo
		} else {
			x1, x2 = x1Hi, x2Hi
		}

		signed := op.B2 == 1

		var retLo, retHi uint64
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 8; i++ {
				v1, v2 := byte(x1>>(i*8)), byte(x2>>(i*8))

				var v16 uint16
				if signed {
					v16 = uint16(int16(int8(v1)) * int16(int8(v2)))
				} else {
					v16 = uint16(v1) * uint16(v2)
				}

				if i < 4 {
					retLo |= uint64(v16) << (i * 16)
				} else {
					retHi |= uint64(v16) << ((i - 4) * 16)
				}
			}
		case shapeI16x8:
			for i := 0; i < 4; i++ {
				v1, v2 := uint16(x1>>(i*16)), uint16(x2>>(i*16))

				var v32 uint32
				if signed {
					v32 = uint32(int32(int16(v1)) * int32(int16(v2)))
				} else {
					v32 = uint32(v1) * uint32(v2)
				}

				if i < 2 {
					retLo |= uint64(v32) << (i * 32)
				} else {
					retHi |= uint64(v32) << ((i - 2) * 32)
				}
			}
		case shapeI32x4:
			v1Lo, v2Lo := uint32(x1), uint32(x2)
			v1Hi, v2Hi := uint32(x1>>32), uint32(x2>>32)
			if signed {
				retLo = uint64(int64(int32(v1Lo)) * int64(int32(v2Lo)))
				retHi = uint64(int64(int32(v1Hi)) * int64(int32(v2Hi)))
			} else {
				retLo = uint64(v1Lo) * uint64(v2Lo)
				retHi = uint64(v1Hi) * uint64(v2Hi)
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Q15mulrSatS:
		x2hi, x2Lo := popValue(), popValue()
		x1hi, x1Lo := popValue(), popValue()
		var retLo, retHi uint64
		for i := 0; i < 8; i++ {
			var v, w int16
			if i < 4 {
				v, w = int16(uint16(x1Lo>>(i*16))), int16(uint16(x2Lo>>(i*16)))
			} else {
				v, w = int16(uint16(x1hi>>((i-4)*16))), int16(uint16(x2hi>>((i-4)*16)))
			}

			var uv uint64
			// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#saturating-integer-q-format-rounding-multiplication
			if calc := ((int32(v) * int32(w)) + 0x4000) >> 15; calc < math.MinInt16 {
				uv = uint64(uint16(0x8000))
			} else if calc > math.MaxInt16 {
				uv = uint64(uint16(0x7fff))
			} else {
				uv = uint64(uint16(int16(calc)))
			}

			if i < 4 {
				retLo |= uv << (i * 16)
			} else {
				retHi |= uv << ((i - 4) * 16)
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128ExtAddPairwise:
		hi, lo := popValue(), popValue()

		signed := op.B3

		var retLo, retHi uint64
		switch op.B1 {
		case shapeI8x16:
			for i := 0; i < 8; i++ {
				var v1, v2 byte
				if i < 4 {
					v1, v2 = byte(lo>>((i*2)*8)), byte(lo>>((i*2+1)*8))
				} else {
					v1, v2 = byte(hi>>(((i-4)*2)*8)), byte(hi>>(((i-4)*2+1)*8))
				}

				var v16 uint16
				if signed {
					v16 = uint16(int16(int8(v1)) + int16(int8(v2)))
				} else {
					v16 = uint16(v1) + uint16(v2)
				}

				if i < 4 {
					retLo |= uint64(v16) << (i * 16)
				} else {
					retHi |= uint64(v16) << ((i - 4) * 16)
				}
			}
		case shapeI16x8:
			for i := 0; i < 4; i++ {
				var v1, v2 uint16
				if i < 2 {
					v1, v2 = uint16(lo>>((i*2)*16)), uint16(lo>>((i*2+1)*16))
				} else {
					v1, v2 = uint16(hi>>(((i-2)*2)*16)), uint16(hi>>(((i-2)*2+1)*16))
				}

				var v32 uint32
				if signed {
					v32 = uint32(int32(int16(v1)) + int32(int16(v2)))
				} else {
					v32 = uint32(v1) + uint32(v2)
				}

				if i < 2 {
					retLo |= uint64(v32) << (i * 32)
				} else {
					retHi |= uint64(v32) << ((i - 2) * 32)
				}
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128FloatPromote:
		_, toPromote := popValue(), popValue()
		ce.pushValue(math.Float64bits(float64(math.Float32frombits(uint32(toPromote)))))
		ce.pushValue(math.Float64bits(float64(math.Float32frombits(uint32(toPromote >> 32)))))
	case operationKindV128FloatDemote:
		hi, lo := popValue(), popValue()
		ce.pushValue(
			uint64(math.Float32bits(float32(math.Float64frombits(lo)))) |
				(uint64(math.Float32bits(float32(math.Float64frombits(hi)))) << 32),
		)
		ce.pushValue(0)
	case operationKindV128FConvertFromI:
		hi, lo := popValue(), popValue()
		v1, v2, v3, v4 := uint32(lo), uint32(lo>>32), uint32(hi), uint32(hi>>32)
		signed := op.B3

		var retLo, retHi uint64
		switch op.B1 { // Destination shape.
		case shapeF32x4: // f32x4 from signed/unsigned i32x4
			if signed {
				retLo = uint64(math.Float32bits(float32(int32(v1)))) |
					(uint64(math.Float32bits(float32(int32(v2)))) << 32)
				retHi = uint64(math.Float32bits(float32(int32(v3)))) |
					(uint64(math.Float32bits(float32(int32(v4)))) << 32)
			} else {
				retLo = uint64(math.Float32bits(float32(v1))) |
					(uint64(math.Float32bits(float32(v2))) << 32)
				retHi = uint64(math.Float32bits(float32(v3))) |
					(uint64(math.Float32bits(float32(v4))) << 32)
			}
		case shapeF64x2: // f64x2 from signed/unsigned i32x4
			if signed {
				retLo, retHi = math.Float64bits(float64(int32(v1))), math.Float64bits(float64(int32(v2)))
			} else {
				retLo, retHi = math.Float64bits(float64(v1)), math.Float64bits(float64(v2))
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Narrow:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		signed := op.B3

		var retLo, retHi uint64
		switch op.B1 {
		case shapeI16x8: // signed/unsigned i16x8 to i8x16
			for i := 0; i < 8; i++ {
				var v16 uint16
				if i < 4 {
					v16 = uint16(x1Lo >> (i * 16))
				} else {
					v16 = uint16(x1Hi >> ((i - 4) * 16))
				}

				var v byte
				if signed {
					if s := int16(v16); s > math.MaxInt8 {
						v = math.MaxInt8
					} else if s < math.MinInt8 {
						s = math.MinInt8
						v = byte(s)
					} else {
						v = byte(v16)
					}
				} else {
					if s := int16(v16); s > math.MaxUint8 {
						v = math.MaxUint8
					} else if s < 0 {
						v = 0
					} else {
						v = byte(v16)
					}
				}
				retLo |= uint64(v) << (i * 8)
			}
			for i := 0; i < 8; i++ {
				var v16 uint16
				if i < 4 {
					v16 = uint16(x2Lo >> (i * 16))
				} else {
					v16 = uint16(x2Hi >> ((i - 4) * 16))
				}

				var v byte
				if signed {
					if s := int16(v16); s > math.MaxInt8 {
						v = math.MaxInt8
					} else if s < math.MinInt8 {
						s = math.MinInt8
						v = byte(s)
					} else {
						v = byte(v16)
					}
				} else {
					if s := int16(v16); s > math.MaxUint8 {
						v = math.MaxUint8
					} else if s < 0 {
						v = 0
					} else {
						v = byte(v16)
					}
				}
				retHi |= uint64(v) << (i * 8)
			}
		case shapeI32x4: // signed/unsigned i32x4 to i16x8
			for i := 0; i < 4; i++ {
				var v32 uint32
				if i < 2 {
					v32 = uint32(x1Lo >> (i * 32))
				} else {
					v32 = uint32(x1Hi >> ((i - 2) * 32))
				}

				var v uint16
				if signed {
					if s := int32(v32); s > math.MaxInt16 {
						v = math.MaxInt16
					} else if s < math.MinInt16 {
						s = math.MinInt16
						v = uint16(s)
					} else {
						v = uint16(v32)
					}
				} else {
					if s := int32(v32); s > math.MaxUint16 {
						v = math.MaxUint16
					} else if s < 0 {
						v = 0
					} else {
						v = uint16(v32)
					}
				}
				retLo |= uint64(v) << (i * 16)
			}

			for i := 0; i < 4; i++ {
				var v32 uint32
				if i < 2 {
					v32 = uint32(x2Lo >> (i * 32))
				} else {
					v32 = uint32(x2Hi >> ((i - 2) * 32))
				}

				var v uint16
				if signed {
					if s := int32(v32); s > math.MaxInt16 {
						v = math.MaxInt16
					} else if s < math.MinInt16 {
						s = math.MinInt16
						v = uint16(s)
					} else {
						v = uint16(v32)
					}
				} else {
					if s := int32(v32); s > math.MaxUint16 {
						v = math.MaxUint16
					} else if s < 0 {
						v = 0
					} else {
						v = uint16(v32)
					}
				}
				retHi |= uint64(v) << (i * 16)
			}
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128Dot:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		lo, hi := v128Dot(x1Hi, x1Lo, x2Hi, x2Lo)
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128RelaxedMadd:
		x3Hi, x3Lo := popValue(), popValue()
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		var retLo, retHi uint64
		if op.B1 == shapeF32x4 {
			for i := 0; i < 2; i++ {
				a, b, c := uint32(x1Lo>>(i*32)), uint32(x2Lo>>(i*32)), uint32(x3Lo>>(i*32))
				retLo |= uint64(relaxedMadd32(a, b, c, op.B3)) << (i * 32)
				a, b, c = uint32(x1Hi>>(i*32)), uint32(x2Hi>>(i*32)), uint32(x3Hi>>(i*32))
				retHi |= uint64(relaxedMadd32(a, b, c, op.B3)) << (i * 32)
			}
		} else {
			retLo = relaxedMadd64(x1Lo, x2Lo, x3Lo, op.B3)
			retHi = relaxedMadd64(x1Hi, x2Hi, x3Hi, op.B3)
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128RelaxedDot:
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		lo, hi := v128RelaxedDot(x1Hi, x1Lo, x2Hi, x2Lo)
		ce.pushValue(lo)
		ce.pushValue(hi)
	case operationKindV128RelaxedDotAdd:
		x3Hi, x3Lo := popValue(), popValue()
		x2Hi, x2Lo := popValue(), popValue()
		x1Hi, x1Lo := popValue(), popValue()
		dotLo, dotHi := v128RelaxedDot(x1Hi, x1Lo, x2Hi, x2Lo)
		// Widen each adjacent i16 pair to i32, then add the accumulator.
		var retLo, retHi uint64
		for i := 0; i < 2; i++ {
			sum := int32(int16(uint16(dotLo>>(i*32)))) + int32(int16(uint16(dotLo>>(i*32+16))))
			retLo |= uint64(uint32(sum+int32(uint32(x3Lo>>(i*32))))) << (i * 32)
			sum = int32(int16(uint16(dotHi>>(i*32)))) + int32(int16(uint16(dotHi>>(i*32+16))))
			retHi |= uint64(uint32(sum+int32(uint32(x3Hi>>(i*32))))) << (i * 32)
		}
		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindV128ITruncSatFromF:
		hi, lo := popValue(), popValue()
		signed := op.B3
		var retLo, retHi uint64

		switch op.B1 {
		case shapeF32x4: // f32x4 to i32x4
			for i, f64 := range [4]float64{
				math.Trunc(float64(math.Float32frombits(uint32(lo)))),
				math.Trunc(float64(math.Float32frombits(uint32(lo >> 32)))),
				math.Trunc(float64(math.Float32frombits(uint32(hi)))),
				math.Trunc(float64(math.Float32frombits(uint32(hi >> 32)))),
			} {

				var v uint32
				if math.IsNaN(f64) {
					v = 0
				} else if signed {
					if f64 < math.MinInt32 {
						f64 = math.MinInt32
					} else if f64 > math.MaxInt32 {
						f64 = math.MaxInt32
					}
					v = uint32(int32(f64))
				} else {
					if f64 < 0 {
						f64 = 0
					} else if f64 > math.MaxUint32 {
						f64 = math.MaxUint32
					}
					v = uint32(f64)
				}

				if i < 2 {
					retLo |= uint64(v) << (i * 32)
				} else {
					retHi |= uint64(v) << ((i - 2) * 32)
				}
			}

		case shapeF64x2: // f64x2 to i32x4
			for i, f := range [2]float64{
				math.Trunc(math.Float64frombits(lo)),
				math.Trunc(math.Float64frombits(hi)),
			} {
				var v uint32
				if math.IsNaN(f) {
					v = 0
				} else if signed {
					if f < math.MinInt32 {
						f = math.MinInt32
					} else if f > math.MaxInt32 {
						f = math.MaxInt32
					}
					v = uint32(int32(f))
				} else {
					if f < 0 {
						f = 0
					} else if f > math.MaxUint32 {
						f = math.MaxUint32
					}
					v = uint32(f)
				}

				retLo |= uint64(v) << (i * 32)
			}
		}

		ce.pushValue(retLo)
		ce.pushValue(retHi)
	case operationKindAtomicMemoryWait:
		mem := memories[op.U3]
		timeout := int64(popValue())
		exp := popValue()
		offset := ce.popMemoryOffset(op)
		// Runtime instead of validation error because the spec intends to allow binaries to include
		// such instructions as long as they are not executed.
		if !mem.Shared {
			panic(wasmruntime.ErrRuntimeExpectedSharedMemory)
		}

		switch unsignedType(op.B1) {
		case unsignedTypeI32:
			if offset%4 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			if memoryOutOfBounds(mem, offset, 4) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			// A wait can block for as long as a host call, so it is a parking point like one: otherwise a
			// collection would wait for this call while the call that is to wake it waits for the collection.
			ce.gcExec.EnterGo()
			res := mem.Wait32(offset, uint32(exp), timeout, func(mem *wasm.MemoryInstance, offset uint64) uint32 {
				mem.Mux.Lock()
				defer mem.Mux.Unlock()
				value, _ := mem.ReadUint32LeAt(offset)
				return value
			})
			ce.gcExec.LeaveGo()
			ce.pushValue(res)
		case unsignedTypeI64:
			if offset%8 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			if memoryOutOfBounds(mem, offset, 8) {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.gcExec.EnterGo()
			res := mem.Wait64(offset, exp, timeout, func(mem *wasm.MemoryInstance, offset uint64) uint64 {
				mem.Mux.Lock()
				defer mem.Mux.Unlock()
				value, _ := mem.ReadUint64LeAt(offset)
				return value
			})
			ce.gcExec.LeaveGo()
			ce.pushValue(res)
		}
	case operationKindAtomicMemoryNotify:
		mem := memories[op.U3]
		count := popValue()
		offset := ce.popMemoryOffset(op)
		if offset%4 != 0 {
			panic(wasmruntime.ErrRuntimeUnalignedAtomic)
		}
		// Just a bounds check
		if offset >= mem.Size64() {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		res := mem.Notify(offset, uint32(count))
		ce.pushValue(uint64(res))
	case operationKindAtomicFence:
		// Fence has no memory operand and isn't tied to any particular memory; any mutex's
		// Lock/Unlock provides the same CPU-level barrier, so any one memory's Mux suffices.
		if len(memories) > 0 {
			// An empty critical section can be used as a synchronization primitive, which is what
			// fence is. Probably, there are no spectests or defined behavior to confirm this yet.
			memories[0].Mux.Lock()
			memories[0].Mux.Unlock() //nolint:staticcheck
		}
	case operationKindAtomicLoad:
		mem := memories[op.U3]
		offset := ce.popMemoryOffset(op)
		switch unsignedType(op.B1) {
		case unsignedTypeI32:
			if offset%4 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			val, ok := mem.ReadUint32LeAt(offset)
			mem.Mux.Unlock()
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(uint64(val))
		case unsignedTypeI64:
			if offset%8 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			val, ok := mem.ReadUint64LeAt(offset)
			mem.Mux.Unlock()
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			ce.pushValue(val)
		}
	case operationKindAtomicLoad8:
		mem := memories[op.U3]
		offset := ce.popMemoryOffset(op)
		mem.Mux.Lock()
		val, ok := mem.ReadByteAt(offset)
		mem.Mux.Unlock()
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		ce.pushValue(uint64(val))
	case operationKindAtomicLoad16:
		mem := memories[op.U3]
		offset := ce.popMemoryOffset(op)
		if offset%2 != 0 {
			panic(wasmruntime.ErrRuntimeUnalignedAtomic)
		}
		mem.Mux.Lock()
		val, ok := mem.ReadUint16LeAt(offset)
		mem.Mux.Unlock()
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		ce.pushValue(uint64(val))
	case operationKindAtomicStore:
		mem := memories[op.U3]
		val := popValue()
		offset := ce.popMemoryOffset(op)
		switch unsignedType(op.B1) {
		case unsignedTypeI32:
			if offset%4 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			ok := mem.WriteUint32LeAt(offset, uint32(val))
			mem.Mux.Unlock()
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
		case unsignedTypeI64:
			if offset%8 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			ok := mem.WriteUint64LeAt(offset, val)
			mem.Mux.Unlock()
			if !ok {
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
		}
	case operationKindAtomicStore8:
		mem := memories[op.U3]
		val := byte(popValue())
		offset := ce.popMemoryOffset(op)
		mem.Mux.Lock()
		ok := mem.WriteByteAt(offset, val)
		mem.Mux.Unlock()
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
	case operationKindAtomicStore16:
		mem := memories[op.U3]
		val := uint16(popValue())
		offset := ce.popMemoryOffset(op)
		if offset%2 != 0 {
			panic(wasmruntime.ErrRuntimeUnalignedAtomic)
		}
		mem.Mux.Lock()
		ok := mem.WriteUint16LeAt(offset, val)
		mem.Mux.Unlock()
		if !ok {
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
	case operationKindAtomicRMW:
		mem := memories[op.U3]
		val := popValue()
		offset := ce.popMemoryOffset(op)
		switch unsignedType(op.B1) {
		case unsignedTypeI32:
			if offset%4 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			old, ok := mem.ReadUint32LeAt(offset)
			if !ok {
				mem.Mux.Unlock()
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			var newVal uint32
			switch atomicArithmeticOp(op.B2) {
			case atomicArithmeticOpAdd:
				newVal = old + uint32(val)
			case atomicArithmeticOpSub:
				newVal = old - uint32(val)
			case atomicArithmeticOpAnd:
				newVal = old & uint32(val)
			case atomicArithmeticOpOr:
				newVal = old | uint32(val)
			case atomicArithmeticOpXor:
				newVal = old ^ uint32(val)
			case atomicArithmeticOpNop:
				newVal = uint32(val)
			}
			mem.WriteUint32LeAt(offset, newVal)
			mem.Mux.Unlock()
			ce.pushValue(uint64(old))
		case unsignedTypeI64:
			if offset%8 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			old, ok := mem.ReadUint64LeAt(offset)
			if !ok {
				mem.Mux.Unlock()
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			var newVal uint64
			switch atomicArithmeticOp(op.B2) {
			case atomicArithmeticOpAdd:
				newVal = old + val
			case atomicArithmeticOpSub:
				newVal = old - val
			case atomicArithmeticOpAnd:
				newVal = old & val
			case atomicArithmeticOpOr:
				newVal = old | val
			case atomicArithmeticOpXor:
				newVal = old ^ val
			case atomicArithmeticOpNop:
				newVal = val
			}
			mem.WriteUint64LeAt(offset, newVal)
			mem.Mux.Unlock()
			ce.pushValue(old)
		}
	case operationKindAtomicRMW8:
		mem := memories[op.U3]
		val := popValue()
		offset := ce.popMemoryOffset(op)
		mem.Mux.Lock()
		old, ok := mem.ReadByteAt(offset)
		if !ok {
			mem.Mux.Unlock()
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		arg := byte(val)
		var newVal byte
		switch atomicArithmeticOp(op.B2) {
		case atomicArithmeticOpAdd:
			newVal = old + arg
		case atomicArithmeticOpSub:
			newVal = old - arg
		case atomicArithmeticOpAnd:
			newVal = old & arg
		case atomicArithmeticOpOr:
			newVal = old | arg
		case atomicArithmeticOpXor:
			newVal = old ^ arg
		case atomicArithmeticOpNop:
			newVal = arg
		}
		mem.WriteByteAt(offset, newVal)
		mem.Mux.Unlock()
		ce.pushValue(uint64(old))
	case operationKindAtomicRMW16:
		mem := memories[op.U3]
		val := popValue()
		offset := ce.popMemoryOffset(op)
		if offset%2 != 0 {
			panic(wasmruntime.ErrRuntimeUnalignedAtomic)
		}
		mem.Mux.Lock()
		old, ok := mem.ReadUint16LeAt(offset)
		if !ok {
			mem.Mux.Unlock()
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		arg := uint16(val)
		var newVal uint16
		switch atomicArithmeticOp(op.B2) {
		case atomicArithmeticOpAdd:
			newVal = old + arg
		case atomicArithmeticOpSub:
			newVal = old - arg
		case atomicArithmeticOpAnd:
			newVal = old & arg
		case atomicArithmeticOpOr:
			newVal = old | arg
		case atomicArithmeticOpXor:
			newVal = old ^ arg
		case atomicArithmeticOpNop:
			newVal = arg
		}
		mem.WriteUint16LeAt(offset, newVal)
		mem.Mux.Unlock()
		ce.pushValue(uint64(old))
	case operationKindAtomicRMWCmpxchg:
		mem := memories[op.U3]
		rep := popValue()
		exp := popValue()
		offset := ce.popMemoryOffset(op)
		switch unsignedType(op.B1) {
		case unsignedTypeI32:
			if offset%4 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			old, ok := mem.ReadUint32LeAt(offset)
			if !ok {
				mem.Mux.Unlock()
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if old == uint32(exp) {
				mem.WriteUint32LeAt(offset, uint32(rep))
			}
			mem.Mux.Unlock()
			ce.pushValue(uint64(old))
		case unsignedTypeI64:
			if offset%8 != 0 {
				panic(wasmruntime.ErrRuntimeUnalignedAtomic)
			}
			mem.Mux.Lock()
			old, ok := mem.ReadUint64LeAt(offset)
			if !ok {
				mem.Mux.Unlock()
				panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
			}
			if old == exp {
				mem.WriteUint64LeAt(offset, rep)
			}
			mem.Mux.Unlock()
			ce.pushValue(old)
		}
	case operationKindAtomicRMW8Cmpxchg:
		mem := memories[op.U3]
		rep := byte(popValue())
		exp := byte(popValue())
		offset := ce.popMemoryOffset(op)
		mem.Mux.Lock()
		old, ok := mem.ReadByteAt(offset)
		if !ok {
			mem.Mux.Unlock()
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		if old == exp {
			mem.WriteByteAt(offset, rep)
		}
		mem.Mux.Unlock()
		ce.pushValue(uint64(old))
	case operationKindAtomicRMW16Cmpxchg:
		mem := memories[op.U3]
		rep := uint16(popValue())
		exp := uint16(popValue())
		offset := ce.popMemoryOffset(op)
		if offset%2 != 0 {
			panic(wasmruntime.ErrRuntimeUnalignedAtomic)
		}
		mem.Mux.Lock()
		old, ok := mem.ReadUint16LeAt(offset)
		if !ok {
			mem.Mux.Unlock()
			panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
		}
		if old == exp {
			mem.WriteUint16LeAt(offset, rep)
		}
		mem.Mux.Unlock()
		ce.pushValue(uint64(old))

	case operationKindAdd, operationKindSub, operationKindMul,
		operationKindEq, operationKindNe, operationKindLt, operationKindGt, operationKindLe, operationKindGe,
		operationKindDiv, operationKindRem,
		operationKindLoad, operationKindLoad8, operationKindLoad16, operationKindLoad32, operationKindStore:
		// engine.lowerIR always rewrites these generic Kinds into their
		// specialized (e.g. AddI32, LtF64, LoadI64, StoreF32, ...) variants
		// before a function ever executes -- see the specialization pass added
		// there for I6/I10. Reaching here means a compiledFunction's body was
		// built without going through lowerIR (CompileModule always calls it),
		// which is a bug in whatever constructed the body.
		panic(fmt.Sprintf("BUG: unspecialized %s reached execution; lowerIR must specialize this operation before dispatch", op.Kind))
	}
}

// tailCallAsCall reports whether frame is at a tail call running as a call, which leaves the handlers around
// it: what the callee throws passes them by.
func tailCallAsCall(frame *callFrame) bool {
	body := frame.f.parent.body
	if frame.pc >= uint64(len(body)) {
		return false
	}
	switch op := &body[frame.pc]; op.Kind {
	case operationKindTailCallReturnCallIndirect, operationKindReturnCallRef:
		return true // to another module's function, which these run as a call
	case operationKindCall, operationKindCallIndirect, operationKindCallRef:
		return op.B3
	}
	return false
}

func (ce *callEngine) dropForTailCall(frame *callFrame, f *function) {
	base := frame.base - frame.f.funcType.ParamNumInUint64
	paramCount := f.funcType.ParamNumInUint64
	ce.stack = append(ce.stack[:base], ce.stack[len(ce.stack)-paramCount:]...)
}

func (ce *callEngine) resetPc(frame *callFrame, f *function) (body []unionOperation) {
	// The compiler is currently allowing proper tail call only across functions
	// that belong to the same module; thus, we can overwrite the frame in-place.
	// For details, see internal/engine/RATIONALE.md
	// A tail call enters the body without going through callFunction.
	if l, ok := f.parent.hostFn.(*lazyFunction); ok && !l.lowered.Load() {
		f.parent.lower()
	}
	frame.f = f
	frame.base = len(ce.stack)
	frame.pc = 0
	return frame.f.parent.body
}

func (ce *callEngine) functionForOffset(table *wasm.TableInstance, offset uint64, expectedTypeID wasm.FunctionTypeID) *function {
	if offset >= uint64(len(table.References)) {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}
	rawPtr := table.References[offset]
	if rawPtr == 0 {
		panic(wasmruntime.ErrRuntimeInvalidTableAccess)
	}

	return cellFromUintptr(uintptr(rawPtr)).callable(ce.f.moduleInstance, expectedTypeID)
}

func wasmCompatMax32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(moremath.WasmCompatMax32(
		math.Float32frombits(v1),
		math.Float32frombits(v2),
	)))
}

func wasmCompatMin32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(moremath.WasmCompatMin32(
		math.Float32frombits(v1),
		math.Float32frombits(v2),
	)))
}

func addFloat32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(math.Float32frombits(v1) + math.Float32frombits(v2)))
}

func subFloat32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(math.Float32frombits(v1) - math.Float32frombits(v2)))
}

func mulFloat32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(math.Float32frombits(v1) * math.Float32frombits(v2)))
}

func divFloat32bits(v1, v2 uint32) uint64 {
	return uint64(math.Float32bits(math.Float32frombits(v1) / math.Float32frombits(v2)))
}

// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/numerics.html#xref-exec-numerics-op-flt-mathrm-flt-n-z-1-z-2
func flt32(z1, z2 float32) bool {
	if z1 != z1 || z2 != z2 {
		return false
	} else if z1 == z2 {
		return false
	} else if math.IsInf(float64(z1), 1) {
		return false
	} else if math.IsInf(float64(z1), -1) {
		return true
	} else if math.IsInf(float64(z2), 1) {
		return true
	} else if math.IsInf(float64(z2), -1) {
		return false
	}
	return z1 < z2
}

// https://www.w3.org/TR/2022/WD-wasm-core-2-20220419/exec/numerics.html#xref-exec-numerics-op-flt-mathrm-flt-n-z-1-z-2
func flt64(z1, z2 float64) bool {
	if z1 != z1 || z2 != z2 {
		return false
	} else if z1 == z2 {
		return false
	} else if math.IsInf(z1, 1) {
		return false
	} else if math.IsInf(z1, -1) {
		return true
	} else if math.IsInf(z2, 1) {
		return true
	} else if math.IsInf(z2, -1) {
		return false
	}
	return z1 < z2
}

func i8RoundingAverage(v1, v2 byte) byte {
	// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#lane-wise-integer-rounding-average
	return byte((uint16(v1) + uint16(v2) + uint16(1)) / 2)
}

func i16RoundingAverage(v1, v2 uint16) uint16 {
	// https://github.com/WebAssembly/spec/blob/wg-2.0.draft1/proposals/simd/SIMD.md#lane-wise-integer-rounding-average
	return uint16((uint32(v1) + uint32(v2) + 1) / 2)
}

func i8Abs(v byte) byte {
	if i := int8(v); i < 0 {
		return byte(-i)
	} else {
		return byte(i)
	}
}

func i8MaxU(v1, v2 byte) byte {
	if v1 < v2 {
		return v2
	} else {
		return v1
	}
}

func i8MinU(v1, v2 byte) byte {
	if v1 > v2 {
		return v2
	} else {
		return v1
	}
}

func i8MaxS(v1, v2 byte) byte {
	if int8(v1) < int8(v2) {
		return v2
	} else {
		return v1
	}
}

func i8MinS(v1, v2 byte) byte {
	if int8(v1) > int8(v2) {
		return v2
	} else {
		return v1
	}
}

func i16MaxU(v1, v2 uint16) uint16 {
	if v1 < v2 {
		return v2
	} else {
		return v1
	}
}

func i16MinU(v1, v2 uint16) uint16 {
	if v1 > v2 {
		return v2
	} else {
		return v1
	}
}

func i16MaxS(v1, v2 uint16) uint16 {
	if int16(v1) < int16(v2) {
		return v2
	} else {
		return v1
	}
}

func i16MinS(v1, v2 uint16) uint16 {
	if int16(v1) > int16(v2) {
		return v2
	} else {
		return v1
	}
}

func i32MaxU(v1, v2 uint32) uint32 {
	if v1 < v2 {
		return v2
	} else {
		return v1
	}
}

func i32MinU(v1, v2 uint32) uint32 {
	if v1 > v2 {
		return v2
	} else {
		return v1
	}
}

func i32MaxS(v1, v2 uint32) uint32 {
	if int32(v1) < int32(v2) {
		return v2
	} else {
		return v1
	}
}

func i32MinS(v1, v2 uint32) uint32 {
	if int32(v1) > int32(v2) {
		return v2
	} else {
		return v1
	}
}

func i16Abs(v uint16) uint16 {
	if i := int16(v); i < 0 {
		return uint16(-i)
	} else {
		return uint16(i)
	}
}

func i32Abs(v uint32) uint32 {
	if i := int32(v); i < 0 {
		return uint32(-i)
	} else {
		return uint32(i)
	}
}

func (ce *callEngine) callNativeFuncWithListener(ctx context.Context, m *wasm.ModuleInstance, f *function, fnl api.FunctionListener) context.Context {
	def, typ := f.definition(), f.funcType

	ce.stackIterator.reset(ce.stack, ce.frames, f)
	fnl.Before(ctx, m, def, ce.peekValues(typ.ParamNumInUint64), &ce.stackIterator)
	ce.stackIterator.clear()
	ce.callNativeFunc(ctx, m, f)
	fnl.After(ctx, m, def, ce.peekValues(typ.ResultNumInUint64))
	return ctx
}

// popMemoryOffset takes a memory offset off the stack for use in load and store
// instructions, and adds the static offset immediate to it.
//
// op.B3 records whether the memory being addressed has an i64 index type. For
// an i32-indexed one the popped value is masked to 32 bits, so garbage in the
// upper half of the stack slot cannot address anything. For an i64-indexed one
// the whole 64-bit value counts, so the addition can carry out of a uint64;
// that carry is itself an out-of-bounds access, since no buffer reaches 2^64
// bytes. Callers must still bounds-check the returned offset.
func (ce *callEngine) popMemoryOffset(op *unionOperation) uint64 {
	base := ce.popValue()
	if !op.B3 {
		base = uint64(uint32(base))
	}
	offset, carry := bits.Add64(op.U2, base, 0)
	if carry != 0 {
		panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
	}
	return offset
}

// memoryOutOfBounds reports whether the accessSize bytes at offset fall outside
// mem, without the intermediate addition overflowing.
func memoryOutOfBounds(mem *wasm.MemoryInstance, offset, accessSize uint64) bool {
	end, carry := bits.Add64(offset, accessSize, 0)
	return carry != 0 || end > uint64(len(mem.Buffer))
}

// rangeOutOfBounds reports whether the size bytes at offset fall outside a
// region of limit bytes, without the intermediate addition overflowing -- which
// a bulk operation on a 64-bit memory can make it do.
func rangeOutOfBounds(offset, size, limit uint64) bool {
	end, carry := bits.Add64(offset, size, 0)
	return carry != 0 || end > limit
}

// mem64EffectiveAddr adds a scalar memory access's static offset immediate to
// the base address popped off the stack and bounds-checks the result against
// mem, trapping on an out-of-bounds access -- which includes either addition
// carrying out of a uint64, since no buffer is 2^64 bytes long. Only a memory
// with an i64 index type needs this: for an i32-indexed one both the base and
// the offset are bounded by 2^32-1, so neither addition can overflow.
func mem64EffectiveAddr(mem *wasm.MemoryInstance, offset, base, accessSize uint64) uint64 {
	ea, carry := bits.Add64(offset, base, 0)
	end, endCarry := bits.Add64(ea, accessSize, 0)
	if carry|endCarry != 0 || end > uint64(len(mem.Buffer)) {
		panic(wasmruntime.ErrRuntimeOutOfBoundsMemoryAccess)
	}
	return ea
}

func (ce *callEngine) callGoFuncWithStack(ctx context.Context, m *wasm.ModuleInstance, f *function) {
	typ := f.funcType
	paramLen := typ.ParamNumInUint64
	resultLen := typ.ResultNumInUint64
	stackLen := paramLen

	// In the interpreter engine, ce.stack may only have capacity to store
	// parameters. Grow when there are more results than parameters.
	if growLen := resultLen - paramLen; growLen > 0 {
		ce.stack = append(ce.stack, make([]uint64, growLen)...)
		stackLen += growLen
	}

	// Pass the stack elements to the go function.
	stack := ce.stack[len(ce.stack)-stackLen:]
	ce.callGoFunc(ctx, m, f, stack)

	// Shrink the stack when there were more parameters than results.
	if shrinkLen := paramLen - resultLen; shrinkLen > 0 {
		ce.stack = ce.stack[0 : len(ce.stack)-shrinkLen]
	}
}

// v128Dot performs a dot product of two 64-bit vectors.
// Note: for some reason (which I suspect is due to a bug in Go compiler's regalloc),
// inlining this function causes a bug which happens **only when** we run with -race AND arm64 AND Go 1.22.
// v128RelaxedDot multiplies the i8 lanes of x1 and x2 pairwise and sums each
// adjacent pair into an i16 lane, saturating. Both operands are read as signed,
// which is one of the results the relaxed-simd proposal permits; see RATIONALE.md.
func v128RelaxedDot(x1Hi, x1Lo, x2Hi, x2Lo uint64) (uint64, uint64) {
	// A product of two int8 lanes lies in [-16256, 16384], so a pair of them
	// sums to at most 32768 and at least -32512: only the top of the i16 range
	// is ever crossed.
	dot := func(x1, x2 uint64, i int) uint64 {
		sum := int32(int8(x1>>(i*16)))*int32(int8(x2>>(i*16))) +
			int32(int8(x1>>(i*16+8)))*int32(int8(x2>>(i*16+8)))
		if sum > math.MaxInt16 {
			sum = math.MaxInt16
		}
		return uint64(uint16(int16(sum))) << (i * 16)
	}
	var retLo, retHi uint64
	for i := 0; i < 4; i++ {
		retLo |= dot(x1Lo, x2Lo, i)
		retHi |= dot(x1Hi, x2Hi, i)
	}
	return retLo, retHi
}

// relaxedMadd32 computes a*b+c, or -(a*b)+c when negated, over f32 bit patterns.
// The product and the sum round separately: wazy never contracts them into a
// fused multiply-add, so the result does not depend on the host. See RATIONALE.md.
func relaxedMadd32(a, b, c uint32, negated bool) uint32 {
	product := math.Float32frombits(a) * math.Float32frombits(b)
	if negated {
		product = -product
	}
	return math.Float32bits(product + math.Float32frombits(c))
}

// relaxedMadd64 is relaxedMadd32 for f64 bit patterns.
func relaxedMadd64(a, b, c uint64, negated bool) uint64 {
	product := math.Float64frombits(a) * math.Float64frombits(b)
	if negated {
		product = -product
	}
	return math.Float64bits(product + math.Float64frombits(c))
}

func v128Dot(x1Hi, x1Lo, x2Hi, x2Lo uint64) (uint64, uint64) {
	r1 := int32(int16(x1Lo>>0)) * int32(int16(x2Lo>>0))
	r2 := int32(int16(x1Lo>>16)) * int32(int16(x2Lo>>16))
	r3 := int32(int16(x1Lo>>32)) * int32(int16(x2Lo>>32))
	r4 := int32(int16(x1Lo>>48)) * int32(int16(x2Lo>>48))
	r5 := int32(int16(x1Hi>>0)) * int32(int16(x2Hi>>0))
	r6 := int32(int16(x1Hi>>16)) * int32(int16(x2Hi>>16))
	r7 := int32(int16(x1Hi>>32)) * int32(int16(x2Hi>>32))
	r8 := int32(int16(x1Hi>>48)) * int32(int16(x2Hi>>48))
	return uint64(uint32(r1+r2)) | (uint64(uint32(r3+r4)) << 32), uint64(uint32(r5+r6)) | (uint64(uint32(r7+r8)) << 32)
}

// execGC executes one instruction of the GC proposal by popping the operands its mode wants and handing them
// to wasm.RunGC, which the native engine reaches through a trampoline. The engine implements none of the
// semantics itself: everything a GC instruction touches -- the managed heap, store-wide type identity, the
// module's data and element segments -- lives outside it.
//
// The operand order below is the order the instruction pushes them, so the pops read bottom-up. op.B1 is how
// many words the moved value takes: two for a vector field or element, which becomes two calls into RunGC
// because a reference-sized result cannot carry one. The array operations that
// take a length count toward the next check as bulk memory operations do (see
// bulkCheckMin); caller is the module the check reads.
func (ce *callEngine) execGC(ctx context.Context, caller *wasm.ModuleInstance, op *unionOperation) {
	m := ce.f.moduleInstance
	mode, imm1, imm2 := op.U1, op.U2, op.U3
	wide := op.B1 == 2

	// popValue pairs pop a vector's two words in the order they were pushed.
	popWide := func() (lo, hi uint64) {
		if wide {
			hi = ce.popValue()
		}
		return ce.popValue(), hi
	}

	switch mode {
	case wasm.GCStructNewDefault:
		ce.pushValue(wasm.RunGC(m, mode, imm1, 0, 0, 0, 0, nil))

	case wasm.GCStructNew, wasm.GCArrayNewFixed:
		n := int(imm2)
		scratch := ce.stack[len(ce.stack)-n:]
		ref := wasm.RunGC(m, mode, imm1, 0, 0, 0, 0, scratch)
		ce.stack = ce.stack[:len(ce.stack)-n]
		ce.pushValue(ref)

	case wasm.GCStructGet:
		ref := ce.popValue()
		ce.pushValue(wasm.RunGC(m, mode, ref, imm1, imm2, 0, 0, nil))
		if wide {
			ce.pushValue(wasm.RunGC(m, mode, ref, imm1+1, imm2, 0, 0, nil))
		}

	case wasm.GCStructSet:
		lo, hi := popWide()
		ref := ce.popValue()
		wasm.RunGC(m, mode, ref, imm1, lo, 0, 0, nil)
		if wide {
			wasm.RunGC(m, mode, ref, imm1+1, hi, 0, 0, nil)
		}

	case wasm.GCArrayNew:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		lo, hi := popWide()
		ce.pushValue(wasm.RunGC(m, mode, imm1, length, lo, hi, 0, nil))

	case wasm.GCArrayNewDefault:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		ce.pushValue(wasm.RunGC(m, mode, imm1, length, 0, 0, 0, nil))

	case wasm.GCArrayNewData, wasm.GCArrayNewElem:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		offset := ce.popValue()
		ce.pushValue(wasm.RunGC(m, mode, imm1, imm2, offset, length, 0, nil))

	case wasm.GCArrayInitData, wasm.GCArrayInitElem:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		offset := ce.popValue()
		index := ce.popValue()
		ref := ce.popValue()
		wasm.RunGC(m, mode, ref, index, imm2, offset, length, nil)

	case wasm.GCArrayGet:
		index := ce.popValue()
		ref := ce.popValue()
		ce.pushValue(wasm.RunGC(m, mode, ref, index, imm2, 0, 0, nil))
		if wide {
			ce.pushValue(wasm.RunGC(m, mode, ref, index, imm2|2, 0, 0, nil))
		}

	case wasm.GCArraySet:
		lo, hi := popWide()
		index := ce.popValue()
		ref := ce.popValue()
		wasm.RunGC(m, mode, ref, index, lo, 0, 0, nil)
		if wide {
			wasm.RunGC(m, mode, ref, index, hi, 2, 0, nil)
		}

	case wasm.GCArrayFill:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		lo, hi := popWide()
		index := ce.popValue()
		ref := ce.popValue()
		wasm.RunGC(m, mode, ref, index, lo, length, hi, nil)

	case wasm.GCArrayCopy:
		length := ce.popValue()
		ce.checkBulk(ctx, caller, length)
		srcIndex := ce.popValue()
		src := ce.popValue()
		dstIndex := ce.popValue()
		dst := ce.popValue()
		wasm.RunGC(m, mode, dst, dstIndex, src, srcIndex, length, nil)

	case wasm.GCArrayLen, wasm.GCRefI31, wasm.GCI31GetS, wasm.GCI31GetU:
		ce.pushValue(wasm.RunGC(m, mode, ce.popValue(), 0, 0, 0, 0, nil))

	case wasm.GCRefEq:
		b := ce.popValue()
		ce.pushValue(wasm.RunGC(m, mode, ce.popValue(), b, 0, 0, 0, nil))
	}
}
