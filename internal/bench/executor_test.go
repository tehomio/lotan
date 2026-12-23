package bench_test

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
)

const fixedRef = "0123456789abcdef0123456789abcdef01234567"

// benchFixture writes a host repository with every surface (each carrying a
// REPLY the fake harness echoes), a candidate overlay and a three-task
// dataset: a micro context task with a fixture directory, a persona task with
// a rubric, and a repo-worktree task.
func benchFixture(t *testing.T) (repo, overlay string, d *bench.Dataset) {
	t.Helper()
	repo, overlay, root := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, repo, "AGENTS.md", "REPLY: context-answer\n")
	write(t, repo, ".agents/docs/guide.md", "guide\n")
	write(t, repo, ".lotan/skills/helper.md", "helper source\n")
	write(t, repo, ".agents/skills/helper/SKILL.md", "---\nname: helper\n---\nREPLY: skill-answer\n")
	write(t, repo, ".lotan/personas/mid-engineer.md", "REPLY: persona-answer\n")
	write(t, overlay, "AGENTS.md", "REPLY: context-answer\nREPLY: overlay-answer with a much longer context file\n")

	write(t, root, "bench.toml", manifest+"default_repeats = 2\n")
	write(t, root, "fixtures/ctx-01/input.txt", "input\n")
	write(t, root, "tasks/ctx-01.toml", task("ctx-01", "micro", `dir = "fixtures/ctx-01"`,
		"[expect.outcome]\ncontains = [\"context-answer\"]\n"))
	write(t, root, "tasks/persona-01.toml", `id = "persona-01"
title = "t"
surface = "persona"
tier = "micro"
prompt = "answer the question"
timeout_s = 60
[persona]
name = "mid-engineer"
[expect.outcome]
contains = ["persona-answer"]
[expect.rubric]
pass_threshold = 0.5
[[expect.rubric.criteria]]
id = "correct"
pillar = "outcome"
description = "answers"
weight = 1.0
`)
	write(t, root, "tasks/repo-01.toml", task("repo-01", "repo-worktree", `ref = "`+fixedRef+`"`,
		"[expect.outcome]\ncontains = [\"context-answer\"]\n"))
	d, err := bench.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	return repo, overlay, d
}

// testPrices prices the fixture binding so cost assertions do not depend on
// the shipped price table.
var testPrices = pricing.PriceTable{Version: "test", Currency: "USD", Prices: []pricing.Price{
	{Provider: "anthropic", Model: "anthropic/claude-sonnet-5-5", Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 4},
}}

func execOpts(repo string, h *fakeHarness) bench.ExecOptions {
	return bench.ExecOptions{
		Prices:          &testPrices,
		ApproveModelRun: true, Runner: h, RepoRoot: repo, Parallel: 3, RunID: "run-1",
		Binding:    bench.ModelBinding{Tier: "balanced", Provider: "anthropic", Model: "anthropic/claude-sonnet-5-5", Thinking: "high"},
		JudgeModel: "anthropic/judge",
		Now:        func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
	}
}

func TestExecuteMountsEachArmsSurfacesOnly(t *testing.T) {
	repo, overlay, d := benchFixture(t)
	m, err := bench.Ablation4().WithCandidate(overlay)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHarness{}
	run, err := bench.Execute(context.Background(), d, m, execOpts(repo, h))
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Trials) != 3*2*5 {
		t.Fatalf("trials = %d, want 30", len(run.Trials))
	}
	calls := h.trials()
	for _, tr := range run.Trials {
		c, ok := calls[tr.TrialID]
		if !ok {
			t.Fatalf("trial %s never ran", tr.TrialID)
		}
		s := c.Spec
		if s.Model != "anthropic/claude-sonnet-5-5" || s.Thinking != "high" {
			t.Errorf("%s/%s: model %q thinking %q", tr.Arm, tr.TaskID, s.Model, s.Thinking)
		}
		if !evalcore.TrialIDRE.MatchString(s.ID) || strings.Contains(s.Prompt, tr.Arm) {
			t.Errorf("%s: trial is not blind: id %q prompt %q", tr.Arm, s.ID, s.Prompt)
		}
		_, hasContext := c.Seen["AGENTS.md"]
		_, hasDocs := c.Seen[".agents/docs/guide.md"]
		_, hasSkillSrc := c.Seen[".lotan/skills/helper.md"]
		withContext := tr.Arm == bench.ArmContextOnly || tr.Arm == bench.ArmFullBaseline || tr.Arm == bench.ArmCandidate
		withSkills := tr.Arm == bench.ArmSkillsOnly || tr.Arm == bench.ArmFullBaseline || tr.Arm == bench.ArmCandidate
		withPersona := tr.TaskID == "persona-01" && (tr.Arm == bench.ArmFullBaseline || tr.Arm == bench.ArmCandidate)
		if hasContext != withContext || hasDocs != withContext || s.Mount == nil || s.Mount.AllowContextDiscovery != withContext {
			t.Errorf("%s/%s: context seeded %v/%v, discovery %+v; want %v", tr.Arm, tr.TaskID, hasContext, hasDocs, s.Mount, withContext)
		}
		if hasSkillSrc != withSkills || (len(s.Catalog) == 1) != withSkills {
			t.Errorf("%s/%s: skill sources %v, catalog %v; want %v", tr.Arm, tr.TaskID, hasSkillSrc, s.Catalog, withSkills)
		}
		if (s.AppendSystemPromptFile != "") != withPersona {
			t.Errorf("%s/%s: persona prompt %q; want mounted %v", tr.Arm, tr.TaskID, s.AppendSystemPromptFile, withPersona)
		}
		if tr.Arm == bench.ArmCandidate && !strings.Contains(c.Seen["AGENTS.md"], "overlay-answer") {
			t.Errorf("candidate/%s: overlay did not replace AGENTS.md: %q", tr.TaskID, c.Seen["AGENTS.md"])
		}
		switch tr.TaskID {
		case "repo-01":
			wt := s.Worktree
			if wt == nil || wt.Ref != fixedRef || !slices.Contains(wt.StripPaths, "AGENTS.md") ||
				!slices.Contains(wt.StripPaths, ".agents/skills") || !slices.Contains(wt.StripPaths, ".lotan/personas") {
				t.Errorf("%s/repo-01: worktree fixture %+v must pin the ref and strip every surface", tr.Arm, wt)
			}
		case "ctx-01":
			if s.Worktree != nil || c.Seen["input.txt"] != "input\n" {
				t.Errorf("%s/ctx-01: micro fixture not seeded: worktree %+v", tr.Arm, s.Worktree)
			}
		}
	}
}

func TestExecuteGradesJudgesBlindlyPricesAndDecides(t *testing.T) {
	repo, overlay, d := benchFixture(t)
	m, err := bench.Ablation4().WithCandidate(overlay)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHarness{}
	run, err := bench.Execute(context.Background(), d, m, execOpts(repo, h))
	if err != nil {
		t.Fatal(err)
	}

	judges := h.judges()
	if len(judges) != 5*2 {
		t.Fatalf("judge calls = %d, want one per valid persona-01 trial (10)", len(judges))
	}
	for _, j := range judges {
		s := j.Spec
		if s.Model != "anthropic/judge" || s.Catalog != nil || s.AppendSystemPromptFile != "" || s.Mount != nil || len(s.Fixtures) != 0 {
			t.Errorf("judge run carries more than its model: %+v", s)
		}
		for _, leak := range append(m.ArmNames(), "claude-sonnet", "mid-engineer") {
			if strings.Contains(s.Prompt, leak) {
				t.Errorf("judge prompt leaks %q", leak)
			}
		}
	}
	if len(run.Judgments) != 10 {
		t.Errorf("judgments = %d, want 10", len(run.Judgments))
	}

	got := map[string]bench.ArmSummary{}
	for _, a := range run.Arms {
		got[a.Arm] = a
	}
	want := map[string]float64{bench.ArmBare: 0, bench.ArmContextOnly: 4.0 / 6, bench.ArmSkillsOnly: 0,
		bench.ArmFullBaseline: 1, bench.ArmCandidate: 1}
	for arm, rate := range want {
		a := got[arm]
		if a.Trials != 6 || a.Valid != 6 || evalcore.Sign(a.PassRate-rate) != 0 {
			t.Errorf("%s: %d/%d valid, pass rate %v; want 6/6 at %v", arm, a.Valid, a.Trials, a.PassRate, rate)
		}
		if ci := evalcore.Wilson(a.Valid, a.Passed); a.WilsonLo != ci[0] || a.WilsonHi != ci[1] {
			t.Errorf("%s: Wilson [%v, %v], want %v", arm, a.WilsonLo, a.WilsonHi, ci)
		}
		if !a.USDKnown || a.MeanUSD <= 0 || a.MeanCacheHitRatio != 0.5 {
			t.Errorf("%s: USD %v (known %v), cache %v", arm, a.MeanUSD, a.USDKnown, a.MeanCacheHitRatio)
		}
	}
	if c := got[bench.ArmContextOnly]; evalcore.Sign(c.PassPowK-(2.0/3)) != 0 || evalcore.Sign(c.PassAtK-(2.0/3)) != 0 {
		t.Errorf("context-only pass@k %v pass^k %v; want 2/3 (two of three tasks always pass)", c.PassAtK, c.PassPowK)
	}
	if p := bench.ParetoArms(run.Arms); !slices.Equal(p, []string{bench.ArmBare, bench.ArmContextOnly, bench.ArmFullBaseline}) {
		t.Errorf("pareto = %v", p)
	}
	// The candidate passes no more often than full-baseline but carries a
	// longer context file.
	if run.Verdict != evalcore.VerdictReject || !strings.Contains(run.VerdictReason, "zero pass-rate lift") {
		t.Errorf("verdict %s: %s", run.Verdict, run.VerdictReason)
	}
	if run.Harness != "fake" || run.Tier != "balanced" || run.Status != bench.RunComplete || run.Repeats != 2 {
		t.Errorf("run header %+v", run.RunRecord)
	}

	st, _ := openStore(t)
	if err := st.SaveRun(context.Background(), run); err != nil {
		t.Fatalf("executed run does not store: %v", err)
	}
	if _, err := bench.NewSnapshot(run, "golden-1"); err != nil {
		t.Fatalf("executed run does not snapshot: %v", err)
	}
}

func TestExecuteRefusesBeforeStartingAnything(t *testing.T) {
	repo, _, d := benchFixture(t)
	cases := map[string]func(*bench.ExecOptions, *bench.Matrix){
		"no approval":     func(o *bench.ExecOptions, _ *bench.Matrix) { o.ApproveModelRun = false },
		"no model":        func(o *bench.ExecOptions, _ *bench.Matrix) { o.Binding = bench.ModelBinding{} },
		"missing persona": func(o *bench.ExecOptions, _ *bench.Matrix) { o.RepoRoot = t.TempDir() },
		"missing overlay": func(_ *bench.ExecOptions, m *bench.Matrix) { *m, _ = m.WithCandidate(t.TempDir() + "/nope") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := &fakeHarness{}
			o, m := execOpts(repo, h), bench.Ablation4()
			mutate(&o, &m)
			if _, err := bench.Execute(context.Background(), d, m, o); !errors.Is(err, evalcore.ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if h.count() != 0 {
				t.Errorf("%d harness calls after a refusal", h.count())
			}
		})
	}
}

func TestExecuteRecordsCancelledTrialsMissingAndRunsMore(t *testing.T) {
	repo, _, d := benchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &fakeHarness{}
	run, err := bench.Execute(ctx, d, bench.Ablation4(), execOpts(repo, h))
	if err != nil {
		t.Fatal(err)
	}
	if h.count() != 0 || run.Status != bench.RunCancelled || run.Verdict != evalcore.VerdictRunMore {
		t.Fatalf("calls %d, status %s, verdict %s", h.count(), run.Status, run.Verdict)
	}
	for _, tr := range run.Trials {
		if tr.Status != evalcore.StatusMissing || tr.Passed {
			t.Fatalf("trial %+v should be missing", tr)
		}
	}
}

type preflightHarness struct {
	*fakeHarness
	version       string
	preflightErr  error
	preflightCall int
	graderTools   []string
	runErr        error
}

func (p *preflightHarness) HarnessVersion() string { return p.version }

func (p *preflightHarness) Preflight(_ context.Context, tools []string) error {
	p.preflightCall++
	p.graderTools = append([]string(nil), tools...)
	return p.preflightErr
}

func (p *preflightHarness) Run(ctx context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	if p.runErr != nil {
		return evalcore.TrialOutput{}, p.runErr
	}
	return p.fakeHarness.Run(ctx, spec)
}

func TestExecutePreflightRefusalStopsBeforeTrials(t *testing.T) {
	repo, _, d := benchFixture(t)
	d.Tasks[0].Expect.Outcome.CodeGraders = []bench.CodeGrader{
		{ID: "g1", Command: []string{"go", "test", "./..."}},
		{ID: "g2", Command: []string{"go", "vet", "./..."}},
		{ID: "g3", Command: []string{"buf", "lint"}},
	}
	h := &preflightHarness{
		fakeHarness:  &fakeHarness{},
		preflightErr: evalcore.Refusef("sandbox unavailable"),
	}
	opts := execOpts(repo, h.fakeHarness)
	opts.Runner = h
	_, err := bench.Execute(context.Background(), d, bench.Ablation4(), opts)
	if !errors.Is(err, evalcore.ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if h.preflightCall != 1 || h.count() != 0 {
		t.Fatalf("preflight calls=%d, trial calls=%d, want 1 and 0", h.preflightCall, h.count())
	}
	if got := strings.Join(h.graderTools, ","); got != "go,buf" {
		t.Fatalf("graderTools = %q, want %q", got, "go,buf")
	}
}

func TestExecuteWiresVersionBlockedPathsJudgeModelAndPillarPass(t *testing.T) {
	repo, _, d := benchFixture(t)
	d.Manifest.DefaultJudgeModel = "anthropic/claude-sonnet-5-6"
	// Set efficiency max_wall_ms = 1 (fakeHarness reports WallMS: 10) and skill_read = true
	// on the micro task so we verify PillarPass splits quality from efficiency and skips
	// skill_read on arms without skills.
	skillReadTrue := true
	maxWall := int64(1)
	d.Tasks[0].Expect.Process = &bench.Process{SkillRead: &skillReadTrue}
	d.Tasks[0].Expect.Efficiency = &bench.Efficiency{MaxWallMS: &maxWall}
	d.Tasks[0].Expect.Outcome.Contains = nil // allow bare to pass quality on task 0

	h := &preflightHarness{fakeHarness: &fakeHarness{}, version: "1.11.0"}
	opts := execOpts(repo, h.fakeHarness)
	opts.Runner = h
	opts.JudgeModel = ""
	run, err := bench.Execute(context.Background(), d, bench.Ablation4(), opts)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.HarnessVersion != "1.11.0" {
		t.Errorf("HarnessVersion = %q, want 1.11.0", run.HarnessVersion)
	}
	absRepo, _ := filepath.Abs(repo)
	for id, call := range h.trials() {
		if !slices.Contains(call.Spec.BlockedReadPaths, absRepo) {
			t.Errorf("trial %s BlockedReadPaths = %v, want %q", id, call.Spec.BlockedReadPaths, absRepo)
		}
	}
	judges := h.judges()
	if len(judges) == 0 {
		t.Fatal("expected judge calls")
	}
	for _, j := range judges {
		if j.Spec.Model != "anthropic/claude-sonnet-5-6" {
			t.Errorf("judge model = %q, want manifest default_judge_model", j.Spec.Model)
		}
	}
	var checkedBare bool
	for _, tr := range run.Trials {
		if tr.TaskID == d.Tasks[0].ID && tr.Arm == bench.ArmBare {
			checkedBare = true
			if !tr.Passed || tr.EfficiencyPassed {
				t.Errorf("bare trial on efficiency-failing task: Passed=%v EfficiencyPassed=%v, want true/false", tr.Passed, tr.EfficiencyPassed)
			}
		}
	}
	if !checkedBare {
		t.Fatal("missing bare trial for task 0")
	}

	// Explicit --judge-model overrides Manifest.DefaultJudgeModel.
	h2 := &preflightHarness{fakeHarness: &fakeHarness{}, version: "1.11.0"}
	opts2 := execOpts(repo, h2.fakeHarness)
	opts2.Runner = h2
	opts2.JudgeModel = "anthropic/claude-opus-5-6"
	if _, err := bench.Execute(context.Background(), d, bench.Ablation4(), opts2); err != nil {
		t.Fatalf("Execute with explicit JudgeModel: %v", err)
	}
	for _, j := range h2.judges() {
		if j.Spec.Model != "anthropic/claude-opus-5-6" {
			t.Errorf("judge model = %q, want explicit override", j.Spec.Model)
		}
	}

	// Runner error populates TrialRecord.Error.
	h3 := &preflightHarness{fakeHarness: &fakeHarness{}, runErr: errors.New("boom-stderr")}
	opts3 := execOpts(repo, h3.fakeHarness)
	opts3.Runner = h3
	run3, err := bench.Execute(context.Background(), d, bench.Ablation4(), opts3)
	if err != nil {
		t.Fatalf("Execute with runner error: %v", err)
	}
	for _, tr := range run3.Trials {
		if tr.Status != evalcore.StatusInvalid || !strings.Contains(tr.Error, "boom-stderr") {
			t.Errorf("invalid trial %s: status=%s error=%q, want invalid with boom-stderr", tr.TrialID, tr.Status, tr.Error)
		}
	}
}

func TestExecuteTaskFilterAndFailClosedMaxCostUSD(t *testing.T) {
	repo, _, d := benchFixture(t)
	twoArm := bench.Matrix{Name: "pair", Arms: []bench.Arm{
		{Name: bench.ArmBare},
		{Name: bench.ArmFullBaseline, Context: true, Skills: true, Persona: true},
	}}

	t.Run("TaskFilter runs only selected tasks and refuses unknown IDs", func(t *testing.T) {
		h := &fakeHarness{}
		opts := execOpts(repo, h)
		opts.Repeats = 1
		opts.TaskFilter = []string{"ctx-01"}
		run, err := bench.Execute(context.Background(), d, twoArm, opts)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if len(run.Trials) != 2 {
			t.Fatalf("trials = %d, want 2 (1 task * 2 arms * 1 repeat)", len(run.Trials))
		}
		for _, tr := range run.Trials {
			if tr.TaskID != "ctx-01" {
				t.Errorf("unexpected task %q in filtered run", tr.TaskID)
			}
		}

		opts.TaskFilter = []string{"nonexistent-task"}
		if _, err := bench.Execute(context.Background(), d, twoArm, opts); !errors.Is(err, evalcore.ErrRefused) {
			t.Fatalf("unknown TaskFilter err = %v, want ErrRefused", err)
		}
	})

	t.Run("MaxCostUSD refuses invalid caps", func(t *testing.T) {
		for _, bad := range []float64{-1, math.NaN(), math.Inf(1)} {
			h := &fakeHarness{}
			opts := execOpts(repo, h)
			opts.MaxCostUSD = bad
			if _, err := bench.Execute(context.Background(), d, twoArm, opts); !errors.Is(err, evalcore.ErrRefused) {
				t.Errorf("MaxCostUSD=%v err = %v, want ErrRefused", bad, err)
			}
		}
	})

	t.Run("MaxCostUSD halts unstarted trials when cap is reached", func(t *testing.T) {
		h := &fakeHarness{}
		opts := execOpts(repo, h)
		opts.Repeats = 2
		opts.Parallel = 1
		opts.TaskFilter = []string{"ctx-01", "repo-01"} // 2 tasks * 2 arms * 2 repeats = 8 trials
		// Each fakeHarness trial has Input=100+len, Output=50 at $1/M in, $2/M out -> ~$0.0002.
		// Setting MaxCostUSD very small guarantees the first completed trial trips the cap.
		opts.MaxCostUSD = 0.00001
		run, err := bench.Execute(context.Background(), d, twoArm, opts)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if run.Status != bench.RunBudgetExceeded {
			t.Fatalf("status = %q, want %q", run.Status, bench.RunBudgetExceeded)
		}
		if h.count() >= 8 {
			t.Fatalf("started %d trials, expected unstarted trials to be halted", h.count())
		}
		var missing int
		for _, tr := range run.Trials {
			if tr.Status == evalcore.StatusMissing {
				missing++
			}
		}
		if missing == 0 {
			t.Fatal("expected missing trials after budget halt")
		}
	})

	t.Run("MaxCostUSD fails closed on unpriced model", func(t *testing.T) {
		h := &fakeHarness{}
		opts := execOpts(repo, h)
		opts.Repeats = 1
		opts.Parallel = 1
		opts.TaskFilter = []string{"ctx-01", "repo-01"} // 4 trials
		opts.Prices = &pricing.PriceTable{Version: "empty", Currency: "USD"}
		opts.MaxCostUSD = 10.0
		run, err := bench.Execute(context.Background(), d, twoArm, opts)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if run.Status != bench.RunBudgetExceeded {
			t.Fatalf("status = %q, want %q", run.Status, bench.RunBudgetExceeded)
		}
		if h.count() != 1 {
			t.Fatalf("started %d trials, want 1 (fail closed on first unpriced trial)", h.count())
		}
		if !strings.Contains(run.VerdictReason, "no price for model") {
			t.Errorf("verdict reason = %q, want unpriced-model explanation", run.VerdictReason)
		}
	})
}
