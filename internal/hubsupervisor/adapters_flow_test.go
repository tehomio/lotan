package hubsupervisor_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/webview"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// initBareUpstream creates a real bare git repository with a main branch,
// an optional OpenSpec change, and returns (bareURL, mainHeadSHA).
func initBareUpstream(t *testing.T, withChange string) (string, string) {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "upstream.git")
	work := filepath.Join(root, "work")
	runGit(t, root, "init", "--bare", "--initial-branch=main", bare)
	runGit(t, root, "clone", bare, work)
	runGit(t, work, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if withChange != "" {
		changeDir := filepath.Join(work, "openspec", "changes", withChange)
		if err := os.MkdirAll(filepath.Join(changeDir, "specs", "demo"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(changeDir, "proposal.md"), []byte("# Proposal\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(changeDir, "specs", "demo", "spec.md"), []byte("## ADDED Requirements\n\n### Requirement: Demo\n\nDemo.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		canonDir := filepath.Join(work, "openspec", "specs", "demo")
		if err := os.MkdirAll(canonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(canonDir, "spec.md"), []byte("### Requirement: Demo\n\nDemo.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, work, "add", ".")
	runGit(t, work, "commit", "-m", "initial")
	runGit(t, work, "push", "-u", "origin", "main")
	head := runGit(t, work, "rev-parse", "HEAD")
	return bare, head
}

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestAlertsAdaptersStateStoreBeadsAndWebhookAuth(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}

	// 1. HubAlertsStateStore round-trip.
	stateStore := &hubsupervisor.HubAlertsStateStore{Store: st}
	if raw, ok, err := stateStore.LoadSource(ctx, "poll:zaphon"); err != nil || ok || raw != nil {
		t.Fatalf("LoadSource absent = (%q, %v, %v)", raw, ok, err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := stateStore.SaveSource(ctx, "poll:zaphon", 1, []byte(`{"cursor":"c1"}`), now); err != nil {
		t.Fatal(err)
	}
	if err := stateStore.SaveSource(ctx, "webhook:grafana", 1, []byte(`{"cursor":"w1"}`), now); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := stateStore.LoadSource(ctx, "poll:zaphon")
	if err != nil || !ok || string(raw) != `{"cursor":"c1"}` {
		t.Fatalf("LoadSource = (%q, %v, %v)", raw, ok, err)
	}
	keys, err := stateStore.ListSources(ctx)
	if err != nil || !slices.Equal(keys, []string{"poll:zaphon", "webhook:grafana"}) {
		t.Fatalf("ListSources = %v, %v", keys, err)
	}
	if err := stateStore.DeleteSource(ctx, "poll:zaphon"); err != nil {
		t.Fatal(err)
	}
	keys, err = stateStore.ListSources(ctx)
	if err != nil || !slices.Equal(keys, []string{"webhook:grafana"}) {
		t.Fatalf("ListSources after delete = %v, %v", keys, err)
	}

	// 2. DoltAlertBeads resolves by HubRepoID and case-insensitive RepoName.
	tracker := newFakeDoltTracker("al",
		beads.Record{ID: "al-1", Title: "Vault burst", Labels: []string{"alert", "source:grafana"}, Priority: intPtr(1)},
		beads.Record{ID: "al-2", Title: "Other source", Labels: []string{"alert", "source:other"}, Priority: intPtr(2)},
	)
	alertBeads := &hubsupervisor.DoltAlertBeads{
		Repos:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	}
	found, err := alertBeads.OpenAlertBeads(ctx, "TEHOMIO/ALPHA", "grafana")
	if err != nil || len(found) != 1 || found[0].ID != "al-1" {
		t.Fatalf("OpenAlertBeads = %+v, %v; want [al-1]", found, err)
	}
	if err := alertBeads.CommentBead(ctx, repoID, "al-1", "still firing"); err != nil {
		t.Fatal(err)
	}
	if got := tracker.getComments("al-1"); !slices.Equal(got, []string{"still firing"}) {
		t.Fatalf("comments = %v, want [still firing]", got)
	}
	if err := alertBeads.CommentBead(ctx, repoID, "bad id!", "x"); err == nil {
		t.Fatal("expected error for invalid bead id")
	}

	// 3. WebhookRegistry: symlink rotation, constant-time mismatch, non-leaking error, AllowsSupervisor.
	secretDir := t.TempDir()
	v1 := filepath.Join(secretDir, "v1")
	v2 := filepath.Join(secretDir, "v2")
	link := filepath.Join(secretDir, "secret")
	if err := os.WriteFile(v1, []byte("secret-one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("secret-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	reg := &hubsupervisor.WebhookRegistry{
		Repos: st,
		Webhooks: map[string]hubsupervisor.WebhookConfig{
			"grafana": {
				Source:     config.AlertSource{Enabled: true, TargetRepo: repoID},
				SecretFile: link,
			},
			"envhook": {
				Source:    config.AlertSource{Enabled: true, TargetRepo: "tehomio/alpha"},
				SecretEnv: "WH_ENV_TOKEN",
			},
		},
		LookupEnv: func(k string) (string, bool) {
			if k == "WH_ENV_TOKEN" {
				return "env-secret", true
			}
			return "", false
		},
	}
	if ok, err := reg.Authenticate(ctx, "grafana", "secret-one"); err != nil || !ok {
		t.Fatalf("Authenticate v1 = %v, %v; want true", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "grafana", "wrong"); err != nil || ok {
		t.Fatalf("Authenticate wrong = %v, %v; want false", ok, err)
	}
	// Atomic symlink swap (Kubernetes ..data style) takes effect immediately.
	tmpLink := filepath.Join(secretDir, "secret.tmp")
	if err := os.Symlink(v2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, link); err != nil {
		t.Fatal(err)
	}
	if ok, err := reg.Authenticate(ctx, "grafana", "secret-two"); err != nil || !ok {
		t.Fatalf("Authenticate rotated v2 = %v, %v; want true", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "grafana", "secret-one"); err != nil || ok {
		t.Fatalf("Authenticate old v1 after rotation = %v, %v; want false", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "envhook", "env-secret"); err != nil || !ok {
		t.Fatalf("Authenticate envhook = %v, %v; want true", ok, err)
	}
	// Whitespace in secret fails closed without echoing the secret value.
	if err := os.WriteFile(v2, []byte("bad secret with space"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Authenticate(ctx, "grafana", "anything"); err == nil || strings.Contains(err.Error(), "bad secret") {
		t.Fatalf("Authenticate invalid secret err = %v, want non-leaking error", err)
	}

	// AllowsSupervisor checks target repo scope.
	if ok, err := reg.AllowsSupervisor(ctx, "grafana", func(r string) bool { return r == "tehomio/alpha" }); err != nil || !ok {
		t.Fatalf("AllowsSupervisor matching repo = %v, %v; want true", ok, err)
	}
	if ok, err := reg.AllowsSupervisor(ctx, "grafana", func(r string) bool { return r == "tehomio/other" }); err != nil || ok {
		t.Fatalf("AllowsSupervisor wrong repo = %v, %v; want false", ok, err)
	}
	if ok, err := reg.AllowsSupervisor(ctx, "grafana", func(r string) bool { return r == "" }); err != nil || !ok {
		t.Fatalf("AllowsSupervisor wildcard = %v, %v; want true", ok, err)
	}
}

func TestUnblockAdaptersHubActionRelayAndServerUnblockSource(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}

	tracker := newFakeDoltTracker("ub",
		beads.Record{
			ID: "ub-drained", Title: "Drained task",
			Dependencies: []beads.Dependency{{Type: beads.BlockingDependency, DependsOnID: "ub-blocker"}},
		},
		beads.Record{ID: "ub-blocker", Title: "Upstream blocker", Labels: []string{"backend"}},
		beads.Record{ID: "ub-human", Title: "Needs human", Labels: []string{"needs-human"}},
		beads.Record{ID: "ub-guard", Title: "Secrets change", Labels: []string{"secrets"}},
		beads.Record{ID: "ub-noauto", Title: "Held for consent", Labels: []string{"no-auto"}},
	)
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "ub-drained", Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	reg := hubserver.NewRegistry(time.Minute, 5*time.Minute, time.Now)
	workerID, workerSess := reg.RegisterDispatched(&hubpb.RegisterRequest{
		MachineId: "m1", Host: "h1", RepoKey: "rk1", StateDir: "/tmp/s1", RepoName: "tehomio/alpha",
	}, repoID)
	if err := reg.SetState(workerID, workerSess, &hubpb.RepoState{
		Board: &hubpb.BoardView{
			Fleet: &hubpb.FleetView{
				Attention: []*hubpb.RunView{{Kind: webview.KindExhausted, Run: "run-1", Bead: "ub-drained", Reason: "timeout"}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	waker := &fakeWaker{}
	standaloneDrains := 0
	var resetBranches []string
	caller := &fakeCaller{
		fn: func(_ context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error) {
			switch req.Kind.(type) {
			case *hubpb.Request_PaneDigest:
				return nil, &hubserver.ReplyErr{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "old worker"}
			case *hubpb.Request_ClearExhausted:
				return &hubpb.Reply{Result: &hubpb.Reply_ClearExhausted{ClearExhausted: &hubpb.ClearExhaustedResult{Cleared: true}}}, nil
			case *hubpb.Request_DrainAdd:
				standaloneDrains++
				return &hubpb.Reply{Result: &hubpb.Reply_DrainAdd{DrainAdd: &hubpb.DrainAddResult{}}}, nil
			case *hubpb.Request_ResetBranch:
				resetBranches = append(resetBranches, clientID+":"+req.GetResetBranch().GetBranch()+"->"+req.GetResetBranch().GetBaseRef())
				return &hubpb.Reply{Result: &hubpb.Reply_ResetBranch{ResetBranch: &hubpb.ResetBranchResult{}}}, nil
			}
			return &hubpb.Reply{}, nil
		},
	}

	relay := &hubsupervisor.HubActionRelay{
		Relay:      hubsupervisor.ServiceRelay{Caller: caller},
		Store:      st,
		Registry:   reg,
		Trackers:   func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Wake:       waker,
		Guardrails: config.Guardrails{NeverUnattended: []string{"secrets"}},
	}

	// Hub-dispatched DrainAdd admits to hub_drains, audits ok, and wakes dispatcher.
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "ub-blocker", "unblock upstream"); err != nil {
		t.Fatal(err)
	}
	if waker.calls.Load() != 1 {
		t.Fatalf("waker calls = %d, want 1", waker.calls.Load())
	}
	drainRows, err := st.ListDrains(ctx, repoID)
	if err != nil || len(drainRows) != 2 {
		t.Fatalf("drains = %+v, %v; want 2", drainRows, err)
	}
	// Refuses needs-human, the consent label no-auto and never_unattended
	// with ErrRelayRefused.
	if err := relay.DrainAdd(ctx, workerID, "ub-human", "bad"); !errors.Is(err, supervisorflows.ErrRelayRefused) {
		t.Fatalf("DrainAdd needs-human err = %v, want ErrRelayRefused", err)
	}
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "ub-noauto", "bad"); !errors.Is(err, supervisorflows.ErrRelayRefused) {
		t.Fatalf("DrainAdd no-auto err = %v, want ErrRelayRefused", err)
	}
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "ub-guard", "bad"); !errors.Is(err, supervisorflows.ErrRelayRefused) {
		t.Fatalf("DrainAdd never_unattended err = %v, want ErrRelayRefused", err)
	}
	// Standalone client delegates to ServiceRelay.
	if err := relay.DrainAdd(ctx, "standalone-client", "ub-blocker", "standalone"); err != nil {
		t.Fatal(err)
	}
	if standaloneDrains != 1 {
		t.Fatalf("standaloneDrains = %d, want 1", standaloneDrains)
	}

	// ClearExhausted spends the clear_exhausted budget it shares with the
	// governed HTTP route: per run, scoped to the worker's hub repository or
	// to "client:<id>" for a standalone client; the spent cap refuses.
	relay.BudgetStore = st
	for _, clientID := range []string{workerID, "standalone-client"} {
		if err := relay.ClearExhausted(ctx, clientID, "run-1", "transient"); err != nil {
			t.Fatalf("first ClearExhausted(%s) = %v", clientID, err)
		}
		if err := relay.ClearExhausted(ctx, clientID, "run-1", "again"); !errors.Is(err, supervisorflows.ErrRelayRefused) {
			t.Fatalf("second ClearExhausted(%s) = %v, want ErrRelayRefused (budget spent)", clientID, err)
		}
	}
	since := time.Now().Add(-time.Hour)
	for scope, want := range map[string]int{repoID: 1, "client:standalone-client": 1} {
		if n, err := st.CountSupervisorBudgetSince(ctx, scope, hubstore.BudgetActionClearExhausted, "run-1", since); err != nil || n != want {
			t.Fatalf("clear_exhausted budget of %s = %d, %v; want %d", scope, n, err, want)
		}
	}

	// ServerUnblockSource lists live client + hub repo blocked beads, ignores unsupported PaneDigest, delegates ResetBranch.
	src := &hubsupervisor.ServerUnblockSource{
		Store:      st,
		Registry:   reg,
		Caller:     caller,
		Relay:      hubsupervisor.ServiceRelay{Caller: caller},
		Trackers:   func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Guardrails: config.Guardrails{NeverUnattended: []string{"secrets"}},
	}
	clients, err := src.Clients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 2 {
		t.Fatalf("clients = %+v, want 2 (live worker + hub:<repo>)", clients)
	}
	var gotWorker, gotHub bool
	for _, c := range clients {
		if c.ClientID == workerID && len(c.Exhausted) == 1 && c.Exhausted[0].RunID == "run-1" {
			gotWorker = true
		}
		if c.ClientID == "hub:"+repoID && len(c.Blocked) == 1 && c.Blocked[0].Blocker == "ub-blocker" && c.Blocked[0].BlockerAdmitted && c.Blocked[0].BlockerLabelsKnown {
			gotHub = true
		}
	}
	if !gotWorker || !gotHub {
		t.Fatalf("clients = %+v, want worker exhausted and hub blocked", clients)
	}
	if err := src.ResetBranch(ctx, supervisorflows.UnblockClient{ClientID: workerID, Repo: repoID}, "feat/x", "wedged"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resetBranches, []string{workerID + ":feat/x->origin/main"}) {
		t.Fatalf("resetBranches = %v", resetBranches)
	}
}

func TestHubActionRelayRefusesAnyLabelCarryingTheConsentToken(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	held := map[string]string{"ca-upper": "No-Auto", "ca-state": "consent:no-auto", "ca-space": " no-auto "}
	var recs []beads.Record
	for id, label := range held {
		recs = append(recs, beads.Record{ID: id, Title: "held", Labels: []string{label}})
	}
	recs = append(recs, beads.Record{ID: "ca-free", Title: "free", Labels: []string{"auto-ok"}})
	tracker := newFakeDoltTracker("ca", recs...)
	relay := &hubsupervisor.HubActionRelay{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	}

	for id, label := range held {
		if err := relay.DrainAdd(ctx, "hub:"+repoID, id, "unblock"); !errors.Is(err, supervisorflows.ErrRelayRefused) {
			t.Errorf("DrainAdd %s (%q) err = %v, want ErrRelayRefused", id, label, err)
		}
	}
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "ca-free", "unblock"); err != nil {
		t.Fatalf("DrainAdd ca-free err = %v, want admitted", err)
	}
	rows, err := st.ListDrains(ctx, repoID)
	if err != nil || len(rows) != 1 || rows[0].BeadID != "ca-free" {
		t.Fatalf("drains = %+v, %v; want only ca-free", rows, err)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "drain.add"})
	if err != nil {
		t.Fatal(err)
	}
	denied := map[string]bool{}
	for _, a := range audits {
		if a.Outcome == hubstore.AuditDenied {
			denied[a.Target] = true
		}
	}
	for id := range held {
		if !denied[id] {
			t.Errorf("audits = %+v, want %s audited as denied", audits, id)
		}
	}
}

func TestServerUnblockSourceSurfacesWedgedEpicDrainsOncePerRepo(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r-solo", RepoName: "tehomio/solo", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	// A hub-managed epic whose only remaining child needs a person: no
	// workable or in-progress bead and no blocker outside the epic.
	tracker := newFakeDoltTracker("wg",
		beads.Record{ID: "wg-epic", Title: "Wedged epic", IssueType: "epic"},
		beads.Record{ID: "wg-done", Title: "Landed", Parent: "wg-epic", Status: beads.StatusClosed},
		beads.Record{ID: "wg-held", Title: "Held", Parent: "wg-epic", Status: beads.StatusBlocked, Labels: []string{"needs-human"}},
	)
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "wg-epic", Kind: string(drains.KindEpic), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	reg := hubserver.NewRegistry(time.Minute, 5*time.Minute, time.Now)
	wedgedBoard := func(epic string) *hubpb.RepoState {
		return &hubpb.RepoState{Board: &hubpb.BoardView{Drains: []*hubpb.DrainView{
			{Id: epic, Kind: "epic", Wedged: true, WedgedReason: "0 workable, 0 in_progress; remaining beads held (needs-human: x)", NeedsHuman: []string{"x"}},
			{Id: "done-epic", Kind: "epic", Done: true, Wedged: true},
		}}}
	}
	// Two workers on the hub repo push their (stale) local drains; neither
	// may duplicate the hub:<repo> wake.
	for i, m := range []string{"m1", "m2"} {
		id, sess := reg.RegisterDispatched(&hubpb.RegisterRequest{
			MachineId: m, Host: m, RepoKey: "rk" + m, StateDir: "/tmp/" + m, RepoName: "tehomio/alpha",
		}, repoID)
		if err := reg.SetState(id, sess, wedgedBoard(fmt.Sprintf("worker-epic-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	soloID, soloSess := reg.Register(&hubpb.RegisterRequest{
		MachineId: "m3", Host: "h3", RepoKey: "rk3", StateDir: "/tmp/s3", RepoName: "tehomio/solo",
	})
	if err := reg.SetState(soloID, soloSess, wedgedBoard("solo-epic")); err != nil {
		t.Fatal(err)
	}

	caller := &fakeCaller{}
	flow := &supervisorflows.UnblockFlow{Source: &hubsupervisor.ServerUnblockSource{
		Store:    st,
		Registry: reg,
		Caller:   caller,
		Relay:    hubsupervisor.ServiceRelay{Caller: caller},
		Trackers: func(r hubstore.Repo) (beads.Client, error) {
			if r.HubRepoID != repoID {
				return newFakeDoltTracker("solo"), nil
			}
			return tracker, nil
		},
	}}
	env := supervisorflows.Env{
		Relay:    hubsupervisor.ServiceRelay{Caller: caller},
		Counters: &hubsupervisor.Counters{Store: st},
		Now:      time.Now(),
	}
	tick := func() map[string]supervisorflows.WakeException {
		t.Helper()
		excs, err := flow.Tick(ctx, env)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]supervisorflows.WakeException{}
		for _, x := range excs {
			if x.Kind == supervisorflows.WakeEpicWedged {
				got[x.DedupKey] = x
			}
		}
		return got
	}

	got := tick()
	hubKey := "unblock|epic-wedged|hub:" + repoID + "|wg-epic"
	soloKey := "unblock|epic-wedged|" + soloID + "|solo-epic"
	if len(got) != 2 {
		t.Fatalf("epic-wedged wakes = %v, want exactly %s and %s", slices.Collect(maps.Keys(got)), hubKey, soloKey)
	}
	hub, ok := got[hubKey]
	if !ok || hub.Target != "wg-epic" || hub.Repo != repoID || !strings.Contains(hub.Summary, "needs-human: wg-held") {
		t.Fatalf("hub wake = %+v (present %v), want wg-epic held by needs-human wg-held", hub, ok)
	}
	if solo, ok := got[soloKey]; !ok || solo.Target != "solo-epic" || solo.Repo != "r-solo" {
		t.Fatalf("standalone wake = %+v (present %v), want solo-epic on r-solo", solo, ok)
	}

	// Once the held child is picked up the hub epic is no longer wedged.
	rec, _ := tracker.Show("wg-held")
	rec.Status = beads.StatusInProgress
	tracker.mu.Lock()
	tracker.records["wg-held"] = rec
	tracker.mu.Unlock()
	if got := tick(); len(got) != 1 || got[soloKey].Target != "solo-epic" {
		t.Fatalf("epic-wedged wakes after progress = %v, want only %s", slices.Collect(maps.Keys(got)), soloKey)
	}
}

// TestCloseoutSourceNamesTheReposItCouldNotRead pins that a repository the
// closeout source cannot read is named in a *CloseoutListError beside the
// epics it did read, so the flow closes no escalation of that repository.
func TestCloseoutSourceNamesTheReposItCouldNotRead(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	for _, id := range []string{repoID, "r2"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: "tehomio/" + id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
		if err := st.PutDrain(ctx, hubstore.Drain{
			HubRepoID: id, BeadID: "ep-1", Kind: string(drains.KindEpic), SetBy: "operator", SetAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetDrainCloseout(ctx, id, "ep-1", &model.EpicCloseout{Epic: "ep-1", Stage: model.CloseoutPROpen, PRNumber: 42}, 0); err != nil {
			t.Fatal(err)
		}
	}
	tracker := newFakeDoltTracker("ep", beads.Record{ID: "ep-1", Title: "Epic 1", IssueType: "epic"})
	src := &hubsupervisor.ServerCloseoutSource{
		Store: st,
		Trackers: func(repo hubstore.Repo) (beads.Client, error) {
			if repo.HubRepoID == "r2" {
				return nil, errors.New("dolt down")
			}
			return tracker, nil
		},
	}
	epics, err := src.Epics(ctx)
	var partial *supervisorflows.CloseoutListError
	if !errors.As(err, &partial) || !slices.Equal(partial.Repos, []string{"r2"}) {
		t.Fatalf("Epics err = %v, want a *CloseoutListError naming r2", err)
	}
	if len(epics) != 1 || epics[0].Repo != repoID {
		t.Fatalf("Epics = %+v, want the readable repo's epic", epics)
	}
}

func TestCloseoutAdaptersSourceGitAndGH(t *testing.T) {
	ctx := context.Background()
	bare, _ := initBareUpstream(t, "demo-change")
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repoID, BeadID: "ep-1", Kind: string(drains.KindEpic), SetBy: "operator", SetAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDrainCloseout(ctx, repoID, "ep-1", &model.EpicCloseout{
		Epic: "ep-1", Stage: model.CloseoutPROpen, PRNumber: 42,
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repoID, BeadID: "ep-res", Kind: string(drains.KindEpic), SetBy: "research", Note: "research:demo-change", SetAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	tracker := newFakeDoltTracker("ep",
		beads.Record{ID: "ep-1", Title: "Epic 1", IssueType: "epic"},
		beads.Record{ID: "ep-res", Title: "Research Epic", IssueType: "epic"},
	)
	var drainEvents []string
	src := &hubsupervisor.ServerCloseoutSource{
		Store:          st,
		Trackers:       func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		OnDrainsChange: func(id string) { drainEvents = append(drainEvents, id) },
		Trains:         st,
	}
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, ReleaseHold: true}); err != nil {
		t.Fatal(err)
	}
	epics, err := src.Epics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(epics) != 2 {
		t.Fatalf("Epics = %+v, want 2 (in-flight + finished research)", epics)
	}
	for _, e := range epics {
		if e.TrainMode != hubstore.ModePatchOnly || !e.ReleaseHold {
			t.Fatalf("epic %s train = %q hold=%v, want the repo's patch-only release hold", e.Epic, e.TrainMode, e.ReleaseHold)
		}
	}

	// CloseEpic closes in Dolt, removes drain idempotently, and fires OnDrainsChange.
	if err := src.CloseEpic(ctx, repoID, "ep-res", "done"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tracker.closedIDs(), []string{"ep-res"}) || !slices.Equal(drainEvents, []string{repoID}) {
		t.Fatalf("closed=%v events=%v", tracker.closedIDs(), drainEvents)
	}

	// ServerCloseoutGit: ChangeActive + OpenTree + Archive + PublishArchive + Close.
	mirrors := &hubcloseout.Mirrors{Dir: t.TempDir()}
	cForge := &fakeCloseoutForge{ci: map[string]model.CiState{shaA: model.CiSuccess}}
	gitAdapter := &hubsupervisor.ServerCloseoutGit{Repos: st, Mirrors: mirrors, Forge: cForge}

	active, err := gitAdapter.ChangeActive(ctx, repoID, "origin/main", "demo-change")
	if err != nil || !active {
		t.Fatalf("ChangeActive = %v, %v; want true", active, err)
	}
	tree, err := gitAdapter.OpenTree(ctx, repoID, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Archive(ctx, "demo-change", "ep-res"); err != nil {
		_ = tree.Close()
		t.Fatal(err)
	}
	prNum, err := tree.PublishArchive(ctx, "archive/demo-change", "main", "chore: archive demo-change")
	if err != nil || prNum != 101 {
		_ = tree.Close()
		t.Fatalf("PublishArchive = %d, %v; want 101", prNum, err)
	}
	if err := tree.Close(); err != nil {
		t.Fatal(err)
	}

	// ServerCloseoutGH delegates CIState and MarkReady.
	ghAdapter := &hubsupervisor.ServerCloseoutGH{Repos: st, Forge: cForge}
	ci, err := ghAdapter.CIState(ctx, repoID, shaA)
	if err != nil || ci != model.CiSuccess {
		t.Fatalf("CIState = %v, %v; want success", ci, err)
	}
	if err := ghAdapter.ReadyPR(ctx, repoID, 42); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cForge.ready, []int{42}) {
		t.Fatalf("ready = %v, want [42]", cForge.ready)
	}
}

func TestRenovateAdaptersStateFixBeadsAndTargets(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}

	stateStore := &hubsupervisor.HubRenovateStateStore{Store: st}
	if raw, ok, err := stateStore.Load(ctx); err != nil || ok || raw != nil {
		t.Fatalf("Load absent = (%q, %v, %v)", raw, ok, err)
	}
	if err := stateStore.Save(ctx, 1, []byte(`{"repos":{}}`), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if raw, ok, err := stateStore.Load(ctx); err != nil || !ok || string(raw) != `{"repos":{}}` {
		t.Fatalf("Load = (%q, %v, %v)", raw, ok, err)
	}

	tracker := newFakeDoltTracker("rn",
		beads.Record{ID: "rn-open", Title: "Fix renovate", Labels: []string{"renovate-fix"}},
		beads.Record{ID: "rn-other", Title: "Unrelated", Labels: []string{"bug"}},
	)
	fixBeads := &hubsupervisor.DoltFixBeads{
		Repos:    st,
		Trackers: func(hubstore.Repo) (hubsupervisor.FixBeadTracker, error) { return tracker, nil },
	}
	open, err := fixBeads.OpenFixBeads(ctx, repoID)
	if err != nil || len(open) != 1 || open[0].ID != "rn-open" {
		t.Fatalf("OpenFixBeads = %+v, %v", open, err)
	}
	id, err := fixBeads.FileFixBead(ctx, repoID, supervisorflows.FixBeadSpec{
		Title: "Fix PR #7", Description: "CI red", Labels: []string{"renovate-fix"}, Type: "task", Priority: 2,
	})
	if err != nil || id == "" {
		t.Fatalf("FileFixBead = %q, %v", id, err)
	}

	targets := &hubsupervisor.ServerRenovateTargets{
		Repos:      st,
		Forge:      supervisorforge.NewFakeClient(),
		Config:     config.DefaultSupervisor().Renovate,
		Guardrails: config.Guardrails{NeverUnattended: []string{"secrets"}},
		Override: func(repo hubstore.Repo) *hubsupervisor.RenovateRepoOverride {
			return &hubsupervisor.RenovateRepoOverride{
				Enabled:         boolPtr(true),
				AutoMergeMajors: boolPtr(true),
				Guardrails:      config.Guardrails{NeverUnattended: []string{"prod-db"}},
			}
		},
	}
	list, err := targets.Targets(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("Targets = %+v, %v", list, err)
	}
	if list[0].RepoRoot != repoID || list[0].ClientID != "hub:"+repoID || !list[0].Renovate.AutoMergeMajors {
		t.Fatalf("target = %+v", list[0])
	}
	if !slices.Equal(list[0].Guardrails.NeverUnattended, []string{"secrets", "prod-db"}) {
		t.Fatalf("guardrails = %v", list[0].Guardrails.NeverUnattended)
	}

	// HubRenovateApprovals: EnsureCard creates once, never reopens decided
	// cards, and WithdrawStale withdraws only unkept pending cards.
	var changes []string
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	approvals := &hubsupervisor.HubRenovateApprovals{
		Store:    st,
		OnChange: func(repo string) { changes = append(changes, repo) },
		Now:      func() time.Time { return now },
	}
	card1 := supervisorflows.RenovateApprovalCard{
		ID:        supervisorflows.RenovateMergeCardID(repoID, 7, "sha1"),
		Repo:      repoID,
		TargetRef: "#7",
		Summary:   "Merge Renovate PR #7",
		Details: supervisorflows.RenovateApprovalDetails{
			Repo: repoID, PRNumber: 7, HeadSHA: "sha1", MergeMethod: "squash",
			Gate: supervisorflows.RenovateWakeGuardrail, Reason: "secrets path",
		},
	}
	card2 := supervisorflows.RenovateApprovalCard{
		ID:        supervisorflows.RenovateMergeCardID(repoID, 8, "sha2"),
		Repo:      repoID,
		TargetRef: "#8",
		Summary:   "Merge Renovate PR #8",
		Details: supervisorflows.RenovateApprovalDetails{
			Repo: repoID, PRNumber: 8, HeadSHA: "sha2", MergeMethod: "squash",
			Gate: supervisorflows.RenovateWakeMajorApproval, Reason: "major",
		},
	}
	if err := approvals.EnsureCard(ctx, card1); err != nil {
		t.Fatalf("EnsureCard(card1) = %v", err)
	}
	if err := approvals.EnsureCard(ctx, card1); err != nil {
		t.Fatalf("EnsureCard(card1 duplicate) = %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("OnChange calls after duplicate EnsureCard = %d, want 1", len(changes))
	}
	// Reject card1; a subsequent EnsureCard for the same SHA must not reopen it.
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: card1.ID, Status: hubstore.ApprovalRejected, DecidedBy: "op", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := approvals.EnsureCard(ctx, card1); err != nil {
		t.Fatalf("EnsureCard(rejected card1) = %v", err)
	}
	if got, err := st.GetApproval(ctx, card1.ID); err != nil || got.Status != hubstore.ApprovalRejected {
		t.Fatalf("card1 after EnsureCard = %+v, %v; want rejected preserved", got, err)
	}
	// Create card2, then withdraw stale with empty keepIDs: card2 becomes withdrawn.
	if err := approvals.EnsureCard(ctx, card2); err != nil {
		t.Fatalf("EnsureCard(card2) = %v", err)
	}
	if err := approvals.WithdrawStale(ctx, repoID, map[string]bool{}); err != nil {
		t.Fatalf("WithdrawStale = %v", err)
	}
	if got, err := st.GetApproval(ctx, card2.ID); err != nil || got.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("card2 after WithdrawStale = %+v, %v; want withdrawn", got, err)
	}
	if len(changes) != 3 {
		t.Fatalf("OnChange calls = %d, want 3 (create card1, create card2, withdraw card2)", len(changes))
	}
}

func TestDeployAdapterSourceBlastRadiusHeadCommitAndAttestation(t *testing.T) {
	ctx := context.Background()
	bare, headSHA := initBareUpstream(t, "")
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r2", RepoName: "tehomio/broken"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "dep-1", Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	meta, _ := json.Marshal(map[string]any{"files": []string{"terraform/main.tf"}})
	tracker := newFakeDoltTracker("dep",
		beads.Record{ID: "dep-1", Title: "Deploy Terraform", Labels: []string{"deploy"}, Metadata: meta},
		beads.Record{
			ID: "dep-wait", Title: "Blocked downstream",
			Dependencies: []beads.Dependency{{Type: beads.BlockingDependency, DependsOnID: "dep-1"}},
		},
	)

	reg := hubserver.NewRegistry(time.Minute, 5*time.Minute, time.Now)
	workerID, workerSess := reg.RegisterDispatched(&hubpb.RegisterRequest{
		MachineId: "m1", Host: "h1", RepoKey: "rk1", StateDir: "/tmp/s1", RepoName: "tehomio/alpha",
	}, repoID)
	if err := reg.SetState(workerID, workerSess, &hubpb.RepoState{
		Board: &hubpb.BoardView{
			Fleet: &hubpb.FleetView{
				Attention: []*hubpb.RunView{{Kind: webview.KindBlocked, Run: "run-w", Bead: "dep-wait"}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	src := &hubsupervisor.ServerDeploySource{
		Store: st,
		Trackers: func(r hubstore.Repo) (beads.Client, error) {
			if r.HubRepoID == "r2" {
				return nil, errors.New("dolt unreachable")
			}
			return tracker, nil
		},
		Mirrors:  &hubcloseout.Mirrors{Dir: t.TempDir()},
		Registry: reg,
		Policy: func(r hubstore.Repo) hubsupervisor.DeployRepoPolicy {
			return hubsupervisor.DeployRepoPolicy{
				RequireApproval: boolPtr(true),
				NeverUnattended: []string{"prod"},
			}
		},
	}

	list, err := src.Deploys(ctx)
	var partial *supervisorflows.DeployListError
	if !errors.As(err, &partial) || !slices.Equal(partial.Repos, []string{"r2"}) {
		t.Fatalf("Deploys err = %v, want *DeployListError naming [r2]", err)
	}
	if len(list) != 1 || list[0].ClientID != repoID || list[0].Bead != "dep-1" {
		t.Fatalf("Deploys = %+v", list)
	}
	if list[0].RequireApproval == nil || !*list[0].RequireApproval || !slices.Equal(list[0].NeverUnattended, []string{"prod"}) {
		t.Fatalf("per-repo policy not propagated: %+v", list[0])
	}
	if len(list[0].Dependents) != 1 || list[0].Dependents[0].ClientID != workerID || list[0].Dependents[0].RunID != "run-w" {
		t.Fatalf("dependents = %+v, want worker %s / run-w", list[0].Dependents, workerID)
	}

	// Go-native blastradius flags terraform/main.tf as dangerous.
	blast, err := src.BlastRadius(ctx, list[0])
	if err != nil || !blast.Dangerous || !slices.Contains(blast.Matches, "terraform/main.tf") {
		t.Fatalf("BlastRadius = %+v, %v; want dangerous terraform/main.tf", blast, err)
	}

	// HeadCommit reads origin/main from mirror.
	gotHead, err := src.HeadCommit(ctx, list[0])
	if err != nil || gotHead != headSHA {
		t.Fatalf("HeadCommit = %q, %v; want %q", gotHead, err, headSHA)
	}

	// AttestDeploy fails closed on mismatched HEAD and succeeds on matching HEAD.
	att := supervisorflows.DeployAttestation{
		Schema: supervisorflows.DeployAttestationSchema, ApprovalID: "deploy-1", Verdict: "approved",
		DecidedBy: supervisorflows.DeployDecidedByOperator, ApprovedAt: time.Now().UTC(),
		Scope: supervisorflows.DeployApprovalScope{Repo: repoID, Bead: "dep-1", Commit: "deadbeef"},
	}
	if _, err := src.AttestDeploy(ctx, list[0], att); err == nil {
		t.Fatal("AttestDeploy succeeded with stale commit")
	}
	att.Scope.Commit = headSHA
	if _, err := src.AttestDeploy(ctx, list[0], att); err != nil {
		t.Fatal(err)
	}
	rec, _ := tracker.Show("dep-1")
	if !strings.Contains(string(rec.Metadata), supervisorflows.DeployAttestationMetadataKey) {
		t.Fatalf("attestation missing from metadata: %s", rec.Metadata)
	}
	if len(tracker.getComments("dep-1")) != 1 {
		t.Fatalf("attestation comment missing: %v", tracker.getComments("dep-1"))
	}
}

func TestServerDeploySourceWithholdsPostMergeDeploysUntilIntegrated(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "pm-epic", Kind: string(drains.KindEpic), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	tracker := newFakeDoltTracker("pm",
		beads.Record{ID: "pm-epic", Title: "Epic", IssueType: "epic"},
		beads.Record{ID: "pm-pre", Title: "Deploy staging", Parent: "pm-epic", Labels: []string{"deploy"}},
		beads.Record{ID: "pm-post", Title: "Deploy prod", Parent: "pm-epic", Labels: []string{"deploy", "post-merge"}},
	)
	src := &hubsupervisor.ServerDeploySource{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	}
	unblocked := func() map[string]bool {
		t.Helper()
		list, err := src.Deploys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, d := range list {
			out[d.Bead] = d.Unblocked
		}
		return out
	}

	for _, stage := range []model.CloseoutStage{"", model.CloseoutPROpen} {
		if stage != "" {
			if err := st.SetDrainCloseout(ctx, repoID, "pm-epic", &model.EpicCloseout{Epic: "pm-epic", Stage: stage}, 0); err != nil {
				t.Fatal(err)
			}
		}
		if got := unblocked(); !got["pm-pre"] || got["pm-post"] {
			t.Fatalf("closeout %q: Unblocked = %v, want pm-pre true and pm-post withheld", stage, got)
		}
	}

	if err := st.SetDrainCloseout(ctx, repoID, "pm-epic", &model.EpicCloseout{Epic: "pm-epic", Stage: model.CloseoutPostMerge}, 0); err != nil {
		t.Fatal(err)
	}
	if got := unblocked(); !got["pm-pre"] || !got["pm-post"] {
		t.Fatalf("post-merge closeout: Unblocked = %v, want both deploys unblocked", got)
	}
}

// TestConcurrentCoexistenceAllSixFlows runs all 6 server-hosted flows (vault,
// alerts, unblock, closeout, renovate, deploy) + ReleaseTrainWatcher +
// DeployRunner + Host.IngestAlertWebhook concurrently over shared hubstore,
// mirrors, and trackers, verifying release-train enforcement, ad-hoc approval
// preservation, drain admission, flow state isolation, and zero races.
func TestConcurrentCoexistenceAllSixFlows(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bare, _ := initBareUpstream(t, "coex-change")
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	setMode(t, st, hubstore.ModePatchOnly)

	// Ad-hoc hub-opened pending deploy card must be preserved untouched.
	adhocCard, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: repoID, Kind: "deploy", Summary: "Ad-hoc deploy card", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Drains: an in-flight closeout epic, a deploy bead, and a blocked bead.
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "co-ep", Kind: string(drains.KindEpic), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDrainCloseout(ctx, repoID, "co-ep", &model.EpicCloseout{Epic: "co-ep", Stage: model.CloseoutPROpen, PRNumber: 10}, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "co-dep", Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "co-task", Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	tracker := newFakeDoltTracker("co",
		beads.Record{ID: "co-ep", Title: "Capability epic", IssueType: "epic"},
		beads.Record{ID: "co-dep", Title: "Deploy app", Labels: []string{"deploy"}},
		beads.Record{
			ID: "co-task", Title: "Blocked task",
			Dependencies: []beads.Dependency{{Type: beads.BlockingDependency, DependsOnID: "co-up"}},
		},
		beads.Record{ID: "co-up", Title: "Upstream blocker"},
	)

	// Forge has a capability epic PR (#10, held), a renovate capability PR (#11, held),
	// and a renovate patch PR (#12, allowed in patch-only).
	forge := supervisorforge.NewFakeClient()
	forge.PRs = []supervisorforge.PRSummary{
		{Number: 10, HeadRef: "epic/co-ep", BaseRef: "main", HeadSHA: shaA, Title: "feat: capability epic", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 11, HeadRef: "renovate/dep", BaseRef: "main", HeadSHA: shaB, Title: "feat(deps): update foo from v1.1.0 to v1.2.0", Author: "renovate[bot]", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		{Number: 12, HeadRef: "renovate/patch", BaseRef: "main", HeadSHA: shaB, Title: "fix(deps): update bar from v1.1.0 to v1.1.1", Author: "renovate[bot]", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
	}
	forge.Files[10] = []string{"internal/a.go"}
	forge.Files[11] = []string{"go.mod"}
	forge.Files[12] = []string{"go.mod"}
	serverForge := hubsupervisor.ServerForge{Forges: fakeForges{forge}, Trains: st}

	mirrors := &hubcloseout.Mirrors{Dir: t.TempDir()}
	cForge := &fakeCloseoutForge{ci: map[string]model.CiState{shaA: model.CiSuccess, shaB: model.CiSuccess}}
	waker := &fakeWaker{}
	counters := &hubsupervisor.Counters{Store: st}
	approvals := &hubsupervisor.Approvals{Store: st}
	ranDeploy := make(chan struct{}, 1)
	deployExecRunner := &fakeRunner{onRun: ranDeploy}
	sink := &fakeSink{}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	cfg := config.DefaultSupervisor()
	cfg.Alerts.Enabled = true
	cfg.Alerts.Sources = map[string]config.AlertSource{
		"feed": {Enabled: true, Provider: "custom", Transport: "http", Endpoint: "http://127.0.0.1/feed", TargetRepo: repoID},
	}
	cfg.Unblock.Enabled = true
	cfg.Closeout.Enabled = true
	cfg.Renovate.Enabled = true
	cfg.Deploy.Enabled = true
	cfg.Deploy.RequireApproval = true

	webhooks := &hubsupervisor.WebhookRegistry{
		Repos: st,
		Webhooks: map[string]hubsupervisor.WebhookConfig{
			"grafana": {Source: config.AlertSource{Enabled: true, Provider: "custom", TargetRepo: repoID}, SecretEnv: "COEX_WH"},
		},
	}

	alertsFlow := &supervisorflows.AlertsFlow{
		StateStore: &hubsupervisor.HubAlertsStateStore{Store: st},
		Beads:      &hubsupervisor.DoltAlertBeads{Repos: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }},
		Poll: func(_ context.Context, _ config.AlertSource, _ string) (supervisorflows.AlertsFeed, error) {
			return supervisorflows.AlertsFeed{
				Cursor: "c1",
				Messages: []supervisorflows.AlertsFeedMessage{{
					ID: "poll-1", ChannelName: "alerts", Timestamp: now.Format(time.RFC3339), Title: "HighCPU", Body: "FIRING HighCPU", Fingerprint: "cpu-1", State: "firing",
				}},
			}, nil
		},
	}
	unblockFlow := &supervisorflows.UnblockFlow{
		Source: &hubsupervisor.ServerUnblockSource{
			Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		},
	}
	closeoutFlow := &supervisorflows.CloseoutFlow{
		Source: &hubsupervisor.ServerCloseoutSource{Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }},
		Git:    &hubsupervisor.ServerCloseoutGit{Repos: st, Mirrors: mirrors, Forge: cForge},
		GH:     &hubsupervisor.ServerCloseoutGH{Repos: st, Forge: cForge},
	}
	renovateTargets := &hubsupervisor.ServerRenovateTargets{Repos: st, Forge: serverForge, Config: cfg.Renovate}
	renovateFlow := &supervisorflows.RenovateFlow{
		StateStore: &hubsupervisor.HubRenovateStateStore{Store: st},
		Beads:      &hubsupervisor.DoltFixBeads{Repos: st, Trackers: func(hubstore.Repo) (hubsupervisor.FixBeadTracker, error) { return tracker, nil }},
		Targets:    renovateTargets.Targets,
	}
	deploySource := &hubsupervisor.ServerDeploySource{
		Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }, Mirrors: mirrors, Counters: counters,
	}
	deployFlow := &supervisorflows.DeployFlow{Source: deploySource, Approvals: approvals}
	vaultFlow := &hubsupervisor.VaultFlow{Renewer: fakeRenewer{err: nil}}

	h := newHost(t, hubsupervisor.Options{
		Config:   cfg,
		Flows:    []supervisorflows.Flow{vaultFlow, alertsFlow, unblockFlow, closeoutFlow, renovateFlow, deployFlow},
		Forge:    serverForge,
		Relay:    &hubsupervisor.HubActionRelay{Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }, Wake: waker},
		Counters: counters,
		Sink:     sink,
		Webhooks: webhooks,
		Watcher:  &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: fakeTags{repoID: "v2.0.0"}},
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/usr/bin/deploy"}, RequireApproval: true}},
				Runner:   deployExecRunner,
			},
			Approvals: approvals,
			Trains:    st,
			Adapter:   func(string, string) string { return "k8s" },
			Beads:     func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
		},
		Now:  func() time.Time { return now },
		Tick: time.Hour,
	})

	// Run all 6 flows + ReleaseTrainWatcher + webhook ingest concurrently.
	var wg sync.WaitGroup
	var closeoutErr, renovateErr error
	wg.Go(func() { _ = h.RunFlow(ctx, hubsupervisor.VaultFlowName) })
	wg.Go(func() { _ = h.RunFlow(ctx, supervisorflows.AlertsFlowName) })
	wg.Go(func() { _ = h.RunFlow(ctx, supervisorflows.UnblockFlowName) })
	wg.Go(func() { closeoutErr = h.RunFlow(ctx, supervisorflows.CloseoutFlowName) })
	wg.Go(func() { renovateErr = h.RunFlow(ctx, supervisorflows.RenovateFlowName) })
	wg.Go(func() { _ = h.RunFlow(ctx, supervisorflows.DeployFlowName) })
	wg.Go(func() { _ = h.WatchReleases(ctx) })
	wg.Go(func() {
		_, _ = h.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
			ID: "wh:1:0", ChannelName: "grafana", Timestamp: now.Format(time.RFC3339), Title: "DiskFull", Body: "FIRING DiskFull", Fingerprint: "disk-1", State: "firing",
		}})
	})
	wg.Wait()

	// 1. Release-train patch-only held capability PRs (#10, #11) while allowing patch PR #12.
	if !errors.Is(closeoutErr, hubcloseout.ErrMergeBlocked) {
		t.Fatalf("closeoutErr = %v, want ErrMergeBlocked", closeoutErr)
	}
	if renovateErr != nil {
		t.Fatalf("renovateErr = %v, want nil (held PR logged, patch PR merged)", renovateErr)
	}
	if got := mergedPRs(forge); !slices.Equal(got, []int{12}) {
		t.Fatalf("merged PRs in patch-only = %v, want only patch PR [12] (#10 and #11 held)", got)
	}

	// 2. UnblockFlow admitted upstream blocker into hub_drains and woke dispatcher.
	if waker.calls.Load() < 1 {
		t.Fatalf("waker calls = %d, want >= 1", waker.calls.Load())
	}

	// 3. AlertsFlow persisted both poll:feed and webhook:grafana state independently.
	alertKeys, err := (&hubsupervisor.HubAlertsStateStore{Store: st}).ListSources(ctx)
	if err != nil || !slices.Equal(alertKeys, []string{"poll:feed", "webhook:grafana"}) {
		t.Fatalf("alert flow state keys = %v, %v; want [poll:feed webhook:grafana]", alertKeys, err)
	}

	// 4. Ad-hoc deploy card preserved; DeployFlow card approved via QueueApprovalDecided executes DeployRunner.
	gotAdhoc, err := st.GetApproval(ctx, adhocCard.ApprovalID)
	if err != nil || gotAdhoc.Status != hubstore.ApprovalPending {
		t.Fatalf("ad-hoc card = %+v, %v; want pending", gotAdhoc, err)
	}
	pending, err := approvals.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("flow pending deploy cards = %+v, %v; want 1", pending, err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: pending[0].ID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: now,
	}); err != nil {
		t.Fatal(err)
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run(ctx)
	}()
	h.QueueApprovalDecided(hubstore.Approval{ApprovalID: pending[0].ID, HubRepoID: repoID, Kind: supervisorflows.DeployCardKind})
	select {
	case <-ranDeploy:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DeployRunner execution")
	}
	cancel()
	<-runDone

	if deployExecRunner.count() != 1 || !slices.Contains(tracker.closedIDs(), "co-dep") {
		t.Fatalf("deployExec=%d closed=%v, want 1 and co-dep closed", deployExecRunner.count(), tracker.closedIDs())
	}
}

func TestCloseoutSourceEnumeratesAcceptanceStagesWithTheirGate(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "ep-acc", Kind: string(drains.KindEpic), SetBy: "operator", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDrainCloseout(ctx, repoID, "ep-acc", &model.EpicCloseout{Epic: "ep-acc", Stage: model.CloseoutAcceptanceEscalated, PRNumber: 7}, 0); err != nil {
		t.Fatal(err)
	}
	waivedSHA := strings.Repeat("b", 40)
	tracker := newFakeDoltTracker("ep", beads.Record{
		ID: "ep-acc", Title: "Epic", IssueType: "epic", Notes: "openspec=demo-change",
		Metadata: json.RawMessage(`{"acceptance_json":{"schema_version":1,"status":"waived","head_sha":"` + waivedSHA +
			`","escalation_reason":"cap","waiver":{"head_sha":"` + waivedSHA + `","actor":"ops","actor_role":"admin","reason":"verified"}}}`),
	})
	src := &hubsupervisor.ServerCloseoutSource{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Acceptance: func(hubstore.Repo) (lifecycleconfig.Acceptance, error) {
			return lifecycleconfig.Acceptance{Mode: lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired}}, nil
		},
	}

	epics, err := src.Epics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(epics) != 1 {
		t.Fatalf("Epics = %+v, want the acceptance-escalated epic", epics)
	}
	e := epics[0]
	if e.Stage != model.CloseoutAcceptanceEscalated || e.Change != "demo-change" || !e.AcceptanceRequired ||
		e.AcceptanceStatus != acceptance.StatusWaived || e.AcceptanceHeadSHA != waivedSHA || e.AcceptanceWaivedSHA != waivedSHA {
		t.Fatalf("epic = %+v, want acceptance-escalated with the required gate, its status, head and admin waiver", e)
	}
}

func TestDeployRunnerBlanketAuthExecutesDangerousAndFailsClosed(t *testing.T) {
	t.Run("executes dangerous deploy under live blanket grant and records attestation and audit", func(t *testing.T) {
		ctx := context.Background()
		bare, headSHA := initBareUpstream(t, "")
		st := newStore(t)
		if err := st.UpsertRepo(ctx, hubstore.Repo{
			HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"dep-danger", "dep-guarded"} {
			if err := st.PutDrain(ctx, hubstore.Drain{
				HubRepoID: repoID, BeadID: id, Kind: string(drains.KindBead), SetAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
		}

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		exp := now.Add(2 * time.Hour)
		if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
			HubRepoID: repoID, GrantID: "grant-live", GrantedBy: "alice",
			GrantedAt: now, ExpiresAt: &exp, Note: "approved window",
		}); err != nil {
			t.Fatal(err)
		}

		meta, _ := json.Marshal(map[string]any{"files": []string{"terraform/main.tf"}})
		tracker := newFakeDoltTracker("dep",
			beads.Record{ID: "dep-danger", Title: "Apply prod Terraform", Labels: []string{"deploy", "infra"}, Metadata: meta},
			beads.Record{ID: "dep-guarded", Title: "Rotate prod Terraform", Labels: []string{"deploy", "prod"}, Metadata: meta},
		)
		approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
		counters := &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }}
		execRunner := &fakeRunner{}
		sink := &fakeSink{}

		cfg := config.DefaultSupervisor()
		cfg.Deploy.Enabled = true
		cfg.Deploy.RequireApproval = true

		deploySrc := &hubsupervisor.ServerDeploySource{
			Store:    st,
			Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
			Mirrors:  &hubcloseout.Mirrors{Dir: t.TempDir()},
			Counters: counters,
			Policy: func(hubstore.Repo) hubsupervisor.DeployRepoPolicy {
				return hubsupervisor.DeployRepoPolicy{
					RequireApproval: boolPtr(true),
					NeverUnattended: []string{"prod"},
				}
			},
			Now: func() time.Time { return now },
		}
		h := newHost(t, hubsupervisor.Options{
			Config:   cfg,
			Flows:    []supervisorflows.Flow{&supervisorflows.DeployFlow{Source: deploySrc, Approvals: approvals}},
			Counters: counters,
			Sink:     sink,
			Deploy: &hubsupervisor.DeployRunner{
				Executor: &hubdeploy.Executor{
					Adapters: map[string]hubdeploy.DeployAdapterConfig{
						"tf": {Command: []string{"/usr/bin/terraform"}, RequireApproval: true},
					},
					Runner: execRunner,
				},
				Approvals:  approvals,
				Trains:     st,
				DeployAuth: st,
				Audit:      st,
				Adapter:    func(string, string) string { return "tf" },
				Beads:      func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
				Now:        func() time.Time { return now },
			},
			Now: func() time.Time { return now },
		})

		if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
			t.Fatal(err)
		}
		if execRunner.count() != 1 {
			t.Fatalf("deploy exec count = %d, want 1 (dangerous deploy authorized by live blanket grant)", execRunner.count())
		}
		if !slices.Contains(tracker.closedIDs(), "dep-danger") || slices.Contains(tracker.closedIDs(), "dep-guarded") {
			t.Fatalf("closed = %v, want dep-danger closed and dep-guarded (never_unattended prod) left for a person", tracker.closedIDs())
		}

		// Attestation metadata and comment carry blanket grant provenance.
		rec, err := tracker.Show("dep-danger")
		if err != nil {
			t.Fatal(err)
		}
		var beadMeta map[string]json.RawMessage
		if err := json.Unmarshal(rec.Metadata, &beadMeta); err != nil {
			t.Fatalf("unmarshal bead metadata: %v", err)
		}
		var att supervisorflows.DeployAttestation
		if err := json.Unmarshal(beadMeta[supervisorflows.DeployAttestationMetadataKey], &att); err != nil {
			t.Fatalf("unmarshal attestation: %v", err)
		}
		if att.DecidedBy != supervisorflows.DeployDecidedByBlanket || att.GrantID != "grant-live" ||
			att.GrantedBy != "alice" || att.Scope.Commit != headSHA {
			t.Fatalf("attestation = %+v, want blanket grant-live by alice at %s", att, headSHA)
		}
		comments := tracker.getComments("dep-danger")
		if len(comments) != 1 || !strings.Contains(comments[0], "grant_id=grant-live") || !strings.Contains(comments[0], "granted_by=alice") {
			t.Fatalf("comments = %v, want blanket comment with grant_id and granted_by", comments)
		}

		// Audit entry records decidedBy="blanket" and grantId.
		audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
		if err != nil || len(audits) != 1 {
			t.Fatalf("audits = %+v, %v; want 1", audits, err)
		}
		if audits[0].Outcome != hubstore.AuditOK {
			t.Fatalf("audit outcome = %q (reason %q), want ok", audits[0].Outcome, audits[0].Reason)
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(audits[0].DetailJSON), &detail); err != nil {
			t.Fatalf("unmarshal audit detail: %v", err)
		}
		if detail["decidedBy"] != supervisorflows.DeployDecidedByBlanket || detail["grantId"] != "grant-live" {
			t.Fatalf("audit detail = %v, want decidedBy=blanket grantId=grant-live", detail)
		}
	})

	t.Run("fails closed when blanket grant is revoked or expired mid-flight or under deploy_hold", func(t *testing.T) {
		cases := []struct {
			name       string
			setup      func(t *testing.T, ctx context.Context, st hubstore.Store, now time.Time) time.Time
			wantReason string
		}{
			{
				name: "revoked mid-flight",
				setup: func(t *testing.T, ctx context.Context, st hubstore.Store, now time.Time) time.Time {
					exp := now.Add(time.Hour)
					if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
						HubRepoID: repoID, GrantID: "grant-rev", GrantedBy: "alice", GrantedAt: now, ExpiresAt: &exp,
					}); err != nil {
						t.Fatal(err)
					}
					if _, _, err := st.RevokeDeployAuth(ctx, repoID, "alice", "stop", now.Add(time.Minute)); err != nil {
						t.Fatal(err)
					}
					return now.Add(2 * time.Minute)
				},
				wantReason: hubdeploy.ErrApprovalRequired.Error(),
			},
			{
				name: "expired mid-flight",
				setup: func(t *testing.T, ctx context.Context, st hubstore.Store, now time.Time) time.Time {
					exp := now.Add(time.Minute)
					if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
						HubRepoID: repoID, GrantID: "grant-exp", GrantedBy: "alice", GrantedAt: now, ExpiresAt: &exp,
					}); err != nil {
						t.Fatal(err)
					}
					return exp // exactly at expiry -> inactive
				},
				wantReason: hubdeploy.ErrApprovalRequired.Error(),
			},
			{
				name: "an admin release owner holds blanket deploys",
				setup: func(t *testing.T, ctx context.Context, st hubstore.Store, now time.Time) time.Time {
					if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
						HubRepoID: repoID, GrantID: "grant-owned", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
					}); err != nil {
						t.Fatal(err)
					}
					if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
						HubRepoID: repoID, OwnerRole: hubserver.RoleAdmin, OwnerName: "aaron", Now: now,
					}); err != nil {
						t.Fatal(err)
					}
					return now
				},
				wantReason: hubdeploy.ErrApprovalRequired.Error(),
			},
			{
				name: "deploy_hold overrides live blanket grant",
				setup: func(t *testing.T, ctx context.Context, st hubstore.Store, now time.Time) time.Time {
					exp := now.Add(time.Hour)
					if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
						HubRepoID: repoID, GrantID: "grant-held", GrantedBy: "alice", GrantedAt: now, ExpiresAt: &exp,
					}); err != nil {
						t.Fatal(err)
					}
					if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
						HubRepoID: repoID, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "freeze",
					}); err != nil {
						t.Fatal(err)
					}
					return now
				},
				wantReason: hubdeploy.ErrDeployHold.Error(),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				st := newStore(t)
				if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
					t.Fatal(err)
				}
				baseNow := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
				runNow := tc.setup(t, ctx, st, baseNow)

				approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return baseNow }}
				cardID := "deploy-midflight-1"
				details, _ := json.Marshal(supervisorflows.DeployCardDetails{
					Dangerous: true,
					Matches:   []string{"terraform/main.tf"},
					Bead:      "dep-mf",
					Files:     []string{"terraform/main.tf"},
					Commit:    shaA,
				})
				if err := approvals.Publish(ctx, supervisorflows.DeployCard{
					ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: repoID,
					Summary: "Deploy Terraform", Details: string(details),
				}); err != nil {
					t.Fatal(err)
				}
				if err := approvals.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved under blanket deploy authorization (grant stale)"); err != nil {
					t.Fatal(err)
				}

				execRunner := &fakeRunner{}
				sink := &fakeSink{}
				// Stale wake facts claim decided_by="blanket"; DeployRunner must re-check live store state.
				staleWake := supervisorflows.WakeException{
					Kind:     supervisorflows.WakeDeployExec,
					Severity: supervisorflows.WakeActionable,
					Repo:     repoID,
					Target:   "dep-mf",
					Summary:  "deploy dep-mf is approved",
					Facts: map[string]any{
						"card_id": cardID,
						"approval_attestation": map[string]any{
							"decided_by": supervisorflows.DeployDecidedByBlanket,
							"grant_id":   "grant-stale",
						},
					},
					DedupKey: "deploy|deploy-exec|" + repoID + "|" + cardID,
				}
				h := newHost(t, hubsupervisor.Options{
					Config:   config.DefaultSupervisor(),
					Flows:    []supervisorflows.Flow{fakeWakeFlow{name: supervisorflows.DeployFlowName, wake: staleWake}},
					Counters: &hubsupervisor.Counters{Store: st, Now: func() time.Time { return runNow }},
					Sink:     sink,
					Deploy: &hubsupervisor.DeployRunner{
						Executor: &hubdeploy.Executor{
							Adapters: map[string]hubdeploy.DeployAdapterConfig{
								"tf": {Command: []string{"/usr/bin/terraform"}, RequireApproval: true},
							},
							Runner: execRunner,
						},
						Approvals:  approvals,
						Trains:     st,
						DeployAuth: st,
						Audit:      st,
						Adapter:    func(string, string) string { return "tf" },
						Now:        func() time.Time { return runNow },
					},
					Now: func() time.Time { return runNow },
				})

				if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
					t.Fatal(err)
				}
				if execRunner.count() != 0 {
					t.Fatalf("deploy executed %d time(s), want 0 (fail closed)", execRunner.count())
				}
				failedWakes := 0
				for _, w := range sink.got() {
					if w.GetKind() == hubsupervisor.WakeDeployFailed {
						failedWakes++
					}
				}
				if failedWakes != 1 {
					t.Fatalf("wakes = %v, want 1 %s", sink.got(), hubsupervisor.WakeDeployFailed)
				}
				audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
				if err != nil || len(audits) != 1 {
					t.Fatalf("audits = %+v, %v; want 1", audits, err)
				}
				if audits[0].Outcome != hubstore.AuditDenied || !strings.Contains(audits[0].Reason, tc.wantReason) {
					t.Fatalf("audit = outcome=%q reason=%q, want denied containing %q", audits[0].Outcome, audits[0].Reason, tc.wantReason)
				}
			})
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A live blanket grant never stands in for a person on a needs-human deploy
// bead in DeployRunner: neither a flow auto-approval nor a card the flow
// settled under the grant runs it, while a person's approval still does. A
// refused grant never adds a gate either: a deploy that needs no approval runs
// as it would with no grant.
func TestDeployRunnerBlanketGrantSkipsGuardedBeads(t *testing.T) {
	cases := []struct {
		name            string
		requireApproval bool
		// adapterOpen runs the adapter with RequireApproval=false.
		adapterOpen bool
		// decidedBy resolves the pending card after a first tick without a
		// grant; "" grants up front and runs a single tick.
		decidedBy, note string
		wantExecs       int
	}{
		{name: "flow auto-approval under a grant", requireApproval: false, wantExecs: 0},
		{
			name: "card settled under a grant", requireApproval: true, decidedBy: hubsupervisor.DefaultActor,
			note: "approved under blanket deploy authorization (grant g by alice)", wantExecs: 0,
		},
		{name: "person-approved card", requireApproval: true, decidedBy: "alice", wantExecs: 1},
		{name: "auto-approved deploy needing no approval", requireApproval: false, adapterOpen: true, wantExecs: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bare, _ := initBareUpstream(t, "")
			st := newStore(t)
			if err := st.UpsertRepo(ctx, hubstore.Repo{
				HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.PutDrain(ctx, hubstore.Drain{
				HubRepoID: repoID, BeadID: "dep-x", Kind: string(drains.KindBead), SetAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
			grant := func() {
				if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
					HubRepoID: repoID, GrantID: "g", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
				}); err != nil {
					t.Fatal(err)
				}
			}
			meta, _ := json.Marshal(map[string]any{"files": []string{"README.md"}})
			tracker := newFakeDoltTracker("dep",
				beads.Record{ID: "dep-x", Title: "Ship docs", Labels: []string{"deploy", "needs-human"}, Metadata: meta})
			approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
			counters := &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }}
			execRunner := &fakeRunner{}
			cfg := config.DefaultSupervisor()
			cfg.Deploy.Enabled = true
			cfg.Deploy.RequireApproval = tc.requireApproval
			h := newHost(t, hubsupervisor.Options{
				Config: cfg,
				Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{Source: &hubsupervisor.ServerDeploySource{
					Store:    st,
					Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
					Mirrors:  &hubcloseout.Mirrors{Dir: t.TempDir()},
					Counters: counters,
					Policy: func(hubstore.Repo) hubsupervisor.DeployRepoPolicy {
						return hubsupervisor.DeployRepoPolicy{RequireApproval: boolPtr(tc.requireApproval)}
					},
					Now: func() time.Time { return now },
				}, Approvals: approvals}},
				Counters: counters,
				Sink:     &fakeSink{},
				Deploy: &hubsupervisor.DeployRunner{
					Executor: &hubdeploy.Executor{
						Adapters: map[string]hubdeploy.DeployAdapterConfig{"prod": {Command: []string{"/bin/true"}, RequireApproval: !tc.adapterOpen}},
						Runner:   execRunner,
					},
					Approvals:  approvals,
					Trains:     st,
					DeployAuth: st,
					Audit:      st,
					Adapter:    func(string, string) string { return "prod" },
					Beads:      func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
					Now:        func() time.Time { return now },
				},
				Now: func() time.Time { return now },
			})
			if tc.decidedBy == "" {
				grant()
			}
			if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			if tc.decidedBy != "" {
				pending, err := approvals.Pending(ctx)
				if err != nil || len(pending) != 1 {
					t.Fatalf("pending deploy cards = %+v, %v; want 1", pending, err)
				}
				if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
					ApprovalID: pending[0].ID, Status: hubstore.ApprovalApproved, DecidedBy: tc.decidedBy, Note: tc.note, Now: now,
				}); err != nil {
					t.Fatal(err)
				}
				grant()
				if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
					t.Fatal(err)
				}
			}
			if got := execRunner.count(); got != tc.wantExecs {
				t.Fatalf("deploy execs = %d, want %d", got, tc.wantExecs)
			}
		})
	}
}

// grantOnlyReader reads deploy grants but not release owners.
type grantOnlyReader struct{ st hubstore.Store }

func (g grantOnlyReader) GetDeployAuth(ctx context.Context, hubRepoID string) (hubstore.DeployAuth, error) {
	return g.st.GetDeployAuth(ctx, hubRepoID)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// DeployRunner fails closed on an active grant it cannot fully vet: a grant
// reader that cannot read release owners.
func TestDeployRunnerBlanketGrantFailsClosedWithoutOwnerReader(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: repoID, GrantID: "g", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
	}); err != nil {
		t.Fatal(err)
	}
	approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
	cardID := "deploy-fc-1"
	details, _ := json.Marshal(supervisorflows.DeployCardDetails{
		Dangerous: true, Matches: []string{"terraform/main.tf"}, Bead: "dep-ok",
		Files: []string{"terraform/main.tf"}, Commit: shaA,
	})
	if err := approvals.Publish(ctx, supervisorflows.DeployCard{
		ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: repoID, Summary: "Deploy Terraform", Details: string(details),
	}); err != nil {
		t.Fatal(err)
	}
	tracker := newFakeDoltTracker("dep", beads.Record{ID: "dep-ok", Title: "Apply Terraform", Labels: []string{"deploy"}})
	execRunner := &fakeRunner{}
	wake := supervisorflows.WakeException{
		Kind: supervisorflows.WakeDeployExec, Severity: supervisorflows.WakeActionable, Repo: repoID, Target: "dep-ok",
		Summary: "deploy is approved", Facts: map[string]any{"card_id": cardID},
		DedupKey: "deploy|deploy-exec|" + repoID + "|" + cardID,
	}
	h := newHost(t, hubsupervisor.Options{
		Config:   config.DefaultSupervisor(),
		Flows:    []supervisorflows.Flow{fakeWakeFlow{name: supervisorflows.DeployFlowName, wake: wake}},
		Counters: &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }},
		Sink:     &fakeSink{},
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"tf": {Command: []string{"/usr/bin/terraform"}, RequireApproval: true}},
				Runner:   execRunner,
			},
			Approvals:  approvals,
			Trains:     st,
			DeployAuth: grantOnlyReader{st: st}, // cannot read release owners
			Audit:      st,
			Adapter:    func(string, string) string { return "tf" },
			Beads:      func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
			Now:        func() time.Time { return now },
		},
		Now: func() time.Time { return now },
	})
	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if execRunner.count() != 0 {
		t.Fatalf("deploy executed %d time(s), want 0 (fail closed)", execRunner.count())
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
	if err != nil || len(audits) != 1 {
		t.Fatalf("audits = %+v, %v; want 1", audits, err)
	}
	if audits[0].Outcome != hubstore.AuditDenied || !strings.Contains(audits[0].Reason, hubdeploy.ErrApprovalRequired.Error()) {
		t.Fatalf("audit = outcome=%q reason=%q, want denied approval-required", audits[0].Outcome, audits[0].Reason)
	}
}

// verifyRunnerFixture is a blanket-settled deploy card for a clean bead under a
// live grant, handed to a DeployRunner with a real executor (fake process
// runner) whose VerifyCommit hook is verify.
type verifyRunnerFixture struct {
	st        hubstore.Store
	tracker   *fakeDoltTracker
	execs     *fakeRunner
	sink      *fakeSink
	host      *hubsupervisor.Host
	verifies  int
	verifyErr error
	// during runs inside VerifyCommit, while the server would wait on git.
	during func(t *testing.T)
	// onTrainRead, when set, runs after the runner's n-th release-train read.
	onTrainRead func(n int)
	trainReads  int
}

// hookedTrains counts the runner's release-train reads and runs the fixture's
// onTrainRead hook after each one.
type hookedTrains struct{ f *verifyRunnerFixture }

func (h hookedTrains) GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error) {
	rt, err := h.f.st.GetReleaseTrain(ctx, hubRepoID)
	h.f.trainReads++
	if h.f.onTrainRead != nil {
		h.f.onTrainRead(h.f.trainReads)
	}
	return rt, err
}

func newVerifyRunnerFixture(t *testing.T) *verifyRunnerFixture {
	t.Helper()
	return newVerifyRunnerFixtureDecidedBy(t, "")
}

// newVerifyRunnerFixtureDecidedBy is newVerifyRunnerFixture with the card
// approved by decider, a person; "" settles it under the blanket grant.
func newVerifyRunnerFixtureDecidedBy(t *testing.T, decider string) *verifyRunnerFixture {
	t.Helper()
	ctx := context.Background()
	f := &verifyRunnerFixture{st: newStore(t), execs: &fakeRunner{}, sink: &fakeSink{}}
	if err := f.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if _, err := f.st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: repoID, GrantID: "g", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
	}); err != nil {
		t.Fatal(err)
	}
	approvals := &hubsupervisor.Approvals{Store: f.st, Now: func() time.Time { return now }}
	cardID := "deploy-verify-1"
	details, _ := json.Marshal(supervisorflows.DeployCardDetails{Bead: "dep-v", Files: []string{"README.md"}, Commit: shaA})
	if err := approvals.Publish(ctx, supervisorflows.DeployCard{
		ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: repoID, Summary: "Deploy", Details: string(details),
	}); err != nil {
		t.Fatal(err)
	}
	resolve := func() error {
		return approvals.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved under blanket deploy authorization (grant g by alice)")
	}
	if decider != "" {
		resolve = func() error {
			person := &hubsupervisor.Approvals{Store: f.st, Actor: decider, Now: func() time.Time { return now }}
			return person.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved by "+decider)
		}
	}
	if err := resolve(); err != nil {
		t.Fatal(err)
	}
	f.tracker = newFakeDoltTracker("dep", beads.Record{ID: "dep-v", Title: "Ship", Labels: []string{"deploy"}})
	wake := supervisorflows.WakeException{
		Kind: supervisorflows.WakeDeployExec, Severity: supervisorflows.WakeActionable, Repo: repoID, Target: "dep-v",
		Summary: "deploy is approved", Facts: map[string]any{"card_id": cardID},
		DedupKey: "deploy|deploy-exec|" + repoID + "|" + cardID,
	}
	f.host = newHost(t, hubsupervisor.Options{
		Config:   config.DefaultSupervisor(),
		Flows:    []supervisorflows.Flow{fakeWakeFlow{name: supervisorflows.DeployFlowName, wake: wake}},
		Counters: &hubsupervisor.Counters{Store: f.st, Now: func() time.Time { return now }},
		Sink:     f.sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"prod": {Command: []string{"/bin/true"}, RequireApproval: true}},
				Runner:   f.execs,
			},
			Approvals:  approvals,
			Trains:     hookedTrains{f},
			DeployAuth: f.st,
			Audit:      f.st,
			Adapter:    func(string, string) string { return "prod" },
			Beads:      func(string) (hubsupervisor.DeployBeads, error) { return f.tracker, nil },
			VerifyCommit: func(_ context.Context, hubRepoID, commit string) error {
				f.verifies++
				if hubRepoID != repoID || commit != shaA {
					t.Errorf("VerifyCommit(%q, %q), want (%q, %q)", hubRepoID, commit, repoID, shaA)
				}
				if f.during != nil {
					f.during(t)
				}
				return f.verifyErr
			},
			Now: func() time.Time { return now },
		},
		Now: func() time.Time { return now },
	})
	return f
}

func (f *verifyRunnerFixture) setHold(t *testing.T) {
	t.Helper()
	if err := f.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{
		HubRepoID: repoID, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "incident",
	}); err != nil {
		t.Fatal(err)
	}
}

// refused asserts the adapter never ran, one deploy.exec audit is denied with
// a reason containing want, and one deploy-failed wake was raised.
func (f *verifyRunnerFixture) refused(t *testing.T, want string) {
	t.Helper()
	if n := f.execs.count(); n != 0 {
		t.Fatalf("deploy executed %d time(s), want 0", n)
	}
	audits, err := f.st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
	if err != nil || len(audits) != 1 {
		t.Fatalf("deploy.exec audits = %+v, %v; want 1", audits, err)
	}
	if audits[0].Outcome != hubstore.AuditDenied || !strings.Contains(audits[0].Reason, want) {
		t.Fatalf("audit = outcome %q reason %q, want denied containing %q", audits[0].Outcome, audits[0].Reason, want)
	}
	failed := 0
	for _, w := range f.sink.got() {
		if w.GetKind() == hubsupervisor.WakeDeployFailed {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("wakes = %v, want 1 %s", f.sink.got(), hubsupervisor.WakeDeployFailed)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// DeployRunner verifies the commit first and reads the hold, the grant and the
// bead's labels only after it, right before the command: a hold, a revocation
// or a guardrail label set while the server waits on git stops the deploy.
func TestDeployRunnerRereadsHoldGrantAndLabelsAfterVerifyingTheCommit(t *testing.T) {
	cases := []struct {
		name   string
		during func(t *testing.T, f *verifyRunnerFixture)
		want   string // "" means the deploy runs
	}{
		{name: "nothing changes", want: ""},
		{name: "deploy_hold set", during: func(t *testing.T, f *verifyRunnerFixture) { f.setHold(t) }, want: hubdeploy.ErrDeployHold.Error()},
		{name: "grant revoked", during: func(t *testing.T, f *verifyRunnerFixture) {
			if _, _, err := f.st.RevokeDeployAuth(context.Background(), repoID, "alice", "stop", time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
		}, want: hubdeploy.ErrApprovalRequired.Error()},
		{name: "needs-human added", during: func(t *testing.T, f *verifyRunnerFixture) {
			if err := f.tracker.AddLabel("dep-v", "needs-human"); err != nil {
				t.Fatal(err)
			}
		}, want: hubdeploy.ErrApprovalRequired.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyRunnerFixture(t)
			if tc.during != nil {
				f.during = func(t *testing.T) { tc.during(t, f) }
			}
			if err := f.host.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			if f.verifies != 1 {
				t.Fatalf("VerifyCommit calls = %d, want 1", f.verifies)
			}
			if tc.want == "" {
				if n := f.execs.count(); n != 1 {
					t.Fatalf("deploy executed %d time(s), want 1", n)
				}
				return
			}
			f.refused(t, tc.want)
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A held deploy is refused with ErrDeployHold without waiting on git.
func TestDeployRunnerHeldDeploySkipsCommitVerification(t *testing.T) {
	f := newVerifyRunnerFixture(t)
	f.setHold(t)
	// A verification refusal would win if VerifyCommit ran first, so the
	// deploy_hold refusal below proves hold precedence observably.
	f.verifyErr = fmt.Errorf("%w", hubdeploy.ErrCommitNotOnDefaultBranch)
	if err := f.host.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if f.verifies != 0 {
		t.Fatalf("VerifyCommit calls = %d, want 0 under deploy_hold", f.verifies)
	}
	f.refused(t, hubdeploy.ErrDeployHold.Error())
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A hold seen on the first release-train read skips the commit check, so the
// deploy stays refused with ErrDeployHold even when the hold is lifted before
// the last read: an unverified commit never runs.
func TestDeployRunnerHoldLiftedAfterTheFirstReadStaysRefused(t *testing.T) {
	for _, decider := range []string{"", "bob"} {
		t.Run("decided by "+cmp.Or(decider, "blanket grant"), func(t *testing.T) {
			testHoldLiftedAfterTheFirstRead(t, newVerifyRunnerFixtureDecidedBy(t, decider))
		})
	}
}

func testHoldLiftedAfterTheFirstRead(t *testing.T, f *verifyRunnerFixture) {
	t.Helper()
	f.setHold(t)
	f.onTrainRead = func(n int) {
		if n == 1 {
			if err := f.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{
				HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
			}); err != nil {
				t.Error(err)
			}
		}
	}
	if err := f.host.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if f.trainReads < 2 {
		t.Fatalf("release-train reads = %d, want the hold re-read before the command", f.trainReads)
	}
	if f.verifies != 0 {
		t.Fatalf("VerifyCommit calls = %d, want 0 under the first read's deploy_hold", f.verifies)
	}
	f.refused(t, hubdeploy.ErrDeployHold.Error())
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A newer deploy card of the same bead, adapter and commit (one a refused
// POST /deploy opened for a person) governs instead of the card the flow
// settled under a live grant: a person's rejection is never overridden, and a
// pending or person-approved card is the route's to run, so the settled card
// never deploys that commit on its own.
func TestDeployRunnerDefersASettledCardToANewerCard(t *testing.T) {
	cases := []struct {
		name   string
		status string // "" leaves the newer card pending
		want   string
	}{
		{name: "rejected", status: hubstore.ApprovalRejected, want: "a person rejected deploy card"},
		{name: "approved", status: hubstore.ApprovalApproved, want: "superseded by deploy card"},
		{name: "pending", want: "superseded by deploy card"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newVerifyRunnerFixture(t)
			later := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
			newer, err := f.st.PutApproval(ctx, hubstore.Approval{
				HubRepoID: repoID, Kind: supervisorflows.DeployCardKind, TargetRef: "dep-v", Summary: "Deploy prod for dep-v",
				DetailsJSON: `{"adapter":"prod","bead":"dep-v","commit":"` + shaA + `"}`, CreatedAt: later,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.status != "" {
				if err := f.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
					ApprovalID: newer.ApprovalID, Status: tc.status, DecidedBy: "admin-token-file", Now: later,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.host.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			f.refused(t, tc.want)
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A staging run whose commit is not on the default branch is refused and
// audited as a denied release_plan.staging.exec without running the adapter.
func TestRunStagingAuditsAVerifyCommitRefusal(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	execs := &fakeRunner{}
	runner := &hubsupervisor.DeployRunner{
		Executor: &hubdeploy.Executor{
			Adapters: map[string]hubdeploy.DeployAdapterConfig{"staging": {Command: []string{"/bin/true"}}},
			Runner:   execs,
		},
		Trains: st,
		Audit:  st,
		VerifyCommit: func(context.Context, string, string) error {
			return fmt.Errorf("%w: commit is on epic/x", hubdeploy.ErrCommitNotOnDefaultBranch)
		},
	}
	_, err := runner.RunStaging(ctx, hubsupervisor.StagingRequest{
		Adapter: "staging", HubRepoID: repoID, PlanID: "plan-1", RCTag: "v1.0.0-rc.1", HeadSHA: shaA,
	})
	if !errors.Is(err, hubdeploy.ErrCommitNotOnDefaultBranch) {
		t.Fatalf("RunStaging err = %v, want ErrCommitNotOnDefaultBranch", err)
	}
	if n := execs.count(); n != 0 {
		t.Fatalf("staging adapter ran %d time(s), want 0", n)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "release_plan.staging.exec"})
	if err != nil || len(audits) != 1 || audits[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("staging audits = %+v, %v; want 1 denied", audits, err)
	}
}

func TestServerCloseoutSourceStampsReleaseOwnerAndFailsClosedOnCorruptRecord(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "ep-1", Kind: string(drains.KindEpic), SetBy: "operator", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDrainCloseout(ctx, repoID, "ep-1", &model.EpicCloseout{Epic: "ep-1", Stage: model.CloseoutPROpen, PRNumber: 7}, 0); err != nil {
		t.Fatal(err)
	}
	tracker := newFakeDoltTracker("ep", beads.Record{ID: "ep-1", Title: "Epic", IssueType: "epic"})
	src := &hubsupervisor.ServerCloseoutSource{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	}

	if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: repoID, OwnerRole: hubserver.RoleAdmin, OwnerName: "aaron", PRs: []int{7, 9}, Now: time.Unix(1_700_000_000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	epics, err := src.Epics(ctx)
	if err != nil || len(epics) != 1 {
		t.Fatalf("Epics = %+v, %v; want 1 epic", epics, err)
	}
	if !epics[0].ReleaseOwnerHeld || !slices.Equal(epics[0].ReleaseOwnerPRs, []int{7, 9}) {
		t.Fatalf("epic owner fields = held:%v prs:%v, want held:true prs:[7 9]", epics[0].ReleaseOwnerHeld, epics[0].ReleaseOwnerPRs)
	}

	if err := st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	epics, err = src.Epics(ctx)
	if err != nil || len(epics) != 1 || epics[0].ReleaseOwnerHeld || len(epics[0].ReleaseOwnerPRs) != 0 {
		t.Fatalf("after return Epics = %+v, %v; want unheld", epics, err)
	}

	if err := st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: repoID, SchemaVersion: 1, StateJSON: "{corrupt",
	}); err != nil {
		t.Fatal(err)
	}
	if epics, err := src.Epics(ctx); err == nil || len(epics) != 0 {
		t.Fatalf("corrupt release owner Epics = %+v, %v; want fail-closed error", epics, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The runner applies the deploy route's cross-bead check before it deploys a
// card settled under a live grant: another bead's deploy card of the same
// adapter (or none) and commit that a person rejected, or that is for a
// guarded bead, refuses the grant, and so does a deploy bead that is closed.
// A person-approved card of another bead does not hold the deploy back.
func TestDeployRunnerRefusesTheGrantWhenAnotherBeadsCardHoldsTheCommit(t *testing.T) {
	cases := []struct {
		name  string
		other string // bead of the other card
		// labels of the other bead; nil leaves it out of the tracker.
		labels  []string
		adapter string // recorded on the other card; "" records none
		status  string // "" leaves the other card pending
		by      string
		closeX  bool
		want    string // "" means the deploy runs
	}{
		{name: "another bead's card rejected by a person", other: "dep-d", labels: []string{"deploy"}, adapter: "prod",
			status: hubstore.ApprovalRejected, by: "alice", want: "was rejected by a person"},
		{name: "a rejected card naming no adapter", other: "dep-d", labels: []string{"deploy"},
			status: hubstore.ApprovalRejected, by: "alice", want: "was rejected by a person"},
		{name: "a pending card for a guarded bead", other: "dep-g", labels: []string{"deploy", "needs-human"}, adapter: "prod",
			want: "is for a guarded bead"},
		{name: "the deploy bead is closed", closeX: true, want: "is closed"},
		{name: "another adapter's rejection", other: "dep-d", labels: []string{"deploy"}, adapter: "staging",
			status: hubstore.ApprovalRejected, by: "alice"},
		{name: "a person approved another bead's card", other: "dep-g", labels: []string{"deploy", "needs-human"}, adapter: "prod",
			status: hubstore.ApprovalApproved, by: "alice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newVerifyRunnerFixture(t)
			if tc.other != "" {
				f.tracker.mu.Lock()
				f.tracker.records[tc.other] = beads.Record{ID: tc.other, Status: beads.StatusOpen, Labels: tc.labels}
				f.tracker.mu.Unlock()
				details := `{"bead":"` + tc.other + `","commit":"` + shaA + `"}`
				if tc.adapter != "" {
					details = `{"adapter":"` + tc.adapter + `","bead":"` + tc.other + `","commit":"` + shaA + `"}`
				}
				card, err := f.st.PutApproval(ctx, hubstore.Approval{
					HubRepoID: repoID, Kind: supervisorflows.DeployCardKind, TargetRef: tc.other, Summary: "Deploy " + tc.other,
					DetailsJSON: details,
				})
				if err != nil {
					t.Fatal(err)
				}
				if tc.status != "" {
					if err := f.st.ResolveApproval(ctx, hubstore.ApprovalDecision{
						ApprovalID: card.ApprovalID, Status: tc.status, DecidedBy: tc.by, Now: time.Now(),
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.closeX {
				if err := f.tracker.Close("dep-v", "done"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.host.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if n := f.execs.count(); n != 1 {
					t.Fatalf("deploy executed %d time(s), want 1", n)
				}
				return
			}
			f.refused(t, tc.want)
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The deploy flow does not settle a clean deploy bead's card under a live
// grant while another bead's deploy card of the same commit was rejected by
// a person: under require_approval the card stays pending for a person, and
// nothing reaches the runner.
func TestDeployFlowKeepsTheCardPendingWhenAnotherBeadsRejectedCardHoldsTheCommit(t *testing.T) {
	ctx := context.Background()
	bare, headSHA := initBareUpstream(t, "")
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: repoID, RepoName: "tehomio/alpha", GitRemoteURL: bare, DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repoID, BeadID: "dep-x", Kind: string(drains.KindBead), SetAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: repoID, GrantID: "g", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
	}); err != nil {
		t.Fatal(err)
	}
	rejected, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: repoID, Kind: supervisorflows.DeployCardKind, TargetRef: "dep-d", Summary: "Deploy dep-d",
		DetailsJSON: `{"bead":"dep-d","commit":"` + headSHA + `"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: rejected.ApprovalID, Status: hubstore.ApprovalRejected, DecidedBy: "alice", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"files": []string{"README.md"}})
	tracker := newFakeDoltTracker("dep",
		beads.Record{ID: "dep-x", Title: "Ship docs", Labels: []string{"deploy"}, Metadata: meta},
		beads.Record{ID: "dep-d", Title: "Ship docs too", Labels: []string{"deploy"}, Status: beads.StatusClosed})
	beadsFor := func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil }
	adapter := func(string, string) string { return "prod" }
	approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
	approvals.BlanketGuard = hubsupervisor.NewBlanketGuard(st, beadsFor, nil, adapter)
	counters := &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }}
	execRunner := &fakeRunner{}
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled = true
	cfg.Deploy.RequireApproval = true
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{Source: &hubsupervisor.ServerDeploySource{
			Store:    st,
			Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
			Mirrors:  &hubcloseout.Mirrors{Dir: t.TempDir()},
			Counters: counters,
			Policy: func(hubstore.Repo) hubsupervisor.DeployRepoPolicy {
				return hubsupervisor.DeployRepoPolicy{RequireApproval: boolPtr(true)}
			},
			Now: func() time.Time { return now },
		}, Approvals: approvals}},
		Counters: counters,
		Sink:     &fakeSink{},
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"prod": {Command: []string{"/bin/true"}, RequireApproval: true}},
				Runner:   execRunner,
			},
			Approvals: approvals, Trains: st, DeployAuth: st, Audit: st, Adapter: adapter, Beads: beadsFor,
			Now: func() time.Time { return now },
		},
		Now: func() time.Time { return now },
	})
	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	pending, err := approvals.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending deploy cards = %+v, %v; want dep-x's card left pending for a person", pending, err)
	}
	if d, _ := supervisorflows.ParseDeployCardDetails(pending[0].Details); d.Bead != "dep-x" || d.Commit != headSHA {
		t.Fatalf("pending card details = %+v, want dep-x at %s", d, headSHA)
	}
	if n := execRunner.count(); n != 0 {
		t.Fatalf("deploy executed %d time(s), want 0", n)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
	if err != nil || len(audits) != 0 {
		t.Fatalf("deploy.exec audits = %+v, %v; want none (nothing settled, nothing dispatched)", audits, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The runner reads the hold and the grant last, after the tracker reads of
// the blanket guardrail: a hold or a revocation set while the tracker is
// slow still stops the command.
func TestDeployRunnerReadsHoldAndGrantAfterTheTrackerReads(t *testing.T) {
	cases := []struct {
		name   string
		during func(t *testing.T, f *verifyRunnerFixture)
		want   string
	}{
		{name: "deploy_hold set", during: func(t *testing.T, f *verifyRunnerFixture) { f.setHold(t) }, want: hubdeploy.ErrDeployHold.Error()},
		{name: "grant revoked", during: func(t *testing.T, f *verifyRunnerFixture) {
			if _, _, err := f.st.RevokeDeployAuth(context.Background(), repoID, "alice", "stop", time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
		}, want: hubdeploy.ErrApprovalRequired.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyRunnerFixture(t)
			once := false
			f.tracker.onShow = func(string) {
				if !once {
					once = true
					tc.during(t, f)
				}
			}
			if err := f.host.RunFlow(context.Background(), supervisorflows.DeployFlowName); err != nil {
				t.Fatal(err)
			}
			if !once {
				t.Fatal("the runner never read the bead from the tracker")
			}
			f.refused(t, tc.want)
		})
	}
}

func TestDeployRunnerVaultPreflightFailureAuditsDeniedAndPropagatesFacts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
	cardID := "deploy-preflight-1"
	details, _ := json.Marshal(supervisorflows.DeployCardDetails{Bead: "dep-pf", Files: []string{"cmd/main.go"}, Commit: strings.Repeat("a", 40)})
	if err := approvals.Publish(ctx, supervisorflows.DeployCard{
		ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: repoID, Summary: "Deploy", Details: string(details),
	}); err != nil {
		t.Fatal(err)
	}
	person := &hubsupervisor.Approvals{Store: st, Actor: "alice", Now: func() time.Time { return now }}
	if err := person.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved by alice"); err != nil {
		t.Fatal(err)
	}

	pf := &hubdeploy.FakeVaultPreflighter{
		Results: []hubdeploy.VaultPreflightResult{
			{SecretID: "adapter-secret", Verdict: hubdeploy.PreflightVerdictPresent},
			{
				SecretID:      "repo-secret",
				Verdict:       "policy-denied",
				Mount:         "kv",
				Path:          "app/secret",
				ReaderChecked: true,
				ReaderExists:  true,
				ReaderAllowed: false,
				DeniedActor:   "reader",
			},
		},
	}
	execRunner := &fakeRunner{}
	sink := &fakeSink{}
	wake := supervisorflows.WakeException{
		Kind: supervisorflows.WakeDeployExec, Severity: supervisorflows.WakeActionable, Repo: repoID, Target: "dep-pf",
		Summary: "deploy is approved", Facts: map[string]any{"card_id": cardID},
		DedupKey: "deploy|deploy-exec|" + repoID + "|" + cardID,
	}
	h := newHost(t, hubsupervisor.Options{
		Config:   config.DefaultSupervisor(),
		Flows:    []supervisorflows.Flow{fakeWakeFlow{name: supervisorflows.DeployFlowName, wake: wake}},
		Counters: &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }},
		Sink:     sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{
					"prod": {
						Command:         []string{"/bin/true"},
						RequireApproval: true,
						PreflightVault:  []hubdeploy.VaultPreflightSpec{{SecretID: "adapter-secret"}},
					},
				},
				VaultPreflight: pf,
				Runner:         execRunner,
			},
			Approvals: approvals,
			Trains:    st,
			Audit:     st,
			Adapter:   func(string, string) string { return "prod" },
			Preflight: func(hubRepoID string) []hubdeploy.VaultPreflightSpec {
				if hubRepoID != repoID {
					t.Errorf("Preflight(%q), want %q", hubRepoID, repoID)
				}
				return []hubdeploy.VaultPreflightSpec{{SecretID: "repo-secret"}}
			},
			Now: func() time.Time { return now },
		},
		Now: func() time.Time { return now },
	})
	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if n := execRunner.count(); n != 0 {
		t.Fatalf("deploy executed %d time(s), want 0", n)
	}
	calls := pf.Calls()
	if len(calls) != 1 || len(calls[0].Specs) != 2 ||
		calls[0].Specs[0].SecretID != "adapter-secret" || calls[0].Specs[1].SecretID != "repo-secret" {
		t.Fatalf("preflight calls = %+v, want [adapter-secret, repo-secret]", calls)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
	if err != nil || len(audits) != 1 {
		t.Fatalf("deploy.exec audits = %+v, %v; want 1", audits, err)
	}
	if audits[0].Outcome != hubstore.AuditDenied || !strings.Contains(audits[0].Reason, hubdeploy.ErrVaultPreflightFailed.Error()) {
		t.Fatalf("audit = outcome %q reason %q, want denied with ErrVaultPreflightFailed", audits[0].Outcome, audits[0].Reason)
	}
	if !strings.Contains(audits[0].DetailJSON, `"policy-denied"`) {
		t.Fatalf("audit detail = %s, want preflight verdict included", audits[0].DetailJSON)
	}

	var failedWakes []*hubpb.SupervisorWake
	for _, w := range sink.got() {
		if w.GetKind() == hubsupervisor.WakeDeployFailed {
			failedWakes = append(failedWakes, w)
		}
	}
	if len(failedWakes) != 1 {
		t.Fatalf("deploy-failed wakes = %d, want 1", len(failedWakes))
	}
	var wakeEx supervisorflows.WakeException
	if err := json.Unmarshal([]byte(failedWakes[0].GetDetailsJson()), &wakeEx); err != nil {
		t.Fatalf("unmarshal wake details: %v", err)
	}
	rawPF, ok := wakeEx.Facts["preflight"].([]any)
	if !ok || len(rawPF) != 2 {
		t.Fatalf("wake facts[preflight] = %#v, want 2 preflight results", wakeEx.Facts["preflight"])
	}
	second, _ := rawPF[1].(map[string]any)
	if second["secretId"] != "repo-secret" || second["verdict"] != "policy-denied" {
		t.Fatalf("second preflight fact = %#v, want repo-secret policy-denied", second)
	}
	atRisk, _ := wakeEx.Facts[supervisorflows.FactAtRisk].([]any)
	if len(atRisk) != 1 || atRisk[0] != supervisorflows.AtRiskRelease {
		t.Fatalf("at_risk = %#v, want [%s]", atRisk, supervisorflows.AtRiskRelease)
	}
}

func TestDeployRunnerPostPreflightRecheck(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	runCase := func(t *testing.T, requireApproval bool, onPreflight func(ctx context.Context, st hubstore.Store)) (
		hubstore.Store, *hubdeploy.FakeVault, *fakeRunner, *fakeSink,
	) {
		t.Helper()
		ctx := context.Background()
		st := newStore(t)
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
		exp := now.Add(time.Hour)
		if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
			HubRepoID: repoID, GrantID: "grant-1", GrantedBy: "alice",
			GrantedAt: now.Add(-time.Minute), ExpiresAt: &exp, Note: "window",
		}); err != nil {
			t.Fatal(err)
		}
		approvals := &hubsupervisor.Approvals{Store: st, Now: func() time.Time { return now }}
		cardID := "deploy-recheck-1"
		details, _ := json.Marshal(supervisorflows.DeployCardDetails{Bead: "dep-recheck", Files: []string{"cmd/main.go"}, Commit: shaA})
		if err := approvals.Publish(ctx, supervisorflows.DeployCard{
			ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: repoID, Summary: "Deploy", Details: string(details),
		}); err != nil {
			t.Fatal(err)
		}
		// Settle the card under the blanket grant (not a person's approval).
		if err := approvals.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved under blanket deploy authorization (grant grant-1)"); err != nil {
			t.Fatal(err)
		}

		vault := &hubdeploy.FakeVault{Token: "s.never-minted"}
		pf := &hubdeploy.FakeVaultPreflighter{
			Fn: func(pctx context.Context, _ string, specs []hubdeploy.VaultPreflightSpec) ([]hubdeploy.VaultPreflightResult, error) {
				onPreflight(pctx, st)
				res := make([]hubdeploy.VaultPreflightResult, len(specs))
				for i, s := range specs {
					res[i] = hubdeploy.VaultPreflightResult{SecretID: s.SecretID, Verdict: hubdeploy.PreflightVerdictPresent, SecretExists: true}
				}
				return res, nil
			},
		}
		execRunner := &fakeRunner{}
		sink := &fakeSink{}
		wake := supervisorflows.WakeException{
			Kind: supervisorflows.WakeDeployExec, Severity: supervisorflows.WakeActionable, Repo: repoID, Target: "dep-recheck",
			Summary: "deploy is approved", Facts: map[string]any{"card_id": cardID, "decided_by": supervisorflows.DeployDecidedByBlanket},
			DedupKey: "deploy|deploy-exec|" + repoID + "|" + cardID,
		}
		tracker := newFakeDoltTracker("dep", beads.Record{ID: "dep-recheck", Title: "Deploy", Labels: []string{"deploy"}})
		h := newHost(t, hubsupervisor.Options{
			Config:   config.DefaultSupervisor(),
			Flows:    []supervisorflows.Flow{fakeWakeFlow{name: supervisorflows.DeployFlowName, wake: wake}},
			Counters: &hubsupervisor.Counters{Store: st, Now: func() time.Time { return now }},
			Sink:     sink,
			Deploy: &hubsupervisor.DeployRunner{
				Executor: &hubdeploy.Executor{
					Adapters: map[string]hubdeploy.DeployAdapterConfig{
						"prod": {
							Command:         []string{"/bin/true"},
							RequireApproval: requireApproval,
							VaultPolicy:     "lotan-deploy",
							PreflightVault:  []hubdeploy.VaultPreflightSpec{{SecretID: "adapter-secret"}},
						},
					},
					Vault:          vault,
					VaultPreflight: pf,
					Runner:         execRunner,
				},
				Approvals:  approvals,
				Trains:     st,
				DeployAuth: st,
				Audit:      st,
				Adapter:    func(string, string) string { return "prod" },
				Beads:      func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
				Now:        func() time.Time { return now },
			},
			Now: func() time.Time { return now },
		})
		if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
			t.Fatal(err)
		}
		if got := len(pf.Calls()); got != 1 {
			t.Fatalf("preflight called %d time(s), want 1", got)
		}
		return st, vault, execRunner, sink
	}

	assertDeniedNoExec := func(t *testing.T, st hubstore.Store, vault *hubdeploy.FakeVault, execRunner *fakeRunner, sink *fakeSink, wantReason string) {
		t.Helper()
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if got := execRunner.count(); got != 0 {
			t.Fatalf("adapter executed %d time(s), want 0", got)
		}
		audits, err := st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
		if err != nil || len(audits) != 1 {
			t.Fatalf("deploy.exec audits = %+v, %v; want 1", audits, err)
		}
		if audits[0].Outcome != hubstore.AuditDenied || !strings.Contains(audits[0].Reason, wantReason) {
			t.Fatalf("audit = outcome %q reason %q, want denied containing %q", audits[0].Outcome, audits[0].Reason, wantReason)
		}
		if strings.Contains(audits[0].DetailJSON, `"decidedBy"`) || strings.Contains(audits[0].DetailJSON, `"grantId"`) {
			t.Fatalf("audit detail still carries blanket provenance: %s", audits[0].DetailJSON)
		}
		var failedWakes int
		for _, w := range sink.got() {
			if w.GetKind() == hubsupervisor.WakeDeployFailed {
				failedWakes++
			}
		}
		if failedWakes != 1 {
			t.Fatalf("deploy-failed wakes = %d, want 1", failedWakes)
		}
	}

	t.Run("unchanged live blanket grant during preflight executes once and audits blanket provenance", func(t *testing.T) {
		st, vault, execRunner, sink := runCase(t, true, func(context.Context, hubstore.Store) {})
		if got, rev := len(vault.Minted()), len(vault.Revoked()); got != 1 || rev != 1 {
			t.Fatalf("vault minted=%d revoked=%d, want 1/1", got, rev)
		}
		if got := execRunner.count(); got != 1 {
			t.Fatalf("adapter executed %d time(s), want 1", got)
		}
		audits, err := st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repoID, Action: "deploy.exec"})
		if err != nil || len(audits) != 1 {
			t.Fatalf("deploy.exec audits = %+v, %v; want 1", audits, err)
		}
		if audits[0].Outcome != hubstore.AuditOK {
			t.Fatalf("audit outcome = %q (reason=%q), want ok", audits[0].Outcome, audits[0].Reason)
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(audits[0].DetailJSON), &detail); err != nil {
			t.Fatalf("unmarshal audit detail %q: %v", audits[0].DetailJSON, err)
		}
		if detail["decidedBy"] != supervisorflows.DeployDecidedByBlanket || detail["grantId"] != "grant-1" {
			t.Fatalf("audit detail = %v, want decidedBy=%s grantId=grant-1", detail, supervisorflows.DeployDecidedByBlanket)
		}
		for _, w := range sink.got() {
			if w.GetKind() == hubsupervisor.WakeDeployFailed {
				t.Fatalf("unexpected deploy-failed wake: %+v", w)
			}
		}
	})

	t.Run("deploy_hold set during preflight aborts before mint and exec", func(t *testing.T) {
		st, vault, execRunner, sink := runCase(t, true, func(pctx context.Context, st hubstore.Store) {
			if err := st.UpsertReleaseTrain(pctx, hubstore.ReleaseTrain{
				HubRepoID: repoID, DeployHold: true, HoldReason: "held during preflight", UpdatedAt: now,
			}); err != nil {
				t.Errorf("UpsertReleaseTrain: %v", err)
			}
		})
		assertDeniedNoExec(t, st, vault, execRunner, sink, hubdeploy.ErrDeployHold.Error())
	})

	t.Run("blanket grant revoked during preflight aborts blanket-settled card even when require_approval is false", func(t *testing.T) {
		st, vault, execRunner, sink := runCase(t, false, func(pctx context.Context, st hubstore.Store) {
			if _, _, err := st.RevokeDeployAuth(pctx, repoID, "alice", "revoked mid-preflight", now); err != nil {
				t.Errorf("RevokeDeployAuth: %v", err)
			}
		})
		assertDeniedNoExec(t, st, vault, execRunner, sink, hubdeploy.ErrApprovalRequired.Error())
	})

	t.Run("release_hold set during preflight aborts blanket-settled card", func(t *testing.T) {
		st, vault, execRunner, sink := runCase(t, true, func(pctx context.Context, st hubstore.Store) {
			if err := st.UpsertReleaseTrain(pctx, hubstore.ReleaseTrain{
				HubRepoID: repoID, ReleaseHold: true, HoldReason: "frozen", UpdatedAt: now,
			}); err != nil {
				t.Errorf("UpsertReleaseTrain: %v", err)
			}
		})
		assertDeniedNoExec(t, st, vault, execRunner, sink, hubdeploy.ErrApprovalRequired.Error())
	})
}

func TestRunStagingPostPreflightRecheck(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	st := newStore(t)
	vault := &hubdeploy.FakeVault{Token: "s.never-minted"}
	pf := &hubdeploy.FakeVaultPreflighter{
		Fn: func(pctx context.Context, _ string, specs []hubdeploy.VaultPreflightSpec) ([]hubdeploy.VaultPreflightResult, error) {
			if err := st.UpsertReleaseTrain(pctx, hubstore.ReleaseTrain{
				HubRepoID: repoID, DeployHold: true, HoldReason: "staging hold mid-preflight", UpdatedAt: now,
			}); err != nil {
				t.Errorf("UpsertReleaseTrain: %v", err)
			}
			res := make([]hubdeploy.VaultPreflightResult, len(specs))
			for i, s := range specs {
				res[i] = hubdeploy.VaultPreflightResult{SecretID: s.SecretID, Verdict: hubdeploy.PreflightVerdictPresent, SecretExists: true}
			}
			return res, nil
		},
	}
	execs := &fakeRunner{}
	runner := &hubsupervisor.DeployRunner{
		Executor: &hubdeploy.Executor{
			Adapters: map[string]hubdeploy.DeployAdapterConfig{
				"staging": {
					Command:        []string{"/bin/true"},
					VaultPolicy:    "lotan-staging",
					PreflightVault: []hubdeploy.VaultPreflightSpec{{SecretID: "s1"}},
				},
			},
			Vault:          vault,
			VaultPreflight: pf,
			Runner:         execs,
		},
		Trains: st,
		Audit:  st,
		Now:    func() time.Time { return now },
	}
	_, err := runner.RunStaging(ctx, hubsupervisor.StagingRequest{
		Adapter: "staging", HubRepoID: repoID, PlanID: "plan-recheck", RCTag: "v1.0.0-rc.1", HeadSHA: shaA,
	})
	if !errors.Is(err, hubdeploy.ErrDeployHold) {
		t.Fatalf("RunStaging err = %v, want ErrDeployHold", err)
	}
	if got := len(vault.Minted()); got != 0 {
		t.Fatalf("vault minted %d token(s), want 0", got)
	}
	if got := execs.count(); got != 0 {
		t.Fatalf("staging adapter ran %d time(s), want 0", got)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "release_plan.staging.exec"})
	if err != nil || len(audits) != 1 || audits[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("staging audits = %+v, %v; want 1 denied", audits, err)
	}
}
