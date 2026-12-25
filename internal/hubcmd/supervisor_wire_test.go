package hubcmd

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// repoLookup is a GetRepo that returns repo or err.
type repoLookup struct {
	repo hubstore.Repo
	err  error
}

func (r repoLookup) GetRepo(context.Context, string) (hubstore.Repo, error) { return r.repo, r.err }

// The repository is registered under an opaque hub id; its own guardrails are
// keyed by owner/name, so they are reachable only through a lookup.
const guardedRepoConfig = "[guardrails]\nnever_unattended = [\"secrets\"]\n" +
	"[repos.\"org/lib\".guardrails]\nnever_unattended = [\"security-review\"]\n"

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// neverUnattendedFor returns a failed repository lookup instead of the
// top-level tokens alone, and both layers of tokens once the lookup succeeds.
func TestNeverUnattendedForFailsClosedOnARepositoryLookupError(t *testing.T) {
	cfg, err := ParseSupervisorConfig(guardedRepoConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.neverUnattendedFor(repoLookup{err: errors.New("store down")})("hub-7"); err == nil {
		t.Fatalf("neverUnattendedFor with a lookup error = %v, nil; want an error", got)
	}
	got, err := cfg.neverUnattendedFor(repoLookup{repo: hubstore.Repo{HubRepoID: "hub-7", RepoName: "org/lib"}})("hub-7")
	if err != nil || !slices.Contains(got, "secrets") || !slices.Contains(got, "security-review") {
		t.Fatalf("neverUnattendedFor = %v, %v; want the top-level and the repository's tokens", got, err)
	}
}

type wakeOnceFlow struct{ wake supervisorflows.WakeException }

func (f wakeOnceFlow) Name() string                             { return supervisorflows.DeployFlowName }
func (f wakeOnceFlow) Enabled(config.Supervisor) bool           { return true }
func (f wakeOnceFlow) Interval(config.Supervisor) time.Duration { return time.Minute }
func (f wakeOnceFlow) Tick(context.Context, supervisorflows.Env) ([]supervisorflows.WakeException, error) {
	return []supervisorflows.WakeException{f.wake}, nil
}

type discardSink struct{}

func (discardSink) SendSupervisorWake(context.Context, *hubpb.SupervisorWake) (int, error) {
	return 1, nil
}

type countingRunner struct{ runs int }

func (r *countingRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.runs++
	return process.CommandResult{Argv: argv}, nil
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A blanket-settled deploy of a bead carrying a repository-scoped
// never_unattended token never runs under the grant when the repository's
// tokens cannot be resolved.
func TestDeployRunnerRefusesTheGrantWhenNeverUnattendedCannotBeResolved(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const hubRepoID = "hub-7"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: hubRepoID, RepoName: "org/lib"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.PutDeployAuth(ctx, hubstore.DeployAuth{
		HubRepoID: hubRepoID, GrantID: "g-1", GrantedBy: "alice", GrantedAt: now, NoExpiry: true,
	}); err != nil {
		t.Fatal(err)
	}
	approvals := &hubsupervisor.Approvals{Store: st}
	const cardID = "deploy-never-1"
	details, _ := json.Marshal(supervisorflows.DeployCardDetails{Bead: "dep-1", Files: []string{"README.md"}, Commit: strings.Repeat("a", 40)})
	if err := approvals.Publish(ctx, supervisorflows.DeployCard{
		ID: cardID, Kind: supervisorflows.DeployCardKind, Repo: hubRepoID, Summary: "Deploy", Details: string(details),
	}); err != nil {
		t.Fatal(err)
	}
	if err := approvals.Resolve(ctx, cardID, supervisorflows.DeployApproved, "approved under blanket deploy authorization (grant g-1 by alice)"); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseSupervisorConfig(guardedRepoConfig)
	if err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records = map[string]beads.Record{"dep-1": {ID: "dep-1", Status: beads.StatusOpen, Labels: []string{"deploy", "security-review"}}}
	runner := &countingRunner{}
	host, err := hubsupervisor.New(hubsupervisor.Options{
		Config: config.DefaultSupervisor(),
		Flows: []supervisorflows.Flow{wakeOnceFlow{wake: supervisorflows.WakeException{
			Kind: supervisorflows.WakeDeployExec, Severity: supervisorflows.WakeActionable, Repo: hubRepoID, Target: "dep-1",
			Summary: "deploy is approved", Facts: map[string]any{"card_id": cardID},
			DedupKey: "deploy|deploy-exec|" + hubRepoID + "|" + cardID,
		}}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     discardSink{},
		Deploy: &hubsupervisor.DeployRunner{
			Executor: &hubdeploy.Executor{
				Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {Command: []string{"/bin/true"}, RequireApproval: true}},
				Runner:   runner,
			},
			Approvals:       approvals,
			Trains:          st,
			DeployAuth:      st,
			Audit:           st,
			Adapter:         func(string, string) string { return "k8s" },
			Beads:           func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
			NeverUnattended: cfg.neverUnattendedFor(repoLookup{err: errors.New("store down")}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	if runner.runs != 0 {
		t.Fatalf("deploy adapter ran %d time(s), want 0", runner.runs)
	}
	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: hubRepoID, Action: "deploy.exec"})
	if err != nil || len(audits) != 1 || audits[0].Outcome != hubstore.AuditDenied ||
		!strings.Contains(audits[0].Reason, hubdeploy.ErrApprovalRequired.Error()) {
		t.Fatalf("deploy.exec audits = %+v, %v; want one denied approval-required row", audits, err)
	}
}

func TestDeployExecutorWiresLockManagerAndWorkflowDispatcher(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: DBDriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	forgeSrv := newFakeWorkflowDispatch(t)

	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("b", 30)+"\n")
	cfg, err := ParseSupervisorConfig(fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[deploy.adapters.tf-homelab]
kind = "github_workflow"
workflow_repo = "tehomio/tevel"
workflow_file = "deploy_tf_homelab.yml"
workflow_ref = "main"
workflow_target = "tf/homelab"
never_blanket = true
lock_key = "tf-homelab"
lock_ttl = "20m"
`, tok, forgeSrv.srv.URL))
	if err != nil {
		t.Fatalf("ParseSupervisorConfig: %v", err)
	}

	exec := cfg.deployExecutor(st, cfg.Forge)
	if exec == nil {
		t.Fatal("deployExecutor returned nil")
	}

	req := hubdeploy.Request{
		Adapter:   "tf-homelab",
		HubRepoID: "tehomio/tevel",
		Bead:      "tevel-1",
		Approval:  hubdeploy.ApprovalApproved,
		DeploySHA: strings.Repeat("a", 40),
	}
	res, err := exec.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Execute(1st): %v", err)
	}
	if res.Job == nil || res.Job.ID == "" {
		t.Fatalf("Execute(1st) returned nil Job: %+v", res)
	}
	dispatchedPath, dispatchedBody := forgeSrv.last()
	if wantPath := "/repos/tehomio/tevel/actions/workflows/deploy_tf_homelab.yml/dispatches"; dispatchedPath != wantPath {
		t.Fatalf("dispatched path = %q, want %q", dispatchedPath, wantPath)
	}
	inputs, _ := dispatchedBody["inputs"].(map[string]any)
	if inputs["job_id"] != res.Job.ID || inputs["target"] != "tf/homelab" || inputs["nonce"] == "" {
		t.Fatalf("dispatched inputs = %+v", inputs)
	}

	locks, err := st.ListLocks(ctx, "tehomio/tevel", time.Now().UTC())
	if err != nil || len(locks) != 1 || locks[0].LockKey != "tf-homelab" || locks[0].OwnerID != res.Job.ID {
		t.Fatalf("ListLocks = %+v, %v; want 1 lock held by %s", locks, err, res.Job.ID)
	}

	// Second concurrent deploy against the same lock_key is refused with ErrLockHeld.
	if _, err := exec.Execute(ctx, req); !errors.Is(err, hubdeploy.ErrLockHeld) {
		t.Fatalf("Execute(2nd while locked) = %v, want ErrLockHeld", err)
	}

	// Expiring unclaimed jobs past claim_deadline releases hub_locks.
	n, err := hubserver.ExpireDeployJobs(ctx, st, res.Job.ClaimDeadline.Add(time.Second))
	if err != nil || n != 1 {
		t.Fatalf("ExpireDeployJobs = %d, %v; want 1, nil", n, err)
	}
	locks, err = st.ListLocks(ctx, "tehomio/tevel", time.Now().UTC())
	if err != nil || len(locks) != 0 {
		t.Fatalf("ListLocks after expiry = %+v, %v; want empty", locks, err)
	}
}

func TestServeWiresSharedOIDCVerifierForWorkflowDeployOnly(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fakeGH := newFakeGitHub(t, "main", strings.Repeat("c", 40))
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("d", 30)+"\n")

	for _, tc := range []struct {
		name       string
		cfg        string
		wantStatus int
	}{
		{
			name: "with github_workflow adapter wires OIDC verifier",
			cfg: fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[deploy.adapters.tf-homelab]
kind = "github_workflow"
workflow_repo = "tehomio/tevel"
workflow_file = "deploy_tf_homelab.yml"
workflow_target = "tf/homelab"
lock_key = "tf-homelab"
`, tok, fakeGH.srv.URL),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "without release control or workflow adapter leaves OIDC unwired",
			cfg:        "",
			wantStatus: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			privateHome(t)
			clearForgeEnv(t)
			dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
			cfgPath := writeSupervisorConfig(t, tc.cfg)
			var stderr lockedBuffer
			addr := serveWithSeams(t, &stderr, []Option{
				WithReleaseOIDCKeys(staticOIDCKeys{"deploy-kid": &key.PublicKey}),
			}, "--db-dsn", dbPath, "--supervisor-config", cfgPath)

			// Without ReleaseOIDC wired, /deploy-jobs/{id}/claim returns 503;
			// with the shared huboidc.Verifier wired, a missing OIDC token
			// returns 401 Unauthorized.
			resp, err := http.Post("http://"+addr+"/api/v1/deploy-jobs/job-missing/claim", "application/json", strings.NewReader(`{"nonce":"x"}`))
			if err != nil {
				t.Fatalf("POST /deploy-jobs/claim: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST /deploy-jobs/claim status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
		})
	}
}
