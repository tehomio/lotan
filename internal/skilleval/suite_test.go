package skilleval

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/pricing"
)

// ownedSkill writes .lotan/skills/<name>.md with a passing loaded case and
// an offline tests/ directory beside its evals.
func ownedSkill(t *testing.T, root, name, desc string, hidden bool, body string) {
	t.Helper()
	front := "---\nname: " + name + "\ndescription: " + desc + "\n"
	if hidden {
		front += "disable-model-invocation: true\n"
	}
	dir := filepath.Join(root, ".lotan", "skills")
	write(t, filepath.Join(dir, name+".md"), front+"---\n# "+name+"\n\n"+body+"\n")
	write(t, filepath.Join(dir, name, "evals", "evals.json"), `{"schema_version":1,"skill":"`+name+`","evals":[
	 {"id":"c1","mode":"loaded","prompt":"Do `+name+`.","expect":{"outcome":{"contains":["DONE"]}}}]}`)
	write(t, filepath.Join(dir, name, "tests", "test_contract.sh"), "exit 0\n")
}

// corpusRoot is a source root with two advertised routers (one by name
// prefix, one by link), their hidden children, and a standalone skill.
func corpusRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	ownedSkill(t, root, "router", "Routes router work. Not for solo work.", false, "Delegate.")
	ownedSkill(t, root, "router-child", "Child of router.", true, "Child steps.")
	ownedSkill(t, root, "author", "Authors things. Not for routing.", false, "Use [maker](./maker.md).")
	ownedSkill(t, root, "maker", "Makes things.", true, "Make.")
	ownedSkill(t, root, "solo", "Does solo work. Not for authoring.", false, "Alone.")
	return root
}

func suiteNames(res SuitePrepareResult) []string {
	var out []string
	for _, s := range res.Skills {
		out = append(out, s.Name)
	}
	return out
}

func prepareSuite(t *testing.T, opts SuiteOptions) SuitePrepareResult {
	t.Helper()
	if opts.Out == "" {
		opts.Out = filepath.Join(t.TempDir(), "suite")
	}
	res, err := PrepareSuite(opts)
	if err != nil {
		t.Fatalf("PrepareSuite: %v", err)
	}
	return res
}

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
func TestPrepareSuiteSelectsTheCorpusWithSiblingCatalogs(t *testing.T) {
	root := corpusRoot(t)
	all := prepareSuite(t, SuiteOptions{Root: root, All: true})
	if all.Schema != SuiteSchema || all.Mode != SuiteModeAll ||
		!slices.Equal(suiteNames(all), []string{"author", "maker", "router", "router-child", "solo"}) || all.TotalTrials != 10 {
		t.Fatalf("--all suite = %+v", all.SuitePlan)
	}
	for _, e := range all.Skills {
		dir := filepath.Join(all.Dir, e.Dir)
		var catalog []string
		for _, c := range readMapping(t, dir).Catalog {
			catalog = append(catalog, c.Name)
		}
		slices.Sort(catalog)
		want := map[string][]string{"router": {"author", "solo"}, "author": {"router", "solo"}, "solo": {"author", "router"}}[e.Name]
		if !slices.Equal(catalog, want) {
			t.Errorf("%s catalog = %v, want the advertised siblings %v", e.Name, catalog, want)
		}
		arm := filepath.Join(dir, "private", "arms", ArmWithSkill, e.Name)
		for _, hidden := range []string{"evals", "tests"} {
			if _, err := os.Stat(filepath.Join(arm, hidden)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: %s/ reached the arm the model loads", e.Name, hidden)
			}
		}
	}
	if info, err := os.Stat(all.Dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("suite dir mode = %v, %v; want 0700", info, err)
	}

	filtered := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"router*", "solo"}})
	if filtered.Mode != SuiteModeFilter || !slices.Equal(suiteNames(filtered), []string{"router", "router-child", "solo"}) {
		t.Errorf("--filter suite = %v (%s)", suiteNames(filtered), filtered.Mode)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
func TestPrepareSuiteRefusals(t *testing.T) {
	root := corpusRoot(t)
	ownedSkill(t, root, "noevals", "Has no evals. Not for anything.", false, "x")
	if err := os.RemoveAll(filepath.Join(root, ".lotan", "skills", "noevals", "evals")); err != nil {
		t.Fatal(err)
	}
	for name, opts := range map[string]SuiteOptions{
		"no selector":         {Root: root},
		"all with affected":   {Root: root, All: true, Affected: "HEAD"},
		"malformed glob":      {Root: root, Filters: []string{"["}},
		"no match":            {Root: root, Filters: []string{"no-such-*"}},
		"selected w/o evals":  {Root: root, Filters: []string{"noevals"}},
		"affected not a repo": {Root: root, Affected: "HEAD"},
		"root without skills": {Root: t.TempDir(), All: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts.Out = filepath.Join(t.TempDir(), "suite")
			if _, err := PrepareSuite(opts); !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if _, err := os.Lstat(opts.Out); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a refused prepare created %s", opts.Out)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
func TestPrepareSuiteAffectedExpandsTheBlastRadius(t *testing.T) {
	root := corpusRoot(t)
	gitT(t, root, "init", "-q")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	affected := func(t *testing.T) []string {
		t.Helper()
		res := prepareSuite(t, SuiteOptions{Root: root, Affected: "HEAD"})
		if res.Mode != SuiteModeAffected || res.AffectedRef != "HEAD" {
			t.Errorf("suite mode %q ref %q", res.Mode, res.AffectedRef)
		}
		return suiteNames(res)
	}
	src := func(name string) string { return filepath.Join(root, ".lotan", "skills", name+".md") }
	edit := func(t *testing.T, path, old, new string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, strings.Replace(string(b), old, new, 1))
		t.Cleanup(func() { gitT(t, root, "checkout", "-q", "--", ".") })
	}

	t.Run("hidden body edit adds its routers", func(t *testing.T) {
		edit(t, src("router-child"), "Child steps.", "Child steps, revised.")
		edit(t, src("maker"), "Make.", "Make well.")
		if got := affected(t); !slices.Equal(got, []string{"author", "maker", "router", "router-child"}) {
			t.Errorf("affected = %v", got)
		}
	})
	t.Run("advertised description edit adds every advertised skill", func(t *testing.T) {
		edit(t, src("solo"), "Does solo work.", "Does lone work.")
		if got := affected(t); !slices.Equal(got, []string{"author", "router", "solo"}) {
			t.Errorf("affected = %v", got)
		}
	})
	t.Run("advertised body edit stays narrow", func(t *testing.T) {
		edit(t, src("solo"), "Alone.", "Alone, still.")
		if got := affected(t); !slices.Equal(got, []string{"solo"}) {
			t.Errorf("affected = %v", got)
		}
	})
	t.Run("filter narrows and an unknown ref refuses", func(t *testing.T) {
		edit(t, src("solo"), "Does solo work.", "Does lone work.")
		res := prepareSuite(t, SuiteOptions{Root: root, Affected: "HEAD", Filters: []string{"r*"}})
		if got := suiteNames(res); !slices.Equal(got, []string{"router"}) {
			t.Errorf("filtered affected = %v", got)
		}
		if _, err := PrepareSuite(SuiteOptions{Root: root, Affected: "no-such-ref", Out: filepath.Join(t.TempDir(), "s")}); !errors.Is(err, ErrRefused) {
			t.Errorf("unknown ref: err = %v, want ErrRefused", err)
		}
	})
}

// passing answers DONE and reads the skill on a skill-bearing arm.
func passing(tokens int64) func(TrialSpec) TrialOutput {
	return func(s TrialSpec) TrialOutput { return okOutput("DONE", tokens, s.Skill != nil) }
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestRunSuiteRunsInParallelAndScoresTheSuite(t *testing.T) {
	root := corpusRoot(t)
	res := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"router*", "solo"}, Repeats: 2})

	r := &fakeRunner{hold: 30 * time.Millisecond, out: passing(0)}
	if _, err := RunSuite(context.Background(), res.Dir, RunOptions{Runner: r, Parallel: 3}); !errors.Is(err, ErrRefused) || r.ran() != 0 {
		t.Fatalf("unapproved suite run: err = %v, %d trials", err, r.ran())
	}
	for _, bad := range []RunOptions{{Parallel: MaxParallel + 1}, {Parallel: -1}, {MaxCostUSD: -1}, {MaxCostUSD: math.NaN()}, {MaxCostUSD: math.Inf(1)}} {
		bad.ApproveModelRun, bad.Runner = true, r
		if _, err := RunSuite(context.Background(), res.Dir, bad); !errors.Is(err, ErrRefused) || r.ran() != 0 {
			t.Errorf("options %+v: err = %v, %d trials", bad, err, r.ran())
		}
	}
	for _, e := range res.Skills {
		if _, err := os.Lstat(filepath.Join(res.Dir, e.Dir, "records")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a refused run created %s records/", e.Name)
		}
	}

	sum, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r, Parallel: 3})
	if err != nil || sum.Schema != SuiteRunSchema || sum.Skills != 3 || sum.Trials != 12 || sum.Failed() || len(sum.PerSkill) != 3 {
		t.Fatalf("RunSuite = %+v, %v", sum, err)
	}
	if r.maxInFlight < 2 || r.maxInFlight > 3 {
		t.Errorf("max trials in flight = %d, want parallel up to 3", r.maxInFlight)
	}
	rep, err := ScoreSuite(res.Dir)
	if err != nil || rep.Schema != SuiteScoreSchema || !rep.Passed || rep.PassedSkills != 3 || rep.Missing != 0 {
		t.Fatalf("ScoreSuite = %+v, %v", rep, err)
	}

	// A child plan edited after prepare is refused by score and run alike.
	child := filepath.Join(res.Dir, res.Skills[0].Dir, "plan.json")
	b, err := os.ReadFile(child)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScoreSuite(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("tampered child: ScoreSuite err = %v, want ErrRefused", err)
	}
	if _, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r, JudgeOnly: true}); !errors.Is(err, ErrRefused) {
		t.Errorf("tampered child: RunSuite err = %v, want ErrRefused", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval score` aggregates suite verdicts and enforces tamper checks
func TestScoreSuiteFailsOnAFailingSkill(t *testing.T) {
	res := prepareSuite(t, SuiteOptions{Root: corpusRoot(t), Filters: []string{"solo", "author"}})
	r := &fakeRunner{out: func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" {
			return okOutput("nope", 0, true)
		}
		return okOutput("DONE", 0, s.Skill != nil)
	}}
	if _, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatal(err)
	}
	rep, err := ScoreSuite(res.Dir)
	if err != nil || rep.Passed || rep.FailedSkills != 1 || rep.PassedSkills != 1 {
		t.Fatalf("ScoreSuite = %+v, %v", rep, err)
	}
	for _, s := range rep.Results {
		if s.Name == "solo" && (s.Passed || !slices.Equal(s.FailingCases, []string{"c1"})) {
			t.Errorf("solo = %+v, want failed on c1", s)
		}
	}
}

// onePerToken prices acme/m at one dollar per input token.
func onePerToken(t *testing.T) *pricing.PriceTable {
	t.Helper()
	table, err := pricing.ParsePrices([]byte("version = \"t\"\ncurrency = \"USD\"\n[[price]]\nprovider = \"acme\"\nmodel = \"acme/m\"\ninput = 1000000.0\noutput = 0.0\ncache_read = 0.0\ncache_write = 0.0\n"))
	if err != nil {
		t.Fatal(err)
	}
	return &table
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestRunMaxCostUSDStopsUnstartedTrialsAndFailsClosed(t *testing.T) {
	root := corpusRoot(t)
	for _, tc := range []struct {
		name, model string
		out         func(TrialSpec) TrialOutput
		trials      int
		reason      string
	}{
		{"price table", "acme/m", passing(1), 3, "reaching --max-cost-usd"},
		{"pi-reported cost", "other/x", func(s TrialSpec) TrialOutput {
			o := passing(1)(s)
			o.Usage.CostUSD = 1.25
			return o
		}, 2, "reaching --max-cost-usd"},
		{"unpriced model", "other/x", passing(1), 1, `no price for model "other/x"`},
		{"total tokens only", "acme/m", func(s TrialSpec) TrialOutput {
			o := passing(0)(s)
			o.Usage.TotalTokens = 5
			return o
		}, 1, `no price for model "acme/m"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"router*", "solo"}, Repeats: 2})
			r := &fakeRunner{out: tc.out}
			sum, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r,
				Model: tc.model, MaxCostUSD: 2.5, Prices: onePerToken(t)})
			if err != nil || !sum.BudgetExceeded || !sum.Failed() || sum.Trials != tc.trials || r.ran() != tc.trials ||
				!strings.Contains(sum.BudgetReason, tc.reason) {
				t.Fatalf("RunSuite = %+v (ran %d), %v; want %d trials then a stop (%s)", sum, r.ran(), err, tc.trials, tc.reason)
			}
			rep, err := ScoreSuite(res.Dir)
			if err != nil || rep.Passed || rep.Missing != 12-tc.trials {
				t.Errorf("ScoreSuite = passed %t, missing %d, %v; want the unstarted trials missing", rep.Passed, rep.Missing, err)
			}
		})
	}

	// The single-skill run enforces the same cap.
	single := prepare(t, PrepareOptions{Skill: filepath.Join(root, ".lotan", "skills", "solo.md"), Repeats: 3})
	r := &fakeRunner{out: passing(1)}
	sum, err := Run(context.Background(), single.Dir, RunOptions{ApproveModelRun: true, Runner: r, Model: "acme/m",
		MaxCostUSD: 2, Prices: onePerToken(t)})
	if err != nil || !sum.BudgetExceeded || sum.Trials != 2 || sum.CostUSD != 2 || !sum.Failed() {
		t.Fatalf("single-skill Run = %+v, %v; want a stop after $2", sum, err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval score` aggregates suite verdicts and enforces tamper checks
func TestPrepareSuiteAffectedEmptyIsNoOp(t *testing.T) {
	root := corpusRoot(t)
	gitT(t, root, "init", "-q")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")

	if _, err := PrepareSuite(SuiteOptions{Root: root, Affected: "HEAD", Filters: []string{"no-such-*"},
		Out: filepath.Join(t.TempDir(), "s")}); !errors.Is(err, ErrRefused) {
		t.Errorf("--affected with a --filter matching no corpus skill: err = %v, want ErrRefused", err)
	}

	res := prepareSuite(t, SuiteOptions{Root: root, Affected: "HEAD", Filters: []string{"solo"}})
	if res.Skills == nil || len(res.Skills) != 0 || res.TotalTrials != 0 || res.Mode != SuiteModeAffected {
		t.Fatalf("clean --affected HEAD suite = %+v, want skills []", res.SuitePlan)
	}
	raw, err := os.ReadFile(filepath.Join(res.Dir, "suite.json"))
	if err != nil || !strings.Contains(string(raw), `"skills": []`) {
		t.Fatalf("suite.json = %s, %v; want an empty skills array", raw, err)
	}
	// A price table that cannot load would refuse a capped run that priced.
	home := t.TempDir()
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, ".lotan", "prices.toml"), "not toml [")
	r := &preflightCounter{fakeRunner: &fakeRunner{out: passing(0)}}
	if _, err := RunSuite(context.Background(), res.Dir, RunOptions{Runner: r, MaxCostUSD: 25}); !errors.Is(err, ErrRefused) {
		t.Errorf("unapproved empty run: err = %v, want ErrRefused", err)
	}
	for range 2 { // a rerun rewrites the same no-op
		sum, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r, MaxCostUSD: 25})
		if err != nil || sum.Skills != 0 || sum.Trials != 0 || sum.Failed() || sum.PerSkill == nil || r.ran() != 0 || r.preflights != 0 {
			t.Fatalf("empty RunSuite = %+v, %v (%d runs, %d preflights); want a no-op", sum, err, r.ran(), r.preflights)
		}
	}
	rep, err := ScoreSuite(res.Dir)
	if err != nil || !rep.Passed || rep.Skills != 0 || rep.Results == nil || rep.RunSkills == nil {
		t.Fatalf("empty ScoreSuite = %+v, %v; want passed with 0 skills", rep, err)
	}

	// Only an --affected suite may be empty.
	write(t, filepath.Join(res.Dir, "suite.json"), strings.Replace(string(raw), `"mode": "affected"`, `"mode": "all"`, 1))
	if _, err := ScoreSuite(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("empty mode=all suite: err = %v, want ErrRefused", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval score` aggregates suite verdicts and enforces tamper checks
func TestPrepareSuiteAffectedExcludesContentIdenticalToMain(t *testing.T) {
	root := corpusRoot(t)
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	gitT(t, root, "checkout", "-qb", "epic")
	editFile(t, skillSrc(root, "maker"), "Make.", "Make on the epic.")
	gitT(t, root, "commit", "-qam", "epic work")
	gitT(t, root, "checkout", "-q", "main")
	editFile(t, skillSrc(root, "solo"), "Alone.", "Alone on main.")
	gitT(t, root, "commit", "-qam", "main moves")
	gitT(t, root, "update-ref", "refs/remotes/origin/main", "main")
	gitT(t, root, "checkout", "-qb", "pr", "epic")
	gitT(t, root, "merge", "-q", "--no-edit", "main") // a PR merging main into the epic
	editFile(t, skillSrc(root, "router-child"), "Child steps.", "Child steps on HEAD.")

	res := prepareSuite(t, SuiteOptions{Root: root, Affected: "epic"})
	if got := suiteNames(res); !slices.Equal(got, []string{"router", "router-child"}) ||
		!slices.Equal(res.ExcludedIdenticalToMain, []string{"solo"}) || res.MainRef != MainRef || res.MainCommit == "" {
		t.Fatalf("--affected epic = %v, excluded %v, main %s@%s; want solo (identical to origin/main) dropped",
			got, res.ExcludedIdenticalToMain, res.MainRef, res.MainCommit)
	}

	gitT(t, root, "checkout", "-q", "--", ".")
	res = prepareSuite(t, SuiteOptions{Root: root, Affected: "epic"})
	if len(res.Skills) != 0 || !slices.Equal(res.ExcludedIdenticalToMain, []string{"solo"}) {
		t.Fatalf("--affected epic with only main's changes = %v, excluded %v; want an empty suite", suiteNames(res), res.ExcludedIdenticalToMain)
	}
	r := &fakeRunner{out: passing(0)}
	if sum, err := RunSuite(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil || r.ran() != 0 || sum.Trials != 0 {
		t.Fatalf("empty run = %+v, %v, %d trials", sum, err, r.ran())
	}
	if rep, err := ScoreSuite(res.Dir); err != nil || !rep.Passed || rep.Trials != 0 {
		t.Fatalf("empty score = %+v, %v", rep, err)
	}
}

func TestRunSuiteRelativePlanResolvesPackageGraders(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, ".lotan", "skills")
	write(t, filepath.Join(skillDir, "demo.md"), "---\nname: demo\ndescription: Demo skill. Not for other work.\n---\n# demo\n")
	write(t, filepath.Join(skillDir, "demo", "evals", "evals.json"), `{"schema_version":1,"skill":"demo","evals":[{
	 "id":"c1","mode":"loaded","prompt":"Do demo.","expect":{"outcome":{"contains":["OK: 3"],"code_graders":[
	  {"id":"pkg-script","command":["sh","evals/check.sh"],"timeout_s":10}]}}}]}`)
	write(t, filepath.Join(skillDir, "demo", "evals", "check.sh"), "#!/bin/sh\ngrep -q 'OK: 3' \"$EVAL_FINAL_TEXT_FILE\"\n")
	if err := os.MkdirAll(filepath.Join(root, ".lotan", "eval-runs"), 0o700); err != nil {
		t.Fatal(err)
	}

	runner := &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "replay")}
	t.Chdir(root)

	t.Run("suite", func(t *testing.T) {
		relSuite := filepath.Join(".lotan", "eval-runs", "suite-rel")
		if _, err := PrepareSuite(SuiteOptions{Root: ".", All: true, Out: relSuite}); err != nil {
			t.Fatalf("PrepareSuite: %v", err)
		}
		sum, err := RunSuite(context.Background(), relSuite, RunOptions{ApproveModelRun: true, Runner: runner})
		if err != nil || sum.Failed() || sum.Trials != 2 {
			t.Fatalf("RunSuite(%q) = %+v, %v", relSuite, sum, err)
		}
		rec := trialsByArm(t, filepath.Join(relSuite, "skills", "demo"))[ArmWithSkill][0]
		if len(rec.Graders) != 1 || rec.Graders[0].ID != "pkg-script" || !rec.Graders[0].Passed {
			t.Fatalf("graders = %+v, want pkg-script to pass", rec.Graders)
		}
		rep, err := ScoreSuite(relSuite)
		if err != nil || !rep.Passed {
			t.Fatalf("ScoreSuite(%q) = %+v, %v", relSuite, rep, err)
		}
	})

	t.Run("single plan", func(t *testing.T) {
		relPlan := filepath.Join(".lotan", "eval-runs", "plan-rel")
		if _, err := Prepare(PrepareOptions{Skill: filepath.Join(".lotan", "skills", "demo.md"), Out: relPlan}); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		sum, err := Run(context.Background(), relPlan, RunOptions{ApproveModelRun: true, Runner: runner})
		if err != nil || sum.Failed() || sum.Trials != 2 {
			t.Fatalf("Run(%q) = %+v, %v", relPlan, sum, err)
		}
		rec := trialsByArm(t, relPlan)[ArmWithSkill][0]
		if len(rec.Graders) != 1 || rec.Graders[0].ID != "pkg-script" || !rec.Graders[0].Passed {
			t.Fatalf("graders = %+v, want pkg-script to pass", rec.Graders)
		}
	})
}

func TestSuiteProviderRefusedAndWaive(t *testing.T) {
	root := corpusRoot(t)
	suite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo", "maker"}})
	r := modelRunner("1.0", func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" {
			return TrialOutput{Status: StatusProviderRefused, RawStopReason: "refusal", RefusalReason: "Cyber safeguards flagged this message."}
		}
		if s.Skill == nil {
			return okOutput("DONE", 1, false)
		}
		return okOutput("DONE", 1, true)
	})
	sum, err := RunSuite(context.Background(), suite.Dir, RunOptions{ApproveModelRun: true, Runner: r, Model: "acme/m", RunnerVersion: "v1.0.0", Credentials: "none"})
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	if sum.ProviderRefused != 1 || sum.Invalid != 0 || !sum.Failed() || !strings.Contains(sum.Text(), "1 provider-refused") {
		t.Fatalf("SuiteRunSummary = %+v\n%s", sum, sum.Text())
	}

	rep, err := ScoreSuite(suite.Dir)
	if err != nil {
		t.Fatalf("ScoreSuite before waive: %v", err)
	}
	if rep.Passed || rep.ProviderRefused != 1 || rep.Waived != 0 || rep.FailedSkills != 1 {
		t.Fatalf("unwaived SuiteScoreReport = %+v", rep)
	}
	var refusedTrial string
	for _, s := range rep.Results {
		if s.Name == "solo" {
			if !slices.Equal(s.FailingCases, []string{"c1"}) {
				t.Fatalf("solo failing cases before waive = %v, want [c1]", s.FailingCases)
			}
			for _, tr := range s.Score.Results {
				if tr.Status == StatusProviderRefused {
					refusedTrial = tr.Trial
				}
			}
		}
	}

	// --case without --skill is refused on a suite; --trial auto-locates the unique skill.
	if _, err := WaiveSuite(suite.Dir, WaiveOptions{Case: "c1", Reason: "ok", Actor: "aaron"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("WaiveSuite without --skill = %v, want ErrRefused", err)
	}
	wres, err := WaiveSuite(suite.Dir, WaiveOptions{Trial: refusedTrial, Reason: "safety filter false positive", Actor: "aaron"})
	if err != nil || wres.Skill != "solo" || len(wres.Waivers) != 1 {
		t.Fatalf("WaiveSuite = %+v, %v", wres, err)
	}

	// After waiver, 1-case skill passes (no bogus -1.0 lift / reject) and suite passes.
	rep2, err := ScoreSuite(suite.Dir)
	if err != nil {
		t.Fatalf("ScoreSuite after waive: %v", err)
	}
	if !rep2.Passed || rep2.ProviderRefused != 1 || rep2.Waived != 1 || rep2.FailedSkills != 0 {
		t.Fatalf("waived SuiteScoreReport = %+v\n%s", rep2, rep2.Text())
	}
	for _, s := range rep2.Results {
		if s.Name == "solo" && len(s.FailingCases) != 0 {
			t.Fatalf("solo failing cases after waive = %v, want empty", s.FailingCases)
		}
	}
}

func TestSuiteWaiveAndScoreRefuseTamperedRecord(t *testing.T) {
	root := corpusRoot(t)
	suite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	r := modelRunner("1.0", func(s TrialSpec) TrialOutput {
		return okOutput("WRONG", 1, s.Skill != nil)
	})
	if _, err := RunSuite(context.Background(), suite.Dir, RunOptions{ApproveModelRun: true, Runner: r, Model: "acme/m", RunnerVersion: "v1.0.0", Credentials: "none"}); err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	rep, err := ScoreSuite(suite.Dir)
	if err != nil {
		t.Fatalf("ScoreSuite: %v", err)
	}
	if rep.Passed {
		t.Fatalf("expected failing suite before tamper")
	}

	// Edit a failing record after run to impersonate a provider refusal.
	childDir := filepath.Join(suite.Dir, "skills", "solo")
	var targetTrial string
	for _, tr := range rep.Results[0].Score.Results {
		if tr.Arm == ArmWithSkill {
			targetTrial = tr.Trial
			break
		}
	}
	recPath := filepath.Join(childDir, "records", targetTrial+".json")
	recBytes, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec Record
	if err := json.Unmarshal(recBytes, &rec); err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusProviderRefused
	rec.RawStopReason = "refusal"
	rec.RefusalReason = "forged refusal"
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	write(t, recPath, string(edited))

	// WaiveSuite must refuse both --case and --trial and write no waiver.
	if _, err := WaiveSuite(suite.Dir, WaiveOptions{Skill: "solo", Case: "c1", Reason: "x", Actor: "op"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("WaiveSuite(--case) on tampered record = %v, want ErrRefused", err)
	}
	if _, err := WaiveSuite(suite.Dir, WaiveOptions{Skill: "solo", Trial: targetTrial, Reason: "x", Actor: "op"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("WaiveSuite(--trial) on tampered record = %v, want ErrRefused", err)
	}
	if _, err := os.Lstat(filepath.Join(childDir, "waivers")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("waivers/ should not exist after refused WaiveSuite, err=%v", err)
	}

	// Even with a forged waiver matching the edited record, ScoreSuite must refuse.
	editedSum, err := fileDigest(recPath, maxRecordBytes)
	if err != nil {
		t.Fatal(err)
	}
	forged := Waiver{
		Schema:        WaiverSchema,
		Trial:         rec.Trial,
		Case:          rec.Case,
		CaseDigest:    rec.CaseDigest,
		RecordSHA256:  editedSum,
		Status:        StatusProviderRefused,
		RefusalReason: rec.RefusalReason,
		Reason:        "forged",
		Actor:         "op",
		WaivedAt:      "2026-12-29T00:00:00Z",
	}
	forgedJSON, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(childDir, "waivers", targetTrial+".json"), string(forgedJSON))
	if _, err := ScoreSuite(suite.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("ScoreSuite with tampered record + forged waiver = %v, want ErrRefused", err)
	}
}
