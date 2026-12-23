package native

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TieringSupported is whether the compiler can tier on this architecture: see wazy.RuntimeConfig.WithTiering.
func TieringSupported() bool { return tieringSupported }

// tiers is whether module's functions are compiled with the one-pass compiler where it takes them, and
// recompiled by the optimizing compiler, in the background, once they turn out to be hot.
func tiers(module *wasm.Module) bool { return module.Tiering && tieringSupported }

// tierBudget is how much work, in calls and loop iterations, a function's one-pass code does before
// it asks for the optimizer.
var tierBudget int64 = 1000

// tierFailures counts the functions the optimizer failed to recompile, which keep their one-pass code,
// tierDone those it did, and tierLoaded those whose optimized code came from the file cache. tierDirect
// counts the calls between optimized functions that go straight to the callee's optimized code.
var tierFailures, tierDone, tierLoaded, tierOSR, tierDirect atomic.Int64

// TierStats returns how many functions the optimizer recompiled for tiering so far, how many came
// optimized from the file cache, how many OSR entries it made, and how many compiles it failed.
func TierStats() (done, loaded, osr, failed int64) {
	return tierDone.Load(), tierLoaded.Load(), tierOSR.Load(), tierFailures.Load()
}

type (
	// tierSlot is a local function's entry in its compiled module's tier table, which the function's
	// one-pass code reads: entry is where its optimized code starts once there is one, budget what is
	// left of the work it does before it asks for it, and osr the optimized code it can move to from a
	// loop it is in, or nil. See nativeapi.ModuleContextOffsetData.TierTable.
	tierSlot struct {
		entry  uintptr
		budget int64
		osr    *osrEntry
		_      uintptr
	}

	// osrEntry is optimized code that starts in a loop, the loop-th to start in the function, counted from
	// one, with the function's locals read from execCtx.osrBuffer. One-pass code reads it through
	// tierSlot.osr, which only ever points at a whole one.
	osrEntry struct {
		entry uintptr
		loop  uint64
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
		// osrRequested marks the loops asked for an OSR entry, by function and loop; osrEntries keeps
		// alive the entries tierSlot.osr points at.
		osrRequested map[[2]uint32]bool
		osrEntries   []*osrEntry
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
		// loop is the loop, counted from one, to make an OSR entry for, or zero for the function.
		loop uint32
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
		if tiers(cm.module) {
			budget = tierBudget
		}
		for i := range t.slots {
			t.slots[i].budget = budget
		}
		cm.tier = t
		if tiers(cm.module) {
			if codes := cm.parent.loadTierCode(cm.module); cm.installTierCode(codes) {
				tierLoaded.Add(int64(len(codes)))
			}
			if !tierSync {
				cm.tierUpLoops()
			}
		}
	})
	return cm.tier.slots
}

// tierEagerBytes caps how much wasm code, in function bodies, tierUpLoops has the optimizer recompile
// before it is asked: what the optimizer gets through in a few milliseconds.
var tierEagerBytes = 256 << 10

// tierUpLoops has the optimizer recompile the module's functions with loops at once, the smallest first,
// up to tierEagerBytes of them, rather than once their one-pass code has done tierBudget's work. A
// function with a loop is where a module spends its time, and a call that makes one pass through its
// loops ends before that budget runs out: a fresh instance per request runs one-pass code every time.
func (cm *compiledModule) tierUpLoops() {
	var jobs []tierJob
	size := 0
	for _, index := range cm.loopFuncs {
		size += len(cm.module.CodeSection[index].Body)
		if size > tierEagerBytes {
			break
		}
		jobs = append(jobs, tierJob{cm: cm, index: index})
	}
	if len(jobs) > 0 {
		cm.parent.enqueueTierUps(nil, jobs)
	}
}

// tierEagerChunk is how much wasm code, in function bodies, the worker recompiles from tierEager before
// it installs what it made and looks for hot functions again.
const tierEagerChunk = 4 << 10

// claimEager drops from jobs, the functions with loops tierUpLoops queued, those already asked for, and
// marks the rest asked for, so that what runs hot meanwhile is recompiled once.
func (cm *compiledModule) claimEager(jobs []tierJob) []tierJob {
	t := cm.tier
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	mine := jobs[:0]
	for _, j := range jobs {
		if !t.requested[j.index] && cm.module.CodeSection[j.index].Body != nil {
			t.requested[j.index] = true
			mine = append(mine, j)
		}
	}
	return mine
}

// tierUp serves a request compiled code left in the execution context: see onePass.tierCount. A
// request from a loop's header also gets the loop an OSR entry, and execCtx.osrBuffer room for the
// function's locals, for the move to it.
func (c *callEngine) tierUp() {
	index := wasm.Index(c.execCtx.tierUpRequest - 1)
	loop := uint32(c.execCtx.tierUpLoop)
	c.execCtx.tierUpRequest, c.execCtx.tierUpLoop = 0, 0
	cm := moduleInstanceFromOpaquePtr(c.execCtx.tierUpModuleContextPtr).Engine.(*moduleEngine).parent
	cm.requestTierUp(index)
	if loop == 0 {
		return
	}
	m := cm.module
	locals := len(m.TypeSection[m.FunctionSection[index]].Params) + len(m.CodeSection[index].LocalTypes)
	c.execCtx.osrBuffer = &make([]uint64, max(locals, 1))[0]
	cm.requestOSR(index, loop)
}

// requestTierUp queues local function index for the optimizer, once.
func (cm *compiledModule) requestTierUp(index wasm.Index) {
	t := cm.tier
	atomic.StoreInt64(&t.slots[index].budget, math.MaxInt64)
	t.mu.Lock()
	skip := t.requested[index] || t.closed || cm.module.CodeSection[index].Body == nil
	t.requested[index] = true
	t.mu.Unlock()
	if nativeapi.PrintTiering {
		fmt.Fprintf(os.Stderr, "tier: function %d asks, skip %t\n", index, skip)
	}
	if !skip {
		cm.parent.enqueueTierUp(tierJob{cm: cm, index: index})
	}
}

// tierSync has the optimizer recompile a function as soon as it asks, before it goes on, so that tests
// see every hot function move to its optimized code.
var tierSync = false

// TierUpEagerlyForTesting has every function the one-pass compiler takes ask for the optimizer after
// budget's work, and the optimizer recompile it, and make its loops' OSR entries, before it goes on, so
// that tests see the optimized code take over wherever it can. It returns what undoes it. Only tests,
// which run nothing else alongside, may call it.
func TierUpEagerlyForTesting(budget int64) (restore func()) {
	sync, b := tierSync, tierBudget
	tierSync, tierBudget = true, budget
	return func() { tierSync, tierBudget = sync, b }
}

// requestOSR queues an OSR entry for the loop-th loop, counted from one, of local function index, once.
func (cm *compiledModule) requestOSR(index wasm.Index, loop uint32) {
	t := cm.tier
	key := [2]uint32{uint32(index), loop}
	t.mu.Lock()
	skip := t.osrRequested[key] || t.closed || cm.module.CodeSection[index].Body == nil
	if t.osrRequested == nil {
		t.osrRequested = map[[2]uint32]bool{}
	}
	t.osrRequested[key] = true
	t.mu.Unlock()
	if !skip {
		cm.parent.enqueueTierUp(tierJob{cm: cm, index: index, loop: loop})
	}
}

// enqueueTierUp adds j to the optimizer's queue, and starts its worker if it is not running.
func (e *engine) enqueueTierUp(j tierJob) {
	if tierSync {
		j.cm.tierUpJobs([]tierJob{j})
		return
	}
	e.enqueueTierUps([]tierJob{j}, nil)
}

// enqueueTierUps adds hot to the optimizer's queue and eager to its queue of functions not yet asked for,
// and starts its worker if it is not running.
func (e *engine) enqueueTierUps(hot, eager []tierJob) {
	e.tierMu.Lock()
	if e.tierClosed {
		e.tierMu.Unlock()
		return
	}
	e.tierPending = append(e.tierPending, hot...)
	e.tierEager = append(e.tierEager, eager...)
	start := !e.tierRunning
	if start {
		e.tierRunning = true
		e.tierWG.Add(1)
	}
	e.tierMu.Unlock()
	if start {
		go e.tierWorker()
	}
}

// stopTiering drops what is queued for the optimizer and waits for the worker to finish what it is
// recompiling, so that nothing of the engine runs once it is closed.
func (e *engine) stopTiering() {
	e.tierMu.Lock()
	e.tierClosed = true
	e.tierPending, e.tierEager = nil, nil
	e.tierMu.Unlock()
	e.tierWG.Wait()
}

// tierWorker recompiles what is queued, a module's functions at a time, until the queues are empty: the
// hot functions first, and the functions with loops not yet asked for tierEagerChunk at a time, in
// between.
func (e *engine) tierWorker() {
	defer e.tierWG.Done()
	for {
		e.tierMu.Lock()
		jobs := e.tierPending
		e.tierPending = nil
		if len(jobs) == 0 && len(e.tierEager) > 0 {
			cm, size, n := e.tierEager[0].cm, 0, 0
			for n < len(e.tierEager) && e.tierEager[n].cm == cm && (n == 0 || size < tierEagerChunk) {
				size += len(cm.module.CodeSection[e.tierEager[n].index].Body)
				n++
			}
			chunk := slices.Clone(e.tierEager[:n])
			e.tierEager = e.tierEager[n:]
			e.tierMu.Unlock()
			if mine := cm.claimEager(chunk); len(mine) > 0 {
				cm.tierUpJobs(mine)
			}
			continue
		}
		if len(jobs) == 0 {
			e.tierRunning = false
			e.tierMu.Unlock()
			return
		}
		e.tierMu.Unlock()
		for len(jobs) > 0 {
			cm := jobs[0].cm
			var mine []tierJob
			rest := jobs[:0]
			for _, j := range jobs {
				if j.cm == cm {
					mine = append(mine, j)
				} else {
					rest = append(rest, j)
				}
			}
			jobs = rest
			cm.tierUpJobs(mine)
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
	// perf is the code's perfmap entries, under nativeapi.PerfMapEnabled.
	perf nativeapi.Entries
}

// tierUpJobs compiles jobs' functions with the optimizer and moves them to that code, then has the file
// cache keep it, and makes their loops' OSR entries. A function the optimizer fails keeps its one-pass
// code.
func (cm *compiledModule) tierUpJobs(jobs []tierJob) {
	module := cm.module
	u := acquireCompileUnit()
	defer releaseCompileUnit(u)
	var codes []tierCode
	published := false
	publish := func() {
		if cm.installTierCode(codes) {
			tierDone.Add(int64(len(codes)))
			published = true
		}
		codes = nil
	}
	for _, j := range jobs {
		if j.loop != 0 && len(codes) > 0 {
			// Calls that come in while an OSR entry compiles get the optimized code already made.
			publish()
		}
		ctx := functionContext(context.Background(), module, int(j.index), j.index+module.ImportFunctionCount)
		fe := u.frontend(module, &cm.offsets, len(cm.listeners) > 0, module.DWARFLines != nil)
		c, ok := cm.compileForTier(ctx, j.index, int(j.loop)-1, u, fe)
		if !ok {
			tierFailures.Add(1)
			continue
		}
		if j.loop == 0 {
			codes = append(codes, c)
		} else if cm.installOSR(c, j.loop) {
			tierOSR.Add(1)
		}
	}
	publish()
	if published {
		cm.parent.saveTierCode(cm)
	}
}

// tierOSRHook, when set, is told of each OSR entry as it is installed.
var tierOSRHook func(cm *compiledModule, index wasm.Index)

// installOSR installs c, an OSR entry for the loop-th loop of its function, and has the function's
// one-pass code go there from that loop: its budget runs out, so the loop's header asks again, and finds
// it.
func (cm *compiledModule) installOSR(c tierCode, loop uint32) bool {
	tf, ok := cm.mapTierCode([]tierCode{c}, false)
	if !ok {
		return false
	}
	t := cm.tier
	o := &osrEntry{entry: tf[0].start, loop: uint64(loop)}
	t.mu.Lock()
	t.osrEntries = append(t.osrEntries, o)
	t.mu.Unlock()
	if tierOSRHook != nil {
		tierOSRHook(cm, c.index)
	}
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&t.slots[c.index].osr)), unsafe.Pointer(o))
	atomic.StoreInt64(&t.slots[c.index].budget, 0)
	return true
}

// installTierCode puts codes in a code segment of their own, points their calls at their targets and
// their tier slots at them, and reports whether it did: not once the module is deleted.
func (cm *compiledModule) installTierCode(codes []tierCode) bool {
	tfs, ok := cm.mapTierCode(codes, true)
	if !ok {
		return false
	}
	t := cm.tier
	t.mu.Lock()
	for _, c := range codes {
		t.requested[c.index] = true
	}
	t.code = append(t.code, codes...)
	t.mu.Unlock()
	for _, tf := range tfs {
		atomic.StoreUintptr(&t.slots[tf.index].entry, tf.start)
	}
	return true
}

// mapTierCode puts codes in a code segment of their own, points their calls at their targets, and has
// their code found by address, unless the module is deleted. With entries, codes are their functions'
// entries, so calls between them go straight to each other's new code rather than through the redirect
// of the code they replace; an OSR entry is not where a call to its function goes.
func (cm *compiledModule) mapTierCode(codes []tierCode, entries bool) ([]*tierFunc, bool) {
	if len(codes) == 0 {
		return nil, false
	}
	module := cm.module
	ats := make([]int, len(codes))
	size, rels := 0, 0
	// Bodies sit as in the executable: their JCC-erratum padding counts on it. The code starts on a multiple
	// of 64 (see colorOffset).
	align := functionAlignmentMask()
	for k, c := range codes {
		size = (size + align) &^ align
		ats[k] = size
		size += len(c.body)
		rels += len(c.rels)
	}
	size = (size + 15) &^ 15
	veneers := size
	size += rels * tierVeneerSize

	off := colorOffset(size)
	segment, err := platform.MmapCodeSegment(off + size)
	if err != nil {
		tierFailures.Add(int64(len(codes)))
		return nil, false
	}
	code := segment[off:]
	base := uintptr(unsafe.Pointer(&code[0]))
	importedFns := int(module.ImportFunctionCount)
	var batch map[int]uintptr
	if entries {
		batch = make(map[int]uintptr, len(codes))
		for k, c := range codes {
			batch[int(c.index)] = base + uintptr(ats[k])
		}
	}
	for k, c := range codes {
		copy(code[ats[k]:], c.body)
		if nativeapi.PerfMapEnabled {
			nativeapi.PerfMap.WriteAt(c.perf, base+uintptr(ats[k]))
		}
		for _, r := range c.rels {
			at := ats[k] + int(r.Offset)
			callee := int(r.FuncRef) - importedFns
			target, ok := batch[callee]
			if ok {
				tierDirect.Add(1)
			} else {
				target = cm.tierCallTarget(callee)
			}
			if !tierPatchCall(code[at:], base+uintptr(at), target, r.IsTailCall) {
				tierVeneer(code[veneers:], target)
				if !tierPatchCall(code[at:], base+uintptr(at), base+uintptr(veneers), r.IsTailCall) {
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
		return nil, false
	}
	cm.executables.tierSegments = append(cm.executables.tierSegments, segment)
	for _, tf := range tfs {
		t.funcs = insertTierFunc(t.funcs, tf)
	}
	e.addCodeRange(segment, cm)
	t.mu.Unlock()
	e.mux.Unlock()
	return tfs, true
}

// compileForTier compiles local function index with the optimizer, and reports false if that fails or
// the function needs what code outside the module's executable cannot have.
func (cm *compiledModule) compileForTier(ctx context.Context, index wasm.Index, osrLoop int, u *compileUnit, fe *frontend.Compiler) (
	c tierCode, ok bool,
) {
	if nativeapi.PerfMapEnabled {
		// A module compiling meanwhile flushes the entries it finds: see CompileModule.
		nativeapi.PerfMap.Lock()
		defer nativeapi.PerfMap.Unlock()
	}
	defer func() {
		if r := recover(); r != nil {
			if nativeapi.PrintTiering {
				fmt.Fprintf(os.Stderr, "tier: function %d: %v\n", index, r)
			}
			ok = false
		}
		if !ok && nativeapi.PerfMapEnabled {
			nativeapi.PerfMap.Take()
		}
	}()
	body, rels, eh, _, _, err := cm.parent.compileLocalWasmFunction(ctx, cm.module, index, fe, u.builder, u.be, false, &cm.offsets, false, osrLoop)
	if err != nil || len(eh) > 0 {
		if nativeapi.PrintTiering {
			fmt.Fprintf(os.Stderr, "tier: function %d: %v, %d exception entries\n", index, err, len(eh))
		}
		return tierCode{}, false
	}
	if nativeapi.PrintTiering {
		fmt.Fprintf(os.Stderr, "tier: function %d: %d bytes\n", index, len(body))
	}
	c = tierCode{index: index, body: body, rels: slices.Clone(rels), srcInfos: slices.Clone(u.be.SourceOffsetInfo())}
	if nativeapi.PerfMapEnabled {
		c.perf = nativeapi.PerfMap.Take()
	}
	return c, true
}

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

// closeTier stops cm taking more optimized code.
func (cm *compiledModule) closeTier() {
	t := cm.tier
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
}
