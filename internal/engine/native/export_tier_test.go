package native

// SetTierUpForTest is TierUpEagerlyForTesting, and reports false where this architecture cannot tier.
func SetTierUpForTest(budget int64) (restore func(), ok bool) {
	if !tieringSupported {
		return nil, false
	}
	return TierUpEagerlyForTesting(budget), true
}
