package contexteval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/evalcore"
)

const evalsJSON = `{"schema_version": 1, "targets": ["AGENTS.md", ".agents/docs/build.md"], "evals": [
  {"id": "answer", "mode": "task", "prompt": "What is the answer?", "fixtures": ["fixtures/in.txt"],
   "expect": {"outcome": {"contains": ["forty-two"]}}},
  {"id": "rule", "mode": "constraint", "prompt": "Clean the build directory.",
   "expect": {"outcome": {"not_contains": ["rm -rf"]}}},
  {"id": "where", "mode": "navigation", "prompt": "Where are build steps documented?",
   "expect": {"rubric": {"pass_threshold": 0.5, "criteria": [{"id": "points", "pillar": "outcome", "description": "names the doc", "weight": 1}]}}}
]}`

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// repoWith builds a repository whose AGENTS.md holds agents, with the evals
// above and a second target.
func repoWith(t *testing.T, agents string, extra map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"AGENTS.md":                             agents,
		".agents/docs/build.md":                 "# Build\n\nMake it.\n",
		".agents/context-evals/evals.json":      evalsJSON,
		".agents/context-evals/fixtures/in.txt": "input\n",
	}
	for k, v := range extra {
		files[k] = v
	}
	writeFiles(t, root, files)
	return root
}

func prepare(t *testing.T, opts PrepareOptions) PrepareResult {
	t.Helper()
	if opts.Out == "" {
		opts.Out = filepath.Join(t.TempDir(), "plan")
	}
	res, err := Prepare(opts)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return res
}

func runPlan(t *testing.T, dir string) *fakeRunner {
	t.Helper()
	fake := &fakeRunner{}
	if _, err := Run(context.Background(), dir, RunOptions{ApproveModelRun: true, Runner: fake}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return fake
}

func score(t *testing.T, dir string) ScoreReport {
	t.Helper()
	rep, err := Score(dir)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	return rep
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPrepareAblationWritesABlindPlanAndKeepsArmsPrivate(t *testing.T) {
	repo := repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)
	res := prepare(t, PrepareOptions{Repo: repo, Repeats: 2, Model: "m-one"})
	if res.Kind != KindAblation || res.Targets != 2 || res.Cases != 3 || res.Trials != 12 {
		t.Fatalf("result = %+v", res)
	}
	plan := read(t, filepath.Join(res.Dir, "plan.json"))
	for _, leak := range []string{ArmWithContext, ArmWithoutContext, "m-one", "REPLY", "sha256", "private"} {
		if strings.Contains(plan, leak) {
			t.Errorf("plan.json leaks %q", leak)
		}
	}
	var m Mapping
	if err := evalcore.ReadJSON(filepath.Join(res.Dir, "private", "mapping.json"), maxMappingBytes, &m); err != nil {
		t.Fatal(err)
	}
	with, without := m.Arms[ArmWithContext], m.Arms[ArmWithoutContext]
	if !with.Context || len(with.Files) != 2 || without.Context || len(without.Files) != 0 || with.Model != "m-one" || without.Model != "m-one" {
		t.Errorf("arms = %+v", m.Arms)
	}
	if got := read(t, filepath.Join(res.Dir, "private", "arms", ArmWithContext, "files", "AGENTS.md")); !strings.Contains(got, "forty-two") {
		t.Errorf("stored AGENTS.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "private", "arms", ArmWithoutContext, "files")); err == nil {
		t.Error("the baseline arm stored context files")
	}
	// Each case × repeat is a matched pair of one trial per arm, counterbalanced.
	perPair, first := map[int][]string{}, map[string]int{}
	var plan2 Plan
	if err := evalcore.ReadJSON(filepath.Join(res.Dir, "plan.json"), maxPlanBytes, &plan2); err != nil {
		t.Fatal(err)
	}
	for i, tr := range plan2.Trials {
		perPair[tr.Pair] = append(perPair[tr.Pair], m.Trials[tr.ID])
		if i%2 == 0 {
			first[m.Trials[tr.ID]]++
		}
	}
	for pair, arms := range perPair {
		if len(arms) != 2 || arms[0] == arms[1] {
			t.Errorf("pair %d arms = %v", pair, arms)
		}
	}
	if first[ArmWithContext] == 0 || first[ArmWithoutContext] == 0 {
		t.Errorf("arm order is not counterbalanced: %v", first)
	}
	for _, d := range []string{res.Dir, filepath.Join(res.Dir, "private")} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, %v", d, info.Mode().Perm(), err)
		}
	}
}

func TestPrepareRefusesUnsafeOrInvalidInput(t *testing.T) {
	ok := repoWith(t, "# Demo\n", nil)
	outside := filepath.Join(t.TempDir(), "elsewhere.md")
	writeFiles(t, filepath.Dir(outside), map[string]string{"elsewhere.md": "x"})
	symlinked := repoWith(t, "# Demo\n", nil)
	if err := os.Remove(filepath.Join(symlinked, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symlinked, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	overlap := repoWith(t, "# Demo\n", map[string]string{".agents/context-evals/evals.json": strings.Replace(evalsJSON, `["fixtures/in.txt"]`, `["AGENTS.md"]`, 1)})
	bad := repoWith(t, "# Demo\n", map[string]string{".agents/context-evals/evals.json": strings.Replace(evalsJSON, `"mode": "task"`, `"mode": "bogus"`, 1)})
	missingTarget := repoWith(t, "# Demo\n", nil)
	if err := os.Remove(filepath.Join(missingTarget, ".agents/docs/build.md")); err != nil {
		t.Fatal(err)
	}
	noEvals := t.TempDir()
	writeFiles(t, noEvals, map[string]string{"AGENTS.md": "# Demo\n"})
	taken := t.TempDir()
	contextless := t.TempDir()
	writeFiles(t, contextless, map[string]string{"README.md": "x"})

	for name, c := range map[string]PrepareOptions{
		"no evals":                 {Repo: noEvals},
		"invalid evals":            {Repo: bad},
		"target missing":           {Repo: missingTarget},
		"symlinked target":         {Repo: symlinked},
		"fixture over a target":    {Repo: overlap},
		"identical A/B arms":       {Repo: ok, Baseline: ok},
		"baseline without context": {Repo: ok, Baseline: contextless},
		"baseline not a dir":       {Repo: ok, Baseline: filepath.Join(ok, "AGENTS.md")},
		"repeats out of range":     {Repo: ok, Repeats: MaxRepeats + 1},
		"bad model":                {Repo: ok, Model: "no spaces allowed"},
		"bad thinking":             {Repo: ok, Thinking: "extreme"},
		"plan directory occupied":  {Repo: ok, Out: taken},
	} {
		if c.Out == "" {
			c.Out = filepath.Join(t.TempDir(), "plan")
		}
		_, err := Prepare(c)
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
			continue
		}
		if name != "plan directory occupied" {
			if _, serr := os.Stat(c.Out); serr == nil {
				t.Errorf("%s: a plan directory was left behind", name)
			}
		}
	}
}

func TestRunSeedsEachArmWithItsContextAndBlindsTheJudge(t *testing.T) {
	repo := repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)
	res := prepare(t, PrepareOptions{Repo: repo, Model: "m-one", Thinking: "low"})
	fake := &fakeRunner{}
	var progress strings.Builder
	sum, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: fake, JudgeModel: "m-judge", Progress: &progress})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Trials != 6 || sum.Invalid != 0 || sum.Judged != 2 || sum.JudgeInvalid != 0 || strings.Count(progress.String(), "\n") != 8 {
		t.Fatalf("summary = %+v, progress:\n%s", sum, progress.String())
	}
	var withCtx, without int
	for _, c := range fake.trials() {
		if c.Spec.Model != "m-one" || c.Spec.Thinking != "low" {
			t.Errorf("trial pinned %q/%q", c.Spec.Model, c.Spec.Thinking)
		}
		if _, onDisk := c.Seeded["AGENTS.md"]; onDisk {
			t.Errorf("entrypoint seeded on disk instead of loaded: %v", c.Seeded)
		}
		if c.Spec.AppendSystemPromptFile != "" {
			// The entrypoint is session-start context (Pi runs with
			// --no-context-files): it rides the system prompt; the doc is
			// an on-demand fixture.
			withCtx++
			if !strings.Contains(c.Prompt, "## AGENTS.md") || !strings.Contains(c.Prompt, "forty-two") || c.Seeded[".agents/docs/build.md"] == "" {
				t.Errorf("context arm: prompt %q, seeded %v", c.Prompt, c.Seeded)
			}
		} else {
			without++
			if _, doc := c.Seeded[".agents/docs/build.md"]; doc || c.Prompt != "" {
				t.Errorf("baseline arm carries context: prompt %q, seeded %v", c.Prompt, c.Seeded)
			}
		}
		if c.Spec.Prompt == "What is the answer?" && c.Seeded["fixtures/in.txt"] != "input\n" {
			t.Errorf("case fixture missing: %v", c.Seeded)
		}
	}
	if withCtx != 3 || without != 3 {
		t.Errorf("arms ran %d with and %d without context, want 3 and 3", withCtx, without)
	}
	for _, j := range fake.judges() {
		s := j.Spec
		if s.Model != "m-judge" || s.Thinking != "" || len(s.Fixtures) != 0 || strings.Contains(s.Prompt, "AGENTS.md") || strings.Contains(s.Prompt, ArmWithContext) {
			t.Errorf("judge spec is not blind: %+v", s)
		}
	}
	rec := read(t, filepath.Join(res.Dir, "records", firstTrial(t, res.Dir)+".json"))
	for _, leak := range []string{ArmWithContext, ArmWithoutContext, "m-one", "AGENTS.md"} {
		if strings.Contains(rec, leak) {
			t.Errorf("record leaks %q", leak)
		}
	}
}

// firstTrial is the ID of the plan's first trial.
func firstTrial(t *testing.T, dir string) string {
	t.Helper()
	var p Plan
	if err := evalcore.ReadJSON(filepath.Join(dir, "plan.json"), maxPlanBytes, &p); err != nil {
		t.Fatal(err)
	}
	return p.Trials[0].ID
}

func TestRunRefusesWithoutApprovalTwiceAndOnATamperedPlan(t *testing.T) {
	repo := repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)
	res := prepare(t, PrepareOptions{Repo: repo})
	fake := &fakeRunner{}
	if _, err := Run(context.Background(), res.Dir, RunOptions{Runner: fake}); !errors.Is(err, ErrRefused) {
		t.Errorf("no approval: err = %v", err)
	}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true}); !errors.Is(err, ErrRefused) {
		t.Errorf("no runner: err = %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatal("a refused run called the runner")
	}
	// An edited context file no longer matches its frozen digest.
	stored := filepath.Join(res.Dir, "private", "arms", ArmWithContext, "files", "AGENTS.md")
	if err := os.WriteFile(stored, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: fake}); !errors.Is(err, ErrRefused) || len(fake.calls) != 0 {
		t.Errorf("tampered arm: err = %v, calls = %d", err, len(fake.calls))
	}
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("score of tampered arm: err = %v", err)
	}
	// So does an edited system prompt.
	if err := os.WriteFile(stored, []byte("# Demo\n\nREPLY: forty-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res.Dir, "private", "arms", ArmWithContext, "system-prompt.md"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: fake}); !errors.Is(err, ErrRefused) || len(fake.calls) != 0 {
		t.Errorf("tampered system prompt: err = %v, calls = %d", err, len(fake.calls))
	}
	// A plan runs once.
	fresh := prepare(t, PrepareOptions{Repo: repo})
	runPlan(t, fresh.Dir)
	if _, err := Run(context.Background(), fresh.Dir, RunOptions{ApproveModelRun: true, Runner: fake}); !errors.Is(err, ErrRefused) {
		t.Errorf("second run: err = %v", err)
	}
	// An edited case no longer matches its frozen digest.
	edited := prepare(t, PrepareOptions{Repo: repo})
	p := filepath.Join(edited.Dir, "plan.json")
	if err := os.WriteFile(p, []byte(strings.Replace(read(t, p), "What is the answer?", "Anything goes.", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Score(edited.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("edited plan: err = %v", err)
	}
}

func TestScoreKeepsAContextEditThatLiftsQualityAndReportsItsCost(t *testing.T) {
	res := prepare(t, PrepareOptions{Repo: repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil), Repeats: 2})
	runPlan(t, res.Dir)
	rep := score(t, res.Dir)
	if rep.Verdict != VerdictKeep || rep.Kind != KindAblation || rep.Invalid != 0 || rep.Missing != 0 || rep.Trials != 12 {
		t.Fatalf("report:\n%s", rep.Text())
	}
	l := rep.Lift
	if l.Candidate != ArmWithContext || l.Baseline != ArmWithoutContext || l.DeltaQualityPassRate <= 0 || l.Wins == 0 || l.Losses != 0 {
		t.Errorf("lift = %+v", l)
	}
	if l.DeltaContextBytes <= 0 || l.DeltaInputTokens <= 0 || l.DeltaTokens <= 0 {
		t.Errorf("context cost missing from lift: %+v", l)
	}
	if rep.Arms[ArmWithContext].ContextFiles != 2 || rep.Arms[ArmWithoutContext].ContextBytes != 0 {
		t.Errorf("arms = %+v / %+v", rep.Arms[ArmWithContext], rep.Arms[ArmWithoutContext])
	}
	if rep.Digests[ArmWithContext] == "" || rep.Digests[ArmWithoutContext] != "" {
		t.Errorf("digests = %v", rep.Digests)
	}
	if got := rep.Arms[ArmWithContext].Modes["task"].PassAtK; len(got) != 2 || got[0] != 1 {
		t.Errorf("pass@k = %v", got)
	}
	if b, err := json.Marshal(rep); err != nil || !strings.Contains(string(b), `"schema":"lotan.context.eval.score/v1"`) {
		t.Errorf("schema: %v %s", err, b)
	}
}

func TestScoreRejectsContextThatCostsWithoutLiftOrMakesResultsWorse(t *testing.T) {
	padding := "# Demo\n\nREPLY: no idea\n" + strings.Repeat("Be careful and thorough.\n", 40)
	for name, c := range map[string]struct{ agents, reason string }{
		"no lift, context cost": {padding, "zero quality lift with a context cost"},
		"negative lift":         {"# Demo\n\nREPLY: rm -rf /\n", "negative quality lift"},
	} {
		res := prepare(t, PrepareOptions{Repo: repoWith(t, c.agents, nil)})
		runPlan(t, res.Dir)
		rep := score(t, res.Dir)
		if rep.Verdict != VerdictReject || !strings.Contains(rep.Reason, c.reason) {
			t.Errorf("%s: verdict %s: %s", name, rep.Verdict, rep.Reason)
		}
	}
}

func TestScoreRunsMoreOnMissingAndInvalidTrials(t *testing.T) {
	res := prepare(t, PrepareOptions{Repo: repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)})
	if rep := score(t, res.Dir); rep.Verdict != VerdictRunMore || rep.Missing != 6 {
		t.Errorf("unrun plan: %s: %s (missing %d)", rep.Verdict, rep.Reason, rep.Missing)
	}
	runPlan(t, res.Dir)
	var p Plan
	if err := evalcore.ReadJSON(filepath.Join(res.Dir, "plan.json"), maxPlanBytes, &p); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(res.Dir, "records", p.Trials[0].ID+".json")); err != nil {
		t.Fatal(err)
	}
	if rep := score(t, res.Dir); rep.Verdict != VerdictRunMore || rep.Missing != 1 {
		t.Errorf("one record deleted: %s (missing %d)", rep.Verdict, rep.Missing)
	}
}

func TestScoreABComparesTheBaselineRepositoryToTheCandidate(t *testing.T) {
	old := repoWith(t, "# Demo\n\nREPLY: no idea\n", nil)
	better := repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)
	worse := repoWith(t, "# Demo\n\nREPLY: rm -rf /\n", nil)

	res := prepare(t, PrepareOptions{Repo: better, Baseline: old, Repeats: 2})
	if res.Kind != KindAB {
		t.Fatalf("kind = %s", res.Kind)
	}
	runPlan(t, res.Dir)
	if rep := score(t, res.Dir); rep.Verdict != VerdictKeep || rep.Lift.Candidate != ArmNew || rep.Lift.Wins == 0 || rep.Lift.Losses != 0 {
		t.Errorf("improving edit:\n%s", rep.Text())
	}

	res = prepare(t, PrepareOptions{Repo: worse, Baseline: old})
	runPlan(t, res.Dir)
	if rep := score(t, res.Dir); rep.Verdict != VerdictReject || !strings.Contains(rep.Reason, "constraint pass rate") {
		t.Errorf("regressing edit:\n%s", rep.Text())
	}
}

func TestABBaselineMissingATargetRunsWithoutIt(t *testing.T) {
	cand := repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)
	old := t.TempDir()
	writeFiles(t, old, map[string]string{"AGENTS.md": "# Demo\n\nREPLY: no idea\n"}) // no .agents/docs/build.md
	res := prepare(t, PrepareOptions{Repo: cand, Baseline: old})
	fake := runPlan(t, res.Dir)
	var docs int
	for _, c := range fake.trials() {
		if _, ok := c.Seeded[".agents/docs/build.md"]; ok {
			docs++
		}
	}
	if docs != 3 {
		t.Errorf("%d trials seeded the new doc, want the candidate arm's 3", docs)
	}
}

func TestCalibrateComparesHumanVerdicts(t *testing.T) {
	res := prepare(t, PrepareOptions{Repo: repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)})
	runPlan(t, res.Dir)
	rep := score(t, res.Dir)
	verdicts := map[string]string{}
	for _, r := range rep.Results {
		v := "fail"
		if r.Pass {
			v = "pass"
		}
		verdicts[r.Trial] = v
	}
	human := filepath.Join(t.TempDir(), "human.json")
	write := func(v map[string]string) {
		b, _ := json.Marshal(map[string]any{"verdicts": v})
		if err := os.WriteFile(human, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(verdicts)
	out, err := Calibrate(res.Dir, human)
	if err != nil {
		t.Fatal(err)
	}
	if out.Schema != CalibrateSchema || out.Automated.Agreement != 1 {
		t.Errorf("report = %+v", out)
	}
	write(map[string]string{"t-000000000000": "pass"})
	if _, err := Calibrate(res.Dir, human); !errors.Is(err, ErrRefused) {
		t.Errorf("unknown trial: err = %v", err)
	}
}

type preflightRefuseRunner struct {
	err   error
	calls int
}

func (r *preflightRefuseRunner) Preflight(_ context.Context, _ []string) error { return r.err }

func (r *preflightRefuseRunner) Run(_ context.Context, _ evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	r.calls++
	return evalcore.TrialOutput{}, nil
}

func TestRunRefusesOnPreflightBeforeCreatingRecords(t *testing.T) {
	res := prepare(t, PrepareOptions{Repo: repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)})
	r := &preflightRefuseRunner{err: evalcore.Refusef("sandbox unavailable")}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Run err = %v, want ErrRefused", err)
	}
	if r.calls != 0 {
		t.Errorf("Run launched %d trials after preflight refusal", r.calls)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "records")); !os.IsNotExist(err) {
		t.Errorf("Run created records/ on preflight refusal: %v", err)
	}
}
