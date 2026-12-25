package hubserver

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
)

// ciDeployHub is a hub with a github_workflow deploy adapter ("homelab",
// lock_key tf-homelab) whose workflow is testOperatorRepo's testOperatorFlow,
// a GitHub-style OIDC key set and a token signer.
type ciDeployHub struct {
	t        *testing.T
	st       hubstore.Store
	srv      *Server
	base     string
	signer   *oidcFixture
	dispatch *hubdeploy.FakeDispatcher
}

func newCIDeployHub(t *testing.T) *ciDeployHub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e := big.NewInt(int64(key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	}))
	t.Cleanup(jwks.Close)
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	h := &ciDeployHub{t: t, st: st, signer: &oidcFixture{t: t, key: key, now: time.Now()}, dispatch: &hubdeploy.FakeDispatcher{}}
	executor := &hubdeploy.Executor{
		Adapters: map[string]hubdeploy.DeployAdapterConfig{"homelab": {
			Kind: hubdeploy.AdapterKindGitHubWorkflow, WorkflowRepo: testOperatorRepo, WorkflowFile: testOperatorFlow,
			WorkflowTarget: "homelab", LockKey: "tf-homelab",
		}},
		Locks:     &DeployLocks{Store: st},
		Workflows: h.dispatch,
		RecordJob: func(ctx context.Context, job hubdeploy.DeployJob) error { return RecordDeployJob(ctx, st, job) },
		VoidJob:   func(ctx context.Context, id string) error { return VoidDeployJob(ctx, st, id) },
	}
	h.srv, h.base = startServer(t, Options{
		AuthToken: testToken, Store: st, Deployer: executor,
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
		ReleaseOIDC:       &GitHubOIDC{Keys: &JWKSKeySet{URL: jwks.URL}},
	})
	return h
}

// token is a GitHub Actions OIDC token of the adapter's workflow run 4242;
// edit changes its claims.
func (h *ciDeployHub) token(edit func(map[string]any)) string {
	h.t.Helper()
	return h.signer.token(h.signer.key, edit)
}

func (h *ciDeployHub) job(verb, jobID, tok, body string) (int, map[string]any) {
	h.t.Helper()
	return apiJSON(h.t, http.MethodPost, h.base+"/api/v1/deploy-jobs/"+jobID+"/"+verb, tok, body)
}

func (h *ciDeployHub) locks(tok, query string) (int, []map[string]any) {
	h.t.Helper()
	code, body := apiJSON(h.t, http.MethodGet, h.base+"/api/v1/locks"+query, tok, "")
	return code, listOf(body, "locks")
}

// CI-brokered deploy jobs (supervisor-vault-and-ops-autonomy, "Shared GitHub
// OIDC verifier and CI-brokered deploy job endpoints"): the deploy route
// answers 202 with a job, the adapter's lock serializes deploys (409
// lock-held), only the dispatched workflow's OIDC token claims the job, once
// (409 on replay), and only the claiming run reports its result, which
// releases the lock and wakes the supervisor on failure.
func TestCIDeployJobDispatchesClaimsOnceAndReportsUnderItsLock(t *testing.T) {
	h := newCIDeployHub(t)
	ctx := context.Background()
	adminHub, closeAdmin, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAdmin()
	watcher := newFakeSupervisor(t, h.srv, adminHub, supHello("watcher"), ackAll)

	deploy := `{"adapter":"homelab","beadId":"rp-1","deploySha":"1111111111111111111111111111111111111111"}`
	code, body := apiJSON(t, http.MethodPost, h.base+actionRepoURL+"/deploy", testToken, deploy)
	jobID, _ := body["jobId"].(string)
	if code != http.StatusAccepted || jobID == "" || body["status"] != DeployJobDispatched || body["target"] != "homelab" {
		t.Fatalf("github_workflow deploy = %d %v, want 202 with a dispatched job", code, body)
	}
	calls := h.dispatch.Calls()
	if len(calls) != 1 || calls[0].Inputs["job_id"] != jobID || calls[0].Inputs["nonce"] == "" {
		t.Fatalf("workflow dispatches = %+v, want one carrying the job id and its nonce", calls)
	}
	nonce := calls[0].Inputs["nonce"]
	if code, body := apiJSON(t, http.MethodPost, h.base+actionRepoURL+"/deploy", testToken, deploy); code != http.StatusConflict || body["error"] != "lock-held" {
		t.Fatalf("second deploy under the held lock = %d %v, want 409 lock-held", code, body)
	}
	if code, locks := h.locks(testToken, ""); code != http.StatusOK || len(locks) != 1 ||
		locks[0]["lockKey"] != "tf-homelab" || locks[0]["ownerKind"] != "deploy" || locks[0]["ownerId"] != jobID {
		t.Fatalf("GET /locks = %d %v, want tf-homelab held by the job", code, locks)
	}

	claim := `{"nonce":"` + nonce + `"}`
	for name, c := range map[string]struct {
		tok, body string
		want      int
	}{
		"hub admin token": {testToken, claim, http.StatusUnauthorized},
		"other workflow": {h.token(func(c map[string]any) {
			c["workflow_ref"] = testOperatorRepo + "/.github/workflows/evil.yml@refs/heads/main"
		}), claim, http.StatusForbidden},
		"other ref":        {h.token(func(c map[string]any) { c["ref"] = "refs/heads/dev" }), claim, http.StatusForbidden},
		"not a dispatch":   {h.token(func(c map[string]any) { c["event_name"] = "push" }), claim, http.StatusForbidden},
		"forged nonce":     {h.token(nil), `{"nonce":"not-the-nonce"}`, http.StatusUnauthorized},
		"result unclaimed": {h.token(nil), "", 0},
	} {
		if c.want == 0 {
			if code, body := h.job("result", jobID, c.tok, `{"status":"succeeded"}`); code != http.StatusConflict {
				t.Fatalf("%s: result = %d %v, want 409", name, code, body)
			}
			continue
		}
		if code, body := h.job("claim", jobID, c.tok, c.body); code != c.want {
			t.Fatalf("%s: claim = %d %v, want %d", name, code, body, c.want)
		}
	}

	tok := h.token(nil)
	if code, body := h.job("claim", jobID, tok, claim); code != http.StatusOK || body["target"] != "homelab" || body["runId"] != "4242" {
		t.Fatalf("claim = %d %v, want 200 releasing target homelab to run 4242", code, body)
	}
	if code, body := h.job("claim", jobID, tok, claim); code != http.StatusConflict || body["error"] != "deploy-job-claimed" {
		t.Fatalf("replayed claim = %d %v, want 409", code, body)
	}
	if code, body := h.job("result", jobID, h.token(func(c map[string]any) { c["run_id"] = "9999" }), `{"status":"succeeded"}`); code != http.StatusForbidden {
		t.Fatalf("result from another run = %d %v, want 403", code, body)
	}
	result := `{"status":"failed","summary":"apply failed","plan":{"add":1,"change":0,"destroy":0,"addresses":["module.x.y"]}}`
	if code, body := h.job("result", jobID, tok, result); code != http.StatusOK || body["status"] != DeployJobFailed {
		t.Fatalf("result = %d %v, want 200 failed", code, body)
	}
	if code, locks := h.locks(testToken, ""); code != http.StatusOK || len(locks) != 0 {
		t.Fatalf("GET /locks after the result = %d %v, want the lock released", code, locks)
	}
	if wake := recv(t, watcher.commands).GetWake(); wake.GetKind() != WakeKindDeployJobFailed || wake.GetTarget() != jobID || wake.GetHubRepoId() != actionRepo {
		t.Fatalf("supervisor wake = %v, want the failed deploy job", wake)
	}
	code, body = apiJSON(t, http.MethodGet, h.base+actionRepoURL+"/deploy-jobs/"+jobID, testToken, "")
	if _, leaked := body["nonceHash"]; code != http.StatusOK || body["status"] != DeployJobFailed || leaked ||
		field(t, jsonOf(t, body), "claim", "runId") != "4242" || field(t, jsonOf(t, body), "result", "summary") != "apply failed" {
		t.Fatalf("GET deploy job = %d %v, want the failed job with its claim and no nonce hash", code, body)
	}
	rows, err := h.st.ListAudit(ctx, hubstore.AuditFilter{Action: actionDeployCIClaim})
	if err != nil {
		t.Fatal(err)
	}
	denied := 0
	for _, r := range rows {
		if r.Outcome == AuditDenied {
			denied++
		}
	}
	if denied != 6 {
		t.Fatalf("deploy.ci_claim audit = %+v, want the 6 refusals denied", rows)
	}
}

// A job not claimed by its claim deadline expires on the late claim (409),
// voiding its nonce and releasing its lock.
func TestCIDeployJobClaimAfterTheDeadlineExpiresTheJob(t *testing.T) {
	h := newCIDeployHub(t)
	ctx := context.Background()
	nonce, hash, err := NewReleaseStepNonce()
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := RecordDeployJob(ctx, h.st, hubdeploy.DeployJob{
		ID: "dj-late", Adapter: "homelab", HubRepoID: actionRepo, NonceHash: hash, Repo: testOperatorRepo,
		Workflow: testOperatorFlow, Ref: "main", Target: "homelab", LockKey: "tf-homelab",
		DispatchedAt: past, ClaimDeadline: past.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := (&DeployLocks{Store: h.st}).AcquireLock(ctx, hubdeploy.LockRequest{
		Key: "tf-homelab", HubRepoID: actionRepo, Owner: hubdeploy.LockOwner{Kind: hubdeploy.LockOwnerDeploy, ID: "dj-late"}, TTL: time.Hour,
	}); err != nil || !ok {
		t.Fatalf("seed lock = %v %v", ok, err)
	}
	if code, body := h.job("claim", "dj-late", h.token(nil), `{"nonce":"`+nonce+`"}`); code != http.StatusConflict || body["error"] != "deploy-job-expired" {
		t.Fatalf("late claim = %d %v, want 409 deploy-job-expired", code, body)
	}
	if _, locks := h.locks(testToken, ""); len(locks) != 0 {
		t.Fatalf("locks after expiry = %v, want none", locks)
	}
	if code, body := apiJSON(t, http.MethodGet, h.base+actionRepoURL+"/deploy-jobs/dj-late", testToken, ""); code != http.StatusOK || body["status"] != DeployJobExpired {
		t.Fatalf("GET expired job = %d %v, want expired", code, body)
	}
}

// The job and lock reads follow the token's repository scope: a scoped
// supervisor reads its own repository's job and locks, never another's,
// and a worker token reads neither.
func TestDeployJobAndLockReadsFollowTheTokenScope(t *testing.T) {
	h := newCIDeployHub(t)
	ctx := context.Background()
	_, hash, err := NewReleaseStepNonce()
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range []hubdeploy.DeployJob{
		{ID: "dj-mine", HubRepoID: actionRepo, LockKey: "tf-mine"},
		{ID: "dj-theirs", HubRepoID: "org/other", LockKey: "tf-theirs"},
	} {
		j.Adapter, j.NonceHash, j.Repo, j.Workflow, j.Ref, j.Target = "homelab", hash, testOperatorRepo, testOperatorFlow, "main", "homelab"
		if err := RecordDeployJob(ctx, h.st, j); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := (&DeployLocks{Store: h.st}).AcquireLock(ctx, hubdeploy.LockRequest{
			Key: j.LockKey, HubRepoID: j.HubRepoID, Owner: hubdeploy.LockOwner{Kind: hubdeploy.LockOwnerDeploy, ID: j.ID}, TTL: time.Hour,
		}); err != nil || !ok {
			t.Fatalf("seed lock %s = %v %v", j.LockKey, ok, err)
		}
	}
	sup := mint(t, h.st, "sup", RoleSupervisor, actionRepo)
	worker := mint(t, h.st, "w", RoleWorker, actionRepo)
	other := "/api/v1/repos/" + url.PathEscape("org/other")

	if code, body := apiJSON(t, http.MethodGet, h.base+actionRepoURL+"/deploy-jobs/dj-mine", sup, ""); code != http.StatusOK || body["jobId"] != "dj-mine" {
		t.Fatalf("supervisor GET own job = %d %v, want 200", code, body)
	}
	if code, _ := apiJSON(t, http.MethodGet, h.base+other+"/deploy-jobs/dj-theirs", sup, ""); code != http.StatusForbidden {
		t.Fatalf("supervisor GET foreign job = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, h.base+actionRepoURL+"/deploy-jobs/dj-theirs", sup, ""); code != http.StatusNotFound {
		t.Fatalf("supervisor GET foreign job through its own repo = %d, want 404", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, h.base+actionRepoURL+"/deploy-jobs/dj-mine", worker, ""); code != http.StatusForbidden {
		t.Fatalf("worker GET job = %d, want 403", code)
	}
	if code, locks := h.locks(sup, ""); code != http.StatusOK || len(locks) != 1 || locks[0]["lockKey"] != "tf-mine" {
		t.Fatalf("supervisor GET /locks = %d %v, want only its repository's lock", code, locks)
	}
	if code, _ := h.locks(sup, "?hub_repo_id="+url.QueryEscape("org/other")); code != http.StatusForbidden {
		t.Fatalf("supervisor GET /locks of another repo = %d, want 403", code)
	}
	if code, _ := h.locks(worker, ""); code != http.StatusForbidden {
		t.Fatalf("worker GET /locks = %d, want 403", code)
	}
	if code, locks := h.locks(testToken, ""); code != http.StatusOK || len(locks) != 2 {
		t.Fatalf("admin GET /locks = %d %v, want both locks", code, locks)
	}
	if code, _ := h.job("claim", "dj-mine", sup, `{"nonce":"x"}`); code != http.StatusUnauthorized {
		t.Fatalf("supervisor token on the claim = %d, want 401", code)
	}
}
