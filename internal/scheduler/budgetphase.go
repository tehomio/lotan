// Phase 2.5 — the API spend guardrail: in usage.mode = "api" with a
// [usage.api_budget] cap set, price every active run's journaled and live
// token usage, warn once at warn_ratio, and end and park a run past a cap;
// fold rate-limited (HTTP 429) worker exits into the per-provider backoff.
// The admission and revive holds the same ledgers imply live here too.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/budget"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/notify"
	"github.com/tehomio/lotan/internal/pricing"
)

const (
	// BudgetExceededReason is the run.exhausted reason of a run whose API
	// spend passed a cap; park flags it needs-human in the same tick.
	BudgetExceededReason = "api-budget-exceeded"
	// BudgetWarnKind, BudgetExceededKind, BudgetBackoffKind and
	// BudgetUnpricedKind are the report actions of this phase.
	BudgetWarnKind     = "budget-warn"
	BudgetExceededKind = "budget-exceeded"
	BudgetBackoffKind  = "api-backoff"
	BudgetUnpricedKind = "budget-unpriced"

	budgetNode = "api-budget"
)

// budgetTracker is the tick's tracker, or false when the guardrail is off
// (not API mode, or every cap 0).
func (s *Scheduler) budgetTracker() (budget.Tracker, bool) {
	if !budget.Enabled(s.Config.Usage) {
		return budget.Tracker{}, false
	}
	var prices pricing.PriceTable
	if s.Prices != nil {
		prices = *s.Prices
	} else if embedded, err := pricing.LoadPrices(); err == nil {
		prices = embedded
	}
	return budget.Tracker{Caps: s.Config.Usage.APIBudget, Prices: prices}, true
}

func (s *Scheduler) apiBackoff() *budget.Backoff {
	caps := s.Config.Usage.APIBudget
	return budget.NewBackoff(s.Config.StateDir, caps.BackoffBaseSeconds, caps.BackoffMaxSeconds)
}

// budgetPhase is Phase 2.5. It runs before revive and park, so a run it ends
// is parked, its pane closed, in the same tick. Only journal errors are
// returned; a spend that cannot be read counts as none (a guardrail is not an
// outage) and a notification never fails a tick.
func (s *Scheduler) budgetPhase(board model.Board, report *TickReport) error {
	tracker, ok := s.budgetTracker()
	if !ok {
		return nil
	}
	backoff := s.apiBackoff()
	day := tracker.Daily(s.Config.RunsDir(), s.Config.ArchiveDir(), s.Clock())
	for _, run := range board.Active() {
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read the journal for its API spend: %v", run.RunID, err))
			continue
		}
		if err := s.observeRateLimits(run, records, backoff, report); err != nil {
			return err
		}
		if run.BeadClosed || (run.Exhausted && run.ExhaustedReason == BudgetExceededReason) {
			continue
		}
		spend := tracker.Run(records, budget.ReadLiveUsage(s.Config.RunDir(run.RunID)))
		verdict := tracker.Judge(spend, day)
		if verdict.UnpricedUSD {
			s.noteUnpriced(run, report)
		}
		switch verdict.Level {
		case budget.LevelExceeded:
			if err := s.exceedBudget(run, verdict, report); err != nil {
				return err
			}
		case budget.LevelWarn:
			if !run.BudgetWarned {
				if err := s.warnBudget(run, verdict, report); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// observeRateLimits folds run's worker exits into the backoff ledger and
// journals usage.api_backoff on a rate-limited one. An exit already counted is
// ignored, so rescanning the journal each tick is safe.
func (s *Scheduler) observeRateLimits(run model.RunState, records []events.Event, backoff *budget.Backoff, report *TickReport) error {
	provider := run.EffectiveProvider()
	for _, r := range records {
		exit := budget.Classify(r)
		if exit == budget.ExitOther {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, r.TS)
		if err != nil {
			at = s.Clock()
		}
		if s.Clock().Sub(at) > backoff.Max {
			// Its window ended long ago: it can hold nothing and, once the
			// ledger's bounded memory of counted exits forgets it, must not
			// be counted again.
			continue
		}
		spawn, _ := r.Data["spawn"].(string)
		key := run.RunID + "/" + spawn + "/" + strconv.FormatInt(r.Seq, 10)
		outcome, err := backoff.Observe(provider, key, exit, at)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not update the API backoff ledger: %v", run.RunID, err))
			return nil
		}
		if !outcome.RateLimited {
			continue
		}
		if _, err := s.Store.Record(run.RunID, events.UsageAPIBackoff, map[string]any{
			"provider":       provider,
			"consecutive":    outcome.Consecutive,
			"window_seconds": outcome.Window.Seconds(),
			"until":          outcome.Until.UTC().Format(time.RFC3339),
		}, events.ActorScheduler); err != nil {
			return err
		}
		report.Add(BudgetBackoffKind, run.RunID, fmt.Sprintf("%s: %s", provider, outcome))
	}
	return nil
}

func (s *Scheduler) noteUnpriced(run model.RunState, report *TickReport) {
	if _, seen := s.budgetUnpriced[run.RunID]; seen {
		return
	}
	if s.budgetUnpriced == nil {
		s.budgetUnpriced = map[string]struct{}{}
	}
	s.budgetUnpriced[run.RunID] = struct{}{}
	report.Add(BudgetUnpricedKind, run.RunID, "a model this run used has no price: its USD spend is a lower bound; "+
		"token caps still apply (add rates to ~/.shachar/prices.toml)")
}

func (s *Scheduler) warnBudget(run model.RunState, v budget.Verdict, report *TickReport) error {
	if _, err := s.Store.Record(run.RunID, events.BudgetWarn, budgetData(v), events.ActorScheduler); err != nil {
		return err
	}
	summary := budgetSummary(v, "has reached the warning ratio of")
	report.Add(BudgetWarnKind, run.RunID, summary)
	s.notify(notify.KindBudgetWarn, run, summary, "")
	return nil
}

func (s *Scheduler) exceedBudget(run model.RunState, v budget.Verdict, report *TickReport) error {
	if _, err := s.Store.Record(run.RunID, events.BudgetExceeded, budgetData(v), events.ActorScheduler); err != nil {
		return err
	}
	summary := budgetSummary(v, "exceeded")
	if _, err := s.Store.Record(run.RunID, events.RunExhausted, map[string]any{
		"reason":              BudgetExceededReason,
		"node":                budgetNode,
		events.BudgetCapKey:   v.Cap,
		events.BudgetUsedKey:  v.Used,
		events.BudgetLimitKey: v.Limit,
		events.BudgetScopeKey: v.Scope,
		events.BudgetUnitKey:  v.Unit,
		"detail":              summary,
	}, events.ActorScheduler); err != nil {
		return err
	}
	report.Add(BudgetExceededKind, run.RunID, summary+"; parked for a person")
	s.notify(notify.KindBudgetExceeded, run, summary, "")
	return nil
}

func budgetData(v budget.Verdict) map[string]any {
	return map[string]any{
		events.BudgetCapKey:   v.Cap,
		events.BudgetUsedKey:  v.Used,
		events.BudgetLimitKey: v.Limit,
		events.BudgetUnitKey:  v.Unit,
		events.BudgetScopeKey: v.Scope,
	}
}

func budgetSummary(v budget.Verdict, verb string) string {
	return fmt.Sprintf("API spend %s %s (%s per %s): %s of %s", verb, v.Cap, v.Unit, v.Scope, budgetAmount(v.Unit, v.Used), budgetAmount(v.Unit, v.Limit))
}

func budgetAmount(unit string, n float64) string {
	if unit == budget.UnitUSD {
		return "$" + strconv.FormatFloat(n, 'f', 2, 64)
	}
	return strconv.FormatFloat(n, 'f', 0, 64) + " tokens"
}

// budgetAdmissionHold is why every new spawn is held for the API budget, or
// "": the UTC day's spend has met a daily cap, or the provider new panes run
// on is inside a rate-limit backoff window.
func (s *Scheduler) budgetAdmissionHold() string {
	tracker, ok := s.budgetTracker()
	if !ok {
		return ""
	}
	if v, held := tracker.Admission(tracker.Daily(s.Config.RunsDir(), s.Config.ArchiveDir(), s.Clock())); held {
		return fmt.Sprintf("api budget: daily cap %s met (%s of %s); new spawns held until the UTC day rolls over or the cap is raised",
			v.Cap, budgetAmount(v.Unit, v.Used), budgetAmount(v.Unit, v.Limit))
	}
	return s.budgetBackoffHold()
}

// budgetBackoffHold is why spawns and revives are held for the rate-limit
// backoff of the provider API-mode panes run on, or "". That provider is the
// first [usage] auth_keys entry (anthropic with none), as apiPaneProvider
// picks it.
func (s *Scheduler) budgetBackoffHold() string {
	if _, ok := s.budgetTracker(); !ok {
		return ""
	}
	provider := apiBackoffProvider(s.Config.Usage.AuthKeys)
	until, held, err := s.apiBackoff().Held(provider, s.Clock())
	if err != nil || !held {
		return ""
	}
	return fmt.Sprintf("api backoff: %s is rate limited (HTTP 429); held until %s", provider, until.UTC().Format(time.RFC3339))
}

func apiBackoffProvider(authKeys []string) string {
	if len(authKeys) > 0 && strings.TrimSpace(authKeys[0]) != "" {
		return authKeys[0]
	}
	return events.ProviderAnthropic
}
