package instance

import (
	"context"
	"fmt"
	"strings"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/component/abi"
	"github.com/samyfodil/wazy/internal/component/binary"
	"github.com/samyfodil/wazy/internal/u32"
)

// HostFunc is a Go implementation of a component import. It receives the
// lifted component-level argument values and returns the component-level
// result values. Returning an error aborts the guest call that invoked it
// (the error surfaces from the originating Instance.Call).
//
// args is valid only for the duration of the call: the wrapper hands over a
// pooled buffer and reuses it for the next call through this import, exactly
// as wazy hands a core host function the engine's own stack slice. Copy any
// element a HostFunc needs to outlive its return.
type HostFunc func(ctx context.Context, args []abi.Value) ([]abi.Value, error)

// Option configures Instantiate.
type Option func(*config)

// config holds the caller-provided host import implementations, keyed by
// interface name + function name.
type config struct {
	imports map[importKey]*hostImport

	// coreMem resolves this component's core memory index space to the module
	// that holds each memory, once its core instances exist: a canon lift's
	// memory option names one there. Set by instantiateGraph.
	coreMem func(int) (api.Module, error)

	// resourceHooks are invoked with the Instance's *handleTable as soon as
	// it exists (graph.go's instantiateGraph, right after
	// newHandleTable()), letting an Option's host func closures capture a
	// reference to the same table generic lift/lower already threads
	// through -- see withResourcesHook's doc for why a HostFunc sometimes
	// needs this directly instead.
	resourceHooks []func(*handleTable)

	// instanceHooks are handed the root Instance as soon as it exists,
	// before any guest code runs.
	instanceHooks []func(*Instance)

	// closeHooks run once, when the Instance closes.
	closeHooks []func()

	// resourceTags maps (imported interface, exported resource name) --
	// e.g. ("wasi:filesystem/types@0.2.3", "descriptor") -- to the
	// ResourceType tag an Option's own<T>/borrow<T> declarations (WithImport/
	// withImportCustom) use for that same resource. See withResourceTag's
	// doc for why this mapping needs to exist at all.
	resourceTags map[importKey]uint32

	// compileCache, when set via WithCompileCache, is consulted by every
	// embedded-core-module instantiation (instantiateCoreModule,
	// compilecache.go) instead of always recompiling. Nil (the default)
	// preserves the exact prior always-recompile behavior.
	compileCache *CompileCache

	// hostState carries opaque per-instance values a host implementation
	// registered with WithHostState, handed to the Instance at
	// instantiation. It exists because a host that implements a stateful
	// interface (wasi:http's server side is the in-tree example) needs
	// somewhere to hang state that lives exactly as long as one Instance,
	// and cannot add a field to Instance from outside this package.
	hostState map[any]any

	// hostResDtors maps a HOST-provided resource's tag (see resourceTags) to a
	// Go destructor run when the GUEST drops an own<R> of that resource via
	// canon resource.drop -- e.g. an embedder tracking outstanding host objects.
	// Keyed by tag so the drop canon (which resolves the guest's imported
	// resource index to that tag) finds it. Set via withHostResourceDtor.
	hostResDtors map[uint32]func(ctx context.Context, rep uint32) error

	// scope is what this instantiation's core module, component and instance
	// indices name as definitions (scope.go): the root's, over the components
	// supplied for its component imports (scope.supplied, which typeCheck
	// fills from componentImports), set by instantiateGraph; a nested
	// instantiation's -- the scope its component was defined in, and the
	// args it was given -- set by instantiateNestedInstances.
	scope scope

	// componentImports are the component binaries WithComponentImport
	// supplied for the root's component imports, by import name.
	componentImports map[string][]byte

	// nest is what only a nested sub-component of a composition has (see
	// instantiateNestedInstances); nil for the root, or a flat instantiation.
	// It sits behind one pointer, allocated with the nested config, so the
	// config every Instantiate allocates stays small.
	nest *nesting

	// siblings are this instantiation's nested component instances
	// instantiated so far, by component instance index: what a canon lower
	// of one's export delegates to (computeCanonHostFunc).
	siblings map[int]*Instance
}

// nesting is a nested instantiation's share of its config.
type nesting struct {
	// Every sub-instance has its OWN handle table (per the spec -- resource
	// tables are per-instance, so two instances of one component number handles
	// independently); a resource CROSSING a delegating import is transferred by
	// rep (lift_own/lower_own), not by a shared table.
	//
	// resCanon reduces this component's several type indices for one resource
	// (a deftype and its export alias) to a single table tag. importedResDtors
	// maps the table tag of a resource this component imports to the DEFINER's
	// destructor, so this component's resource.drop of an own<R> it received
	// runs that dtor.
	resCanon         func(uint32) uint32
	importedResDtors map[uint32]guestDtor

	// typeCount is the size of this component's type index space: the tags
	// importerTag makes start there, above every type of its own.
	typeCount uint32

	// resourceOrigin is copied onto the resulting Instance's own field of the
	// same name (see its doc on Instance) -- populated by
	// instantiateNestedInstances as it wires each instantiate-arg, tracing a
	// resource this component receives back to the sibling that ultimately
	// defines it.
	resourceOrigin map[uint32]resourceIdentity

	// sched is the *sched every Instance of one composition TREE shares
	// (Phase 3 forced change #1 -- see Instance.sched's doc): the root's, so a
	// sibling's guestTask can be parked and later resumed by ANY instance in
	// the tree's scheduler drive. The root allocates its own.
	sched *sched

	// hostResources is the composition root's handle table: the one the
	// resource hooks are given, and so the one every host func reads and
	// mints its handles in, so a nested component's host imports can move the
	// handles nested in their args and results across (hostHandleTransfer).
	// The root's is its own table.
	hostResources *handleTable
}

// resCanon is the nested instantiation's resource canonicalizer, nil for the
// root.
func (c *config) resCanon() func(uint32) uint32 {
	if c.nest == nil {
		return nil
	}
	return c.nest.resCanon
}

// withHostResourceDtor registers a Go destructor for a host-provided resource,
// run when the guest drops an own<R> of it. tag is the same ResourceType the
// resource's host funcs and withResourceTag use.
func withHostResourceDtor(tag uint32, fn func(ctx context.Context, rep uint32) error) Option {
	return func(c *config) {
		if c.hostResDtors == nil {
			c.hostResDtors = make(map[uint32]func(ctx context.Context, rep uint32) error)
		}
		c.hostResDtors[tag] = fn
	}
}

type importKey struct {
	iface string
	name  string
}

// mkImportKey builds an importKey with the interface name's "@x.y.z" version
// suffix stripped, so host-import matching tolerates the wasi 0.2.x patch
// version a guest was built against. wazy registers one implementation per
// interface; a guest built with a newer wasi crate imports e.g.
// "wasi:io/streams@0.2.12" where the older fixtures import "@0.2.3", but the
// 0.2.x ABI for a given interface is frozen, so they resolve to the same impl.
// All importKey construction (both registration and lookup) goes through here
// so the two sides always agree.
//
// An instance nested in an imported one is keyed by the path of names to it,
// joined by '#' (importPath); each name in it loses its own suffix.
func mkImportKey(iface, name string) importKey {
	if i := strings.IndexByte(iface, '@'); i >= 0 {
		if j := strings.IndexByte(iface[i:], '#'); j >= 0 {
			return mkImportKey(iface[:i]+iface[i+j:], name)
		}
		iface = iface[:i]
	}
	return importKey{iface: iface, name: name}
}

// hostImport is a single registered import: its Go implementation plus the
// WIT parameter and result types the caller declared for it. The types are
// supplied by the caller because the binary decoder does not retain the func
// signatures declared inside an imported instance type (see the package doc).
//
// fn and asyncFn are mutually exclusive: WithImport sets fn (nil asyncFn);
// WithAsyncImport (async_host_import.go) sets asyncFn (nil fn). Which one is
// set must agree with whether the CONSUMING canon lower carries the async
// option -- graph.go's computeCanonHostFunc checks this at bind time and
// fails loud on a mismatch, since calling a sync HostFunc through the async
// calling convention (or vice versa) would silently misinterpret the core
// stack.
type hostImport struct {
	fn      HostFunc
	asyncFn AsyncHostFunc
	params  []binary.TypeDesc
	results []binary.TypeDesc

	// customFD/customResolve, when customFD is non-nil, replace params/results
	// entirely: buildHostWrapper uses this FuncDesc and resolver directly
	// instead of building them via synthFuncDesc. synthFuncDesc's table only
	// has one slot per top-level param/result (see its doc), so it cannot
	// express a genuinely nested composite type -- e.g. list<tuple<string,
	// string>>, where the tuple itself needs its own resolvable type index.
	// wasi.go's withImportCustom is the only caller that sets this; WithImport
	// always leaves it nil.
	customFD      *binary.FuncDesc
	customResolve abi.Resolver

	// enc is the string-encoding of the canon lower this copy was built for.
	enc abi.Encoding

	// asyncTarget, when set, routes an async-lowered call through this
	// import to a GUEST EXPORT of a sibling composition instance instead of
	// a Go AsyncHostFunc (Phase 3 guest<->guest async lower, docs/component-
	// model-async-phase3-design.md §3.1): delegatingHostImport
	// (composition.go/graph.go) sets both fn (the sync arm, unchanged) and
	// asyncTarget on the SAME hostImport, so a sibling's export can be
	// lowered either synchronously or asynchronously depending on what the
	// IMPORTER's own canon lower declares -- graph.go's computeCanonHostFunc
	// picks the arm. asyncFn and asyncTarget are mutually exclusive in
	// practice (a plain WithAsyncImport-registered hostImport never sets
	// asyncTarget, and delegatingHostImport never sets asyncFn), but nothing
	// enforces that beyond call-site discipline -- buildAsyncHostWrapper
	// checks asyncTarget first.
	asyncTarget *guestAsyncTarget

	// delegate marks a composition delegate: fn calls a sibling component's
	// export rather than the embedder's Go func, so the handles it is passed
	// are the sibling's business, not the host table's (hostHandleTransfer).
	delegate bool

	// transfer is set only on buildHostWrapper's own copy of a hostImport
	// whose call moves handles below the top level (hostHandleTransfer); fn
	// is then already wrapped in it, and startDelegatedFromBlocker takes it.
	transfer *hostHandleTransfer

	// Re-entrancy is NOT refused here. A composition delegate that crosses a
	// direct static parent<->child instantiation boundary -- the outer's own
	// local lift handed to a child as a func instantiate-arg, or the outer's
	// own canon lower of a locally-nested child's export -- used to trap with
	// the re-entrancy trap text, because the conformance suite pinned
	// wasmtime's then-current "for now, trap on parent-to-child /
	// child-to-parent" (trap-on-reenter.wast). That suite is gone: the
	// reference dropped may_enter entirely (ComponentInstance has no such
	// field any more, 0 occurrences in definitions.py), and reentrance.wast
	// replaced it, asserting child-to-parent, parent-to-child, mutual
	// recursion, sibling and reentrant-destructor calls all succeed
	// ("Reentrance still doesn't trap"). Entry is now governed only by
	// backpressure and the instance's exclusive lock, both of which park
	// rather than trap, so an async-typed reentrant call waits and a
	// non-async-typed one proceeds. Both delegates are fully wired already,
	// so there is nothing to gate.
}

// guestAsyncTarget names the sibling composition instance/export a lower
// through a delegating import (composition.go's delegatingHostImport)
// ultimately calls into (Phase 3, docs/component-model-async-phase3-design.md
// §3.1). provToImp is the PROVIDER-resource-def -> IMPORTER-type-index
// mapping a handle crossing the call is retagged by; toProvider and
// fromProvider (composition.go) perform that own/borrow crossing for every
// arm, sync and async.
type guestAsyncTarget struct {
	sub        *Instance
	be         *boundExport
	exportName string
	provToImp  func(uint32) (uint32, bool)
	// resolve resolves be's types: the defining component's.
	resolve abi.Resolver

	// borrows says a param holds a borrow, at any depth: the call then
	// mints the provider's borrows scoped to it.
	borrows bool
	// nested holds the provider's types of the params and results holding a
	// handle below the top level, nil when none does. Those cross the
	// importer's table and the provider's in two halves, as the top-level
	// ones do: the importer's wrapper reduces them to reps (nested.guest is
	// left nil here; each wrapper sets its own table on a copy), and
	// toProvider/fromProvider mint and take them in the provider's.
	nested *hostHandleTransfer
}

// importerTransfer is nested, for the importer whose handles live in
// resources.
func (tgt *guestAsyncTarget) importerTransfer(resources *handleTable) *hostHandleTransfer {
	x := *tgt.nested
	x.guest = resources
	return &x
}

// newGuestAsyncTarget returns the target for a delegate to be, sub's export
// under exportName.
func newGuestAsyncTarget(sub *Instance, be *boundExport, exportName string, provToImp func(uint32) (uint32, bool)) *guestAsyncTarget {
	resolve := be.resolve
	if resolve == nil {
		resolve = sub.resolve // a hand-built Instance's exports (instance.go's trivial path)
	}
	tgt := &guestAsyncTarget{sub: sub, be: be, exportName: exportName, provToImp: provToImp, resolve: resolve}
	for _, d := range be.paramTypes {
		if _, ok := d.(binary.BorrowDesc); ok {
			tgt.borrows = true
		}
	}
	params, inParams := nestedHandleTypes(be.paramTypes, resolve)
	results, inResults := nestedHandleTypes(resultDescs(be), resolve)
	if inParams || inResults {
		tgt.nested = &hostHandleTransfer{params: params, results: results, resolve: resolve, tag: provToImp}
		for _, t := range params {
			if t != nil && nestedBorrowIn(t, resolve) {
				tgt.borrows = true
			}
		}
	}
	return tgt
}

func newConfig(opts []Option) *config {
	c := &config{imports: make(map[importKey]*hostImport), resourceTags: make(map[importKey]uint32)}
	for _, o := range opts {
		o(c)
	}
	return c
}

// WithImport registers a Go implementation for a component import. iface is
// the imported interface name (e.g. "test:pkg/host"), name is the function
// name within it (e.g. "log"), and params/results are that function's WIT
// parameter and result types as abi/binary type descriptors (e.g.
// binary.PrimitiveDesc{Prim: "string"}).
func WithImport(iface, name string, fn HostFunc, params, results []binary.TypeDesc) Option {
	return func(c *config) {
		c.imports[mkImportKey(iface, name)] = &hostImport{fn: fn, params: params, results: results}
	}
}

// WithCompileCache opts Instantiate into reusing already-compiled core
// modules from cache instead of recompiling (re-JITting) them on every call.
// Pass the SAME *CompileCache across repeated Instantiate calls for the SAME
// component (and the same Runtime -- see CompileCache's doc for the
// Runtime-pairing rule) to skip redundant compilation of its embedded core
// modules; the first Instantiate against a given component populates the
// cache, later ones hit it.
//
// Omitting this option (the default) preserves the exact prior behavior:
// every Instantiate call recompiles its core modules from scratch.
func WithCompileCache(cache *CompileCache) Option {
	return func(c *config) {
		c.compileCache = cache
	}
}

// withResourcesHook registers hook to run against the Instance's
// *handleTable as soon as it is created (before any host func is invoked).
//
// liftHostArgs/lowerHostResults (this file) resolve an own<T>/borrow<T>
// handle <-> host-rep automatically, but only for a func's top-level
// params/results (resolveHandleArg/allocHandleResult, called once per
// top-level entry) -- see their docs. A HostFunc whose own<T> is nested
// inside a composite result (e.g. wasi:filesystem/preopens.get-directories'
// list<tuple<own<descriptor>,string>>, or wasi:filesystem/types'
// [method]descriptor.open-at's result<descriptor,error-code>) must mint that
// handle itself via resources.NewOwn, since nothing upstream will do it for
// a nested position. Such a HostFunc needs its own reference to the same
// per-Instance table, which does not otherwise exist until instantiation
// begins (well after an Option's closures are built) -- withResourcesHook
// is how it gets one. Used by wasi.go's filesystem host funcs; ordinary
// WithImport-registered funcs never need it.
func withResourcesHook(hook func(*handleTable)) Option {
	return func(c *config) {
		c.resourceHooks = append(c.resourceHooks, hook)
	}
}

// runResourceHooks invokes every hook cfg registered via withResourcesHook
// against resources. Called once per Instantiate, immediately after
// newHandleTable() by the graph engine (graph.go's instantiateGraph).
func runResourceHooks(cfg *config, resources *handleTable) {
	for _, hook := range cfg.resourceHooks {
		hook(resources)
	}
}

// withResourceTag records that the resource named name, exported by
// imported interface iface (e.g. ("wasi:filesystem/types@0.2.3",
// "descriptor")), is the same logical resource an Option's own<T>/
// borrow<T> declarations tag with ResourceType tag.
//
// # Why this mapping has to exist
//
// A resource type has two entirely separate numberings in play at once:
//
//   - The real component binary's own type index (whatever canon.TypeIdx
//     names for a `canon resource.new/drop/rep` core func the GUEST calls
//     directly -- e.g. when its generated bindings drop an owned
//     descriptor handle). This index is specific to one particular .wasm
//     file's type section/alias layout and cannot be known in advance.
//
//   - The caller-chosen ResourceType tag an Option's own<T>/borrow<T>
//     TypeDesc uses (WithImport/withImportCustom): since this package's
//     decoder cannot retain an imported instance type's nested func
//     signatures (see wasi.go's package doc), WithImport's caller supplies
//     the FuncDesc by hand, including a self-chosen, wasm-binary-agnostic
//     resource tag (e.g. wasi.go's wasiOutputStreamResType) -- the SAME
//     tag reused across every host func that mints or resolves a handle
//     for that resource, entirely independent of any one guest binary.
//
// Both numberings key into the very same handleTable (resource.go), which
// cross-checks a handle's minting tag against every later operation's tag
// (mirroring the Canonical ABI's `trap_if(h.rt is not rt)`). Left alone,
// that check trips the moment BOTH numberings touch the same handle: a
// WithImport-registered host func mints an own<descriptor> handle tagged
// with wasi.go's constant, and the guest later drops it via a
// resource.drop canon tagged with the real (unrelated) wasm type index --
// two different numbers naming what both sides intend as the same
// resource. This was invisible until a real guest's compiled glue
// (rustc's wasi_snapshot_preview1 adapter, populating its preopens table)
// actually dropped an owned host-resource handle -- no earlier fixture's
// guest code did.
//
// withResourceTag closes that gap: resourceCanonHostFunc/
// resourceCanonHostFuncGraph, given a resource.new/drop/rep canon, try to
// trace its TypeIdx back to an (iface, name) pair the same way
// importInterfaceName resolves a lowered import's target (only possible
// when the type index names a type-sort alias exporting from an *imported*
// instance -- see effectiveResourceTypeIdx); if that succeeds and iface+
// name is registered here, the REAL wasm-level index is translated to tag
// before touching resources, so both numberings agree. A resource this
// package doesn't recognize (not registered, or genuinely guest-defined,
// e.g. real_adder's own resource type) falls back to the raw TypeIdx
// unchanged -- exactly today's existing, working behavior.
// withImportCustom registers fn under iface/name with a caller-built
// FuncDesc and Resolver, bypassing synthFuncDesc's flat-only synthesis. It
// lives here rather than with any one host implementation because it reaches
// into config's import map.
func withImportCustom(iface, name string, fn HostFunc, fd binary.FuncDesc, resolve abi.Resolver) Option {
	return func(c *config) {
		c.imports[mkImportKey(iface, name)] = &hostImport{fn: fn, customFD: &fd, customResolve: resolve}
	}
}

func withResourceTag(iface, name string, tag uint32) Option {
	return func(c *config) {
		c.resourceTags[mkImportKey(iface, name)] = tag
	}
}

// effectiveResourceTypeIdx translates canon.TypeIdx to the caller-chosen
// ResourceType tag registered (via withResourceTag) for the imported
// resource it names, if any; otherwise it returns canon.TypeIdx unchanged.
// See withResourceTag's doc for why this translation must happen at all.
func effectiveResourceTypeIdx(comp *binary.Component, cfg *config, typeIdx uint32) uint32 {
	iface, name, ok := resolveImportedResourceName(comp, typeIdx)
	if !ok {
		return typeIdx
	}
	if tag, ok := cfg.resourceTags[mkImportKey(iface, name)]; ok {
		return tag
	}
	return typeIdx
}

// resolveImportedResourceName reports the (imported interface, exported
// resource name) a component type index names, when that index is a
// type-sort alias exporting a name from one of this component's *imported*
// instances -- the shape a real WASI guest's `alias export $ifaceInst
// "descriptor" (type ...)` produces (comp.ResolveType cannot follow this
// alias structurally, per typespace.go's doc, but the alias's own Name +
// InstanceIdx fields are enough to identify which import+name it targets
// without needing the type's full structural definition). The name is the
// resource's own: an alias of wasi:http's `trailers`, exported as `eq` of
// `fields`, reports "fields". Reports ok=false
// for anything else: a locally-defined (guest-owned) resource type, an
// alias of some other shape, or a Component with no TypeSpace (e.g. a
// hand-built test Component that never went through Decode).
func resolveImportedResourceName(comp *binary.Component, typeIdx uint32) (iface, name string, ok bool) {
	if u32.OutOfRange(typeIdx, len(comp.TypeSpace)) {
		return "", "", false
	}
	entry := comp.TypeSpace[typeIdx]
	if entry.Kind != binary.TypeSpaceAlias || u32.OutOfRange(entry.Alias, len(comp.Aliases)) {
		return "", "", false
	}
	al := comp.Aliases[entry.Alias]
	if al.Sort != 0x03 || al.TargetKind != 0x00 { // type-sort export alias
		return "", "", false
	}
	ifaceName, err := importedInstancePath(comp, al.InstanceIdx)
	if err != nil {
		return "", "", false
	}
	return ifaceName, comp.ImportedResourceName(al.InstanceIdx, al.Name), true
}

// aliasTarget is a resolved (instance index, export name) pair naming what an
// alias brings into scope.
type aliasTarget struct {
	instIdx uint32
	name    string
}

// hostFuncDef is a built host function: its wazy adapter plus the core param
// and result value types it declares (which must match the guest's import).
type hostFuncDef struct {
	fn      api.GoModuleFunction
	params  []api.ValueType
	results []api.ValueType
}

// resourceCanonHostFunc builds the fixed-signature host func for a
// resource.new / resource.drop / resource.rep canon, operating on resources.
// Per the Canonical ABI these three core funcs always take/return plain i32
// handles/reps -- there is no FuncDesc/WIT type involved at this layer (own
// and borrow only appear at the *component* level, in the func types of
// exports/imports that use these canon-produced core funcs) -- so this
// bypasses the abi package entirely and talks to the handle table directly.
func resourceCanonHostFunc(comp *binary.Component, cfg *config, resources *handleTable, name string, canon binary.Canon) (hostFuncDef, error) {
	td, err := comp.ResolveType(canon.TypeIdx)
	if err != nil {
		return hostFuncDef{}, fmt.Errorf("component/instance: inline export %q: canon references type %d: %w", name, canon.TypeIdx, err)
	}
	if _, ok := td.(binary.ResourceDesc); !ok {
		return hostFuncDef{}, fmt.Errorf("component/instance: inline export %q: canon type %d is not a resource type (got %T)", name, canon.TypeIdx, td)
	}
	typeIdx := effectiveResourceTypeIdx(comp, cfg, canon.TypeIdx)

	switch canon.Kind {
	case 0x02: // resource.new: rep:i32 -> handle:i32
		fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			rep := api.DecodeU32(stack[0])
			stack[0] = api.EncodeU32(resources.NewOwn(typeIdx, rep))
		})
		return hostFuncDef{fn: fn, params: []api.ValueType{api.ValueTypeI32}, results: []api.ValueType{api.ValueTypeI32}}, nil

	case 0x03: // resource.drop: handle:i32 -> ()
		fn := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
			h := api.DecodeU32(stack[0])
			if err := resources.Drop(typeIdx, h); err != nil {
				panic(fmt.Errorf("component/instance: resource.drop (type %d): %w", typeIdx, err))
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

// importInterfaceName maps a component instance index to the imported
// interface's name. The component instance index space is the imported
// instances in import order (nested component instances are already rejected).
// importedInstancePath is the cfg.imports interface name of instance instIdx
// when it is an imported instance, or one nested in an imported instance and
// reached through aliases of its exports.
func importedInstancePath(comp *binary.Component, instIdx uint32) (string, error) {
	if tgt, err := resolveInstanceArgTarget(comp, instIdx); err == nil && tgt.imported {
		return importPath(tgt), nil
	}
	return importInterfaceName(comp, instIdx)
}

func importInterfaceName(comp *binary.Component, instIdx uint32) (string, error) {
	count := uint32(0)
	for _, im := range comp.Imports {
		if im.ExternType != 0x05 { // instance
			continue
		}
		if count == instIdx {
			return im.Name, nil
		}
		count++
	}
	return "", fmt.Errorf("component instance index %d out of range of %d imported instances", instIdx, count)
}

// resolvePostReturnFunc looks for a post-return option (CanonOpt kind 0x05)
// on canon and, if present, resolves its core func index through the same
// core func index space bindFuncExport used for the lift itself (canon-
// produced funcs first, then coreFuncAliases), returning the core export
// name to call. It fails loud if the post-return func targets a different
// core instance than the lift's own core func (mainInstIdx) -- cross-instance
// post-return is not needed by any shape this package supports and would
// otherwise silently call the wrong module's export. Returns "", nil if the
// lift declares no post-return.
func resolvePostReturnFunc(canon binary.Canon, coreFuncAliases []aliasTarget, numProducedCoreFuncs int, mainInstIdx uint32) (string, error) {
	for _, opt := range canon.Opts {
		if opt.Kind != 0x05 { // post-return
			continue
		}
		cfi := int(opt.Idx)
		if cfi < numProducedCoreFuncs {
			return "", fmt.Errorf("post-return core func %d is a canon-produced func (lower/resource.*) rather than a real core export; unsupported", cfi)
		}
		ai := cfi - numProducedCoreFuncs
		if ai >= len(coreFuncAliases) {
			return "", fmt.Errorf("post-return core func %d out of range of the core func index space (%d canon-produced funcs + %d aliases)", cfi, numProducedCoreFuncs, len(coreFuncAliases))
		}
		tgt := coreFuncAliases[ai]
		if tgt.instIdx != mainInstIdx {
			return "", fmt.Errorf("post-return core func targets core instance %d, but the lift's core func targets core instance %d; cross-instance post-return is not supported", tgt.instIdx, mainInstIdx)
		}
		return tgt.name, nil
	}
	return "", nil
}

// validateShimComponent rejects any nested component that is not a pure
// re-export shim: every func it exports must resolve directly to one of its
// own func imports (see shimFuncImportNames), with nothing else in the
// nested component able to produce a func-sort index. A func-sort alias is
// also rejected even though the shims this milestone targets never emit one
// -- allowing it would silently mis-index shimFuncImportNames, which only
// accounts for imports.
func validateShimComponent(nested *binary.Component) error {
	if len(nested.CoreModules) > 0 || len(nested.CoreInstances) > 0 || len(nested.Canons) > 0 ||
		len(nested.Instances) > 0 || len(nested.NestedComponents) > 0 {
		return fmt.Errorf("not a pure re-export shim (has core module(s), core instance(s), canon(s), nested instance(s), or further nested component(s))")
	}
	for _, al := range nested.Aliases {
		if al.Sort == 0x01 { // func-sort alias: would occupy the func index space
			return fmt.Errorf("not a pure re-export shim (has a func-sort alias)")
		}
	}
	// A shim is seen through by re-exporting the funcs passed to it; an
	// instance it imports and re-exports needs the instance's funcs wired in,
	// which only instantiating it does.
	for _, im := range nested.Imports {
		if im.ExternType == 0x05 {
			return fmt.Errorf("not a pure re-export shim (imports an instance)")
		}
	}
	return nil
}

// shimFuncImportNames returns nested's func-sort import names in the order
// they occupy the func index space -- i.e. every import whose ExternType is
// func (0x01), in declaration order. validateShimComponent guarantees these
// are the shim's only possible func-sort producers, so a func export's
// ExternIndex indexes directly into this list.
func shimFuncImportNames(nested *binary.Component) []string {
	var names []string
	for _, im := range nested.Imports {
		if im.ExternType == 0x01 {
			names = append(names, im.Name)
		}
	}
	return names
}

// buildHostWrapper builds the wazy GoModuleFunction that adapts a HostFunc to
// the guest's lowered core calling convention: it lifts the flat core args
// (reading strings/lists from the calling module's memory, and resolving
// own<T>/borrow<T> handles to their host rep via resources), calls the
// HostFunc, and lowers the results back into the core return slots (again
// allocating a fresh handle for any own<T>/borrow<T> result).
//
// memOverride/reallocOverride, when non-nil, replace the module wazy passes
// the returned GoModuleFunc at call time as the source of linear memory /
// cabi_realloc for lift/lower, rather than deriving them from that runtime
// caller. Per the Canonical ABI, a canon lower's memory/realloc are static
// options fixed by the component binary (CanonOpt kinds 0x03/0x04) -- they
// need not be, and in a real multi-module graph often are not, the same
// module that literally executes the `call` instruction reaching this func.
// The graph engine's buildCanonHostModule (graph.go) resolves and passes
// these explicitly for exactly that reason: real_hello.component.wasm wires
// its WASI imports through an indirect call-table trampoline module (see
// graph.go's package doc) that has no memory of its own, so relying on the
// runtime caller would silently read/write nothing (see
// canonMemoryAndRealloc). A lowered import whose consumer is a real core
// module with its own memory passes nil, nil, since there the runtime caller
// already is the right module.
func buildHostWrapper(in *Instance, iface, funcName string, hi *hostImport, resources *handleTable, memOverride api.Module, reallocOverride api.Function) (api.GoModuleFunction, []api.ValueType, []api.ValueType, error) {
	var fd binary.FuncDesc
	var resolve abi.Resolver
	if hi.customFD != nil {
		fd, resolve = *hi.customFD, hi.customResolve
	} else {
		fd, resolve = synthFuncDesc(hi.params, hi.results)
	}

	rawParams, err := flattenRefs(fd.Params, resolve)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q params: %w", iface, funcName, err)
	}
	// Whole-parameter-list spill: beyond MaxFlatParams, abi.FlattenFunc
	// (below) already collapses the core signature to a single i32 pointer
	// into the CALLING module's memory holding the whole param list stored
	// as a tuple (its own "Apply spill-to-memory rules" step) -- the guest
	// side already emits exactly this ABI unconditionally, so the only gap
	// was this wrapper's own arg-reading closure never understanding it (see
	// paramsSpill below and liftHostArgsSpilled). paramTupleDesc's Elements
	// reuse fd.Params' own TypeRefs directly, the same construction
	// instance.go's computeBoundExportABI uses for its (lift-direction)
	// paramTuple.
	paramsSpill := len(rawParams) > abi.MaxFlatParams
	var paramTupleDesc binary.TupleDesc
	if paramsSpill {
		elems := make([]binary.TypeRef, len(fd.Params))
		for i, p := range fd.Params {
			elems[i] = p.Type
		}
		paramTupleDesc = binary.TupleDesc{Elements: elems}
	}
	rawResults, err := flattenResultRefs(fd, resolve)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q results: %w", iface, funcName, err)
	}
	// A result wider than MaxFlatResults is not returned on the core stack:
	// per the Canonical ABI's flatten_functype in "lower" context (exactly
	// what abi.FlattenFunc computes below), the guest instead appends one
	// extra i32 out-pointer parameter -- a buffer it already allocated -- and
	// expects the full (non-flat) value Store()d there, with no core return
	// values at all. outPtrIdx names that parameter's position on the
	// incoming stack (the flat width of the real params -- ONE slot when
	// paramsSpill, since the whole list already collapsed to its own
	// pointer -- since the out-pointer is appended after them); -1 means no
	// spilling is needed.
	outPtrIdx := -1
	if len(rawResults) > abi.MaxFlatResults {
		if paramsSpill {
			outPtrIdx = 1
		} else {
			outPtrIdx = len(rawParams)
		}
	}

	coreParams, coreResults, err := abi.FlattenFunc(fd, resolve, "lower")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q: flatten: %w", iface, funcName, err)
	}
	apiParams, err := toApiValueTypes(coreParams)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q params: %w", iface, funcName, err)
	}
	apiResults, err := toApiValueTypes(coreResults)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q results: %w", iface, funcName, err)
	}

	// Precompute the lift/lower plans ONCE, at bind time: the per-param type
	// resolution + flatten + memory/borrow facts, and the result type facts.
	// These are invariant for a fixed import signature, so the per-call closure
	// below skips them entirely (see liftHostArgsPlanned/lowerHostResultsPlanned)
	// -- the guest->host WASI path is the highest-frequency ABI direction and was
	// the only one still re-deriving all of this every call.
	paramPlans, err := buildHostParamPlans(fd, resolve, !hi.delegate)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q params: %w", iface, funcName, err)
	}
	resultPlan, err := buildHostResultPlan(fd, resolve)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("component/instance: import %q func %q results: %w", iface, funcName, err)
	}

	// reallocOverride is fixed at bind time, so its ctx-free Call closure is
	// built once here rather than letting reallocOfFunc mint a fresh closure
	// inside every guest->host call below.
	var overrideReallocCall reallocCall
	if reallocOverride != nil {
		overrideReallocCall = coreReallocCall(reallocOverride)
	}

	// A nested component's call into the embedder's Go func: the handles
	// below the top level of its args and results cross between this
	// component's table and the embedder's (hostHandleTransfer).
	var transfer *hostHandleTransfer
	if in != nil && in.hostResources != nil && in.hostResources != resources && !hi.delegate {
		transfer = newHostHandleTransfer(fd, resolve, resources, in.hostResources)
	}
	// A delegate to a sibling's export: its handles below the top level
	// leave this component's table as reps, and its results' come back in,
	// as the top-level ones do (guestAsyncTarget.nested).
	if tgt := hi.asyncTarget; hi.delegate && tgt != nil && tgt.nested != nil {
		transfer = tgt.importerTransfer(resources)
	}
	// A transfer brackets the func it moves handles for: the wrapper below
	// calls a copy of hi whose fn is wrapped in it, so a call with none --
	// every flat host call -- runs no transfer code at all.
	if transfer != nil {
		x, inner := transfer, hi.fn
		wrapped := *hi
		wrapped.fn = func(ctx context.Context, args []abi.Value) ([]abi.Value, error) {
			return x.call(ctx, args, inner)
		}
		wrapped.transfer = x
		hi = &wrapped
	}

	fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
		if in != nil && !in.mayLeave { // canon_lower's trap_if(not may_leave)
			panic(fmt.Errorf("component/instance: host import %q %q: cannot leave component instance", iface, funcName))
		}
		memMod := mod
		if memOverride != nil {
			memMod = memOverride
		}
		// The lifted argument list goes into a pooled buffer rather than a
		// fresh slice per call -- one allocation on every guest->host call,
		// and a WASI request makes ten. Released in the deferred block below
		// (not right after hi.fn) because a HostFunc is allowed to return its
		// own args slice as its results, which lowering still has to read.
		argsp := getValueSlice(len(paramPlans))
		var args []abi.Value
		// The borrow list is built into a frame-local array rather than a nil
		// slice grown by append: it is returned and read by the deferred
		// release below, both inside this frame, so it never has to reach the
		// heap. Four covers a WASI method's `self` and then some; a longer
		// borrow list simply appends past it and allocates as before.
		var lentArr [4]lentHandle
		var lent []lentHandle
		// Declared per invocation. The enclosing bind-time `err` is one heap
		// cell shared by every call through this import: a captured-variable
		// heap write on the hot path, and a write-write race whose loser gets
		// its trap reported against the wrong call the moment two calls
		// through one Instance can overlap.
		var err error
		if paramsSpill {
			args, lent, err = liftHostArgsSpilled(in, paramPlans, paramTupleDesc, resolve, hi.enc, api.DecodeU32(stack[0]), memMod, resources, *argsp, lentArr[:])
		} else {
			args, lent, err = liftHostArgsPlanned(in, paramPlans, resolve, hi.enc, stack, memMod, resources, *argsp, lentArr[:])
		}
		if err != nil {
			panic(fmt.Errorf("component/instance: host import %q %q: %w", iface, funcName, err))
		}
		// Release each borrow<T> arg's lend now that the call is about to run
		// and complete -- borrow lifetime is exactly this call.
		defer func() {
			for _, l := range lent {
				_ = resources.Unlend(l.tag, l.handle) //nolint:errcheck // best-effort release
			}
			putValueSlice(argsp)
		}()
		// A sync canon lower whose callee is an async lift (callback or
		// stackful) is a potential block (docs/component-model-async-
		// stackful-design.md §4.3): a composition delegate
		// (hi.asyncTarget != nil, composition.go's delegatingHostImport)
		// reached from a core module's instantiation-time start function
		// must trap BEFORE the callee's core code ever runs -- the
		// callee's own blockingTask check fires too late (only once its
		// core code actually reaches a blocking builtin, or not at all if
		// it never does). Scoped to the instantiation window
		// (in.sched.instantiating) so host-entry sync invokes of an async
		// export keep today's drive-and-deadlock-detect behavior; zero
		// blast radius outside Instantiate.
		var blockingCaller taskBlocker
		if tgt := hi.asyncTarget; in != nil && tgt != nil && (tgt.be.asyncCallback || tgt.be.stackful) {
			// A task-less caller during the instantiation window is the one
			// unconditional trap left: a core module's start function has no
			// thread to park and no instance loop to drive. Outside
			// instantiation a host-entry sync call with no task keeps the
			// pre-existing drive-and-deadlock-detect behavior other suites
			// rely on.
			if in.sched.instantiating && in.activeTask == nil {
				panic(fmt.Errorf("component/instance: host import %q %q: cannot block a synchronous task before returning", iface, funcName))
			}
			// §4.4 (generalized by Feature 1 §1.4): when the CALLER is
			// itself a stackful task, OR a promoted callback task currently
			// inside a segment, route through startDelegatedFromBlocker
			// (parks instead of driving) rather than hi.fn's nested
			// sched.drive, which would frame-hold the caller's own
			// continuation beneath the callee's suspension --
			// async-calls-sync's confirmed livelock. A host-entry sync call
			// or a non-promoted callback-caller's own nested drive is
			// unaffected (t.blocker() nil there) and keeps using hi.fn
			// exactly as before.
			if t := in.activeTask; t != nil {
				if t.syncImplicit {
					// A plain sync lift used to trap here on sight. It must not:
					// canon_lift's sync-caller loop traps on `not candidates`,
					// so a non-async-typed call may block whenever another
					// thread of its instance is ready at that moment -- and
					// need not block at all when the callee resolves eagerly
					// (startDelegatedFromBlocker's `if !resolved` guard).
					// during-sync-call-may-block-if-other-ready-threads arms a
					// ready thread and then makes exactly this call; its
					// counterpart trap-if-block-and-sync's
					// trap-if-sync-call-async1/2 still traps, because there the
					// callee blocks forever with nothing else ready.
					blockingCaller = syncBlocker{
						in: in, t: t,
						name: fmt.Sprintf("host import %q %q", iface, funcName),
					}
				} else {
					blockingCaller = t.blocker()
				}
			}
		}

		// Bracket the actual Go call: this is one of requireSchedulable's
		// (stream_host.go) two "provably on the driving goroutine" cases --
		// a StreamWriter/StreamReader/FutureWriter/FutureReader call made
		// synchronously from inside a sync host import is legal.
		if in != nil {
			in.inHostCall++
		}
		var results []abi.Value
		if blockingCaller != nil {
			results, err = startDelegatedFromBlocker(ctx, blockingCaller, hi.asyncTarget, args, hi.transfer)
		} else {
			results, err = hi.fn(ctx, args)
		}
		if in != nil {
			in.inHostCall--
		}
		if err != nil {
			panic(fmt.Errorf("component/instance: host import %q %q: %w", iface, funcName, err))
		}
		var realloc abi.Realloc
		if overrideReallocCall != nil {
			// Mem comes from memMod, not from the module the override realloc
			// was resolved on: a canon lower's memory and realloc options are
			// independent and may name different core instances, so taking the
			// accessor from the realloc's module would refresh the wrong memory.
			//
			// It is taken from the instance's per-module memo rather than minted
			// here: memMod is only known per call (it is derived from the call's
			// own api.Module), but the accessor it maps to is not, and minting a
			// closure per call showed up as +3 allocs/op on wasip2.ServeHTTP --
			// this path runs ~3.6x per request. reallocFor memoizes call and mem
			// together; only mem is wanted here, since the override supplies its
			// own Call. Guarded by resultPlan.usesMem (precomputed at bind time)
			// so an import whose results never touch memory does not even look.
			realloc = abi.Realloc{Ctx: ctx, Call: overrideReallocCall}
			if resultPlan.usesMem {
				realloc.Mem = in.reallocFor(ctx, memMod).Mem
			}
		} else {
			// Resolved through the instance's memo rather than left to
			// lowerHostResultsPlanned's per-call reallocOf fallback.
			realloc = in.reallocFor(ctx, memMod)
		}
		realloc.Encoding = hi.enc
		if in != nil {
			realloc.Scope = in
		}
		if err := lowerHostResultsPlanned(ctx, resultPlan, results, stack, memMod, resources, outPtrIdx, realloc); err != nil {
			panic(fmt.Errorf("component/instance: host import %q %q: %w", iface, funcName, err))
		}
	})
	return fn, apiParams, apiResults, nil
}

// synthFuncDesc builds a binary.FuncDesc plus a resolver from the caller's
// param/result type descriptors, so the abi package's FuncDesc-based
// operations (FlattenFunc, LiftFlat, LowerFlat) can be reused unchanged.
// Composite (non-primitive) descriptors are placed in a local type table the
// resolver closes over.
func synthFuncDesc(params, results []binary.TypeDesc) (binary.FuncDesc, abi.Resolver) {
	var table []binary.TypeDesc
	mkRef := func(td binary.TypeDesc) binary.TypeRef {
		if p, ok := td.(binary.PrimitiveDesc); ok {
			return binary.TypeRef{Primitive: p.Prim}
		}
		idx := uint32(len(table))
		table = append(table, td)
		return binary.TypeRef{TypeIndex: &idx}
	}

	fd := binary.FuncDesc{}
	for i, p := range params {
		fd.Params = append(fd.Params, binary.FuncParam{Name: fmt.Sprintf("p%d", i), Type: mkRef(p)})
	}
	for i, rres := range results {
		fd.Results.Named = append(fd.Results.Named, binary.FuncResult{Name: fmt.Sprintf("r%d", i), Type: mkRef(rres)})
	}
	resolve := func(idx uint32) binary.TypeDesc {
		if u32.OutOfRange(idx, len(table)) {
			return nil
		}
		return table[idx]
	}
	return fd, resolve
}

// flattenRefs concatenates the flat core types of each param.
func flattenRefs(params []binary.FuncParam, resolve abi.Resolver) ([]string, error) {
	var out []string
	for _, p := range params {
		pt, err := resolveTypeRef(&p.Type, resolve)
		if err != nil {
			return nil, err
		}
		f, err := abi.Flatten(pt, resolve)
		if err != nil {
			return nil, err
		}
		out = append(out, f...)
	}
	return out, nil
}

// flattenResultRefs concatenates the flat core types of each result.
func flattenResultRefs(fd binary.FuncDesc, resolve abi.Resolver) ([]string, error) {
	var out []string
	for _, ref := range funcResultTypeRefs(fd) {
		rt, err := resolveTypeRef(&ref, resolve)
		if err != nil {
			return nil, err
		}
		f, err := abi.Flatten(rt, resolve)
		if err != nil {
			return nil, err
		}
		out = append(out, f...)
	}
	return out, nil
}

// hostParamPlan is the bind-time-precomputed lift plan for one host-import
// param: the type resolution, flattening, memory-need and borrow bookkeeping
// that liftHostArgs otherwise re-derives on every guest->host call, hoisted out
// of the hot path (buildHostWrapper computes these once; see liftHostArgsPlanned).
type hostParamPlan struct {
	pt       binary.TypeDesc
	flat     []string // precomputed abi.Flatten(pt)
	usesMem  bool
	isBorrow bool
	borrowRT uint32     // valid when isBorrow
	nest     *asyncNest // the streams, futures and error contexts nested in pt
	// tags is whether pt names resources by their table tags, as a host
	// declares them, rather than by the component's type indices.
	tags bool
}

// space is the instance whose type indices pt names resources by, or nil
// when it names them by tag.
func (pp *hostParamPlan) space(in *Instance) *Instance {
	if pp.tags {
		return nil
	}
	return in
}

// buildHostParamPlans precomputes the per-param lift plan for fd. Errors
// (type-resolve / flatten) surface here at bind time, exactly where
// flattenRefs already validates the same params.
func buildHostParamPlans(fd binary.FuncDesc, resolve abi.Resolver, tags bool) ([]hostParamPlan, error) {
	plans := make([]hostParamPlan, len(fd.Params))
	for i := range fd.Params {
		pt, err := resolveTypeRef(&fd.Params[i].Type, resolve)
		if err != nil {
			return nil, fmt.Errorf("param %d: %w", i, err)
		}
		flat, err := abi.Flatten(pt, resolve)
		if err != nil {
			return nil, fmt.Errorf("param %d: %w", i, err)
		}
		pp := hostParamPlan{pt: pt, flat: flat, usesMem: usesMemory(pt, resolve), nest: newAsyncNest(pt, resolve, tags), tags: tags}
		if bd, ok := pt.(binary.BorrowDesc); ok {
			pp.isBorrow, pp.borrowRT = true, bd.ResourceType
		}
		plans[i] = pp
	}
	return plans, nil
}

// liftHostArgs lifts the flat core arguments on the stack into component-level
// argument values, per fd's parameter types. Convenience entry (used by tests
// and non-hot callers) that builds the param plans then defers to
// liftHostArgsPlanned; the hot guest->host wrapper builds the plans once at bind
// time instead (see buildHostWrapper).
func liftHostArgs(in *Instance, fd binary.FuncDesc, resolve abi.Resolver, stack []uint64, mod api.Module, resources *handleTable) ([]abi.Value, []lentHandle, error) {
	plans, err := buildHostParamPlans(fd, resolve, true)
	if err != nil {
		return nil, nil, err
	}
	return liftHostArgsPlanned(in, plans, resolve, abi.UTF8, stack, mod, resources, nil, nil)
}

// liftHostArgsPlanned is liftHostArgs with the per-param resolve/flatten/
// memory/borrow facts precomputed (plans). own<T>/borrow<T> params are lifted
// by abi as a bare handle (uint32, per abi.Value's documented mapping); this
// then resolves that handle to the host rep it names via resources, so the
// HostFunc receives the rep, not the raw handle -- see resolveHandleArg.
// resolve is still needed for LiftFlat's composite tree-walk. dst, when it is
// already the right length, receives the lifted values (the hot wrapper hands
// in a pooled buffer); anything else allocates.
func liftHostArgsPlanned(in *Instance, plans []hostParamPlan, resolve abi.Resolver, enc abi.Encoding, stack []uint64, mod api.Module, resources *handleTable, dst []abi.Value, lentBuf []lentHandle) ([]abi.Value, []lentHandle, error) {
	mem, memAvailable := memoryBytesOf(mod)
	args := dst
	if len(args) != len(plans) {
		args = make([]abi.Value, len(plans))
	}
	lent := lentBuf[:0]
	pos := 0
	for i := range plans {
		pp := &plans[i]
		if pp.usesMem && !memAvailable {
			return nil, lent, fmt.Errorf("param %d requires linear memory (string/list), but the calling module has none", i)
		}
		if pos+len(pp.flat) > len(stack) {
			return nil, lent, fmt.Errorf("param %d: core stack underflow (need %d values, have %d)", i, pos+len(pp.flat), len(stack))
		}
		// LiftFlatKinds pairs the plan's flat kinds with the raw stack bits
		// through a pooled iterator -- no per-param []CoreValue -- and hands
		// pp.flat down the lift so a variant/result param doesn't re-Flatten
		// itself per call.
		v, err := abi.LiftFlatKindsEnc(pp.flat, stack[pos:pos+len(pp.flat)], pp.pt, resolve, mem, enc)
		if err != nil {
			return nil, lent, fmt.Errorf("param %d: lift: %w", i, err)
		}
		// Lifting a borrow<T> arg lends the resource for the call's duration, so
		// taking an own<T> of the SAME resource later in this arg list (or the
		// call) traps -- "cannot remove owned resource while borrowed". The lend
		// is released after the call (see the wrapper's Unlend). Done before
		// resolveHandleArg so a same-arg-list own-take sees the lend.
		if pp.isBorrow {
			if h, ok := v.(uint32); ok {
				if err := resources.Lend(pp.borrowRT, h); err == nil {
					lent = append(lent, lentHandle{pp.borrowRT, h})
				}
			}
		}
		v, err = resolveHandleArg(in, pp.space(in), resources, nil, resolve, pp.pt, v)
		if err == nil && pp.nest != nil {
			v, err = pp.nest.lift(in, resources, v)
		}
		if err != nil {
			return nil, lent, fmt.Errorf("param %d: %w", i, err)
		}
		args[i] = v
		pos += len(pp.flat)
	}
	return args, lent, nil
}

// liftHostArgsSpilled is liftHostArgsPlanned's counterpart for a param list
// that flattens beyond abi.MaxFlatParams (see paramsSpill's construction in
// buildHostWrapper): the core func's one real param is a pointer into the
// CALLING module's memory holding the whole param list stored as a tuple,
// mirroring the LIFT side's whole-parameter-list spill (boundExport.
// paramsSpill/lowerParams's abi.SpillValue) in reverse -- this reads the
// tuple back out of memory instead of writing it, since this wrapper is the
// LOWER side receiving a caller's already-spilled args. Per-param
// post-processing (borrow lend, resolveHandleArg) is identical to
// liftHostArgsPlanned's, just sourced from the loaded tuple's elements
// instead of per-plan LiftFlat calls -- see async_host_import.go's
// liftAsyncHostArgsSpilled for the async-lower twin of this function.
func liftHostArgsSpilled(in *Instance, plans []hostParamPlan, tupleDesc binary.TupleDesc, resolve abi.Resolver, enc abi.Encoding, ptr uint32, mod api.Module, resources *handleTable, dst []abi.Value, lentBuf []lentHandle) ([]abi.Value, []lentHandle, error) {
	mem, memAvailable := memoryBytesOf(mod)
	if !memAvailable {
		return nil, nil, fmt.Errorf("parameter list spills to memory (flattens beyond the flat limit), but the calling module has no memory")
	}
	tupleVal, err := abi.LoadEnc(mem, ptr, tupleDesc, resolve, enc)
	if err != nil {
		return nil, nil, fmt.Errorf("spilled parameter list: %w", err)
	}
	raw, ok := tupleVal.([]abi.Value)
	if !ok || len(raw) != len(plans) {
		return nil, nil, fmt.Errorf("spilled parameter list: expected %d value(s), got %T", len(plans), tupleVal)
	}
	args := dst
	if len(args) != len(plans) {
		args = make([]abi.Value, len(plans))
	}
	lent := lentBuf[:0]
	for i := range plans {
		pp := &plans[i]
		v := raw[i]
		if pp.isBorrow {
			if h, ok := v.(uint32); ok {
				if err := resources.Lend(pp.borrowRT, h); err == nil {
					lent = append(lent, lentHandle{pp.borrowRT, h})
				}
			}
		}
		v, err = resolveHandleArg(in, pp.space(in), resources, nil, resolve, pp.pt, v)
		if err == nil && pp.nest != nil {
			v, err = pp.nest.lift(in, resources, v)
		}
		if err != nil {
			return nil, lent, fmt.Errorf("param %d: %w", i, err)
		}
		args[i] = v
	}
	return args, lent, nil
}

// lentHandle records a borrow<T> arg's resource lend so the host wrapper can
// release it (Unlend) once the call returns.
type lentHandle struct {
	tag    uint32
	handle uint32
}

// resolveHandleArg translates a lifted own<T>/borrow<T> argument -- a bare
// guest handle (uint32), per abi's own/borrow-as-i32 mapping -- into the host
// rep it names, via resources. own consumes the handle (ownership transfers
// to the host, mirroring lift_own); borrow only reads it (lift_borrow),
// leaving the handle valid in the guest's table. Any other type passes v
// through unchanged.
//
// in is the owning Instance, threaded through only so a StreamDesc/FutureDesc
// case (Phase 2) can build a *StreamReader/*FutureReader that knows which
// instance's scheduler it belongs to (requireSchedulable, stream_host.go).
// nil is safe: requireSchedulable treats a nil Instance as unchecked, which
// only pure resource-handle unit tests (no stream/future args) ever hit.
// resolve is the resolver pt came from -- the host's, for an import declared
// with its own type table -- and resolves a stream/future's element type.
func resolveHandleArg(in, space *Instance, resources *handleTable, canon func(uint32) uint32, resolve abi.Resolver, pt binary.TypeDesc, v abi.Value) (abi.Value, error) {
	tag := func(rt uint32) uint32 {
		if canon != nil {
			return canon(rt)
		}
		return rt
	}
	switch d := pt.(type) {
	case binary.OwnDesc:
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("own<%s> arg: expected a uint32 handle, got %T", resources.shortTypeName(tag(d.ResourceType)), v)
		}
		rep, err := resources.TakeOwn(tag(d.ResourceType), h)
		if err != nil {
			return nil, fmt.Errorf("own<%s> arg: %w", resources.shortTypeName(tag(d.ResourceType)), err)
		}
		return rep, nil
	case binary.BorrowDesc:
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("borrow<%s> arg: expected a uint32 handle, got %T", resources.shortTypeName(tag(d.ResourceType)), v)
		}
		rep, err := resources.Rep(tag(d.ResourceType), h)
		if err != nil {
			return nil, fmt.Errorf("borrow<%s> arg: %w", resources.shortTypeName(tag(d.ResourceType)), err)
		}
		return rep, nil

	case binary.StreamDesc:
		// A stream<T> import ARG lift takes (removes) the guest's readable
		// end and hands the host a *StreamReader wrapping its shared object
		// -- the host is now "the other end" (design doc §2.2/§3.1). Needs
		// an *Instance for the reader's requireSchedulable bracket, so this
		// case is a no-op when resources belongs to a resources-only test
		// harness with no owning Instance (inst is nil): callers that reach
		// this path for real always have one (liftHostArgsPlanned/
		// liftAsyncHostArgsPlanned pass the owning Instance via resolveHandleArgInst).
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("stream arg: expected a uint32 handle, got %T", v)
		}
		var elemDesc binary.TypeDesc
		if d.Element != nil {
			var eerr error
			if elemDesc, eerr = resolveTypeRef(d.Element, resolve); eerr != nil {
				return nil, fmt.Errorf("stream arg: element type: %w", eerr)
			}
		}
		shared, err := takeReadableStreamEnd(space, resources, elemDesc, resolve, h)
		if err != nil {
			return nil, fmt.Errorf("stream arg: %w", err)
		}
		return &StreamReader{in: in, shared: shared, state: copyIdle}, nil

	case binary.FutureDesc:
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("future arg: expected a uint32 handle, got %T", v)
		}
		var elemDesc binary.TypeDesc
		if d.Element != nil {
			var eerr error
			if elemDesc, eerr = resolveTypeRef(d.Element, resolve); eerr != nil {
				return nil, fmt.Errorf("future arg: element type: %w", eerr)
			}
		}
		shared, err := takeReadableFutureEnd(space, resources, elemDesc, resolve, h)
		if err != nil {
			return nil, fmt.Errorf("future arg: %w", err)
		}
		return &FutureReader{in: in, shared: shared, state: copyIdle}, nil

	case binary.PrimitiveDesc:
		if d.Prim != "error-context" {
			return v, nil
		}
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("error-context arg: expected a uint32 handle, got %T", v)
		}
		// Lift is a GET, not a remove: the sender keeps its own handle.
		raw, ok2 := resources.getEntry(h)
		ec, isEC := raw.(*ErrorContext)
		if !ok2 || !isEC {
			return nil, fmt.Errorf("error-context arg: handle %d is not an error-context", h)
		}
		return ec, nil

	default:
		return v, nil
	}
}

// allocHandleResult translates a HostFunc's own<T>/borrow<T> result -- a
// host rep (uint32) -- into a freshly minted guest handle for it, via
// resources (mirrors lower_own / lower_borrow). Any other type passes v
// through unchanged.
func allocHandleResult(resources *handleTable, rt binary.TypeDesc, v abi.Value) (abi.Value, error) {
	switch d := rt.(type) {
	case binary.OwnDesc:
		rep, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("own<%d> result: expected a uint32 rep, got %T", d.ResourceType, v)
		}
		return resources.NewOwn(d.ResourceType, rep), nil
	case binary.BorrowDesc:
		rep, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("borrow<%d> result: expected a uint32 rep, got %T", d.ResourceType, v)
		}
		return resources.NewBorrow(d.ResourceType, rep), nil

	case binary.StreamDesc:
		// An import's stream<T> RESULT: the host CREATED the stream (via
		// NewStream, whose second return value is the *sharedStream
		// identity) and hands it to the guest -- mint a fresh readable end
		// in the guest's table (mirrors lower_stream). Also accepts a
		// *StreamReader directly (a reader the host is transferring away),
		// per the design doc's "(or a writer-created reader arg)" note.
		var shared *sharedStream
		switch sv := v.(type) {
		case *sharedStream:
			shared = sv
		case *StreamReader:
			shared = sv.shared
		default:
			return nil, fmt.Errorf("stream result: expected a *sharedStream (from NewStream) or *StreamReader, got %T", v)
		}
		e := &streamEnd{side: sideReadable, state: copyIdle, shared: shared}
		idx := resources.addEntry(e)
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
			return nil, fmt.Errorf("future result: expected a *sharedFuture (from NewFuture) or *FutureReader, got %T", v)
		}
		e := &futureEnd{side: sideReadable, state: copyIdle, shared: shared}
		idx := resources.addEntry(e)
		registerFutureEnd(e, idx)
		return idx, nil

	case binary.PrimitiveDesc:
		if d.Prim != "error-context" {
			return v, nil
		}
		switch ev := v.(type) {
		case *ErrorContext:
			return resources.addEntry(ev), nil
		case string:
			return resources.addEntry(&ErrorContext{debugMessage: ev}), nil
		default:
			return nil, fmt.Errorf("error-context result: expected a *ErrorContext or string, got %T", v)
		}

	default:
		return v, nil
	}
}

// lowerHostResults lowers the HostFunc's result values back into the core
// return slots at the front of the stack, per fd's result types. An
// own<T>/borrow<T> result is expected as a host rep (uint32) and is
// allocated a fresh guest handle via resources before being lowered -- see
// allocHandleResult. outPtrIdx, when >= 0, names the stack slot holding the
// out-pointer buildHostWrapper's caller pre-computed for a result too wide
// to return flat (see its doc): the result is Store()d into guest memory
// there instead of written to the (in that case, empty) core return slots.
// realloc, when non-nil, overrides the default reallocOf(ctx, mod) (see
// buildHostWrapper's memOverride/reallocOverride doc for why a caller in a
// multi-module graph may need to supply the canon's own declared realloc
// rather than deriving one from mod).
func lowerHostResults(ctx context.Context, fd binary.FuncDesc, resolve abi.Resolver, results []abi.Value, stack []uint64, mod api.Module, resources *handleTable, outPtrIdx int, realloc abi.Realloc) error {
	plan, err := buildHostResultPlan(fd, resolve)
	if err != nil {
		return err
	}
	return lowerHostResultsPlanned(ctx, plan, results, stack, mod, resources, outPtrIdx, realloc)
}

// hostResultPlan is the bind-time-precomputed lower plan for a host import's
// results: the declared count and (when exactly one) the resolved result
// type, whether it needs linear memory, and the compiled abi.LowerStep that
// lowers it without re-deriving the type facts per call.
type hostResultPlan struct {
	count   int
	rt      binary.TypeDesc // valid when count == 1
	usesMem bool            // valid when count == 1
	step    abi.LowerStep   // valid when count == 1
	nest    *asyncNest      // the streams, futures and error contexts nested in rt
	// store lowers the result the other way -- into guest memory at an
	// out-pointer (a result too wide to return flat, and every async result),
	// with the type's alignment and size resolved here instead of on every
	// call. Valid when count == 1.
	store abi.StoreStep
}

// buildHostResultPlan precomputes the result-lower facts for fd. A count of
// 0 or >1 is left for lowerHostResultsPlanned to handle at call time, exactly
// as before (the >1 case is a milestone limit, not a bind-time error).
func buildHostResultPlan(fd binary.FuncDesc, resolve abi.Resolver) (hostResultPlan, error) {
	refs := funcResultTypeRefs(fd)
	plan := hostResultPlan{count: len(refs)}
	if plan.count != 1 {
		return plan, nil
	}
	rt, err := resolveTypeRef(&refs[0], resolve)
	if err != nil {
		return plan, fmt.Errorf("result: %w", err)
	}
	plan.nest = newAsyncNest(rt, resolve, false)
	step, err := abi.CompileLower(rt, resolve)
	if err != nil {
		return plan, fmt.Errorf("result: %w", err)
	}
	storeStep, err := abi.CompileStore(rt, resolve)
	if err != nil {
		return plan, fmt.Errorf("result: %w", err)
	}
	plan.rt, plan.usesMem, plan.step, plan.store = rt, usesMemory(rt, resolve), step, storeStep
	return plan, nil
}

// lowerHostResultsPlanned is lowerHostResults with the result count / resolved
// type / memory-need / lower step / store layout precomputed (see
// buildHostResultPlan).
func lowerHostResultsPlanned(ctx context.Context, plan hostResultPlan, results []abi.Value, stack []uint64, mod api.Module, resources *handleTable, outPtrIdx int, realloc abi.Realloc) error {
	if len(results) != plan.count {
		return fmt.Errorf("returned %d result(s), but the import declares %d", len(results), plan.count)
	}
	if plan.count == 0 {
		return nil
	}
	if plan.count > 1 {
		return fmt.Errorf("declares %d results; multiple host-func results are not supported by this milestone", plan.count)
	}

	mem, memAvailable := memoryBytesOf(mod)
	if plan.usesMem && !memAvailable {
		return fmt.Errorf("result requires linear memory (string/list), but the calling module has none")
	}
	resultVal, err := allocHandleResult(resources, plan.rt, results[0])
	if err == nil && plan.nest != nil {
		resultVal, err = plan.nest.lower(resources, resultVal)
	}
	if err != nil {
		return fmt.Errorf("result: %w", err)
	}
	if realloc.Call == nil {
		enc, scope := realloc.Encoding, realloc.Scope
		realloc = reallocOf(ctx, mod)
		realloc.Encoding, realloc.Scope = enc, scope
	}

	if outPtrIdx >= 0 {
		if !memAvailable {
			return fmt.Errorf("result must be returned via a memory pointer (too wide to flatten), but the calling module has no memory")
		}
		if outPtrIdx >= len(stack) {
			return fmt.Errorf("result: out-pointer stack slot %d out of range (stack has %d value(s))", outPtrIdx, len(stack))
		}
		ptr := api.DecodeU32(stack[outPtrIdx])
		// The refreshed view is dropped: nothing below writes through mem.
		// Correctness for the nested string/list payloads inside resultVal is
		// StoreStep.Store's own business -- it threads the live view through
		// the whole store tree (see abi/memory.go's storeValue).
		if _, err := plan.store.Store(mem, ptr, resultVal, realloc); err != nil {
			return fmt.Errorf("result: store spilled result: %w", err)
		}
		return nil
	}

	// A result lowered flat here is at most MaxFlatResults core values wide
	// (anything wider took the outPtrIdx path above), so a small fixed
	// buffer covers it -- no per-call result slice.
	var flatBuf [abi.MaxFlatResults]abi.CoreValue
	flat, err := plan.step.Lower(flatBuf[:0], resultVal, &realloc, mem)
	if err != nil {
		return fmt.Errorf("result: lower: %w", err)
	}
	for k, cv := range flat {
		if k >= len(stack) {
			return fmt.Errorf("result: core stack overflow (need %d values, have %d)", len(flat), len(stack))
		}
		stack[k] = cv.Bits
	}
	return nil
}

// toApiValueTypes maps flat core type names to wazy api.ValueTypes. An empty
// input maps to nil (wazy's convention for no params / no results).
func toApiValueTypes(kinds []string) ([]api.ValueType, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	out := make([]api.ValueType, len(kinds))
	for i, k := range kinds {
		switch k {
		case "i32":
			out[i] = api.ValueTypeI32
		case "i64":
			out[i] = api.ValueTypeI64
		case "f32":
			out[i] = api.ValueTypeF32
		case "f64":
			out[i] = api.ValueTypeF64
		default:
			return nil, fmt.Errorf("unknown core type %q", k)
		}
	}
	return out, nil
}

// hostHandleTransfer carries the handles nested inside a host func's args and
// results across the boundary between a composed component's own handle table
// and the embedder's -- the composition root's, which WithResourcesHook hands
// the host and which every handle a host func reads or mints below the top
// level lives in. The root's own host calls need none of this (its table IS
// the embedder's), and a top-level own/borrow needs none either:
// resolveHandleArg and allocHandleResult already turn it into the rep. What is
// left is a handle a nested component passes or receives inside a composite --
// wasi:io/poll's list<borrow<pollable>>, wasi:http's
// result<own<outgoing-response>> -- which the host would otherwise look up in
// the wrong table.
//
// params[i]/results[i] are the types of the params and results holding a
// handle below the top level, nil for the rest; a func with none gets no
// transfer at all.
//
// A delegate to a sibling's export (guestAsyncTarget.nested) uses the same
// walk with host nil -- the reps the provider's side mints its own handles
// for -- and tag retagging the provider's resource indices the types name
// to the importer's.
type hostHandleTransfer struct {
	params, results []binary.TypeDesc
	resolve         abi.Resolver
	guest, host     *handleTable
	tag             func(uint32) (uint32, bool)
}

// newHostHandleTransfer returns the transfer for one host import of a nested
// component, or nil when no param or result holds a handle below the top
// level. fd's types all resolve: buildHostWrapper has flattened them.
func newHostHandleTransfer(fd binary.FuncDesc, resolve abi.Resolver, guest, host *handleTable) *hostHandleTransfer {
	x := &hostHandleTransfer{resolve: resolve, guest: guest, host: host}
	found := false
	pick := func(ref *binary.TypeRef) binary.TypeDesc {
		t, err := resolveTypeRef(ref, resolve)
		if err != nil || !nestedHandleIn(t, resolve, 0) {
			return nil
		}
		found = true
		return t
	}
	for i := range fd.Params {
		x.params = append(x.params, pick(&fd.Params[i].Type))
	}
	refs := funcResultTypeRefs(fd)
	for i := range refs {
		x.results = append(x.results, pick(&refs[i]))
	}
	if !found {
		return nil
	}
	return x
}

// nestedHandleTypes returns ts with nil for each type holding no handle below
// the top level, and whether any does.
func nestedHandleTypes(ts []binary.TypeDesc, resolve abi.Resolver) ([]binary.TypeDesc, bool) {
	out := make([]binary.TypeDesc, len(ts))
	found := false
	for i, t := range ts {
		if nestedHandleIn(t, resolve, 0) {
			out[i], found = t, true
		}
	}
	return out, found
}

// nestedHandleIn reports whether a value of type t holds an own or borrow
// handle at depth 1 or more -- t itself is depth 0.
func nestedHandleIn(t binary.TypeDesc, resolve abi.Resolver, depth int) bool {
	return handleIn(t, resolve, depth, false)
}

// nestedBorrowIn reports whether a value of type t holds a borrow handle
// below the top level.
func nestedBorrowIn(t binary.TypeDesc, resolve abi.Resolver) bool {
	return handleIn(t, resolve, 0, true)
}

func handleIn(t binary.TypeDesc, resolve abi.Resolver, depth int, borrowOnly bool) bool {
	sub := func(ref *binary.TypeRef) bool {
		if ref == nil {
			return false
		}
		st, err := resolveTypeRef(ref, resolve)
		return err == nil && handleIn(st, resolve, depth+1, borrowOnly)
	}
	switch d := t.(type) {
	case binary.OwnDesc:
		return depth > 0 && !borrowOnly
	case binary.BorrowDesc:
		return depth > 0
	case binary.RecordDesc:
		for i := range d.Fields {
			if sub(&d.Fields[i].Type) {
				return true
			}
		}
	case binary.TupleDesc:
		for i := range d.Elements {
			if sub(&d.Elements[i]) {
				return true
			}
		}
	case binary.VariantDesc:
		for i := range d.Cases {
			if sub(d.Cases[i].Type) {
				return true
			}
		}
	case binary.OptionDesc:
		return sub(&d.Element)
	case binary.ResultDesc:
		return sub(d.Ok) || sub(d.Err)
	case binary.ListDesc:
		return sub(&d.Element)
	case binary.FixedListDesc:
		return sub(&d.Element)
	case binary.MapDesc:
		return sub(&d.Key) || sub(&d.Value)
	}
	return false
}

// moveArgs moves the nested handles of a lifted arg list from the guest's table
// into the host's: an own is taken out of the guest's table and minted anew
// in the host's, as the guest's lift_own gives it up; a borrow is minted in
// the host's table for the call alone. It returns those borrows, for
// releaseBorrows once the call returns -- also when it fails part way.
func (x *hostHandleTransfer) moveArgs(args []abi.Value) ([]uint32, error) {
	var borrows []uint32
	for i, t := range x.params {
		if t == nil || i >= len(args) {
			continue
		}
		v, err := x.move(args[i], t, x.guest, x.host, &borrows)
		if err != nil {
			return borrows, fmt.Errorf("param %d: %w", i, err)
		}
		args[i] = v
	}
	return borrows, nil
}

// call runs fn on args with their nested handles moved in, and its results'
// moved back out. The borrows moved in last exactly as long as fn's call.
func (x *hostHandleTransfer) call(ctx context.Context, args []abi.Value, fn HostFunc) ([]abi.Value, error) {
	borrows, err := x.moveArgs(args)
	defer x.releaseBorrows(borrows)
	if err != nil {
		return nil, err
	}
	results, err := fn(ctx, args)
	if err != nil {
		return nil, err
	}
	return results, x.moveResults(results)
}

// moveResults moves the nested handles of a host func's results from the host's
// table into the guest's.
func (x *hostHandleTransfer) moveResults(results []abi.Value) error {
	for i, t := range x.results {
		if t == nil || i >= len(results) {
			continue
		}
		v, err := x.move(results[i], t, x.host, x.guest, nil)
		if err != nil {
			return fmt.Errorf("result %d: %w", i, err)
		}
		results[i] = v
	}
	return nil
}

// tagOf is the table tag of resource index r, as the types name it.
func (x *hostHandleTransfer) tagOf(r uint32) uint32 {
	if x.tag != nil {
		if t, ok := x.tag(r); ok {
			return t
		}
	}
	return r
}

// releaseBorrows drops the borrows moveArgs minted in the host's table.
func (x *hostHandleTransfer) releaseBorrows(borrows []uint32) {
	for _, h := range borrows {
		x.host.removeEntry(h)
	}
}

// move returns v, of type t, with every handle in it moved from one table to
// the other; t is never a handle itself at depth 0, since those params and
// results hold no handle below the top level. A nil table is the rep side: a
// handle comes out of from as its rep, or a rep goes into to as a handle.
// borrows collects the borrows minted on the way in; a borrow cannot travel
// the other way, out of a func's results, which the validator refuses.
func (x *hostHandleTransfer) move(v abi.Value, t binary.TypeDesc, from, to *handleTable, borrows *[]uint32) (abi.Value, error) {
	names := from
	if names == nil {
		names = to
	}
	return walkHandles(v, t, x.resolve, 0, func(t binary.TypeDesc, v abi.Value) (abi.Value, error) {
		own, isOwn := t.(binary.OwnDesc)
		r := own.ResourceType
		kind := "own"
		if !isOwn {
			r, kind = t.(binary.BorrowDesc).ResourceType, "borrow"
		}
		tag := x.tagOf(r)
		h, ok := v.(uint32)
		if !ok {
			return nil, fmt.Errorf("%s<%s>: expected a uint32 handle, got %T", kind, names.shortTypeName(tag), v)
		}
		if !isOwn && borrows == nil {
			return nil, fmt.Errorf("borrow<%s> in a result", names.shortTypeName(tag))
		}
		rep := h
		var err error
		switch {
		case from == nil:
		case isOwn:
			rep, err = from.TakeOwn(tag, h)
		default:
			rep, err = from.Rep(tag, h)
		}
		if err != nil || to == nil {
			return rep, err
		}
		if isOwn {
			return to.NewOwn(tag, rep), nil
		}
		nh := to.NewBorrow(tag, rep)
		*borrows = append(*borrows, nh)
		return nh, nil
	})
}

// walkHandles returns v, of type t, with visit applied to each own and borrow
// handle in it below depth 0, given the handle's type and value. A composite
// holding one is copied rather than rewritten: a result is the host's value,
// which it may keep.
func walkHandles(v abi.Value, t binary.TypeDesc, resolve abi.Resolver, depth int, visit func(binary.TypeDesc, abi.Value) (abi.Value, error)) (abi.Value, error) {
	return walkNested(v, t, resolve, depth, handleLeaves, visit)
}

// leaves is what walkNested visits: which types are leaves, and whether a
// type holds one at a depth.
type leaves struct {
	is   func(binary.TypeDesc) bool
	held func(binary.TypeDesc, abi.Resolver, int) bool
}

var handleLeaves = leaves{
	is: func(t binary.TypeDesc) bool {
		_, ok := resourceTypeIdxOf(t)
		return ok
	},
	held: nestedHandleIn,
}

// walkNested is walkHandles for the leaves l names.
func walkNested(v abi.Value, t binary.TypeDesc, resolve abi.Resolver, depth int, l leaves, visit func(binary.TypeDesc, abi.Value) (abi.Value, error)) (abi.Value, error) {
	if l.is(t) {
		if depth == 0 {
			return v, nil
		}
		return visit(t, v)
	}
	sub := func(v abi.Value, ref *binary.TypeRef) (abi.Value, error) {
		st, err := resolveTypeRef(ref, resolve)
		if err != nil {
			return nil, err
		}
		if !l.held(st, resolve, depth+1) {
			return v, nil
		}
		return walkNested(v, st, resolve, depth+1, l, visit)
	}
	each := func(vs []abi.Value, ref func(int) *binary.TypeRef) (abi.Value, error) {
		out := make([]abi.Value, len(vs))
		for i, e := range vs {
			nv, err := sub(e, ref(i))
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	}
	switch d := t.(type) {
	case binary.RecordDesc, binary.TupleDesc, binary.ListDesc, binary.FixedListDesc, binary.MapDesc:
		vs, ok := v.([]abi.Value)
		if !ok {
			return nil, fmt.Errorf("%T: expected []Value, got %T", t, v)
		}
		switch d := t.(type) {
		case binary.RecordDesc:
			return each(vs, func(i int) *binary.TypeRef { return &d.Fields[i].Type })
		case binary.TupleDesc:
			return each(vs, func(i int) *binary.TypeRef { return &d.Elements[i] })
		case binary.ListDesc:
			return each(vs, func(int) *binary.TypeRef { return &d.Element })
		case binary.FixedListDesc:
			return each(vs, func(int) *binary.TypeRef { return &d.Element })
		default: // map<K, V>: a list of [K, V] pairs
			pair := binary.TupleDesc{Elements: []binary.TypeRef{t.(binary.MapDesc).Key, t.(binary.MapDesc).Value}}
			out := make([]abi.Value, len(vs))
			for i, e := range vs {
				nv, err := walkNested(e, pair, resolve, depth+1, l, visit)
				if err != nil {
					return nil, err
				}
				out[i] = nv
			}
			return out, nil
		}
	case binary.VariantDesc:
		vv, ok := v.(abi.VariantValue)
		if !ok {
			return nil, fmt.Errorf("variant: expected VariantValue, got %T", v)
		}
		if u32.OutOfRange(vv.Disc, len(d.Cases)) || d.Cases[vv.Disc].Type == nil {
			return v, nil
		}
		p, err := sub(vv.Payload, d.Cases[vv.Disc].Type)
		if err != nil {
			return nil, err
		}
		return abi.VariantValue{Disc: vv.Disc, Payload: p}, nil
	case binary.OptionDesc:
		if v == nil {
			return nil, nil
		}
		if s, ok := v.(abi.Some); ok {
			x, err := sub(s.Value, &d.Element)
			return abi.Some{Value: x}, err
		}
		return sub(v, &d.Element)
	case binary.ResultDesc:
		rv, ok := v.(abi.ResultValue)
		if !ok {
			return nil, fmt.Errorf("result: expected ResultValue, got %T", v)
		}
		ref := d.Ok
		if rv.IsErr {
			ref = d.Err
		}
		if ref == nil {
			return v, nil
		}
		p, err := sub(rv.Payload, ref)
		if err != nil {
			return nil, err
		}
		return abi.ResultValue{IsErr: rv.IsErr, Payload: p}, nil
	}
	return v, nil
}
