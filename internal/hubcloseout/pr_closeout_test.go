package hubcloseout

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// prAudit and prWakes record what a worker reports.
type prAudit struct {
	mu   sync.Mutex
	rows []hubstore.AuditEntry
}

func (a *prAudit) AppendAudit(_ context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows = append(a.rows, e)
	return e, nil
}

func (a *prAudit) all() []hubstore.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.rows)
}

type prWakes struct {
	mu    sync.Mutex
	wakes []supervisorflows.WakeException
}

func (p *prWakes) emit(_ context.Context, e supervisorflows.WakeException) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, e)
}

func (p *prWakes) all() []supervisorflows.WakeException {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.wakes)
}

// prEnv is a real bare upstream (main has one commit) plus a worker over a
// mirror of it.
type prEnv struct {
	t        *testing.T
	upstream string
	work     string
	repo     hubstore.Repo
	audit    *prAudit
	wakes    *prWakes
	beads    *beads.Fake
	mirrors  *Mirrors
	cancel   context.CancelFunc
	worker   *PRCloseoutWorker
}

func newPREnv(t *testing.T, runner process.Runner) *prEnv {
	t.Helper()
	root := t.TempDir()
	e := &prEnv{t: t, upstream: filepath.Join(root, "up.git"), work: filepath.Join(root, "work"), audit: &prAudit{}, wakes: &prWakes{}, beads: beads.NewFake()}
	if err := os.MkdirAll(e.work, 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "--bare", "-b", "main", e.upstream)
	git(t, e.work, "init", "-b", "main")
	e.write("README.md", "hi\n")
	git(t, e.work, "add", ".")
	git(t, e.work, "commit", "-m", "chore: init")
	git(t, e.work, "remote", "add", "origin", e.upstream)
	git(t, e.work, "push", "origin", "main")
	e.repo = hubstore.Repo{HubRepoID: repoID, GitRemoteURL: e.upstream}
	e.mirrors = &Mirrors{Dir: filepath.Join(root, "mirrors"), Runner: runner}
	// A cancelled run stops waiting for the mirror's first clone, not the
	// clone: let it finish before the temp dir goes.
	t.Cleanup(e.mirrors.waitClones)
	return e
}

// start builds the worker under a cancellable base context.
func (e *prEnv) start() {
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	e.cancel = cancel
	e.worker = NewPRCloseoutWorker(PRCloseoutOptions{
		BaseCtx: ctx, Mirrors: e.mirrors, Audit: e.audit, EmitWake: e.wakes.emit,
		Beads: func(hubstore.Repo) (beads.Client, error) { return e.beads, nil },
	})
}

func (e *prEnv) write(rel, content string) {
	e.t.Helper()
	p := filepath.Join(e.work, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// branch pushes a new branch off main carrying files, and returns its PR.
func (e *prEnv) branch(name string, num int, files map[string]string) supervisorforge.PRSummary {
	e.t.Helper()
	git(e.t, e.work, "checkout", "-b", name, "main")
	for rel, content := range files {
		e.write(rel, content)
	}
	git(e.t, e.work, "add", ".")
	git(e.t, e.work, "commit", "-m", "feat: "+name)
	git(e.t, e.work, "push", "origin", name)
	git(e.t, e.work, "checkout", "main")
	return supervisorforge.PRSummary{Number: num, HeadRef: name, HeadSHA: e.rev(name)}
}

// commit pushes one more commit of file to an existing branch.
func (e *prEnv) commit(branch, rel, content string) {
	e.t.Helper()
	git(e.t, e.work, "checkout", branch)
	e.write(rel, content)
	git(e.t, e.work, "add", ".")
	git(e.t, e.work, "commit", "-m", "chore: "+rel)
	git(e.t, e.work, "push", "origin", branch)
	git(e.t, e.work, "checkout", "main")
}

func (e *prEnv) rev(ref string) string {
	e.t.Helper()
	return git(e.t, e.upstream, "rev-parse", "refs/heads/"+ref)
}

func (e *prEnv) tree(ref string) string {
	e.t.Helper()
	return git(e.t, e.upstream, "ls-tree", "-r", "--name-only", ref)
}

// run triggers pr and waits for the worker to finish it.
func (e *prEnv) run(pr supervisorforge.PRSummary) {
	e.t.Helper()
	if e.worker == nil {
		e.start()
	}
	if err := e.worker.TriggerCloseout(context.Background(), e.repo, pr); err != nil {
		e.t.Fatalf("TriggerCloseout: %v", err)
	}
	e.worker.Wait()
}

func (e *prEnv) detail(row hubstore.AuditEntry) closeoutResult {
	e.t.Helper()
	var d closeoutResult
	if err := json.Unmarshal([]byte(row.DetailJSON), &d); err != nil {
		e.t.Fatalf("detail %q: %v", row.DetailJSON, err)
	}
	return d
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-side async PR closeout worker over detached mirror worktrees
func TestPRCloseoutOutcomes(t *testing.T) {
	const specV1, specV2 = "### Requirement: A\nbody one\n", "### Requirement: A\nbody two\n"
	for _, tc := range []struct {
		name string
		// setup prepares upstream and returns the PR; main moves on in it.
		setup func(e *prEnv) supervisorforge.PRSummary
		// wantKind is the wake kind and failed audit reason; empty means ok.
		wantKind string
		// check inspects the upstream afterwards (ok runs) or the result.
		check func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult)
	}{
		{
			name: "clean behind PR with active change archives and pushes without merging base",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				pr := e.branch("feat/x", 7, map[string]string{"openspec/changes/my-change/proposal.md": "p\n", "feature.txt": "f\n"})
				pr.Mergeable = "MERGEABLE"
				pr.MergeStateStatus = "BEHIND"
				e.commit("main", "other.txt", "o\n")
				return pr
			},
			check: func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult) {
				tree := e.tree(pr.HeadRef)
				if strings.Contains(tree, "openspec/changes/my-change/") || !strings.Contains(tree, "-my-change/proposal.md") ||
					!strings.Contains(tree, "feature.txt") || strings.Contains(tree, "other.txt") {
					t.Errorf("unexpected tree:\n%s", tree)
				}
				if err := exec.Command("git", "-C", e.upstream, "merge-base", "--is-ancestor", "main", pr.HeadRef).Run(); err == nil {
					t.Errorf("main was unexpectedly merged into clean behind head")
				}
				if d.ArchivedChange != "my-change" || d.MergedBase || !d.Pushed || d.OldHead != pr.HeadSHA || d.NewHead != e.rev(pr.HeadRef) {
					t.Errorf("detail = %+v", d)
				}
			},
		},
		{
			name: "an epic's tracker record picks the change among several",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				e.beads.Records["lot-1"] = beads.Record{ID: "lot-1", Notes: "openspec=my-change"}
				return e.branch("epic/lot-1", 8, map[string]string{"openspec/changes/my-change/proposal.md": "p\n", "openspec/changes/other/proposal.md": "p\n"})
			},
			check: func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult) {
				tree := e.tree(pr.HeadRef)
				if d.ArchivedChange != "my-change" || !strings.Contains(tree, "openspec/changes/other/proposal.md") || strings.Contains(tree, "openspec/changes/my-change/") {
					t.Errorf("detail = %+v, tree:\n%s", d, tree)
				}
			},
		},
		{
			name: "clean behind PR with no active change pushes nothing",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				pr := e.branch("feat/x", 9, map[string]string{"feature.txt": "f\n"})
				pr.Mergeable = "MERGEABLE"
				pr.MergeStateStatus = "BEHIND"
				e.commit("main", "other.txt", "o\n")
				return pr
			},
			check: func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult) {
				if d.ArchivedChange != "" || d.MergedBase || d.Pushed || e.rev(pr.HeadRef) != pr.HeadSHA || strings.Contains(e.tree(pr.HeadRef), "other.txt") {
					t.Errorf("detail = %+v, tree:\n%s", d, e.tree(pr.HeadRef))
				}
			},
		},
		{
			name: "stale DIRTY PR whose merge succeeds cleanly merges base and pushes",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				pr := e.branch("feat/x", 16, map[string]string{"feature.txt": "f\n"})
				pr.Mergeable = "MERGEABLE"
				pr.MergeStateStatus = "dirty"
				e.commit("main", "other.txt", "o\n")
				return pr
			},
			check: func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult) {
				if err := exec.Command("git", "-C", e.upstream, "merge-base", "--is-ancestor", "main", pr.HeadRef).Run(); err != nil {
					t.Errorf("main was not merged into stale DIRTY head: %v", err)
				}
				if d.ArchivedChange != "" || !d.MergedBase || !d.Pushed || d.NewHead != e.rev(pr.HeadRef) || !strings.Contains(e.tree(pr.HeadRef), "other.txt") {
					t.Errorf("detail = %+v", d)
				}
			},
		},
		{
			name: "a head already up to date pushes nothing",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				return e.branch("feat/x", 10, map[string]string{"feature.txt": "f\n"})
			},
			check: func(t *testing.T, e *prEnv, pr supervisorforge.PRSummary, d closeoutResult) {
				if d.ArchivedChange != "" || d.MergedBase || d.Pushed || e.rev(pr.HeadRef) != pr.HeadSHA {
					t.Errorf("detail = %+v", d)
				}
			},
		},
		{
			name: "an unsynced delta spec refuses the archive",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				e.commit("main", "openspec/specs/cap/spec.md", specV1)
				return e.branch("feat/x", 11, map[string]string{"openspec/changes/my-change/proposal.md": "p\n", "openspec/changes/my-change/specs/cap/spec.md": specV2})
			},
			wantKind: supervisorflows.WakeDeltaSpecUnsynced,
		},
		{
			name: "several active changes are ambiguous",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				return e.branch("feat/x", 12, map[string]string{"openspec/changes/a/proposal.md": "p\n", "openspec/changes/b/proposal.md": "p\n"})
			},
			wantKind: "archive-ambiguous",
		},
		{
			name: "a merge conflict aborts without pushing",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				pr := e.branch("feat/x", 13, map[string]string{"feature.txt": "mine\n"})
				pr.Mergeable = "CONFLICTING"
				pr.MergeStateStatus = "DIRTY"
				e.commit("main", "feature.txt", "theirs\n")
				return pr
			},
			wantKind: supervisorflows.WakeMergeConflict,
		},
		{
			name: "a moved head aborts",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				pr := e.branch("feat/x", 14, map[string]string{"feature.txt": "f\n"})
				e.commit("feat/x", "later.txt", "l\n")
				return pr
			},
			wantKind: "head-moved",
		},
		{
			name: "the default branch is refused",
			setup: func(e *prEnv) supervisorforge.PRSummary {
				return supervisorforge.PRSummary{Number: 15, HeadRef: "main", HeadSHA: e.rev("main")}
			},
			wantKind: "closeout-default-branch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPREnv(t, nil)
			pr := tc.setup(e)
			before := e.rev(pr.HeadRef)
			e.run(pr)

			rows, wakes := e.audit.all(), e.wakes.all()
			if len(rows) != 1 {
				t.Fatalf("audit rows = %+v, want one", rows)
			}
			row := rows[0]
			if row.Action != "pr.closeout.run" || row.ActorRole != "system" || row.ActorName != "hubcloseout" ||
				row.Target != "#"+strconv.Itoa(pr.Number) || row.HubRepoID != repoID {
				t.Errorf("audit row = %+v", row)
			}
			if tc.wantKind == "" {
				if row.Outcome != hubstore.AuditOK || len(wakes) != 0 {
					t.Fatalf("outcome = %q, wakes = %+v; want ok and none", row.Outcome, wakes)
				}
				tc.check(t, e, pr, e.detail(row))
				return
			}
			if row.Outcome != hubstore.AuditFailed || row.Reason != tc.wantKind {
				t.Errorf("audit row = %+v, want failed %s", row, tc.wantKind)
			}
			if len(wakes) != 1 || wakes[0].Kind != tc.wantKind || wakes[0].Repo != repoID || wakes[0].Target != strconv.Itoa(pr.Number) {
				t.Fatalf("wakes = %+v, want one %s", wakes, tc.wantKind)
			}
			if after := e.rev(pr.HeadRef); after != before {
				t.Errorf("%s moved %s -> %s on a refusal", pr.HeadRef, before, after)
			}
			if tc.wantKind == supervisorflows.WakeMergeConflict && !slices.Equal(wakes[0].Facts["files"].([]string), []string{"feature.txt"}) {
				t.Errorf("conflict facts = %+v", wakes[0].Facts)
			}
		})
	}
}

// gatedRunner holds the first git command until release is closed, so a run
// stays in flight for as long as a test needs.
type gatedRunner struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	opened  sync.Once
}

// open releases the gate; it may be called more than once.
func (g *gatedRunner) open() { g.opened.Do(func() { close(g.release) }) }

func newGatedRunner() *gatedRunner {
	return &gatedRunner{started: make(chan struct{}), release: make(chan struct{})}
}

func (g *gatedRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	return process.Default.Run(argv, opts)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-side async PR closeout worker over detached mirror worktrees
func TestPRCloseoutDedupsPerRepoAndPR(t *testing.T) {
	gate := newGatedRunner()
	e := newPREnv(t, gate)
	t.Cleanup(gate.open) // an early Fatalf must not leave a run blocked
	e.start()
	pr1 := e.branch("feat/x", 1, map[string]string{"feature.txt": "f\n"})
	pr2 := e.branch("feat/y", 2, map[string]string{"other.txt": "o\n"})
	e.commit("main", "later.txt", "l\n")

	trigger := func(pr supervisorforge.PRSummary) {
		t.Helper()
		if err := e.worker.TriggerCloseout(context.Background(), e.repo, pr); err != nil {
			t.Fatalf("TriggerCloseout #%d: %v", pr.Number, err)
		}
	}
	trigger(pr1)
	<-gate.started
	trigger(pr1) // a duplicate of the run in flight: accepted, not run again
	trigger(pr2) // another PR of the repo is its own run
	gate.open()
	e.worker.Wait()

	count := func(target string) (n int) {
		for _, row := range e.audit.all() {
			if row.Target == target {
				n++
			}
		}
		return n
	}
	if count("#1") != 1 || count("#2") != 1 {
		t.Fatalf("audit rows = %+v, want one per PR", e.audit.all())
	}
	trigger(pr1) // finished, so no longer in flight
	e.worker.Wait()
	if count("#1") != 2 {
		t.Errorf("a finished PR was not run again: %+v", e.audit.all())
	}
}

func TestPRCloseoutShutdownRejectsNewRunsAndDrains(t *testing.T) {
	gate := newGatedRunner()
	e := newPREnv(t, gate)
	t.Cleanup(gate.open) // an early Fatalf must not leave a run blocked
	e.start()
	pr := e.branch("feat/x", 1, map[string]string{"feature.txt": "f\n"})
	e.commit("main", "other.txt", "o\n")
	before := e.rev(pr.HeadRef)

	if err := e.worker.TriggerCloseout(context.Background(), e.repo, pr); err != nil {
		t.Fatal(err)
	}
	<-gate.started
	e.cancel() // shutdown while the run is in flight
	if err := e.worker.TriggerCloseout(context.Background(), e.repo, supervisorforge.PRSummary{Number: 2, HeadRef: "feat/y", HeadSHA: "abc"}); err == nil {
		t.Error("a trigger after shutdown was accepted")
	}
	gate.open()
	e.worker.Wait()

	rows := e.audit.all()
	if len(rows) != 1 || rows[0].Outcome != hubstore.AuditFailed {
		t.Fatalf("audit rows = %+v, want the cancelled run recorded as failed", rows)
	}
	if e.rev(pr.HeadRef) != before {
		t.Error("a cancelled run pushed")
	}
}
