package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// promptCfg is an out-of-repository supervisor config with prompt panes on
// and [supervisor] multiplexer set to backend ("" for none).
func promptCfg(backend string) config.Config {
	var cfg config.Config
	cfg.Supervisor.Runtime = config.DefaultSupervisorRuntime()
	cfg.Supervisor.Multiplexer = backend
	return cfg
}

// logLines collects log lines.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (l *logLines) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.lines, func(s string) bool { return strings.Contains(s, sub) })
}

func TestBuildPromptLauncherOnlyForAnExplicitMultiplexer(t *testing.T) {
	tmuxInside := map[string]string{multiplexer.EnvTmuxInside: "/tmp/tmux-1000/default,77,0"}
	for _, tc := range []struct {
		name       string
		cfg        func(home string) config.Config
		env        map[string]string
		wantOn     bool
		wantOffLog bool
	}{
		{name: "nothing configured or detected", cfg: func(string) config.Config { return promptCfg("") }, env: map[string]string{}, wantOffLog: true},
		{name: "headless backend", cfg: func(string) config.Config {
			cfg := promptCfg("")
			cfg.RepoRoot = "/repo"
			cfg.Multiplexer = config.DefaultMultiplexer()
			cfg.Multiplexer.Backend = "headless"
			return cfg
		}, env: tmuxInside, wantOffLog: true},
		{name: "inside tmux with backend auto", cfg: func(string) config.Config { return promptCfg("") }, env: tmuxInside, wantOn: true},
		{name: "user-global [multiplexer] backend outside a repository", cfg: func(home string) config.Config {
			writeUserGlobalConfig(t, home, "[multiplexer]\nbackend = \"tmux\"\n")
			return promptCfg("")
		}, env: map[string]string{}, wantOn: true},
		{name: "[supervisor] multiplexer", cfg: func(string) config.Config { return promptCfg("tmux") }, env: map[string]string{}, wantOn: true},
		{name: "disabled inside a multiplexer", cfg: func(string) config.Config {
			cfg := promptCfg("tmux")
			cfg.Supervisor.Runtime.InteractivePromptEnabled = false
			return cfg
		}, env: tmuxInside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installTmux(t) // a dial would be recorded; the build must make none
			home := fitHome(t)
			t.Setenv("HOME", home)
			var logs logLines
			l := buildPromptLauncher(tc.cfg(home), home, "sup-1", tc.env, logs.logf)
			if got := l != nil; got != tc.wantOn {
				t.Fatalf("launcher built = %v, want %v (logs %q)", got, tc.wantOn, logs.lines)
			}
			if got := logs.has("interactive prompt panes off"); got != tc.wantOffLog {
				t.Errorf("off log = %v, want %v (logs %q)", got, tc.wantOffLog, logs.lines)
			}
			if calls := tmuxRunner.(*process.RecordingRunner).Calls; len(calls) != 0 {
				t.Errorf("building the launcher ran %q", calls)
			}
		})
	}
}

// countingLauncher counts reconcile passes: the reconciler lists once per
// pass.
type countingLauncher struct {
	supervisorrun.PromptLauncher
	mu    sync.Mutex
	lists int
}

func (c *countingLauncher) List(ctx context.Context) (map[string]string, error) {
	c.mu.Lock()
	c.lists++
	c.mu.Unlock()
	return c.PromptLauncher.List(ctx)
}

func (c *countingLauncher) passes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists
}

// staticQuestions is a fixed PendingQuestionSource.
type staticQuestions []supervisorrun.PendingQuestion

func (s staticQuestions) PendingQuestions(context.Context) ([]supervisorrun.PendingQuestion, error) {
	return s, nil
}

// runPromptPass runs a fresh Runner over store until its startup prompt pass
// is done, then stops it.
func runPromptPass(t *testing.T, store *supervisorrun.Store, home string, l supervisorrun.PromptLauncher, src supervisorrun.PendingQuestionSource) {
	t.Helper()
	counter := &countingLauncher{PromptLauncher: l}
	r, err := supervisorrun.NewRunner(supervisorrun.RunnerConfig{
		SupervisorID: "sup-e2e", Runtime: config.DefaultSupervisorRuntime(),
		Driver: newScriptedHarness(), Store: store, Env: []string{"PATH=/bin", "VAULT_TOKEN=s3cret"},
		// Triage off: this pins the launcher, not the LLM's first-line triage.
		Prompts: supervisorrun.PromptConfig{Launcher: counter, Questions: src, Cwd: home, TriageTimeout: -1},
		Logf:    func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	// The startup pass has begun once it lists; it runs to completion on the
	// runner's goroutine, so it is done once Run returns.
	waitSupervisor(t, "a prompt pass", func() bool { return counter.passes() > 0 })
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not stop")
	}
}

func TestPromptPanesOnHerdrCoreEndToEnd(t *testing.T) {
	isolateSupervisorMux(t)
	fake := herdrcore.NewFakeHC()
	herdrCoreRunner = fake
	home := fitHome(t)
	t.Setenv("HOME", home)
	l := buildPromptLauncher(promptCfg("herdr-core"), home, "sup-e2e", map[string]string{}, nil)
	if l == nil {
		t.Fatal("no launcher for [supervisor] multiplexer = herdr-core")
	}
	store := supervisorrun.NewStore(home)
	q := supervisorrun.PendingQuestion{
		RepoID: "rk", RepoRoot: "/repo/one", RunID: "run-a", QuestionID: "q1",
		Question: "Ship the migration now?", Options: []string{"yes", "no"},
	}
	key := supervisorrun.QuestionPromptKey("rk", "run-a", "q1")

	runPromptPass(t, store, home, l, staticQuestions{q})
	terms := fake.Terminals()
	if len(terms) != 1 || !terms[0].Alive || terms[0].Labels[herdrcore.LabelPromptKey] != key {
		t.Fatalf("terminals = %+v, want one live terminal keyed %s", terms, key)
	}
	argv := terms[0].Argv
	if len(argv) < 3 || argv[0] != "env" || !slices.Contains(argv, "VAULT_TOKEN") || argv[slices.Index(argv, "VAULT_TOKEN")-1] != "-u" {
		t.Errorf("argv = %q, want env -u ... VAULT_TOKEN first", argv)
	}
	file := supervisorrun.PromptFilePath(home, key)
	last := argv[len(argv)-1]
	if strings.ContainsAny(last, "\n\r") || !strings.Contains(last, file) || !strings.HasPrefix(file, filepath.Join(home, ".lotan", "supervisor", "prompts")+string(filepath.Separator)) {
		t.Errorf("instruction %q does not name %s under ~/.lotan/supervisor/prompts on one line", last, file)
	}
	if raw, err := os.ReadFile(file); err != nil || !strings.Contains(string(raw), q.Question) {
		t.Errorf("prompt file lacks the question (err %v)", err)
	}
	client, err := newMultiplexer(promptCfg(""), multiplexer.BackendHerdrCore, "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if snap, err := client.Snapshot(); err != nil || len(snap.Panes) != 0 {
		t.Errorf("Snapshot = %+v, %v; the prompt terminal must not be a fleet pane", snap.Panes, err)
	}

	runPromptPass(t, store, home, l, staticQuestions{q})
	if n := len(fake.Terminals()); n != 1 {
		t.Errorf("a restart left %d terminals, want the one it adopted", n)
	}

	runPromptPass(t, store, home, l, staticQuestions{})
	if terms := fake.Terminals(); len(terms) != 0 {
		t.Errorf("terminals after the question resolved = %+v, want none", terms)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Errorf("prompt file still present after the question resolved: %v", err)
	}
}

// herdrAppScript is a recording herdr-app runner for one workspace that
// prompt launches create.
type herdrAppScript struct {
	t     *testing.T
	calls [][]string
}

func (h *herdrAppScript) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	h.t.Helper()
	h.calls = append(h.calls, argv)
	joined := strings.Join(argv, " ")
	var body string
	switch {
	case strings.Contains(joined, "workspace create"):
		body = `{"workspace":{"workspace_id":"w9"},"tab":{"tab_id":"w9:t1"},"root_pane":{"pane_id":"w9:p1"}}`
	case strings.HasSuffix(joined, "workspace list"):
		body = `{"workspaces":[{"workspace_id":"w9","label":"lotan ask","number":1}]}`
	case strings.HasSuffix(joined, "tab list --workspace w9"):
		body = `{"tabs":[{"tab_id":"w9:t1","workspace_id":"w9","label":"lotan ask","number":1}]}`
	case strings.HasSuffix(joined, "pane list --workspace w9"):
		body = `{"panes":[{"pane_id":"w9:p1","tab_id":"w9:t1","workspace_id":"w9"}]}`
	case strings.Contains(joined, "pane rename"), strings.Contains(joined, "pane run"):
		body = `{}`
	default:
		h.t.Fatalf("unexpected herdr command: %q", argv)
	}
	return process.CommandResult{Argv: argv, Stdout: `{"id":"x","result":` + body + `}`}, nil
}

func TestPromptLauncherOnHerdrAppTypesOneShortLine(t *testing.T) {
	isolateSupervisorMux(t)
	script := &herdrAppScript{t: t}
	herdrRunner = script
	t.Cleanup(func() { herdrRunner = nil })
	home := fitHome(t)
	t.Setenv("HOME", home)
	l := buildPromptLauncher(promptCfg("herdr"), home, "sup-1", map[string]string{}, nil)
	if l == nil {
		t.Fatal("no launcher for [supervisor] multiplexer = herdr")
	}
	q := &supervisorrun.PendingQuestion{RepoRoot: "/repo", RunID: "run-a", QuestionID: "q1",
		Question: strings.Repeat("Which release window\nshould we use? ", 300)}
	key := supervisorrun.QuestionPromptKey("rk", "run-a", "q1")
	pc := supervisorrun.PromptConfig{Cwd: home}
	file := supervisorrun.PromptFilePath(home, key)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(supervisorrun.BuildPromptText("sup-1", pc, q, nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	launch := supervisorrun.BuildPromptLaunch("sup-1", pc, []string{"VAULT_TOKEN=x"}, key, "lotan ask run-a", file)

	pane, err := l.Launch(context.Background(), launch)
	if err != nil || pane != "w9:p1" {
		t.Fatalf("Launch = %q, %v; want the new workspace's pane", pane, err)
	}
	var typed string
	for _, c := range script.calls {
		if i := slices.Index(c, "run"); i > 0 && c[i-1] == "pane" {
			typed = c[len(c)-1]
		}
	}
	if typed == "" || len(typed) > 4000 || strings.ContainsAny(typed, "\n\r") || strings.Contains(typed, "release window") {
		t.Errorf("typed line (%d bytes) = %q, want one line of at most 4000 bytes without the question", len(typed), typed)
	}
}

func TestPromptLauncherOnAnUngroupedMultiplexer(t *testing.T) {
	fake := multiplexer.NewFake()
	l, err := newMuxPromptLauncher(fake, multiplexer.BackendTmux, "sup-1")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before, _ := fake.Snapshot()
	pane, err := l.Launch(ctx, supervisorrun.PromptLaunch{Key: "approval:a1", Name: "lotan approval a1", Argv: []string{"pi", "x"}})
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := fake.Snapshot()
	info, ok := snap.Pane(pane)
	if !ok || len(snap.Tabs) != len(before.Tabs)+1 {
		t.Fatalf("Launch made pane %q (found %v) with %d tabs, want a pane in one new tab", pane, ok, len(snap.Tabs)-len(before.Tabs))
	}
	if tab, _ := snap.Tab(info.TabID); slices.ContainsFunc(before.Tabs, func(t multiplexer.TabInfo) bool { return t.TabID == tab.TabID }) {
		t.Errorf("the prompt pane joined an existing tab %s", tab.TabID)
	}
	if live, err := l.Live(ctx, pane); err != nil || !live {
		t.Errorf("Live = %v, %v; want live", live, err)
	}
	if err := l.Close(ctx, pane); err != nil {
		t.Fatal(err)
	}
	if live, err := l.Live(ctx, pane); err != nil || live {
		t.Errorf("Live after Close = %v, %v; want gone", live, err)
	}
	if err := l.Close(ctx, pane); err != nil {
		t.Errorf("Close of a gone pane = %v, want success", err)
	}
	if _, err := l.List(ctx); !errors.Is(err, supervisorrun.ErrPromptListUnsupported) {
		t.Errorf("List = %v, want ErrPromptListUnsupported", err)
	}
}

func TestPendingQuestionsFromLocalBoardsAndHubClients(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	opts := questionOptions(repo)
	t.Setenv("LOTAN_RUN", "worker-run")
	for _, args := range [][]string{
		{"--question", "Ship it?", "--option", "yes", "--option", "no", "--admin-only", "--no-wait"},
		{"--scheduler", "--question", "Pause the fleet?", "--no-wait"},
	} {
		var out, errOut bytes.Buffer
		if code := runAskSubcommand(args, opts, &out, &errOut); code != exitOK {
			t.Fatalf("ask %q = %d: %s", args, code, errOut.String())
		}
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	hub := newFakeHub(t)
	hub.states["c9"] = &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
		Questions: []*hubpb.QuestionView{{Run: "run-r", QuestionId: "qr", Question: "Remote?", Options: []string{"a"}, AdminOnly: true}},
	}}}
	src := &prodPendingQuestions{hub: hub.client(), targets: staticTargets{
		{RepoRoot: repo, RepoKey: "rk", Local: true, Config: cfg},
		{RepoRoot: "/remote/repo", ClientID: "c9"},
	}}
	got, err := src.PendingQuestions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byRun := map[string]supervisorrun.PendingQuestion{}
	for _, q := range got {
		byRun[q.RunID] = q
	}
	if q := byRun["worker-run"]; len(got) != 3 || q.RepoRoot != repo || q.RepoID != "rk" || q.Question != "Ship it?" || !slices.Equal(q.Options, []string{"yes", "no"}) || !q.AdminOnly {
		t.Fatalf("questions = %+v, want the worker (AdminOnly=true), scheduler and remote ones", got)
	}
	if q := byRun[config.SchedulerRunID]; q.RepoRoot != repo || q.Question != "Pause the fleet?" || q.AdminOnly {
		t.Errorf("scheduler question = %+v, want AdminOnly=false", q)
	}
	if q := byRun["run-r"]; q.ClientID != "c9" || q.RepoRoot != "" || q.RepoID != "c9" || q.QuestionID != "qr" || !q.AdminOnly {
		t.Errorf("remote question = %+v, want AdminOnly=true", q)
	}

	var logs logLines
	failing := &prodPendingQuestions{hub: hub.client(), logf: logs.logf, targets: staticTargets{
		{RepoRoot: "/remote/gone", ClientID: "missing"},
		{RepoRoot: "/remote/nohub"},
	}}
	if qs, err := failing.PendingQuestions(context.Background()); err == nil {
		t.Errorf("every target failing = %+v, nil; want an error", qs)
	}
}

func TestPartialPendingQuestionsFailureDoesNotDropUnreadClientQuestion(t *testing.T) {
	hub := newFakeHub(t)
	hub.states["c-ok"] = &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
		Questions: []*hubpb.QuestionView{{Run: "run-ok", QuestionId: "q-ok", Question: "Proceed?"}},
	}}}
	var logs logLines
	src := &prodPendingQuestions{hub: hub.client(), logf: logs.logf, targets: staticTargets{
		{RepoRoot: "/remote/ok", ClientID: "c-ok"},
		{RepoRoot: "/remote/down", ClientID: "c-down"},
	}}
	qs, err := src.PendingQuestions(context.Background())
	if len(qs) != 1 || qs[0].QuestionID != "q-ok" {
		t.Fatalf("questions = %+v, want [q-ok]", qs)
	}
	var partial *supervisorrun.PartialPendingQuestionsError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want *supervisorrun.PartialPendingQuestionsError", err)
	}
	if !slices.Equal(partial.UnreadableRepoIDs, []string{"c-down"}) {
		t.Fatalf("UnreadableRepoIDs = %q, want [c-down]", partial.UnreadableRepoIDs)
	}
}

func TestRemoteClientRepoNamePlumbsToPendingQuestion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(home)
	hub := newFakeHub(t)
	hub.clients = []*hubpb.ClientInfo{
		{
			ClientId:  "c-named",
			Status:    hubpb.ClientStatus_CLIENT_STATUS_LIVE,
			RepoKey:   "rk-named",
			RepoName:  "tehomio/tevel",
			HubRepoId: "hub-id-1",
		},
		{
			ClientId:  "c-hubid",
			Status:    hubpb.ClientStatus_CLIENT_STATUS_LIVE,
			RepoKey:   "rk-hubid",
			HubRepoId: "tehomio/fallback",
		},
	}
	hub.states["c-named"] = &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
		Questions: []*hubpb.QuestionView{{Run: "run-1", QuestionId: "q-1", Question: "Named?"}},
	}}}
	hub.states["c-hubid"] = &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
		Questions: []*hubpb.QuestionView{{Run: "run-2", QuestionId: "q-2", Question: "Fallback?"}},
	}}}

	resolver := &supervisorTargetResolver{
		home:   home,
		hub:    hub.client(),
		inRepo: func(options) bool { return false },
	}
	src := &prodPendingQuestions{hub: hub.client(), targets: resolver}
	qs, err := src.PendingQuestions(context.Background())
	if err != nil {
		t.Fatalf("PendingQuestions: %v", err)
	}
	if len(qs) != 2 {
		t.Fatalf("len(qs) = %d, want 2", len(qs))
	}
	byID := map[string]supervisorrun.PendingQuestion{}
	for _, q := range qs {
		byID[q.QuestionID] = q
	}
	if q1 := byID["q-1"]; q1.RepoName != "tehomio/tevel" || q1.ClientID != "c-named" || q1.RepoRoot != "" {
		t.Fatalf("q-1 = %+v, want RepoName=tehomio/tevel, ClientID=c-named, RepoRoot=\"\"", q1)
	}
	if q2 := byID["q-2"]; q2.RepoName != "tehomio/fallback" || q2.ClientID != "c-hubid" || q2.RepoRoot != "" {
		t.Fatalf("q-2 = %+v, want RepoName=tehomio/fallback, ClientID=c-hubid, RepoRoot=\"\"", q2)
	}
}
