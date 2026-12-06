package wasm

import (
	"slices"
	"unsafe"
	"weak"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/internalapi"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

// Exception represents a thrown WebAssembly exception. It is also the api.Exception a call an exception
// escapes returns, and the one a host function throws, so an exception keeps its identity across every
// crossing between wasm and the host.
type Exception struct {
	// obj is this exception's object on the store's managed heap, which every exnref naming it points at.
	// It comes first so that Lookup can get from the object back to the exception, and lives here rather than
	// as a field of GCObject so that struct and array objects stay in their size class. Its Type is nil,
	// which is how an exception object is told from a struct or an array.
	obj GCObject
	internalapi.WazyOnlyType
	// TagInstance is the tag instance that was thrown.
	TagInstance *TagInstance
	// Values holds the argument values matching the tag's function type params: see TagInstance.ValueCount.
	Values []uint64
}

// Tag implements api.Exception.
func (e *Exception) Tag() api.Tag { return e.TagInstance }

// Params implements api.Exception.
func (e *Exception) Params() []uint64 { return e.Values }

// Error implements error. An exception is an error only once it escapes a call, uncaught.
func (e *Exception) Error() string { return wasmruntime.ErrRuntimeUncaughtException.Error() }

// Is makes an escaped exception the uncaught exception error it replaced.
func (e *Exception) Is(target error) bool { return target == wasmruntime.ErrRuntimeUncaughtException }

// ParamTypes implements api.Tag.
func (t *TagInstance) ParamTypes() []api.ValueType { return ToApiValueType(t.Type.Params) }

// ValueCount is the length of the Values of an exception of t: one word per param, two for a v128, its
// low half first.
func (t *TagInstance) ValueCount() int {
	n := len(t.Type.Params)
	for _, p := range t.Type.Params {
		if p == ValueTypeV128 {
			n++
		}
	}
	return n
}

// ExnRefNull is the exnref a `ref.null exn` produces, and never names an
// exception.
const ExnRefNull uint64 = 0

// ExceptionTable hands out the exnref values guest code holds.
//
// # Why a handle
//
// An exnref must not be a raw pointer to the Exception. The value is opaque to
// the guest, but it is a Go heap address the collector cannot see: nothing in
// wasm memory, in a wasm local, or in an exnref-typed global roots the object
// it points at. A guest that keeps an exnref past the point where the runtime
// stops naming the exception would then hold a dangling pointer, and
// `throw_ref` on it would read -- and the throw path write -- reclaimed Go
// heap. That is https://github.com/tetratelabs/wazero/issues/2522, which wazy
// shared: with the pointer form, a guest that caught by reference, threw
// again, and re-threw the first reference read the wrong tag or crashed the
// process, reproducibly.
//
// # Lifetime
//
// An exnref is a handle on the store's managed heap (GCHeap), the same kind of
// handle a struct or an array has, so the store's collector decides when the
// exception it names can go: it stays while any wasm stack, global, table, GC
// object field, or the params of another live exception holds the handle, and
// is reclaimed once none does. Exceptions are garbage-collected values in the
// spec, and before this a store kept every one it ever handed out until it was
// closed -- two entries for every throw a guest caught, which a long-running
// C++ guest turns into an unbounded leak.
//
// An exception object's fields are its params, so whatever references the
// exception carries -- a struct, another exnref -- stay alive with it.
//
// The handle carries its slot's generation, so one kept past a collection that
// reclaimed it names nothing, and `throw_ref` on it traps rather than reaching
// whatever took the slot over. Only wasm, or an exception that escaped to the
// host carrying it (see Escape), keeps an exnref alive.
type ExceptionTable struct {
	s *Store
}

// Ref returns a new exnref naming exn. It may ask the store for a collection,
// which happens at the next safepoint, never here.
func (t ExceptionTable) Ref(exn *Exception) uint64 {
	exn.obj.Fields = exn.Values
	ref, collect := t.s.GC.Alloc(&exn.obj)
	if collect {
		t.s.RequestGC()
	}
	return ref
}

// Escape keeps the references exn carries alive for as long as the host holds exn, which escaped a call: the
// host may throw it again, and nothing else on the store reaches them.
func (t ExceptionTable) Escape(exn *Exception) {
	if !slices.ContainsFunc(exn.Values, IsGCHeapRef) {
		return
	}
	p := weak.Make(exn)
	g := &t.s.gc
	g.mu.Lock()
	defer g.mu.Unlock()
	if slices.Contains(g.escaped, p) {
		return
	}
	if len(g.escaped) == cap(g.escaped) {
		g.escaped = slices.DeleteFunc(g.escaped, func(p weak.Pointer[Exception]) bool { return p.Value() == nil })
	}
	g.escaped = append(g.escaped, p)
}

// Lookup returns the exception an exnref names, or false if it names none.
// Guest code cannot forge an exnref -- there is no instruction converting an
// integer to one -- but a handle from a different Store, or one handed to the
// host and since reclaimed, would land here, and must trap rather than resolve.
func (t ExceptionTable) Lookup(ref uint64) (*Exception, bool) {
	if ref == ExnRefNull {
		return nil, false
	}
	s, ok := t.s.GC.slotOf(ref)
	if !ok || s.obj.Type != nil {
		return nil, false
	}
	return (*Exception)(unsafe.Pointer(s.obj)), true
}
