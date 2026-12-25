package hubcloseout

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	repoID = "org/repo"
	epic   = "lot-1"
	child  = "lot-1.1"
	branch = "epic/lot-1"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// hub is a real local upstream (main carries an active OpenSpec change; the
// epic branch archives it and adds a feature), a SQLite store file that can
// be reopened, and the fakes a Runner needs.
type hub struct {
	t        *testing.T
	work     string
	upstream string
	dbPath   string
	mirrors  string
	store    hubstore.Store
	beads    *beads.Fake
	forge    *forge.Fake
	pub      *FakePublisher
	release  lifecycleconfig.Release
	labels   []string // archive PR labels
	// acceptance, when set, is the [acceptance] policy the runner resolves.
	acceptance *lifecycleconfig.Acceptance
	now        time.Time
}

func newHub(t *testing.T) *hub {
	t.Helper()
	root := t.TempDir()
	h := &hub{
		t: t, work: filepath.Join(root, "work"), upstream: filepath.Join(root, "up.git"),
		dbPath: filepath.Join(root, "hub.sqlite"), mirrors: filepath.Join(root, "mirrors"),
		beads: beads.NewFake(), forge: forge.NewFake(), pub: &FakePublisher{},
		now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if err := os.MkdirAll(h.work, 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "--bare", "-b", "main", h.upstream)
	git(t, h.work, "init", "-b", "main")
	change := filepath.Join(h.work, "openspec", "changes", "my-change")
	if err := os.MkdirAll(change, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(change, "proposal.md"), []byte("p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, h.work, "add", ".")
	git(t, h.work, "commit", "-m", "chore: init")
	git(t, h.work, "remote", "add", "origin", h.upstream)
	git(t, h.work, "push", "origin", "main")
	git(t, h.work, "checkout", "-b", branch)
	git(t, h.work, "rm", "-r", "-q", "openspec/changes/my-change")
	if err := os.WriteFile(filepath.Join(h.work, "feature.txt"), []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, h.work, "add", ".")
	git(t, h.work, "commit", "-m", "feat: the feature")
	git(t, h.work, "push", "origin", branch)

	h.release.Value = "none"
	h.beads.ChildrenByParent[""] = []beads.Record{
		beads.Bead(epic, "Epic", beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType),
			beads.WithField("notes", "openspec=my-change")),
	}
	h.beads.ChildrenByParent[epic] = []beads.Record{
		beads.Bead(child, "Child epic", beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType)),
	}
	h.open()
	ctx := context.Background()
	if err := h.store.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, GitRemoteURL: h.upstream, UpdatedAt: h.now}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: epic, Kind: "epic", SetAt: h.now}); err != nil {
		t.Fatal(err)
	}
	return h
}

// open (re)opens the store file, as a lotan-server restart does.
func (h *hub) open() {
	h.t.Helper()
	if h.store != nil {
		if err := h.store.Close(); err != nil {
			h.t.Fatal(err)
		}
	}
	s, err := hubstore.Open(context.Background(), hubstore.Config{DSN: h.dbPath})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = s.Close() })
	h.store = s
}

// tick restarts the hub (fresh store connection, fresh Runner and mirrors
// manager over the same files) and runs one closeout pass.
func (h *hub) tick() {
	h.t.Helper()
	h.open()
	o := Options{
		Store:   h.store,
		Mirrors: h.warmMirrors(),
		Beads:   func(hubstore.Repo) (beads.Client, error) { return h.beads, nil },
		Forge:   func(hubstore.Repo, string) (forge.Forge, error) { return h.forge, nil },
		ReleaseResolver: func(hubstore.Repo, []string) (lifecycleconfig.Release, error) {
			return h.release, nil
		},
		ArchiveLabels: func(context.Context, hubstore.Repo) []string { return h.labels },
		Publisher:     h.pub,
		Now:           func() time.Time { return h.now },
	}
	if h.acceptance != nil {
		o.AcceptanceResolver = func(hubstore.Repo) (lifecycleconfig.Acceptance, error) { return *h.acceptance, nil }
	}
	r := New(o)
	if err := r.Tick(context.Background()); err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
}

// warmMirrors is a fresh mirrors manager over h's mirror directory whose
// mirror of the repo has finished its first clone: a Tick never waits for
// one, it skips the repo until the clone is done.
func (h *hub) warmMirrors() *Mirrors {
	h.t.Helper()
	m := &Mirrors{Dir: h.mirrors}
	repo := hubstore.Repo{HubRepoID: repoID, GitRemoteURL: h.upstream}
	if err := m.With(repo, func(string, process.Runner) error { return nil }); err != nil {
		h.t.Fatalf("warming the mirror: %v", err)
	}
	return m
}

func (h *hub) drain() hubstore.Drain {
	h.t.Helper()
	ds, err := h.store.ListDrains(context.Background(), repoID)
	if err != nil || len(ds) != 1 {
		h.t.Fatalf("ListDrains = %v, %v; want the one drain", ds, err)
	}
	return ds[0]
}

// merge lands the epic branch on upstream main, as the integration PR's merge.
func (h *hub) merge() string {
	h.t.Helper()
	git(h.t, h.work, "checkout", "main")
	git(h.t, h.work, "merge", "--no-ff", "-m", "Merge epic", branch)
	git(h.t, h.work, "push", "origin", "main")
	return git(h.t, h.work, "rev-parse", "HEAD")
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Server-side epic closeout for hub-managed repositories
func TestEpicCloseoutIntegrationPRReleaseGateAndRestarts(t *testing.T) {
	h := newHub(t)

	// Pass 1: the child epic closes first (bottom-up); the root is held behind
	// a newly opened integration PR even though its OpenSpec change is still
	// active on main (the branch archives it), and the closeout is persisted.
	h.tick()
	if len(h.forge.Created) != 1 || h.forge.Created[0].Head != branch || h.forge.Created[0].Base != "main" {
		t.Fatalf("created PRs = %+v, want one %s -> main", h.forge.Created, branch)
	}
	if !slices.Equal(h.beads.Closed, []string{child}) {
		t.Fatalf("closed = %v, want only the child epic", h.beads.Closed)
	}
	c := h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutPROpen || c.PRNumber != 1 {
		t.Fatalf("persisted closeout = %+v, want pr-open #1", c)
	}

	// Pass 2 (after a restart): the PR merged, but the release workflow is
	// still running: the epic is held in awaiting-release.
	h.release.Value = "workflow"
	h.release.Workflows.Value = []string{"ci"}
	h.release.TimeoutMinutes.Value = 30
	sha := h.merge()
	pr := model.NewPullRequest(1)
	pr.State, pr.MergeSHA = model.PrMerged, sha
	h.forge.ByBranch[branch] = pr
	h.forge.RunsBySHA = map[string][]github.WorkflowRun{sha: {{DatabaseID: 7, WorkflowName: "ci", Status: "in_progress"}}}
	h.tick()
	c = h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutAwaitingRelease || c.MergeSHA != sha {
		t.Fatalf("persisted closeout = %+v, want awaiting-release at %s", c, sha)
	}
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while its release was unconfirmed")
	}
	started := c.StartedAt

	// Pass 3 (after another restart): a later pass in the same stage keeps the
	// stage's start; once the workflow succeeds the epic closes in Dolt and its
	// drain is removed.
	h.now = h.now.Add(time.Minute)
	h.tick()
	if got := h.drain().Closeout; got == nil || got.StartedAt != started {
		t.Fatalf("closeout after a same-stage pass = %+v, want StartedAt %s kept", got, started)
	}
	h.forge.RunsBySHA[sha] = []github.WorkflowRun{{DatabaseID: 7, WorkflowName: "ci", Status: "completed", Conclusion: "success"}}
	publishedBefore := len(h.pub.Published())
	h.tick()
	if !slices.Equal(h.beads.Closed, []string{child, epic}) {
		t.Fatalf("closed = %v, want [%s %s] bottom-up", h.beads.Closed, child, epic)
	}
	if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
		t.Fatalf("drains = %v, %v; want the finished drain removed", ds, err)
	}
	if len(h.pub.Published()) <= publishedBefore {
		t.Fatal("no drains update was published")
	}
}

// setAcceptance records acceptance_json on the drain epic's tracker record.
func (h *hub) setAcceptance(state string) {
	rec := beads.Bead(epic, "Epic", beads.WithField("issue_type", selection.EpicIssueType), beads.WithField("notes", "openspec=my-change"))
	rec.Metadata = json.RawMessage(`{"acceptance_json":` + state + `}`)
	h.beads.Records[epic] = rec
}

func TestOpenSpecEpicStaysOpenUntilAcceptanceIsSatisfiedAtTheBranchTip(t *testing.T) {
	h := newHub(t)
	h.acceptance = &lifecycleconfig.Acceptance{
		Mode:                 lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired},
		MaxRemediationRounds: lifecycleconfig.Point[int]{Value: 2},
	}
	tip := git(t, h.work, "rev-parse", branch)

	// Pass 1: the integration PR opens; no acceptance run is leased at the
	// tip yet, so the run is queued, not running.
	h.tick()
	c := h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutAcceptanceQueued || c.PRNumber != 1 || c.AcceptanceHeadSHA != tip {
		t.Fatalf("closeout = %+v, want acceptance-queued for PR #1 at %s", c, tip)
	}

	// The dispatcher leases the run (acceptance_json running at the tip):
	// the run is live.
	h.setAcceptance(`{"schema_version":1,"status":"running","head_sha":"` + tip + `","max_rounds":2}`)
	h.tick()
	if c = h.drain().Closeout; c == nil || c.Stage != model.CloseoutAcceptanceRunning || c.AcceptanceStatus != "running" {
		t.Fatalf("closeout = %+v, want acceptance-running while the run is leased", c)
	}

	// The lease drops (acceptance_json back to pending): queued again.
	h.setAcceptance(`{"schema_version":1,"status":"pending","head_sha":"` + tip + `","max_rounds":2}`)
	h.tick()
	if c = h.drain().Closeout; c == nil || c.Stage != model.CloseoutAcceptanceQueued || c.AcceptanceStatus != "pending" {
		t.Fatalf("closeout = %+v, want acceptance-queued once the run's lease dropped", c)
	}

	// An escalated verdict is projected with its reason and round.
	openPR := model.NewPullRequest(1)
	openPR.HeadSHA = tip
	h.forge.ByBranch[branch] = openPR
	h.setAcceptance(`{"schema_version":1,"status":"escalated","head_sha":"` + tip + `","rounds_used":2,"max_rounds":2,"escalation_reason":"remediation round cap exhausted (2/2)"}`)
	h.tick()
	c = h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutAcceptanceEscalated || c.AcceptanceStatus != "escalated" ||
		c.AcceptanceRound != 2 || !strings.Contains(c.Detail, "round cap") {
		t.Fatalf("closeout = %+v, want acceptance-escalated round 2 with its reason", c)
	}

	// That escalation belongs to an older head: at this tip the run is
	// queued afresh, pending, with no stale head, status or reason.
	const oldHead = "0123456789abcdef0123456789abcdef01234567"
	h.setAcceptance(`{"schema_version":1,"status":"escalated","head_sha":"` + oldHead + `","rounds_used":2,"max_rounds":2,"escalation_reason":"remediation round cap exhausted (2/2)"}`)
	h.tick()
	if c = h.drain().Closeout; c == nil || c.Stage != model.CloseoutAcceptanceQueued || c.AcceptanceStatus != "pending" ||
		c.AcceptanceHeadSHA != tip || c.Detail != "" {
		t.Fatalf("closeout = %+v, want acceptance-queued pending at %s with no stale detail", c, tip)
	}
	h.setAcceptance(`{"schema_version":1,"status":"escalated","head_sha":"` + tip + `","rounds_used":2,"max_rounds":2,"escalation_reason":"remediation round cap exhausted (2/2)"}`)
	h.tick()

	// The PR merges around the gate: the finished epic still stays open.
	sha := h.merge()
	merged := model.NewPullRequest(1)
	merged.State, merged.MergeSHA, merged.HeadSHA = model.PrMerged, sha, tip
	h.forge.ByBranch[branch] = merged
	h.tick()
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while its acceptance is escalated")
	}
	if c = h.drain().Closeout; c == nil || c.Stage != model.CloseoutAcceptanceEscalated {
		t.Fatalf("closeout = %+v, want acceptance-escalated kept", c)
	}

	// Acceptance passes at the tip: the epic closes and its drain ends.
	h.setAcceptance(`{"schema_version":1,"status":"passed","head_sha":"` + tip + `","rounds_used":2,"max_rounds":2}`)
	h.tick()
	if !slices.Contains(h.beads.Closed, epic) {
		t.Fatalf("closed = %v, want %s closed once acceptance passed", h.beads.Closed, epic)
	}
	if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
		t.Fatalf("drains = %v, %v; want the finished drain removed", ds, err)
	}
}

func TestEpicCloseoutParksAfterThreeFailedClosesAcrossRestarts(t *testing.T) {
	h := newHub(t)
	h.beads.CloseErr[child] = errors.New("dolt down")
	for want := 1; want <= 2; want++ {
		h.tick()
		if got := h.drain().CloseoutFails; got != want {
			t.Fatalf("closeout_fails = %d, want %d", got, want)
		}
	}
	h.tick()
	if got := h.beads.LabelsAdded[child]; !slices.Equal(got, []string{parkLabel}) {
		t.Fatalf("labels added to %s = %v, want [%s]", child, got, parkLabel)
	}
	if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
		t.Fatalf("drains = %v, %v; want the exhausted drain ended", ds, err)
	}
}

// archiveUpstream is a real upstream whose main carries the active OpenSpec
// change "my-change" and whose epic branch adds a feature on top of it. It
// returns the upstream, a working clone and the repo record.
func archiveUpstream(t *testing.T) (upstream, work string, repo hubstore.Repo) {
	t.Helper()
	root := t.TempDir()
	upstream, work = filepath.Join(root, "up.git"), filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(work, "openspec", "changes", "my-change"), 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "--bare", "-b", "main", upstream)
	git(t, work, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "openspec", "changes", "my-change", "proposal.md"), []byte("p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "chore: init")
	git(t, work, "remote", "add", "origin", upstream)
	git(t, work, "push", "origin", "main")
	git(t, work, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(work, "feature.txt"), []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "feat: the feature")
	git(t, work, "push", "origin", branch)
	return upstream, work, hubstore.Repo{HubRepoID: repoID, GitRemoteURL: upstream}
}

func commitFile(t *testing.T, work, branchName, file, content string) {
	t.Helper()
	git(t, work, "checkout", branchName)
	if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "chore: "+file)
	git(t, work, "push", "origin", branchName)
}

func TestMirrorWorktreeArchivesMergesAndPushes(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	commitFile(t, work, "main", "other.txt", "o\n") // main moved on after the epic branched
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}

	// A post-checkout hook in the mirror must never run: the hub executes nothing
	// from a repo it mirrors.
	if err := mirrors.With(repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(mirrors.Path(repoID), "hooks")
	marker := filepath.Join(t.TempDir(), "hook-marker")
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil { //nolint:gosec // hook must be executable
		t.Fatal(err)
	}

	var dir string
	err := mirrors.WithWorktree(context.Background(), repo, "origin/"+branch, func(w *Worktree) error {
		dir = w.Dir()
		if err := w.Archive(context.Background(), "my-change", epic); err != nil {
			return err
		}
		res, err := w.Merge(context.Background(), "origin/main")
		if err != nil || res.Conflict {
			t.Fatalf("Merge = %+v, %v; want a clean merge", res, err)
		}
		return w.Push(context.Background(), branch)
	})
	if err != nil {
		t.Fatalf("WithWorktree: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a repo hook ran while the worktree was opened")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("worktree %s still exists after the callback", dir)
	}

	tree := git(t, upstream, "ls-tree", "-r", "--name-only", branch)
	if strings.Contains(tree, "openspec/changes/my-change/") {
		t.Errorf("active change still on %s:\n%s", branch, tree)
	}
	for _, want := range []string{"-my-change/proposal.md", "feature.txt", "other.txt"} {
		if !strings.Contains(tree, want) {
			t.Errorf("%s lacks %s:\n%s", branch, want, tree)
		}
	}
	if err := exec.Command("git", "-C", upstream, "merge-base", "--is-ancestor", "main", branch).Run(); err != nil {
		t.Errorf("main was not merged into %s: %v", branch, err)
	}
	if msg := git(t, upstream, "log", "-2", "--format=%B", branch); !strings.Contains(msg, "archive my-change") || !strings.Contains(msg, "Epic: "+epic) {
		t.Errorf("recent commit messages = %q, want the archive commit", msg)
	}
}

func TestMirrorWorktreePushRefusesToOverwriteARacingPush(t *testing.T) {
	upstream, work, repo := archiveUpstream(t)
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	err := mirrors.WithWorktree(context.Background(), repo, "origin/"+branch, func(w *Worktree) error {
		if err := w.Archive(context.Background(), "my-change", epic); err != nil {
			return err
		}
		commitFile(t, work, branch, "theirs.txt", "t\n") // someone pushes after the mirror's fetch
		return w.Push(context.Background(), branch)
	})
	if err == nil {
		t.Fatal("Push overwrote a commit pushed after the mirror's fetch")
	}
	if tree := git(t, upstream, "ls-tree", "-r", "--name-only", branch); !strings.Contains(tree, "theirs.txt") {
		t.Errorf("the racing commit was lost:\n%s", tree)
	}
}

func TestMirrorWorktreeMergeReportsConflictAndLeavesTreeClean(t *testing.T) {
	_, work, repo := archiveUpstream(t)
	commitFile(t, work, "main", "feature.txt", "conflicting\n")
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	err := mirrors.WithWorktree(context.Background(), repo, "origin/"+branch, func(w *Worktree) error {
		res, err := w.Merge(context.Background(), "origin/main")
		if err != nil || !res.Conflict || !slices.Equal(res.Files, []string{"feature.txt"}) {
			t.Fatalf("Merge = %+v, %v; want a conflict on feature.txt", res, err)
		}
		if status := git(t, w.Dir(), "status", "--porcelain"); status != "" {
			t.Errorf("worktree not clean after the aborted merge: %q", status)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMirrorMergePRHonoursReleaseTrain(t *testing.T) {
	_, _, repo := archiveUpstream(t)
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	const head = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name        string
		title       string
		mode        releasetrain.Mode
		releaseHold bool
		wantReason  string // "" means merged
	}{
		{"patch-only merges a fix", "fix(api): handle nil", releasetrain.ModePatchOnly, false, ""},
		{"patch-only holds a feature", "feat(api): add endpoint", releasetrain.ModePatchOnly, false, "capability_not_allowed"},
		{"patch-only holds an unclassifiable title", "update things", releasetrain.ModePatchOnly, false, "unknown_classification"},
		{"accepting-capabilities merges a feature", "feat(api): add endpoint", releasetrain.ModeAcceptingCapabilities, false, ""},
		{"release_hold blocks even a fix", "fix(api): handle nil", releasetrain.ModeAcceptingCapabilities, true, "release_hold"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fg := supervisorforge.NewFakeClient()
			fg.PRs = []supervisorforge.PRSummary{{Number: 7, HeadSHA: head, Title: tt.title}}
			err := mirrors.MergePR(context.Background(), repo, fg, MergeRequest{
				Number: 7, HeadSHA: head, Method: supervisorforge.MergeSquash,
				Title: tt.title, Mode: tt.mode, ReleaseHold: tt.releaseHold,
			})
			if tt.wantReason == "" {
				if err != nil || len(fg.Merges) != 1 || fg.Merges[0].HeadSHA != head || fg.Merges[0].Method != supervisorforge.MergeSquash {
					t.Fatalf("MergePR = %v, merges %+v; want one squash merge at %s", err, fg.Merges, head)
				}
				return
			}
			var blocked *MergeBlockedError
			if !errors.Is(err, ErrMergeBlocked) || !errors.As(err, &blocked) || blocked.Reason != tt.wantReason {
				t.Fatalf("MergePR = %v, want blocked with %s", err, tt.wantReason)
			}
			if len(fg.Merges) != 0 {
				t.Fatalf("a blocked merge reached the forge: %+v", fg.Merges)
			}
		})
	}
}

// archiveHead is the archive-only closeout branch of the test epic.
const archiveHead = "openspec-archive/" + epic

// landedHub is a hub whose epic branch already landed (it is gone from the
// upstream) while main still carries the epic's active OpenSpec change.
func landedHub(t *testing.T) *hub {
	t.Helper()
	h := newHub(t)
	git(t, h.work, "push", "origin", "--delete", branch)
	return h
}

func TestLandedEpicWithActiveOpenSpecGetsOneArchivePRThenCloses(t *testing.T) {
	h := landedHub(t)
	h.labels = []string{"patch-only"}

	// Pass 1: the archive is pushed on its own branch off main and one PR is
	// opened and persisted; the epic stays open.
	h.tick()
	if len(h.forge.Created) != 1 {
		t.Fatalf("created PRs = %+v, want one archive PR", h.forge.Created)
	}
	pr := h.forge.Created[0]
	if pr.Head != archiveHead || pr.Base != "main" || pr.Title != "chore(openspec): archive my-change ("+epic+")" ||
		!slices.Equal(pr.Labels, []string{"patch-only"}) {
		t.Fatalf("archive PR = %+v", pr)
	}
	tree := git(t, h.upstream, "ls-tree", "-r", "--name-only", archiveHead)
	if strings.Contains(tree, "openspec/changes/my-change/") || !strings.Contains(tree, "-my-change/proposal.md") {
		t.Fatalf("%s does not archive the change:\n%s", archiveHead, tree)
	}
	if subject := git(t, h.upstream, "log", "-1", "--format=%s", archiveHead); subject != pr.Title {
		t.Errorf("archive commit subject = %q, want %q", subject, pr.Title)
	}
	if git(t, h.upstream, "rev-parse", archiveHead+"^") != git(t, h.upstream, "rev-parse", "main") {
		t.Error("the archive branch is not one commit off main")
	}
	if c := h.drain().Closeout; c == nil || c.Stage != model.CloseoutPROpen || c.PRNumber != 1 || c.Head != archiveHead {
		t.Fatalf("persisted closeout = %+v, want pr-open #1 on %s", c, archiveHead)
	}
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while its OpenSpec change is active")
	}

	// Pass 2 (after a restart): still held behind the same PR, no duplicate.
	h.tick()
	if len(h.forge.Created) != 1 || h.drain().Closeout.PRNumber != 1 {
		t.Fatalf("second pass: created %+v, closeout %+v; want the one PR kept", h.forge.Created, h.drain().Closeout)
	}

	// Pass 3: the archive PR merged; the epic closes and its drain ends.
	git(t, h.work, "fetch", "origin")
	git(t, h.work, "checkout", "main")
	git(t, h.work, "merge", "--no-ff", "-m", "Merge archive", "origin/"+archiveHead)
	git(t, h.work, "push", "origin", "main")
	merged := model.NewPullRequest(1)
	merged.State, merged.MergeSHA = model.PrMerged, git(t, h.work, "rev-parse", "HEAD")
	h.forge.ByBranch[archiveHead] = merged
	h.tick()
	if !slices.Equal(h.beads.Closed, []string{child, epic}) {
		t.Fatalf("closed = %v, want [%s %s]", h.beads.Closed, child, epic)
	}
	if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
		t.Fatalf("drains = %v, %v; want the finished drain removed", ds, err)
	}
}

func TestLandedEpicAdoptsAnOpenArchivePR(t *testing.T) {
	h := landedHub(t)
	open := model.NewPullRequest(9)
	h.forge.ByBranch[archiveHead] = open
	h.tick()
	if len(h.forge.Created) != 0 {
		t.Fatalf("created PRs = %+v, want the open one adopted", h.forge.Created)
	}
	if c := h.drain().Closeout; c == nil || c.Stage != model.CloseoutPROpen || c.PRNumber != 9 || c.Head != archiveHead {
		t.Fatalf("persisted closeout = %+v, want pr-open #9 on %s", c, archiveHead)
	}
}

func TestLandedEpicLabelledForAPersonGetsNoArchivePR(t *testing.T) {
	for _, label := range []string{"no-auto", parkLabel} {
		t.Run(label, func(t *testing.T) {
			h := landedHub(t)
			h.beads.ChildrenByParent[""] = []beads.Record{
				beads.Bead(epic, "Epic", beads.WithLabels([]string{label}), beads.WithField("issue_type", selection.EpicIssueType),
					beads.WithField("notes", "openspec=my-change")),
			}
			h.tick()
			if len(h.forge.Created) != 0 || h.drain().Closeout != nil || slices.Contains(h.beads.Closed, epic) {
				t.Fatalf("created %+v, closeout %+v, closed %v; want the epic held untouched",
					h.forge.Created, h.drain().Closeout, h.beads.Closed)
			}
			if out, err := exec.Command("git", "-C", h.upstream, "rev-parse", "--verify", "--quiet", archiveHead).CombinedOutput(); err == nil {
				t.Fatalf("an archive branch was pushed: %s", out)
			}
		})
	}
}

func TestLandedEpicFailedArchiveCountsAsACloseoutFailure(t *testing.T) {
	h := landedHub(t)
	// A delta spec that disagrees with main's spec: the archive refuses.
	git(t, h.work, "checkout", "main")
	for rel, content := range map[string]string{
		"openspec/specs/cap/spec.md":                   "### Requirement: A\nbody one\n",
		"openspec/changes/my-change/specs/cap/spec.md": "### Requirement: A\nbody two\n",
	} {
		p := filepath.Join(h.work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, h.work, "add", ".")
	git(t, h.work, "commit", "-m", "chore: specs")
	git(t, h.work, "push", "origin", "main")

	h.tick()
	d := h.drain()
	if d.CloseoutFails != 1 || d.Closeout != nil || len(h.forge.Created) != 0 {
		t.Fatalf("closeout_fails = %d, closeout %+v, created %+v; want one counted failure and no PR",
			d.CloseoutFails, d.Closeout, h.forge.Created)
	}
}

func TestTwoPhasePostMergeCloseoutIntegrationAndFinalClose(t *testing.T) {
	h := newHub(t)
	// Replace the default child with an unlabelled sub-epic holding a
	// post-merge bead and its transitive blocks dependent.
	const (
		subEpic = "lot-1.sub"
		pmBead  = "lot-1.pm"
		depBead = "lot-1.dep"
	)
	h.beads.ChildrenByParent[epic] = []beads.Record{
		beads.Bead(subEpic, "Post-merge sub-epic", beads.WithField("issue_type", selection.EpicIssueType)),
	}
	h.beads.ChildrenByParent[subEpic] = []beads.Record{
		beads.Bead(pmBead, "Post-merge deploy", beads.WithLabels([]string{"post-merge"})),
		beads.Bead(depBead, "Digest pin", beads.WithField("dependencies", []beads.Dependency{
			{IssueID: depBead, DependsOnID: pmBead, Type: beads.BlockingDependency},
		})),
	}

	// Pass 1: all pre-merge work is closed (only PostMergeSet descendants
	// remain under the unlabelled sub-epic), so the hub opens the integration
	// PR without closing either epic.
	h.tick()
	if len(h.forge.Created) != 1 || h.forge.Created[0].Head != branch || h.forge.Created[0].Base != "main" {
		t.Fatalf("created PRs = %+v, want one %s -> main", h.forge.Created, branch)
	}
	if len(h.beads.Closed) != 0 {
		t.Fatalf("closed = %v, want none while integration and post-merge work remain", h.beads.Closed)
	}
	if c := h.drain().Closeout; c == nil || c.Stage != model.CloseoutPROpen || c.PRNumber != 1 {
		t.Fatalf("persisted closeout = %+v, want pr-open #1", c)
	}

	// Pass 2: PR #1 merges (retaining epic/<id> on origin, as squash-merge
	// without branch deletion does) and release workflow confirms. Closeout
	// transitions to CloseoutPostMerge carrying integration facts; epic and
	// drain stay open.
	h.release.Value = "workflow"
	h.release.Workflows.Value = []string{"ci"}
	h.release.TimeoutMinutes.Value = 30
	sha := h.merge()
	pr := model.NewPullRequest(1)
	pr.State, pr.MergeSHA, pr.URL = model.PrMerged, sha, "https://example/pr/1"
	h.forge.ByBranch[branch] = pr
	h.forge.RunsBySHA = map[string][]github.WorkflowRun{
		sha: {{DatabaseID: 11, WorkflowName: "ci", Status: "completed", Conclusion: "success"}},
	}
	h.tick()

	c := h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutPostMerge || c.PRNumber != 1 || c.PRURL != pr.URL ||
		c.MergeSHA != sha || c.ReleaseMode != "workflow" || !strings.Contains(c.Detail, "2 post-merge") {
		t.Fatalf("persisted closeout = %+v, want post-merge with facts and 2 remaining", c)
	}
	if len(h.beads.Closed) != 0 {
		t.Fatalf("closed = %v, want none while post-merge beads remain", h.beads.Closed)
	}

	// Pass 3 (after restart): retained remote branch must not open a duplicate PR.
	h.tick()
	if len(h.forge.Created) != 1 {
		t.Fatalf("created PRs after post-merge pass = %+v, want no duplicate PR", h.forge.Created)
	}
	if got := h.drain().Closeout; got == nil || got.Stage != model.CloseoutPostMerge {
		t.Fatalf("closeout = %+v, want post-merge preserved", got)
	}

	// Pass 4: post-merge beads close; hub closes sub-epic and epic bottom-up
	// and removes the drain without opening another PR.
	h.beads.Statuses[pmBead] = beads.StatusClosed
	h.beads.Statuses[depBead] = beads.StatusClosed
	h.tick()
	if !slices.Equal(h.beads.Closed, []string{subEpic, epic}) {
		t.Fatalf("closed = %v, want [%s %s]", h.beads.Closed, subEpic, epic)
	}
	if len(h.forge.Created) != 1 {
		t.Fatalf("created PRs = %+v, want no extra PR on final close", h.forge.Created)
	}
	if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
		t.Fatalf("drains = %v, %v; want finished drain removed", ds, err)
	}
}

func TestPostMergeFastPathWithoutEpicBranchTransitionsToPostMerge(t *testing.T) {
	h := landedHub(t)
	// Remove the active OpenSpec reference so nothing blocks the fast-path.
	h.beads.ChildrenByParent[""] = []beads.Record{
		beads.Bead(epic, "Epic", beads.WithField("issue_type", selection.EpicIssueType)),
	}
	h.beads.ChildrenByParent[epic] = []beads.Record{
		beads.Bead("lot-1.pm", "Post-merge only", beads.WithLabels([]string{"phase:post-merge"})),
	}

	h.tick()

	if len(h.forge.Created) != 0 {
		t.Fatalf("created PRs = %+v, want none on fast-path", h.forge.Created)
	}
	c := h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutPostMerge || !strings.Contains(c.Detail, "1 post-merge") {
		t.Fatalf("persisted closeout = %+v, want post-merge with 1 remaining", c)
	}
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while post-merge child remains")
	}
}

func TestLandedEpicWithPostMergeChildGetsArchivePRThenEntersPostMerge(t *testing.T) {
	h := landedHub(t)
	h.beads.ChildrenByParent[epic] = []beads.Record{
		beads.Bead("lot-1.pm", "Post-merge work", beads.WithLabels([]string{"post-merge"})),
	}

	// Pass 1: epic/<id> already landed without archiving OpenSpec, and only
	// a post-merge child remains -> hub opens the archive-only PR.
	h.tick()
	if len(h.forge.Created) != 1 || h.forge.Created[0].Head != archiveHead {
		t.Fatalf("created PRs = %+v, want one archive PR on %s", h.forge.Created, archiveHead)
	}
	if c := h.drain().Closeout; c == nil || c.Stage != model.CloseoutPROpen || c.Head != archiveHead {
		t.Fatalf("persisted closeout = %+v, want pr-open on %s", c, archiveHead)
	}

	// Pass 2: archive PR merges -> transitions to CloseoutPostMerge without
	// closing the epic while lot-1.pm remains open.
	git(t, h.work, "fetch", "origin")
	git(t, h.work, "checkout", "main")
	git(t, h.work, "merge", "--no-ff", "-m", "Merge archive", "origin/"+archiveHead)
	git(t, h.work, "push", "origin", "main")
	merged := model.NewPullRequest(1)
	merged.State, merged.MergeSHA = model.PrMerged, git(t, h.work, "rev-parse", "HEAD")
	h.forge.ByBranch[archiveHead] = merged
	h.tick()

	c := h.drain().Closeout
	if c == nil || c.Stage != model.CloseoutPostMerge || c.PRNumber != 1 || c.MergeSHA != merged.MergeSHA {
		t.Fatalf("persisted closeout = %+v, want post-merge after archive PR", c)
	}
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while post-merge child remains")
	}
}

type rateLimitAwareForge struct {
	*forge.Fake
	wait time.Duration
}

func (f *rateLimitAwareForge) RateLimitWait() time.Duration { return f.wait }

func TestRunnerBacksOffOnForgeRateLimit(t *testing.T) {
	h := newHub(t)
	h.beads.ChildrenByParent[epic] = nil // epic finished

	rlForge := &rateLimitAwareForge{Fake: h.forge, wait: 3 * time.Minute}
	forgeCalls := 0
	r := New(Options{
		Store:   h.store,
		Mirrors: h.warmMirrors(),
		Beads:   func(hubstore.Repo) (beads.Client, error) { return h.beads, nil },
		Forge: func(hubstore.Repo, string) (forge.Forge, error) {
			forgeCalls++
			return rlForge, nil
		},
		ReleaseResolver: func(hubstore.Repo, []string) (lifecycleconfig.Release, error) {
			return h.release, nil
		},
		Publisher: h.pub,
		Now:       func() time.Time { return h.now },
	})

	// Tick 1: forge reports active rate-limit backoff -> Tick returns nil and
	// stops before opening a PR or closing the epic.
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("rate-limited Tick: %v", err)
	}
	if forgeCalls != 1 {
		t.Fatalf("forgeCalls = %d, want 1", forgeCalls)
	}
	if len(h.forge.Created) != 0 {
		t.Fatalf("created PRs during rate limit = %+v, want none", h.forge.Created)
	}

	// Tick 2 (within 3m backoff): skipped before touching mirrors or forge.
	h.now = h.now.Add(time.Minute)
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("backed-off Tick: %v", err)
	}
	if forgeCalls != 1 {
		t.Fatalf("forgeCalls during backoff = %d, want 1", forgeCalls)
	}

	// Tick 3 (past 3m backoff): clears and resumes normally.
	h.now = h.now.Add(3 * time.Minute)
	rlForge.wait = 0
	if err := r.Tick(context.Background()); err != nil {
		t.Fatalf("resumed Tick: %v", err)
	}
	if forgeCalls != 2 || len(h.forge.Created) != 1 {
		t.Fatalf("after resume: forgeCalls=%d created=%d, want 2 and 1", forgeCalls, len(h.forge.Created))
	}
	if d := h.drain(); d.CloseoutFails != 0 {
		t.Fatalf("CloseoutFails = %d, want 0", d.CloseoutFails)
	}
}

func TestHeldDrainSuppressesCloseoutUntilHoldReleased(t *testing.T) {
	h := newHub(t)
	h.beads.ChildrenByParent[epic] = nil // all children finished
	if err := h.store.SetDrainHold(context.Background(), repoID, epic, true, "release freeze", "alice"); err != nil {
		t.Fatalf("SetDrainHold: %v", err)
	}

	// Tick 1 (held): no PR opened, no closeout recorded, epic stays open.
	h.tick()
	if len(h.forge.Created) != 0 {
		t.Fatalf("created PRs while held = %+v, want none", h.forge.Created)
	}
	if slices.Contains(h.beads.Closed, epic) {
		t.Fatal("epic closed while drain is held")
	}
	if d := h.drain(); d.Closeout != nil || !d.HoldCloseout {
		t.Fatalf("drain while held = %+v, want HoldCloseout=true and nil Closeout", d)
	}

	// Release the hold: closeout resumes and opens the integration PR.
	if err := h.store.SetDrainHold(context.Background(), repoID, epic, false, "", ""); err != nil {
		t.Fatalf("SetDrainHold(false): %v", err)
	}
	h.tick()
	if len(h.forge.Created) != 1 || h.forge.Created[0].Head != "epic/"+epic {
		t.Fatalf("created PRs after unhold = %+v, want one integration PR", h.forge.Created)
	}
}

func TestPostMergeChoreDetachesAndClosesParentEpicWhileBlockingPostMergeHolds(t *testing.T) {
	t.Run("chore-only remainder detaches and closes parent epic on merge", func(t *testing.T) {
		h := newHub(t)
		const choreBead = "lot-1.chore"
		h.beads.ChildrenByParent[epic] = []beads.Record{
			beads.Bead(choreBead, "Sync Miro diagram", beads.WithLabels([]string{"post-merge-chore"})),
		}

		// Pass 1: opens integration PR.
		h.tick()
		if len(h.forge.Created) != 1 || h.forge.Created[0].Head != "epic/"+epic {
			t.Fatalf("created PRs = %+v, want one integration PR", h.forge.Created)
		}

		// Pass 2: PR merges -> detaches chore, notes merge SHA, closes parent epic, removes drain.
		sha := h.merge()
		pr := model.NewPullRequest(1)
		pr.State, pr.MergeSHA, pr.URL = model.PrMerged, sha, "https://example/pr/1"
		h.forge.ByBranch["epic/"+epic] = pr
		h.tick()
		if len(h.beads.DetachCalls) != 1 || h.beads.DetachCalls[0] != (beads.DetachCall{Child: choreBead, Parent: epic}) {
			t.Fatalf("DetachCalls = %+v, want [{%s %s}]", h.beads.DetachCalls, choreBead, epic)
		}
		if notes := strings.Join(h.beads.Notes[choreBead], "\n"); !strings.Contains(notes, sha) || !strings.Contains(notes, "[post-merge-chore]") {
			t.Fatalf("chore notes = %q, want merge SHA %s and [post-merge-chore] marker", notes, sha)
		}
		if !slices.Equal(h.beads.Closed, []string{epic}) {
			t.Fatalf("closed = %v, want [%s]", h.beads.Closed, epic)
		}
		if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
			t.Fatalf("drains = %v, %v; want finished drain removed", ds, err)
		}
	})

	t.Run("blocking post-merge holds in stage post-merge then chore detaches when blocking closes", func(t *testing.T) {
		h := newHub(t)
		const blockBead = "lot-1.pm"
		const choreBead = "lot-1.chore"
		h.beads.ChildrenByParent[epic] = []beads.Record{
			beads.Bead(blockBead, "Post-merge deploy", beads.WithLabels([]string{"post-merge"})),
			beads.Bead(choreBead, "Post-merge chore", beads.WithLabels([]string{"post-merge-chore"})),
		}

		// Pass 1: opens integration PR.
		h.tick()
		// Pass 2: PR merges -> enters CloseoutPostMerge without closing epic or detaching chore yet.
		sha := h.merge()
		pr := model.NewPullRequest(1)
		pr.State, pr.MergeSHA, pr.URL = model.PrMerged, sha, "https://example/pr/1"
		h.forge.ByBranch["epic/"+epic] = pr
		h.tick()
		if c := h.drain().Closeout; c == nil || c.Stage != model.CloseoutPostMerge || c.MergeSHA != sha {
			t.Fatalf("closeout = %+v, want post-merge with merge_sha %s", c, sha)
		}
		if len(h.beads.Closed) != 0 || len(h.beads.DetachCalls) != 0 {
			t.Fatalf("closed=%v detach=%v; want epic held while blocking post-merge remains", h.beads.Closed, h.beads.DetachCalls)
		}

		// Pass 3: blocking post-merge closes -> chore detaches and parent epic closes.
		h.beads.Statuses[blockBead] = beads.StatusClosed
		h.tick()
		if len(h.beads.DetachCalls) != 1 || h.beads.DetachCalls[0] != (beads.DetachCall{Child: choreBead, Parent: epic}) {
			t.Fatalf("DetachCalls = %+v, want [{%s %s}]", h.beads.DetachCalls, choreBead, epic)
		}
		if !slices.Equal(h.beads.Closed, []string{epic}) {
			t.Fatalf("closed = %v, want [%s]", h.beads.Closed, epic)
		}
		if ds, err := h.store.ListDrains(context.Background(), repoID); err != nil || len(ds) != 0 {
			t.Fatalf("drains = %v, %v; want finished drain removed", ds, err)
		}
	})
}
