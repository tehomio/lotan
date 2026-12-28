package hubsupervisor_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/watcher"
)

// httpEnv is the incident engine behind a real hub HTTP server: the
// coordinator over a NotifyStore, hubserver.Options.Incidents bound to it
// through IncidentEngine and the approval hook bound to the host, as
// lotan-server wires them.
type httpEnv struct {
	*watchEnv
	base        string
	admin       string
	supervisor  string
	runner      *fakeWatchRunner
	incidentURL string
	incidentID  string
	// stream is the admin's SSE stream, open before the incident's card.
	stream *bufio.Scanner
}

const httpAdminToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newHTTPEnv(t *testing.T) *httpEnv { return newHTTPEnvOver(t, true) }

// newHTTPEnvOver is newHTTPEnv with `[watcher] enabled` set to enabled; a
// disabled watcher runs no patrol, so the open incident is seeded directly.
func newHTTPEnvOver(t *testing.T, enabled bool) *httpEnv {
	t.Helper()
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	pb := syncPlaybook()
	limit := 5.0
	pb.AllowedParams["count"] = watcher.ParamSpec{Type: watcher.ParamTypeInt, Max: &limit}
	e := newWatchEnvOver(t, func(st hubstore.Store) hubstore.Store { return hubserver.NewNotifyStore(st) },
		hubsupervisor.WatcherSettings{
			Enabled: enabled, Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk},
			Remediations: map[string]hubsupervisor.WatchRemediation{"sync": pb},
		}, hubsupervisor.QuietHours{})
	srv := hubserver.New(hubserver.Options{
		AuthToken: httpAdminToken, Store: e.st, Now: e.clock.Now,
		Incidents:       hubsupervisor.IncidentEngine{Coordinator: func() *hubsupervisor.WatcherCoordinator { return e.c }},
		ApprovalDecided: e.host.ApprovalDecided,
	})
	e.approvals.bind(func(hubRepoID string) { srv.Registry().PublishHubChange(hubserver.ChangeApprovals, hubRepoID) })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	sup, _, err := hubserver.MintToken(e.ctx, e.st, "sup", hubserver.RoleSupervisor, []string{"*"}, e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	h := &httpEnv{watchEnv: e, base: ts.URL, admin: httpAdminToken, supervisor: sup}
	h.runner = attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	if !enabled {
		up, err := e.st.UpsertIncident(e.ctx, hubstore.Incident{HubRepoID: repoID, Fingerprint: "check:prowlarr", Source: "prowlarr", SourceKind: "probe",
			Service: "prowlarr", CheckName: "prowlarr", Severity: "sev2", Title: "prowlarr failing", LastSeenAt: watchStart})
		if err != nil {
			t.Fatal(err)
		}
		h.incidentID = up.Incident.IncidentID
	} else {
		h.stream = h.events(httpAdminToken)
		// Two failing probes open the incident and its approval card.
		e.probe(h.runner, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
		e.clock.Advance(time.Minute)
		e.probe(h.runner, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
		h.incidentID = e.incident("check:prowlarr").IncidentID
	}
	h.incidentURL = "/api/v1/repos/" + repoID + "/incidents/" + h.incidentID
	return h
}

func (h *httpEnv) do(method, path, token, body string) (int, string) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.ctx, method, h.base+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// events opens the SSE stream as token.
func (h *httpEnv) events(token string) *bufio.Scanner {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	h.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+"/api/v1/events", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = resp.Body.Close() })
	return bufio.NewScanner(resp.Body)
}

// awaitEvent reads the stream until an event of kind for repoID.
func awaitEvent(t *testing.T, sc *bufio.Scanner, kind string) {
	t.Helper()
	event := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: ") && event == kind:
			var d struct {
				HubRepoID string `json:"hubRepoId"`
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d) == nil && d.HubRepoID == repoID {
				return
			}
		}
	}
	t.Fatalf("event stream ended before a %s event: %v", kind, sc.Err())
}

func TestIncidentRemediateCardIsApprovedOverHTTPAndDispatchesTheWatchJob(t *testing.T) {
	h := newHTTPEnv(t)
	cards := h.cards()
	if len(cards) != 1 || len(h.runner.jobs(watcher.JobKindRemediate)) != 0 {
		t.Fatalf("cards %v, remediate jobs %d; want one card and no job before approval", cards, len(h.runner.jobs(watcher.JobKindRemediate)))
	}
	decide := "/api/v1/approvals/" + cards[0].ApprovalID + "/decide"

	// A supervisor token cannot decide the card.
	if code, body := h.do(http.MethodPost, decide, h.supervisor, `{"decision":"approve"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor approval = %d %s, want 403", code, body)
	}
	if n := len(h.runner.jobs(watcher.JobKindRemediate)); n != 0 {
		t.Fatalf("a refused approval dispatched %d jobs", n)
	}

	awaitEvent(t, h.stream, "approvals") // opening the card published its approvals change
	if code, body := h.do(http.MethodPost, decide, h.admin, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("admin approval = %d %s, want 200", code, body)
	}
	jobs := h.runner.jobs(watcher.JobKindRemediate)
	if len(jobs) != 1 || jobs[0].GetApprovalId() != cards[0].ApprovalID {
		t.Fatalf("remediate jobs = %v; want exactly one carrying the approval", jobs)
	}
	awaitEvent(t, h.stream, "incidents") // the coordinator's writes reach SSE through the NotifyStore
	h.report(h.runner, jobs[0], &hubpb.WatchJobResult{Status: "ok", PreCheckPassed: true, PostVerifyPassed: true})

	code, body := h.do(http.MethodGet, h.incidentURL, h.supervisor, "")
	if code != http.StatusOK {
		t.Fatalf("incident detail = %d %s", code, body)
	}
	var detail struct {
		Incident struct{ Status string }
		Actions  []struct{ Status, Actor string }
	}
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Incident.Status != "resolved" || len(detail.Actions) != 1 || detail.Actions[0].Status != "succeeded" {
		t.Fatalf("incident detail = %s; want resolved by one succeeded action", body)
	}
	audit, _ := h.st.ListAudit(h.ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "approval.decide"})
	if len(audit) != 1 || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("approval.decide audit = %+v; want one ok row", audit)
	}
	if rows, _ := h.st.ListAudit(h.ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditIncidentRemediate}); len(rows) != 1 {
		t.Fatalf("incident.remediate audit = %+v; want the dispatch audited", rows)
	}
}

func TestManualRemediateAndRunCheckGoThroughTheCoordinator(t *testing.T) {
	h := newHTTPEnv(t)
	url := h.incidentURL + "/remediate"

	// The allowlist gates the admin's request: unlisted or malformed
	// parameters are refused before any job.
	for _, body := range []string{`{"params":{"download_id":"nope"}}`, `{"params":{"download_id":"0123456789abcdef","extra":"x"}}`, `{}`} {
		if code, resp := h.do(http.MethodPost, url, h.admin, body); code != http.StatusBadRequest || !strings.Contains(resp, "invalid-params") {
			t.Fatalf("remediate %s = %d %s, want 400 invalid-params", body, code, resp)
		}
	}
	if n := len(h.runner.jobs(watcher.JobKindRemediate)); n != 0 {
		t.Fatalf("refused parameters dispatched %d jobs", n)
	}
	// An out-of-range number is refused by name: its value never reaches the
	// response or any audit row.
	over := `{"params":{"download_id":"0123456789abcdef","count":987654321}}`
	if code, resp := h.do(http.MethodPost, url, h.admin, over); code != http.StatusBadRequest || strings.Contains(resp, "987654321") {
		t.Fatalf("remediate %s = %d %s, want 400 without the value", over, code, resp)
	}
	rows, err := h.st.ListAudit(h.ctx, hubstore.AuditFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no audit rows to check for a leaked parameter value")
	}
	for _, row := range rows {
		if strings.Contains(row.Reason, "987654321") || strings.Contains(row.DetailJSON, "987654321") {
			t.Fatalf("audit row %s %s leaks a parameter value: %q %s", row.Action, row.Outcome, row.Reason, row.DetailJSON)
		}
	}
	// A supervisor can never run a playbook.
	if code, _ := h.do(http.MethodPost, url, h.supervisor, `{"params":{"download_id":"0123456789abcdef"}}`); code != http.StatusForbidden {
		t.Fatalf("supervisor remediate = %d, want 403", code)
	}
	// The admin's call is the approval: the pending card is withdrawn (and its
	// approvals change published, after the one of opening it) and the Tier 1
	// job goes out.
	awaitEvent(t, h.stream, "approvals")
	if code, resp := h.do(http.MethodPost, url, h.admin, `{"params":{"download_id":"0123456789abcdef"}}`); code != http.StatusAccepted {
		t.Fatalf("remediate = %d %s, want 202", code, resp)
	}
	if n := len(h.runner.jobs(watcher.JobKindRemediate)); n != 1 {
		t.Fatalf("remediate jobs = %d, want one", n)
	}
	if card, _ := h.st.GetApproval(h.ctx, h.cards()[0].ApprovalID); card.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("card after a manual remediation = %s, want withdrawn", card.Status)
	}
	awaitEvent(t, h.stream, "approvals")
	// A second request while the attempt runs is held.
	if code, resp := h.do(http.MethodPost, url, h.admin, `{"params":{"download_id":"0123456789abcdef"}}`); code != http.StatusConflict || !strings.Contains(resp, "remediation-held") {
		t.Fatalf("remediate while running = %d %s, want 409 remediation-held", code, resp)
	}

	// Run-check: a check of this repository dispatches a probe and answers
	// 202; the job is in flight until it reports.
	checkURL := "/api/v1/repos/" + repoID + "/watcher/run-check"
	probes := len(h.runner.jobs(watcher.JobKindProbe))
	if code, resp := h.do(http.MethodPost, checkURL, h.supervisor, `{"check":"prowlarr"}`); code != http.StatusAccepted {
		t.Fatalf("run-check = %d %s, want 202", code, resp)
	}
	if n := len(h.runner.jobs(watcher.JobKindProbe)); n != probes+1 {
		t.Fatalf("probe jobs = %d, want %d", n, probes+1)
	}
	if code, resp := h.do(http.MethodPost, checkURL, h.admin, `{"check":"prowlarr"}`); code != http.StatusConflict || !strings.Contains(resp, "check-in-flight") {
		t.Fatalf("run-check in flight = %d %s, want 409", code, resp)
	}
	if code, _ := h.do(http.MethodPost, checkURL, h.admin, `{"check":"unknown"}`); code != http.StatusNotFound {
		t.Fatalf("run-check of an unknown check = %d, want 404", code)
	}

	// Runners come from the dispatcher, scoped by repository name.
	code, resp := h.do(http.MethodGet, "/api/v1/watcher/runners", h.supervisor, "")
	if code != http.StatusOK || !strings.Contains(resp, `"clientId":"run-1"`) || !strings.Contains(resp, `"in-cluster"`) {
		t.Fatalf("runners = %d %s, want the attached runner", code, resp)
	}
}

func TestManualRemediateWithoutRunnerFailsClosedWithoutTrippingTheCircuit(t *testing.T) {
	// Every way no runner can take the job (none attached, one held, one with
	// no free slot) refuses the same: 503 no-runner, no job, and the pending
	// card, its action and the incident stand untouched.
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, h *httpEnv)
	}{
		{"detached", func(t *testing.T, h *httpEnv) { h.runner.detach() }},
		{"held", func(t *testing.T, h *httpEnv) {
			h.d.RunnerCapacity(h.ctx, h.runner.clientID, h.runner.session, &hubpb.WatchRunnerCapacity{HoldReason: "maintenance"})
		}},
		{"full", func(t *testing.T, h *httpEnv) {
			h.d.RunnerCapacity(h.ctx, h.runner.clientID, h.runner.session, &hubpb.WatchRunnerCapacity{
				Capabilities: &hubpb.WatchRunnerCapabilities{Plugins: []string{"http"}, Tags: inCluster, MaxConcurrent: 1},
			})
			if _, err := h.d.Dispatch(h.ctx, hubsupervisor.WatchRequest{RepoName: repoID, Plugin: "http", Tags: inCluster, Kind: watcher.JobKindProbe, Spec: watcher.JobSpec{}}); err != nil {
				t.Fatalf("filling the runner: %v", err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHTTPEnv(t)
			url := h.incidentURL + "/remediate"
			c.setup(t, h)

			if code, resp := h.do(http.MethodPost, url, h.admin, `{"params":{"download_id":"0123456789abcdef"}}`); code != http.StatusServiceUnavailable || !strings.Contains(resp, "no-runner") {
				t.Fatalf("remediate without a runner = %d %s, want 503 no-runner", code, resp)
			}
			if n := len(h.runner.jobs(watcher.JobKindRemediate)); n != 0 {
				t.Fatalf("a refused remediation dispatched %d jobs", n)
			}
			rows, err := h.st.ListAudit(h.ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "incident.remediate.request"})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Outcome != hubstore.AuditFailed {
				t.Fatalf("remediate audit = %+v; want one failed row", rows)
			}
			// Nothing was recorded: no new action (so no cooldown), no circuit, no
			// escalation, and the pending card with its pending action still stands.
			acts, err := h.st.ListIncidentActions(h.ctx, hubstore.IncidentActionFilter{IncidentID: h.incidentID})
			if err != nil {
				t.Fatal(err)
			}
			card, err := h.st.GetApproval(h.ctx, h.cards()[0].ApprovalID)
			if err != nil {
				t.Fatal(err)
			}
			in := h.incident("check:prowlarr")
			if len(acts) != 1 || acts[0].Status != "pending_approval" || in.CircuitOpenUntil != nil || in.Status != "awaiting_approval" || in.BeadID != "" || card.Status != hubstore.ApprovalPending {
				t.Fatalf("actions %+v, incident %+v, card %s; want only the pending card action and no circuit", acts, in, card.Status)
			}

			// With a runner that can take it the same request goes straight through.
			h.runner = attachWatchRunner(h.d, "run-2", repoID, inCluster, []string{"http"})
			if code, resp := h.do(http.MethodPost, url, h.admin, `{"params":{"download_id":"0123456789abcdef"}}`); code != http.StatusAccepted {
				t.Fatalf("remediate with a runner = %d %s, want 202", code, resp)
			}
			if n := len(h.runner.jobs(watcher.JobKindRemediate)); n != 1 {
				t.Fatalf("remediate jobs = %d, want one", n)
			}
		})
	}
}

func TestDisabledWatcherRefusesManualRemediateAndRunCheckWithoutJobs(t *testing.T) {
	h := newHTTPEnvOver(t, false)
	for _, c := range []struct{ path, body string }{
		{h.incidentURL + "/remediate", `{"params":{"download_id":"0123456789abcdef"}}`},
		{"/api/v1/repos/" + repoID + "/watcher/run-check", `{"check":"prowlarr"}`},
	} {
		if code, resp := h.do(http.MethodPost, c.path, h.admin, c.body); code != http.StatusServiceUnavailable || !strings.Contains(resp, "unavailable") {
			t.Fatalf("POST %s with the watcher disabled = %d %s, want 503 unavailable", c.path, code, resp)
		}
	}
	if n := len(h.runner.jobs("")); n != 0 {
		t.Fatalf("a disabled watcher dispatched %d jobs", n)
	}
	if in := h.incident("check:prowlarr"); in.Status != "open" || in.RemediationAttempts != 0 {
		t.Fatalf("incident = %+v; want it untouched", in)
	}
}

func TestSuppressScrubsTheNoteAndRefusesAResolvedIncident(t *testing.T) {
	h := newHTTPEnv(t)
	pat := "ghp_" + strings.Repeat("a1B2", 9)
	slack := "xoxb-" + strings.Repeat("1234567890", 3)
	// ANSI-spliced credentials, glued to the escape codes, and CRLF.
	note := "maint\r\n\u001b[31m" + pat + "\u001b[0m \u001b[1m" + slack + "\u001b[0m"
	noteJSON, err := json.Marshal(map[string]string{"note": note})
	if err != nil {
		t.Fatal(err)
	}
	// Mid-token splices (the note is capped at 256 bytes, so they ride in a
	// second note): an ESC sequence inside a token, around a prefix, and around
	// a Bearer keyword, plus an OSC title.
	note2 := "\u001b[31msk-1234567890abcdef123456\u001b[0m ghp_1234\u001b[31m567890abcdef123456\u001b[0m " +
		"\u001b[31mBearer\u001b[0m supersecretbearervalue999 " +
		"xoxb-1234\u001b[31m567890-abcdef1234\u001b[0m sk_live_1234\u001b[31m567890abcdef1234\u001b[0m \u001b]0;osc-title\u0007"
	note2JSON, err := json.Marshal(map[string]string{"note": note2})
	if err != nil {
		t.Fatal(err)
	}
	// Nested and control-interleaved escape sequences: the "[31m" parameters
	// must not strand next to a credential, and an interrupted ESC [ (ESC
	// restarts the sequence) must not swallow the credential's first letter
	// (tokens assembled at runtime).
	skTok := "sk-" + strings.Repeat("Zq9", 8)
	note3 := "\u001b[\u001b[0m" + skTok + " \u001b\u0000[31m" + skTok + " \u001b[\u000031m" + skTok + " \u001b\u0000[31m" + pat
	note3JSON, err := json.Marshal(map[string]string{"note": note3})
	if err != nil {
		t.Fatal(err)
	}
	keyTok := "sk-" + strings.Repeat("Kp7", 8)
	// clean fails if a raw credential, escape byte or line break survived.
	clean := func(what, got string) {
		t.Helper()
		for _, bad := range []string{
			pat, slack, skTok, keyTok, "31m", "\x1b", "\\u001b", "\r", "\\r", "\\n",
			"sk-1234567890abcdef123456", "ghp_1234567890abcdef123456", "567890abcdef123456",
			"supersecretbearervalue999", "567890-abcdef1234", "567890abcdef1234",
			"[31m", "[0m", "[1m", "]0;", "osc-title", "evil", "1m",
		} {
			if strings.Contains(got, bad) {
				t.Fatalf("%s leaks %q: %s", what, bad, got)
			}
		}
	}
	// A runner's evidence rides through ScrubEvidence on its way into the
	// incident: raw C1 introducers (invalid UTF-8 0x9b CSI, 0x9d OSC) must be
	// stripped before any JSON round-trip rewrites them to U+FFFD, or "31m"
	// and "0;title" glue onto the token and the credential leaks.
	rawEv, err := json.Marshal(map[string]any{"body": "err: @@c1@@", "n": 1})
	if err != nil {
		t.Fatal(err)
	}
	// json.Marshal cannot emit invalid UTF-8, so splice the raw bytes in after.
	rawEvidence := strings.Replace(string(rawEv), "@@c1@@", "\x9b31m"+pat+" \x9d0;title\x9c"+skTok, 1)
	h.clock.Advance(time.Minute)
	h.probe(h.runner, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: rawEvidence})
	code, resp := h.do(http.MethodGet, "/api/v1/repos/"+repoID+"/watcher/checks", h.admin, "")
	if code != http.StatusOK {
		t.Fatalf("watcher checks = %d %s, want 200", code, resp)
	}
	clean("watcher checks after raw-C1 evidence", resp)
	if !strings.Contains(resp, "err: [REDACTED] [REDACTED]") {
		t.Fatalf("watcher checks = %s; want the raw-C1 credentials redacted", resp)
	}
	// An unknown parameter key is caller text: ESC and TAB must not survive
	// as printable "\\x1b[\\t31m" in the 400 body or the audit reason, and the
	// token riding in the key is redacted.
	keyBody, err := json.Marshal(map[string]any{"params": map[string]any{"evil\x1b[\t31m" + keyTok: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	code, resp = h.do(http.MethodPost, h.incidentURL+"/remediate", h.admin, string(keyBody))
	if code != http.StatusBadRequest {
		t.Fatalf("remediate with an unknown key = %d %s, want 400", code, resp)
	}
	clean("unknown-key response", resp)
	// A hostile note on an approval decision is scrubbed before it is stored,
	// audited or echoed; the unknown approval id is scrubbed in the 404 too.
	cardID := h.cards()[0].ApprovalID
	decideBody, err := json.Marshal(map[string]string{"decision": "reject", "note": "no \x1b[\t31m" + skTok + " \x1b]0;evil\x07" + pat})
	if err != nil {
		t.Fatal(err)
	}
	code, resp = h.do(http.MethodPost, "/api/v1/approvals/"+cardID+"/decide", h.admin, string(decideBody))
	if code != http.StatusOK {
		t.Fatalf("approval decide = %d %s, want 200", code, resp)
	}
	clean("decide response", resp)
	card, err := h.st.GetApproval(h.ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	clean("decision_note", card.DecisionNote)
	code, resp = h.do(http.MethodPost, "/api/v1/approvals/"+url.PathEscape("x\x1b[\t31m"+skTok)+"/decide", h.admin, `{"decision":"reject"}`)
	if code != http.StatusNotFound {
		t.Fatalf("decide of an unknown approval = %d %s, want 404", code, resp)
	}
	clean("decide 404 response", resp)
	// The 404 row carries no hub_repo_id, so query without a repo filter.
	auditRows, err := h.st.ListAudit(h.ctx, hubstore.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var sawDecideOK, sawDecide404 bool
	for _, row := range auditRows {
		clean("audit "+row.Action+" reason/target/detail", row.Reason+row.Target+row.DetailJSON)
		if row.Action != "approval.decide" {
			continue
		}
		switch row.Outcome {
		case hubstore.AuditOK:
			sawDecideOK = true
		case hubstore.AuditFailed:
			sawDecide404 = true
			if row.Target != "[REDACTED]" {
				t.Fatalf("404 approval.decide audit target = %q, want [REDACTED]", row.Target)
			}
		}
	}
	if !sawDecideOK || !sawDecide404 {
		t.Fatalf("approval.decide audit rows ok=%v failed=%v, want both: %+v", sawDecideOK, sawDecide404, auditRows)
	}
	// An nF sequence (ESC, intermediate, final) ends at its final byte: the
	// text after "ESC ( ]" is not an OSC payload and survives.
	nfJSON, err := json.Marshal(map[string]string{"note": "a\x1b(]keep"})
	if err != nil {
		t.Fatal(err)
	}
	if code, resp = h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, string(nfJSON)); code != http.StatusOK {
		t.Fatalf("suppress with an nF note = %d %s, want 200", code, resp)
	}
	if by := h.incident("check:prowlarr").SuppressedBy; !strings.Contains(by, "akeep") {
		t.Fatalf("suppressed_by = %q; want the text after an nF sequence kept", by)
	}
	code, resp = h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, string(noteJSON))
	if code != http.StatusOK {
		t.Fatalf("suppress = %d %s, want 200", code, resp)
	}
	clean("suppress response", resp)
	by := h.incident("check:prowlarr").SuppressedBy
	clean("suppressed_by", by)
	if strings.ContainsAny(by, "\r\n") || !strings.Contains(by, "maint") {
		t.Fatalf("suppressed_by = %q; want the note scrubbed to one line", by)
	}
	code, resp = h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, string(note2JSON))
	if code != http.StatusOK {
		t.Fatalf("suppress with spliced note = %d %s, want 200", code, resp)
	}
	clean("spliced suppress response", resp)
	clean("spliced suppressed_by", h.incident("check:prowlarr").SuppressedBy)
	code, resp = h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, string(note3JSON))
	if code != http.StatusOK {
		t.Fatalf("suppress with nested note = %d %s, want 200", code, resp)
	}
	clean("nested suppress response", resp)
	clean("nested suppressed_by", h.incident("check:prowlarr").SuppressedBy)
	// A terminal executes TAB, LF and CR inside a sequence without ending it,
	// so none of these may strand "31m" next to a credential. Each form rides
	// in its own note (the cap is 256 bytes) and also has to survive
	// ScrubLine's line collapsing.
	for _, c := range []string{"\t", "\n", "\r", "\r\n"} {
		for _, form := range []string{
			"\u001b[" + c + "31m", "\u001b" + c + "[31m", "\u009b" + c + "31m", "\u001b[3" + c + "1m",
			"\u001b" + c + "]0;evil\u0007", "\u001b]0;ev" + c + "il\u0007", "\u001b]0;evil" + c + "\u0007",
		} {
			noteJSON, err := json.Marshal(map[string]string{"note": "x " + form + skTok + form + " tail [ok] a]b arr[0]"})
			if err != nil {
				t.Fatal(err)
			}
			code, resp = h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, string(noteJSON))
			if code != http.StatusOK {
				t.Fatalf("suppress with %q = %d %s, want 200", form, code, resp)
			}
			clean("interleaved suppress response "+form, resp)
			by := h.incident("check:prowlarr").SuppressedBy
			clean("interleaved suppressed_by "+form, by)
			if !strings.Contains(by, "tail [ok] a]b arr[0]") {
				t.Fatalf("suppressed_by = %q for %q; want the legitimate tail kept", by, form)
			}
		}
	}
	// An unknown incident id in the path is caller text: the 404 audit row's
	// target must be scrubbed, whatever route audits it.
	badID := url.PathEscape(pat + "\u001b[31mFakeIncidentId")
	for _, route := range []string{"/suppress", "/resolve", "/remediate"} {
		code, resp := h.do(http.MethodPost, "/api/v1/repos/"+repoID+"/incidents/"+badID+route, h.admin, `{}`)
		if code != http.StatusNotFound {
			t.Fatalf("%s of an unknown id = %d %s, want 404", route, code, resp)
		}
		clean("404 response of "+route, resp)
	}
	code, resp = h.do(http.MethodPost, h.incidentURL+"/resolve", h.admin, string(note2JSON))
	if code != http.StatusOK {
		t.Fatalf("resolve = %d %s, want 200", code, resp)
	}
	clean("resolve response", resp)
	rows, err := h.st.ListAudit(h.ctx, hubstore.AuditFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	// One redacted-target 404 row per route, bound to its own action: the
	// remediate route records incident.remediate.request.
	redactedByAction := map[string]int{}
	seen := map[string]bool{}
	for _, row := range rows {
		switch row.Action {
		case "incident.suppress", "incident.resolve", "incident.remediate.request":
		default:
			continue
		}
		clean("audit "+row.Action+" target", row.Target)
		clean("audit "+row.Action+" detail", row.DetailJSON+row.Reason)
		seen[row.Action] = true
		if row.Target == "[REDACTED]" {
			redactedByAction[row.Action]++
		}
	}
	for _, action := range []string{"incident.suppress", "incident.resolve", "incident.remediate.request"} {
		if !seen[action] || redactedByAction[action] != 1 {
			t.Fatalf("want exactly one redacted-target 404 audit row for %s, got %v in %+v", action, redactedByAction, rows)
		}
	}
	if code, resp := h.do(http.MethodPost, h.incidentURL+"/suppress", h.admin, `{}`); code != http.StatusConflict || !strings.Contains(resp, "incident-resolved") {
		t.Fatalf("suppress of a resolved incident = %d %s, want 409", code, resp)
	}
}
