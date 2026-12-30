package cli

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/evalbudget"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/skilleval"
	"github.com/tehomio/lotan/internal/worker"
)

type budgetTestRunner struct {
	calls        atomic.Int32
	provider     string
	model        string
	inputTokens  int64
	outputTokens int64
}

func (r *budgetTestRunner) Name() string           { return "pi" }
func (r *budgetTestRunner) HarnessVersion() string { return "1.0.0-test" }

func (r *budgetTestRunner) Run(_ context.Context, _ skilleval.TrialSpec) (skilleval.TrialOutput, error) {
	r.calls.Add(1)
	zero := 0
	return skilleval.TrialOutput{
		Status:    skilleval.StatusOK,
		ExitCode:  &zero,
		FinalText: "DONE",
		Settled:   true,
		Usage: skilleval.Usage{
			Provider: r.provider,
			Model:    r.model,
			Input:    r.inputTokens,
			Output:   r.outputTokens,
		},
	}, nil
}

// setupBudgetEvalEnv creates a hermetic temp HOME (with a fixed price table
// where acme/m costs $100/M input + $200/M output), temp repo + state dir,
// temp evidence store, and swaps the CLI test seams.
func setupBudgetEvalEnv(t *testing.T, tracker evalbudget.Tracker, runner *budgetTestRunner) (repo, stateDir, evStore string) {
	t.Helper()
	clearGitEnv(t)
	oldRunner, oldStore, oldTracker, oldPoll, oldVersion := newTrialRunner, evalEvidenceStore, newEvalBudgetTracker, evalBudgetPoll, version
	t.Cleanup(func() {
		newTrialRunner, evalEvidenceStore, newEvalBudgetTracker, evalBudgetPoll, version = oldRunner, oldStore, oldTracker, oldPoll, oldVersion
	})
	newTrialRunner = func(string, map[string]string, string, bool) skilleval.Runner { return runner }
	evStore = t.TempDir()
	evalEvidenceStore = func(string, bool) string { return evStore }
	newEvalBudgetTracker = func(config.Config) evalbudget.Tracker { return tracker }
	evalBudgetPoll = 5 * time.Millisecond
	version = "v9.9.9-test"

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	writeFiles(t, home, map[string]string{
		".lotan/prices.toml": `
version = "test"
currency = "USD"
[[price]]
provider = "acme"
model = "acme/m"
input = 100.0
output = 200.0
cache_read = 0.0
cache_write = 0.0
`,
	})

	repo = t.TempDir()
	stateDir = t.TempDir()
	t.Setenv("LOTAN_REPO", repo)
	t.Setenv("LOTAN_STATE_DIR", stateDir)
	t.Setenv(worker.EnvRun, "")
	return repo, stateDir, evStore
}

func prepareDemoSuite(t *testing.T, root, name string, cases int, noReuse bool) string {
	t.Helper()
	var evalCases []string
	for i := 1; i <= cases; i++ {
		evalCases = append(evalCases, `{"id":"c`+string(rune('0'+i))+`","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}`)
	}
	writeFiles(t, root, map[string]string{
		".lotan/skills/demo.md":               "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json": `{"schema_version":1,"skill":"demo","evals":[` + strings.Join(evalCases, ",") + `]}`,
	})
	suite := filepath.Join(t.TempDir(), name)
	args := []string{"skill", "eval", "prepare", "--all", "--root", root, "--out", suite}
	if noReuse {
		args = append(args, "--no-reuse")
	}
	if code, _, errs := runCapture(t, args...); code != exitOK {
		t.Fatalf("prepare %s: code=%d err=%q", name, code, errs)
	}
	return suite
}

// seedDemoHistory runs one suite without a bead so the evidence store learns
// the per-trial cost of demo on acme/m.
func seedDemoHistory(t *testing.T, root string) {
	t.Helper()
	suite := prepareDemoSuite(t, root, "seed-suite", 1, true)
	if code, _, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run", "--model", "acme/m"); code != exitOK {
		t.Fatalf("seed run: code=%d err=%q", code, errs)
	}
}

type journalQuestion struct {
	qid       string
	text      string
	adminOnly bool
	opts      []string
	err       error
}

// waitForJournalQuestion polls journalPath until an input.requested event
// appears, returning its details or an error on timeout.
func waitForJournalQuestion(journalPath string) journalQuestion {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := journal.Read(journalPath)
		if err == nil {
			for _, e := range entries {
				if e.Event == events.InputRequested {
					var q journalQuestion
					q.qid, _ = e.Data["question_id"].(string)
					q.text, _ = e.Data["question"].(string)
					q.adminOnly, _ = e.Data[events.InputRequestedAdminOnlyKey].(bool)
					if rawOpts, ok := e.Data["options"].([]any); ok {
						for _, o := range rawOpts {
							if s, ok := o.(string); ok {
								q.opts = append(q.opts, s)
							}
						}
					}
					return q
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return journalQuestion{err: fmt.Errorf("timed out waiting for input.requested in %s", journalPath)}
}

// answerJournalQuestionAsync waits for an input.requested event in journalPath,
// answers it as a human, and sends the question (or error) over the returned channel.
func answerJournalQuestionAsync(journalPath, runID, answer string) <-chan journalQuestion {
	ch := make(chan journalQuestion, 1)
	go func() {
		q := waitForJournalQuestion(journalPath)
		if q.err == nil {
			if err := worker.Answer(journalPath, runID, q.qid, answer, events.ActorHuman, nil); err != nil {
				q.err = fmt.Errorf("worker.Answer: %w", err)
			}
		}
		ch <- q
	}()
	return ch
}

func assertNearUSD(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.6f, want %.6f", label, got, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` enforces an epic eval budget
func TestSkillEvalRunEpicBudgetOverBudget(t *testing.T) {
	// 15_000 input ($1.50) + 5_000 output ($1.00) = $2.50/trial -> 2 trials = $5.00 estimate.
	newTracker := func(t *testing.T) *beads.Fake {
		t.Helper()
		f := beads.NewFake()
		f.Records["E"] = beads.Bead("E", "Epic", beads.WithField("issue_type", "epic"))
		f.Records["B"] = beads.Bead("B", "Child", beads.WithField("parent", "E"))
		if err := evalbudget.SetBudget(f, "E", 10); err != nil {
			t.Fatal(err)
		}
		h, err := evalbudget.Hold(f, "E", "B-prior", "prior-suite", 8)
		if err != nil {
			t.Fatal(err)
		}
		if err := evalbudget.Settle(f, "E", h, "B-prior", "prior-suite", 8); err != nil {
			t.Fatal(err)
		}
		return f
	}

	t.Run("approve via admin-only journal question runs and records approve, hold, settle", func(t *testing.T) {
		tracker := newTracker(t)
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "over-approve", 1, true)
		t.Setenv(worker.EnvRun, "B")
		journalPath := filepath.Join(stateDir, "runs", "B", "journal.jsonl")

		qCh := answerJournalQuestionAsync(journalPath, "B", "approve")
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m")
		q := <-qCh
		if q.err != nil {
			t.Fatal(q.err)
		}
		if !q.adminOnly {
			t.Errorf("question admin_only = false, want true")
		}
		for _, want := range []string{"Epic E eval budget", "over-approve", "$8.0000", "$0.0000", "$10.0000", "$5.0000"} {
			if !strings.Contains(q.text, want) {
				t.Errorf("question %q missing %q", q.text, want)
			}
		}
		if len(q.opts) != 2 || q.opts[0] != "approve" || q.opts[1] != "decline" {
			t.Errorf("options = %v, want [approve decline]", q.opts)
		}
		if code != exitOK {
			t.Fatalf("approved run: code=%d out=%q err=%q", code, out, errs)
		}
		if runner.calls.Load() != 2 {
			t.Fatalf("runner calls = %d, want 2", runner.calls.Load())
		}
		doc := decode(t, out)
		eb, ok := doc["epic_budget"].(map[string]any)
		if !ok {
			t.Fatalf("missing epic_budget in JSON: %v", doc)
		}
		if eb["epic"] != "E" {
			t.Fatalf("epic_budget.epic = %v, want E", eb["epic"])
		}
		assertNearUSD(t, "epic_budget.budget_usd", eb["budget_usd"].(float64), 10)
		assertNearUSD(t, "epic_budget.spent_usd", eb["spent_usd"].(float64), 13)
		assertNearUSD(t, "epic_budget.remaining_usd", eb["remaining_usd"].(float64), 2)

		st, err := evalbudget.Status(tracker, "E")
		if err != nil {
			t.Fatal(err)
		}
		var sawApprove, sawHold, sawSettle bool
		for _, e := range st.Entries {
			if e.Bead == "B" && e.Suite == "over-approve" {
				switch e.Kind {
				case evalbudget.KindApprove:
					sawApprove = true
				case evalbudget.KindHold:
					sawHold = true
				case evalbudget.KindSettle:
					sawSettle = true
				}
			}
		}
		if !sawApprove || !sawHold || !sawSettle {
			t.Fatalf("entries for B/over-approve: approve=%v hold=%v settle=%v; entries=%+v", sawApprove, sawHold, sawSettle, st.Entries)
		}
		assertNearUSD(t, "HeldUSD", st.HeldUSD, 0)
	})

	t.Run("decline exits 2 without calling runner, creating records, or holding", func(t *testing.T) {
		tracker := newTracker(t)
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "over-decline", 1, true)
		t.Setenv(worker.EnvRun, "B")
		journalPath := filepath.Join(stateDir, "runs", "B", "journal.jsonl")

		qCh := answerJournalQuestionAsync(journalPath, "B", "decline")
		code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run", "--model", "acme/m")
		if q := <-qCh; q.err != nil {
			t.Fatal(q.err)
		}
		if code != exitUsage || out != "" {
			t.Fatalf("declined run: code=%d out=%q err=%q; want exit %d", code, out, errs, exitUsage)
		}
		if !strings.Contains(errs, "lotan skill eval budget --epic E --set <usd>") {
			t.Fatalf("stderr = %q, want budget command hint", errs)
		}
		if runner.calls.Load() != 0 {
			t.Fatalf("runner calls = %d, want 0", runner.calls.Load())
		}
		if _, err := os.Stat(filepath.Join(suite, "skills", "demo", "records")); err == nil {
			t.Fatal("declined run created records/")
		}
		st, err := evalbudget.Status(tracker, "E")
		if err != nil {
			t.Fatal(err)
		}
		assertNearUSD(t, "HeldUSD", st.HeldUSD, 0)
		assertNearUSD(t, "SpentUSD", st.SpentUSD, 8)
	})

	t.Run("without LOTAN_RUN journal refuses exit 2 with no question and no spend", func(t *testing.T) {
		tracker := newTracker(t)
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "over-nojournal", 1, true)
		code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run", "--model", "acme/m", "--bead", "B")
		if code != exitUsage || out != "" {
			t.Fatalf("no-journal run: code=%d out=%q err=%q; want exit %d", code, out, errs, exitUsage)
		}
		if !strings.Contains(errs, "lotan skill eval budget --epic E --set <usd>") {
			t.Fatalf("stderr = %q, want budget command hint", errs)
		}
		if runner.calls.Load() != 0 {
			t.Fatalf("runner calls = %d, want 0", runner.calls.Load())
		}
		if _, err := os.Stat(filepath.Join(stateDir, "runs", "B", "journal.jsonl")); err == nil {
			t.Fatal("no-journal run wrote a journal file")
		}
		if _, err := os.Stat(filepath.Join(suite, "skills", "demo", "records")); err == nil {
			t.Fatal("no-journal run created records/")
		}
	})

	t.Run("unknown estimate under exhausted budget approves deficit plus max-cost and holds", func(t *testing.T) {
		tracker := beads.NewFake()
		tracker.Records["E-unk"] = beads.Bead("E-unk", "Epic", beads.WithField("issue_type", "epic"))
		tracker.Records["B-unk"] = beads.Bead("B-unk", "Child", beads.WithField("parent", "E-unk"))
		if err := evalbudget.SetBudget(tracker, "E-unk", 10); err != nil {
			t.Fatal(err)
		}
		h, err := evalbudget.Hold(tracker, "E-unk", "B-prior", "prior-suite", 12)
		if err != nil {
			t.Fatal(err)
		}
		if err := evalbudget.Settle(tracker, "E-unk", h, "B-prior", "prior-suite", 12); err != nil {
			t.Fatal(err)
		}
		// Unpriced model produces est.Known == false; remaining is -$2.00.
		runner := &budgetTestRunner{provider: "unpriced", model: "m", inputTokens: 1_000, outputTokens: 500}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		suite := prepareDemoSuite(t, repo, "over-unknown", 1, true)
		t.Setenv(worker.EnvRun, "B-unk")
		journalPath := filepath.Join(stateDir, "runs", "B-unk", "journal.jsonl")

		qCh := answerJournalQuestionAsync(journalPath, "B-unk", "approve")
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite,
			"--approve-model-run", "--model", "unpriced/m", "--max-cost-usd", "7")
		q := <-qCh
		if q.err != nil {
			t.Fatal(q.err)
		}
		if !q.adminOnly {
			t.Errorf("question admin_only = false, want true")
		}
		for _, want := range []string{"Epic E-unk eval budget", "over-unknown", "estimated unknown"} {
			if !strings.Contains(q.text, want) {
				t.Errorf("question %q missing %q", q.text, want)
			}
		}
		// Unpriced model with a positive cap halts after trial 1 with budget_exceeded (exitLintFindings)
		// and settles the hold.
		if code != exitLintFindings {
			t.Fatalf("unknown-estimate approved run: code=%d out=%q err=%q; want exit %d", code, out, errs, exitLintFindings)
		}
		if doc := decode(t, out); doc["estimate_basis"] != "unknown" {
			t.Fatalf("estimate_basis = %v, want unknown", doc["estimate_basis"])
		}
		st, err := evalbudget.Status(tracker, "E-unk")
		if err != nil {
			t.Fatal(err)
		}
		var approveUSD, holdUSD float64
		var sawApprove, sawHold, sawSettle bool
		for _, e := range st.Entries {
			if e.Bead == "B-unk" && e.Suite == "over-unknown" {
				switch e.Kind {
				case evalbudget.KindApprove:
					sawApprove, approveUSD = true, e.USD
				case evalbudget.KindHold:
					sawHold, holdUSD = true, e.USD
				case evalbudget.KindSettle:
					sawSettle = true
				}
			}
		}
		if !sawApprove || !sawHold || !sawSettle {
			t.Fatalf("entries for B-unk/over-unknown: approve=%v hold=%v settle=%v; entries=%+v", sawApprove, sawHold, sawSettle, st.Entries)
		}
		// Remaining was -$2.00 with max-cost $7.00 -> approve $9.00 (deficit + cap), hold $7.00.
		assertNearUSD(t, "approveUSD", approveUSD, 9)
		assertNearUSD(t, "holdUSD", holdUSD, 7)
		assertNearUSD(t, "HeldUSD", st.HeldUSD, 0)
	})

	t.Run("already overspent epic approves deficit plus estimate so cap covers estimate", func(t *testing.T) {
		tracker := beads.NewFake()
		tracker.Records["E-neg"] = beads.Bead("E-neg", "Epic", beads.WithField("issue_type", "epic"))
		tracker.Records["B-neg"] = beads.Bead("B-neg", "Child", beads.WithField("parent", "E-neg"))
		if err := evalbudget.SetBudget(tracker, "E-neg", 10); err != nil {
			t.Fatal(err)
		}
		// Settle $10.30 against a $10.00 budget -> remaining is -$0.30.
		h, err := evalbudget.Hold(tracker, "E-neg", "B-prior", "prior-suite", 10.3)
		if err != nil {
			t.Fatal(err)
		}
		if err := evalbudget.Settle(tracker, "E-neg", h, "B-prior", "prior-suite", 10.3); err != nil {
			t.Fatal(err)
		}

		// Seed $5.00/trial (30_000 input = $3 + 10_000 output = $2) -> 2-trial suite estimates $10.00.
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 30_000, outputTokens: 10_000}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		// Run actual trials at $4.90/trial ($9.80 total): completes under cap=$10.00,
		// would be cut off under the buggy cap=$9.70 (remaining -0.3 + approve 10.0).
		runner.inputTokens = 29_000
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "over-neg", 1, true)
		t.Setenv(worker.EnvRun, "B-neg")
		journalPath := filepath.Join(stateDir, "runs", "B-neg", "journal.jsonl")

		qCh := answerJournalQuestionAsync(journalPath, "B-neg", "approve")
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m")
		if q := <-qCh; q.err != nil {
			t.Fatal(q.err)
		}
		if code != exitOK {
			t.Fatalf("overspent approved run: code=%d out=%q err=%q", code, out, errs)
		}
		doc := decode(t, out)
		estUSD := doc["estimated_cost_usd"].(float64)
		capUSD := doc["max_cost_usd"].(float64)
		assertNearUSD(t, "estimated_cost_usd", estUSD, 10)
		if capUSD < estUSD {
			t.Fatalf("max_cost_usd = %.4f < estimated_cost_usd %.4f", capUSD, estUSD)
		}
		assertNearUSD(t, "max_cost_usd", capUSD, 10)

		st, err := evalbudget.Status(tracker, "E-neg")
		if err != nil {
			t.Fatal(err)
		}
		var approveUSD float64
		var sawApprove bool
		for _, e := range st.Entries {
			if e.Bead == "B-neg" && e.Suite == "over-neg" && e.Kind == evalbudget.KindApprove {
				sawApprove, approveUSD = true, e.USD
			}
		}
		if !sawApprove {
			t.Fatalf("missing approve entry for B-neg/over-neg; entries=%+v", st.Entries)
		}
		assertNearUSD(t, "approveUSD", approveUSD, 10.3)
		assertNearUSD(t, "HeldUSD", st.HeldUSD, 0)
	})
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` enforces an epic eval budget
func TestSkillEvalRunEpicBudgetWithinAndCapTightening(t *testing.T) {
	tracker := beads.NewFake()
	tracker.Records["E"] = beads.Bead("E", "Epic", beads.WithField("issue_type", "epic"))
	tracker.Records["B1"] = beads.Bead("B1", "Child 1", beads.WithField("parent", "E"))
	tracker.Records["B2"] = beads.Bead("B2", "Child 2", beads.WithField("parent", "E"))
	if err := evalbudget.SetBudget(tracker, "E", 10); err != nil {
		t.Fatal(err)
	}

	// B1 runs within budget: 2 trials * $2.50 = $5.00. No question asked.
	runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
	repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
	suite1 := prepareDemoSuite(t, repo, "within-b1", 1, true)
	code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite1, "--approve-model-run", "--model", "acme/m", "--bead", "B1")
	if code != exitOK {
		t.Fatalf("B1 run: code=%d out=%q err=%q", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "runs", "B1", "journal.jsonl")); err == nil {
		t.Fatal("within-budget run wrote a journal question")
	}
	doc1 := decode(t, out)
	eb1 := doc1["epic_budget"].(map[string]any)
	assertNearUSD(t, "B1 spent", eb1["spent_usd"].(float64), 5)
	assertNearUSD(t, "B1 remaining", eb1["remaining_usd"].(float64), 5)

	// B2 runs with --max-cost-usd 50 (larger than E's remaining $5.00), 2 cases = 4 trials.
	// Clear the evidence store so the pre-run estimate is the tiny price floor (<= $5.00),
	// and charge $3.00/trial at runtime (20_000 input + 5_000 output = $2 + $1 = $3).
	// Runtime spend stops after trial 2 ($6.00 >= $5.00 remaining epic budget).
	evalEvidenceStore = func(string, bool) string { return t.TempDir() }
	runner.inputTokens, runner.outputTokens = 20_000, 5_000
	runner.calls.Store(0)
	suite2 := prepareDemoSuite(t, repo, "cap-b2", 2, true)
	code, out, errs = runCapture(t, "skill", "eval", "run", "--json", "--plan", suite2, "--approve-model-run",
		"--model", "acme/m", "--max-cost-usd", "50", "--bead", "B2")
	if code != exitLintFindings {
		t.Fatalf("B2 cap-tightened run: code=%d out=%q err=%q; want exit %d", code, out, errs, exitLintFindings)
	}
	if runner.calls.Load() != 2 {
		t.Fatalf("B2 runner calls = %d, want 2 (stopped at remaining epic budget $5)", runner.calls.Load())
	}
	doc2 := decode(t, out)
	if doc2["budget_exceeded"] != true {
		t.Fatalf("B2 budget_exceeded = %v, want true", doc2["budget_exceeded"])
	}
	if reason, _ := doc2["budget_reason"].(string); !strings.Contains(reason, "epic E remaining budget") {
		t.Fatalf("B2 budget_reason = %q, want it to name epic E remaining budget", reason)
	}
	st, err := evalbudget.Status(tracker, "E")
	if err != nil {
		t.Fatal(err)
	}
	assertNearUSD(t, "E total spent after B1+B2", st.SpentUSD, 11)
	assertNearUSD(t, "E held after B2 stop", st.HeldUSD, 0)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` enforces an epic eval budget
func TestSkillEvalRunEpicBudgetNoEpicNoBudgetAndZeroWork(t *testing.T) {
	tracker := beads.NewFake()
	tracker.Records["B-alone"] = beads.Bead("B-alone", "Standalone")
	tracker.Records["E-nobudget"] = beads.Bead("E-nobudget", "Epic no budget", beads.WithField("issue_type", "epic"))
	tracker.Records["B-nobudget"] = beads.Bead("B-nobudget", "Child", beads.WithField("parent", "E-nobudget"))
	tracker.Records["E-zero"] = beads.Bead("E-zero", "Epic zero", beads.WithField("issue_type", "epic"))
	tracker.Records["B-zero"] = beads.Bead("B-zero", "Child", beads.WithField("parent", "E-zero"))
	if err := evalbudget.SetBudget(tracker, "E-zero", 0); err != nil {
		t.Fatal(err)
	}

	runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
	repo, _, _ := setupBudgetEvalEnv(t, tracker, runner)

	t.Run("no epic omits epic_budget", func(t *testing.T) {
		suite := prepareDemoSuite(t, repo, "no-epic", 1, true)
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m", "--bead", "B-alone")
		if code != exitOK {
			t.Fatalf("no-epic run: code=%d err=%q", code, errs)
		}
		if doc := decode(t, out); doc["epic_budget"] != nil {
			t.Fatalf("no-epic run emitted epic_budget: %v", doc["epic_budget"])
		}
	})

	t.Run("epic without budget records spend without enforcing or emitting epic_budget", func(t *testing.T) {
		suite := prepareDemoSuite(t, repo, "no-budget", 1, true)
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m", "--bead", "B-nobudget")
		if code != exitOK {
			t.Fatalf("no-budget run: code=%d err=%q", code, errs)
		}
		if doc := decode(t, out); doc["epic_budget"] != nil {
			t.Fatalf("no-budget run emitted epic_budget: %v", doc["epic_budget"])
		}
		st, err := evalbudget.Status(tracker, "E-nobudget")
		if err != nil {
			t.Fatal(err)
		}
		assertNearUSD(t, "E-nobudget spent", st.SpentUSD, 5)
		assertNearUSD(t, "E-nobudget held", st.HeldUSD, 0)
	})

	t.Run("all-reused suite (0 trials, 0 judgments) skips budget gate and ledger", func(t *testing.T) {
		seedDemoHistory(t, repo)
		suite := prepareDemoSuite(t, repo, "all-reused", 1, false)
		runner.calls.Store(0)
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m", "--bead", "B-zero")
		if code != exitOK {
			t.Fatalf("all-reused run under $0 budget: code=%d out=%q err=%q", code, out, errs)
		}
		if runner.calls.Load() != 0 {
			t.Fatalf("runner calls = %d, want 0", runner.calls.Load())
		}
		st, err := evalbudget.Status(tracker, "E-zero")
		if err != nil {
			t.Fatal(err)
		}
		// Only the initial set-budget entry should exist; no hold or settle.
		if len(st.Entries) != 1 || st.Entries[0].Kind != evalbudget.KindSetBudget {
			t.Fatalf("all-reused run wrote ledger entries: %+v", st.Entries)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` enforces an epic eval budget
func TestSkillEvalBudgetCommandAndGuards(t *testing.T) {
	tracker := beads.NewFake()
	tracker.Records["E"] = beads.Bead("E", "Epic", beads.WithField("issue_type", "epic"))
	tracker.Records["B"] = beads.Bead("B", "Task", beads.WithField("parent", "E"))
	runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
	setupBudgetEvalEnv(t, tracker, runner)

	code, out, errs := runCapture(t, "skill", "eval", "budget", "--epic", "E", "--set", "40", "--json")
	if code != exitOK {
		t.Fatalf("budget --set 40: code=%d err=%q", code, errs)
	}
	doc := decode(t, out)
	if doc["schema"] != evalBudgetSchema || doc["epic"] != "E" || doc["has_budget"] != true {
		t.Fatalf("budget --set doc = %v", doc)
	}
	assertNearUSD(t, "budget_usd", doc["budget_usd"].(float64), 40)

	h, err := evalbudget.Hold(tracker, "E", "B", "s1", 6)
	if err != nil {
		t.Fatal(err)
	}
	if err := evalbudget.Settle(tracker, "E", h, "B", "s1", 6); err != nil {
		t.Fatal(err)
	}

	code, out, errs = runCapture(t, "skill", "eval", "budget", "--epic", "E", "--json")
	if code != exitOK {
		t.Fatalf("budget read: code=%d err=%q", code, errs)
	}
	doc = decode(t, out)
	assertNearUSD(t, "budget_usd", doc["budget_usd"].(float64), 40)
	assertNearUSD(t, "spent_usd", doc["spent_usd"].(float64), 6)
	assertNearUSD(t, "remaining_usd", doc["remaining_usd"].(float64), 34)

	if code, _, errs := runCapture(t, "skill", "eval", "budget", "--epic", "B", "--json"); code != exitUsage || !strings.Contains(errs, "not an epic") {
		t.Fatalf("non-epic budget: code=%d err=%q, want exit %d naming not an epic", code, errs, exitUsage)
	}
	if code, _, _ := runCapture(t, "skill", "eval", "budget", "--epic", "E", "--set", "-1"); code != exitUsage {
		t.Fatalf("negative --set: code=%d, want %d", code, exitUsage)
	}
	if code, _, _ := runCapture(t, "skill", "eval", "run", "--plan", t.TempDir(), "--approve-model-run", "--bead", "../escape"); code != exitUsage {
		t.Fatalf("invalid --bead: code=%d, want %d", code, exitUsage)
	}

	t.Run("LOTAN_QA_PROBE refuses skill eval budget --set but allows read-only", func(t *testing.T) {
		t.Setenv(envQAProbe, "1")
		if code, _, _ := runCapture(t, "skill", "eval", "budget", "--epic", "E", "--set", "99"); code != exitUsage {
			t.Fatalf("probe --set: code=%d, want %d", code, exitUsage)
		}
		st, err := evalbudget.Status(tracker, "E")
		if err != nil {
			t.Fatal(err)
		}
		assertNearUSD(t, "budget unchanged after probe refusal", st.BudgetUSD, 40)
		if code, _, errs := runCapture(t, "skill", "eval", "budget", "--epic", "E", "--json"); code != exitOK {
			t.Fatalf("probe read-only budget: code=%d err=%q, want exit 0", code, errs)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` enforces an epic eval budget
func TestSkillEvalRunEpicBudgetSelfEpic(t *testing.T) {
	newTracker := func(t *testing.T) *beads.Fake {
		t.Helper()
		f := beads.NewFake()
		f.Records["E"] = beads.Bead("E", "Epic", beads.WithField("issue_type", "epic"))
		if err := evalbudget.SetBudget(f, "E", 10); err != nil {
			t.Fatal(err)
		}
		h, err := evalbudget.Hold(f, "E", "B-prior", "prior-suite", 8)
		if err != nil {
			t.Fatal(err)
		}
		if err := evalbudget.Settle(f, "E", h, "B-prior", "prior-suite", 8); err != nil {
			t.Fatal(err)
		}
		return f
	}

	t.Run("LOTAN_RUN=<epic-id> enforces epic budget via admin-only journal question", func(t *testing.T) {
		tracker := newTracker(t)
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
		repo, stateDir, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "epic-env-over", 1, true)
		t.Setenv(worker.EnvRun, "E")
		journalPath := filepath.Join(stateDir, "runs", "E", "journal.jsonl")

		qCh := answerJournalQuestionAsync(journalPath, "E", "approve")
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run", "--model", "acme/m")
		q := <-qCh
		if q.err != nil {
			t.Fatal(q.err)
		}
		if !q.adminOnly {
			t.Errorf("question admin_only = false, want true")
		}
		if !strings.Contains(q.text, "Epic E eval budget") {
			t.Errorf("question %q missing Epic E eval budget", q.text)
		}
		if code != exitOK {
			t.Fatalf("approved epic run: code=%d out=%q err=%q", code, out, errs)
		}
		doc := decode(t, out)
		eb, ok := doc["epic_budget"].(map[string]any)
		if !ok {
			t.Fatalf("missing epic_budget in JSON: %v", doc)
		}
		if eb["epic"] != "E" {
			t.Fatalf("epic_budget.epic = %v, want E", eb["epic"])
		}
		assertNearUSD(t, "epic_budget.spent_usd", eb["spent_usd"].(float64), 13)
		assertNearUSD(t, "epic_budget.remaining_usd", eb["remaining_usd"].(float64), 2)

		st, err := evalbudget.Status(tracker, "E")
		if err != nil {
			t.Fatal(err)
		}
		var sawApprove, sawHold, sawSettle bool
		for _, e := range st.Entries {
			if e.Bead == "E" && e.Suite == "epic-env-over" {
				switch e.Kind {
				case evalbudget.KindApprove:
					sawApprove = true
				case evalbudget.KindHold:
					sawHold = true
				case evalbudget.KindSettle:
					sawSettle = true
				}
			}
		}
		if !sawApprove || !sawHold || !sawSettle {
			t.Fatalf("entries for E/epic-env-over: approve=%v hold=%v settle=%v; entries=%+v", sawApprove, sawHold, sawSettle, st.Entries)
		}
		assertNearUSD(t, "HeldUSD", st.HeldUSD, 0)
	})

	t.Run("--bead <epic-id> enforces epic budget and refuses when over budget without journal", func(t *testing.T) {
		tracker := newTracker(t)
		runner := &budgetTestRunner{provider: "acme", model: "m", inputTokens: 15_000, outputTokens: 5_000}
		repo, _, _ := setupBudgetEvalEnv(t, tracker, runner)
		seedDemoHistory(t, repo)
		runner.calls.Store(0)

		suite := prepareDemoSuite(t, repo, "epic-flag-over", 1, true)
		code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run", "--model", "acme/m", "--bead", "E")
		if code != exitUsage || out != "" {
			t.Fatalf("--bead epic over-budget run: code=%d out=%q err=%q; want exit %d", code, out, errs, exitUsage)
		}
		if !strings.Contains(errs, "lotan skill eval budget --epic E --set <usd>") {
			t.Fatalf("stderr = %q, want budget command hint", errs)
		}
		if runner.calls.Load() != 0 {
			t.Fatalf("runner calls = %d, want 0", runner.calls.Load())
		}
		if _, err := os.Stat(filepath.Join(suite, "skills", "demo", "records")); err == nil {
			t.Fatal("refused run created records/")
		}
	})
}
