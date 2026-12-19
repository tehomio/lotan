package supervisorrun

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// fakePane is one pane the fakeLauncher opened or was seeded with.
type fakePane struct {
	key  string
	live bool
}

// fakeLauncher is an in-memory PromptLauncher. List reports every pane it
// holds, finished ones included, unless noList is set.
type fakeLauncher struct {
	mu       sync.Mutex
	n        int
	panes    map[string]*fakePane
	launches []PromptLaunch // every attempt, failed ones included
	closed   []string
	lists    int
	noList   bool
	dead     bool  // launched panes are finished at once
	err      error // every Launch fails
}

func newFakeLauncher() *fakeLauncher { return &fakeLauncher{panes: map[string]*fakePane{}} }

func (f *fakeLauncher) Launch(_ context.Context, p PromptLaunch) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launches = append(f.launches, p)
	if f.err != nil {
		return "", f.err
	}
	f.n++
	id := fmt.Sprintf("pane-%d", f.n)
	f.panes[id] = &fakePane{key: p.Key, live: !f.dead}
	return id, nil
}

func (f *fakeLauncher) Live(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.panes[id]
	return p != nil && p.live, nil
}

func (f *fakeLauncher) Close(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.panes, id)
	f.closed = append(f.closed, id)
	return nil
}

func (f *fakeLauncher) List(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.noList {
		return nil, ErrPromptListUnsupported
	}
	out := map[string]string{}
	for id, p := range f.panes {
		out[p.key] = id
	}
	return out, nil
}

func (f *fakeLauncher) seed(id, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panes[id] = &fakePane{key: key, live: true}
}

func (f *fakeLauncher) snapshot() (launches []PromptLaunch, closed []string, open map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	open = map[string]string{}
	for id, p := range f.panes {
		open[id] = p.key
	}
	return slices.Clone(f.launches), slices.Clone(f.closed), open
}

func (f *fakeLauncher) passes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// fakeQuestions is a settable PendingQuestionSource.
type fakeQuestions struct {
	mu    sync.Mutex
	qs    []PendingQuestion
	err   error
	calls int
}

func (s *fakeQuestions) set(err error, qs ...PendingQuestion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qs, s.err = qs, err
}

func (s *fakeQuestions) PendingQuestions(context.Context) ([]PendingQuestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return slices.Clone(s.qs), s.err
}

// promptRig runs a Runner with prompt panes on a shared store and clock.
type promptRig struct {
	*rig
	home string
	l    *fakeLauncher
	src  *fakeQuestions
	stop func()
}

func newPromptRig(t *testing.T) *promptRig {
	t.Helper()
	home := testHome(t)
	return &promptRig{rig: &rig{t: t, clock: newFakeClock(), store: NewStore(home)}, home: home, l: newFakeLauncher(), src: &fakeQuestions{}}
}

// start runs a fresh Runner (a restart, after the first) on the rig's store
// and waits for its startup pass.
func (g *promptRig) start() {
	g.t.Helper()
	if g.stop != nil {
		g.stop()
	}
	g.drv = newFakeDriver()
	before := g.l.passes()
	r, err := NewRunner(RunnerConfig{
		SupervisorID: "host:default", Runtime: config.DefaultSupervisorRuntime(),
		Driver: g.drv, Store: g.store, Clock: g.clock,
		Env:     []string{"PATH=/bin", "LOTAN_HUB_TOKEN=x"},
		Prompts: PromptConfig{Launcher: g.l, Questions: g.src, Cwd: g.home},
	})
	if err != nil {
		g.t.Fatal(err)
	}
	g.runner = r
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	g.stop = func() {
		cancel()
		if err := mustReceive(g.t, done, "runner exit"); err != nil {
			g.t.Errorf("Run = %v", err)
		}
		g.stop = nil
	}
	g.t.Cleanup(func() {
		if g.stop != nil {
			g.stop()
		}
	})
	g.awaitPass(before)
}

// awaitPass waits for a reconcile pass after the before-th to start, then
// for the orchestrator to finish it.
func (g *promptRig) awaitPass(before int) {
	g.t.Helper()
	eventually(g.t, "a prompt pass", func() bool { return g.l.passes() > before })
	g.sync()
}

func (g *promptRig) tick() {
	g.t.Helper()
	before := g.l.passes()
	g.clock.waitFor(PromptReconcileInterval)
	g.clock.Advance(PromptReconcileInterval)
	g.awaitPass(before)
}

func (g *promptRig) send(in Input) {
	g.t.Helper()
	before := g.l.passes()
	if err := g.runner.Send(context.Background(), in); err != nil {
		g.t.Fatal(err)
	}
	g.awaitPass(before)
}

func (g *promptRig) launchKeys() []string {
	launches, _, _ := g.l.snapshot()
	var keys []string
	for _, p := range launches {
		keys = append(keys, p.Key)
	}
	return keys
}

func (g *promptRig) seedApproval(a ApprovalRecord) {
	g.t.Helper()
	if _, err := g.store.Update(func(s *RuntimeState) { s.PendingApprovals = append(s.PendingApprovals, a) }); err != nil {
		g.t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

var (
	q1 = PendingQuestion{RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-a", QuestionID: "q1", Question: "Ship the migration now?", Options: []string{"yes", "no"}}
	q2 = PendingQuestion{RepoID: "c9", ClientID: "c9", RunID: config.SchedulerRunID, QuestionID: "q2", Question: "Which deploy window?"}
	a1 = ApprovalRecord{ID: "a1", Kind: "deploy", Repo: "/repo/one", Summary: "Deploy api to prod", Details: "restarts 3 pods"}
)

func TestPromptPanesLaunchOncePerPendingItemAndSurviveRestart(t *testing.T) {
	g := newPromptRig(t)
	g.src.set(nil, q1, q2)
	g.seedApproval(a1)
	g.start()

	k1, k2, ka := QuestionPromptKey("r1", "run-a", "q1"), QuestionPromptKey("c9", config.SchedulerRunID, "q2"), ApprovalPromptKey("a1")
	want := slices.Sorted(slices.Values([]string{ka, k1, k2}))
	if got := g.launchKeys(); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("launched keys = %q, want %q", got, want)
	}
	if recs := g.state().PromptPanes; !slices.Equal(slices.Sorted(maps.Keys(recs)), want) {
		t.Fatalf("records = %+v, want one per key", recs)
	}
	if m := mode(t, PromptFileDir(g.home)); m != 0o700 {
		t.Fatalf("prompt dir mode = %o, want 700", m)
	}
	launches, _, _ := g.l.snapshot()
	texts := map[string]string{k1: q1.Question, k2: q2.Question, ka: a1.Summary}
	for _, p := range launches {
		if p.PromptFile != PromptFilePath(g.home, p.Key) {
			t.Errorf("%s: prompt file %q", p.Key, p.PromptFile)
		}
		if m := mode(t, p.PromptFile); m != 0o600 {
			t.Errorf("%s: prompt file mode = %o, want 600", p.Key, m)
		}
		raw, err := os.ReadFile(p.PromptFile)
		if err != nil || !strings.Contains(string(raw), texts[p.Key]) {
			t.Errorf("%s: prompt file lacks the item text (err %v)", p.Key, err)
		}
		for i, a := range p.Argv {
			if len(a) > 512 || strings.IndexFunc(a, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				t.Errorf("%s: argv[%d] is not a short single line: %q", p.Key, i, a)
			}
		}
	}

	g.tick()
	g.tick()
	if n := len(g.launchKeys()); n != 3 {
		t.Fatalf("launches after ticks = %d, want 3", n)
	}

	// A restart on the same state adds nothing, and adopts a labelled pane
	// it finds for an untracked pending item instead of launching one.
	q3 := PendingQuestion{RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-b", QuestionID: "q3", Question: "Retry?"}
	k3 := QuestionPromptKey("r1", "run-b", "q3")
	g.src.set(nil, q1, q2, q3)
	g.l.seed("pane-x", k3)
	g.start()
	if n := len(g.launchKeys()); n != 3 {
		t.Fatalf("launches after restart = %d, want 3", n)
	}
	if rec := g.state().PromptPanes[k3]; rec.PaneID != "pane-x" {
		t.Fatalf("q3 record = %+v, want the listed pane adopted", rec)
	}
	if !exists(PromptFilePath(g.home, k3)) {
		t.Fatal("the adopted pane has no prompt file")
	}
}

func TestPromptPaneClosesWhenItsItemResolves(t *testing.T) {
	g := newPromptRig(t)
	g.l.noList = true
	g.src.set(nil, q1, q2)
	g.seedApproval(a1)
	g.start()
	recs := g.state().PromptPanes
	k1, ka := QuestionPromptKey("r1", "run-a", "q1"), ApprovalPromptKey("a1")

	// A decided card closes its pane at once, with no tick.
	g.send(Input{Kind: InputApproval, ApprovalID: "a1", Decision: "approve"})
	_, closed, _ := g.l.snapshot()
	if !slices.Contains(closed, recs[ka].PaneID) || exists(PromptFilePath(g.home, ka)) {
		t.Fatalf("approval pane %s not closed with its file (closed %q)", recs[ka].PaneID, closed)
	}

	// A question the source no longer reports closes on the next tick, even
	// when its prompt file is already gone.
	if err := os.Remove(PromptFilePath(g.home, k1)); err != nil {
		t.Fatal(err)
	}
	g.src.set(nil, q2)
	g.tick()
	_, closed, _ = g.l.snapshot()
	if !slices.Contains(closed, recs[k1].PaneID) {
		t.Fatalf("question pane %s not closed (closed %q)", recs[k1].PaneID, closed)
	}
	if left := g.state().PromptPanes; len(left) != 1 || left[QuestionPromptKey("c9", config.SchedulerRunID, "q2")].PaneID == "" {
		t.Fatalf("records = %+v, want only q2", left)
	}
}

func TestPromptPaneRespawnIsCappedAndCountsFailedLaunches(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*fakeLauncher)
	}{
		{"dead pane", func(l *fakeLauncher) { l.dead = true }},
		{"failed launch", func(l *fakeLauncher) { l.err = errors.New("hc: \x1b[31mno session") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newPromptRig(t)
			tc.set(g.l)
			g.src.set(nil, q1)
			g.start()
			for range MaxPromptSpawns + 1 {
				g.tick()
			}
			launches, closed, open := g.l.snapshot()
			rec := g.state().PromptPanes[QuestionPromptKey("r1", "run-a", "q1")]
			if len(launches) != MaxPromptSpawns || !rec.GaveUp || rec.Spawns != MaxPromptSpawns {
				t.Fatalf("launches = %d, record = %+v; want %d attempts then given up", len(launches), rec, MaxPromptSpawns)
			}
			if len(open) != 0 || (g.l.err == nil && len(closed) != MaxPromptSpawns) {
				t.Fatalf("dead panes left open = %v (closed %q)", open, closed)
			}
		})
	}
}

func TestPromptQuestionSourceErrorKeepsQuestionPanes(t *testing.T) {
	g := newPromptRig(t)
	g.src.set(nil, q1)
	g.seedApproval(a1)
	g.start()
	k1 := QuestionPromptKey("r1", "run-a", "q1")

	g.src.set(errors.New("hub down"))
	g.tick()
	g.send(Input{Kind: InputApproval, ApprovalID: "a1", Decision: "reject"})
	_, _, open := g.l.snapshot()
	if !slices.Equal(slices.Collect(maps.Values(open)), []string{k1}) {
		t.Fatalf("open panes = %v, want only the question pane", open)
	}
	if !exists(PromptFilePath(g.home, k1)) {
		t.Fatal("question prompt file removed while the source was failing")
	}
}

func TestPromptPassSweepsStrayPromptFiles(t *testing.T) {
	g := newPromptRig(t)
	dir := PromptFileDir(g.home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(dir, "0123456789abcdef.md")
	if err := os.WriteFile(stray, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.src.set(nil, q1)
	g.start()
	if exists(stray) {
		t.Fatal("stray prompt file survived a pass")
	}
	if !exists(PromptFilePath(g.home, QuestionPromptKey("r1", "run-a", "q1"))) {
		t.Fatal("tracked prompt file was swept")
	}
}

func TestNilPromptLauncherDisablesPromptPanes(t *testing.T) {
	src := &fakeQuestions{}
	src.set(nil, q1)
	g := newRig(t, func(c *RunnerConfig) { c.Prompts = PromptConfig{Questions: src} })
	g.prompt() // bootstrap
	g.sync()
	g.clock.mu.Lock()
	ticker := g.clock.hasLocked(PromptReconcileInterval)
	g.clock.mu.Unlock()
	src.mu.Lock()
	calls := src.calls
	src.mu.Unlock()
	if ticker || calls != 0 || exists(PromptFileDir(g.store.home)) {
		t.Fatalf("prompt panes ran without a launcher: ticker=%v source calls=%d", ticker, calls)
	}
}
