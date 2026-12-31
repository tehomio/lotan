package worktreesweep

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// Why a scripted git here: these tests pin the ORDER of Apply's steps and
// its answer to a failure or a change injected at one exact step (a comment
// refused, a tree dirtied the instant after it was moved aside). fakeGit is
// a small model of one repository — its linked trees, branches and hidden
// refs — that answers the commands the sweep runs and logs each step, so a
// test can change the world between two of them. What git itself does with
// those commands is pinned by apply_realgit_test.go.

// fakeTree is one linked worktree in fakeGit's model.
type fakeTree struct {
	head, branch string
	dirty        bool
	// foreign makes the identity probe answer as the enclosing checkout, as
	// a plain dir recreated at a registered path does.
	foreign bool
}

// fakeGit models a repository at repo with common dir common. Trees are
// keyed by path and exist on disk as plain dirs; `worktree move` and
// `worktree remove` rename and delete those dirs. Commits in merged are in
// origin/main; parent records each commit the model made.
type fakeGit struct {
	t        *testing.T
	repo     string
	common   string
	base     string
	trees    map[string]*fakeTree
	branches map[string]string
	refs     map[string]string
	refTimes map[string]time.Time
	merged   map[string]bool
	parent   map[string]string
	commits  int
	log      *[]string
	// before runs before a logged step is answered, after once the model
	// has applied it; both are keyed by the logged step.
	before, after map[string]func()
	// fail makes a step exit 1 with this stderr instead of running it.
	fail map[string]string
}

func (g *fakeGit) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	result := process.CommandResult{Argv: slices.Clone(argv)}
	if argv[0] == github.Bin {
		result.Stdout = "[]"
		return result, nil
	}
	if argv[0] != "git" {
		g.t.Errorf("unexpected command %v", argv)
		result.ReturnCode = 127
		return result, nil
	}
	args, dir := argv[1:], ""
	for len(args) >= 2 && (args[0] == "-C" || args[0] == "-c") {
		if args[0] == "-C" {
			dir = args[1]
		}
		args = args[2:]
	}
	step := g.step(dir, args)
	if step != "" {
		*g.log = append(*g.log, step)
	}
	if hook := g.before[step]; hook != nil {
		hook()
	}
	if stderr, ok := g.fail[step]; ok {
		result.ReturnCode, result.Stderr = 1, stderr
	} else {
		result.ReturnCode, result.Stdout, result.Stderr = g.answer(dir, args)
		if hook := g.after[step]; hook != nil {
			hook()
		}
	}
	if result.ReturnCode != 0 && !opts.NoCheck {
		return result, &process.CommandFailed{Result: result}
	}
	return result, nil
}

// step names the commands a test orders or hooks; reads are not logged.
func (g *fakeGit) step(dir string, args []string) string {
	switch {
	case args[0] == "worktree" && (args[1] == "move" || args[1] == "remove"):
		return strings.Join(append([]string{args[1]}, args[2:]...), " ")
	case args[0] == "worktree" && args[1] == "prune":
		return "prune"
	case args[0] == "commit", args[0] == "add":
		return args[0] + " " + dir
	case args[0] == "update-ref" && args[1] == "-d":
		return "delete " + args[2]
	case args[0] == "update-ref":
		return "write " + args[len(args)-3]
	case args[0] == "rev-parse" && slices.Contains(args, "--show-toplevel"):
		return "identity " + dir
	}
	return ""
}

func (g *fakeGit) answer(dir string, args []string) (int, string, string) {
	switch args[0] {
	case "rev-parse":
		return g.revParse(dir, args[1:])
	case "worktree":
		return g.worktree(args[1:])
	case "for-each-ref":
		return g.forEachRef(args[len(args)-1])
	case "reflog":
		ref := args[len(args)-2]
		return 0, fmt.Sprintf("%s@{%d}\n", ref, g.refTimes[ref].Unix()), ""
	case "merge-base":
		return g.isAncestor(dir, args[2], args[3])
	case "status":
		if tree := g.trees[dir]; tree != nil && tree.dirty {
			return 0, " M tracked.txt\n?? new.txt\n", ""
		}
		return 0, "", ""
	case "remote":
		return 0, "https://github.com/tehomio/tevel.git\n", ""
	case "add":
		return 0, "", ""
	case "diff":
		if g.trees[dir].dirty {
			return 1, "", ""
		}
		return 0, "", ""
	case "commit":
		tree := g.trees[dir]
		g.commits++
		next := fmt.Sprintf("save%08d", g.commits)
		g.parent[next] = tree.head
		tree.head, tree.dirty = next, false
		if tree.branch != "" {
			g.branches[tree.branch] = next
		}
		return 0, "", ""
	case "update-ref":
		return g.updateRef(args[1:])
	}
	g.t.Errorf("fakeGit: unexpected git %v in %s", args, dir)
	return 128, "", "unexpected"
}

func (g *fakeGit) revParse(dir string, args []string) (int, string, string) {
	switch {
	case slices.Contains(args, "--show-toplevel"):
		tree := g.trees[dir]
		switch {
		case dir == g.repo:
			return 0, g.repo + "\n" + g.common + "\n", ""
		case tree == nil || absent(dir):
			return 128, "", "fatal: not a git repository"
		case tree.foreign:
			return 0, g.repo + "\n" + g.common + "\n", ""
		}
		return 0, dir + "\n" + g.common + "\n", ""
	case slices.Contains(args, "--git-common-dir"):
		return 0, g.common + "\n", ""
	case args[0] == "--verify":
		hash, ok := g.ref(args[len(args)-1])
		if !ok {
			return 1, "", ""
		}
		return 0, hash + "\n", ""
	case args[0] == "HEAD":
		return 0, g.trees[dir].head + "\n", ""
	}
	g.t.Errorf("fakeGit: unexpected rev-parse %v", args)
	return 128, "", "unexpected"
}

func (g *fakeGit) worktree(args []string) (int, string, string) {
	switch args[0] {
	case "list":
		var b strings.Builder
		fmt.Fprintf(&b, "worktree %s\nHEAD %s\nbranch refs/heads/main\n\n", g.repo, g.base)
		for _, path := range slices.Sorted(maps.Keys(g.trees)) {
			tree := g.trees[path]
			fmt.Fprintf(&b, "worktree %s\nHEAD %s\n", path, tree.head)
			if tree.branch == "" {
				b.WriteString("detached\n\n")
			} else {
				fmt.Fprintf(&b, "branch refs/heads/%s\n\n", tree.branch)
			}
		}
		return 0, b.String(), ""
	case "move":
		from, to := args[1], args[2]
		tree := g.trees[from]
		if tree == nil || !absent(to) {
			return 128, "", fmt.Sprintf("fatal: cannot move %s to %s", from, to)
		}
		if err := os.Rename(from, to); err != nil {
			return 128, "", err.Error()
		}
		delete(g.trees, from)
		g.trees[to] = tree
		return 0, "", ""
	case "remove":
		tree := g.trees[args[1]]
		if tree == nil {
			return 128, "", "fatal: not a working tree"
		}
		if tree.dirty {
			return 128, "", fmt.Sprintf("fatal: '%s' contains modified or untracked files, use --force to delete it", args[1])
		}
		if err := os.RemoveAll(args[1]); err != nil {
			return 128, "", err.Error()
		}
		delete(g.trees, args[1])
		return 0, "", ""
	case "prune":
		return 0, "", ""
	}
	g.t.Errorf("fakeGit: unexpected worktree %v", args)
	return 128, "", "unexpected"
}

func (g *fakeGit) forEachRef(prefix string) (int, string, string) {
	var b strings.Builder
	switch prefix {
	case hiddenRefPrefix:
		for _, name := range slices.Sorted(maps.Keys(g.refs)) {
			fmt.Fprintf(&b, "%s %s %d\n", name, g.refs[name], g.refTimes[name].Unix())
		}
	case "refs/heads/":
		for _, name := range slices.Sorted(maps.Keys(g.branches)) {
			fmt.Fprintf(&b, "%s\n", g.branches[name])
		}
	}
	return 0, b.String(), ""
}

func (g *fakeGit) isAncestor(dir, commit, of string) (int, string, string) {
	if of == mergedRef {
		if g.merged[commit] {
			return 0, "", ""
		}
		return 1, "", ""
	}
	for at := g.trees[dir].head; at != ""; at = g.parent[at] {
		if at == commit {
			return 0, "", ""
		}
	}
	return 1, "", ""
}

func (g *fakeGit) ref(name string) (string, bool) {
	if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok {
		hash, ok := g.branches[branch]
		return hash, ok
	}
	hash, ok := g.refs[name]
	return hash, ok
}

func (g *fakeGit) setRef(name, hash string) {
	if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok {
		if hash == "" {
			delete(g.branches, branch)
		} else {
			g.branches[branch] = hash
		}
		return
	}
	if hash == "" {
		delete(g.refs, name)
		delete(g.refTimes, name)
		return
	}
	g.refs[name] = hash
	g.refTimes[name] = time.Now()
}

// updateRef is a compare-and-swap write or delete of a ref.
func (g *fakeGit) updateRef(args []string) (int, string, string) {
	if args[0] == "-d" {
		name, old := args[1], args[2]
		if cur, ok := g.ref(name); !ok || cur != old {
			return 1, "", fmt.Sprintf("error: cannot lock ref '%s': is at %s but expected %s", name, cur, old)
		}
		g.setRef(name, "")
		return 0, "", ""
	}
	name, hash, old := args[len(args)-3], args[len(args)-2], args[len(args)-1]
	cur, ok := g.ref(name)
	if strings.Trim(old, "0") == "" {
		if ok {
			return 1, "", fmt.Sprintf("error: cannot lock ref '%s': reference already exists", name)
		}
	} else if !ok || cur != old {
		return 1, "", fmt.Sprintf("error: cannot lock ref '%s': is at %s but expected %s", name, cur, old)
	}
	g.setRef(name, hash)
	return 0, "", ""
}

// loggingBeads is a beads.Fake that logs every Show and Comment into the
// shared step log, and runs onShow before answering a Show.
type loggingBeads struct {
	*beads.Fake
	mu     sync.Mutex
	log    *[]string
	shows  map[string]int
	onShow func(id string, n int)
}

func (b *loggingBeads) Show(id string) (beads.Record, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.shows[id]++
	if b.log != nil {
		*b.log = append(*b.log, "show "+id)
	}
	if b.onShow != nil {
		b.onShow(id, b.shows[id])
	}
	return b.Fake.Show(id)
}

func (b *loggingBeads) Comment(id, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.log != nil {
		*b.log = append(*b.log, "comment "+id)
	}
	return b.Fake.Comment(id, text)
}

// applyFake is a repository modelled by fakeGit at <root>/repo whose
// sibling root is <root>, with a real store, an empty fake /proc and a
// clock fixed at now.
type applyFake struct {
	inventoryFixture
	git   *fakeGit
	beads *loggingBeads
	proc  string
	now   time.Time
	log   []string
}

func newApplyFake(t *testing.T) *applyFake {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	repo := filepath.Join(root, "repo")
	common := filepath.Join(repo, ".git")
	mkdir(t, common)
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = filepath.Join(root, "state")
	cfg.Worktree.SweepGraceDays = 7
	cfg.Worktree.SweepRefRetentionDays = 30
	f := &applyFake{
		inventoryFixture: inventoryFixture{root: root, repo: repo, base: "base0000", cfg: cfg, st: store.New(cfg, nil)},
		proc:             fakeProc(t),
		now:              time.Now().Truncate(time.Second),
	}
	f.git = &fakeGit{
		t: t, repo: repo, common: common, base: f.base, log: &f.log,
		trees: map[string]*fakeTree{}, branches: map[string]string{"main": f.base},
		refs: map[string]string{}, refTimes: map[string]time.Time{},
		merged: map[string]bool{f.base: true}, parent: map[string]string{},
		before: map[string]func(){}, after: map[string]func(){}, fail: map[string]string{},
	}
	f.beads = &loggingBeads{Fake: beads.NewFake(), log: &f.log, shows: map[string]int{}}
	return f
}

func (f *applyFake) sweeper() *Sweeper {
	return New(Deps{Config: &f.cfg, Store: f.st, Beads: f.beads, Runner: f.git, Clock: func() time.Time { return f.now }})
}

// tree adds lotan-<slug> at head, on sched/<slug> unless detached,
// that an archived run of bead names; its bead is closed ago before now.
func (f *applyFake) tree(t *testing.T, slug, bead, head string, detached bool, ago time.Duration) string {
	t.Helper()
	path := filepath.Join(f.root, "lotan-"+slug)
	writeFile(t, filepath.Join(path, "tracked.txt"), "x\n")
	tree := &fakeTree{head: head}
	branch := ""
	if !detached {
		branch = "sched/" + slug
		tree.branch = branch
		f.git.branches[branch] = head
	}
	f.git.trees[path] = tree
	f.archivedRun(t, "run-"+slug, bead, path, branch)
	f.closeBead(bead, ago)
	return path
}

func (f *applyFake) closeBead(id string, ago time.Duration) {
	f.beads.Statuses[id] = beads.StatusClosed
	f.beads.Records[id] = beads.Record{ID: id, ClosedAt: f.now.Add(-ago).UTC().Format(time.RFC3339)}
}

// apply runs Apply and returns its entries by Path.
func (f *applyFake) apply(t *testing.T) map[string]Entry {
	t.Helper()
	report, err := f.sweeper().Apply()
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	byPath := map[string]Entry{}
	for _, e := range report.Entries {
		if e.Outcome == "" {
			t.Errorf("Apply left no Outcome on %+v", e)
		}
		byPath[e.Path] = e
	}
	return byPath
}

// at is the index of step's first occurrence in the log, failing when it
// never happened.
func (f *applyFake) at(t *testing.T, step string) int {
	t.Helper()
	i := slices.Index(f.log, step)
	if i < 0 {
		t.Fatalf("step %q never ran; log:\n%s", step, strings.Join(f.log, "\n"))
	}
	return i
}

// nth is the index of step's nth occurrence (from 1), or -1.
func (f *applyFake) nth(step string, n int) int {
	for i, s := range f.log {
		if s == step {
			if n--; n == 0 {
				return i
			}
		}
	}
	return -1
}

func (f *applyFake) ledger(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.git.common, ledgerFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	return strings.Fields(strings.ReplaceAll(string(data), " ", "|"))
}

func wantOutcome(t *testing.T, got map[string]Entry, path string, outcome Outcome) Entry {
	t.Helper()
	e, ok := got[path]
	if !ok {
		t.Fatalf("no entry for %s", path)
	}
	if e.Outcome != outcome {
		t.Errorf("%s: Outcome %s (%s; Err %q), want %s", path, e.Outcome, e.Detail, e.Err, outcome)
	}
	return e
}

func TestApplyOrdersEveryStep(t *testing.T) {
	f := newApplyFake(t)
	old := f.now.Add(-30 * day)

	merged := f.tree(t, "a-merged", "tevel-am", f.base, false, 30*day)
	saved := f.tree(t, "b-saved", "tevel-bs", "unmerged1", false, 30*day)
	f.git.trees[saved].dirty = true

	goal := filepath.Join(f.repo, goalRootName, "tevel-goal")
	goalScratch := filepath.Join(goal, "notes")
	writeFile(t, filepath.Join(goalScratch, "a.md"), "x\n")
	age(t, goalScratch, old)
	f.closeBead("tevel-goal", 30*day)

	shared := filepath.Join(f.repo, goalRootName, "_briefs", "old.md")
	writeFile(t, shared, "x\n")
	age(t, shared, old)

	expired := hiddenRefPrefix + "sched/expired"
	f.git.refs[expired], f.git.refTimes[expired] = "gone0000", old

	// What each later group finds when it starts.
	var atGoal, atRef map[string]bool
	look := func() map[string]bool {
		return map[string]bool{"merged": !absent(merged), "saved": !absent(saved), "shared": !absent(shared), "goal": !absent(goal)}
	}
	f.beads.onShow = func(id string, n int) {
		if id == "tevel-goal" && n == 2 {
			atGoal = look()
		}
	}
	f.git.before["delete "+expired] = func() { atRef = look() }

	got := f.apply(t)

	wantOutcome(t, got, merged, OutcomeRemoved)
	e := wantOutcome(t, got, saved, OutcomeRemoved)
	if e.SavedRef != hiddenRefPrefix+"sched/b-saved" || e.SavedHash != "save00000001" {
		t.Errorf("saved entry: SavedRef %q SavedHash %q", e.SavedRef, e.SavedHash)
	}
	wantOutcome(t, got, goal, OutcomeRemoved)
	wantOutcome(t, got, goalScratch, OutcomeRemoved)
	wantOutcome(t, got, shared, OutcomeRemoved)
	wantOutcome(t, got, expired, OutcomeRemoved)

	// Within a tree: boundary (bead re-read, identity), quarantine, save,
	// comment, removal, guarded branch delete.
	qSaved := filepath.Join(f.root, quarantinePrefix+"lotan-b-saved")
	order := []int{
		f.nth("show tevel-bs", 2),
		f.nth("identity "+saved, 2),
		f.at(t, "move "+saved+" "+qSaved),
		f.at(t, "add "+qSaved),
		f.at(t, "commit "+qSaved),
		f.at(t, "write "+hiddenRefPrefix+"sched/b-saved"),
		f.at(t, "comment tevel-bs"),
		f.at(t, "remove "+qSaved),
		f.at(t, "delete refs/heads/sched/b-saved"),
	}
	if !slices.IsSorted(order) || slices.Contains(order, -1) {
		t.Errorf("saved tree steps out of order %v; log:\n%s", order, strings.Join(f.log, "\n"))
	}
	qMerged := filepath.Join(f.root, quarantinePrefix+"lotan-a-merged")
	order = []int{
		f.nth("show tevel-am", 2),
		f.nth("identity "+merged, 2),
		f.at(t, "move "+merged+" "+qMerged),
		f.at(t, "remove "+qMerged),
		f.at(t, "delete refs/heads/sched/a-merged"),
	}
	if !slices.IsSorted(order) || slices.Contains(order, -1) {
		t.Errorf("merged tree steps out of order %v; log:\n%s", order, strings.Join(f.log, "\n"))
	}
	if slices.ContainsFunc(f.log, func(s string) bool { return strings.HasPrefix(s, "commit "+qMerged) || s == "comment tevel-am" }) {
		t.Errorf("a merged tree on a branch was saved or commented; log:\n%s", strings.Join(f.log, "\n"))
	}

	// Across groups: trees, then goal dirs, then scratch, then hidden refs.
	if f.at(t, "delete refs/heads/sched/b-saved") > f.nth("show tevel-goal", 2) {
		t.Errorf("the goal dir was re-read before the trees were done; log:\n%s", strings.Join(f.log, "\n"))
	}
	if atGoal == nil || atGoal["merged"] || atGoal["saved"] || !atGoal["shared"] {
		t.Errorf("when the goal dir's turn came: %v; want both trees gone and the shared scratch present", atGoal)
	}
	if atRef == nil || atRef["shared"] || atRef["goal"] {
		t.Errorf("when the hidden ref's turn came: %v; want the scratch and goal dir gone", atRef)
	}
	if f.log[len(f.log)-1] != "prune" {
		t.Errorf("the pass did not end with git worktree prune; log:\n%s", strings.Join(f.log, "\n"))
	}
	if _, ok := f.git.branches["sched/a-merged"]; ok {
		t.Errorf("merged branch kept")
	}
}

func TestApplyCommentFailureMovesTheTreeBackAndFails(t *testing.T) {
	f := newApplyFake(t)
	tree := f.tree(t, "s", "tevel-s", "unmerged1", false, 30*day)
	f.git.trees[tree].dirty = true
	f.beads.CommentErrors = map[string]error{"tevel-s": errors.New("bd: connection refused")}

	e := wantOutcome(t, f.apply(t), tree, OutcomeFailed)
	if !strings.Contains(e.Err, "connection refused") {
		t.Errorf("Err %q does not carry the comment failure", e.Err)
	}
	q := filepath.Join(f.root, quarantinePrefix+"lotan-s")
	f.at(t, "move "+q+" "+tree)
	if absent(tree) || !absent(q) || f.git.trees[tree] == nil {
		t.Errorf("tree not moved back: %s present %v, %s present %v", tree, !absent(tree), q, !absent(q))
	}
	if slices.ContainsFunc(f.log, func(s string) bool {
		return strings.HasPrefix(s, "remove ") || strings.HasPrefix(s, "delete refs/heads/")
	}) {
		t.Errorf("removed after a failed comment; log:\n%s", strings.Join(f.log, "\n"))
	}
	if f.git.branches["sched/s"] == "" {
		t.Errorf("branch deleted after a failed comment")
	}
	if lines := f.ledger(t); len(lines) != 0 {
		t.Errorf("a failed comment recorded receipts %v", lines)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep plan and apply share one classification
func TestApplyOneFailureDoesNotStopTheNext(t *testing.T) {
	f := newApplyFake(t)
	first := f.tree(t, "a", "tevel-a", "unmerged1", false, 30*day)
	f.git.trees[first].dirty = true
	second := f.tree(t, "b", "tevel-b", "unmerged2", false, 30*day)
	f.beads.CommentErrors = map[string]error{"tevel-a": errors.New("bd down")}
	empty := filepath.Join(f.root, "lotan-empty")
	mkdir(t, empty)

	got := f.apply(t)
	wantOutcome(t, got, first, OutcomeFailed)
	wantOutcome(t, got, second, OutcomeRemoved)
	wantOutcome(t, got, empty, OutcomeRemoved)
	if !absent(empty) {
		t.Errorf("empty dir still present")
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep plan and apply share one classification
func TestApplyAgreesWithPlan(t *testing.T) {
	f := newApplyFake(t)
	f.tree(t, "merged", "tevel-m", f.base, false, time.Hour)
	f.tree(t, "detached", "tevel-d", f.base, true, time.Hour)
	f.tree(t, "fresh", "tevel-f", "unmerged1", false, time.Hour)
	f.tree(t, "old", "tevel-o", "unmerged2", false, 30*day)
	f.tree(t, "open", "tevel-open", f.base, false, 0)
	f.beads.Statuses["tevel-open"] = beads.StatusOpen
	writeFile(t, filepath.Join(f.root, "lotan-stray", "x"), "x\n")

	planned, err := f.sweeper().Plan()
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	applied := f.apply(t)
	if len(applied) != len(planned.Entries) {
		t.Errorf("Apply has %d entries, Plan %d", len(applied), len(planned.Entries))
	}
	for _, p := range planned.Entries {
		a := applied[p.Path]
		if a.Verdict != p.Verdict || a.Reason != p.Reason {
			t.Errorf("%s: Plan %s %s, Apply %s %s", p.Path, p.Verdict, p.Reason, a.Verdict, a.Reason)
		}
		want := OutcomeKept
		if p.Verdict == VerdictReap {
			want = OutcomeRemoved
		}
		if a.Outcome != want {
			t.Errorf("%s: %s %s ended %s (%s), want %s", p.Path, p.Verdict, p.Reason, a.Outcome, a.Detail, want)
		}
	}
}

func TestApplyKeepsATreeWhoseBoundaryChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *applyFake, tree string)
		detail string
	}{
		"bead reopened": {
			change: func(f *applyFake, _ string) { f.beads.Statuses["tevel-x"] = beads.StatusOpen },
			detail: "bead tevel-x is now open",
		},
		"bead unreadable": {
			change: func(f *applyFake, _ string) { f.beads.ShowErrors = map[string]error{"tevel-x": errors.New("bd down")} },
			detail: "could not be re-read",
		},
		"live run appeared": {
			change: func(f *applyFake, _ string) { f.liveRun(f.git.t, "run-new", "tevel-x", "", "") },
			detail: "live run run-new",
		},
		"identity false": {
			change: func(f *applyFake, tree string) { f.git.trees[tree].foreign = true },
			detail: "no longer its own registered worktree",
		},
		"in use": {
			change: func(f *applyFake, tree string) {
				addProc(f.git.t, f.proc, "4242", tree, statusFor("S", os.Getuid(), os.Getuid()))
			},
			detail: "working directory inside it",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFake(t)
			f.git.t = t
			tree := f.tree(t, "x", "tevel-x", "unmerged1", false, 30*day)
			f.git.trees[tree].dirty = true
			f.beads.onShow = func(id string, n int) {
				if id == "tevel-x" && n == 2 {
					tc.change(f, tree)
				}
			}

			e := wantOutcome(t, f.apply(t), tree, OutcomeKept)
			if e.Verdict != VerdictReap || !strings.Contains(e.Detail, tc.detail) {
				t.Errorf("entry %+v; want the reap verdict kept with a Detail naming %q", e, tc.detail)
			}
			for _, s := range f.log {
				if s != "prune" && !strings.HasPrefix(s, "identity ") && !strings.HasPrefix(s, "show ") {
					t.Errorf("acted on a tree whose boundary changed: %q", s)
				}
			}
			if f.git.trees[tree] == nil || !f.git.trees[tree].dirty || absent(tree) || len(f.git.refs) != 0 {
				t.Errorf("the tree or the refs changed")
			}
		})
	}
}

func TestApplyMovesBackATreeThatChangedInQuarantine(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(tree *fakeTree)
		detail string
	}{
		"dirtied": {change: func(tree *fakeTree) { tree.dirty = true }, detail: "modified or untracked"},
		"HEAD moved": {
			change: func(tree *fakeTree) { tree.head = "late0000" },
			detail: "HEAD moved",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFake(t)
			f.git.t = t
			tree := f.tree(t, "m", "tevel-m", f.base, false, 30*day)
			q := filepath.Join(f.root, quarantinePrefix+"lotan-m")
			f.git.after["move "+tree+" "+q] = func() { tc.change(f.git.trees[q]) }

			e := wantOutcome(t, f.apply(t), tree, OutcomeKept)
			if !strings.Contains(e.Detail, tc.detail) || !strings.Contains(e.Detail, "moved back") {
				t.Errorf("Detail %q; want it to name %q and the move back", e.Detail, tc.detail)
			}
			f.at(t, "move "+q+" "+tree)
			if f.git.trees[tree] == nil || absent(tree) || !absent(q) {
				t.Errorf("tree not back at %s", tree)
			}
			if slices.ContainsFunc(f.log, func(s string) bool { return strings.HasPrefix(s, "remove ") || strings.HasPrefix(s, "delete ") }) {
				t.Errorf("removed a tree that changed in quarantine; log:\n%s", strings.Join(f.log, "\n"))
			}
		})
	}
}

func TestApplyFailsWhenTheMoveBackFails(t *testing.T) {
	f := newApplyFake(t)
	tree := f.tree(t, "m", "tevel-m", f.base, false, 30*day)
	q := filepath.Join(f.root, quarantinePrefix+"lotan-m")
	f.git.after["move "+tree+" "+q] = func() { f.git.trees[q].dirty = true }
	f.git.fail["move "+q+" "+tree] = "fatal: target exists"

	e := wantOutcome(t, f.apply(t), tree, OutcomeFailed)
	if !strings.Contains(e.Err, q) || !strings.Contains(e.Err, tree) {
		t.Errorf("Err %q does not name both paths", e.Err)
	}
}

func TestApplyKeepsATreeGitRefusesToMoveAside(t *testing.T) {
	f := newApplyFake(t)
	tree := f.tree(t, "m", "tevel-m", f.base, false, 30*day)
	q := filepath.Join(f.root, quarantinePrefix+"lotan-m")
	f.git.fail["move "+tree+" "+q] = "fatal: cannot move a locked working tree"

	e := wantOutcome(t, f.apply(t), tree, OutcomeKept)
	if !strings.Contains(e.Detail, "locked working tree") {
		t.Errorf("Detail %q does not carry git's reason", e.Detail)
	}
}

func TestApplyLedgerSuppressesTheExactReceiptOnly(t *testing.T) {
	f := newApplyFake(t)
	// Bead tevel-a's comment for this ref and hash was posted on an earlier
	// pass; bead tevel-b's work saves to the same ref and hash.
	shared := f.tree(t, "shared", "tevel-b", "unmerged1", false, 30*day)
	ref := hiddenRefPrefix + "sched/shared"
	// Two more beads whose trees sit at one commit.
	one := f.tree(t, "one", "tevel-one", "same0000", false, 30*day)
	two := f.tree(t, "two", "tevel-two", "same0000", true, 30*day)
	// And a tree whose receipt is already in the ledger.
	done := f.tree(t, "done", "tevel-done", "unmerged3", false, 30*day)
	doneRef := hiddenRefPrefix + "sched/done"
	writeFile(t, filepath.Join(f.git.common, ledgerFileName),
		"tevel-a "+ref+" unmerged1\ntevel-done "+doneRef+" unmerged3\n")

	got := f.apply(t)
	for _, tree := range []string{shared, one, two, done} {
		wantOutcome(t, got, tree, OutcomeRemoved)
	}
	for bead, want := range map[string]int{"tevel-b": 1, "tevel-one": 1, "tevel-two": 1, "tevel-done": 0, "tevel-a": 0} {
		if n := len(f.beads.Comments[bead]); n != want {
			t.Errorf("bead %s got %d comments, want %d", bead, n, want)
		}
	}
	text := f.beads.Comments["tevel-b"][0]
	for _, part := range []string{"lotan-sweep-saved unmerged1:", ref, shared, "git branch sched/shared " + ref} {
		if !strings.Contains(text, part) {
			t.Errorf("comment %q does not name %q", text, part)
		}
	}
	want := []string{
		"tevel-a|" + ref + "|unmerged1",
		"tevel-done|" + doneRef + "|unmerged3",
		"tevel-one|" + hiddenRefPrefix + "sched/one|same0000",
		"tevel-b|" + ref + "|unmerged1",
		"tevel-two|" + hiddenRefPrefix + "detached/lotan-two|same0000",
	}
	if got := f.ledger(t); !slices.Equal(got, want) {
		t.Errorf("ledger:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A second pass over the same saved work comments nothing again.
	again := f.tree(t, "again", "tevel-again", "unmerged4", false, 30*day)
	f.git.fail["remove "+filepath.Join(f.root, quarantinePrefix+"lotan-again")] = "fatal: busy"
	wantOutcome(t, f.apply(t), again, OutcomeKept)
	delete(f.git.fail, "remove "+filepath.Join(f.root, quarantinePrefix+"lotan-again"))
	wantOutcome(t, f.apply(t), again, OutcomeRemoved)
	if n := len(f.beads.Comments["tevel-again"]); n != 1 {
		t.Errorf("a retry over unchanged work posted %d comments, want 1", n)
	}
}

func TestApplyDropsAnExpiredRefsReceipts(t *testing.T) {
	f := newApplyFake(t)
	expired := hiddenRefPrefix + "sched/expired"
	f.git.refs[expired], f.git.refTimes[expired] = "gone0000", f.now.Add(-40*day)
	writeFile(t, filepath.Join(f.git.common, ledgerFileName), "tevel-a "+expired+" gone0000\ntevel-b refs/lotan/reaped/other x\n")

	wantOutcome(t, f.apply(t), expired, OutcomeRemoved)
	if got := f.ledger(t); !slices.Equal(got, []string{"tevel-b|refs/lotan/reaped/other|x"}) {
		t.Errorf("ledger after expiry: %v", got)
	}
}

func TestApplyKeepsARefThatMovedSinceListing(t *testing.T) {
	f := newApplyFake(t)
	expired := hiddenRefPrefix + "sched/expired"
	f.git.refs[expired], f.git.refTimes[expired] = "gone0000", f.now.Add(-40*day)
	// The ref is saved again between its listing and its deletion.
	f.git.before["delete "+expired] = func() { f.git.refs[expired] = "new00000" }

	e := wantOutcome(t, f.apply(t), expired, OutcomeKept)
	if f.git.refs[expired] != "new00000" || !strings.Contains(e.Detail, "moved") {
		t.Errorf("ref %q, entry %+v; want it kept at its new commit", f.git.refs[expired], e)
	}
}

func TestApplyCountsAPathAlreadyGoneAsRemoved(t *testing.T) {
	f := newApplyFake(t)
	tree := f.tree(t, "m", "tevel-m", f.base, false, 30*day)
	empty := filepath.Join(f.root, "lotan-empty")
	mkdir(t, empty)
	// Both vanish after classification listed them.
	f.beads.onShow = func(id string, n int) {
		if id == "tevel-m" && n == 1 {
			_ = os.RemoveAll(tree)
			_ = os.RemoveAll(empty)
		}
	}

	got := f.apply(t)
	for _, path := range []string{tree, empty} {
		if e := wantOutcome(t, got, path, OutcomeRemoved); !strings.Contains(e.Detail, "Already gone") {
			t.Errorf("%s: Detail %q", path, e.Detail)
		}
	}
}

func TestApplyReturnsALockFailure(t *testing.T) {
	f := newApplyFake(t)
	f.git.common = filepath.Join(f.root, "no-such-dir")
	if _, err := f.sweeper().Apply(); err == nil || !strings.Contains(err.Error(), "sweep lock") {
		t.Fatalf("Apply error = %v; want the lock failure", err)
	}
	if len(f.log) != 0 {
		t.Errorf("acted without the lock: %v", f.log)
	}
}

func TestApplyNeedsConfigStoreAndBeads(t *testing.T) {
	if _, err := New(Deps{}).Apply(); !errors.Is(err, errIncomplete) {
		t.Errorf("Apply error = %v, want errIncomplete", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep saves unmerged or dirty work
func TestApplySavesCommentsAndRemovesACleanUnmergedTreeAtOnce(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.tree(t, "clean", "tevel-clean", "main", true)
	head := commit(t, tree, "work.txt")
	f.closeBead("tevel-clean", time.Hour) // well inside sweep_grace_days

	e := wantOutcome(t, f.apply(t), tree, OutcomeRemoved)
	ref := hiddenRefPrefix + "sched/clean"
	if e.Reason != ReasonSavedClean || e.SavedRef != ref || e.SavedHash != head || refAt(t, f.repo, ref) != head {
		t.Fatalf("entry %+v; %s at %q, want %s", e, ref, refAt(t, f.repo, ref), head)
	}
	comments := f.beads.Comments["tevel-clean"]
	if len(comments) != 1 || !strings.Contains(comments[0], head) || !strings.Contains(comments[0], ref) {
		t.Errorf("comments %q; want one naming %s and %s", comments, head, ref)
	}
	if !absent(tree) || registered(t, f.repo, tree) || refAt(t, f.repo, "refs/heads/sched/clean") != "" {
		t.Errorf("tree or branch left behind")
	}
}

func TestApplyKeepsACleanUnmergedTreeThatGainsWorkAfterClassification(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.tree(t, "clean", "tevel-clean", "main", true)
	commit(t, tree, "work.txt")
	f.closeBead("tevel-clean", time.Hour)
	q := filepath.Join(f.root, quarantinePrefix+"lotan-clean")

	wrote := false
	runner := hookRunner{inner: f.runner, before: func(argv []string) (process.CommandResult, bool) {
		if !wrote && gitSub(argv, "rev-parse", "HEAD") && argv[2] == q {
			wrote = true
			writeFile(t, filepath.Join(q, "late.txt"), "late\n")
		}
		return process.CommandResult{}, false
	}}
	e := wantOutcome(t, f.applyWith(t, runner, f.beads), tree, OutcomeKept)
	if !wrote || absent(tree) || !registered(t, f.repo, tree) {
		t.Fatalf("tree not kept in place: wrote=%t entry=%+v", wrote, e)
	}
	if ref := refAt(t, f.repo, hiddenRefPrefix+"sched/clean"); ref != "" {
		t.Errorf("work saved under a hidden ref at %s although the tree was kept", ref)
	}
	if len(f.beads.Comments) != 0 {
		t.Errorf("commented: %v", f.beads.Comments)
	}
}
