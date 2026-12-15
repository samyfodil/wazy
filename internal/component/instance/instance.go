// Package instance instantiates a decoded WebAssembly component and exposes
// its exported functions for calling. It covers the M3 "spine": a real
// component runs end to end, both the no-import export direction (M3 STEP 2)
// and the host-import direction (M3 STEP 3, this file plus host_import.go).
//
// # Scope
//
// Two component shapes are supported, and anything outside them fails loudly
// with a specific, named error rather than silently returning a zero value:
//
//   - No-import (M3 STEP 2): one embedded core module, instantiated as the
//     component's single core instance with no arguments, exporting functions
//     defined purely via "canon lift" of a core function reached through a
//     single core-export alias.
//
//   - Host-import (M3 STEP 3): the component imports one or more instances of
//     host functions (e.g. `test:pkg/host` exporting `log: func(msg: string)`)
//     that are lowered (canon lower) into core functions the guest core module
//     imports and calls. The caller supplies Go implementations via WithImport.
//     See host_import.go for the lowering/wrapper machinery.
//
// The host-import path also handles a component with zero WIT imports whose
// world *exports an interface* rather than a bare function: wit-component
// packages the lifted funcs into a nested "re-export shim" component (a
// second, fully embedded component -- binary.Component.NestedComponents)
// and an Instance that instantiates it, with the top-level export naming
// that instance. See resolveInstanceExport / bindInstanceExport in
// host_import.go for how that shim is resolved back to the outer canon
// lifts, and CallExport for how a caller reaches a function inside it. A
// canon lift's post-return option (e.g. on a function returning a string)
// is also wired here: the post-return core func is called with the lift's
// flat results immediately after lifting, per definitions.py's canon_lift.
//
// Still rejected in both: canon resource.* built-ins, non-func exports
// outside the re-export-shim shape above, multi-result functions,
// whole-parameter-list / result spilling to memory, string/list values when
// no linear memory is available, and any nested component beyond a pure
// re-export shim (e.g. the wasip2 CLI adapter shim, which embeds its own
// core module and instantiation graph -- out of scope here).
//
// # Decoder gaps worked around here
//
// The component binary decoder (internal/component/binary) does not retain the
// per-alias core:sort discriminator (func vs memory vs table vs global) on
// binary.AliasDef. Rather than require a binary change, this package
// disambiguates core-export aliases by probing the actually-instantiated
// module's exports (a name that resolves to a Function is a core-func alias; a
// memory alias does not). It also does not retain the func signatures declared
// inside an imported instance type, which is why the host-import direction
// takes the imported function's WIT type from the caller via WithImport rather
// than from the decoded component.
package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/component/abi"
	"github.com/samyfodil/wazy/internal/component/binary"
	"github.com/samyfodil/wazy/internal/u32"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// uint64SlicePool and coreValueSlicePool pool the []uint64/[]abi.CoreValue
// scratch buffers invoke/liftResult build to shuttle a call's flattened core
// values (see invoke's stack and liftResult's coreResults) -- both are pure
// scratch, fully consumed synchronously within the call that builds them
// (see their use sites for why each is safe to release the moment it's
// done), so reusing one buffer across calls instead of allocating fresh
// avoids a per-call allocation on the hottest part of the component call
// path.
//
// Pooled rather than cached per-boundExport/per-Instance: a sync.Pool's
// Get always hands back a buffer no other goroutine holds a reference to,
// so concurrent Call/CallExport calls against the same Instance (or even
// the same boundExport) never share one -- there is no shared mutable state
// for -race to catch here, unlike a per-boundExport field would be. Pool
// values are stored as pointers-to-slice (not slices directly), per the
// standard sync.Pool idiom: storing a slice value in the `any`-typed pool
// would itself box-allocate on every Put.
var (
	uint64SlicePool = sync.Pool{
		New: func() any {
			s := make([]uint64, 0, 8)
			return &s
		},
	}
	coreValueSlicePool = sync.Pool{
		New: func() any {
			s := make([]abi.CoreValue, 0, 8)
			return &s
		},
	}
	valueSlicePool = sync.Pool{
		New: func() any {
			s := make([]abi.Value, 0, 8)
			return &s
		},
	}
)

// getUint64Slice returns a pooled []uint64 of exactly length n, ready to
// index/fill; putUint64Slice returns it (paired one-to-one) for reuse.
func getUint64Slice(n int) *[]uint64 {
	p := uint64SlicePool.Get().(*[]uint64)
	if cap(*p) < n {
		*p = make([]uint64, n)
	} else {
		*p = (*p)[:n]
	}
	return p
}

func putUint64Slice(p *[]uint64) {
	*p = (*p)[:0]
	uint64SlicePool.Put(p)
}

// getValueSlice/putValueSlice are getUint64Slice/putUint64Slice's []abi.Value
// counterpart, holding one host import call's lifted argument list (see
// buildHostWrapper). putValueSlice clears the slice before returning it: a
// pooled buffer still holding lifted values would keep every string, list and
// resource rep of the last call reachable until the buffer is next filled.
func getValueSlice(n int) *[]abi.Value {
	p := valueSlicePool.Get().(*[]abi.Value)
	if cap(*p) < n {
		*p = make([]abi.Value, n)
	} else {
		*p = (*p)[:n]
	}
	return p
}

func putValueSlice(p *[]abi.Value) {
	clear(*p)
	*p = (*p)[:0]
	valueSlicePool.Put(p)
}

// getCoreValueSlice/putCoreValueSlice are getUint64Slice/putUint64Slice's
// []abi.CoreValue counterpart.
func getCoreValueSlice(n int) *[]abi.CoreValue {
	p := coreValueSlicePool.Get().(*[]abi.CoreValue)
	if cap(*p) < n {
		*p = make([]abi.CoreValue, n)
	} else {
		*p = (*p)[:n]
	}
	return p
}

func putCoreValueSlice(p *[]abi.CoreValue) {
	*p = (*p)[:0]
	coreValueSlicePool.Put(p)
}

// Instance is an instantiated WebAssembly component: the set of instantiated
// core/host modules plus, for each component-level exported function, the
// binding needed to call it through its canon lift signature.
type Instance struct {
	resolve abi.Resolver

	// reallocCalls memoizes each core module's cabi_realloc, keyed by the
	// module. Resolving an export mints a fresh api.Function -- and with it a
	// call engine -- so doing it per host call made every host import that
	// returns a string or list allocate one, which on the wasi:http path was
	// the largest single object allocated per request. The bound-export path
	// has always cached this (boundExport.reallocCall); this is the same fact
	// for the guest->host direction, which cannot cache it at bind time
	// because the calling module is only known per call.
	// The value is a moduleRealloc, not a bare reallocCall: the abi.Realloc
	// also needs a live-memory accessor (abi.Realloc.Mem), and minting that
	// closure per host call would put back exactly the allocation this memo
	// exists to remove.
	reallocCalls sync.Map // api.Module -> moduleRealloc

	// --- CallAsync (host-side non-blocking calls, callasync.go) ---
	asyncActive atomic.Bool       // a CallAsync is outstanding; external AsyncCall.Resolve queues instead of erroring
	amu         sync.Mutex        // guards mailbox, pending, driving, PendingCall.closed, and acond
	acond       *sync.Cond        // signalled on a queued completion or on finish
	mailbox     []asyncCompletion // external completions awaiting the driver
	pending     *PendingCall      // the outstanding CallAsync, if any
	driving     bool              // a Drive runs, which Close stops before it reaps
	closed      bool              // Close has begun: a Drive starting now is refused
	dcond       *sync.Cond        // Close waits on it for a running Drive to return

	// exports maps a component export name to the binding that backs it.
	exports map[string]*boundExport

	// instanceExports indexes exports a second way, by instance name then
	// member name, for CallExport's fast path -- see buildInstanceExportIndex
	// and CallExport. Built once at bind time from exports (nil if none of
	// exports' keys follow the "instance#member" convention); never mutated
	// afterward, so concurrent CallExport calls read it safely with no lock.
	instanceExports map[string]map[string]instanceExportEntry

	// reexposedInstances maps an instance-export name THIS component
	// publishes to the instance that actually DEFINES that interface, plus
	// the name that instance publishes it under. Filled in only for an
	// export that is an instance ALIAS projecting a nested sub-Instance's
	// interface (bindInstanceExportGraph's projection arm) -- i.e. only for a
	// component that merely republishes an interface it composed in. nil for
	// a component that defines every interface it exports, which is every
	// component that is not itself the output of a composer.
	//
	// It is boundExport.home's counterpart for the one fact home cannot
	// carry: a types-only interface (a record or a resource and no funcs)
	// produces no boundExport at all, yet a FURTHER composition taking that
	// interface as an instantiate-arg still has to line its resources up
	// against the definer's tables, tags and destructors rather than against
	// this component's, which has no entry for them at all. Transitive like
	// home is: a chain of wrappers records the deepest owner, so resolving
	// ownership costs one lookup at any depth.
	//
	// Written once during instantiation and never mutated afterward, so
	// concurrent CallExport calls read it safely with no lock.
	reexposedInstances map[string]reexposedIface

	// closers are every module instantiated for this component (core guest
	// modules and synthetic host modules), closed in reverse order by Close.
	closers []api.Module

	// closeHooks are WithCloseHook's, run once by Close.
	closeHooks []func()

	// subInstances are recursively-instantiated nested component instances
	// (comp.Instances) whose exports this component links to or re-exports --
	// the fused-adapter / nested-composition shape. They own their own core
	// modules, so Close must close them too (their boundExports we re-expose
	// stay valid until then). Empty for a flat single-component instance.
	subInstances []*Instance

	// resourceDtors maps a canonical resource DEFINITION type index (this
	// component's own TypeSpace index of a ResourceDesc that declares a dtor) to
	// the resolved guest destructor core func. Populated at instantiation. Used
	// when this component's resources are imported by a sibling in a composition
	// (the sibling's resource.drop must run this destructor -- the definer's --
	// since an imported `sub resource` carries no dtor of its own). Empty for a
	// component that defines no resources with destructors.
	resourceDtors map[uint32]func() api.Function

	// resCanon maps this instance's local resource type indices to the
	// composition-global id used as the shared handle table's tag. Non-nil only
	// for a sub-instance of a composition; nil means tag by raw index (the flat
	// single-component / WASI behavior). Threaded into resolveHandleArg so
	// borrow/own args to this component's own methods tag consistently with the
	// resource canons.
	resCanon func(uint32) uint32

	// resTag is the table tag of the handles to resource type index rt, as
	// this component's types name it: what its resource builtins, and a host
	// import's results, tag them with. See handleTag.
	resTag func(rt uint32) uint32

	// resourceOrigin maps a canonicalized (post-resCanon) local resource tag
	// this instance IMPORTS to the resourceIdentity of the sub-instance that
	// ultimately DEFINES it -- populated (only for resources actually
	// received through a composition instantiate-arg) by
	// instantiateNestedInstances, regardless of whether this instance itself
	// re-exports the resource under any name. See originOf and
	// translateResourceFD's use of it: a provider's resource type index that
	// isn't among ITS OWN exports (e.g. a component that merely re-uses a
	// resource it imported from a further sibling, never re-exporting it,
	// like $D in drop-cross-task-borrow.wast) still needs to be recognized as
	// "the same resource" as whatever local tag a THIRD sibling imports it
	// under -- name-matching against exportedResourceDefs alone can't see
	// that, since the provider's own exports never mention the resource by
	// name. nil for an instance that imports no resources via composition.
	resourceOrigin map[uint32]resourceIdentity

	// comp is the decoded component this instance was instantiated from, read by
	// a parent composition when wiring this instance's exported resources into a
	// sibling's imports. nil for instances not part of a composition.
	comp *binary.Component

	// resources is this instance's resource handle table (see resource.go),
	// shared by every resource type the instance declares or imports. It is
	// always non-nil, even for instances with no resource canons, so callers
	// never need a nil check.
	resources *handleTable

	// hostResources is the embedder's handle table: the composition root's
	// (see nesting.hostResources). It is resources itself on the root, and
	// differs only on a nested component, whose host imports then move the
	// handles nested in their args and results across (hostHandleTransfer).
	hostResources *handleTable

	// coreModuleCount is the number of EMBEDDED core modules (binary.Component
	// CoreModules, instantiated via a Kind == 0x00 "instantiate" core
	// instance) this Instance wired up -- set only by the general graph
	// engine (graph.go); zero for the simpler single-module paths, which
	// callers can already infer have exactly one. See CoreModuleCount.
	coreModuleCount int

	// wasiCalls records, in the order the graph engine wired them, the
	// "iface.func" name of every canon lower it resolved (WASI or not) --
	// set only by the general graph engine. See WASICalls.
	wasiCalls []string

	// hostState holds whatever host implementations registered via
	// WithHostState -- see config.hostState.
	hostState map[any]any

	// isGuestResource reports whether a component resource type index names a
	// GUEST-owned (locally-defined) resource, as opposed to a host-owned one
	// imported from an instance. Set by the graph engine (from comp); nil on
	// the trivial no-import path (no guest resources). Used by resolveArgHandles
	// to decide whether an own/borrow arg's handle must be converted to a rep.
	isGuestResource func(resourceTypeIdx uint32) bool

	// --- Async runtime state (docs/component-model-async-runtime-design.md
	// §1.2). Every field below is untouched (stays at its zero value) by a
	// component with no async export, so a sync-only Instance pays two bool
	// initializations and nothing else. ---

	// sched is the scheduler used while an async task is active -- see
	// sched's doc and invokeAsyncCallback. A *pointer*, not a value (Phase 3
	// forced change #1, docs/component-model-async-phase3-design.md §0):
	// cross-instance resumption (guest<->guest async lower, §3) requires
	// that A's WAIT drive can resume B's parked task, so every Instance in
	// one composition TREE shares the same *sched, created by the root
	// instantiation and inherited by instantiateNestedInstances via
	// nesting.sched. A flat (non-composed) instance is its own tree
	// root and behaves exactly as before this change (its own private
	// scheduler, just heap-allocated instead of inline).
	sched *sched

	// numWaitingToEnter counts guestTasks currently parked at parkEntry on
	// this instance (Phase 3, mirrors the reference's FIFO fairness at
	// ~492-495): a later caller may not enter ahead of an earlier one still
	// waiting for backpressure/exclusive to clear. See task.go's tryEnter.
	numWaitingToEnter int

	// activeTask is non-nil for the duration of invokeAsyncCallback: the
	// task currently on the (single, implicit) async call stack. The
	// task.return/context.get/context.set builtins resolve "current task"
	// through this field (mirroring the reference's current_task()), since
	// they are ordinary core funcs with no other way to reach the call in
	// progress. nil outside an async call, and always nil for a purely
	// synchronous Instance.
	activeTask *task

	// exclusiveHeld mirrors the reference's inst.exclusive_thread (collapsed
	// to a bool: there is at most one task, so "who holds it" is always
	// activeTask when held). See task.go's enterTask/exitTask and
	// invokeAsyncCallback's callback loop for the set/clear sites.
	exclusiveHeld bool

	// exclusiveOwner is WHICH task holds exclusiveHeld -- nil iff
	// !exclusiveHeld (docs/component-model-async-stackful-design.md §5).
	// A pure-callback composition never observes it (exclusiveOwner is
	// always either nil or the one running task, so every existing
	// "!exclusiveHeld" conjunct evaluates identically whether or not it
	// also checks ownership); it becomes load-bearing only once a stackful
	// task HOLDS its own exclusive across its own suspension (unlike the
	// callback loop, which releases it around every WAIT/YIELD) -- a
	// parked callback task in the SAME instance must still treat that as
	// "held by someone else", while the stackful task's own re-entry
	// attempts must not deadlock against itself.
	exclusiveOwner *task

	// backpressure mirrors the reference's inst.backpressure -- incremented/
	// decremented by the backpressure.inc/dec builtins. It survives across
	// calls (a guest that raises it and returns leaves it raised for the
	// NEXT Call), which is why it lives on Instance rather than task.
	backpressure int

	// mayEnter/mayLeave mirror the reference's inst.may_enter/may_leave --
	// real trap-bearing gates: mayEnter guards re-entrant Call into an
	// async export from within another call on the same Instance (Store
	// .lift's trap_if(!may_enter_from)); mayLeave guards every async
	// builtin (their trap_if(!may_leave)). Initialized true (see
	// instantiateGraph); this milestone never toggles mayLeave false
	// anywhere (that only matters once a sync post-return context needs to
	// reject async builtins, which first-light's shape never exercises).
	mayEnter bool
	mayLeave bool

	// reallocTask is the task a realloc runs as, and reallocCaller the
	// task and thread it interrupts: see BeginRealloc.
	reallocTask   task
	reallocCaller struct {
		task   *task
		thread *guestThread
	}

	// mayBlockSync is set at graph-bind time when this instance's core
	// module(s) can reach a MID-CORE-CALL blocking site from a callback
	// task: a SYNC (no async opt) stream/future copy canon, or a sync
	// canon-lowered import whose target is an async lift (callback or
	// stackful). Callback tasks of such an instance, when started by a
	// GUEST caller (startAsyncExportTask, never invokeAsyncCallback's
	// host-entry call), run their core/callback invocations on a
	// per-segment goroutine (guestTask.promoted) so those sites can park
	// instead of nested-driving the shared scheduler -- see guestTask.block
	// and docs/component-model-async-final3-fable.md §1. Instances without
	// such sites (the overwhelmingly common case: async lowers + callback
	// WAITs only) never pay a goroutine.
	mayBlockSync bool

	// mayThreadSwitch is set at graph-bind time when this instance binds any
	// cooperative-thread canon (thread.yield, thread.suspend, the four
	// switch/promote built-ins, thread.new-indirect). Only those can make a
	// NON-async-typed call's implicit thread the target of a resume, and only
	// then does that thread have to be an independently resumable continuation
	// rather than frames sitting inline on the caller's goroutine -- see
	// runSyncCore, which spawns a goroutine for exactly this case. An instance
	// that binds none (every sync component, wasi included) keeps calling
	// straight through with no goroutine and no scheduler.
	mayThreadSwitch bool

	// syncTaskNeeded is set at graph-bind time when this instance wires any
	// canon builtin that resolves the CURRENT TASK at call time (task.return,
	// task.cancel, context.get/set, backpressure.inc/dec, waitable-set.wait/
	// poll -- the requireActiveTask/blockingTask family, async_builtins.go).
	// Only then does invokeEntered install an implicit sync task (the
	// reference's canon_lift creates a Task for EVERY call,
	// definitions.py:2144-2202; current_task() always resolves, :315-316).
	// False for every component with no such canon -- the sync call path
	// stays byte-identical (no activeTask write, no allocation, concurrent
	// sync Call stays race-free).
	syncTaskNeeded bool

	// syncBase is the innermost implicit sync task currently beneath this
	// instance's call stack (nil when none). leaveRun/suspendRun restore
	// activeTask to it instead of nil, so an async bracket that runs NESTED
	// under a sync call (a nested sched.drive resuming one of THIS
	// instance's parked tasks) cannot strand the sync caller task-less. Always
	// nil for every pre-implicit-task flow, making the restore a no-op there.
	syncBase *task

	// threads is this instance's thread.* index space (design
	// docs/component-model-async-threads-design-fable.md §3/§4.3/§12 Stage
	// C): the reference's inst.threads (definitions.py:201/:509). Stage C
	// only ever populates it lazily via thread.index's implicitThreadMarker
	// slot (thread.go); Stage D's spawned guestThreads share the same table.
	// Always its zero value (empty) for every instance that never binds a
	// thread.* canon.
	threads threadTable

	// activeThread is non-nil exactly while a SPAWNED guestThread's goroutine
	// holds the baton (design §5.2): set at guestThread.run's entry and
	// around guestThread.block's park, cleared at guestThread.run's exit and
	// while parked. nil means the current thread is the implicit thread of
	// activeTask (or no thread at all) -- the overwhelmingly common case,
	// including every one of the 29 non-thread.new-indirect-execution suites,
	// where this field is permanently nil. Baton-serialized: only the
	// goroutine holding the baton ever reads or writes it -- same discipline
	// as activeTask itself (task.go's enterRun/suspendRun).
	activeThread *guestThread

	// inHostCall counts nested host-import invocations currently on the Go
	// call stack (bracketed by buildHostWrapper/buildAsyncHostWrapper). Along
	// with sched.pumping, it is how requireSchedulable (stream_host.go)
	// proves a StreamWriter/StreamReader/FutureWriter/FutureReader call is
	// happening on the instance's driving goroutine rather than from an
	// arbitrary concurrent goroutine (docs/component-model-async-phase2-design.md
	// §3.2). Phase 2 addition; always 0 for a component with no async host
	// import in flight.
	inHostCall int

	// lateErr is the trap of a task that ran after its call returned, driven
	// by a host stream op (see settle): the next call reports it.
	lateErr error
}

// CoreModuleCount returns the number of embedded core modules (real,
// non-synthetic core wasm binaries from the component's CoreModules section)
// this Instance instantiated. Only meaningful for a component instantiated
// via the general graph engine (graph.go), i.e. one with more than one
// embedded core module; see needsGraphPath.
func (in *Instance) CoreModuleCount() int { return in.coreModuleCount }

// WASICalls returns the "iface.func" name of every canon-lower this
// Instance's graph engine wired up, in the order they were declared in the
// component binary. Only meaningful for a component instantiated via the
// general graph engine (graph.go).
func (in *Instance) WASICalls() []string { return in.wasiCalls }

// boundExport binds a component export to the core function that implements
// it and to the module that provides the linear memory / cabi_realloc used to
// lower parameters and lift results across the call.
type boundExport struct {
	mod      api.Module      // exports funcName
	memMod   api.Module      // holds the memory lowering and lifting use; mod unless the lift names another
	funcName string          // core export name to call
	fd       binary.FuncDesc // component-level func type (lift signature)
	enc      abi.Encoding    // the lift's string-encoding

	// resolve is the type resolver fd's own TypeRefs were resolved through at
	// bind time (finalizeBoundExport) -- i.e. the DEFINING component's own
	// comp.ResolveType, not necessarily whatever Instance ends up dispatching
	// this export. Every production lower/lift path (paramSteps, resultType,
	// paramTypes -- all precomputed once by finalizeBoundExport) already
	// bakes this in and never needs it again at call time; it is carried
	// here purely so ANY caller that must resolve one of fd's nested TypeRefs
	// itself (list/record/variant element types, walked lazily) uses the
	// SAME resolver those precomputed fields were built with, instead of
	// defaulting to the CALLING Instance's own comp.ResolveType -- wrong the
	// moment this boundExport was reached via a func alias re-exporting a
	// SIBLING component's export (bindFuncExportGraph's isLift==false path,
	// e.g. big-interleaving-test.wast's top-level `(alias export $driver
	// "run" (func $run))`): $run's fd carries $Driver's OWN internal type
	// indices (a list<command> param's TypeRef reaches deep into $Driver's
	// TypeSpace), meaningless against the aliasing component's ($Tester's)
	// much smaller TypeSpace. See wast_conformance_test.go's wastConvert,
	// the one place outside finalizeBoundExport that resolves an fd TypeRef
	// on demand (to turn a spec-test JSON fixture into an abi.Value).
	resolve abi.Resolver

	// postReturnFuncName is the core export to call, on mod, after lifting
	// the result -- the canon lift's post-return option (CanonOpt kind
	// 0x05). Empty when the lift declares no post-return. Per
	// definitions.py's canon_lift, it is called with the same flat core
	// values the lift produced (not the lifted abi.Value), after lifting has
	// finished reading them, so the guest can free/reuse any memory the call
	// allocated (e.g. a returned string's backing bytes).
	postReturnFuncName string

	// reallocFuncName is the core export naming the canon lift's realloc option
	// (CanonOpt kind 0x04), used to grow guest memory when lowering params
	// (strings/lists) into it. The spec lets a component name this func
	// anything -- wasm-tools' own components export it as "realloc", not the
	// "cabi_realloc" that cargo-component/wit-bindgen guests happen to use --
	// so it is resolved from the canon opt, not a fixed name. Empty for the
	// trivial single-module path (no canon opts decoded), where
	// finalizeBoundExport falls back to "cabi_realloc".
	reallocFuncName string

	// reallocMod is the core instance that exports reallocFuncName, when the
	// canon lift's realloc option targets a DIFFERENT core instance than the
	// lift's own core func (legal per the ABI: the option is a plain core
	// func index, not required to co-locate with the lift's core func --
	// cross-abi-calls.wast's $Memory/$Core split). nil means reallocFuncName
	// (if any) lives on mod, the common case. The memory itself needs no
	// twin field: mod reaches the shared memory through its own (imported)
	// memory index space, and lowering reads bytes via memoryBytesOf(mod) as
	// today -- see resolveReallocFuncGraph's doc.
	reallocMod api.Module

	// home is the *Instance that DEFINES this export -- the one whose own
	// `canon lift` produced this boundExport -- recorded whenever that is NOT
	// the Instance holding it in its exports map. It is set every time a
	// boundExport is re-exposed out of a nested sub-Instance, either through
	// a func alias naming it (bindFuncExportGraph's isLift==false branch) or
	// as one member of an instance alias projecting a whole interface
	// (bindInstanceExportGraph's projection arm) -- between them, the shape
	// every composed component republishes its inner halves' exports with.
	// nil in the overwhelmingly common case, where an export's owner IS
	// whatever Instance calls invoke() on it.
	//
	// The owner is what the whole call has to run against, because the whole
	// call was bound against it:
	//
	//   - Its async runtime state (activeTask, exclusiveHeld, mayEnter,
	//     numWaitingToEnter, ...) is per-Instance -- sched is the only
	//     per-composition-tree-shared async field -- and every blocking
	//     builtin's closure was bound against the definer at ITS own
	//     instantiation time, so invoke() must dispatch
	//     invokeAsyncCallback/invokeStackful there (the async .wast suites'
	//     standard shape: an outer anonymous component instantiating $C/$D
	//     and `(alias export $d "run")`-ing $D's export back out).
	//   - The same holds for a plain SYNC lift whose definer binds a canon
	//     that resolves the current task at call time (task.return,
	//     context.get/set, backpressure.inc/dec, waitable-set.wait/poll, or a
	//     thread.* canon): invokeEntered installs its syncImplicit task on
	//     whichever Instance runs the call, while those closures read the
	//     DEFINER's activeTask.
	//   - lowerParams/liftResult mint and reduce this export's own<R>/
	//     borrow<R> handles in in.resources, tagged through in.resCanon and
	//     in.isGuestResource, and the fd states the DEFINER's resource type
	//     indices. A component that merely republishes an interface has no
	//     entry for those resources at all: it never composed them into
	//     itself.
	//   - Resolving fd's nested TypeRefs needs the definer's TypeSpace; see
	//     the resolve field just above, which carries exactly that. Routing
	//     invoke() to the owner is what makes `in.resolve == be.resolve` hold
	//     inside invokeEntered, so every in.resolve site there is right for
	//     free.
	//
	// Set unconditionally, where an earlier version set it only for the async
	// shapes that first needed it. A wrapper re-exposing a plain SYNC lift is
	// precisely what `wac compose` and `wasm-tools compose` emit, and a
	// SECOND composition over such a wrapper must reach past it to the real
	// definer for all four reasons above -- see reexposedSubExport, which
	// records this, for what went wrong without it. Only set when it is not
	// already set, so a MULTI-level re-export keeps pointing at the deepest
	// true owner rather than at the intermediate wrapper.
	home *Instance

	// homeName is the export key `home` files this boundExport under in its
	// OWN exports map -- an "iface#member" key or a bare func name. Set
	// together with home, and needed alongside it because the two names need
	// not agree: nothing in the binary format ties a re-exposing wrapper's
	// export name to the name the definer publishes the same export under, so
	// a composer may rename an interface (or a bare func) at every level. See
	// instanceArgTarget.projection for the identical independence one level
	// down. Consulted through ownerOf by everything that has to invoke the
	// export on its owner -- delegatingHostImport and guestAsyncTarget --
	// both to look it up there and to name it in a diagnostic.
	homeName string

	// asyncCallback is true when this export is an async lift with a
	// callback option (CanonOpt kind 0x06 async + 0x07 callback) -- see
	// bindFuncExportGraph. invoke() routes such an export to
	// invokeAsyncCallback instead of the synchronous path.
	asyncCallback bool

	// stackful is true when this export is a STACKFUL lift
	// (docs/component-model-async-stackful-design.md §9): either an
	// async-TYPED func's canon lift with no callback option
	// (stackfulAsyncOpts also true -- the async-no-callback sub-shape,
	// results via task.return), or a canon lift with NO async option at
	// all of an async-TYPED func (stackfulAsyncOpts false -- the sync-opts
	// sub-shape, results lifted from flat core results; this is the shape
	// every stackful conformance suite exercises). invoke() routes such an
	// export to invokeStackful instead of the plain synchronous path.
	// asyncCallback and stackful are mutually exclusive.
	stackful          bool
	stackfulAsyncOpts bool

	// callbackFuncName/callbackFn are the async lift's callback option
	// (CanonOpt kind 0x07) resolved exactly like postReturnFuncName/
	// postReturnFn above: a core export name, resolved to an api.Function
	// once at bind time. Meaningful only when asyncCallback is true.
	callbackFuncName string
	callbackFn       api.Function

	// coreFn/postReturnFn/reallocFn are api.Function handles resolved ONCE,
	// at bind time (see finalizeBoundExport), instead of via a fresh
	// mod.ExportedFunction lookup on every invoke() call. This matters
	// because the native engine allocates a whole callEngine (~10KB) per
	// ExportedFunction(name).Call -- see
	// internal/engine/native/call_engine.go's NewFunction doc, "resolve
	// once, reuse" -- and invoke() used to call ExportedFunction 2-3 times
	// per Call (core func, cabi_realloc, post-return).
	//
	// coreFn/postReturnFn may be nil (mod doesn't export the name); invoke()
	// keeps the exact same nil-check/error message it always surfaced from a
	// failed lookup, just against the cached field instead of a fresh one.
	// reallocFn is nil when mod exports no "cabi_realloc" -- reallocOf's
	// lazy nil-check semantics (fail only when actually needed) are
	// preserved by cachedReallocOf.
	coreFn       api.Function
	postReturnFn api.Function
	reallocFn    api.Function

	// reallocCall is the ctx-free realloc callback built once from reallocFn
	// (finalizeBoundExport), so invoke's per-call abi.Realloc is a stack struct
	// literal rather than a fresh closure. nil when the module exports no
	// cabi_realloc (then abi.Realloc.grow fails loud).
	reallocCall func(context.Context, uint32, uint32, uint32, uint32) (uint32, error)

	// memFn is the live-memory accessor the per-invoke abi.Realloc carries
	// (abi.Realloc.Mem), built once here for the same reason reallocCall is:
	// cachedReallocOf must stay a plain struct literal with no closure
	// allocation on the hot lowering path.
	//
	// It is built from be.memMod, NEVER from be.reallocMod. When a canon lift's
	// realloc option targets a different core instance (see reallocMod's doc,
	// cross-abi-calls.wast's $Memory/$Core split) the realloc lives on one
	// module and the MEMORY being written on another; taking the accessor from
	// the realloc's module would compile, pass every same-instance test, and
	// silently refresh from the wrong linear memory.
	memFn func() []byte

	// The fields below cache fd's ABI flattening / type resolution, computed
	// once at bind time (finalizeBoundExport) instead of on every invoke()
	// call -- fd is immutable once bound, so LowerFlat/LiftFlat.
	// resolveTypeRef/abi.Flatten/abi.FlattenFunc always recompute the exact
	// same values for the life of the boundExport. A resolution/flatten
	// error is cached rather than failing bind, so it still surfaces from
	// the same call-time code path (with the same message) as before this
	// caching existed -- see finalizeBoundExport's doc.
	coreParamsWant, coreResultsWant []string
	flattenErr                      error

	// coreResultCount is the core func's actual declared result count (from its
	// signature), resolved once at bind time. invoke slices the CallWithStack
	// buffer to exactly this many results so liftResult's length checks still
	// catch a core-vs-component result-count mismatch (which Call's returned
	// slice used to surface).
	coreResultCount int

	paramTypes      []binary.TypeDesc
	paramUsesMemory []bool
	paramErrs       []error
	paramSteps      []abi.LowerStep

	// paramHasResource[i] is true when param i's type contains an own/borrow
	// at ANY depth (top-level, or nested in a record/list/variant/...). Calling
	// a guest export must then walk the arg value and convert every GUEST-owned
	// resource handle to the guest's rep (resolveArgHandles); a HOST-owned
	// resource keeps its handle. Gating on this flag avoids walking args with no
	// resources at all. Computed from the type structure at bind time.
	paramHasResource []bool

	// paramsSpill is true when the whole parameter list flattens beyond
	// MaxFlatParams: FlattenFunc collapses the core signature to a single i32
	// pointer, so lowerParams stores the entire list to memory as paramTuple
	// (a tuple of the param types) instead of lowering each param. paramTuple
	// is set only when paramsSpill.
	paramsSpill bool
	paramTuple  binary.TupleDesc

	hasResult        bool
	tooManyResults   int // > 0: fd declares this many (>1) named results
	resultType       binary.TypeDesc
	resultUsesMemory bool
	resultFlatKinds  []string
	resultStep       abi.LiftStep // compiled result-lift plan (see abi.CompileLift)
	resultNest       *asyncNest   // the streams, futures and error contexts nested in the result
	resultHasOwn     bool         // the result contains an own<T>, which liftResult checks
	resultErr        error
}

// finalizeBoundExport resolves be's core func handles and precomputes its ABI
// flattening/type-resolution metadata, both exactly once. Called by every
// site that constructs a boundExport (instantiateComponent, bindFuncExport,
// bindFuncExportGraph), after be.mod/funcName/fd/postReturnFuncName are set.
//
// Deliberately never fails: a lookup or resolution that would have errored
// happens exactly as before this existed, just later -- invoke()/lowerParams/
// liftResult check the cached field (a nil api.Function, or a non-nil cached
// error) at call time and produce the identical error message a fresh
// lookup/resolve would have. This keeps bind-time behavior (and every
// existing error-surfaces-from-Call test) unchanged while still doing the
// resolution/computation only once rather than on every invoke() call.
// boundExportABI is the ABI flattening/type-resolution half of a boundExport's
// finalized metadata -- everything finalizeBoundExport computes EXCEPT the
// per-instance core func handles. It is a pure function of (fd, resolve), both
// derived from the immutable component, so it is identical across every
// instantiation of the same component and can be cached and shared (read-only
// during invoke) -- see CompileCache.abiFor.
type boundExportABI struct {
	coreParamsWant, coreResultsWant []string
	flattenErr                      error

	paramTypes      []binary.TypeDesc
	paramUsesMemory []bool
	paramErrs       []error
	paramSteps      []abi.LowerStep // compiled per-param lower plan (see abi.CompileLower)

	paramHasResource []bool           // param i's type contains an own/borrow (pure; applied only on the graph path)
	paramsSpill      bool             // params flatten beyond MaxFlatParams -> stored to memory as a tuple
	paramTuple       binary.TupleDesc // the whole-param-list tuple, valid when paramsSpill

	hasResult        bool
	tooManyResults   int
	resultType       binary.TypeDesc
	resultUsesMemory bool
	resultFlatKinds  []string
	resultStep       abi.LiftStep
	resultNest       *asyncNest
	resultHasOwn     bool
	resultErr        error
}

// computeBoundExportABI does the flatten/resolve work finalizeBoundExport used
// to do inline. Pure (no per-instance state); resolution/flatten errors are
// recorded in the returned struct rather than surfaced, preserving
// finalizeBoundExport's deliberate "never fails, surfaces at call time" contract.
func computeBoundExportABI(fd binary.FuncDesc, resolve abi.Resolver, enc abi.Encoding) *boundExportABI {
	m := &boundExportABI{}
	m.coreParamsWant, m.coreResultsWant, m.flattenErr = abi.FlattenFunc(fd, resolve, "lift")

	m.paramTypes = make([]binary.TypeDesc, len(fd.Params))
	m.paramUsesMemory = make([]bool, len(fd.Params))
	m.paramErrs = make([]error, len(fd.Params))
	m.paramSteps = make([]abi.LowerStep, len(fd.Params))
	for i, p := range fd.Params {
		pt, err := resolveTypeRef(&p.Type, resolve)
		if err != nil {
			m.paramErrs[i] = err
			continue
		}
		m.paramTypes[i] = pt
		m.paramUsesMemory[i] = usesMemory(pt, resolve)
		// Compile the per-param lower plan once (the spill decision's Flatten
		// happens here, not per call). A compile error is recorded like a
		// resolve error -- surfaced at call time via paramErrs.
		step, err := abi.CompileLower(pt, resolve)
		if err != nil {
			m.paramErrs[i] = err
			continue
		}
		m.paramSteps[i] = step
	}

	// paramHasResource[i]: does param i's type contain an own/borrow at any
	// depth (drives resolveArgHandles at call time)? Pure over (fd, resolve);
	// finalizeBoundExport applies it only on the graph path.
	m.paramHasResource = make([]bool, len(m.paramTypes))
	for i, pt := range m.paramTypes {
		if pt != nil {
			m.paramHasResource[i] = typeContainsResource(pt, resolve, 0)
		}
	}

	// Whole-parameter-list spill: when the params flatten beyond MaxFlatParams,
	// FlattenFunc collapsed coreParamsWant to a single i32 pointer, so lowerParams
	// stores the whole list to memory as a tuple.
	rawFlat := 0
	for _, pt := range m.paramTypes {
		if pt == nil {
			continue
		}
		if fl, err := abi.Flatten(pt, resolve); err == nil {
			rawFlat += len(fl)
		}
	}
	if rawFlat > abi.MaxFlatParams {
		m.paramsSpill = true
		elems := make([]binary.TypeRef, len(fd.Params))
		for i, p := range fd.Params {
			elems[i] = p.Type
		}
		m.paramTuple = binary.TupleDesc{Elements: elems}
	}

	resultRefs := funcResultTypeRefs(fd)
	switch {
	case len(resultRefs) > 1:
		m.tooManyResults = len(resultRefs)
	case len(resultRefs) == 1:
		m.hasResult = true
		rt, err := resolveTypeRef(&resultRefs[0], resolve)
		if err != nil {
			m.resultErr = err
			return m
		}
		m.resultType = rt
		m.resultNest = newAsyncNest(rt, resolve, false)
		m.resultUsesMemory = usesMemory(rt, resolve)
		m.resultHasOwn = typeContainsResource(rt, resolve, 0)
		flatKinds, err := abi.Flatten(rt, resolve)
		if err != nil {
			m.resultErr = err
			return m
		}
		m.resultFlatKinds = flatKinds
		step, err := abi.CompileLift(rt, resolve, enc)
		if err != nil {
			m.resultErr = err
			return m
		}
		m.resultStep = step
	}
	return m
}

// resourceTypeIdxOf returns the resource type index of an own<T>/borrow<T>
// type descriptor, and ok=false for anything else.
func resourceTypeIdxOf(t binary.TypeDesc) (uint32, bool) {
	switch d := t.(type) {
	case binary.OwnDesc:
		return d.ResourceType, true
	case binary.BorrowDesc:
		return d.ResourceType, true
	default:
		return 0, false
	}
}

// maxResourceWalkDepth guards typeContainsResource/resolveArgHandles against a
// pathological (cyclic) type graph; real WIT nesting is shallow.
const maxResourceWalkDepth = 64

// typeContainsResource reports whether t's type tree contains an own/borrow at
// any depth. Used to gate the per-call resolveArgHandles walk to args that
// actually carry a resource handle.
func typeContainsResource(t binary.TypeDesc, resolve abi.Resolver, depth int) bool {
	if depth > maxResourceWalkDepth {
		return false
	}
	switch d := t.(type) {
	case binary.OwnDesc, binary.BorrowDesc:
		return true
	case binary.StreamDesc, binary.FutureDesc:
		// Phase 2: a stream/future value needs the exact same per-arg
		// handle-table translation resource own/borrow gets (see
		// resolveArgHandlesDepth's StreamDesc/FutureDesc cases below) --
		// reusing paramHasResource's existing gate/plumbing rather than
		// adding a parallel bind-time flag array.
		return true
	case binary.PrimitiveDesc:
		return d.Prim == "error-context" // same reasoning, for error-context
	case binary.ListDesc:
		return typeRefContainsResource(&d.Element, resolve, depth)
	case binary.FixedListDesc:
		return typeRefContainsResource(&d.Element, resolve, depth)
	case binary.MapDesc:
		return typeRefContainsResource(&d.Key, resolve, depth) || typeRefContainsResource(&d.Value, resolve, depth)
	case binary.OptionDesc:
		return typeRefContainsResource(&d.Element, resolve, depth)
	case binary.RecordDesc:
		for i := range d.Fields {
			if typeRefContainsResource(&d.Fields[i].Type, resolve, depth) {
				return true
			}
		}
	case binary.TupleDesc:
		for i := range d.Elements {
			if typeRefContainsResource(&d.Elements[i], resolve, depth) {
				return true
			}
		}
	case binary.VariantDesc:
		for i := range d.Cases {
			if d.Cases[i].Type != nil && typeRefContainsResource(d.Cases[i].Type, resolve, depth) {
				return true
			}
		}
	case binary.ResultDesc:
		if d.Ok != nil && typeRefContainsResource(d.Ok, resolve, depth) {
			return true
		}
		if d.Err != nil && typeRefContainsResource(d.Err, resolve, depth) {
			return true
		}
	}
	return false
}

func typeRefContainsResource(ref *binary.TypeRef, resolve abi.Resolver, depth int) bool {
	t, err := resolveTypeRef(ref, resolve)
	if err != nil {
		return false
	}
	return typeContainsResource(t, resolve, depth+1)
}

// typeContainsAsyncValueNested reports whether t contains a stream/future/
// error-context type STRICTLY BELOW the top level: one the abi lifts and
// lowers as a bare uint32 handle inside a record/list/variant/tuple/option/
// result, which an asyncNest then moves across (async_nested.go).
func typeContainsAsyncValueNested(t binary.TypeDesc, resolve abi.Resolver, depth int) bool {
	if depth > maxResourceWalkDepth {
		return false
	}
	if depth > 0 {
		switch d := t.(type) {
		case binary.StreamDesc, binary.FutureDesc:
			return true
		case binary.PrimitiveDesc:
			if d.Prim == "error-context" {
				return true
			}
		}
	}
	switch d := t.(type) {
	case binary.ListDesc:
		return typeRefContainsAsyncValueNested(&d.Element, resolve, depth)
	case binary.FixedListDesc:
		return typeRefContainsAsyncValueNested(&d.Element, resolve, depth)
	case binary.MapDesc:
		return typeRefContainsAsyncValueNested(&d.Key, resolve, depth) || typeRefContainsAsyncValueNested(&d.Value, resolve, depth)
	case binary.OptionDesc:
		return typeRefContainsAsyncValueNested(&d.Element, resolve, depth)
	case binary.RecordDesc:
		for i := range d.Fields {
			if typeRefContainsAsyncValueNested(&d.Fields[i].Type, resolve, depth) {
				return true
			}
		}
	case binary.TupleDesc:
		for i := range d.Elements {
			if typeRefContainsAsyncValueNested(&d.Elements[i], resolve, depth) {
				return true
			}
		}
	case binary.VariantDesc:
		for i := range d.Cases {
			if d.Cases[i].Type != nil && typeRefContainsAsyncValueNested(d.Cases[i].Type, resolve, depth) {
				return true
			}
		}
	case binary.ResultDesc:
		if d.Ok != nil && typeRefContainsAsyncValueNested(d.Ok, resolve, depth) {
			return true
		}
		if d.Err != nil && typeRefContainsAsyncValueNested(d.Err, resolve, depth) {
			return true
		}
	}
	return false
}

func typeRefContainsAsyncValueNested(ref *binary.TypeRef, resolve abi.Resolver, depth int) bool {
	t, err := resolveTypeRef(ref, resolve)
	if err != nil {
		return false
	}
	return typeContainsAsyncValueNested(t, resolve, depth+1)
}

// resolveArgHandles walks an argument value against its type and replaces every
// GUEST-owned own/borrow HANDLE with the guest's REP (the guest's core func
// takes reps for resources it owns). HOST-owned resources (in.isGuestResource
// false) keep their handle -- the guest holds it to call host methods back.
// The value is rebuilt (not mutated in place) only along paths that carry a
// resource; leaf and resource-free subtrees are returned unchanged. Own handles
// use TakeOwn (ownership transfers to the guest), borrow handles use Rep.
//
// A borrow of a host resource is lent for the call: see lendHostBorrow, which
// creates *scope the first time it needs one.
func (in *Instance) resolveArgHandles(v abi.Value, t binary.TypeDesc, scope **task) (abi.Value, error) {
	return in.resolveArgHandlesDepth(v, t, 0, scope)
}

// lendHostBorrow lends the callee the host resource behind the handle v the
// host holds: a borrow handle scoped to this call, which the callee drops
// before it returns (lower_borrow, definitions.py ~1813-1815). Passing v
// itself would let that drop take the host's own handle, and run the
// resource's destructor.
//
// The handle's own entry names the resource -- the tag the host minted it
// under -- since an export's parameter types use the component's indices.
func (in *Instance) lendHostBorrow(v abi.Value, rt uint32, scope **task) (abi.Value, error) {
	h, ok := v.(uint32)
	if !ok {
		return nil, fmt.Errorf("borrow<%d> arg: expected a uint32 handle, got %T", rt, v)
	}
	raw, ok := in.resources.getEntry(h)
	e, isRes := raw.(*resourceEntry)
	if !ok || !isRes {
		return nil, fmt.Errorf("borrow<%d> arg: handle %d does not name a resource the host holds", rt, h)
	}
	if e.borrowScope != nil {
		return v, nil // already a loan for this call: a delegated borrow (composition.go)
	}
	if *scope == nil {
		*scope = &task{inst: in}
	}
	return in.resources.NewBorrowScoped(e.typeIdx, e.rep, *scope), nil
}

func (in *Instance) resolveArgHandlesDepth(v abi.Value, t binary.TypeDesc, depth int, scope **task) (abi.Value, error) {
	if depth > maxResourceWalkDepth {
		return v, nil
	}
	switch d := t.(type) {
	case binary.OwnDesc:
		// own<T> is ALWAYS a handle to the receiver -- it manages the resource's
		// lifecycle (resource.rep/resource.drop on it). Never reduced to a rep,
		// even for a guest-defined resource (unlike borrow below). Keep as-is.
		_ = d
		return v, nil
	case binary.BorrowDesc:
		// borrow<T> of a resource the RECEIVER defines is passed as the rep (the
		// guest owns the rep meaning and reads it directly); a borrow of a
		// host/imported resource keeps its handle so the guest can call back.
		if ar, ok := v.(alreadyProviderRep); ok {
			// repToProviderHandle (composition.go) already reduced this to a
			// bare rep -- the reference's same-instance lower_borrow
			// exemption minted no handle at all, so there is nothing left
			// to look up here. See alreadyProviderRep's doc.
			return uint32(ar), nil
		}
		rt, _ := resourceTypeIdxOf(t)
		if in.isGuestResource == nil || !in.isGuestResource(rt) {
			return in.lendHostBorrow(v, rt, scope)
		}
		return resolveHandleArg(in, in, in.resources, in.resCanon, in.resolve, t, v)

	case binary.StreamDesc:
		// A stream<T> Call/CallAsync arg arrives as the *sharedStream
		// identity (returned by NewStream, or forwarded from a prior
		// takeReadableStreamEnd) -- mint a fresh READABLE end for it in
		// THIS (the callee's) table, mirroring lower_stream
		// (docs/component-model-async-phase2-design.md §2.1/§3.1).
		var shared *sharedStream
		switch sv := v.(type) {
		case *sharedStream:
			shared = sv
		case *StreamReader:
			shared = sv.shared
		default:
			return nil, fmt.Errorf("stream arg: expected a *sharedStream (from NewStream or a transferred readable end) or *StreamReader, got %T", v)
		}
		e := &streamEnd{side: sideReadable, state: copyIdle, shared: shared}
		idx := in.resources.addEntry(e)
		registerStreamEnd(e, idx)
		return idx, nil

	case binary.FutureDesc:
		var shared *sharedFuture
		switch sv := v.(type) {
		case *sharedFuture:
			shared = sv
		case *FutureReader:
			shared = sv.shared
		default:
			return nil, fmt.Errorf("future arg: expected a *sharedFuture (from NewFuture or a transferred readable end) or *FutureReader, got %T", v)
		}
		e := &futureEnd{side: sideReadable, state: copyIdle, shared: shared}
		idx := in.resources.addEntry(e)
		registerFutureEnd(e, idx)
		return idx, nil

	case binary.PrimitiveDesc:
		if d.Prim != "error-context" {
			return v, nil
		}
		// An error-context arg arrives either as an existing *ErrorContext
		// (copy semantics: mint a second handle sharing it) or a bare string
		// (host-authored message: wrap it fresh).
		switch ev := v.(type) {
		case *ErrorContext:
			return in.resources.addEntry(ev), nil
		case string:
			return in.resources.addEntry(&ErrorContext{debugMessage: ev}), nil
		default:
			return nil, fmt.Errorf("error-context arg: expected a *ErrorContext or string, got %T", v)
		}

	case binary.ListDesc:
		list, ok := v.([]abi.Value)
		if !ok {
			return v, nil
		}
		et, err := resolveTypeRef(&d.Element, in.resolve)
		if err != nil {
			return nil, err
		}
		out := make([]abi.Value, len(list))
		for i, e := range list {
			if out[i], err = in.resolveArgHandlesDepth(e, et, depth+1, scope); err != nil {
				return nil, err
			}
		}
		return out, nil

	case binary.FixedListDesc:
		// Its value has a dynamic list's shape, so it is walked as one.
		return in.resolveArgHandlesDepth(v, binary.ListDesc{Element: d.Element}, depth, scope)

	case binary.MapDesc:
		// map<K,V> despecializes to list<tuple<K,V>> (see MapDesc's doc): each
		// entry is a []abi.Value{key, value} pair, walked the same way a list
		// element is -- the tuple element type is already resolved (Key/Value
		// are TypeRefs, not indices needing a further lookup), so no resolve
		// call is needed here, unlike ListDesc's single Element.
		entries, ok := v.([]abi.Value)
		if !ok {
			return v, nil
		}
		et := binary.TupleDesc{Elements: []binary.TypeRef{d.Key, d.Value}}
		out := make([]abi.Value, len(entries))
		var err error
		for i, e := range entries {
			if out[i], err = in.resolveArgHandlesDepth(e, et, depth+1, scope); err != nil {
				return nil, err
			}
		}
		return out, nil

	case binary.RecordDesc:
		fields, ok := v.([]abi.Value)
		if !ok {
			return v, nil
		}
		out := make([]abi.Value, len(fields))
		copy(out, fields)
		for i := range d.Fields {
			if i >= len(out) {
				break
			}
			ft, err := resolveTypeRef(&d.Fields[i].Type, in.resolve)
			if err != nil {
				return nil, err
			}
			if out[i], err = in.resolveArgHandlesDepth(out[i], ft, depth+1, scope); err != nil {
				return nil, err
			}
		}
		return out, nil

	case binary.TupleDesc:
		elems, ok := v.([]abi.Value)
		if !ok {
			return v, nil
		}
		out := make([]abi.Value, len(elems))
		copy(out, elems)
		for i := range d.Elements {
			if i >= len(out) {
				break
			}
			et, err := resolveTypeRef(&d.Elements[i], in.resolve)
			if err != nil {
				return nil, err
			}
			if out[i], err = in.resolveArgHandlesDepth(out[i], et, depth+1, scope); err != nil {
				return nil, err
			}
		}
		return out, nil

	case binary.OptionDesc:
		if v == nil {
			return nil, nil
		}
		et, err := resolveTypeRef(&d.Element, in.resolve)
		if err != nil {
			return nil, err
		}
		if s, ok := v.(abi.Some); ok {
			x, err := in.resolveArgHandlesDepth(s.Value, et, depth+1, scope)
			return abi.Some{Value: x}, err
		}
		return in.resolveArgHandlesDepth(v, et, depth+1, scope)

	case binary.VariantDesc:
		vv, ok := v.(abi.VariantValue)
		if !ok || u32.OutOfRange(vv.Disc, len(d.Cases)) || d.Cases[vv.Disc].Type == nil || vv.Payload == nil {
			return v, nil
		}
		ct, err := resolveTypeRef(d.Cases[vv.Disc].Type, in.resolve)
		if err != nil {
			return nil, err
		}
		p, err := in.resolveArgHandlesDepth(vv.Payload, ct, depth+1, scope)
		if err != nil {
			return nil, err
		}
		return abi.VariantValue{Disc: vv.Disc, Payload: p}, nil

	case binary.ResultDesc:
		rv, ok := v.(abi.ResultValue)
		if !ok || rv.Payload == nil {
			return v, nil
		}
		armRef := d.Ok
		if rv.IsErr {
			armRef = d.Err
		}
		if armRef == nil {
			return v, nil
		}
		at, err := resolveTypeRef(armRef, in.resolve)
		if err != nil {
			return nil, err
		}
		p, err := in.resolveArgHandlesDepth(rv.Payload, at, depth+1, scope)
		if err != nil {
			return nil, err
		}
		return abi.ResultValue{IsErr: rv.IsErr, Payload: p}, nil

	default:
		return v, nil
	}
}

// finalizeBoundExport resolves be's per-instance core func handles and populates
// its ABI metadata (from abiCache when non-nil, else computed fresh). funcIdx
// keys the cache within comp -- see the boundExport doc and CompileCache.abiFor.
// abiCache/comp are nil for the trivial single-module path (which has no cache).
func finalizeBoundExport(be *boundExport, resolve abi.Resolver, abiCache *CompileCache, comp *binary.Component, funcIdx uint32) {
	be.resolve = resolve
	be.coreFn = be.mod.ExportedFunction(be.funcName)
	if be.postReturnFuncName != "" {
		be.postReturnFn = be.mod.ExportedFunction(be.postReturnFuncName)
	}
	if be.callbackFuncName != "" {
		be.callbackFn = be.mod.ExportedFunction(be.callbackFuncName)
	}
	reallocName := be.reallocFuncName
	if reallocName == "" {
		reallocName = "cabi_realloc" // fallback stays be.mod-only by construction (no opt => no reallocMod)
	}
	rmod := be.mod
	if be.reallocMod != nil {
		rmod = be.reallocMod
	}
	be.reallocFn = rmod.ExportedFunction(reallocName)
	be.reallocCall = coreReallocCall(be.reallocFn)
	if be.memMod == nil {
		be.memMod = be.mod
	}
	be.memFn = memAccessorOf(be.memMod) // not rmod -- see memFn's doc
	if be.coreFn != nil {
		be.coreResultCount = len(be.coreFn.Definition().ResultTypes())
	}

	var m *boundExportABI
	if abiCache != nil && comp != nil {
		m = abiCache.abiFor(comp, funcIdx, func() *boundExportABI { return computeBoundExportABI(be.fd, resolve, be.enc) })
	} else {
		m = computeBoundExportABI(be.fd, resolve, be.enc)
	}

	be.coreParamsWant, be.coreResultsWant, be.flattenErr = m.coreParamsWant, m.coreResultsWant, m.flattenErr
	be.paramTypes, be.paramUsesMemory, be.paramErrs, be.paramSteps = m.paramTypes, m.paramUsesMemory, m.paramErrs, m.paramSteps
	be.hasResult, be.tooManyResults = m.hasResult, m.tooManyResults

	// A guest export whose param contains a resource handle (at any depth) may
	// need each GUEST-owned handle converted to its rep at call time -- see
	// boundExportABI.paramHasResource and resolveArgHandles. comp is nil on the
	// trivial no-import path, which has no guest-owned resources, so the
	// (cached, pure) paramHasResource is applied only when comp != nil.
	if comp != nil {
		be.paramHasResource = m.paramHasResource
	}
	// Whole-parameter-list spill (see boundExportABI.paramsSpill) -- cached.
	be.paramsSpill, be.paramTuple = m.paramsSpill, m.paramTuple

	be.resultType, be.resultUsesMemory, be.resultFlatKinds, be.resultErr = m.resultType, m.resultUsesMemory, m.resultFlatKinds, m.resultErr
	be.resultStep, be.resultNest, be.resultHasOwn = m.resultStep, m.resultNest, m.resultHasOwn
}

// checkLifts checks what wasmparser checks of each canon lift against the
// core funcs it names, which only instantiation has the types of: the
// realloc, post-return and callback options' signatures, and that the lifted
// core func takes and returns what its func type flattens to. fnAt resolves a
// core func index; a func it cannot resolve is the binding's to report.
//
// The verdict is comp's alone -- its lifts' core funcs come from its own
// modules, or from modules whose types it declares and the type check holds
// supplied ones to -- so a CompileCache keeps it, as it keeps the type
// check's.
func checkLifts(comp *binary.Component, cfg *config, resolve abi.Resolver, fnAt func(uint32) api.Function) error {
	key := ctCheckKey{comp: comp, lifts: true}
	if cfg.typeChecked(key) {
		return nil
	}
	if err := checkLiftsOnce(comp, resolve, fnAt); err != nil {
		return err
	}
	cfg.rememberTypeChecked(key)
	return nil
}

func checkLiftsOnce(comp *binary.Component, resolve abi.Resolver, fnAt func(uint32) api.Function) error {
	i32 := api.ValueTypeI32
	for _, cn := range comp.Canons {
		if cn.Kind != binary.CanonKindLift {
			continue
		}
		fn := fnAt(cn.CoreFuncIdx)
		if fn == nil {
			continue
		}
		var async, callback bool
		for _, op := range cn.Opts {
			var want []api.ValueType
			var wantResults []api.ValueType
			var name string
			switch op.Kind {
			case ctOptAsync:
				async = true
				continue
			case ctOptRealloc:
				name, want, wantResults = "realloc", []api.ValueType{i32, i32, i32, i32}, []api.ValueType{i32}
			case ctOptPostReturn:
				name, want = "post-return", fn.Definition().ResultTypes()
			case ctOptCallback:
				callback = true
				name, want, wantResults = "callback", []api.ValueType{i32, i32, i32}, []api.ValueType{i32}
			default:
				continue
			}
			if f := fnAt(op.Idx); f != nil && !sameCoreSig(f.Definition(), want, wantResults) {
				return fmt.Errorf("component/instance: canonical option `%s` uses a core function with an incorrect signature", name)
			}
		}
		td, err := comp.ResolveType(cn.TypeIdx)
		if err != nil {
			continue // the type check reports it
		}
		fd, ok := td.(binary.FuncDesc)
		if !ok {
			continue
		}
		params, results, err := abi.FlattenFunc(fd, resolve, "lift")
		if err != nil {
			continue // the bound export reports it when called (flattenErr)
		}
		// An async lift returns through task.return, and with a callback its
		// core func returns the callback code.
		switch {
		case async && callback:
			results = []string{"i32"}
		case async:
			results = nil
		}
		def := fn.Definition()
		if got := def.ParamTypes(); !sameCoreTypes(params, got) {
			return fmt.Errorf("component/instance: lowered parameter types `%s` do not match parameter types `%s` of core function %d", coreTypesDebug(params), valueTypesDebug(got), cn.CoreFuncIdx)
		}
		if got := def.ResultTypes(); !sameCoreTypes(results, got) {
			return fmt.Errorf("component/instance: lowered result types `%s` do not match result types `%s` of core function %d", coreTypesDebug(results), valueTypesDebug(got), cn.CoreFuncIdx)
		}
	}
	return nil
}

func sameCoreSig(def api.FunctionDefinition, params, results []api.ValueType) bool {
	return slices.Equal(def.ParamTypes(), params) && slices.Equal(def.ResultTypes(), results)
}

func sameCoreTypes(flat []string, types []api.ValueType) bool {
	if len(flat) != len(types) {
		return false
	}
	for i, t := range types {
		if api.ValueTypeName(t) != flat[i] {
			return false
		}
	}
	return true
}

// coreTypesDebug and valueTypesDebug format core types as wasmparser's
// messages do: `[I32, I64]`.
func coreTypesDebug(flat []string) string {
	out := make([]string, len(flat))
	for i, t := range flat {
		out[i] = strings.ToUpper(t)
	}
	return "[" + strings.Join(out, ", ") + "]"
}

func valueTypesDebug(types []api.ValueType) string {
	out := make([]string, len(types))
	for i, t := range types {
		out[i] = api.ValueTypeName(t)
	}
	return coreTypesDebug(out)
}

// Instantiate decodes componentBytes as a WebAssembly component, instantiates
// its embedded core module(s) into r (registering caller-provided host
// implementations for any imports), and wires up the export -> canon lift ->
// core func bindings needed to call exported functions via Call.
//
// See the package doc for exactly which component shapes are supported;
// anything outside them is rejected with a descriptive error.
func Instantiate(ctx context.Context, r wazy.Runtime, componentBytes []byte, opts ...Option) (*Instance, error) {
	cfg := newConfig(opts)

	// With a CompileCache, reuse the decoded (immutable) component across
	// repeated instantiations instead of re-parsing the binary every call --
	// the decode is ~40% of a cached instantiation's allocations. Without a
	// cache, decode fresh exactly as before.
	var comp *binary.Component
	var err error
	if cfg.compileCache != nil {
		comp, err = cfg.compileCache.getOrDecode(componentBytes)
	} else {
		comp, err = binary.DecodeBytes(componentBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("component/instance: decode component: %w", err)
	}
	// A pure component-level well-formedness check (validate-no-async-abi-
	// for-sync-type.wast): every canon's `async` option must agree with the
	// func TYPE it lifts/lowers. Deliberately run BEFORE dispatching to
	// either instantiation path (which each reject an unregistered/
	// unsatisfiable import first) -- the spec expects this rejected
	// regardless of whether any host import is ever provided, e.g. `(import
	// "f" (func $f)) (canon lower (func $f) async)` with no WithImport("f")
	// registered at all must still fail with THIS text, not "only instance
	// imports are supported".
	if err := validateAsyncCanonOptsAgreeWithTypes(comp); err != nil {
		return nil, err
	}
	if err := validateCanonTypes(comp); err != nil {
		return nil, err
	}
	// The other one: every instantiation's arguments against what the
	// instantiated component imports -- likewise before any import is looked
	// at. This is also where a component supplied for a component import is
	// checked against the import's type and handed to the graph engine.
	if err := typeCheck(comp, cfg); err != nil {
		return nil, err
	}

	if needsGraphPath(comp) || needsImportPath(comp) {
		// The graph engine handles every host-import shape the old
		// instantiateWithImports did, and it instantiates internals anonymously
		// so components compose on one Runtime without name collisions -- see
		// instantiateGraph. instantiateComponent stays only for the trivial
		// single-module, no-import, no-canon-lower case.
		return instantiateGraph(ctx, r, comp, componentBytes, cfg)
	}
	return instantiateComponentWith(ctx, r, comp, componentBytes, cfg)
}

// needsGraphPath and needsImportPath together select the graph engine
// (instantiateGraph) for any component that has host imports or a non-trivial
// core structure; a component matching neither is the trivial single-embedded-
// module, no-import case that instantiateComponent handles. needsGraphPath in
// particular flags the two structural properties the graph engine's shim
// mechanism exists for: an inline-export core instance regrouping a memory or
// table (not just funcs), and a core func index space where canon-produced
// funcs (lower, resource.*) and core-level func aliases interleave.
func needsGraphPath(comp *binary.Component) bool {
	for _, ci := range comp.CoreInstances {
		if ci.Kind != 0x01 {
			continue
		}
		for _, e := range ci.Exports {
			if e.Sort != 0x00 { // not a func: memory/table/global/...
				return true
			}
		}
	}
	// A top-level core alias of anything but a func (memory/table/global --
	// CoreSort != 0x00) is beyond the trivial path, which handles only core
	// func aliases; the graph engine wires these (coreMemSpace/coreTableSpace).
	// A pure-compute cargo-component guest still aliases its own memory this
	// way, so without this it would wrongly route to instantiateComponent.
	for _, al := range comp.Aliases {
		if al.Sort == 0x00 && al.CoreSort != 0x00 {
			return true
		}
	}
	return !coreFuncSpacePartitioned(comp.CoreFuncSpace)
}

// coreFuncSpacePartitioned reports whether space fits the simple partitioned
// assumption: every CoreFuncFromCanon entry occupies a lower index than
// every CoreFuncFromAlias entry (either group may be empty). An empty space
// (no Decode-populated CoreFuncSpace, e.g. a hand-built test Component, or a
// component with no core func aliases/canons at all) trivially fits.
func coreFuncSpacePartitioned(space []binary.CoreFuncSpaceEntry) bool {
	sawAlias := false
	for _, e := range space {
		switch e.Kind {
		case binary.CoreFuncFromAlias:
			sawAlias = true
		case binary.CoreFuncFromCanon:
			if sawAlias {
				return false
			}
		}
	}
	return true
}

// needsImportPath reports whether comp needs the general, host-import-capable
// instantiation path (the graph engine) rather than instantiateComponent's
// strict "one core module, one no-argument core instance, only canon lift"
// shape. Beyond components with real WIT imports, this also covers
// self-contained components that still need the general core-instance wiring
// -- most notably a component that declares its own resource type: the
// resource.new/resource.rep/resource.drop canons for it become core funcs
// grouped into their own inline-export core instance (exactly like a lowered
// import func), which the main core module then imports by instantiate-arg,
// so the component ends up with more than one core instance even though it
// has zero component-level imports. It also covers a component whose world
// exports an interface: that shape needs zero WIT imports and only canon
// lift, but still declares a nested component instance (comp.Instances) for
// the re-export shim -- see the package doc -- which only the general path
// (bindInstanceExport) resolves; instantiateComponent's strict path rejects
// any nested component instance outright.
func needsImportPath(comp *binary.Component) bool {
	if len(comp.Imports) > 0 {
		return true
	}
	if len(comp.Instances) > 0 {
		return true
	}
	for _, exp := range comp.Exports {
		if exp.ExternType != ctSortFunc && exp.ExternType != ctSortType {
			return true
		}
	}
	for _, cn := range comp.Canons {
		if cn.Kind != 0x00 { // anything other than canon lift needs the general wiring path
			return true
		}
		// The trivial path binds a lift's core func and string encoding; a
		// memory, realloc, post-return or async option is the graph's.
		for _, op := range cn.Opts {
			if op.Kind > ctOptLatin1UTF16 {
				return true
			}
		}
	}
	if len(comp.CoreInstances) != 1 || len(comp.CoreInstances[0].Args) > 0 {
		return true
	}
	return false
}

// instantiateComponent handles the no-import (M3 STEP 2) shape. It is split
// out from Instantiate so tests can exercise every validation branch directly
// against a hand-built binary.Component, without needing binary.Decode to
// produce each specific (often hard-to-construct) shape from real wasm bytes.
func instantiateComponent(ctx context.Context, r wazy.Runtime, comp *binary.Component, componentBytes []byte) (*Instance, error) {
	return instantiateComponentWith(ctx, r, comp, componentBytes, &config{})
}

// instantiateComponentWith is instantiateComponent with cfg, whose
// CompileCache remembers that comp's lifts were checked.
func instantiateComponentWith(ctx context.Context, r wazy.Runtime, comp *binary.Component, componentBytes []byte, cfg *config) (*Instance, error) {
	if len(comp.Imports) > 0 {
		return nil, fmt.Errorf("component/instance: component declares %d import(s); use the import-aware path", len(comp.Imports))
	}
	if len(comp.Instances) > 0 {
		return nil, fmt.Errorf("component/instance: component declares %d nested component instance(s); not supported by this milestone", len(comp.Instances))
	}
	if len(comp.CoreModules) != 1 {
		return nil, fmt.Errorf("component/instance: expected exactly 1 embedded core module, found %d; multiple core modules are not supported for no-import components", len(comp.CoreModules))
	}
	if len(comp.CoreInstances) != 1 {
		return nil, fmt.Errorf("component/instance: expected exactly 1 core instance, found %d; multiple core instances are not supported for no-import components", len(comp.CoreInstances))
	}

	ci := comp.CoreInstances[0]
	if ci.Kind != 0x00 {
		return nil, fmt.Errorf("component/instance: core instance is not a module instantiation (kind %#x); inline-export core instances are not supported for no-import components", ci.Kind)
	}
	if int(ci.ModuleIdx) != 0 {
		return nil, fmt.Errorf("component/instance: core instance references core module index %d, expected the sole core module (index 0)", ci.ModuleIdx)
	}
	if len(ci.Args) > 0 {
		return nil, fmt.Errorf("component/instance: core module instantiation takes %d argument(s); core modules with their own imports are not supported for no-import components", len(ci.Args))
	}

	cm := comp.CoreModules[0]
	coreBytes, err := coreModuleBytes(cm, componentBytes)
	if err != nil {
		return nil, err
	}

	// Anonymous, as the graph path's are: a component's core modules never
	// enter the runtime's namespace, so two components embedding modules of
	// one name coexist. And with no start functions but the module's own
	// start section, which is all the component model runs.
	core, err := r.InstantiateWithConfig(ctx, coreBytes, wazy.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return nil, fmt.Errorf("component/instance: instantiate embedded core module: %w", coreLinkError(comp, 0, err))
	}

	coreFuncIdx, err := buildCoreFuncIndexSpace(comp)
	if err != nil {
		core.Close(ctx) //nolint:errcheck // best-effort cleanup; the wiring error below is what matters
		return nil, err
	}
	if err := checkResourceDtors(comp, func(idx uint32) api.Function {
		if u32.OutOfRange(idx, len(coreFuncIdx)) {
			return nil
		}
		return core.ExportedFunction(coreFuncIdx[idx])
	}); err != nil {
		core.Close(ctx) //nolint:errcheck
		return nil, err
	}
	if err := validateCanons(comp, coreFuncIdx); err != nil {
		core.Close(ctx) //nolint:errcheck
		return nil, err
	}
	resolve := typeResolver(comp)
	if err := checkLifts(comp, cfg, resolve, func(idx uint32) api.Function {
		if u32.OutOfRange(idx, len(coreFuncIdx)) {
			return nil
		}
		return core.ExportedFunction(coreFuncIdx[idx])
	}); err != nil {
		core.Close(ctx) //nolint:errcheck
		return nil, err
	}
	canonForExport, err := buildExportIndex(comp)
	if err != nil {
		core.Close(ctx) //nolint:errcheck
		return nil, err
	}

	exports := make(map[string]*boundExport, len(canonForExport))
	for name, canonIdx := range canonForExport {
		canon := comp.Canons[canonIdx]
		td, err := comp.ResolveType(canon.TypeIdx) // validated by validateCanons
		if err != nil {
			core.Close(ctx) //nolint:errcheck
			return nil, fmt.Errorf("component/instance: export %q: resolve canon type %d: %w", name, canon.TypeIdx, err)
		}
		be := &boundExport{
			mod:      core,
			funcName: coreFuncIdx[canon.CoreFuncIdx],
			fd:       td.(binary.FuncDesc), // validated by validateCanons
			enc:      canonEncoding(canon),
		}
		finalizeBoundExport(be, resolve, nil, nil, 0) // trivial path: no CompileCache
		exports[name] = be
	}

	return &Instance{resolve: resolve, exports: exports, instanceExports: buildInstanceExportIndex(exports), closers: []api.Module{core}, resources: newHandleTable(), sched: &sched{}, mayEnter: true, mayLeave: true}, nil
}

// synthInstanceCounter numbers instantiations so each gets a globally-unique
// synthesized-name namespace. A plain process-global monotonic counter is
// enough: it never repeats within a process, which is all uniqueness on a
// Runtime's module registry requires.
var synthInstanceCounter atomic.Uint64

// nextSynthNamePrefix returns a fresh, unique namespace under which one
// instantiation registers the module names wazy *synthesizes* -- the root
// core%d, the empty-import anon%d, and the private priv%d host modules -- as
// opposed to the names baked into the guest's own imports (which must be used
// verbatim, see moduleNameFor).
//
// The namespace is per-INSTANTIATION, not per-component: every call to
// Instantiate gets its own, so a Runtime can hold arbitrarily many live
// component instances at once -- distinct components AND multiple instances of
// the same component -- without their synthesized names colliding (each
// component's unreferenced root would otherwise default to the same
// "wazy:component/core0"). This is compatible with CompileCache because a
// module's registered name binds at InstantiateModule time (WithName), not at
// compile time; the cache keys on the core-module bytes, which don't include
// the name, so the same cached CompiledModule is freely re-registered under a
// new unique name each instantiation.
func nextSynthNamePrefix() string {
	return fmt.Sprintf("wazy:component/i%d/", synthInstanceCounter.Add(1))
}

// coreModuleBytes returns the slice of componentBytes holding an embedded core
// module, bounds-checked.
func coreModuleBytes(cm binary.CoreModule, componentBytes []byte) ([]byte, error) {
	if cm.Offset < 0 || cm.Size < 0 || cm.Offset+cm.Size > len(componentBytes) {
		return nil, fmt.Errorf("component/instance: core module byte range [%d:%d) is out of bounds for a %d-byte component", cm.Offset, cm.Offset+cm.Size, len(componentBytes))
	}
	return componentBytes[cm.Offset : cm.Offset+cm.Size], nil
}

// typeResolver returns an abi.Resolver over the component's full type index
// space (comp.ResolveType), not just the type-section-only comp.Types --
// see binary.Component.ResolveType's doc for what a type index can name
// (a type-section deftype, or a resolvable type-sort alias) and what fails
// loud (an unresolvable alias, e.g. one exported from an imported instance,
// or an out-of-range index). abi.Resolver's contract is a nil return for
// "not found", so a ResolveType error collapses to nil here; callers that
// need the reason call comp.ResolveType directly (see e.g. validateCanons).
func typeResolver(comp *binary.Component) abi.Resolver {
	return func(idx uint32) binary.TypeDesc {
		t, err := comp.ResolveType(idx)
		if err != nil {
			return nil
		}
		return t
	}
}

// buildCoreFuncIndexSpace walks comp.Aliases to construct the core func index
// space for a no-import component, where every alias is a core-func alias off
// the sole core instance.
func buildCoreFuncIndexSpace(comp *binary.Component) ([]string, error) {
	coreFuncIdx := make([]string, 0, len(comp.Aliases))
	for i, al := range comp.Aliases {
		if al.Sort != 0x00 {
			return nil, fmt.Errorf("component/instance: alias[%d] has non-core sort %#x; only core func aliases are supported for no-import components", i, al.Sort)
		}
		if al.TargetKind != 0x01 {
			return nil, fmt.Errorf("component/instance: alias[%d] targets kind %#x; only core-export aliases (off the sole core instance) are supported for no-import components", i, al.TargetKind)
		}
		if al.CoreSort != 0x00 {
			return nil, fmt.Errorf("component/instance: alias[%d] has core:sort %#x (not func); only core func aliases are supported for no-import components", i, al.CoreSort)
		}
		if int(al.InstanceIdx) != 0 {
			return nil, fmt.Errorf("component/instance: alias[%d] references core instance %d, expected the sole core instance (index 0)", i, al.InstanceIdx)
		}
		coreFuncIdx = append(coreFuncIdx, al.Name)
	}
	return coreFuncIdx, nil
}

// validateAsyncCanonOptsAgreeWithTypes checks, for every canon lift (kind
// 0x00) or lower (kind 0x01) in comp, that its `async` CanonOpt (kind 0x06)
// implies the func type it lifts/lowers is itself declared `async func`
// (binary.FuncDesc.Async) -- the spec's validate-no-async-abi-for-sync-
// type.wast requirement, checked here (Instantiate, before either
// instantiation path runs) since it is a pure structural property of the
// component, independent of whether any host import is ever satisfied.
//
// One-directional: only "async option present, type not async" is rejected.
// The reverse -- an async-typed func lifted/lowered with NO async option at
// all (the "stackful" sync-opts shape every stackful conformance suite
// exercises, e.g. an async-typed export whose canon lift has no async/
// callback option) -- stays legal and is not touched by this check.
//
// A lower's func type is resolvable only when canon.FuncIdx names a
// top-level func IMPORT (ComponentFuncFromImport) -- a func ALIAS
// (ComponentFuncFromAlias, e.g. `canon lower (func $sibling "x") async`)
// targets another component instance's export, whose declared type isn't
// part of THIS component's own TypeSpace/Imports and so can't be resolved
// here; no vendored suite exercises an async-mismatched alias lower, so
// that shape is silently skipped (not rejected, not asserted valid) rather
// than guessed at.
func validateAsyncCanonOptsAgreeWithTypes(comp *binary.Component) error {
	for i, cn := range comp.Canons {
		if cn.Kind != 0x00 && cn.Kind != 0x01 {
			continue
		}
		isAsync := false
		for _, opt := range cn.Opts {
			if opt.Kind == 0x06 {
				isAsync = true
				break
			}
		}
		if !isAsync {
			continue
		}

		var fd binary.FuncDesc
		var resolved bool
		switch cn.Kind {
		case 0x00: // lift: canon.TypeIdx names the func type directly
			if td, err := comp.ResolveType(cn.TypeIdx); err == nil {
				fd, resolved = td.(binary.FuncDesc)
			}
		case 0x01: // lower: canon.FuncIdx names a component-func-space entry
			if u32.OutOfRange(cn.FuncIdx, len(comp.ComponentFuncSpace)) {
				continue
			}
			fe := comp.ComponentFuncSpace[cn.FuncIdx]
			if fe.Kind != binary.ComponentFuncFromImport || u32.OutOfRange(fe.Import, len(comp.Imports)) {
				continue
			}
			im := comp.Imports[fe.Import]
			if im.ExternType != 0x01 { // func
				continue
			}
			if td, err := comp.ResolveType(im.ExternIndex); err == nil {
				fd, resolved = td.(binary.FuncDesc)
			}
		}
		if resolved && !fd.Async {
			return fmt.Errorf("component/instance: canon[%d]: the `async` canonical option requires an async function type", i)
		}
	}
	return nil
}

// validateCanonTypes rejects, in comp or any component nested in it, a canon
// built-in whose type immediate is not one it takes: a task.return result
// holding a borrow anywhere, since a borrow cannot outlive the call that lent
// it and task.return's value outlives the task (validate-task-return.wast),
// or a stream or future built-in naming anything but a stream or future type
// (forward.wast). A type that does not resolve here is left to the bind.
func validateCanonTypes(comp *binary.Component) error {
	var resolve abi.Resolver
	for i, cn := range comp.Canons {
		switch {
		case cn.Kind == binary.CanonKindTaskReturn:
			if resolve == nil {
				resolve = typeResolver(comp)
			}
			for _, ref := range funcResultTypeRefs(binary.FuncDesc{Results: cn.TaskReturnResult}) {
				if elemRefContainsBorrowHandle(&ref, resolve, 0) {
					return fmt.Errorf("component/instance: canon[%d]: `task.return` result cannot contain a `borrow` type", i)
				}
			}
		case isStreamCanonKind(cn.Kind) || isFutureCanonKind(cn.Kind):
			td, err := comp.ResolveType(cn.TypeIdx)
			if err != nil {
				continue
			}
			_, isFuture := td.(binary.FutureDesc)
			_, isStream := td.(binary.StreamDesc)
			if isFutureCanonKind(cn.Kind) && !isFuture {
				return fmt.Errorf("component/instance: canon[%d]: `%s` requires a future type", i, binary.CanonKindName(cn.Kind))
			}
			if isStreamCanonKind(cn.Kind) && !isStream {
				return fmt.Errorf("component/instance: canon[%d]: `%s` requires a stream type", i, binary.CanonKindName(cn.Kind))
			}
		}
	}
	for _, nested := range comp.NestedComponents {
		if err := validateCanonTypes(nested); err != nil {
			return err
		}
	}
	return nil
}

// validateCanons checks that every canon in a no-import component is a
// supported "canon lift" whose core func index and type index are in range.
func validateCanons(comp *binary.Component, coreFuncIdx []string) error {
	for i, cn := range comp.Canons {
		if cn.Kind != 0x00 {
			return fmt.Errorf("component/instance: canon[%d] has kind %#x; only canon lift (0x00) is supported for no-import components", i, cn.Kind)
		}
		if u32.OutOfRange(cn.CoreFuncIdx, len(coreFuncIdx)) {
			return fmt.Errorf("component/instance: canon[%d] references core func index %d, but the core func index space only has %d entries", i, cn.CoreFuncIdx, len(coreFuncIdx))
		}
		td, err := comp.ResolveType(cn.TypeIdx)
		if err != nil {
			return fmt.Errorf("component/instance: canon[%d] type index %d: %w", i, cn.TypeIdx, err)
		}
		if _, ok := td.(binary.FuncDesc); !ok {
			return fmt.Errorf("component/instance: canon[%d] type index %d is not a func type (got %T)", i, cn.TypeIdx, td)
		}
	}
	return nil
}

// buildExportIndex maps each func-sort component export name to its index into
// comp.Canons. Because a no-import component has no import or component-level
// func alias occupying the component func index space, that space is exactly
// the canon declaration order: component func index i == comp.Canons[i].
func buildExportIndex(comp *binary.Component) (map[string]int, error) {
	canonForExport := make(map[string]int, len(comp.Exports))
	for _, exp := range comp.Exports {
		if exp.ExternType == ctSortType { // a type export binds nothing
			continue
		}
		if exp.ExternType != ctSortFunc {
			return nil, fmt.Errorf("component/instance: export %q is a %s; a component with no imports exports only funcs and types here", exp.Name, ctSortDesc(exp.ExternType))
		}
		if u32.OutOfRange(exp.ExternIndex, len(comp.Canons)) {
			return nil, fmt.Errorf("component/instance: export %q references func index %d, out of range of the %d-entry component func index space", exp.Name, exp.ExternIndex, len(comp.Canons))
		}
		canonForExport[exp.Name] = int(exp.ExternIndex)
	}
	return canonForExport, nil
}

// Call invokes the component-level exported function named exportName with
// args. Each arg is lowered into core wasm values per its declared parameter
// type, the underlying core function is called with the flattened arguments,
// and the raw core results are lifted back into abi.Values per the export's
// result type.
func (in *Instance) Call(ctx context.Context, exportName string, args ...abi.Value) ([]abi.Value, error) {
	be, ok := in.exports[exportName]
	if !ok {
		return nil, fmt.Errorf("component/instance: export %q not found", exportName)
	}
	return in.invoke(ctx, be, exportName, args)
}

// CallExport invokes memberName inside the exported instance instanceName.
//
// A WIT world that exports an *interface* (rather than a bare function)
// compiles to a component whose top-level export is instance-typed: the
// tooling packages the interface's lifted functions into a nested
// "re-export shim" component and an Instance (section 5) that instantiates
// it, and the top-level export names that instance -- see
// resolveInstanceExport in host_import.go. CallExport is how a caller
// reaches a function inside such an instance, e.g.
// CallExport(ctx, "component:adder/calc", "add", u32(2), u32(3)).
//
// This is sugar for Call(ctx, instanceName+"#"+memberName, args...); both
// spellings work, since instance members are bound into the same exports
// map as plain func exports.
//
// An interface nested inside an exported instance -- an instance exported
// whole whose component exports interfaces of its own -- is named by the
// path of export names leading to it, joined by "#":
// CallExport(ctx, "outer#wasi:http/incoming-handler@0.2.0", "handle", ...).
func (in *Instance) CallExport(ctx context.Context, instanceName, memberName string, args ...abi.Value) ([]abi.Value, error) {
	// Fast path: two map reads against instanceExports, no string
	// concatenation -- instanceExportKey's "instance#member" join is a fresh
	// allocation on every call otherwise, and this is the hot path for every
	// WIT-exports-an-interface component (see the package doc). Falls back
	// to the exact same Call(instanceExportKey(...)) this always did when
	// the pair isn't found there (e.g. a no-import component, whose exports
	// never carry "#"-joined keys, or a genuinely missing export), so the
	// not-found error text is byte-identical to before this fast path
	// existed.
	if members, ok := in.instanceExports[instanceName]; ok {
		if entry, ok := members[memberName]; ok {
			return in.invoke(ctx, entry.be, entry.name, args)
		}
	}
	return in.Call(ctx, instanceExportKey(instanceName, memberName), args...)
}

// instanceExportKey builds the exports-map key for a member function inside
// an exported instance, joining the instance export name and the member
// name with "#".
func instanceExportKey(instanceName, memberName string) string {
	return instanceName + "#" + memberName
}

// reexposedIface names the true owner of an interface a component only
// re-exposes: the *Instance that defines it, plus that instance's OWN export
// name for it. Both halves are load-bearing -- the two names need not agree,
// since a composer may rename an interface between composition levels. See
// Instance.reexposedInstances.
type reexposedIface struct {
	owner *Instance
	name  string
}

// instanceExportEntry pairs a boundExport with the exact "instance#member"
// string it was bound under in the flat exports map (reused verbatim, not
// rebuilt) -- see buildInstanceExportIndex.
type instanceExportEntry struct {
	be   *boundExport
	name string
}

// buildInstanceExportIndex partitions exports into a two-level index keyed
// by instance name then member name, for every entry whose key follows the
// instanceExportKey "instance#member" convention (i.e. contains "#"). It
// lets CallExport look up a boundExport with two map reads and no string
// concatenation. Built once at bind time (called from every site that
// constructs an Instance); entries with no "#" (plain func exports) are
// simply omitted, since CallExport is never used to reach them directly.
func buildInstanceExportIndex(exports map[string]*boundExport) map[string]map[string]instanceExportEntry {
	var out map[string]map[string]instanceExportEntry
	for key, be := range exports {
		// The LAST "#": an interface nested in an exported instance is filed
		// as "E#iface#member" (reexposeWholeInstance), and "E#iface" names it.
		i := strings.LastIndexByte(key, '#')
		if i < 0 {
			continue
		}
		if out == nil {
			out = make(map[string]map[string]instanceExportEntry)
		}
		instanceName, memberName := key[:i], key[i+1:]
		members := out[instanceName]
		if members == nil {
			members = make(map[string]instanceExportEntry)
			out[instanceName] = members
		}
		members[memberName] = instanceExportEntry{be: be, name: key}
	}
	return out
}

func (in *Instance) invoke(ctx context.Context, be *boundExport, exportName string, args []abi.Value) ([]abi.Value, error) {
	// A boundExport re-exposed out of a nested instance names its true owner
	// (be.home's doc) -- run the call against THAT Instance, not against
	// whichever component republished the export. Everything below this point
	// reads per-Instance state the definer owns and the republisher does not:
	// the async dispatch paths' runtime state and (through
	// invokeEntered) the syncImplicit task plus the handle table, resource
	// tags and resolver lowerParams/liftResult work in.
	target := in
	if be.home != nil {
		target = be.home
	}
	if be.asyncCallback {
		return target.invokeAsyncCallback(ctx, be, exportName, args)
	}
	if be.stackful {
		return target.invokeStackful(ctx, be, exportName, args)
	}
	// target.sched.lockdown mirrors the async paths' own check (async_lift.go) --
	// a sync export gets no enterRun/leaveRun bracketing (mayEnter never
	// applies to it), but it still must stay permanently un-enterable once
	// ANY earlier call (sync or async) has let a trap escape target, per the
	// spec's Store lockdown invariant (see sched.lockdown's doc). Placed
	// before the param-count/bind-shape checks below, same as async_lift.go's
	// mayEnter/lockdown check precedes ITS own param-count check -- a
	// locked-down store refuses entry outright, independent of whether this
	// particular call would otherwise even be well-formed.
	if target.sched.lockdown {
		return nil, in.cannotEnter(exportName)
	}
	fd := be.fd
	if len(args) != len(fd.Params) {
		return nil, fmt.Errorf("component/instance: export %q takes %d parameter(s), got %d", exportName, len(fd.Params), len(args))
	}

	// be.coreFn/flattenErr etc. were resolved/computed once at bind time
	// (finalizeBoundExport) rather than here on every call -- see
	// boundExport's doc.
	if be.coreFn == nil {
		return nil, fmt.Errorf("component/instance: core module has no exported function %q (referenced by canon lift for export %q)", be.funcName, exportName)
	}
	if be.flattenErr != nil {
		return nil, fmt.Errorf("component/instance: export %q: flatten func type: %w", exportName, be.flattenErr)
	}
	return target.invokeEntered(ctx, be, exportName, args)
}

// wrapUnreachableTrap prepends wasmtime's canonical unreachable-trap wording
// ("wasm trap: wasm `unreachable` instruction executed") ahead of wazy's own
// core-engine message (wasmruntime.ErrRuntimeUnreachable, formatted by
// wasmdebug as "wasm error: unreachable\nwasm stack trace:\n\t...") when err
// is (or wraps) that specific trap. Every other error is returned unchanged.
//
// This exists solely to satisfy the async conformance suites' one assertion
// that pins the verbatim wasmtime phrase (component-model/test/async/
// builtin-trap-poisons-instance.wast:9) -- the spec's JSON fixtures encode
// wasmtime's own trap text as the expected substring, and this is truthful
// (the guest DID execute an unreachable instruction; that IS a wasm trap) --
// it does not change wazy's own message, only adds the wasmtime-recognizable
// prefix in front of it, so every other assert_trap pinning the short
// "unreachable" substring (every other suite) keeps matching too. Scoped
// narrowly to this one call site rather than wasmdebug's global formatter
// (used by every wazy caller, not just component-model) to avoid rippling
// this cosmetic convention difference beyond what this suite needs.
func wrapUnreachableTrap(err error) error {
	if errors.Is(err, wasmruntime.ErrRuntimeUnreachable) {
		return fmt.Errorf("wasm trap: wasm `unreachable` instruction executed: %w", err)
	}
	return err
}

// invokeEntered is invoke's actual call body, split out purely for
// readability at the poisoning boundary (see the two explicit in.sched.lockdown =
// true sites below, at the ONLY two points this export's own guest code
// actually runs: be.coreFn.CallWithStack and be.postReturnFn.CallWithStack).
//
// Deliberately NOT poisoning on every error here (an earlier version used a
// single defer to poison on ANY non-nil err, which is closer to the
// reference's literal try/except scope around the whole call but proved too
// broad in practice: real_resource_test.go's TestRealResource calls
// [method]counter.get on a handle it just dropped, EXPECTS that one call to
// fail (lowerParams -> resolveArgHandles rejects the stale handle before
// core code ever runs), and then keeps calling OTHER, still-valid handles on
// the SAME instance -- broad poisoning permanently broke every later call.
// A host-side ABI/argument validation failure (lowerParams, resolveArgHandles,
// the coreArgs-count static check, liftResult) never actually enters guest
// code, so -- unlike a real trap escaping a CallWithStack -- it must not
// poison; matches builtin-trap-poisons-instance's own two poisoning cases
// (an `unreachable` and a busy-stream host-builtin trap), both of which
// surface AS be.coreFn.CallWithStack failing, so this narrower rule still
// covers everything that suite (or the spec) requires here.
func (in *Instance) invokeEntered(ctx context.Context, be *boundExport, exportName string, args []abi.Value) ([]abi.Value, error) {
	// syncTask is this call's own Task, when the instance needs one: runSyncCore
	// below runs the core call as that task's implicit thread. nil means this
	// instance never needed task tracking at all, and the core call runs
	// straight through.
	var syncTask *task
	if in.syncTaskNeeded {
		// The reference's canon_lift constructs a Task for EVERY call,
		// including a not-opts.async_ sync lift (definitions.py:2144-2202);
		// current_task() always resolves (:315-316). Install/restore around
		// the whole body (before lowerParams: a guest cabi_realloc invoked
		// during lowering may legally call context.get) so a nested
		// guest->guest sync call on this same Instance
		// (invokeEntered -> delegatingHostImport.fn -> invoke ->
		// invokeEntered) still resolves the innermost task, and the caller's
		// task is restored on return -- including through the two poisoning
		// error returns below, via defer.
		t := &task{inst: in, be: be, state: taskStarted, syncImplicit: true}
		syncTask = t
		prevActive, prevBase, prevThread := in.activeTask, in.syncBase, in.activeThread
		in.activeTask, in.syncBase = t, t
		// This sync call's own implicit thread is current for its duration --
		// see enterRun. A reentrant sync call nested inside a spawned thread's
		// frames must not report that thread as current.
		in.activeThread = nil
		defer func() {
			in.activeTask, in.syncBase, in.activeThread = prevActive, prevBase, prevThread
		}()
	}
	mem, memAvailable := memoryBytesOf(be.memMod)
	realloc := cachedReallocOf(ctx, in, be)

	// coreArgsPtr's buffer, like stack below, is pure scratch local to this
	// call (lowerParams only ever appends into it; nothing downstream of
	// invoke retains it), so it's fetched from the pool empty (len 0, cap
	// from a prior call) and handed to lowerParams to append into directly,
	// instead of lowerParams allocating its own backing array.
	coreArgsPtr := coreValueSlicePool.Get().(*[]abi.CoreValue)
	*coreArgsPtr = (*coreArgsPtr)[:0]
	var scope *task
	if in.syncBase != nil && in.activeTask == in.syncBase {
		scope = in.syncBase
	}
	coreArgs, err := in.lowerParams(be, args, mem, memAvailable, &realloc, exportName, *coreArgsPtr, &scope)
	if err != nil {
		coreValueSlicePool.Put(coreArgsPtr)
		return nil, err
	}
	*coreArgsPtr = coreArgs
	if len(coreArgs) != len(be.coreParamsWant) {
		putCoreValueSlice(coreArgsPtr)
		return nil, fmt.Errorf("component/instance: export %q: parameter list flattens to %d core value(s) but the core signature expects %d; whole-parameter-list spilling to memory is not supported by this milestone", exportName, len(coreArgs), len(be.coreParamsWant))
	}

	// stack is pure scratch: it only exists to hand coreArgs' bits to
	// be.coreFn.Call as a []uint64, and the native engine's callEngine.Call
	// copies params into its own buffer before doing anything else (see
	// call_engine.go), so nothing retains a reference to it once Call
	// returns -- safe to pool rather than allocate fresh every call. See
	// uint64SlicePool's doc for the concurrency argument.
	// CallWithStack reads params from and writes results into the SAME buffer,
	// so it saves the result-slice allocation Call makes on every call (see
	// api.Function). Size the pooled buffer to max(params, results); the guest
	// reads only the first len(coreArgs) as params and overwrites the first
	// numResults with results, so stale pool bytes past the params are harmless.
	// Use the core func's ACTUAL result count (not the component's expected)
	// so liftResult still detects a mismatch; a valid component has them equal.
	numResults := be.coreResultCount
	stackLen := len(coreArgs)
	if numResults > stackLen {
		stackLen = numResults
	}
	stackPtr := getUint64Slice(stackLen)
	stack := *stackPtr
	for i, cv := range coreArgs {
		stack[i] = cv.Bits
	}
	putCoreValueSlice(coreArgsPtr) // coreArgs' bits are now copied into stack; done with it

	// The gate is tested BEFORE the closure is built, not inside runSyncCore:
	// `func() error { ... }` captures ctx, be and stack, so building it
	// unconditionally puts a heap allocation on every synchronous component
	// call -- the one path that has none to spare (BenchmarkCallAdd went from
	// 2 allocs/op to 3 when this read as a single call).
	var callErr error
	if syncTask != nil && in.mayThreadSwitch {
		// This call's implicit thread has to be a real, independently resumable
		// continuation -- see runSyncCore.
		callErr = in.runSyncCore(syncTask, exportName, func() error {
			return be.coreFn.CallWithStack(ctx, stack)
		})
	} else {
		callErr = be.coreFn.CallWithStack(ctx, stack)
	}
	if err := callErr; err != nil {
		putUint64Slice(stackPtr)
		in.sched.lockdown = true // guest code actually ran and trapped -- see this func's doc
		err = wrapUnreachableTrap(err)
		return nil, fmt.Errorf("component/instance: export %q: call core func %q: %w", exportName, be.funcName, err)
	}
	// The sync lift's own trap_if(num_borrows > 0) at task exit: a host
	// resource lent to the call must have been dropped by now.
	if scope != nil && scope.numBorrows > 0 {
		putUint64Slice(stackPtr)
		in.sched.lockdown = true
		return nil, fmt.Errorf("component/instance: export %q: borrow handles still remain at the end of the call (%d still held)", exportName, scope.numBorrows)
	}
	// rawResults ALIASES the pooled stack, so stack must not be returned to the
	// pool until liftResult (and post-return) have finished reading it.
	rawResults := stack[:numResults]

	// Re-fetch the memory view: the guest may have grown memory during the
	// call, which replaces the backing array -- and the old one may already
	// have gone back to the buffer pool, so lifting through the pre-call
	// slice can read a buffer that now belongs to a different module.
	mem, memAvailable = memoryBytesOf(be.memMod)
	results, err := in.liftResult(be, rawResults, mem, memAvailable, exportName)
	if err != nil {
		putUint64Slice(stackPtr)
		return nil, err
	}

	// Post-return runs after lifting has finished reading rawResults (e.g. a
	// returned string's bytes), so the guest can safely free/reuse that
	// memory. Per definitions.py's canon_lift, it is called with the same
	// flat core values the lift produced.
	if be.postReturnFuncName != "" {
		if be.postReturnFn == nil {
			putUint64Slice(stackPtr)
			return nil, fmt.Errorf("component/instance: export %q: post-return core func %q not found", exportName, be.postReturnFuncName)
		}
		// post-return takes the same flat results as params; CallWithStack lets
		// it reuse rawResults' own buffer (the guest reads params, writes none).
		if err := in.callPostReturn(ctx, be, rawResults); err != nil {
			putUint64Slice(stackPtr)
			in.sched.lockdown = true // guest code actually ran and trapped -- see this func's doc
			return nil, fmt.Errorf("component/instance: export %q: post-return %q: %w", exportName, be.postReturnFuncName, err)
		}
	}

	putUint64Slice(stackPtr)
	return results, nil
}

// lowerParams lowers each component-level argument into its flattened core
// values, in parameter order, using be's precomputed per-param type/
// usesMemory/error (see finalizeBoundExport) instead of recomputing them.
// dst is the (possibly pool-provided, possibly nil) buffer to append into --
// see invoke's coreArgsPtr -- so lowerParams itself never has to allocate
// the backing array; callers that don't care (e.g. tests exercising an
// error branch directly) can just pass nil, which behaves exactly like the
// old var coreArgs []abi.CoreValue starting point.
//
// scope is the call's borrow scope: the task's, or created when a host
// resource is first lent (see lendHostBorrow).
func (in *Instance) lowerParams(be *boundExport, args []abi.Value, mem []byte, memAvailable bool, realloc *abi.Realloc, exportName string, dst []abi.CoreValue, scope **task) ([]abi.CoreValue, error) {
	coreArgs := dst
	var err error

	// Whole-parameter-list spill: the core func takes a single pointer to the
	// param list stored in memory as a tuple (see boundExport.paramsSpill).
	if be.paramsSpill {
		if !memAvailable {
			return nil, fmt.Errorf("component/instance: export %q parameter list spills to memory (flattens beyond the flat limit), but the core module exports no memory", exportName)
		}
		if len(args) != len(be.fd.Params) {
			return nil, fmt.Errorf("component/instance: export %q: got %d args, want %d", exportName, len(args), len(be.fd.Params))
		}
		// Resolve any guest-owned own/borrow handles to reps before storing.
		tupleVal := make([]abi.Value, len(args))
		for i := range args {
			if err := be.paramErrs[i]; err != nil {
				return nil, fmt.Errorf("component/instance: export %q param %d: %w", exportName, i, err)
			}
			tupleVal[i] = args[i]
			if i < len(be.paramHasResource) && be.paramHasResource[i] {
				if tupleVal[i], err = in.resolveArgHandles(args[i], be.paramTypes[i], scope); err != nil {
					return nil, fmt.Errorf("component/instance: export %q param %d: %w", exportName, i, err)
				}
			}
		}
		ptr, err := abi.SpillValue(tupleVal, be.paramTuple, mem, in.resolve, *realloc)
		if err != nil {
			return nil, fmt.Errorf("component/instance: export %q: spill parameter list: %w", exportName, err)
		}
		return append(coreArgs, abi.NewCoreValueI32(ptr)), nil
	}

	for i, p := range be.fd.Params {
		if err := be.paramErrs[i]; err != nil {
			return nil, fmt.Errorf("component/instance: export %q param %d (%s): %w", exportName, i, p.Name, err)
		}
		if be.paramUsesMemory[i] && !memAvailable {
			return nil, fmt.Errorf("component/instance: export %q param %d (%s) requires linear memory (string/list), but the core module exports no memory", exportName, i, p.Name)
		}
		argVal := args[i]
		// Convert every guest-owned own/borrow handle in this arg (at any
		// depth) to the guest's rep -- the guest's core func takes reps for
		// resources it owns. See resolveArgHandles.
		if i < len(be.paramHasResource) && be.paramHasResource[i] {
			argVal, err = in.resolveArgHandles(argVal, be.paramTypes[i], scope)
			if err != nil {
				return nil, fmt.Errorf("component/instance: export %q param %d (%s): %w", exportName, i, p.Name, err)
			}
		}
		// Compiled per-param plan (abi.CompileLower), equivalent to
		// abi.LowerFlatInto(coreArgs, args[i], be.paramTypes[i], ...) but with
		// the type-switch/Flatten/intermediate-slice precomputed at bind time.
		coreArgs, err = be.paramSteps[i].Lower(coreArgs, argVal, realloc, mem)
		if err != nil {
			return nil, fmt.Errorf("component/instance: export %q param %d (%s): lower: %w", exportName, i, p.Name, err)
		}
	}
	return coreArgs, nil
}

// liftResult lifts the raw core call results back into a single abi.Value per
// be's declared result type, using be's precomputed result type/usesMemory/
// flatKinds/error (see finalizeBoundExport) instead of recomputing them.
// Multi-result functions and results that require memory when none is
// available both fail loudly.
func (in *Instance) liftResult(be *boundExport, rawResults []uint64, mem []byte, memAvailable bool, exportName string) ([]abi.Value, error) {
	if be.tooManyResults > 0 {
		return nil, fmt.Errorf("component/instance: export %q has %d named results; multiple component-level results are not supported by this milestone", exportName, be.tooManyResults)
	}
	if !be.hasResult {
		if len(rawResults) != 0 {
			return nil, fmt.Errorf("component/instance: export %q: core func returned %d value(s) for a 0-result signature", exportName, len(rawResults))
		}
		return nil, nil
	}
	if be.resultErr != nil {
		return nil, fmt.Errorf("component/instance: export %q result: %w", exportName, be.resultErr)
	}

	rt := be.resultType
	if be.resultUsesMemory && !memAvailable {
		return nil, fmt.Errorf("component/instance: export %q result requires linear memory (string/list), but the core module exports no memory", exportName)
	}

	flatKinds := be.resultFlatKinds

	// Per the Canonical ABI (definitions.py's flatten_functype), when a
	// lift's result flattens to more than MAX_FLAT_RESULTS (1) core values
	// -- e.g. a string result, which flattens to (ptr, len) -- the core
	// function instead returns a single i32: a pointer into its own linear
	// memory where it wrote the result using the type's normal (non-flat)
	// store/load representation, not the flat value sequence. abi.LiftFlat's
	// own spill path exists for this same pattern but is gated on
	// MaxFlatParams (16, the *parameter* limit), since it has no way to know
	// it's being used in a result context here; MaxFlatResults (1) is the
	// correct threshold for a function result, so that case is handled
	// directly rather than by calling LiftFlat.
	if len(be.coreResultsWant) == abi.MaxFlatResults && len(flatKinds) > abi.MaxFlatResults {
		// The spill mechanism itself needs linear memory as scratch space
		// for the pointer indirection, regardless of whether rt's own type
		// otherwise needs memory (e.g. a plain record of two u64s doesn't,
		// per usesMemory, but still can't flatten to a single core value).
		if !memAvailable {
			return nil, fmt.Errorf("component/instance: export %q result flattens to %d core value(s) that must be returned via a memory pointer, but the core module exports no memory", exportName, len(flatKinds))
		}
		if len(rawResults) != 1 {
			return nil, fmt.Errorf("component/instance: export %q: core func returned %d value(s) for a spilled (pointer) result, expected 1", exportName, len(rawResults))
		}
		val, err := abi.LoadEnc(mem, uint32(rawResults[0]), rt, in.resolve, be.enc)
		if err != nil {
			return nil, fmt.Errorf("component/instance: export %q result: load spilled result: %w", exportName, err)
		}
		if val, err = in.takeAsyncResult(rt, val, be.resultNest, exportName); err != nil {
			return nil, err
		}
		if be.resultHasOwn {
			if err := in.checkOwnResult(val, rt, be.resolve, 0); err != nil {
				return nil, fmt.Errorf("component/instance: export %q result: %w", exportName, err)
			}
		}
		return []abi.Value{val}, nil
	}
	if len(flatKinds) != len(be.coreResultsWant) {
		return nil, fmt.Errorf("component/instance: export %q result flattens to %d core value(s), exceeding the flat-result limit (core signature returns %d value(s), a spilled memory pointer); spilled results are not supported by this milestone", exportName, len(flatKinds), len(be.coreResultsWant))
	}
	if len(rawResults) != len(flatKinds) {
		return nil, fmt.Errorf("component/instance: export %q: core func returned %d value(s), expected %d", exportName, len(rawResults), len(flatKinds))
	}

	// coreResults is pure scratch, discarded as soon as abi.LiftFlat returns
	// -- LiftFlat only ever reads through it (via a CoreValueIter) to
	// produce val, a plain lifted Go value that never aliases the
	// CoreValue slice or its backing array -- so it's safe to pool. See
	// coreValueSlicePool's doc for the concurrency argument.
	coreResultsPtr := getCoreValueSlice(len(rawResults))
	coreResults := *coreResultsPtr
	for i, u := range rawResults {
		coreResults[i] = abi.CoreValue{Kind: flatKinds[i], Bits: u}
	}

	// Dispatch through the compiled result plan: a scalar lifts directly from
	// coreResults[0] (no Flatten re-check, no iterator); an aggregate that still
	// fits the flat-result limit keeps the tree-walk. (The spilled result above
	// stays a direct Load -- resultStep would only call the same Load.)
	val, err := be.resultStep.Lift(coreResults, mem)
	putCoreValueSlice(coreResultsPtr)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q result: lift: %w", exportName, err)
	}
	if val, err = in.takeAsyncResult(rt, val, be.resultNest, exportName); err != nil {
		return nil, err
	}
	if be.resultHasOwn {
		if err := in.checkOwnResult(val, rt, be.resolve, 0); err != nil {
			return nil, fmt.Errorf("component/instance: export %q result: %w", exportName, err)
		}
	}
	return []abi.Value{val}, nil
}

// callPostReturn runs be's post-return function on the lift's flat results,
// with leaving the instance forbidden while it runs, as canon_lift does: an
// import, or any built-in that checks may_leave, traps.
func (in *Instance) callPostReturn(ctx context.Context, be *boundExport, results []uint64) error {
	in.mayLeave = false
	err := be.postReturnFn.CallWithStack(ctx, results)
	in.mayLeave = true
	return err
}

// checkOwnResult is lift_own's checks on every own<T> in an export's result:
// the handle names a live own of resource T that nothing borrows. The host
// keeps the handle in this table, to drop through DropResource, so unlike
// lift_own nothing is removed. Only a guest-defined T is checked: a host
// resource's handle carries the tag the host minted it under, which no
// component index names.
func (in *Instance) checkOwnResult(v abi.Value, t binary.TypeDesc, resolve abi.Resolver, depth int) error {
	if depth > maxResourceWalkDepth {
		return nil
	}
	sub := func(v abi.Value, ref *binary.TypeRef) error {
		et, err := resolveTypeRef(ref, resolve)
		if err != nil {
			return err
		}
		return in.checkOwnResult(v, et, resolve, depth+1)
	}
	switch d := t.(type) {
	case binary.OwnDesc:
		h, ok := v.(uint32)
		if !ok || in.comp == nil || in.isGuestResource == nil || !in.isGuestResource(d.ResourceType) {
			return nil
		}
		return in.resources.checkOwn(h, in.canonTag(in.comp.ResourceDefIndex(d.ResourceType)), func(tag uint32) uint32 {
			return in.canonTag(in.comp.ResourceDefIndex(tag))
		})
	case binary.ListDesc:
		list, _ := v.([]abi.Value)
		for _, e := range list {
			if err := sub(e, &d.Element); err != nil {
				return err
			}
		}
	case binary.RecordDesc:
		fields, _ := v.([]abi.Value)
		for i := range d.Fields {
			if i < len(fields) {
				if err := sub(fields[i], &d.Fields[i].Type); err != nil {
					return err
				}
			}
		}
	case binary.TupleDesc:
		elems, _ := v.([]abi.Value)
		for i := range d.Elements {
			if i < len(elems) {
				if err := sub(elems[i], &d.Elements[i]); err != nil {
					return err
				}
			}
		}
	case binary.OptionDesc:
		if s, ok := v.(abi.Some); ok {
			v = s.Value
		}
		if v != nil {
			return sub(v, &d.Element)
		}
	case binary.ResultDesc:
		rv, ok := v.(abi.ResultValue)
		if !ok || rv.Payload == nil {
			return nil
		}
		ref := d.Ok
		if rv.IsErr {
			ref = d.Err
		}
		if ref != nil {
			return sub(rv.Payload, ref)
		}
	case binary.VariantDesc:
		vv, ok := v.(abi.VariantValue)
		if ok && !u32.OutOfRange(vv.Disc, len(d.Cases)) && d.Cases[vv.Disc].Type != nil && vv.Payload != nil {
			return sub(vv.Payload, d.Cases[vv.Disc].Type)
		}
	}
	return nil
}

// takeAsyncResult lifts the streams, futures and error contexts in an
// export's result out of the guest's table for its caller, at lift time, as
// lift_async_value and lift_error_context do (definitions.py ~1519): a
// readable end is removed and becomes the caller's *StreamReader or
// *FutureReader; an error context is read, the guest keeping its handle. At
// lift time, because the guest may drop that handle as soon as it has
// returned. The abi's generic lift paths read all three as an opaque i32,
// like own<T>/borrow<T>; unlike those, the caller cannot do anything with the
// bare index. nest moves the ones nested in a composite result.
func (in *Instance) takeAsyncResult(rt binary.TypeDesc, val abi.Value, nest *asyncNest, exportName string) (abi.Value, error) {
	var err error
	switch {
	case isAsyncValue(rt):
		val, err = liftAsyncValue(in, in, in.resources, in.resolve, rt, val)
	case nest != nil:
		val, err = nest.lift(in, in.resources, val)
	}
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q result: %w", exportName, err)
	}
	return val, nil
}

// DropResource drops an own<resource> handle the host received from a guest
// export (e.g. one returned by a constructor or factory func), completing the
// resource lifecycle: it runs the guest's destructor if the component defines
// one, then removes the handle so the slot is freed and any later use of that
// handle fails loud. iface/resourceName name the resource (e.g.
// "example:res/counters", "counter"). Dropping a borrow, an unknown handle, or
// one with outstanding lends fails loud.
//
// The destructor is the guest core func the component exports as
// "<iface>#[dtor]<resourceName>" (wit-component emits it for every
// guest-defined resource); if no such export exists the handle is still
// removed. Host-owned resources (WASI/http) are not dropped this way -- the
// host owns their lifecycle directly.
//
// An interface this component only re-exposes -- one a component it
// instantiated defines, re-exported through an alias or with that instance
// whole -- had its handles minted by that component, in its own table, so
// the drop is the defining component's to make, under its own name for the
// interface.
func (in *Instance) DropResource(ctx context.Context, iface, resourceName string, handle uint32) error {
	if r, ok := in.reexposedInstances[iface]; ok {
		return r.owner.DropResource(ctx, r.name, resourceName, handle)
	}
	rep, err := in.resources.DropOwned(handle)
	if err != nil {
		return fmt.Errorf("component/instance: DropResource %s/%s handle %d: %w", iface, resourceName, handle, err)
	}
	// Run the guest destructor (frees the guest's backing object) if the guest
	// core module exports one. in.closers also holds synthetic HOST modules,
	// on which ExportedFunction panics, so the lookup is guarded.
	dtorName := iface + "#[dtor]" + resourceName
	for _, mod := range in.closers {
		if fn := safeExportedFunction(mod, dtorName); fn != nil {
			if _, err := fn.Call(ctx, uint64(rep)); err != nil {
				return fmt.Errorf("component/instance: DropResource %s/%s: destructor: %w", iface, resourceName, err)
			}
			break
		}
	}
	return nil
}

// safeExportedFunction returns mod's exported function named name, or nil --
// including when mod is a host module (whose ExportedFunction panics by
// contract). Used to probe guest core modules for a resource destructor without
// tracking which closers are guest vs host.
func safeExportedFunction(mod api.Module, name string) (fn api.Function) {
	defer func() { _ = recover() }()
	return mod.ExportedFunction(name)
}

// Close releases every module instantiated for this component (in reverse
// order of instantiation). It does not close the Runtime passed to
// Instantiate, which the caller owns.
func (in *Instance) Close(ctx context.Context) error {
	in.amu.Lock()
	p := in.pending
	in.amu.Unlock()
	if p != nil {
		in.finishAsync(p, nil, errCallAsyncCancelled)
	}
	in.amu.Lock()
	in.closed = true
	driving := in.driving
	in.amu.Unlock()
	if driving {
		in.sched.ext.post(func() error { return errDriveClosed }, false)
		in.amu.Lock()
		if in.dcond == nil {
			in.dcond = sync.NewCond(&in.amu)
		}
		for in.driving {
			in.dcond.Wait()
		}
		in.amu.Unlock()
	}
	// Reap every parked goroutine (stackful task or promoted callback-task
	// segment) in the shared scheduler BEFORE closing core modules
	// (docs/component-model-async-stackful-design.md §8, Feature 1
	// docs/component-model-async-final3-fable.md §1.5): aborting a parked
	// task unwinds guest frames still inside the engine, which needs the
	// core modules to still be alive. sched is shared per composition tree,
	// so whichever Close in the tree runs first reaps all of them; later
	// calls (subInstances' own Close, below) find nothing left to reap.
	if in.sched != nil {
		in.reapParkedGoroutines()
	}
	if reproAssertThreads {
		in.assertThreadsQuiescent("Close/after-reap")
	}
	hooks := in.closeHooks
	in.closeHooks = nil
	for _, hook := range hooks {
		hook()
	}
	var firstErr error
	for i := len(in.closers) - 1; i >= 0; i-- {
		if err := in.closers[i].Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, sub := range in.subInstances {
		if err := sub.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// memoryBytesOf returns a read/write view of mod's linear memory, if it has
// one. It uses Memory() (not ExportedMemory) so that a guest module which
// imports rather than exports its memory is still handled.
//
// wazy's Module.Memory() returns a typed-nil *MemoryInstance (a non-nil
// api.Memory whose Size()/Read() panic) when the module has no memory, so the
// nil-interface check alone is not enough; the recover degrades that panic to
// the same "no memory" result.
func memoryBytesOf(mod api.Module) (buf []byte, ok bool) {
	defer func() {
		if recover() != nil {
			buf, ok = nil, false
		}
	}()
	m := mod.Memory()
	if m == nil {
		return nil, false
	}
	buf, ok = m.Read(0, m.Size())
	if !ok {
		return nil, false
	}
	return buf, true
}

// memAccessorOf builds the abi.Realloc.Mem accessor for mod: a closure that
// returns a LIVE view of mod's linear memory every time it is called. nil when
// mod has no memory, which abi treats as "cannot refresh" (it then keeps the
// caller's own slice, i.e. the pre-refresh behavior).
//
// The typed-nil probe happens ONCE, here, rather than on every allocation:
// memoryBytesOf carries a defer+recover to absorb the panic wazy's
// Module.Memory() raises for a module with no memory, and paying a deferred
// recover plus an interface call per string/list lowered is not acceptable on
// this path. Once the probe has established that mod really does have a memory,
// api.Memory is stable for the module's lifetime and the accessor is a bare
// Read -- no defer, no re-lookup.
//
// Read(0, Size()) is deliberately re-evaluated per call: on an in-capacity grow
// the backing array is the same one but LONGER, and on a relocating grow it is
// a different array entirely; only re-reading catches both.
//
// It shares memoryBytesOf's pre-existing memory64 limitation -- Size() is a
// uint32, so a memory at or past 4 GiB reports 0 and yields an empty view. That
// is the behavior every other caller here already gets; widening it to
// Size64/Read64 changes what memory64 components see and belongs in its own
// change, not folded into a staleness fix.
func memAccessorOf(mod api.Module) func() []byte {
	if mod == nil {
		return nil
	}
	if _, ok := memoryBytesOf(mod); !ok {
		return nil
	}
	m := mod.Memory()
	return func() []byte {
		buf, ok := m.Read(0, m.Size())
		if !ok {
			return nil
		}
		return buf
	}
}

// reallocOf returns the abi.Realloc backed by mod's "cabi_realloc" export, or
// one that fails loudly (Call == nil) if mod doesn't export it. Mem is wired to
// mod's own memory so the abi layer can refresh its view across a grow; this
// path mints both closures per call, which is fine off the guest-call hot path
// (error-context, the stream/future builtins' bind-time setup, and
// lowerHostResultsPlanned's fallback all reach it at most once per operation).
func reallocOf(ctx context.Context, mod api.Module) abi.Realloc {
	return abi.Realloc{Ctx: ctx, Call: coreReallocCall(mod.ExportedFunction("cabi_realloc")), Mem: memAccessorOf(mod)}
}

// cachedReallocOf is reallocOf's boundExport-caching counterpart: the ctx-free
// Call func is built ONCE at bind time (be.reallocCall, see finalizeBoundExport)
// so this per-invoke construction is a stack struct literal -- no closure
// allocation on the hot lowering path. A nil be.reallocCall (module exports no
// cabi_realloc) makes Realloc.grow fail loud, matching reallocOf.
func cachedReallocOf(ctx context.Context, in *Instance, be *boundExport) abi.Realloc {
	return abi.Realloc{Ctx: ctx, Call: be.reallocCall, Mem: be.memFn, Encoding: be.enc, Scope: in}
}

// coreReallocCall wraps an already-resolved cabi_realloc api.Function as the
// ctx-taking Call an abi.Realloc holds -- built once (captures only fn), reused
// across calls. Returns nil if fn is nil (no realloc export), which
// Realloc.grow reports as "not present".
func coreReallocCall(fn api.Function) func(context.Context, uint32, uint32, uint32, uint32) (uint32, error) {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context, origPtr, origSize, align, newSize uint32) (uint32, error) {
		// CallWithStack into a 4-slot buffer (4 params, 1 result) avoids the
		// result-slice allocation Call makes on each realloc -- one per
		// string/list lowered into guest memory. The buffer is pooled rather
		// than a local array: CallWithStack takes it through an interface, so
		// a local escapes and heap-allocates on every realloc anyway (see
		// uint64SlicePool's doc for why pooling is safe here).
		bufp := getUint64Slice(4)
		defer putUint64Slice(bufp)
		buf := *bufp
		buf[0], buf[1], buf[2], buf[3] = uint64(origPtr), uint64(origSize), uint64(align), uint64(newSize)
		if err := fn.CallWithStack(ctx, buf); err != nil {
			return 0, fmt.Errorf("cabi_realloc: %w", err)
		}
		return uint32(buf[0]), nil
	}
}

// BeginRealloc and EndRealloc bracket a call to one of in's reallocs, which
// LiftLowerContext.reallocate makes as a new synchronous task: may_leave is
// false while it runs, and context.get/set reach slots of its own, zeroed,
// not those of the task it interrupts. wasi-libc keeps a task's stack pointer
// in slot 0 and asserts a realloc starts with none, then leaves it null. A
// realloc can call nothing that reallocates, so these never nest.
func (in *Instance) BeginRealloc() {
	in.reallocCaller.task, in.reallocCaller.thread = in.activeTask, in.activeThread
	in.reallocTask.ctxStorage = [2]uint64{}
	in.activeTask, in.activeThread = &in.reallocTask, nil
	in.mayLeave = false
}

func (in *Instance) EndRealloc() {
	in.activeTask, in.activeThread = in.reallocCaller.task, in.reallocCaller.thread
	in.reallocCaller.task, in.reallocCaller.thread = nil, nil
	in.mayLeave = true
}

// reallocCall is the ctx-free realloc closure an abi.Realloc holds.
type reallocCall = func(context.Context, uint32, uint32, uint32, uint32) (uint32, error)

// moduleRealloc is everything an abi.Realloc needs about one core module,
// resolved once and memoized in Instance.reallocCalls: the cabi_realloc
// callback and the live-memory accessor. Both are nil-tolerant (no realloc
// export / no memory).
type moduleRealloc struct {
	call reallocCall
	mem  func() []byte
}

// reallocFor is reallocOf with the export resolution memoized per module.
//
// Caching the resolved function for the instance's lifetime is what
// finalizeBoundExport already does for an export's own realloc, so the
// lifetime is not a new assumption. A module exporting no cabi_realloc caches
// a nil call, which Realloc.grow reports as "not present" exactly as the
// uncached path does.
func (in *Instance) reallocFor(ctx context.Context, mod api.Module) abi.Realloc {
	if in == nil || mod == nil {
		return reallocOf(ctx, mod)
	}
	if v, ok := in.reallocCalls.Load(mod); ok {
		mr, _ := v.(moduleRealloc)
		return abi.Realloc{Ctx: ctx, Call: mr.call, Mem: mr.mem}
	}
	mr := moduleRealloc{call: coreReallocCall(mod.ExportedFunction("cabi_realloc")), mem: memAccessorOf(mod)}
	in.reallocCalls.Store(mod, mr)
	return abi.Realloc{Ctx: ctx, Call: mr.call, Mem: mr.mem}
}

// reallocOfFunc builds an abi.Realloc for a caller that already resolved the
// exact realloc func to call (e.g. buildHostWrapper, via a canon lower's own
// "realloc" CanonOpt). Unlike the guest-export path it builds the Call closure
// per use, which is fine off the guest-call hot path.
//
// memMod is the module whose linear memory is being written -- which is NOT
// necessarily the module fn was resolved from. A canon's memory and realloc
// options are independent core func/memory indices and may name different core
// instances (graph.go's resolveReallocFuncGraph); taking the memory accessor
// from fn's module would refresh from the wrong memory. Every caller already
// has the memory module in hand (it is the same one it passes to
// memoryBytesOf), so it is passed explicitly rather than derived. A nil memMod
// (a bare elementless stream/future, whose canon carries no memory opt) yields
// a nil Mem, i.e. "cannot refresh" -- correct, because such a copy never
// touches memory at all.
func reallocOfFunc(ctx context.Context, fn api.Function, memMod api.Module) abi.Realloc {
	return abi.Realloc{Ctx: ctx, Call: coreReallocCall(fn), Mem: memAccessorOf(memMod)}
}

// funcResultTypeRefs normalizes FuncResults (unnamed-or-named) into a slice of
// TypeRefs: 0 entries for no results, 1 for a single unnamed or named result,
// or more for multiple named results (which invoke rejects).
func funcResultTypeRefs(fd binary.FuncDesc) []binary.TypeRef {
	if fd.Results.Unnamed != nil {
		return []binary.TypeRef{*fd.Results.Unnamed}
	}
	refs := make([]binary.TypeRef, len(fd.Results.Named))
	for i, r := range fd.Results.Named {
		refs[i] = r.Type
	}
	return refs
}

// resolveTypeRef resolves a TypeRef (primitive or type-table index) to its
// binary.TypeDesc, failing loud instead of returning a nil descriptor.
func resolveTypeRef(ref *binary.TypeRef, resolve abi.Resolver) (binary.TypeDesc, error) {
	if ref.Primitive != "" {
		if d, ok := abi.PrimDesc(ref.Primitive); ok {
			return d, nil
		}
		return binary.PrimitiveDesc{Prim: ref.Primitive}, nil
	}
	if ref.TypeIndex == nil {
		return nil, fmt.Errorf("type reference has neither a primitive name nor a type index")
	}
	t := resolve(*ref.TypeIndex)
	if t == nil {
		return nil, fmt.Errorf("type index %d not found", *ref.TypeIndex)
	}
	return t, nil
}

// usesMemory reports whether a value of type t needs linear memory to lower or
// lift (directly, as a string/list, or transitively through a
// record/tuple/variant/option/result field).
func usesMemory(t binary.TypeDesc, resolve abi.Resolver) bool {
	switch d := t.(type) {
	case binary.PrimitiveDesc:
		return d.Prim == "string"
	case binary.ListDesc:
		return true
	case binary.MapDesc:
		// map<K,V> despecializes to list<tuple<K,V>>: always memory-backed,
		// same as ListDesc above, independent of K/V.
		return true
	case binary.FixedListDesc:
		// In place, like a tuple: memory only if its element needs it.
		et, err := resolveTypeRef(&d.Element, resolve)
		return err == nil && usesMemory(et, resolve)
	case binary.RecordDesc:
		for _, f := range d.Fields {
			if ft, err := resolveTypeRef(&f.Type, resolve); err == nil && usesMemory(ft, resolve) {
				return true
			}
		}
		return false
	case binary.TupleDesc:
		for _, e := range d.Elements {
			if et, err := resolveTypeRef(&e, resolve); err == nil && usesMemory(et, resolve) {
				return true
			}
		}
		return false
	case binary.VariantDesc:
		for _, c := range d.Cases {
			if c.Type == nil {
				continue
			}
			if ct, err := resolveTypeRef(c.Type, resolve); err == nil && usesMemory(ct, resolve) {
				return true
			}
		}
		return false
	case binary.OptionDesc:
		et, err := resolveTypeRef(&d.Element, resolve)
		return err == nil && usesMemory(et, resolve)
	case binary.ResultDesc:
		if d.Ok != nil {
			if okT, err := resolveTypeRef(d.Ok, resolve); err == nil && usesMemory(okT, resolve) {
				return true
			}
		}
		if d.Err != nil {
			if errT, err := resolveTypeRef(d.Err, resolve); err == nil && usesMemory(errT, resolve) {
				return true
			}
		}
		return false
	default:
		return false
	}
}
