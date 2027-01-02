package closeout

import (
	"cmp"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

type recordSink struct {
	holds   []string
	errors  []string
	upserts []model.EpicCloseout
	clears  []string
	passed  []Facts
}

func (s *recordSink) Hold(kind, detail string)          { s.holds = append(s.holds, kind+":"+detail) }
func (s *recordSink) Error(msg string)                  { s.errors = append(s.errors, msg) }
func (s *recordSink) Upsert(c model.EpicCloseout) error { s.upserts = append(s.upserts, c); return nil }
func (s *recordSink) Clear(reason string) error         { s.clears = append(s.clears, reason); return nil }
func (s *recordSink) Passed(f Facts)                    { s.passed = append(s.passed, f) }

type panicRunner struct{ t *testing.T }

func (r panicRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.t.Fatalf("unexpected command execution: %v", argv)
	return process.CommandResult{}, nil
}

func TestGateShortCircuitsPostMergeWithoutTouchingGitOrForge(t *testing.T) {
	sink := &recordSink{}
	// Forge that would fail if any method is invoked (even on a retained
	// squash-merged epic/<id> branch).
	ff := &forge.Fake{}
	prev := model.EpicCloseout{
		Epic:        "lotan-e1",
		Stage:       model.CloseoutPostMerge,
		PRNumber:    42,
		PRURL:       "https://github.com/org/repo/pull/42",
		MergeSHA:    "deadbeef",
		ReleaseMode: "release-please",
		ReleaseTag:  "v1.2.3",
	}
	g := Gate{
		Rec:           beads.Record{ID: "lotan-e1", Title: "Epic"},
		Prev:          prev,
		Active:        true,
		Forge:         ff,
		Runner:        panicRunner{t: t},
		Repo:          "/nonexistent",
		Base:          "origin/main",
		Remote:        "origin",
		Head:          "epic/lotan-e1",
		DefaultBranch: "main",
		Sink:          sink,
	}

	hold, engaged, err := g.Run()
	if hold || engaged || err != nil {
		t.Fatalf("Run() = (hold=%v, engaged=%v, err=%v), want (false, false, nil)", hold, engaged, err)
	}
	if len(sink.holds) != 0 || len(sink.errors) != 0 || len(sink.upserts) != 0 || len(sink.clears) != 0 {
		t.Fatalf("unexpected sink side effects: holds=%v errors=%v upserts=%v clears=%v",
			sink.holds, sink.errors, sink.upserts, sink.clears)
	}
	if len(ff.Created) != 0 {
		t.Fatalf("unexpected PRs created: %+v", ff.Created)
	}
	want := Facts{
		PRNumber:    42,
		PRURL:       "https://github.com/org/repo/pull/42",
		MergeSHA:    "deadbeef",
		ReleaseMode: "release-please",
		ReleaseTag:  "v1.2.3",
	}
	if len(sink.passed) != 1 || sink.passed[0] != want {
		t.Fatalf("Passed = %+v, want [%+v]", sink.passed, want)
	}
}

func TestGateForwardsFullFactsOnReleaseNonePass(t *testing.T) {
	sink := &recordSink{}
	ff := &forge.Fake{
		ByBranch: map[string]model.PullRequest{
			"epic/lotan-e1": {
				Number:   99,
				URL:      "https://github.com/org/repo/pull/99",
				State:    model.PrMerged,
				HeadSHA:  "aaa111",
				MergeSHA: "bbb222",
			},
		},
	}
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", "/repo", "ls-remote"}, "aaa111\trefs/heads/epic/lotan-e1\n", 0)
	runner.Register([]string{"git", "-C", "/repo", "rev-list"}, "1\n", 0)
	g := Gate{
		Rec:           beads.Record{ID: "lotan-e1", Title: "Epic"},
		Forge:         ff,
		Runner:        runner,
		Repo:          "/repo",
		Base:          "origin/main",
		Remote:        "origin",
		Head:          "epic/lotan-e1",
		DefaultBranch: "main",
		ResolveRelease: func([]string) (lifecycleconfig.Release, error) {
			var rel lifecycleconfig.Release
			rel.Value = releaseModeNone
			return rel, nil
		},
		Sink: sink,
	}

	hold, engaged, err := g.Run()
	if hold || !engaged || err != nil {
		t.Fatalf("Run() = (hold=%v, engaged=%v, err=%v), want (false, true, nil)", hold, engaged, err)
	}
	want := Facts{
		PRNumber:    99,
		PRURL:       "https://github.com/org/repo/pull/99",
		MergeSHA:    "bbb222",
		ReleaseMode: releaseModeNone,
	}
	if len(sink.passed) != 1 || sink.passed[0] != want {
		t.Fatalf("Passed = %+v, want [%+v]", sink.passed, want)
	}
}

const rpConfig = `{"packages": {
  "rust/crates/zaphon": {"component": "asherah/zaphon"},
  "java/ae2-otel-mod": {"component": "mods/ae2otel"},
  "mods/plain": {}
}}`

const pkgConfig = `{"packages": {
  "libs/core": {"package-name": "@acme/core"},
  "libs/util": {"package-name": "util-pkg"},
  "tools/cli": {}
}}`

func rpRef(number int64, component string, state model.PrState, merged int) github.PullRequestRef {
	head := "release-please--branches--main"
	if component != "" {
		head += "--components--" + component
	}
	ref := github.PullRequestRef{Number: number, State: state, HeadRefName: head, BaseRefName: "main"}
	if state == model.PrMerged {
		ref.MergeSHA = "rp-merge-" + strconv.FormatInt(number, 10)
		ref.MergedAt = time.Date(2026, 1, 1, merged, 0, 0, 0, time.UTC)
	}
	return ref
}

// runReleasePleaseGate runs a closeout gate whose epic merged at "epic-merge"
// (changing paths, per git diff-tree; config is the release-please-config.json
// there, "" for none) against pulls, and returns the sink.
// tags scripts `git tag --points-at <sha>`; runsFor overrides the workflow
// runs on a merge SHA (every merged PR otherwise has one successful run).
func runReleasePleaseGate(
	t *testing.T, paths []string, config string, pulls []github.PullRequestRef,
	tags map[string]string, runsFor map[string][]github.WorkflowRun,
) (*recordSink, bool) {
	t.Helper()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", "/repo", "ls-remote"}, "", 2)
	if paths == nil {
		runner.Register([]string{"git", "-C", "/repo", "diff-tree"}, "", 128)
	} else {
		runner.Register([]string{"git", "-C", "/repo", "diff-tree", "--no-commit-id", "--name-only", "-r", "-m", "--first-parent", "epic-merge"},
			strings.Join(paths, "\n")+"\n", 0)
	}
	if config == "" {
		runner.Register([]string{"git", "-C", "/repo", "show", "epic-merge:release-please-config.json"}, "", 128)
	} else {
		runner.Register([]string{"git", "-C", "/repo", "show", "epic-merge:release-please-config.json"}, config, 0)
	}
	for sha, tag := range tags {
		runner.Register([]string{"git", "-C", "/repo", "tag", "--points-at", sha}, tag+"\n", 0)
	}
	success := func(id int64) []github.WorkflowRun {
		return []github.WorkflowRun{{DatabaseID: id, WorkflowName: "release-please", Status: "completed", Conclusion: "success"}}
	}
	runs := map[string][]github.WorkflowRun{"epic-merge": success(1)}
	for _, pr := range pulls {
		if pr.MergeSHA != "" {
			runs[pr.MergeSHA] = success(pr.Number)
		}
	}
	maps.Copy(runs, runsFor)
	sink := &recordSink{}
	g := Gate{
		Rec:           beads.Record{ID: "lotan-e1", Title: "Epic"},
		Prev:          model.EpicCloseout{Stage: model.CloseoutAwaitingReleasePR, MergeSHA: "epic-merge", PRNumber: 7},
		Active:        true,
		Forge:         &forge.Fake{RunsBySHA: runs, Pulls: pulls},
		Runner:        runner,
		Repo:          "/repo",
		Base:          "origin/main",
		Remote:        "origin",
		Head:          "epic/lotan-e1",
		DefaultBranch: "main",
		ResolveRelease: func([]string) (lifecycleconfig.Release, error) {
			var rel lifecycleconfig.Release
			rel.Value = releaseModeReleasePlease
			return rel, nil
		},
		Sink: sink,
	}
	hold, _, err := g.Run()
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	return sink, hold
}

func TestGateMatchesReleasePleasePRsByChangedComponent(t *testing.T) {
	openZaphon := rpRef(10, "asherah/zaphon", model.PrOpen, 0)
	openMod := rpRef(11, "mods/ae2otel", model.PrOpen, 0)
	mergedZaphon := rpRef(10, "asherah/zaphon", model.PrMerged, 3)
	mergedMod := rpRef(11, "mods/ae2otel", model.PrMerged, 2)
	zaphonPath := "rust/crates/zaphon/src/lib.rs"
	modPath := "java/ae2-otel-mod/build.gradle"

	tests := []struct {
		name      string
		paths     []string
		config    string
		pulls     []github.PullRequestRef
		wantHold  bool
		wantPR    int // release PR the stage records; 0 when the gate passes
		wantPass  bool
		wantTag   string // release tag the passing gate records
		tags      map[string]string
		runs      map[string][]github.WorkflowRun
		wantStage model.CloseoutStage // overrides awaiting-release-pr when set
	}{
		{
			name:  "config maps the logical component to its directory and skips unrelated PRs",
			paths: []string{zaphonPath}, config: rpConfig,
			pulls:    []github.PullRequestRef{openMod, openZaphon},
			wantHold: true, wantPR: 10,
		},
		{
			name:  "no touched component has a release PR so nothing was released",
			paths: []string{"docs/readme.md"}, config: rpConfig,
			pulls:    []github.PullRequestRef{openMod, openZaphon},
			wantPass: true,
		},
		{
			name:  "component name is the directory when there is no config",
			paths: []string{"mods/ae2otel/src/Main.java"}, config: "",
			pulls:    []github.PullRequestRef{openZaphon, openMod},
			wantHold: true, wantPR: 11,
		},
		{
			name:  "two touched components hold on the open PR while one is unmerged",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls:    []github.PullRequestRef{mergedZaphon, openMod},
			wantHold: true, wantPR: 11,
		},
		{
			// Merged: zaphon #10 at 03:00, mod #11 at 02:00. Dropping either
			// component from the touched set would leave an uncovered open PR
			// (hold) or change the covering merge (tag), so a pass with the
			// latest-merged tag proves both were matched.
			name:  "two touched components pass on the latest-merged covering PR",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls: []github.PullRequestRef{
				rpRef(12, "asherah/zaphon", model.PrOpen, 0), mergedMod, rpRef(13, "mods/ae2otel", model.PrOpen, 0), mergedZaphon,
			},
			tags:     map[string]string{"rp-merge-10": "zaphon-v1", "rp-merge-11": "mod-v1"},
			wantPass: true, wantTag: "zaphon-v1",
		},
		{
			name:  "two touched components pass on the latest-merged covering PR whichever component it is",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls: []github.PullRequestRef{
				rpRef(10, "asherah/zaphon", model.PrMerged, 2), rpRef(11, "mods/ae2otel", model.PrMerged, 3),
				rpRef(12, "asherah/zaphon", model.PrOpen, 0), rpRef(13, "mods/ae2otel", model.PrOpen, 0),
			},
			tags:     map[string]string{"rp-merge-10": "zaphon-v1", "rp-merge-11": "mod-v1"},
			wantPass: true, wantTag: "mod-v1",
		},
		{
			name:  "equal merge times pick the higher PR number",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls: []github.PullRequestRef{
				rpRef(10, "asherah/zaphon", model.PrMerged, 2), rpRef(11, "mods/ae2otel", model.PrMerged, 2),
			},
			tags:     map[string]string{"rp-merge-10": "zaphon-v1", "rp-merge-11": "mod-v1"},
			wantPass: true, wantTag: "mod-v1",
		},
		{
			name:  "the last component to merge decides: its release run in progress holds though an earlier component's succeeded",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls:    []github.PullRequestRef{rpRef(10, "asherah/zaphon", model.PrMerged, 2), rpRef(11, "mods/ae2otel", model.PrMerged, 3)},
			runs:     map[string][]github.WorkflowRun{"rp-merge-11": {{DatabaseID: 99, WorkflowName: "release-please", Status: "in_progress"}}},
			wantHold: true, wantPR: 11, wantStage: model.CloseoutAwaitingRelease,
		},
		{
			name:  "the last component to merge decides: its release run failing fails though an earlier component's succeeded",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls: []github.PullRequestRef{rpRef(10, "asherah/zaphon", model.PrMerged, 2), rpRef(11, "mods/ae2otel", model.PrMerged, 3)},
			runs: map[string][]github.WorkflowRun{
				"rp-merge-11": {{DatabaseID: 99, WorkflowName: "release-please", Status: "completed", Conclusion: "failure"}},
			},
			wantHold: true, wantPR: 11, wantStage: model.CloseoutReleaseFailed,
		},
		{
			name:  "package-name maps a component without an explicit component to its directory",
			paths: []string{"libs/util/src/index.ts"}, config: pkgConfig,
			pulls:    []github.PullRequestRef{rpRef(40, "util-pkg", model.PrOpen, 0), rpRef(41, "core", model.PrOpen, 0)},
			wantHold: true, wantPR: 40,
		},
		{
			name:  "a scoped package-name maps by its unscoped suffix",
			paths: []string{"libs/core/src/index.ts"}, config: pkgConfig,
			pulls:    []github.PullRequestRef{rpRef(40, "util-pkg", model.PrOpen, 0), rpRef(41, "core", model.PrOpen, 0)},
			wantHold: true, wantPR: 41,
		},
		{
			name:  "a unique directory base name maps a package with no component or package-name",
			paths: []string{"tools/cli/main.go"}, config: pkgConfig,
			pulls:    []github.PullRequestRef{rpRef(40, "util-pkg", model.PrOpen, 0), rpRef(42, "cli", model.PrOpen, 0)},
			wantHold: true, wantPR: 42,
		},
		{
			name:  "a merged component PR covers the epic though a later one is open for it",
			paths: []string{zaphonPath}, config: rpConfig,
			pulls:    []github.PullRequestRef{rpRef(12, "asherah/zaphon", model.PrOpen, 0), mergedZaphon},
			wantPass: true,
		},
		{
			name:  "single-package PR matches unconditionally",
			paths: []string{"src/main.go"}, config: "",
			pulls:    []github.PullRequestRef{rpRef(20, "", model.PrOpen, 0)},
			wantHold: true, wantPR: 20,
		},
		{
			name:  "single-package merged PR covers the epic",
			paths: []string{"src/main.go"}, config: "",
			pulls:    []github.PullRequestRef{rpRef(20, "", model.PrMerged, 1), rpRef(21, "", model.PrOpen, 0)},
			wantPass: true,
		},
		{
			name:  "root package matches any path",
			paths: []string{"src/main.go"}, config: `{"packages": {".": {"component": "app"}}}`,
			pulls:    []github.PullRequestRef{rpRef(30, "app", model.PrOpen, 0)},
			wantHold: true, wantPR: 30,
		},
		{
			name:  "unreadable changed paths fall back to the first open PR",
			paths: nil, config: rpConfig,
			pulls:    []github.PullRequestRef{openMod, openZaphon},
			wantHold: true, wantPR: 11,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sink, hold := runReleasePleaseGate(t, tt.paths, tt.config, tt.pulls, tt.tags, tt.runs)
			if hold != tt.wantHold {
				t.Fatalf("hold = %v, want %v (errors=%v holds=%v)", hold, tt.wantHold, sink.errors, sink.holds)
			}
			if tt.wantPass != (len(sink.passed) == 1) {
				t.Fatalf("passed = %+v, want passed=%v (holds=%v)", sink.passed, tt.wantPass, sink.holds)
			}
			if tt.wantPass && sink.passed[0].ReleaseTag != tt.wantTag {
				t.Fatalf("release tag = %q, want %q", sink.passed[0].ReleaseTag, tt.wantTag)
			}
			if tt.wantPR == 0 {
				return
			}
			if len(sink.upserts) != 1 {
				t.Fatalf("upserts = %+v, want one", sink.upserts)
			}
			got := sink.upserts[0]
			wantStage := cmp.Or(tt.wantStage, model.CloseoutAwaitingReleasePR)
			if got.Stage != wantStage || got.ReleasePRNumber != tt.wantPR {
				t.Fatalf("closeout = stage %s release PR #%d, want %s #%d",
					got.Stage, got.ReleasePRNumber, wantStage, tt.wantPR)
			}
		})
	}
}

func TestGateReconcilesReleaseFailedOnSupersededMainRun(t *testing.T) {
	const (
		mergeSHA  = "epic-merge-sha"
		laterSHA  = "later-main-sha"
		failedID  = 100
		laterID   = 200
		laterURL  = "https://github.com/org/repo/actions/runs/200"
		failedURL = "https://github.com/org/repo/actions/runs/100"
	)
	failedRun := github.WorkflowRun{
		DatabaseID: failedID, WorkflowName: "release-please", HeadSHA: mergeSHA, HeadBranch: "main",
		Status: "completed", Conclusion: "startup_failure", URL: failedURL,
	}
	laterSuccess := github.WorkflowRun{
		DatabaseID: laterID, WorkflowName: "release-please", HeadSHA: laterSHA, HeadBranch: "main",
		Status: "completed", Conclusion: "success", URL: laterURL,
	}

	tests := []struct {
		name      string
		pulls     []github.PullRequestRef
		extraRuns map[string][]github.WorkflowRun
		tags      map[string]string
		wantHold  bool
		wantStage model.CloseoutStage
		wantPR    int
		wantPass  bool
		wantTag   string
	}{
		{
			name:      "advances to awaiting-release-pr when later main run opens release PR",
			pulls:     []github.PullRequestRef{rpRef(30, "", model.PrOpen, 0)},
			wantHold:  true,
			wantStage: model.CloseoutAwaitingReleasePR,
			wantPR:    30,
		},
		{
			name:  "passes when later main run led to merged release PR with green release run",
			pulls: []github.PullRequestRef{rpRef(30, "", model.PrMerged, 2)},
			extraRuns: map[string][]github.WorkflowRun{
				"rp-merge-30": {{DatabaseID: 300, WorkflowName: "release-please", Status: "completed", Conclusion: "success"}},
			},
			tags:     map[string]string{"rp-merge-30": "v1.2.3"},
			wantHold: false,
			wantPass: true,
			wantTag:  "v1.2.3",
		},
		{
			name:     "passes when later main run succeeded and no release PR covers merge",
			pulls:    nil,
			wantHold: false,
			wantPass: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"git", "-C", "/repo", "ls-remote"}, "", 2)
			runner.Register([]string{"git", "-C", "/repo", "diff-tree"}, "", 128)
			runner.Register([]string{"git", "-C", "/repo", "show"}, "", 128)
			for sha, tag := range tt.tags {
				runner.Register([]string{"git", "-C", "/repo", "tag", "--points-at", sha}, tag+"\n", 0)
			}
			runsBySHA := map[string][]github.WorkflowRun{mergeSHA: {failedRun}}
			maps.Copy(runsBySHA, tt.extraRuns)
			sink := &recordSink{}
			g := Gate{
				Rec: beads.Record{ID: "lotan-e1", Title: "Epic"},
				Prev: model.EpicCloseout{
					Epic: "lotan-e1", Stage: model.CloseoutReleaseFailed, MergeSHA: mergeSHA,
					PRNumber: 7, ReleaseRunID: strconv.Itoa(failedID), ReleaseRunURL: failedURL,
					Detail: "the release-please workflow run 100 on the integration merge concluded startup_failure",
				},
				Active: true,
				Forge: &forge.Fake{
					RunsBySHA:    runsBySHA,
					RunsByBranch: map[string][]github.WorkflowRun{"main": {laterSuccess, failedRun}},
					Pulls:        tt.pulls,
				},
				Runner:        runner,
				Repo:          "/repo",
				Base:          "origin/main",
				Remote:        "origin",
				Head:          "epic/lotan-e1",
				DefaultBranch: "main",
				ResolveRelease: func([]string) (lifecycleconfig.Release, error) {
					var rel lifecycleconfig.Release
					rel.Value = releaseModeReleasePlease
					return rel, nil
				},
				Sink: sink,
			}

			hold, _, err := g.Run()
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if hold != tt.wantHold {
				t.Fatalf("hold = %v, want %v (errors=%v holds=%v)", hold, tt.wantHold, sink.errors, sink.holds)
			}
			if tt.wantPass {
				if len(sink.passed) != 1 || sink.passed[0].ReleaseTag != tt.wantTag {
					t.Fatalf("passed = %+v, want one with tag %q", sink.passed, tt.wantTag)
				}
				return
			}
			if len(sink.upserts) != 1 {
				t.Fatalf("upserts = %+v, want one", sink.upserts)
			}
			got := sink.upserts[0]
			if got.Stage != tt.wantStage || got.ReleasePRNumber != tt.wantPR || got.ReleaseRunID != strconv.Itoa(laterID) || got.Detail != "" {
				t.Fatalf("upserted closeout = %+v, want stage=%s pr=%d run=%d empty detail",
					got, tt.wantStage, tt.wantPR, laterID)
			}
		})
	}
}

func TestGateKeepsReleaseFailedWhenNotSuperseded(t *testing.T) {
	const (
		mergeSHA  = "epic-merge-sha"
		otherSHA  = "other-commit-sha"
		failedID  = 100
		failedURL = "https://github.com/org/repo/actions/runs/100"
	)
	failedRun := github.WorkflowRun{
		DatabaseID: failedID, WorkflowName: "release-please", HeadSHA: mergeSHA, HeadBranch: "main",
		Status: "completed", Conclusion: "startup_failure", URL: failedURL,
	}

	tests := []struct {
		name           string
		branchRuns     []github.WorkflowRun
		branchRunsDown bool
		ancestorExit   int // exit code for merge-base --is-ancestor mergeSHA otherSHA
		onBaseExit     int // exit code for merge-base --is-ancestor otherSHA origin/main
		wantErr        bool
	}{
		{
			name:       "no later run on default branch",
			branchRuns: []github.WorkflowRun{failedRun},
		},
		{
			name: "later run is not on a descendant of mergeSHA",
			branchRuns: []github.WorkflowRun{{
				DatabaseID: 200, WorkflowName: "release-please", HeadSHA: otherSHA, HeadBranch: "main",
				Status: "completed", Conclusion: "success",
			}},
			ancestorExit: 1,
		},
		{
			name: "later run head is not on default branch ref",
			branchRuns: []github.WorkflowRun{{
				DatabaseID: 200, WorkflowName: "release-please", HeadSHA: otherSHA, HeadBranch: "main",
				Status: "completed", Conclusion: "success",
			}},
			onBaseExit: 1,
		},
		{
			name: "later run headBranch is not default branch",
			branchRuns: []github.WorkflowRun{{
				DatabaseID: 200, WorkflowName: "release-please", HeadSHA: otherSHA, HeadBranch: "feat/other",
				Status: "completed", Conclusion: "success",
			}},
		},
		{
			name: "later run on descendant concluded skipped rather than success",
			branchRuns: []github.WorkflowRun{{
				DatabaseID: 200, WorkflowName: "release-please", HeadSHA: otherSHA, HeadBranch: "main",
				Status: "completed", Conclusion: "skipped",
			}},
		},
		{
			name: "later run on descendant is for a different workflow",
			branchRuns: []github.WorkflowRun{{
				DatabaseID: 200, WorkflowName: "ci", HeadSHA: otherSHA, HeadBranch: "main",
				Status: "completed", Conclusion: "success",
			}},
		},
		{
			name:           "branch runs read failure holds with error without advancing",
			branchRunsDown: true,
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"git", "-C", "/repo", "ls-remote"}, "", 2)
			if tt.ancestorExit != 0 {
				runner.Register([]string{"git", "-C", "/repo", "merge-base", "--is-ancestor", mergeSHA, otherSHA}, "", tt.ancestorExit)
			}
			if tt.onBaseExit != 0 {
				runner.Register([]string{"git", "-C", "/repo", "merge-base", "--is-ancestor", otherSHA, "origin/main"}, "", tt.onBaseExit)
			}
			sink := &recordSink{}
			g := Gate{
				Rec: beads.Record{ID: "lotan-e1", Title: "Epic"},
				Prev: model.EpicCloseout{
					Epic: "lotan-e1", Stage: model.CloseoutReleaseFailed, MergeSHA: mergeSHA,
					PRNumber: 7, ReleaseMode: releaseModeReleasePlease,
					ReleaseRunID: strconv.Itoa(failedID), ReleaseRunURL: failedURL,
					Detail: "the release-please workflow run 100 on the integration merge concluded startup_failure",
				},
				Active: true,
				Forge: &forge.Fake{
					RunsBySHA:      map[string][]github.WorkflowRun{mergeSHA: {failedRun}},
					RunsByBranch:   map[string][]github.WorkflowRun{"main": tt.branchRuns},
					BranchRunsDown: tt.branchRunsDown,
					Pulls:          []github.PullRequestRef{rpRef(30, "", model.PrOpen, 0)},
				},
				Runner:        runner,
				Repo:          "/repo",
				Base:          "origin/main",
				Remote:        "origin",
				Head:          "epic/lotan-e1",
				DefaultBranch: "main",
				ResolveRelease: func([]string) (lifecycleconfig.Release, error) {
					var rel lifecycleconfig.Release
					rel.Value = releaseModeReleasePlease
					return rel, nil
				},
				Sink: sink,
			}

			hold, _, err := g.Run()
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if !hold || len(sink.passed) != 0 {
				t.Fatalf("hold=%v passed=%+v, want held and not passed", hold, sink.passed)
			}
			if tt.wantErr {
				if len(sink.errors) == 0 {
					t.Fatalf("expected error on branch runs read failure, got none")
				}
				return
			}
			if len(sink.upserts) != 0 {
				t.Fatalf("expected stale release-failed closeout to remain unchanged, got upserts=%+v", sink.upserts)
			}
			if len(sink.holds) != 1 || !strings.Contains(sink.holds[0], string(model.CloseoutReleaseFailed)) {
				t.Fatalf("holds = %v, want release-failed hold", sink.holds)
			}
		})
	}
}
