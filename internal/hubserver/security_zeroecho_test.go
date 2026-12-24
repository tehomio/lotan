package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
)

// Zero-echo fixture values: an AWS-style base64 secret key, a password that
// punctuation splits into short runs, and a raw secret_type quoting a value.
const (
	zeAWS  = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	zePW   = "Xk9!mQ2$vL7#pR4@zW"
	zeRAWT = "hunter2-Xk9!mQ2$vL7#pR4@zW"
)

func assertNoFixturePart(t *testing.T, what, out string) {
	t.Helper()
	for _, v := range []string{zeAWS, zePW, zeRAWT} {
		for i := 0; i+6 <= len(v); i++ {
			if strings.Contains(out, v[i:i+6]) {
				t.Fatalf("%s echoes part %q of a fixture value", what, v[i:i+6])
			}
		}
	}
}

func zeroEchoBatch(t *testing.T, finding map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"schema": "lotan.security.finding/v1", "findings": []any{finding}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSecurityIngestZeroEchoForStructuralFields(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	ingestURL := base + "/api/v1/security/ingest/ci?format=generic&hub_repo_id=" + url.QueryEscape(actionRepo)

	leak := zeroEchoBatch(t, map[string]any{
		"kind": "secret_leak", "severity": "critical", "title": "leak " + zePW,
		"external_id": zeAWS, "advisory_id": zePW, "aliases": []string{zePW},
		"package_name": zePW, "ecosystem": zePW, "installed_version": zePW, "fixed_version": zePW,
		"secret_type": zeRAWT, "rule_id": zePW,
	})
	code, resp := apiJSON(t, http.MethodPost, ingestURL, testToken, leak)
	if code != http.StatusOK || resp["stored"] != float64(1) {
		t.Fatalf("leak ingest = %d %v, want 200 stored 1", code, resp)
	}
	code, list := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET findings = %d %v", code, list)
	}
	assertNoFixturePart(t, "findings list", jsonOf(t, list))
	findings, _ := list["findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("findings = %v, want 1", findings)
	}
	id, _ := findings[0].(map[string]any)["findingId"].(string)
	code, one := apiJSON(t, http.MethodGet, base+actionRepoURL+"/security/findings/"+url.PathEscape(id), testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET finding = %d %v", code, one)
	}
	assertNoFixturePart(t, "finding detail", jsonOf(t, one))
	rows, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo})
	if err != nil || len(rows) != 1 {
		t.Fatalf("stored rows = %d, %v", len(rows), err)
	}
	assertNoFixturePart(t, "stored row", fmt.Sprintf("%+v", rows[0]))

	sast := zeroEchoBatch(t, map[string]any{
		"kind": "sast", "severity": "high", "title": "SQL built from input", "rule_id": "G201", "package_name": zeAWS,
	})
	code, resp = apiJSON(t, http.MethodPost, ingestURL, testToken, sast)
	if code != http.StatusBadRequest || resp["error"] != "secret-echo-blocked" {
		t.Fatalf("sast ingest = %d %v, want 400 secret-echo-blocked", code, resp)
	}
	assertNoFixturePart(t, "refusal", jsonOf(t, resp))
	if rows, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo, Kind: "sast"}); err != nil || len(rows) != 0 {
		t.Fatalf("refused sast stored %d rows, %v", len(rows), err)
	}
	audit, _ := json.Marshal(auditRows(t, base, testToken, "action=security.ingest"))
	if !strings.Contains(string(audit), "package_name") {
		t.Fatalf("no audited refusal naming the field: %s", audit)
	}
	assertNoFixturePart(t, "audit log", string(audit))
}
