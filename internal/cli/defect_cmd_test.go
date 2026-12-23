package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

const defectHubDefect = `{"defectId":"d-1","hubRepoId":"r1","fingerprint":"fp1","sourceKind":"sentry","service":"api","severity":"p1","status":"open","title":"nil deref","beadId":"b-9","soakId":"","deploySha":"abc","fixPrNumber":0,"fixDeploySha":"","fixAttempts":0,"recurrenceCount":0,"occurrenceCount":3,"origin":{"epic":"e-1","bead":"b-2","commit":"c0ffee","confidence":"correlated"},"escapeClass":"","firstSeenAt":"2026-01-02T03:04:05Z","lastSeenAt":"2026-01-02T03:04:06Z","evidence":{"schema":"lotan.defect.evidence/v1"}}`

func decodeDoc(t *testing.T, out string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not a JSON document: %q: %v", out, err)
	}
	return doc
}

func TestDefectHubVerbsSendTheHubRequestAndEmitTheSchema(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload.json")
	if err := os.WriteFile(payload, []byte(`{"title":"boom"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		args       []string
		wantMethod string
		wantURI    string
		wantBody   string
		reply      string
		wantText   string
		check      func(t *testing.T, doc map[string]any)
	}{
		{
			name: "list", args: []string{"list", "--hub-repo", "r1", "--status", "open", "--origin-epic", "e-1", "--limit", "5"},
			wantMethod: "GET", wantURI: "/api/v1/repos/r1/defects?limit=5&originEpic=e-1&status=open",
			reply:    `{"hubRepoId":"r1","status":{"stormPaused":true,"halted":false,"autoDrains":1,"maxOpenDefects":5},"defects":[` + defectHubDefect + `]}`,
			wantText: "d-1 [p1] open: nil deref (bead b-9)",
			check: func(t *testing.T, doc map[string]any) {
				defects := doc["defects"].([]any)
				d := defects[0].(map[string]any)
				if len(defects) != 1 || d["defect_id"] != "d-1" || d["occurrence_count"] != float64(3) || d["origin"].(map[string]any)["epic"] != "e-1" {
					t.Errorf("defects = %v", defects)
				}
				if doc["breaker"].(map[string]any)["storm_paused"] != true {
					t.Errorf("breaker = %v", doc["breaker"])
				}
			},
		},
		{
			name: "show", args: []string{"show", "--hub-repo", "r1", "d-1"},
			wantMethod: "GET", wantURI: "/api/v1/repos/r1/defects/d-1",
			reply:    `{"defect":` + defectHubDefect + `,"events":[{"eventId":"e1","source":"s","sourceKind":"sentry","fingerprint":"fp1","severity":"p1","occurredAt":"t","ingestedAt":"t"}],"retros":[{"retroId":"retro-d-1","defectId":"d-1","escapeStage":"spec-gap","summary":"missed","tier2Eligible":false}]}`,
			wantText: "retro retro-d-1: missed (spec-gap)",
			check: func(t *testing.T, doc map[string]any) {
				if doc["defect"].(map[string]any)["evidence"] == nil || len(doc["events"].([]any)) != 1 || len(doc["retros"].([]any)) != 1 {
					t.Errorf("doc = %v", doc)
				}
			},
		},
		{
			name: "ingest", args: []string{"ingest", "--source", "sentry-prod", "--file", payload},
			wantMethod: "POST", wantURI: "/api/v1/defects/ingest/sentry-prod", wantBody: `{"title":"boom"}`,
			reply:    `{"source":"sentry-prod","hubRepoId":"r1","received":1,"recorded":1,"correlated":0,"wakes":1,"defects":[{"defectId":"d-1","fingerprint":"fp1","status":"open","beadId":"b-9","correlated":false}]}`,
			wantText: "ingested 1 event(s) from sentry-prod into r1",
			check: func(t *testing.T, doc map[string]any) {
				if doc["hub_repo"] != "r1" || doc["wakes"] != float64(1) {
					t.Errorf("doc = %v", doc)
				}
			},
		},
		{
			name: "retro", args: []string{"retro", "--hub-repo", "r1", "--file", payload, "d-1"},
			wantMethod: "POST", wantURI: "/api/v1/repos/r1/defects/d-1/retro", wantBody: `{"title":"boom"}`,
			reply:    `{"retroId":"retro-d-1","defectId":"d-1","siblingsFound":2,"siblingsFiled":1,"siblingBeads":["b-3"],"tier2Eligible":true,"tier2BeadId":"b-4"}`,
			wantText: "retro retro-d-1 for d-1: 2 sibling(s) found, 1 filed; tier-2 guardrail bead b-4",
			check: func(t *testing.T, doc map[string]any) {
				if doc["tier2_bead_id"] != "b-4" || len(doc["sibling_beads"].([]any)) != 1 {
					t.Errorf("doc = %v", doc)
				}
			},
		},
		{
			name: "resume", args: []string{"resume", "--hub-repo", "r1"},
			wantMethod: "POST", wantURI: "/api/v1/repos/r1/defects/resume",
			reply:    `{"hubRepoId":"r1","status":{"stormPaused":false,"halted":false,"autoDrains":0,"maxOpenDefects":5}}`,
			wantText: "resumed defects for r1: storm paused false, halted false",
			check: func(t *testing.T, doc map[string]any) {
				if doc["breaker"].(map[string]any)["max_open_defects"] != float64(5) {
					t.Errorf("doc = %v", doc)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := startActionHub(t, http.StatusOK, tc.reply)
			code, out, errOut := runCapture(t, append([]string{"defect"}, tc.args...)...)
			if code != exitOK || errOut != "" || !strings.Contains(out, tc.wantText) {
				t.Fatalf("text = exit %d stdout %q stderr %q, want it to contain %q", code, out, errOut, tc.wantText)
			}
			method, uri, auth, body, _ := hub.got()
			if method != tc.wantMethod || uri != tc.wantURI || auth != "Bearer "+supervisorTestToken {
				t.Errorf("request = %s %s auth %q, want %s %s with the hub token", method, uri, auth, tc.wantMethod, tc.wantURI)
			}
			if tc.wantBody == "" && body != "" || tc.wantBody != "" && !jsonEqual(t, body, tc.wantBody) {
				t.Errorf("body = %q, want %q", body, tc.wantBody)
			}
			code, out, errOut = runCapture(t, append([]string{"--json", "defect"}, tc.args...)...)
			if code != exitOK || errOut != "" {
				t.Fatalf("--json = exit %d stderr %q", code, errOut)
			}
			doc := decodeDoc(t, out)
			if doc["schema"] != "lotan.defect.cli/v1" || doc["command"] != tc.args[0] || doc["target"] != "hub" {
				t.Errorf("header = %v", doc)
			}
			tc.check(t, doc)
		})
	}
}

func TestDefectHubRefusalExitsOneWithTheHubsReason(t *testing.T) {
	const refusal = `{"error":"defect-not-found","message":"no such defect: d-9"}`
	startActionHub(t, http.StatusNotFound, refusal)
	code, out, errOut := runCapture(t, "--json", "defect", "show", "--hub-repo", "r1", "d-9")
	if code != exitHubRefused || !jsonEqual(t, out, refusal) || !strings.Contains(errOut, "defect-not-found") || !strings.Contains(errOut, "HTTP 404") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestDefectIngestFlagsAMismatchedHubRepo(t *testing.T) {
	startActionHub(t, http.StatusOK, `{"source":"s","hubRepoId":"other","received":0,"recorded":0,"correlated":0,"wakes":0,"defects":[]}`)
	payload := filepath.Join(t.TempDir(), "p.json")
	if err := os.WriteFile(payload, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCapture(t, "defect", "ingest", "--source", "s", "--hub-repo", "r1", "--file", payload)
	if code != exitHubRefused || !strings.Contains(errOut, `feeds hub repository "other", not "r1"`) {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestDefectLocalListAndShowReadTheStandaloneStore(t *testing.T) {
	repo, _ := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)

	// A store that was never created reads as empty and is not created by reading.
	code, out, errOut := runCapture(t, "--repo", repo, "--json", "defect", "list", "--local")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["target"] != "local" || len(doc["defects"].([]any)) != 0 {
		t.Fatalf("empty list = exit %d stdout %q stderr %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(layout.RepoDir, "defects.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("reading created the store: %v", err)
	}

	if err := os.MkdirAll(layout.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := hubstore.OpenDefectsSQLite(ctx, filepath.Join(layout.RepoDir, "defects.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, d := range []hubstore.Defect{
		{DefectID: "d-1", HubRepoID: layout.RepoKey, Fingerprint: "fp1", SourceKind: "sentry", Severity: "p1", Status: "open", Title: "nil deref", OriginEpic: "e-1", FirstSeenAt: now, LastSeenAt: now, EvidenceJSON: `{"k":1}`},
		{DefectID: "d-2", HubRepoID: layout.RepoKey, Fingerprint: "fp2", SourceKind: "sentry", Severity: "p3", Status: "resolved", Title: "slow", FirstSeenAt: now, LastSeenAt: now},
	} {
		if _, err := store.UpsertDefect(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	code, out, _ = runCapture(t, "--repo", repo, "--json", "defect", "list", "--local", "--status", "open")
	doc = decodeDoc(t, out)
	list := doc["defects"].([]any)
	if code != exitOK || len(list) != 1 || list[0].(map[string]any)["defect_id"] != "d-1" || doc["hub_repo"] != layout.RepoKey {
		t.Fatalf("filtered list = exit %d %v", code, doc)
	}
	code, out, _ = runCapture(t, "--repo", repo, "--json", "defect", "show", "--local", "d-1")
	doc = decodeDoc(t, out)
	if code != exitOK || doc["defect"].(map[string]any)["title"] != "nil deref" || doc["defect"].(map[string]any)["evidence"] == nil {
		t.Fatalf("show = exit %d %v", code, doc)
	}
	if code, _, errOut := runCapture(t, "--repo", repo, "defect", "show", "--local", "d-9"); code != exitHubRefused || !strings.Contains(errOut, "no such defect: d-9") {
		t.Fatalf("missing defect = exit %d stderr %q", code, errOut)
	}
}

func TestDefectRefusesMalformedCommandsBeforeCallingTheHub(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{}`)
	for _, args := range [][]string{
		{"defect"},
		{"defect", "frobnicate"},
		{"defect", "list"}, // no target
		{"defect", "list", "--local", "--hub-repo", "r1"},                 // both targets
		{"defect", "retro", "--local", "d-1"},                             // hub-only verb
		{"defect", "resume", "--local"},                                   // hub-only verb
		{"defect", "show", "--hub-repo", "r1"},                            // no defect id
		{"defect", "list", "--hub-repo", "r1", "extra"},                   // stray positional
		{"defect", "list", "--hub-repo", "r1", "--status", "bogus"},       // unknown status
		{"defect", "list", "--hub-repo", "r1", "--limit", "0"},            // limit out of range
		{"defect", "show", "--hub-repo", "r1", "--source", "s", "d-1"},    // --source is ingest's
		{"defect", "ingest", "--hub-repo", "r1"},                          // no source
		{"defect", "ingest", "--source", "s", "--file", "/no/such/input"}, // unreadable input
	} {
		if code, out, _ := runCapture(t, args...); code != exitUsage || out != "" {
			t.Errorf("%q = exit %d stdout %q, want exit %d", args, code, out, exitUsage)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 0 {
		t.Fatalf("the hub took %d request(s) from malformed commands, want 0", hits)
	}
}
