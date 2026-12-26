package skilleval

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// storeRun is reuseRun publishing to store.
func storeRun(r Runner, store string) RunOptions {
	ro := reuseRun(r)
	ro.EvidenceStore = store
	return ro
}

// publishedBase runs a full, passing --no-reuse suite of root that
// publishes to store, then deletes the suite directory: only the store
// keeps its evidence.
func publishedBase(t *testing.T, root, store string) SuitePrepareResult {
	t.Helper()
	base := named(t, "base", SuiteOptions{Root: root, NoReuse: true})
	if _, rep := runScore(t, base.Dir, storeRun(modelRunner("1.0", nil), store)); !rep.Passed {
		t.Fatalf("base suite: %+v", rep)
	}
	if err := os.RemoveAll(base.Dir); err != nil {
		t.Fatal(err)
	}
	return base
}

func stagedSkills(res SuitePrepareResult) []string {
	out := []string{}
	for _, e := range res.Skills {
		if e.ReuseCandidate != nil {
			out = append(out, e.Name)
		}
	}
	return out
}

var allSkills = []string{"author", "maker", "router", "router-child", "solo"}

// storeEntryDirs are every directory (entries, temporaries) the store holds
// for a skill, across reuse keys.
func storeEntryDirs(t *testing.T, store, name string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(store, "skills", name, "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreOutlivesTheSourceSuite(t *testing.T) {
	t.Chdir(t.TempDir()) // no default .lotan/eval-runs sources
	store := filepath.Join(t.TempDir(), "store")
	base := publishedBase(t, gitCorpus(t), store)
	other := corpusRoot(t) // identical content, another root

	next := named(t, "next", SuiteOptions{Root: other, EvidenceStore: store})
	if got := stagedSkills(next); !slices.Equal(got, allSkills) {
		t.Fatalf("staged %v from the store, want every skill", got)
	}
	r := modelRunner("1.0", nil)
	sum, rep := runScore(t, next.Dir, storeRun(r, store))
	if r.ran() != 0 || sum.Trials != 0 || !rep.Passed || !slices.Equal(rep.ReusedSkills, allSkills) {
		t.Fatalf("ran %d trials, score passed %t reused %v; want everything reused", r.ran(), rep.Passed, rep.ReusedSkills)
	}
	for _, s := range rep.Results {
		if s.Evidence.Source != DecisionReused || s.Evidence.Suite != "base" || s.Evidence.Commit != base.Commit || base.Commit == "" {
			t.Errorf("%s evidence = %+v, want reused from base@%s", s.Name, s.Evidence, base.Commit)
		}
	}

	editFile(t, skillSrc(other, "solo"), "Alone.", "Alone, revised.")
	edited := named(t, "edited", SuiteOptions{Root: other, EvidenceStore: store})
	r = modelRunner("1.0", nil)
	if _, rep := runScore(t, edited.Dir, storeRun(r, store)); !slices.Equal(r.ranSkills(), []string{"solo"}) ||
		!rep.Passed || len(rep.ReusedSkills) != 4 {
		t.Fatalf("after a body edit ran %v, reused %v; want solo alone run", r.ranSkills(), rep.ReusedSkills)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreReuseRequiresTheSameRun(t *testing.T) {
	t.Chdir(t.TempDir())
	root := corpusRoot(t)
	store := filepath.Join(t.TempDir(), "store")
	publishedBase(t, root, store)
	for _, tc := range []struct {
		name  string
		tweak func(*RunOptions)
	}{
		{"another model", func(o *RunOptions) { o.Model = "acme/other" }},
		{"another runner version", func(o *RunOptions) { o.RunnerVersion = "v1.2.4" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := named(t, "next", SuiteOptions{Root: root, EvidenceStore: store})
			if got := stagedSkills(next); !slices.Equal(got, allSkills) {
				t.Fatalf("staged %v, want every skill", got)
			}
			r := modelRunner("1.0", nil)
			ro := storeRun(r, store)
			tc.tweak(&ro)
			if sum, rep := runScore(t, next.Dir, ro); r.ran() != next.TotalTrials || len(sum.Reused) != 0 || len(rep.ReusedSkills) != 0 {
				t.Fatalf("ran %d of %d trials, reused %v; want nothing reused", r.ran(), next.TotalTrials, rep.ReusedSkills)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreSkipsTamperedEntries(t *testing.T) {
	t.Chdir(t.TempDir())
	root := corpusRoot(t)
	store := filepath.Join(t.TempDir(), "store")
	publishedBase(t, root, store)
	recs, _ := filepath.Glob(filepath.Join(store, "skills", "solo", "*", "*", "records", "*.json"))
	if len(recs) == 0 {
		t.Fatal("the store holds no solo records")
	}
	editFile(t, recs[0], `"final_text": "DONE"`, `"final_text": "DONE!"`)
	next, err := PrepareSuite(SuiteOptions{Root: root, All: true, EvidenceStore: store, Out: filepath.Join(t.TempDir(), "next")})
	if err != nil {
		t.Fatalf("prepare over a tampered store entry: %v", err)
	}
	if got := stagedSkills(next); !slices.Equal(got, []string{"author", "maker", "router", "router-child"}) {
		t.Fatalf("staged %v; a tampered entry is never a candidate", got)
	}
}

// A failing skill is published as history but never staged, and a later
// failure never displaces a passing entry.
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreNeverStagesAFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	root := corpusRoot(t)
	store := filepath.Join(t.TempDir(), "store")
	failSolo := modelRunner("1.0", func(s TrialSpec) TrialOutput {
		if s.Skill != nil && s.Skill.Name == "solo" {
			return okOutput("nope", 0, true)
		}
		return passing(0)(s)
	})
	failed := named(t, "failed", SuiteOptions{Root: root, NoReuse: true})
	if _, rep := runScore(t, failed.Dir, storeRun(failSolo, store)); rep.Passed {
		t.Fatal("the failing suite passed")
	}
	if len(storeEntryDirs(t, store, "solo")) != 1 {
		t.Fatalf("the failing solo result was not published: %v", storeEntryDirs(t, store, "solo"))
	}
	next := named(t, "next", SuiteOptions{Root: root, EvidenceStore: store})
	if got := stagedSkills(next); slices.Contains(got, "solo") || len(got) != 4 {
		t.Fatalf("staged %v; a failure is never staged", got)
	}
	if _, rep := runScore(t, next.Dir, storeRun(modelRunner("1.0", nil), store)); !rep.Passed {
		t.Fatalf("passing rerun: %+v", rep)
	}

	again := named(t, "again", SuiteOptions{Root: root, NoReuse: true})
	if _, rep := runScore(t, again.Dir, storeRun(failSolo, store)); rep.Passed {
		t.Fatal("the second failing suite passed")
	}
	last := named(t, "last", SuiteOptions{Root: root, EvidenceStore: store})
	if got := stagedSkills(last); !slices.Equal(got, allSkills) {
		t.Fatalf("staged %v; a later failure replaced the passing solo entry", got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreNoReuseStagesNothing(t *testing.T) {
	t.Chdir(t.TempDir())
	root := corpusRoot(t)
	store := filepath.Join(t.TempDir(), "store")
	publishedBase(t, root, store)
	full := named(t, "full", SuiteOptions{Root: root, NoReuse: true, EvidenceStore: store})
	if got := stagedSkills(full); len(got) != 0 {
		t.Fatalf("--no-reuse staged %v from the store", got)
	}
	if _, err := os.Lstat(filepath.Join(full.Dir, "reused")); !os.IsNotExist(err) {
		t.Fatalf("--no-reuse wrote reused/: %v", err)
	}
}

// --reuse-from adds to the store: prepare backfills it, concurrently too,
// so the evidence survives the source suite.
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestEvidenceStoreBackfillsFromReuseSources(t *testing.T) {
	t.Chdir(t.TempDir())
	root := corpusRoot(t)
	store := filepath.Join(t.TempDir(), "store")
	base := passingBase(t, root, "base", SuiteOptions{}) // ran without a store
	if dirs, _ := filepath.Glob(filepath.Join(store, "*")); len(dirs) != 0 {
		t.Fatalf("a run without a store published %v", dirs)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = PrepareSuite(SuiteOptions{Root: root, All: true, ReuseFrom: []string{base.Dir}, EvidenceStore: store,
				Out: filepath.Join(t.TempDir(), "concurrent")})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent prepare %d: %v", i, err)
		}
	}
	for _, name := range allSkills {
		if dirs := storeEntryDirs(t, store, name); len(dirs) != 1 || strings.Contains(filepath.Base(dirs[0]), ".") {
			t.Errorf("%s store entries = %v, want exactly one", name, dirs)
		}
	}

	if err := os.RemoveAll(base.Dir); err != nil {
		t.Fatal(err)
	}
	next := named(t, "next", SuiteOptions{Root: root, EvidenceStore: store})
	if got := stagedSkills(next); !slices.Equal(got, allSkills) {
		t.Fatalf("staged %v after the source suite was deleted, want every skill", got)
	}
	r := modelRunner("1.0", nil)
	if _, rep := runScore(t, next.Dir, storeRun(r, store)); r.ran() != 0 || !rep.Passed || rep.Results[0].Evidence.Suite != "base" {
		t.Fatalf("ran %d trials, score %+v; want every skill reused from base", r.ran(), rep)
	}
}
