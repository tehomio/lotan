package hubserver

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	devOpsRepoToken  = "ingest-secret-repo-0123456789abcdef0123456789abcdef"
	devOpsOtherToken = "ingest-secret-other-fedcba9876543210fedcba9876543210"

	devOpsReport = `{"schema":"lotan.devops.report/v1","run_id":"r1","attempt":1,"workflow":"ci","duration_ms":90000,"queue_ms":30000,"conclusion":"success"}`
)

// fakeDevOpsIngester is a thread-safe DevOpsIngester keyed by lowercase repo
// name.
type fakeDevOpsIngester struct {
	mu      sync.Mutex
	secrets map[string]string
	got     []devops.Report
}

func (f *fakeDevOpsIngester) AuthenticateIngest(_ context.Context, repoName, token string) (bool, error) {
	want, ok := f.secrets[strings.ToLower(repoName)]
	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1, nil
}

func (f *fakeDevOpsIngester) IngestDevOpsReport(_ context.Context, _ string, rep devops.Report) (DevOpsIngestResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, rep)
	return DevOpsIngestResult{RunID: rep.RunID, Attempt: rep.Attempt, JobsStored: len(rep.Jobs), TestsStored: len(rep.Tests), Wakes: 1}, nil
}

func (f *fakeDevOpsIngester) reports() []devops.Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]devops.Report(nil), f.got...)
}

// sloSourceIngester adds a fixed SLO target list to the fake ingester.
type sloSourceIngester struct {
	*fakeDevOpsIngester
	targets []devops.SLOTarget
}

func (f sloSourceIngester) DevOpsSLOTargets(context.Context, string) ([]devops.SLOTarget, error) {
	return f.targets, nil
}

func ingestURL(base, repo string) string {
	return base + "/api/v1/repos/" + url.PathEscape(repo) + "/devops/ingest"
}

func TestDevOpsIngestIsScopedToItsRouteAndRepo(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	// The stored name's case differs from the configured one.
	for _, r := range []hubstore.Repo{{HubRepoID: "org/repo", RepoName: "Org/Repo"}, {HubRepoID: "org/other", RepoName: "org/other"}} {
		if err := st.UpsertRepo(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	ing := &fakeDevOpsIngester{secrets: map[string]string{"org/repo": devOpsRepoToken, "org/other": devOpsOtherToken}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DevOps: ing})

	workerTok := mintRoleToken(t, base, "w1", hubstore.RoleWorker, []string{"Org/Repo"})
	supTok := mintRoleToken(t, base, "s1", hubstore.RoleSupervisor, []string{"Org/Repo"})
	supOtherTok := mintRoleToken(t, base, "s2", hubstore.RoleSupervisor, []string{"org/other"})

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sreq, _ := http.NewRequestWithContext(sctx, http.MethodGet, base+"/api/v1/events", http.NoBody)
	sreq.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events := sseReader{bufio.NewScanner(resp.Body)}

	repoURL := ingestURL(base, "org/repo")
	code, body, raw := postWebhookRaw(t, repoURL, devOpsRepoToken, devOpsReport)
	if code != http.StatusOK {
		t.Fatalf("own ingest token = %d %s, want 200", code, raw)
	}
	if body["hubRepoId"] != "org/repo" || body["runId"] != "r1" || body["attempt"] != float64(1) || body["wakes"] != float64(1) ||
		body["jobsStored"] != float64(0) || body["testsStored"] != float64(0) || body["regressionsDetected"] != float64(0) {
		t.Fatalf("ingest response = %v", body)
	}
	awaitEvent(t, events, "devops", "org/repo")
	if got := ing.reports(); len(got) != 1 || got[0].RunID != "r1" || got[0].Workflow != "ci" {
		t.Fatalf("ingested = %+v, want the one report", got)
	}

	// Strictly scoped: another repo's route, an unknown repo and a wrong
	// secret are the same 401, as is the token on any other route.
	other := ingestURL(base, "org/other")
	for name, c := range map[string]int{
		"other repo's route": first(postWebhookRaw(t, other, devOpsRepoToken, devOpsReport)),
		"unknown repo":       first(postWebhookRaw(t, ingestURL(base, "org/nope"), devOpsRepoToken, devOpsReport)),
		"wrong secret":       first(postWebhookRaw(t, repoURL, devOpsOtherToken, devOpsReport)),
		"no credentials":     first(postWebhookRaw(t, repoURL, "", devOpsReport)),
	} {
		if c != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, c)
		}
	}
	for _, p := range []string{"summary", "series", "regressions"} {
		hdr := map[string]string{"Authorization": "Bearer " + devOpsRepoToken}
		if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/repos/org%2Frepo/devops/"+p, "", hdr); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("ingest token on GET %s = %d, want 401", p, r.StatusCode)
		}
	}
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/repos", "", map[string]string{"Authorization": "Bearer " + devOpsRepoToken}); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("ingest token on GET /repos = %d, want 401", r.StatusCode)
	}

	// Hub credentials: worker 403, admin and in-scope supervisor 200, a
	// supervisor of another repository 403.
	if c := first(postWebhookRaw(t, repoURL, workerTok, devOpsReport)); c != http.StatusForbidden {
		t.Errorf("worker token = %d, want 403", c)
	}
	if c := first(postWebhookRaw(t, repoURL, testToken, devOpsReport)); c != http.StatusOK {
		t.Errorf("admin token = %d, want 200", c)
	}
	if c := first(postWebhookRaw(t, repoURL, supTok, devOpsReport)); c != http.StatusOK {
		t.Errorf("in-scope supervisor = %d, want 200", c)
	}
	if c := first(postWebhookRaw(t, repoURL, supOtherTok, devOpsReport)); c != http.StatusForbidden {
		t.Errorf("out-of-scope supervisor = %d, want 403", c)
	}

	// Refusals: bad schema 400, over-cap body 413, both audited as failed.
	if c := first(postWebhookRaw(t, repoURL, devOpsRepoToken, `{"schema":"nope"}`)); c != http.StatusBadRequest {
		t.Errorf("invalid report = %d, want 400", c)
	}
	big := `{"schema":"lotan.devops.report/v1","workflow":"` + strings.Repeat("a", devops.MaxIngestBytes) + `"}`
	if c := first(postWebhookRaw(t, repoURL, devOpsRepoToken, big)); c != http.StatusRequestEntityTooLarge {
		t.Errorf("5 MiB body = %d, want 413", c)
	}

	rows := auditRows(t, base, testToken, "action="+actionDevOpsIngest)
	if !hasAudit(rows, actionDevOpsIngest, AuditOK, RoleDevOpsIngest, "r1") {
		t.Errorf("missing ok audit row for the ingest credential: %v", rows)
	}
	if !hasAudit(rows, actionDevOpsIngest, AuditOK, RoleAdmin, "r1") || !hasAudit(rows, actionDevOpsIngest, AuditOK, RoleSupervisor, "r1") {
		t.Errorf("missing ok audit rows for admin and supervisor: %v", rows)
	}
	if !hasAudit(rows, actionDevOpsIngest, AuditFailed, RoleDevOpsIngest, "") {
		t.Errorf("missing failed audit row: %v", rows)
	}
	for _, r := range rows {
		if b, _ := json.Marshal(r); strings.Contains(string(b), devOpsRepoToken) {
			t.Fatalf("audit row leaked the ingest secret: %s", b)
		}
		if r["actorRole"] == RoleDevOpsIngest && r["actorName"] != "devops-ingest:Org/Repo" {
			t.Errorf("ingest actorName = %v", r["actorName"])
		}
	}
}

func first(code int, _ map[string]any, _ string) int { return code }

func TestDevOpsIngestWithoutBackendIsUnavailable(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	if c := first(postWebhookRaw(t, ingestURL(base, actionRepo), testToken, devOpsReport)); c != http.StatusServiceUnavailable {
		t.Fatalf("ingest without a backend = %d, want 503", c)
	}
	// No backend, so no ingest credential is accepted either.
	if c := first(postWebhookRaw(t, ingestURL(base, actionRepo), devOpsRepoToken, devOpsReport)); c != http.StatusUnauthorized {
		t.Fatalf("ingest token without a backend = %d, want 401", c)
	}
}

// unreadableSecretIngester is an ingester whose configured secret cannot be
// read (a missing secret_file): every check is an error.
type unreadableSecretIngester struct{ *fakeDevOpsIngester }

func (unreadableSecretIngester) AuthenticateIngest(context.Context, string, string) (bool, error) {
	return false, errors.New("secret_file /run/secrets/missing: no such file or directory")
}

func TestDevOpsIngestUnreadableSecretIsTheSame401AsNoToken(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	ing := unreadableSecretIngester{&fakeDevOpsIngester{}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DevOps: ing})
	noCode, _, noBody := postWebhookRaw(t, ingestURL(base, actionRepo), "", devOpsReport)
	wrongCode, _, wrongBody := postWebhookRaw(t, ingestURL(base, actionRepo), devOpsRepoToken, devOpsReport)
	if noCode != http.StatusUnauthorized || wrongCode != noCode || wrongBody != noBody {
		t.Fatalf("unreadable secret: wrong token = %d %s, no token = %d %s; want the same 401", wrongCode, wrongBody, noCode, noBody)
	}
	if got := ing.reports(); len(got) != 0 {
		t.Fatalf("an unreadable secret admitted %d reports", len(got))
	}
}

func TestDevOpsReadRoutesAreUnsupportedWithoutAStore(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true})
	for _, p := range []string{"summary", "series", "regressions"} {
		code, body := fetch(t, base+"/api/v1/repos/org%2Frepo/devops/"+p)
		if code != http.StatusNotImplemented || field(t, body, "error") != "unsupported" {
			t.Errorf("GET %s without a store = %d %s, want 501 unsupported", p, code, body)
		}
	}
}

func TestDevOpsReadRoutesReportEmptyAndSeededHistory(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	seedRepo(t, st)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	slos := sloSourceIngester{fakeDevOpsIngester: &fakeDevOpsIngester{}, targets: []devops.SLOTarget{
		{Indicator: devops.IndicatorCIWall, P50Max: 1e9},
		{Indicator: devops.IndicatorCIWall, Subject: "deploy", P50Max: 1e9},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DevOps: slos, Now: func() time.Time { return now }})
	supTok := mintRoleToken(t, base, "s1", hubstore.RoleSupervisor, []string{actionRepo})
	supOtherTok := mintRoleToken(t, base, "s2", hubstore.RoleSupervisor, []string{"org/other"})
	get := func(tok, path string) (int, map[string]any) {
		return apiJSON(t, http.MethodGet, base+"/api/v1/repos/org%2Frepo/devops/"+path, tok, "")
	}

	// Empty: 200 with hasData false on all three.
	for _, p := range []string{"summary", "series", "regressions"} {
		if code, body := get(testToken, p); code != http.StatusOK || body["hasData"] != false {
			t.Fatalf("empty GET %s = %d %v, want 200 hasData false", p, code, body)
		}
	}
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/repos/org%2Fnope/devops/summary", testToken, ""); code != http.StatusNotFound {
		t.Errorf("unknown repo = %d, want 404", code)
	}

	// Twenty runs: execution time steps from 60s to 120s at run 11 while the
	// queue wait stays 30s.
	for i := range 20 {
		run := 60000
		if i >= 10 {
			run = 120000
		}
		done := now.Add(time.Duration(i-30) * time.Minute)
		err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
			HubRepoID: actionRepo, RunID: fmt.Sprintf("run-%02d", i), Attempt: 1, Workflow: "ci",
			HeadSHA: fmt.Sprintf("%040x", i+1), Conclusion: "success", StartedAt: done, CompletedAt: done,
			DurationMS: int64(run + 30000), QueueMS: 30000, IngestedAt: done,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A run outside the 7d window is ignored.
	old := now.Add(-10 * 24 * time.Hour)
	if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{HubRepoID: actionRepo, RunID: "old", Attempt: 1, Workflow: "ci", StartedAt: old, CompletedAt: old, IngestedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertDevOpsRegression(ctx, hubstore.DevOpsRegression{
		RegressionID: "g1", HubRepoID: actionRepo, Fingerprint: "fp1", Kind: devops.KindCILatency, Subject: "ci",
		Status: "open", Severity: "critical", FirstBadSHA: "abc1234", DetectedAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	code, sum := get(testToken, "summary")
	if code != http.StatusOK || sum["hasData"] != true || sum["runs"] != float64(20) || sum["window"] != "7d" || sum["openRegressions"] != float64(1) {
		t.Fatalf("summary = %d %v", code, sum)
	}
	if queue, _ := sum["queue"].(map[string]any); queue["p50Ms"] != float64(30000) || queue["p90Ms"] != float64(30000) {
		t.Errorf("queue split = %v, want constant 30000", sum["queue"])
	}
	if run, _ := sum["run"].(map[string]any); run["p90Ms"] != float64(120000) {
		t.Errorf("run p90 = %v, want 120000 (queue excluded)", sum["run"])
	}

	code, series := get(testToken, "series")
	pts, _ := series["points"].([]any)
	cps, _ := series["changePoints"].([]any)
	if code != http.StatusOK || series["hasData"] != true || len(pts) != 20 || len(cps) != 1 {
		t.Fatalf("series = %d %d points %d change points: %v", code, len(pts), len(cps), series)
	}
	if p0, _ := pts[0].(map[string]any); p0["runId"] != "run-00" || p0["value"] != float64(60000) {
		t.Errorf("series is not oldest-first execution time: first = %v", pts[0])
	}
	if cp, _ := cps[0].(map[string]any); cp["firstBadSha"] != fmt.Sprintf("%040x", 11) || cp["regression"] != true || cp["lastGoodSha"] != fmt.Sprintf("%040x", 10) {
		t.Errorf("change point attribution = %v", cps[0])
	}
	if _, q := get(testToken, "series?kind=ci_queue"); len(q["changePoints"].([]any)) != 0 {
		t.Errorf("a constant queue wait must not read as a change: %v", q["changePoints"])
	}

	code, regs := get(testToken, "regressions?status=open")
	rows, _ := regs["regressions"].([]any)
	if code != http.StatusOK || regs["hasData"] != true || len(rows) != 1 || rows[0].(map[string]any)["fingerprint"] != "fp1" {
		t.Fatalf("regressions = %d %v", code, regs)
	}
	if _, regs = get(testToken, "regressions?status=resolved"); regs["hasData"] != false {
		t.Errorf("resolved regressions = %v, want hasData false", regs)
	}

	// Validation and repo-scoped RBAC.
	for _, p := range []string{"summary?window=3d", "series?kind=bogus", "series?kind=suite_latency", "regressions?status=x", "regressions?limit=0"} {
		if code, _ := get(testToken, p); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", p, code)
		}
	}
	if code, _ := get(supTok, "summary"); code != http.StatusOK {
		t.Errorf("in-scope supervisor summary = %d, want 200", code)
	}
	if code, _ := get(supOtherTok, "summary"); code != http.StatusForbidden {
		t.Errorf("out-of-scope supervisor summary = %d, want 403", code)
	}

	// A subject-scoped SLO target is evaluated only on that workflow's runs.
	for i := range 5 {
		done := now.Add(time.Duration(-i-1) * time.Minute)
		err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
			HubRepoID: actionRepo, RunID: fmt.Sprintf("deploy-%d", i), Attempt: 1, Workflow: "deploy",
			Conclusion: "success", StartedAt: done, CompletedAt: done, DurationMS: 10000, IngestedAt: done,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, sum = get(testToken, "summary")
	sloViews, _ := sum["slos"].([]any)
	if len(sloViews) != 2 {
		t.Fatalf("slos = %v, want 2", sum["slos"])
	}
	for _, v := range sloViews {
		view, _ := v.(map[string]any)
		want := float64(25)
		if view["subject"] == "deploy" {
			want = 5
		}
		if view["samples"] != want {
			t.Errorf("slo %v samples = %v, want %v", view["subject"], view["samples"], want)
		}
	}
}

// TestDevOpsRoutesFollowAdminTokenRepoScope: an admin token scoped to
// another repository is refused every DevOps route of this repository, like
// the other repo-scoped routes; an admin token scoped to it is admitted.
func TestDevOpsRoutesFollowAdminTokenRepoScope(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DevOps: &fakeDevOpsIngester{}})
	ownTok := mintRoleToken(t, base, "own", hubstore.RoleAdmin, []string{actionRepo})
	otherTok := mintRoleToken(t, base, "other", hubstore.RoleAdmin, []string{"org/other"})

	for tok, want := range map[string]int{ownTok: http.StatusOK, otherTok: http.StatusForbidden} {
		for _, p := range []string{"summary", "series", "regressions"} {
			if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/repos/org%2Frepo/devops/"+p, tok, ""); code != want {
				t.Errorf("GET %s with admin scoped to own=%v: %d, want %d", p, tok == ownTok, code, want)
			}
		}
		if c := first(postWebhookRaw(t, ingestURL(base, actionRepo), tok, devOpsReport)); c != want {
			t.Errorf("ingest with admin scoped to own=%v: %d, want %d", tok == ownTok, c, want)
		}
	}
}
