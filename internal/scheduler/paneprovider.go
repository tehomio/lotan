// The provider a Build pane runs on and the reviewer family it gets: pure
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

// apiPaneProvider is the provider a Build pane runs on in API billing mode:
// the first entry of authKeys when routable(authKeys[0]), otherwise (and for
// an empty or nil list) anthropic. Only the first key is considered: there is
// no fallthrough to a later routable key. No throttle orders, slot holders
// or usage state take part.
func apiPaneProvider(authKeys []string, routable func(string) bool) string {
	if len(authKeys) > 0 && routable(authKeys[0]) {
		return authKeys[0]
	}
	return events.ProviderAnthropic
}

// choosePaneProvider picks the provider a new Build pane starts on. Nil
// orders or no providers (throttle off) is anthropic. Pass 1 considers the
// discovered, un-halted, routable providers under their Cap and picks the
// lowest Pct (ties: anthropic, then earliest in order); pass 2 is the same
// without the Cap test; pass 3 is anthropic.
func choosePaneProvider(orders *ThrottleOrders, live map[string]int, routable func(string) bool) string {
	if orders == nil || len(orders.Providers) == 0 {
		return events.ProviderAnthropic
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
			if best < 0 || paneProviderBetter(p, orders.Providers[best]) {
				best = i
			}
		}
		if best >= 0 {
			return orders.Providers[best].Provider
		}
	}
	return events.ProviderAnthropic
}

// paneProviderBetter reports whether a beats the current best b: lower Pct,
// or equal Pct and a is anthropic while b is not. Earlier order wins
// otherwise, since the caller only replaces on a strict win.
func paneProviderBetter(a, b ProviderOrders) bool {
	if a.Pct != b.Pct {
		return a.Pct < b.Pct
	}
	return a.Provider == events.ProviderAnthropic && b.Provider != events.ProviderAnthropic
}

// orchestratorSettingsProvider is the provider whose .pi/settings.json
// entries a pane on provider resolves its orchestrator through: an
// antigravity-gemini pane runs its Pi orchestrator on anthropic (and only
// delegates personas to Antigravity Gemini), every other provider on itself.
// The pane's journalled provider is unchanged.
func orchestratorSettingsProvider(provider string) string {
	if provider == events.ProviderAntigravityGemini {
		return events.ProviderAnthropic
	}
	return provider
}

// crossFamily reports whether a pane on provider gets reviewers from the
// other family under the current tick's orders. An anthropic (or Research)
// pane's other family is Antigravity Gemini (orders.AgyCrossFamily); an
// antigravity-gemini pane's is anthropic, available when the orders hold it
// discovered and not halted. Nil orders fail closed.
func crossFamily(orders *ThrottleOrders, provider string) bool {
	if orders == nil {
		return false
	}
	if provider != events.ProviderAntigravityGemini {
		return orders.AgyCrossFamily
	}
	for _, p := range orders.Providers {
		if p.Provider == events.ProviderAnthropic {
			return p.Discovered && !p.Halted
		}
	}
	return false
}

// paneRoute is the routing decision journalled on run.spawned/run.revived.
// The same-family fallback is the worktree settings swap the spawn path
// applies from CrossFamily.
type paneRoute struct {
	Provider    string
	CrossFamily bool
}

// journalInto writes the route's keys into a run.spawned/run.revived payload.
func (r paneRoute) journalInto(data map[string]any) {
	data[events.RunSpawnedProviderKey] = r.Provider
	data[events.RunSpawnedCrossFamilyKey] = r.CrossFamily
}
