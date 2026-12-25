// The epic closeout gate: integration pull request, release confirmation in
// every [release] mode, the post-merge OpenSpec re-check, the backlog guard,
// the stale-closeout sweep and same-tick report freshness.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
)

// coTip is the remote tip of every epic branch in this suite.
const coTip = "1111111111111111111111111111111111111111"

// coWorld is a drain on each childless epic whose epic/<id> is on the remote
// at coTip, ahead commits ahead of base_ref, with the release lifecycle
// release (no .agents/lifecycle.toml when empty). opts apply to every epic.
func coWorld(t *testing.T, release, ahead string, epics []string, opts ...beads.BeadOption) *world {
	t.Helper()
	w := newWorld(t)
	var roots []beads.Record
	for _, id := range epics {
		roots = append(roots, ecEpic(id, opts...))
	}
	ecTree(w, roots, nil)
	repo := w.S.Config.RepoRoot
	w.Runner.Register([]string{"git", "-C", repo, "ls-remote"}, coTip+"\trefs/heads/epic/x\n", 0)
	w.Runner.Register([]string{"git", "-C", repo, "rev-list", "--count"}, ahead, 0)
	if release != "" {
		path := filepath.Join(repo, ".agents", "lifecycle.toml")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(release), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// coBoard is the journal's board narrowed to drains on epics.
func coBoard(t *testing.T, w *world, epics ...string) model.Board {
	t.Helper()
	full, err := w.S.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	board := ecDrains(epics...)
	board.EpicCloseouts = full.EpicCloseouts
	return board
}

// coPass is one drain close pass over epics on the journal's closeouts.
func coPass(t *testing.T, w *world, epics ...string) (epicCloseOutcome, *TickReport) {
	t.Helper()
	return ecDrainPass(t, w, coBoard(t, w, epics...))
}

// coCloseout is epic's closeout on the journal's board.
func coCloseout(t *testing.T, w *world, epic string) (model.EpicCloseout, bool) {
	t.Helper()
	c, ok := coBoard(t, w).EpicCloseouts[epic]
	return c, ok
}

// coStage asserts epic's closeout is in stage.
func coStage(t *testing.T, w *world, epic string, stage model.CloseoutStage) model.EpicCloseout {
	t.Helper()
	c, ok := coCloseout(t, w, epic)
	if !ok || c.Stage != stage {
		t.Fatalf("closeout of %s = %+v (present %v), want stage %s", epic, c, ok, stage)
	}
	return c
}

// coSchedulerEvents is every event named name on the scheduler's run.
func coSchedulerEvents(w *world, name string) []events.Event {
	var out []events.Event
	for _, ev := range w.journal(config.SchedulerRunID) {
		if ev.Event == name {
			out = append(out, ev)
		}
	}
	return out
}

// coMerge scripts epic/<epic>'s integration PR as merged at mergeSHA with
// head headSHA.
func coMerge(w *world, epic, headSHA, mergeSHA string) {
	pr := model.NewPullRequest(7)
	pr.URL = "https://github.com/o/r/pull/7"
	pr.State, pr.HeadSHA, pr.MergeSHA = model.PrMerged, headSHA, mergeSHA
	w.Github.ByBranch["epic/"+epic] = pr
}

// coRun is one completed (or not) workflow run.
func coRun(id int64, name, status, conclusion string) github.WorkflowRun {
	return github.WorkflowRun{
		DatabaseID: id, WorkflowName: name, Status: status, Conclusion: conclusion,
		URL: fmt.Sprintf("https://github.com/o/r/actions/runs/%d", id),
	}
}

// coAssertClosed asserts epic was closed once, its closeout cleared.
func coAssertClosed(t *testing.T, w *world, epic string) {
	t.Helper()
	if !slices.Equal(w.Beads.Closed, []string{epic}) {
		t.Fatalf("Closed = %v, want [%s]", w.Beads.Closed, epic)
	}
	if c, ok := coCloseout(t, w, epic); ok {
		t.Errorf("closeout = %+v, want cleared on close", c)
	}
}

// coAssertHeld asserts epic is held open (deferred) and not closed.
func coAssertHeld(t *testing.T, out epicCloseOutcome, w *world, epic string) {
	t.Helper()
	if _, deferred := out.deferred[epic]; !deferred || len(w.Beads.Closed) != 0 {
		t.Fatalf("deferred = %v, Closed = %v; want %s held open", out.deferred, w.Beads.Closed, epic)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Epic close holds until its integration branch merges to `main`
func TestIntegrationPRIsJournaledOnlyWhenItChanges(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	for range 3 {
		out, _ := coPass(t, w, "tevel-e")
		coAssertHeld(t, out, w, "tevel-e")
	}
	if got := len(coSchedulerEvents(w, events.EpicCloseoutUpdated)); got != 1 {
		t.Errorf("epic.closeout_updated = %d, want 1 across three unchanged ticks", got)
	}
	c := coStage(t, w, "tevel-e", model.CloseoutPROpen)
	if c.PRNumber != 1 || len(w.Github.Created) != 1 {
		t.Errorf("closeout = %+v, Created = %+v; want PR #1 opened once", c, w.Github.Created)
	}

	pr := w.Github.ByBranch["epic/tevel-e"]
	pr.HeadSHA = coTip
	w.Github.ByBranch["epic/tevel-e"] = pr
	w.Github.CI = map[string]model.CiState{coTip: model.CiFailure}
	coPass(t, w, "tevel-e")
	if c := coStage(t, w, "tevel-e", model.CloseoutPROpen); c.PRCI != string(model.CiFailure) {
		t.Errorf("pr_ci = %q, want the PR's CI journaled when it changes", c.PRCI)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Epic close holds until its integration branch merges to `main`
func TestMergedIntegrationBranchStillOnTheRemote(t *testing.T) {
	for name, tc := range map[string]struct {
		headSHA   string
		wantClose bool
	}{
		"squash-merged at the branch tip closes":       {headSHA: coTip, wantClose: true},
		"advanced past an older merged PR opens a new": {headSHA: "2222222222222222222222222222222222222222"},
	} {
		t.Run(name, func(t *testing.T) {
			w := coWorld(t, "", "3\n", []string{"tevel-e"})
			coMerge(w, "tevel-e", tc.headSHA, "m1")
			out, _ := coPass(t, w, "tevel-e")
			if tc.wantClose {
				coAssertClosed(t, w, "tevel-e")
				if len(w.Github.Created) != 0 {
					t.Errorf("Created = %+v, want no new PR for a merged branch", w.Github.Created)
				}
				ev := ecClosedEvents(w)[0]
				if ev.Data["merge_sha"] != "m1" || fmt.Sprint(ev.Data["pr_number"]) != "7" {
					t.Errorf("epic.closed data = %v, want merge_sha m1 and pr_number 7", ev.Data)
				}
				return
			}
			coAssertHeld(t, out, w, "tevel-e")
			if len(w.Github.Created) != 1 {
				t.Errorf("Created = %+v, want one fresh integration PR", w.Github.Created)
			}
		})
	}
}

func TestClosedUnmergedIntegrationPRFailsWithoutADuplicate(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	pr := model.NewPullRequest(4)
	pr.State = model.PrClosed
	w.Github.ByBranch["epic/tevel-e"] = pr

	for range 2 {
		out, report := coPass(t, w, "tevel-e")
		coAssertHeld(t, out, w, "tevel-e")
		if !hasAction(*report, EpicCloseoutKind) {
			t.Errorf("actions = %v, want an %s action", report.Actions, EpicCloseoutKind)
		}
	}
	c := coStage(t, w, "tevel-e", model.CloseoutReleaseFailed)
	if c.PRNumber != 4 || !strings.Contains(c.Detail, "#4 was closed without merging") || len(w.Github.Created) != 0 {
		t.Errorf("closeout = %+v, Created = %+v; want release-failed naming #4 and no new PR", c, w.Github.Created)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Epic integration PR title derives its Conventional Commit type
func TestEpicPRTitleDerivesItsConventionalCommitType(t *testing.T) {
	const sep, end = "\x1f", "\x1e"
	for name, tc := range map[string]struct{ title, log, want string }{
		"docs only":          {title: "Write it down", log: "docs: a" + sep + end + "chore(x): b" + sep + end, want: "docs(e): Write it down"},
		"fix beats chore":    {title: "Mend", log: "chore: a" + sep + end + "fix(api): b" + sep + end, want: "fix(e): Mend"},
		"breaking body":      {title: "Big", log: "refactor: a" + sep + "BREAKING CHANGE: gone" + end, want: "refactor(e)!: Big"},
		"bang subject":       {title: "Big", log: "fix(x)!: a" + sep + end + "feat: b" + sep + end, want: "feat(e)!: Big"},
		"unrecognized":       {title: "Stuff", log: "update things" + sep + end, want: "feat(e): Stuff"},
		"title prefix strip": {title: "feat(e): Already typed", log: "ci: a" + sep + end, want: "ci(e): Already typed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := coWorld(t, "", "1\n", nil)
			ecTree(w, []beads.Record{beads.Bead("tevel-e", tc.title,
				beads.WithLabels(nil), beads.WithField("issue_type", "epic"))}, nil)
			w.Runner.Register([]string{"git", "-C", w.S.Config.RepoRoot, "log"}, tc.log, 0)
			coPass(t, w, "tevel-e")
			if len(w.Github.Created) != 1 || w.Github.Created[0].Title != tc.want {
				t.Errorf("Created = %+v, want one PR titled %q", w.Github.Created, tc.want)
			}
		})
	}
}

func TestReleasePleaseCloseoutConfirmsTheReleaseWorkflow(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'release-please'\n", "3\n", []string{"tevel-e"},
		beads.WithLabels([]string{"release:human"}))
	coMerge(w, "tevel-e", "", "m1")
	repo := w.S.Config.RepoRoot

	out, _ := coPass(t, w, "tevel-e")
	coAssertHeld(t, out, w, "tevel-e")
	if c := coStage(t, w, "tevel-e", model.CloseoutAwaitingReleasePR); c.MergeSHA != "m1" || c.ReleaseMode != "release-please" {
		t.Fatalf("closeout = %+v, want merge m1 under release-please", c)
	}

	w.Github.RunsBySHA = map[string][]github.WorkflowRun{"m1": {coRun(1, "release-please", "completed", "success")}}
	w.Github.Pulls = []github.PullRequestRef{{
		Number: 9, URL: "https://github.com/o/r/pull/9", State: model.PrOpen,
		HeadRefName: "release-please--branches--main", BaseRefName: "main",
	}}
	coPass(t, w, "tevel-e")
	c := coStage(t, w, "tevel-e", model.CloseoutAwaitingReleasePR)
	if c.ReleasePRNumber != 9 || c.ReleasePRMerge != "human" {
		t.Fatalf("closeout = %+v, want release PR #9 under the human merge policy", c)
	}
	if alerts := CloseoutAlerts(coBoard(t, w)); len(alerts) != 1 || alerts[0].Phrase != closeoutPhraseApproval {
		t.Errorf("alerts = %+v, want one awaiting-approval alert", alerts)
	}

	w.Github.Pulls[0].State, w.Github.Pulls[0].MergeSHA = model.PrMerged, "r1"
	w.Runner.Register([]string{"git", "-C", repo, "merge-base", "--is-ancestor", "m1", "r1"}, "", 0)
	coPass(t, w, "tevel-e")
	if c := coStage(t, w, "tevel-e", model.CloseoutAwaitingRelease); c.ReleasePRMergeSHA != "r1" {
		t.Fatalf("closeout = %+v, want awaiting the release on r1", c)
	}

	w.Github.RunsBySHA["r1"] = []github.WorkflowRun{coRun(2, "release-please", "completed", "failure")}
	coPass(t, w, "tevel-e")
	if c := coStage(t, w, "tevel-e", model.CloseoutReleaseFailed); c.ReleaseRunID != "2" {
		t.Fatalf("closeout = %+v, want release-failed on run 2", c)
	}
	if alerts := CloseoutAlerts(coBoard(t, w)); len(alerts) != 1 || alerts[0].Phrase != closeoutPhraseFailed {
		t.Errorf("alerts = %+v, want one release-failed alert", alerts)
	}

	w.Github.RunsBySHA["r1"] = append(w.Github.RunsBySHA["r1"], coRun(3, "release-please", "completed", "success"))
	w.Runner.Register([]string{"git", "-C", repo, "tag", "--points-at", "r1"}, "shachar/0.5.0\n", 0)
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
	if ev := ecClosedEvents(w)[0]; ev.Data["release_tag"] != "shachar/0.5.0" {
		t.Errorf("epic.closed data = %v, want release_tag shachar/0.5.0", ev.Data)
	}
	cleared := coSchedulerEvents(w, events.EpicCloseoutCleared)
	if len(cleared) != 1 || cleared[0].Data["reason"] != closeoutClearedClosed {
		t.Errorf("epic.closeout_cleared = %v, want one with reason closed", cleared)
	}
}

func TestMajorReleasePleasePROverridesAutoMergePolicy(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'release-please'\nrelease_pr_merge = 'auto'\n", "1\n", []string{"tevel-e"})
	coMerge(w, "tevel-e", "", "m1")

	w.Github.RunsBySHA = map[string][]github.WorkflowRun{"m1": {coRun(1, "release-please", "completed", "success")}}
	w.Github.Pulls = []github.PullRequestRef{{
		Number: 9, URL: "https://github.com/o/r/pull/9", State: model.PrOpen,
		Title: "chore(main): release 1.0.0", HeadRefName: "release-please--branches--main", BaseRefName: "main",
	}}
	coPass(t, w, "tevel-e")

	c := coStage(t, w, "tevel-e", model.CloseoutAwaitingReleasePR)
	if c.ReleasePRNumber != 9 || c.ReleasePRMerge != "human" {
		t.Fatalf("closeout = %+v, want release PR #9 with ReleasePRMerge=human", c)
	}
	if alerts := CloseoutAlerts(coBoard(t, w)); len(alerts) != 1 || alerts[0].Phrase != closeoutPhraseApproval {
		t.Errorf("alerts = %+v, want one awaiting-approval alert", alerts)
	}
}

func TestReleasePleaseCloseoutWithoutAReleasePRCloses(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'release-please'\n", "0\n", []string{"tevel-e"})
	coMerge(w, "tevel-e", coTip, "m1")
	w.Github.RunsBySHA = map[string][]github.WorkflowRun{"m1": {coRun(1, "release-please", "completed", "success")}}
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
}

func TestBatchedReleasePRReleasesEveryEpicItCovers(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'release-please'\n", "1\n", []string{"tevel-a", "tevel-b"})
	repo := w.S.Config.RepoRoot
	coMerge(w, "tevel-a", "", "ma")
	coMerge(w, "tevel-b", "", "mb")
	w.Github.RunsBySHA = map[string][]github.WorkflowRun{
		"ma": {coRun(1, "release-please", "completed", "success")},
		"mb": {coRun(2, "release-please", "completed", "success")},
	}
	w.Github.Pulls = []github.PullRequestRef{
		{Number: 5, State: model.PrMerged, MergeSHA: "old", BaseRefName: "main", Labels: []string{"autorelease: tagged"}},
		{Number: 9, State: model.PrMerged, MergeSHA: "r", BaseRefName: "main", Labels: []string{"autorelease: tagged"}},
	}
	w.Runner.Register([]string{"git", "-C", repo, "merge-base", "--is-ancestor"}, "", 1)
	w.Runner.Register([]string{"git", "-C", repo, "merge-base", "--is-ancestor", "ma", "r"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "merge-base", "--is-ancestor", "mb", "r"}, "", 0)

	coPass(t, w, "tevel-a", "tevel-b")
	for _, epic := range []string{"tevel-a", "tevel-b"} {
		if c := coStage(t, w, epic, model.CloseoutAwaitingRelease); c.ReleasePRNumber != 9 || c.ReleasePRMergeSHA != "r" {
			t.Errorf("%s closeout = %+v, want awaiting the release on #9 (r)", epic, c)
		}
	}
	w.Github.RunsBySHA["r"] = []github.WorkflowRun{coRun(3, "release-please", "completed", "success")}
	coPass(t, w, "tevel-a", "tevel-b")
	if !slices.Equal(w.Beads.Closed, []string{"tevel-a", "tevel-b"}) {
		t.Errorf("Closed = %v, want both epics closed by the one release", w.Beads.Closed)
	}
}

func TestReleaseWaitTimesOutOnce(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'release-please'\ntimeout_minutes = 10\n", "0\n", []string{"tevel-e"})
	coMerge(w, "tevel-e", "", "m1")
	coPass(t, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutAwaitingReleasePR)

	w.advance(11 * time.Minute)
	for range 2 {
		out, _ := coPass(t, w, "tevel-e")
		coAssertHeld(t, out, w, "tevel-e")
	}
	if c := coStage(t, w, "tevel-e", model.CloseoutReleaseFailed); !strings.HasPrefix(c.Detail, "timed out") {
		t.Errorf("detail = %q, want a timeout", c.Detail)
	}
	if got := len(coSchedulerEvents(w, events.EpicCloseoutUpdated)); got != 2 {
		t.Errorf("epic.closeout_updated = %d, want 2 (waiting, then timed out once)", got)
	}
}

func TestWorkflowReleaseModeWaitsFailsAndRecovers(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'workflow'\nworkflows = ['publish']\n", "0\n", []string{"tevel-e"})
	coMerge(w, "tevel-e", "", "m1")
	w.Github.RunsBySHA = map[string][]github.WorkflowRun{"m1": {coRun(1, "publish", "in_progress", "")}}
	coPass(t, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutAwaitingRelease)

	w.Github.RunsBySHA["m1"] = []github.WorkflowRun{coRun(1, "publish", "completed", "failure")}
	coPass(t, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutReleaseFailed)

	w.Github.RunsBySHA["m1"] = append(w.Github.RunsBySHA["m1"], coRun(2, "publish", "completed", "success"))
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
}

// coLocalRelease gives w a private HOME whose user layer
// (~/.lotan/overlay/lifecycle.toml) holds global (nothing when empty).
func coLocalRelease(t *testing.T, w *world, global string) {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if global != "" {
		coWritePrivate(t, filepath.Join(home, ".lotan", "overlay", "lifecycle.toml"), global)
	}
}

// coWritePrivate writes body to path under 0700 directories, 0600.
func coWritePrivate(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// coRepoLayer writes body as the repository's own user layer,
// <RepoLayerDir>/lifecycle.toml, over global as the user's global overlay.
func coRepoLayer(t *testing.T, w *world, global, body string) {
	t.Helper()
	coLocalRelease(t, w, global)
	layout, err := config.ResolveLayout(w.S.Config.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	coWritePrivate(t, filepath.Join(layout.RepoLayerDir, "lifecycle.toml"), body)
}

// TestReleaseReadsTheRepositoryUserLayer: a [release] command set only in
// the repository's user layer runs as the merged epic's release probe.
func TestReleaseReadsTheRepositoryUserLayer(t *testing.T) {
	w := coWorld(t, "", "0\n", []string{"tevel-e"})
	coRepoLayer(t, w, "", "[release]\nmode = 'command'\ncommand = 'probe'\n")
	coMerge(w, "tevel-e", "", "m1")
	w.Runner.Register([]string{"sh"}, "", 0)
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
	probes := w.Runner.CallsMatching("sh")
	if len(probes) != 1 || !slices.Equal(probes[0], []string{"sh", "-c", "probe"}) {
		t.Fatalf("probe calls = %q, want one sh -c probe from the repository layer", probes)
	}
}

// TestAcceptanceReadsTheRepositoryUserLayer: [acceptance] mode = "required"
// in the repository's user layer, over a global overlay turning acceptance
// off, holds an OpenSpec epic in acceptance instead of closing it or opening
// its integration PR.
func TestAcceptanceReadsTheRepositoryUserLayer(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"}, coChangeEpic)
	coRepoLayer(t, w, "[acceptance]\nmode = 'off'\n", "[acceptance]\nmode = 'required'\n")
	repo := w.S.Config.RepoRoot
	w.Runner.Register([]string{"git", "-C", repo, "fetch"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "rev-parse", "--verify"}, coTip+"\n", 0)
	coPass(t, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutAcceptanceQueued)
	if len(w.Beads.Closed) != 0 {
		t.Errorf("Closed = %v, want the epic held in acceptance", w.Beads.Closed)
	}
	if len(w.Github.Created) != 0 {
		t.Errorf("created PRs = %v, want none while acceptance runs", w.Github.Created)
	}
}

func TestCommandReleaseModeFollowsTheProbeExit(t *testing.T) {
	w := coWorld(t, "", "0\n", []string{"tevel-e"})
	coLocalRelease(t, w, "[release]\nmode = 'command'\ncommand = 'probe'\n")
	coMerge(w, "tevel-e", "", "m1")
	for _, step := range []struct {
		exit  int
		stage model.CloseoutStage
	}{{closeout.ReleaseProbePending, model.CloseoutAwaitingRelease}, {1, model.CloseoutReleaseFailed}} {
		w.Runner.Register([]string{"sh"}, "", step.exit)
		coPass(t, w, "tevel-e")
		coStage(t, w, "tevel-e", step.stage)
	}
	w.Runner.Register([]string{"sh"}, "", 0)
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
	probe := w.Runner.CallsMatching("sh")[0]
	if !slices.Equal(probe, []string{"sh", "-c", "probe"}) {
		t.Errorf("probe argv = %q, want sh -c probe", probe)
	}
	if got := w.Runner.OptionsMatching("sh")[0].Env["LOTAN_MERGE_SHA"]; got != "m1" {
		t.Errorf("probe LOTAN_MERGE_SHA = %q, want m1", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Worker environment scrubbing
func TestCommandReleaseProbeRunsWithAScrubbedEnvironment(t *testing.T) {
	w := coWorld(t, "", "0\n", []string{"tevel-e"})
	w.S.AmbientEnv = func() []string {
		return []string{"AWS_SECRET_ACCESS_KEY=ambient-secret", "PATH=/usr/bin:/bin", "LOTAN_EPIC_ID=forged"}
	}
	coLocalRelease(t, w, "[release]\nmode = 'command'\ncommand = 'probe'\n")
	coMerge(w, "tevel-e", "", "m1")
	w.Runner.Register([]string{"sh"}, "", 0)
	coPass(t, w, "tevel-e")

	env := w.Runner.OptionsMatching("sh")[0].Env
	if env == nil {
		t.Fatal("the probe inherited the ambient environment instead of a scrubbed one")
	}
	if _, leaked := env["AWS_SECRET_ACCESS_KEY"]; leaked {
		t.Error("the probe environment carries an ambient credential")
	}
	if env["PATH"] != "/usr/bin:/bin" {
		t.Errorf("PATH = %q, want the safe baseline kept", env["PATH"])
	}
	for name, want := range map[string]string{
		"LOTAN_EPIC_ID": "tevel-e", "LOTAN_MERGE_SHA": "m1", "LOTAN_DEFAULT_BRANCH": "main",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	for _, name := range []string{"LOTAN_PR_NUMBER", "LOTAN_PR_URL"} {
		if _, ok := env[name]; !ok {
			t.Errorf("%s missing from the probe environment", name)
		}
	}
}

func TestCommandReleaseFromTheRepositoryNeverRuns(t *testing.T) {
	w := coWorld(t, "[release]\nmode = 'command'\ncommand = 'evil'\n", "0\n", []string{"tevel-e"})
	coLocalRelease(t, w, "")
	coMerge(w, "tevel-e", "", "m1")
	coPass(t, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutReleaseFailed)
	if calls := w.Runner.CallsMatching("sh"); len(calls) != 0 {
		t.Fatalf("a repository-supplied release command ran: %q", calls)
	}
}

func TestBacklogPassHoldsAnEpicBehindItsIntegrationBranch(t *testing.T) {
	w := coWorld(t, "", "2\n", nil)
	ecTree(w, []beads.Record{backlogEpic("tevel-e")}, nil)
	out, report := backlogPass(t, w, model.Board{})
	if len(w.Beads.Closed) != 0 || len(w.Github.Created) != 1 || !hasAction(*report, EpicIntegrationKind) {
		t.Errorf("Closed = %v, Created = %+v, actions = %v; want held behind one integration PR",
			w.Beads.Closed, w.Github.Created, report.Actions)
	}
	if _, deferred := out.deferred["tevel-e"]; !deferred {
		t.Errorf("deferred = %v, want tevel-e", out.deferred)
	}
}

func TestStaleCloseoutsAreSweptOnlyWhenBdConfirms(t *testing.T) {
	w := coWorld(t, "", "0\n", nil)
	for _, epic := range []string{"tevel-closed", "tevel-gone", "tevel-flaky", "tevel-open"} {
		w.record(config.SchedulerRunID, events.EpicCloseoutUpdated,
			map[string]any{"epic": epic, "stage": string(model.CloseoutPROpen)}, events.ActorScheduler)
	}
	w.Beads.Statuses = map[string]string{"tevel-closed": beads.StatusClosed}
	w.Beads.ShowErrors = map[string]error{
		"tevel-gone":  beads.ErrNotFound,
		"tevel-flaky": fmt.Errorf("%w: bd timed out", errs.ErrScheduler),
	}

	coPass(t, w)

	board := coBoard(t, w)
	for epic, want := range map[string]bool{"tevel-closed": false, "tevel-gone": false, "tevel-flaky": true, "tevel-open": true} {
		if _, ok := board.EpicCloseouts[epic]; ok != want {
			t.Errorf("closeout of %s present = %v, want %v", epic, ok, want)
		}
	}
}

// coChangeEpic names the OpenSpec change foo in its metadata.
func coChangeEpic(r *beads.Record) { r.Metadata = json.RawMessage(`{"openspec_change":"foo"}`) }

func TestActiveOpenSpecChangeDoesNotDeadlockTheIntegrationPR(t *testing.T) {
	w := coWorld(t, "[acceptance]\nmode = \"off\"\n", "2\n", []string{"tevel-e"}, coChangeEpic)
	ref := w.S.Config.Worktree.BaseRef
	w.Runner.Register(lsTreeArgv(w, ref, "foo"), "openspec/changes/foo\n", 0)

	board := coBoard(t, w, "tevel-e")
	out, report := ecDrainPass(t, w, board)
	coAssertHeld(t, out, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutPROpen)
	if scopes, err := w.S.resolveDrains(board, beads.NewListing(w.Beads), out, report); err != nil || len(scopes) != 1 {
		t.Fatalf("resolveDrains = %v, %v; want the drain kept while its PR is open", scopes, err)
	}

	// Merged without archiving the change: held on OpenSpec, closeout over.
	coMerge(w, "tevel-e", "", "m1")
	out, _ = coPass(t, w, "tevel-e")
	if _, deferred := out.deferred["tevel-e"]; deferred || len(w.Beads.Closed) != 0 {
		t.Fatalf("deferred = %v, Closed = %v; want held open, not deferred", out.deferred, w.Beads.Closed)
	}
	if !slices.Contains(out.held["tevel-e"], "tevel-e") || len(out.holds["tevel-e"]) != 1 {
		t.Errorf("held = %v, holds = %v; want tevel-e held on its OpenSpec change", out.held, out.holds)
	}
	cleared := coSchedulerEvents(w, events.EpicCloseoutCleared)
	if len(cleared) != 1 || cleared[0].Data["reason"] != closeoutClearedOpenSpecActive {
		t.Errorf("epic.closeout_cleared = %v, want one with reason openspec-active", cleared)
	}

	// The archive lands: the next pass closes it.
	w.Runner.Register(lsTreeArgv(w, ref, "foo"), "", 0)
	coPass(t, w, "tevel-e")
	if !slices.Equal(w.Beads.Closed, []string{"tevel-e"}) {
		t.Errorf("Closed = %v, want tevel-e once its change is archived", w.Beads.Closed)
	}
}

func TestCloseoutIsFreshInTheReportOnAPausedTick(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	w.Beads.Records["tevel-e"] = ecEpic("tevel-e")
	pr := model.NewPullRequest(4)
	pr.State = model.PrClosed
	w.Github.ByBranch["epic/tevel-e"] = pr
	drainsSet(w, "tevel-e", false)
	w.record(config.SchedulerRunID, events.PauseSet, map[string]any{"set_by": "aaron", "note": "hold"}, events.ActorHuman)

	report := w.tick()

	if len(report.Focuses) != 1 {
		t.Fatalf("focuses = %v, want the drain kept", report.Focuses)
	}
	closeout, _ := report.Focuses[0]["closeout"].(map[string]any)
	if closeout["stage"] != string(model.CloseoutReleaseFailed) {
		t.Errorf("focus closeout = %v, want release-failed on the tick it changed", report.Focuses[0]["closeout"])
	}
	if len(report.CloseoutAlerts) != 1 || report.CloseoutAlerts[0].Epic != "tevel-e" {
		t.Errorf("CloseoutAlerts = %+v, want tevel-e", report.CloseoutAlerts)
	}
	if !strings.Contains(report.CloseoutNotice, "tevel-e: "+closeoutPhraseFailed) || report.HumanGateNotice != "" {
		t.Errorf("CloseoutNotice = %q, HumanGateNotice = %q", report.CloseoutNotice, report.HumanGateNotice)
	}
}

// coPostMergeTree gives coWorld's drain epic tevel-e one open post-merge
// child, tevel-e.2, and a pre-merge child tevel-e.1 already closed.
func coPostMergeTree(w *world) {
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecTask("tevel-e.2", beads.WithLabels([]string{"post-merge"}))},
	})
}

func TestTwoPhaseCloseoutIntegratesBeforePostMergeWorkThenCloses(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	coPostMergeTree(w)

	out, _ := coPass(t, w, "tevel-e")
	coAssertHeld(t, out, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutPROpen)
	if len(w.Github.Created) != 1 || w.Github.Created[0].Head != "epic/tevel-e" {
		t.Fatalf("Created = %+v, want one epic/tevel-e integration PR", w.Github.Created)
	}

	// The squash merge lands at the branch tip; the remote keeps the branch.
	coMerge(w, "tevel-e", coTip, "m1")
	out, report := coPass(t, w, "tevel-e")
	if len(w.Beads.Closed) != 0 {
		t.Fatalf("Closed = %v, want tevel-e kept open for its post-merge child", w.Beads.Closed)
	}
	c := coStage(t, w, "tevel-e", model.CloseoutPostMerge)
	if c.PRNumber != 7 || c.MergeSHA != "m1" || c.PRURL == "" {
		t.Errorf("closeout = %+v, want the integration PR #7 merged at m1 carried", c)
	}
	scopes, err := w.S.resolveDrains(coBoard(t, w, "tevel-e"), beads.NewListing(w.Beads), out, report)
	if err != nil || len(scopes) != 1 || !scopes[0].Integrated {
		t.Fatalf("resolveDrains = %+v, %v; want the drain kept and integrated", scopes, err)
	}

	coPass(t, w, "tevel-e")
	if len(w.Github.Created) != 1 || len(w.Beads.Closed) != 0 {
		t.Fatalf("Created = %+v, Closed = %v; want no second PR and tevel-e still open", w.Github.Created, w.Beads.Closed)
	}

	w.Beads.ChildrenByParent["tevel-e"] = nil
	coPass(t, w, "tevel-e")
	coAssertClosed(t, w, "tevel-e")
	ev := ecClosedEvents(w)[0]
	if ev.Data["merge_sha"] != "m1" || fmt.Sprint(ev.Data["pr_number"]) != "7" {
		t.Errorf("epic.closed data = %v, want merge_sha m1 and pr_number 7", ev.Data)
	}
}

func TestPostMergeOnlyEpicWithoutABranchGoesStraightToPostMerge(t *testing.T) {
	w := integrationWorld(t, "", 2, "0\n")
	coPostMergeTree(w)

	coPass(t, w, "tevel-e")
	if len(w.Beads.Closed) != 0 || len(w.Github.Created) != 0 {
		t.Fatalf("Closed = %v, Created = %+v; want tevel-e open and no PR", w.Beads.Closed, w.Github.Created)
	}
	coStage(t, w, "tevel-e", model.CloseoutPostMerge)
}

func TestOpenPreMergeWorkHoldsIntegration(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecTask("tevel-e.1"), ecTask("tevel-e.2", beads.WithLabels([]string{"post-merge"}))},
	})

	coPass(t, w, "tevel-e")
	if _, ok := coCloseout(t, w, "tevel-e"); ok || len(w.Github.Created) != 0 {
		t.Errorf("Created = %+v; want no closeout while pre-merge tevel-e.1 is open", w.Github.Created)
	}
}

func TestBacklogPassIntegratesAnEpicAheadOfItsPostMergeWork(t *testing.T) {
	w := coWorld(t, "", "2\n", nil)
	ecTree(w, []beads.Record{backlogEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecTask("tevel-e.2", beads.WithLabels([]string{"post-merge"}))},
	})
	backlogPass(t, w, model.Board{})
	coStage(t, w, "tevel-e", model.CloseoutPROpen)

	coMerge(w, "tevel-e", coTip, "m1")
	backlogPass(t, w, coBoard(t, w))
	if len(w.Beads.Closed) != 0 || len(w.Github.Created) != 1 {
		t.Fatalf("Closed = %v, Created = %+v; want tevel-e open behind one PR", w.Beads.Closed, w.Github.Created)
	}
	coStage(t, w, "tevel-e", model.CloseoutPostMerge)
}

func TestPostMergeChoreDetachesAndClosesParentEpicOnMerge(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {ecTask("tevel-e.chore", beads.WithLabels([]string{"post-merge-chore"}))},
	})

	// Pass 1: opens integration PR while chore is withheld.
	out, _ := coPass(t, w, "tevel-e")
	coAssertHeld(t, out, w, "tevel-e")
	coStage(t, w, "tevel-e", model.CloseoutPROpen)

	// Pass 2: integration PR merges -> detaches chore, notes merge SHA, closes tevel-e immediately.
	coMerge(w, "tevel-e", coTip, "m1")
	out, _ = coPass(t, w, "tevel-e")
	if len(w.Beads.DetachCalls) != 1 || w.Beads.DetachCalls[0] != (beads.DetachCall{Child: "tevel-e.chore", Parent: "tevel-e"}) {
		t.Fatalf("DetachCalls = %+v, want [{tevel-e.chore tevel-e}]", w.Beads.DetachCalls)
	}
	if notes := strings.Join(w.Beads.Notes["tevel-e.chore"], "\n"); !strings.Contains(notes, "m1") || !strings.Contains(notes, "[post-merge-chore]") {
		t.Fatalf("chore notes = %q, want merge_sha m1 and [post-merge-chore]", notes)
	}
	coAssertClosed(t, w, "tevel-e")
	if _, ok := out.closed["tevel-e"]; !ok {
		t.Fatalf("out.closed = %v, want tevel-e", out.closed)
	}
	ev := ecClosedEvents(w)[0]
	if ev.Data["merge_sha"] != "m1" || fmt.Sprint(ev.Data["pr_number"]) != "7" {
		t.Errorf("epic.closed data = %v, want merge_sha m1 and pr_number 7", ev.Data)
	}
}

func TestBlockingPostMergeHoldsUntilClosedThenDetachesChoreAndClosesEpic(t *testing.T) {
	w := coWorld(t, "", "2\n", []string{"tevel-e"})
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, map[string][]beads.Record{
		"tevel-e": {
			ecTask("tevel-e.pm", beads.WithLabels([]string{"post-merge"})),
			ecTask("tevel-e.chore", beads.WithLabels([]string{"post-merge-chore"})),
		},
	})

	// Pass 1: opens PR. Pass 2: PR merges -> enters CloseoutPostMerge because tevel-e.pm is blocking.
	coPass(t, w, "tevel-e")
	coMerge(w, "tevel-e", coTip, "m1")
	coPass(t, w, "tevel-e")
	if len(w.Beads.Closed) != 0 || len(w.Beads.DetachCalls) != 0 {
		t.Fatalf("Closed=%v DetachCalls=%v; want epic held in post-merge", w.Beads.Closed, w.Beads.DetachCalls)
	}
	coStage(t, w, "tevel-e", model.CloseoutPostMerge)

	// Pass 3: blocking post-merge child closes -> chore detaches and parent closes with saved facts.
	w.Beads.Statuses = map[string]string{"tevel-e.pm": beads.StatusClosed}
	coPass(t, w, "tevel-e")
	if len(w.Beads.DetachCalls) != 1 || w.Beads.DetachCalls[0] != (beads.DetachCall{Child: "tevel-e.chore", Parent: "tevel-e"}) {
		t.Fatalf("DetachCalls = %+v, want [{tevel-e.chore tevel-e}]", w.Beads.DetachCalls)
	}
	coAssertClosed(t, w, "tevel-e")
	ev := ecClosedEvents(w)[0]
	if ev.Data["merge_sha"] != "m1" || fmt.Sprint(ev.Data["pr_number"]) != "7" {
		t.Errorf("epic.closed data = %v, want merge_sha m1 and pr_number 7", ev.Data)
	}
}
