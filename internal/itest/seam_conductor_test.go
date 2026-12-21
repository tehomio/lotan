//go:build integration

package itest_test

// Seam 1 — the standalone conductor: real compiled `lotan` driving a real Git
// checkout with a bare origin, a headless (detached-subprocess) pane backend
// and the typed bd / gh / pi / agy shims. Every journey runs the same way an
// operator's machine does: `lotan drain add`, `lotan tick` / `lotan loop`, and
// the worker-side verbs (`report`, `pr`, `done`, `ask`, `refresh-hold`) a pane
// calls, observed through the tick report, the CLI's JSON documents, git and
// the scheduler journal on disk.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/testutil"
)

// Fixtures under testdata/conductor/.
const (
	condCoreLifecycleFixture = "testdata/conductor/lifecycle.toml"
	condRepoLifecycleFixture = "testdata/conductor/repo-lifecycle.toml"
	condQuestionsGolden      = "testdata/conductor/IT-COND-02.questions.golden.json"
)

// condTickTimeout bounds one polled condition (a tick loop waiting for the
// scheduler to reach a state). It sits inside every scenario's own budget.
const condTickTimeout = 12 * time.Second

// ---- the shim variants the conductor journeys add ---------------------------
//
// The shared gh shim answers reads only, and the shared bd shim has no `dolt`
// verb. Two conductor journeys need one more verb each, so they register
// handlers under their own tool names (the shared shimHandlers are untouched)
// and install them on the scenario PATH as `gh` / `bd`.

const (
	condGhTool  = "gh-cond"
	condBdTool  = "bd-cond"
	condDoltKey = "bd-dolt"
)

func init() {
	shimHandlers[condGhTool] = condGhShim
	shimHandlers[condBdTool] = condBdShim
}

// installShimAs seeds tool's state and puts its trampoline on PATH under name.
func installShimAs(e *Env, name, tool string, state any) {
	e.t.Helper()
	e.InstallShim(tool, state)
	if err := os.Rename(filepath.Join(e.BinDir, tool), filepath.Join(e.BinDir, name)); err != nil {
		e.t.Fatal(err)
	}
}

// condGhShim is the gh shim plus `gh pr create`, which opens a pull request
// in the shared GhState the way GitHub does: OPEN, numbered after the PRs
// already there, its head oid read from the remote-tracking ref.
func condGhShim(s *shimIO) int {
	if len(s.args) < 2 || s.args[0] != "pr" || s.args[1] != "create" {
		return ghShim(s)
	}
	return runLocked(s, func(st *GhState) int {
		st.Calls = append(st.Calls, s.call())
		flags, _ := splitArgv(s.args[2:], "head", "base", "title", "body")
		head, base := flags["head"], flags["base"]
		if head == "" || base == "" {
			return s.unsupported()
		}
		oid := ""
		if out, err := exec.Command("git", "rev-parse", "origin/"+head).Output(); err == nil {
			oid = strings.TrimSpace(string(out))
		}
		number := 100 + len(st.PRs)
		pr := map[string]any{
			"number": number, "url": fmt.Sprintf("https://example.invalid/pull/%d", number), "state": "OPEN",
			"title": flags["title"], "headRefName": head, "baseRefName": base, "headRefOid": oid,
			"isDraft": false, "createdAt": "2026-01-01T00:00:00Z",
		}
		st.PRs = append(st.PRs, pr)
		_, _ = fmt.Fprintln(s.stdout, pr["url"])
		return 0
	})
}

// condDoltState is `bd dolt` in the bd-cond shim: the probe document and the
// commit's exit code, plus every dolt invocation.
type condDoltState struct {
	// Status is the `bd dolt status --json` object; nil makes the probe fail.
	Status map[string]any `json:"status"`
	// CommitExit is the exit code of `bd dolt commit`.
	CommitExit int        `json:"commit_exit"`
	Calls      []ShimCall `json:"calls"`
}

// condBdShim is the bd shim plus the `dolt status --json` probe and
// `dolt commit` the tracker commit drives. Any other dolt verb (remote, push,
// pull) is recorded and refused, so a journey can prove it never ran.
func condBdShim(s *shimIO) int {
	if len(s.args) == 0 || s.args[0] != "dolt" {
		return bdShim(s)
	}
	d := *s
	d.tool = condDoltKey
	return runLocked(&d, func(st *condDoltState) int {
		st.Calls = append(st.Calls, s.call())
		switch {
		case slices.Equal(s.args, []string{"dolt", "status", "--json"}):
			if st.Status == nil {
				return s.fail("dolt status: no database")
			}
			return s.printJSON(st.Status)
		case len(s.args) > 1 && s.args[1] == "commit":
			return st.CommitExit
		}
		return s.unsupported()
	})
}

// ---- the world ---------------------------------------------------------------

// condWorld is one conductor scenario: an Env whose repo carries the core and
// repo lifecycle layers, a home-local config selecting drains mode on the
// headless backend, and the shims.
type condWorld struct {
	*Env
	ctx context.Context
	// StateDir is the conductor's state directory for the repo.
	StateDir string
}

// condOpts shapes a world.
type condOpts struct {
	beads []BdBead
	// worker is the body of the [worker] table; empty runs `pi --mode rpc`.
	worker string
	// extra is appended to the home-local config (further tables).
	extra string
	// repoFiles are extra tracked files (repo-relative path -> body) committed
	// and pushed before the conductor first looks at the repo.
	repoFiles map[string]string
	// pollSeconds, when set, is the conductor's top-level poll_interval_seconds.
	pollSeconds int
	// ghCreate installs the gh shim that also answers `gh pr create`.
	ghCreate bool
}

// condBead is an open priority-1 task, a child of parent when it is set.
func condBead(id, title, issueType, parent string) BdBead {
	p := 1
	return BdBead{Record: beads.Record{ID: id, Title: title, Status: beads.StatusOpen, IssueType: issueType, Priority: &p, Parent: parent}}
}

func readFixture(t testing.TB, rel string) string {
	t.Helper()
	b, err := os.ReadFile(rel)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newCondWorld(t *testing.T, ctx context.Context, o condOpts) *condWorld {
	t.Helper()
	e := NewEnv(t)
	w := &condWorld{Env: e, ctx: ctx}
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: o.beads})
	if o.ghCreate {
		installShimAs(e, "gh", condGhTool, &GhState{})
	} else {
		e.InstallShim("gh", &GhState{})
	}
	e.InstallShim("pi", &PiState{})
	// A real agy on the host's PATH must never answer a scenario.
	e.InstallShim("agy", &AgyState{})

	files := map[string]string{".lotan/adapters/lifecycle.toml": readFixture(t, condCoreLifecycleFixture)}
	for p, body := range o.repoFiles {
		files[p] = body
	}
	for p, body := range files {
		writeFile(t, filepath.Join(e.Repo, p), body, 0o644)
	}
	e.Git("add", "-A")
	e.Git("commit", "--quiet", "-m", "chore: conductor fixtures")
	e.Git("push", "--quiet")

	worker := o.worker
	if worker == "" {
		worker = `command = ["pi", "--mode", "rpc"]`
	}
	cfg := ""
	if o.pollSeconds > 0 {
		cfg = "poll_interval_seconds = " + strconv.Itoa(o.pollSeconds) + "\n\n"
	}
	cfg += "[selection]\nmode = \"drains\"\n\n[multiplexer]\nbackend = \"headless\"\n\n[worker]\n" + worker +
		"\n\n[worktree]\nenabled = true\nbase_ref = \"origin/main\"\n\n" + o.extra
	cfgPath := filepath.Join(e.Home, ".lotan", "conductor.toml")
	writeFile(t, cfgPath, cfg, 0o600)
	e.Setenv("LOTAN_CONFIG", cfgPath)

	var paths struct {
		StateDir string `json:"effective_state_dir"`
	}
	res := e.Lotan(ctx, "--json", "config", "--paths")
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &paths) != nil || paths.StateDir == "" {
		t.Fatalf("lotan --json config --paths: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	w.StateDir = paths.StateDir

	// Headless panes are detached from the scenario's process groups; stop
	// every one still alive when the scenario ends.
	t.Cleanup(func() { w.stopPanes(t) })
	return w
}

// stopPanes SIGKILLs every live headless pane's process group and waits for
// each to be gone, so no pane still writes into the scenario's temp dirs when
// their removal runs.
func (w *condWorld) stopPanes(t testing.TB) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.StateDir, "headless", "panes.json"))
	if err != nil {
		return
	}
	var st struct {
		Panes []struct {
			PID int `json:"pid"`
		} `json:"panes"`
	}
	if json.Unmarshal(b, &st) != nil {
		return
	}
	var killed []int
	for _, p := range st.Panes {
		if p.PID > 1 {
			_ = killGroup(p.PID, syscall.SIGKILL)
			killed = append(killed, p.PID)
		}
	}
	for _, pid := range killed {
		WaitFor(t, condTickTimeout, fmt.Sprintf("pane process group %d to exit", pid), func() bool { return !groupAlive(pid) })
	}
}

// must runs lotan in the repo and fails the test unless it exits want.
func (w *condWorld) must(t testing.TB, want int, args ...string) Result {
	t.Helper()
	res := w.Lotan(w.ctx, args...)
	if res.Code != want {
		t.Fatalf("lotan %s: exit %d, want %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), res.Code, want, res.Stdout, res.Stderr)
	}
	return res
}

// condAction and condTick are the parts of `lotan --json tick` the journeys read.
type condAction struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	RunID  string `json:"run_id"`
}

type condTick struct {
	Actions []condAction `json:"actions"`
	Errors  []string     `json:"errors"`
	Runs    []struct {
		Run   string `json:"run"`
		Pane  string `json:"pane"`
		Stage string `json:"stage"`
		PR    int    `json:"pr"`
	} `json:"runs"`
}

// has reports whether the tick took an action of kind about run (any run when
// run is empty) whose detail contains detail.
func (c condTick) has(kind, run, detail string) bool {
	return slices.ContainsFunc(c.Actions, func(a condAction) bool {
		return a.Kind == kind && (run == "" || a.RunID == run) && strings.Contains(a.Detail, detail)
	})
}

func (c condTick) kinds() string {
	var ks []string
	for _, a := range c.Actions {
		ks = append(ks, a.Kind+"("+a.RunID+": "+a.Detail+")")
	}
	return strings.Join(ks, "; ")
}

// tick runs one `lotan --json tick` that must exit clean with no errors.
func (w *condWorld) tick(t testing.TB) condTick {
	t.Helper()
	res := w.must(t, 0, "--json", "tick")
	var rep condTick
	if err := json.Unmarshal([]byte(res.Stdout), &rep); err != nil {
		t.Fatalf("tick report is not JSON: %v\n%s", err, res.Stdout)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("tick reported errors: %q (actions: %s)", rep.Errors, rep.kinds())
	}
	return rep
}

// tickUntil ticks until done reports true of a tick, failing t naming desc.
func (w *condWorld) tickUntil(t testing.TB, desc string, done func(condTick) bool) condTick {
	t.Helper()
	var last condTick
	WaitFor(t, condTickTimeout, desc, func() bool {
		last = w.tick(t)
		return done(last)
	})
	return last
}

// ---- journal and git observation ---------------------------------------------

// condEvent is one scheduler journal record.
type condEvent struct {
	Seq   int            `json:"seq"`
	Event string         `json:"event"`
	Actor string         `json:"actor"`
	Data  map[string]any `json:"data"`
}

func readJournal(t testing.TB, path string) []condEvent {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []condEvent
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var ev condEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("journal %s: %v: %s", path, err, line)
		}
		out = append(out, ev)
	}
	return out
}

// journal is run's live journal ("_scheduler" for the conductor's own).
func (w *condWorld) journal(t testing.TB, run string) []condEvent {
	t.Helper()
	return readJournal(t, filepath.Join(w.StateDir, "runs", run, "journal.jsonl"))
}

// archivedJournal is the journal of run once the scheduler archived it.
func (w *condWorld) archivedJournal(t testing.TB, run string) []condEvent {
	t.Helper()
	dirs, _ := filepath.Glob(filepath.Join(w.StateDir, "archive", run+"-*", "journal.jsonl"))
	if len(dirs) != 1 {
		t.Fatalf("archived journals of %s: %v, want exactly one", run, dirs)
	}
	return readJournal(t, dirs[0])
}

func condFind(evs []condEvent, name string) (condEvent, bool) {
	for _, ev := range slices.Backward(evs) {
		if ev.Event == name {
			return ev, true
		}
	}
	return condEvent{}, false
}

func condCount(evs []condEvent, name string) int {
	n := 0
	for _, ev := range evs {
		if ev.Event == name {
			n++
		}
	}
	return n
}

func condNames(evs []condEvent) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.Event
	}
	return out
}

// condStr reads a string field of an event's data.
func condStr(ev condEvent, key string) string {
	s, _ := ev.Data[key].(string)
	return s
}

// worktreeOf is the path the conductor recorded for run's worktree.
func (w *condWorld) worktreeOf(t testing.TB, run string) string {
	t.Helper()
	ev, ok := condFind(w.journal(t, run), "run.worktree_ready")
	if !ok {
		t.Fatalf("run %s has no run.worktree_ready; events: %v", run, condNames(w.journal(t, run)))
	}
	return condStr(ev, "path")
}

// linkedWorktrees are the worktrees of the repo other than the primary one,
// path -> branch.
func (w *condWorld) linkedWorktrees(t testing.TB) map[string]string {
	t.Helper()
	out := map[string]string{}
	var path string
	for _, line := range strings.Split(w.Git("worktree", "list", "--porcelain"), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			if realPath(path) != realPath(w.Repo) {
				out[realPath(path)] = strings.TrimPrefix(line, "branch refs/heads/")
			}
		}
	}
	return out
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// remoteRef is the commit refs/heads/<branch> names on origin ("" when absent).
func (w *condWorld) remoteRef(t testing.TB, branch string) string {
	t.Helper()
	res := w.Run(w.ctx, w.Repo, "git", "--git-dir", w.Origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return strings.TrimSpace(res.Stdout)
}

// bead is the bd shim's current record of id.
func (w *condWorld) bead(t testing.TB, id string) BdBead {
	t.Helper()
	var st BdState
	w.ReadShimState("bd", &st)
	b := st.find(id)
	if b == nil {
		t.Fatalf("bd shim has no bead %s", id)
	}
	return *b
}

// claimCalls counts `bd update <id> --claim` invocations on the bd shim.
func (w *condWorld) claimCalls(id string) int {
	var st BdState
	w.ReadShimState("bd", &st)
	n := 0
	for _, c := range st.Calls {
		if len(c.Args) > 1 && c.Args[0] == "update" && slices.Contains(c.Args, id) && slices.Contains(c.Args, "--claim") {
			n++
		}
	}
	return n
}

// asWorker runs lotan the way a pane does: with the pane's run in its
// environment, from the pane's worktree.
func (w *condWorld) asWorker(run, dir string, args ...string) Result {
	return w.Run(w.ctx, dir, "env", append([]string{"LOTAN_RUN=" + run, bins.Lotan}, args...)...)
}

// ---- IT-COND-01 --------------------------------------------------------------

func TestITCond01DrainToCloseout(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-COND-01",
		Boundary: "conductor",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/spec.md#A drain closes the epics it finishes",
			"openspec/specs/lotan/admission/spec.md#Epic closeout gates closure on integration PR merge and release confirmation",
			"openspec/specs/lotan/worker/spec.md#Epic-drain children branch from and target `epic/<id>`",
			"openspec/specs/lotan/cli/spec.md#Tick report lists epic closes",
		},
	})
	w := newCondWorld(t, ctx, condOpts{
		beads:     []BdBead{condBead("epic-1", "Ship the feature", "epic", ""), condBead("task-1", "Implement the feature", "task", "epic-1")},
		repoFiles: map[string]string{".agents/lifecycle.toml": readFixture(t, condRepoLifecycleFixture)},
		ghCreate:  true,
	})

	// 1. Enrol the epic; one tick claims its child, creates the integration
	// branch and a real worktree off it, and spawns the worker wrapper.
	w.must(t, 0, "drain", "add", "epic-1")
	first := w.tick(t)
	if !first.has("spawned", "task-1", "branch sched/1") {
		t.Fatalf("first tick did not spawn task-1: %s", first.kinds())
	}
	epicTip := w.remoteRef(t, "epic/epic-1")
	if epicTip == "" || epicTip != w.remoteRef(t, "main") {
		t.Fatalf("origin epic/epic-1 = %q, want a branch created from origin/main (%s)", epicTip, w.remoteRef(t, "main"))
	}
	wt := w.worktreeOf(t, "task-1")
	if got := w.linkedWorktrees(t); got[realPath(wt)] != "sched/1" {
		t.Fatalf("git worktrees = %v, want %s on sched/1", got, wt)
	}
	if head := w.run(wt, "git", "rev-parse", "HEAD"); head != epicTip {
		t.Fatalf("worktree HEAD %s, want origin/epic/epic-1 %s", head, epicTip)
	}
	if b := w.bead(t, "task-1"); b.Status != beads.StatusInProgress || b.Assignee != "itest" {
		t.Fatalf("task-1 in bd: status %q assignee %q, want in_progress claimed by itest", b.Status, b.Assignee)
	}
	claimed, _ := condFind(w.journal(t, "task-1"), "run.claimed")
	if condStr(claimed, "drain_epic") != "epic-1" || condStr(claimed, "bead") != "task-1" {
		t.Fatalf("run.claimed = %v, want bead task-1 under drain epic-1", claimed.Data)
	}
	ready, _ := condFind(w.journal(t, "task-1"), "run.worktree_ready")
	if condStr(ready, "target_branch") != "epic/epic-1" || condStr(ready, "base_ref") != "origin/epic/epic-1" {
		t.Fatalf("run.worktree_ready = %v, want an epic/epic-1 target", ready.Data)
	}
	// The worker wrapper started the (pi shim) agent in its pane.
	WaitFor(t, condTickTimeout, "the worker wrapper to journal worker.started and run the agent", func() bool {
		var pi PiState
		w.ReadShimState("pi", &pi)
		return condCount(w.journal(t, "task-1"), "worker.started") == 1 && len(pi.Calls) > 0
	})

	// 2. The agent works: a commit on its branch, a pull request into the epic
	// branch, then its position and PR reports.
	writeFile(t, filepath.Join(wt, "feature.txt"), "feature\n", 0o644)
	w.run(wt, "git", "add", "feature.txt")
	w.run(wt, "git", "commit", "--quiet", "-m", "feat: add the feature")
	w.run(wt, "git", "push", "--quiet", "origin", "sched/1")
	childTip := w.run(wt, "git", "rev-parse", "HEAD")
	childPR := map[string]any{
		"number": 7, "url": "https://example.invalid/pull/7", "state": "OPEN", "title": "feat: add the feature",
		"headRefName": "sched/1", "baseRefName": "epic/epic-1", "headRefOid": childTip, "isDraft": false,
		"createdAt": "2026-01-01T00:00:00Z",
	}
	UpdateShimState(w.Env, condGhTool, func(st *GhState) { st.PRs = append(st.PRs, childPR) })
	for _, args := range [][]string{
		{"report", "--run", "task-1", "--phase", "build.implement"},
		{"pr", "--run", "task-1", "--number", "7"},
	} {
		w.must(t, 0, args...)
	}

	// 3. GitHub merges the child PR into the epic branch; the agent reports
	// done and closes its bead. The next tick reaps the run, removes and
	// archives its worktree, and — the epic now finished with commits on its
	// integration branch — opens the one integration PR into main and holds.
	w.run(wt, "git", "push", "--quiet", "origin", "sched/1:epic/epic-1")
	UpdateShimState(w.Env, condGhTool, func(st *GhState) {
		st.PRs[0]["state"], st.PRs[0]["mergeCommit"] = "MERGED", map[string]any{"oid": childTip}
	})
	w.must(t, 0, "done", "--run", "task-1", "--number", "7")
	if res := w.Run(ctx, w.Repo, "bd", "close", "task-1"); res.Code != 0 {
		t.Fatalf("bd close task-1: %s", res.Stderr)
	}
	reaped := w.tick(t)
	for _, kind := range []string{"bead-closed", "worktree-removed", "archived"} {
		if !reaped.has(kind, "task-1", "") {
			t.Errorf("reaping tick lacks %s for task-1: %s", kind, reaped.kinds())
		}
	}
	if !reaped.has("epic-integration", "epic-1", "opened") {
		t.Fatalf("reaping tick did not open the integration PR: %s", reaped.kinds())
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) || len(w.linkedWorktrees(t)) != 0 {
		t.Fatalf("worktree %s (stat err %v, linked %v), want it swept", wt, err, w.linkedWorktrees(t))
	}
	events := w.archivedJournal(t, "task-1")
	if pr, ok := condFind(events, "worker.pr"); !ok || pr.Data["number"] != float64(7) || condCount(events, "run.reaped") != 1 {
		t.Fatalf("archived journal of task-1: %v, want its PR #7 report and one run.reaped", condNames(events))
	}
	var gh GhState
	w.ReadShimState(condGhTool, &gh)
	var integration map[string]any
	for _, pr := range gh.PRs {
		if pr["headRefName"] == "epic/epic-1" {
			integration = pr
		}
	}
	if integration == nil || integration["baseRefName"] != "main" || integration["state"] != "OPEN" {
		t.Fatalf("gh PRs = %v, want one open epic/epic-1 -> main integration PR", gh.PRs)
	}
	if b := w.bead(t, "epic-1"); b.Status != beads.StatusOpen {
		t.Fatalf("epic-1 is %q while its integration PR is unmerged, want open", b.Status)
	}

	// 4. The integration PR merges into main; the release workflow named by
	// the repo's lifecycle has not run, so the epic stays open awaiting it.
	w.run(w.Repo, "git", "--git-dir", w.Origin, "update-ref", "refs/heads/main", condEpicTip(t, w))
	mergeSHA := w.remoteRef(t, "main")
	UpdateShimState(w.Env, condGhTool, func(st *GhState) {
		for _, pr := range st.PRs {
			if pr["headRefName"] == "epic/epic-1" {
				pr["state"], pr["headRefOid"], pr["mergeCommit"] = "MERGED", mergeSHA, map[string]any{"oid": mergeSHA}
			}
		}
	})
	waiting := w.tick(t)
	if !waiting.has("epic-closeout", "epic-1", "release") {
		t.Fatalf("tick after the integration merge: %s, want the epic held awaiting its release workflow", waiting.kinds())
	}
	if b := w.bead(t, "epic-1"); b.Status != beads.StatusOpen {
		t.Fatalf("epic-1 closed before its release was confirmed")
	}

	// 5. The release workflow succeeds on the merge commit: the epic closes and
	// the drain ends.
	UpdateShimState(w.Env, condGhTool, func(st *GhState) {
		st.Runs = append([]GhRun{{
			DatabaseID: 1, WorkflowDatabaseID: 1, WorkflowName: "release", HeadSha: mergeSHA, HeadBranch: "main",
			Event: "push", Status: "completed", Conclusion: "success", URL: "https://example.invalid/runs/1",
			CreatedAt: "2026-01-01T00:00:00Z",
		}}, st.Runs...)
	})
	closed := w.tick(t)
	if !closed.has("epic-closed", "epic-1", "") || !closed.has("focus-cleared", "epic-1", "") {
		t.Fatalf("release-confirmed tick: %s, want epic-closed and focus-cleared", closed.kinds())
	}
	if b := w.bead(t, "epic-1"); b.Status != beads.StatusClosed {
		t.Fatalf("epic-1 is %q after its release, want closed", b.Status)
	}
	if out := w.must(t, 0, "drain", "list").Stdout; !strings.Contains(out, "no drain is active") {
		t.Fatalf("drain list after the epic closed: %q, want no active drain", out)
	}
	if ev, ok := condFind(w.journal(t, "_scheduler"), "epic.closed"); !ok || condStr(ev, "epic") != "epic-1" {
		t.Fatalf("scheduler journal lacks epic.closed for epic-1: %v", condNames(w.journal(t, "_scheduler")))
	}
	if got := w.remoteRef(t, "main"); got != mergeSHA {
		t.Fatalf("origin/main = %s, want the merged integration tip %s", got, mergeSHA)
	}
}

// condEpicTip is the tip of origin's epic/epic-1: what GitHub's merge of the
// integration PR puts on main.
func condEpicTip(t testing.TB, w *condWorld) string {
	t.Helper()
	tip := w.remoteRef(t, "epic/epic-1")
	if tip == "" {
		t.Fatal("origin has no epic/epic-1 to merge")
	}
	return tip
}

// ---- IT-COND-02 --------------------------------------------------------------

// condQuestion is one entry of `lotan --json questions`.
type condQuestion struct {
	Run        string   `json:"run"`
	QuestionID string   `json:"question_id"`
	Question   string   `json:"question"`
	AskedBy    string   `json:"asked_by"`
	Options    []string `json:"options"`
	AskedAt    string   `json:"asked_at"`
}

func TestITCond02AskAnswerQuestionsScrubbing(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-COND-02",
		Boundary: "conductor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Worker CLI confinement resilience",
			"openspec/specs/lotan/worker/spec.md#Worker environment variable contract (`LOTAN_*`) and scrubbing baseline",
		},
	})
	// The pane's agent IS `lotan ask`: it records a question carrying an ANSI
	// colour and a bell, then blocks until an operator answers.
	const asked = "Deploy to prod?\u001b[31m now\u001b[0m\u0007 (itest)"
	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{condBead("solo-1", "Ask a question", "task", "")},
		worker: "harness = \"generic\"\ncommand = [" + strconv.Quote(bins.Lotan) + `, "ask", "--question", ` +
			"\"Deploy to prod?\\u001b[31m now\\u001b[0m\\u0007 (itest)\", \"--option\", \"yes\", \"--option\", \"no\"]",
	})

	w.must(t, 0, "drain", "add", "solo-1")
	if tick := w.tick(t); !tick.has("spawned", "solo-1", "") {
		t.Fatalf("tick did not spawn solo-1: %s", tick.kinds())
	}
	var pending []condQuestion
	WaitFor(t, condTickTimeout, "the worker's question to be recorded", func() bool {
		pending = nil
		res := w.must(t, 0, "--json", "questions")
		if err := json.Unmarshal([]byte(res.Stdout), &pending); err != nil {
			t.Fatalf("lotan --json questions is not JSON: %v\n%s", err, res.Stdout)
		}
		return len(pending) > 0
	})
	if len(pending) != 1 {
		t.Fatalf("pending questions = %+v, want exactly one", pending)
	}
	q := pending[0]
	if q.Run != "solo-1" || q.AskedBy != "worker" || q.Question != asked || !slices.Equal(q.Options, []string{"yes", "no"}) {
		t.Fatalf("question = %+v, want solo-1's worker question with options yes/no", q)
	}

	// The wire document, with the run's volatile id and timestamp normalised.
	q.QuestionID, q.AskedAt = "QUESTION-ID", "ASKED-AT"
	wire, err := json.MarshalIndent([]condQuestion{q}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, condQuestionsGolden, append(wire, '\n'))

	// The text report never writes a control byte to the operator's terminal.
	text := w.must(t, 0, "questions").Stdout
	if !strings.Contains(text, "[solo-1]") || !strings.Contains(text, "Deploy to prod?") {
		t.Fatalf("lotan questions = %q, want the question under its run", text)
	}
	for _, b := range []byte(text) {
		if b < 0x20 && b != '\n' || b == 0x7f {
			t.Fatalf("lotan questions wrote control byte %#x: %q", b, text)
		}
	}

	// The agent is blocked: nothing reached its pane yet. Answering unblocks
	// it, and the answer arrives verbatim.
	const answer = "yes: ship it (verbatim)"
	if log := condPaneLogs(t, w); strings.Contains(log, answer) {
		t.Fatalf("the agent saw %q before any answer", answer)
	}
	w.must(t, 0, "answer", "--run", "solo-1", "--answer", answer)
	WaitFor(t, condTickTimeout, "the blocked agent to receive the answer", func() bool {
		return strings.Contains(condPaneLogs(t, w), answer+"\n")
	})
	res := w.must(t, 0, "--json", "questions")
	if strings.TrimSpace(res.Stdout) != "[]" {
		t.Fatalf("questions after the answer = %s, want none pending", res.Stdout)
	}
	if ev, ok := condFind(w.journal(t, "solo-1"), "input.answered"); !ok || condStr(ev, "answer") != answer || ev.Actor != "human" {
		t.Fatalf("journal lacks the human's verbatim input.answered: %v", condNames(w.journal(t, "solo-1")))
	}
}

// condPaneLogs is every headless pane log, concatenated.
func condPaneLogs(t testing.TB, w *condWorld) string {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(w.StateDir, "headless", "logs", "*.log"))
	var sb strings.Builder
	for _, p := range logs {
		b, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		sb.Write(b)
	}
	return sb.String()
}

// ---- IT-COND-03 --------------------------------------------------------------

func TestITCond03TickIdempotencyCrashReplay(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-COND-03",
		Boundary:  "conductor",
		Invariant: "resilience:journal-replay-adopts-live-run",
	})
	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{condBead("solo-1", "Survive a conductor crash", "task", "")},
		// The restarted loop's first tick is the only one that may run
		// before the explicit ticks below; a long poll keeps it from ticking
		// again concurrently.
		pollSeconds: 3600,
	})
	w.must(t, 0, "drain", "add", "solo-1")

	// A real conductor loop claims the bead and spawns its pane, then dies
	// without any chance to clean up.
	loop := w.Start("lotan loop", w.Repo, bins.Lotan, "loop")
	WaitFor(t, condTickTimeout, "the loop to spawn the worker", func() bool {
		if loop.Exited() {
			t.Fatalf("lotan loop exited early:\n%s", loop.Output())
		}
		evs := w.journal(t, "solo-1")
		// worker.limits is appended asynchronously by the detached worker
		// after worker.started; settle it before snapshotting the journal.
		return condCount(evs, "run.spawned") == 1 && condCount(evs, "worker.started") == 1 && condCount(evs, "worker.limits") == 1
	})
	if err := killGroup(loop.Pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	WaitFor(t, condTickTimeout, "the killed loop to exit", loop.Exited)

	before := w.journal(t, "solo-1")
	wt := w.worktreeOf(t, "solo-1")
	started, _ := condFind(before, "worker.started")
	pid := int(started.Data["pid"].(float64))
	spawned, _ := condFind(before, "run.spawned")
	paneID := condStr(spawned, "pane_id")
	if paneID == "" {
		t.Fatalf("run.spawned carries no pane_id: %+v", spawned)
	}
	if !groupAlive(pid) {
		t.Fatalf("the pane (pid %d) died with the conductor; want it detached", pid)
	}

	// The operator restarts the conductor (a one-shot tick refuses while the
	// dead loop's fleet registration stands). Its first tick reconciles by
	// replaying the journal against the unchanged world: it adopts the live
	// pane and re-does nothing.
	loop2 := w.Start("lotan loop (restarted)", w.Repo, bins.Lotan, "loop")
	WaitFor(t, condTickTimeout, "the restarted loop to reconcile its first tick", func() bool {
		if loop2.Exited() {
			t.Fatalf("restarted lotan loop exited early:\n%s", loop2.Output())
		}
		return strings.Contains(loop2.Output(), "pane="+paneID)
	})
	for _, banned := range []string{"spawned ", "revived ", "lost ", "worktree-created "} {
		if strings.Contains(loop2.Output(), banned) {
			t.Fatalf("restarted conductor's first tick took a %q action:\n%s", banned, loop2.Output())
		}
	}
	after := w.journal(t, "solo-1")
	// Further ticks against the same world are no-ops.
	for i := 1; i <= 2; i++ {
		tick := w.tick(t)
		for _, kind := range []string{"spawned", "revived", "lost", "worktree-created"} {
			if tick.has(kind, "", "") {
				t.Fatalf("tick %d against the unchanged world took a %s action: %s", i, kind, tick.kinds())
			}
		}
		if len(tick.Runs) != 1 || tick.Runs[0].Run != "solo-1" || tick.Runs[0].Pane != paneID {
			t.Fatalf("tick %d runs = %+v, want solo-1 still on pane %s", i, tick.Runs, paneID)
		}
	}
	final := w.journal(t, "solo-1")
	if len(final) != len(after) {
		t.Fatalf("ticks against an unchanged world appended %d event(s): %v", len(final)-len(after), condNames(final[len(after):]))
	}
	for _, name := range []string{"run.claimed", "run.worktree_ready", "run.spawned", "worker.started"} {
		if n := condCount(final, name); n != 1 {
			t.Errorf("%s recorded %d times after crash replay, want once: %v", name, n, condNames(final))
		}
	}
	for _, name := range []string{"run.revived", "run.lost", "run.released"} {
		if n := condCount(final, name); n != 0 {
			t.Errorf("%s recorded after crash replay: %v", name, condNames(final))
		}
	}
	if n := w.claimCalls("solo-1"); n != 1 {
		t.Errorf("bd was asked to claim solo-1 %d times, want once", n)
	}
	if got := w.linkedWorktrees(t); len(got) != 1 || got[realPath(wt)] != "sched/1" {
		t.Errorf("worktrees = %v, want only %s preserved", got, wt)
	}
	if st, _ := condFind(final, "worker.started"); int(st.Data["pid"].(float64)) != pid || !groupAlive(pid) {
		t.Errorf("the original pane (pid %d) was not kept", pid)
	}
}

// ---- IT-COND-04 --------------------------------------------------------------

func TestITCond04RefreshHoldBlocksAndResumesSync(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-COND-04",
		Boundary:  "conductor",
		SpecRefs:  []string{"openspec/specs/lotan/worker/spec.md#Epic-drain children branch from and target `epic/<id>`"},
		Invariant: "concurrency:refresh-hold-defers-worktree-sync",
	})
	w := newCondWorld(t, ctx, condOpts{
		beads:     []BdBead{condBead("epic-1", "Held epic", "epic", ""), condBead("task-1", "Held child", "task", "epic-1")},
		repoFiles: map[string]string{"watched": "one\n", "unwatched": "one\n"},
		extra:     "[refresh]\nenabled = true\ninterval_seconds = 1\npaths = [\"watched\"]\ninclude_repo_root = false\n",
	})
	w.must(t, 0, "drain", "add", "epic-1")
	if tick := w.tick(t); !tick.has("spawned", "task-1", "") {
		t.Fatalf("tick did not spawn task-1: %s", tick.kinds())
	}
	wt := w.worktreeOf(t, "task-1")
	before := w.run(wt, "git", "rev-parse", "HEAD")

	// Upstream moves: the epic branch the child works against changes the
	// watched path, and main moves too (on a path the child must never take).
	up := filepath.Join(w.Root, "upstream")
	w.run(w.Root, "git", "clone", "--quiet", w.Origin, up)
	w.run(up, "git", "switch", "--quiet", "epic/epic-1")
	writeFile(t, filepath.Join(up, "watched"), "two\n", 0o644)
	w.run(up, "git", "commit", "--quiet", "-am", "feat: change the watched path")
	w.run(up, "git", "push", "--quiet", "origin", "epic/epic-1")
	epicTip := w.run(up, "git", "rev-parse", "HEAD")
	w.run(up, "git", "switch", "--quiet", "main")
	writeFile(t, filepath.Join(up, "unwatched"), "main moved\n", 0o644)
	w.run(up, "git", "commit", "--quiet", "-am", "chore: move main")
	w.run(up, "git", "push", "--quiet", "origin", "main")

	// The worker (this pane's run) takes the hold. The conductor sees the
	// checkout behind but leaves it exactly where it is.
	if res := w.asWorker("task-1", wt, "refresh-hold"); res.Code != 0 {
		t.Fatalf("lotan refresh-hold: exit %d\n%s", res.Code, res.Stderr)
	}
	held := w.tickUntil(t, "the conductor to skip the held checkout", func(c condTick) bool {
		return c.has("refresh-skipped", "task-1", "refresh hold")
	})
	if got := w.run(wt, "git", "rev-parse", "HEAD"); got != before {
		t.Fatalf("held worktree HEAD moved %s -> %s", before, got)
	}
	if held.has("synced", "task-1", "") || held.has("rebased", "task-1", "") {
		t.Fatalf("a held checkout was synced: %s", held.kinds())
	}
	var status struct {
		Runs []struct {
			Run         string `json:"run"`
			RefreshHeld bool   `json:"refresh_held"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(w.must(t, 0, "--json", "status").Stdout), &status); err != nil || len(status.Runs) != 1 || !status.Runs[0].RefreshHeld {
		t.Fatalf("status runs = %+v (err %v), want task-1 refresh_held", status.Runs, err)
	}

	// Clearing the hold lets the next due refresh apply a targeted skill-sync
	// commit for the watched path from the epic branch — and only that.
	if res := w.Lotan(ctx, "refresh-hold", "--clear", "--run", "task-1", "--reason", "reviewed"); res.Code != 0 {
		t.Fatalf("lotan refresh-hold --clear: exit %d\n%s", res.Code, res.Stderr)
	}
	w.tickUntil(t, "the released checkout to be synced", func(c condTick) bool {
		return c.has("synced", "task-1", "")
	})
	got := w.run(wt, "git", "rev-parse", "HEAD")
	if got == before || got == epicTip {
		t.Fatalf("released worktree HEAD = %s, want an append-only targeted sync commit over %s (not rebase onto %s)", got, before, epicTip)
	}
	if parent := w.run(wt, "git", "rev-parse", "HEAD^"); parent != before {
		t.Fatalf("released worktree HEAD^ = %s, want prior HEAD %s", parent, before)
	}
	if msg := w.run(wt, "git", "log", "-1", "--format=%B"); !strings.Contains(msg, "Lotan-Sync: targeted-refresh") {
		t.Fatalf("sync commit missing Lotan-Sync trailer:\n%s", msg)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "watched")); err != nil || string(b) != "two\n" {
		t.Fatalf("watched in the worktree = %q (err %v), want the epic branch's content", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "unwatched")); err != nil || string(b) != "one\n" {
		t.Fatalf("unwatched in the worktree = %q (err %v): the refresh must not pull in origin/main", b, err)
	}
	if err := json.Unmarshal([]byte(w.must(t, 0, "--json", "status").Stdout), &status); err != nil || status.Runs[0].RefreshHeld {
		t.Fatalf("status after clearing = %+v (err %v), want no hold", status.Runs, err)
	}
}

// ---- IT-COND-05 --------------------------------------------------------------

// resourceAttrs parses an OTEL_RESOURCE_ATTRIBUTES value into key -> values.
func resourceAttrs(v string) map[string][]string {
	out := map[string][]string{}
	for _, kv := range strings.Split(strings.TrimSpace(v), ",") {
		if k, val, ok := strings.Cut(kv, "="); ok {
			out[k] = append(out[k], val)
		}
	}
	return out
}

func TestITCond05WorkerDrainEpicAttribute(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:             "IT-COND-05",
		Boundary:       "conductor",
		SpecRefs:       []string{"openspec/specs/lotan/observability/spec.md#Drain epic attribute on runs"},
		RegressionBead: "lotan-pdds",
	})
	// The agent records the resource attributes it was launched with, one
	// line per launch, in a file named after its run.
	out := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `printf '%s\n' "$OTEL_RESOURCE_ATTRIBUTES" >> ` + shellQuote(out+"/") + `"$LOTAN_RUN".attrs; exec sleep 600`
	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{
			condBead("epic-1", "An epic drain", "epic", ""), condBead("task-1", "Epic child", "task", "epic-1"),
			condBead("solo-1", "A one-bead drain", "task", ""),
		},
		worker: "harness = \"generic\"\ncommand = [\"/bin/sh\", \"-c\", " + strconv.Quote(script) + "]",
	})
	// An inherited value naming some other drain, as a conductor started from
	// inside another run's pane would carry.
	w.Setenv("OTEL_RESOURCE_ATTRIBUTES", "lotan.drain.epic=stale-epic,team=itest")

	launches := func(run string) []string {
		b, _ := os.ReadFile(filepath.Join(out, run+".attrs"))
		return strings.Fields(string(b))
	}
	// expectStamped checks one launch's attributes: the exact drain entry,
	// once, no stale value, the inherited non-drain attribute untouched.
	expectStamped := func(label, line, drain string) {
		t.Helper()
		attrs := resourceAttrs(line)
		if got := attrs["lotan.drain.epic"]; !slices.Equal(got, []string{drain}) {
			t.Errorf("%s: lotan.drain.epic = %q in %q, want exactly %q", label, got, line, drain)
		}
		if strings.Contains(line, "stale-epic") || !slices.Equal(attrs["team"], []string{"itest"}) {
			t.Errorf("%s: %q lost the inherited team attribute or kept the stale drain", label, line)
		}
	}

	// An epic drain and a one-bead drain, each stamped with its own entry.
	w.must(t, 0, "drain", "add", "epic-1")
	w.must(t, 0, "drain", "add", "solo-1")
	w.tickUntil(t, "both drains' workers to start", func(condTick) bool {
		return len(launches("task-1")) == 1 && len(launches("solo-1")) == 1
	})
	expectStamped("epic drain child", launches("task-1")[0], "epic-1")
	expectStamped("one-bead drain", launches("solo-1")[0], "solo-1")
	if attrs := resourceAttrs(launches("task-1")[0]); !slices.Equal(attrs["lotan.epic.id"], []string{"epic-1"}) {
		t.Errorf("epic child attrs %v, want lotan.epic.id=epic-1 alongside the drain epic", attrs)
	}

	// A revived session never inherits the stale drain from the conductor's
	// environment either, and keeps the run's own identity. (run.revived does
	// not journal a drain_epic today, so a revived launch carries no drain
	// attribute at all; only the absence of the stale value is pinned here.)
	started, _ := condFind(w.journal(t, "task-1"), "worker.started")
	pid := int(started.Data["pid"].(float64))
	if err := killGroup(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	WaitFor(t, condTickTimeout, "the killed pane's process group to exit", func() bool { return !groupAlive(pid) })
	w.tickUntil(t, "the lost pane to be revived", func(condTick) bool { return len(launches("task-1")) == 2 })
	if condCount(w.journal(t, "task-1"), "run.revived") != 1 {
		t.Fatalf("task-1 journal %v, want one run.revived", condNames(w.journal(t, "task-1")))
	}
	revived := resourceAttrs(launches("task-1")[1])
	if strings.Contains(launches("task-1")[1], "stale-epic") || !slices.Equal(revived["lotan.run.id"], []string{"task-1"}) ||
		!slices.Equal(revived["lotan.epic.id"], []string{"epic-1"}) || !slices.Equal(revived["team"], []string{"itest"}) {
		t.Errorf("revived launch attrs %q: want the run's identity, no stale drain", launches("task-1")[1])
	}

	// A hand-run worker with no run record has no drain entry: the inherited
	// stale value is stripped, everything else kept.
	res := w.Run(ctx, w.Repo, bins.Lotan, "worker", "--run", "orphan-1", "--", "/bin/sh", "-c", `printf '%s' "$OTEL_RESOURCE_ATTRIBUTES"`)
	if res.Code != 0 {
		t.Fatalf("lotan worker --run orphan-1: exit %d\n%s", res.Code, res.Stderr)
	}
	attrs := resourceAttrs(res.Stdout)
	if _, ok := attrs["lotan.drain.epic"]; ok || strings.Contains(res.Stdout, "stale-epic") {
		t.Errorf("hand-run worker attrs %q: want the stale lotan.drain.epic stripped", res.Stdout)
	}
	if !slices.Equal(attrs["team"], []string{"itest"}) || !slices.Equal(attrs["lotan.run.id"], []string{"orphan-1"}) {
		t.Errorf("hand-run worker attrs %q: want team=itest and its own run id kept", res.Stdout)
	}
}

// ---- IT-COND-06 --------------------------------------------------------------

// condTrackerResult is `lotan tracker commit`'s JSON document.
type condTrackerResult struct {
	Point     string   `json:"point"`
	Mode      string   `json:"mode"`
	Durable   bool     `json:"durable"`
	Committed bool     `json:"committed"`
	Pushed    bool     `json:"pushed"`
	Reason    string   `json:"reason"`
	Attempts  []string `json:"attempts"`
}

func TestITCond06TrackerIdentityDurabilityGate(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-COND-06",
		Boundary: "conductor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#A repository with no tracker identity is refused",
			"openspec/specs/lotan/cli/spec.md#A failed or contradicting tracker probe halts a claim",
			"openspec/specs/lotan/cli/spec.md#The tracker commit follows the committed tracker identity",
			"openspec/specs/lotan/configuration/spec.md#The tracker identity is committed or home-local",
		},
		RegressionBead: "lotan-dfz",
	})
	e := NewEnv(t)
	installShimAs(e, "bd", condBdTool, &BdState{Actor: "itest"})
	const committedPolicy = ".agents/lotan.toml"
	commitPolicy := func(body string) {
		t.Helper()
		writeFile(t, filepath.Join(e.Repo, committedPolicy), body, 0o644)
		e.Git("add", "-A")
		e.Git("commit", "--quiet", "--allow-empty", "-m", "chore: tracker policy")
	}
	var paths struct {
		LocalConfig string `json:"local_config"`
	}
	if res := e.Lotan(ctx, "--json", "config", "--paths"); res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &paths) != nil {
		t.Fatalf("lotan --json config --paths: exit %d\n%s", res.Code, res.Stderr)
	}
	dolt := func(status map[string]any, commitExit int) {
		UpdateShimState(e, condDoltKey, func(st *condDoltState) { *st = condDoltState{Status: status, CommitExit: commitExit} })
	}
	doltCalls := func() [][]string {
		var st condDoltState
		e.ReadShimState(condDoltKey, &st)
		out := make([][]string, len(st.Calls))
		for i, c := range st.Calls {
			out[i] = c.Args
		}
		return out
	}
	// claim runs the claim-point commit a worker makes and returns its
	// document and exit code.
	claim := func() (condTrackerResult, int) {
		t.Helper()
		res := e.Lotan(ctx, "tracker", "commit", "--point", "claim", "--message", "claim task-1", "--bead", "task-1")
		var doc condTrackerResult
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("tracker commit printed %q (stderr %q): %v", res.Stdout, res.Stderr, err)
		}
		return doc, res.Code
	}
	halted := func(label string, doc condTrackerResult, code int, reason string, calls [][]string) {
		t.Helper()
		if doc.Durable || doc.Committed || doc.Pushed || doc.Reason != reason || code != 2 {
			t.Errorf("%s: durable=%v committed=%v pushed=%v reason=%q exit=%d, want a halted claim (%s, exit 2)",
				label, doc.Durable, doc.Committed, doc.Pushed, doc.Reason, code, reason)
		}
		if !slices.EqualFunc(doltCalls(), calls, slices.Equal) {
			t.Errorf("%s: bd dolt calls %v, want %v", label, doltCalls(), calls)
		}
	}
	probe := []string{"dolt", "status", "--json"}

	// Missing: no committed identity, no home-local one.
	commitPolicy("[tracker]\ncommit_interval_seconds = 300\n")
	dolt(map[string]any{"mode": "embedded", "running": true}, 0)
	doc, code := claim()
	halted("missing identity", doc, code, "identity-missing", nil)
	if !strings.Contains(strings.Join(doc.Attempts, "\n"), committedPolicy) {
		t.Errorf("identity-missing attempts %q, want them to name %s", doc.Attempts, committedPolicy)
	}

	// Invalid: a server key without a shape halts before any bd command.
	commitPolicy("[tracker]\nserver_host = \"localhost\"\n")
	doc, code = claim()
	halted("invalid identity", doc, code, "identity-invalid", nil)

	// Shape mismatch: the server shape on an embedded bd.
	commitPolicy("[tracker]\nshape = \"server\"\nserver_host = \"localhost\"\nserver_port = 3307\nserver_database = \"beads\"\n")
	doc, code = claim()
	halted("server shape on embedded bd", doc, code, "shape-mismatch", [][]string{probe})
	if doc.Mode != "embedded" {
		t.Errorf("shape-mismatch mode = %q, want the probe's embedded", doc.Mode)
	}

	// A probe that fails is a halted claim too.
	dolt(nil, 0)
	doc, code = claim()
	halted("failed probe", doc, code, "mode-probe-failed", [][]string{probe})

	// The local shape is durable once written locally: a failing best-effort
	// commit still holds the claim durable, and nothing ever touches a remote.
	commitPolicy("[tracker]\nshape = \"local\"\n")
	dolt(map[string]any{"mode": "embedded", "running": true}, 1)
	doc, code = claim()
	if !doc.Durable || doc.Committed || doc.Pushed || code != 0 || doc.Mode != "embedded" {
		t.Errorf("local shape: %+v exit %d, want durable, uncommitted, unpushed, exit 0", doc, code)
	}
	for _, c := range doltCalls() {
		if len(c) > 1 && slices.Contains([]string{"remote", "push", "pull"}, c[1]) {
			t.Errorf("local shape ran bd %v; it must never touch a remote", c)
		}
	}
	if calls := doltCalls(); len(calls) != 2 || !slices.Equal(calls[0], probe) || calls[1][1] != "commit" {
		t.Errorf("local shape bd dolt calls = %v, want the probe then one commit", calls)
	}

	// A home-local identity serves a repository that commits none.
	commitPolicy("[tracker]\ncommit_interval_seconds = 300\n")
	writeFile(t, paths.LocalConfig, "[tracker]\nshape = \"local\"\n", 0o600)
	dolt(map[string]any{"mode": "embedded", "running": true}, 0)
	doc, code = claim()
	if !doc.Durable || !doc.Committed || doc.Pushed || code != 0 {
		t.Errorf("home-local identity: %+v exit %d, want a durable committed claim", doc, code)
	}

	// A committed identity wins: a contradicting home-local one halts.
	commitPolicy("[tracker]\nshape = \"server\"\nserver_host = \"localhost\"\nserver_port = 3307\nserver_database = \"beads\"\n")
	dolt(map[string]any{"mode": "embedded", "running": true}, 0)
	doc, code = claim()
	halted("contradicting home-local identity", doc, code, "identity-invalid", nil)
}

// ---- IT-COND-08 --------------------------------------------------------------

// condDiskTick is `lotan --json tick` with the rejections the disk hold shows
// up as.
type condDiskTick struct {
	condTick
	Rejections []struct {
		Bead   string `json:"bead"`
		Reason string `json:"reason"`
	} `json:"rejections"`
}

// held reports whether the tick rejected bead for a disk hold.
func (c condDiskTick) held(bead string) bool {
	return slices.ContainsFunc(c.Rejections, func(r struct {
		Bead   string `json:"bead"`
		Reason string `json:"reason"`
	}) bool {
		return r.Bead == bead && strings.Contains(r.Reason, "disk hold")
	})
}

// diskTick runs one `lotan --json tick` that must exit clean with no errors.
func (w *condWorld) diskTick(t testing.TB) condDiskTick {
	t.Helper()
	res := w.must(t, 0, "--json", "tick")
	var rep condDiskTick
	if err := json.Unmarshal([]byte(res.Stdout), &rep); err != nil {
		t.Fatalf("tick report is not JSON: %v\n%s", err, res.Stdout)
	}
	if len(rep.Errors) > 0 {
		t.Fatalf("tick reported errors: %q (actions: %s)", rep.Errors, rep.kinds())
	}
	return rep
}

// setDiskConfig replaces the [disk] table at the end of the home-local config
// the world was built with (condOpts.extra put it last) before the next tick.
func (w *condWorld) setDiskConfig(t testing.TB, disk string) {
	t.Helper()
	path := w.Getenv("LOTAN_CONFIG")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, _, ok := strings.Cut(string(b), "[disk]")
	if !ok {
		t.Fatalf("%s has no [disk] table to replace", path)
	}
	writeFile(t, path, head+disk, 0o600)
}

// diskStatus is the disk object of `lotan --json status`.
type diskStatus struct {
	HoldActive   bool `json:"hold_active"`
	HardPressure bool `json:"hard_pressure"`
	Mounts       []struct {
		AvailBytes uint64 `json:"avail_bytes"`
	} `json:"mounts"`
}

func (w *condWorld) diskStatus(t testing.TB) diskStatus {
	t.Helper()
	var st struct {
		Disk diskStatus `json:"disk"`
	}
	if err := json.Unmarshal([]byte(w.must(t, 0, "--json", "status").Stdout), &st); err != nil {
		t.Fatal(err)
	}
	return st.Disk
}

func TestITCond08DiskHoldReclaimsFirstAndSparesLivePane(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-COND-08",
		Boundary:  "conductor",
		Invariant: "resilience:disk-hold-spares-live-pane",
	})
	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{
			condBead("live-1", "A pane that must outlive the disk hold", "task", ""),
			condBead("held-1", "A bead the disk hold keeps waiting", "task", ""),
		},
		worker: "harness = \"generic\"\ncommand = [\"/bin/sh\", \"-c\", \"exec sleep 600\"]",
		extra:  thrDiskConfig(nil),
	})
	if err := os.MkdirAll(filepath.Join(w.Home, "disk-tmp"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. With every floor off the host's real disk can hold nothing: the first
	// tick spawns live-1, whose pane then runs for the whole scenario.
	w.must(t, 0, "drain", "add", "live-1")
	if first := w.diskTick(t); !first.has("spawned", "live-1", "") || first.has("disk-hold-entered", "", "") {
		t.Fatalf("first tick: %s, want live-1 spawned and no disk hold", first.kinds())
	}
	WaitFor(t, condTickTimeout, "live-1's worker to start", func() bool {
		return condCount(w.journal(t, "live-1"), "worker.started") == 1
	})
	started, _ := condFind(w.journal(t, "live-1"), "worker.started")
	pane := int(started.Data["pid"].(float64))
	requireSpared := func(when string) {
		t.Helper()
		if !groupAlive(pane) {
			t.Fatalf("live-1's pane (pid %d) was killed %s", pane, when)
		}
		evs := w.journal(t, "live-1")
		for _, banned := range []string{"run.lost", "run.revived", "run.released", "run.parked"} {
			if condCount(evs, banned) != 0 {
				t.Fatalf("live-1 recorded %s %s: %v", banned, when, condNames(evs))
			}
		}
	}

	// 2. The hard floor now sits far above any disk. Ambient caches hold
	// something the emergency pass can free, and a second bead is waiting.
	lintCache := filepath.Join(w.Home, ".cache", "golangci-lint")
	lintFiles := thrSeedShardCache(t, lintCache, 6, 2000)
	w.setDiskConfig(t, thrDiskConfig(map[string]string{
		"recovery_hysteresis_inode_percent": "0",
		"soft_min_free_gib":                 "2000000000.0",
		"hard_min_free_gib":                 "1000000000.0",
	}))
	w.must(t, 0, "drain", "add", "held-1")
	entered := w.diskTick(t)
	reclaimedAt, enteredAt := -1, -1
	for i, a := range entered.Actions {
		switch a.Kind {
		case "disk-reclaimed":
			reclaimedAt = i
			if !strings.Contains(a.Detail, "hard reclaim freed") {
				t.Errorf("disk-reclaimed detail = %q, want a hard-tier reclaim", a.Detail)
			}
		case "disk-hold-entered":
			enteredAt = i
		}
	}
	if reclaimedAt < 0 || enteredAt < 0 || reclaimedAt > enteredAt {
		t.Fatalf("tick actions = %s, want the emergency reclaim reported before the hold is entered", entered.kinds())
	}
	for _, p := range lintFiles {
		if thrExists(p) {
			t.Errorf("%s survived the emergency reclaim", p)
		}
	}
	if !entered.held("held-1") || entered.has("spawned", "held-1", "") || w.claimCalls("held-1") != 0 {
		t.Fatalf("held-1 under a disk hold: rejections %+v, actions %s, claims %d; want it held, not claimed", entered.Rejections, entered.kinds(), w.claimCalls("held-1"))
	}
	requireSpared("when the hold was entered")
	if ev, ok := condFind(w.journal(t, "_scheduler"), "disk.hold_entered"); !ok || condCount(w.journal(t, "_scheduler"), "disk.hold_entered") != 1 || condStr(ev, "tier") != "hard" {
		t.Fatalf("scheduler journal = %v, want one disk.hold_entered of tier hard", condNames(w.journal(t, "_scheduler")))
	}
	if ds := w.diskStatus(t); !ds.HoldActive || !ds.HardPressure {
		t.Fatalf("status disk = %+v, want the hold and hard pressure reported", ds)
	}
	if out := w.must(t, 0, "status").Stdout; !strings.Contains(out, "disk:") || !strings.Contains(strings.ToLower(out), "hold") {
		t.Fatalf("status has no disk hold line:\n%s", out)
	}

	// 3. The hold persists across ticks without another transition, and the
	// pane is still left alone.
	again := w.diskTick(t)
	if !again.held("held-1") || again.has("disk-hold-entered", "", "") || w.claimCalls("held-1") != 0 {
		t.Fatalf("second held tick: rejections %+v, actions %s; want the same hold, no new transition", again.Rejections, again.kinds())
	}
	if n := condCount(w.journal(t, "_scheduler"), "disk.hold_entered"); n != 1 {
		t.Fatalf("disk.hold_entered journaled %d times, want once per hold", n)
	}
	requireSpared("while the hold persisted")

	// 4. Free space is at A. A hard floor of 0.9A with a 0.2A hysteresis is
	// recovered (A >= 0.9A) but not past hysteresis (A < 1.1A): the hold stays.
	var avail uint64
	for i, m := range w.diskStatus(t).Mounts {
		if i == 0 || m.AvailBytes < avail {
			avail = m.AvailBytes
		}
	}
	if avail < 1<<28 {
		t.Skipf("only %d bytes free on the scenario's filesystem; too little to place the hysteresis band", avail)
	}
	gib := func(frac float64) string {
		return strconv.FormatFloat(math.Floor(frac*float64(avail)/(1<<30)*1e6)/1e6, 'f', 6, 64)
	}
	band := func(hysteresis float64) string {
		return thrDiskConfig(map[string]string{
			"recovery_hysteresis_inode_percent": "0",
			"soft_min_free_gib":                 gib(2),
			"hard_min_free_gib":                 gib(0.9),
			"recovery_hysteresis_gib":           gib(hysteresis),
		})
	}
	w.setDiskConfig(t, band(0.2))
	inBand := w.diskTick(t)
	if !inBand.held("held-1") || inBand.has("disk-hold-cleared", "", "") || w.claimCalls("held-1") != 0 {
		t.Fatalf("tick inside the hysteresis band: rejections %+v, actions %s; want the hold kept", inBand.Rejections, inBand.kinds())
	}
	if n := condCount(w.journal(t, "_scheduler"), "disk.hold_cleared"); n != 0 {
		t.Fatalf("disk.hold_cleared journaled %d times inside the hysteresis band", n)
	}
	requireSpared("inside the hysteresis band")

	// 5. With the hysteresis down to 0.05A, free space is past floor plus
	// hysteresis: the hold clears and the waiting bead spawns in that tick.
	w.setDiskConfig(t, band(0.05))
	cleared := w.diskTick(t)
	if !cleared.has("disk-hold-cleared", "", "") || !cleared.has("spawned", "held-1", "") {
		t.Fatalf("tick past the hysteresis: %s, want the hold cleared and held-1 spawned", cleared.kinds())
	}
	if n := condCount(w.journal(t, "_scheduler"), "disk.hold_cleared"); n != 1 {
		t.Fatalf("disk.hold_cleared journaled %d times, want once", n)
	}
	if ds := w.diskStatus(t); ds.HoldActive {
		t.Fatalf("status disk = %+v after the hold cleared, want no hold", ds)
	}
	requireSpared("when the hold cleared")
}

// ---- IT-COND-07 --------------------------------------------------------------

// condDrainEntry is the part of a `lotan --json drain status` entry IT-COND-07
// reads.
type condDrainEntry struct {
	ID           string   `json:"id"`
	Done         bool     `json:"done"`
	Workable     int      `json:"workable"`
	Blocked      []string `json:"blocked"`
	PostMerge    []string `json:"post_merge"`
	Wedged       bool     `json:"wedged"`
	WedgedReason string   `json:"wedged_reason"`
	Closeout     *struct {
		Stage    string `json:"stage"`
		PRNumber int    `json:"pr_number"`
		MergeSHA string `json:"merge_sha"`
	} `json:"closeout"`
}

// drainStatus is the one entry of `lotan --json drain status <id>`.
func (w *condWorld) drainStatus(t testing.TB, id string) condDrainEntry {
	t.Helper()
	res := w.must(t, 0, "--json", "drain", "status", id)
	var doc struct {
		Entries []condDrainEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || len(doc.Entries) != 1 {
		t.Fatalf("lotan --json drain status %s = %s (%v), want one entry", id, res.Stdout, err)
	}
	return doc.Entries[0]
}

func TestITCond07PostMergeCloseoutBlockedParkAndWedged(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-COND-07",
		Boundary: "conductor",
		SpecRefs: []string{
			"openspec/specs/lotan/admission/spec.md#Post-merge epic children wait for `epic/<id>` integration and target `base_ref`",
			"openspec/specs/lotan/admission/spec.md#Two-phase epic closeout integrates `epic/<id>` before closing post-merge children",
			"openspec/specs/lotan/admission/spec.md#Active runs whose tracker bead becomes `blocked` are parked automatically",
			"openspec/specs/lotan/cli/spec.md#`drain status` reports `post_merge` children, `post-merge` closeout stage, and `wedged` epic drains",
			"openspec/specs/lotan/journal/spec.md#`epic.closeout_updated` supports the `post-merge` stage",
		},
		RegressionBead: "lotan-5k1e",
	})
	// The agent records the branch its pull request would target, then holds
	// its pane.
	out := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `printf 'target=%s\n' "$LOTAN_PR_BASE_BRANCH" > ` + shellQuote(out+"/") + `"$LOTAN_RUN".target; exec sleep 600`
	first := condBead("task-1", "Pre-merge work that gets blocked", "task", "epic-1")
	p0 := 0
	first.Priority = &p0
	postMerge := condBead("task-3", "Wire the main-only workflow", "task", "epic-1")
	postMerge.Labels = []string{"post-merge"}
	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{
			condBead("epic-1", "Ship the two-phase epic", "epic", ""), first,
			condBead("task-2", "More pre-merge work", "task", "epic-1"), postMerge,
		},
		worker:   "harness = \"generic\"\ncommand = [\"/bin/sh\", \"-c\", " + strconv.Quote(script) + "]",
		extra:    "[zellij]\nmax_panes = 1\n",
		ghCreate: true,
	})
	// target is the PR base a run's pane saw ("target=" for none, which
	// panes read as main), "" before its agent started.
	target := func(run string) string {
		b, _ := os.ReadFile(filepath.Join(out, run+".target"))
		return strings.TrimSpace(string(b))
	}
	bd := func(args ...string) {
		t.Helper()
		if res := w.Run(ctx, w.Repo, "bd", args...); res.Code != 0 {
			t.Fatalf("bd %s: exit %d: %s", strings.Join(args, " "), res.Code, res.Stderr)
		}
	}

	// 1. The one slot goes to pre-merge task-1 on epic/epic-1; post-merge task-3
	// is withheld and reported, not counted workable.
	w.must(t, 0, "drain", "add", "epic-1")
	if tick := w.tick(t); !tick.has("spawned", "task-1", "") || tick.has("spawned", "task-3", "") {
		t.Fatalf("first tick: %s, want only task-1 spawned", tick.kinds())
	}
	if ready, _ := condFind(w.journal(t, "task-1"), "run.worktree_ready"); condStr(ready, "target_branch") != "epic/epic-1" {
		t.Fatalf("task-1 run.worktree_ready = %v, want an epic/epic-1 target", ready.Data)
	}
	if st := w.drainStatus(t, "epic-1"); !slices.Equal(st.PostMerge, []string{"task-3"}) || st.Wedged || st.Workable != 1 {
		t.Fatalf("drain status = %+v, want post_merge [task-3], task-2 the one workable bead, not wedged", st)
	}
	WaitFor(t, condTickTimeout, "task-1's agent to start", func() bool { return target("task-1") != "" })
	started, _ := condFind(w.journal(t, "task-1"), "worker.started")
	pid := int(started.Data["pid"].(float64))

	// 2. The worker sets task-1 blocked in bd and stops without `lotan
	// blocked`: the conductor parks the run, culls its pane and hands the freed
	// slot to task-2, leaving bd's status alone.
	bd("update", "task-1", "--status", "blocked")
	w.tickUntil(t, "the freed slot to go to task-2", func(c condTick) bool { return c.has("spawned", "task-2", "") })
	if ev, ok := condFind(w.journal(t, "task-1"), "run.blocked"); !ok || condStr(ev, "reason") != "bd status is blocked" || ev.Actor != "scheduler" {
		t.Fatalf("task-1 journal %v, want run.blocked by the scheduler with reason %q", condNames(w.journal(t, "task-1")), "bd status is blocked")
	}
	WaitFor(t, condTickTimeout, "the blocked run's pane to be culled", func() bool { return !groupAlive(pid) })
	if b := w.bead(t, "task-1"); b.Status != beads.StatusBlocked {
		t.Fatalf("task-1 in bd is %q after the park, want blocked left untouched", b.Status)
	}

	// 3. task-2's work lands on epic/epic-1 and it closes. With task-1 blocked
	// and task-3 withheld, nothing can move: the drain is wedged, and no
	// integration starts over the unfinished pre-merge bead.
	up := filepath.Join(w.Root, "upstream")
	w.run(w.Root, "git", "clone", "--quiet", w.Origin, up)
	w.run(up, "git", "switch", "--quiet", "epic/epic-1")
	writeFile(t, filepath.Join(up, "feature.txt"), "feature\n", 0o644)
	w.run(up, "git", "add", "feature.txt")
	w.run(up, "git", "commit", "--quiet", "-m", "feat: add the feature")
	w.run(up, "git", "push", "--quiet", "origin", "epic/epic-1")
	bd("close", "task-2")
	w.tickUntil(t, "task-2 to be reaped", func(c condTick) bool { return c.has("bead-closed", "task-2", "") })
	st := w.drainStatus(t, "epic-1")
	if !st.Wedged || !strings.Contains(st.WedgedReason, "blocked: task-1") || !strings.Contains(st.WedgedReason, "post-merge: task-3") || st.Closeout != nil {
		t.Fatalf("drain status = %+v, want wedged naming blocked task-1 and post-merge task-3, no closeout", st)
	}

	// 4. A person closes task-1: every pre-merge bead is done, so the closeout
	// gate opens the one integration PR epic/epic-1 -> main and holds.
	bd("close", "task-1")
	w.tickUntil(t, "the integration PR to open", func(c condTick) bool { return c.has("epic-integration", "epic-1", "opened") })
	if b := w.bead(t, "epic-1"); b.Status != beads.StatusOpen {
		t.Fatalf("epic-1 is %q with its integration PR open, want open", b.Status)
	}
	if target("task-3") != "" {
		t.Fatal("post-merge task-3 started before epic/epic-1 merged")
	}

	// 5. GitHub squash-merges it but keeps the branch: the closeout moves to
	// post-merge with the integration facts, the epic stays open, and task-3
	// runs off and targets main.
	w.run(w.Repo, "git", "--git-dir", w.Origin, "update-ref", "refs/heads/main", condEpicTip(t, w))
	mergeSHA := w.remoteRef(t, "main")
	prNumber := 0
	UpdateShimState(w.Env, condGhTool, func(st *GhState) {
		for _, pr := range st.PRs {
			if pr["headRefName"] == "epic/epic-1" {
				pr["state"], pr["headRefOid"], pr["mergeCommit"] = "MERGED", mergeSHA, map[string]any{"oid": mergeSHA}
				prNumber = int(pr["number"].(float64))
			}
		}
	})
	integrated := w.tickUntil(t, "post-merge task-3 to be spawned", func(c condTick) bool { return c.has("spawned", "task-3", "") })
	if integrated.has("epic-closed", "epic-1", "") {
		t.Fatalf("the epic closed over its open post-merge bead: %s", integrated.kinds())
	}
	ev, ok := condFind(w.journal(t, "_scheduler"), "epic.closeout_updated")
	if !ok || condStr(ev, "stage") != "post-merge" || ev.Data["pr_number"] != float64(prNumber) || condStr(ev, "merge_sha") != mergeSHA {
		t.Fatalf("last epic.closeout_updated = %+v, want stage post-merge carrying PR #%d and merge %s", ev.Data, prNumber, mergeSHA)
	}
	// No base_ref / target_branch on run.worktree_ready is [worktree] base_ref.
	ready, _ := condFind(w.journal(t, "task-3"), "run.worktree_ready")
	if condStr(ready, "base_ref") != "" || condStr(ready, "target_branch") != "" {
		t.Fatalf("task-3 run.worktree_ready = %v, want it on [worktree] base_ref, not epic/epic-1", ready.Data)
	}
	if head := w.run(condStr(ready, "path"), "git", "rev-parse", "HEAD"); head != mergeSHA {
		t.Fatalf("task-3 worktree HEAD %s, want origin/main at the integration merge %s", head, mergeSHA)
	}
	WaitFor(t, condTickTimeout, "task-3's agent to start", func() bool { return target("task-3") != "" })
	if got := target("task-3"); (got != "target=" && got != "target=main") || target("task-1") != "target=epic/epic-1" {
		t.Fatalf("pane PR targets: task-1 %q, task-3 %q; want epic/epic-1 then the default branch", target("task-1"), got)
	}
	st = w.drainStatus(t, "epic-1")
	if st.Closeout == nil || st.Closeout.Stage != "post-merge" || st.Done || st.Wedged {
		t.Fatalf("drain status = %+v, want closeout stage post-merge, not done, not wedged", st)
	}

	// 6. The last post-merge bead closes: the epic closes with the saved
	// integration facts, the drain ends, and no second integration PR was
	// ever opened over the retained branch.
	bd("close", "task-3")
	closed := w.tickUntil(t, "epic-1 to close", func(c condTick) bool { return c.has("epic-closed", "epic-1", "") })
	if !closed.has("focus-cleared", "epic-1", "") {
		t.Fatalf("closing tick: %s, want the drain cleared", closed.kinds())
	}
	if ev, ok := condFind(w.journal(t, "_scheduler"), "epic.closed"); !ok || ev.Data["pr_number"] != float64(prNumber) || condStr(ev, "merge_sha") != mergeSHA {
		t.Fatalf("epic.closed = %+v, want PR #%d and merge %s", ev.Data, prNumber, mergeSHA)
	}
	var gh GhState
	w.ReadShimState(condGhTool, &gh)
	n := 0
	for _, pr := range gh.PRs {
		if pr["headRefName"] == "epic/epic-1" {
			n++
		}
	}
	if n != 1 || w.remoteRef(t, "epic/epic-1") == "" {
		t.Fatalf("integration PRs from epic/epic-1 = %d (branch kept: %v), want exactly one over the retained branch", n, w.remoteRef(t, "epic/epic-1") != "")
	}
}
