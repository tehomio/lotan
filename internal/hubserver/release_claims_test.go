package hubserver

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	testOperatorTarget = "tevel/tf/vault-prod"
	testOperatorRepo   = "tehomio/tevel"
	testOperatorFlow   = "release_tf_vault_prod.yml"
	testPlannedControl = `{"items":[{"pr":1,"coupling":"none"}],"operatorSteps":[{"target":"` + testOperatorTarget + `","after":"rollout"}]}`
)

// oidcFixture is a hub with a GitHub-style OIDC key set served over HTTP, a
// release run whose plan names testOperatorTarget, and the run's dispatched
// operator step.
type oidcFixture struct {
	t      *testing.T
	key    *rsa.PrivateKey
	st     hubstore.Store
	base   string
	run    hubstore.ReleaseRun
	step   hubstore.ReleaseStep
	nonce  string
	now    time.Time
	runs   *fakeReleaseRuns
	issued int
	// served is the store the hub reads through; its switches make reads
	// fail.
	served *unreadableStore
}

func newOIDCFixture(t *testing.T, control string) *oidcFixture {
	t.Helper()
	ctx := context.Background()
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
	f := &oidcFixture{t: t, key: key, st: st, now: time.Now(), runs: &fakeReleaseRuns{}}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-1", HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeContinuousGitOps,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanPromoting,
	}); err != nil {
		t.Fatal(err)
	}
	f.run, err = st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-1", HubRepoID: actionRepo, State: hubstore.ReleaseRunRollingOut,
		ControlJSON: control, ControlDigest: "sha256:approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.nonce, f.step = f.dispatch(1)
	f.served = &unreadableStore{Store: st}
	_, f.base = startServer(t, Options{
		AuthToken: testToken, Store: f.served, ReleaseRuns: f.runs,
		ReleaseOIDC: &GitHubOIDC{Keys: &JWKSKeySet{URL: jwks.URL}},
		ReleaseOperatorTargets: func(target string) (ReleaseOperatorTarget, bool) {
			return ReleaseOperatorTarget{Repository: testOperatorRepo, Workflow: testOperatorFlow}, target == testOperatorTarget
		},
	})
	return f
}

// dispatch saves an operator step as the controller does before it
// dispatches the workflow: dispatched, with the nonce's hash.
func (f *oidcFixture) dispatch(seq int) (string, hubstore.ReleaseStep) {
	f.t.Helper()
	nonce, hash, err := NewReleaseStepNonce()
	if err != nil {
		f.t.Fatal(err)
	}
	detail, _ := json.Marshal(ReleaseStepDetail{Target: testOperatorTarget, NonceHash: hash, DispatchedAt: f.now})
	step, err := f.st.CreateReleaseStep(context.Background(), hubstore.ReleaseStep{
		RunID: f.run.RunID, Seq: seq, Kind: "operator", TargetRepo: testOperatorRepo,
		Status: hubstore.ReleaseStepDispatched, DetailJSON: string(detail),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return nonce, step
}

// token signs a GitHub Actions OIDC token for the operator workflow; edit
// changes its claims.
func (f *oidcFixture) token(key *rsa.PrivateKey, edit func(map[string]any)) string {
	f.t.Helper()
	f.issued++
	claims := map[string]any{
		"iss": GitHubOIDCIssuer, "aud": ReleaseOIDCAudience, "sub": "repo:tehomio/tevel:ref:refs/heads/main",
		"exp": f.now.Add(5 * time.Minute).Unix(), "nbf": f.now.Add(-time.Minute).Unix(), "iat": f.now.Unix(),
		"repository": testOperatorRepo, "ref": "refs/heads/main", "event_name": "workflow_dispatch",
		"workflow_ref": testOperatorRepo + "/.github/workflows/" + testOperatorFlow + "@refs/heads/main",
		"run_id":       "4242", "run_attempt": "1", "actor": "aaron",
	}
	if edit != nil {
		edit(claims)
	}
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			f.t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signing := enc(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *oidcFixture) post(stepID, verb, tok, body string) (int, map[string]any) {
	f.t.Helper()
	return apiJSON(f.t, http.MethodPost, f.base+"/api/v1/release-steps/"+stepID+"/"+verb, tok, body)
}

func (f *oidcFixture) stepNow(id string) hubstore.ReleaseStep {
	f.t.Helper()
	st, err := f.st.GetReleaseStep(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
// @spec-drift-reviewed: lotan-cxpa7.19
func TestOperatorStepClaimAcceptsOnlyTheDispatchedWorkflowsOIDCTokenOnce(t *testing.T) {
	f := newOIDCFixture(t, testPlannedControl)
	claim := `{"nonce":"` + f.nonce + `"}`
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	// The oidc tier: hub credentials and forged tokens never reach the claim.
	for name, tok := range map[string]string{
		"admin hub token":     testToken,
		"foreign signer":      f.token(other, nil),
		"wrong audience":      f.token(f.key, func(c map[string]any) { c["aud"] = "sts.amazonaws.com" }),
		"wrong issuer":        f.token(f.key, func(c map[string]any) { c["iss"] = "https://example.com" }),
		"expired":             f.token(f.key, func(c map[string]any) { c["exp"] = f.now.Add(-10 * time.Minute).Unix() }),
		"not yet valid":       f.token(f.key, func(c map[string]any) { c["nbf"] = f.now.Add(10 * time.Minute).Unix() }),
		"missing token":       "",
		"not a jws at all":    "abc.def",
		"valid without nonce": "",
	} {
		body := claim
		if name == "valid without nonce" {
			tok, body = f.token(f.key, nil), `{"nonce":"someone-elses-guess"}`
		}
		if code, resp := f.post(f.step.StepID, "claim", tok, body); code != http.StatusUnauthorized {
			t.Fatalf("%s: claim = %d %v, want 401", name, code, resp)
		}
	}
	// A run of another workflow, ref or event on the right repository is
	// authenticated but not this step's job.
	for name, edit := range map[string]func(map[string]any){
		"other workflow": func(c map[string]any) {
			c["workflow_ref"] = testOperatorRepo + "/.github/workflows/ci.yml@refs/heads/main"
		},
		"other ref":   func(c map[string]any) { c["ref"] = "refs/heads/feature" },
		"push event":  func(c map[string]any) { c["event_name"] = "push" },
		"other repos": func(c map[string]any) { c["repository"] = "tehomio/zaphon" },
		"workflow file in another case": func(c map[string]any) {
			c["workflow_ref"] = "TehomIO/Tevel/.github/workflows/Release_TF_Vault_Prod.yml@refs/heads/main"
		},
		"no run_id": func(c map[string]any) { delete(c, "run_id") },
	} {
		if code, resp := f.post(f.step.StepID, "claim", f.token(f.key, edit), claim); code != http.StatusForbidden {
			t.Fatalf("%s: claim = %d %v, want 403", name, code, resp)
		}
	}
	if got := f.stepNow(f.step.StepID); got.Status != hubstore.ReleaseStepDispatched || got.ExternalRef != "" {
		t.Fatalf("step after refused claims = %+v, want still dispatched", got)
	}

	tok := f.token(f.key, nil)
	code, resp := f.post(f.step.StepID, "claim", tok, claim)
	if code != http.StatusOK || resp["target"] != testOperatorTarget || resp["externalRef"] != "4242" || resp["workflow"] != testOperatorFlow {
		t.Fatalf("claim = %d %v, want 200 releasing the target to run 4242", code, resp)
	}
	if got := f.stepNow(f.step.StepID); got.Status != hubstore.ReleaseStepRunning || got.ExternalRef != "4242" {
		t.Fatalf("claimed step = %+v, want running with external_ref 4242", got)
	}
	if got := f.runs.reported(); len(got) != 1 || got[0] != f.step.StepID {
		t.Fatalf("controller told of %v, want the claimed step", got)
	}
	if code, resp := f.post(f.step.StepID, "claim", tok, claim); code != http.StatusConflict {
		t.Fatalf("second claim = %d %v, want 409", code, resp)
	}
	// An OIDC token is no credential anywhere else.
	if code, _ := apiJSON(t, http.MethodGet, f.base+"/api/v1/repos", tok, ""); code != http.StatusUnauthorized {
		t.Fatalf("OIDC token on GET /repos = %d, want 401", code)
	}

	rows := auditRows(t, f.base, testToken, "action=release_step.claim")
	if !hasAudit(rows, actionReleaseStepClaim, AuditDenied, "", f.step.StepID) ||
		!hasAudit(rows, actionReleaseStepClaim, AuditDenied, RoleOIDC, f.step.StepID) ||
		!hasAudit(rows, actionReleaseStepClaim, AuditOK, RoleOIDC, f.step.StepID) {
		t.Fatalf("claim audit = %v, want denied forgeries, denied mismatches and the ok claim", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestOperatorStepClaimRefusesATargetOutsideTheApprovedPlan(t *testing.T) {
	f := newOIDCFixture(t, `{"items":[{"pr":1,"coupling":"none"}]}`)
	code, resp := f.post(f.step.StepID, "claim", f.token(f.key, nil), `{"nonce":"`+f.nonce+`"}`)
	if code != http.StatusConflict || resp["error"] != "operator-target-not-planned" {
		t.Fatalf("claim of an unplanned target = %d %v, want 409 operator-target-not-planned", code, resp)
	}
	if got := f.stepNow(f.step.StepID); got.Status != hubstore.ReleaseStepDispatched {
		t.Fatalf("step = %+v, want still dispatched", got)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestOperatorStepResultComesOnlyFromTheRunThatClaimedIt(t *testing.T) {
	f := newOIDCFixture(t, testPlannedControl)
	if code, resp := f.post(f.step.StepID, "claim", f.token(f.key, nil), `{"nonce":"`+f.nonce+`"}`); code != http.StatusOK {
		t.Fatalf("claim = %d %v", code, resp)
	}
	otherRun := f.token(f.key, func(c map[string]any) { c["run_id"] = "9999" })
	if code, resp := f.post(f.step.StepID, "result", otherRun, `{"status":"succeeded"}`); code != http.StatusForbidden {
		t.Fatalf("result from another run = %d %v, want 403", code, resp)
	}
	if code, _ := f.post(f.step.StepID, "result", testToken, `{"status":"succeeded"}`); code != http.StatusUnauthorized {
		t.Fatalf("result with a hub token = %d, want 401", code)
	}

	tok := f.token(f.key, nil)
	plan := `{"status":"planned","plan":{"add":1,"change":0,"destroy":2,"addresses":["vault_mount.old","vault_policy.legacy"]}}`
	if code, resp := f.post(f.step.StepID, "result", tok, plan); code != http.StatusOK || resp["status"] != hubstore.ReleaseStepRunning {
		t.Fatalf("planned report = %d %v, want 200 still running", code, resp)
	}
	detail, err := ReadReleaseStepDetail(f.stepNow(f.step.StepID).DetailJSON)
	if err != nil || detail.Plan == nil || detail.Plan.Destroy != 2 || len(detail.Plan.Addresses) != 2 || detail.NonceHash == "" || detail.Claim == nil {
		t.Fatalf("detail after the plan = %+v, %v; want the plan beside the dispatch and claim", detail, err)
	}
	if code, resp := f.post(f.step.StepID, "result", tok, `{"status":"succeeded","summary":"applied"}`); code != http.StatusOK {
		t.Fatalf("result = %d %v", code, resp)
	}
	if got := f.stepNow(f.step.StepID); got.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("step = %+v, want succeeded", got)
	}
	if code, _ := f.post(f.step.StepID, "result", tok, `{"status":"failed"}`); code != http.StatusConflict {
		t.Fatalf("result after the step finished = %d, want 409", code)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestOperatorStepClaimRefusesAStepTheRunIsNotAtOrAnAdminOwnsTheRelease(t *testing.T) {
	ctx := context.Background()
	f := newOIDCFixture(t, testPlannedControl)
	laterNonce, later := f.dispatch(2)
	claim := func(stepID, nonce string) (int, map[string]any) {
		return f.post(stepID, "claim", f.token(f.key, nil), `{"nonce":"`+nonce+`"}`)
	}

	if code, resp := claim(later.StepID, laterNonce); code != http.StatusConflict || resp["error"] != "release-run-not-at-step" {
		t.Fatalf("claim behind an unfinished earlier step = %d %v, want 409 release-run-not-at-step", code, resp)
	}

	// The step runs after the rollout, so only a rolling_out run executes
	// it: a run rolling back, fixing, retrying, waiting for a person, done or
	// at another step kind's state releases no target.
	for _, state := range []string{
		hubstore.ReleaseRunNeedsHuman, hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunFixing,
		hubstore.ReleaseRunRetrying, hubstore.ReleaseRunSoaking, hubstore.ReleaseRunPreparing, hubstore.ReleaseRunReleased,
	} {
		other := f.run
		other.State = state
		if err := f.st.UpdateReleaseRun(ctx, other); err != nil {
			t.Fatal(err)
		}
		if code, resp := claim(f.step.StepID, f.nonce); code != http.StatusConflict || resp["error"] != "release-run-not-at-step" {
			t.Fatalf("claim while the run is %s = %d %v, want 409 release-run-not-at-step", state, code, resp)
		}
	}
	if err := f.st.UpdateReleaseRun(ctx, f.run); err != nil {
		t.Fatal(err)
	}

	if code, resp := apiJSON(t, http.MethodPut, f.base+actionRepoURL+"/release-owner", testToken, `{"note":"mine"}`); code != http.StatusOK {
		t.Fatalf("take release = %d %v", code, resp)
	}
	if code, resp := claim(f.step.StepID, f.nonce); code != http.StatusConflict || resp["error"] != codeReleaseOwnedByOther {
		t.Fatalf("claim while an admin owns the release = %d %v, want 409 %s", code, resp, codeReleaseOwnedByOther)
	}
	for _, s := range []hubstore.ReleaseStep{f.step, later} {
		if got := f.stepNow(s.StepID); got.Status != hubstore.ReleaseStepDispatched || got.ExternalRef != "" {
			t.Fatalf("step %d after refused claims = %+v, want still dispatched", s.Seq, got)
		}
	}
	if got := f.runs.reported(); len(got) != 0 {
		t.Fatalf("controller told of %v, want no claimed step", got)
	}
}
