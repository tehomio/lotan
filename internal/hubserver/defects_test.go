package hubserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	sentrySecret = "sentry-prod-secret-0123456789abcdef"
	otelSecret   = "otel-prod-secret-0123456789abcdef"
	// sentryDelivery is a Sentry event whose message carries an email address
	// and a Bearer token, which ingest must scrub before anything is stored.
	sentryDelivery = `{"data":{"event":{"event_id":"e1","title":"panic: boom","level":"error",
"message":"user alice@example.com failed with Authorization: Bearer abcdef0123456789abcdef0123456789",
"exception":{"values":[{"type":"PanicError","value":"boom","stacktrace":{"frames":[{"filename":"a.go","function":"Run","lineno":3}]}}]}}}}`
)

func defectsURL(parts ...string) string {
	return actionRepoURL + "/" + strings.Join(parts, "/")
}

func TestDefectIngestScrubsSecretsAndIsolatesTheSourceToken(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	wh := newFakeDefectWebhooks(st)
	wh.add("sentry-prod", sentrySecret, defects.SourceSentry, actionRepo)
	wh.add("otel-prod", otelSecret, defects.SourceOTel, actionRepo)
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, DefectWebhooks: wh, Defects: &fakeDefectsBackend{}})
	events, cancel := srv.Registry().Subscribe()
	defer cancel()
	ingest := base + "/api/v1/defects/ingest/sentry-prod"

	code, body := apiJSON(t, http.MethodPost, ingest, sentrySecret, sentryDelivery)
	if code != http.StatusOK || body["recorded"] != float64(1) || body["hubRepoId"] != actionRepo {
		t.Fatalf("ingest with the source secret = %d %v, want 200 recording one defect", code, body)
	}
	got := recv(t, events)
	if got.Kind != ChangeDefects || got.HubRepoID != actionRepo {
		t.Fatalf("SSE event = %+v, want ChangeDefects for %s", got, actionRepo)
	}

	// The stored defect and its event carry neither the email nor the token.
	code, list := apiJSON(t, http.MethodGet, base+defectsURL("defects"), testToken, "")
	if code != http.StatusOK || len(list["defects"].([]any)) != 1 {
		t.Fatalf("GET defects = %d %v, want the one ingested defect", code, list)
	}
	id := field(t, jsonOf(t, list), "defects", 0, "defectId").(string)
	code, one := apiJSON(t, http.MethodGet, base+defectsURL("defects", id), testToken, "")
	raw := jsonOf(t, one)
	if code != http.StatusOK || strings.Contains(raw, "alice@example.com") || strings.Contains(raw, "abcdef0123456789abcdef0123456789") {
		t.Fatalf("GET defect = %d %s, want 200 with email and token scrubbed", code, raw)
	}
	if rows := auditRows(t, base, testToken, "action=defect.ingest"); !hasAudit(rows, "defect.ingest", "ok", RoleWebhook, "sentry-prod") {
		t.Fatalf("defect.ingest audit = %v, want the webhook's ok row", rows)
	}

	// The secret opens only its own source's ingest route.
	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/defects/ingest/otel-prod", sentrySecret, `{}`); code != http.StatusUnauthorized {
		t.Fatalf("sentry secret on the otel source = %d, want 401", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/repos", sentrySecret, ""); code != http.StatusUnauthorized {
		t.Fatalf("sentry secret on GET /repos = %d, want 401", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, ingest, "wrong-secret", sentryDelivery); code != http.StatusUnauthorized {
		t.Fatalf("wrong secret = %d, want 401", code)
	}

	// Per-principal admission: a worker is refused; a supervisor needs the
	// source's repository in scope.
	worker := mint(t, st, "w", hubstore.RoleWorker, actionRepo)
	if code, _ := apiJSON(t, http.MethodPost, ingest, worker, sentryDelivery); code != http.StatusForbidden {
		t.Fatalf("worker token = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, ingest, mint(t, st, "out", RoleSupervisor, "org/other"), sentryDelivery); code != http.StatusForbidden {
		t.Fatalf("out-of-scope supervisor = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, ingest, mint(t, st, "in", RoleSupervisor, actionRepo), sentryDelivery); code != http.StatusOK {
		t.Fatalf("in-scope supervisor = %d, want 200", code)
	}
	if code, body := apiJSON(t, http.MethodPost, ingest, testToken, `not json`); code != http.StatusBadRequest {
		t.Fatalf("malformed delivery = %d %v, want 400", code, body)
	}
}

func TestDefectReadsAndResumeFollowTheRoleRules(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	for _, d := range []hubstore.Defect{
		{DefectID: "def-1", HubRepoID: actionRepo, Fingerprint: "aaaaaaaaaaaaaaaa", Severity: "p1", Status: "open", Title: "boom", OriginEpic: "rp-epic", OriginConfidence: "correlated"},
		{DefectID: "def-2", HubRepoID: "org/other", Fingerprint: "bbbbbbbbbbbbbbbb", Severity: "p2", Status: "open", Title: "elsewhere"},
	} {
		d.FirstSeenAt, d.LastSeenAt = now, now
		if _, err := st.UpsertDefect(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: actionRepo, Adapter: "prod", DeploySHA: "new", PreviousSHA: "old",
		Status: "soaking", ErrorThreshold: 1, StartedAt: now, SoakEndsAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	backend := &fakeDefectsBackend{status: DefectsStatus{StormPaused: true, MaxOpenDefects: 5}}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Defects: backend})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	events, cancel := srv.Registry().Subscribe()
	defer cancel()

	code, body := apiJSON(t, http.MethodGet, base+defectsURL("defects"), sup, "")
	if code != http.StatusOK || body["status"].(map[string]any)["stormPaused"] != true ||
		field(t, jsonOf(t, body), "defects", 0, "origin", "epic") != "rp-epic" || len(body["defects"].([]any)) != 1 {
		t.Fatalf("supervisor GET defects = %d %v, want 200 with only this repo's defect and the storm state", code, body)
	}
	if code, body := apiJSON(t, http.MethodGet, base+defectsURL("defects", "def-2"), sup, ""); code != http.StatusNotFound {
		t.Fatalf("GET another repo's defect = %d %v, want 404", code, body)
	}
	if code, body := apiJSON(t, http.MethodGet, base+defectsURL("soaks"), sup, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "soaks", 0, "status") != "soaking" {
		t.Fatalf("GET soaks = %d %v, want the soaking deploy", code, body)
	}

	// Only a human admin lifts a storm pause.
	if code, _ := apiJSON(t, http.MethodPost, base+defectsURL("defects", "resume"), sup, ``); code != http.StatusForbidden {
		t.Fatalf("supervisor resume = %d, want 403", code)
	}
	if got := backend.resumes(); len(got) != 0 {
		t.Fatalf("resumed %v after a refused request, want none", got)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+defectsURL("defects", "resume"), mint(t, st, "w", hubstore.RoleWorker, actionRepo), ``); code != http.StatusForbidden {
		t.Fatalf("worker resume = %d, want 403", code)
	}
	code, body = apiJSON(t, http.MethodPost, base+defectsURL("defects", "resume"), testToken, ``)
	if code != http.StatusOK || body["status"].(map[string]any)["stormPaused"] != false || len(backend.resumes()) != 1 {
		t.Fatalf("admin resume = %d %v, want 200 clearing the pause", code, body)
	}
	if got := recv(t, events); got.Kind != ChangeDefects || got.HubRepoID != actionRepo {
		t.Fatalf("SSE event = %+v, want ChangeDefects", got)
	}
	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, "api.request", "denied", RoleSupervisor, "") || !hasAudit(rows, "defect.resume", "ok", RoleAdmin, actionRepo) {
		t.Fatalf("audit = %v, want the supervisor's denial and the admin's resume", rows)
	}
}

func TestDefectRoutesAnswer501WithoutTheDefectsFlow(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, defectsURL("defects")}, {http.MethodGet, defectsURL("soaks")},
		{http.MethodPost, defectsURL("defects", "resume")}, {http.MethodPost, defectsURL("rollback")},
	} {
		if code, body := apiJSON(t, r.method, base+r.path, testToken, ``); code != http.StatusNotImplemented || body["error"] != "not-implemented" {
			t.Fatalf("%s %s = %d %v, want 501", r.method, r.path, code, body)
		}
	}
}

func TestDefectRetroFilesDeduplicatedSiblingsAndOneTier2Bead(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Now().UTC()
	if _, err := st.UpsertDefect(ctx, hubstore.Defect{
		DefectID: "def-1", HubRepoID: actionRepo, Fingerprint: "aaaaaaaaaaaaaaaa", Severity: "p1", Status: "resolved", Title: "boom",
		OriginEpic: "rp-1", OriginConfidence: "correlated", FirstSeenAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	writer := newFakeBeadWriter(beads.Bead("rp-1", "the originating epic"))
	srv, base := startServer(t, Options{
		AuthToken: testToken, Store: st, Defects: &fakeDefectsBackend{status: DefectsStatus{MaxOpenDefects: 5}},
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	_ = srv
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	retro := `{"schema":"lotan.defect.retro/v1","defect_id":"def-1","hub_repo_id":"` + actionRepo + `","origin_epic":"rp-1",
"origin_confidence":"correlated","escape_stage":"over-mocked-test","root_cause_summary":"the seam was stubbed",
"sibling_findings":[{"file":"internal/x/y.go","line":12,"summary":"same unchecked error"}],
"guardrail_proposals":[{"tier":2,"kind":"ci-rule","target_path":".github/workflows/ci.yml","rationale":"run the seam test"}],
"tier2_eligible":true,"tier2_trigger_reason":"severity:p1"}`

	code, body := apiJSON(t, http.MethodPost, base+defectsURL("defects", "def-1", "retro"), sup, retro)
	if code != http.StatusOK || body["siblingsFiled"] != float64(1) || body["tier2Eligible"] != true || body["tier2BeadId"] == "" {
		t.Fatalf("POST retro = %d %v, want one sibling and a tier-2 bead for a P1 escape", code, body)
	}
	if len(writer.created) != 2 {
		t.Fatalf("created %d beads, want the sibling and the tier-2 guardrail", len(writer.created))
	}
	sibling, tier2 := writer.created[0], writer.created[1]
	if !strings.Contains(strings.Join(sibling.Labels, ","), defects.LabelReproRequired) || len(sibling.CausedBy) != 1 || sibling.CausedBy[0] != "rp-1" || len(sibling.Metadata) == 0 {
		t.Fatalf("sibling bead = %+v, want repro-required, caused-by rp-1 and defect_origin metadata", sibling)
	}
	if !strings.Contains(strings.Join(tier2.Labels, ","), defects.LabelGateReadyPR) || !strings.Contains(strings.Join(tier2.Labels, ","), defects.LabelGuardrailTier2) {
		t.Fatalf("tier-2 bead labels = %v, want gate:ready-pr and guardrail:tier2", tier2.Labels)
	}

	// Posting the same retro again files nothing new and keeps the one bead.
	code, again := apiJSON(t, http.MethodPost, base+defectsURL("defects", "def-1", "retro"), sup, retro)
	if code != http.StatusOK || len(writer.created) != 2 || again["tier2BeadId"] != body["tier2BeadId"] {
		t.Fatalf("repeat retro = %d %v with %d beads, want the same tier-2 bead and no new beads", code, again, len(writer.created))
	}
	code, one := apiJSON(t, http.MethodGet, base+defectsURL("defects", "def-1"), sup, "")
	if code != http.StatusOK || len(one["retros"].([]any)) != 1 {
		t.Fatalf("GET defect = %d %v, want its single retro", code, one)
	}
	if code, body := apiJSON(t, http.MethodPost, base+defectsURL("defects", "def-1", "retro"), sup, `{"schema":"nope"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid retro = %d %v, want 400", code, body)
	}
}

// deployScripts writes an adapter's executables under a temp dir: the deploy
// that always succeeds, a verify that passes only for the commit $want, and a
// rollback that succeeds or fails per rollbackOK.
func deployScripts(t *testing.T, want string, rollbackOK bool) (deploy, verify, rollback, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "rolled-back-to")
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
			t.Fatal(err)
		}
		return p
	}
	rollbackBody := "echo \"$LOTAN_ROLLBACK_TARGET_SHA\" > " + marker
	if !rollbackOK {
		rollbackBody = "exit 1"
	}
	return write("deploy.sh", "echo shipped"), write("verify.sh", `[ "$LOTAN_DEPLOY_SHA" = "`+want+`" ]`), write("rollback.sh", rollbackBody), marker
}

// onDefaultBranch is a DeployCommitCheck that finds every commit on the
// default branch.
func onDefaultBranch(context.Context, hubstore.Repo, string) error { return nil }

func TestFailedSmokeCheckRollsBackSetsHoldsAndHandsOffTheForwardFix(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	deploy, verify, rollback, marker := deployScripts(t, "900d01d", true)
	failDeploy, failVerify, failRollback, _ := deployScripts(t, "900d01d", false)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"prod": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}},
		"soak": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
		"stuck": {
			Command: []string{failDeploy}, VerifyCommand: []string{failVerify}, RollbackCommand: []string{failRollback},
		},
	}}
	backend := &fakeDefectsBackend{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DeployCommitCheck: onDefaultBranch, Deployer: executor, Defects: backend})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	post := func(adapter, sha, prev string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"`+adapter+`","deploySha":"`+sha+`","previousSha":"`+prev+`"}`)
	}

	// A smoke check that fails at the new commit rolls the runtime back to the
	// previous one, re-verifies it there, and sets both holds.
	code, body := post("prod", "bad0e11", "900d01d")
	if code != http.StatusBadGateway || body["error"] != "deploy-rolled-back" {
		t.Fatalf("deploy with a failing smoke check = %d %v, want 502 deploy-rolled-back", code, body)
	}
	if got, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(got)) != "900d01d" {
		t.Fatalf("rollback marker = %q, %v; want the rollback to target 900d01d", got, err)
	}
	rt, err := st.GetReleaseTrain(context.Background(), actionRepo)
	if err != nil || !rt.DeployHold || !rt.ReleaseHold {
		t.Fatalf("release train = %+v, %v; want deploy_hold and release_hold", rt, err)
	}
	soaks, err := st.ListDeploySoaks(context.Background(), actionRepo, 10)
	if err != nil || len(soaks) != 1 || soaks[0].Status != "rolled_back" || soaks[0].PreviousSHA != "900d01d" {
		t.Fatalf("soaks = %+v, %v; want one rolled_back soak targeting 900d01d", soaks, err)
	}
	if got := backend.regressed(); len(got) != 1 || got[0].SoakID != soaks[0].SoakID {
		t.Fatalf("deploy regressions handed to the flow = %+v, want the rolled-back soak", got)
	}

	// The release hold now refuses the next deploy until a human clears it.
	if code, body := post("prod", "900d01d", ""); code != http.StatusConflict || body["error"] != "deploy-hold" {
		t.Fatalf("deploy under the rollback hold = %d %v, want 409 deploy-hold", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false,"releaseHold":false}`); code != http.StatusOK {
		t.Fatalf("admin clear holds = %d, want 200", code)
	}

	// A passing smoke check with a soak window leaves the deploy soaking,
	// and the operator can still roll it back by hand.
	code, body = post("soak", "900d01d", "")
	pd, _ := body["postDeploy"].(map[string]any)
	if code != http.StatusOK || pd["status"] != "soaking" || pd["rolledBack"] != false {
		t.Fatalf("deploy with a passing smoke check = %d %v, want 200 soaking", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", sup, `{"previousSha":"900d01d","reason":"customer report"}`)
	if code != http.StatusOK || body["soak"].(map[string]any)["status"] != "rolled_back" {
		t.Fatalf("operator rollback = %d %v, want 200 rolled_back", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", sup, `{}`); code != http.StatusNotFound || body["error"] != "soak-not-found" {
		t.Fatalf("rollback with nothing left to roll back = %d %v, want 404 soak-not-found", code, body)
	}

	// A rollback that fails keeps the holds and is reported, not hidden.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false,"releaseHold":false}`); code != http.StatusOK {
		t.Fatalf("admin clear holds = %d, want 200", code)
	}
	code, body = post("stuck", "bad0e11", "900d01d")
	if code != http.StatusBadGateway || body["error"] != "rollback-failed" {
		t.Fatalf("deploy whose rollback fails = %d %v, want 502 rollback-failed", code, body)
	}
	if rt, err := st.GetReleaseTrain(context.Background(), actionRepo); err != nil || !rt.DeployHold || !rt.ReleaseHold {
		t.Fatalf("release train after a failed rollback = %+v, %v; want both holds kept", rt, err)
	}
}

func TestBeadRoutesCarryCausedByAndMetadata(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	writer := newFakeBeadWriter(beads.Bead("rp-epic", "origin"))
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", sup,
		`{"title":"defect","causedBy":["rp-epic"],"metadata":{"defect_origin":{"origin_epic":"rp-epic"}}}`)
	if code != http.StatusCreated || len(writer.created) != 1 || writer.created[0].CausedBy[0] != "rp-epic" ||
		!strings.Contains(string(writer.created[0].Metadata), "defect_origin") {
		t.Fatalf("create with causedBy and metadata = %d %v (%+v), want both forwarded", code, body, writer.created)
	}
	id := field(t, jsonOf(t, body), "bead", "id").(string)
	for _, bad := range []string{`{"title":"x","causedBy":["not a bead id"]}`, `{"title":"x","metadata":[1]}`} {
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", sup, bad); code != http.StatusBadRequest {
			t.Fatalf("create %s = %d %v, want 400", bad, code, body)
		}
	}
	code, body = apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/"+id, sup,
		`{"deps":[{"dependsOn":"rp-epic","type":"caused-by"}],"metadata":{"k":"v"}}`)
	updated, _ := writer.Show(id)
	if code != http.StatusOK || string(updated.Metadata) != `{"k":"v"}` || len(writer.deps) != 1 || !strings.HasSuffix(writer.deps[0], ":caused-by") {
		t.Fatalf("update with a caused-by dep and metadata = %d %v (deps %v, metadata %s)", code, body, writer.deps, updated.Metadata)
	}
}

func TestRollbackRefusalsAndNoDefectsFlowLeaveStateAlone(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	deploy, verify, rollback, _ := deployScripts(t, "900d01d", true)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"soak":      {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
		"no-roll":   {Command: []string{deploy}, VerifyCommand: []string{verify}, SoakWindow: time.Hour},
		"with-roll": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
	}}
	tok := mint(t, st, "sup", RoleSupervisor, actionRepo)

	// Without the defects flow nothing promotes a soak, so a verified deploy
	// is healthy at once rather than soaking forever.
	_, noFlow := startServer(t, Options{AuthToken: testToken, Store: st, DeployCommitCheck: onDefaultBranch, Deployer: executor})
	code, body := apiJSON(t, http.MethodPost, noFlow+actionRepoURL+"/deploy", tok, `{"adapter":"soak","deploySha":"900d01d"}`)
	if pd, _ := body["postDeploy"].(map[string]any); code != http.StatusOK || pd["status"] != "healthy" {
		t.Fatalf("deploy without the defects flow = %d %v, want 200 and a healthy soak", code, body)
	}

	// A rollback the executor would refuse changes nothing: the soak stays as
	// it was, no hold is set and the flow is not told.
	backend := &fakeDefectsBackend{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DeployCommitCheck: onDefaultBranch, Deployer: executor, Defects: backend})
	seed := func(id, adapter, prev string) {
		t.Helper()
		if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
			SoakID: id, HubRepoID: actionRepo, Adapter: adapter, DeploySHA: "new", PreviousSHA: prev, Status: "soaking",
			StartedAt: time.Now(), SoakEndsAt: time.Now().Add(time.Hour), ErrorThreshold: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("soak-no-target", "with-roll", "")
	seed("soak-no-roll", "no-roll", "900d01d")
	seed("soak-unknown", "gone", "900d01d")
	for _, c := range []struct{ soak, payload string }{
		{"soak-no-target", `{"soakId":"soak-no-target","previousSha":"   "}`},
		{"soak-no-roll", `{"soakId":"soak-no-roll"}`},
		{"soak-unknown", `{"soakId":"soak-unknown"}`},
	} {
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", tok, c.payload); code != http.StatusConflict {
			t.Fatalf("rollback of %s = %d %v, want 409", c.soak, code, body)
		}
		if sk, err := st.GetDeploySoak(ctx, c.soak); err != nil || sk.Status != "soaking" {
			t.Fatalf("soak %s after a refused rollback = %+v, %v; want it still soaking", c.soak, sk, err)
		}
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err == nil && (rt.DeployHold || rt.ReleaseHold) {
		t.Fatalf("release train after refused rollbacks = %+v, want no holds", rt)
	}
	if got := backend.regressed(); len(got) != 0 {
		t.Fatalf("regressions after refused rollbacks = %+v, want none", got)
	}
	// The supplied target is applied once it is non-blank.
	seed("soak-ok", "with-roll", "")
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", tok, `{"soakId":"soak-ok","previousSha":" 900d01d "}`); code != http.StatusOK {
		t.Fatalf("rollback with a supplied target = %d %v, want 200", code, body)
	}
}

func TestDefectRetroSiblingFilingHonorsAConfiguredOpenDefectCap(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Now().UTC()
	for _, d := range []hubstore.Defect{
		{DefectID: "def-1", Fingerprint: "aaaaaaaaaaaaaaaa", Status: "resolved"},
		{DefectID: "def-2", Fingerprint: "bbbbbbbbbbbbbbbb", Status: "open"},
	} {
		d.HubRepoID, d.Severity, d.Title, d.OriginEpic, d.OriginConfidence = actionRepo, "p2", "boom", "rp-1", "correlated"
		d.FirstSeenAt, d.LastSeenAt = now, now
		if _, err := st.UpsertDefect(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	writer := newFakeBeadWriter(beads.Bead("rp-1", "the originating epic"))
	// One open defect against a cap of 2 leaves room for one sibling, not the
	// default cap's four.
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, Defects: &fakeDefectsBackend{status: DefectsStatus{MaxOpenDefects: 2}},
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	retro := `{"schema":"lotan.defect.retro/v1","defect_id":"def-1","hub_repo_id":"` + actionRepo + `","origin_epic":"rp-1",
"origin_confidence":"correlated","escape_stage":"over-mocked-test","root_cause_summary":"the seam was stubbed",
"sibling_findings":[{"file":"a.go","line":1,"summary":"one"},{"file":"b.go","line":2,"summary":"two"},{"file":"c.go","line":3,"summary":"three"}]}`
	code, body := apiJSON(t, http.MethodPost, base+defectsURL("defects", "def-1", "retro"), sup, retro)
	if code != http.StatusOK || body["siblingsFiled"] != float64(1) || len(writer.created) != 1 {
		t.Fatalf("POST retro = %d %v with %d beads, want one sibling filed under the configured cap of 2", code, body, len(writer.created))
	}
}

func TestDefectRetroBackfillsAndCorrectsThePrimaryBeadOrigin(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	now := time.Now().UTC()
	const sha = "abc1234def5678abc1234def5678abc1234def56"
	if _, err := st.UpsertDefect(ctx, hubstore.Defect{
		DefectID: "def-1", HubRepoID: actionRepo, Fingerprint: "aaaaaaaaaaaaaaaa", Severity: "p3", Status: "remediating", Title: "boom",
		BeadID: "rp-fix", OriginCommit: sha, OriginConfidence: string(defects.ConfidenceLegacy), FirstSeenAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	fix := beads.Bead("rp-fix", "defect: boom")
	fix.Labels = []string{defects.LabelDefect, defects.LabelLegacyUnattributed}
	writer := newFakeBeadWriter(beads.Bead("rp-epic", "the originating epic"), fix)
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, Defects: &fakeDefectsBackend{status: DefectsStatus{MaxOpenDefects: 5}},
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	post := func(origin string) (hubstore.Defect, beads.Record) {
		t.Helper()
		retro := `{"schema":"lotan.defect.retro/v1","defect_id":"def-1","hub_repo_id":"` + actionRepo + `",` + origin + `,
"escape_stage":"over-mocked-test","root_cause_summary":"the seam was stubbed"}`
		if code, body := apiJSON(t, http.MethodPost, base+defectsURL("defects", "def-1", "retro"), sup, retro); code != http.StatusOK {
			t.Fatalf("POST retro = %d %v", code, body)
		}
		d, err := st.GetDefect(ctx, "def-1")
		if err != nil {
			t.Fatal(err)
		}
		rec, _ := writer.Show("rp-fix")
		return d, rec
	}

	// legacy -> confirmed: the row, the caused-by edge, the metadata and the label follow.
	d, rec := post(`"origin_epic":"rp-epic","origin_confidence":"confirmed"`)
	if d.OriginEpic != "rp-epic" || d.OriginCommit != sha || d.OriginConfidence != string(defects.ConfidenceConfirmed) {
		t.Fatalf("defect origin = %q/%q/%q, want rp-epic/%s/confirmed", d.OriginEpic, d.OriginCommit, d.OriginConfidence, sha)
	}
	if !slices.Contains(writer.deps, "rp-fix->rp-epic:"+beads.CausedByDependency) {
		t.Fatalf("deps = %v, want rp-fix caused-by rp-epic", writer.deps)
	}
	if !strings.Contains(string(rec.Metadata), `"origin_epic":"rp-epic"`) || slices.Contains(rec.Labels, defects.LabelLegacyUnattributed) {
		t.Fatalf("primary bead = %s %v, want confirmed defect_origin and no legacy-unattributed label", rec.Metadata, rec.Labels)
	}

	// confirmed -> legacy: the stale epic does not survive the correction.
	d, rec = post(`"origin_commit":"` + sha + `","origin_confidence":"legacy-unattributed"`)
	if d.OriginEpic != "" || d.OriginBead != "" || d.OriginConfidence != string(defects.ConfidenceLegacy) {
		t.Fatalf("defect origin = %q/%q/%q, want no epic or bead at legacy-unattributed", d.OriginEpic, d.OriginBead, d.OriginConfidence)
	}
	if strings.Contains(string(rec.Metadata), "rp-epic") || !slices.Contains(rec.Labels, defects.LabelLegacyUnattributed) {
		t.Fatalf("primary bead = %s %v, want legacy defect_origin without the stale epic", rec.Metadata, rec.Labels)
	}
}

func TestDeployRefusesInvalidOrOffBranchPreviousSHAForEveryIdentity(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	const (
		goodSHA      = "900d01d"
		deploySHA    = "abc1234"
		invalidSHA   = "not-a-sha;off-branch"
		offBranchSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	)
	commitCheck := func(_ context.Context, _ hubstore.Repo, sha string) error {
		if sha == goodSHA || sha == deploySHA {
			return nil
		}
		return fmt.Errorf("%w: %s", hubcloseout.ErrCommitNotOnDefaultBranch, sha)
	}
	deployer := &fakeDeployer{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Deployer: deployer, DeployCommitCheck: commitCheck})
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)

	type badCase struct {
		prev   string
		status int
		code   string
	}
	badCases := []badCase{
		{invalidSHA, http.StatusBadRequest, "bad-request"},
		{offBranchSHA, http.StatusConflict, "commit-not-on-default-branch"},
	}
	assertRefused := func(actorName, role, tok string) {
		t.Helper()
		for _, tc := range badCases {
			beadID := "b-" + actorName + "-" + tc.code
			payload := `{"adapter":"prod","beadId":"` + beadID + `","deploySha":"` + deploySHA + `","previousSha":"` + tc.prev + `"}`
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", tok, payload)
			if code != tc.status || body["error"] != tc.code {
				t.Fatalf("%s deploy previousSha=%q = %d %v, want %d %s", actorName, tc.prev, code, body, tc.status, tc.code)
			}
			rows := auditRows(t, base, testToken, "action="+actionDeploy)
			found := false
			for _, r := range rows {
				d, _ := r["detail"].(map[string]any)
				if r["outcome"] == AuditDenied && r["actorRole"] == role && r["actorName"] == actorName && r["target"] == beadID && d["previousSha"] == tc.prev {
					found = true
				}
			}
			if !found {
				t.Fatalf("no denied %s audit row for %s (%s) target=%s previousSha=%q: %v", actionDeploy, actorName, role, beadID, tc.prev, rows)
			}
		}
	}

	// Supervisor (owning the release by default) is refused for invalid and off-branch previousSha.
	assertRefused("sup-1", RoleSupervisor, supTok)
	// Both release-owner admin (aaron) and non-owner admin (bob) are refused as well.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"manual release"}`); code != http.StatusOK {
		t.Fatalf("take release owner = %d %v", code, body)
	}
	assertRefused("aaron", RoleAdmin, aaronTok)
	assertRefused("bob", RoleAdmin, bobTok)

	if n := deployer.count(); n != 0 {
		t.Fatalf("deployer ran %d time(s) for invalid/off-branch previousSha, want 0", n)
	}
	if cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: actionRepo, Kind: approvalKindDeploy}); err != nil || len(cards) != 0 {
		t.Fatalf("refused deploys opened cards = %v, %v; want none", cards, err)
	}

	// Valid on-default-branch previousSha succeeds.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", aaronTok,
		`{"adapter":"prod","beadId":"b-ok","deploySha":"`+deploySHA+`","previousSha":"`+goodSHA+`"}`)
	if code != http.StatusOK || deployer.count() != 1 {
		t.Fatalf("valid deploy with on-branch previousSha = %d %v (runs=%d), want 200 and 1 run", code, body, deployer.count())
	}
}

func TestRollbackValidatesCallerPreviousSHAAndRecordsItInAudit(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	const (
		goodSHA      = "900d01d"
		deploySHA    = "bad0e11"
		invalidSHA   = "not-a-sha;off-branch"
		offBranchSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	)
	deploy, verify, rollback, marker := deployScripts(t, goodSHA, true)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"soak": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
	}}
	var refuseAll atomic.Bool
	commitCheck := func(_ context.Context, _ hubstore.Repo, sha string) error {
		if !refuseAll.Load() && sha == goodSHA {
			return nil
		}
		return fmt.Errorf("%w: %s", hubcloseout.ErrCommitNotOnDefaultBranch, sha)
	}
	backend := &fakeDefectsBackend{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DeployCommitCheck: commitCheck, Deployer: executor, Defects: backend})
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)

	seed := func(id, prev string) hubstore.DeploySoak {
		t.Helper()
		sk := hubstore.DeploySoak{
			SoakID: id, HubRepoID: actionRepo, Adapter: "soak", DeploySHA: deploySHA, PreviousSHA: prev, Status: "soaking",
			StartedAt: time.Now(), SoakEndsAt: time.Now().Add(time.Hour), ErrorThreshold: 1,
		}
		if err := st.UpsertDeploySoak(ctx, sk); err != nil {
			t.Fatal(err)
		}
		return sk
	}
	seed("soak-fallback", "")

	type badCase struct {
		prev   string
		status int
		code   string
	}
	badCases := []badCase{
		{invalidSHA, http.StatusBadRequest, "bad-request"},
		{offBranchSHA, http.StatusConflict, "commit-not-on-default-branch"},
	}
	assertRefused := func(actorName, role, tok string) {
		t.Helper()
		for _, tc := range badCases {
			payload := `{"soakId":"soak-fallback","previousSha":"` + tc.prev + `","reason":"probe"}`
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", tok, payload)
			if code != tc.status || body["error"] != tc.code {
				t.Fatalf("%s rollback previousSha=%q = %d %v, want %d %s", actorName, tc.prev, code, body, tc.status, tc.code)
			}
			rows := auditRows(t, base, testToken, "action="+actionDeployRoll)
			found := false
			for _, r := range rows {
				d, _ := r["detail"].(map[string]any)
				if r["outcome"] == AuditDenied && r["actorRole"] == role && r["actorName"] == actorName && r["target"] == "soak-fallback" && d["previousSha"] == tc.prev {
					found = true
				}
			}
			if !found {
				t.Fatalf("no denied %s audit row for %s (%s) recording caller previousSha=%q: %v", actionDeployRoll, actorName, role, tc.prev, rows)
			}
		}
	}

	assertRefused("sup-1", RoleSupervisor, supTok)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"manual release"}`); code != http.StatusOK {
		t.Fatalf("take release owner = %d %v", code, body)
	}
	assertRefused("aaron", RoleAdmin, aaronTok)
	assertRefused("bob", RoleAdmin, bobTok)

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("rollback command ran for refused previousSha (marker stat err %v)", err)
	}
	if sk, err := st.GetDeploySoak(ctx, "soak-fallback"); err != nil || sk.Status != "soaking" {
		t.Fatalf("soak after refused rollbacks = %+v, %v; want soaking", sk, err)
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err == nil && (rt.DeployHold || rt.ReleaseHold) {
		t.Fatalf("release train after refused rollbacks = %+v, want no holds", rt)
	}
	if got := backend.regressed(); len(got) != 0 {
		t.Fatalf("regressions after refused rollbacks = %+v, want none", got)
	}

	// Valid on-branch caller previousSha succeeds and is recorded in the ok audit row.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", aaronTok,
		`{"soakId":"soak-fallback","previousSha":"`+goodSHA+`","reason":"verified fallback"}`)
	if code != http.StatusOK || body["soak"].(map[string]any)["status"] != "rolled_back" {
		t.Fatalf("valid caller fallback rollback = %d %v, want 200 rolled_back", code, body)
	}
	if got, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(got)) != goodSHA {
		t.Fatalf("rollback marker = %q, %v; want %s", got, err, goodSHA)
	}
	okAudit := false
	for _, r := range auditRows(t, base, testToken, "action="+actionDeployRoll) {
		d, _ := r["detail"].(map[string]any)
		if r["outcome"] == AuditOK && r["actorName"] == "aaron" && r["target"] == "soak-fallback" && d["previousSha"] == goodSHA {
			okAudit = true
		}
	}
	if !okAudit {
		t.Fatalf("no ok %s audit row recording caller fallback previousSha=%s", actionDeployRoll, goodSHA)
	}

	// A bad caller previousSha is still refused even when the soak has a recorded
	// SHA; nothing runs and the denied audit row records callerPreviousSha.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	seed("soak-server-derived", goodSHA)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", aaronTok,
		`{"soakId":"soak-server-derived","previousSha":"`+offBranchSHA+`","reason":"probe"}`)
	if code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" {
		t.Fatalf("bad caller previousSha against recorded soak = %d %v, want 409 commit-not-on-default-branch", code, body)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("rollback command ran for bad caller previousSha on recorded soak (marker stat err %v)", err)
	}
	deniedCallerAudit := false
	for _, r := range auditRows(t, base, testToken, "action="+actionDeployRoll) {
		d, _ := r["detail"].(map[string]any)
		if r["outcome"] == AuditDenied && r["target"] == "soak-server-derived" && d["previousSha"] == goodSHA && d["callerPreviousSha"] == offBranchSHA {
			deniedCallerAudit = true
		}
	}
	if !deniedCallerAudit {
		t.Fatalf("no denied %s audit row for soak-server-derived recording callerPreviousSha=%s", actionDeployRoll, offBranchSHA)
	}

	// Server-derived target (recorded on the soak, empty caller previousSha) is
	// trusted without re-checking the commit even if DeployCommitCheck refuses all SHAs.
	refuseAll.Store(true)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", aaronTok, `{"soakId":"soak-server-derived"}`)
	if code != http.StatusOK || body["soak"].(map[string]any)["status"] != "rolled_back" {
		t.Fatalf("manual rollback with server-derived target = %d %v, want 200 rolled_back", code, body)
	}
	if got, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(got)) != goodSHA {
		t.Fatalf("server-derived rollback marker = %q, %v; want %s", got, err, goodSHA)
	}
}
