package wasm

import (
	"testing"
	"time"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

// reclaimEngine is a module engine whose code is owner's, and which records being buried.
type reclaimEngine struct {
	mockModuleEngine
	owner  any
	buried bool
}

func (e *reclaimEngine) CodeOwner() any { return e.owner }

func (e *reclaimEngine) Bury() any {
	e.buried = true
	return e.owner
}

// codeRoots is a parked call whose frames run the code of owners.
type codeRoots struct {
	stackRoots
	owners []any
	// during runs while a reclaim scans, with the call parked.
	during func()
}

func (r *codeRoots) ScanCodeRoots(visit func(owner any)) {
	if r.during != nil {
		r.during()
	}
	for _, o := range r.owners {
		visit(o)
	}
}

// reclaimFixture is a store with one group of an open member and the zombies of owners, each its own
// compiled code, and a reclaim asked for it.
type reclaimFixture struct {
	s       *Store
	g       *refGroup
	zombies []*ModuleInstance
}

func newReclaimFixture(owners ...string) *reclaimFixture {
	s := NewStore(api.CoreFeaturesV2, nil)
	open := &ModuleInstance{s: s, Engine: &reclaimEngine{owner: "open"}}
	g := &refGroup{members: []*ModuleInstance{open}, open: 1}
	open.refGroup = g
	f := &reclaimFixture{s: s, g: g}
	for _, o := range owners {
		z := &ModuleInstance{s: s, Engine: &reclaimEngine{owner: o}, refGroup: g, revoked: true, leftRefGroup: true}
		g.members = append(g.members, z)
		g.zombies++
		f.zombies = append(f.zombies, z)
	}
	s.reclaim.groups = map[*refGroup]struct{}{g: {}}
	return f
}

// park registers a call that runs roots and stands still, as one in a host function does.
func (f *reclaimFixture) park(t *testing.T, roots GCRoots) {
	e := registerGC(&ModuleInstance{s: f.s}, roots, nil)
	e.EnterGo()
	t.Cleanup(func() {
		e.LeaveGo()
		e.Unregister()
	})
}

func (f *reclaimFixture) buried(i int) bool { return f.zombies[i].Engine.(*reclaimEngine).buried }

func TestReclaimOnceDropsOnlyUnpinnedZombies(t *testing.T) {
	f := newReclaimFixture("a", "b")
	f.park(t, &codeRoots{owners: []any{"b"}})

	f.s.reclaimOnce()
	require.True(t, f.buried(0))
	require.False(t, f.buried(1), "a frame runs b's code")
	require.Equal(t, 2, len(f.g.members))
	require.Equal(t, 1, f.g.zombies)
	require.Equal(t, 1, f.g.survivors)
	require.Equal(t, []any{"a"}, f.g.tombs)
	require.Equal(t, 0, len(f.s.reclaim.groups), "the request was served")
}

func TestReclaimOnceAllPinnedPacesTheNext(t *testing.T) {
	f := newReclaimFixture("a", "b")
	f.park(t, &codeRoots{owners: []any{"a", "b", "unrelated"}})

	f.s.reclaimOnce()
	require.False(t, f.buried(0))
	require.False(t, f.buried(1))
	require.Equal(t, 2, f.g.survivors, "the next reclaim waits for twice as many zombies")
}

func TestReclaimOnceKeepsAllWhenACallCannotBeScanned(t *testing.T) {
	f := newReclaimFixture("a")
	f.park(t, &stackRoots{}) // offers no code roots

	f.s.reclaimOnce()
	require.False(t, f.buried(0))
	require.Equal(t, 0, f.g.survivors)
}

func TestReclaimOnceSkipsAGroupThatClosed(t *testing.T) {
	f := newReclaimFixture("a")
	f.g.open = 0 // the last member out released them all

	f.s.reclaimOnce()
	require.False(t, f.buried(0))
}

func TestReclaimOnceSkipsAGroupThatClosedDuringTheScan(t *testing.T) {
	f := newReclaimFixture("a")
	f.park(t, &codeRoots{during: func() {
		refGroupMu.Lock()
		f.g.open = 0
		refGroupMu.Unlock()
	}})

	f.s.reclaimOnce()
	require.False(t, f.buried(0), "the members were released with the group")
	require.Equal(t, 2, len(f.g.members))
}

// TestReclaimWaitsOutACollection covers the two that stop the world besides a collection: neither may start
// while one is under way.
func TestReclaimWaitsOutACollection(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(f *reclaimFixture)
	}{
		{"scan", func(f *reclaimFixture) { f.s.reclaimOnce() }},
		{"exclude", func(f *reclaimFixture) { (&ModuleInstance{s: f.s}).ExcludeCollections(func() {}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReclaimFixture("a")
			g := &f.s.gc
			g.mu.Lock()
			g.init()
			g.collecting.Store(true)
			g.mu.Unlock()

			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.run(f)
			}()
			select {
			case <-done:
				t.Fatal("ran during a collection")
			case <-time.After(20 * time.Millisecond):
			}
			g.mu.Lock()
			g.collecting.Store(false)
			g.cond.Broadcast()
			g.mu.Unlock()
			<-done
		})
	}
}
