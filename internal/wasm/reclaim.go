package wasm

import (
	"sync"
	"sync/atomic"
	"weak"
)

// A reclaim drops the zombies of ref groups (see refGroup) that no frame on any wasm stack is running. It is
// what keeps a long-lived module, whose host installs short-lived modules' functions in its table and closes
// them again, from keeping every one of them alive.
//
// # Why only frames
//
// A zombie's references were revoked when it closed: each one calls a trampoline that traps, and a reference
// it hands out later is revoked from the start. Its code can still be entered three ways: through an import of
// one of its functions, by a host holding one of its functions, and by returning into a frame of it that is
// already on a stack. Go traces the first two, so dropping the group's edge to the zombie leaves them working.
// That leaves frames, which nothing traces: a reclaim stops every registered call, looks for the address of
// each zombie's code on their stacks, and drops the zombies it did not find. Frames of a closed module only
// ever go away -- a new one needs a call, and no reference can make one -- so a zombie found on no stack
// stays that way.
//
// # Which calls are registered
//
// A call registers with the store's collector (see gc_collect.go) when its module is Tracked: it imports or
// exports something that carries references, or imports a function from a module that is. An untracked
// module's tables and globals can hold references only to its own functions, and its code reaches other
// modules only through function imports, which Go traces. So an untracked call that runs a zombie's code got
// there through an edge that keeps the zombie, its memories and its context alive, and is not a frame a
// reclaim has to find.

// reclaimMinZombies is how many zombies a group gathers before the first reclaim. After that a group is
// reclaimed when its zombies have doubled since the last one left, so the scans cost amortized O(1) per close.
const reclaimMinZombies = 64

// CodeRoots is what an execution offers a reclaim: the code its frames, its saved registers and its pending
// returns may still run. It is called only while the execution is parked.
type CodeRoots interface {
	// ScanCodeRoots calls visit with the code owner (see ModuleEngine.CodeOwner) of every word that is the
	// address of code. It must not visit words a host function may be writing.
	ScanCodeRoots(visit func(owner any))
}

// CodeRootsHandle is a set of code roots that lives apart from an execution: a snapshot's copy of a stack. The
// store holds it weakly, so the roots go when whatever holds the handle does.
type CodeRootsHandle struct {
	Scan func(visit func(owner any))
}

// reclaimer is a store's reclaim state.
type reclaimer struct {
	// mu is held for writing while zombies are dropped and for reading by anything in Go that turns a
	// reference into a module: a dropped zombie's context outlives it, but not the module it names.
	mu sync.RWMutex
	// running is set while the reclaim goroutine runs; wanted is set when a group asked for a reclaim.
	running, wanted atomic.Bool
	// groups are the groups that asked, guarded by refGroupMu.
	groups map[*refGroup]struct{}
	// handlesMu guards handles.
	handlesMu sync.Mutex
	handles   []weak.Pointer[CodeRootsHandle]
}

// TrackCodeRoots adds h to the code roots every reclaim on m's store scans, for as long as h is reachable.
func (m *ModuleInstance) TrackCodeRoots(h *CodeRootsHandle) {
	r := &m.s.reclaim
	r.handlesMu.Lock()
	r.handles = appendLive(r.handles, weak.Make(h))
	r.handlesMu.Unlock()
}

// ExcludeCollections runs f while no collection or reclaim scans m's store: for an execution in Go that
// changes what its stack descriptors point at, which a scan reads.
func (m *ModuleInstance) ExcludeCollections(f func()) {
	g := &m.s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	for g.collecting.Load() {
		g.cond.Wait()
	}
	f()
}

// requestReclaim asks for a reclaim of g on a goroutine of its own: the closer may hold locks a reclaim takes,
// or be a call a reclaim waits for.
func (s *Store) requestReclaim(g *refGroup) {
	r := &s.reclaim
	refGroupMu.Lock()
	if r.groups == nil {
		r.groups = map[*refGroup]struct{}{}
	}
	r.groups[g] = struct{}{}
	refGroupMu.Unlock()
	r.wanted.Store(true)
	if r.running.CompareAndSwap(false, true) {
		go s.reclaimLoop()
	}
}

func (s *Store) reclaimLoop() {
	r := &s.reclaim
	for {
		for r.wanted.Swap(false) {
			s.reclaimOnce()
		}
		r.running.Store(false)
		// A request made after the last Swap and before the Store above found running set and left it to
		// this goroutine.
		if !r.wanted.Load() || !r.running.CompareAndSwap(false, true) {
			return
		}
	}
}

// reclaimOnce drops every zombie of the groups that asked that no registered call is running.
func (s *Store) reclaimOnce() {
	r := &s.reclaim
	refGroupMu.Lock()
	var candidates []*ModuleInstance
	for g := range r.groups {
		g = g.root()
		if g.open == 0 {
			continue // the last member out released them all
		}
		for _, m := range g.members {
			if m.revoked && m.Engine.CodeOwner() != nil {
				candidates = append(candidates, m)
			}
		}
	}
	clear(r.groups)
	refGroupMu.Unlock()
	if len(candidates) == 0 {
		return
	}

	owners := make(map[any]struct{}, len(candidates))
	for _, m := range candidates {
		owners[m.Engine.CodeOwner()] = struct{}{}
	}
	pinned := make(map[any]struct{})
	visit := func(owner any) {
		if _, ok := owners[owner]; ok {
			pinned[owner] = struct{}{}
		}
	}
	if !s.scanCodeRoots(visit) {
		return // some call cannot be scanned: keep everything
	}

	dropped := make(map[*ModuleInstance]struct{})
	for _, m := range candidates {
		if _, ok := pinned[m.Engine.CodeOwner()]; !ok {
			dropped[m] = struct{}{}
		}
	}
	if len(dropped) == 0 {
		s.noteSurvivors(candidates)
		return
	}

	var released []*ModuleInstance
	r.mu.Lock()
	refGroupMu.Lock()
	seen := make(map[*refGroup]struct{})
	for _, m := range candidates {
		g := m.refGroup.root()
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		if g.open == 0 {
			continue
		}
		kept := g.members[:0]
		for _, o := range g.members {
			if _, ok := dropped[o]; ok {
				g.tombs = append(g.tombs, o.Engine.Bury())
				g.zombies--
				released = append(released, o)
				continue
			}
			kept = append(kept, o)
		}
		clear(g.members[len(kept):])
		g.members = kept
		g.survivors = g.zombies
	}
	refGroupMu.Unlock()
	r.mu.Unlock()
	for _, m := range released {
		m.releaseGroupHolds()
	}
}

// noteSurvivors records, for pacing, that a reclaim of these candidates' groups dropped nothing.
func (s *Store) noteSurvivors(candidates []*ModuleInstance) {
	refGroupMu.Lock()
	defer refGroupMu.Unlock()
	for _, m := range candidates {
		g := m.refGroup.root()
		g.survivors = g.zombies
	}
}

// scanCodeRoots stops every registered call on the store and visits the code they and the tracked handles
// may still run. It reports false if some call offers no code roots.
func (s *Store) scanCodeRoots(visit func(owner any)) bool {
	g := &s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	for g.collecting.Load() {
		g.cond.Wait()
	}
	g.collecting.Store(true)
	g.forEachActive(func(e *GCExecution) bool {
		atomic.StoreUint32(&e.pause, 1)
		e.roots.RequestPark()
		return true
	})
	for poll := gcParkPollMin; !g.othersParkedLocked(nil); {
		g.waitParkedLocked(&poll)
	}

	complete := true
	g.forEachActive(func(e *GCExecution) bool {
		cr, ok := e.roots.(CodeRoots)
		if ok {
			cr.ScanCodeRoots(visit)
		}
		complete = ok
		return ok
	})
	if complete {
		r := &s.reclaim
		r.handlesMu.Lock()
		for _, p := range r.handles {
			if h := p.Value(); h != nil {
				h.Scan(visit)
			}
		}
		r.handlesMu.Unlock()
	}

	g.collecting.Store(false)
	// A collection asked for meanwhile still wants every call to stop at its next parking point.
	if !g.wanted.Load() {
		g.forEachActive(func(e *GCExecution) bool {
			atomic.StoreUint32(&e.pause, 0)
			return true
		})
	}
	g.cond.Broadcast()
	return complete
}
