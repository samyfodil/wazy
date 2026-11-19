package native

// SetTieringForTest turns tiering on with the optimizer working synchronously and the given budget, and
// returns what restores the previous settings, or false where this architecture cannot tier.
func SetTieringForTest(budget int64) (restore func(), ok bool) {
	if !tieringSupported {
		return nil, false
	}
	enabled, sync, b := tieringEnabled, tierSync, tierBudget
	tieringEnabled, tierSync, tierBudget = true, true, budget
	return func() { tieringEnabled, tierSync, tierBudget = enabled, sync, b }, true
}
