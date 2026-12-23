package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/update"
)

// holdLoopLock takes the election lock of stateDir for the rest of the test,
// as a running conductor does.
func holdLoopLock(t *testing.T, stateDir string) {
	t.Helper()
	e, err := election.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if won, err := e.TryAcquire(); err != nil || !won {
		t.Fatalf("TryAcquire = %v, %v", won, err)
	}
	t.Cleanup(func() { _ = e.Release() })
}

func TestSelfReleaseConductorsDiscoversLiveLoopsAndTheirExhaustedRuns(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)

	// A registered repository whose loop is running and has an exhausted run.
	liveRoot, liveKey := registeredRepo(t, "")
	liveCfg, err := config.Load(liveRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	holdLoopLock(t, liveCfg.StateDir)
	lifecycleRecord(t, liveCfg.StateDir, "run-x", events.RunAdopted, map[string]any{"pane_id": ""})
	lifecycleRecord(t, liveCfg.StateDir, "run-x", events.RunExhausted, map[string]any{"reason": "out of budget"})

	// A registered repository with no running loop is not a conductor.
	registeredRepo(t, "")

	// The repository the supervisor itself runs in counts too.
	currentRoot := t.TempDir()
	current := config.DefaultConfig(currentRoot)
	current.StateDir = t.TempDir()
	holdLoopLock(t, current.StateDir)

	host := localReleaseHost{home: home, current: current}
	got, err := host.Conductors(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byRepo := map[string]supervisorflows.SelfReleaseConductor{}
	for _, c := range got {
		byRepo[c.Repo] = c
	}
	if len(got) != 2 {
		t.Fatalf("conductors = %+v, want the live registered repository and the current one", got)
	}
	live := byRepo[liveRoot]
	if live.PID != os.Getpid() || live.ClientID != liveKey || !slices.Equal(live.WaitingRuns, []string{"run-x"}) {
		t.Errorf("live conductor = %+v, want pid %d, client %s and waiting run run-x", live, os.Getpid(), liveKey)
	}
	if cur := byRepo[currentRoot]; cur.PID != os.Getpid() || len(cur.WaitingRuns) != 0 {
		t.Errorf("current conductor = %+v, want pid %d and nothing waiting", cur, os.Getpid())
	}
}

func TestSelfReleaseConductorsAreNoneWhenNoLoopRuns(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	registeredRepo(t, "")
	current := config.DefaultConfig(t.TempDir())
	current.StateDir = t.TempDir()

	got, err := localReleaseHost{home: home, current: current}.Conductors(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("conductors = %+v, %v; want none", got, err)
	}
}

func selfReleaseApprovalHarness(t *testing.T) (*supervisorflows.SelfReleaseFlow, *supervisorflows.FakeSelfRelease, *supervisorrun.Store, supervisorflows.Env) {
	t.Helper()
	st := supervisorrun.NewStore(adapterHome(t))
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Supervisor.SelfRelease = config.DefaultSupervisorSelfRelease()
	cfg.Supervisor.SelfRelease.Enabled = true
	cfg.Supervisor.SelfRelease.RequireApproval = true

	flow := newSelfReleaseFlowWithStore(cfg, st)
	fake := &supervisorflows.FakeSelfRelease{
		SHA:     "cccccccccccccccccccccccccccccccccccccccc",
		TagList: []supervisorflows.SelfReleaseTag{{Name: "v1.2.3", SHA: "old"}},
		Runs:    []supervisorflows.ReleaseRunStatus{{State: supervisorflows.ReleaseRunPending}},
	}
	flow.Git, flow.CI, flow.Host = fake, fake, fake
	flow.Sleep = func(context.Context, time.Duration) error { return nil }
	flow.Timeout = time.Millisecond
	env := supervisorflows.Env{
		Config: cfg.Supervisor, Now: time.Now().UTC(), Trigger: supervisorflows.TriggerExplicit,
		Forge: supervisorforge.NewFakeClient(), RepoRoot: "/src", Relay: noRelay{},
	}
	return flow, fake, st, env
}

func TestSelfReleasePublishesApprovalCardAndProceedsOnceApprovedInStore(t *testing.T) {
	flow, fake, st, env := selfReleaseApprovalHarness(t)
	ctx := context.Background()

	if wakes, err := flow.Tick(ctx, env); err != nil || len(wakes) != 0 {
		t.Fatalf("first tick: wakes=%+v err=%v", wakes, err)
	}
	if got := flow.Last().Outcome; got != supervisorflows.SelfReleaseAwaitingApproval {
		t.Fatalf("outcome = %q, want awaiting-approval", got)
	}
	state, err := st.Load()
	if err != nil || len(state.PendingApprovals) != 1 || state.PendingApprovals[0].Kind != "self_release" {
		t.Fatalf("pending approvals = %+v, %v; want one self_release card in the store", state.PendingApprovals, err)
	}
	card := state.PendingApprovals[0]
	if slices.ContainsFunc(fake.Calls, func(c string) bool { return strings.HasPrefix(c, "tag ") }) {
		t.Fatalf("calls = %v: a tag was cut before the approval", fake.Calls)
	}

	approvals := supervisorrun.NewApprovalStore(st, nil)
	if err := approvals.Resolve(ctx, card.ID, supervisorflows.DeployApproved, "approved by the operator"); err != nil {
		t.Fatal(err)
	}
	_, _ = flow.Tick(ctx, env) // the release wait runs out; the tag is what proves the approval was honoured
	if !slices.ContainsFunc(fake.Calls, func(c string) bool { return strings.HasPrefix(c, "tag ") }) {
		t.Fatalf("calls = %v, want the release tagged once the card is approved in the store", fake.Calls)
	}
}

func TestSelfReleaseRejectionInStoreStopsTheRelease(t *testing.T) {
	flow, fake, st, env := selfReleaseApprovalHarness(t)
	ctx := context.Background()
	if _, err := flow.Tick(ctx, env); err != nil {
		t.Fatal(err)
	}
	state, err := st.Load()
	if err != nil || len(state.PendingApprovals) != 1 {
		t.Fatalf("pending approvals = %+v, %v", state.PendingApprovals, err)
	}
	if err := supervisorrun.NewApprovalStore(st, nil).Resolve(ctx, state.PendingApprovals[0].ID, supervisorflows.DeployRejected, "not now"); err != nil {
		t.Fatal(err)
	}
	if wakes, err := flow.Tick(ctx, env); err != nil || len(wakes) != 0 {
		t.Fatalf("tick after rejection: wakes=%+v err=%v", wakes, err)
	}
	if got := flow.Last().Outcome; got != supervisorflows.SelfReleaseRejected {
		t.Errorf("outcome = %q, want rejected", got)
	}
	if slices.ContainsFunc(fake.Calls, func(c string) bool { return strings.HasPrefix(c, "tag ") }) {
		t.Errorf("calls = %v: a rejected release was tagged", fake.Calls)
	}
}

func TestSelfReleaseWithoutAStoreFailsClosedOnRequireApproval(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Supervisor.SelfRelease = config.DefaultSupervisorSelfRelease()
	cfg.Supervisor.SelfRelease.RequireApproval = true
	flow := newSelfReleaseFlow(cfg)

	_, err := flow.Tick(context.Background(), supervisorflows.Env{
		Config: cfg.Supervisor, Now: time.Now().UTC(), Trigger: supervisorflows.TriggerExplicit,
		Forge: supervisorforge.NewFakeClient(), RepoRoot: "/src", Relay: noRelay{},
	})
	if err == nil || !strings.Contains(err.Error(), "approvals") {
		t.Fatalf("Tick error = %v, want a refusal for the missing approvals surface", err)
	}
}

type inProcessLotanRunner struct {
	t     *testing.T
	calls [][]string
}

func (r *inProcessLotanRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.t.Helper()
	r.calls = append(r.calls, slices.Clone(argv))
	if opts.Cwd != "" {
		prev, err := os.Getwd()
		if err != nil {
			return process.CommandResult{}, err
		}
		if err := os.Chdir(opts.Cwd); err != nil {
			return process.CommandResult{}, err
		}
		defer func() { _ = os.Chdir(prev) }()
	}
	if opts.Env != nil {
		prevEnv := os.Environ()
		defer func() {
			os.Clearenv()
			for _, entry := range prevEnv {
				if k, v, ok := strings.Cut(entry, "="); ok {
					_ = os.Setenv(k, v)
				}
			}
		}()
		os.Clearenv()
		for k, v := range opts.Env {
			if err := os.Setenv(k, v); err != nil {
				return process.CommandResult{}, err
			}
		}
	}
	var stdout, stderr bytes.Buffer
	code := run(argv[1:], &stdout, &stderr)
	res := process.CommandResult{
		Argv:       slices.Clone(argv),
		ReturnCode: code,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
	}
	if code != 0 && !opts.NoCheck {
		return res, &process.CommandFailed{Result: res}
	}
	return res, nil
}

func TestSelfReleaseHostInitUserAndVerifyResolveUserScopeWithoutRemovedFlags(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))

	// Stand inside a Lotan source checkout AND export repository/git env vars
	// (as supervisor and worker panes do) so an unscrubbed child would resolve
	// to source scope instead of user scope.
	src := t.TempDir()
	makeSourceRepo(t, src)
	t.Chdir(src)
	t.Setenv("LOTAN_REPO", src)
	t.Setenv("LOTAN_CONFIG", filepath.Join(src, ".lotan", "config.toml"))
	t.Setenv("GIT_DIR", filepath.Join(src, ".git"))
	t.Setenv("GIT_WORK_TREE", src)
	t.Setenv("TMPDIR", src)

	runner := &inProcessLotanRunner{t: t}
	host := localReleaseHost{run: runner, home: home}

	if err := host.InitUser(context.Background()); err != nil {
		t.Fatalf("InitUser() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".lotan", "user-assets")); err != nil {
		t.Fatalf("user-scope assets not installed under HOME: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, ".lotan")); !os.IsNotExist(err) {
		t.Fatalf("source checkout should not be modified by InitUser; stat(.lotan) err = %v", err)
	}
	if err := host.Verify(context.Background(), src, true); err != nil {
		t.Fatalf("Verify(user=true) error = %v", err)
	}
	for _, argv := range runner.calls {
		for _, flag := range []string{"--user", "--stealth"} {
			if slices.Contains(argv, flag) {
				t.Errorf("self-release user-scope call %v passed %s", argv, flag)
			}
		}
	}
}

func TestLocalReleaseHostCaptureSnapshotAndRollback(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	binDir := t.TempDir()
	exe := filepath.Join(binDir, update.Binary)
	oldBody := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 1.2.3; exit 0; }\nexit 0\n"
	newBody := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 1.2.4; exit 0; }\nexit 1\n"
	if err := os.WriteFile(exe, []byte(oldBody), 0o755); err != nil {
		t.Fatal(err)
	}
	cand := filepath.Join(t.TempDir(), "lotan-new")
	if err := os.WriteFile(cand, []byte(newBody), 0o755); err != nil {
		t.Fatal(err)
	}

	host := localReleaseHost{run: process.Default, exeOverride: exe}
	ctx := context.Background()

	snapID, err := host.CaptureSnapshot(ctx, "")
	if err != nil || snapID == "" {
		t.Fatalf("CaptureSnapshot = %q, %v", snapID, err)
	}
	if err := host.Install(ctx, cand, "1.2.4"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != newBody {
		t.Fatalf("exe after Install = %q, want newBody", b)
	}
	if err := host.Rollback(ctx, snapID, "1.2.4", "verify --user failed"); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != oldBody {
		t.Fatalf("exe after Rollback = %q, want oldBody", b)
	}
	hold, ok, err := update.ReadHold()
	if err != nil || !ok || hold.BlockedVersion != "1.2.4" || hold.RestoredVersion != "1.2.3" || hold.SnapshotID != snapID {
		t.Fatalf("hold = %+v, %v, %v", hold, ok, err)
	}
}
