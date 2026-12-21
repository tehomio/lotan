package closeout

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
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

type stubRunner struct {
	fn func(argv []string, opts process.Options) (process.CommandResult, error)
}

func (r stubRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	return r.fn(argv, opts)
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
	runner := stubRunner{fn: func(argv []string, _ process.Options) (process.CommandResult, error) {
		switch {
		case len(argv) >= 4 && argv[3] == "ls-remote":
			return process.CommandResult{ReturnCode: 0, Stdout: "aaa111\trefs/heads/epic/lotan-e1\n"}, nil
		case len(argv) >= 4 && argv[3] == "fetch":
			return process.CommandResult{ReturnCode: 0}, nil
		case len(argv) >= 4 && argv[3] == "rev-list":
			return process.CommandResult{ReturnCode: 0, Stdout: "1\n"}, nil
		default:
			t.Fatalf("unexpected git command: %v", argv)
			return process.CommandResult{}, nil
		}
	}}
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
