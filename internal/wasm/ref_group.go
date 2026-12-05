package wasm

import (
	"fmt"
	"sync"
)

// A refGroup is the modules that can hold references to each other's functions. A reference crosses
// between two modules only through an import that can carry one: a table, a global or a tag, or a
// function whose type takes or returns a reference. Once it has, the module the reference names can be
// called for as long as the one holding it lives, which can be after the first has closed. So a group
// releases its members' memories only once every member has closed, and each member reaches every
// other through it, so that none is collected while another can still call it: a module's code stays mapped
// for as long as the module is reachable.
//
// Groups only ever merge: a reference that crossed can be copied on to anything either side reaches. They
// are guarded by refGroupMu.
type refGroup struct {
	// parent is the group this one merged into, nil for the one that holds the members.
	parent  *refGroup
	members []*ModuleInstance
	// open counts the members that have not closed.
	open int
	// held are the memories the members' code runs against, each held once for the group: see hold.
	held []*MemoryInstance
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
	ga.held = append(ga.held, gb.held...)
	ga.open += gb.open
	gb.members, gb.held, gb.open = nil, nil, 0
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
	g := &refGroup{members: []*ModuleInstance{m}, open: 1}
	if err := g.hold(m); err != nil {
		g.release()
		return nil, err
	}
	m.refGroup = g
	return g, nil
}

// hold registers g as a holder of every memory m's code runs against, the way an importer of a memory is
// one, so that none is released while a member can still be called.
func (g *refGroup) hold(m *ModuleInstance) error {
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
			g.held = append(g.held, mem)
		}
	}
	return nil
}

// release drops g's holds on its memories, releasing any whose owner has closed and that nothing else holds.
func (g *refGroup) release() {
	for _, mem := range g.held {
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
	g.held = nil
}

// leaveRefGroup is m's close, or its failed instantiation, as its group sees it: the last member out
// releases what the group holds.
func (m *ModuleInstance) leaveRefGroup() {
	refGroupMu.Lock()
	if m.refGroup == nil {
		refGroupMu.Unlock()
		return
	}
	g := m.refGroup.root()
	g.open--
	last := g.open == 0
	refGroupMu.Unlock()
	if last {
		g.release()
	}
}
