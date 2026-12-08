package wasm

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/samyfodil/wazy/api"
)

// CollectorEnabled reports whether a runtime with these features hands out references the store's collector
// reclaims -- struct and array references under the GC proposal, exnrefs under exception handling -- and so
// whether its engines must register their calls and poll at loop headers.
func CollectorEnabled(features api.CoreFeatures) bool {
	return features.IsEnabled(api.CoreFeatureGC) || features.IsEnabled(api.CoreFeatureExceptionHandling)
}

// This file reclaims the objects on the managed heap that guest code can no longer reach.
//
// # Where the roots are
//
// A reference lives in one of five places: a wasm value stack, a reference-typed global, a reference-typed
// table, a field of another object, or the parameter/result buffer of a call in flight. All but the first are
// Go data structures the collector can walk directly. A wasm value stack is a []uint64 (or, in the native
// engine, a []byte) with no type information attached at runtime, so it is scanned *conservatively*: every
// word that looks like a live handle keeps that object alive, whether or not it really is one. That is sound
// for a non-moving collector -- the worst it does is retain something dead until the next collection -- and it
// needs no stack maps, which is what keeps the cost off the hot path entirely.
//
// Slot reuse is what makes the conservative scan safe against stale words. A handle carries the generation of
// the slot it names (see gcSlot), so a word left behind by an earlier call names a generation that no longer
// exists and matches nothing.
//
// # When it is safe to look
//
// A stack may only be scanned while it is not being written to, so a collection stops the world first: it
// asks every wasm call in flight to park, waits for all of them, marks, sweeps, and lets them go. The parking
// points are the ones execution already passes through: wherever an engine checks whether to stop, which it
// does often enough that a guest cannot run unboundedly without a check, and every return to Go -- a host
// call, a wait, the start and end of a call. Asking is setting a call's pause flag and ringing it (see
// GCRoots.RequestPark), for an engine that does not read the flag at every check.
//
// Nothing collects during an instruction. Allocation only *asks* for a collection (see GCHeap.Alloc); the
// execution that notices runs it at its next parking point, where its own stack is stable too.
//
// # Standing still without a lock
//
// Registering a call and dropping it happen once each per call into a guest whose calls register, and
// EnterGo/LeaveGo once each per host call back out of one, so none of the four takes the collector's mutex
// unless a collection is actually under way. Each instead publishes what it did -- started a call, ended it,
// parked, unparked -- with an atomic store to its own execution's line, and the three that start or resume
// moving *then* read gc.collecting, while a collection stores gc.collecting and *then* reads every execution's
// flags. sync/atomic is sequentially consistent, so of those two store-then-load pairs at least one side sees
// the other's store: there is no interleaving in which the collection misses the execution *and* the execution
// misses the collection. Whichever way round it falls is safe -- the collection waits for the execution to
// park, or the execution stands still until the collection is over -- and only missing each other would not be.
//
// EnterGo, which only stops moving, needs no such load: a collection that missed its store waits for the
// execution a little longer, and never scans a stack that is still moving. What the load would buy is waking a
// collector already waiting, at the price of a fence on every host call; a collector instead also wakes on a
// timer while it waits (waitParkedLocked).
//
// A collection holds gc.mu from before it sets gc.collecting until after it clears it, so anything that does
// take the mutex is already excluded from a collection in progress and needs no handshake of its own.

// GCRoots is what an engine exposes so a collection can find the references one wasm call in flight holds.
type GCRoots interface {
	// ScanGCRoots calls visit with every word that could be a reference: the whole value stack, plus
	// whatever else the engine keeps live values in. It is called only while this execution is parked. It
	// returns false if some of the call's references could not be offered, in which case the collection
	// reclaims nothing.
	ScanGCRoots(visit func(word uint64)) (complete bool)
	// RequestPark asks the call to reach a parking point soon, after its pause flag was set. The flag is the
	// request, which the call reads at its parking points; this only hurries it there, and may be lost.
	RequestPark()
}

// GCExecution is one call engine's registration with a Store, so that a collection can find the roots of the
// call it has in flight and stop it. An engine takes one per call engine, once (ModuleInstance.NewGCExecution),
// and brackets each call with Register and Unregister: two stores to a line of its own, where taking a place
// in a shared list per call cost a contended compare-and-swap at each end.
type GCExecution struct {
	s *Store
	// collecting is &s.gc.collecting, which Activate and Unregister read on every call: one field rather
	// than a walk through s is what keeps them within the inlining budget.
	collecting *atomic.Bool
	// roots and buf are the call's, set by Register and dropped by Unregister, so that between calls the
	// store's hold on an execution keeps no call engine alive. buf is the call's parameter/result buffer, a
	// root while the call is registered: its parameters are there until the call starts, and its results once
	// it is done.
	roots GCRoots
	buf   []uint64
	// pause is what the engine polls at its parking points (PauseRequested). The collector writes 1 into it;
	// the engine calls Safepoint when it sees a non-zero value. A stale read only delays this execution to
	// its next poll.
	pause uint32
	// active is 1 from Activate to Unregister: a call is in flight. parked is true while its stack is stable.
	// A collection reads both holding only itself; see the handshake above. active is a plain word rather than
	// an atomic.Bool because the wrapper's conversions put Activate and Unregister over the inlining budget.
	active uint32
	parked atomic.Bool
}

// gcExecsPerChunk is how many GCExecutions a gcExecChunk holds.
const gcExecsPerChunk = 32

// gcExecChunk is a batch of GCExecutions, each alone on its line: calls on different call engines each write
// their own flags, and must not share a line to do it. The store holds a chunk weakly, so one weak pointer is
// made per gcExecsPerChunk call engines; an engine's pointer into the chunk keeps all of it alive, which costs
// nothing more than its memory, since an execution holds nothing between calls.
type gcExecChunk [gcExecsPerChunk]struct {
	GCExecution
	_ [128 - unsafe.Sizeof(GCExecution{})]byte
}

// gcController is the Store-wide half of the stop-the-world handshake.
type gcController struct {
	mu   sync.Mutex
	cond *sync.Cond
	// execs are the chunks every GCExecution of this store came from, held weakly. The list is replaced
	// whole, under mu, when a chunk is added, so a walk without the mutex sees one that is complete.
	execs atomic.Pointer[[]weak.Pointer[gcExecChunk]]
	// chunk is where the next GCExecution comes from, at index next. Guarded by mu.
	chunk *gcExecChunk
	next  int
	// collecting is true from the moment one execution decides to collect until it has swept. It is the word
	// every fast path reads after publishing its own; see the handshake above.
	collecting atomic.Bool
	// wanted is set by an allocation that crossed the threshold and cleared when a collection starts.
	wanted atomic.Bool
	// escaped holds the exceptions that escaped a call carrying references, which are roots while the host
	// still holds the exception. Guarded by mu. See ExceptionTable.Escape.
	escaped []weak.Pointer[Exception]
}

func (g *gcController) init() {
	if g.cond == nil {
		g.cond = sync.NewCond(&g.mu)
	}
}

// NewGCExecution returns an execution for one call engine to register its calls with: the store hands them out
// a chunk at a time. It is called once per call engine, on its first call that registers.
func (s *Store) NewGCExecution() *GCExecution {
	g := &s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	if g.chunk == nil || g.next == gcExecsPerChunk {
		g.chunk, g.next = new(gcExecChunk), 0
		// A new list rather than an append in place: a walk may be reading the old one without the mutex.
		var chunks []weak.Pointer[gcExecChunk]
		if old := g.execs.Load(); old != nil {
			chunks = make([]weak.Pointer[gcExecChunk], 0, len(*old)+1)
			for _, p := range *old {
				if p.Value() != nil {
					chunks = append(chunks, p)
				}
			}
		}
		chunks = append(chunks, weak.Make(g.chunk))
		g.execs.Store(&chunks)
	}
	e := &g.chunk[g.next].GCExecution
	g.next++
	e.s, e.collecting = s, &g.collecting
	return e
}

// forEachActive calls f with every execution that has a call in flight, until f returns false.
func (g *gcController) forEachActive(f func(e *GCExecution) bool) {
	chunks := g.execs.Load()
	if chunks == nil {
		return
	}
	for _, p := range *chunks {
		chunk := p.Value()
		if chunk == nil {
			continue
		}
		for i := range chunk {
			if e := &chunk[i].GCExecution; atomic.LoadUint32(&e.active) != 0 && !f(e) {
				return
			}
		}
	}
}

// Prepare readies e for a call whose roots are roots and buf; Activate then starts it. e must not have a call
// registered. They are two steps so that an engine can put Activate's store right beside the one its CallSlot
// makes (CallSlot.Enter), where the fence the pair needs is paid once for both.
func (e *GCExecution) Prepare(roots GCRoots, buf []uint64) {
	e.roots, e.buf = roots, buf
	// A call a host function's panic unwound past LeaveGo can leave e marked parked, and it must not be once
	// the call is visible. An atomic store is a locked instruction on amd64, so skip it in the common case.
	if e.parked.Load() {
		e.parked.Store(false)
	}
}

// Activate makes the call Prepare readied visible to a collection. It is small enough to inline, which is why
// the nil check is the caller's.
func (e *GCExecution) Activate() {
	atomic.StoreUint32(&e.active, 1)
	// The call became visible to a collection with that store, so a collection already scanning may have it
	// in hand before it has run an instruction: it must stand still rather than start. A collection that
	// instead published itself first is one this load sees; only one of the two can miss the other, and the
	// one that saw asks the pair to stop.
	if e.collecting.Load() {
		e.waitOut()
	}
}

// PauseRequested reports whether a collection asked e's call to stop at its next parking point.
func (e *GCExecution) PauseRequested() bool {
	return e != nil && atomic.LoadUint32(&e.pause) != 0
}

// Unregister marks the end of the call on e, waking a collector that is waiting for it to stop. It also ends
// a call that was prepared and never activated, and a second call does nothing more. It is small enough to
// inline, which is why the nil check is the caller's.
func (e *GCExecution) Unregister() {
	// Clearing active is all it takes to leave the collector's sight; the wait is for a collection under way,
	// which must be over before the caller is free to hand its stack back to a pool.
	atomic.StoreUint32(&e.active, 0)
	if e.collecting.Load() {
		e.waitOut()
	}
	// Only roots: it names the call engine, and through it a module, which an idle execution must not keep
	// alive. buf is only ever the caller's slice, and the next Prepare replaces it.
	e.roots = nil
}

// Safepoint is called by an engine when it sees its pause flag set, at a point where its wasm stack is stable.
// Whichever execution gets here first while a collection is wanted runs it; the rest park until it is done.
func (e *GCExecution) Safepoint() {
	if e == nil {
		return
	}
	g := &e.s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	e.parkLocked()
}

// parkLocked is Safepoint's body. g.mu must be held.
func (e *GCExecution) parkLocked() {
	g := &e.s.gc
	for {
		if g.collecting.Load() {
			// Someone else is collecting: stay still until they are done.
			e.parked.Store(true)
			g.cond.Broadcast()
			for g.collecting.Load() {
				g.cond.Wait()
			}
			e.parked.Store(false)
			atomic.StoreUint32(&e.pause, 0)
			continue
		}
		if !g.wanted.Load() {
			atomic.StoreUint32(&e.pause, 0)
			return
		}
		// Nobody is collecting and one is wanted, so this execution runs it. Publishing that before reading
		// any cell is what leaves a call joining the list, or resuming from Go, no way to miss it.
		g.wanted.Store(false)
		g.collecting.Store(true)
		e.parked.Store(true)
		g.forEachActive(func(other *GCExecution) bool {
			if other != e {
				atomic.StoreUint32(&other.pause, 1)
				other.roots.RequestPark()
			}
			return true
		})
		for poll := gcParkPollMin; !g.othersParkedLocked(e); {
			g.waitParkedLocked(&poll)
		}
		e.s.collectGarbageLocked()
		g.collecting.Store(false)
		e.parked.Store(false)
		g.forEachActive(func(other *GCExecution) bool {
			atomic.StoreUint32(&other.pause, 0)
			return true
		})
		g.cond.Broadcast()
		return
	}
}

const (
	// gcParkPollMin and gcParkPollMax bound how long a collector waiting for executions to park sleeps before
	// it looks again without having been woken.
	gcParkPollMin = 10 * time.Microsecond
	gcParkPollMax = time.Millisecond
)

// waitParkedLocked waits for an execution to park, or for *poll to pass, which it then doubles up to
// gcParkPollMax. An execution parking at a safepoint wakes the collector, but one entering Go does not (see
// the handshake above), so a collector that only waited to be woken could wait for as long as a host function
// runs. g.mu must be held.
func (g *gcController) waitParkedLocked(poll *time.Duration) {
	t := time.AfterFunc(*poll, func() {
		g.mu.Lock()
		g.cond.Broadcast()
		g.mu.Unlock()
	})
	g.cond.Wait()
	t.Stop()
	*poll = min(2**poll, gcParkPollMax)
}

// othersParkedLocked reports whether every call in flight but self is standing still. A call that starts after
// this has looked at its execution saw the collection and parks at its first parking point, and one that ends
// will not touch its stack again; see the handshake above.
func (g *gcController) othersParkedLocked(self *GCExecution) bool {
	parked := true
	g.forEachActive(func(e *GCExecution) bool {
		parked = e == self || e.parked.Load()
		return parked
	})
	return parked
}

// EnterGo marks this execution stable for the duration of a Go call made from wasm -- a host function, or
// anything else that can block -- so a collection is never left waiting on a stack that has stopped moving
// anyway. LeaveGo resumes.
//
// These are a pair of nil-checked methods rather than one call returning a closure because a host call is a
// hot path: with the GC proposal off the whole thing has to fold down to a branch.
func (e *GCExecution) EnterGo() {
	if e == nil {
		return
	}
	e.enterGo()
}

// enterGo is EnterGo's body, split out so EnterGo itself stays under the inliner's budget. Every host call
// runs EnterGo, and for a guest without the GC proposal e is nil -- that case has to stay a compare and a
// branch at the call site, not a call. It does not wake a collector already waiting; see the handshake above.
func (e *GCExecution) enterGo() {
	e.parked.Store(true)
}

// LeaveGo resumes an execution that EnterGo parked.
func (e *GCExecution) LeaveGo() {
	if e == nil {
		return
	}
	e.leaveGo()
}

// leaveGo is LeaveGo's body; see enterGo for why it is split.
func (e *GCExecution) leaveGo() {
	e.parked.Store(false)
	// Do not resume into a collection in progress: that would be a stack moving under the scan. The pause
	// flag is left alone -- if a collection was asked for while this call was in Go, its next parking point
	// is where that belongs.
	if e.s.gc.collecting.Load() {
		e.waitOut()
	}
}

// waitOut stands this execution still for the rest of a collection already under way. It is the slow half the
// fast paths here share: whichever one saw gc.collecting has to wait, because the collector may already be
// scanning -- or waiting for -- this execution.
func (e *GCExecution) waitOut() {
	g := &e.s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	e.parked.Store(true)
	g.cond.Broadcast()
	for g.collecting.Load() {
		g.cond.Wait()
	}
	e.parked.Store(false)
}

// NewGCExecution is Store.NewGCExecution, reachable from the engines through a module instance.
func (m *ModuleInstance) NewGCExecution() *GCExecution { return m.s.NewGCExecution() }

// GCLiveObjects is how many objects the store's heap holds. It exists for tests, which have no other way to
// see a collection happen: nothing about reclamation is observable through the public API.
func (m *ModuleInstance) GCLiveObjects() int { return m.s.GC.Live() }

// RequestGC asks every execution on this store to park at its next safepoint, because the heap has grown past
// its threshold. It is called from allocation, which cannot collect on the spot.
func (s *Store) RequestGC() {
	g := &s.gc
	// The threshold stays crossed until a collection actually happens, so every allocation after the one
	// that crossed it lands here too; answer those without taking anything. The execution that asks is
	// always one the walk below can see -- it registered before it could allocate -- but it may return
	// before it reaches a parking point, leaving the request to calls that started after the walk. So a
	// request made again marks whoever is in flight now, the execution allocating included.
	if g.collecting.Load() {
		return
	}
	if g.wanted.Load() {
		g.forEachActive(func(e *GCExecution) bool {
			if atomic.LoadUint32(&e.pause) == 0 {
				atomic.StoreUint32(&e.pause, 1)
			}
			return true
		})
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	if g.wanted.Load() || g.collecting.Load() {
		return
	}
	g.wanted.Store(true)
	g.forEachActive(func(e *GCExecution) bool {
		atomic.StoreUint32(&e.pause, 1)
		return true
	})
	// Nobody is rung. The execution that asked notices its own flag at its next parking point, and that is where
	// the collection starts and rings the rest.
}

// collectGarbageLocked marks every object reachable from the roots and frees the rest. Store.gc.mu is held and
// every execution but the caller is parked, so no wasm stack can move while this runs.
func (s *Store) collectGarbageLocked() {
	h := &s.GC
	h.mu.Lock()
	defer h.mu.Unlock()

	// Every execution that could be reading a slot is parked, and each of them reads gc.collecting -- or
	// takes gc.mu -- before it runs another instruction, so the plain writes below are ordered before
	// anything sees them.
	slots := h.table()[:h.used]
	for i := range slots {
		slots[i].marked = false
	}

	// pending is the mark stack: an object is pushed when first marked and popped to scan its fields, so a
	// deep or cyclic object graph costs heap rather than Go stack.
	var pending []*GCObject
	mark := func(ref uint64) {
		slot, ok := h.slotOf(ref)
		if !ok || slot.marked {
			return
		}
		slot.marked = true
		pending = append(pending, slot.obj)
	}

	complete := true
	s.gc.forEachActive(func(e *GCExecution) bool {
		for _, w := range e.buf {
			mark(w)
		}
		if !e.roots.ScanGCRoots(mark) {
			complete = false
		}
		return true
	})
	if !complete {
		// Something live may be unmarked, so nothing can be freed. Try again after as many allocations as a
		// collection that freed nothing would have waited for.
		h.allocs = 0
		h.nextAt = h.used - len(h.free) + gcInitialThreshold
		return
	}
	s.scanModuleRootsLocked(mark)
	s.gc.escaped = slices.DeleteFunc(s.gc.escaped, func(p weak.Pointer[Exception]) bool {
		exn := p.Value()
		if exn == nil {
			return true
		}
		for _, w := range exn.Values {
			mark(w)
		}
		return false
	})

	for len(pending) > 0 {
		o := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		// A field that is not a reference cannot name a live slot except by coincidence, and retaining
		// something dead is the price of not tracking which fields are which.
		for _, w := range o.Fields {
			mark(w)
		}
	}

	for i := range slots {
		slot := &slots[i]
		if slot.obj == nil || slot.marked {
			continue
		}
		slot.obj = nil
		slot.gen++
		h.free = append(h.free, uint32(i))
	}

	h.allocs = 0
	// Collect again once the heap has roughly doubled, so a program with a large live set does not spend
	// all its time marking.
	live := h.used - len(h.free)
	h.nextAt = live + gcInitialThreshold
}

// scanModuleRootsLocked visits every reference held outside a wasm stack: the globals and tables of every
// module instance on the store, and of every closed one still alive.
func (s *Store) scanModuleRootsLocked(mark func(uint64)) {
	s.mux.RLock()
	defer s.mux.RUnlock()
	for m := s.moduleList; m != nil; m = m.next {
		m.scanRoots(mark)
	}
	for _, p := range s.closedRoots {
		if m := p.Value(); m != nil {
			m.scanRoots(mark)
		}
	}
}

// holdsReferences reports whether m has a table or a reference-typed global.
func (m *ModuleInstance) holdsReferences() bool {
	if len(m.Tables) > 0 {
		return true
	}
	for _, g := range m.Globals {
		if g != nil && g.Type.ValType.IsRef() {
			return true
		}
	}
	return false
}

// scanRoots visits the references in m's globals and tables.
func (m *ModuleInstance) scanRoots(mark func(uint64)) {
	for _, g := range m.Globals {
		if g == nil || !g.Type.ValType.IsRef() {
			continue
		}
		// Value(), not Val: the native engine keeps a module's globals in its own opaque context, so
		// the GlobalInstance field is not where the live value is.
		lo, _ := g.Value()
		mark(lo)
	}
	for _, t := range m.Tables {
		if t == nil {
			continue
		}
		for _, r := range t.References {
			mark(uint64(r))
		}
	}
}
