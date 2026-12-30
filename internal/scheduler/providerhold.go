// Provider holds: a worker pane whose harness printed an HTTP 429 and
// stopped holds the provider it runs on, in every billing mode.
//
// A Pi pane that hits a 429 it will not retry, such as Google AI Ultra's
// spent monthly third-party app allowance, prints the error and waits at its
// prompt: the wrapper never exits, so the API backoff (which reads worker
// exits, in API mode only) never sees it, and no usage meter publishes that
// allowance for the throttle to read. The stall check is what notices such a
// pane; when its confirmed-static screen shows the error, the run's provider
// is held (budget.NewAllowanceHold for a spent allowance, hours and doubling;
// budget.NewRateLimitHold for any other 429, minutes). A held provider is
// treated as halted by pane provider choice and cross-family review, is
// skipped by the auth_keys fallback, and closes spawn and revive admission
// only when no provider the fleet could run on is left open.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/budget"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/worker"
)

// ProviderHoldKind is the report action of a provider hold.
const ProviderHoldKind = "provider-hold"

func (s *Scheduler) allowanceHold() *budget.Backoff {
	return budget.NewAllowanceHold(s.Config.StateDir)
}
func (s *Scheduler) rateLimitHold() *budget.Backoff {
	return budget.NewRateLimitHold(s.Config.StateDir)
}

// providerHeld is when provider's hold ends and why, or false when it is
// open. An unreadable ledger holds nothing.
func (s *Scheduler) providerHeld(provider string) (time.Time, string, bool) {
	now := s.Clock()
	if until, held, err := s.allowanceHold().Held(provider, now); err == nil && held {
		return until, "its allowance is spent (HTTP 429)", true
	}
	if until, held, err := s.rateLimitHold().Held(provider, now); err == nil && held {
		return until, "it is rate limited (HTTP 429)", true
	}
	return time.Time{}, "", false
}

// observePaneScreen holds run's provider when screen, a stalled pane's
// confirmed-static screen, shows a harness HTTP 429.
func (s *Scheduler) observePaneScreen(run model.RunState, screen string, report *TickReport) {
	limit := budget.ClassifyScreen(screen, run.EffectiveProvider())
	s.observePaneRateLimit(run, limit, "on this pane's screen", report)
}

// observeHeartbeatRateLimit holds run's provider when hb reports rate_limited
// without calling budget.ClassifyScreen.
func (s *Scheduler) observeHeartbeatRateLimit(run model.RunState, hb worker.ACPHeartbeat, report *TickReport) {
	if !hb.RateLimited {
		return
	}
	source := "in its worker heartbeat"
	if detail := strings.TrimSpace(hb.RateLimitDetail); detail != "" {
		source = fmt.Sprintf("in its worker heartbeat (%s)", detail)
	}
	s.observePaneRateLimit(run, budget.ScreenRateLimited, source, report)
}

// observePaneRateLimit holds run's provider when limit indicates a rate limit
// or spent allowance (from a stalled screen or a worker heartbeat). A provider
// already held is left alone, so the panes a burst stranded before the first
// detection do not stretch the window; each run's pane counts once.
func (s *Scheduler) observePaneRateLimit(run model.RunState, limit budget.ScreenLimit, source string, report *TickReport) {
	if limit == budget.ScreenOK {
		return
	}
	provider := run.EffectiveProvider()
	if _, _, held := s.providerHeld(provider); held {
		return
	}
	ledger, what := s.rateLimitHold(), "rate limited (HTTP 429)"
	if limit == budget.ScreenAllowanceExhausted {
		ledger, what = s.allowanceHold(), "out of allowance (HTTP 429)"
	}
	outcome, err := ledger.Observe(provider, run.RunID+"/"+run.PaneAttachedAt, budget.ExitRateLimited, s.Clock())
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not update the provider hold ledger: %v", run.RunID, err))
		return
	}
	if outcome.RateLimited {
		report.Add(ProviderHoldKind, run.RunID, fmt.Sprintf("%s is %s %s: %s", provider, what, source, outcome))
	}
}

// heldOrders is this tick's pane orders with every held provider marked
// halted (Cap 0), a copy so the caller's orders are untouched; orders itself
// when nothing is held.
func (s *Scheduler) heldOrders(orders *ThrottleOrders) *ThrottleOrders {
	if orders == nil || len(orders.Providers) == 0 {
		return orders
	}
	var out *ThrottleOrders
	for i, p := range orders.Providers {
		if p.Halted {
			continue
		}
		if _, _, held := s.providerHeld(p.Provider); !held {
			continue
		}
		if out == nil {
			copied := *orders
			copied.Providers = append([]ProviderOrders(nil), orders.Providers...)
			out = &copied
		}
		out.Providers[i].Halted, out.Providers[i].Cap = true, 0
	}
	if out == nil {
		return orders
	}
	return out
}

// openAuthKeys is [usage] auth_keys without its held providers; auth_keys
// itself when that would leave none (admission is then held, see
// providerAdmissionHold).
func (s *Scheduler) openAuthKeys() []string {
	keys := s.Config.Usage.AuthKeys
	var open []string
	for _, k := range keys {
		if _, _, held := s.providerHeld(k); !held {
			open = append(open, k)
		}
	}
	if len(open) == 0 || len(open) == len(keys) {
		return keys
	}
	return open
}

// providerAdmissionHold is why spawns and revives are held because every
// provider a pane could start on is held, or "". Those are the discovered,
// un-halted providers of this tick's orders, else (no orders) the auth_keys
// entries, else anthropic.
func (s *Scheduler) providerAdmissionHold() string {
	var candidates []string
	if o := s.paneOrders; o != nil && len(o.Providers) > 0 && !s.Config.Usage.APIMode() {
		for _, p := range o.Providers {
			if p.Discovered && !p.Halted {
				candidates = append(candidates, p.Provider)
			}
		}
	} else {
		candidates = s.Config.Usage.AuthKeys
	}
	if len(candidates) == 0 {
		candidates = []string{events.ProviderAnthropic}
	}
	var first time.Time
	why := ""
	for _, p := range candidates {
		until, reason, held := s.providerHeld(p)
		if !held {
			return ""
		}
		if first.IsZero() || until.Before(first) {
			first, why = until, p+" "+reason
		}
	}
	return fmt.Sprintf("provider hold: every provider is held (%s); held until %s", why, first.UTC().Format(time.RFC3339))
}

// reviveHold is why revives are held: the API backoff, else a provider hold
// on every provider (providerAdmissionHold), else "".
func (s *Scheduler) reviveHold() string {
	if hold := s.budgetBackoffHold(); hold != "" {
		return hold
	}
	return s.providerAdmissionHold()
}
