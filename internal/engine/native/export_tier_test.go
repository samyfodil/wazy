package native

import (
	"sync/atomic"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/wasm"
)

// SetTierUpForTest is TierUpEagerlyForTesting, and reports false where this architecture cannot tier.
func SetTierUpForTest(budget int64) (restore func(), ok bool) {
	if !tieringSupported {
		return nil, false
	}
	return TierUpEagerlyForTesting(budget), true
}

// TierDirectCallsForTest returns how many calls between optimized functions go straight to the callee's
// optimized code: see mapTierCode.
func TierDirectCallsForTest() int64 { return tierDirect.Load() }

// TierUpThenOSRForTest has the optimizer recompile local function index of mod and make an OSR entry for
// its loop-th loop, counted from one, in one batch, and reports whether the function's optimized code was
// in place by the time the OSR entry was.
func TierUpThenOSRForTest(mod api.Module, index wasm.Index, loop uint32) (entryFirst, osrMade bool) {
	cm := mod.(*wasm.ModuleInstance).Engine.(*moduleEngine).parent
	tierOSRHook = func(c *compiledModule, i wasm.Index) {
		if c == cm && i == index {
			osrMade, entryFirst = true, atomic.LoadUintptr(&c.tier.slots[i].entry) != 0
		}
	}
	defer func() { tierOSRHook = nil }()
	cm.tierUpJobs([]tierJob{{cm: cm, index: index}, {cm: cm, index: index, loop: loop}})
	return entryFirst, osrMade
}

// TierEntryForTest reports whether local function index of mod has optimized code installed.
func TierEntryForTest(mod api.Module, index wasm.Index) bool {
	cm := mod.(*wasm.ModuleInstance).Engine.(*moduleEngine).parent
	return atomic.LoadUintptr(&cm.tier.slots[index].entry) != 0
}

// SetTierEagerBytesForTest sets tierEagerBytes, and returns what undoes it.
func SetTierEagerBytesForTest(n int) (restore func()) {
	old := tierEagerBytes
	tierEagerBytes = n
	return func() { tierEagerBytes = old }
}
