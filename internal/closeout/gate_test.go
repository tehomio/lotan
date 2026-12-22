package closeout

import (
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
func runReleasePleaseGate(t *testing.T, paths []string, config string, pulls []github.PullRequestRef) (*recordSink, bool) {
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
	success := func(id int64) []github.WorkflowRun {
		return []github.WorkflowRun{{DatabaseID: id, WorkflowName: "release-please", Status: "completed", Conclusion: "success"}}
	}
	runs := map[string][]github.WorkflowRun{"epic-merge": success(1)}
	for _, pr := range pulls {
		if pr.MergeSHA != "" {
			runs[pr.MergeSHA] = success(pr.Number)
		}
	}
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
		name     string
		paths    []string
		config   string
		pulls    []github.PullRequestRef
		wantHold bool
		wantPR   int // release PR the stage records; 0 when the gate passes
		wantPass bool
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
			name:  "two touched components pass once both PRs merged",
			paths: []string{zaphonPath, modPath}, config: rpConfig,
			pulls:    []github.PullRequestRef{mergedZaphon, mergedMod},
			wantPass: true,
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
			sink, hold := runReleasePleaseGate(t, tt.paths, tt.config, tt.pulls)
			if hold != tt.wantHold {
				t.Fatalf("hold = %v, want %v (errors=%v holds=%v)", hold, tt.wantHold, sink.errors, sink.holds)
			}
			if tt.wantPass != (len(sink.passed) == 1) {
				t.Fatalf("passed = %+v, want passed=%v (holds=%v)", sink.passed, tt.wantPass, sink.holds)
			}
			if tt.wantPR == 0 {
				return
			}
			if len(sink.upserts) != 1 {
				t.Fatalf("upserts = %+v, want one", sink.upserts)
			}
			got := sink.upserts[0]
			if got.Stage != model.CloseoutAwaitingReleasePR || got.ReleasePRNumber != tt.wantPR {
				t.Fatalf("closeout = stage %s release PR #%d, want %s #%d",
					got.Stage, got.ReleasePRNumber, model.CloseoutAwaitingReleasePR, tt.wantPR)
			}
		})
	}
}
