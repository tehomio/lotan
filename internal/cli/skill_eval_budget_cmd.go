// The `skill eval budget` action and the epic eval budget gate wired into
// `skill eval run`.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"context"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/evalbudget"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/skilleval"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	evalBudgetAction = "budget"
	evalBudgetSchema = "lotan.skill.eval.budget/v1"
)

// newEvalBudgetTracker builds the bead tracker used for epic eval budgets.
// Tests swap it for a beads.Fake.
var newEvalBudgetTracker = func(cfg config.Config) evalbudget.Tracker {
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

// evalBudgetPoll overrides WaitForAnswerContext's poll interval in tests;
// zero uses worker.AnswerPollSeconds.
var evalBudgetPoll time.Duration

// evalBudgetOutput is the JSON shape of `lotan skill eval budget --json`.
type evalBudgetOutput struct {
	Schema       string             `json:"schema"`
	Epic         string             `json:"epic"`
	HasBudget    bool               `json:"has_budget"`
	BudgetUSD    float64            `json:"budget_usd"`
	SpentUSD     float64            `json:"spent_usd"`
	HeldUSD      float64            `json:"held_usd"`
	ApprovedUSD  float64            `json:"approved_usd"`
	RemainingUSD float64            `json:"remaining_usd"`
	Entries      []evalbudget.Entry `json:"entries"`
}

// epicBudgetSummary is attached to `lotan skill eval run` JSON and text output
// when the run was governed by an epic with a configured eval budget.
type epicBudgetSummary struct {
	Epic         string  `json:"epic"`
	BudgetUSD    float64 `json:"budget_usd"`
	SpentUSD     float64 `json:"spent_usd"`
	RemainingUSD float64 `json:"remaining_usd"`
}

func runEvalBudget(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalBudgetAction)
	var (
		epic   string
		setUSD float64
	)
	f.fs.StringVar(&epic, "epic", "", "epic bead id")
	f.fs.Float64Var(&setUSD, "set", 0, "set the epic eval budget in USD (finite, >= 0)")
	if code, ok := evalParse(f, argv, []requiredFlag{{"epic", &epic}}, stdout, stderr); !ok {
		return code
	}
	epic = strings.TrimSpace(epic)
	if !beads.ValidID(epic) {
		return evalUsage(stderr, fmt.Sprintf("budget: invalid --epic %q", epic))
	}
	if err := validateRunID(epic, externalRun); err != nil {
		return evalUsage(stderr, fmt.Sprintf("budget: invalid --epic %q: %v", epic, err))
	}
	setRequested := f.fs.Changed("set")
	if setRequested && (math.IsNaN(setUSD) || math.IsInf(setUSD, 0) || setUSD < 0) {
		return evalUsage(stderr, fmt.Sprintf("budget: --set %v must be finite and >= 0", setUSD))
	}
	cfg, err := buildWorkerClientConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	tracker := newEvalBudgetTracker(cfg)
	rec, err := tracker.Show(epic)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !strings.EqualFold(strings.TrimSpace(rec.IssueType), "epic") {
		scrubbedPrintf(stderr, "%s: skill eval budget: %s is type %q, not an epic\n", config.Program, epic, rec.IssueType)
		return exitUsage
	}
	if setRequested {
		if err := evalbudget.SetBudget(tracker, epic, setUSD); err != nil {
			return admissionError(stderr, err)
		}
	}
	st, err := evalbudget.Status(tracker, epic)
	if err != nil {
		return admissionError(stderr, err)
	}
	out := evalBudgetOutput{
		Schema:       evalBudgetSchema,
		Epic:         st.Scope,
		HasBudget:    st.HasBudget,
		BudgetUSD:    st.BudgetUSD,
		SpentUSD:     st.SpentUSD,
		HeldUSD:      st.HeldUSD,
		ApprovedUSD:  st.ApprovedUSD,
		RemainingUSD: st.RemainingUSD,
		Entries:      st.Entries,
	}
	if !evalEmit(f.json(opts), out, evalBudgetText(st), stdout, stderr) {
		return exitError
	}
	return exitOK
}

func evalBudgetText(st evalbudget.ScopeStatus) string {
	var b strings.Builder
	if !st.HasBudget {
		fmt.Fprintf(&b, "epic %s: budget none, spent $%.4f, held $%.4f\n", st.Scope, st.SpentUSD, st.HeldUSD)
		return b.String()
	}
	fmt.Fprintf(&b, "epic %s: budget $%.4f, spent $%.4f, held $%.4f", st.Scope, st.BudgetUSD, st.SpentUSD, st.HeldUSD)
	if st.ApprovedUSD > 0 {
		fmt.Fprintf(&b, ", approved $%.4f", st.ApprovedUSD)
	}
	fmt.Fprintf(&b, ", remaining $%.4f\n", st.RemainingUSD)
	return b.String()
}

// epicBudgetGate enforces an epic's eval budget for one `skill eval run` via
// RunOptions.BeforeSpend and settles the hold after the run completes.
type epicBudgetGate struct {
	ctx       context.Context
	opts      options
	beadID    string
	suiteName string
	maxCost   float64
	stderr    io.Writer

	tracker     evalbudget.Tracker
	epic        string
	holdID      string
	hasBudget   bool
	returnedCap float64
}

func newEpicBudgetGate(ctx context.Context, opts options, beadID, plan string, maxCost float64, stderr io.Writer) *epicBudgetGate {
	suiteName := filepath.Base(filepath.Clean(plan))
	if suiteName == "" || suiteName == "." || suiteName == string(filepath.Separator) {
		suiteName = plan
	}
	return &epicBudgetGate{
		ctx:       ctx,
		opts:      opts,
		beadID:    beadID,
		suiteName: suiteName,
		maxCost:   maxCost,
		stderr:    stderr,
	}
}

func (g *epicBudgetGate) beforeSpend(est skilleval.Estimate) (float64, error) {
	cfg, err := buildWorkerClientConfig(g.opts)
	if err != nil {
		return 0, err
	}
	tracker := newEvalBudgetTracker(cfg)
	scopes, err := evalbudget.ResolveScopes(tracker, g.beadID)
	if err != nil {
		return 0, err
	}
	if len(scopes) == 0 {
		return 0, nil
	}
	epic := scopes[0]
	st, err := evalbudget.Status(tracker, epic)
	if err != nil {
		return 0, err
	}
	if !st.HasBudget {
		holdUSD := 0.0
		if est.Known {
			holdUSD = est.USD
		}
		holdID, err := evalbudget.Hold(tracker, epic, g.beadID, g.suiteName, holdUSD)
		if err != nil {
			return 0, err
		}
		g.tracker, g.epic, g.holdID, g.hasBudget = tracker, epic, holdID, false
		return 0, nil
	}

	remaining := st.RemainingUSD
	overBudget := remaining <= 0 || (est.Known && est.USD > remaining)
	if overBudget {
		journalRunID := strings.TrimSpace(worker.DefaultRunID())
		if journalRunID == "" {
			return 0, formatEpicBudgetRefusal("no active run journal ($"+worker.EnvRun+" unset)", epic, st, est)
		}
		if err := validateRunID(journalRunID, externalRun); err != nil {
			return 0, fmt.Errorf("invalid $%s %q: %w", worker.EnvRun, journalRunID, err)
		}
		stStore := store.New(cfg, questionClock)
		journalPath := stStore.JournalPath(journalRunID)
		question := formatEpicBudgetQuestion(epic, g.beadID, g.suiteName, st, est, g.maxCost)
		questionID, err := worker.AskAdminOnly(journalPath, journalRunID, question, events.ActorWorker, []string{"approve", "decline"}, questionClock)
		if err != nil {
			return 0, err
		}
		defer notifyAsk(cfg, journalRunID, questionID, question, g.stderr)()
		answer, found, err := worker.WaitForAnswerContext(g.ctx, journalPath, questionID, evalBudgetPoll)
		if err != nil {
			return 0, formatEpicBudgetRefusal(err.Error(), epic, st, est)
		}
		if !found || !strings.EqualFold(strings.TrimSpace(answer), "approve") {
			return 0, formatEpicBudgetRefusal(fmt.Sprintf("answered %q", strings.TrimSpace(answer)), epic, st, est)
		}
		approveUSD := approveAmount(est, remaining, g.maxCost)
		if err := evalbudget.Approve(tracker, epic, g.beadID, g.suiteName, approveUSD, questionID); err != nil {
			return 0, err
		}
		remaining += approveUSD
	}

	holdUSD := 0.0
	switch {
	case est.Known:
		holdUSD = est.USD
	case remaining > 0:
		holdUSD = remaining
	}
	holdID, err := evalbudget.Hold(tracker, epic, g.beadID, g.suiteName, holdUSD)
	if err != nil {
		return 0, err
	}
	g.tracker, g.epic, g.holdID, g.hasBudget = tracker, epic, holdID, true
	if remaining > 0 {
		g.returnedCap = remaining
		return remaining, nil
	}
	return 0, nil
}

func (g *epicBudgetGate) formatBudgetReason(exceeded bool, reason string) string {
	if g == nil || !exceeded || !g.hasBudget || g.returnedCap <= 0 {
		return reason
	}
	if g.maxCost > 0 && g.maxCost <= g.returnedCap {
		return reason
	}
	return strings.ReplaceAll(reason, "--max-cost-usd", fmt.Sprintf("epic %s remaining budget", g.epic))
}

func approveAmount(est skilleval.Estimate, remaining, maxCost float64) float64 {
	if est.Known {
		if remaining < 0 {
			return est.USD - remaining
		}
		return est.USD
	}
	if maxCost > 0 {
		if remaining < 0 {
			return maxCost - remaining
		}
		return maxCost
	}
	if remaining < 0 {
		return -remaining
	}
	return 0
}

func (g *epicBudgetGate) settle(actualUSD float64, stderr io.Writer) {
	if g == nil || g.holdID == "" {
		return
	}
	id := g.holdID
	g.holdID = ""
	if err := evalbudget.Settle(g.tracker, g.epic, id, g.beadID, g.suiteName, actualUSD); err != nil {
		scrubbedPrintf(stderr, "%s: warning: failed to settle epic %s eval budget hold %s: %v\n", config.Program, g.epic, id, err)
	}
}

func (g *epicBudgetGate) summary(stderr io.Writer) *epicBudgetSummary {
	if g == nil || !g.hasBudget || g.tracker == nil || g.epic == "" {
		return nil
	}
	st, err := evalbudget.Status(g.tracker, g.epic)
	if err != nil {
		scrubbedPrintf(stderr, "%s: warning: failed to read epic %s eval budget status: %v\n", config.Program, g.epic, err)
		return nil
	}
	return &epicBudgetSummary{
		Epic:         st.Scope,
		BudgetUSD:    st.BudgetUSD,
		SpentUSD:     st.SpentUSD,
		RemainingUSD: st.RemainingUSD,
	}
}

func formatEpicBudgetQuestion(epic, beadID, suiteName string, st evalbudget.ScopeStatus, est skilleval.Estimate, maxCost float64) string {
	estStr := "unknown"
	if est.Known {
		estStr = fmt.Sprintf("$%.4f", est.USD)
	}
	uncappedNote := ""
	if !est.Known && maxCost == 0 {
		uncappedNote = " Warning: --max-cost-usd is unset, so approving will run UNCAPPED."
	}
	return fmt.Sprintf(
		"Epic %s eval budget would be exceeded for suite %s (bead %s): estimated %s, spent $%.4f, held $%.4f, budget $%.4f, remaining $%.4f.%s Approve spending beyond the epic budget?",
		epic, suiteName, beadID, estStr, st.SpentUSD, st.HeldUSD, st.BudgetUSD, st.RemainingUSD, uncappedNote,
	)
}

func formatEpicBudgetRefusal(reason, epic string, st evalbudget.ScopeStatus, est skilleval.Estimate) error {
	estStr := "unknown"
	if est.Known {
		estStr = fmt.Sprintf("$%.4f", est.USD)
	}
	return fmt.Errorf(
		"epic %s eval budget refused (%s): estimated %s, spent $%.4f, held $%.4f, budget $%.4f, remaining $%.4f; raise it with `%s skill eval budget --epic %s --set <usd>`",
		epic, reason, estStr, st.SpentUSD, st.HeldUSD, st.BudgetUSD, st.RemainingUSD, config.Program, epic,
	)
}
