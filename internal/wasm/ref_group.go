package wasm

import (
	"fmt"
	"sync"
)

// A refGroup is the modules that can hold references to each other's functions. A reference crosses
// between two modules only through an import that can carry one: a table, a global or a tag, or a
// function whose type takes or returns a reference -- or through Table.SetFunction. A funcref is the bare
// address of a functionInstance the Go collector does not trace, and a frame on a wasm stack returns into
// code it cannot see either, so the group is what keeps its members alive: each reaches every other through
// it.
//
// Closing a member revokes its references (ModuleEngine.Revoke): a call through one traps from then on, so
// the only way left into its code is a frame already on some stack, or an import of one of its functions,
// which Go traces. The member stays in the group as a zombie until a reclaim finds no frame of its code on
// any stack and drops it (see reclaim.go). What it leaves is its tombstone: the functionInstances its
// references point at, which a table, a global or a host may still hold.
//
// Groups only ever merge: a reference that crossed can be copied on to anything either side reaches. They
// are guarded by refGroupMu.
type refGroup struct {
	// parent is the group this one merged into, nil for the one that holds the members.
	parent *refGroup
	// members are the open members and the zombies.
	members []*ModuleInstance
	// open counts the members that have not closed.
	open int
	// zombies counts the members that have closed and are still in members. survivors is how many a
	// reclaim last left, which paces the next one.
	zombies, survivors int
	// tombs are what dropped zombies left, kept for as long as the group: a reference to one may be
	// anywhere a member can reach.
	tombs []any
}

// refGroupMu guards every refGroup. Groups change only as modules instantiate and close.
var refGroupMu sync.Mutex

func (g *refGroup) root() *refGroup {
	for g.parent != nil {
		g = g.parent
	}
	return g
}

// carriesReferences reports whether importing imp lets references to functions cross between the two
// modules, in either direction.
func carriesReferences(module *Module, imp *Import) bool {
	switch imp.Type {
	case ExternTypeTable, ExternTypeTag:
		return true
	case ExternTypeGlobal:
		return imp.DescGlobal.ValType.IsRef()
	case ExternTypeFunc:
		ft := &module.TypeSection[imp.DescFunc]
		for _, v := range ft.Params {
			if v.IsRef() {
				return true
			}
		}
		for _, v := range ft.Results {
			if v.IsRef() {
				return true
			}
		}
	}
	return false
}

// exportsCarryReferences reports whether an importer of one of module's exports could hold a reference
// through it: a table, a tag, a reference-typed global, or a function whose type takes or returns one.
func (m *ModuleInstance) exportsCarryReferences(module *Module) bool {
	for i := range module.ExportSection {
		exp := &module.ExportSection[i]
		switch exp.Type {
		case ExternTypeTable, ExternTypeTag:
			return true
		case ExternTypeGlobal:
			if g := m.Globals[exp.Index]; g != nil && g.Type.ValType.IsRef() {
				return true
			}
		case ExternTypeFunc:
			if typeCarriesReferences(module.typeOfFunction(exp.Index)) {
				return true
			}
		}
	}
	return false
}

// typeCarriesReferences reports whether ft takes or returns a reference.
func typeCarriesReferences(ft *FunctionType) bool {
	if ft == nil {
		return false
	}
	for _, v := range ft.Params {
		if v.IsRef() {
			return true
		}
	}
	for _, v := range ft.Results {
		if v.IsRef() {
			return true
		}
	}
	return false
}

// JoinRefGroups puts a and b, and every module either can hold references with, in one group. It fails if
// either has closed.
func JoinRefGroups(a, b *ModuleInstance) error {
	refGroupMu.Lock()
	defer refGroupMu.Unlock()
	return joinRefGroupsLocked(a, b)
}

func joinRefGroupsLocked(a, b *ModuleInstance) error {
	ga, err := a.refGroupLocked()
	if err != nil {
		return err
	}
	gb, err := b.refGroupLocked()
	if err != nil {
		return err
	}
	if ga == gb {
		return nil
	}
	if len(ga.members) < len(gb.members) {
		ga, gb = gb, ga
	}
	ga.members = append(ga.members, gb.members...)
	ga.tombs = append(ga.tombs, gb.tombs...)
	ga.open += gb.open
	ga.zombies += gb.zombies
	ga.survivors += gb.survivors
	gb.members, gb.tombs, gb.open, gb.zombies, gb.survivors = nil, nil, 0, 0, 0
	gb.parent = ga
	return nil
}

// joinRefLinks joins m's group with those of the modules it imported references from.
func (m *ModuleInstance) joinRefLinks() error {
	refGroupMu.Lock()
	defer refGroupMu.Unlock()
	for _, o := range m.refLinks {
		if err := joinRefGroupsLocked(m, o); err != nil {
			return err
		}
	}
	m.refLinks = nil
	return nil
}

// refGroupLocked returns the group m is in, starting one of its own if it is in none. It fails if m has
// closed: a closed module's memories may be gone already. refGroupMu must be held.
func (m *ModuleInstance) refGroupLocked() (*refGroup, error) {
	if m.Closed.Load() != 0 {
		return nil, fmt.Errorf("module %q is closed", m.ModuleName)
	}
	if m.refGroup != nil {
		return m.refGroup.root(), nil
	}
	if err := m.holdForGroup(); err != nil {
		m.releaseGroupHolds()
		return nil, err
	}
	g := &refGroup{members: []*ModuleInstance{m}, open: 1}
	m.refGroup = g
	return g, nil
}

// holdForGroup registers m, for its group, as a holder of every memory its code runs against, the way an
// importer of a memory is one, so that none is released while m's code can still run: until m leaves the
// group, which is after it closed and no frame of its code is left, or the whole group has closed.
func (m *ModuleInstance) holdForGroup() error {
	for _, mems := range [2][]*MemoryInstance{m.Memories, m.heldMemories} {
		for _, mem := range mems {
			if mem == nil {
				continue
			}
			mem.Mux.Lock()
			released := mem.released.Load()
			if !released {
				mem.importers++
			}
			mem.Mux.Unlock()
			if released {
				return fmt.Errorf("module %q was closed concurrently", m.ModuleName)
			}
			m.groupHeld = append(m.groupHeld, mem)
		}
	}
	return nil
}

// releaseGroupHolds drops m's group holds on its memories, releasing any whose owner has closed and that
// nothing else holds.
func (m *ModuleInstance) releaseGroupHolds() {
	for _, mem := range m.groupHeld {
		mem.Mux.Lock()
		if mem.importers > 0 {
			mem.importers--
		}
		last := mem.lastHolderGoneLocked()
		mem.Mux.Unlock()
		if last {
			mem.releaseAfterLastHolder()
		}
	}
	m.groupHeld = nil
}

// leaveRefGroup is m's close, its references revoked, or its failed instantiation, as its group sees it. A
// closed member stays as a zombie for a reclaim to drop; one that failed to instantiate stays for good, since
// its references were not revoked. The last member out releases every member's holds.
func (m *ModuleInstance) leaveRefGroup(revoked bool) {
	refGroupMu.Lock()
	if m.refGroup == nil || m.leftRefGroup {
		refGroupMu.Unlock()
		return
	}
	m.leftRefGroup = true
	m.revoked = revoked
	g := m.refGroup.root()
	g.open--
	var members []*ModuleInstance
	reclaim := false
	if g.open == 0 {
		members = g.members
	} else if m.revoked {
		g.zombies++
		reclaim = g.zombies >= max(reclaimMinZombies, 2*g.survivors)
	}
	refGroupMu.Unlock()
	for _, o := range members {
		o.releaseGroupHolds()
	}
	if reclaim {
		m.s.requestReclaim(g)
	}
}
