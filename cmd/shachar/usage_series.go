package main

import (
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
	// Aliased: package main declares func usage, and this file names the
	// pooled series' account constant.
	usagepkg "github.com/tehomio/lotan/internal/usage"
)

// The member states of the snapshot reader, beside stateFresh:
//   - stale: the member's reading is source-stale, older than the fresh bound
//     or carried after a failed read; it counts as a lower bound (a window
//     whose reset passed reads 0%).
//   - absent: the member has no usable reading (unavailable, or no window).
const (
	stateStale  accountState = telemetry.UsageStateStale
	stateAbsent accountState = telemetry.UsageStateAbsent
)

// accountStates is one AccountState per view, in order, labelled with the
// verified member label and carrying the provider the member pools under. A
// member labelled with the reserved pooled-series name is left out of the
// per-account export only (sessiontrace drops labels that are not safe
// tokens).
func accountStates(views []accountView) []sessiontrace.AccountState {
	out := make([]sessiontrace.AccountState, 0, len(views))
	for _, v := range views {
		if v.key == usagepkg.PoolAccount {
			continue
		}
		out = append(out, sessiontrace.AccountState{Account: v.key, State: string(v.state), Provider: v.provider})
	}
	return out
}

// seriesFromViews is the usage-ratio series for one provider's views: one
// series per present window of every fresh or stale member (labelled with
// its verified member label and carrying its state; a stale view's sample is
// already its CarriedAt copy; a member labelled with the reserved pooled
// name has none of its own), none for an absent member, plus, when hasPool, one per
// present window of the view whose key is poolKey (the account whose reading
// sets the level) under usagepkg.PoolAccount with no state attribute. Every
// series carries its view's provider, the pool series poolKey's. With no
// reading at all hasPool is false and the pool series ends.
func seriesFromViews(views []accountView, poolKey string, hasPool bool) []sessiontrace.UsageSeries {
	var out []sessiontrace.UsageSeries
	for _, v := range views {
		if (v.state == stateFresh || v.state == stateStale) && v.key != usagepkg.PoolAccount {
			out = appendWindowSeries(out, v.key, string(v.state), v.provider, v.sample)
		}
	}
	if !hasPool {
		return out
	}
	for _, v := range views {
		if v.key == poolKey && (v.state == stateFresh || v.state == stateStale) {
			out = appendWindowSeries(out, usagepkg.PoolAccount, "", v.provider, v.sample)
			break
		}
	}
	return out
}

func appendWindowSeries(out []sessiontrace.UsageSeries, account, state, provider string, s usagepkg.Sample) []sessiontrace.UsageSeries {
	if s.FiveHour.Present {
		out = append(out, sessiontrace.UsageSeries{Account: account, Window: "five_hour", Ratio: s.FiveHour.Utilization / 100,
			State: state, Provider: provider})
	}
	if s.SevenDay.Present {
		out = append(out, sessiontrace.UsageSeries{Account: account, Window: "seven_day", Ratio: s.SevenDay.Utilization / 100,
			State: state, Provider: provider})
	}
	return out
}
