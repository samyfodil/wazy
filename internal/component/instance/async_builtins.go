package instance

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/component/abi"
	"github.com/samyfodil/wazy/internal/component/binary"
	"github.com/samyfodil/wazy/internal/u32"
)

// This file wires the MVP async builtins (task.return, context.get/set,
// backpressure.inc/dec) as core funcs, exactly the way graph.go's
// computeCanonHostFunc already wires a canon lower or a resource canon: each
// becomes a hostFuncDef closing over the *Instance -- fixed i32-only core
// signatures, no reflection/WithFunc. See
// docs/component-model-async-runtime-design.md §1.5 for the semantics
// transliterated here (definitions.py's canon_task_return ~2380,
// canon_context_get/set ~2337/2347, canon_backpressure_inc/dec ~2362).
//
// "Current task" for all of these is in.activeTask, set for the duration of
// invokeAsyncCallback -- these builtins are ordinary core funcs with no
// other way to reach the call in progress (mirrors the reference's
// current_task()/current_instance()).

// requireActiveTask resolves the reference's current_task(). It does not check
// may_leave: context.get/set and backpressure.inc/dec do not, so a
// post-return function may call them, and the built-ins that do call
// requireMayLeave first.
func requireActiveTask(in *Instance, builtin string) *task {
	t := in.activeTask
	if t == nil {
		panic(fmt.Errorf("component/instance: %s: called outside an active async task", builtin))
	}
	return t
}

// blockingTask classifies the calling context of a builtin that can
// genuinely suspend (waitable-set.wait, a blocking stream/future copy wait,
// a synchronous subtask.cancel's wait) --
// docs/component-model-async-stackful-design.md §4, generalized by Feature 1
// (docs/component-model-async-final3-fable.md §1.4) from a stackful-only
// check to taskBlocker (stackful OR a promoted callback task's live
// segment):
//
//   - blk != nil: suspend via blk.block -- a stackful task's goroutine, or
//     a promoted callback task's live segment goroutine.
//   - blk == nil, t != nil: a callback task's guest/callback code on the
//     driving goroutine, NOT promoted (or promoted but between segments) --
//     suspend by NESTED sched.drive (Phase 1-3 behavior, kept as-is:
//     wait-during-callback stays green).
//   - blk != nil and t.syncImplicit: a non-async-typed call's own implicit
//     thread -- parks and drives canon_lift's sync-caller loop nested, which
//     raises the sync-task-block trap only if no other thread of this instance
//     is ready (see syncBlocker).
//   - t == nil: a synchronous context with no task at all (a core module's
//     instantiation-time start function, or a top-level call to a boundExport
//     this package never wires an activeTask for) -- there is no thread to
//     park and no instance loop to drive, so the sync-task-block trap is
//     immediate (dont-block-start's case 1).
//
// Every call site already calls requireMayLeave separately before reaching
// here (preserving each builtin's existing may_leave-before-anything-else
// check order against its own error-path tests), so blockingTask does not
// re-derive it.
func blockingTask(in *Instance, builtin string) (t *task, blk taskBlocker) {
	t = in.activeTask
	if t == nil { // no thread to park at all: the spec's sync-task-block trap
		panic(fmt.Errorf("component/instance: %s: cannot block a synchronous task before returning", builtin))
	}
	if t.syncImplicit {
		return t, syncBlocker{in: in, t: t, name: builtin}
	}
	// design docs/component-model-async-threads-design-fable.md §5.2: prefer
	// a SPAWNED guestThread's own baton over the task's implicit-thread
	// blocker -- in.activeThread is nil unless a guestThread goroutine
	// currently holds the baton (never true for these 29 suites' code
	// paths), in which case it (not t.blocker()) is who must park.
	return t, in.currentBlocker()
}

// activeBlocker returns the calling context's taskBlocker, or nil if there
// is none -- either because no task is active at all, or an active task's
// suspension capability isn't live right now (a callback task that is
// either unpromoted, or promoted but not currently inside a segment).
// Unlike blockingTask, it never traps on a task-less context: stream/future
// sync copy waits and a synchronous subtask.cancel's wait have never
// required an active task (only requireMayLeave), so -- unlike
// waitable-set.wait, which DOES adopt blockingTask's eager "cannot block a
// synchronous task" trap (dont-block-start's case 1 requires it) -- these
// sites only add the blocking park arm and otherwise keep their existing
// task-less-OK nested-drive behavior (docs/component-model-async-stackful-
// design.md §4.2, generalized by Feature 1 §1.4).
func activeBlocker(in *Instance) taskBlocker {
	// design docs/component-model-async-threads-design-fable.md §5.2: this is
	// the load-bearing preference for trap-if-sync-and-waitable-set -- a
	// spawned guestThread's own sync future/stream copy must park ITSELF
	// (in.activeThread), not the task's implicit thread (which is itself
	// separately parked elsewhere; parking it twice would corrupt its baton).
	return in.currentBlocker()
}

// requireNotSyncImplicit is activeBlocker's counterpart for subtask.cancel's
// and stream/future copy's SYNC (non-async) variant (design
// docs/component-model-async-threads-design-fable.md §8.3, added alongside
// thread.go's Stage C): narrower than blockingTask -- it traps a REAL
// syncImplicit task (this instance's syncTaskNeeded was set by SOME canon --
// e.g. binding a thread.* canon, or task.return/context.get/set/
// backpressure.inc/dec/waitable-set.wait/poll elsewhere in the SAME
// instance -- and invokeEntered wrapped this particular sync lift in an
// actual Task object per the reference's canon_lift, definitions.py
// ~2144-2202) with "cannot block a synchronous task before returning", but
// leaves a genuinely TASK-LESS context (activeTask == nil -- this instance
// never needed task tracking at all) on the pre-existing task-less-OK
// nested-drive fallback (activeBlocker's historical behavior, Phase 1-3):
// stream/future copy operations and a synchronous subtask.cancel have never
// required an active task, unlike waitable-set.wait/thread.suspend's
// blockingTask (whose eager task-less trap dont-block-start's own case 1
// requires). trap-if-block-and-sync's trap-if-sync-cancel/trap-if-sync-
// stream-*/trap-if-sync-future-* (wast:318-334) all run inside $D, which
// DOES bind thread.* canons -- so their syncTaskNeeded is unconditionally
// true and every one of their plain sync lifts gets a real syncImplicit
// task, tripping this trap regardless of the (deliberately invalid) handle
// each assert passes; a plain sync-only component that binds none of those
// canons (e.g. stream_phase2_acceptance_test.go's guest-writes/host-reads
// shapes) stays activeTask == nil and keeps nested-driving exactly as
// before.
func requireNotSyncImplicit(in *Instance, builtin string) taskBlocker {
	// A sync task is no longer refused outright here either (see syncBlocker and
	// blockingTask): it parks and drives the instance's own loop, which traps
	// only when nothing else in the instance is ready. idle-drop's
	// sync-read-consumes-notification is a plain sync lift whose stream.read
	// must succeed because the notification is already recorded.
	if t := in.activeTask; t != nil && t.syncImplicit {
		return syncBlocker{in: in, t: t, name: builtin}
	}
	return activeBlocker(in)
}

// requireMayLeave resolves the reference's current_instance() prologue's
// trap_if(!may_leave), shared by the handle-table async builtins that operate
// on the instance's table rather than a specific task (waitable-set.*,
// waitable.join, subtask.drop -- all use current_instance(), not
// current_task()). may_leave is always true in this milestone (nothing
// toggles it false yet); the gate is wired for Phase 3.
func requireMayLeave(in *Instance, builtin string) {
	if !in.mayLeave {
		panic(fmt.Errorf("component/instance: %s: cannot leave component instance", builtin))
	}
}

// waitableSetNewHostFunc backs waitable-set.new (CanonKindWaitableSetNew,
// 0x1f) -- canon_waitable_set_new, definitions.py ~2400. Core sig () -> i32:
// allocate an empty WaitableSet in the handle table and return its index.
func waitableSetNewHostFunc(in *Instance) hostFuncDef {
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		requireMayLeave(in, "waitable-set.new")
		ws := &waitableSet{}
		ws.elems = ws.elemsBuf[:0] // see elemsBuf's doc: avoids join()'s first-append allocation for the common single-member set
		stack[0] = uint64(in.resources.addEntry(ws))
	})
	return hostFuncDef{fn: fn, params: nil, results: []api.ValueType{api.ValueTypeI32}}
}

// requireWaitableSet resolves si to a *waitableSet in in.resources -- the
// trap_if(not isinstance(wset, WaitableSet)) shared by wait/poll/drop
// (definitions.py's canon_waitable_set_wait/poll/drop, ~2410-2443).
func requireWaitableSet(in *Instance, builtin string, si uint32) *waitableSet {
	e, ok := in.resources.getEntry(si)
	ws, isWS := e.(*waitableSet)
	if !ok || !isWS {
		panic(fmt.Errorf("component/instance: %s: handle %d is not a waitable set", builtin, si))
	}
	return ws
}

// storeEvent is the reference's unpack_event (definitions.py ~2418): write
// ev's (p1,p2) at ptr/ptr+4 in mod's memory and return the event code. Shared
// by waitable-set.wait/poll.
func storeEvent(mod api.Module, builtin string, ptr uint32, ev eventTuple) eventCode {
	mem, memAvailable := memoryBytesOf(mod)
	if !memAvailable {
		panic(fmt.Errorf("component/instance: %s: calling module has no memory", builtin))
	}
	u32 := binary.PrimitiveDesc{Prim: "u32"}
	if err := abi.Store(mem, ptr, u32, ev.p1, nil, abi.Realloc{}); err != nil {
		panic(fmt.Errorf("component/instance: %s: store event p1: %w", builtin, err))
	}
	if err := abi.Store(mem, ptr+4, u32, ev.p2, nil, abi.Realloc{}); err != nil {
		panic(fmt.Errorf("component/instance: %s: store event p2: %w", builtin, err))
	}
	return ev.code
}

// waitableSetWaitHostFunc backs waitable-set.wait (CanonKindWaitableSetWait,
// 0x20) -- canon_waitable_set_wait, definitions.py ~2410. Core sig
// (si:i32, ptr:i32) -> i32: block until the named waitable set has a pending
// event (a nested drive of the instance scheduler -- sched.go -- exactly the
// mechanism invokeAsyncCallback's callbackWait arm uses; the reference's
// callback-lift implicit thread is a genuine Thread that can itself call a
// blocking wait builtin and suspend, so this is legal from callback code
// too, not just from a would-be sync/stackful task), write its (p1,p2) at
// ptr/ptr+4, and return the event code. The event goes to memMod, the
// canon's memory, rather than the calling module's: that may be a trampoline
// with no memory of its own (see canonMemoryAndRealloc).
//
// (Phase 3, docs/component-model-async-phase3-design.md §2.3): a pending
// cancellation does NOT wake this built-in and is not reported by it.
// WaitableSet.wait waits on has_pending_event alone and returns
// get_pending_event(); only WaitableSet.wait_from_callback -- the callback
// dispatch loop's WAIT disposition, not this canon -- consults a cancellation.
// A task parked here when a cancellation is requested therefore stays parked
// with the request pending, which is what cancel-delivery.wast asserts for the
// sibling non-blocking built-ins ("neither may report the pending
// cancellation ... which must survive until the task returns to its event
// loop").
func waitableSetWaitHostFunc(in *Instance, canon binary.Canon, memMod api.Module) hostFuncDef {
	// mayBlockSync: this canon IS the reference's mid-core-call blocking site
	// (WaitableSet.wait via Thread.wait_until), so a callback task of this
	// instance needs a segment goroutine to park on -- otherwise reaching it
	// from a core function can only nested-drive the shared scheduler, which
	// cannot hand control back to a GUEST caller waiting on the async lower
	// that started this task. trap-if-block-and-sync's trap-if-sync-cancel
	// depends on that handback: its callee blocks here, the async lower must
	// return with the subtask unresolved, and only then does the caller reach
	// the subtask.cancel whose trap the suite asserts.
	in.syncTaskNeeded, in.mayBlockSync = true, true
	fn := api.GoModuleFunc(func(_ context.Context, mod api.Module, stack []uint64) {
		if memMod != nil {
			mod = memMod
		}
		requireMayLeave(in, "waitable-set.wait")
		si := api.DecodeU32(stack[0])
		ptr := api.DecodeU32(stack[1])
		ws := requireWaitableSet(in, "waitable-set.wait", si)
		_, blk := blockingTask(in, "waitable-set.wait")

		// canon_waitable_set_wait is WaitableSet.wait, which waits on
		// has_pending_event alone -- a cancellation does not unblock it, in
		// either arm. The cancel-aware wait is WaitableSet.wait_from_callback,
		// and that is the callback dispatch loop's WAIT disposition rather than
		// this built-in (reference ~2094).
		predEvent := ws.hasPendingEvent

		var ev eventTuple
		if blk != nil {
			// Blocking arm (docs/component-model-async-stackful-design.md
			// §4.1, generalized by Feature 1 §1.4): park -- a stackful
			// task's goroutine, or a promoted callback task's live segment
			// goroutine -- wait_for_event_and (~818). No deadlock error
			// surfaces HERE; if nothing can ever wake it, it simply stays
			// parked and the deadlock is detected by whoever drives the
			// shared scheduler (invokeStackful/invokeAsyncCallback map
			// errAsyncDeadlock to the spec's exact trap text).
			ws.numWaiting++
			cancelled := blk.block(predEvent)
			ws.numWaiting--
			// cancelled is an explicit cancel-wake resume (the reference's
			// thread.resume(Cancelled.TRUE)), not the predicate firing.
			if cancelled {
				ev = eventTuple{code: eventTaskCancelled}
			} else {
				ev = ws.getPendingEvent()
			}
		} else {
			// Callback-task arm: unchanged nested drive (Phase 1-3).
			ws.numWaiting++
			err := in.sched.drive(predEvent)
			ws.numWaiting--
			if err != nil {
				if errors.Is(err, errAsyncDeadlock) {
					panic(fmt.Errorf("component/instance: waitable-set.wait: deadlock: waitable-set %d has no pending event and the run queue is empty; an import resolved externally requires CallAsync (not yet implemented)", si))
				}
				panic(fmt.Errorf("component/instance: waitable-set.wait: %w", err))
			}
			ev = ws.getPendingEvent()
		}
		stack[0] = uint64(storeEvent(mod, "waitable-set.wait", ptr, ev))
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}
}

// waitableSetPollHostFunc backs waitable-set.poll (CanonKindWaitableSetPoll,
// 0x21) -- canon_waitable_set_poll, definitions.py ~2427. Same as wait but
// non-blocking: returns EventCode.NONE immediately when nothing is pending
// instead of driving the scheduler. WaitableSet.poll reports NONE or the
// pending event and never consults a cancellation, the same as wait:
// returned immediately, before even checking the set.
func waitableSetPollHostFunc(in *Instance, canon binary.Canon, memMod api.Module) hostFuncDef {
	in.syncTaskNeeded = true
	fn := api.GoModuleFunc(func(_ context.Context, mod api.Module, stack []uint64) {
		if memMod != nil {
			mod = memMod
		}
		requireMayLeave(in, "waitable-set.poll")
		si := api.DecodeU32(stack[0])
		ptr := api.DecodeU32(stack[1])
		ws := requireWaitableSet(in, "waitable-set.poll", si)
		// WaitableSet.poll is has_pending_event-or-NONE. It does not consult a
		// pending cancellation, the same as WaitableSet.wait: the cancel-aware
		// waits are the callback loop's, not these built-ins.
		requireActiveTask(in, "waitable-set.poll")
		stack[0] = uint64(storeEvent(mod, "waitable-set.poll", ptr, ws.poll()))
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}
}

// waitableSetDropHostFunc backs waitable-set.drop (CanonKindWaitableSetDrop,
// 0x22) -- canon_waitable_set_drop, definitions.py ~2432. Core sig (i32) -> ():
// remove the set (trap unless it names a WaitableSet) and trap if anything is
// still joined to it. Validated before removal so a kind mismatch leaves the
// table untouched (observably identical to the reference on the success path;
// the mismatch path traps either way).
func waitableSetDropHostFunc(in *Instance) hostFuncDef {
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		requireMayLeave(in, "waitable-set.drop")
		h := api.DecodeU32(stack[0])
		e, ok := in.resources.getEntry(h)
		ws, isWS := e.(*waitableSet)
		if !ok || !isWS {
			panic(fmt.Errorf("component/instance: waitable-set.drop: handle %d is not a waitable set", h))
		}
		if err := ws.dropSet(); err != nil { // trap_if(len(elems) > 0)
			panic(fmt.Errorf("component/instance: %w", err))
		}
		in.resources.removeEntry(h)
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: nil}
}

// waitableJoinHostFunc backs waitable.join (CanonKindWaitableJoin, 0x23) --
// canon_waitable_join, definitions.py ~2440. Core sig (wi:i32, si:i32) -> ():
// move waitable wi into set si, or out of any set when si == 0. Phase 3
// retires the Phase-1/2 "no sync waiters exist" collapse: a synchronous
// subtask.cancel (async_builtins.go's subtaskCancelHostFuncGraph) can now
// leave a waitable with a real sync waiter across scheduler steps, so
// trap_if(has_sync_waiter) (~2452) is a real check.
func waitableJoinHostFunc(in *Instance) hostFuncDef {
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		requireMayLeave(in, "waitable.join")
		wi, si := api.DecodeU32(stack[0]), api.DecodeU32(stack[1])
		e, ok := in.resources.getEntry(wi)
		we, isW := e.(waitableEntry)
		if !ok || !isW {
			panic(fmt.Errorf("component/instance: waitable.join: handle %d is not a waitable", wi))
		}
		if we.waitablePtr().syncWaiter { // trap_if(w.has_sync_waiter)
			panic(fmt.Errorf("component/instance: waitable.join: handle %d: waitable cannot be used synchronously while added to a waitable set", wi))
		}
		if si == 0 {
			we.waitablePtr().join(nil)
			return
		}
		se, ok := in.resources.getEntry(si)
		ws, isWS := se.(*waitableSet)
		if !ok || !isWS {
			panic(fmt.Errorf("component/instance: waitable.join: handle %d is not a waitable set", si))
		}
		we.waitablePtr().join(ws)
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, results: nil}
}

// subtaskDropHostFunc backs subtask.drop (CanonKindSubtaskDrop, 0x0d) --
// canon_subtask_drop, definitions.py ~2490. Core sig (i32) -> (): remove the
// subtask (trap unless it names one) and trap unless its resolve has been
// delivered. Validated before removal (see waitable-set.drop).
func subtaskDropHostFunc(in *Instance) hostFuncDef {
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		requireMayLeave(in, "subtask.drop")
		h := api.DecodeU32(stack[0])
		e, ok := in.resources.getEntry(h)
		s, isSub := e.(*subtask)
		if !ok || !isSub {
			panic(fmt.Errorf("component/instance: subtask.drop: handle %d is not a subtask", h))
		}
		if err := s.dropSubtask(); err != nil { // trap_if(not resolve_delivered)
			panic(fmt.Errorf("component/instance: %w", err))
		}
		in.resources.removeEntry(h)
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: nil}
}

// taskCancelHostFuncGraph backs task.cancel (CanonKindTaskCancel, 0x05) --
// canon_task_cancel, definitions.py ~2391. Core sig () -> (): the guest ACKs
// a cancellation the host previously delivered to this task's callback as a
// TASK_CANCELLED event (docs/component-model-async-phase3-design.md §2.1).
func taskCancelHostFuncGraph(in *Instance) hostFuncDef {
	in.syncTaskNeeded = true
	fn := api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
		requireMayLeave(in, "task.cancel")
		t := requireActiveTask(in, "task.cancel")
		// trap_if(not task.opts.async_) (~2396): true for a callback lift
		// and the stackful async-no-callback sub-shape (both genuinely
		// opts.async_); a sync-opts stackful task is NOT opts.async_ (it
		// calls task.return_ itself and resolves by returning, per
		// needs_exclusive's doc, docs/component-model-async-stackful-
		// design.md §7) -- widened from the callback-only oracle-parity
		// check to also allow the async-no-callback sub-shape.
		if t.be != nil && !t.be.asyncCallback && !(t.be.stackful && t.be.stackfulAsyncOpts) {
			panic(fmt.Errorf("component/instance: task.cancel: called on a non-async task"))
		}
		if err := t.cancelResolve(); err != nil {
			panic(fmt.Errorf("component/instance: %w", err))
		}
	})
	return hostFuncDef{fn: fn, params: nil, results: nil}
}

// subtaskCancelHostFuncGraph backs subtask.cancel (CanonKindSubtaskCancel,
// 0x06) -- canon_subtask_cancel, definitions.py ~2465-2486, transliterated
// line for line. Core sig (i:i32) -> i32. Reuses blockedSentinel (stream.go)
// -- the reference's BLOCKED = 0xffff_ffff constant is shared by
// subtask.cancel and stream/future cancel alike.
func subtaskCancelHostFuncGraph(in *Instance, canon binary.Canon) hostFuncDef {
	async := canon.Async
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		requireMayLeave(in, "subtask.cancel")
		// The SYNC (non-async) variant needs requireNotSyncImplicit's
		// classification (its own doc; design docs/component-model-async-
		// threads-design-fable.md §8.3), checked BEFORE resolving the
		// handle: trap-if-block-and-sync's trap-if-sync-cancel (wast:318)
		// uses a deliberately INVALID handle yet still expects "cannot block
		// a synchronous task before returning" (a real syncImplicit task --
		// $D there binds thread.* canons) rather than a handle-validity
		// trap, so the ordering matters. A genuinely task-less caller (no
		// canon in this instance ever needed task tracking) keeps the
		// pre-existing nested-drive fallback.
		var earlyBlk taskBlocker
		if !async {
			earlyBlk = requireNotSyncImplicit(in, "subtask.cancel")
		}
		i := api.DecodeU32(stack[0])
		e, ok := in.resources.getEntry(i)
		st, isSub := e.(*subtask)
		if !ok || !isSub { // trap_if(not isinstance(subtask, Subtask))
			panic(fmt.Errorf("component/instance: subtask.cancel: handle %d is not a subtask", i))
		}
		if st.resolveDelivered() { // trap_if(subtask.resolve_delivered())
			panic(fmt.Errorf("component/instance: subtask.cancel: handle %d has already had its resolve delivered", i))
		}
		if st.cancellationRequested { // trap_if(subtask.cancellation_requested)
			panic(fmt.Errorf("component/instance: subtask.cancel: handle %d: cancellation already requested", i))
		}
		// trap_if(subtask.in_waitable_set()) -- unconditional, both forms
		// (definitions.py ~2381). The async form is not exempt: it still claims
		// the subtask and consumes its resolution event, which a waitable set
		// could otherwise steal, and trap-if-sync-and-waitable-set says so
		// ("For subtask.cancel, *both* the sync and async forms trap").
		if st.inWaitableSet() {
			panic(fmt.Errorf("component/instance: subtask.cancel: handle %d: waitable cannot be used synchronously while added to a waitable set", i))
		}

		if !st.resolved() {
			st.cancellationRequested = true
			// has_sync_waiter goes up BEFORE on_cancel and for BOTH forms
			// (~2384): it is what marks the subtask as claimed, so a
			// waitable.join attempted while the cancel is in flight traps
			// instead of stealing the resolution event.
			st.syncWaiter = true
			if st.hasOnCancel() { // false only for a host import with no OnCancel hook (§2.4)
				// Bracket with sched.pumping exactly like sched.step's own
				// thunk/resumeReady dispatch (sched.go): st.runOnCancel runs
				// synchronously HERE, on the one driving goroutine, not from
				// inside a queued runq thunk -- but AsyncCall.OnCancel's doc
				// explicitly promises the callee may call
				// Resolve/ResolveCancelled SYNCHRONOUSLY from inside fn
				// (async_host_import.go), and those methods' single-
				// threadedness guard only recognizes the ORIGINAL
				// AsyncHostFunc invocation still running (long since
				// returned by the time a later subtask.cancel fires) or
				// "sched.pumping" as proof of running on the driving
				// goroutine. Without this bracket
				// every synchronous OnCancel->Resolve/ResolveCancelled call
				// (a real, documented, spec-legal shape -- e.g. a host
				// import that completes cancellation immediately rather
				// than deferring it) panics "called outside the instance
				// scheduler", which is wrong: we ARE on the instance's one
				// driving goroutine, synchronously, exactly where sched.step
				// itself would be.
				in.sched.pumping = true
				cerr := st.runOnCancel()
				in.sched.pumping = false
				if cerr != nil {
					panic(fmt.Errorf("component/instance: subtask.cancel: %w", cerr))
				}
			}
			if !st.resolved() {
				if async {
					st.syncWaiter = false
					stack[0] = blockedSentinel
					return
				}
				// wait_for_pending_event (~776): a synchronous cancel blocks
				// until the subtask resolves -- split by calling context
				// (docs/component-model-async-stackful-design.md §4.2,
				// generalized by Feature 1 §1.4): a stackful caller, or a
				// promoted callback task's live segment, parks; an
				// unpromoted callback task's nil earlyBlk still falls back
				// to the Phase 1-3 nested scheduler drive (the task-less/
				// syncImplicit case already trapped above, at earlyBlk's
				// resolution).
				blk := earlyBlk
				if blk != nil {
					blk.block(st.resolved)
				} else if derr := in.sched.drive(st.resolved); derr != nil {
					st.syncWaiter = false
					if errors.Is(derr, errAsyncDeadlock) {
						panic(fmt.Errorf("component/instance: subtask.cancel: deadlock: subtask %d's synchronous cancel is waiting on a subtask that nothing can resolve", i))
					}
					panic(fmt.Errorf("component/instance: subtask.cancel: %w", derr))
				}
				st.syncWaiter = false
			}
		}
		// Resolved-with-undelivered-event fast path (~2473-2474) falls
		// through to here too: a cancel of an already-resolved-but-
		// undelivered subtask just delivers, returning its state.
		ev := st.getPendingEvent() // asserts SUBTASK/i/state (~2483-2484); delivers lend release
		if ev.code != eventSubtask || ev.p1 != i {
			panic(fmt.Errorf("component/instance: subtask.cancel: BUG: delivered event (%v,%d,%d) does not name subtask %d", ev.code, ev.p1, ev.p2, i))
		}
		stack[0] = uint64(uint32(st.state))
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}
}

// taskReturnHostFuncGraph builds the core func backing a task.return canon
// (CanonKindTaskReturn, 0x09) -- canon_task_return, definitions.py ~2380.
// Its core signature follows the same param-flattening rule as a lift/
// lower's own params (MAX_FLAT_PARAMS spill threshold), computed once here
// at bind time from canon.TaskReturnResult; the task it operates on is
// resolved at CALL time (in.activeTask), since -- unlike a lift's own core
// func -- task.return is not statically tied to one export.
func taskReturnHostFuncGraph(in *Instance, canon binary.Canon) (hostFuncDef, error) {
	in.syncTaskNeeded = true
	resolve := in.resolve
	enc := canonEncoding(canon)
	resultRefs := funcResultTypeRefs(binary.FuncDesc{Results: canon.TaskReturnResult})
	if len(resultRefs) > 1 {
		return hostFuncDef{}, fmt.Errorf("component/instance: task.return: %d named results; multiple task.return results are not supported by this milestone", len(resultRefs))
	}

	var resultType binary.TypeDesc
	var resultNest *asyncNest
	var flatKinds []string
	if len(resultRefs) == 1 {
		rt, err := resolveTypeRef(&resultRefs[0], resolve)
		if err != nil {
			return hostFuncDef{}, fmt.Errorf("component/instance: task.return: resolve result type: %w", err)
		}
		resultType, resultNest = rt, newAsyncNest(rt, resolve, false)
		if flatKinds, err = abi.Flatten(rt, resolve); err != nil {
			return hostFuncDef{}, fmt.Errorf("component/instance: task.return: flatten result type: %w", err)
		}
	}

	spills := len(flatKinds) > abi.MaxFlatParams
	coreParamKinds := flatKinds
	if spills {
		coreParamKinds = []string{"i32"} // pointer to the result, stored via the normal (non-flat) representation
	}
	apiParams, err := toApiValueTypes(coreParamKinds)
	if err != nil {
		return hostFuncDef{}, fmt.Errorf("component/instance: task.return: %w", err)
	}

	fn := api.GoModuleFunc(func(_ context.Context, mod api.Module, stack []uint64) {
		requireMayLeave(in, "task.return")
		t := requireActiveTask(in, "task.return")
		if t.syncImplicit { // trap_if(not task.opts.async_), definitions.py ~2383
			panic(fmt.Errorf("component/instance: task.return: called on a synchronous task"))
		}
		if resultType != nil && t.be != nil && !reflect.DeepEqual(resultType, t.be.resultType) {
			// trap_if(result_type != task.ft.result)
			panic(fmt.Errorf("component/instance: task.return: result type does not match the active task's declared result type"))
		}

		var result []abi.Value
		if resultType != nil {
			// The canon-declared memory to lift the result through is the
			// TASK's own export binding's (t.be.memMod), not mod -- the module
			// that happened to call this shared task.return core func
			// directly. Once several canons are packed into one regrouping
			// shim module (graph.go's "core instance N: inline export"
			// merge), mod is that shim, which has no memory of its own; t.be
			// names the memory the lift declared, exactly like every other
			// lift/lower site keys off be.memMod (see
			// e.g. guest_task.go's start, instance.go's invoke). t.be is nil
			// only off the defensive path already guarded above; mod remains
			// the fallback there.
			memMod := mod
			if t.be != nil {
				memMod = t.be.memMod
			}
			mem, memAvailable := memoryBytesOf(memMod)
			if spills {
				if !memAvailable {
					panic(fmt.Errorf("component/instance: task.return: result flattens beyond %d core value(s) and requires linear memory, but the core module exports no memory", abi.MaxFlatParams))
				}
				ptr := api.DecodeU32(stack[0])
				val, err := abi.LoadEnc(mem, ptr, resultType, resolve, enc)
				if err != nil {
					panic(fmt.Errorf("component/instance: task.return: load spilled result: %w", err))
				}
				t.resultBuf[0] = val
				result = t.resultBuf[:1]
			} else {
				// Pooled (getCoreValueSlice/putCoreValueSlice, instance.go):
				// coreVals is pure scratch, fully consumed synchronously by
				// LiftFlat below (its doc: "nothing retains it past
				// liftFlatImpl's return") -- same pattern invoke's own
				// coreArgs buffer already uses.
				coreValsPtr := getCoreValueSlice(len(flatKinds))
				coreVals := *coreValsPtr
				for i, k := range flatKinds {
					coreVals[i] = abi.CoreValue{Kind: k, Bits: stack[i]}
				}
				val, err := abi.LiftFlatEnc(coreVals, resultType, resolve, mem, enc)
				putCoreValueSlice(coreValsPtr)
				if err != nil {
					panic(fmt.Errorf("component/instance: task.return: lift result: %w", err))
				}
				t.resultBuf[0] = val
				result = t.resultBuf[:1]
			}
		}

		if resultType != nil {
			// The caller gets the result as lifted: the host, or a guest
			// caller's onResolve, which lowers it into its own table.
			v, err := in.takeAsyncResult(resultType, result[0], resultNest, "task.return")
			if err != nil {
				panic(err)
			}
			result[0] = v
		}
		if err := t.returnValues(result); err != nil {
			panic(fmt.Errorf("component/instance: %w", err))
		}
	})
	return hostFuncDef{fn: fn, params: apiParams, results: nil}, nil
}

// contextValType maps canon.CoreValType (a raw core:valtype byte -- 0x7f
// i32, 0x7e i64; see Canon.CoreValType's doc) to an api.ValueType,
// mirroring the reference's assert(t == 'i32' or t == 'i64') in
// canon_context_get/set.
func contextValType(b byte) (api.ValueType, error) {
	switch b {
	case 0x7f:
		return api.ValueTypeI32, nil
	case 0x7e:
		return api.ValueTypeI64, nil
	default:
		return 0, fmt.Errorf("context.get/set: unsupported core valtype %#x (only i32/i64 are valid)", b)
	}
}

// contextGetHostFuncGraph builds the core func backing a context.get canon
// (CanonKindContextGet, 0x0a) -- canon_context_get, definitions.py ~2337.
// slot and the core valtype are static (baked into the canon at bind time,
// not runtime arguments): the core signature is `() -> t`.
func contextGetHostFuncGraph(in *Instance, canon binary.Canon) (hostFuncDef, error) {
	in.syncTaskNeeded = true
	vt, err := contextValType(canon.CoreValType)
	if err != nil {
		return hostFuncDef{}, fmt.Errorf("component/instance: context.get: %w", err)
	}
	slot := canon.Slot
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		t := requireActiveTask(in, "context.get")
		if u32.OutOfRange(slot, len(t.ctxStorage)) { // assert(i < len(thread.storage))
			panic(fmt.Errorf("component/instance: context.get: slot %d out of range (storage has %d slot(s))", slot, len(t.ctxStorage)))
		}
		stack[0] = t.ctxStorage[slot]
	})
	return hostFuncDef{fn: fn, params: nil, results: []api.ValueType{vt}}, nil
}

// contextSetHostFuncGraph builds the core func backing a context.set canon
// (CanonKindContextSet, 0x0b) -- canon_context_set, definitions.py ~2347.
// Core signature is `(v: t) -> ()`.
func contextSetHostFuncGraph(in *Instance, canon binary.Canon) (hostFuncDef, error) {
	in.syncTaskNeeded = true
	vt, err := contextValType(canon.CoreValType)
	if err != nil {
		return hostFuncDef{}, fmt.Errorf("component/instance: context.set: %w", err)
	}
	slot := canon.Slot
	fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		t := requireActiveTask(in, "context.set")
		if u32.OutOfRange(slot, len(t.ctxStorage)) { // assert(i < len(thread.storage))
			panic(fmt.Errorf("component/instance: context.set: slot %d out of range (storage has %d slot(s))", slot, len(t.ctxStorage)))
		}
		v := stack[0]
		if vt == api.ValueTypeI32 {
			// An i32 argument's slot may hold anything above its low 32 bits,
			// and get hands the slot back as is.
			v = uint64(api.DecodeU32(v))
		}
		t.ctxStorage[slot] = v
	})
	return hostFuncDef{fn: fn, params: []api.ValueType{vt}, results: nil}, nil
}

// backpressureIncHostFuncGraph/backpressureDecHostFuncGraph build the core
// funcs backing backpressure.inc/dec (CanonKindBackpressureInc/Dec,
// 0x24/0x25) -- canon_backpressure_inc/dec, definitions.py ~2362. Both take
// and return nothing; the counter lives on Instance (backpressure.set,
// which some vintages use instead, is not decoded -- see decodeCanonOpts
// and the design doc's §4 point 5 "vintage drift").
func backpressureIncHostFuncGraph(in *Instance) hostFuncDef {
	in.syncTaskNeeded = true
	fn := api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
		requireActiveTask(in, "backpressure.inc")
		in.backpressure++
		if in.backpressure == 1<<16 { // trap_if(inst.backpressure == 2**16)
			panic(fmt.Errorf("component/instance: backpressure.inc: counter overflow (2^16)"))
		}
	})
	return hostFuncDef{fn: fn, params: nil, results: nil}
}

func backpressureDecHostFuncGraph(in *Instance) hostFuncDef {
	in.syncTaskNeeded = true
	fn := api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
		requireActiveTask(in, "backpressure.dec")
		in.backpressure--
		if in.backpressure < 0 { // trap_if(inst.backpressure < 0)
			panic(fmt.Errorf("component/instance: backpressure.dec: counter underflow"))
		}
	})
	return hostFuncDef{fn: fn, params: nil, results: nil}
}
