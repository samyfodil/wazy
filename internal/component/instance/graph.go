package instance

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/component/abi"
	"github.com/samyfodil/wazy/internal/component/binary"
	"github.com/samyfodil/wazy/internal/expctxkeys"
	"github.com/samyfodil/wazy/internal/u32"
	"github.com/samyfodil/wazy/internal/wasm"
)

// graphEmptyImportKey is the stable resolver key the graph rewrites a guest's
// empty import module name to (the decoder rejects an empty name outright). It
// is per-COMPONENT-constant, not per-instantiation: the ImportResolver maps it
// to this instance's anon target, so the rewritten bytes stay identical across
// instantiations and keep hitting the compile cache. It is never registered as
// a global module name (the anon target is anonymous), so it cannot collide.
const graphEmptyImportKey = "wazy:component/empty-import"

// This file implements the general multi-core-module instantiation graph
// engine: a component with more than one embedded core module (binary.Decode
// gives this away as len(comp.CoreModules) > 1 -- see needsGraphPath in
// instance.go), wired together by a chain of core:instance definitions
// (section 2) -- some instantiating a real embedded core module with named
// arguments resolved from earlier core instances, others just regrouping
// already-defined core items (funcs, a memory, a table) under new names for
// a later instantiate-arg to consume.
//
// # Algorithm
//
// 1. Build the component func index space (compFuncAliases + liftCanonIdxs)
//    the standard construction -- this is unaffected by the
//    core-level generalization below (see its doc for why aliases always
//    precede lifts structurally).
// 2. Build the core memory and core table index spaces by filtering
//    comp.Aliases by CoreSort, in the slice's own (already section-order-
//    preserving) order -- no canon ever produces a memory or table, so no
//    interleaving concern there (see corefuncspace.go's doc).
// 3. Require comp.CoreFuncSpace (populated by Decode -- see
//    corefuncspace.go) for the core FUNC index space, since that space can
//    genuinely interleave alias- and canon-produced entries in a real
//    multi-module graph, which only CoreFuncSpace's declaration-order
//    tracking can resolve correctly.
// 4. Determine whether any core:instance is referenced, via a "with"
//    instantiate-arg, under the empty-string name -- wit-component's wasip2
//    CLI adapter does this for the shared indirect-call-table wiring (see
//    importrewrite.go's doc) -- and if so, pick a synthesized replacement
//    name for it, since wazy's module registry treats "" as anonymous (not
//    resolvable by another module's by-name import).
// 5. Pre-compile every embedded core module (via Runtime.CompileModule, with
//    the empty-name rewrite already applied) to discover the core-level
//    (i32/i64/f32/f64) signature every real import clause declares, keyed by
//    (module name, field name). This is the only source of truth this
//    package has for a lowered import's core-level type when no caller-
//    supplied WithImport is registered (see resolveInlineExportFuncItem):
//    the WIT-level type isn't decoded (see the package doc on instance.go),
//    but the real core module that will eventually import the lowered
//    func's re-export already commits to an exact core-level type, and that
//    binary is right here.
// 6. Walk comp.CoreInstances in order, exactly mirroring the binary's own
//    core instance index space, with each nested component instance
//    (comp.Instances) instantiated between the core instances defined before
//    and after it -- definitions are instantiated in binary order:
//      - Kind 0x00 (instantiate): instantiate the named embedded core
//        module for real via Runtime.InstantiateWithConfig, registered under
//        its own collision-free identity key (coreInstanceKey) plus, as a
//        fallback, the wazy name its "with" args reference it by. Its own
//        two-level imports resolve first against THIS instantiation's own
//        "with" args (a `with` name is a binding local to one instantiate,
//        per Binary.md -- the same name routinely designates different
//        source instances elsewhere in the component), then through the
//        graph-wide fallback map.
//      - Kind 0x01 (inline exports): build a "passthrough shim" -- a tiny
//        hand-encoded real core wasm module (see shim.go) that imports each
//        entry from wherever it really originates and re-exports it under
//        the group's target name. A func entry is either an alias of an
//        already-instantiated module's own export (resolved via
//        ExportedFunction(...).Definition() for its exact signature) or a
//        canon that produces a brand-new core func (canon lower, or one of
//        the three resource canons): the latter gets a fresh, uniquely
//        named single-func Go host module built first (see
//        resolveInlineExportFuncItem), and the shim imports *that*. A table,
//        memory or global entry is always a pure alias -- no canon ever
//        produces one -- resolved the same way, giving the shim's re-export
//        the exact same underlying TableInstance/MemoryInstance/
//        GlobalInstance identity as its source (see shim.go's doc for why
//        this matters and how a real, import-then-export core module
//        achieves it for free). Every alias source is named by
//        coreInstanceKey, never by a consumer-declared name.
// 7. Bind the component's own exports (func or instance-typed, the latter
//    for a WIT world that exports an interface -- see host_import.go's
//    bindInstanceExport, whose core-agnostic logic this package reuses
//    unchanged where possible) via a coreFuncTarget closure that resolves an
//    absolute core func index through comp.CoreFuncSpace, exactly as step 6
//    resolved each inline-export entry.
//
// The trivial single-module, no-import path (instantiateComponent in
// instance.go) is handled separately; every other component -- host-import or
// multi-core -- is instantiated here (see Instantiate's routing).

// refuseImportedFuncReexport refuses a component exporting a func the
// embedder supplies, which wazy cannot bind: an export runs a lift, and a host
// func is not one. It is refused up front -- as Wasmtime refuses it, in
// Wasmtime's words -- rather than for an unsupplied import first. A func a
// parent passes in from a component it instantiated is that component's lift,
// and re-exporting it is fine (delegatedExport).
func refuseImportedFuncReexport(comp *binary.Component, cfg *config) error {
	for _, ex := range comp.Exports {
		idx := ex.ExternIndex
		for ex.ExternType == 0x01 && !u32.OutOfRange(idx, len(comp.ComponentFuncSpace)) {
			e := comp.ComponentFuncSpace[idx]
			if e.Kind == binary.ComponentFuncFromImport {
				if _, ok := delegatedExport(cfg, mkImportKey(comp.Imports[e.Import].Name, "")); ok {
					break
				}
				return fmt.Errorf("component/instance: component export `%s` is a reexport of an imported function which is not implemented", ex.Name)
			}
			if e.Kind != binary.ComponentFuncFromExport {
				break
			}
			idx = comp.Exports[e.Export].ExternIndex
		}
	}
	return nil
}

// coreFuncSig is a core-level (i32/i64/f32/f64) function signature,
// discovered from a real embedded core module's own import declaration --
// see discoverNeededFuncTypes.
type coreFuncSig struct {
	params  []api.ValueType
	results []api.ValueType
}

// instantiateGraph is the general multi-core-module instantiation graph
// engine -- see this file's package doc for the algorithm.
func instantiateGraph(ctx context.Context, r wazy.Runtime, comp *binary.Component, componentBytes []byte, cfg *config) (*Instance, error) {
	if cfg.scope.comp != comp { // the root: the embedder's components are all it is given
		cfg.scope = scope{comp: comp, supplied: cfg.scope.supplied}
	}
	if err := refuseImportedFuncReexport(comp, cfg); err != nil {
		return nil, err
	}
	for _, im := range comp.Imports {
		// Type imports (extern sort 0x03) carry no runtime obligation -- they
		// are type-equality constraints (e.g. cargo-component re-imports a
		// world's `use`d types: `import "point" (type (eq N))`), resolved from
		// the component's own type space, with nothing for the host to provide.
		// The instance-index space (importInterfaceName, host_import.go) already
		// counts only 0x05 imports, so skipping these here keeps indexing intact.
		if im.ExternType == 0x03 {
			continue
		}
		// A top-level func import (0x01) -- a nested component parameterized by a
		// func, satisfied by a `(with "x" (func ...))` instantiate-arg wired into
		// cfg.imports (see instantiateNestedInstances), keyed by the import name.
		// Only allowed when actually provided; an unsatisfied func import is still
		// rejected (a top-level component importing a func wazy can't supply).
		if im.ExternType == 0x01 {
			if _, ok := cfg.imports[mkImportKey(im.Name, "")]; ok {
				continue
			}
		}
		// A component (0x04) or core module import: a DEFINITION, supplied by
		// a parent's `(with "x" (component N))` / `(with "x" (core module N))`
		// instantiate-arg -- one of this instantiation's scope args -- or, for
		// a root component import, by WithComponentImport. It carries no
		// runtime obligation of its own: the definition is code this
		// component instantiates itself, wherever its sections say.
		if im.ExternType == 0x04 || im.ExternType == ctSortCoreModule {
			if _, _, ok := cfg.scope.arg(im.Name, im.ExternType); ok {
				continue
			}
		}
		if im.ExternType == 0x04 {
			if _, ok := cfg.scope.supplied[im.Name]; ok {
				continue
			}
			return nil, fmt.Errorf("component/instance: component import %q was not supplied; supply a component for it with WithComponentImport", im.Name)
		}
		if im.ExternType != 0x05 { // instance
			// api.ExternTypeName names CORE extern kinds, which number the
			// sorts differently; ctSortDesc names the component's.
			kind := ctSortDesc(im.ExternType)
			if im.ExternType == ctSortCoreModule {
				kind = "core module"
			}
			return nil, fmt.Errorf("component/instance: import %q is a %s import (sort %#x); only instance imports are supported, and component imports supplied with WithComponentImport", im.Name, kind, im.ExternType)
		}
	}
	// A hand-built (non-decoded) Component with aliases/canons never had its
	// core func index space built, so the graph engine can't resolve a core
	// func through it -- reject those. A genuinely decoded component whose
	// CoreFuncSpace is empty is fine: it just has no core-func-producing
	// aliases/canons (e.g. a purely type-level nested component that only
	// aliases and re-exports a type), and the graph path never does a
	// CoreFuncSpace lookup for it.
	if !comp.Decoded && (len(comp.Aliases) > 0 || len(comp.Canons) > 0) {
		return nil, fmt.Errorf("component/instance: the graph engine requires a component decoded via binary.Decode (hand-built binary.Component values with aliases/canons are not supported by this path)")
	}

	resolve := typeResolver(comp)
	synthPrefix := nextSynthNamePrefix()

	// Component func index space, in definition order across sections (func
	// imports / func aliases / canon lifts / func exports) -- see
	// binary.ComponentFuncSpace. The previous ad-hoc [aliases]++[lifts]
	// reconstruction ignored func imports and export-created entries, so a
	// component whose func exports interleave with its lifts (standard
	// cargo-component/wit-bindgen output) bound every export to the wrong lift.
	var componentFunc func(idx uint32) (isLift bool, liftCanonIdx int, at aliasTarget, err error)
	componentFunc = func(idx uint32) (isLift bool, liftCanonIdx int, at aliasTarget, err error) {
		if u32.OutOfRange(idx, len(comp.ComponentFuncSpace)) {
			return false, 0, aliasTarget{}, fmt.Errorf("component func index %d out of range of the %d-entry component func index space", idx, len(comp.ComponentFuncSpace))
		}
		e := comp.ComponentFuncSpace[idx]
		switch e.Kind {
		case binary.ComponentFuncFromCanonLift:
			return true, int(e.Canon), aliasTarget{}, nil
		case binary.ComponentFuncFromAlias:
			al := comp.Aliases[e.Alias]
			if al.TargetKind != 0x00 { // only export-aliases of imported/nested instances are bindable
				return false, 0, aliasTarget{}, fmt.Errorf("component func index %d is a %#x-kind func alias; only instance-export func aliases are supported", idx, al.TargetKind)
			}
			return false, 0, aliasTarget{instIdx: al.InstanceIdx, name: al.Name}, nil
		case binary.ComponentFuncFromExport:
			// A func export aliases the func it exports; resolve through to it
			// (that func -- typically a lift -- appears earlier, so no cycle).
			return componentFunc(comp.Exports[e.Export].ExternIndex)
		default: // ComponentFuncFromImport
			return false, 0, aliasTarget{}, fmt.Errorf("component func index %d names an imported func; component-level func imports are not supported", idx)
		}
	}

	// Core memory, table, global and tag index spaces: no canon ever
	// produces any of the four, so filtering Aliases in the slice's own order
	// is already correct.
	var coreMemSpace, coreTableSpace, coreGlobalSpace, coreTagSpace []aliasTarget
	for _, al := range comp.Aliases {
		if al.Sort != 0x00 || al.TargetKind != 0x01 {
			continue
		}
		switch al.CoreSort {
		case 0x02: // memory
			coreMemSpace = append(coreMemSpace, aliasTarget{instIdx: al.InstanceIdx, name: al.Name})
		case 0x01: // table
			coreTableSpace = append(coreTableSpace, aliasTarget{instIdx: al.InstanceIdx, name: al.Name})
		case 0x03: // global
			coreGlobalSpace = append(coreGlobalSpace, aliasTarget{instIdx: al.InstanceIdx, name: al.Name})
		case 0x04: // tag
			coreTagSpace = append(coreTagSpace, aliasTarget{instIdx: al.InstanceIdx, name: al.Name})
		}
	}

	// refNames records, per core instance, the DISTINCT consumer-declared
	// "with" names other instantiations pass it under. A source instance may
	// legally appear under several names (and, just as often in real
	// wit-component/componentize-py output, several DIFFERENT source instances
	// share one name -- "env" appears ten times in a componentize-py CPython
	// component). Neither is a conflict: a `with` name is a binding local to
	// the one instantiation that declares it (Binary.md: the first import name
	// is looked up in THAT instantiation's named list of args), never a
	// component-wide module name. These names are therefore used only for the
	// neededTypes lookup below, which is genuinely keyed by the consumer-
	// declared module name because that is how a real core module spells its
	// import. Identity is carried by coreInstanceKey instead.
	refNames := make(map[uint32][]string)
	for _, ci := range comp.CoreInstances {
		if ci.Kind != 0x00 {
			continue
		}
		for _, arg := range ci.Args {
			names := refNames[arg.InstanceIdx]
			dup := false
			for _, n := range names {
				if n == arg.Name {
					dup = true
					break
				}
			}
			if !dup {
				refNames[arg.InstanceIdx] = append(names, arg.Name)
			}
		}
	}

	// wit-component's wasip2 CLI adapter groups its shared indirect-call
	// table under the empty-string "with" name -- see importrewrite.go. Find
	// it (there is at most one per component). It gets a STABLE resolver key,
	// not a per-instantiation name: the guest's empty import is rewritten to
	// this constant (the decoder rejects an empty import module name), and the
	// ImportResolver maps it to the anon instance. Stable => the rewritten
	// guest bytes are identical every instantiation, so the compile cache still
	// hits (unlike a per-instance name, which would bypass it), and nothing is
	// registered under it globally (the module is anonymous).
	emptyNameTarget := ""
	for _, names := range refNames {
		for _, n := range names {
			if n == "" {
				emptyNameTarget = graphEmptyImportKey
			}
		}
	}

	// Import-discovery + the empty-name rewrite are pure over the immutable
	// component, so cache them per component when a CompileCache is present;
	// otherwise compute once for this instantiation. Either way the main loop
	// below reuses rewrittenCore instead of re-slicing/re-rewriting.
	var neededTypes map[string]map[string]coreFuncSig
	var rewrittenCore [][]byte
	var err error
	if cfg.compileCache != nil {
		var plan *graphPlan
		plan, err = cfg.compileCache.graphPlanFor(comp, func() (*graphPlan, error) {
			nt, rw, derr := discoverNeededFuncTypes(r, comp, componentBytes, emptyNameTarget)
			if derr != nil {
				return nil, derr
			}
			return &graphPlan{neededTypes: nt, rewritten: rw}, nil
		})
		if err == nil {
			neededTypes, rewrittenCore = plan.neededTypes, plan.rewritten
		}
	} else {
		neededTypes, rewrittenCore, err = discoverNeededFuncTypes(r, comp, componentBytes, emptyNameTarget)
	}
	if err == nil {
		neededTypes, rewrittenCore, err = planScopedModules(r, comp, cfg, emptyNameTarget, neededTypes, rewrittenCore)
	}
	if err != nil {
		return nil, coreLinkError(comp, -1, err)
	}

	resources := newHandleTable()
	// in is allocated NOW (instead of built as a struct literal at the end
	// of this function, as the trivial paths still do) so the async
	// builtins (task.return, context.get/set, backpressure.inc/dec -- see
	// async_builtins.go) wired into the core-instance loop below can close
	// over a stable *Instance directly, exactly the way they close over
	// resources. Every other field is filled in below, in the same places
	// the old struct literal set them; the struct literal at the bottom of
	// this function became field assignments on this same pointer instead
	// of a fresh allocation. mayEnter/mayLeave start true -- see their doc
	// on Instance.
	// The composition root has a scheduler of its own, and its table is the
	// embedder's; a nested instance shares the root's (nesting's doc).
	sh, hostResources := &sched{}, resources
	if n := cfg.nest; n != nil {
		sh, hostResources = n.sched, n.hostResources
		// A composed sub-instance inherits the destructors for the resources
		// it imports from a sibling, keyed by the table tag its own
		// resource.drop uses.
		for tag, d := range n.importedResDtors {
			resources.registerDtor(tag, resourceDtor(d))
		}
	}
	in := &Instance{resolve: resolve, resources: resources, hostResources: hostResources, mayEnter: true, mayLeave: true, sched: sh}
	if cfg.nest == nil {
		for _, hook := range cfg.instanceHooks {
			hook(in)
		}
		in.closeHooks = cfg.closeHooks
	}
	// Host-provided resources: the embedder's Go destructor runs when the guest
	// drops an own<R> of a host resource. Run from a guest's resource.drop, it
	// is host code inside a call, which may use streams and futures as a host
	// import may.
	for tag, fn := range cfg.hostResDtors {
		resources.registerDtor(tag, func(ctx context.Context, rep uint32) error {
			if in.activeTask == nil {
				return fn(ctx, rep)
			}
			in.inHostCall++
			defer func() { in.inHostCall-- }()
			return fn(ctx, rep)
		})
	}
	// Give the table the WIT names behind the tags, so a handle error names
	// the resource the guest asked for instead of an internal number.
	resources.setResourceNames(cfg.resourceTags)
	runResourceHooks(cfg, resources)
	instMods := make(map[int]api.Module, len(comp.CoreInstances))
	var closers []api.Module
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i].Close(ctx) //nolint:errcheck // best-effort cleanup on an error path
		}
	}
	fail := func(err error) (*Instance, error) {
		// A start function may have left guest threads parked. They unwind
		// through the core modules, so they go first, as in Close.
		in.reapParkedGoroutines()
		closeAll()
		return nil, err
	}

	var coreModuleCount int
	var wasiCalls []string
	privateHostModCount := 0
	nextPrivateName := func() string {
		privateHostModCount++
		return fmt.Sprintf("%spriv%d", synthPrefix, privateHostModCount)
	}

	// coreFuncTarget resolves an absolute core func index to the module that
	// exports it and the export name to call. Defined before the main loop
	// (rather than after, where bindImportExportsGraph also needs it) so
	// resolveInlineExportItem can use the very same closure -- via
	// canonMemoryAndRealloc -- to resolve a canon lower's own "realloc"
	// CanonOpt while still inside the loop that's filling in instMods. This
	// is safe because it captures instMods by reference (a Go map, not a
	// snapshot) and the Component Model's index spaces are strictly
	// forward-declared: anything a core instance k's canon opts reference
	// must already have been instantiated by earlier iterations.
	// canonMods caches the single-func host module built for a canon-produced
	// core func resolved directly (not via an inline-export group) -- e.g. an
	// exported [constructor]t that lifts a `canon resource.new` core func.
	canonMods := map[int]api.Module{}
	var coreMemTarget func(idx int) (api.Module, error)
	var coreFuncTarget func(cfi int) (api.Module, string, error)
	var coreTableTarget func(idx int) (api.Module, string, error)
	coreFuncTarget = func(cfi int) (api.Module, string, error) {
		if cfi < 0 || cfi >= len(comp.CoreFuncSpace) {
			return nil, "", fmt.Errorf("core func index %d out of range of the %d-entry core func index space", cfi, len(comp.CoreFuncSpace))
		}
		entry := comp.CoreFuncSpace[cfi]
		switch entry.Kind {
		case binary.CoreFuncFromAlias:
			al := comp.Aliases[entry.Alias]
			mod, ok := instMods[int(al.InstanceIdx)]
			if !ok {
				return nil, "", fmt.Errorf("core func index %d targets core instance %d, which was not instantiated", cfi, al.InstanceIdx)
			}
			return mod, al.Name, nil
		case binary.CoreFuncFromCanon:
			// A canon-produced core func (resource.new/drop/rep or lower)
			// resolved directly -- build its host module once. This is the same
			// machinery resolveInlineExportItem uses for a canon consumed by a
			// core module's import, applied when the canon func is lifted/aliased
			// directly instead (an exported resource constructor).
			if mod, ok := canonMods[int(entry.Canon)]; ok {
				return mod, "f", nil
			}
			if u32.OutOfRange(entry.Canon, len(comp.Canons)) {
				return nil, "", fmt.Errorf("core func index %d: canon index %d out of range", cfi, entry.Canon)
			}
			privName := nextPrivateName()
			hostMod, name, params, results, _, err := buildCanonHostModule(ctx, r, comp, cfg, resources, in, comp.Canons[entry.Canon], neededTypes, nil, privName, privName, coreMemTarget, coreFuncTarget, coreTableTarget)
			if err != nil {
				return nil, "", fmt.Errorf("core func index %d: %w", cfi, err)
			}
			// A host module forbids ExportedFunction (it is meant to be imported
			// by core wasm, not called directly), but a boundExport calls its
			// core func that way. Wrap it in a one-func passthrough shim -- a
			// real core module importing the host func and re-exporting it -- so
			// the lift can call it. The host module registers globally by name,
			// so the shim's import resolves via ctx.
			shimBytes, err := buildPassthroughShim([]shimItem{{Sort: shimSortFunc, FromModule: privName, FromName: name, ExportName: "f", Params: params, Results: results}})
			if err != nil {
				return nil, "", fmt.Errorf("core func index %d: shim: %w", cfi, err)
			}
			shim, err := r.InstantiateWithConfig(ctx, shimBytes, wazy.NewModuleConfig().WithName("").WithStartFunctions())
			if err != nil {
				return nil, "", fmt.Errorf("core func index %d: instantiate canon shim: %w", cfi, err)
			}
			canonMods[int(entry.Canon)] = shim
			closers = append(closers, hostMod, shim)
			return shim, "f", nil
		default:
			return nil, "", fmt.Errorf("core func index %d: unknown core func space entry kind %d", cfi, entry.Kind)
		}
	}

	// coreMemTarget is coreFuncTarget's counterpart for the core MEMORY index
	// space -- used only by canonMemoryAndRealloc (via buildCanonHostModule)
	// to resolve a canon lower's own "memory" CanonOpt. Safe to define here
	// for the same forward-declaration reason as coreFuncTarget above.
	cfg.coreMem = func(idx int) (api.Module, error) { return coreMemTarget(idx) }
	coreMemTarget = func(idx int) (api.Module, error) {
		if idx < 0 || idx >= len(coreMemSpace) {
			return nil, fmt.Errorf("core memory index %d out of range of the %d-entry core memory index space", idx, len(coreMemSpace))
		}
		at := coreMemSpace[idx]
		mod, ok := instMods[int(at.instIdx)]
		if !ok {
			return nil, fmt.Errorf("core memory index %d targets core instance %d, which was not instantiated", idx, at.instIdx)
		}
		return mod, nil
	}

	// coreTableTarget is coreFuncTarget's counterpart for the core TABLE index
	// space -- used only by thread.new-indirect's bind path (§4.4/thread.go's
	// threadNewIndirectHostFunc) to resolve its `tbl:<core:tableidx>` payload
	// to the module that owns the table and the export name to look it up
	// under. Same forward-declaration safety as coreMemTarget above.
	coreTableTarget = func(idx int) (api.Module, string, error) {
		if idx < 0 || idx >= len(coreTableSpace) {
			return nil, "", fmt.Errorf("core table index %d out of range of the %d-entry core table index space", idx, len(coreTableSpace))
		}
		at := coreTableSpace[idx]
		mod, ok := instMods[int(at.instIdx)]
		if !ok {
			return nil, "", fmt.Errorf("core table index %d targets core instance %d, which was not instantiated", idx, at.instIdx)
		}
		return mod, at.name, nil
	}

	// keyToInst is this component instance's private import environment: a
	// per-instantiation map from an internal wiring name to the instance that
	// provides it. Its embedded modules and shims are instantiated
	// ANONYMOUSLY (WithName("")), so they never enter the Runtime's global
	// registry and never collide across components; all of their internal
	// imports resolve through this map via the ImportResolver instead. This is
	// wasmtime's model: a component's internal wiring lives in its own
	// instance graph, not a shared global namespace.
	//
	// Two kinds of name live here:
	//
	//   - coreInstanceKey(k), the collision-free IDENTITY of core instance k.
	//     Every instantiated core instance is registered under it, and every
	//     passthrough shim names its alias sources by it. This is the only
	//     key a shim ever uses, so a shim can never be handed the wrong
	//     source instance.
	//   - the consumer-declared "with" name (or the empty-import key, or a
	//     synthesized core%d), kept as the graph-wide FALLBACK for a core
	//     module import that its own instantiate-args do not name. Names are
	//     NOT unique across a real component (see refNames), so this map is
	//     last-writer-wins for them by construction -- which is exactly why
	//     an instantiation resolves its own args locally first (see the loop
	//     below) rather than trusting this map.
	keyToInst := map[string]api.Module{}
	// Chain to a caller-supplied ImportResolver, if any: the graph owns only
	// its own internal names, so a name it doesn't provide falls through to the
	// caller's resolver (then the global registry), never shadowing it.
	parentResolver, _ := ctx.Value(expctxkeys.ImportResolverKey{}).(api.ImportResolver)
	graphResolver := func(name string) api.Module {
		if m := keyToInst[name]; m != nil {
			return m
		}
		if parentResolver != nil {
			return parentResolver(name)
		}
		return nil
	}
	instCtx := api.WithImportResolver(ctx, graphResolver)

	// Register each of this component's OWN resource destructors on its table
	// BEFORE instantiating core modules -- a core module's `start` section runs
	// during its instantiation and may drop a resource, which must run the dtor.
	// The dtor resolver is lazy (its own module may not be up yet here). The tag
	// matches the resource canon path: cfg.resCanon in a composition, else the
	// raw definition index. This is what makes a guest's own resource.drop run
	// its dtor (previously only host-initiated DropResource did).
	instanceDtors := resolveDefinedResourceDtors(comp, coreFuncTarget)
	for defIdx, resolve := range instanceDtors {
		tag := defIdx
		if canon := cfg.resCanon(); canon != nil {
			tag = canon(defIdx)
		}
		resources.registerDtor(tag, resourceDtor(guestDtor{owner: in, resolve: resolve}))
	}

	// sched.instantiating brackets exactly the window in which THIS
	// component's core modules are instantiated -- including any core wasm
	// `start` section, which the underlying engine runs synchronously as
	// part of instantiateCoreModule below (docs/component-model-async-
	// stackful-design.md §4.3). A sync-lowered call from a start function to
	// an async lift must trap eagerly, before the callee's core code ever
	// runs; the flag lives on the shared *sched (one per composition tree)
	// so a sibling nested component's already-instantiated async export
	// sees it too. A NESTED component's own instantiateGraph call
	// (instantiateNestedInstances, below), which runs between this one's core
	// instances, sets it the same way and restores it on return:
	// instantiations across the tree run strictly sequentially, never
	// concurrently.
	prevInstantiating := sh.instantiating
	sh.instantiating = true
	defer func() { sh.instantiating = prevInstantiating }()
	// instantiateCore instantiates core instance k. Core and component
	// instances are instantiated in the order the binary defines them
	// (coreUpTo), so everything k names already exists.
	instantiateCore := func(k int) error {
		ci := comp.CoreInstances[k]
		// groupNames are the consumer-declared "with" names this instance is
		// passed under -- the module names a real core module spells its
		// imports of this group with, hence the neededTypes lookup keys. key
		// is the first of them (or a synthesized core%d when nothing
		// references this instance), used for the legacy graph-wide resolver
		// registration and for diagnostics; identity is coreInstanceKey(k).
		groupNames := groupNamesForGraph(refNames[uint32(k)], emptyNameTarget)
		key := moduleKeyForGraph(k, groupNames)

		switch ci.Kind {
		case 0x00: // instantiate a real embedded core module
			// rewrittenCore is indexed by the core module index space (see
			// discoverNeededFuncTypes), which is what ModuleIdx names --
			// NOT by comp.CoreModules position, which misses every
			// core-module outer alias.
			if u32.OutOfRange(ci.ModuleIdx, len(rewrittenCore)) {
				return fmt.Errorf("component/instance: core instance %d references core module %d, out of range of the %d-entry core module index space", k, ci.ModuleIdx, len(rewrittenCore))
			}
			// rewrittenCore[ci.ModuleIdx] already holds this module's bytes after
			// coreModuleBytes + the (stable) empty-import-name rewrite, computed
			// once in discovery above (and cached per component). Reusing it drops
			// the per-instantiation re-slice + re-rewrite. Stable bytes => the
			// compile cache still hits.
			coreBytes := rewrittenCore[ci.ModuleIdx]
			// This instantiation's OWN import environment. Per Binary.md, a
			// two-level core import is resolved by looking the first name up
			// "in the named list of core:instantiatearg" of THIS
			// instantiation -- the args are local bindings, not entries in a
			// component-wide namespace. Resolving them through the graph-wide
			// map instead is wrong whenever one name is reused for different
			// source instances (componentize-py passes ten different
			// instances as "env") or one instance is bound under several
			// names. The graph resolver stays as the fallback for a name the
			// args don't cover.
			//
			// Every arg is validated here regardless; a local resolver is
			// only built when at least one arg actually disagrees with what
			// the graph-wide map would hand back, so a component with no
			// name reuse (every fixture in this package, and every
			// single-library wit-component guest) keeps the pre-existing,
			// allocation-free path.
			argCtx := instCtx
			needLocal := false
			for _, arg := range ci.Args {
				src, ok := instMods[int(arg.InstanceIdx)]
				if !ok {
					return fmt.Errorf("component/instance: core module %d instantiate arg %q references core instance %d, which was not instantiated", ci.ModuleIdx, arg.Name, arg.InstanceIdx)
				}
				if graphResolver(argImportName(arg.Name, emptyNameTarget)) != src {
					needLocal = true
				}
			}
			if needLocal {
				args := ci.Args
				argCtx = api.WithImportResolver(ctx, func(name string) api.Module {
					for _, arg := range args {
						if argImportName(arg.Name, emptyNameTarget) == name {
							return instMods[int(arg.InstanceIdx)]
						}
					}
					return graphResolver(name)
				})
			}
			// WithName("") makes the module anonymous (not registered in the
			// global name map -- see store_module_list.go's registerModule); its
			// imports resolve through argCtx's resolver, and other modules
			// import it by its key, not a global name. WithStartFunctions()
			// clears wazy's default "run _start on instantiate": an embedded
			// core module's own _start is invoked later by another module once
			// the graph is wired (see shim.go), not eagerly here.
			// A core start function runs in a synchronous task of its own
			// (Concurrency.md, "Interaction with the start function"): it
			// may not block, but has a thread and context storage, as a
			// sync export call does (invokeEntered). wasi-sdk's WASI 0.3
			// libc keeps its stack pointer in context slot 0, and
			// wit-component's task-hook shim reads it from a start function.
			prevActive, prevBase := in.activeTask, in.syncBase
			if in.syncTaskNeeded {
				t := &task{inst: in, state: taskStarted, syncImplicit: true}
				in.activeTask, in.syncBase = t, t
			}
			mod, err := instantiateCoreModule(argCtx, r, cfg, coreBytes, wazy.NewModuleConfig().WithName("").WithStartFunctions())
			in.activeTask, in.syncBase = prevActive, prevBase
			if err != nil {
				return fmt.Errorf("component/instance: instantiate core module %d (key %q): %w", ci.ModuleIdx, key, coreLinkError(comp, k, err))
			}
			instMods[k] = mod
			keyToInst[coreInstanceKey(k)] = mod
			keyToInst[key] = mod
			closers = append(closers, mod)
			coreModuleCount++

		case 0x01: // inline exports: a passthrough shim regrouping earlier items
			items := make([]shimItem, 0, len(ci.Exports))
			// Every canon-produced func in THIS group is packed into ONE shared
			// host module (built once, below) rather than a module per canon.
			// canonItemIdx[j] is the items[] slot of the j-th collected canon def,
			// wired to the merged module's "f<j>" export after it is built.
			var canonDefs []hostFuncDef
			var canonItemIdx []int
			for _, e := range ci.Exports {
				// Intercept an in-range canon func entry: compute its host func
				// now, defer the module build so the whole group shares one module.
				if e.Sort == 0x00 && !u32.OutOfRange(e.CoreSortIdx, len(comp.CoreFuncSpace)) &&
					comp.CoreFuncSpace[e.CoreSortIdx].Kind == binary.CoreFuncFromCanon {
					centry := comp.CoreFuncSpace[e.CoreSortIdx]
					if u32.OutOfRange(centry.Canon, len(comp.Canons)) {
						return fmt.Errorf("component/instance: core instance %d: inline export %q references canon %d, out of range", k, e.Name, centry.Canon)
					}
					def, wasiCall, cerr := computeCanonHostFunc(ctx, r, comp, cfg, resources, in, comp.Canons[centry.Canon], neededTypes, groupNames, e.Name, coreMemTarget, coreFuncTarget, coreTableTarget)
					if cerr != nil {
						return fmt.Errorf("component/instance: core instance %d: inline export %q: %w", k, e.Name, cerr)
					}
					if wasiCall != "" {
						wasiCalls = append(wasiCalls, wasiCall)
					}
					canonItemIdx = append(canonItemIdx, len(items))
					// FromModule/FromName are filled once the merged module exists.
					items = append(items, shimItem{Sort: shimSortFunc, ExportName: e.Name, Params: def.params, Results: def.results})
					canonDefs = append(canonDefs, def)
					continue
				}
				// groupNames are the consumer-declared names for neededTypes
				// lookups; the shim names its alias sources by coreInstanceKey.
				item, wasiCall, privMod, err := resolveInlineExportItem(ctx, r, comp, cfg, resources, in, e, coreMemSpace, coreTableSpace, coreGlobalSpace, coreTagSpace, instMods, neededTypes, groupNames, nextPrivateName, coreFuncTarget, coreMemTarget, coreTableTarget)
				if err != nil {
					return fmt.Errorf("component/instance: core instance %d: %w", k, err)
				}
				items = append(items, item)
				if wasiCall != "" {
					wasiCalls = append(wasiCalls, wasiCall)
				}
				if privMod != nil {
					closers = append(closers, privMod)
				}
			}
			// Build the group's one shared host module for all its canon funcs,
			// then point each canon shim item at its "f<j>" export.
			cacheableShim := true
			if len(canonDefs) > 0 {
				hostMod, herr := buildMergedCanonHostModule(ctx, r, nextPrivateName(), canonDefs)
				if herr != nil {
					return fmt.Errorf("component/instance: core instance %d: %w", k, herr)
				}
				closers = append(closers, hostMod)
				// Reference the merged module by a COMPONENT-CONSTANT resolver key
				// (so the shim bytes are stable and cacheable), registering its
				// UNWRAPPED *wasm.ModuleInstance in keyToInst -- resolveImports
				// type-asserts to that (a host module is a wrapper over it). Defensive
				// fallback: on a key collision or a non-wrapper module, use the
				// per-instantiation global name and mark the shim uncacheable.
				groupKey := canonGroupKey(k)
				u, isWrapper := hostMod.(interface {
					UnwrapModuleInstance() *wasm.ModuleInstance
				})
				fromModule := groupKey
				if _, collides := keyToInst[groupKey]; isWrapper && !collides {
					keyToInst[groupKey] = u.UnwrapModuleInstance()
				} else {
					fromModule = hostMod.Name()
					cacheableShim = false
				}
				for j, idx := range canonItemIdx {
					items[idx].FromModule = fromModule
					items[idx].FromName = canonExportName(j)
				}
			}
			shimBytes, err := buildPassthroughShim(items)
			if err != nil {
				return fmt.Errorf("component/instance: core instance %d: %w", k, err)
			}
			// Anonymous like the embedded modules above; consumers import it by
			// its key via the resolver, not by a global name. Every FromModule is
			// component-constant (coreInstanceKey(<static index>) + the stable
			// canon-group key), so shimBytes are identical every instantiation --
			// route through the CompileCache (a warm cache then skips re-encoding
			// + recompiling each shim). cacheableShim is false only in the
			// defensive canon-key fallback above, where the bytes are not stable.
			mod, err := instantiateCoreModuleCacheable(instCtx, r, cfg, shimBytes, wazy.NewModuleConfig().WithName("").WithStartFunctions(), cacheableShim)
			if err != nil {
				return fmt.Errorf("component/instance: instantiate regrouping shim for core instance %d (key %q): %w", k, key, err)
			}
			instMods[k] = mod
			keyToInst[coreInstanceKey(k)] = mod
			keyToInst[key] = mod
			closers = append(closers, mod)

		default:
			return fmt.Errorf("component/instance: core instance %d has unknown kind %#x", k, ci.Kind)
		}
		return nil
	}
	coreDone := 0
	coreUpTo := func(n uint32) error {
		for ; coreDone < int(n) && coreDone < len(comp.CoreInstances); coreDone++ {
			if err := instantiateCore(coreDone); err != nil {
				return err
			}
		}
		return nil
	}

	// The nested component instances (comp.Instances, the fused-adapter /
	// nested-composition shape), each after the core instances defined before
	// it, then the core instances defined after the last of them -- all before
	// binding exports, since an outer export may alias a nested instance's.
	compInstances, subInstances, err := instantiateNestedInstances(ctx, r, comp, cfg, in, coreUpTo, componentFunc, coreFuncTarget, resolve)
	closeSubs := func() {
		for _, s := range subInstances {
			s.Close(ctx) //nolint:errcheck // best-effort cleanup on an error path
		}
	}
	if err == nil {
		err = coreUpTo(uint32(len(comp.CoreInstances)))
	}
	if err == nil {
		fnAt := func(idx uint32) api.Function {
			mod, name, err := coreFuncTarget(int(idx))
			if err != nil {
				return nil
			}
			return safeExportedFunction(mod, name)
		}
		if err = checkResourceDtors(comp, fnAt); err == nil {
			err = checkLifts(comp, cfg, resolve, fnAt)
		}
	}
	if err != nil {
		closeSubs()
		return fail(err)
	}

	exports, reexposed, err := bindImportExportsGraph(comp, cfg, componentFunc, coreFuncTarget, resolve, compInstances)
	if err != nil {
		closeSubs()
		return fail(err)
	}
	in.reexposedInstances = reexposed

	// The remaining fields are filled in on the SAME *Instance the async
	// builtins above already closed over (see in's allocation, near the top
	// of this function) -- not a fresh struct literal.
	in.exports = exports
	in.instanceExports = buildInstanceExportIndex(exports)
	in.closers = closers
	in.subInstances = subInstances
	in.resourceDtors = instanceDtors
	if n := cfg.nest; n != nil {
		in.resCanon, in.resourceOrigin = n.resCanon, n.resourceOrigin
	}
	in.comp = comp
	in.resTag = func(rt uint32) uint32 { return resourceTag(comp, cfg, rt) }
	in.coreModuleCount = coreModuleCount
	in.wasiCalls = wasiCalls
	in.hostState = cfg.hostState
	// A resource type index is guest-owned unless it aliases an imported
	// instance's export (a host-provided resource) -- see resolveArgHandles.
	in.isGuestResource = func(rt uint32) bool {
		_, _, imported := resolveImportedResourceName(comp, rt)
		return !imported
	}
	return in, nil
}

// instantiateNestedInstances recursively instantiates comp.Instances -- the
// nested-component-composition shape, where one component binary declares
// nested component *definitions*, instantiates them, and links a sibling's
// export into a later sibling's import (the fused-adapter test shape). It
// returns a map from component-instance index (imported instances first, then
// comp.Instances) to the sub-Instance, plus the sub-Instances in creation order
// for Close.
//
// The key reuse: a sibling's lifted export is exactly a host import for the
// importer, so it is wired in as a delegating hostImport and the existing
// canon-lower/buildHostWrapper path lowers calls to it unchanged. Kind 0x01
// (inline-export) instances are the pass-through-shim shape handled in
// bindInstanceExportGraph, not here.
//
// coreUpTo instantiates the outer component's core instances up to a count,
// which this calls with each instance's CoreInstancesBefore: definitions are
// instantiated in the order the binary gives them.
//
// in/componentFunc/coreFuncTarget/resolve are the OUTER component's own
// Instance and static-resolution closures -- threaded through purely
// so outerFuncArgImport can build a delegating hostImport for a `(with "x"
// (func N))` arg naming the outer's OWN local func (a plain canon lift, not
// an alias at all -- trap-on-reenter.wast's shape) exactly like it already
// does for a sibling's export.
func instantiateNestedInstances(ctx context.Context, r wazy.Runtime, comp *binary.Component, cfg *config, in *Instance, coreUpTo func(uint32) error, componentFunc func(uint32) (bool, int, aliasTarget, error), coreFuncTarget func(int) (api.Module, string, error), resolve abi.Resolver) (map[int]*Instance, []*Instance, error) {
	// This component's OWN resource destructors, resolved on first need by the
	// type-arg case below (most components pass no resource type down).
	var ownDtors map[uint32]func() api.Function
	if len(comp.Instances) == 0 {
		return nil, nil, nil
	}
	// spaceIdx[i] is the component instance index space slot comp.Instances[i]
	// occupies -- NOT numImported+i, since an instance export interleaved
	// between two instance definitions introduces an aliasing index of its own
	// and shifts every later definition (see componentInstanceSpaceIndices).
	spaceIdx := componentInstanceSpaceIndices(comp)

	// A component instance re-exported directly as an INSTANCE (the WIT-
	// exports-an-interface shim shape, comp.Exports' ExternType==0x05) of a
	// pure re-export shim is bindInstanceExportGraph's exclusive
	// responsibility -- it sees through the shim to the funcs passed in, and
	// does its own validation there (nested-component-index bounds,
	// pure-shim shape); don't preempt it here. Such an export's ExternIndex
	// IS a component-instance index, matching this func's compInstIdx.
	exportedAsInstance := make(map[int]bool)
	for _, exp := range comp.Exports {
		if exp.ExternType == 0x05 {
			exportedAsInstance[int(exp.ExternIndex)] = true
		}
	}

	// Every OTHER local "instantiate a component" entry (Kind 0x00) must
	// actually be instantiated, per spec, for its observable instantiation-
	// time side effects (a core module's `start` section) -- regardless of
	// whether anything later aliases one of its exports.
	// dont-block-start.wast's second case is exactly this shape: $D is
	// instantiated purely so its start function runs (and traps); nothing
	// ever references $D's exports (it has none). needed therefore
	// defaults to every local Kind==0x00 instance not already claimed by
	// bindInstanceExportGraph above -- which claims an exported instance
	// only when its component is a pure shim, with nothing to instantiate.
	// One with code of its own -- a component nested in this one, or one
	// supplied for a component import -- is instantiated here like any other,
	// and bindInstanceExportGraph re-exposes it whole (reexposeWholeInstance).
	needed := make(map[int]bool)
	for i, inst := range comp.Instances {
		compInstIdx := spaceIdx[i]
		if inst.Kind != 0x00 {
			continue
		}
		if exportedAsInstance[compInstIdx] {
			if def, err := resolveComponentDef(comp, cfg, inst.ComponentIdx); err == nil && validateShimComponent(def) == nil {
				continue
			}
		}
		needed[compInstIdx] = true
	}
	if len(needed) == 0 {
		return nil, nil, nil
	}
	// Pull in transitive dependencies: a needed instance's instance-args name
	// earlier (forward-declared) siblings it links, which must exist first.
	//
	// The arg's own index is NOT what to mark: an instance alias or an
	// instance export introduces an index of its own that merely DENOTES an
	// instance defined elsewhere (see resolveInstanceArgTarget), and `needed`
	// is keyed by the space slot of the DEFINITION -- the key
	// componentInstanceSpaceIndices assigns. Marking the alias slot instead
	// would be a silent no-op, leaving a provider that the exportedAsInstance
	// claim above excluded from `needed` uninstantiated, which is exactly the
	// shape a composition whose provider is also re-exported produces.
	for i := len(comp.Instances) - 1; i >= 0; i-- {
		if !needed[spaceIdx[i]] {
			continue
		}
		for _, arg := range comp.Instances[i].Args {
			if arg.Sort != 0x05 {
				continue
			}
			// A resolution failure is left to the instantiation loop below,
			// which reports it against the arg it actually belongs to.
			if tgt, err := resolveInstanceArgTarget(comp, arg.SortIdx); err == nil && !tgt.imported {
				needed[int(tgt.spaceIdx)] = true
			}
		}
	}

	byIdx := make(map[int]*Instance, len(comp.Instances))
	cfg.siblings = byIdx
	var order []*Instance
	failClose := func() {
		for _, s := range order {
			s.Close(ctx) //nolint:errcheck // best-effort cleanup on an error path
		}
	}
	for i, inst := range comp.Instances {
		compInstIdx := spaceIdx[i]
		if !needed[compInstIdx] || inst.Kind != 0x00 {
			continue
		}
		if err := coreUpTo(inst.CoreInstancesBefore); err != nil {
			failClose()
			return nil, nil, err
		}
		cv, err := cfg.scope.component(inst.ComponentIdx)
		if err != nil {
			failClose()
			return nil, nil, fmt.Errorf("component/instance: component instance %d: %w", compInstIdx, err)
		}
		nested := cv.def

		// A pure re-export shim (no core module/canon of its own) is seen
		// through by bindInstanceExportGraph -- it just re-exports funcs passed
		// as instantiate-args, which are this component's own canon lifts. Don't
		// recursively instantiate it here (its args are funcs, not siblings);
		// only a nested component with its own core module/canons (the fused-
		// adapter shape) needs real instantiation and sibling linking.
		if validateShimComponent(nested) == nil {
			continue
		}

		// Build the nested component's import environment from the instantiate
		// args. An instance arg names a sibling sub-Instance; each of its
		// plain-func exports satisfies the nested component's instance import of
		// the same (arg) name, matched by func name. A resource the sibling
		// EXPORTS is lined up with the nested component's import of the same name
		// so a handle crossing the boundary is transferred by rep into the
		// nested component's own table under its own resource index, and the
		// sibling's (definer's) destructor is registered under the tag the nested
		// component's resource.drop uses.
		nc := &struct { // one allocation for the config and its nesting
			config
			nesting
		}{
			config: config{
				imports:      map[importKey]*hostImport{},
				compileCache: cfg.compileCache,
				hostResDtors: map[uint32]func(context.Context, uint32) error{},
				// What nested's own module, component and instance indices
				// name: it closes over the scope it was defined in, and its
				// imports are these args, read in this component's scope.
				scope: scope{comp: nested, outer: cv.env, inst: &comp.Instances[i], from: &cfg.scope},
			},
			nesting: nesting{
				resCanon:         nested.ResourceDefIndex, // reduce a resource's deftype/export-alias indices to one tag
				typeCount:        uint32(len(nested.TypeSpace)),
				importedResDtors: map[uint32]guestDtor{},
				resourceOrigin:   map[uint32]resourceIdentity{},
				sched:            in.sched,
				hostResources:    in.hostResources,
			},
		}
		subCfg, nest := &nc.config, &nc.nesting
		subCfg.nest = nest
		// typeArgTags maps a resource type the nested component IMPORTS (by its
		// own type-import TypeSpace index) to the composition-global tag the outer
		// provides for it -- so the nested component's own<r>/borrow<r>/
		// resource.drop tag the shared handle table consistently with the
		// provider (a host resource passed in as a `(with "r" (type ...))` arg).
		typeArgTags := map[uint32]uint32{}
		// passResource lines the nested component's resource import dIdx up
		// with the resource typeIdx names here: one a sibling defines by its
		// identity, so a handle crossing is moved between the two tables, and
		// any other by this component's tag for it, with the host destructor.
		passResource := func(dIdx, typeIdx uint32) {
			prov, idx, ok := traceResource(comp, cfg, byIdx, typeIdx)
			if prov != nil {
				nest.lineUp(nested.ResourceDefIndex(dIdx), prov, idx)
				return
			}
			if ok {
				typeIdx = idx
			}
			tag := effectiveResourceTypeIdx(comp, cfg, typeIdx)
			typeArgTags[dIdx] = tag
			if dtor := cfg.hostResDtors[tag]; dtor != nil {
				subCfg.hostResDtors[tag] = dtor
			}
		}
		for _, arg := range inst.Args {
			switch arg.Sort {
			case 0x05: // instance: a sibling sub-Instance (possibly projected
				// through one of its instance-typed exports), or an instance
				// THIS component imports and passes straight through.
				tgt, terr := resolveInstanceArgTarget(comp, arg.SortIdx)
				if terr != nil {
					failClose()
					return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q references instance %d, which is neither a prior nested instantiation nor an imported instance: %w", compInstIdx, arg.Name, arg.SortIdx, terr)
				}
				// A sub-Instance files an interface nested in an exported
				// instance under the path of names leading to it, joined by
				// "#" (see reexposeWholeInstance), so a projection of any
				// depth is one key.
				projKey := strings.Join(tgt.projection, "#")
				if tgt.imported {
					if len(tgt.projection) > 0 {
						// An imported instance has no *Instance and no
						// nesting -- only the flat, name-keyed cfg entries the
						// embedder registered (forwardImportedInstance's doc) --
						// so there is no instance-typed export to project out
						// of it. Every instance-export alias carries a name,
						// so this can only be reached by projecting, and the
						// projection-free forwarding path below is untouched.
						failClose()
						return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q: instance %d aliases the export %q of the IMPORTED instance %q; an imported instance has no instance-typed exports in this runtime", compInstIdx, arg.Name, arg.SortIdx, tgt.projection[0], tgt.importName)
					}
					// No *Instance exists for an imported instance -- it is
					// only the embedder's name-keyed cfg entries -- so none of
					// the sibling resource plumbing below applies; re-key those
					// entries under the arg name instead. See
					// forwardImportedInstance.
					forwardImportedInstance(cfg, subCfg, nested, tgt.importName, arg.Name, typeArgTags)
					continue
				}
				if def, _, ok := uninstantiatedInstance(comp, cfg, byIdx, tgt); ok {
					// An inline bundle, `(instance (export ...) ...)`, or an
					// instance of a pure re-export shim: neither
					// instantiates anything. The resources it carries are
					// lined up with the nested component's imports of them;
					// its funcs are wired in below. The modules, components
					// and instances a bundle carries are definitions the
					// nested component's scope resolves for itself.
					for name, dIdx := range importedResourceIndices(nested, arg.Name) {
						if t, ok := uninstantiatedTypeExport(comp, cfg, def, name); ok {
							passResource(dIdx, t)
						}
					}
					continue
				}
				sib, ok := byIdx[int(tgt.spaceIdx)]
				if !ok {
					failClose()
					return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q references instance %d, which is neither a prior nested instantiation nor an imported instance: instance definition %d was not instantiated", compInstIdx, arg.Name, arg.SortIdx, tgt.spaceIdx)
				}
				// Line up the sibling's exported resources with the nested
				// component's imports of the same name, plus the definer's dtor
				// and its composition-wide resourceIdentity (so a LATER sibling
				// that imports the very same resource through sib -- without sib
				// itself re-exporting it by name, e.g. dont-drop's `(borrow $R)`
				// param in drop-cross-task-borrow.wast, where $D never exports
				// "R" at all -- can still recognize it as the same resource; see
				// nesting.importerTag and resourceIdentity's doc). Its funcs
				// are wired below, once every arg's resources are lined up.
				importerResIdx := importedResourceIndices(nested, arg.Name)
				// Which instance's resource DEFINITIONS this arg really
				// carries, and under which of ITS names. Normally sib itself.
				// But when sib only RE-EXPOSES the projected interface -- sib
				// is a composed component in its own right, the two-level case
				// -- sib neither defines those resources nor has a single tag,
				// destructor or TypeSpace entry for them; it merely
				// republished the interface. Reading them off sib yields
				// nothing at all (its own TypeSpace does not contain them) and
				// leaves every crossing handle untagged, which surfaces much
				// later as a resource.drop against the wrong resource type.
				// sib.reexposedInstances is transitive, so one lookup answers
				// this at any composition depth, and provIface is the OWNER's
				// name for the interface, which need not be the name sib
				// republished it under.
				prov, provIface := sib, ""
				if len(tgt.projection) > 0 {
					provIface = projKey
					if r, ok := sib.reexposedInstances[provIface]; ok {
						prov, provIface = r.owner, r.name
					}
				} else if len(importerResIdx) > 0 && len(sib.reexposedInstances) > 0 {
					// A WHOLE instance passed as the arg (no projection), where
					// sib re-exposes at least one interface defined deeper.
					//
					// Ownership is interface-scoped: sib's exports may come
					// from several different owners, so there is no single
					// `prov` whose resource definitions describe this arg. The
					// delegation loop below already redirects each CALL to its
					// true owner via ownerOf, so lining resources up against
					// sib here would tag a crossing own<R> from a deeper owner
					// against the wrong instance -- the handle is then dropped
					// with no destructor, silently and much later.
					//
					// A per-interface line-up is the real answer. Until then
					// fail here rather than mis-wire: a composer always
					// projects the interface it is linking (the projection == 1
					// arm above), so this shape does not arise from wac or
					// wasm-tools compose output.
					failClose()
					return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q passes instance %d whole, and that instance re-exposes an interface defined by another component while %q imports resources; pass the specific interface instead (an instance-export alias), which is what a composer emits", compInstIdx, arg.Name, arg.SortIdx, arg.Name)
				}
				if prov.comp != nil {
					// Projecting: the resources to line up are the ones
					// reachable through the ALIASED export, not prov's top
					// level -- a wit-component provider has no top-level type
					// export at all. Note the deliberate asymmetry with
					// importerResIdx just above: the provider side is keyed by
					// the alias's export name, the importer side by the arg
					// name, and the two are independent (see
					// instanceArgTarget.projection).
					provRes := exportedResourceDefs(prov.comp)
					if provIface != "" {
						provRes = exportedInstanceResourceDefs(prov.comp, provIface)
					}
					for rname, provDef := range provRes {
						if dIdx, ok := importerResIdx[rname]; ok {
							tag := nested.ResourceDefIndex(dIdx)
							if dtor := prov.resourceDtors[provDef]; dtor != nil {
								nest.importedResDtors[tag] = guestDtor{owner: prov, resolve: dtor}
							}
							nest.resourceOrigin[tag] = prov.originOf(provDef)
						}
					}
				}
				if len(tgt.projection) > 0 {
					if _, ok := sib.instanceExports[projKey]; !ok {
						// Only func exports become "X#member" keys, so an
						// interface carrying just a record or a resource is
						// absent here even though it is genuinely exported.
						// There are no functions to wire, and the types
						// themselves travel through the resource plumbing
						// above, not through imports.
						if _, deeper := sib.reexposedInstances[projKey]; !deeper && !componentExportsInstance(sib.comp, projKey) {
							failClose()
							return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q: instance %d projects the export %q of nested instance %d, which exports no such instance", compInstIdx, arg.Name, arg.SortIdx, projKey, tgt.spaceIdx)
						}
					}
				}

			case 0x01: // func: wired below.

			case 0x03: // type: pass a resource type in.
				if idx, ok := importedTypeIndex(nested, arg.Name); ok {
					passResource(idx, arg.SortIdx)
					// The OUTER component's own destructor for a resource it
					// defines, the way a sibling's crosses via lineUp. The child
					// has its own handle table, so without this its
					// resource.drop finds no destructor and drops an own<R>
					// silently: reentrance.wast's "a destructor is called
					// reentrantly" passes the parent's resource type into a
					// child, has the child drop it, and counts the definer's
					// dtor running.
					if ownDtors == nil {
						ownDtors = resolveDefinedResourceDtors(comp, coreFuncTarget)
					}
					if dtor := ownDtors[arg.SortIdx]; dtor != nil {
						nest.importedResDtors[effectiveResourceTypeIdx(comp, cfg, arg.SortIdx)] = guestDtor{owner: in, resolve: dtor}
					}
				}

			case ctSortComponent, ctSortCoreModule: // a DEFINITION, satisfying
				// the nested component's own component or core module import
				// of this name. Nothing is instantiated here: the definition
				// is code, occupying a slot in the CHILD's index space, which
				// the child instantiates itself where its own sections say
				// (types.11.wast). Its scope reads the arg there, resolving
				// it in this component's scope -- so an arg this component
				// itself received as an import forwards down any chain.

			default:
				failClose()
				return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q: unsupported sort %#x", compInstIdx, arg.Name, arg.Sort)
			}
		}
		// The funcs passed -- func args, and the funcs of the sibling
		// instances, bundles and shim instances passed as instance args --
		// once every arg's resources are lined up: a handle crossing one is
		// retagged to whichever arg carried its resource. A func arg or a
		// bundle's or shim's func is a delegate to whatever the outer's func
		// names -- a host import (outerFuncArgImport falls back to
		// importInterfaceName), an export of an earlier sibling nested
		// instance (byIdx), or this component's own lift.
		for _, arg := range inst.Args {
			if arg.Sort == 0x01 {
				hi, err := outerFuncArgImport(comp, cfg, in, nest, byIdx, arg.SortIdx, componentFunc, coreFuncTarget, resolve)
				if err != nil {
					failClose()
					return nil, nil, fmt.Errorf("component/instance: component instance %d arg %q: %w", compInstIdx, arg.Name, err)
				}
				subCfg.imports[mkImportKey(arg.Name, "")] = hi
				continue
			}
			if arg.Sort != 0x05 {
				continue
			}
			tgt, err := resolveInstanceArgTarget(comp, arg.SortIdx)
			if err != nil || tgt.imported {
				continue // refused, or forwarded, above
			}
			if sib, ok := byIdx[int(tgt.spaceIdx)]; ok {
				wireSiblingFuncs(subCfg, nest, sib, tgt.projection, arg.Name)
				continue
			}
			def, shim, ok := uninstantiatedInstance(comp, cfg, byIdx, tgt)
			if !ok {
				continue
			}
			wire := func(instIdx uint32, path, name string) error {
				funcIdx, _, err := funcAliasSource(comp, cfg, aliasTarget{instIdx: instIdx, name: name})
				var hi *hostImport
				if err == nil {
					hi, err = outerFuncArgImport(comp, cfg, in, nest, byIdx, funcIdx, componentFunc, coreFuncTarget, resolve)
				}
				if err != nil {
					return fmt.Errorf("component/instance: component instance %d arg %q: export %q: %w", compInstIdx, arg.Name, name, err)
				}
				subCfg.imports[mkImportKey(path, name)] = hi
				return nil
			}
			// An instance a bundle exports is wired under the path of names
			// to it, as an instance nested in an import is looked up
			// (importPath).
			var wireBundle func(def *binary.Instance, instIdx uint32, path string) error
			wireBundle = func(def *binary.Instance, instIdx uint32, path string) error {
				for _, x := range def.Exports {
					switch x.Sort {
					case ctSortFunc:
						if err := wire(instIdx, path, x.Name); err != nil {
							return err
						}
					case 0x05:
						t, err := resolveInstanceArgTarget(comp, x.SortIdx)
						if err != nil || t.imported {
							continue
						}
						if sib, ok := byIdx[int(t.spaceIdx)]; ok {
							wireSiblingFuncs(subCfg, nest, sib, t.projection, path+"#"+x.Name)
							continue
						}
						if inner, innerShim, ok := uninstantiatedInstance(comp, cfg, byIdx, t); ok && innerShim == nil {
							if err := wireBundle(inner, t.spaceIdx, path+"#"+x.Name); err != nil {
								return err
							}
						}
					}
				}
				return nil
			}
			if shim == nil {
				err = wireBundle(def, tgt.spaceIdx, arg.Name)
			} else {
				for _, x := range shim.Exports {
					if x.ExternType == ctSortFunc {
						if err = wire(tgt.spaceIdx, arg.Name, x.Name); err != nil {
							break
						}
					}
				}
			}
			if err != nil {
				failClose()
				return nil, nil, err
			}
		}
		// If any type args mapped a nested type import to an outer tag, layer that
		// over the default deftype/export-alias canonicalizer.
		// Every alias of one imported resource tags as its first alias does
		// (importedResourceFirstAlias), the index typeArgTags is keyed by.
		if first := importedResourceFirstAlias(nested); len(typeArgTags) > 0 || len(first) > 0 {
			base := nested.ResourceDefIndex
			nest.resCanon = func(idx uint32) uint32 {
				if f, ok := first[idx]; ok {
					idx = f
				}
				if t, ok := typeArgTags[idx]; ok {
					return t
				}
				return base(idx)
			}
		}

		sub, err := instantiateGraph(ctx, r, nested, nested.Bytes, subCfg)
		if err != nil {
			failClose()
			return nil, nil, fmt.Errorf("component/instance: nested component instance %d: %w", compInstIdx, err)
		}
		byIdx[compInstIdx] = sub
		order = append(order, sub)
	}
	return byIdx, order, nil
}

// wireSiblingFuncs satisfies the nested component's instance import argName
// with the funcs of sib, or of the interface projection names in it: each a
// delegate to the export's owner, its handles retagged to the nested
// component's resources lined up with the owner's.
func wireSiblingFuncs(subCfg *config, nest *nesting, sib *Instance, projection []string, argName string) {
	// The interfaces nested in the one passed, under the path of names to
	// them (importPath).
	var prefix string
	if len(projection) > 0 {
		prefix = strings.Join(projection, "#") + "#"
	}
	for iface, members := range sib.instanceExports {
		if !strings.HasPrefix(iface, prefix) {
			continue
		}
		for member, entry := range members {
			owner, ownerKey := ownerOf(entry.be, sib, entry.name)
			subCfg.imports[mkImportKey(argName+"#"+iface[len(prefix):], member)] = delegatingHostImport(newGuestAsyncTarget(owner, entry.be, ownerKey, nest.importerTag(owner)))
		}
	}
	if len(projection) > 0 {
		// Bind the members of the PROJECTED interface. sib's exports hold
		// them flat under "X#member" keys, indexed by instanceExports; the
		// importee's canon lower, meanwhile, looks each one up under its OWN
		// import name plus the member name (importInterfaceName + the alias
		// name, see computeCanonHostFunc). So the lookup is by the alias's
		// export name X and the registration is by the arg name Y -- the one
		// place the X != Y distinction is load-bearing.
		for member, entry := range sib.instanceExports[strings.Join(projection, "#")] {
			// entry.name is the flat "X#member" key invoke and the async
			// diagnostics want; member is the bare name the importee imports.
			// Delegate to the export's OWNER under the owner's OWN key: when
			// sib merely re-exposes a deeper instance's export, calling it on
			// sib runs it against a component that holds none of the state
			// the call needs (boundExport.home's doc).
			owner, ownerKey := ownerOf(entry.be, sib, entry.name)
			subCfg.imports[mkImportKey(argName, member)] = delegatingHostImport(newGuestAsyncTarget(owner, entry.be, ownerKey, nest.importerTag(owner)))
		}
		return
	}
	for name, be := range sib.exports {
		if strings.ContainsRune(name, '#') { // interface-member export, not a plain func
			continue
		}
		owner, ownerKey := ownerOf(be, sib, name) // the definer, if sib only re-exposes it
		// The target serves the async arm too (Phase 3, docs/
		// component-model-async-phase3-design.md §3.1): an async lower
		// through this import routes to sib's export as a guestTask -- see
		// computeCanonHostFunc's lower case and buildAsyncHostWrapper's
		// callee arm.
		subCfg.imports[mkImportKey(argName, name)] = delegatingHostImport(newGuestAsyncTarget(owner, be, ownerKey, nest.importerTag(owner)))
	}
}

// delegatingHostImport wraps a provider sub-Instance's exported func as a host
// import for a sibling importer. The importer's host wrapper is given the
// signature re-pointed to the IMPORTER's own resource type indices
// (translateResourceFD + the importer's resolver), so a crossing resource handle
// is minted/looked-up in the importer's own table under its own index --
// consistent with the importer's resource.drop, and with per-instance handle
// numbering. Inside, own<R>/borrow<R> args arrive as reps (the importer wrapper
// already reduced its handle) and are re-minted in the PROVIDER's table for the
// provider call; own/borrow results (provider handles) are reduced back to reps
// for the importer wrapper -- at every depth: a handle inside a record, list,
// variant, option or result crosses the same way (guestAsyncTarget.nested).
// Non-resource params pass straight through -- the fused-adapter (char
// roundtrip) case leaves the signature unchanged.
//
// tgt.borrows is computed once (newGuestAsyncTarget), not per call: a
// cross-instance borrow<R> param needs a call-scoped mint (Phase 3, docs/
// component-model-async-phase3-design.md §4.1 site 1/site 3) -- the
// PROVIDER's borrow handle is minted scoped to a scope-only *task built
// fresh for this one call (never entered, no be, no gt: it exists purely to
// carry numBorrows, mirroring the reference sync-lift's own trap_if
// (num_borrows > 0) at task exit, which wazy's sync invoke() has no task of
// its own to run). A func with no borrow param skips the scope entirely
// (scope stays nil; repToProviderHandle then takes its unscoped NewBorrow
// fallback, unreachable here since no BorrowDesc param exists to trigger it).
func delegatingHostImport(tgt *guestAsyncTarget) *hostImport {
	// be.fd's type indices belong to the component whose `canon lift` produced
	// be, which is sub only when be was not re-exposed out of something deeper
	// -- so resolve them through be's OWN resolver (boundExport.resolve, set
	// by finalizeBoundExport to the DEFINING component's comp.ResolveType)
	// rather than through whichever Instance the caller handed in. Getting
	// this wrong is not a subtle mis-lift: a wrapper's TypeSpace simply does
	// not contain the inner component's indices, and instantiation fails with
	// "type index N not found" before any guest code runs. Callers pass the
	// owner (ownerOf) too, so this is belt-and-braces -- but it is the half
	// that is correct even for a caller that does not.
	fd, importerResolve := translateResourceFD(tgt.be.fd, tgt.resolve, tgt.provToImp)
	return &hostImport{
		delegate:    true,
		asyncTarget: tgt,
		fn: func(ctx context.Context, args []abi.Value) ([]abi.Value, error) {
			var scope *task
			if tgt.borrows {
				scope = &task{inst: tgt.sub}
			}
			in, err := tgt.toProvider(args, scope)
			if err != nil {
				return nil, err
			}
			out, err := tgt.sub.invoke(ctx, tgt.be, tgt.exportName, in)
			if err != nil {
				return nil, err
			}
			// Sync-callee exit trap (§4.1 site 3): the reference's sync
			// canon_lift calls task.return_ itself, so its trap_if
			// (num_borrows > 0) covers this; wazy's sync invoke() has no
			// task, so the delegate supplies the equivalent check here.
			if scope != nil && scope.numBorrows > 0 {
				return nil, fmt.Errorf("component/instance: %s: borrow handles still remain at the end of the call (%d still held)", tgt.exportName, scope.numBorrows)
			}
			return out, tgt.fromProvider(out)
		},
		customFD:      &fd,
		customResolve: importerResolve,
	}
}

// startDelegatedFromBlocker is delegatingHostImport's arg/result resource
// mapping, run for a SYNC-lowered call whose callee is an async lift
// (callback or stackful) AND whose caller has a live taskBlocker -- a
// stackful task, or (Feature 1, docs/component-model-async-final3-fable.md
// §1.4) a PROMOTED callback task currently inside a segment
// (docs/component-model-async-stackful-design.md §4.4, generalized): instead
// of sub.invoke's nested sched.drive (delegatingHostImport's fn, which would
// frame-hold the caller's own continuation beneath the callee's suspension
// -- exactly async-calls-sync's confirmed livelock), it starts the callee as
// an async export task and PARKS the caller (thread.wait_until(subtask.
// resolved), ~2273-2275) instead of driving, letting the shared scheduler
// make progress on whatever else is queued while this task waits.
// host_import.go's buildHostWrapper calls this in place of hi.fn when it
// detects this exact shape; everything else (host-entry sync calls, a
// non-promoted callback-caller's own nested drive) keeps using hi.fn
// unchanged. x, when set, is the wrapper's transfer, bracketing the call as it
// brackets hi.fn.
func startDelegatedFromBlocker(ctx context.Context, blk taskBlocker, tgt *guestAsyncTarget, args []abi.Value, x *hostHandleTransfer) ([]abi.Value, error) {
	if x != nil {
		return x.call(ctx, args, func(ctx context.Context, args []abi.Value) ([]abi.Value, error) {
			return startDelegatedFromBlocker(ctx, blk, tgt, args, nil)
		})
	}
	var scope *task
	if tgt.borrows {
		scope = &task{inst: tgt.sub}
	}
	in, err := tgt.toProvider(args, scope)
	if err != nil {
		return nil, err
	}

	var resolved bool
	var res []abi.Value
	onStart := func(*task) ([]abi.Value, error) { return in, nil }
	onResolve := func(vals []abi.Value, cancelled bool) error {
		// cancelled can't be true here: nothing requests cancellation of an
		// anonymous sync-lower subtask (there is no handle to cancel it by).
		res, resolved = vals, true
		return nil
	}
	if _, err := tgt.sub.startAsyncExportTask(ctx, tgt.be, tgt.exportName, onStart, onResolve); err != nil {
		return nil, err
	}
	if !resolved {
		blk.block(func() bool { return resolved }) // reference: thread.wait_until(subtask.resolved)
	}

	if scope != nil && scope.numBorrows > 0 {
		return nil, fmt.Errorf("component/instance: %s: borrow handles still remain at the end of the call (%d still held)", tgt.exportName, scope.numBorrows)
	}
	return res, tgt.fromProvider(res)
}

// coreInstanceKey is the COMPONENT-CONSTANT, collision-free resolver key that
// identifies core instance k inside one component's private import
// environment (keyToInst -- see instantiateGraph). It is the identity a
// passthrough shim names its alias sources by.
//
// A consumer-declared "with" name cannot serve as that identity: names are
// local to the instantiation that declares them, so the same name routinely
// designates DIFFERENT source instances within one component (a
// componentize-py CPython component passes ten distinct instances as "env",
// three as "wasi_snapshot_preview1", and five as "GOT.mem"), and one instance
// may be bound under several names. Keying by index removes both hazards.
//
// The index is static per component, so this is component-constant exactly
// like canonGroupKey and graphEmptyImportKey: the shim bytes that embed it
// stay byte-identical across instantiations and keep hitting the CompileCache
// (OPTIMIZATIONS.md CM10). The "wazy:" prefix cannot collide with a real
// core:name from a component binary that wit-component or componentize-py
// emits, and nothing is ever registered under it globally.
//
// The first coreInstanceKeyCacheSize keys are interned once per process
// (a component-constant string for a static index), so registering every core
// instance's identity costs no allocation on the instantiate path -- the
// straightforward fmt.Sprintf here would add two allocations per core
// instance to every Instantiate (OPTIMIZATIONS.md CM5/CM7/CM9's territory).
func coreInstanceKey(k int) string {
	if k >= 0 && k < len(coreInstanceKeyCache) {
		return coreInstanceKeyCache[k]
	}
	return coreInstanceKeyPrefix + strconv.Itoa(k)
}

const (
	coreInstanceKeyPrefix    = "wazy:core-instance/"
	coreInstanceKeyCacheSize = 128 // > the 83 core instances of a componentize-py CPython component
)

var coreInstanceKeyCache = func() [coreInstanceKeyCacheSize]string {
	var out [coreInstanceKeyCacheSize]string
	for i := range out {
		out[i] = coreInstanceKeyPrefix + strconv.Itoa(i)
	}
	return out
}()

// argImportName is the module name a core module actually spells an import
// from the instance bound under the "with" name argName. It is argName
// verbatim, except that "" maps to emptyNameTarget: wazy's decoder rejects an
// empty core import module name outright, so such an import was rewritten to
// that stable key before the module was ever decoded (see graphEmptyImportKey
// and importrewrite.go).
func argImportName(argName, emptyNameTarget string) string {
	if argName == "" {
		return emptyNameTarget
	}
	return argName
}

// groupNamesForGraph is the list of consumer-declared "with" names core
// instance k is passed under, with a "" name mapped to emptyNameTarget (see
// importrewrite.go: the decoder rejects an empty core import module name, so
// the guest's bytes were rewritten to that stable key and neededTypes is
// keyed by it). These are the module names a real core module spells its
// imports of this group with, hence the neededTypes lookup keys -- see
// lookupCoreFuncSig. Identity is coreInstanceKey, never one of these.
func groupNamesForGraph(refNames []string, emptyNameTarget string) []string {
	rewrite := false
	for _, n := range refNames {
		if n == "" {
			rewrite = true
			break
		}
	}
	if !rewrite {
		// The overwhelmingly common case: no copy, so the per-core-instance
		// loop stays allocation-free.
		return refNames
	}
	out := make([]string, 0, len(refNames))
	for _, n := range refNames {
		if n == "" {
			n = emptyNameTarget
		}
		out = append(out, n)
	}
	return out
}

// moduleKeyForGraph is the name core instance k is registered under in the
// graph-wide FALLBACK resolver (and the one used in diagnostics): its first
// consumer-declared name, or a synthesized core%d when nothing references it
// (e.g. the root). It is deliberately NOT an identity -- see coreInstanceKey.
func moduleKeyForGraph(coreInstanceIdx int, groupNames []string) string {
	if len(groupNames) == 0 {
		// Unreferenced (e.g. the root): nothing imports it, so any distinct key
		// works; core%d is unique within this component.
		return fmt.Sprintf("core%d", coreInstanceIdx)
	}
	return groupNames[0]
}

// lookupCoreFuncSig finds the core-level signature a consumer declared for a
// canon-produced func re-exported as entryName from a group regrouped under
// groupNames. Every name the group is passed under is tried: a single source
// instance may legally be bound under several "with" names, and only one of
// those consumers need declare the import.
func lookupCoreFuncSig(neededTypes map[string]map[string]coreFuncSig, groupNames []string, entryName string) (coreFuncSig, bool) {
	for _, g := range groupNames {
		if sig, ok := neededTypes[g][entryName]; ok {
			return sig, true
		}
	}
	return coreFuncSig{}, false
}

// quoteNames renders a group's consumer-declared names for a diagnostic:
// `"env"` for the usual single-name case, `"a" or "b"` when a source instance
// really is bound under several names, and `(none)` for an unreferenced group
// (which is exactly why no consumer declared the signature).
func quoteNames(names []string) string {
	switch len(names) {
	case 0:
		return "(none)"
	case 1:
		return fmt.Sprintf("%q", names[0])
	default:
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		return strings.Join(quoted, " or ")
	}
}

// discoverNeededFuncTypes decodes every embedded core module (applying the
// empty-import-name rewrite first, since wazy's own decoder rejects an empty
// import module name outright) and records the core-level signature of every
// func it imports, keyed by (module name, field name). See this file's package
// doc (step 5) for why this is the only available source of truth for a lowered
// import's core-level type.
//
// It decodes ONLY -- no native codegen. An import's module/field/type index is
// present in the decoded structure directly, so the full compile this used to
// do here was pure waste: every embedded core module got compiled twice per
// instantiation (once as a throwaway just to read imports, once for real in the
// loop below). Reading TypeSection by the import's own type index, with an
// explicit bounds check, also sidesteps buildFunctionDefinitions (only safe
// after validation, which a decode-only pass skips). The real, single compile
// -- cache-aware -- still happens in instantiateCoreModuleCacheable.
func discoverNeededFuncTypes(r wazy.Runtime, comp *binary.Component, componentBytes []byte, emptyNameTarget string) (map[string]map[string]coreFuncSig, [][]byte, error) {
	out := make(map[string]map[string]coreFuncSig)
	// rewritten[i] is core module i's bytes after coreModuleBytes + the empty-
	// import-name rewrite -- the exact bytes the main instantiation loop needs,
	// captured here (the rewrite already happens for discovery) so the loop
	// reuses them instead of re-slicing and re-rewriting every instantiation.
	// Indexed by the CORE MODULE INDEX SPACE, not by section-1 position: a
	// core:instance's ModuleIdx names that space, which interleaves embedded
	// modules with core-module `alias outer` entries naming an ENCLOSING
	// component's module (fused.23.wast). ResolveCoreModule hands back the
	// component that actually embeds the module, whose own Bytes the module's
	// Offset/Size index into -- so an aliased module is sliced out of the
	// PARENT's buffer, not this component's. Only what a core instance
	// instantiates is planned: a module this component merely passes on or
	// exports is planned by whoever instantiates it.
	rewritten := make([][]byte, comp.CoreModuleSpaceLen())
	for _, ci := range comp.CoreInstances {
		i := ci.ModuleIdx
		if ci.Kind != 0x00 || u32.OutOfRange(i, len(rewritten)) || rewritten[i] != nil {
			continue
		}
		owner, modIdx, err := comp.ResolveCoreModule(i)
		if err != nil {
			// An import or an export alias: only an instantiation names its
			// module, so instantiateGraph plans it there, through its scope,
			// and reports there what a core instance cannot instantiate.
			continue
		}
		// A self-owned entry keeps using the CALLER's componentBytes: a
		// hand-built (non-decoded) Component has nil Bytes, and its caller
		// passes the buffer explicitly.
		ownerBytes := componentBytes
		if owner != comp {
			ownerBytes = owner.Bytes
		}
		if rewritten[i], err = planCoreModule(r, owner.CoreModules[modIdx], ownerBytes, emptyNameTarget, out); err != nil {
			return nil, nil, fmt.Errorf("component/instance: core module %d: %w", i, err)
		}
	}
	return out, rewritten, nil
}

// planCoreModule slices the core module cm out of the buffer of the
// component that embeds it, applies the empty-import-name rewrite, and
// records the core-level signature of every func it imports into out. It
// returns the bytes to instantiate.
func planCoreModule(r wazy.Runtime, cm binary.CoreModule, ownerBytes []byte, emptyNameTarget string, out map[string]map[string]coreFuncSig) ([]byte, error) {
	dec, ok := r.(interface {
		DecodeModuleNoCompile(bin []byte) (*wasm.Module, error)
	})
	if !ok {
		return nil, fmt.Errorf("runtime %T cannot decode core modules for import discovery", r)
	}
	coreBytes, err := coreModuleBytes(cm, ownerBytes)
	if err != nil {
		return nil, err
	}
	if emptyNameTarget != "" {
		if coreBytes, _, err = rewriteEmptyImportModuleName(coreBytes, emptyNameTarget); err != nil {
			return nil, err
		}
	}
	mod, err := dec.DecodeModuleNoCompile(coreBytes)
	if err != nil {
		return nil, fmt.Errorf("discover import types: %w", err)
	}
	for j := range mod.ImportSection {
		imp := &mod.ImportSection[j]
		if imp.Type != wasm.ExternTypeFunc {
			continue
		}
		if u32.OutOfRange(imp.DescFunc, len(mod.TypeSection)) {
			return nil, fmt.Errorf("import %q.%q references type index %d, out of range of the %d-entry type section", imp.Module, imp.Name, imp.DescFunc, len(mod.TypeSection))
		}
		ft := &mod.TypeSection[imp.DescFunc]
		if out[imp.Module] == nil {
			out[imp.Module] = make(map[string]coreFuncSig)
		}
		out[imp.Module][imp.Name] = coreFuncSig{
			params:  wasm.ToApiValueType(ft.Params),
			results: wasm.ToApiValueType(ft.Results),
		}
	}
	return coreBytes, nil
}

// planScopedModules plans the modules comp's core instances instantiate that
// discovery could not name -- an imported module, or one an instance exports
// -- by resolving each through this instantiation's scope to its definition.
// The plan of a definition is pure over it, so a CompileCache keeps it per
// definition, not per instantiation. neededTypes and rewritten come from the
// per-component plan, which may be shared, so they are copied before the
// first change; with nothing to plan both come back as they were.
func planScopedModules(r wazy.Runtime, comp *binary.Component, cfg *config, emptyNameTarget string, neededTypes map[string]map[string]coreFuncSig, rewritten [][]byte) (map[string]map[string]coreFuncSig, [][]byte, error) {
	copied := false
	for k, ci := range comp.CoreInstances {
		if ci.Kind != 0x00 || u32.OutOfRange(ci.ModuleIdx, len(rewritten)) || rewritten[ci.ModuleIdx] != nil {
			continue
		}
		owner, modIdx, err := cfg.scope.module(ci.ModuleIdx)
		if err != nil {
			return nil, nil, fmt.Errorf("component/instance: core instance %d: %w", k, err)
		}
		plan, err := cfg.compileCache.modulePlanFor(modulePlanKey{owner: owner, module: modIdx, emptyNameTarget: emptyNameTarget}, func() (*modulePlan, error) {
			p := &modulePlan{neededTypes: make(map[string]map[string]coreFuncSig)}
			var err error
			p.bytes, err = planCoreModule(r, owner.CoreModules[modIdx], owner.Bytes, emptyNameTarget, p.neededTypes)
			return p, err
		})
		if err != nil {
			return nil, nil, fmt.Errorf("component/instance: core instance %d: core module %d: %w", k, ci.ModuleIdx, err)
		}
		if !copied {
			copied = true
			rewritten = slices.Clone(rewritten)
			neededTypes = maps.Clone(neededTypes)
		}
		rewritten[ci.ModuleIdx] = plan.bytes
		for mod, fields := range plan.neededTypes {
			merged := maps.Clone(neededTypes[mod])
			if merged == nil {
				merged = make(map[string]coreFuncSig, len(fields))
			}
			maps.Copy(merged, fields)
			neededTypes[mod] = merged
		}
	}
	return neededTypes, rewritten, nil
}

// resolveInlineExportItem resolves one CoreInlineExport entry (func, table,
// memory, or global sort) to the shimItem that re-exports it. groupNames are
// the consumer-declared module names the enclosing group is passed under --
// used to look up this entry's required core-level type in neededTypes when
// it's a canon-produced func with no caller-supplied implementation. It returns the
// "iface.func" WASI call name when this entry is a canon lower, for
// Instance.WASICalls -- empty otherwise -- and, when this entry is a
// canon-produced func, the private host module buildCanonHostModule
// instantiated for it (nil otherwise): the caller must append this to
// Instance.closers itself (see instantiateGraph), since it is a real,
// separately-registered module the shim only imports from, and Close would
// otherwise leak it (and, on Runtime reuse, permanently occupy its private
// name -- see bench_test.go's BenchmarkInstantiateHello doc for the bug this
// closes).
// A shim imports an anonymous alias source (embedded module or earlier shim)
// by coreInstanceKey -- the source instance's collision-free identity -- not
// by mod.Name() (which is "" for an anonymous module) and not by whichever
// consumer-declared name happens to be bound to it (which is ambiguous, see
// coreInstanceKey's doc).
func resolveInlineExportItem(
	ctx context.Context, r wazy.Runtime, comp *binary.Component, cfg *config, resources *handleTable, in *Instance,
	e binary.CoreInlineExport, coreMemSpace, coreTableSpace, coreGlobalSpace, coreTagSpace []aliasTarget, instMods map[int]api.Module,
	neededTypes map[string]map[string]coreFuncSig, groupNames []string, nextPrivateName func() string,
	coreFuncTarget func(int) (api.Module, string, error), coreMemTarget func(int) (api.Module, error),
	coreTableTarget func(int) (api.Module, string, error),
) (shimItem, string, api.Module, error) {
	switch e.Sort {
	case 0x00: // func
		if u32.OutOfRange(e.CoreSortIdx, len(comp.CoreFuncSpace)) {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q references core func %d, out of range of the %d-entry core func index space", e.Name, e.CoreSortIdx, len(comp.CoreFuncSpace))
		}
		entry := comp.CoreFuncSpace[e.CoreSortIdx]
		switch entry.Kind {
		case binary.CoreFuncFromAlias:
			al := comp.Aliases[entry.Alias]
			mod, ok := instMods[int(al.InstanceIdx)]
			if !ok {
				return shimItem{}, "", nil, fmt.Errorf("inline export %q: core func %d targets core instance %d, which was not instantiated", e.Name, e.CoreSortIdx, al.InstanceIdx)
			}
			fn := mod.ExportedFunction(al.Name)
			if fn == nil {
				return shimItem{}, "", nil, fmt.Errorf("inline export %q: core instance %d (%q) has no exported function %q", e.Name, al.InstanceIdx, mod.Name(), al.Name)
			}
			def := fn.Definition()
			return shimItem{Sort: shimSortFunc, FromModule: coreInstanceKey(int(al.InstanceIdx)), FromName: al.Name, ExportName: e.Name, Params: def.ParamTypes(), Results: def.ResultTypes()}, "", nil, nil

		case binary.CoreFuncFromCanon:
			canon := comp.Canons[entry.Canon]
			mod, exportName, params, results, wasiCall, err := buildCanonHostModule(ctx, r, comp, cfg, resources, in, canon, neededTypes, groupNames, e.Name, nextPrivateName(), coreMemTarget, coreFuncTarget, coreTableTarget)
			if err != nil {
				return shimItem{}, "", nil, fmt.Errorf("inline export %q: %w", e.Name, err)
			}
			// mod is a host module here (see buildCanonHostModule): its
			// ExportedFunction is deliberately forbidden to call directly
			// (see hostModuleInstance in builder.go), so params/results come
			// straight from what buildCanonHostModule itself declared the Go
			// func with, not by re-querying mod.
			return shimItem{Sort: shimSortFunc, FromModule: mod.Name(), FromName: exportName, ExportName: e.Name, Params: params, Results: results}, wasiCall, mod, nil

		default:
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: unknown core func space entry kind %d", e.Name, entry.Kind)
		}

	case 0x02: // memory
		if u32.OutOfRange(e.CoreSortIdx, len(coreMemSpace)) {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q references core memory %d, out of range of the %d-entry core memory index space", e.Name, e.CoreSortIdx, len(coreMemSpace))
		}
		at := coreMemSpace[e.CoreSortIdx]
		_, ok := instMods[int(at.instIdx)]
		if !ok {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core memory %d targets core instance %d, which was not instantiated", e.Name, e.CoreSortIdx, at.instIdx)
		}
		return shimItem{Sort: shimSortMemory, FromModule: coreInstanceKey(int(at.instIdx)), FromName: at.name, ExportName: e.Name}, "", nil, nil

	case 0x01: // table
		if u32.OutOfRange(e.CoreSortIdx, len(coreTableSpace)) {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q references core table %d, out of range of the %d-entry core table index space", e.Name, e.CoreSortIdx, len(coreTableSpace))
		}
		at := coreTableSpace[e.CoreSortIdx]
		_, ok := instMods[int(at.instIdx)]
		if !ok {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core table %d targets core instance %d, which was not instantiated", e.Name, e.CoreSortIdx, at.instIdx)
		}
		return shimItem{Sort: shimSortTable, FromModule: coreInstanceKey(int(at.instIdx)), FromName: at.name, ExportName: e.Name}, "", nil, nil

	case 0x03: // global
		// A core global is always a pure alias -- no canon produces one --
		// resolved exactly like a memory or table, except that a global
		// import must declare the source's EXACT value type and mutability
		// (store.go's resolveImports rejects any mismatch, unlike the
		// min/max limits it merely bounds-checks), so both are read off the
		// live source global here and carried on the shim item.
		//
		// componentize-py's shared-everything dynamic linking makes this
		// mandatory rather than exotic: every `libfoo.so` core module imports
		// `__stack_pointer`, `__memory_base`/`__table_base` and its whole
		// GOT.func/GOT.mem relocation table as core globals regrouped through
		// inline-export instances.
		if u32.OutOfRange(e.CoreSortIdx, len(coreGlobalSpace)) {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q references core global %d, out of range of the %d-entry core global index space", e.Name, e.CoreSortIdx, len(coreGlobalSpace))
		}
		at := coreGlobalSpace[e.CoreSortIdx]
		mod, ok := instMods[int(at.instIdx)]
		if !ok {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core global %d targets core instance %d, which was not instantiated", e.Name, e.CoreSortIdx, at.instIdx)
		}
		g := mod.ExportedGlobal(at.name)
		if g == nil {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core instance %d has no exported global %q", e.Name, at.instIdx, at.name)
		}
		_, mutable := g.(api.MutableGlobal)
		return shimItem{Sort: shimSortGlobal, FromModule: coreInstanceKey(int(at.instIdx)), FromName: at.name, ExportName: e.Name, GlobalType: g.Type(), GlobalMutable: mutable}, "", nil, nil

	case 0x04: // tag
		// A tag import must declare the source tag's exact type, as a global
		// import its value type and mutability.
		if u32.OutOfRange(e.CoreSortIdx, len(coreTagSpace)) {
			return shimItem{}, "", nil, fmt.Errorf("unknown tag %d: tag index out of bounds", e.CoreSortIdx)
		}
		at := coreTagSpace[e.CoreSortIdx]
		mod, ok := instMods[int(at.instIdx)].(*wasm.ModuleInstance)
		if !ok {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core tag %d targets core instance %d, which was not instantiated", e.Name, e.CoreSortIdx, at.instIdx)
		}
		ft := mod.ExportedTagType(at.name)
		if ft == nil {
			return shimItem{}, "", nil, fmt.Errorf("inline export %q: core instance %d has no exported tag %q", e.Name, at.instIdx, at.name)
		}
		return shimItem{Sort: shimSortTag, FromModule: coreInstanceKey(int(at.instIdx)), FromName: at.name, ExportName: e.Name, TagParams: ft.Params}, "", nil, nil

	default:
		return shimItem{}, "", nil, fmt.Errorf("inline export %q has unsupported core:sort %#x; only func (0x00), table (0x01), memory (0x02), global (0x03) and tag (0x04) are supported by the graph engine", e.Name, e.Sort)
	}
}

// buildCanonHostModule builds a fresh, uniquely-named single-func Go host
// module backing one core-func-producing canon (lower, or one of the three
// resource canons), returning the module and the name ("f") it exports that
// func under. A lower canon with a caller-supplied WithImport uses it
// (reusing buildHostWrapper's full WIT-level lift/lower machinery,
// unchanged); otherwise it becomes a trap stub whose core-level signature
// comes from neededTypes[<one of groupNames>][entryName] -- the type the real core
// module that will eventually consume this group's re-export already
// commits to -- and which panics naming the WASI iface+func, returned as
// wasiCall for Instance.WASICalls (empty for a resource canon or a
// caller-overridden lower).
// computeCanonHostFunc resolves one core-func-producing canon (a lower, or one
// of the three resource canons) to the Go host func that backs it, WITHOUT
// instantiating a module for it -- the caller batches every canon func in an
// inline-export group into a single host module (see buildMergedCanonHostModule),
// instead of paying a separate builder + compile + instantiate + sys.Context per
// canon. See buildCanonHostModule's (removed) doc, preserved below, for the
// lower/trap-stub/resource behaviors.
func computeCanonHostFunc(
	ctx context.Context, r wazy.Runtime, comp *binary.Component, cfg *config, resources *handleTable, in *Instance,
	canon binary.Canon, neededTypes map[string]map[string]coreFuncSig, groupNames []string, entryName string,
	coreMemTarget func(int) (api.Module, error), coreFuncTarget func(int) (api.Module, string, error),
	coreTableTarget func(int) (api.Module, string, error),
) (def hostFuncDef, wasiCall string, err error) {
	switch canon.Kind {
	case 0x01: // lower
		// Resolve the lowered func through the authoritative component func
		// index space, which includes func IMPORTS (a top-level func import a
		// nested component is parameterized by) as well as instance-export
		// aliases -- the older aliases+lifts reconstruction miscounts when an
		// import precedes them.
		fi := canon.FuncIdx
		if u32.OutOfRange(fi, len(comp.ComponentFuncSpace)) {
			return hostFuncDef{}, "", fmt.Errorf("lower func index %d out of range of the component func index space", fi)
		}
		fe := comp.ComponentFuncSpace[fi]

		// isAsyncLower is CanonOpt kind 0x06 (async), the lower side of the
		// same bit bindFuncExportGraph checks for a lift (isAsyncLift):
		// docs/component-model-async-runtime-design.md §2. A lower with this
		// option creates a Subtask instead of calling straight through --
		// see buildAsyncHostWrapper. Computed before the fe.Kind switch below
		// so the ComponentFuncFromImport case can validate it against the
		// import's own declared type (validate-no-async-abi-for-sync-type.wast).
		isAsyncLower := false
		for _, opt := range canon.Opts {
			if opt.Kind == 0x06 {
				isAsyncLower = true
				break
			}
		}

		var iface, fname string
		var hi *hostImport // built below for a nested instance's export; nil otherwise (looked up from cfg.imports)
		switch fe.Kind {
		case binary.ComponentFuncFromImport:
			if u32.OutOfRange(fe.Import, len(comp.Imports)) {
				return hostFuncDef{}, "", fmt.Errorf("lower func index %d: import out of range", fi)
			}
			im := comp.Imports[fe.Import]
			if im.ExternType != 0x01 { // func
				return hostFuncDef{}, "", fmt.Errorf("lower func index %d: import %q is not a func", fi, im.Name)
			}
			// A top-level func import is keyed by its own name (no interface).
			iface, fname = im.Name, ""
		case binary.ComponentFuncFromAlias:
			al := comp.Aliases[fe.Alias]
			if al.Sort != 0x01 || al.TargetKind != 0x00 {
				return hostFuncDef{}, "", fmt.Errorf("lower func index %d: unsupported alias %#x/%#x", fi, al.Sort, al.TargetKind)
			}
			// A local instance definition, resolved through the true
			// component instance index space (an instance export interleaved
			// between two definitions shifts the later one -- see
			// componentInstanceDef); anything else is an imported instance,
			// handled by importInterfaceName below.
			localIdx, isLocal := componentInstanceDef(comp, al.InstanceIdx)
			if isLocal {
				// A canon lower wired directly into the outer component's
				// own core-instance graph, referencing a LOCALLY nested
				// component instantiate's export -- trap-on-reenter.wast's
				// shape. The instance is defined before the alias and so
				// before this lower: it was instantiated first.
				if comp.Instances[localIdx].Kind != 0x00 {
					return hostFuncDef{}, "", fmt.Errorf("lower func index %d: component instance %d is not a real nested component instantiation", fi, al.InstanceIdx)
				}
				sib, key := resolveFuncAliasInstance(comp, aliasTarget{instIdx: al.InstanceIdx, name: al.Name}, cfg.siblings)
				if sib == nil {
					return hostFuncDef{}, "", fmt.Errorf("lower func index %d: component instance %d was never instantiated", fi, al.InstanceIdx)
				}
				be, ok := sib.exports[key]
				if !ok {
					return hostFuncDef{}, "", fmt.Errorf("lower func index %d: component instance %d has no export %q", fi, al.InstanceIdx, key)
				}
				// No resource line-up for a bare func alias, as for
				// outerFuncArgImport's own-lift arm.
				provToImp := func(uint32) (uint32, bool) { return 0, false }
				owner, ownerKey := ownerOf(be, sib, key)
				hi = delegatingHostImport(newGuestAsyncTarget(owner, be, ownerKey, provToImp))
				iface, fname = fmt.Sprintf("component-instance-%d", al.InstanceIdx), al.Name
				break
			}
			var ierr error
			if iface, ierr = importedInstancePath(comp, al.InstanceIdx); ierr != nil {
				return hostFuncDef{}, "", ierr
			}
			fname = al.Name
		default:
			return hostFuncDef{}, "", fmt.Errorf("lowers a lifted (exported) func rather than an import; unsupported")
		}
		wasiCall = iface + "." + fname
		if hi == nil {
			hi = cfg.imports[mkImportKey(iface, fname)]
		}

		if hi != nil {
			// A sync-registered (WithImport) or async-registered
			// (WithAsyncImport) import may only back a lower that agrees --
			// see WithAsyncImport's doc. hi.fn/hi.asyncFn are mutually
			// exclusive (set by exactly one of the two registration Options).
			// A composition delegate (hi.asyncTarget != nil, Phase 3 §3.1)
			// satisfies an async lower too -- it routes to the sibling's
			// export as a guestTask instead of a Go AsyncHostFunc.
			if isAsyncLower && hi.asyncFn == nil && hi.asyncTarget == nil {
				return hostFuncDef{}, "", fmt.Errorf("import %q func %q is lowered with the async option, but was registered via WithImport; register it with WithAsyncImport instead", iface, fname)
			}
			if !isAsyncLower && hi.fn == nil {
				// An async func may be lowered without the async option: the
				// caller then blocks until the call resolves.
				h := *hi
				h.fn = syncOverAsync(in, fmt.Sprintf("host import %q %q", iface, fname), hi.asyncFn)
				hi = &h
				in.mayBlockSync = true
			}

			memMod, reallocFn, enc, merr := canonMemoryAndRealloc(canon, coreMemTarget, coreFuncTarget)
			if merr != nil {
				return hostFuncDef{}, "", fmt.Errorf("import %q func %q: %w", iface, fname, merr)
			}
			if enc != abi.UTF8 {
				// The encoding is this lower's, not the import's: lower the
				// import from a copy that carries it.
				h := *hi
				h.enc = enc
				hi = &h
			}
			// Feature 1 promotion gate (docs/component-model-async-final3-
			// fable.md §1.1): a SYNC lower whose target is an async lift
			// (callback or stackful) is the other mid-core-call blocking
			// site -- buildHostWrapper's own §4.4 routing (host_import.go)
			// tests this exact condition at call time; mirrored here at bind
			// time so a promoted callback task's segment (guestTask.block)
			// can park at it instead of nested-driving/livelocking. Flagged
			// on the IMPORTING instance (in), which is whose callback tasks
			// might reach this sync-lowered call site.
			if !isAsyncLower && hi.asyncTarget != nil && (hi.asyncTarget.be.asyncCallback || hi.asyncTarget.be.stackful) {
				in.mayBlockSync = true
			}
			var fn api.GoModuleFunction
			var hiParams, hiResults []api.ValueType
			var herr error
			if isAsyncLower {
				fn, hiParams, hiResults, herr = buildAsyncHostWrapper(in, iface, fname, hi, resources, memMod, reallocFn)
			} else {
				fn, hiParams, hiResults, herr = buildHostWrapper(in, iface, fname, hi, resources, memMod, reallocFn)
			}
			if herr != nil {
				return hostFuncDef{}, "", herr
			}
			def = hostFuncDef{fn: fn, params: hiParams, results: hiResults}
			wasiCall = "" // caller-provided, not a trap stub
		} else {
			sig, ok := lookupCoreFuncSig(neededTypes, groupNames, entryName)
			if !ok {
				return hostFuncDef{}, "", fmt.Errorf("cannot determine the core-level signature for lowered import %q %q: no consumer declares module %s field %q", iface, fname, quoteNames(groupNames), entryName)
			}
			trapIface, trapName := iface, fname
			fn := api.GoModuleFunc(func(context.Context, api.Module, []uint64) {
				panic(fmt.Errorf("component/instance: WASI %s.%s not implemented (trap stub)", trapIface, trapName))
			})
			def = hostFuncDef{fn: fn, params: sig.params, results: sig.results}
		}

	case 0x02, 0x03, 0x04: // resource.new, resource.drop, resource.rep
		var rerr error
		def, rerr = resourceCanonHostFuncGraph(comp, cfg, in, resources, entryName, canon)
		if rerr != nil {
			return hostFuncDef{}, "", rerr
		}

	// --- MVP async builtins (docs/component-model-async-runtime-design.md
	// §1.5) -- wired the same way as a resource canon above: a fixed-i32
	// core func closing over the *Instance, no reflection/WithFunc. See
	// async_builtins.go. Every other async canon kind (waitable-set.*,
	// subtask.*, stream.*, future.*, error-context.*, task.cancel) is Phase
	// 1c/2/3 and still falls through to the default "does not produce a
	// core func" error below.
	case binary.CanonKindThreadYield:
		def = threadYieldHostFunc(in, canon)

	case binary.CanonKindThreadIndex:
		def = threadIndexHostFunc(in)

	case binary.CanonKindThreadSuspend:
		def = threadSuspendHostFunc(in, canon)

	case binary.CanonKindThreadNewIndirect:
		var terr error
		def, terr = threadNewIndirectHostFunc(in, canon, neededTypes, groupNames, entryName, coreTableTarget)
		if terr != nil {
			return hostFuncDef{}, "", terr
		}

	case binary.CanonKindThreadYieldThenResume:
		def = threadYieldThenResumeHostFunc(in, canon)

	case binary.CanonKindThreadResumeLater:
		def = threadResumeLaterHostFunc(in)

	case binary.CanonKindThreadSuspendThenResume:
		def = threadSuspendThenResumeHostFunc(in)

	case binary.CanonKindThreadSuspendThenPromote:
		def = threadSuspendThenPromoteHostFunc(in)

	case binary.CanonKindThreadYieldThenPromote:
		def = threadYieldThenPromoteHostFunc(in)

	case binary.CanonKindTaskCancel:
		def = taskCancelHostFuncGraph(in)

	case binary.CanonKindSubtaskCancel:
		def = subtaskCancelHostFuncGraph(in, canon)

	case binary.CanonKindTaskReturn:
		var terr error
		def, terr = taskReturnHostFuncGraph(in, canon)
		if terr != nil {
			return hostFuncDef{}, "", terr
		}

	case binary.CanonKindContextGet:
		var cerr error
		def, cerr = contextGetHostFuncGraph(in, canon)
		if cerr != nil {
			return hostFuncDef{}, "", cerr
		}

	case binary.CanonKindContextSet:
		var cerr error
		def, cerr = contextSetHostFuncGraph(in, canon)
		if cerr != nil {
			return hostFuncDef{}, "", cerr
		}

	case binary.CanonKindBackpressureInc:
		def = backpressureIncHostFuncGraph(in)

	case binary.CanonKindBackpressureDec:
		def = backpressureDecHostFuncGraph(in)

	case binary.CanonKindWaitableSetNew:
		def = waitableSetNewHostFunc(in)

	case binary.CanonKindWaitableSetWait, binary.CanonKindWaitableSetPoll:
		// The memory is an immediate here, not a canon option.
		memMod, merr := coreMemTarget(int(canon.MemIdx))
		if merr != nil {
			return hostFuncDef{}, "", fmt.Errorf("waitable-set memory: %w", merr)
		}
		if canon.Kind == binary.CanonKindWaitableSetWait {
			def = waitableSetWaitHostFunc(in, canon, memMod)
		} else {
			def = waitableSetPollHostFunc(in, canon, memMod)
		}

	case binary.CanonKindWaitableSetDrop:
		def = waitableSetDropHostFunc(in)

	case binary.CanonKindWaitableJoin:
		def = waitableJoinHostFunc(in)

	case binary.CanonKindSubtaskDrop:
		def = subtaskDropHostFunc(in)

	// --- Phase 2: streams/futures/error-context
	// (docs/component-model-async-phase2-design.md) -- wired the same way as
	// the MVP async builtins above: a fixed-i32 core func closing over the
	// *Instance, no reflection/WithFunc. See stream_builtins.go/errorcontext.go.
	case binary.CanonKindStreamNew, binary.CanonKindStreamRead, binary.CanonKindStreamWrite,
		binary.CanonKindStreamCancelRead, binary.CanonKindStreamCancelWrite,
		binary.CanonKindStreamDropReadable, binary.CanonKindStreamDropWritable,
		binary.CanonKindFutureNew, binary.CanonKindFutureRead, binary.CanonKindFutureWrite,
		binary.CanonKindFutureCancelRead, binary.CanonKindFutureCancelWrite,
		binary.CanonKindFutureDropReadable, binary.CanonKindFutureDropWritable,
		binary.CanonKindStreamForward, binary.CanonKindFutureForward:
		var serr error
		def, serr = streamFutureCanonHostFunc(comp, in, canon, coreMemTarget, coreFuncTarget)
		if serr != nil {
			return hostFuncDef{}, "", serr
		}

	case binary.CanonKindErrorContextNew:
		memMod, _, enc, merr := canonMemoryAndRealloc(canon, coreMemTarget, coreFuncTarget)
		if merr != nil {
			return hostFuncDef{}, "", merr
		}
		def = errorContextNewHostFunc(in, memMod, enc)

	case binary.CanonKindErrorContextDebugMessage:
		memMod, reallocFn, enc, merr := canonMemoryAndRealloc(canon, coreMemTarget, coreFuncTarget)
		if merr != nil {
			return hostFuncDef{}, "", merr
		}
		def = errorContextDebugMessageHostFunc(in, memMod, reallocFn, enc)

	case binary.CanonKindErrorContextDrop:
		def = errorContextDropHostFunc(in)

	case binary.CanonKindThreadSpawnRef, binary.CanonKindThreadSpawnIndirect, binary.CanonKindThreadAvailableParallelism:
		// The specification gates these on shared-everything threads, a later
		// proposal its reference implementation does not define either.
		return hostFuncDef{}, "", fmt.Errorf("uses %s, which needs the shared-everything threads proposal; wazy does not implement it", binary.CanonKindName(canon.Kind))

	default:
		return hostFuncDef{}, "", fmt.Errorf("references a canon of kind %#x, which does not produce a core func", canon.Kind)
	}

	return def, wasiCall, nil
}

// canonExportName is the export name buildMergedCanonHostModule gives the i-th
// canon func packed into a group's shared host module. Stable within a build so
// the passthrough shim can import each func by name.
func canonExportName(i int) string { return fmt.Sprintf("f%d", i) }

// canonGroupKey is the COMPONENT-CONSTANT resolver key under which core instance
// k's merged canon host module is registered in keyToInst. Using a stable key
// for the shim's FromModule (rather than the host module's per-instantiation
// global name) keeps the group's passthrough-shim bytes identical every
// instantiation, so the compile cache hits instead of recompiling the shim.
func canonGroupKey(k int) string { return fmt.Sprintf("wazy:canon-group/%d", k) }

// buildMergedCanonHostModule instantiates ONE Go host module named privateName
// exporting every def in defs (func i under canonExportName(i) = "f<i>"),
// instead of a separate module per canon func. All canon funcs of one inline-
// export group share a module this way, cutting the per-canon builder + compile
// + instantiate + sys.Context down to one per group.
func buildMergedCanonHostModule(ctx context.Context, r wazy.Runtime, privateName string, defs []hostFuncDef) (api.Module, error) {
	b := r.NewHostModuleBuilder(privateName)
	for i, def := range defs {
		b = b.NewFunctionBuilder().WithGoModuleFunction(def.fn, def.params, def.results).Export(canonExportName(i))
	}
	hostMod, err := b.Instantiate(ctx)
	if err != nil {
		return nil, fmt.Errorf("instantiate private host func module %q (%d canon func(s)): %w", privateName, len(defs), err)
	}
	return hostMod, nil
}

// buildCanonHostModule builds a single-func private host module for one canon,
// exporting it as "f" (the isolated-canon shape the canonMods path and tests
// use). The graph's inline-export loop instead uses computeCanonHostFunc +
// buildMergedCanonHostModule to pack a whole group's canon funcs into one module.
func buildCanonHostModule(
	ctx context.Context, r wazy.Runtime, comp *binary.Component, cfg *config, resources *handleTable, in *Instance,
	canon binary.Canon, neededTypes map[string]map[string]coreFuncSig, groupNames []string, entryName, privateName string,
	coreMemTarget func(int) (api.Module, error), coreFuncTarget func(int) (api.Module, string, error),
	coreTableTarget func(int) (api.Module, string, error),
) (mod api.Module, exportName string, params, results []api.ValueType, wasiCall string, err error) {
	def, wasiCall, err := computeCanonHostFunc(ctx, r, comp, cfg, resources, in, canon, neededTypes, groupNames, entryName, coreMemTarget, coreFuncTarget, coreTableTarget)
	if err != nil {
		return nil, "", nil, nil, "", err
	}
	b := r.NewHostModuleBuilder(privateName)
	b = b.NewFunctionBuilder().WithGoModuleFunction(def.fn, def.params, def.results).Export("f")
	hostMod, err := b.Instantiate(ctx)
	if err != nil {
		return nil, "", nil, nil, "", fmt.Errorf("instantiate private host func module %q: %w", privateName, err)
	}
	return hostMod, "f", def.params, def.results, wasiCall, nil
}

// canonMemoryAndRealloc resolves a canon lower's own "memory" (CanonOpt kind
// 0x03, a core memory index) and "realloc" (kind 0x04, a core func index)
// options -- when present -- to the real module that provides each, via
// coreMemTarget and coreFuncTarget respectively. These become
// buildHostWrapper's memOverride/reallocOverride (see its doc): per the
// Canonical ABI, they are static choices fixed by the component binary, not
// whichever module happens to directly execute the `call` reaching the host
// func at runtime -- which, in a real wasip2 CLI adapter graph, is often an
// indirect call-table trampoline module with no memory of its own (see this
// file's package doc). A canon with neither option (most resource-only or
// memory-free lowers) returns (nil, nil, nil): buildHostWrapper then falls
// back to the runtime caller, exactly as before this existed.
func canonMemoryAndRealloc(canon binary.Canon, coreMemTarget func(int) (api.Module, error), coreFuncTarget func(int) (api.Module, string, error)) (memMod api.Module, reallocFn api.Function, enc abi.Encoding, err error) {
	for _, opt := range canon.Opts {
		switch opt.Kind {
		case 0x03: // memory
			mod, merr := coreMemTarget(int(opt.Idx))
			if merr != nil {
				return nil, nil, 0, fmt.Errorf("canon lower memory option: %w", merr)
			}
			memMod = mod

		case 0x04: // realloc
			mod, name, rerr := coreFuncTarget(int(opt.Idx))
			if rerr != nil {
				return nil, nil, 0, fmt.Errorf("canon lower realloc option: %w", rerr)
			}
			fn := mod.ExportedFunction(name)
			if fn == nil {
				return nil, nil, 0, fmt.Errorf("canon lower realloc option: core instance %q has no exported function %q", mod.Name(), name)
			}
			i32 := api.ValueTypeI32
			if !sameCoreSig(fn.Definition(), []api.ValueType{i32, i32, i32, i32}, []api.ValueType{i32}) {
				return nil, nil, 0, fmt.Errorf("canonical option `realloc` uses a core function with an incorrect signature")
			}
			reallocFn = fn
		}
	}
	return memMod, reallocFn, canonEncoding(canon), nil
}

// canonEncoding is a canon's string-encoding option: utf8 (0x00, and the
// default), utf16 (0x01) or latin1+utf16 (0x02).
func canonEncoding(canon binary.Canon) abi.Encoding {
	for _, opt := range canon.Opts {
		switch opt.Kind {
		case 0x01:
			return abi.UTF16
		case 0x02:
			return abi.Latin1UTF16
		}
	}
	return abi.UTF8
}

// resourceCanonHostFuncGraph is resourceCanonHostFunc's graph-engine
// counterpart. It builds the exact same fixed-signature host func (see
// resourceCanonHostFunc's doc), keyed by canon.TypeIdx as an opaque tag, but
// tolerates comp.ResolveType failing on canon.TypeIdx with the
// binary.ResolveType-documented "alias exports ... from [an imported]
// instance" gap: unlike simpler fixtures (which only declare
// resource types locally), a real wasip2 CLI adapter's resource canons
// almost always tag a resource type owned by an *imported* WASI interface
// (e.g. wasi:filesystem/types' "descriptor") whose nested type declarations
// this decoder does not retain (see typespace.go's doc) -- a hard
// requirement here would make every such canon unresolvable. The tag itself
// (canon.TypeIdx, or its cfg-translated form -- see effectiveResourceTypeIdx's
// doc) does not depend on resolving the type at all, so this still validates
// when it *can* (a resolvable type that is definitely not a resource fails
// loud, same as resourceCanonHostFunc), and only widens the "can't resolve
// structurally" case from a hard failure to a warning-free best effort.
func resourceCanonHostFuncGraph(comp *binary.Component, cfg *config, in *Instance, resources *handleTable, name string, canon binary.Canon) (hostFuncDef, error) {
	if td, err := comp.ResolveType(canon.TypeIdx); err == nil {
		if _, ok := td.(binary.ResourceDesc); !ok {
			return hostFuncDef{}, fmt.Errorf("component/instance: inline export %q: canon type %d is not a resource type (got %T)", name, canon.TypeIdx, td)
		}
	}
	typeIdx := resourceTag(comp, cfg, canon.TypeIdx)

	switch canon.Kind {
	case 0x02: // resource.new: rep:i32 -> handle:i32
		fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			requireMayLeave(in, "resource.new")
			rep := api.DecodeU32(stack[0])
			stack[0] = api.EncodeU32(resources.NewOwn(typeIdx, rep))
		})
		return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}, nil

	case 0x03: // resource.drop: handle:i32 -> ()
		fn := api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
			requireMayLeave(in, "resource.drop")
			h := api.DecodeU32(stack[0])
			// Own/borrow dispatch BEFORE any destructor lookup (Phase 3): a
			// borrow drop (handleTable.Drop's borrow arm) must never run the
			// resource's dtor -- only the own arm does. Read the rep before
			// dropping so the destructor (if any) can run against it -- an
			// importer dropping an own<R> it received runs the DEFINER's
			// dtor, registered on the shared table by global tag.
			own, ownErr := resources.IsOwn(typeIdx, h)
			var dtor func(context.Context, uint32) error
			var rep uint32
			if ownErr == nil && own {
				dtor = resources.dtorFor(typeIdx)
				if dtor != nil {
					if r, err := resources.Rep(typeIdx, h); err == nil {
						rep = r
					}
				}
			}
			if err := resources.Drop(typeIdx, h); err != nil {
				panic(fmt.Errorf("component/instance: resource.drop (type %d): %w", typeIdx, err))
			}
			if dtor != nil {
				if err := dtor(ctx, rep); err != nil {
					panic(fmt.Errorf("component/instance: resource.drop (type %d): destructor: %w", typeIdx, err))
				}
			}
		})
		return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: nil}, nil

	case 0x04: // resource.rep: handle:i32 -> rep:i32
		fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			h := api.DecodeU32(stack[0])
			rep, err := resources.Rep(typeIdx, h)
			if err != nil {
				panic(fmt.Errorf("component/instance: resource.rep (type %d): %w", typeIdx, err))
			}
			stack[0] = api.EncodeU32(rep)
		})
		return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}, nil

	default:
		return hostFuncDef{}, fmt.Errorf("component/instance: inline export %q: unsupported resource canon kind %#x", name, canon.Kind)
	}
}

// bindImportExportsGraph is bindImportExports's graph-engine counterpart: it
// binds every component-level export exactly the same way (a func export
// directly, an instance export -- the WIT-exports-an-interface shape --
// through its re-export shim), but resolves a core func index via
// coreFuncTarget instead of the flat (coreFuncAliases, numProducedCoreFuncs)
// partition simpler components rely on, since the graph engine's core func
// index space can genuinely interleave alias- and canon-produced entries.
func bindImportExportsGraph(comp *binary.Component, cfg *config, componentFunc func(uint32) (bool, int, aliasTarget, error), coreFuncTarget func(int) (api.Module, string, error), resolve abi.Resolver, compInstances map[int]*Instance) (map[string]*boundExport, map[string]reexposedIface, error) {
	exports := make(map[string]*boundExport, len(comp.Exports))
	// Left nil unless some instance export turns out to be a re-exposal --
	// which is only ever true of a composer's output, never of a component
	// that defines what it exports. See Instance.reexposedInstances.
	var reexposed map[string]reexposedIface
	addReexposed := func(name string, r reexposedIface) {
		if reexposed == nil {
			reexposed = make(map[string]reexposedIface)
		}
		reexposed[name] = r
	}
	for _, exp := range comp.Exports {
		switch exp.ExternType {
		case 0x01: // func
			be, err := bindFuncExportGraph(comp, exp.ExternIndex, componentFunc, coreFuncTarget, resolve, exp.Name, cfg, compInstances)
			if err != nil {
				return nil, nil, err
			}
			exports[exp.Name] = be

		case 0x05: // instance
			owner, err := bindInstanceExportGraph(comp, cfg, exp, componentFunc, coreFuncTarget, resolve, exports, compInstances, addReexposed)
			if err != nil {
				return nil, nil, err
			}
			if owner != nil {
				addReexposed(exp.Name, *owner)
			}

		case 0x03: // type: a component re-exporting its named types (rec-t,
			// var-t, ...) for the WIT interface. No runtime binding -- skip,
			// mirroring the type-import skip. Only func/instance are callable.
			continue

		case ctSortCoreModule, ctSortComponent: // a definition, not running
			// code: whoever instantiates it resolves it through the scope of
			// this instantiation (scope.go), so there is nothing to bind.
			continue

		default:
			return nil, nil, fmt.Errorf("component/instance: export %q is a %s export (sort %#x); only func, instance, type, core module and component exports are supported", exp.Name, ctSortDesc(exp.ExternType), exp.ExternType)
		}
	}
	return exports, reexposed, nil
}

// reexposeWholeInstance binds exp, an export of an instance this component
// instantiated from a component with code of its own -- `(export "E"
// (instance $i))` -- as the interface E whose members are $i's exports:
// each of sub's func exports f becomes "E#f", re-exposed exactly as a func
// alias of it would be. An instance with exports of its own interfaces
// would make E an interface of interfaces, which an Instance's flat
// "iface#member" keys do not express (and no WIT world can have), so that
// is refused rather than flattened.
//
// The record it returns names sub's top level (name "") as what E really
// is, so a further composition lining E's resources up finds them where
// sub defines them.
func reexposeWholeInstance(exp binary.Export, sub *Instance, exports map[string]*boundExport, addReexposed func(string, reexposedIface)) *reexposedIface {
	for name, be := range sub.exports {
		exports[instanceExportKey(exp.Name, name)] = reexposedSubExport(sub, be, name)
	}
	// An interface sub exports is one nested in E, filed under "E#iface"
	// ("E#iface#member" for its members, just above): record who defines
	// it, as for an interface re-exposed on its own -- the deepest owner,
	// for one sub only re-exposes in turn.
	for name, r := range sub.reexposedInstances {
		addReexposed(instanceExportKey(exp.Name, name), r)
	}
	if sub.comp != nil {
		for _, e := range sub.comp.Exports {
			if _, deeper := sub.reexposedInstances[e.Name]; e.ExternType == 0x05 && !deeper {
				addReexposed(instanceExportKey(exp.Name, e.Name), reexposedIface{owner: sub, name: e.Name})
			}
		}
	}
	return &reexposedIface{owner: sub}
}

// reexposedSubExport prepares a nested sub-Instance's already-bound export to
// be re-exposed as one of the OUTER component's own exports -- either through a
// func alias naming it (bindFuncExportGraph) or as one member of an instance
// alias projecting sub's whole interface (bindInstanceExportGraph). subKey is
// the key the export is filed under in SUB's own exports map, which is what
// the owner must later be asked for it by (see boundExport.homeName).
//
// The re-exposed export still belongs to sub in every way that matters at call
// time -- its async runtime state, its syncImplicit task, its handle table and
// resource tags, and the TypeSpace its signature's type indices are drawn from
// are all sub's, not the re-exposing component's; boundExport.home's doc lists
// them one by one. Recording (sub, subKey) ON the boundExport is what lets that
// fact travel with it through any number of further composition levels, so
// every consumer (invoke, and delegatingHostImport/guestAsyncTarget through
// ownerOf) reaches the definer directly instead of re-deriving it.
//
// Copy, never mutate the shared be, so sub's own exports map -- and any OTHER
// alias chain reusing the same be -- is unaffected. Only set home when it isn't
// already set: a MULTI-level re-export (sub's own export was itself bound by
// re-exporting one of ITS children) must keep pointing at the deepest true
// owner, and subKey must then stay that deepest owner's key too.
//
// Unconditional, where an earlier version copied only for the shapes whose
// breakage had been observed -- an async lift, a stackful lift, or a sync lift
// on a sub with syncTaskNeeded (trap-if-block-and-sync's poll-is-fine,
// wast:300, reached through exactly the $Tester -> alias -> $D shape) -- so
// that a plain sync lift stayed allocation-free. That gate was wrong for the
// one shape composers emit most: a wrapper re-exposing a plain sync lift, then
// composed AGAIN as a provider. The second composition hands the INNER
// component's boundExport to delegatingHostImport, which without a home
// resolves the inner component's type indices against the WRAPPER's much
// smaller TypeSpace and fails instantiation outright ("type index N not
// found") before any guest code runs, and would mint the inner component's
// own<R>/borrow<R> handles in the wrapper's empty table. The replacement cost
// is one struct copy per re-exposed export at BIND time; nothing on the call
// path reads anything it did not read before.
func reexposedSubExport(sub *Instance, be *boundExport, subKey string) *boundExport {
	if be.home == nil {
		homeBE := *be
		homeBE.home, homeBE.homeName = sub, subKey
		return &homeBE
	}
	return be
}

// ownerOf returns the *Instance that DEFINES be plus the export key be is filed
// under THERE: (be.home, be.homeName) when be was re-exposed out of a deeper
// instance, and the (fallback, key) pair the caller found it under otherwise.
// See boundExport.home.
//
// Every caller about to invoke a boundExport on an Instance, or to mint and
// reduce its resource handles, routes through this. Reaching a re-exposed
// export through the component that re-exposed it runs the call against a
// component holding none of the state the call needs, and the failure is not a
// clean one: a wrapper's TypeSpace does not contain the inner component's type
// indices at all, and its handle table has no tag for the inner component's
// resources.
func ownerOf(be *boundExport, fallback *Instance, key string) (*Instance, string) {
	if be.home != nil {
		return be.home, be.homeName
	}
	return fallback, key
}

// resolveFuncAliasInstance resolves a func alias's instance operand to the
// sub-Instance holding the aliased export, plus the key that export is filed
// under THERE.
//
// at.instIdx is a raw component-instance INDEX SPACE slot, and that space has
// four producers (see resolveInstanceArgTarget), only one of which is an
// instance DEFINITION. compInstances is keyed by definition slots alone, so the
// direct lookup misses for the two shapes a composer actually emits on top of a
// definition:
//
//	(alias export $p "iface" (instance $g))   ;; $g: an alias-produced slot
//	(alias export $g "f" (func $f))           ;; a FUNC alias off THAT alias
//
// and, equivalently, an `(export "E" (instance N))`-produced slot. Resolving
// the operand the way the instance-arg side already does yields the base
// definition plus the projection, and a projected member lives in the base's
// flat exports under its "iface#member" key (buildInstanceExportIndex) -- so
// the answer is that base and that key. A projection of more than one level
// reaches an interface nested in an exported instance, filed under the path of
// names leading to it ("E#iface#member", see reexposeWholeInstance).
//
// The definition-slot fast path comes first so every shape that already worked
// keeps resolving byte-identically, error text included.
//
// A nil *Instance means the operand does not name a local instance at all --
// an import, or something resolveInstanceArgTarget will not follow (an `alias
// outer`, a malformed chain). Every caller's existing diagnostic ("resolves to
// an imported func", or the imported-instance lookup) already says the right
// thing there, so say nothing and let it.
func resolveFuncAliasInstance(comp *binary.Component, at aliasTarget, compInstances map[int]*Instance) (*Instance, string) {
	if sub, ok := compInstances[int(at.instIdx)]; ok {
		return sub, at.name
	}
	tgt, err := resolveInstanceArgTarget(comp, at.instIdx)
	if err != nil || tgt.imported {
		return nil, ""
	}
	sub, ok := compInstances[int(tgt.spaceIdx)]
	if !ok {
		return nil, ""
	}
	if len(tgt.projection) == 0 {
		return sub, at.name
	}
	// An interface nested in an exported instance is filed under the path of
	// names leading to it (reexposeWholeInstance), so any depth is one key.
	return sub, instanceExportKey(strings.Join(tgt.projection, "#"), at.name)
}

// bindFuncExportGraph is bindFuncExport's graph-engine counterpart -- see
// bindImportExportsGraph.
//
// cfg may be nil (a unit test's): it supplies the CompileCache the ABI
// metadata is cached in, and the components supplied for component imports,
// one of which may be a shim an alias sees through (funcAliasSource).
func bindFuncExportGraph(comp *binary.Component, funcIdx uint32, componentFunc func(uint32) (bool, int, aliasTarget, error), coreFuncTarget func(int) (api.Module, string, error), resolve abi.Resolver, diagName string, cfg *config, compInstances map[int]*Instance) (*boundExport, error) {
	var abiCache *CompileCache
	if cfg != nil {
		abiCache = cfg.compileCache
	}
	if name, ok := importedFunc(comp, funcIdx); ok {
		if be, ok := delegatedExport(cfg, mkImportKey(name, "")); ok {
			return be, nil
		}
	}
	isLift, liftCanonIdx, at, err := componentFunc(funcIdx)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q: %w", diagName, err)
	}
	if !isLift {
		// A func alias to a nested component instance we recursively
		// instantiated (the fused-adapter shape): re-expose that sub-Instance's
		// already-bound export directly. It stays valid because the sub-Instance
		// is held in subInstances and closed with this one. The alias's instance
		// operand need not be a definition -- it can be an alias of its own, or
		// an export-produced slot -- so it is resolved through
		// resolveFuncAliasInstance rather than looked up in compInstances (keyed
		// by definition slots) directly.
		if sub, key := resolveFuncAliasInstance(comp, at, compInstances); sub != nil {
			if be, ok := sub.exports[key]; ok {
				return reexposedSubExport(sub, be, key), nil
			}
			return nil, fmt.Errorf("component/instance: export %q: nested component instance %d has no export %q", diagName, at.instIdx, key)
		}
		// An inline-export instance or a pure re-export shim's is never
		// instantiated: the export IS a func of this component, so bind that.
		src, ok, err := funcAliasSource(comp, cfg, at)
		if err != nil {
			return nil, fmt.Errorf("component/instance: export %q: %w", diagName, err)
		}
		if ok {
			return bindFuncExportGraph(comp, src, componentFunc, coreFuncTarget, resolve, diagName, cfg, compInstances)
		}
		if tgt, err := resolveInstanceArgTarget(comp, at.instIdx); err == nil && tgt.imported {
			if be, ok := delegatedExport(cfg, mkImportKey(importPath(tgt), at.name)); ok {
				return be, nil
			}
		}
		return nil, fmt.Errorf("component/instance: export %q resolves to an imported func rather than a lift; only lifted funcs may be exported", diagName)
	}
	canon := comp.Canons[liftCanonIdx]
	// isAsyncLift is CanonOpt kind 0x06 (async): decoded fully since Phase 0,
	// but only the async+callback combination has a runtime this phase --
	// see the isAsyncLift branch below, after the core func/postReturn/
	// realloc options (identical for both shapes) are resolved.
	isAsyncLift := false
	for _, opt := range canon.Opts {
		if opt.Kind == 0x06 {
			isAsyncLift = true
			break
		}
	}
	td, err := comp.ResolveType(canon.TypeIdx)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q lift references type %d: %w", diagName, canon.TypeIdx, err)
	}
	fd, ok := td.(binary.FuncDesc)
	if !ok {
		return nil, fmt.Errorf("component/instance: export %q lift type %d is not a func type (got %T)", diagName, canon.TypeIdx, td)
	}

	mod, name, err := coreFuncTarget(int(canon.CoreFuncIdx))
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q lifts %w", diagName, err)
	}

	postReturnName, err := resolvePostReturnFuncGraph(canon, coreFuncTarget, mod)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q: %w", diagName, err)
	}

	reallocMod, reallocName, err := resolveReallocFuncGraph(canon, coreFuncTarget, mod)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q: %w", diagName, err)
	}

	callbackName, err := resolveCallbackFuncGraph(canon, coreFuncTarget, mod)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q: %w", diagName, err)
	}

	// The lift's memory option, when it has one, names the memory its
	// strings and lists live in, which need not be the core func's module's:
	// concat.wast's map forwarders lift a func of a memoryless module over
	// another module's memory.
	memMod := mod
	for _, opt := range canon.Opts {
		if opt.Kind == 0x03 && cfg != nil && cfg.coreMem != nil {
			if memMod, err = cfg.coreMem(int(opt.Idx)); err != nil {
				return nil, fmt.Errorf("component/instance: export %q: memory option: %w", diagName, err)
			}
		}
	}

	be := &boundExport{mod: mod, memMod: memMod, funcName: name, fd: fd, postReturnFuncName: postReturnName, reallocFuncName: reallocName, reallocMod: reallocMod, enc: canonEncoding(canon)}
	switch {
	case isAsyncLift && callbackName != "":
		be.asyncCallback = true
		be.callbackFuncName = callbackName
	case isAsyncLift && callbackName == "":
		// Async without a callback is the STACKFUL lift's async-no-callback
		// sub-shape (docs/component-model-async-stackful-design.md §0/§9):
		// the core func returns nothing, and results flow through the
		// task.return builtin -- routed through invokeStackful/
		// startStackfulExportTask instead of the plain sync path.
		be.stackful, be.stackfulAsyncOpts = true, true
	case !isAsyncLift && fd.Async:
		// A sync (no `async` canon opt) lift of an async-TYPED func is the
		// STACKFUL lift's sync-opts sub-shape: results are lifted straight
		// from the flat core results and the runtime calls task.return_
		// itself (~2158-2159) -- every stackful conformance suite exercises
		// this shape.
		be.stackful = true
	}
	finalizeBoundExport(be, resolve, abiCache, comp, funcIdx)
	return be, nil
}

// importedFunc reports the import name when funcIdx is, or exports, a func
// this component imports.
func importedFunc(comp *binary.Component, funcIdx uint32) (string, bool) {
	for !u32.OutOfRange(funcIdx, len(comp.ComponentFuncSpace)) {
		switch e := comp.ComponentFuncSpace[funcIdx]; e.Kind {
		case binary.ComponentFuncFromImport:
			return comp.Imports[e.Import].Name, true
		case binary.ComponentFuncFromExport:
			funcIdx = comp.Exports[e.Export].ExternIndex
		default:
			return "", false
		}
	}
	return "", false
}

// importPath is the interface name the funcs of an imported instance, or of
// an instance nested in one, are registered under in cfg.imports.
func importPath(tgt instanceArgTarget) string {
	if len(tgt.projection) == 0 {
		return tgt.importName
	}
	return tgt.importName + "#" + strings.Join(tgt.projection, "#")
}

// delegatedExport is the export a func this component imports re-exposes,
// when the import is a delegate to a lift of another instance in the
// composition: re-exporting it exports that lift, run by its owner.
func delegatedExport(cfg *config, key importKey) (*boundExport, bool) {
	if cfg == nil {
		return nil, false
	}
	hi, ok := cfg.imports[key]
	if !ok || hi.asyncTarget == nil {
		return nil, false
	}
	t := hi.asyncTarget
	return reexposedSubExport(t.sub, t.be, t.exportName), true
}

// reexportDelegatedInstance exports, as the interface name, the funcs of an
// instance this component imports under path, when every one is a delegate
// to a lift of another instance in the composition (delegatedExport). ok is
// false when the instance has no funcs registered at all.
func reexportDelegatedInstance(cfg *config, name, path string, exports map[string]*boundExport) (ok bool, err error) {
	if cfg == nil {
		return false, nil
	}
	iface := mkImportKey(path, "").iface
	for key := range cfg.imports {
		if key.iface != iface || key.name == "" {
			continue
		}
		be, delegated := delegatedExport(cfg, key)
		if !delegated {
			return false, fmt.Errorf("component/instance: export %q re-exports the imported instance %q, whose func %q the host supplies; only a func of another component in the composition can be re-exported", name, path, key.name)
		}
		exports[instanceExportKey(name, key.name)] = be
		ok = true
	}
	return ok, nil
}

// funcAliasSource sees through an alias of a func export of an instance
// this component never instantiates -- one it builds from its own items with
// inline exports, or one of a pure re-export shim, which has nothing to
// instantiate -- to the func of this component the export is: the inline
// export's item, or what was passed for the shim import the export
// re-exports. ok is false when at's instance is neither.
func funcAliasSource(comp *binary.Component, cfg *config, at aliasTarget) (funcIdx uint32, ok bool, err error) {
	localIdx, isDef := componentInstanceDef(comp, at.instIdx)
	if !isDef {
		return 0, false, nil
	}
	inst := comp.Instances[localIdx]
	if inst.Kind == 0x01 { // inline exports
		for _, x := range inst.Exports {
			if x.Name == at.name && x.Sort == 0x01 {
				return x.SortIdx, true, nil
			}
		}
		return 0, false, nil
	}
	nested, err := resolveComponentDef(comp, cfg, inst.ComponentIdx)
	if err != nil || validateShimComponent(nested) != nil {
		return 0, false, nil
	}
	for _, ex := range nested.Exports {
		if ex.Name != at.name || ex.ExternType != 0x01 {
			continue
		}
		imports := shimFuncImportNames(nested)
		if u32.OutOfRange(ex.ExternIndex, len(imports)) {
			return 0, false, fmt.Errorf("shim export %q: func index %d out of range of the shim's %d func import(s)", at.name, ex.ExternIndex, len(imports))
		}
		for _, a := range inst.Args {
			if a.Name == imports[ex.ExternIndex] && a.Sort == 0x01 {
				return a.SortIdx, true, nil
			}
		}
		return 0, false, fmt.Errorf("shim export %q re-exports the shim's import %q, which no func instantiate-arg supplies", at.name, imports[ex.ExternIndex])
	}
	return 0, false, nil
}

// uninstantiatedInstance reports the definition of the instance tgt denotes
// when it is one funcAliasSource sees through: an inline bundle (shim nil), or
// an instance of the pure re-export shim shim.
func uninstantiatedInstance(comp *binary.Component, cfg *config, byIdx map[int]*Instance, tgt instanceArgTarget) (def *binary.Instance, shim *binary.Component, ok bool) {
	d, ok := componentInstanceDef(comp, tgt.spaceIdx)
	if !ok || len(tgt.projection) > 0 {
		return nil, nil, false
	}
	def = &comp.Instances[d]
	if def.Kind == 0x01 {
		return def, nil, true
	}
	if _, done := byIdx[int(tgt.spaceIdx)]; done || def.Kind != 0x00 {
		return nil, nil, false
	}
	shim, err := resolveComponentDef(comp, cfg, def.ComponentIdx)
	if err != nil || validateShimComponent(shim) != nil {
		return nil, nil, false
	}
	return def, shim, true
}

// resolvePostReturnFuncGraph is resolvePostReturnFunc's graph-engine
// counterpart, preserving the same cross-instance safety check (a
// post-return func must target the same core instance/module as the lift's
// own core func) via api.Module identity rather than an instance index
// comparison.
func resolvePostReturnFuncGraph(canon binary.Canon, coreFuncTarget func(int) (api.Module, string, error), liftMod api.Module) (string, error) {
	for _, opt := range canon.Opts {
		if opt.Kind != 0x05 { // post-return
			continue
		}
		mod, name, err := coreFuncTarget(int(opt.Idx))
		if err != nil {
			return "", fmt.Errorf("post-return %w", err)
		}
		if mod != liftMod {
			return "", fmt.Errorf("post-return core func targets a different core instance than the lift's own core func; cross-instance post-return is not supported")
		}
		return name, nil
	}
	return "", nil
}

// resolveReallocFuncGraph resolves the canon lift's realloc option (CanonOpt
// kind 0x04) to its target module and core export name, mirroring
// resolvePostReturnFuncGraph except that -- unlike post-return/callback --
// the realloc option's target is legally allowed to live on a DIFFERENT core
// instance than the lift's own core func: the ABI only requires realloc grow/
// allocate in the same memory object the lift's params are lowered into
// (memoryBytesOf(be.mod), which already resolves cross-instance for an
// IMPORTED memory), not that it be co-located with the core func itself. The
// `cross-abi-calls` suite's $C puts memory+realloc on a dedicated $Memory
// core instance and only imports (not re-exports) the memory into $Core,
// which hosts the lift's own core func -- see
// docs/component-model-async-final3-fable.md Feature 2.
//
// Returns (nil, "", nil) when the lift declares no realloc option (the
// caller then falls back to be.mod/"cabi_realloc"). Returns (nil, name, nil)
// -- reallocMod nil -- for the common same-instance case, so
// finalizeBoundExport's be.mod fallback is exercised unchanged. Only returns
// a non-nil mod when the option's target genuinely differs from liftMod.
func resolveReallocFuncGraph(canon binary.Canon, coreFuncTarget func(int) (api.Module, string, error), liftMod api.Module) (api.Module, string, error) {
	for _, opt := range canon.Opts {
		if opt.Kind != 0x04 { // realloc
			continue
		}
		mod, name, err := coreFuncTarget(int(opt.Idx))
		if err != nil {
			return nil, "", fmt.Errorf("realloc %w", err)
		}
		if mod == liftMod {
			mod = nil // same-instance: keep the be.mod fallback (status quo)
		}
		return mod, name, nil
	}
	return nil, "", nil
}

// resolveCallbackFuncGraph resolves an async lift's callback option
// (CanonOpt kind 0x07) to its core export name, mirroring
// resolvePostReturnFuncGraph/resolveReallocFuncGraph exactly (same
// same-core-instance requirement -- invokeAsyncCallback calls be.callbackFn
// on be.mod, so a callback targeting a different core instance would need
// cross-instance calling this package doesn't support). Returns "" when the
// lift declares no callback option (a stackful async lift, or a sync lift).
func resolveCallbackFuncGraph(canon binary.Canon, coreFuncTarget func(int) (api.Module, string, error), liftMod api.Module) (string, error) {
	for _, opt := range canon.Opts {
		if opt.Kind != 0x07 { // callback
			continue
		}
		mod, name, err := coreFuncTarget(int(opt.Idx))
		if err != nil {
			return "", fmt.Errorf("callback %w", err)
		}
		if mod != liftMod {
			return "", fmt.Errorf("callback core func targets a different core instance than the lift's own core func; cross-instance callback is not supported")
		}
		return name, nil
	}
	return "", nil
}

// numImportedInstances counts the component's instance imports (extern sort
// 0x05) -- the entries that lead the component instance index space in every
// binary wit-component or componentize-py emits.
func numImportedInstances(comp *binary.Component) int {
	n := 0
	for _, im := range comp.Imports {
		if im.ExternType == 0x05 {
			n++
		}
	}
	return n
}

// componentInstanceDef resolves a component-level instance index to the index
// in comp.Instances of the instance DEFINITION it names, following the alias
// an `(export "x" (instance N))` introduces.
//
// It prefers the decoder's ComponentInstanceSpace, which records the real
// cross-section declaration order (imports, definitions, aliases AND exports
// -- see componentinstancespace.go). A hand-built Component has no such space,
// so it falls back to the flat [imports] ++ [definitions] arithmetic that was
// this package's only model before the space existed; that shape is exactly
// what a hand-built fixture has.
//
// ok is false when the index names an imported instance, an alias this
// decoder does not resolve structurally, or nothing at all.
func componentInstanceDef(comp *binary.Component, idx uint32) (int, bool) {
	if len(comp.ComponentInstanceSpace) > 0 {
		return comp.ResolveComponentInstance(idx)
	}
	localIdx := int(idx) - numImportedInstances(comp)
	if localIdx < 0 || localIdx >= len(comp.Instances) {
		return 0, false
	}
	return localIdx, true
}

// componentInstanceSpaceIndices is componentInstanceDef's inverse: entry i is
// the component instance index space slot comp.Instances[i] occupies. That is
// the index other definitions (an instance-sort instantiate-arg, an
// export/alias target) name it by, so it is the key instantiateNestedInstances
// tracks sub-Instances under.
func componentInstanceSpaceIndices(comp *binary.Component) []int {
	out := make([]int, len(comp.Instances))
	if len(comp.ComponentInstanceSpace) > 0 {
		for i := range out {
			out[i] = -1
		}
		for spaceIdx, e := range comp.ComponentInstanceSpace {
			if e.Kind == binary.ComponentInstanceFromDefinition && !u32.OutOfRange(e.Instance, len(out)) {
				out[e.Instance] = spaceIdx
			}
		}
		return out
	}
	base := numImportedInstances(comp)
	for i := range out {
		out[i] = base + i
	}
	return out
}

// resolveComponentDef resolves an index in comp's COMPONENT index space to
// the component definition it names, in cfg's scope (scope.go): one of comp's
// own section-4 nested components or an enclosing component's, or what the
// instantiation supplied for a component import or an instance exports.
//
// cfg may be nil at a bind-time site that only needs a nested component's
// static shape; anything an instantiation supplies is then simply
// unresolvable, which is the correct (and previously the only) answer there.
func resolveComponentDef(comp *binary.Component, cfg *config, idx uint32) (*binary.Component, error) {
	cv, err := cfg.scopeFor(comp).component(idx)
	return cv.def, err
}

// bindInstanceExportGraph is bindInstanceExport's graph-engine counterpart --
// identical resolution of the re-export-shim shape (see host_import.go's
// doc), but calling bindFuncExportGraph for each member.
//
// It returns a non-nil reexposedIface exactly when exp turns out to RE-EXPOSE
// an interface some nested instance defines, rather than to publish one this
// component defines itself -- the record Instance.reexposedInstances is built
// from. Returned rather than written into a map the caller owns because there
// is at most one record per call, and because the common answer is "none".
func bindInstanceExportGraph(comp *binary.Component, cfg *config, exp binary.Export, componentFunc func(uint32) (bool, int, aliasTarget, error), coreFuncTarget func(int) (api.Module, string, error), resolve abi.Resolver, exports map[string]*boundExport, compInstances map[int]*Instance, addReexposed func(string, reexposedIface)) (*reexposedIface, error) {
	// An instance export naming an instance ALIAS re-exposes an INTERFACE of a
	// nested instance this component instantiated: `(alias export $sub "X"
	// (instance $g))` + `(export "E" (instance $g))`, which is how a composed
	// component republishes its consumer half's world exports (componentize-py
	// output composed by wasm-tools/wac has exactly this shape). Nothing is
	// instantiated by the alias itself -- $sub already is -- so this is a
	// re-keying of $sub's "X#member" family onto this component's "E#member",
	// the instance-export counterpart of bindFuncExportGraph's func-alias arm.
	//
	// A projection-free index (a plain definition, or the alias an
	// `(export "E" (instance N))` introduces) is the pre-existing shim shape
	// and falls through to the resolution below; a resolution failure does
	// too, so the diagnostics there stay the ones callers already know.
	tgt, terr := resolveInstanceArgTarget(comp, exp.ExternIndex)
	if terr == nil && tgt.imported {
		if ok, err := reexportDelegatedInstance(cfg, exp.Name, importPath(tgt), exports); ok || err != nil {
			return nil, err
		}
	}
	if terr == nil && !tgt.imported && len(tgt.projection) == 0 {
		if sub, ok := compInstances[int(tgt.spaceIdx)]; ok {
			return reexposeWholeInstance(exp, sub, exports, addReexposed), nil
		}
	}
	if terr == nil && len(tgt.projection) > 0 {
		if tgt.imported {
			return nil, fmt.Errorf("component/instance: export %q references instance %d, which aliases the export %q of the IMPORTED instance %q; an imported instance has no instance-typed exports in this runtime", exp.Name, exp.ExternIndex, tgt.projection[0], tgt.importName)
		}
		// An interface nested in a sub-Instance's exported instance is filed
		// under the path of names leading to it, joined by "#" (see
		// reexposeWholeInstance), so a projection of any depth is one key.
		key := strings.Join(tgt.projection, "#")
		sub, ok := compInstances[int(tgt.spaceIdx)]
		if !ok {
			return nil, fmt.Errorf("component/instance: export %q references instance %d, which projects the export %q of instance definition %d; that definition was never instantiated", exp.Name, exp.ExternIndex, key, tgt.spaceIdx)
		}
		// Record who really owns the interface BEFORE looking its members up,
		// so a types-only interface -- which has no members at all, and so
		// returns early below -- is recorded too. That is the whole reason
		// this record exists separately from boundExport.home: a record- or
		// resource-only interface produces no boundExport for home to ride on,
		// yet a further composition still has to line its resources up against
		// the definer. Chase sub's own record first, so a chain of wrappers
		// resolves to the deepest owner in one lookup rather than N.
		owner := &reexposedIface{owner: sub, name: key}
		if r, ok := sub.reexposedInstances[owner.name]; ok {
			*owner = r
		}
		members, ok := sub.instanceExports[key]
		if !ok {
			// A types-only interface has no func members to re-expose; see the
			// matching arm in instantiateNestedInstances.
			if _, deeper := sub.reexposedInstances[key]; deeper || componentExportsInstance(sub.comp, key) {
				return owner, nil
			}
			return nil, fmt.Errorf("component/instance: export %q references instance %d, which projects the export %q of nested instance %d; that instance exports no such instance", exp.Name, exp.ExternIndex, key, tgt.spaceIdx)
		}
		for member, entry := range members {
			// entry.name is the key the member is filed under in SUB's own
			// exports map, which is what its owner must be asked for it by --
			// not the "E#member" key this component files it under here.
			exports[instanceExportKey(exp.Name, member)] = reexposedSubExport(sub, entry.be, entry.name)
		}
		return owner, nil
	}

	// The component-level "instance" sort index space is NOT simply
	// [imported instances] ++ [comp.Instances]: per Binary.md, "all exports
	// (of all sorts) introduce a new index that aliases the exported
	// definition", so every instance export the binary declares shifts the
	// index of every LATER instance definition. wit-component emits exactly
	// that interleaving -- `(instance ...) (export ...) (instance ...)
	// (export ...)` -- for a component with more than one exported
	// interface, which a real componentize-py CPython component has. The
	// decoder's ComponentInstanceSpace records the true declaration order
	// (see componentinstancespace.go); componentInstanceDef reads it, falling
	// back to the flat arithmetic only for a hand-built Component that has no
	// index space at all.
	localIdx, ok := componentInstanceDef(comp, exp.ExternIndex)
	if !ok {
		if !u32.OutOfRange(exp.ExternIndex, len(comp.ComponentInstanceSpace)) &&
			comp.ComponentInstanceSpace[exp.ExternIndex].Kind == binary.ComponentInstanceFromImport {
			return nil, fmt.Errorf("component/instance: export %q references instance %d, which is an imported instance re-exported directly; unsupported", exp.Name, exp.ExternIndex)
		}
		if len(comp.ComponentInstanceSpace) == 0 && int(exp.ExternIndex) < numImportedInstances(comp) {
			return nil, fmt.Errorf("component/instance: export %q references instance %d, which is an imported instance re-exported directly; unsupported", exp.Name, exp.ExternIndex)
		}
		return nil, fmt.Errorf("component/instance: export %q references instance %d, out of range of %d imported + %d locally-instantiated instance(s)", exp.Name, exp.ExternIndex, numImportedInstances(comp), len(comp.Instances))
	}
	inst := comp.Instances[localIdx]
	if inst.Kind == 0x01 { // inline exports: no nested component/shim at all
		// The WIT-tooling pattern this exercises (big-interleaving-test.wast's
		// `(instance $types (export "event-kind" (type $driver "event-kind"))
		// ...)`) is a synthetic instance built purely by re-listing existing
		// sort entries -- almost always types, re-exported for external
		// binding-generator consumption, never invoked by any wasm code. Bind
		// only the func members (mirroring bindImportExportsGraph's own
		// ExternType==0x01/0x03 split just above); every other sort (type,
		// value, nested instance, component) is non-callable metadata with
		// nothing to bind, exactly like a plain top-level type re-export.
		for _, member := range inst.Exports {
			if member.Sort != 0x01 { // func
				continue
			}
			diagName := instanceExportKey(exp.Name, member.Name)
			// A member may be this component's own lift or an alias of a
			// nested instance's export -- an instance assembled from what
			// the components it instantiated export -- so bind it with the
			// nested instances in reach.
			be, err := bindFuncExportGraph(comp, member.SortIdx, componentFunc, coreFuncTarget, resolve, diagName, cfg, compInstances)
			if err != nil {
				return nil, err
			}
			exports[diagName] = be
		}
		return nil, nil
	}
	if inst.Kind != 0x00 {
		return nil, fmt.Errorf("component/instance: export %q instance %d is not a component instantiation (kind %#x); inline-export instances are not supported", exp.Name, exp.ExternIndex, inst.Kind)
	}
	// Through the component index space (componentspace.go), and through cfg
	// for a component import: a component supplied for one may be a pure
	// shim too.
	nested, err := resolveComponentDef(comp, cfg, inst.ComponentIdx)
	if err != nil {
		return nil, fmt.Errorf("component/instance: export %q instance %d: %w", exp.Name, exp.ExternIndex, err)
	}
	if err := validateShimComponent(nested); err != nil {
		return nil, fmt.Errorf("component/instance: export %q: nested component %d: %w; a more complex nested component is out of scope for this milestone", exp.Name, inst.ComponentIdx, err)
	}

	argByName := make(map[string]binary.InstantiateArg, len(inst.Args))
	for _, a := range inst.Args {
		argByName[a.Name] = a
	}
	shimFuncImports := shimFuncImportNames(nested)

	for _, member := range nested.Exports {
		diagName := instanceExportKey(exp.Name, member.Name)
		if member.ExternType != 0x01 { // func
			// A non-func member of an exported interface is a type/value/
			// instance re-export -- e.g. wasi:http/incoming-handler re-exports
			// the incoming-request and response-outparam resource types it
			// `use`s from wasi:http/types. These are non-callable metadata, so
			// skip them; only func members become boundExports.
			continue
		}
		if u32.OutOfRange(member.ExternIndex, len(shimFuncImports)) {
			return nil, fmt.Errorf("component/instance: %s: func index %d out of range of the shim's %d func import(s)", diagName, member.ExternIndex, len(shimFuncImports))
		}
		importName := shimFuncImports[member.ExternIndex]
		arg, ok := argByName[importName]
		if !ok {
			return nil, fmt.Errorf("component/instance: %s: shim import %q has no matching instantiate-arg", diagName, importName)
		}
		if arg.Sort != 0x01 { // func
			return nil, fmt.Errorf("component/instance: %s: instantiate-arg %q has non-func sort %#x", diagName, importName, arg.Sort)
		}

		// A shim's instantiate-arg funcs are this component's own canon lifts,
		// never nested-instance aliases, so no compInstances are needed here.
		be, err := bindFuncExportGraph(comp, arg.SortIdx, componentFunc, coreFuncTarget, resolve, diagName, cfg, nil)
		if err != nil {
			return nil, err
		}
		exports[diagName] = be
	}
	return nil, nil
}

// resourceTag is the handle table tag of resource type index rt in comp's
// types: in a composition the global id siblings agree on; for an imported
// resource, the tag the host registered for it; for one comp defines, its
// definition index, whichever of its names (the definition, an export) rt is.
func resourceTag(comp *binary.Component, cfg *config, rt uint32) uint32 {
	if canon := cfg.resCanon(); canon != nil {
		return canon(rt)
	}
	if tag := effectiveResourceTypeIdx(comp, cfg, rt); tag != rt {
		return tag
	}
	return comp.ResourceDefIndex(rt)
}
