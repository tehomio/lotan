package skilleval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// reuseRun is the run identity every reuse test starts from.
func reuseRun(r Runner) RunOptions {
	return RunOptions{ApproveModelRun: true, Runner: r, Model: "acme/m", RunnerVersion: "v1.2.3", Credentials: "none"}
}

func gitCorpus(t *testing.T) string {
	t.Helper()
	root := corpusRoot(t)
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	return root
}

// named prepares an --all suite (unless opts selects otherwise) into a
// fresh directory called name.
func named(t *testing.T, name string, opts SuiteOptions) SuitePrepareResult {
	t.Helper()
	if !opts.All && opts.Affected == "" && len(opts.Filters) == 0 {
		opts.All = true
	}
	opts.Out = filepath.Join(t.TempDir(), name)
	return prepareSuite(t, opts)
}

func runScore(t *testing.T, dir string, ro RunOptions) (SuiteRunSummary, SuiteScoreReport) {
	t.Helper()
	sum, err := RunSuite(context.Background(), dir, ro)
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}
	rep, err := ScoreSuite(dir)
	if err != nil {
		t.Fatalf("ScoreSuite: %v", err)
	}
	return sum, rep
}

// passingBase is a fully run, passing suite of root with no reuse.
func passingBase(t *testing.T, root, name string, opts SuiteOptions) SuitePrepareResult {
	t.Helper()
	opts.Root, opts.NoReuse = root, true
	res := named(t, name, opts)
	if _, rep := runScore(t, res.Dir, reuseRun(modelRunner("1.0", nil))); !rep.Passed || len(rep.ReusedSkills) != 0 {
		t.Fatalf("base suite: %+v", rep)
	}
	return res
}

func editFile(t *testing.T, path, old, new string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		t.Fatalf("%s lacks %q", path, old)
	}
	write(t, path, strings.Replace(string(b), old, new, 1))
}

func skillSrc(root, name string) string { return filepath.Join(root, ".lotan", "skills", name+".md") }

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReusesUnchangedPassingSkills(t *testing.T) {
	root := gitCorpus(t)
	base := passingBase(t, root, "base", SuiteOptions{})
	if base.Commit == "" {
		t.Fatal("suite.json records no commit")
	}
	editFile(t, skillSrc(root, "solo"), "Alone.", "Alone, revised.")
	gitT(t, root, "commit", "-qam", "solo body")

	next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
	r := modelRunner("1.0", nil)
	sum, rep := runScore(t, next.Dir, reuseRun(r))
	if got := r.ranSkills(); !slices.Equal(got, []string{"solo"}) || sum.Trials != 2 || len(sum.Reused) != 4 {
		t.Fatalf("second run ran %v (%d trials, %d reused), want solo alone", got, sum.Trials, len(sum.Reused))
	}
	if !rep.Passed || !slices.Equal(rep.RunSkills, []string{"solo"}) ||
		!slices.Equal(rep.ReusedSkills, []string{"author", "maker", "router", "router-child"}) {
		t.Fatalf("score = passed %t run %v reused %v", rep.Passed, rep.RunSkills, rep.ReusedSkills)
	}
	for _, s := range rep.Results {
		want := Evidence{Source: DecisionReused, Suite: "base", Commit: base.Commit}
		if s.Name == "solo" {
			want = Evidence{Source: DecisionRun, Suite: "next", Commit: next.Commit}
		}
		if s.Evidence.Source != want.Source || s.Evidence.Suite != want.Suite || s.Evidence.Commit != want.Commit || s.Evidence.CompletedAt == "" {
			t.Errorf("%s evidence = %+v, want %+v", s.Name, s.Evidence, want)
		}
	}
	var doc struct {
		Results []struct {
			Name     string `json:"name"`
			Evidence struct{ Source, Suite, Commit string }
		} `json:"results"`
		ReusedSkills []string `json:"reused_skills"`
	}
	if b, err := json.Marshal(rep); err != nil || json.Unmarshal(b, &doc) != nil || len(doc.ReusedSkills) != 4 || doc.Results[0].Evidence.Source != DecisionReused {
		t.Fatalf("score JSON lacks evidence: %+v, %v", doc, err)
	}

	// Reused evidence keeps its provenance when reused again.
	third := named(t, "third", SuiteOptions{Root: root, ReuseFrom: []string{next.Dir}})
	r = modelRunner("1.0", nil)
	_, rep = runScore(t, third.Dir, reuseRun(r))
	if r.ran() != 0 || !rep.Passed || len(rep.ReusedSkills) != 5 {
		t.Fatalf("third run ran %d trials, score %+v", r.ran(), rep)
	}
	if _, err := RunSuite(context.Background(), third.Dir, reuseRun(modelRunner("1.0", nil))); !errors.Is(err, ErrRefused) {
		t.Fatalf("rerun of an already-run all-reused suite: err = %v, want ErrRefused", err)
	}
	for _, s := range rep.Results {
		want := map[bool]string{true: "next", false: "base"}[s.Name == "solo"]
		if s.Evidence.Suite != want {
			t.Errorf("%s reused from %q, want %q", s.Name, s.Evidence.Suite, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReuseKeyRerunsWhatChanged(t *testing.T) {
	advertised := []string{"author", "router", "solo"}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string)
		want   []string
	}{
		{"case edit reruns alone", func(t *testing.T, root string) {
			editFile(t, filepath.Join(root, ".lotan", "skills", "solo", "evals", "evals.json"), "Do solo.", "Do solo now.")
		}, []string{"solo"}},
		{"frontmatter description reruns every advertised skill", func(t *testing.T, root string) {
			editFile(t, skillSrc(root, "solo"), "Does solo work.", "Does lone work.")
		}, advertised},
		{"an added sibling reruns every advertised skill", func(t *testing.T, root string) {
			ownedSkill(t, root, "extra", "Does extra work. Not for solo work.", false, "Extra.")
		}, []string{"author", "extra", "router", "solo"}},
		{"a sibling turned hidden reruns every advertised skill", func(t *testing.T, root string) {
			editFile(t, skillSrc(root, "solo"), "description: Does solo work. Not for authoring.\n",
				"description: Does solo work. Not for authoring.\ndisable-model-invocation: true\n")
		}, advertised},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := corpusRoot(t)
			base := passingBase(t, root, "base", SuiteOptions{})
			tc.change(t, root)
			next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
			r := modelRunner("1.0", nil)
			if _, rep := runScore(t, next.Dir, reuseRun(r)); !rep.Passed || !slices.Equal(rep.RunSkills, tc.want) || !slices.Equal(r.ranSkills(), tc.want) {
				t.Fatalf("ran %v, score run %v reused %v; want %v", r.ranSkills(), rep.RunSkills, rep.ReusedSkills, tc.want)
			}
		})
	}

	t.Run("an explicit catalog member's description reruns, its body does not", func(t *testing.T) {
		root := corpusRoot(t)
		catalog := t.TempDir()
		helper := filepath.Join(catalog, "helper", "SKILL.md")
		write(t, helper, "---\nname: helper\ndescription: Helps.\n---\nHelp.\n")
		opts := SuiteOptions{Filters: []string{"solo"}, Catalog: catalog}
		base := passingBase(t, root, "base", opts)
		editFile(t, helper, "Help.", "Help more.")
		opts.Root, opts.ReuseFrom = root, []string{base.Dir}
		next := named(t, "body", opts)
		r := modelRunner("1.0", nil)
		if _, rep := runScore(t, next.Dir, reuseRun(r)); r.ran() != 0 || !slices.Equal(rep.ReusedSkills, []string{"solo"}) {
			t.Fatalf("catalog body edit: ran %d, reused %v", r.ran(), rep.ReusedSkills)
		}
		editFile(t, helper, "Helps.", "Helps a lot.")
		next = named(t, "desc", opts)
		r = modelRunner("1.0", nil)
		if _, rep := runScore(t, next.Dir, reuseRun(r)); !slices.Equal(r.ranSkills(), []string{"solo"}) || len(rep.ReusedSkills) != 0 {
			t.Fatalf("catalog description edit: ran %v, reused %v", r.ranSkills(), rep.ReusedSkills)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReuseRequiresTheSameRun(t *testing.T) {
	root := corpusRoot(t)
	base := passingBase(t, root, "base", SuiteOptions{})
	for _, tc := range []struct {
		name         string
		version      string
		defaultModel string
		tweak        func(*RunOptions)
		reuse        bool
	}{
		{"same run reuses everything", "1.0", "", func(*RunOptions) {}, true},
		{"resolved default model without --model", "1.0", "acme/m", func(o *RunOptions) { o.Model = "" }, true},
		{"changed default model without --model", "1.0", "acme/other", func(o *RunOptions) { o.Model = "" }, false},
		{"another model", "1.0", "", func(o *RunOptions) { o.Model = "acme/other" }, false},
		{"another judge model", "1.0", "", func(o *RunOptions) { o.JudgeModel = "acme/judge" }, false},
		{"another runner version", "1.0", "", func(o *RunOptions) { o.RunnerVersion = "v1.2.4" }, false},
		{"another harness version", "2.0", "", func(*RunOptions) {}, false},
		{"another credential source", "1.0", "", func(o *RunOptions) { o.Credentials = "key-env:K" }, false},
		{"no sandbox", "1.0", "", func(o *RunOptions) { o.UnsafeNoSandbox = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
			for _, e := range next.Skills {
				if e.ReuseCandidate == nil {
					t.Fatalf("%s: no reuse candidate staged", e.Name)
				}
			}
			r := modelRunner(tc.version, nil)
			r.defaultModel = tc.defaultModel
			ro := reuseRun(r)
			tc.tweak(&ro)
			sum, rep := runScore(t, next.Dir, ro)
			if tc.reuse {
				if r.ran() != 0 || len(rep.ReusedSkills) != 5 || !rep.Passed {
					t.Fatalf("ran %d, reused %v, passed %t; want everything reused", r.ran(), rep.ReusedSkills, rep.Passed)
				}
				return
			}
			if r.ran() != next.TotalTrials || sum.Trials != next.TotalTrials || len(sum.Reused) != 0 || len(rep.ReusedSkills) != 0 || !rep.Passed {
				t.Fatalf("ran %d of %d, reused %v, passed %t; want everything run", r.ran(), next.TotalTrials, rep.ReusedSkills, rep.Passed)
			}
		})
	}
}

// An unknown identity never matches, not even an identical unknown one: a
// suite run on it stages no candidate and runs every trial.
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReuseRefusesAnUnknownIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		tweak   func(*RunOptions)
	}{
		{"an unknown runner version (dev build)", "1.0", func(o *RunOptions) { o.RunnerVersion = "" }},
		{"an unknown harness version", "", func(*RunOptions) {}},
		{"an unresolved default model", "1.0", func(o *RunOptions) { o.Model = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := corpusRoot(t)
			run := func(dir string) (*fakeRunner, SuiteRunSummary, SuiteScoreReport) {
				r := modelRunner(tc.version, nil)
				ro := reuseRun(r)
				tc.tweak(&ro)
				sum, rep := runScore(t, dir, ro)
				return r, sum, rep
			}
			base := named(t, "base", SuiteOptions{Root: root, NoReuse: true})
			if _, _, rep := run(base.Dir); !rep.Passed {
				t.Fatalf("base suite: %+v", rep)
			}
			next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
			for _, e := range next.Skills {
				if e.ReuseCandidate != nil {
					t.Errorf("%s: reuse candidate staged from an unknown-identity run", e.Name)
				}
			}
			r, sum, rep := run(next.Dir)
			if r.ran() != next.TotalTrials || sum.Trials != next.TotalTrials || len(sum.Reused) != 0 || len(rep.ReusedSkills) != 0 || !rep.Passed {
				t.Fatalf("ran %d of %d, reused %v, passed %t; want everything run", r.ran(), next.TotalTrials, rep.ReusedSkills, rep.Passed)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestScoreSuiteFailsOnReuseIdentityMismatch(t *testing.T) {
	root := gitCorpus(t)
	base := passingBase(t, root, "base", SuiteOptions{})
	next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
	if _, rep := runScore(t, next.Dir, reuseRun(modelRunner("1.0", nil))); !rep.Passed || len(rep.ReusedSkills) != 5 {
		t.Fatalf("reused suite: passed %t reused %v", rep.Passed, rep.ReusedSkills)
	}
	editFile(t, filepath.Join(next.Dir, runManifestFile), `"model": "acme/m"`, `"model": ""`)
	rep, err := ScoreSuite(next.Dir)
	if err != nil {
		t.Fatalf("ScoreSuite: %v", err)
	}
	if rep.Passed || len(rep.ReusedSkills) != 5 {
		t.Fatalf("score passed %t reused %v; want a failing suite with 5 reused skills", rep.Passed, rep.ReusedSkills)
	}
	for _, s := range rep.Results {
		if s.Passed || s.Reason != ReasonReuseIdentityMismatch {
			t.Errorf("reused %s: passed %t reason %q, want %q", s.Name, s.Passed, s.Reason, ReasonReuseIdentityMismatch)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReuseRefusesTamperedEvidence(t *testing.T) {
	root := corpusRoot(t)
	tamper := func(t *testing.T, dir string) {
		t.Helper()
		recs, _ := filepath.Glob(filepath.Join(dir, "records", "*.json"))
		if len(recs) == 0 {
			t.Fatalf("%s has no records", dir)
		}
		editFile(t, recs[0], `"final_text": "DONE"`, `"final_text": "DONE!"`)
	}

	base := passingBase(t, root, "base", SuiteOptions{})
	tamper(t, filepath.Join(base.Dir, "skills", "solo"))
	next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
	for _, e := range next.Skills {
		if (e.ReuseCandidate == nil) != (e.Name == "solo") {
			t.Errorf("%s staged %+v; a record edited in the source is never a candidate", e.Name, e.ReuseCandidate)
		}
	}

	clean := passingBase(t, root, "clean", SuiteOptions{})
	next = named(t, "edited-after-run", SuiteOptions{Root: root, ReuseFrom: []string{clean.Dir}})
	if _, rep := runScore(t, next.Dir, reuseRun(modelRunner("1.0", nil))); len(rep.ReusedSkills) != 5 {
		t.Fatalf("reused %v, want everything", rep.ReusedSkills)
	}
	tamper(t, filepath.Join(next.Dir, "reused", "author"))
	if _, err := ScoreSuite(next.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("score of a reused record edited after run: err = %v, want ErrRefused", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteNeverReusesAFailedSkill(t *testing.T) {
	failSolo := func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" && strings.Contains(s.Prompt, "c2") {
			return okOutput("nope", 0, true)
		}
		return passing(0)(s)
	}
	invalidSolo := func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" {
			return TrialOutput{Status: StatusInvalid, InvalidReason: "nonzero-exit"}
		}
		return passing(0)(s)
	}
	for _, tc := range []struct {
		name string
		out  func(TrialSpec) TrialOutput
		cap  float64
	}{
		{"a failing case", failSolo, 0},
		{"an invalid trial", invalidSolo, 0},
		{"a budget stop", passing(10_000), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := corpusRoot(t)
			write(t, filepath.Join(root, ".lotan", "skills", "solo", "evals", "evals.json"), `{"schema_version":1,"skill":"solo","evals":[
	 {"id":"c1","mode":"loaded","prompt":"Do solo c1.","expect":{"outcome":{"contains":["DONE"]}}},
	 {"id":"c2","mode":"loaded","prompt":"Do solo c2.","expect":{"outcome":{"contains":["DONE"]}}}]}`)
			base := named(t, "base", SuiteOptions{Root: root, NoReuse: true})
			ro := reuseRun(modelRunner("1.0", tc.out))
			ro.MaxCostUSD, ro.Prices = tc.cap, onePerToken(t)
			_, rep := runScore(t, base.Dir, ro)
			failed := map[string]bool{}
			for _, s := range rep.Results {
				failed[s.Name] = !s.Passed
			}
			if rep.Passed || (tc.cap == 0 && !failed["solo"]) {
				t.Fatalf("base suite passed %t, failed %v", rep.Passed, failed)
			}

			next := named(t, "next", SuiteOptions{Root: root, ReuseFrom: []string{base.Dir}})
			r := modelRunner("1.0", nil)
			_, rep = runScore(t, next.Dir, reuseRun(r))
			if !rep.Passed {
				t.Fatalf("rerun: %+v", rep)
			}
			perSkill := map[string]int{}
			for _, s := range r.calls {
				if s.Skill != nil {
					perSkill[s.Skill.Name]++
				}
			}
			for _, e := range next.Skills {
				switch {
				case failed[e.Name] && (e.ReuseCandidate != nil || perSkill[e.Name] != e.Trials/2):
					t.Errorf("failed %s: staged %t, ran %d with_skill trials of %d; want every case rerun", e.Name, e.ReuseCandidate != nil, perSkill[e.Name], e.Trials/2)
				case !failed[e.Name] && perSkill[e.Name] != 0:
					t.Errorf("passing %s ran %d trials, want it reused", e.Name, perSkill[e.Name])
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteNoReuseRunsEverything(t *testing.T) {
	root := corpusRoot(t)
	t.Chdir(t.TempDir()) // default sources: ./.lotan/eval-runs/*/
	base, err := PrepareSuite(SuiteOptions{Root: root, All: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, rep := runScore(t, base.Dir, reuseRun(modelRunner("1.0", nil))); !rep.Passed {
		t.Fatalf("base: %+v", rep)
	}
	auto, err := PrepareSuite(SuiteOptions{Root: root, All: true})
	if err != nil {
		t.Fatal(err)
	}
	full, err := PrepareSuite(SuiteOptions{Root: root, All: true, NoReuse: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range auto.Skills {
		if e.ReuseCandidate == nil {
			t.Errorf("default discovery staged nothing for %s", e.Name)
		}
	}
	r := modelRunner("1.0", nil)
	sum, rep := runScore(t, full.Dir, reuseRun(r))
	if r.ran() != full.TotalTrials || len(sum.Reused) != 0 || !rep.Passed || len(rep.ReusedSkills) != 0 {
		t.Fatalf("--no-reuse ran %d of %d trials, reused %v", r.ran(), full.TotalTrials, rep.ReusedSkills)
	}
	if _, err := os.Lstat(filepath.Join(full.Dir, "reused")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("--no-reuse staged reused/ evidence")
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSuiteReuseWithProviderRefusalAndWaivers(t *testing.T) {
	root := gitCorpus(t)
	refuseSolo := func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" {
			return TrialOutput{Status: StatusProviderRefused, RawStopReason: "refusal", RefusalReason: "Cyber safeguards flagged this message."}
		}
		return passing(0)(s)
	}

	// 1. Unwaived provider-refused skill is never reused.
	base := named(t, "base", SuiteOptions{Root: root, Filters: []string{"solo", "maker"}, NoReuse: true})
	if _, rep := runScore(t, base.Dir, reuseRun(modelRunner("1.0", refuseSolo))); rep.Passed {
		t.Fatalf("unwaived base suite should fail: %+v", rep)
	}
	unwaivedNext := named(t, "unwaived-next", SuiteOptions{Root: root, Filters: []string{"solo", "maker"}, ReuseFrom: []string{base.Dir}})
	r1 := modelRunner("1.0", refuseSolo)
	_, _ = runScore(t, unwaivedNext.Dir, reuseRun(r1))
	if got := r1.ranSkills(); !slices.Equal(got, []string{"solo"}) {
		t.Fatalf("unwaived solo should rerun, ran %v", got)
	}

	// 2. Waive solo in base; next suite stages waivers_sha256, reuses solo with 0 trials run, and preserves waived count.
	wres, err := WaiveSuite(base.Dir, WaiveOptions{Skill: "solo", Case: "c1", Reason: "verified safety false positive", Actor: "aaron"})
	if err != nil || len(wres.Waivers) != 1 {
		t.Fatalf("WaiveSuite: %+v, %v", wres, err)
	}
	waivedNext := named(t, "waived-next", SuiteOptions{Root: root, Filters: []string{"solo", "maker"}, ReuseFrom: []string{base.Dir}})
	var soloEntry SuiteSkillEntry
	for _, e := range waivedNext.Skills {
		if e.Name == "solo" {
			soloEntry = e
		}
	}
	if soloEntry.ReuseCandidate == nil || soloEntry.ReuseCandidate.WaiversSHA256 == "" {
		t.Fatalf("solo reuse candidate missing waivers_sha256: %+v", soloEntry.ReuseCandidate)
	}
	r2 := modelRunner("1.0", refuseSolo)
	sum2, rep2 := runScore(t, waivedNext.Dir, reuseRun(r2))
	if r2.ran() != 0 || len(sum2.Reused) != 2 || !rep2.Passed || rep2.ProviderRefused != 1 || rep2.Waived != 1 {
		t.Fatalf("reused waived suite: ran=%d reused=%d rep=%+v", r2.ran(), len(sum2.Reused), rep2)
	}

	// 3. WaiveSuite refuses a reused skill.
	if _, err := WaiveSuite(waivedNext.Dir, WaiveOptions{Skill: "solo", Case: "c1", Reason: "rewaive", Actor: "aaron"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("WaiveSuite on reused skill = %v, want ErrRefused", err)
	}

	// 4. Tampering with reused/solo/waivers/ (edit, delete) or planting waivers on unwaived reused/maker/ -> ErrRefused.
	reusedWaiver := filepath.Join(waivedNext.Dir, "reused", "solo", "waivers", wres.Waivers[0].Trial+".json")
	orig, err := os.ReadFile(reusedWaiver)
	if err != nil {
		t.Fatal(err)
	}
	write(t, reusedWaiver, strings.Replace(string(orig), "verified", "tampered", 1))
	if _, err := ScoreSuite(waivedNext.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("ScoreSuite with edited reused waiver = %v, want ErrRefused", err)
	}
	if err := os.Remove(reusedWaiver); err != nil {
		t.Fatal(err)
	}
	if _, err := ScoreSuite(waivedNext.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("ScoreSuite with deleted reused waiver = %v, want ErrRefused", err)
	}
	write(t, reusedWaiver, string(orig))
	if repCheck, err := ScoreSuite(waivedNext.Dir); err != nil || !repCheck.Passed {
		t.Fatalf("ScoreSuite after restoring waiver = %+v, %v", repCheck, err)
	}
	plantedDir := filepath.Join(waivedNext.Dir, "reused", "maker", "waivers")
	if err := os.MkdirAll(plantedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(plantedDir, wres.Waivers[0].Trial+".json"), string(orig))
	if _, err := ScoreSuite(waivedNext.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("ScoreSuite with planted waiver on unwaived reused skill = %v, want ErrRefused", err)
	}

	// 5. Provider-refused record carrying no usage model: waived base is still
	// reused under the same model and not reused under a different model.
	refuseSoloNoModel := func() *fakeRunner {
		return &fakeRunner{version: "1.0", out: func(s TrialSpec) TrialOutput {
			if s.Skill != nil && s.Skill.Name == "solo" {
				return TrialOutput{Status: StatusProviderRefused, RawStopReason: "refusal", RefusalReason: "Cyber safeguards flagged this message."}
			}
			o := passing(0)(s)
			o.Usage.Provider, o.Usage.Model = "acme", "m"
			return o
		}}
	}
	noModelBase := named(t, "no-model-base", SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	if _, rep := runScore(t, noModelBase.Dir, reuseRun(refuseSoloNoModel())); rep.Passed {
		t.Fatalf("unwaived no-model base suite should fail: %+v", rep)
	}
	if _, err := WaiveSuite(noModelBase.Dir, WaiveOptions{Skill: "solo", Case: "c1", Reason: "verified safety false positive", Actor: "aaron"}); err != nil {
		t.Fatalf("WaiveSuite(no-model-base): %v", err)
	}
	sameModel := named(t, "same-model", SuiteOptions{Root: root, Filters: []string{"solo"}, ReuseFrom: []string{noModelBase.Dir}})
	rSame := refuseSoloNoModel()
	sumSame, repSame := runScore(t, sameModel.Dir, reuseRun(rSame))
	if rSame.ran() != 0 || len(sumSame.Reused) != 1 || !repSame.Passed || repSame.ProviderRefused != 1 || repSame.Waived != 1 {
		t.Fatalf("same-model reuse of waived no-model refusal: ran=%d reused=%d rep=%+v", rSame.ran(), len(sumSame.Reused), repSame)
	}
	diffModel := named(t, "diff-model", SuiteOptions{Root: root, Filters: []string{"solo"}, ReuseFrom: []string{noModelBase.Dir}})
	rDiff := refuseSoloNoModel()
	roDiff := reuseRun(rDiff)
	roDiff.Model = "acme/m2"
	sumDiff, err := RunSuite(context.Background(), diffModel.Dir, roDiff)
	if err != nil || rDiff.ran() != 2 || len(sumDiff.Reused) != 0 || sumDiff.Trials != 2 {
		t.Fatalf("different model should not reuse no-model refusal: ran=%d sum=%+v err=%v", rDiff.ran(), sumDiff, err)
	}
}
