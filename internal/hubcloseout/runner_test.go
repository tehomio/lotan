package hubcloseout

import (
	"context"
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
	"github.com/tehomio/lotan/internal/selection"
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
	now      time.Time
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
	r := New(Options{
		Store:   h.store,
		Mirrors: &Mirrors{Dir: h.mirrors},
		Beads:   func(hubstore.Repo) (beads.Client, error) { return h.beads, nil },
		Forge:   func(hubstore.Repo, string) (forge.Forge, error) { return h.forge, nil },
		ReleaseResolver: func(hubstore.Repo, []string) (lifecycleconfig.Release, error) {
			return h.release, nil
		},
		Publisher: h.pub,
		Now:       func() time.Time { return h.now },
	})
	if err := r.Tick(context.Background()); err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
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
