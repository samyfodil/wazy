package native

import (
	"slices"
	"sync"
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

// SetTierBudgetForTest has every function the one-pass compiler takes ask for the optimizer after budget's
// work, which the optimizer's worker then does as usual, and returns what undoes it, and false where this
// architecture cannot tier.
func SetTierBudgetForTest(budget int64) (restore func(), ok bool) {
	if !tieringSupported {
		return nil, false
	}
	b := tierBudget
	tierBudget = budget
	return func() { tierBudget = b }, true
}

// BusyTierWorkerForTest has mod's engine act as though its optimizer's worker were running, until release,
// which drops what was queued meanwhile.
func BusyTierWorkerForTest(mod api.Module) (release func()) {
	e := mod.(*wasm.ModuleInstance).Engine.(*moduleEngine).parent.parent
	e.tierMu.Lock()
	e.tierRunning = true
	e.tierMu.Unlock()
	return func() {
		e.tierMu.Lock()
		e.tierRunning, e.tierPending = false, nil
		e.tierMu.Unlock()
	}
}

// TierExitsForTest records, until restore, whether each budget exit yielded.
func TierExitsForTest() (exits func() []bool, restore func()) {
	var mu sync.Mutex
	var got []bool
	tierExitHook = func(yielded bool) {
		mu.Lock()
		got = append(got, yielded)
		mu.Unlock()
	}
	return func() []bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(got)
		}, func() {
			tierExitHook = nil
		}
}
