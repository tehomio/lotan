package scheduler

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/notify"
	"github.com/tehomio/lotan/internal/pricing"
)

// apiBudgetWorld is a drains world in API billing mode whose run tevel-a1 is live
// in a pane. Its model "m1" costs $1 per million input tokens.
func apiBudgetWorld(t *testing.T, caps config.APIBudget) (*world, *recordingNotifier) {
	t.Helper()
	w := newDrainsWorld(t)
	notes := &recordingNotifier{}
	w.S.Notifier = notes
	w.S.Config.Usage.Mode = config.UsageModeAPI
	caps.WarnRatio, caps.BackoffBaseSeconds, caps.BackoffMaxSeconds = 0.8, 30, 120
	w.S.Config.Usage.APIBudget = caps
	w.S.Prices = &pricing.PriceTable{Version: "t", Currency: "USD", Prices: []pricing.Price{
		{Provider: "anthropic", Model: "m1", Input: 1},
	}}
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	w.Beads.ReadyBeads = nil
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	return w, notes
}

// spend journals one worker.usage of inputTokens m1 tokens on run.
func (w *world) spend(runID string, inputTokens int64) {
	w.t.Helper()
	w.record(runID, "worker.usage", map[string]any{
		"spawn": "w1", "input_tokens": inputTokens, "output_tokens": 0, "request_model": "m1",
	}, events.ActorWorker)
}

func TestBudgetPerRunCapEndsAndParksTheRun(t *testing.T) {
	w, notes := apiBudgetWorld(t, config.APIBudget{MaxUSDPerRun: 5, MaxUSDPerDay: 20})
	w.spend("tevel-a1", 5_400_000) // $5.40

	w.tick()

	if got := eventsNamed(w.journal("tevel-a1"), events.BudgetExceeded); len(got) != 1 {
		t.Fatalf("budget.exceeded events = %d, want 1", len(got))
	}
	run := w.run("tevel-a1")
	if !run.Exhausted || run.ExhaustedReason != BudgetExceededReason {
		t.Fatalf("run exhausted=%v reason=%q, want %s", run.Exhausted, run.ExhaustedReason, BudgetExceededReason)
	}
	if !run.ParkFlagged {
		t.Error("the run was not parked needs-human in the same tick")
	}
	if !slices.Contains(notes.kinds, notify.KindBudgetExceeded) {
		t.Errorf("notifications %v lack %s", notes.kinds, notify.KindBudgetExceeded)
	}
	w.tick()
	if got := eventsNamed(w.journal("tevel-a1"), events.BudgetExceeded); len(got) != 1 {
		t.Errorf("a parked run was judged again: %d budget.exceeded events", len(got))
	}
}

func TestBudgetWarnsOncePerRunAcrossTicksAndRestarts(t *testing.T) {
	w, notes := apiBudgetWorld(t, config.APIBudget{MaxUSDPerRun: 5})
	w.spend("tevel-a1", 4_200_000) // $4.20: past 80% of $5

	w.tick()
	w.tick()

	if got := eventsNamed(w.journal("tevel-a1"), events.BudgetWarn); len(got) != 1 {
		t.Fatalf("budget.warn events = %d, want exactly 1", len(got))
	}
	if !w.run("tevel-a1").BudgetWarned {
		t.Error("budget.warn was not folded onto RunState.BudgetWarned")
	}
	if n := countOf(notes.kinds, notify.KindBudgetWarn); n != 1 {
		t.Errorf("budget_warn notifications = %d, want 1", n)
	}
	if w.run("tevel-a1").Exhausted {
		t.Error("a warning must not park the run")
	}
}

func TestBudgetDailyCapHoldsNewSpawns(t *testing.T) {
	w, _ := apiBudgetWorld(t, config.APIBudget{MaxUSDPerDay: 20})
	w.spend("tevel-a1", 20_000_000) // exactly $20: met, not exceeded
	w.ready(drainBead("tevel-a2", "two"))

	report := w.tick()

	if run := w.run("tevel-a1"); run.Exhausted {
		t.Error("spend equal to the cap must hold admission, not park the running run")
	}
	if len(w.journal("tevel-a2")) != 0 {
		t.Error("a second run was started past the daily cap")
	}
	held := false
	for _, r := range report.Rejections {
		held = held || strings.Contains(r["reason"], "api budget")
	}
	if !held {
		t.Errorf("rejections %v name no api budget hold", report.Rejections)
	}
}

func TestBudgetDailyCapExceededParksRunningWork(t *testing.T) {
	w, _ := apiBudgetWorld(t, config.APIBudget{MaxTokensPerDay: 1_000_000})
	w.spend("tevel-a1", 1_000_001)

	w.tick()

	if run := w.run("tevel-a1"); !run.Exhausted || run.ExhaustedReason != BudgetExceededReason {
		t.Errorf("run exhausted=%v reason=%q, want parked past the daily token cap", run.Exhausted, run.ExhaustedReason)
	}
}

func TestBudgetOffOutsideAPIModeOrWithNoCap(t *testing.T) {
	for name, edit := range map[string]func(*config.Config){
		"subscription mode": func(c *config.Config) { c.Usage.Mode = config.UsageModeSubscription },
		"no caps":           func(c *config.Config) { c.Usage.APIBudget.MaxUSDPerRun = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			w, notes := apiBudgetWorld(t, config.APIBudget{MaxUSDPerRun: 5})
			edit(&w.S.Config)
			w.spend("tevel-a1", 50_000_000)
			w.tick()
			if w.run("tevel-a1").Exhausted || len(notes.kinds) != 0 {
				t.Errorf("guardrail fired while off: exhausted=%v notes=%v", w.run("tevel-a1").Exhausted, notes.kinds)
			}
		})
	}
}

func TestBackoffHoldsSpawnsAfterRateLimitedExitUntilTheWindowClears(t *testing.T) {
	w, _ := apiBudgetWorld(t, config.APIBudget{MaxUSDPerDay: 1000})
	w.record("tevel-a1", events.WorkerFinished, map[string]any{"exit_code": 1, "reason": "rate_limited", "spawn": "w1"}, events.ActorWorker)
	w.ready(drainBead("tevel-a2", "two"))

	report := w.tick()

	backoffs := eventsNamed(w.journal("tevel-a1"), events.UsageAPIBackoff)
	if len(backoffs) != 1 || backoffs[0].Data["provider"] != "anthropic" {
		t.Fatalf("usage.api_backoff events = %+v, want one for anthropic", backoffs)
	}
	if _, err := os.Stat(filepath.Join(w.S.Config.StateDir, "budget", "api-backoff.json")); err != nil {
		t.Errorf("backoff ledger not persisted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.S.Config.StateDir, "usage")); !os.IsNotExist(err) {
		t.Errorf("API mode created the usage directory: %v", err)
	}
	if len(w.journal("tevel-a2")) != 0 {
		t.Fatal("a spawn went through inside the backoff window")
	}
	if !slices.ContainsFunc(report.Rejections, func(r map[string]string) bool { return strings.Contains(r["reason"], "api backoff") }) {
		t.Errorf("rejections %v name no api backoff hold", report.Rejections)
	}

	w.tick()
	if got := eventsNamed(w.journal("tevel-a1"), events.UsageAPIBackoff); len(got) != 1 {
		t.Errorf("the same exit extended the backoff again: %d events", len(got))
	}
	w.advanceBoth(2 * time.Minute)
	w.tick()
	if len(w.journal("tevel-a2")) == 0 {
		t.Error("spawns still held after the backoff window cleared")
	}
}

func countOf(list []string, want string) int {
	n := 0
	for _, s := range list {
		if s == want {
			n++
		}
	}
	return n
}
