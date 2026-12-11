// The provider a Build or Research pane runs on and the reviewer family it gets: pure
// functions over the throttle orders and the live slot holders in
// subscription billing mode, and over [usage] auth_keys alone in API billing
// mode (apiPaneProvider), no I/O. The spawn path applies the choice; this
// file only decides it.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// liveByProvider counts runs by EffectiveProvider, skipping the run whose
// RunID is exclude. Callers pass board.SlotHolders().
func liveByProvider(runs []model.RunState, exclude string) map[string]int {
	live := map[string]int{}
	for _, r := range runs {
		if r.RunID == exclude {
			continue
		}
		live[r.EffectiveProvider()]++
	}
	return live
}

// firstRoutableKey is the [usage] auth_keys fallback shared by both billing
// modes: the first key routable(k) accepts, else authKeys[0], else (an empty
// or nil list) anthropic. No throttle orders, slot holders or usage state
// take part.
func firstRoutableKey(authKeys []string, routable func(string) bool) string {
	for _, k := range authKeys {
		if routable(k) {
			return k
		}
	}
	if len(authKeys) > 0 {
		return authKeys[0]
	}
	return events.ProviderAnthropic
}

// apiPaneProvider is the provider a pane runs on in API billing mode: the
// first routable entry of authKeys, else authKeys[0], else anthropic
// (firstRoutableKey).
func apiPaneProvider(authKeys []string, routable func(string) bool) string {
	return firstRoutableKey(authKeys, routable)
}

// choosePaneProvider picks the provider a new pane starts on. Pass 1
// considers the discovered, un-halted, routable providers under their Cap
// and picks the lowest Pct; pass 2 is the same without the Cap test. Ties go
// to the earliest provider in orders.Providers, which is [usage] auth_keys
// order. Nil orders or no providers (throttle off), or no provider passing
// either pass, fall back to firstRoutableKey over authKeys.
func choosePaneProvider(orders *ThrottleOrders, live map[string]int, routable func(string) bool, authKeys []string) string {
	if orders == nil || len(orders.Providers) == 0 {
		return firstRoutableKey(authKeys, routable)
	}
	for _, capped := range []bool{true, false} {
		best := -1
		for i, p := range orders.Providers {
			if !p.Discovered || p.Halted || !routable(p.Provider) {
				continue
			}
			if capped && live[p.Provider] >= p.Cap {
				continue
			}
			// Only a strictly lower Pct replaces the current best, so the
			// earliest provider in auth_keys order wins a tie.
			if best < 0 || p.Pct < orders.Providers[best].Pct {
				best = i
			}
		}
		if best >= 0 {
			return orders.Providers[best].Provider
		}
	}
	return firstRoutableKey(authKeys, routable)
}

// crossFamily reports whether a pane on provider can get reviewers from
// another family under the current tick's orders: true iff some other
// provider in orders.Providers is discovered and not halted. Nil orders (or
// none listing another provider) fail closed.
func crossFamily(orders *ThrottleOrders, provider string) bool {
	if orders == nil {
		return false
	}
	for _, p := range orders.Providers {
		if p.Provider != provider && p.Discovered && !p.Halted {
			return true
		}
	}
	return false
}

// paneRoute is the routing decision journalled on run.spawned/run.revived
// for Build and scheduler-dispatched Research panes alike.
type paneRoute struct {
	Provider    string
	CrossFamily bool
}

// journalInto writes the route's keys into a run.spawned/run.revived payload.
func (r paneRoute) journalInto(data map[string]any) {
	data[events.RunSpawnedProviderKey] = r.Provider
	data[events.RunSpawnedCrossFamilyKey] = r.CrossFamily
}
