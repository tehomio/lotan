package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func seedPRReadyHarness(t *testing.T, prs *fakePullRequests, bw BeadWriter) (hubstore.Store, string, string) {
	t.Helper()
	st := openTestStore(t)
	seedRepo(t, st)
	opts := Options{
		AuthToken:    testToken,
		Store:        st,
		PullRequests: prs,
	}
	if bw != nil {
		opts.BeadWriters = func(hubstore.Repo) (BeadWriter, error) { return bw, nil }
	}
	_, base := startServer(t, opts)
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	return st, base, sup
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyScopedTokenSuccessAndAudit(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
		beads.Record{ID: "lotan-p6l3j", Title: "pr ready", Status: "in_progress"},
	)}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 14, Title: "feat: pr ready", HeadRef: "sched/p6l3j", HeadSHA: sha, Draft: true},
		{Number: 15, Title: "fix: already ready", HeadRef: "sched/p6l3j-g2", HeadSHA: sha, Draft: false},
	}}
	st, base, sup := seedPRReadyHarness(t, prs, bw)
	otherSup := mint(t, st, "sup-other", RoleSupervisor, "org/other")

	// Foreign-repo supervisor token is refused with 403.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/14/ready", otherSup,
		`{"headSha":"`+sha+`","reason":"checks green"}`)
	if code != http.StatusForbidden || body["error"] != "forbidden" {
		t.Fatalf("foreign repo token = %d %v, want 403 forbidden", code, body)
	}
	if calls := prs.readies(); len(calls) != 0 {
		t.Fatalf("MarkPRReady called on foreign repo token: %+v", calls)
	}

	// Scoped supervisor marks draft PR #14 ready.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/14/ready", sup,
		`{"headSha":"`+sha+`","reason":"checks green after fix"}`)
	if code != http.StatusOK {
		t.Fatalf("POST /prs/14/ready = %d %v, want 200", code, body)
	}
	if body["ready"] != true || body["alreadyReady"] != false || body["headSha"] != sha || body["beadId"] != "lotan-p6l3j" {
		t.Fatalf("200 body = %v, want ready=true alreadyReady=false headSha=%s beadId=lotan-p6l3j", body, sha)
	}
	if calls := prs.readies(); len(calls) != 1 || calls[0] != (fakeMarkPRReadyCall{Number: 14, ExpectedHeadSHA: sha}) {
		t.Fatalf("MarkPRReady calls = %+v, want [{14 %s}]", calls, sha)
	}

	// Already-ready PR #15 (with -g2 generation suffix) reports alreadyReady=true.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/15/ready", sup,
		`{"headSha":"`+sha+`","reason":"confirm ready"}`)
	if code != http.StatusOK || body["ready"] != true || body["alreadyReady"] != true || body["beadId"] != "lotan-p6l3j" {
		t.Fatalf("POST /prs/15/ready = %d %v, want 200 alreadyReady=true beadId=lotan-p6l3j", code, body)
	}

	rows := auditRows(t, base, testToken, "action=pr.ready")
	if !hasAudit(rows, "pr.ready", AuditOK, RoleSupervisor, "#14") {
		t.Fatalf("audit rows %+v lack ok pr.ready #14 by supervisor", rows)
	}
	foundReason := false
	for _, r := range rows {
		if r["target"] == "#14" && r["outcome"] == AuditOK && r["reason"] == "checks green after fix" {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("audit rows %+v lack caller reason on #14", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyRefusalsAndForgeErrors(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const otherSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("validation", func(t *testing.T) {
		prs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 1, Title: "x", HeadRef: "feat/x", HeadSHA: sha, Draft: true},
		}}
		_, base, sup := seedPRReadyHarness(t, prs, nil)
		cases := []struct {
			name string
			body string
		}{
			{"missing headSha", `{"reason":"ok"}`},
			{"missing reason", `{"headSha":"` + sha + `"}`},
			{"reason over cap", `{"headSha":"` + sha + `","reason":"` + strings.Repeat("a", maxActionReasonBytes+1) + `"}`},
			{"unknown field", `{"headSha":"` + sha + `","reason":"ok","bogus":true}`},
		}
		for _, tc := range cases {
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/1/ready", sup, tc.body)
			if code != http.StatusBadRequest || body["error"] != "bad-request" {
				t.Errorf("%s: got %d %v, want 400 bad-request", tc.name, code, body)
			}
		}
	})

	t.Run("policy refusals", func(t *testing.T) {
		bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
			beads.Record{ID: "lotan-ok1", Title: "ok", Status: "closed"},
			beads.Record{ID: "lotan-nh1", Title: "nh", Status: "open", Labels: []string{"review:needs-human"}},
			beads.Record{ID: "lotan-dup", Title: "dup1", Status: "open"},
			beads.Record{ID: "tevel-dup", Title: "dup2", Status: "open"},
			beads.Record{ID: "lotan-ep1", Title: "epic", Status: "open"},
		)}
		prs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 10, Title: "moved", HeadRef: "feat/x", HeadSHA: sha, Draft: true},
			{Number: 11, Title: "chore(main): release 1.0.0", HeadRef: "release-please--branches--main", HeadSHA: sha, Draft: true},
			{Number: 12, Title: "bump", HeadRef: "release-bump/v1", HeadSHA: sha, Draft: true},
			{Number: 13, Title: "needs human pr", HeadRef: "feat/nh", HeadSHA: sha, Draft: true, Labels: []string{"needs-human"}},
			{Number: 14, Title: "needs human bead", HeadRef: "sched/nh1", HeadSHA: sha, Draft: true},
			{Number: 15, Title: "missing bead", HeadRef: "sched/missing99", HeadSHA: sha, Draft: true},
			{Number: 16, Title: "ambiguous bead", HeadRef: "sched/dup", HeadSHA: sha, Draft: true},
			{Number: 17, Title: "epic branch", HeadRef: "epic/lotan-ep1", HeadSHA: sha, Draft: true},
			{Number: 18, Title: "sched mismatch", HeadRef: "sched/ok1", HeadSHA: sha, Draft: true},
		}}
		_, base, sup := seedPRReadyHarness(t, prs, bw)

		cases := []struct {
			name     string
			pr       string
			body     string
			wantCode string
		}{
			{"head moved", "10", `{"headSha":"` + otherSHA + `","reason":"ready"}`, "head-moved"},
			{"release-please PR", "11", `{"headSha":"` + sha + `","reason":"ready"}`, "release-pr-refused"},
			{"release-bump PR", "12", `{"headSha":"` + sha + `","reason":"ready"}`, "release-pr-refused"},
			{"PR needs-human label", "13", `{"headSha":"` + sha + `","reason":"ready"}`, "pr-needs-human"},
			{"bead needs-human label", "14", `{"headSha":"` + sha + `","reason":"ready"}`, "pr-needs-human"},
			{"sched bead missing", "15", `{"headSha":"` + sha + `","reason":"ready"}`, "bead-required"},
			{"sched bead ambiguous", "16", `{"headSha":"` + sha + `","reason":"ready"}`, "bead-ambiguous"},
			{"epic explicit mismatch", "17", `{"headSha":"` + sha + `","reason":"ready","beadId":"lotan-ok1"}`, "bead-mismatch"},
			{"sched explicit mismatch", "18", `{"headSha":"` + sha + `","reason":"ready","beadId":"lotan-ep1"}`, "bead-mismatch"},
		}
		for _, tc := range cases {
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/"+tc.pr+"/ready", sup, tc.body)
			if code != http.StatusConflict || body["error"] != tc.wantCode {
				t.Errorf("%s: got %d %v, want 409 %s", tc.name, code, body, tc.wantCode)
			}
		}
		if calls := prs.readies(); len(calls) != 0 {
			t.Fatalf("MarkPRReady called despite policy refusals: %+v", calls)
		}

		// Closed bead on sched/ok1 resolves and succeeds (Statuses: ["all"]).
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/18/ready", sup,
			`{"headSha":"`+sha+`","reason":"closed bead ok"}`)
		if code != http.StatusOK || body["beadId"] != "lotan-ok1" {
			t.Fatalf("closed bead sched/ok1 = %d %v, want 200 beadId=lotan-ok1", code, body)
		}

		// Audit log recorded denials with refusalCode and caller reason.
		rows := auditRows(t, base, testToken, "action=pr.ready")
		foundDenied := false
		for _, r := range rows {
			d, _ := r["detail"].(map[string]any)
			if r["target"] == "#11" && r["outcome"] == AuditDenied && r["reason"] == "ready" && d["refusalCode"] == "release-pr-refused" {
				foundDenied = true
			}
		}
		if !foundDenied {
			t.Fatalf("audit rows %+v lack denied #11 with refusalCode=release-pr-refused and reason=ready", rows)
		}
	})

	t.Run("release owner conflict", func(t *testing.T) {
		prs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 20, Title: "feat", HeadRef: "feat/x", HeadSHA: sha, Draft: true},
		}}
		_, base, sup := seedPRReadyHarness(t, prs, nil)
		code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", testToken,
			`{"prs":[20],"note":"human release"}`)
		if code != http.StatusOK {
			t.Fatalf("PUT /release-owner = %d %v", code, body)
		}
		code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/20/ready", sup,
			`{"headSha":"`+sha+`","reason":"ready"}`)
		if code != http.StatusConflict || body["error"] != "release-owned-by-other" {
			t.Fatalf("release owner conflict = %d %v, want 409 release-owned-by-other", code, body)
		}
	})

	t.Run("tracker unavailable and bead not found", func(t *testing.T) {
		prs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 21, Title: "epic", HeadRef: "epic/lotan-e1", HeadSHA: sha, Draft: true},
		}}
		_, base, sup := seedPRReadyHarness(t, prs, nil)
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/21/ready", sup,
			`{"headSha":"`+sha+`","reason":"ready"}`)
		if code != http.StatusServiceUnavailable || body["error"] != "unavailable" {
			t.Fatalf("no tracker = %d %v, want 503 unavailable", code, body)
		}

		bw := newFakeBeadWriter() // empty tracker
		_, base2, sup2 := seedPRReadyHarness(t, prs, bw)
		code, body = apiJSON(t, http.MethodPost, base2+actionRepoURL+"/prs/21/ready", sup2,
			`{"headSha":"`+sha+`","reason":"ready"}`)
		if code != http.StatusNotFound || body["error"] != "bead-not-found" {
			t.Fatalf("missing bead = %d %v, want 404 bead-not-found", code, body)
		}
	})

	t.Run("forge errors", func(t *testing.T) {
		prs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 30, Title: "feat", HeadRef: "feat/x", HeadSHA: sha, Draft: true},
		}}
		_, base, sup := seedPRReadyHarness(t, prs, nil)

		prs.setReadyErr(supervisorforge.ErrMarkReadyHeadMismatch)
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/30/ready", sup,
			`{"headSha":"`+sha+`","reason":"ready"}`)
		if code != http.StatusConflict || body["error"] != "head-moved" {
			t.Fatalf("ErrMarkReadyHeadMismatch = %d %v, want 409 head-moved", code, body)
		}

		prs.setReadyErr(&supervisorforge.RateLimitError{RetryAfter: 12 * time.Second})
		req, _ := http.NewRequest(http.MethodPost, base+actionRepoURL+"/prs/30/ready",
			strings.NewReader(`{"headSha":"`+sha+`","reason":"ready"}`))
		req.Header.Set("Authorization", "Bearer "+sup)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "12" {
			t.Fatalf("RateLimitError = %d Retry-After=%q, want 429 Retry-After=12", resp.StatusCode, resp.Header.Get("Retry-After"))
		}

		prs.setReadyErr(errors.New("github 500"))
		code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/30/ready", sup,
			`{"headSha":"`+sha+`","reason":"ready"}`)
		if code != http.StatusBadGateway || body["error"] != "forge-error" {
			t.Fatalf("generic forge error = %d %v, want 502 forge-error", code, body)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyGateDraftPRApprovalFlow(t *testing.T) {
	const sha1 = "1111111111111111111111111111111111111111"
	const sha2 = "2222222222222222222222222222222222222222"
	bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
		beads.Record{ID: "lotan-g1", Title: "gated", Status: "in_progress", Labels: []string{"gate:draft-pr"}},
		beads.Record{ID: "lotan-g2", Title: "gated2", Status: "in_progress", Labels: []string{"gate:draft-pr"}},
	)}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 41, Title: "feat: gated", HeadRef: "sched/g1", HeadSHA: sha1, Draft: true},
		{Number: 42, Title: "feat: rejected", HeadRef: "sched/g2", HeadSHA: sha1, Draft: true},
		{Number: 43, Title: "feat: pr-labeled gated", HeadRef: "feat/x", HeadSHA: sha1, Draft: true, Labels: []string{"gate:draft-pr"}},
	}}
	st, base, sup := seedPRReadyHarness(t, prs, bw)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}

	// 1. First call opens a pending pr-ready card and returns 409 approval-required.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha1+`","reason":"green after fix"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "pending" {
		t.Fatalf("first gated call = %d %v, want 409 approval-required pending", code, body)
	}
	approvalID, _ := body["approvalId"].(string)
	if !strings.HasPrefix(approvalID, "pr-ready-") || len(approvalID) != len("pr-ready-")+16 {
		t.Fatalf("approvalId = %q, want pr-ready-<16hex>", approvalID)
	}
	card, err := st.GetApproval(context.Background(), approvalID)
	if err != nil {
		t.Fatalf("GetApproval(%s): %v", approvalID, err)
	}
	if card.Kind != "pr-ready" || card.TargetRef != "#41" || card.Status != hubstore.ApprovalPending {
		t.Fatalf("card = %+v, want kind=pr-ready target=#41 pending", card)
	}
	var det map[string]any
	if err := json.Unmarshal([]byte(card.DetailsJSON), &det); err != nil {
		t.Fatalf("card DetailsJSON: %v", err)
	}
	if det["headSha"] != sha1 || det["beadId"] != "lotan-g1" || det["reason"] != "green after fix" {
		t.Fatalf("card details = %v", det)
	}

	// 2. Retry while pending returns the same card ID without creating a duplicate.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha1+`","reason":"green after fix"}`)
	if code != http.StatusConflict || body["approvalId"] != approvalID {
		t.Fatalf("retry while pending = %d %v, want 409 same approvalId %s", code, body, approvalID)
	}

	// 3. A draft PR on a non-sched/non-epic branch with no bead but PR label
	//    gate:draft-pr also requires approval and makes no MarkPRReady call.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/43/ready", sup,
		`{"headSha":"`+sha1+`","reason":"pr label gate"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "pending" {
		t.Fatalf("PR-label gated call = %d %v, want 409 approval-required pending", code, body)
	}
	prLabelApprovalID, _ := body["approvalId"].(string)
	if !strings.HasPrefix(prLabelApprovalID, "pr-ready-") || len(prLabelApprovalID) != len("pr-ready-")+16 {
		t.Fatalf("PR-label approvalId = %q, want pr-ready-<16hex>", prLabelApprovalID)
	}
	if calls := prs.readies(); len(calls) != 0 {
		t.Fatalf("MarkPRReady called before approval: %+v", calls)
	}

	// 4. Human admin approves the card.
	code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+url.PathEscape(approvalID)+"/decide", testToken,
		`{"decision":"approve","note":"looks good"}`)
	if code != http.StatusOK {
		t.Fatalf("admin decide = %d, want 200", code)
	}

	// 5. Supervisor retries and succeeds, recording approvalId.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha1+`","reason":"green after fix"}`)
	if code != http.StatusOK || body["ready"] != true || body["approvalId"] != approvalID {
		t.Fatalf("approved retry = %d %v, want 200 ready=true approvalId=%s", code, body, approvalID)
	}

	// 6. Head moves to sha2: passing the old approvalId is refused with 409 approval-mismatch,
	//    and omitting approvalId opens a new pending card for sha2.
	prs.setHead(41, sha2)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha2+`","reason":"new commit","approvalId":"`+approvalID+`"}`)
	if code != http.StatusConflict || body["error"] != "approval-mismatch" {
		t.Fatalf("stale approvalId on new head = %d %v, want 409 approval-mismatch", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha2+`","reason":"new commit"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approvalId"] == approvalID {
		t.Fatalf("new head without approval = %d %v, want 409 new approvalId", code, body)
	}

	// 7. Rejected card for a head is NOT reopened and answers 409 approval-required with status=rejected.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/42/ready", sup,
		`{"headSha":"`+sha1+`","reason":"try ready"}`)
	if code != http.StatusConflict {
		t.Fatalf("open #42 card = %d %v", code, body)
	}
	rejID, _ := body["approvalId"].(string)
	code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+url.PathEscape(rejID)+"/decide", testToken,
		`{"decision":"reject","note":"not yet"}`)
	if code != http.StatusOK {
		t.Fatalf("admin reject = %d, want 200", code)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/42/ready", sup,
		`{"headSha":"`+sha1+`","reason":"try again"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "rejected" || body["approvalId"] != rejID {
		t.Fatalf("retry rejected = %d %v, want 409 approval-required rejected %s", code, body, rejID)
	}

	// 8. Cross-repo approvalId is invisible ("no such approval").
	otherCard, err := st.PutApproval(context.Background(), hubstore.Approval{
		ApprovalID: "pr-ready-otherrepo000000", HubRepoID: "org/other", Kind: "pr-ready",
		TargetRef: "#41", Summary: "other", DetailsJSON: `{"prNumber":41,"headSha":"` + sha2 + `"}`,
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/41/ready", sup,
		`{"headSha":"`+sha2+`","reason":"cross repo","approvalId":"`+otherCard.ApprovalID+`"}`)
	msg, _ := body["message"].(string)
	if code != http.StatusConflict || body["error"] != "approval-mismatch" || !strings.Contains(msg, "no such approval") {
		t.Fatalf("cross-repo approvalId = %d %v, want 409 approval-mismatch 'no such approval'", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyExplicitBeadTwinCannotBypassGate(t *testing.T) {
	const sha = "9090909090909090909090909090909090909090"
	bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
		beads.Record{ID: "app-k9k9k", Title: "gated twin", Status: "in_progress", Labels: []string{"gate:draft-pr"}},
		beads.Record{ID: "zz-k9k9k", Title: "ungated twin", Status: "open"},
	)}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 90, Title: "feat: twin slug", HeadRef: "sched/k9k9k", HeadSHA: sha, Draft: true},
	}}
	_, base, sup := seedPRReadyHarness(t, prs, bw)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/90/ready", sup,
		`{"headSha":"`+sha+`","reason":"checks green"}`)
	if code != http.StatusConflict || body["error"] != "bead-ambiguous" {
		t.Fatalf("ambiguous sched branch without beadId = %d %v, want 409 bead-ambiguous", code, body)
	}

	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/90/ready", sup,
		`{"headSha":"`+sha+`","reason":"checks green","beadId":"zz-k9k9k"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "pending" {
		t.Fatalf("explicit ungated twin beadId = %d %v, want 409 approval-required pending", code, body)
	}
	if calls := prs.readies(); len(calls) != 0 {
		t.Fatalf("MarkPRReady called despite gated twin bead: %+v", calls)
	}

	t.Run("generation suffix raw-slug twin", func(t *testing.T) {
		genBW := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
			beads.Record{ID: "app-foo-g2", Title: "gated raw-slug bead", Status: "in_progress", Labels: []string{"gate:draft-pr"}},
			beads.Record{ID: "zz-foo", Title: "ungated stripped-slug bead", Status: "open"},
		)}
		genPRs := &fakePullRequests{open: []supervisorforge.PRSummary{
			{Number: 93, Title: "feat: gen suffix collision", HeadRef: "sched/foo-g2", HeadSHA: sha, Draft: true},
		}}
		_, genBase, genSup := seedPRReadyHarness(t, genPRs, genBW)

		code, body := apiJSON(t, http.MethodPost, genBase+actionRepoURL+"/prs/93/ready", genSup,
			`{"headSha":"`+sha+`","reason":"checks green","beadId":"zz-foo"}`)
		if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "pending" {
			t.Fatalf("explicit ungated stripped-slug beadId = %d %v, want 409 approval-required pending", code, body)
		}
		if calls := genPRs.readies(); len(calls) != 0 {
			t.Fatalf("MarkPRReady called despite gated raw-slug bead: %+v", calls)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyHyphenPrefixedDottedTwinCannotBypassGate(t *testing.T) {
	const sha = "9191919191919191919191919191919191919191"
	bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(
		beads.Record{ID: "my-app-eee5.1", Title: "gated dotted child", Status: "in_progress", Labels: []string{"gate:draft-pr"}},
		beads.Record{ID: "zz-app-eee5-1", Title: "ungated twin", Status: "open"},
	)}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 91, Title: "feat: dotted twin", HeadRef: "sched/app-eee5-1", HeadSHA: sha, Draft: true},
	}}
	_, base, sup := seedPRReadyHarness(t, prs, bw)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/91/ready", sup,
		`{"headSha":"`+sha+`","reason":"checks green","beadId":"zz-app-eee5-1"}`)
	if code != http.StatusConflict || body["error"] != "approval-required" || body["approval"] != "pending" {
		t.Fatalf("explicit ungated twin with hyphen-prefixed dotted gated twin = %d %v, want 409 approval-required pending", code, body)
	}
	if calls := prs.readies(); len(calls) != 0 {
		t.Fatalf("MarkPRReady called despite hyphen-prefixed dotted gated twin: %+v", calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Server-backed PR ready action and `gate:draft-pr` approval flow
func TestPRReadyTruncatedBeadLookupFailsClosed(t *testing.T) {
	const sha = "9292929292929292929292929292929292929292"
	records := make([]beads.Record, 0, 502)
	records = append(records, beads.Record{ID: "zz-fff6", Title: "ungated twin", Status: "open"})
	for i := range 500 {
		records = append(records, beads.Record{
			ID:     fmt.Sprintf("noise-%04d", i),
			Title:  "unrelated mention of fff6",
			Status: "closed",
		})
	}
	records = append(records, beads.Record{ID: "app-fff6", Title: "gated twin pushed past limit", Status: "in_progress", Labels: []string{"gate:draft-pr"}})
	bw := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter(records...)}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 92, Title: "feat: truncated list", HeadRef: "sched/fff6", HeadSHA: sha, Draft: true},
	}}
	_, base, sup := seedPRReadyHarness(t, prs, bw)

	for _, payload := range []string{
		`{"headSha":"` + sha + `","reason":"checks green"}`,
		`{"headSha":"` + sha + `","reason":"checks green","beadId":"zz-fff6"}`,
	} {
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/92/ready", sup, payload)
		if code != http.StatusConflict || body["error"] != "bead-lookup-truncated" {
			t.Fatalf("truncated lookup (%s) = %d %v, want 409 bead-lookup-truncated", payload, code, body)
		}
	}
	if calls := prs.readies(); len(calls) != 0 {
		t.Fatalf("MarkPRReady called despite truncated bead lookup: %+v", calls)
	}
	rows := auditRows(t, base, testToken, "action=pr.ready")
	found := false
	for _, r := range rows {
		d, _ := r["detail"].(map[string]any)
		if r["target"] == "#92" && r["outcome"] == AuditDenied && d["refusalCode"] == "bead-lookup-truncated" {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit rows %+v lack denied #92 with refusalCode=bead-lookup-truncated", rows)
	}
}
