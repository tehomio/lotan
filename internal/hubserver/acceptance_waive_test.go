package hubserver

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func TestEpicPRMergeWaitsForAcceptanceAndOnlyAnAdminWaivesOneHead(t *testing.T) {
	const (
		reviewed = "1111111111111111111111111111111111111111"
		moved    = "2222222222222222222222222222222222222222"
	)
	st := openTestStore(t)
	seedRepo(t, st)
	epic := beads.Bead("e1", "Epic one")
	epic.IssueType = "epic"
	epic.Metadata = json.RawMessage(`{"openspec_change":"chg","terminal_gate":"merged-pr"}`)
	writer := newFakeBeadWriter(epic)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 9, Title: "fix: epic one", HeadRef: "epic/e1", HeadSHA: moved},
	}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	worker := mint(t, st, "w1", RoleWorker, actionRepo)
	merge := func(sha string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/9/merge", sup, `{"headSha":"`+sha+`"}`)
	}
	waiveURL := base + actionRepoURL + "/epics/e1/acceptance/waive"
	waive := func(tok string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, waiveURL, tok, `{"headSha":"`+reviewed+`","reason":"accepted by hand"}`)
	}

	// No acceptance recorded: refused before the forge is asked to merge.
	if code, body := merge(moved); code != http.StatusConflict || body["error"] != "acceptance-blocked" {
		t.Fatalf("merge without acceptance = %d %v, want 409 acceptance-blocked", code, body)
	}
	if n := prs.mergeAttempts(); n != 0 {
		t.Fatalf("forge MergePR called %d times for a blocked epic PR, want 0", n)
	}

	// Only a human admin may waive.
	for _, tok := range []string{sup, worker} {
		if code, body := waive(tok); code != http.StatusForbidden {
			t.Fatalf("non-admin waive = %d %v, want 403", code, body)
		}
	}
	if code, body := waive(testToken); code != http.StatusOK || body["status"] != string(acceptance.StatusWaived) {
		t.Fatalf("admin waive = %d %v, want 200 waived", code, body)
	}
	rec, _ := writer.Show("e1")
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil || string(meta["openspec_change"]) != `"chg"` || meta[acceptance.MetadataKey] == nil {
		t.Fatalf("waiver dropped sibling metadata: %s", rec.Metadata)
	}

	// The waiver is pinned: the PR at another head stays blocked, then merges
	// once its head is the waived one.
	if code, body := merge(moved); code != http.StatusConflict || body["error"] != "acceptance-blocked" {
		t.Fatalf("merge at a head other than the waived one = %d %v, want 409", code, body)
	}
	prs.setHead(9, reviewed)
	if code, body := merge(reviewed); code != http.StatusOK || body["merged"] != true {
		t.Fatalf("merge at the waived head = %d %v, want 200", code, body)
	}
	if got := prs.merges(); len(got) != 1 || got[0].HeadSHA != reviewed || !got[0].AcceptanceRequired {
		t.Fatalf("merges = %+v, want one gated merge at %s", got, reviewed)
	}

	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	for _, want := range []struct{ action, outcome, role string }{
		{"pr.merge", AuditDenied, RoleSupervisor},
		{"pr.merge", AuditOK, RoleSupervisor},
		{"api.request", AuditDenied, RoleSupervisor},
		{"api.request", AuditDenied, RoleWorker},
		{actionEpicAcceptanceWaive, AuditOK, RoleAdmin},
	} {
		if !hasAudit(rows, want.action, want.outcome, want.role, "") {
			t.Fatalf("audit = %v, want %s %s by %s", rows, want.action, want.outcome, want.role)
		}
	}
}

// TestBeadMetadataCannotPassOrDropTheAcceptanceGate: the bead routes a
// supervisor token may use can neither record a verdict nor take an epic out
// from under the gate, while an ordinary metadata edit keeps the gate's keys.
func TestBeadMetadataCannotPassOrDropTheAcceptanceGate(t *testing.T) {
	const (
		head    = "1111111111111111111111111111111111111111"
		verdict = `{"schema_version":1,"status":"passed","head_sha":"` + head + `"}`
	)
	st := openTestStore(t)
	seedRepo(t, st)
	epic := beads.Bead("e1", "Epic one")
	epic.IssueType = "epic"
	epic.Metadata = json.RawMessage(`{"openspec_change":"chg","supervisor_deploy_approval":{"verdict":"approved"}}`)
	writer := newFakeBeadWriter(epic)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 9, Title: "fix: epic one", HeadRef: "epic/e1", HeadSHA: head},
	}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	patch := func(metadata string) (int, map[string]any) {
		return apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/e1", sup, `{"metadata":`+metadata+`}`)
	}

	for _, forged := range []string{
		`{"openspec_change":"chg","acceptance_json":` + verdict + `}`,
		`{"openspec_change":""}`,
		`{"openspec_change":null}`,
		`{"supervisor_deploy_approval":{"verdict":"approved","adapter":"other"}}`,
	} {
		if code, body := patch(forged); code != http.StatusConflict || body["error"] != "metadata-protected" {
			t.Errorf("PATCH metadata %s = %d %v, want 409 metadata-protected", forged, code, body)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", sup,
		`{"title":"x","metadata":{"acceptance_json":`+verdict+`}}`); code != http.StatusBadRequest {
		t.Errorf("create with a verdict = %d %v, want 400", code, body)
	}

	// Leaving the keys out keeps them, so the epic is still gated.
	if code, body := patch(`{"note":"triaged"}`); code != http.StatusOK {
		t.Fatalf("ordinary metadata edit = %d %v, want 200", code, body)
	}
	rec, _ := writer.Show("e1")
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil || string(meta["openspec_change"]) != `"chg"` ||
		meta["supervisor_deploy_approval"] == nil || string(meta["note"]) != `"triaged"` {
		t.Fatalf("metadata after an ordinary edit = %s, want the gate keys kept and the note added", rec.Metadata)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/9/merge", sup, `{"headSha":"`+head+`"}`); code != http.StatusConflict || body["error"] != "acceptance-blocked" {
		t.Fatalf("merge after the edits = %d %v, want 409 acceptance-blocked", code, body)
	}
}
