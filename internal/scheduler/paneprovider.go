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
	"github.com/tehomio/lotan/internal/throttle"
)

// liveByProvider counts runs by main-session provider, skipping the run whose
// RunID is exclude. An agy-fallback run launches a Claude orchestrator, so it
// counts toward anthropic. Callers pass board.SlotHolders().
func liveByProvider(runs []model.RunState, exclude string) map[string]int {
	live := map[string]int{}
	for _, r := range runs {
		if r.RunID == exclude {
			continue
		}
		p := r.EffectiveProvider()
		if r.AgyFallback {
			p = events.ProviderAnthropic
		}
		live[p]++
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

// paneChoice is choosePaneProvider's decision: the provider a new pane
// starts on, the discovered, un-halted providers it skipped only because the
// pane persona is not routable on them (Unroutable, in orders order), and
// Deferred, set (with Provider "") when every routable provider is at or
// above its Cap while an unroutable sibling still has spare cap, so the pane
// must wait rather than push a routable provider past its throttle cap.
type paneChoice struct {
	Provider   string
	Unroutable []string
	Deferred   bool
}

// choosePaneProvider picks the provider a new pane starts on. Pass 1
// considers the discovered, un-halted, routable providers under their Cap
// and picks the lowest Pct; pass 2 is the same without the Cap test, and
// runs only when no discovered, un-halted provider with spare cap was
// skipped as unroutable — otherwise the choice is Deferred, since the spare
// cap pass 2 would spend belongs to a provider the binding cannot route.
// Ties go to the earliest provider in orders.Providers, which is [usage]
// auth_keys order. Nil orders or no providers (throttle off), or no provider
// passing either pass, fall back to firstRoutableKey over authKeys.
func choosePaneProvider(orders *ThrottleOrders, live map[string]int, routable func(string) bool, authKeys []string) paneChoice {
	if orders == nil || len(orders.Providers) == 0 {
		return paneChoice{Provider: firstRoutableKey(authKeys, routable)}
	}
	var choice paneChoice
	spare := false
	for _, p := range orders.Providers {
		if p.Discovered && !p.Halted && !routable(p.Provider) {
			choice.Unroutable = append(choice.Unroutable, p.Provider)
			spare = spare || !providerAtCap(orders, p, live)
		}
	}
	if best := lowestPct(orders, live, routable, true); best != "" {
		choice.Provider = best
		return choice
	}
	if best := lowestPct(orders, live, routable, false); best != "" {
		if spare {
			choice.Deferred = true
			return choice
		}
		choice.Provider = best
		return choice
	}
	choice.Provider = firstRoutableKey(authKeys, routable)
	return choice
}

// lowestPct is the discovered, un-halted, routable provider with the lowest
// Pct (under its Cap when capped), the earliest in orders.Providers on a
// tie; "" when none qualifies.
func lowestPct(orders *ThrottleOrders, live map[string]int, routable func(string) bool, capped bool) string {
	best := -1
	for i, p := range orders.Providers {
		if !p.Discovered || p.Halted || !routable(p.Provider) {
			continue
		}
		if capped && providerAtCap(orders, p, live) {
			continue
		}
		// Only a strictly lower Pct replaces the current best, so the
		// earliest provider in auth_keys order wins a tie.
		if best < 0 || p.Pct < orders.Providers[best].Pct {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return orders.Providers[best].Provider
}

// providerAtCap reports whether p has reached its throttle cap. While the agy
// fallback is active and anthropic is throttled, google-ai-ultra Build panes
// run a Claude orchestrator and count toward anthropic's cap, so
// google-ai-ultra is also at cap once anthropic is.
func providerAtCap(orders *ThrottleOrders, p ProviderOrders, live map[string]int) bool {
	if live[p.Provider] >= p.Cap {
		return true
	}
	if orders.AgyFallback && p.Provider == events.ProviderGoogleAIUltra {
		for _, op := range orders.Providers {
			if op.Provider == events.ProviderAnthropic && (op.Halted || op.Level != throttle.LevelFull.String()) {
				return live[events.ProviderAnthropic] >= op.Cap
			}
		}
	}
	return false
}

// crossFamily reports whether a pane on provider can get reviewers from
// another family under the current tick's orders: true iff some other
// provider in orders.Providers is discovered, not halted and, when routable
// is non-nil, routable (for Pi settings that includes a
// subagents.reviewerBindings route; see paneBinding.reviewRoutable). Nil
// routable (a command the scheduler does not route) skips that test. Nil
// orders (or none listing another provider) fail closed.
func crossFamily(orders *ThrottleOrders, provider string, routable func(string) bool) bool {
	if orders == nil {
		return false
	}
	for _, p := range orders.Providers {
		if p.Provider != provider && p.Discovered && !p.Halted && (routable == nil || routable(p.Provider)) {
			return true
		}
	}
	return false
}

// paneRoute is the routing decision journalled on run.spawned/run.revived
// for Build and scheduler-dispatched Research panes alike. AgyFallback marks
// a Build pane routed to google-ai-ultra while the agy fallback is
// effective: Provider stays google-ai-ultra on the journal, but the pane
// launches a Claude orchestrator (launchProvider) that delegates its build
// subagents to agy and counts toward anthropic's throttle cap.
type paneRoute struct {
	Provider    string
	CrossFamily bool
	AgyFallback bool
}

// journalInto writes the route's keys into a run.spawned/run.revived
// payload; agy_fallback only when true, so a native pane's journal keeps its
// shape.
func (r paneRoute) journalInto(data map[string]any) {
	data[events.RunSpawnedProviderKey] = r.Provider
	data[events.RunSpawnedCrossFamilyKey] = r.CrossFamily
	if r.AgyFallback {
		data[events.RunSpawnedAgyFallbackKey] = true
	}
}

// launchProvider is the provider the pane's agent actually starts on: the
// route's provider, except anthropic for an agy fallback pane (Claude is
// always its orchestrator).
func (r paneRoute) launchProvider() string {
	if r.AgyFallback {
		return events.ProviderAnthropic
	}
	return r.Provider
}

// anthropicAvailable reports whether orders list anthropic as discovered and
// not halted: the condition an agy fallback pane needs for its Claude
// orchestrator (and that a Research pane pinned to anthropic needs to start).
func anthropicAvailable(orders *ThrottleOrders) bool {
	if orders == nil {
		return false
	}
	for _, p := range orders.Providers {
		if p.Provider == events.ProviderAnthropic {
			return p.Discovered && !p.Halted
		}
	}
	return false
}

// fallbackRoutable is routable for a fallback Build pane: google-ai-ultra
// is routable when anthropic is, since the pane runs the anthropic binding.
func fallbackRoutable(routable func(string) bool) func(string) bool {
	return func(p string) bool {
		if p == events.ProviderGoogleAIUltra {
			return routable(events.ProviderAnthropic)
		}
		return routable(p)
	}
}
