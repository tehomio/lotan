package telemetry

// Values of AttrUsageState on tevel.subscription.usage_ratio and tevel.subscription.account_state.
const (
	// UsageStateFresh marks an account whose reading is no older than [usage] stale_after_seconds.
	UsageStateFresh = "fresh"
	// UsageStateStale marks an account whose reading is older than stale_after_seconds; it is used as a lower bound.
	UsageStateStale = "stale"
	// UsageStateAbsent marks an account with no reading; it has no usage_ratio series.
	UsageStateAbsent = "absent"
)
