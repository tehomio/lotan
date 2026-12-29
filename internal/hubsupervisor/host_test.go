package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const repoID = "r1"

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func newStore(t *testing.T) hubstore.Store {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: repoID}); err != nil {
		t.Fatal(err)
	}
	return st
}

func newHost(t *testing.T, o hubsupervisor.Options) *hubsupervisor.Host {
	t.Helper()
	h, err := hubsupervisor.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func setMode(t *testing.T, st hubstore.Store, mode string) {
	t.Helper()
	if err := st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: mode, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestCloseoutHoldsCapabilityPRWhilePatchOnly(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	setMode(t, st, hubstore.ModePatchOnly)
	forge := supervisorforge.NewFakeClient()
	for _, pr := range []supervisorforge.PRSummary{
		{Number: 1, HeadRef: "epic/e1", BaseRef: "main", HeadSHA: shaA, Title: "feat: new capability"},
		{Number: 2, HeadRef: "epic/e2", BaseRef: "main", HeadSHA: shaB, Title: "fix: patch"},
	} {
		pr.Mergeable, pr.MergeStateStatus = "MERGEABLE", "CLEAN"
		forge.PRs = append(forge.PRs, pr)
		forge.Files[pr.Number] = []string{"internal/x.go"}
	}
	epic := func(id string) supervisorflows.CloseoutEpic {
		return supervisorflows.CloseoutEpic{Repo: repoID, Epic: id, Stage: model.CloseoutPROpen, TerminalGate: "merged-pr"}
	}
	cfg := config.DefaultSupervisor()
	cfg.Closeout.Enabled = true
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.CloseoutFlow{
			Source: &supervisorflows.FakeCloseoutSource{List: []supervisorflows.CloseoutEpic{epic("e1"), epic("e2")}},
			Git:    &supervisorflows.FakeCloseoutGit{},
			GH:     &supervisorflows.FakeCloseoutGH{CI: map[string]model.CiState{shaA: model.CiSuccess, shaB: model.CiSuccess}},
		}},
		Forge:    hubsupervisor.ServerForge{Forges: fakeForges{forge}, Trains: st},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     &fakeSink{},
	})

	err := h.RunFlow(ctx, supervisorflows.CloseoutFlowName)
	if !errors.Is(err, hubcloseout.ErrMergeBlocked) {
		t.Fatalf("RunFlow error = %v, want the capability PR held by the release train", err)
	}
	if got := mergedPRs(forge); !slices.Equal(got, []int{2}) {
		t.Fatalf("merged %v in patch-only, want only the patch-safe PR 2", got)
	}

	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	if err := h.RunFlow(ctx, supervisorflows.CloseoutFlowName); err != nil {
		t.Fatal(err)
	}
	if got := mergedPRs(forge); !slices.Equal(got, []int{2, 1}) {
		t.Fatalf("merged %v once capabilities are accepted, want the held PR 1 merged too", got)
	}
}

func mergedPRs(f *supervisorforge.FakeClient) []int {
	var out []int
	for _, m := range f.Merges {
		out = append(out, m.Number)
	}
	return out
}

func TestDotZeroReleaseReturnsToPatchOnlySilently(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	sink := &fakeSink{}
	changes := 0
	h := newHost(t, hubsupervisor.Options{
		Sink: sink,
		Watcher: &hubsupervisor.ReleaseTrainWatcher{
			Store: st, Tags: fakeTags{repoID: "shachar/v1.4.0"}, Audit: st, OnChange: func(string) { changes++ },
		},
	})

	for range 2 {
		if err := h.WatchReleases(ctx); err != nil {
			t.Fatal(err)
		}
	}

	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Mode != hubstore.ModePatchOnly || rt.LastMajorTag != "shachar/v1.4.0" || rt.PromptApprovalID != "" {
		t.Fatalf("release train = %+v, want patch-only / shachar/v1.4.0 and no prompt card", rt)
	}
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID})
	if err != nil || len(cards) != 0 {
		t.Fatalf("approval cards = %+v, %v; want none", cards, err)
	}
	if wakes := sink.got(); len(wakes) != 0 {
		t.Fatalf("wakes = %v, want none", wakes)
	}
	audit, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "release_train.auto_close"})
	if err != nil || len(audit) != 1 || audit[0].Target != "shachar/v1.4.0" || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("auto_close audit = %+v, %v; want one ok row for the tag", audit, err)
	}
	if changes != 1 {
		t.Fatalf("OnChange called %d times, want once (a repeat tick changes nothing)", changes)
	}
}

// TestMirrorReadyRerunsAWatcherThatSkippedACloningMirror: a periodic
// watcher run that met a mirror still being cloned runs again as soon as the
// mirror is ready, not a watch interval later.
func TestMirrorReadyRerunsAWatcherThatSkippedACloningMirror(t *testing.T) {
	st := newStore(t)
	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	tags := &cloningTags{tag: "v1.4.0", calls: make(chan bool, 8)}
	h := newHost(t, hubsupervisor.Options{
		Sink:          &fakeSink{},
		Watcher:       &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: tags},
		WatchInterval: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped })
	next := func() bool {
		t.Helper()
		select {
		case ready := <-tags.calls:
			return ready
		case <-time.After(10 * time.Second):
			t.Fatal("the watcher did not run")
			return false
		}
	}

	if next() {
		t.Fatal("first watcher run saw a ready mirror")
	}
	tags.ready.Store(true)
	h.MirrorReady()
	if !next() {
		t.Fatal("re-run watcher saw the mirror still cloning")
	}
}

func TestUnblockBranchResetBudgetPersistsInHubResetCounters(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	cfg := config.DefaultSupervisor()
	cfg.Unblock.Enabled, cfg.Unblock.MaxBranchResets = true, 1
	src := &supervisorflows.FakeUnblockSource{List: []supervisorflows.UnblockClient{
		{ClientID: "c1", Repo: repoID, WedgedBranches: []string{"feature/x"}},
	}}
	sink := &fakeSink{}
	// Each host is a fresh server process; only the store carries over.
	start := func() *hubsupervisor.Host {
		return newHost(t, hubsupervisor.Options{
			Config:   cfg,
			Flows:    []supervisorflows.Flow{&supervisorflows.UnblockFlow{Source: src}},
			Relay:    &supervisorflows.FakeRelay{},
			Counters: &hubsupervisor.Counters{Store: st},
			Sink:     sink,
		})
	}

	if err := start().RunFlow(ctx, supervisorflows.UnblockFlowName); err != nil {
		t.Fatal(err)
	}
	if err := start().RunFlow(ctx, supervisorflows.UnblockFlowName); err != nil {
		t.Fatal(err)
	}

	if len(src.Resets) != 1 {
		t.Fatalf("resets = %v, want one across restarts (budget 1)", src.Resets)
	}
	// The Hub's reset-branch route caps the same branch under this key.
	if n, err := st.GetCounter(ctx, "reset:"+repoID+":feature/x"); err != nil || n != 1 {
		t.Fatalf("hub_reset_counters = %d, %v; want 1", n, err)
	}
	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetKind() != supervisorflows.WakeBranchResetExhausted {
		t.Fatalf("wakes = %v, want one branch-reset-exhausted", wakes)
	}
}

func TestDeployExecutesOnlyOnceApproved(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled, cfg.Deploy.RequireApproval = true, true
	approvals := &hubsupervisor.Approvals{Store: st}
	runner := &fakeRunner{}
	tracker := &fakeBeads{}
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{
			Source: &supervisorflows.FakeDeploySource{List: []supervisorflows.DeployBead{
				{ClientID: "c1", Repo: repoID, Bead: "d1", Title: "Deploy the API", Unblocked: true},
			}},
			Approvals: approvals,
		}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/usr/bin/deploy"}, RequireApproval: true}},
				Runner:   runner,
			},
			Approvals: approvals,
			Trains:    st,
			Adapter:   func(string, string) string { return "k8s" },
			Beads:     func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
		},
	})

	for range 2 {
		if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
			t.Fatal(err)
		}
	}
	if runner.count() != 0 {
		t.Fatalf("deploy ran %d time(s) with no approval", runner.count())
	}
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: "deploy", Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("pending deploy cards = %v, %v; want one", cards, err)
	}

	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: cards[0].ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h.ApprovalDecided(ctx, cards[0])

	if runner.count() != 1 || !slices.Equal(tracker.closed, []string{"d1"}) {
		t.Fatalf("after approval: %d deploy run(s), closed %v; want one run and d1 closed", runner.count(), tracker.closed)
	}
	for _, w := range sink.got() {
		if w.GetFlow() == supervisorflows.DeployFlowName {
			t.Fatalf("server-executed deploy woke the supervisor: %v", w)
		}
	}
}

// deployHost is a deploy flow over one deploy bead, executed by a "k8s"
// adapter that needs no approval of its own.
func deployHost(t *testing.T, st hubstore.Store, src *supervisorflows.FakeDeploySource, requireApproval bool) (*hubsupervisor.Host, *fakeRunner, *fakeSink) {
	t.Helper()
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled, cfg.Deploy.RequireApproval = true, requireApproval
	src.List = []supervisorflows.DeployBead{{ClientID: "c1", Repo: repoID, Bead: "d1", Unblocked: true, Files: []string{"cmd/x.go"}}}
	approvals := &hubsupervisor.Approvals{Store: st}
	runner := &fakeRunner{}
	sink := &fakeSink{}
	return newHost(t, hubsupervisor.Options{
		Config:   cfg,
		Flows:    []supervisorflows.Flow{&supervisorflows.DeployFlow{Source: src, Approvals: approvals}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/usr/bin/deploy"}}},
				Runner:   runner,
			},
			Approvals: approvals,
			Trains:    st,
			Adapter:   func(string, string) string { return "k8s" },
		},
	}), runner, sink
}

func TestDeployRefusesDangerousCardNoPersonApproved(t *testing.T) {
	st := newStore(t)
	src := &supervisorflows.FakeDeploySource{Blast: &supervisorflows.DeployBlastRadius{Dangerous: true, Matches: []string{"live rollout"}}}
	h, runner, sink := deployHost(t, st, src, false)

	if err := h.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}

	if runner.count() != 0 {
		t.Fatalf("deploy ran %d time(s) for a dangerous card no person approved", runner.count())
	}
	failed := 0
	for _, w := range sink.got() {
		switch w.GetKind() {
		case hubsupervisor.WakeDeployFailed:
			failed++
		case supervisorflows.WakeDeployExec:
			t.Fatalf("refused deploy fell through to a %s wake: %v", supervisorflows.WakeDeployExec, w)
		}
	}
	if failed != 1 {
		t.Fatalf("wakes = %v, want exactly one %s", sink.got(), hubsupervisor.WakeDeployFailed)
	}
}

// A server deploy that ran and failed puts production at risk, so its
// deploy-failed wake classifies sev1; one refused before it ran only holds up
// the release (sev2).
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this deploy-failed severity unchanged; new behavior pinned elsewhere)
func TestDeployFailedWakeTagsWhatIsAtRisk(t *testing.T) {
	cases := []struct {
		name      string
		dangerous bool
		exit      int
		want      supervisorflows.Severity
	}{
		{name: "deploy ran and failed", exit: 1, want: supervisorflows.Sev1},
		{name: "deploy refused", dangerous: true, want: supervisorflows.Sev2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &supervisorflows.FakeDeploySource{Blast: &supervisorflows.DeployBlastRadius{Dangerous: tc.dangerous, Matches: []string{"live rollout"}}}
			h, runner, sink := deployHost(t, newStore(t), src, false)
			runner.hook = func(argv []string) (process.CommandResult, error) {
				return process.CommandResult{Argv: argv, ReturnCode: tc.exit}, nil
			}
			if err := h.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			var got []supervisorflows.Severity
			for _, w := range sink.got() {
				if w.GetKind() != hubsupervisor.WakeDeployFailed {
					continue
				}
				var e supervisorflows.WakeException
				if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil {
					t.Fatal(err)
				}
				sev, _, _ := supervisorflows.Classify(w.GetFlow(), w.GetKind(), e.Severity, e.Facts)
				got = append(got, sev)
			}
			if !slices.Equal(got, []supervisorflows.Severity{tc.want}) {
				t.Fatalf("deploy-failed severities = %v, want [%s]; wakes %v", got, tc.want, sink.got())
			}
		})
	}
}

func TestDeployTickKeepsHubOpenedDeployCards(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	// POST /api/v1/repos/{repoId}/deploy opens its card under a store id.
	hubCard, err := st.PutApproval(ctx, hubstore.Approval{HubRepoID: repoID, Kind: "deploy", Summary: "Deploy k8s for main", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ := deployHost(t, st, &supervisorflows.FakeDeploySource{}, true)

	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetApproval(ctx, hubCard.ApprovalID)
	if err != nil || got.Status != hubstore.ApprovalPending {
		t.Fatalf("hub-opened deploy card = %+v, %v; want it still pending", got, err)
	}
}

func TestVaultReauthWakesSupervisor(t *testing.T) {
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Flows: []supervisorflows.Flow{&hubsupervisor.VaultFlow{Renewer: fakeRenewer{err: fmt.Errorf("renew-self: %w", hubvault.ErrReauth)}}},
		Sink:  sink,
	})

	if err := h.RunFlow(context.Background(), hubsupervisor.VaultFlowName); err != nil {
		t.Fatal(err)
	}

	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetFlow() != "vault" || wakes[0].GetKind() != "reauth-required" {
		t.Fatalf("wakes = %v, want one vault reauth-required", wakes)
	}
	// Only a person can sign the server in again: a sev1 with an impact.
	if sev, atRisk, impact := wakeClass(t, wakes[0]); sev != supervisorflows.Sev1 || !slices.Contains(atRisk, supervisorflows.AtRiskProduction) || impact == "" {
		t.Fatalf("reauth wake classifies %s %v %q, want sev1 at risk production with an impact", sev, atRisk, impact)
	}
}

// wakeClass classifies a delivered wake from its details, as the runner does.
func wakeClass(t *testing.T, w *hubpb.SupervisorWake) (supervisorflows.Severity, []string, string) {
	t.Helper()
	var e supervisorflows.WakeException
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil {
		t.Fatal(err)
	}
	return supervisorflows.Classify(w.GetFlow(), w.GetKind(), e.Severity, e.Facts)
}

func TestEmitWakeBuffersUntilSupervisorReplay(t *testing.T) {
	sink := &attachableSink{}
	h := newHost(t, hubsupervisor.Options{Sink: sink})
	h.EmitWake(context.Background(), supervisorflows.WakeException{Kind: "ci-red", Target: "42", Summary: "red", DedupKey: "k1"})
	h.EmitWake(context.Background(), supervisorflows.WakeException{Kind: "ci-red", Target: "42", Summary: "red again", DedupKey: "k1"})
	if got := h.Undelivered(); len(got) != 1 || got[0].GetFlow() != "hub" || got[0].GetSummary() != "red again" {
		t.Fatalf("undelivered = %v, want one deduped hub wake", got)
	}
	sink.attach()
	if n := h.Replay(context.Background()); n != 1 {
		t.Fatalf("Replay = %d, want 1", n)
	}
	if got := sink.got(); len(got) != 1 || got[0].GetKind() != "ci-red" {
		t.Fatalf("delivered = %v", got)
	}
}

func TestDirectForgesBindsClientToRequestedRepo(t *testing.T) {
	st := newStore(t)
	forge := &supervisorforge.FakeClient{}
	var recorded string
	opener := hubsupervisor.DirectForges{
		Repos: st,
		Forge: func(r hubstore.Repo) (supervisorforge.Client, error) {
			recorded = r.HubRepoID
			return forge, nil
		},
	}
	var gotRoot string
	var gotClient supervisorforge.Client
	err := opener.WithForge(context.Background(), repoID, func(f supervisorforge.Client, root string) error {
		gotClient, gotRoot = f, root
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if recorded != repoID {
		t.Fatalf("Forge bound to repo %q, want %q", recorded, repoID)
	}
	if gotClient != forge || gotRoot != "" {
		t.Fatalf("WithForge gave client %v root %q, want the forge client and an empty root", gotClient, gotRoot)
	}

	called := false
	err = opener.WithForge(context.Background(), "missing", func(supervisorforge.Client, string) error {
		called = true
		return nil
	})
	if err == nil {
		t.Fatal("WithForge for an unknown repo returned no error")
	}
	if called {
		t.Fatal("fn ran for an unknown repo")
	}
	if recorded != repoID {
		t.Fatalf("Forge called for unknown repo: recorded %q", recorded)
	}
}

func TestApprovalsOnChangeFiresOnMutations(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	var notified []string
	approvals := &hubsupervisor.Approvals{
		Store:    st,
		OnChange: func(id string) { notified = append(notified, id) },
	}
	card := supervisorflows.DeployCard{ID: "deploy-c1", Repo: repoID, Summary: "Deploy API"}
	if err := approvals.Publish(ctx, card); err != nil {
		t.Fatal(err)
	}
	// Duplicate publish is a no-op and must not fire OnChange again.
	if err := approvals.Publish(ctx, card); err != nil {
		t.Fatal(err)
	}
	if err := approvals.Withdraw(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := approvals.Publish(ctx, card); err != nil {
		t.Fatal(err)
	}
	if err := approvals.Resolve(ctx, card.ID, supervisorflows.DeployApproved, "ok"); err != nil {
		t.Fatal(err)
	}
	want := []string{repoID, repoID, repoID, repoID}
	if !slices.Equal(notified, want) {
		t.Fatalf("OnChange notifications = %v, want %v", notified, want)
	}
}

func TestQueueApprovalDecidedRunsAsyncInHostRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := newStore(t)
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled, cfg.Deploy.RequireApproval = true, true
	approvals := &hubsupervisor.Approvals{Store: st}
	ran := make(chan struct{}, 1)
	runner := &fakeRunner{onRun: ran}
	tracker := &fakeBeads{}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{
			Source: &supervisorflows.FakeDeploySource{List: []supervisorflows.DeployBead{
				{ClientID: repoID, Repo: repoID, Bead: "d1", Title: "Deploy API", Unblocked: true},
			}},
			Approvals: approvals,
		}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     &fakeSink{},
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/usr/bin/deploy"}, RequireApproval: true}},
				Runner:   runner,
			},
			Approvals: approvals,
			Trains:    st,
			Adapter:   func(string, string) string { return "k8s" },
			Beads:     func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
		},
		Tick: time.Hour,
	})
	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: "deploy", Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("pending cards = %v, %v; want 1", cards, err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: cards[0].ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Run(ctx)
	}()

	// Non-deploy approvals are ignored; deploy approval executes asynchronously.
	h.QueueApprovalDecided(hubstore.Approval{Kind: "release-train", HubRepoID: repoID})
	h.QueueApprovalDecided(cards[0])

	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued deploy approval to execute")
	}
	cancel()
	<-done

	if runner.count() != 1 || !slices.Equal(tracker.closedList(), []string{"d1"}) {
		t.Fatalf("runner=%d closed=%v, want 1 run and [d1]", runner.count(), tracker.closedList())
	}
}

func TestIngestAlertWebhookNormalizesAndRoutes(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	cfg := config.DefaultSupervisor()
	cfg.Alerts.Enabled = true
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	sink := &attachableSink{}
	webhooks := &hubsupervisor.WebhookRegistry{
		Repos: st,
		Webhooks: map[string]hubsupervisor.WebhookConfig{
			"grafana": {
				Source: config.AlertSource{
					Enabled:    true,
					Provider:   "custom",
					TargetRepo: repoID,
				},
				SecretEnv: "TEST_GRAFANA_SECRET",
			},
		},
	}
	af := &supervisorflows.AlertsFlow{
		StateStore: &hubsupervisor.HubAlertsStateStore{Store: st},
	}
	h := newHost(t, hubsupervisor.Options{
		Config:   cfg,
		Flows:    []supervisorflows.Flow{af},
		Webhooks: webhooks,
		Sink:     sink,
		Now:      func() time.Time { return now },
	})

	res, err := h.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
		ID:          "wh:d1:0",
		ChannelName: "grafana",
		Timestamp:   now.Format(time.RFC3339),
		Title:       "VaultPermissionDeniedBurst",
		Body:        "FIRING VaultPermissionDeniedBurst",
		Fingerprint: "fp-vault-1",
		State:       "firing",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Received != 1 || res.Processed != 1 || len(res.Wakes) != 1 {
		t.Fatalf("ingest result = %+v, want received=1 processed=1 wakes=1", res)
	}
	if res.Wakes[0].Flow != supervisorflows.AlertsFlowName || res.Wakes[0].Kind != supervisorflows.AlertsWakeNewAlert {
		t.Fatalf("wake = %+v, want normalized alerts/new-alert", res.Wakes[0])
	}
	// Undelivered while no supervisor attached, then replayed on connect.
	if got := h.Undelivered(); len(got) != 1 || got[0].GetFlow() != supervisorflows.AlertsFlowName {
		t.Fatalf("undelivered = %v, want 1 alerts wake", got)
	}
	sink.attach()
	if n := h.Replay(ctx); n != 1 {
		t.Fatalf("Replay = %d, want 1", n)
	}
}

func TestHostRunsAlertsMCPPollCarriesTargetRepoAndChannelRepos(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sink := &attachableSink{}

	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	cfg.Alerts.Sources["discord"] = config.AlertSource{
		Enabled:         true,
		Provider:        "discord",
		Transport:       "mcp",
		Server:          "zaphon",
		ChannelPatterns: config.StringList{"alerts-*"},
		TargetRepo:      "tehomio/tevel",
		ChannelRepos:    map[string]string{"alerts-infra*": "tehomio/infra"},
	}

	af := &supervisorflows.AlertsFlow{
		StateStore: &hubsupervisor.HubAlertsStateStore{Store: st},
	}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows:  []supervisorflows.Flow{af},
		Sink:   sink,
		Now:    func() time.Time { return now },
	})

	if err := h.RunFlow(ctx, supervisorflows.AlertsFlowName); err != nil {
		t.Fatalf("RunFlow(alerts) = %v", err)
	}
	undelivered := h.Undelivered()
	if len(undelivered) != 1 {
		t.Fatalf("undelivered = %v, want 1 alerts-mcp-poll wake", undelivered)
	}
	w := undelivered[0]
	if w.GetKind() != supervisorflows.AlertsWakeMCPPoll || w.GetHubRepoId() != "tehomio/tevel" {
		t.Fatalf("wake = kind=%q hub_repo_id=%q, want alerts-mcp-poll / tehomio/tevel", w.GetKind(), w.GetHubRepoId())
	}
	var exc supervisorflows.WakeException
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &exc); err != nil {
		t.Fatalf("unmarshal details_json: %v", err)
	}
	if exc.Repo != "tehomio/tevel" || exc.Facts["target_repo"] != "tehomio/tevel" {
		t.Fatalf("exc repo=%q facts=%+v, want tehomio/tevel", exc.Repo, exc.Facts)
	}
	wantChannels := map[string]any{"alerts-infra*": "tehomio/infra"}
	if got := exc.Facts["channel_repos"]; !reflect.DeepEqual(got, wantChannels) {
		t.Fatalf("facts.channel_repos = %#v, want %#v", got, wantChannels)
	}
}

func TestHostRunsReleasePRsAndRoutesFailureWake(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	red := rpPR(1, "0.1.1")
	red.ChecksState = "FAILURE"
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{red}}
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{Sink: sink, ReleasePRs: newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy())})

	if err := h.SyncReleasePRs(ctx); err != nil {
		t.Fatal(err)
	}
	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetFlow() != hubsupervisor.ReleasePRsFlowName || wakes[0].GetKind() != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("wakes = %v, want one release-pr-failed wake from the release-prs flow", wakes)
	}
}

func TestHostRunFiresShortReleasePRsIntervalPromptly(t *testing.T) {
	st := newStore(t)
	ran := make(chan struct{}, 1)
	m := newReleaseManager(st, &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "0.1.1")}}, &clock{t: rpStart}, autoPolicy())
	m.OnChange = func(string) {
		select {
		case ran <- struct{}{}:
		default:
		}
	}
	h := newHost(t, hubsupervisor.Options{ReleasePRs: m, ReleasePRsInterval: 60 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	select {
	case <-ran:
	case <-ctx.Done():
		t.Fatal("the release PR manager did not run within a short interval; the default tick was not clamped")
	}
	cancel()
	<-done
}

func TestHostAppliesReleasePlanApprovalOnlyWhenPipelineEnabled(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, hubsupervisor.ReleasePipelineRepoPolicy{})
	putPlan(t, rig.st, hubstore.ReleasePlan{PlanID: "plan-1", State: hubstore.ReleasePlanDraft, TrainKind: hubstore.ReleaseTrainKindBatchable, RequiresPlanApproval: true})
	h := newHost(t, hubsupervisor.Options{ReleasePipeline: rig.m})

	// Not configured for the repo: the pipeline is a no-op.
	if err := h.SyncReleasePipeline(ctx); err != nil {
		t.Fatal(err)
	}
	cardID := releaseplan.PlanApprovalID(repoID, "plan-1")
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanDraft {
		t.Fatalf("disabled pipeline moved the plan to %s", p.State)
	}
	if _, err := rig.st.GetApproval(ctx, cardID); !errors.Is(err, hubstore.ErrApprovalNotFound) {
		t.Fatalf("disabled pipeline opened a card: %v", err)
	}

	// Enabled: the batchable plan asks for approval, and the approval
	// activates it.
	pol := pipelinePolicy()
	rig.m.Policy = func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy { return pol }
	if err := h.SyncReleasePipeline(ctx); err != nil {
		t.Fatal(err)
	}
	card, err := rig.st.GetApproval(ctx, cardID)
	if err != nil || card.Kind != releaseplan.PlanApproveKind || card.Status != hubstore.ApprovalPending {
		t.Fatalf("plan card = %+v, %v; want a pending release-plan-approve card", card, err)
	}
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("plan = %s, want awaiting_plan_approval", p.State)
	}
	if err := rig.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: cardID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h.ApprovalDecided(ctx, card)
	if p := getPlan(t, rig.st, "plan-1"); p.State != hubstore.ReleasePlanActive {
		t.Fatalf("plan after approval = %s, want active", p.State)
	}
}

func TestHostRaisesOneReleaseOwnerIdleEscalationAfter12Hours(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	c := &clock{t: rpStart}
	if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron",
		PRs: []int{510}, Epics: []string{"lotan-lgw5"}, Note: "0.17.0 by hand", Now: c.t,
	}); err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Sink:          sink,
		ReleaseOwners: st,
		Now:           c.now,
	})

	// Before 12 hours: no escalation.
	c.t = rpStart.Add(11*time.Hour + 59*time.Minute)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if wakes := sink.got(); len(wakes) != 0 {
		t.Fatalf("wakes before 12h = %v, want none", wakes)
	}

	// At 12 hours: one release-owner-idle escalation.
	c.t = rpStart.Add(12 * time.Hour)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetFlow() != hubsupervisor.ReleaseOwnerFlowName || wakes[0].GetKind() != hubsupervisor.WakeReleaseOwnerIdle || wakes[0].GetHubRepoId() != repoID {
		t.Fatalf("wakes at 12h = %v, want one release-owner-idle wake for %s", wakes, repoID)
	}
	var exc supervisorflows.WakeException
	if err := json.Unmarshal([]byte(wakes[0].GetDetailsJson()), &exc); err != nil {
		t.Fatalf("unmarshal details: %v", err)
	}
	if exc.Severity != supervisorflows.WakeEscalate || exc.Facts["owner_name"] != "aaron" {
		t.Fatalf("wake exception = %+v, want escalate for aaron", exc)
	}

	// Subsequent ticks during the same idle episode do not repeat the wake.
	c.t = rpStart.Add(13 * time.Hour)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if wakes := sink.got(); len(wakes) != 1 {
		t.Fatalf("wakes on repeat idle tick = %d, want still 1", len(wakes))
	}

	// An owner action resets the 12-hour idle timer.
	if err := st.TouchReleaseOwner(ctx, repoID, c.t); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(11 * time.Hour)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if wakes := sink.got(); len(wakes) != 1 {
		t.Fatalf("wakes 11h after touch = %d, want still 1", len(wakes))
	}

	c.t = c.t.Add(time.Hour)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if wakes := sink.got(); len(wakes) != 2 {
		t.Fatalf("wakes 12h after touch = %d, want 2", len(wakes))
	}

	// Returning ownership clears the idle state.
	if err := st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Hour)
	if err := h.CheckReleaseOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if wakes := sink.got(); len(wakes) != 2 {
		t.Fatalf("wakes after return = %d, want still 2", len(wakes))
	}
}

func TestDeployRunnerRefusesCommitNotOnDefaultBranch(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	const epicSHA = "2222222222222222222222222222222222222222"
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled, cfg.Deploy.RequireApproval = true, false
	approvals := &hubsupervisor.Approvals{Store: st}
	runner := &fakeRunner{}
	sink := &fakeSink{}

	var verifiedRepo, verifiedCommit string
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{
			Source: &supervisorflows.FakeDeploySource{
				Commit: epicSHA,
				List: []supervisorflows.DeployBead{
					{ClientID: "c1", Repo: repoID, Bead: "d-epic", Unblocked: true, Files: []string{"cmd/x.go"}},
				},
			},
			Approvals: approvals,
		}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/usr/bin/deploy"}}},
				Runner:   runner,
				VerifyCommit: func(_ context.Context, hubRepoID, commit string) error {
					verifiedRepo, verifiedCommit = hubRepoID, commit
					return hubdeploy.ErrCommitNotOnDefaultBranch
				},
			},
			Approvals: approvals,
			Trains:    st,
			Audit:     st,
			Adapter:   func(string, string) string { return "k8s" },
		},
	})

	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if verifiedRepo != repoID || verifiedCommit != epicSHA {
		t.Fatalf("VerifyCommit received (%q, %q), want (%q, %q)", verifiedRepo, verifiedCommit, repoID, epicSHA)
	}
	if runner.count() != 0 {
		t.Fatalf("deploy ran %d time(s) for non-default-branch commit", runner.count())
	}
	failed := 0
	for _, w := range sink.got() {
		if w.GetKind() == hubsupervisor.WakeDeployFailed {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("wakes = %v, want 1 %s", sink.got(), hubsupervisor.WakeDeployFailed)
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
	if err != nil || len(rows) != 1 || rows[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("audit rows = %+v, %v; want 1 denied row", rows, err)
	}
}
