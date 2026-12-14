package binary

import (
	"fmt"

	"github.com/samyfodil/wazy/internal/u32"
)

// This file implements the component's full TYPE index space, as distinct
// from Types (which only holds type-section deftypes -- see the Types field
// doc). Per the component-model binary format, indices in the "type" sort
// are assigned, in declaration order, to every type-index-producing
// definition across every section: type-section deftypes (section 7),
// type-sort aliases (section 6, sort == 0x03), and imports whose externdesc
// names a type (section 10, ExternType == 0x03). Canon TypeIdx and
// export/instance type references index this full space, not Types alone.
//
// A component export whose sort is type (section 11, ExternType 0x03) also
// introduces a new type index -- an alias of whatever it exports -- per the
// spec ("export introduces an alias"). It is tracked as a TypeSpaceExport
// contributor, resolving through to the exported sortidx's type index; a WIT
// component that re-exports its named types (rec-t, var-t, ...) interleaves
// these exports with type-section deftypes, shifting every later type index,
// so omitting them misresolves the first func type declared after one.
//
// TypeSpace is built incrementally by decodeComponent as it walks sections in
// file order (see the case 6/7/10 branches), so it is correct even when
// sections of different ids interleave or repeat.

// TypeSpaceEntryKind distinguishes what produced a component type-index-space
// entry.
type TypeSpaceEntryKind byte

const (
	// TypeSpaceDef marks an entry produced by a type-section (id 7) deftype.
	TypeSpaceDef TypeSpaceEntryKind = iota
	// TypeSpaceAlias marks an entry produced by a type-sort alias (id 6,
	// Sort == 0x03).
	TypeSpaceAlias
	// TypeSpaceImport marks an entry produced by an import whose externdesc
	// names a type (id 10, ExternType == 0x03).
	TypeSpaceImport
	// TypeSpaceExport marks an entry produced by an export whose sort is type
	// (id 11, ExternType == 0x03) -- "export introduces an alias" of the
	// exported type.
	TypeSpaceExport
)

// TypeSpaceEntry is one entry in the component's full type index space.
// Exactly one of Def, Alias, Import is meaningful, selected by Kind.
type TypeSpaceEntry struct {
	Kind TypeSpaceEntryKind

	// Def is the index into Types, valid when Kind == TypeSpaceDef.
	Def uint32

	// Alias is the index into Aliases, valid when Kind == TypeSpaceAlias.
	Alias uint32

	// Import is the index into Imports, valid when Kind == TypeSpaceImport.
	Import uint32

	// Export is the index into Exports, valid when Kind == TypeSpaceExport.
	Export uint32
}

// maxTypeAliasDepth bounds alias-chain following in ResolveType so a
// malformed or cyclic alias chain fails loud instead of looping forever.
const maxTypeAliasDepth = 32

// extraTypeBase marks the start of a private, decode-independent index range
// backed by Component.extraTypes rather than TypeSpace/Types -- see that
// field's doc for why (globalizing a type discovered inside an imported
// instance's declared instancetype, for `use iface.{T}`, without disturbing
// any real file-declared type index). Comfortably above any realistic
// component's real type count: a LEB128 vec count large enough to reach it
// would need gigabytes of encoding just for the count's own declarations.
const extraTypeBase = 1 << 30

// checkFileTypeIndex rejects a type index READ FROM A COMPONENT BINARY that
// lands in extraTypes' private escape range. No real component reaches it --
// declaring 2^30 type-space entries would take gigabytes -- so such an index
// is always malformed. Unchecked it is worse than malformed: resolveTypeDepth
// routes anything >= extraTypeBase to extraTypes before it ever bounds-checks
// TypeSpace, so a forged index would silently resolve to an unrelated type
// this Component interned internally. Every path that turns file bytes into a
// type index goes through here or through validateFileTypeIndices.
func checkFileTypeIndex(idx uint32, what string) error {
	if idx >= extraTypeBase {
		return fmt.Errorf("%s: type index %d is in the range reserved for internal use (>= %d)", what, idx, extraTypeBase)
	}
	return nil
}

// validateFileTypeIndices rejects an escape-range index in any of the
// top-level type-index fields decodeComponent fills. Nested valtypes are
// covered at their single read site (readValTypeRef); these are the indices
// read by their own leb128 calls, which resolveTypeDepth reaches directly.
//
// The description of where an index is costs an allocation, and this runs on
// every decode, so it is made only for an index that is refused.
func (c *Component) validateFileTypeIndices() error {
	for i, im := range c.Imports {
		// ExternType 0x03 names a type, 0x05 an instancetype -- both resolve
		// through resolveTypeDepth.
		if (im.ExternType == 0x03 || im.ExternType == 0x05) && im.ExternIndex >= extraTypeBase {
			return checkFileTypeIndex(im.ExternIndex, fmt.Sprintf("import %d (%q)", i, im.Name))
		}
		if im.TypeEqBound && im.TypeEqIndex >= extraTypeBase {
			return checkFileTypeIndex(im.TypeEqIndex, fmt.Sprintf("import %d (%q) eq bound", i, im.Name))
		}
	}
	for i, ex := range c.Exports {
		if ex.ExternType == 0x03 && ex.ExternIndex >= extraTypeBase {
			return checkFileTypeIndex(ex.ExternIndex, fmt.Sprintf("export %d (%q)", i, ex.Name))
		}
	}
	for i, al := range c.Aliases {
		if al.Sort == 0x03 && al.TargetKind == 0x02 && al.OuterIndex >= extraTypeBase {
			return checkFileTypeIndex(al.OuterIndex, fmt.Sprintf("alias %d (outer)", i))
		}
	}
	for i, inst := range c.Instances {
		for _, ie := range inst.Exports {
			if ie.Sort == 0x03 && ie.SortIdx >= extraTypeBase {
				return checkFileTypeIndex(ie.SortIdx, fmt.Sprintf("instance %d export %q", i, ie.Name))
			}
		}
	}
	for i, cn := range c.Canons {
		if cn.TypeIdx >= extraTypeBase {
			return checkFileTypeIndex(cn.TypeIdx, fmt.Sprintf("canon %d", i))
		}
	}
	return nil
}

// internExtraType appends d to c.extraTypes and returns its escape-range
// index (see extraTypeBase).
func (c *Component) internExtraType(d TypeDesc) uint32 {
	c.extraTypes = append(c.extraTypes, d)
	return extraTypeBase + uint32(len(c.extraTypes)-1)
}

// ResolveType resolves a component type index -- which may name a
// type-section deftype directly, or (transitively) a type-sort alias -- to
// its underlying TypeDesc, walking the component's full TypeSpace rather
// than indexing Types directly (which only covers type-section entries and
// misresolves the moment any alias or type import precedes a deftype).
//
// It follows alias chains where this decoder has enough structure to do so:
// an "export" alias (TargetKind 0x00) naming a type-sort entry inline-exported
// by one of this component's own instances (Instances, section 5, Kind
// 0x01), and an "outer" alias (TargetKind 0x02) -- both the self-referential
// form (OuterCount 0, another index in this same TypeSpace) and a genuine
// de Bruijn reference into an ENCLOSING component's type index space, which
// walks Component.Outer OuterCount times. Anything else this decoder
// cannot follow structurally -- most notably a type exported from an
// *imported* instance (the common real-guest shape, e.g. `alias export
// $streams "output-stream" (type $ot)`; this package does not decode nested
// type declarations inside an imported instance type) -- fails loud with an error
// naming the index and the reason, rather than returning a zero value or
// panicking. That is the correct outcome for such an index: as documented
// on OwnDesc/BorrowDesc, own/borrow handle types only ever use their
// ResourceType index as an opaque tag (never dereferenced through a
// resolver), so a real guest built this way still instantiates and runs --
// see internal/component/instance's package doc.
//
// For a Component that was not produced by Decode (TypeSpace left empty --
// the common shape for hand-built binary.Component values in tests), idx is
// resolved directly against Types instead, matching this method's behavior
// before TypeSpace existed.
func (c *Component) ResolveType(idx uint32) (TypeDesc, error) {
	// The hot path: abi.Resolver funnels here (instance's typeResolver), so
	// every nested TypeRef of every lifted/lowered value is one call. For a
	// decoded Component precomputeImportedAliases has already interned
	// everything internable, so this is a pure read and takes no lock --
	// typesFrozen is written once during Decode, before the Component is
	// reachable from any other goroutine.
	// Fast path, hoisted so it makes no call at all and this method stays
	// within Go's inlining budget: a frozen component (every decoded one --
	// see typesFrozen) resolving a plain type-section deftype, which is what
	// the overwhelming majority of indices are. resolveTypeDepth would reach
	// the identical Types[Def] load; getting there just costs a call, and at
	// one call per nested TypeRef of every lifted and lowered value that is
	// most of what a resolution costs.
	// Compared as uint32, not via int(idx): on a 32-bit build int(idx) is
	// negative for an index above 2^31 -- including every escape-range one --
	// which would pass a signed bounds check and then panic on the index.
	if c.typesFrozen && idx < uint32(len(c.TypeSpace)) {
		if e := c.TypeSpace[idx]; e.Kind == TypeSpaceDef && e.Def < uint32(len(c.Types)) {
			return c.Types[e.Def].Descriptor, nil
		}
	}
	return c.resolveTypeSlow(idx)
}

// resolveTypeSlow is everything ResolveType's fast path does not handle: an
// alias or import to follow, an escape-range index, a hand-built Component
// with no TypeSpace, an out-of-range index -- and the unfrozen case, which
// still interns and so must hold the lock for the whole walk (resolveTypeDepth
// and everything below it assume it is held and must not retake it).
func (c *Component) resolveTypeSlow(idx uint32) (TypeDesc, error) {
	if c.typesFrozen {
		return c.resolveTypeDepth(idx, 0)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resolveTypeDepth(idx, 0)
}

// precomputeImportedAliases resolves every type-sort export alias once, at the
// end of Decode, so ResolveType never has to intern (and so never has to lock)
// afterwards. Reports whether all of them resolved: one that did not leaves
// the Component unfrozen, so the lazy, locked path still handles it.
//
// Only Sort 0x03 / TargetKind 0x00 aliases -- the export form. An "outer"
// alias (0x02) is left to precomputeOuterAliases: Component.Outer is not wired
// up until after this Component's own decode returns, so resolving one here
// would fail for a reason that will not be true later.
func (c *Component) precomputeImportedAliases() bool {
	complete := true
	for idx, entry := range c.TypeSpace {
		if entry.Kind != TypeSpaceAlias || u32.OutOfRange(entry.Alias, len(c.Aliases)) {
			continue
		}
		if al := c.Aliases[entry.Alias]; al.Sort != 0x03 || al.TargetKind != 0x00 {
			continue
		}
		if _, err := c.resolveTypeDepth(uint32(idx), 0); err != nil {
			complete = false
		}
	}
	return complete
}

// precomputeOuterAliases resolves every type-sort alias of an enclosing
// component's type, which interns, as precomputeImportedAliases does for
// export aliases. Reports whether all of them resolved.
func (c *Component) precomputeOuterAliases() bool {
	complete := true
	for idx, entry := range c.TypeSpace {
		if entry.Kind != TypeSpaceAlias || u32.OutOfRange(entry.Alias, len(c.Aliases)) {
			continue
		}
		if al := c.Aliases[entry.Alias]; al.Sort != 0x03 || al.TargetKind != 0x02 || al.OuterCount == 0 {
			continue
		}
		if _, err := c.resolveTypeDepth(uint32(idx), 0); err != nil {
			complete = false
		}
	}
	return complete
}

// ResourceDefIndex maps a resource type index to the canonical index where the
// resource is DEFINED (or the root import it names), following the same
// TypeSpace links ResolveType does: export-introduces-alias, self "outer" type
// alias, and an `eq`-bounded type import. A resource is commonly named by
// several indices in one component -- the deftype that defines it AND the export
// alias created when it is exported -- while canon resource.new/drop/rep use the
// deftype and own<R>/borrow<R> in a lifted signature use the export alias.
// Reducing every alias of one resource to this single index gives a stable
// per-component identity. Returns idx unchanged for anything it cannot resolve
// further (a plain import, an opaque alias, or a hand-built Component with no
// TypeSpace) -- which is the right stable tag for those.
func (c *Component) ResourceDefIndex(idx uint32) uint32 {
	return c.resourceDefIndexDepth(idx, 0)
}

func (c *Component) resourceDefIndexDepth(idx uint32, depth int) uint32 {
	if depth > maxTypeAliasDepth || u32.OutOfRange(idx, len(c.TypeSpace)) {
		return idx
	}
	switch entry := c.TypeSpace[idx]; entry.Kind {
	case TypeSpaceExport:
		if !u32.OutOfRange(entry.Export, len(c.Exports)) {
			return c.resourceDefIndexDepth(c.Exports[entry.Export].ExternIndex, depth+1)
		}
	case TypeSpaceImport:
		if !u32.OutOfRange(entry.Import, len(c.Imports)) {
			if im := c.Imports[entry.Import]; im.TypeEqBound {
				return c.resourceDefIndexDepth(im.TypeEqIndex, depth+1)
			}
		}
	case TypeSpaceAlias:
		if !u32.OutOfRange(entry.Alias, len(c.Aliases)) {
			// A self "outer" type alias (OuterCount 0) names another index in
			// this same TypeSpace -- follow it, as resolveTypeDepth does.
			if al := c.Aliases[entry.Alias]; al.Sort == 0x03 && al.TargetKind == 0x02 && al.OuterCount == 0 {
				return c.resourceDefIndexDepth(al.OuterIndex, depth+1)
			}
		}
	}
	return idx
}

func (c *Component) resolveTypeDepth(idx uint32, depth int) (TypeDesc, error) {
	if depth > maxTypeAliasDepth {
		return nil, fmt.Errorf("type index %d: alias chain exceeds depth %d (cycle?)", idx, maxTypeAliasDepth)
	}

	if idx >= extraTypeBase {
		i := idx - extraTypeBase
		if u32.OutOfRange(i, len(c.extraTypes)) {
			return nil, fmt.Errorf("type index %d: out of range of the %d-entry extra type table", idx, len(c.extraTypes))
		}
		if c.extraTypes[i] == nil {
			// A slot reserved by globalizeLocalRef whose recursion then
			// failed. Nothing hands that index out, so this is unreachable
			// today -- but returning it as a nil TypeDesc with a nil error is
			// precisely the shape that produced "unknown type descriptor:
			// <nil>", so refuse rather than propagate it.
			return nil, fmt.Errorf("type index %d: extra type table entry was reserved but never filled", idx)
		}
		return c.extraTypes[i], nil
	}

	if len(c.TypeSpace) == 0 {
		// No TypeSpace: either a component with no type-index-producing
		// definitions at all, or (far more commonly in this codebase's
		// tests) a hand-built Component that never went through Decode.
		// Preserve pre-TypeSpace behavior: index Types directly.
		if u32.OutOfRange(idx, len(c.Types)) {
			return nil, fmt.Errorf("type index %d out of range of %d types", idx, len(c.Types))
		}
		return c.Types[idx].Descriptor, nil
	}

	if u32.OutOfRange(idx, len(c.TypeSpace)) {
		return nil, fmt.Errorf("type index %d out of range of the %d-entry component type index space", idx, len(c.TypeSpace))
	}

	entry := c.TypeSpace[idx]
	switch entry.Kind {
	case TypeSpaceDef:
		if u32.OutOfRange(entry.Def, len(c.Types)) {
			return nil, fmt.Errorf("type index %d: internal error: deftype index %d out of range of %d types", idx, entry.Def, len(c.Types))
		}
		return c.Types[entry.Def].Descriptor, nil

	case TypeSpaceImport:
		name := "?"
		if !u32.OutOfRange(entry.Import, len(c.Imports)) {
			im := c.Imports[entry.Import]
			name = im.Name
			// A type import with an `eq N` bound is declared equal to the
			// component type N (wit-component/cargo-component re-import a
			// world's exported types this way), so resolve through to it rather
			// than treating it as opaque.
			if im.TypeEqBound {
				return c.resolveTypeDepth(im.TypeEqIndex, depth+1)
			}
		}
		return nil, fmt.Errorf("type index %d names an imported type (import %q); its structural definition is not decoded by this milestone", idx, name)

	case TypeSpaceAlias:
		if u32.OutOfRange(entry.Alias, len(c.Aliases)) {
			return nil, fmt.Errorf("type index %d: internal error: alias index %d out of range of %d aliases", idx, entry.Alias, len(c.Aliases))
		}
		return c.resolveAlias(c.Aliases[entry.Alias], idx, depth)

	case TypeSpaceExport:
		// An "export introduces an alias" entry: it aliases the type named by
		// the export's sortidx, which is itself an index into this same
		// TypeSpace. Resolve through to it.
		if u32.OutOfRange(entry.Export, len(c.Exports)) {
			return nil, fmt.Errorf("type index %d: internal error: export index %d out of range of %d exports", idx, entry.Export, len(c.Exports))
		}
		return c.resolveTypeDepth(c.Exports[entry.Export].ExternIndex, depth+1)

	default:
		return nil, fmt.Errorf("type index %d: unknown type-space entry kind %d", idx, entry.Kind)
	}
}

// resolveAlias follows one type-sort AliasDef's target to an underlying
// TypeDesc where this decoder has enough structure to do so. idx and depth
// are the original index and current alias-chain depth, threaded through
// purely for error messages and the cycle guard.
// importedInstanceType is the instance type of the imported instance at
// component instance index instIdx, its index resolved with resolve.
func (c *Component) importedInstanceType(instIdx uint32, resolve func(uint32) (TypeDesc, error)) (InstanceDesc, bool) {
	if !u32.OutOfRange(instIdx, len(c.ComponentInstanceSpace)) {
		if e := c.ComponentInstanceSpace[instIdx]; e.Kind == ComponentInstanceFromImport && !u32.OutOfRange(e.Import, len(c.Imports)) {
			if im := c.Imports[e.Import]; im.ExternType == 0x05 {
				if td, err := resolve(im.ExternIndex); err == nil {
					inst, ok := td.(InstanceDesc)
					return inst, ok
				}
			}
		}
	}
	return InstanceDesc{}, false
}

// ImportedResourceName is the resource that name, a type export of the
// imported instance at component instance index instIdx, denotes: the
// export that introduced it, followed through `eq` exports. A WIT alias
// such as wasi:http's `type trailers = fields` is exported as `eq` of
// fields, and names the same resource. Any other name is returned as is.
func (c *Component) ImportedResourceName(instIdx uint32, name string) string {
	inst, ok := c.importedInstanceType(instIdx, c.ResolveType)
	if !ok {
		return name
	}
	return inst.ResourceName(name)
}

// ResourceName is name, a type export of d, followed through `eq` exports to
// the export that introduced the type: see Component.ImportedResourceName.
func (d InstanceDesc) ResourceName(name string) string {
	if _, eq := d.Exports[name]; !eq {
		return name
	}
	// Each declaration that adds a local type index, and the index it adds.
	at, n := -1, 0
	for i := range d.Decls {
		if adds, export := typeSlot(&d.Decls[i]); adds {
			if export && d.Decls[i].Name == name {
				at = n
			}
			n++
		}
	}
	for range n {
		decl := d.typeDecl(at)
		if decl == nil {
			return name
		}
		if !decl.Desc.Eq {
			return decl.Name
		}
		at = int(decl.Desc.Index)
	}
	return name
}

// typeSlot reports whether decl adds a local type index, and whether it does
// as an export or import.
func typeSlot(decl *TypeDecl) (adds, export bool) {
	switch {
	case decl.Kind == TypeDeclType, decl.Kind == TypeDeclAlias && decl.Alias.Sort == 0x03:
		return true, false
	case (decl.Kind == TypeDeclExport || decl.Kind == TypeDeclImport) && decl.Desc.Sort == 0x03:
		return true, true
	}
	return false, false
}

// typeDecl is the export or import declaration that adds local type index
// at, or nil if another kind of declaration adds it or none does.
func (d InstanceDesc) typeDecl(at int) *TypeDecl {
	n := 0
	for i := range d.Decls {
		adds, export := typeSlot(&d.Decls[i])
		if !adds {
			continue
		}
		if n == at {
			if export {
				return &d.Decls[i]
			}
			return nil
		}
		n++
	}
	return nil
}

// unresolvedAliasError is resolveAlias's refusal of an export alias it
// cannot follow. Its message is made only when asked for: every decode meets
// one for each alias of an abstract resource (precomputeImportedAliases), and
// asks it nothing.
type unresolvedAliasError struct {
	idx, inst uint32
	name      string
}

func (e *unresolvedAliasError) Error() string {
	return fmt.Sprintf("type index %d: alias exports %q from instance %d, which this decoder cannot resolve structurally (an imported instance whose export type this decoder could not resolve -- e.g. an abstract resource, or a further alias -- or a locally-instantiated instance whose nested type declarations are not decoded)", e.idx, e.name, e.inst)
}

func (c *Component) resolveAlias(al AliasDef, idx uint32, depth int) (TypeDesc, error) {
	switch al.TargetKind {
	case 0x00: // export
		// This component's own inline-export instances (Instances, section
		// 5, Kind == 0x01): its Exports list directly names a sortidx, so a
		// type-sort export within it is just another index into this same
		// TypeSpace. al.InstanceIdx here is treated as a raw index into
		// Instances (section-5-only), not the full component instance index
		// space (see componentinstancespace.go) -- kept as-is (rather than
		// routed through ComponentInstanceSpace like the import branch
		// below) so a hand-built Component with no ComponentInstanceSpace
		// still resolves this the way it always has.
		if !u32.OutOfRange(al.InstanceIdx, len(c.Instances)) {
			inst := c.Instances[al.InstanceIdx]
			if inst.Kind == 0x01 {
				for _, ie := range inst.Exports {
					if ie.Name == al.Name && ie.Sort == 0x03 {
						return c.resolveTypeDepth(ie.SortIdx, depth+1)
					}
				}
			}
		}
		// Otherwise, al.InstanceIdx may instead be a component instance-sort
		// index (ComponentInstanceSpace) naming an IMPORTED instance -- the
		// common real-guest shape for `use iface.{T}`. Unlike a locally
		// inline-exported instance, an import's exports aren't visible via
		// Instances at all; its declared instancetype's own Exports (built
		// structurally by readInstancetypeDesc -- see InstanceDesc.Exports'
		// doc) answers this directly instead.
		if td, ok := c.aliasCache[idx]; ok {
			// Already resolved once. Returning the cached descriptor instead
			// of globalizing afresh is what keeps extraTypes bounded and makes
			// a type equal to itself across resolutions -- see aliasCache's doc.
			return td, nil
		}
		resolve := func(i uint32) (TypeDesc, error) { return c.resolveTypeDepth(i, depth+1) }
		if instDesc, ok := c.importedInstanceType(al.InstanceIdx, resolve); ok {
			if exp, ok := instDesc.Exports[al.Name]; ok {
				// exp is a TypeRef into instDesc.Types (this instancetype's
				// own local type-sort index space, not this Component's) --
				// globalize it before returning, so any TypeRef nested
				// inside the result is resolvable through c's ordinary
				// Resolver like any other (see InstanceDesc's doc and
				// globalizeLocalRef). A failed globalize leaves the slots it
				// reserved behind, so roll extraTypes back to the mark:
				// nothing handed out an index past it, and a precompute
				// attempt that fails must not grow the table it exists to
				// keep bounded.
				mark := len(c.extraTypes)
				// A slot the instance type aliases out of a type index space around it
				// (`alias outer 1 N`, how wit-component encodes `use iface.{T}`) is that
				// space's type N: this component's own for count 1.
				memo := make(map[uint32]uint32, len(instDesc.Outer))
				var gerr error
				for local, o := range instDesc.Outer {
					if memo[local], gerr = c.enclosingTypeIndex(o.Count-1, o.Index, depth); gerr != nil {
						break
					}
				}
				var global TypeRef
				if gerr == nil {
					global, gerr = c.globalizeLocalRef(localTypes(instDesc.Types), exp, memo)
				}
				if gerr != nil {
					c.extraTypes = c.extraTypes[:mark]
					return nil, fmt.Errorf("type index %d: alias exports %q from instance %d: %w", idx, al.Name, al.InstanceIdx, gerr)
				}
				var resolved TypeDesc
				if global.Primitive != "" {
					resolved = PrimitiveDesc{Prim: global.Primitive}
				} else {
					var err error
					if resolved, err = c.resolveTypeDepth(*global.TypeIndex, depth+1); err != nil {
						return nil, err
					}
				}
				if c.aliasCache == nil {
					c.aliasCache = make(map[uint32]TypeDesc, 4)
				}
				c.aliasCache[idx] = resolved
				return resolved, nil
			}
		}
		return nil, &unresolvedAliasError{idx: idx, inst: al.InstanceIdx, name: al.Name}

	case 0x02: // outer
		// The de Bruijn count is the number of enclosing components to skip:
		// 0 is this same component (Explainer.md permits it), 1 the component
		// this one is nested in, and so on. Walk Component.Outer that many
		// times and resolve OuterIndex in the component we land on -- which
		// is a plain index in ITS type index space, not this one's.
		//
		// A nested component built by wit-component routinely does this to
		// re-export a type its parent defines (fused.22.wast's `$c1` aliases
		// all six of the root's flags types), so failing here made those
		// components uninstantiable.
		if al.OuterCount == 0 {
			return c.resolveTypeDepth(al.OuterIndex, depth+1)
		}
		if td, ok := c.aliasCache[idx]; ok {
			return td, nil
		}
		outer, err := c.enclosing(al.OuterCount)
		if err != nil {
			return nil, fmt.Errorf("type index %d: %w", idx, err)
		}
		// A different Component means a different mu; take it rather than
		// interning into it unguarded. Outer chains run strictly outward,
		// so nesting these cannot cycle.
		outer.mu.Lock()
		defer outer.mu.Unlock()
		td, err := c.importType(outer, al.OuterIndex, depth)
		if err != nil {
			return nil, fmt.Errorf("type index %d: outer alias (count=%d) of type %d: %w", idx, al.OuterCount, al.OuterIndex, err)
		}
		if c.aliasCache == nil {
			c.aliasCache = make(map[uint32]TypeDesc, 4)
		}
		c.aliasCache[idx] = td
		return td, nil

	default:
		// TargetKind 0x01 (core export) cannot legally carry a type-sort
		// alias (core exports are func/table/memory/global/tag, never
		// type), but decodeAliasSection does not itself reject the
		// combination, so fail loud here rather than mis-index.
		return nil, fmt.Errorf("type index %d: alias target kind %#x cannot resolve to a type", idx, al.TargetKind)
	}
}

// enclosing returns the component count levels out from c.
func (c *Component) enclosing(count uint32) (*Component, error) {
	outer := c
	for i := uint32(0); i < count; i++ {
		if outer.Outer == nil {
			return nil, fmt.Errorf("outer alias (count=%d) targets %d enclosing component(s), but only %d are known (this component was decoded standalone, or is hand-built)", count, count, i)
		}
		outer = outer.Outer
	}
	return outer, nil
}

// enclosingTypeIndex is this component's index for type idx of the component
// count levels out: idx itself for count 0, an escape-range index otherwise.
func (c *Component) enclosingTypeIndex(count, idx uint32, depth int) (uint32, error) {
	if count == 0 {
		return idx, nil
	}
	outer, err := c.enclosing(count)
	if err != nil {
		return 0, err
	}
	outer.mu.Lock()
	defer outer.mu.Unlock()
	ref, err := c.globalizeLocalRef(enclosingTypes(outer, depth), TypeRef{TypeIndex: &idx}, map[uint32]uint32{})
	if err != nil {
		return 0, err
	}
	return *ref.TypeIndex, nil
}

// importType resolves type idx of outer, an enclosing component, with
// every index nested in it rewritten into this component's: an index of
// outer's names whatever type this component has at that index.
func (c *Component) importType(outer *Component, idx uint32, depth int) (TypeDesc, error) {
	src := enclosingTypes(outer, depth)
	td, err := src(idx)
	if err != nil {
		return nil, err
	}
	switch td.(type) {
	case ResourceDesc, InstanceDesc, ComponentDesc:
		// A resource is identified by its index, not resolved through it; an
		// instance or component type's Outer entries count from where it is
		// declared, so it is read in outer's space wherever it is used.
		return td, nil
	}
	mark := len(c.extraTypes)
	td, err = c.globalizeLocalTypeDesc(src, td, map[uint32]uint32{})
	if err != nil {
		c.extraTypes = c.extraTypes[:mark]
		return nil, err
	}
	return td, nil
}

// typeSource looks a type up in the type index space a TypeRef being
// globalized indexes.
type typeSource func(idx uint32) (TypeDesc, error)

// localTypes is the type index space an imported instance type declares.
func localTypes(types []TypeDesc) typeSource {
	return func(i uint32) (TypeDesc, error) {
		if u32.OutOfRange(i, len(types)) || types[i] == nil {
			return nil, fmt.Errorf("local type index %d is out of range, or was not resolved structurally by this decoder (an abstract resource export, or a type-sort alias)", i)
		}
		return types[i], nil
	}
}

// enclosingTypes is the type index space of outer, an enclosing component.
// Its caller holds outer.mu.
func enclosingTypes(outer *Component, depth int) typeSource {
	return func(i uint32) (TypeDesc, error) { return outer.resolveTypeDepth(i, depth+1) }
}

// globalizeLocalRef rewrites one TypeRef found inside an imported instance's
// local type graph (src -- an InstanceDesc's own Types, per its doc)
// so it resolves through c's ordinary Resolver: unchanged if it's a
// primitive, or remapped to a fresh Component.extraTypes index (recursively
// globalizing, and interning, the local type it names) if it names a local
// index. memo caches localIdx -> already-assigned extraTypes index, both to
// avoid re-interning a local type reachable more than once and to break a
// genuine cycle (e.g. a locally-declared resource referencing its own
// handle) by returning the placeholder reserved for an in-progress index
// instead of recursing forever.
func (c *Component) globalizeLocalRef(src typeSource, ref TypeRef, memo map[uint32]uint32) (TypeRef, error) {
	if ref.Primitive != "" || ref.TypeIndex == nil {
		return ref, nil
	}
	localIdx := *ref.TypeIndex
	if g, ok := memo[localIdx]; ok {
		return TypeRef{TypeIndex: &g}, nil
	}
	local, err := src(localIdx)
	if err != nil {
		return TypeRef{}, err
	}
	// Reserve (and memoize) the escape slot before recursing, so a
	// self-referential local type terminates instead of looping forever.
	global := c.internExtraType(nil)
	memo[localIdx] = global
	rewritten, err := c.globalizeLocalTypeDesc(src, local, memo)
	if err != nil {
		return TypeRef{}, err
	}
	c.extraTypes[global-extraTypeBase] = rewritten
	return TypeRef{TypeIndex: &global}, nil
}

// globalizeLocalTypeDesc rewrites every TypeRef nested directly inside d (a
// TypeDesc from an imported instance's local type declarations) via
// globalizeLocalRef, returning an equivalent TypeDesc whose own TypeRefs are
// all either primitives or Component.extraTypes indices -- safe to embed in a
// TypeDesc handed to an ordinary caller of this Component's Resolver.
func (c *Component) globalizeLocalTypeDesc(src typeSource, d TypeDesc, memo map[uint32]uint32) (TypeDesc, error) {
	switch t := d.(type) {
	case PrimitiveDesc, FlagsDesc, EnumDesc:
		return d, nil

	case ListDesc:
		elem, err := c.globalizeLocalRef(src, t.Element, memo)
		if err != nil {
			return nil, err
		}
		return ListDesc{Element: elem}, nil

	case FixedListDesc:
		elem, err := c.globalizeLocalRef(src, t.Element, memo)
		if err != nil {
			return nil, err
		}
		return FixedListDesc{Element: elem, Length: t.Length}, nil

	case MapDesc:
		key, err := c.globalizeLocalRef(src, t.Key, memo)
		if err != nil {
			return nil, err
		}
		val, err := c.globalizeLocalRef(src, t.Value, memo)
		if err != nil {
			return nil, err
		}
		return MapDesc{Key: key, Value: val}, nil

	case RecordDesc:
		fields := make([]RecordField, len(t.Fields))
		for i, f := range t.Fields {
			ft, err := c.globalizeLocalRef(src, f.Type, memo)
			if err != nil {
				return nil, err
			}
			fields[i] = RecordField{Name: f.Name, Type: ft}
		}
		return RecordDesc{Fields: fields}, nil

	case TupleDesc:
		elems := make([]TypeRef, len(t.Elements))
		for i, e := range t.Elements {
			er, err := c.globalizeLocalRef(src, e, memo)
			if err != nil {
				return nil, err
			}
			elems[i] = er
		}
		return TupleDesc{Elements: elems}, nil

	case VariantDesc:
		cases := make([]VariantCase, len(t.Cases))
		for i, cs := range t.Cases {
			nc := VariantCase{Name: cs.Name}
			if cs.Type != nil {
				ct, err := c.globalizeLocalRef(src, *cs.Type, memo)
				if err != nil {
					return nil, err
				}
				nc.Type = &ct
			}
			cases[i] = nc
		}
		return VariantDesc{Cases: cases}, nil

	case OptionDesc:
		elem, err := c.globalizeLocalRef(src, t.Element, memo)
		if err != nil {
			return nil, err
		}
		return OptionDesc{Element: elem}, nil

	case ResultDesc:
		nr := ResultDesc{}
		if t.Ok != nil {
			ok, err := c.globalizeLocalRef(src, *t.Ok, memo)
			if err != nil {
				return nil, err
			}
			nr.Ok = &ok
		}
		if t.Err != nil {
			er, err := c.globalizeLocalRef(src, *t.Err, memo)
			if err != nil {
				return nil, err
			}
			nr.Err = &er
		}
		return nr, nil

	case StreamDesc:
		ns := StreamDesc{}
		if t.Element != nil {
			el, err := c.globalizeLocalRef(src, *t.Element, memo)
			if err != nil {
				return nil, err
			}
			ns.Element = &el
		}
		return ns, nil

	case FutureDesc:
		nf := FutureDesc{}
		if t.Element != nil {
			el, err := c.globalizeLocalRef(src, *t.Element, memo)
			if err != nil {
				return nil, err
			}
			nf.Element = &el
		}
		return nf, nil

	case FuncDesc:
		nf := FuncDesc{Params: make([]FuncParam, len(t.Params)), Async: t.Async}
		for i, p := range t.Params {
			pt, err := c.globalizeLocalRef(src, p.Type, memo)
			if err != nil {
				return nil, err
			}
			nf.Params[i] = FuncParam{Name: p.Name, Type: pt}
		}
		if t.Results.Unnamed != nil {
			r, err := c.globalizeLocalRef(src, *t.Results.Unnamed, memo)
			if err != nil {
				return nil, err
			}
			nf.Results.Unnamed = &r
		}
		if t.Results.Named != nil {
			nf.Results.Named = make([]FuncResult, len(t.Results.Named))
			for i, r := range t.Results.Named {
				rt, err := c.globalizeLocalRef(src, r.Type, memo)
				if err != nil {
					return nil, err
				}
				nf.Results.Named[i] = FuncResult{Name: r.Name, Type: rt}
			}
		}
		return nf, nil

	case OwnDesc, BorrowDesc:
		// ResourceType is an index, and unlike every other TypeRef here it
		// cannot be globalized into the escape range: composition reads it as
		// an index into this Component's TypeSpace, not through a Resolver --
		// canonTag feeds it to the resource canonicalizer, resourceOrigin
		// keys on it, and importedTypeIndex scans TypeSpace for it (see
		// instance/composition.go). An extraTypes index is as wrong there as
		// the instance-local one it came from. (An outer alias cannot reach
		// one: the component model forbids aliasing a type that refers to a
		// resource of another component.)
		//
		// So fail, rather than hand back a descriptor carrying an index from
		// the wrong space. That matches the abstract-resource case, which
		// already errors via the nil check in globalizeLocalRef, and keeps
		// this path loud instead of silently canonicalizing the wrong
		// resource -- the same failure mode this whole change exists to fix
		// one layer up.
		return nil, fmt.Errorf("cannot resolve a %s handle from an imported instance's type declarations: its resource index belongs to that instance's local type space, and composition reads it as a component TypeSpace index", d.Kind())

	default:
		return nil, fmt.Errorf("cannot resolve a locally-declared %s type from an imported instance's type declarations", d.Kind())
	}
}
