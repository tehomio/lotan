package supervisorrun

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// promptRig runs a Runner with prompt panes on a shared store and clock.
type promptRig struct {
	*rig
	home     string
	l        *fakeLauncher
	src      *fakeQuestions
	answerer *fakeAnswerer
	stop     func()
	// triage turns on the LLM's first-line question triage; off, every
	// question opens its pane at once.
	triage bool
	// startErr fails the harness's first start in the next Runner.
	startErr error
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
	if g.startErr != nil {
		g.drv.failStart(1, g.startErr)
	}
	triage := time.Duration(-1)
	if g.triage {
		triage = 0 // the default bound
	}
	before := g.l.passes()
	r, err := NewRunner(RunnerConfig{
		SupervisorID: "host:default", Runtime: config.DefaultSupervisorRuntime(),
		Driver: g.drv, Store: g.store, Clock: g.clock,
		Env:     []string{"PATH=/bin", "LOTAN_HUB_TOKEN=x"},
		Prompts: PromptConfig{Launcher: g.l, Questions: g.src, Answerer: g.answerer, Cwd: g.home, TriageTimeout: triage},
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

func TestNilPromptLauncherPollsQuestionsOnlyForTriage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prompts func(*fakeQuestions) PromptConfig
	}{
		{"no question source", func(*fakeQuestions) PromptConfig { return PromptConfig{} }},
		{"question triage off", func(src *fakeQuestions) PromptConfig { return PromptConfig{Questions: src, TriageTimeout: -1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &fakeQuestions{}
			src.set(nil, q1)
			home := testHome(t)
			store := NewStore(home)
			// An overdue triaging record: its fail-open proves a tick ran.
			if _, err := store.Update(func(s *RuntimeState) {
				s.Escalations = []EscalationRecord{{ID: "esc-t", Kind: "epic-wedged", Summary: "s", Disposition: EscalationDispositionTriaging,
					TriageDeadlineAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}
			}); err != nil {
				t.Fatal(err)
			}
			g := &rig{t: t, clock: newFakeClock(), drv: newFakeDriver(), store: store, done: make(chan error, 1)}
			g.start(func(c *RunnerConfig) { c.Prompts = tc.prompts(src) })
			g.prompt() // bootstrap
			g.clock.waitFor(PromptReconcileInterval)
			g.clock.Advance(PromptReconcileInterval)
			eventually(t, "the reconcile tick", func() bool {
				s, err := store.Load()
				return err == nil && len(s.Escalations) == 1 && s.Escalations[0].NeedsDecision()
			})
			g.sync()
			src.mu.Lock()
			calls := src.calls
			src.mu.Unlock()
			if calls != 0 || exists(PromptFileDir(home)) {
				t.Fatalf("prompt reconciler ran without a launcher or triage: source calls=%d", calls)
			}
		})
	}
}

func TestPartialPendingQuestionsFailureDoesNotDropUnreadClientQuestion(t *testing.T) {
	g := newPromptRig(t)
	g.src.set(nil, q1, q2)
	g.start()

	k1 := QuestionPromptKey(q1.RepoID, q1.RunID, q1.QuestionID)
	k2 := QuestionPromptKey(q2.RepoID, q2.RunID, q2.QuestionID)
	st := g.state()
	if len(st.PromptPanes) != 2 || len(st.Escalations) != 2 {
		t.Fatalf("initial state: prompt_panes=%d escalations=%d, want 2 each", len(st.PromptPanes), len(st.Escalations))
	}
	pane2 := st.PromptPanes[k2].PaneID
	esc2 := st.PromptPanes[k2].EscalationID

	// Next pass: r1 was read and q1 is answered (absent), while c9 failed to read.
	g.src.set(&PartialPendingQuestionsError{
		UnreadableRepoIDs: []string{q2.RepoID},
		Err:               errors.New("c9: connection refused"),
	})
	g.tick()

	st = g.state()
	if _, ok := st.PromptPanes[k1]; ok {
		t.Fatalf("answered readable question %s was not dropped", k1)
	}
	rec2, ok := st.PromptPanes[k2]
	if !ok || rec2.PaneID != pane2 || rec2.EscalationID != esc2 {
		t.Fatalf("unread client question %s was dropped or altered: %+v (want pane=%s esc=%s)", k2, rec2, pane2, esc2)
	}
	if len(st.Escalations) != 1 || st.Escalations[0].ID != esc2 {
		t.Fatalf("escalations = %+v, want only unread client escalation %s preserved", st.Escalations, esc2)
	}
}

func TestPushedQuestionKeptWhenClientIDUnreadableUnderDifferentRepoID(t *testing.T) {
	g := newPromptRig(t)
	g.src.set(&PartialPendingQuestionsError{
		UnreadableRepoIDs: []string{"c9"},
		Err:               errors.New("c9: connection refused"),
	})
	g.start()

	// Push a worker-question wake whose repo_key ("acme/app") differs from
	// UnreadableRepoIDs ("c9"), while client_id is "c9".
	e := supervisorflows.WakeException{
		Kind:     QuestionWakeKind,
		Severity: supervisorflows.WakeActionable,
		Repo:     "acme/app",
		Target:   "q-push",
		Summary:  "Approve deploy?",
		Facts: map[string]any{
			"repo_key":    "acme/app",
			"client_id":   "c9",
			"run":         "run-9",
			"bead":        "b-9",
			"question_id": "q-push",
			"question":    "Approve deploy?",
		},
	}.Normalize(QuestionWakeFlow, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
		t.Fatal(err)
	}
	// Wait for the pushed question to be recorded, then tick twice so pq.fresh
	// becomes false and the fallback relies on unreadableRepos[pq.q.ClientID].
	key := QuestionPromptKey("acme/app", "run-9", "q-push")
	eventually(t, "pushed question tracked", func() bool {
		_, ok := g.state().PromptPanes[key]
		return ok
	})
	g.tick()
	g.tick()

	st := g.state()
	if _, ok := st.PromptPanes[key]; !ok {
		t.Fatalf("pushed question %s was dropped despite unreadable client_id c9; prompt_panes=%+v", key, st.PromptPanes)
	}
}

func TestPromptPanesDeterministicAutoAnswerAndHumanEscalation(t *testing.T) {
	g := newPromptRig(t)
	g.answerer = &fakeAnswerer{src: g.src}

	qCI := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-ci", QuestionID: "q-ci",
		Question: "All CI checks and tests are green and verified. Proceed?",
	}
	qSync := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-sync", QuestionID: "q-sync",
		Question: "Branch is behind origin/main. Should I rebase or merge?",
	}
	qDeploy := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-deploy", QuestionID: "q-deploy",
		Question: "All CI checks are green. Should I deploy to production now?",
	}
	qSecret := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-secret", QuestionID: "q-secret",
		Question: "CI passed green. Should I rotate the Vault secret token?",
	}
	qProduct := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-prod", QuestionID: "q-prod",
		Question: "CI checks are green. Which product behavior do you prefer?",
	}
	qAdmin := PendingQuestion{
		RepoID: "r1", RepoRoot: "/repo/one", RunID: "run-admin", QuestionID: "q-admin",
		Question:  "All CI checks are green and verified. Proceed?",
		AdminOnly: true,
	}

	g.src.set(nil, qCI, qSync, qDeploy, qSecret, qProduct, qAdmin)
	g.start()

	// Safe mechanical questions were answered deterministically with no pane or escalation.
	answers := g.answerer.snapshot()
	if len(answers) != 2 {
		t.Fatalf("auto-answers = %+v, want 2 (q-ci and q-sync)", answers)
	}
	answeredByID := map[string]string{}
	for _, a := range answers {
		answeredByID[a.Question.QuestionID] = a.Answer
	}
	if _, ok := answeredByID["q-ci"]; !ok {
		t.Errorf("q-ci was not auto-answered: %+v", answers)
	}
	if ans, ok := answeredByID["q-sync"]; !ok || !strings.Contains(strings.ToLower(ans), "merge-only") {
		t.Errorf("q-sync auto-answer = %q (ok=%v), want merge-only policy reply", ans, ok)
	}

	// Human-only questions (deploy, secret, product choice, admin-only) escalated to operator panes.
	wantPanes := []string{
		QuestionPromptKey("r1", "run-admin", "q-admin"),
		QuestionPromptKey("r1", "run-deploy", "q-deploy"),
		QuestionPromptKey("r1", "run-prod", "q-prod"),
		QuestionPromptKey("r1", "run-secret", "q-secret"),
	}
	gotPanes := g.launchKeys()
	slices.Sort(gotPanes)
	if !slices.Equal(gotPanes, wantPanes) {
		t.Fatalf("launched operator panes = %v, want %v", gotPanes, wantPanes)
	}
}

func TestPromptPanesAutoAnswerFailureAndRepeatFallThroughToOperator(t *testing.T) {
	t.Run("answer error falls through immediately", func(t *testing.T) {
		g := newPromptRig(t)
		g.answerer = &fakeAnswerer{src: g.src, err: errors.New("hub refused")}
		q := PendingQuestion{
			RepoID: "r1", ClientID: "c1", RunID: "run-1", QuestionID: "q-err",
			Question: "All CI checks are green and verified. Proceed?",
		}
		g.src.set(nil, q)
		g.start()

		if len(g.answerer.snapshot()) != 1 {
			t.Fatalf("answer attempts = %d, want 1", len(g.answerer.snapshot()))
		}
		wantKey := QuestionPromptKey("r1", "run-1", "q-err")
		if got := g.launchKeys(); !slices.Equal(got, []string{wantKey}) {
			t.Fatalf("launched panes = %v, want [%s]", got, wantKey)
		}
	})

	t.Run("still-pending question after auto-answer falls through on next pass without looping", func(t *testing.T) {
		g := newPromptRig(t)
		g.answerer = &fakeAnswerer{src: g.src, keep: true}
		q := PendingQuestion{
			RepoID: "r1", ClientID: "c1", RunID: "run-2", QuestionID: "q-stale",
			Question: "All CI checks are green and verified. Proceed?",
		}
		g.src.set(nil, q)
		g.start()

		if len(g.answerer.snapshot()) != 1 {
			t.Fatalf("first pass answer attempts = %d, want 1", len(g.answerer.snapshot()))
		}
		if len(g.launchKeys()) != 0 {
			t.Fatalf("first pass should not launch pane, got %v", g.launchKeys())
		}

		// Question is still pending on the next pass: must not loop answering, must hand to operator.
		g.tick()
		if len(g.answerer.snapshot()) != 1 {
			t.Fatalf("second pass should not retry auto-answer, got %d attempts", len(g.answerer.snapshot()))
		}
		wantKey := QuestionPromptKey("r1", "run-2", "q-stale")
		if got := g.launchKeys(); !slices.Equal(got, []string{wantKey}) {
			t.Fatalf("second pass launched panes = %v, want [%s]", got, wantKey)
		}
	})

	t.Run("re-asks under new question ids cap per run and rule then escalate", func(t *testing.T) {
		g := newPromptRig(t)
		g.answerer = &fakeAnswerer{src: g.src}
		ask := func(id string) PendingQuestion {
			return PendingQuestion{
				RepoID: "r1", ClientID: "c1", RunID: "run-cap", QuestionID: id,
				Question: "All CI checks are green and verified. Proceed?",
			}
		}

		g.src.set(nil, ask("q-1"))
		g.start()
		g.src.set(nil, ask("q-2"))
		g.tick()
		if got := len(g.answerer.snapshot()); got != MaxAutoAnswersPerRunRule {
			t.Fatalf("auto-answers after %d distinct ids = %d, want %d", MaxAutoAnswersPerRunRule, got, MaxAutoAnswersPerRunRule)
		}
		if len(g.launchKeys()) != 0 {
			t.Fatalf("unexpected operator panes within cap: %v", g.launchKeys())
		}

		// Third re-ask for the same run+rule must escalate to the operator.
		g.src.set(nil, ask("q-3"))
		g.tick()
		if got := len(g.answerer.snapshot()); got != MaxAutoAnswersPerRunRule {
			t.Fatalf("auto-answers exceeded cap: got %d, want %d", got, MaxAutoAnswersPerRunRule)
		}
		wantKey := QuestionPromptKey("r1", "run-cap", "q-3")
		if got := g.launchKeys(); !slices.Equal(got, []string{wantKey}) {
			t.Fatalf("launched panes after cap = %v, want [%s]", got, wantKey)
		}
	})
}
