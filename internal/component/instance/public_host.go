package instance

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/samyfodil/wazy/internal/component/abi"
	"github.com/samyfodil/wazy/internal/component/binary"
)

// This file is the engine-side surface an OUT-OF-TREE host implementation
// registers through -- the same surface wazy's own WASI 0.2 implementation
// uses. Everything here was previously unexported and reachable only from
// inside this package; a host living in another module needs all of it, so
// each is a thin exported form of the internal original rather than a
// parallel path. The component package re-exports these.

// HandleTable is one component instance's resource handle table: the thing
// that maps a guest-visible handle to the host representation behind it.
// A host func that mints an own<T>/borrow<T> nested inside a composite
// result must do so through this table (the engine translates only
// top-level handles automatically), which is what WithResourcesHook exists
// to hand over.
type HandleTable = handleTable

// WithImportCustom registers fn as the host implementation of iface/name
// with a hand-built signature: fd describes the WIT types and resolve maps
// its TypeRefs back to descriptors (both from a TypeTable).
//
// This is the general form of WithImport. WithImport synthesizes a FuncDesc
// from a flat list of types, which cannot express a composite whose children
// are themselves composites; passing the FuncDesc directly can express any
// WIT type, at the cost of building the type table yourself.
func WithImportCustom(iface, name string, fn HostFunc, fd binary.FuncDesc, resolve abi.Resolver) Option {
	return withImportCustom(iface, name, fn, fd, resolve)
}

// WithResourceTag declares that the resource named `name`, exported by the
// imported interface `iface`, is the resource this host implementation tags
// as `tag` when it mints handles.
//
// This is not optional for a resource-bearing interface. The guest's own
// generated bindings drop handles through a canon resource.drop carrying the
// component binary's type index, while the host mints them under a
// caller-chosen tag; without this mapping the two numberings disagree and the
// first drop trips the handle table's cross-type check.
func WithResourceTag(iface, name string, tag uint32) Option {
	return withResourceTag(iface, name, tag)
}

// WithResourcesHook registers a callback invoked once per instantiation with
// that instance's HandleTable, before any host func can run. A host
// implementation needs it to mint handles for own<T>/borrow<T> nested inside
// composite results, which the automatic top-level translation does not
// cover.
func WithResourcesHook(hook func(*HandleTable)) Option {
	return withResourcesHook(hook)
}

// WithHostResourceDtor registers the Go destructor run when the guest drops
// an owned handle of the host resource tagged `tag` -- the hook for releasing
// whatever the rep names.
func WithHostResourceDtor(tag uint32, fn func(ctx context.Context, rep uint32) error) Option {
	return withHostResourceDtor(tag, fn)
}

// WithHostState attaches an opaque value to every Instance built with this
// option, retrievable via Instance.HostState(key). It is how a host
// implementation of a stateful interface keeps per-instance state: the value
// is created once per Instantiate call and lives exactly as long as the
// Instance.
//
// key should be a package-private type, not a bare string, so two independent
// host implementations cannot collide.
func WithHostState(key, value any) Option {
	return func(c *config) {
		if c.hostState == nil {
			c.hostState = map[any]any{}
		}
		c.hostState[key] = value
	}
}

// WithInstanceHook registers fn to be handed each Instance built with this
// option as soon as it exists, before any guest code runs: how a host
// import that makes a stream or future to return, or holds work open with
// Hold, finds its Instance. The Instance is not usable from fn itself, only
// from the host calls that come after.
func WithInstanceHook(fn func(*Instance)) Option {
	return func(c *config) {
		c.instanceHooks = append(c.instanceHooks, fn)
	}
}

// WithCloseHook registers fn to run once, when the Instance built with this
// option closes, after its guest is stopped and before its modules close: how
// a host releases what it holds for the instance -- sockets, connections --
// that the guest never dropped.
func WithCloseHook(fn func()) Option {
	return func(c *config) {
		c.closeHooks = append(c.closeHooks, fn)
	}
}

// WithInstanceOptions calls fn on each Instantiate given this option and
// applies the options it returns: how a host keeps state of each instance's
// own -- with WithInstanceHook among them to learn that instance -- when one
// set of options instantiates many.
func WithInstanceOptions(fn func() []Option) Option {
	return func(c *config) {
		for _, o := range fn() {
			o(c)
		}
	}
}

// Hold marks host work the guest may wait on that finishes on a goroutine of
// the host's own: a timer, a read from a pipe, a network request. It returns
// the work's post, which queues fn to run on the instance's scheduler, where
// fn may resolve an AsyncCall or carry on a stream or future. Call post
// exactly once, from any goroutine; later calls do nothing.
//
// Until it is called, a guest waiting with nothing else to run waits for it,
// rather than trapping as deadlocked. An error fn returns fails the call
// that was waiting. A host whose work outlives a cancelled context should
// post an fn returning the context's error.
func (in *Instance) Hold() (post func(fn func() error)) { return in.sched.hold() }

// Idle reports whether the instance has no parked guest tasks or queued
// scheduler work remaining. Like Drive, call it between calls.
func (in *Instance) Idle() bool {
	return len(in.sched.parked) == 0 && len(in.sched.runq) == 0
}

// Drive runs the instance -- its guests' parked work and the host's held
// work -- until done reports true, as a call does while it waits. A guest
// whose export returned before it finished, as an HTTP handler that streams
// its body after returning the response, carries on here. Call it between
// calls, not from a host call. It fails once nothing left to run can make
// done true, with what a guest trapped with, or with ctx's error once ctx
// ends. Close stops a Drive running on another goroutine and waits for it.
func (in *Instance) Drive(ctx context.Context, done func() bool) error {
	if in.sched.pumping || in.inHostCall > 0 || in.activeTask != nil {
		return errors.New("component/instance: Drive called from inside the instance")
	}
	if in.sched.lockdown {
		return in.cannotEnter("Drive")
	}
	ctx, cancel := context.WithCancel(ctx)
	d := &driveStop{cancel: cancel, done: make(chan struct{})}
	in.amu.Lock()
	if in.closed {
		in.amu.Unlock()
		cancel()
		return errors.New("component/instance: Drive: the instance is closed")
	}
	in.driving = d
	in.amu.Unlock()
	defer func() {
		in.amu.Lock()
		in.driving = nil
		in.amu.Unlock()
		cancel()
		close(d.done)
	}()
	var finished atomic.Bool
	stop := context.AfterFunc(ctx, func() {
		in.sched.hold()(func() error {
			if finished.Load() {
				return nil
			}
			return ctx.Err()
		})
	})
	defer func() {
		finished.Store(true)
		stop()
	}()
	if err := in.sched.drive(done); err != nil {
		if errors.Is(err, errAsyncDeadlock) {
			return errors.New("component/instance: Drive: deadlock: nothing left to run can finish what the host waits for")
		}
		return err
	}
	return nil
}

// driveStop is how Close stops a Drive running on another goroutine and
// waits for it to return.
type driveStop struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// HostState returns the value registered under key by WithHostState, or nil.
func (in *Instance) HostState(key any) any {
	if in.hostState == nil {
		return nil
	}
	return in.hostState[key]
}

// InstanceExports returns the names of the interfaces this component
// instance exports, as they appear in the binary (version suffix included).
// An interface nested in an exported instance is named by the path of export
// names leading to it, joined by "#" ("outer#iface"), as CallExport takes it.
//
// A host implementation needs this to find an export whose exact versioned
// name it cannot know in advance: a component exporting
// wasi:http/incoming-handler@0.2.3 and one exporting @0.2.0 are the same
// interface to a host that wants to drive it. The caller matches on the
// versionless prefix and uses the full name it finds here to Call.
func (in *Instance) InstanceExports() []string {
	out := make([]string, 0, len(in.instanceExports))
	for name := range in.instanceExports {
		out = append(out, name)
	}
	return out
}

// Resources returns this instance's handle table.
//
// WithResourcesHook covers the registration-time need (a host func minting a
// handle nested in a result). This covers the other direction: a host that
// DRIVES an exported interface must mint the own<T>/borrow<T> handles it
// passes in, and only has the Instance to work from -- which is exactly what
// wasi:http's server side does to hand the guest an incoming-request. A host
// minting for one exported interface wants ResourcesFor, which also answers
// for an interface this instance only re-exposes.
func (in *Instance) Resources() *HandleTable { return in.resources }

// ResourcesFor returns the handle table the handles passed to the exported
// interface iface live in: this instance's own, or -- for an interface it
// only re-exposes, one a component it instantiated defines -- the table of
// that component, whose canonical ABI is the one that reads them. A host that
// mints the handles it passes to CallExport mints them here.
//
// An instance that re-exposes nothing answers inline: wasi:http's server asks
// once per request.
func (in *Instance) ResourcesFor(iface string) *HandleTable {
	if len(in.reexposedInstances) == 0 {
		return in.resources
	}
	return in.reexposedResources(iface)
}

// reexposedResources follows iface through the instances re-exposing it to
// the one defining it. It loops rather than recursing so ResourcesFor stays
// inlinable.
func (in *Instance) reexposedResources(iface string) *HandleTable {
	for {
		r, ok := in.reexposedInstances[iface]
		if !ok {
			return in.resources
		}
		in, iface = r.owner, r.name
	}
}

// Harness builds a host implementation's registered funcs without
// instantiating a component, so they can be called directly. It backs the
// public component/componenttest package -- see that package's doc for why
// this exists.
type Harness struct {
	cfg       *config
	resources *handleTable
}

// NewHarness applies opts and runs the resource hooks, exactly as
// Instantiate would before any host func executes.
func NewHarness(opts []Option) *Harness {
	c := newConfig(opts)
	res := newHandleTable()
	res.setResourceNames(c.resourceTags)
	runResourceHooks(c, res)
	return &Harness{cfg: c, resources: res}
}

// Func returns the HostFunc registered for iface/name, or nil. iface is
// matched with its version suffix stripped, matching registration.
func (h *Harness) Func(iface, name string) HostFunc {
	hi, ok := h.cfg.imports[mkImportKey(iface, name)]
	if !ok {
		return nil
	}
	return hi.fn
}

// Resources returns the handle table the hooks were given -- the same one a
// real instantiation would hand out, so handles minted by a host func under
// test can be resolved here.
func (h *Harness) Resources() *HandleTable { return h.resources }

// Registered returns every import these options registered, as
// interface name -> func names. Interface names appear with their version
// suffix already stripped, matching how registration keys them.
func (h *Harness) Registered() map[string][]string {
	out := map[string][]string{}
	for key := range h.cfg.imports {
		out[key.iface] = append(out[key.iface], key.name)
	}
	return out
}
