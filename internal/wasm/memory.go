package wasm

import (
	"container/list"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/internalapi"
	"github.com/samyfodil/wazy/internal/wasmruntime"
)

const (
	// MemoryPageSize is the unit of memory length in WebAssembly,
	// and is defined as 2^16 = 65536.
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#memory-instances%E2%91%A0
	MemoryPageSize = uint32(65536)
	// MemoryLimitPages is maximum number of pages defined (2^16).
	// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#grow-mem
	MemoryLimitPages = uint32(65536)
	// Memory64LimitPages is the maximum number of pages a memory declared with
	// an i64 index type may have (2^48). Note this is the *specification*
	// ceiling on what a module may declare, not on what wazy will allocate:
	// see Store.Memory64LimitPages for the latter.
	// See https://webassembly.github.io/memory64/core/valid/types.html
	Memory64LimitPages = uint64(1) << 48
	// MemoryPageSizeInBits satisfies the relation: "1 << MemoryPageSizeInBits == MemoryPageSize".
	MemoryPageSizeInBits = 16
)

// compile-time check to ensure MemoryInstance implements api.Memory
var _ api.Memory = &MemoryInstance{}

type waiters struct {
	mux sync.Mutex
	l   *list.List
}

// MemoryInstance represents a memory instance in a store, and implements api.Memory.
//
// Note: In WebAssembly 1.0 (20191205), there may be up to one Memory per module, which means the precise memory is
// always ModuleInstance.Memories index zero: `mod.Memories[0]`. With api.CoreFeatureMultiMemory enabled, a module
// may declare or import more than one memory, indexed by ModuleInstance.Memories.
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#memory-instances%E2%91%A0.
type MemoryInstance struct {
	internalapi.WazyOnlyType

	// sizeBytes is the logical byte length visible to Wasm and host APIs. The
	// native engine may update this scalar after checked in-capacity growth;
	// Buffer's slice header is only mutated by Go.
	//
	// A shared memory reads and writes it with sync/atomic, which on a platform
	// whose int is 32 bits wide (GOARCH=386, arm, wasm) requires the field to
	// be 64-bit aligned. The only alignment the compiler guarantees there is
	// for the first word of an allocated struct, so this field is kept first
	// and memoryInstanceSizeBytesIsAligned below fails the build if it moves.
	// Placing it first rather than switching to atomic.Uint64 keeps the plain
	// non-shared reads plain, and keeps the offset the native engine writes
	// through (MemoryInstanceNativeGrowOffsets) a plain uint64.
	sizeBytes uint64

	Buffer        []byte
	Min, Cap, Max uint64
	Shared        bool
	// IsMemory64 is true when this memory is indexed by i64 rather than i32.
	IsMemory64 bool
	// nativeGrowCap is the byte length that the native engine may expose
	// without calling back into Go. It is zero for shared and custom-allocator
	// memories, whose growth must always use Grow, and while another module
	// imports the memory: see importedBy.
	nativeGrowCap uint64
	// growReservePages is the configured spare capacity to allocate after a Go
	// fallback grows this memory's backing buffer.
	growReservePages uint64
	// capHighWater points at the owning module's Memory.capHighWaterPages, so a
	// reallocating grow can tell the next instantiation of the same module how
	// much backing to start with. It points into the decoded module, which
	// outlives every instance built from it. Nil for a MemoryInstance built
	// without a module -- tests, and the component-model host memories.
	capHighWater *uint32
	// backing is the explicitly allocated region. Buffer remains the Go-owned
	// logical view, while native code may expose bytes up to len(backing) by
	// updating sizeBytes without mutating either slice header.
	backing []byte
	// definition is known at compile time.
	definition api.MemoryDefinition

	// index is this memory's Index within its owning ModuleInstance.Memories.
	index Index

	// Mux is used in interpreter mode to prevent overlapping calls to atomic instructions,
	// introduced with WebAssembly threads proposal, and in compiler mode to make memory modifications
	// within Grow non-racy for the Go race detector.
	Mux sync.Mutex

	// waiters implements atomic wait and notify. It is implemented similarly to golang.org/x/sync/semaphore,
	// with a fixed weight of 1 and no spurious notifications.
	waiters sync.Map

	// ownerModuleEngine is the module engine that owns this memory instance.
	ownerModuleEngine ModuleEngine

	expBuffer api.LinearMemory

	// importers counts the live ModuleInstances -- other than the owner --
	// that have imported this memory via cross-module resolution (see store.go's
	// resolveImports, ExternTypeMemory case); each decrements it on its own
	// Close. Guarded by Mux. (imported == importers > 0.)
	//
	// ownerClosed is true once the owning module's ensureResourcesClosed has
	// run. Guarded by Mux.
	//
	// Together these let the owner's Close, an importer's Close, and a
	// concurrent resolveImports agree, race-free, on when it is safe to return
	// Buffer to the linear-memory buffer pool (memory_pool.go): only once the
	// owner has closed AND importers has fallen to 0. Whichever close observes
	// that last claims the buffer under Mux (via released, below) and pools it,
	// so it is recycled exactly once. See memory_pool.go's doc for the full
	// argument.
	importers   int
	ownerClosed bool

	// importedBy are the modules that import this memory, each with the memory's index there: an engine
	// may keep its base and length where its code reads them, as the owner's does, so a grow tells them
	// too. While there are any, nativeGrowCap is zero, so that the owner's code, which writes only its own
	// copy, leaves every grow to Grow. Guarded by Mux.
	importedBy []memoryImport

	// poolable is set once at construction: true exactly for a plain
	// make([]byte)/pooled buffer (allocator == nil, not shared), the only kind
	// that goes through the buffer pool. It is immutable, so both an owner's and
	// an importer's Close read it without the Mux -- and it stays mutually
	// exclusive with expBuffer (allocator-backed) and Shared memories, which are
	// never pooled.
	poolable bool

	// released is set by the close that releases this memory's underlying
	// storage -- returning Buffer to the linear-memory pool, or freeing an
	// allocator's expBuffer -- immediately BEFORE it does so, and is read by
	// every api.Memory accessor through visibleBuffer.
	//
	// It replaces nil-ing Buffer/backing at close, which was a plain write to
	// fields every accessor reads with no lock: a data race with any goroutine
	// still reading the memory through an api.Memory it holds (issue #69), and
	// with the interpreter's own direct mem.Buffer reads, which is reachable
	// because an embedder may close a module from a watchdog goroutine while
	// its call is still unwinding. An atomic here costs one load on the
	// api.Memory path -- which the guest never takes, since both engines index
	// mem.Buffer directly -- and lets the close write nothing at all.
	//
	// What it guarantees: a read that observes it fails cleanly (ok == false)
	// rather than seeing whatever the pool later hands that array to. What it
	// does not: a []byte an earlier Read returned keeps aliasing the array
	// regardless. See api.Memory's doc -- that one cannot be fixed while the
	// buffer is pooled at all, and the pool is worth 2.1x on Instantiate.
	released atomic.Bool

	// callers is every callEngine that can run against this memory, held
	// weakly so a handle the embedder drops does not pin its callEngine here
	// for the life of the module.
	//
	// It exists because released does NOT reach the engines: the interpreter
	// and the native engine index mem.Buffer directly on their hot paths, as
	// they must, so neither notices that the memory was closed. Closing a
	// module whose call is still running -- what a watchdog does, and what
	// go-pdfium's Kill() relies on --
	// therefore pooled the buffer while that call was still reading and
	// writing it, and the next instantiation got the same array. Observed as
	// one instance's i64.store racing another's i32.load at the same address.
	//
	// The obvious shape for that -- one counter on this struct, incremented
	// and decremented per call -- is a shared cache line that every caller
	// writes, so N goroutines calling one module (the pattern
	// api.Function.Call's own doc points at) serialize on it: measured at 3x
	// main on four cores, and scaling backwards where main scales forwards.
	// So each callEngine keeps its own CallSlot on its own line and the close
	// scans these instead, which moves the only contended access to the close,
	// where it is rare. Guarded by Mux.
	callers []weak.Pointer[CallSlot]
	// callerChunks holds the rest of them, a chunk at a time. See CallSlotFor.
	callerChunks []weak.Pointer[callSlotChunk]

	// pendingRelease is the storage a close claimed but could not release,
	// because a call was still in flight. The last call to leave performs it.
	// Guarded by Mux; exactly one of the two fields is set.
	//
	// recycle holds the WHOLE backing allocation, not the logically dirty
	// prefix. The prefix is taken when the release actually happens, because
	// the call this was deferred to can still grow the memory within reserved
	// capacity and write above whatever the length was at close -- and the
	// pool clears only the prefix it is handed, so those bytes would reach the
	// next tenant. See putPooledMemoryBuffer, and issue #74.
	pendingRelease struct {
		recycle []byte           // whole backing; the prefix is taken at release
		free    api.LinearMemory // a custom allocator's pages
	}
}

// CallSlot is one callEngine's record of whether it is inside a top-level call.
// Each callEngine owns one and registers it with every memory its module can
// reach (ModuleInstance.CallSlotFor), so a close can find the calls in
// flight by scanning MemoryInstance.callers rather than every call writing a
// counter they all share. The word is only ever written by the one goroutine
// running that callEngine, on that callEngine's own cache line.
type CallSlot struct {
	// inFlight is slotIdle, slotBusy, or slotHandoff. The owning goroutine
	// moves it idle->busy on entry and busy->idle on exit; a close that finds
	// it busy moves it busy->handoff, which is how the exiting call learns it
	// owes a release WITHOUT loading anything per memory. That keeps the exit
	// path one atomic and no loop, which is most of what this costs per call.
	inFlight uint32
}

const (
	slotIdle uint32 = iota
	slotBusy
	slotHandoff
)

// Enter records that a top-level call is starting.
//
// It is a sequentially consistent store and the engines load
// ModuleInstance.Closed right after it, while a close sets Closed and then
// scans the slots: both orders are in the same total order, so either the
// close sees this call in flight and defers the release, or this call sees the
// close.
func (s *CallSlot) Enter() { atomic.StoreUint32(&s.inFlight, slotBusy) }

const (
	// callSlotsSingly is how many callEngines a module registers their own CallSlot for before it hands out
	// slots from chunks. A module instantiated per request looks up a few functions, and must not pay for a
	// chunk it barely uses.
	callSlotsSingly = 4
	// callSlotsPerChunk is how many CallSlots one callSlotChunk holds.
	callSlotsPerChunk = 32
)

// callSlotChunk is a batch of CallSlots for one module's callEngines. Each is alone on its line, so calls on
// different callEngines never write the same one: 128 bytes is the line of Apple's arm64 cores and the pair of
// lines an amd64 core prefetches together. A memory holds a chunk weakly, as it does a single slot, and a
// callEngine's pointer into the chunk keeps all of it alive.
type callSlotChunk [callSlotsPerChunk]struct {
	CallSlot
	_ [128 - unsafe.Sizeof(CallSlot{})]byte
}

// CallSlotFor returns the CallSlot a new callEngine of this module records its calls on, already visible to
// every memory the module can reach. own is a slot inside the callEngine. It runs once per callEngine, when
// the callEngine is built.
//
// A module's first callEngines register their own slot, a weak pointer each. Past callSlotsSingly, which is a
// module looking up a function for every call, they get slots out of a chunk instead, and a chunk takes one
// weak pointer for callSlotsPerChunk callEngines: weak.Make is most of what a lookup costs.
func (m *ModuleInstance) CallSlotFor(own *CallSlot) *CallSlot {
	if len(m.Memories) == 0 {
		return own // there is nothing to register with
	}
	m.slotMux.Lock()
	defer m.slotMux.Unlock()
	if m.slotsSingly < callSlotsSingly {
		m.slotsSingly++
		p := weak.Make(own)
		for _, mem := range m.Memories {
			mem.Mux.Lock()
			mem.callers = appendLive(mem.callers, p)
			mem.Mux.Unlock()
		}
		return own
	}
	if m.slotChunk == nil || m.slotNext == callSlotsPerChunk {
		m.slotChunk, m.slotNext = new(callSlotChunk), 0
		p := weak.Make(m.slotChunk)
		for _, mem := range m.Memories {
			mem.Mux.Lock()
			mem.callerChunks = appendLive(mem.callerChunks, p)
			mem.Mux.Unlock()
		}
	}
	s := &m.slotChunk[m.slotNext].CallSlot
	m.slotNext++
	return s
}

// appendLive appends p to ps. When that is about to grow ps, it first drops the pointers whose target was
// collected, so a module that keeps looking up fresh handles reuses the space instead of growing forever.
// Compacting on the grow boundary makes it amortized: the scan is only as frequent as the reallocation it
// replaces.
func appendLive[T any](ps []weak.Pointer[T], p weak.Pointer[T]) []weak.Pointer[T] {
	if len(ps) == cap(ps) && cap(ps) > 0 {
		live := ps[:0]
		for _, c := range ps {
			if c.Value() != nil {
				live = append(live, c)
			}
		}
		clear(ps[len(live):cap(ps)])
		ps = live
	}
	return append(ps, p)
}

// EnterCallMemories is a no-op kept for symmetry with ExitCall: the call
// announces itself once, on its own CallSlot, rather than once per memory.
//
// ExitCall is the pair. The engines call s.Enter() directly.

// ExitCall records that a top-level call on s has finished, and performs a
// release the close deferred if this was the last call out.
func (m *ModuleInstance) ExitCall(s *CallSlot) {
	if atomic.SwapUint32(&s.inFlight, slotIdle) == slotBusy {
		return // the overwhelmingly common case: nothing closed under us
	}
	m.exitHandoff()
}

// exitHandoff runs only when a close marked this slot while the call was
// running, so this call owes it the release it deferred.
//
// Deliberately not inlined: it is the cold path, and inlining its loop into
// ExitCall costs 77 of Go's 80-unit budget, which puts ExitCall itself over
// and turns every call's exit into a real call instead of two instructions.
//
//go:noinline
func (m *ModuleInstance) exitHandoff() {
	for _, mem := range m.Memories {
		if mem.released.Load() {
			mem.exitAfterRelease()
		}
	}
}

// exitAfterRelease runs when a call leaves a memory whose storage a close has
// already claimed. If no other call is still in flight, it performs the
// release the close deferred.
func (m *MemoryInstance) exitAfterRelease() {
	m.Mux.Lock()
	if m.anyCallInFlightLocked() {
		m.Mux.Unlock()
		return
	}
	backing, free := m.pendingRelease.recycle, m.pendingRelease.free
	m.pendingRelease.recycle, m.pendingRelease.free = nil, nil
	// Every call has drained, so the memory cannot grow again and this is the
	// first moment the dirty prefix is final. Read sizeBytes directly:
	// byteSize reports 0 from the moment the close set released.
	dirty := m.dirtyLenLocked(backing)
	m.Mux.Unlock()

	if free != nil {
		free.Free()
	} else if backing != nil {
		putPooledMemoryBuffer(backing[:dirty])
	}
}

// lastHolderGoneLocked reports whether the owner has closed and nothing holds this memory any more, so
// that whoever dropped the last hold releases its storage. Mux must be held.
func (m *MemoryInstance) lastHolderGoneLocked() bool {
	return m.ownerClosed && m.importers == 0 && (m.poolable || m.expBuffer != nil)
}

// releaseAfterLastHolder claims and releases this memory's storage when the
// caller has just dropped the last hold on it and the owner had already
// closed: it pools the buffer, or frees an allocator's. Whichever close
// observes "owner closed, nobody left" claims it through released, so it is
// still released exactly once.
func (m *MemoryInstance) releaseAfterLastHolder() {
	m.Mux.Lock()
	if m.released.Swap(true) {
		m.Mux.Unlock()
		return // another close already claimed it
	}
	var backing []byte
	free := m.expBuffer
	if free != nil {
		m.expBuffer = nil
	} else {
		backing = m.allocatedBuffer()
	}
	dirty := m.dirtyLenLocked(backing)
	inFlight := m.anyCallInFlightLocked()
	if inFlight {
		m.pendingRelease.recycle, m.pendingRelease.free = backing, free
	}
	m.Mux.Unlock()

	switch {
	case inFlight:
		// A call is still running against it; the last one out releases.
		m.exitAfterRelease()
	case free != nil:
		free.Free()
	default:
		poolAuditPut(m)
		putPooledMemoryBuffer(backing[:dirty])
	}
}

// dirtyLenLocked is how much of backing the guest could have written, taken
// from the live size rather than from whatever it was when the close ran. Mux
// must be held.
func (m *MemoryInstance) dirtyLenLocked(backing []byte) int {
	if backing == nil {
		return 0
	}
	size := m.sizeBytes
	if m.Shared {
		size = atomic.LoadUint64(&m.sizeBytes)
	}
	if size > uint64(len(backing)) {
		size = uint64(len(backing))
	}
	return int(size)
}

// anyCallInFlightLocked reports whether any callEngine that can reach this
// memory is inside a top-level call. Mux must be held.
// anyCallInFlightLocked reports whether any callEngine that can reach this
// memory is inside a top-level call, AND hands the release to whichever of
// them leaves last by moving its slot to slotHandoff. Mux must be held.
//
// A call that exits between this CAS and its own Swap reads slotBusy and
// returns without taking the handoff -- which is correct, because this scan
// then sees slotIdle for it and does not count it as in flight.
func (m *MemoryInstance) anyCallInFlightLocked() bool {
	busy := false
	for _, c := range m.callers {
		if s := c.Value(); s != nil && s.claimIfBusy() {
			busy = true
		}
	}
	for _, c := range m.callerChunks {
		chunk := c.Value()
		if chunk == nil {
			continue
		}
		for i := range chunk {
			if chunk[i].claimIfBusy() {
				busy = true
			}
		}
	}
	return busy
}

// claimIfBusy reports whether a call is in flight on s, and if one is, moves s to slotHandoff so that call
// performs the release when it leaves. See anyCallInFlightLocked.
func (s *CallSlot) claimIfBusy() bool {
	return atomic.CompareAndSwapUint32(&s.inFlight, slotBusy, slotHandoff) ||
		atomic.LoadUint32(&s.inFlight) == slotHandoff
}

// NewMemoryInstance creates a new instance based on the parameters in the SectionIDMemory.
//
// limitPages is the embedder's ceiling on how many pages this memory may
// actually occupy (see Store.MemoryLimitPages / Store.Memory64LimitPages). The
// instance's Max is the smaller of it and the module's declared maximum: a
// 64-bit memory may legally declare a maximum of up to Memory64LimitPages,
// which is far more than any host can allocate, so growth stops at whichever
// comes first. This mirrors what the binary decoder's memorySizer already does
// to a 32-bit memory's maximum. Pass MemoryLimitPages to apply only the
// module's own maximum.
//
// The caller must already have rejected a memSec whose Min exceeds limitPages;
// see ModuleInstance.buildMemory.
func NewMemoryInstance(memSec *Memory, allocator api.MemoryAllocator, moduleEngine ModuleEngine, limitPages uint64) *MemoryInstance {
	// Never below Min: a validated memSec always has Min <= Max, and buildMemory
	// has already rejected a Min over limitPages, so this only guards a
	// MemoryInstance built from a hand-written Memory that left Max unset.
	maxPages := max(min(limitPages, memSec.Max), memSec.Min)
	minBytes := MemoryPagesToBytesNum(memSec.Min)
	capBytes := MemoryPagesToBytesNum(max(min(memSec.Cap, maxPages), memSec.Min))
	maxBytes := MemoryPagesToBytesNum(maxPages)

	// Start where the last instance of this memory ended up, when that was
	// larger. Sizing only to Cap means a guest whose allocator grows the heap
	// even once pays a full reallocate-and-copy on every instantiation, and --
	// because the buffer pool buckets by exact capacity -- files the grown
	// buffer under a size no later instantiation ever asks for, so the pool
	// never hits either. Both go away once the initial allocation is already
	// the size the module settles at.
	//
	// The trade is that one instance which grew unusually large makes later
	// ones start large too, even if they would not have grown at all. That is
	// bounded by maxBytes -- the embedder's ceiling -- it is memory this module
	// has already been allowed to hold once, and untouched pages stay lazily
	// backed. The mark is never lowered: an instance needing less simply
	// exposes less, and shrinking it would hand the copy straight back to
	// whichever instance needs the larger size next.
	if hw := MemoryPagesToBytesNum(uint64(atomic.LoadUint32(&memSec.capHighWaterPages))); hw > capBytes {
		capBytes = min(hw, maxBytes)
	}

	var buffer, backing []byte
	var expBuffer api.LinearMemory
	if allocator != nil {
		expBuffer = allocator.Allocate(capBytes, maxBytes)
		buffer = expBuffer.Reallocate(minBytes)
		_ = buffer[:minBytes] // Bounds check that the minimum was allocated.
	} else if memSec.IsShared {
		// Shared memory needs a fixed buffer, so allocate with the maximum size.
		//
		// The rationale as to why we can simply use make([]byte) to a fixed buffer is that Go's GC is non-relocating.
		// That is not a part of Go spec, but is well-known thing in Go community (wazy's compiler heavily relies on it!)
		// 	* https://github.com/go4org/unsafe-assume-no-moving-gc
		//
		// Also, allocating Max here isn't harmful as the Go runtime uses mmap for large allocations, therefore,
		// the memory buffer allocation here is virtual and doesn't consume physical memory until it's used.
		// 	* https://github.com/golang/go/blob/go1.24.0/src/runtime/malloc.go#L1059
		buffer = make([]byte, minBytes, maxBytes)
	} else if pooled := getPooledMemoryBuffer(capBytes); pooled != nil {
		backing = pooled[:capBytes]
		buffer = backing[:minBytes]
	} else {
		backing = make([]byte, capBytes)
		buffer = backing[:minBytes]
	}
	poolable := allocator == nil && !memSec.IsShared
	growReservePages := uint64(0)
	if memSec.Cap > memSec.Min {
		growReservePages = memSec.Cap - memSec.Min
	}
	nativeGrowCap := uint64(0)
	if poolable {
		nativeGrowCap = uint64(len(backing))
	}
	mi := &MemoryInstance{
		Buffer:            buffer,
		backing:           backing,
		capHighWater:      &memSec.capHighWaterPages,
		Min:               memSec.Min,
		Cap:               memoryBytesNumToPages(uint64(cap(buffer))),
		Max:               maxPages,
		Shared:            memSec.IsShared,
		IsMemory64:        memSec.IsMemory64,
		nativeGrowCap:     nativeGrowCap,
		sizeBytes:         minBytes,
		growReservePages:  growReservePages,
		expBuffer:         expBuffer,
		ownerModuleEngine: moduleEngine,
		// Only a plain make([]byte)/pooled buffer is pool-eligible: not a custom
		// allocator's buffer (expBuffer) and not shared (fixed max buffer).
		poolable: poolable,
	}
	return mi
}

// Definition implements the same method as documented on api.Memory.
func (m *MemoryInstance) Definition() api.MemoryDefinition {
	return m.definition
}

// Size implements the same method as documented on api.Memory.
func (m *MemoryInstance) Size() uint32 {
	return uint32(m.byteSize())
}

// Size64 implements the same method as documented on api.Memory.
func (m *MemoryInstance) Size64() uint64 {
	return m.byteSize()
}

// ByteSize returns the logical memory size without the uint32 truncation
// required by api.Memory.Size at the four-gibibyte WebAssembly limit.
func (m *MemoryInstance) ByteSize() uint64 {
	return m.byteSize()
}

// ReadByte implements the same method as documented on api.Memory.
//
// It bounds-checks against the visible buffer's own length instead of calling
// hasSize, as do all the accessors below: hasSize and visibleBuffer each
// evaluate byteSize, and a shared memory's atomic load stops the compiler from
// merging the two.
func (m *MemoryInstance) ReadByte(offset uint32) (byte, bool) {
	buf := m.visibleBuffer()
	if uint64(offset) >= uint64(len(buf)) {
		return 0, false
	}
	return buf[offset], true
}

// ReadByteAt is ReadByte with a 64-bit offset.
func (m *MemoryInstance) ReadByteAt(offset uint64) (byte, bool) {
	buf := m.visibleBuffer()
	if offset >= uint64(len(buf)) {
		return 0, false
	}
	return buf[offset], true
}

// ReadUint16Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) ReadUint16Le(offset uint32) (uint16, bool) {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+2 > uint64(len(buf)) {
		return 0, false
	}
	return binary.LittleEndian.Uint16(buf[off : off+2]), true
}

// ReadUint16LeAt is ReadUint16Le with a 64-bit offset.
func (m *MemoryInstance) ReadUint16LeAt(offset uint64) (uint16, bool) {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 2, uint64(len(buf))) {
		return 0, false
	}
	return binary.LittleEndian.Uint16(buf[offset : offset+2]), true
}

// ReadUint32Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) ReadUint32Le(offset uint32) (uint32, bool) {
	return m.readUint32Le(offset)
}

// ReadUint32LeAt is ReadUint32Le with a 64-bit offset.
func (m *MemoryInstance) ReadUint32LeAt(offset uint64) (uint32, bool) {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 4, uint64(len(buf))) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(buf[offset : offset+4]), true
}

// ReadFloat32Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) ReadFloat32Le(offset uint32) (float32, bool) {
	v, ok := m.readUint32Le(offset)
	if !ok {
		return 0, false
	}
	return math.Float32frombits(v), true
}

// ReadUint64Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) ReadUint64Le(offset uint32) (uint64, bool) {
	return m.readUint64Le(offset)
}

// ReadUint64LeAt is ReadUint64Le with a 64-bit offset.
func (m *MemoryInstance) ReadUint64LeAt(offset uint64) (uint64, bool) {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 8, uint64(len(buf))) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(buf[offset : offset+8]), true
}

// ReadFloat64Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) ReadFloat64Le(offset uint32) (float64, bool) {
	v, ok := m.readUint64Le(offset)
	if !ok {
		return 0, false
	}
	return math.Float64frombits(v), true
}

// Read implements the same method as documented on api.Memory.
func (m *MemoryInstance) Read(offset, byteCount uint32) ([]byte, bool) {
	buf := m.visibleBuffer()
	off, end := uint64(offset), uint64(offset)+uint64(byteCount)
	if end > uint64(len(buf)) {
		return nil, false
	}
	return buf[off:end:end], true
}

// Read64 implements the same method as documented on api.Memory.
func (m *MemoryInstance) Read64(offset, byteCount uint64) ([]byte, bool) {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, byteCount, uint64(len(buf))) {
		return nil, false
	}
	end := offset + byteCount
	return buf[offset:end:end], true
}

// WriteByte implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteByte(offset uint32, v byte) bool {
	buf := m.visibleBuffer()
	if uint64(offset) >= uint64(len(buf)) {
		return false
	}
	buf[offset] = v
	return true
}

// WriteByteAt is WriteByte with a 64-bit offset.
func (m *MemoryInstance) WriteByteAt(offset uint64, v byte) bool {
	buf := m.visibleBuffer()
	if offset >= uint64(len(buf)) {
		return false
	}
	buf[offset] = v
	return true
}

// WriteUint16Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteUint16Le(offset uint32, v uint16) bool {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+2 > uint64(len(buf)) {
		return false
	}
	binary.LittleEndian.PutUint16(buf[off:off+2], v)
	return true
}

// WriteUint16LeAt is WriteUint16Le with a 64-bit offset.
func (m *MemoryInstance) WriteUint16LeAt(offset uint64, v uint16) bool {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 2, uint64(len(buf))) {
		return false
	}
	binary.LittleEndian.PutUint16(buf[offset:offset+2], v)
	return true
}

// WriteUint32Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteUint32Le(offset, v uint32) bool {
	return m.writeUint32Le(offset, v)
}

// WriteUint32LeAt is WriteUint32Le with a 64-bit offset.
func (m *MemoryInstance) WriteUint32LeAt(offset uint64, v uint32) bool {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 4, uint64(len(buf))) {
		return false
	}
	binary.LittleEndian.PutUint32(buf[offset:offset+4], v)
	return true
}

// WriteFloat32Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteFloat32Le(offset uint32, v float32) bool {
	return m.writeUint32Le(offset, math.Float32bits(v))
}

// WriteUint64Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteUint64Le(offset uint32, v uint64) bool {
	return m.writeUint64Le(offset, v)
}

// WriteUint64LeAt is WriteUint64Le with a 64-bit offset.
func (m *MemoryInstance) WriteUint64LeAt(offset, v uint64) bool {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, 8, uint64(len(buf))) {
		return false
	}
	binary.LittleEndian.PutUint64(buf[offset:offset+8], v)
	return true
}

// WriteFloat64Le implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteFloat64Le(offset uint32, v float64) bool {
	return m.writeUint64Le(offset, math.Float64bits(v))
}

// Write implements the same method as documented on api.Memory.
func (m *MemoryInstance) Write(offset uint32, val []byte) bool {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+uint64(len(val)) > uint64(len(buf)) {
		return false
	}
	copy(buf[off:], val)
	return true
}

// Write64 implements the same method as documented on api.Memory.
func (m *MemoryInstance) Write64(offset uint64, val []byte) bool {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, uint64(len(val)), uint64(len(buf))) {
		return false
	}
	copy(buf[offset:], val)
	return true
}

// WriteString implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteString(offset uint32, val string) bool {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+uint64(len(val)) > uint64(len(buf)) {
		return false
	}
	copy(buf[off:], val)
	return true
}

// WriteString64 implements the same method as documented on api.Memory.
func (m *MemoryInstance) WriteString64(offset uint64, val string) bool {
	buf := m.visibleBuffer()
	if rangeOutOfBounds(offset, uint64(len(val)), uint64(len(buf))) {
		return false
	}
	copy(buf[offset:], val)
	return true
}

// MemoryPagesToBytesNum converts the given pages into the number of bytes contained in these pages.
//
// A 64-bit memory may declare up to Memory64LimitPages (2^48) pages, which is
// exactly 2^64 bytes -- one past what a uint64 holds -- so the result saturates
// at math.MaxUint64. Every caller treats a saturated value as "more than can
// ever be allocated", which it is.
func MemoryPagesToBytesNum(pages uint64) (bytesNum uint64) {
	if pages > math.MaxUint64>>MemoryPageSizeInBits {
		return math.MaxUint64
	}
	return pages << MemoryPageSizeInBits
}

// Grow implements the same method as documented on api.Memory.
func (m *MemoryInstance) Grow(delta uint32) (result uint32, ok bool) {
	previous, ok := m.Grow64(uint64(delta))
	return uint32(previous), ok
}

// Grow64 implements the same method as documented on api.Memory.
func (m *MemoryInstance) Grow64(delta uint64) (result uint64, ok bool) {
	if m.Shared {
		m.Mux.Lock()
		defer m.Mux.Unlock()
	}

	currentPages := m.Pages64()
	if delta == 0 {
		return currentPages, true
	}

	// Compared as "delta > Max-currentPages" rather than by adding first: a
	// 64-bit memory's delta spans the whole uint64 range, so currentPages+delta
	// can wrap around to a value that looks in-bounds. The currentPages > Max
	// guard keeps that subtraction from underflowing; a MemoryInstance built by
	// NewMemoryInstance never trips it, but one assembled field by field can.
	if currentPages > m.Max || delta > m.Max-currentPages {
		return 0, false
	}
	newPages := currentPages + delta
	if m.expBuffer != nil {
		buffer := m.expBuffer.Reallocate(MemoryPagesToBytesNum(newPages))
		if buffer == nil {
			// Allocator failed to grow.
			return 0, false
		}
		if m.Shared {
			if unsafe.SliceData(buffer) != unsafe.SliceData(m.Buffer) {
				panic("shared memory cannot move, this is a bug in the memory allocator")
			}
			// We assume grow is called under a guest lock.
			// But the memory length is accessed elsewhere,
			// so use atomic to make the new length visible across threads.
			atomicStoreLengthAndCap(&m.Buffer, uintptr(len(buffer)), uintptr(cap(buffer)))
			m.Cap = memoryBytesNumToPages(uint64(cap(buffer)))
		} else {
			m.Buffer = buffer
			m.Cap = newPages
		}
	} else if newPages > m.Cap { // grow the memory.
		if m.Shared {
			panic("shared memory cannot be grown, this is a bug in wazy")
		}
		newCapPages := newPages
		if m.growReservePages == 0 {
			// Make the default growth policy explicit instead of inheriting the
			// Go runtime's slice-capacity policy. Doubling minimizes repeated
			// full-memory copies; the spare region stays lazily backed and the
			// result is clamped to the WebAssembly maximum below.
			geometricCapPages := m.Cap * 2
			if geometricCapPages > newCapPages {
				newCapPages = geometricCapPages
			}
		} else if m.growReservePages >= m.Max-newPages {
			newCapPages = m.Max
		} else {
			newCapPages += m.growReservePages
		}
		if newCapPages > m.Max {
			newCapPages = m.Max
		}
		newLenBytes := MemoryPagesToBytesNum(newPages)
		newCapBytes := MemoryPagesToBytesNum(newCapPages)
		newBacking := make([]byte, newCapBytes)
		copy(newBacking, m.visibleBuffer())
		m.backing = newBacking
		m.Buffer = newBacking[:newLenBytes]
		m.Cap = newCapPages
		m.nativeGrowCap = MemoryPagesToBytesNum(m.Cap)
		m.raiseCapHighWater(newCapPages)
	} else { // We already have the capacity we need.
		if m.Shared {
			// We assume grow is called under a guest lock.
			// But the memory length is accessed elsewhere,
			// so use atomic to make the new length visible across threads.
			atomicStoreLength(&m.Buffer, uintptr(MemoryPagesToBytesNum(newPages)))
		} else {
			m.Buffer = m.allocatedBuffer()[:MemoryPagesToBytesNum(newPages)]
		}
	}
	if m.Shared {
		atomic.StoreUint64(&m.sizeBytes, MemoryPagesToBytesNum(newPages))
	} else {
		m.sizeBytes = MemoryPagesToBytesNum(newPages)
	}
	m.ownerModuleEngine.MemoryGrown(m.index)
	m.importsGrown()
	return currentPages, true
}

// A memoryImport is a module that imports the memory as its index-th. It is weak: the module's code can
// still run after it closes, through a reference another module holds, so the module is told of every grow
// for as long as it is reachable, and forgotten once it is collected.
type memoryImport struct {
	module weak.Pointer[ModuleInstance]
	index  Index
}

// importsGrown tells the modules that import this memory that it grew, and forgets those collected. A shared
// memory's Grow already holds Mux.
func (m *MemoryInstance) importsGrown() {
	if !m.Shared {
		m.Mux.Lock()
		defer m.Mux.Unlock()
	}
	if len(m.importedBy) == 0 {
		return
	}
	m.importedBy = slices.DeleteFunc(m.importedBy, func(imp memoryImport) bool {
		im := imp.module.Value()
		if im != nil {
			im.Engine.MemoryGrown(imp.index)
		}
		return im == nil
	})
	if len(m.importedBy) == 0 {
		m.nativeGrowCap = uint64(len(m.backing))
	} else {
		m.nativeGrowCap = 0
	}
}

// addImportLocked records that module imports this memory as its index-th, forgetting those collected once
// the record is full. The caller holds Mux.
func (m *MemoryInstance) addImportLocked(module *ModuleInstance, index Index) {
	if len(m.importedBy) == cap(m.importedBy) {
		m.importedBy = slices.DeleteFunc(m.importedBy, func(imp memoryImport) bool { return imp.module.Value() == nil })
	}
	m.importedBy = append(m.importedBy, memoryImport{module: weak.Make(module), index: index})
	m.nativeGrowCap = 0
}

// raiseCapHighWater records that an instance of this memory needed capPages of
// backing, so the next instantiation of the same module starts there instead of
// reallocating to reach it. Monotonic: one compiled module may be instantiated
// concurrently and the useful value is the largest any instance has needed, so
// a losing compare-and-swap retries rather than clobbering a higher mark.
//
// A page count past uint32 is 256 TiB of backing and cannot be reached; it is
// dropped rather than truncated, which would record a mark far too small.
func (m *MemoryInstance) raiseCapHighWater(capPages uint64) {
	if m.capHighWater == nil || capPages > math.MaxUint32 {
		return
	}
	want := uint32(capPages)
	for {
		cur := atomic.LoadUint32(m.capHighWater)
		if cur >= want || atomic.CompareAndSwapUint32(m.capHighWater, cur, want) {
			return
		}
	}
}

// Pages implements the same method as documented on api.Memory.
func (m *MemoryInstance) Pages() (result uint32) {
	return uint32(memoryBytesNumToPages(m.byteSize()))
}

// Pages64 returns the page count without the uint32 truncation Pages inherits
// from api.Memory. Use it for a memory that may exceed 65536 pages.
func (m *MemoryInstance) Pages64() (result uint64) {
	return memoryBytesNumToPages(m.byteSize())
}

// PagesToUnitOfBytes converts the pages to a human-readable form similar to what's specified. e.g. 1 -> "64Ki"
//
// See https://www.w3.org/TR/2019/REC-wasm-core-1-20191205/#memory-instances%E2%91%A0
func PagesToUnitOfBytes(pages uint64) string {
	k := pages * 64
	if k < 1024 {
		return fmt.Sprintf("%d Ki", k)
	}
	m := k / 1024
	if m < 1024 {
		return fmt.Sprintf("%d Mi", m)
	}
	g := m / 1024
	if g < 1024 {
		return fmt.Sprintf("%d Gi", g)
	}
	return fmt.Sprintf("%d Ti", g/1024)
}

// Below are raw functions used to implement the api.Memory API:

// sliceHeader mirrors the memory layout of a Go slice ([]byte). It is used to
// atomically overwrite the length and capacity words of a live slice in place,
// which unsafe.Slice cannot express (it only builds a fresh slice value). Len
// and Cap are declared as uintptr (the same width as the slice header's int
// fields) so their addresses can be handed directly to sync/atomic. The Data
// field is unsafe.Pointer, not uintptr, so the garbage collector keeps
// tracking the backing array while the length/cap words are updated.
type sliceHeader struct {
	Data unsafe.Pointer
	Len  uintptr
	Cap  uintptr
}

// Uses atomic write to update the length of a slice.
func atomicStoreLengthAndCap(slice *[]byte, length uintptr, cap uintptr) {
	slicePtr := (*sliceHeader)(unsafe.Pointer(slice))
	atomic.StoreUintptr(&slicePtr.Cap, cap)
	atomic.StoreUintptr(&slicePtr.Len, length)
}

// Uses atomic write to update the length of a slice.
func atomicStoreLength(slice *[]byte, length uintptr) {
	slicePtr := (*sliceHeader)(unsafe.Pointer(slice))
	atomic.StoreUintptr(&slicePtr.Len, length)
}

// memoryBytesNumToPages converts the given number of bytes into the number of pages.
func memoryBytesNumToPages(bytesNum uint64) (pages uint64) {
	return bytesNum >> MemoryPageSizeInBits
}

// memoryInstanceSizeBytesIsAligned fails the build if sizeBytes stops being the
// first field of MemoryInstance. sync/atomic only guarantees 64-bit alignment
// for the first word of an allocated struct, and a misaligned 64-bit atomic
// panics at runtime where an int is 32 bits wide -- silently, on platforms this
// repository does not test.
const memoryInstanceSizeBytesIsAligned = unsafe.Offsetof(MemoryInstance{}.sizeBytes)

var _ [0]struct{} = [memoryInstanceSizeBytesIsAligned]struct{}{}

// MemoryInstanceNativeGrowOffsets returns the byte offsets of the native grow
// capacity and logical size for the native compiler's memory.grow fast path.
func MemoryInstanceNativeGrowOffsets() (capacity, size uint32) {
	return uint32(unsafe.Offsetof(MemoryInstance{}.nativeGrowCap)),
		uint32(unsafe.Offsetof(MemoryInstance{}.sizeBytes))
}

// rangeOutOfBounds reports whether the size units at offset fall outside a
// region of limit units, without the intermediate addition overflowing -- which
// an i64-indexed memory's or table's offset can make it do.
func rangeOutOfBounds(offset, size, limit uint64) bool {
	end, carry := bits.Add64(offset, size, 0)
	return carry != 0 || end > limit
}

// indexType returns the value type this memory's addresses, sizes and lengths
// are given in: ValueTypeI64 for a 64-bit memory, ValueTypeI32 otherwise.
func (m *MemoryInstance) indexType() ValueType {
	if m.IsMemory64 {
		return ValueTypeI64
	}
	return ValueTypeI32
}

// hasSize returns true if Len is sufficient for byteCount at the given offset.
//
// The offset is a uint32 -- api.Memory's own width -- so the sum cannot
// overflow and needs no carry test. hasSize64 is the equivalent for the 64-bit
// offsets a memory declared with an i64 index type accepts, and pays for one.
//
// Note: This is always fine, because memory can grow, but never shrink.
func (m *MemoryInstance) hasSize(offset uint32, byteCount uint64) bool {
	return uint64(offset)+byteCount <= m.byteSize() // uint64 prevents overflow on add
}

// hasSize64 is hasSize for a 64-bit offset, where offset+byteCount can carry
// out of a uint64 and wrap into a range that looks in bounds.
func (m *MemoryInstance) hasSize64(offset, byteCount uint64) bool {
	end, carry := bits.Add64(offset, byteCount, 0)
	return carry == 0 && end <= m.byteSize()
}

func (m *MemoryInstance) byteSize() uint64 {
	var size uint64
	if m.Shared {
		size = atomic.LoadUint64(&m.sizeBytes)
	} else {
		size = m.sizeBytes
	}
	// The storage is gone once released -- pooled, or freed by a custom
	// allocator -- so report an empty memory. That makes every bounds check
	// above fail and every api.Memory accessor return ok == false, instead of
	// reading a recycled array (or, for an allocator, freed pages), and keeps
	// Size and Pages consistent with those failures. See released; note that
	// the guest never arrives here, since both engines index mem.Buffer
	// directly, so this load is on the api.Memory path only.
	//
	// Checked AFTER the size load, not before it: both are independent loads,
	// and letting them issue together rather than serializing behind this
	// branch is worth ~0.5ns of the ~1ns this check costs (Read 4.60 -> 4.09
	// ns, ReadUint32Le 4.57 -> 4.18, min of 8 on a pinned core).
	if m.released.Load() {
		return 0
	}
	if size != 0 || len(m.Buffer) == 0 {
		return size
	}
	// Preserve support for internal/tests constructing MemoryInstance literals.
	return uint64(len(m.Buffer))
}

// visibleBuffer is empty once the memory is released, because byteSize is --
// slicing to zero rather than branching here keeps the released check in one
// place.
func (m *MemoryInstance) visibleBuffer() []byte {
	return m.allocatedBuffer()[:m.byteSize()]
}

func (m *MemoryInstance) allocatedBuffer() []byte {
	if m.backing != nil {
		return m.backing
	}
	return m.Buffer[:cap(m.Buffer)]
}

// readUint32Le implements ReadUint32Le without using a context. This is extracted as both ints and floats are stored in
// memory as uint32le.
func (m *MemoryInstance) readUint32Le(offset uint32) (uint32, bool) {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+4 > uint64(len(buf)) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(buf[off : off+4]), true
}

// readUint64Le implements ReadUint64Le without using a context. This is extracted as both ints and floats are stored in
// memory as uint64le.
func (m *MemoryInstance) readUint64Le(offset uint32) (uint64, bool) {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+8 > uint64(len(buf)) {
		return 0, false
	}
	return binary.LittleEndian.Uint64(buf[off : off+8]), true
}

// writeUint32Le implements WriteUint32Le without using a context. This is extracted as both ints and floats are stored
// in memory as uint32le.
func (m *MemoryInstance) writeUint32Le(offset uint32, v uint32) bool {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+4 > uint64(len(buf)) {
		return false
	}
	binary.LittleEndian.PutUint32(buf[off:off+4], v)
	return true
}

// writeUint64Le implements WriteUint64Le without using a context. This is extracted as both ints and floats are stored
// in memory as uint64le.
func (m *MemoryInstance) writeUint64Le(offset uint32, v uint64) bool {
	buf := m.visibleBuffer()
	off := uint64(offset)
	if off+8 > uint64(len(buf)) {
		return false
	}
	binary.LittleEndian.PutUint64(buf[off:off+8], v)
	return true
}

// Wait32 suspends the caller until the offset is notified by a different agent.
func (m *MemoryInstance) Wait32(offset uint64, exp uint32, timeout int64, reader func(mem *MemoryInstance, offset uint64) uint32) uint64 {
	w := m.getWaiters(offset)
	w.mux.Lock()

	cur := reader(m, offset)
	if cur != exp {
		w.mux.Unlock()
		return 1
	}

	return m.wait(w, timeout)
}

// Wait64 suspends the caller until the offset is notified by a different agent.
func (m *MemoryInstance) Wait64(offset uint64, exp uint64, timeout int64, reader func(mem *MemoryInstance, offset uint64) uint64) uint64 {
	w := m.getWaiters(offset)
	w.mux.Lock()

	cur := reader(m, offset)
	if cur != exp {
		w.mux.Unlock()
		return 1
	}

	return m.wait(w, timeout)
}

func (m *MemoryInstance) wait(w *waiters, timeout int64) uint64 {
	if w.l == nil {
		w.l = list.New()
	}

	// The specification requires a trap if the number of existing waiters + 1 == 2^32, so we add a check here.
	// In practice, it is unlikely the application would ever accumulate such a large number of waiters as it
	// indicates several GB of RAM used just for the list of waiters.
	// https://github.com/WebAssembly/threads/blob/main/proposals/threads/Overview.md#wait
	if uint64(w.l.Len()+1) == 1<<32 {
		w.mux.Unlock()
		panic(wasmruntime.ErrRuntimeTooManyWaiters)
	}

	ready := make(chan struct{})
	elem := w.l.PushBack(ready)
	w.mux.Unlock()

	if timeout < 0 {
		<-ready
		return 0
	} else {
		select {
		case <-ready:
			return 0
		case <-time.After(time.Duration(timeout)):
			// While we could see if the channel completed by now and ignore the timeout, similar to x/sync/semaphore,
			// the Wasm spec doesn't specify this behavior, so we keep things simple by prioritizing the timeout.
			w.mux.Lock()
			w.l.Remove(elem)
			w.mux.Unlock()
			return 2
		}
	}
}

func (m *MemoryInstance) getWaiters(offset uint64) *waiters {
	wAny, ok := m.waiters.Load(offset)
	if !ok {
		// The first time an address is waited on, simultaneous waits will cause extra allocations.
		// Further operations will be loaded above, which is also the general pattern of usage with
		// mutexes.
		wAny, _ = m.waiters.LoadOrStore(offset, &waiters{})
	}

	return wAny.(*waiters)
}

// Notify wakes up at most count waiters at the given offset.
func (m *MemoryInstance) Notify(offset uint64, count uint32) uint32 {
	wAny, ok := m.waiters.Load(offset)
	if !ok {
		return 0
	}
	w := wAny.(*waiters)

	w.mux.Lock()
	defer w.mux.Unlock()
	if w.l == nil {
		return 0
	}

	res := uint32(0)
	for num := w.l.Len(); num > 0 && res < count; num = w.l.Len() {
		w := w.l.Remove(w.l.Front()).(chan struct{})
		close(w)
		res++
	}

	return res
}
