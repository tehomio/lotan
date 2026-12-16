package sessiontrace

import (
	"sort"

	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
)

// UsageSeries is one lotan.subscription.usage_ratio series: the usage ratio
// (utilization/100) of one window of one subscription account. Account is the
// account's auth-store key name, or the pooled series' account name.
// State is the caller's usage state token (for example
// telemetry.UsageStateFresh or telemetry.UsageStateStale); sessiontrace
// transports it without validating the value set. It is exported as attribute
// telemetry.AttrUsageState. An empty State (the pooled pool series) exports no
// state attribute.
// Provider is the auth key the account pools under (the pool series carries
// its provider, so there is one pool series per provider); it is exported as
// telemetry.AttrUsageProvider. An empty Provider exports no provider attribute
// (a caller that has not been updated keeps today's series exactly).
type UsageSeries struct {
	Account, Window, State, Provider string
	Ratio                            float64
}

// AccountState is one lotan.subscription.account_state series: the usage state
// token (for example telemetry.UsageStateAbsent) of one discovered
// subscription account, keyed by its auth-store key name.
// Provider is the auth key the account pools under; it is exported as
// telemetry.AttrUsageProvider, and an empty Provider exports no attribute.
type AccountState struct {
	Account, State, Provider string
}

// SetUsageSeries replaces the whole set of usage-ratio series with a copy of
// series, sorted by account, then window, then provider. An entry whose Account or Window, or
// whose non-empty State or Provider, is not a telemetry.SafeToken is dropped, so an unsafe
// (for example e-mail-like) auth key never becomes a label. An empty State is
// kept; the state value set is not validated here. A series absent from series
// ends: nil or empty clears every series.
func (l *Live) SetUsageSeries(series []UsageSeries) {
	if l == nil {
		return
	}
	kept := make([]UsageSeries, 0, len(series))
	for _, s := range series {
		if _, ok := telemetry.SafeToken(s.Account); !ok {
			continue
		}
		if _, ok := telemetry.SafeToken(s.Window); !ok {
			continue
		}
		if s.State != "" {
			if _, ok := telemetry.SafeToken(s.State); !ok {
				continue
			}
		}
		if s.Provider != "" {
			if _, ok := telemetry.SafeToken(s.Provider); !ok {
				continue
			}
		}
		kept = append(kept, s)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Account != kept[j].Account {
			return kept[i].Account < kept[j].Account
		}
		if kept[i].Window != kept[j].Window {
			return kept[i].Window < kept[j].Window
		}
		return kept[i].Provider < kept[j].Provider
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage = kept
}

// SetAccountStates replaces the whole set of account-state series with a copy
// of states, sorted by account, then provider. An entry whose Account or State is empty or
// not a telemetry.SafeToken, or whose non-empty Provider is not, is dropped. When two entries
// share both Account and Provider the last one wins; the same Account under two providers is
// two series. nil or empty clears every series.
func (l *Live) SetAccountStates(states []AccountState) {
	if l == nil {
		return
	}
	type accountKey struct{ account, provider string }
	last := make(map[accountKey]int, len(states))
	for i, s := range states {
		if _, ok := telemetry.SafeToken(s.Account); !ok {
			continue
		}
		if _, ok := telemetry.SafeToken(s.State); !ok {
			continue
		}
		if s.Provider != "" {
			if _, ok := telemetry.SafeToken(s.Provider); !ok {
				continue
			}
		}
		last[accountKey{s.Account, s.Provider}] = i
	}
	kept := make([]AccountState, 0, len(last))
	for _, i := range last {
		kept = append(kept, states[i])
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Account != kept[j].Account {
			return kept[i].Account < kept[j].Account
		}
		return kept[i].Provider < kept[j].Provider
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accounts = kept
}

// liveObserveUsage observes the usage-ratio and account-state series. The
// caller holds l.mu.
func (l *Live) liveObserveUsage(o metric.Observer, in *liveInstruments) {
	for _, s := range l.usage {
		o.ObserveFloat64(in.usage, s.Ratio, liveAttrs(
			liveTok(telemetry.AttrUsageAccount, s.Account),
			liveTok(telemetry.AttrUsageWindow, s.Window),
			liveTok(telemetry.AttrUsageState, s.State),
			liveTok(telemetry.AttrUsageProvider, s.Provider)))
	}
	for _, a := range l.accounts {
		o.ObserveInt64(in.accountState, 1, liveAttrs(
			liveTok(telemetry.AttrUsageAccount, a.Account), liveTok(telemetry.AttrUsageState, a.State),
			liveTok(telemetry.AttrUsageProvider, a.Provider)))
	}
}
