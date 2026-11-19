package native

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/wasm"
)

// tieringEnabled compiles every function the one-pass compiler takes with it, and has the optimizing
// compiler recompile each one that turns out to be hot, in the background: WAZY_TIER=1, for now.
var tieringEnabled = os.Getenv("WAZY_TIER") != "" && tieringSupported

// tierBudget is how much work, in calls and loop iterations, a function's one-pass code does before
// it asks for the optimizer: WAZY_TIER_BUDGET overrides it.
var tierBudget = func() int64 {
	if b, err := strconv.ParseInt(os.Getenv("WAZY_TIER_BUDGET"), 10, 64); err == nil && b > 0 {
		return b
	}
	return 1000
}()

// tierFailures counts the functions the optimizer failed to recompile, which keep their one-pass code,
// tierDone those it did, and tierLoaded those whose optimized code came from the file cache.
var tierFailures, tierDone, tierLoaded atomic.Int64

// TierStats returns how many functions the optimizer recompiled for tiering so far, how many came
// optimized from the file cache, and how many the optimizer failed.
func TierStats() (done, loaded, failed int64) {
	return tierDone.Load(), tierLoaded.Load(), tierFailures.Load()
}

type (
	// tierSlot is a local function's entry in its compiled module's tier table, which the function's
	// one-pass code reads: entry is where its optimized code starts once there is one, and budget what
	// is left of the work it does before it asks for it. See nativeapi.ModuleContextOffsetData.TierTable.
	tierSlot struct {
		entry  uintptr
		budget int64
	}

	// tierState is a compiled module's tiering: its tier table, and the code the optimizer has made
	// for it.
	tierState struct {
		slots []tierSlot
		mu    sync.Mutex
		// requested marks the functions already asked for.
		requested []bool
		// funcs is the optimized code, by address.
		funcs []*tierFunc
		// closed is set once the module is deleted, after which no code is added.
		closed bool
		// code is all the optimized code installed, for the file cache.
		code []tierCode
	}

	// tierFunc is the optimized code of one local function.
	tierFunc struct {
		start, end uintptr
		index      wasm.Index
		cm         *compiledModule
		// sourceOffsets and wasmOffsets map the code to the wasm binary, as compiledModule.sourceMap
		// does, by absolute address.
		sourceOffsets []uintptr
		wasmOffsets   []uint64
	}

	tierJob struct {
		cm    *compiledModule
		index wasm.Index
	}
)

// tierSlots returns cm's tier table, made on first use. Every compiled module has one, as code
// compiled with tiering may come from the file cache into a process without it; budget then never
// runs out.
func (cm *compiledModule) tierSlots() []tierSlot {
	cm.tierOnce.Do(func() {
		n := len(cm.module.CodeSection)
		t := &tierState{slots: make([]tierSlot, max(n, 1)), requested: make([]bool, n)}
		budget := int64(math.MaxInt64)
		if tieringEnabled {
			budget = tierBudget
		}
		for i := range t.slots {
			t.slots[i].budget = budget
		}
		cm.tier = t
		if tieringEnabled {
			if codes := cm.parent.loadTierCode(cm.module); cm.installTierCode(codes) {
				tierLoaded.Add(int64(len(codes)))
			}
		}
	})
	return cm.tier.slots
}

// tierUp serves a request compiled code left in the execution context: see onePass.tierCount.
func (c *callEngine) tierUp() {
	index := wasm.Index(c.execCtx.tierUpRequest - 1)
	c.execCtx.tierUpRequest = 0
	me := moduleInstanceFromOpaquePtr(c.execCtx.tierUpModuleContextPtr).Engine.(*moduleEngine)
	me.parent.requestTierUp(index)
}

// requestTierUp queues local function index for the optimizer, once.
func (cm *compiledModule) requestTierUp(index wasm.Index) {
	t := cm.tier
	t.slots[index].budget = math.MaxInt64
	t.mu.Lock()
	skip := t.requested[index] || t.closed || cm.module.CodeSection[index].Body == nil
	t.requested[index] = true
	t.mu.Unlock()
	if tierVerbose {
		fmt.Fprintf(os.Stderr, "tier: function %d asks, skip %t\n", index, skip)
	}
	if !skip {
		cm.parent.enqueueTierUp(tierJob{cm, index})
	}
}

// tierSync has the optimizer recompile a function as soon as it asks, before it goes on, so that tests
// see every hot function move to its optimized code: WAZY_TIER_SYNC=1.
var tierSync = os.Getenv("WAZY_TIER_SYNC") != ""

// enqueueTierUp adds j to the optimizer's queue, and starts its worker if it is not running.
func (e *engine) enqueueTierUp(j tierJob) {
	if tierSync {
		j.cm.tierUpFunctions([]wasm.Index{j.index})
		return
	}
	e.tierMu.Lock()
	e.tierPending = append(e.tierPending, j)
	start := !e.tierRunning
	e.tierRunning = true
	e.tierMu.Unlock()
	if start {
		go e.tierWorker()
	}
}

// tierWorker recompiles what is queued, a module's functions at a time, until the queue is empty.
func (e *engine) tierWorker() {
	for {
		e.tierMu.Lock()
		jobs := e.tierPending
		e.tierPending = nil
		if len(jobs) == 0 {
			e.tierRunning = false
			e.tierMu.Unlock()
			return
		}
		e.tierMu.Unlock()
		for len(jobs) > 0 {
			cm := jobs[0].cm
			var indexes []wasm.Index
			rest := jobs[:0]
			for _, j := range jobs {
				if j.cm == cm {
					indexes = append(indexes, j.index)
				} else {
					rest = append(rest, j)
				}
			}
			jobs = rest
			cm.tierUpFunctions(indexes)
		}
	}
}

// tierCode is a function's optimized code as the optimizer left it, its calls not yet pointing anywhere,
// which is also how the file cache keeps it.
type tierCode struct {
	index    wasm.Index
	body     []byte
	rels     []backend.RelocationInfo
	srcInfos []backend.SourceOffsetInfo
}

// tierUpFunctions compiles local functions indexes with the optimizer and moves them to that code, then
// has the file cache keep it. A function the optimizer fails keeps its one-pass code.
func (cm *compiledModule) tierUpFunctions(indexes []wasm.Index) {
	module := cm.module
	u := acquireCompileUnit()
	defer releaseCompileUnit(u)
	var codes []tierCode
	for _, i := range indexes {
		ctx := functionContext(context.Background(), module, int(i), wasm.Index(i)+module.ImportFunctionCount)
		fe := u.frontend(module, &cm.offsets, len(cm.listeners) > 0, module.DWARFLines != nil)
		body, rels, srcInfos, ok := cm.compileForTier(ctx, i, u, fe)
		if !ok {
			tierFailures.Add(1)
			continue
		}
		codes = append(codes, tierCode{i, body, rels, srcInfos})
	}
	if cm.installTierCode(codes) {
		tierDone.Add(int64(len(codes)))
		cm.parent.saveTierCode(cm)
	}
}

// installTierCode puts codes in a code segment of their own, points their calls at their targets and
// their tier slots at them, and reports whether it did: not once the module is deleted.
func (cm *compiledModule) installTierCode(codes []tierCode) bool {
	if len(codes) == 0 {
		return false
	}
	module := cm.module
	ats := make([]int, len(codes))
	size, rels := 0, 0
	for k, c := range codes {
		size = (size + 15) &^ 15
		ats[k] = size
		size += len(c.body)
		rels += len(c.rels)
	}
	size = (size + 15) &^ 15
	veneers := size
	size += rels * tierVeneerSize

	segment, err := platform.MmapCodeSegment(size)
	if err != nil {
		tierFailures.Add(int64(len(codes)))
		return false
	}
	base := uintptr(unsafe.Pointer(&segment[0]))
	importedFns := int(module.ImportFunctionCount)
	for k, c := range codes {
		copy(segment[ats[k]:], c.body)
		for _, r := range c.rels {
			at := ats[k] + int(r.Offset)
			target := cm.tierCallTarget(int(r.FuncRef) - importedFns)
			if !tierPatchCall(segment[at:], base+uintptr(at), target, r.IsTailCall) {
				tierVeneer(segment[veneers:], target)
				if !tierPatchCall(segment[at:], base+uintptr(at), base+uintptr(veneers), r.IsTailCall) {
					panic("BUG: a tier segment's veneer is out of its calls' reach")
				}
				veneers += tierVeneerSize
			}
		}
	}
	if err = platform.MprotectCodeSegment(segment); err != nil {
		panic(err)
	}

	tfs := make([]*tierFunc, len(codes))
	for k, c := range codes {
		start := base + uintptr(ats[k])
		tf := &tierFunc{start: start, end: start + uintptr(len(c.body)), index: c.index, cm: cm}
		if module.DWARFLines != nil {
			tf.sourceOffsets = append(tf.sourceOffsets, start)
			tf.wasmOffsets = append(tf.wasmOffsets, module.CodeSection[c.index].BodyOffsetInCodeSection)
			for _, info := range c.srcInfos {
				tf.sourceOffsets = append(tf.sourceOffsets, start+uintptr(info.ExecutableOffset))
				tf.wasmOffsets = append(tf.wasmOffsets, uint64(info.SourceOffset))
			}
		}
		tfs[k] = tf
	}

	e, t := cm.parent, cm.tier
	e.mux.Lock()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		e.mux.Unlock()
		if err := platform.MunmapCodeSegment(segment); err != nil {
			panic(err)
		}
		return false
	}
	cm.executables.tierSegments = append(cm.executables.tierSegments, segment)
	for _, tf := range tfs {
		t.funcs = insertTierFunc(t.funcs, tf)
		e.tierFuncs = insertTierFunc(e.tierFuncs, tf)
	}
	for _, c := range codes {
		t.requested[c.index] = true
	}
	t.code = append(t.code, codes...)
	t.mu.Unlock()
	e.mux.Unlock()
	for _, tf := range tfs {
		atomic.StoreUintptr(&t.slots[tf.index].entry, tf.start)
	}
	return true
}

// compileForTier compiles local function index with the optimizer, and reports false if that fails or
// the function needs what code outside the module's executable cannot have.
func (cm *compiledModule) compileForTier(ctx context.Context, index wasm.Index, u *compileUnit, fe *frontend.Compiler) (
	body []byte, rels []backend.RelocationInfo, srcInfos []backend.SourceOffsetInfo, ok bool,
) {
	defer func() {
		if r := recover(); r != nil {
			if tierVerbose {
				fmt.Fprintf(os.Stderr, "tier: function %d: %v\n", index, r)
			}
			ok = false
		}
	}()
	body, rels, eh, _, err := cm.parent.compileLocalWasmFunction(ctx, cm.module, index, fe, u.builder, u.be, false, &cm.offsets, false)
	if err != nil || len(eh) > 0 {
		if tierVerbose {
			fmt.Fprintf(os.Stderr, "tier: function %d: %v, %d exception entries\n", index, err, len(eh))
		}
		return nil, nil, nil, false
	}
	if tierVerbose {
		fmt.Fprintf(os.Stderr, "tier: function %d: %d bytes\n", index, len(body))
	}
	return body, slices.Clone(rels), slices.Clone(u.be.SourceOffsetInfo()), true
}

// tierVerbose reports what the optimizer recompiles: WAZY_TIER=v.
var tierVerbose = os.Getenv("WAZY_TIER") == "v"

// tierCallTarget returns where a call from optimized code to local function index goes: its optimized
// code if it has some by now, or else its code in the executable, which moves to its optimized code
// once there is some.
func (cm *compiledModule) tierCallTarget(index int) uintptr {
	if e := atomic.LoadUintptr(&cm.tier.slots[index].entry); e != 0 {
		return e
	}
	return uintptr(unsafe.Pointer(&cm.executable[cm.functionOffsets[index]]))
}

func insertTierFunc(fs []*tierFunc, f *tierFunc) []*tierFunc {
	i := sort.Search(len(fs), func(i int) bool { return fs[i].start > f.start })
	return slices.Insert(fs, i, f)
}

// findTierFunc returns the function of fs whose code holds addr, or nil.
func findTierFunc(fs []*tierFunc, addr uintptr) *tierFunc {
	i := sort.Search(len(fs), func(i int) bool { return fs[i].start > addr }) - 1
	if i < 0 || addr >= fs[i].end {
		return nil
	}
	return fs[i]
}

// tierFuncOf returns cm's optimized function whose code holds addr, or nil.
func (cm *compiledModule) tierFuncOf(addr uintptr) *tierFunc {
	t := cm.tier
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return findTierFunc(t.funcs, addr)
}

// closeTier stops cm taking more optimized code, and forgets the code it has by address. The engine's
// mux is held.
func (e *engine) closeTier(cm *compiledModule) {
	t := cm.tier
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	e.tierFuncs = slices.DeleteFunc(e.tierFuncs, func(f *tierFunc) bool { return f.cm == cm })
}
