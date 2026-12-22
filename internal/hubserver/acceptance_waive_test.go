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
