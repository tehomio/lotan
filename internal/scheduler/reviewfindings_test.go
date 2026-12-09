package scheduler

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// Review findings are counted, never copied: these suites feed the real
// ledger shapes (build-dispositions.json, review-dispositions.md) through the
// parsers and the tick, and read what the journal and the run directory hold.

// Finding ids and texts the fixtures carry; none may ever be journaled or written.
var reviewFixtureSecrets = []string{
	"rg-cd-unchecked-error", "rg-tests-missing-race", "rg-docs-typo", "rg-cd-naming", "rg-sec-path",
	"rg-tests-flaky", "path:go/secret/leak.go", "research-finding-alpha", "research-finding-beta",
	"The parser leaks the operator token",
}

// reviewGateRecord is one review-gate disposition record in the ledger's real
// shape, holding findings (each "lane:severity:score:id") in one package entry.
func reviewGateRecord(round int, findings ...string) string {
	parts := make([]string, 0, len(findings))
	mustFix := 0
	for _, f := range findings {
		fields := strings.SplitN(f, ":", 4)
		if fields[1] == "must-fix" {
			mustFix++
		}
		parts = append(parts, `{"id":"`+fields[3]+`","lane":"`+fields[0]+`","severity":"`+fields[1]+`","score":`+fields[2]+`}`)
	}
	evidence := "no-findings"
	if len(findings) > 0 {
		evidence = "verified"
	}
	return `{"gate":"review-gate","round":` + strconv.Itoa(round) + `,"state":"clean","classification":"clean",` +
		`"finding_id":"","evidence":"path:go/secret/leak.go","accepted_pin":"maintenance",` +
		`"entries":[{"scope":"package","package":"pkg-a","lanes":["correctness-design","tests","docs-conventions"],` +
		`"security":{"ran":false,"trigger":""},"findings":[` + strings.Join(parts, ",") + `],` +
		`"must_fix":` + strconv.Itoa(mustFix) + `,"evidence_pass":"` + evidence + `","round2":{}}]}`
}

// buildLedgerOf wraps records into a build-dispositions.json document.
func buildLedgerOf(records ...string) string {
	return `{"version":2,"dispositions":[` + strings.Join(records, ",") + `]}`
}

// twoRoundLedger is the real-shape fixture: a review-gate record in round 1
// and round 2 with must-fix, should-fix and nit findings, beside other gates.
var twoRoundLedger = buildLedgerOf(
	`{"gate":"hygiene","round":1,"state":"clean","classification":"clean","finding_id":"","evidence":"path:x"}`,
	reviewGateRecord(1,
		"correctness-design:must-fix:75:rg-cd-unchecked-error",
		"tests:should-fix:25:rg-tests-missing-race",
		"docs-conventions:nit:25:rg-docs-typo"),
	reviewGateRecord(2,
		"correctness-design:must-fix:100:rg-cd-naming",
		"docs-conventions:nit:50:rg-sec-path"),
)

func TestBuildFindingCountsCountsReviewGateFindingsOnly(t *testing.T) {
	counts := func(mustFix, shouldFix, nit int64) map[string]int64 {
		return map[string]int64{
			events.RunReviewFindingsBuildMustFix:   mustFix,
			events.RunReviewFindingsBuildShouldFix: shouldFix,
			events.RunReviewFindingsBuildNit:       nit,
		}
	}
	for _, tc := range []struct {
		name       string
		body       string
		wantCounts map[string]int64
		wantRounds int64
		wantErr    bool
	}{
		{name: "two review-gate rounds", body: twoRoundLedger, wantCounts: counts(2, 1, 2), wantRounds: 2},
		{
			// A remediation record in round 2 adds no round and a
			// package-verify record's findings are not counted.
			name: "other gates are ignored",
			body: buildLedgerOf(
				reviewGateRecord(1, "tests:should-fix:25:rg-tests-flaky"),
				`{"gate":"remediation","round":2,"state":"clean","classification":"clean","finding_id":"","evidence":"path:x"}`,
				strings.Replace(reviewGateRecord(2, "tests:must-fix:75:rg-sec-path"), `"review-gate"`, `"package-verify"`, 1),
			),
			wantCounts: counts(0, 1, 0), wantRounds: 1,
		},
		{name: "no review-gate record", body: buildLedgerOf(), wantCounts: counts(0, 0, 0), wantRounds: 0},
		{name: "an unknown severity", body: buildLedgerOf(reviewGateRecord(1, "tests:blocker:75:rg-tests-flaky")), wantErr: true},
		{name: "not the ledger's JSON", body: `{"dispositions":{}}`, wantErr: true},
		{name: "past 1 MiB", body: twoRoundLedger + strings.Repeat(" ", reviewLedgerMaxBytes), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, rounds, err := buildFindingCounts([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("buildFindingCounts = %v, %d, nil; want an error", got, rounds)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildFindingCounts: %v", err)
			}
			if !maps.Equal(got, tc.wantCounts) || rounds != tc.wantRounds {
				t.Fatalf("buildFindingCounts = %v, %d; want %v, %d", got, rounds, tc.wantCounts, tc.wantRounds)
			}
		})
	}
}

// reviewWorld is a drains world with one running Build run whose worktree
// exists on disk.
type reviewWorld struct {
	*world
	runID    string
	worktree string
	mtime    time.Time
}

func newReviewWorld(t *testing.T) *reviewWorld {
	t.Helper()
	w := newDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "x"))
	w.tick()
	run := w.run("tevel-a1")
	if !run.Active() || run.Worktree == "" {
		t.Fatalf("fixture run is not active with a worktree: %+v", run)
	}
	if err := os.MkdirAll(run.Worktree, 0o755); err != nil {
		t.Fatalf("make worktree: %v", err)
	}
	return &reviewWorld{world: w, runID: run.RunID, worktree: run.Worktree, mtime: worldNow}
}

// writeLedger writes body as the worktree's build-dispositions.json with a
// fresh modification time, or with the previous one when keepMtime is set.
func (r *reviewWorld) writeLedger(body string, keepMtime bool) {
	r.t.Helper()
	path := filepath.Join(r.worktree, buildDispositionsFile)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		r.t.Fatalf("write ledger: %v", err)
	}
	if !keepMtime {
		r.mtime = r.mtime.Add(time.Minute)
	}
	if err := os.Chtimes(path, r.mtime, r.mtime); err != nil {
		r.t.Fatalf("set ledger mtime: %v", err)
	}
}

// samples is every run.review_findings the run's journal holds.
func (r *reviewWorld) samples() []events.Event {
	r.t.Helper()
	var out []events.Event
	for _, record := range r.journal(r.runID) {
		if record.Event == events.RunReviewFindings {
			out = append(out, record)
		}
	}
	return out
}

// requireSamples fails unless exactly n samples are journaled and returns the last.
func (r *reviewWorld) requireSamples(n int, why string) events.Event {
	r.t.Helper()
	got := r.samples()
	if len(got) != n {
		r.t.Fatalf("%s: %d run.review_findings journaled, want %d: %v", why, len(got), n, got)
	}
	if n == 0 {
		return events.Event{}
	}
	return got[n-1]
}

// requireCounts fails unless sample carries exactly the scheduler actor, counts and rounds.
func requireCounts(t *testing.T, sample events.Event, mustFix, shouldFix, nit, rounds int64) {
	t.Helper()
	want := reviewProjection{counts: map[string]int64{
		events.RunReviewFindingsBuildMustFix:   mustFix,
		events.RunReviewFindingsBuildShouldFix: shouldFix,
		events.RunReviewFindingsBuildNit:       nit,
	}, rounds: rounds}
	got, ok := projectionOf(sample.Data)
	if !ok || !got.equal(want) || len(sample.Data) != 2 || sample.Actor != events.ActorScheduler {
		t.Fatalf("run.review_findings = %v (actor %s), want counts %v rounds %d by the scheduler",
			sample.Data, sample.Actor, want.counts, rounds)
	}
}

// requireNoFindingText fails if any journal byte under the state directory
// carries a fixture finding id or text.
func requireNoFindingText(t *testing.T, root string) {
	t.Helper()
	journals := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		journals++
		for _, secret := range reviewFixtureSecrets {
			if strings.Contains(string(body), secret) {
				t.Errorf("%s carries finding text %q", path, secret)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if journals == 0 {
		t.Fatalf("no journal under %s to inspect", root)
	}
}

func TestReviewFindingsSampledByTickSurviveTheWorktreeRemoval(t *testing.T) {
	r := newReviewWorld(t)
	r.writeLedger(twoRoundLedger, false)

	r.tick()
	requireCounts(t, r.requireSamples(1, "first sample"), 2, 1, 2, 2)

	// The Build report step removes the run worktree.
	if err := os.RemoveAll(r.worktree); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}
	report := r.tick()
	requireCounts(t, r.requireSamples(1, "after the worktree is gone"), 2, 1, 2, 2)
	if len(report.Errors) != 0 {
		t.Fatalf("a removed worktree is reported: %v", report.Errors)
	}
	requireNoFindingText(t, r.S.Config.StateDir)
}

func TestReviewFindingsJournalOnlyAChangedProjection(t *testing.T) {
	r := newReviewWorld(t)
	r.writeLedger(twoRoundLedger, false)
	r.tick()
	r.requireSamples(1, "first sample")

	// New content under the same modification time is not read at all.
	r.writeLedger(buildLedgerOf(reviewGateRecord(1, "tests:nit:25:rg-tests-flaky")), true)
	r.tick()
	r.requireSamples(1, "unchanged mtime")

	// A rewrite with other ids and order but the same counts and rounds.
	sameProjection := buildLedgerOf(
		reviewGateRecord(2, "tests:nit:50:rg-tests-flaky", "correctness-design:must-fix:75:rg-cd-naming"),
		reviewGateRecord(1, "docs-conventions:nit:25:rg-docs-typo", "tests:should-fix:50:rg-tests-missing-race",
			"correctness-design:must-fix:100:rg-cd-unchecked-error"),
	)
	r.writeLedger(sameProjection, false)
	r.tick()
	r.requireSamples(1, "same projection")

	// A restarted scheduler reads its last sample back from the journal.
	r.S.reviewSamples = map[string]reviewSample{}
	r.writeLedger(sameProjection, false)
	r.tick()
	r.requireSamples(1, "same projection after a restart")

	// A ledger that does not parse is reported once, until it changes.
	r.writeLedger(buildLedgerOf(reviewGateRecord(1, "tests:blocker:75:rg-tests-flaky")), false)
	if report := r.tick(); len(report.Errors) != 1 {
		t.Fatalf("an unknown severity reports %v, want one error", report.Errors)
	}
	if report := r.tick(); len(report.Errors) != 0 {
		t.Fatalf("an unchanged unparseable ledger reports again: %v", report.Errors)
	}
	r.requireSamples(1, "unparseable ledger")

	r.writeLedger(buildLedgerOf(reviewGateRecord(1, "tests:should-fix:25:rg-tests-flaky")), false)
	r.tick()
	requireCounts(t, r.requireSamples(2, "changed projection"), 0, 1, 0, 1)
	requireNoFindingText(t, r.S.Config.StateDir)
}

// researchLedger is a review-dispositions.md with two disposition-round
// blocks, plus a classification line outside any block and one inside a
// fence of another kind, neither of which counts.
const researchLedger = "# Review dispositions\n\n" +
	"classification: critical\n\n" +
	"```yaml disposition-round\nround: 1\noutcome: open-findings\nfindings:\n" +
	"- id: research-finding-alpha\n  classification: material\n  disposition: open\n" +
	"  summary: The parser leaks the operator token\n" +
	"- id: research-finding-beta\n  classification: advisory\n  disposition: fixed\n```\n\n" +
	"```yaml\nclassification: critical\n```\n\n" +
	"```yaml disposition-round\r\nround: 2\r\nfindings:\r\n" +
	"- id: research-finding-alpha\r\n  classification:   critical  \r\n```\r\n"

// researchRig is a scheduler with a Research run whose worktree holds
// researchLedger for change demo-change.
type researchRig struct {
	s      *Scheduler
	bf     *beads.Fake
	run    model.RunState
	runDir string
}

func newResearchRig(t *testing.T) researchRig {
	t.Helper()
	s, _, _, bf, _, _ := newWatchScheduler(t)
	run := model.RunState{
		RunID: "tevel-r1", BeadID: "tevel-r1", Workflow: events.WorkflowResearch,
		Worktree: filepath.Join(t.TempDir(), "wt"),
	}
	change := filepath.Join(run.Worktree, "openspec", "changes", "demo-change")
	runDir := s.Config.RunDir(run.RunID)
	for _, dir := range []string{change, runDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(change, researchDispositionsFile), []byte(researchLedger), 0o644); err != nil {
		t.Fatalf("write ledger: %v", err)
	}
	return researchRig{s: s, bf: bf, run: run, runDir: runDir}
}

func withChange(change string) beads.BeadOption {
	return beads.WithField("metadata", `{"openspec_change":"`+change+`"}`)
}

func TestResearchFindingsCaptureCountsDispositionRounds(t *testing.T) {
	rig := newResearchRig(t)
	if err := rig.s.captureResearchFindings(rig.run, beads.Bead(rig.run.BeadID, "goal", withChange("demo-change"))); err != nil {
		t.Fatalf("captureResearchFindings: %v", err)
	}
	counts, rounds, ok := readResearchFindings(rig.runDir)
	want := map[string]int64{researchCritical: 1, researchMaterial: 1, researchAdvisory: 1}
	if !ok || rounds != 2 || !maps.Equal(counts, want) {
		t.Fatalf("readResearchFindings = %v, %d, %v; want %v, 2, true", counts, rounds, ok, want)
	}
	path := filepath.Join(rig.runDir, researchFindingsFile)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s: mode %v, err %v; want 0600", researchFindingsFile, info, err)
	}
	body, _ := os.ReadFile(path)
	for _, secret := range reviewFixtureSecrets {
		if strings.Contains(string(body), secret) {
			t.Fatalf("%s carries finding text %q: %s", researchFindingsFile, secret, body)
		}
	}

	if err := os.WriteFile(path, []byte(`{"counts":{"research:critical":1},"rounds":2}`), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, _, ok := readResearchFindings(rig.runDir); ok {
		t.Fatal("readResearchFindings accepted a file missing two counts")
	}
}

func TestResearchFindingsCaptureIsAGapWithoutAResearchChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build bool
		rec   beads.Record
	}{
		{name: "not a Research run", build: true, rec: beads.Bead("tevel-r1", "goal", withChange("demo-change"))},
		{name: "no change in tracker metadata", rec: beads.Bead("tevel-r1", "goal")},
		{name: "the change has no ledger", rec: beads.Bead("tevel-r1", "goal", withChange("other-change"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newResearchRig(t)
			if tc.build {
				rig.run.Workflow = events.WorkflowBuild
			}
			if err := rig.s.captureResearchFindings(rig.run, tc.rec); err != nil {
				t.Fatalf("captureResearchFindings: %v", err)
			}
			if _, err := os.Stat(filepath.Join(rig.runDir, researchFindingsFile)); !os.IsNotExist(err) {
				t.Fatalf("%s written for a gap (stat err %v)", researchFindingsFile, err)
			}
		})
	}
}

// When the goal bead names no change, the change comes from the Research
// molecule root this run declared, and only when that root's metadata ties it
// to this run's bead.
func TestResearchFindingsCaptureReadsTheChangeOffTheRunsResearchRoot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		goalBead  string
		wantFound bool
	}{
		{name: "root of this run's goal bead", goalBead: "tevel-r1", wantFound: true},
		{name: "root of another goal bead", goalBead: "tevel-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newResearchRig(t)
			const root = "tevel-mol-r1"
			if _, err := rig.s.Store.Record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
				"root": root, "beads": []any{root + ".a"}, "poured_by": rig.run.RunID,
			}, events.ActorWorker); err != nil {
				t.Fatalf("declare molecule: %v", err)
			}
			rig.bf.Records[root] = beads.Bead(root, "research", beads.WithField("metadata",
				`{"workflow":"research","openspec_change":"demo-change","goal_bead":"`+tc.goalBead+`"}`))
			if err := rig.s.captureResearchFindings(rig.run, beads.Bead(rig.run.BeadID, "goal")); err != nil {
				t.Fatalf("captureResearchFindings: %v", err)
			}
			_, rounds, ok := readResearchFindings(rig.runDir)
			if ok != tc.wantFound || (ok && rounds != 2) {
				t.Fatalf("readResearchFindings ok=%v rounds=%d; want ok=%v", ok, rounds, tc.wantFound)
			}
		})
	}
}
