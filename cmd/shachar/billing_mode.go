package main

import "github.com/tehomio/lotan/internal/config"

// billingMode names the fleet's billing mode for operator output: the API mode
// when u selects it and the subscription mode otherwise, so a hand-built zero
// Usage reads as subscription.
func billingMode(u config.Usage) string {
	if u.APIMode() {
		return config.UsageModeAPI
	}
	return config.UsageModeSubscription
}

// billingLine is the one-line billing statement status and verify print.
func billingLine(u config.Usage) string {
	return "billing: " + billingMode(u)
}
