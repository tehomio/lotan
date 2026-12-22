package hubserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
)

func TestSecurityIngestWebhookAuthZeroEchoAndSSE(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}

	const webhookSecret = "whsec-gitleaks-0123456789abcdef"
	const rawLeak = "ghp_1234567890abcdef1234567890abcdef1234"
	wh := &fakeSecurityWebhook{
		tokens:       map[string]string{"gitleaks": webhookSecret},
		allowedRepos: map[string][]string{"gitleaks": {actionRepo}},
		store:        st,
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityWebhooks: wh})

	// Open the public SSE stream before ingest to prove an `event: security`
	// frame arrives for actionRepo on ingest.
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sreq, err := http.NewRequestWithContext(sctx, http.MethodGet, base+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sreq.Header.Set("Authorization", "Bearer "+testToken)
	sresp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sresp.Body.Close() }()
	if sresp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events = %d, want 200", sresp.StatusCode)
	}
	events := sseReader{bufio.NewScanner(sresp.Body)}

	supAllowed := mint(t, st, "sup-ok", RoleSupervisor, actionRepo)
	supOther := mint(t, st, "sup-other", RoleSupervisor, "org/other")
	workerTok := mint(t, st, "wrk", RoleWorker, actionRepo)

	gitleaksPayload := fmt.Sprintf(`[{
		"RuleID": "github-pat",
		"Description": "GitHub Personal Access Token",
		"File": "config/secrets.env",
		"StartLine": 12,
		"Commit": "deadbeef1234",
		"Secret": %q,
		"Match": "TOKEN=%s"
	}]`, rawLeak, rawLeak)

	ingestURL := base + "/api/v1/security/ingest/gitleaks?hub_repo_id=" + url.QueryEscape(actionRepo)

	// Missing/wrong token -> 401.
	if code, _ := apiJSON(t, http.MethodPost, ingestURL, "wrong-secret", gitleaksPayload); code != http.StatusUnauthorized {
		t.Fatalf("wrong webhook secret = %d, want 401", code)
	}
	// Worker token -> 403.
	if code, _ := apiJSON(t, http.MethodPost, ingestURL, workerTok, gitleaksPayload); code != http.StatusForbidden {
		t.Fatalf("worker token on ingest = %d, want 403", code)
	}
	// Supervisor scoped to another repo -> 403.
	if code, _ := apiJSON(t, http.MethodPost, ingestURL, supOther, gitleaksPayload); code != http.StatusForbidden {
		t.Fatalf("other-repo supervisor on ingest = %d, want 403", code)
	}
	// Webhook pushing to disallowed repo -> 403.
	disallowedURL := base + "/api/v1/security/ingest/gitleaks?hub_repo_id=" + url.QueryEscape("org/other")
	if code, _ := apiJSON(t, http.MethodPost, disallowedURL, webhookSecret, gitleaksPayload); code != http.StatusForbidden {
		t.Fatalf("webhook disallowed repo = %d, want 403", code)
	}

	// Valid AuthWebhook ingest -> 200 OK.
	code, resp := apiJSON(t, http.MethodPost, ingestURL, webhookSecret, gitleaksPayload)
	if code != http.StatusOK {
		t.Fatalf("webhook ingest = %d %v, want 200", code, resp)
	}
	if resp["stored"] != float64(1) {
		t.Fatalf("stored = %v, want 1", resp["stored"])
	}
	if strings.Contains(jsonOf(t, resp), rawLeak) {
		t.Fatalf("ingest response echoed raw secret")
	}

	// Verify public SSE stream delivers `event: security` with hubRepoId == actionRepo.
	awaitEvent(t, events, "security", actionRepo)

	// Repo-scoped supervisor token posting to ingest -> 200 OK + SSE event.
	code, supResp := apiJSON(t, http.MethodPost, ingestURL, supAllowed, gitleaksPayload)
	if code != http.StatusOK {
		t.Fatalf("scoped supervisor ingest = %d %v, want 200", code, supResp)
	}
	if supResp["stored"] != float64(1) {
		t.Fatalf("supervisor ingest stored = %v, want 1", supResp["stored"])
	}
	if strings.Contains(jsonOf(t, supResp), rawLeak) {
		t.Fatalf("supervisor ingest response echoed raw secret")
	}
	awaitEvent(t, events, "security", actionRepo)

	// GET findings, finding detail, summary, and audit: zero raw secret bytes anywhere.
	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings?kind=secret_leak", supAllowed, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/findings (supervisor) = %d %v", code, listBody)
	}
	if strings.Contains(jsonOf(t, listBody), rawLeak) {
		t.Fatalf("findings list echoed raw secret")
	}
	findings, _ := listBody["findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("findings count = %d, want 1", len(findings))
	}
	findingID, _ := findings[0].(map[string]any)["findingId"].(string)

	code, detailBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings/"+url.PathEscape(findingID), supAllowed, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/findings/{id} = %d %v", code, detailBody)
	}
	if strings.Contains(jsonOf(t, detailBody), rawLeak) {
		t.Fatalf("finding detail echoed raw secret")
	}

	// Other-repo supervisor refused on read routes.
	if code, _ := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/summary", supOther, ""); code != http.StatusForbidden {
		t.Fatalf("other-repo supervisor on summary = %d, want 403", code)
	}

	// Summary reflects open secret leak.
	code, sumBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/summary", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/summary = %d %v", code, sumBody)
	}
	if sumBody["openSecretLeaks"] != float64(1) || sumBody["openTotal"] != float64(1) {
		t.Fatalf("summary = %v, want openSecretLeaks=1 openTotal=1", sumBody)
	}

	// Audit log recorded security.ingest without echoing raw secret.
	rows := auditRows(t, base, testToken, "action=security.ingest")
	if !hasAudit(rows, actionSecurityIngest, AuditOK, RoleWebhook, "gitleaks") {
		t.Fatalf("missing ok webhook security.ingest audit row: %v", rows)
	}
	if !hasAudit(rows, actionSecurityIngest, AuditOK, RoleSupervisor, "gitleaks") {
		t.Fatalf("missing ok supervisor security.ingest audit row: %v", rows)
	}
	auditRaw, _ := json.Marshal(rows)
	if strings.Contains(string(auditRaw), rawLeak) {
		t.Fatalf("audit log echoed raw secret")
	}
}

func TestSecurityIngestEnforcesBodyAndBatchLimits(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

	ingestURL := base + "/api/v1/security/ingest/generic?hub_repo_id=" + url.QueryEscape(actionRepo)

	// > 4 MiB body -> 413 Request Entity Too Large.
	big := bytes.Repeat([]byte("a"), security.MaxIngestBytes+1024)
	req, err := http.NewRequest(http.MethodPost, ingestURL, bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", resp.StatusCode)
	}

	// > 500 findings -> 400 too-many-findings.
	var batch security.Batch
	batch.Schema = security.SchemaFinding
	batch.Repo = actionRepo
	for i := range security.MaxFindingsPerBatch + 1 {
		batch.Findings = append(batch.Findings, security.Finding{
			Kind:       security.KindCVE,
			Severity:   security.SeverityHigh,
			Title:      fmt.Sprintf("CVE-%d", i),
			AdvisoryID: fmt.Sprintf("CVE-2026-%05d", i),
		})
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	code, body := apiJSON(t, http.MethodPost, ingestURL, testToken, string(payload))
	if code != http.StatusBadRequest || body["error"] != "too-many-findings" {
		t.Fatalf("501 findings = %d %v, want 400 too-many-findings", code, body)
	}
}

func TestSecurityRotateRBACCooldownAndAudit(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	rot := &fakeSecurityRotator{}
	aud := &fakeSecurityAuditor{store: st}
	_, base := startServer(t, Options{
		AuthToken:       testToken,
		Store:           st,
		SecurityRotator: rot,
		SecurityAuditor: aud,
	})

	supTok := mint(t, st, "sup", RoleSupervisor, actionRepo)

	// RoleSupervisor MUST be refused 403 on POST /security/rotate (human-only).
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", supTok, `{"rule":"db-pass"}`)
	if code != http.StatusForbidden {
		t.Fatalf("supervisor POST /security/rotate = %d %v, want 403", code, body)
	}
	if len(rot.calls()) != 0 {
		t.Fatalf("rotator called on supervisor 403: %d", len(rot.calls()))
	}

	// RoleAdmin succeeds and records rotation + audit.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, `{"rule":"db-pass"}`)
	if code != http.StatusOK {
		t.Fatalf("admin POST /security/rotate = %d %v, want 200", code, body)
	}
	if body["status"] != security.RotationSucceeded {
		t.Fatalf("rotation status = %v, want succeeded", body["status"])
	}

	// GET /security/rotations lists the recorded rotation.
	code, rotList := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/rotations?rule=db-pass", supTok, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/rotations = %d %v", code, rotList)
	}
	rots, _ := rotList["rotations"].([]any)
	if len(rots) != 1 {
		t.Fatalf("rotations count = %d, want 1", len(rots))
	}

	// Cooldown refusal returns 409 rotation-cooldown.
	rot.fn = func(req hubrotate.Request) (hubrotate.Result, error) {
		if !req.Force {
			return hubrotate.Result{Rule: req.Rule, Backend: hubrotate.BackendKVv2, Status: hubrotate.StatusCooldownBlocked}, hubrotate.ErrRotationCooldown
		}
		return hubrotate.Result{Rule: req.Rule, Backend: hubrotate.BackendKVv2, Status: hubrotate.StatusSucceeded, Rotated: true}, nil
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, `{"rule":"db-pass"}`)
	if code != http.StatusConflict || body["error"] != "rotation-cooldown" {
		t.Fatalf("cooldown rotate = %d %v, want 409 rotation-cooldown", code, body)
	}
	// Force lifts cooldown.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, `{"rule":"db-pass","force":true}`)
	if code != http.StatusOK {
		t.Fatalf("forced rotate = %d %v, want 200", code, body)
	}

	// Rotation failure scrubs secret bytes from error and response.
	const leakedInErr = "hvs.CAESIFakeVaultTokenSecretValue123456"
	rot.fn = func(req hubrotate.Request) (hubrotate.Result, error) {
		return hubrotate.Result{Rule: req.Rule, Backend: hubrotate.BackendAdapter, Status: hubrotate.StatusFailed},
			errors.New("adapter failed with token " + leakedInErr)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, `{"rule":"db-pass"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("failed rotate = %d %v, want 502", code, body)
	}
	if strings.Contains(jsonOf(t, body), leakedInErr) {
		t.Fatalf("failed rotate response echoed raw secret")
	}

	// POST /security/audit is allowed for repo-scoped supervisor.
	code, auditResp := apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/audit", supTok, `{}`)
	if code != http.StatusOK {
		t.Fatalf("supervisor POST /security/audit = %d %v, want 200", code, auditResp)
	}
	if auditResp["triggerKind"] != "manual" || auditResp["status"] != "scheduled" {
		t.Fatalf("audit response = %v", auditResp)
	}
	rows := auditRows(t, base, testToken, "action=security.audit")
	if !hasAudit(rows, actionSecurityAudit, AuditOK, RoleSupervisor, "audit-manual-1") {
		t.Fatalf("missing security.audit audit row: %v", rows)
	}
}
