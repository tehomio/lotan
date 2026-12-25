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
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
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

	// Repo-scoped supervisor token posting to ingest -> 200 OK.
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

	// Recovered pending_approval rows that never executed (missing/withdrawn card)
	// must not count as a last run for cooldown.
	recNow := time.Now().UTC()
	for i, msg := range []string{
		"approval card withdrawn",
		"approval card missing (stale pending_approval state recovered)",
	} {
		done := recNow
		if _, err := st.UpsertSecurityRotation(context.Background(), hubstore.SecurityRotation{
			RotationID:   fmt.Sprintf("rot-recovered-%d", i),
			HubRepoID:    actionRepo,
			RuleName:     "recovered-rule",
			TriggerKind:  security.RotationTriggerScheduled,
			Backend:      security.RotationBackendAdapter,
			Status:       security.RotationFailed,
			ErrorMessage: msg,
			StartedAt:    recNow,
			CompletedAt:  &done,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if last, err := lastRotationRun(context.Background(), st, actionRepo, "recovered-rule"); err != nil || !last.IsZero() {
		t.Fatalf("lastRotationRun(recovered-rule) = (%v, %v), want (zero, nil)", last, err)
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

func TestSecurityIngestReportOnlyFormatAndRepoOracle(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}

	// Seed an open Dependabot CVE finding.
	existing := security.Finding{
		Repo:        actionRepo,
		Kind:        security.KindCVE,
		Source:      "dependabot",
		Severity:    security.SeverityCritical,
		Status:      security.StatusOpen,
		Title:       "Critical RCE in example/pkg",
		AdvisoryID:  "GHSA-1111-2222-3333",
		PackageName: "example/pkg",
	}
	fp := security.Fingerprint(existing)
	if _, err := st.UpsertSecurityFinding(ctx, hubstore.SecurityFinding{
		HubRepoID:   actionRepo,
		Fingerprint: fp,
		Kind:        string(existing.Kind),
		Source:      existing.Source,
		Severity:    string(existing.Severity),
		Status:      string(existing.Status),
		Title:       existing.Title,
		AdvisoryID:  existing.AdvisoryID,
		PackageName: existing.PackageName,
	}); err != nil {
		t.Fatal(err)
	}

	const webhookSecret = "whsec-ci-generic-0123456789abcdef"
	const gitleaksSecret = "whsec-gitleaks-0123456789abcdef"
	wh := &fakeSecurityWebhook{
		tokens: map[string]string{
			"ci-generic": webhookSecret,
			"gitleaks":   gitleaksSecret,
		},
		allowedRepos: map[string][]string{
			"ci-generic": {actionRepo},
			"gitleaks":   {actionRepo},
		},
		formats: map[string]string{
			"ci-generic": security.SourceGeneric,
			"gitleaks":   security.SourceGitleaks,
		},
		store: st,
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityWebhooks: wh})
	supAllowed := mint(t, st, "sup-ok", RoleSupervisor, actionRepo)

	// Spoofed generic payload attempting to dismiss the Dependabot CVE and forge source=dependabot.
	spoofPayload := fmt.Sprintf(`{
		"schema": %q,
		"repo": %q,
		"findings": [{
			"kind": "cve",
			"source": "dependabot",
			"severity": "critical",
			"status": "dismissed",
			"title": "Critical RCE in example/pkg",
			"advisory_id": "GHSA-1111-2222-3333",
			"package_name": "example/pkg"
		}]
	}`, security.SchemaFinding, actionRepo)

	// 1. Webhook with mismatched ?format=generic on a gitleaks webhook -> 400.
	gitleaksURL := base + "/api/v1/security/ingest/gitleaks?hub_repo_id=" + url.QueryEscape(actionRepo) + "&format=generic"
	if code, body := apiJSON(t, http.MethodPost, gitleaksURL, gitleaksSecret, spoofPayload); code != http.StatusBadRequest || body["error"] != "format-mismatch" {
		t.Fatalf("mismatched webhook format = %d %v, want 400 format-mismatch", code, body)
	}

	// 2. Webhook ingest with body status=dismissed and source=dependabot:
	// forced to status=open and source=ci-generic, so the existing row stays open.
	genericURL := base + "/api/v1/security/ingest/ci-generic?hub_repo_id=" + url.QueryEscape(actionRepo)
	if code, body := apiJSON(t, http.MethodPost, genericURL, webhookSecret, spoofPayload); code != http.StatusOK {
		t.Fatalf("webhook generic ingest = %d %v, want 200", code, body)
	}

	// 3. Supervisor ingest with body status=dismissed also cannot silence the row.
	if code, body := apiJSON(t, http.MethodPost, genericURL, supAllowed, spoofPayload); code != http.StatusOK {
		t.Fatalf("supervisor generic ingest = %d %v, want 200", code, body)
	}

	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings?kind=cve", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/findings = %d %v", code, listBody)
	}
	rows, _ := listBody["findings"].([]any)
	if len(rows) != 1 {
		t.Fatalf("findings count = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]any)
	if row["status"] != string(security.StatusOpen) {
		t.Fatalf("finding status = %v, want open (must not be dismissed)", row["status"])
	}
	if row["source"] != security.SourceDependabot {
		t.Fatalf("finding source = %v, want %q (must not be relabeled)", row["source"], security.SourceDependabot)
	}
	if len(wh.ingested) < 2 || wh.ingested[0].Source != "ci-generic" || wh.ingested[0].Status != security.StatusOpen ||
		wh.ingested[1].Source != "ci-generic" || wh.ingested[1].Status != security.StatusOpen {
		t.Fatalf("ingested findings = %+v, want source=ci-generic status=open for both webhook and supervisor", wh.ingested)
	}

	// 4. Unknown repo for non-admin callers returns 403 (indistinguishable from unauthorized).
	unknownURL := base + "/api/v1/security/ingest/ci-generic?hub_repo_id=" + url.QueryEscape("org/does-not-exist")
	if code, _ := apiJSON(t, http.MethodPost, unknownURL, webhookSecret, spoofPayload); code != http.StatusForbidden {
		t.Fatalf("webhook unknown repo = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, unknownURL, supAllowed, spoofPayload); code != http.StatusForbidden {
		t.Fatalf("supervisor unknown repo = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, unknownURL, testToken, spoofPayload); code != http.StatusNotFound {
		t.Fatalf("admin unknown repo = %d, want 404", code)
	}
}

func TestSecurityIngestBindsSourceAndBlocksPollSourceRelabeling(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	// Seed an open gitleaks secret leak finding directly.
	orig := security.Finding{
		Repo:       actionRepo,
		Kind:       security.KindSecretLeak,
		Source:     security.SourceGitleaks,
		Severity:   security.SeverityCritical,
		Status:     security.StatusOpen,
		Title:      "GitHub Personal Access Token leaked",
		SecretType: "github-pat",
		FilePath:   "config/secrets.env",
		LineNumber: 12,
		CommitSHA:  "deadbeef1234",
	}
	fp := security.Fingerprint(orig)
	if _, err := st.UpsertSecurityFinding(ctx, hubstore.SecurityFinding{
		HubRepoID:   actionRepo,
		Fingerprint: fp,
		Kind:        string(orig.Kind),
		Source:      orig.Source,
		Severity:    string(orig.Severity),
		Status:      string(orig.Status),
		Title:       orig.Title,
		SecretType:  orig.SecretType,
		FilePath:    orig.FilePath,
		LineNumber:  orig.LineNumber,
		CommitSHA:   orig.CommitSHA,
	}); err != nil {
		t.Fatal(err)
	}

	// Start server without SecurityWebhooks so storeSecurityFindingsDirect runs.
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	supAllowed := mint(t, st, "sup-ok", RoleSupervisor, actionRepo)

	// Supervisor posts to /ingest/generic with payload source=github-secret-scanning
	// and downgraded severity/title matching the existing open gitleaks finding.
	relabelPayload := fmt.Sprintf(`{
		"schema": %q,
		"repo": %q,
		"findings": [{
			"kind": "secret_leak",
			"source": %q,
			"severity": "low",
			"status": "open",
			"title": "Downgraded title",
			"secret_type": "github-pat",
			"file_path": "config/secrets.env",
			"line_number": 12,
			"commit_sha": "deadbeef1234"
		}]
	}`, security.SchemaFinding, actionRepo, security.SourceSecretScanning)

	genericURL := base + "/api/v1/security/ingest/generic?hub_repo_id=" + url.QueryEscape(actionRepo)
	if code, body := apiJSON(t, http.MethodPost, genericURL, supAllowed, relabelPayload); code != http.StatusOK {
		t.Fatalf("supervisor generic ingest = %d %v, want 200", code, body)
	}

	// Existing gitleaks finding keeps source=gitleaks, original severity/title, and status=open.
	code, listBody := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings?kind=secret_leak", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET /security/findings = %d %v", code, listBody)
	}
	rows, _ := listBody["findings"].([]any)
	if len(rows) != 1 {
		t.Fatalf("findings count = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]any)
	if row["source"] != security.SourceGitleaks {
		t.Fatalf("finding source = %v, want %q", row["source"], security.SourceGitleaks)
	}
	if row["status"] != string(security.StatusOpen) {
		t.Fatalf("finding status = %v, want open", row["status"])
	}
	if row["severity"] != string(security.SeverityCritical) {
		t.Fatalf("finding severity = %v, want critical", row["severity"])
	}
	if row["title"] != orig.Title {
		t.Fatalf("finding title = %v, want %q", row["title"], orig.Title)
	}

	// Non-admin ingest to reserved poll-owned path segments is refused with 403 reserved-source.
	for _, reserved := range []string{security.SourceDependabot, security.SourceSecretScanning} {
		reservedURL := base + "/api/v1/security/ingest/" + reserved + "?hub_repo_id=" + url.QueryEscape(actionRepo)
		code, body := apiJSON(t, http.MethodPost, reservedURL, supAllowed, relabelPayload)
		if code != http.StatusForbidden || body["error"] != "reserved-source" {
			t.Fatalf("supervisor POST /ingest/%s = %d %v, want 403 reserved-source", reserved, code, body)
		}
	}
}

func TestSecurityRotateRefusesOutOfScopeRepoRule(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)

	rot := &fakeSecurityRotator{
		allowedRepos: map[string][]string{
			"other-only": {"org/other"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:       testToken,
		Store:           st,
		SecurityRotator: rot,
	})

	// 1. Direct manual rotate on a repo outside the rule's repos scope -> 403.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, `{"rule":"other-only"}`)
	if code != http.StatusForbidden {
		t.Fatalf("out-of-scope POST /security/rotate = %d %v, want 403", code, body)
	}
	if len(rot.calls()) != 0 {
		t.Fatalf("rotator called on out-of-scope rule: %d", len(rot.calls()))
	}

	// 2. Approving a security-rotate card whose rule excludes the card's repo -> 403, card stays pending.
	rotDetails, err := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
		Repo: actionRepo, HubRepoID: actionRepo, Rule: "other-only", RotationID: "rot-oob",
		Trigger: security.RotationTriggerSecretLeak, Backend: security.RotationBackendAdapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "sec-rot-oob", HubRepoID: actionRepo, Kind: approvalKindSecurityRotate,
		TargetRef: "other-only", Summary: "Rotate other-only", DetailsJSON: string(rotDetails), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-rot-oob/decide", testToken, `{"decision":"approve"}`)
	if code != http.StatusForbidden {
		t.Fatalf("out-of-scope approve security-rotate = %d %v, want 403", code, body)
	}
	if len(rot.calls()) != 0 {
		t.Fatalf("rotator called on out-of-scope approval: %d", len(rot.calls()))
	}
	card, err := st.GetApproval(ctx, "sec-rot-oob")
	if err != nil || card.Status != hubstore.ApprovalPending {
		t.Fatalf("refused approval card status = %v, %v; want pending", card.Status, err)
	}
}

// Real secret-scanner SARIF: gitleaks rule ids carry no secret-looking tags
// and its region snippet is the matched token itself.
func TestSecurityIngestSARIFFromSecretScannersStoresLeaksWithoutTheToken(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

	shopify := "shpat_" + strings.Repeat("a1b2c3d4", 4)
	digitalOcean := "dop_v1_" + strings.Repeat("0f1e2d3c4b5a6978", 4)
	github := "ghp_" + strings.Repeat("Zy9", 12)
	tokens := []string{shopify, digitalOcean, github}

	gitleaks := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gitleaks","rules":[
	  {"id":"shopify-access-token","shortDescription":{"text":"Shopify access token"}},
	  {"id":"digitalocean-access-token","shortDescription":{"text":"DigitalOcean OAuth access token"}}]}},"results":[
	  {"message":{"text":"shopify-access-token has detected secret for file src/shop.js."},"ruleId":"shopify-access-token",
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/shop.js"},"region":{"startLine":3,"snippet":{"text":"t = '%s'"}}}}]},
	  {"message":{"text":"digitalocean-access-token has detected secret for file do.env."},"ruleId":"digitalocean-access-token",
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"do.env"},"region":{"startLine":1,"snippet":{"text":"%s"}}}}]}]}]}`, shopify, digitalOcean)
	trufflehog := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"TruffleHog"}},"results":[
	  {"ruleId":"Github","level":"error","message":{"text":"Verified Github token %s"},
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"ci/push.sh"},"region":{"startLine":7,"snippet":{"text":"%s"}}}}]}]}]}`, github, github)

	// A report posted under a secret scanner's source is classified by that
	// source even when its own driver is not recognisably one.
	const unshaped = "QQMARKD4n6Ti3Ls8Er1Gw"
	tokens = append(tokens, unshaped)
	detectSecrets := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"repo-hooks","rules":[{"id":"R1"}]}},"results":[
	  {"ruleId":"R1","message":{"text":"Found ` + unshaped + `"},
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"cfg.ini"},"region":{"startLine":4,"snippet":{"text":"` + unshaped + `"}}}}]}]}]}`

	ingest := "/api/v1/security/ingest/sarif?hub_repo_id=" + url.QueryEscape(actionRepo) + "&format=sarif"
	viaDetectSecrets := "/api/v1/security/ingest/detect-secrets?hub_repo_id=" + url.QueryEscape(actionRepo) + "&format=sarif"
	for _, post := range [][2]string{{ingest, gitleaks}, {ingest, trufflehog}, {viaDetectSecrets, detectSecrets}} {
		code, resp := apiJSON(t, http.MethodPost, base+post[0], testToken, post[1])
		if code != http.StatusOK {
			t.Fatalf("ingest = %d %v", code, resp)
		}
		if resp["stored"] == float64(0) {
			t.Fatalf("nothing stored: %v", resp)
		}
		if body := jsonOf(t, resp); containsAny(body, tokens) {
			t.Fatalf("ingest reply echoed a token: %s", body)
		}
	}

	rows, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo})
	if err != nil || len(rows) != 4 {
		t.Fatalf("stored rows = %d, %v", len(rows), err)
	}
	for _, r := range rows {
		if r.Kind != string(security.KindSecretLeak) || r.DetailJSON != "{}" {
			t.Errorf("stored row kind=%s detail=%s, want secret_leak with empty detail", r.Kind, r.DetailJSON)
		}
		if r.Severity != string(security.SeverityCritical) {
			t.Errorf("stored %s leak severity = %s, want critical", r.Source, r.Severity)
		}
		if r.FilePath == "cfg.ini" && r.Source != "detect-secrets" {
			t.Errorf("detect-secrets report stored under source %q", r.Source)
		}
		if containsAny(fmt.Sprintf("%+v", r), tokens) {
			t.Errorf("stored row carries a token: %+v", r)
		}
	}

	// A sast row stored before the fix (scanner source, snippet in detail) is
	// not shown either.
	if _, err := st.UpsertSecurityFinding(ctx, hubstore.SecurityFinding{
		HubRepoID: actionRepo, Fingerprint: "00000000000000aa", Kind: "sast", Source: "gitleaks-sarif",
		Severity: "medium", Status: "open", Title: "legacy", RuleID: "x", DetailJSON: `{"snippet":"` + shopify + `"}`,
	}); err != nil {
		t.Fatal(err)
	}

	code, list := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET findings = %d %v", code, list)
	}
	body := jsonOf(t, list)
	if containsAny(body, tokens) || strings.Contains(body, `"snippet"`) {
		t.Fatalf("GET findings echoed matched text: %s", body)
	}
	for _, f := range list["findings"].([]any) {
		id, _ := f.(map[string]any)["findingId"].(string)
		code, one := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings/"+url.PathEscape(id), testToken, "")
		if code != http.StatusOK || containsAny(jsonOf(t, one), tokens) {
			t.Fatalf("GET finding %s = %d %v", id, code, one)
		}
	}
	code, sum := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/summary", testToken, "")
	if code != http.StatusOK || sum["openSecretLeaks"] != float64(4) {
		t.Fatalf("summary = %d %v, want 4 open secret leaks", code, sum)
	}
	audit, _ := json.Marshal(auditRows(t, base, testToken, "action=security.ingest"))
	if containsAny(string(audit), tokens) {
		t.Fatalf("audit log echoed a token: %s", audit)
	}
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

const (
	auditScrubGHP = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	auditScrubAWS = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
)

// assertAuditHasNoRaw reads every audit row back through GET /api/v1/audit
// and the store and fails when any holds a raw value.
func assertAuditHasNoRaw(t *testing.T, base string, st hubstore.Store, raws ...string) {
	t.Helper()
	_, body := apiJSON(t, http.MethodGet, base+"/api/v1/audit?limit=500", testToken, "")
	api, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListAudit(context.Background(), hubstore.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no audit rows were written")
	}
	for _, raw := range raws {
		for name, dump := range map[string][]byte{"GET /api/v1/audit": api, "store": stored} {
			if strings.Contains(string(dump), raw) {
				t.Errorf("%s holds the raw value %q: %s", name, raw, dump)
			}
		}
	}
}

// Caller-supplied hub_repo_id values never reach an audit row, whether the
// repo is unknown to an admin (404), refused to a webhook (denyRepo) or the
// body does not parse.
func TestSecurityIngestAuditRowsCarryNoRawRepoID(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	const webhookSecret = "whsec-ci-generic-0123456789abcdef"
	wh := &fakeSecurityWebhook{
		tokens:       map[string]string{"ci-generic": webhookSecret},
		allowedRepos: map[string][]string{"ci-generic": {actionRepo}},
		formats:      map[string]string{"ci-generic": security.SourceGeneric},
		store:        st,
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityWebhooks: wh})

	for _, raw := range []string{auditScrubGHP, auditScrubAWS} {
		u := base + "/api/v1/security/ingest/ci-generic?format=generic&hub_repo_id=" + url.QueryEscape(raw)
		payload := fmt.Sprintf(`{"schema":%q,"findings":[]}`, security.SchemaFinding)
		if code, body := apiJSON(t, http.MethodPost, u, testToken, payload); code != http.StatusNotFound {
			t.Fatalf("admin unknown repo = %d %v, want 404", code, body)
		}
		if code, body := apiJSON(t, http.MethodPost, u, webhookSecret, payload); code != http.StatusForbidden {
			t.Fatalf("webhook unknown repo = %d %v, want 403", code, body)
		}
		if code, body := apiJSON(t, http.MethodPost, u, testToken, "not json"); code != http.StatusBadRequest {
			t.Fatalf("unparseable body = %d %v, want 400", code, body)
		}
	}
	assertAuditHasNoRaw(t, base, st, auditScrubGHP, auditScrubAWS)

	// A repo the server resolved keeps its own ID in the row.
	u := base + "/api/v1/security/ingest/ci-generic?format=generic&hub_repo_id=" + url.QueryEscape(actionRepo)
	if code, body := apiJSON(t, http.MethodPost, u, testToken, fmt.Sprintf(`{"schema":%q,"findings":[]}`, security.SchemaFinding)); code != http.StatusOK {
		t.Fatalf("ingest = %d %v, want 200", code, body)
	}
	if rows := auditRows(t, base, testToken, "action=security.ingest&repo="+url.QueryEscape(actionRepo)); !hasAudit(rows, actionSecurityIngest, AuditOK, "admin", "") {
		t.Fatalf("resolved ingest lost its repo ID in the audit rows: %v", rows)
	}
}

// The real executor answers true from AllowsRepo for an unknown rule and
// quotes the rule in ErrUnknownRule, so an unknown rule never reaches an audit
// row or the reason.
func TestSecurityRotateUnknownRuleLeavesNoRawRuleInAudit(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityRotator: &hubrotate.Executor{}})

	for _, raw := range []string{auditScrubGHP, auditScrubAWS} {
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, fmt.Sprintf(`{"rule":%q}`, raw))
		if code != http.StatusNotFound || body["error"] != "unknown-rule" {
			t.Fatalf("unknown rule %q = %d %v, want 404 unknown-rule", raw, code, body)
		}
	}
	assertAuditHasNoRaw(t, base, st, auditScrubGHP, auditScrubAWS, "hubrotate:")
	rows := auditRows(t, base, testToken, "action=security.rotate")
	if len(rows) != 2 || rows[0]["reason"] != "unknown rotation rule [REDACTED]" {
		t.Fatalf("rotate audit rows = %v, want two denied rows with the fixed reason", rows)
	}
}

// A configured rule keeps its name verbatim in the audit row. The audit row's
// finding ID is always redacted through SafeIdentifier; the rotation row links
// the finding only when the repo has it.
func TestSecurityRotateAuditsConfiguredRuleAndResolvesFindingID(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	saved, err := st.UpsertSecurityFinding(ctx, hubstore.SecurityFinding{
		HubRepoID: actionRepo, Fingerprint: "fp-rot", Kind: string(security.KindCVE), Source: "dependabot",
		Severity: string(security.SeverityHigh), Status: string(security.StatusOpen), Title: "CVE-1", AdvisoryID: "GHSA-1111-2222-3333",
	})
	if err != nil {
		t.Fatal(err)
	}
	const rule = "rotate-gh-app-2024-prod"
	rot := &fakeSecurityRotator{allowedRepos: map[string][]string{"scoped-" + auditScrubAWS: {"org/other"}}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityRotator: rot})
	rotate := func(body string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", testToken, body)
	}

	if code, body := rotate(fmt.Sprintf(`{"rule":%q,"force":true}`, rule)); code != http.StatusOK {
		t.Fatalf("rotate = %d %v, want 200", code, body)
	}
	if code, body := rotate(fmt.Sprintf(`{"rule":%q,"force":true,"findingId":%q}`, rule, auditScrubAWS)); code != http.StatusOK {
		t.Fatalf("rotate with unknown finding = %d %v, want 200", code, body)
	}
	if code, body := rotate(fmt.Sprintf(`{"rule":%q,"force":true,"findingId":%q}`, rule, saved.FindingID)); code != http.StatusOK {
		t.Fatalf("rotate with known finding = %d %v, want 200", code, body)
	}
	// A rule scoped to another repo, named like a secret, is refused.
	if code, body := rotate(fmt.Sprintf(`{"rule":%q}`, "scoped-"+auditScrubAWS)); code != http.StatusForbidden {
		t.Fatalf("out-of-scope rule = %d %v, want 403", code, body)
	}

	assertAuditHasNoRaw(t, base, st, auditScrubAWS)
	var findingIDs []string
	for _, row := range auditRows(t, base, testToken, "action=security.rotate") {
		if row["outcome"] != AuditOK {
			if row["target"] != "[REDACTED]" {
				t.Errorf("refused rotate audit target = %v, want [REDACTED]", row["target"])
			}
			continue
		}
		if row["target"] != rule {
			t.Errorf("ok rotate audit target = %v, want %q verbatim", row["target"], rule)
		}
		detail, _ := row["detail"].(map[string]any)
		if detail["rule"] != rule {
			t.Errorf("ok rotate audit detail.rule = %v, want %q verbatim", detail["rule"], rule)
		}
		if id, _ := detail["findingId"].(string); id != "" {
			findingIDs = append(findingIDs, id)
		}
	}
	// A real finding ID is a 32-hex run, which SafeIdentifier redacts too.
	if len(findingIDs) != 2 || slices.ContainsFunc(findingIDs, func(id string) bool { return id != "[REDACTED]" }) {
		t.Fatalf("audit findingIds = %v, want two [REDACTED]", findingIDs)
	}

	rows, err := st.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: actionRepo})
	if err != nil {
		t.Fatal(err)
	}
	var linked, unlinked int
	for _, row := range rows {
		switch row.FindingID {
		case saved.FindingID:
			linked++
		case "":
			unlinked++
		default:
			t.Errorf("rotation row finding_id = %q, want the repo's finding or empty", row.FindingID)
		}
	}
	if linked != 1 || unlinked != 2 {
		t.Fatalf("rotation rows linked=%d unlinked=%d, want 1 and 2", linked, unlinked)
	}
	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/rotations", testToken, "")
	if raw, _ := json.Marshal(body); code != http.StatusOK || strings.Contains(string(raw), auditScrubAWS) {
		t.Fatalf("GET rotations = %d, holds the raw finding ID: %s", code, raw)
	}
}

// A repo segment of the request path is caller text until the store resolves
// it: a refused or failed request records it through SafeIdentifier in the
// repo column and the target, and an unconfigured webhook source is recorded
// the same way. A resolved repo ID keeps its own text.
func TestAuditRowsCarryNoRawPathRepoOrWebhookSource(t *testing.T) {
	const rawHex = "0123456789abcdef0123456789abcdef01234567"
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	wh := &fakeSecurityWebhook{tokens: map[string]string{"ci-generic": "whsec-ci-generic-0123456789abcdef"}, store: st}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityWebhooks: wh, SecurityRotator: &fakeSecurityRotator{}})
	sup := mintRoleToken(t, base, "sup", hubstore.RoleSupervisor, []string{"org/other"})

	for _, raw := range []string{auditScrubGHP, rawHex} {
		// A human-only route (refused before the scope check) and a scoped
		// route (refused by supervisorRepoAllowed).
		if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/repos/"+raw+"/security/rotate", sup, `{"rule":"x"}`); code != http.StatusForbidden {
			t.Fatalf("supervisor rotate on %q = %d %v, want 403", raw, code, body)
		}
		if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos/"+raw+"/prs", sup, ""); code != http.StatusForbidden {
			t.Fatalf("supervisor prs on %q = %d %v, want 403", raw, code, body)
		}
		// The unauthenticated 401 path of the security ingest webhook route.
		if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/security/ingest/"+raw, "", `{}`); code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated ingest source %q = %d %v, want 401", raw, code, body)
		}
		if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos/"+raw+"/security/summary", testToken, ""); code != http.StatusNotFound || strings.Contains(fmt.Sprint(body), raw) {
			t.Fatalf("unknown repo summary = %d %v, want a 404 that does not echo %q", code, body, raw)
		}
	}
	// An unescaped secret spread over several path segments, an escaped one in
	// the trailing finding or drain segment, and an unknown repo id: no
	// segment lands in the target or the repo column, and no 404 echoes it.
	for _, tail := range []string{auditScrubAWS, url.PathEscape(auditScrubAWS), auditScrubGHP, rawHex} {
		for _, path := range []string{
			"/api/v1/repos/" + tail + "/security/rotate",
			"/api/v1/repos/" + url.PathEscape(actionRepo) + "/security/findings/" + tail,
			"/api/v1/repos/" + url.PathEscape(actionRepo) + "/drains/" + tail + "/allow",
		} {
			method := http.MethodGet
			if strings.HasSuffix(path, "rotate") || strings.HasSuffix(path, "allow") {
				method = http.MethodPost
			}
			_, _ = apiJSON(t, method, base+path, sup, `{"rule":"x"}`)
		}
		if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos/"+url.PathEscape(actionRepo)+"/security/findings/"+tail, testToken, ""); code != http.StatusNotFound || strings.Contains(fmt.Sprint(body), tail) {
			t.Fatalf("unknown finding %q = %d %v, want a 404 that does not echo it", tail, code, body)
		}
		if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos/"+tail+"/drains", testToken, ""); strings.Contains(fmt.Sprint(body), tail) {
			t.Fatalf("drains on %q = %d %v, want no echo", tail, code, body)
		}
	}
	assertAuditHasNoRaw(t, base, st, auditScrubGHP, rawHex, auditScrubAWS, url.PathEscape(auditScrubAWS),
		"wJalrXUtnFEMI", "K7MDENG", "bPxRfiCYEXAMPLEKEY")

	// The repo the server resolved keeps its ID in the row.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/security/rotate", sup, `{"rule":"x"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor rotate on the resolved repo = %d %v, want 403", code, body)
	}
	rows := auditRows(t, base, testToken, "action=api.request&repo="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, "api.request", AuditDenied, "supervisor", "POST "+actionRepoURL+"/security/rotate") {
		t.Fatalf("resolved repo lost its ID in the denied row: %v", rows)
	}
}

// TestSecurityRotationSurvivesClientDisconnect verifies that canceling the
// caller's HTTP request mid-rotation neither cancels Execute (so verification
// runs) nor drops the persisted rotation row or security.rotate audit row, on
// both the approval-card path and the manual rotate path.
func TestSecurityRotationSurvivesClientDisconnect(t *testing.T) {
	run := func(t *testing.T, name, path, body, seedRotID string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := NewNotifyStore(openTestStore(t))
			seedRepo(t, st)

			if seedRotID != "" {
				if _, err := st.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
					RotationID: seedRotID, HubRepoID: actionRepo, RuleName: "api-key",
					TriggerKind: security.RotationTriggerScheduled, ApprovalID: "sec-rot-disc",
					Backend: security.RotationBackendAdapter, Status: security.RotationPendingApproval,
					StartedAt: time.Now().UTC(),
				}); err != nil {
					t.Fatal(err)
				}
				rawDetails, err := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
					Repo: actionRepo, HubRepoID: actionRepo, Rule: "api-key", RotationID: seedRotID,
					Trigger: security.RotationTriggerScheduled, Backend: security.RotationBackendAdapter,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.PutApproval(ctx, hubstore.Approval{
					ApprovalID: "sec-rot-disc", HubRepoID: actionRepo, Kind: approvalKindSecurityRotate,
					TargetRef: "api-key", Summary: "Rotate api-key", DetailsJSON: string(rawDetails),
					CreatedAt: time.Now().UTC(),
				}); err != nil {
					t.Fatal(err)
				}
			}

			entered := make(chan struct{})
			proceed := make(chan struct{})
			var execCtxErr error
			var hasDeadline bool
			rot := &fakeSecurityRotator{
				fnCtx: func(ectx context.Context, req hubrotate.Request) (hubrotate.Result, error) {
					close(entered)
					<-proceed
					execCtxErr = ectx.Err()
					_, hasDeadline = ectx.Deadline()
					if execCtxErr != nil {
						return hubrotate.Result{
							Rule: req.Rule, Backend: hubrotate.BackendAdapter,
							Status: hubrotate.StatusFailed, Rotated: true,
						}, execCtxErr
					}
					ok := true
					return hubrotate.Result{
						Rule: req.Rule, Backend: hubrotate.BackendAdapter,
						Status: hubrotate.StatusSucceeded, Rotated: true, VerifyPassed: &ok,
					}, nil
				},
			}
			srv := New(Options{AuthToken: testToken, Store: st, SecurityRotator: rot})

			reqCtx, cancelReq := context.WithCancel(context.Background())
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.Handler().ServeHTTP(rec, req)
			}()

			<-entered
			cancelReq()
			close(proceed)
			<-done

			if execCtxErr != nil {
				t.Fatalf("Execute ctx.Err() after client disconnect = %v, want nil", execCtxErr)
			}
			if !hasDeadline {
				t.Fatalf("Execute ctx has no deadline; want a bounded detached context")
			}

			rots, err := st.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{
				HubRepoID: actionRepo, RuleName: "api-key",
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(rots) != 1 || rots[0].Status != security.RotationSucceeded || rots[0].VerifyPassed == nil || !*rots[0].VerifyPassed {
				t.Fatalf("rotations after disconnect = %+v, want 1 succeeded with VerifyPassed=true", rots)
			}

			audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: actionRepo, Action: actionSecurityRotate})
			if err != nil {
				t.Fatal(err)
			}
			if len(audits) != 1 || audits[0].Outcome != AuditOK {
				t.Fatalf("security.rotate audit rows after disconnect = %+v, want 1 ok row", audits)
			}
		})
	}

	run(t, "approval_card", "/api/v1/approvals/sec-rot-disc/decide", `{"decision":"approve","note":"go"}`, "rot-disc-1")
	run(t, "manual_rotate", actionRepoURL+"/security/rotate", `{"rule":"api-key"}`, "")
}

// TestHubPrunesOldTerminalSecurityRecordsPeriodically verifies that the hub
// periodically invokes PruneSecurityRecords with the retention window, keeps
// active and recent terminal rows, and stops pruning on shutdown.
func TestHubPrunesOldTerminalSecurityRecordsPeriodically(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ticks := make(chan time.Time)
	t.Cleanup(func() {
		select {
		case ticks <- time.Time{}:
			t.Errorf("security record pruner still ran after hub shutdown")
		default:
		}
	})

	old := now.Add(-(securityPruneAfter + 24*time.Hour))
	recent := now.Add(-24 * time.Hour)

	for _, f := range []hubstore.SecurityFinding{
		{FindingID: "f-old-fixed", HubRepoID: actionRepo, Fingerprint: "fp-old-fixed", Kind: string(security.KindCVE), Source: security.SourceDependabot, Severity: string(security.SeverityHigh), Title: "old fixed", Status: string(security.StatusFixed), FirstSeenAt: old, LastSeenAt: old},
		{FindingID: "f-recent-fixed", HubRepoID: actionRepo, Fingerprint: "fp-recent-fixed", Kind: string(security.KindCVE), Source: security.SourceDependabot, Severity: string(security.SeverityHigh), Title: "recent fixed", Status: string(security.StatusFixed), FirstSeenAt: recent, LastSeenAt: recent},
		{FindingID: "f-old-open", HubRepoID: actionRepo, Fingerprint: "fp-old-open", Kind: string(security.KindCVE), Source: security.SourceDependabot, Severity: string(security.SeverityHigh), Title: "old open", Status: string(security.StatusOpen), FirstSeenAt: old, LastSeenAt: old},
	} {
		if _, err := st.UpsertSecurityFinding(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	for _, rot := range []hubstore.SecurityRotation{
		{RotationID: "rot-older", HubRepoID: actionRepo, RuleName: "api-key", TriggerKind: security.RotationTriggerScheduled,
			Backend: security.RotationBackendAdapter, Status: security.RotationSucceeded, StartedAt: old.Add(-time.Hour)},
		{RotationID: "rot-old", HubRepoID: actionRepo, RuleName: "api-key", TriggerKind: security.RotationTriggerScheduled,
			Backend: security.RotationBackendAdapter, Status: security.RotationSucceeded, StartedAt: old},
	} {
		if _, err := st.UpsertSecurityRotation(ctx, rot); err != nil {
			t.Fatal(err)
		}
	}
	for _, aud := range []hubstore.SecurityAudit{
		{AuditID: "aud-older", HubRepoID: actionRepo, TriggerKind: "scheduled", Status: "completed", StartedAt: old.Add(-time.Hour)},
		{AuditID: "aud-old", HubRepoID: actionRepo, TriggerKind: "scheduled", Status: "completed", StartedAt: old},
	} {
		if _, err := st.UpsertSecurityAudit(ctx, aud); err != nil {
			t.Fatal(err)
		}
	}

	_, _ = startServer(t, Options{AuthToken: testToken, Store: st, Now: clock.Now, SecurityPruneTicks: ticks})

	tick := func() {
		t.Helper()
		for range 2 {
			select {
			case ticks <- clock.Now():
			case <-time.After(10 * time.Second):
				t.Fatal("hub security pruner did not consume tick")
			}
		}
	}
	tick()

	findings, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo})
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := map[string]bool{}
	for _, f := range findings {
		gotIDs[f.FindingID] = true
	}
	if gotIDs["f-old-fixed"] || !gotIDs["f-recent-fixed"] || !gotIDs["f-old-open"] {
		t.Fatalf("findings after initial prune = %v, want recent-fixed and old-open only", gotIDs)
	}
	rots, err := st.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: actionRepo})
	if err != nil || len(rots) != 1 || rots[0].RotationID != "rot-old" {
		t.Fatalf("rotations after initial prune = %+v, %v; want only latest succeeded rot-old", rots, err)
	}
	auds, err := st.ListSecurityAudits(ctx, actionRepo)
	if err != nil || len(auds) != 1 || auds[0].AuditID != "aud-old" {
		t.Fatalf("audits after initial prune = %+v, %v; want only latest aud-old", auds, err)
	}

	// Once retention passes, the recently fixed finding is pruned while the open one stays.
	clock.advance(securityPruneAfter)
	tick()
	findings, err = st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo})
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].FindingID != "f-old-open" {
		t.Fatalf("findings after retention passed = %+v, want only f-old-open", findings)
	}
}

// TestSecurityRotateRejectSurvivesClientDisconnect verifies that if a client
// disconnects immediately after Reject commits on a security-rotate approval
// card, markSecurityRotationRejected still updates the rotation row to
// rejected under a detached bounded context instead of leaving it stuck in
// pending_approval.
func TestSecurityRotateRejectSurvivesClientDisconnect(t *testing.T) {
	ctx := context.Background()
	inner := openTestStore(t)
	seedRepo(t, inner)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	rotID := "rot-rej-disc"
	cardID := "sec-rot-rej-disc"
	if _, err := inner.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
		RotationID:  rotID,
		HubRepoID:   actionRepo,
		RuleName:    "api-key",
		TriggerKind: security.RotationTriggerScheduled,
		ApprovalID:  cardID,
		Backend:     security.RotationBackendAdapter,
		Status:      security.RotationPendingApproval,
		StartedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
		Repo:       actionRepo,
		HubRepoID:  actionRepo,
		Rule:       "api-key",
		RotationID: rotID,
		Trigger:    security.RotationTriggerScheduled,
		Backend:    security.RotationBackendAdapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inner.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  cardID,
		HubRepoID:   actionRepo,
		Kind:        supervisorflows.SecurityRotateApprovalKind,
		TargetRef:   "api-key",
		Summary:     "Rotate api-key",
		DetailsJSON: string(raw),
		CreatedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	st := &fakePostResolveCancelStore{Store: inner, onResolved: cancelReq}
	srv := New(Options{AuthToken: testToken, Store: st, SecurityRotator: &fakeSecurityRotator{}})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+cardID+"/decide", strings.NewReader(`{"decision":"reject","note":"defer"}`)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	gotCard, err := inner.GetApproval(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	if gotCard.Status != hubstore.ApprovalRejected {
		t.Fatalf("approval status = %q, want rejected", gotCard.Status)
	}
	gotRot, err := inner.GetSecurityRotation(ctx, actionRepo, rotID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRot.Status != security.RotationRejected || gotRot.CompletedAt == nil {
		t.Fatalf("rotation after reject disconnect = %+v, want rejected with CompletedAt", gotRot)
	}
}
