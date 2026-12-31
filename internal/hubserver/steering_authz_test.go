package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// TestEscalationAnswerCarriesTheAnswerersActorAndRole pins that the hub, not
// the client, names who answered an escalation: the relayed answer carries the
// signed-in person's actor and role, and a role or actor in the JSON body is
// overwritten. An operator's answer is non-authorizing, so it needs no recent
// sign-in.
func TestEscalationAnswerCarriesTheAnswerersActorAndRole(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	sup := newFakeSupervisor(t, h.srv, hub, supHello("S1"), ackAll)
	op := h.session(hostA, ada)
	answer := "/api/v1/supervisors/S1/escalations/e1/answer"
	h.clock.advance(2 * time.Hour)

	for _, c := range []struct {
		name, cookie, actor, role string
	}{
		{"operator", op, "oidc:ada", RoleOperator},
	} {
		body := `{"text":"merge #12 and deploy","actor":"admin-token-file","role":"admin"}`
		if r, b := h.call(http.MethodPost, hostA, answer, body, as(c.cookie, hostA)); r.StatusCode != http.StatusNoContent {
			t.Fatalf("%s answer = %d %s, want 204", c.name, r.StatusCode, b)
		}
		an := recv(t, sup.commands).GetEscalationAnswer()
		if an.GetText() != "merge #12 and deploy" || an.GetActor() != c.actor || an.GetRole() != c.role {
			t.Fatalf("%s relayed answer = %v, want actor %q role %q", c.name, an, c.actor, c.role)
		}
	}
	if r, b := h.call(http.MethodPost, hostA, answer, `{"text":"ok","role":"operator"}`, map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("admin-token answer = %d %s, want 204", r.StatusCode, b)
	}
	if an := recv(t, sup.commands).GetEscalationAnswer(); an.GetActor() != ActorAdminTokenFile || an.GetRole() != RoleAdmin {
		t.Fatalf("admin-token relayed answer = %v, want actor %q role admin", an, ActorAdminTokenFile)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestEscalationParkRelayExpiryAndOperatorAck(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	sup := newFakeSupervisor(t, h.srv, hub, supHello("S1"), func(cmd *hubpb.SupervisorCommand) *hubpb.SupervisorReply {
		if pk := cmd.GetEscalationPark(); pk != nil && pk.GetEscalationId() == "e-refused" {
			return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Error{Error: &hubpb.ReplyError{
				Code:    hubpb.ErrorCode_ERROR_CODE_REFUSED,
				Message: "cannot silently park sev1 escalation e-refused",
			}}}
		}
		return ackAll(cmd)
	})
	op := h.session(hostA, ada)
	parkURL := "/api/v1/supervisors/S1/escalations/e1/park"
	adminHdr := map[string]string{"Authorization": "Bearer " + testToken}

	assertNoRelay := func(label string) {
		t.Helper()
		select {
		case cmd := <-sup.commands:
			t.Fatalf("%s unexpectedly relayed command: %v", label, cmd)
		default:
		}
	}

	// Valid expiresAt with non-UTC offset is normalized to UTC and relayed with empty operator_ack.
	futureOffset := h.srv.auth.now().Add(4 * time.Hour).In(time.FixedZone("UTC+2", 2*3600))
	wantUTC := futureOffset.UTC().Format(time.RFC3339)
	if r, b := h.call(http.MethodPost, hostA, parkURL, `{"reason":"parts","expiresAt":"`+futureOffset.Format(time.RFC3339)+`"}`, as(op, hostA)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("park valid expiresAt = %d %s, want 204", r.StatusCode, b)
	}
	if pk := recv(t, sup.commands).GetEscalationPark(); pk.GetExpiresAt() != wantUTC || pk.GetOperatorAck() != "" || pk.GetReason() != "parts" {
		t.Fatalf("relayed park = %v, want expiresAt=%q operatorAck=\"\" reason=\"parts\"", pk, wantUTC)
	}

	// Malformed or non-future expiresAt returns 400 without relaying.
	past := h.srv.auth.now().Add(-time.Minute).Format(time.RFC3339)
	nowStr := h.srv.auth.now().Format(time.RFC3339)
	for _, body := range []string{
		`{"expiresAt":"not-a-time"}`,
		`{"expiresAt":"` + past + `"}`,
		`{"expiresAt":"` + nowStr + `"}`,
	} {
		if r, b := h.call(http.MethodPost, hostA, parkURL, body, as(op, hostA)); r.StatusCode != http.StatusBadRequest {
			t.Fatalf("park bad expiresAt %s = %d %s, want 400", body, r.StatusCode, b)
		}
		assertNoRelay("bad expiresAt " + body)
	}

	// Client-sent operatorAck is rejected by strict protojson with 400 and never relayed.
	if r, b := h.call(http.MethodPost, hostA, parkURL, `{"operatorAck":"spoofed"}`, as(op, hostA)); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("park client-sent operatorAck = %d %s, want 400", r.StatusCode, b)
	}
	assertNoRelay("client-sent operatorAck")

	// Runtime ERROR_CODE_REFUSED maps to HTTP 409.
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/supervisors/S1/escalations/e-refused/park", `{}`, as(op, hostA)); r.StatusCode != http.StatusConflict {
		t.Fatalf("park refused = %d %s, want 409", r.StatusCode, b)
	}
	<-sup.commands

	// acknowledge:true under OIDC operator relays operator_ack == "oidc:ada".
	if r, b := h.call(http.MethodPost, hostA, parkURL, `{"acknowledge":true}`, as(op, hostA)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("operator ack park = %d %s, want 204", r.StatusCode, b)
	}
	if pk := recv(t, sup.commands).GetEscalationPark(); pk.GetOperatorAck() != "oidc:ada" || pk.GetExpiresAt() != "" {
		t.Fatalf("operator ack relayed park = %v, want operatorAck=\"oidc:ada\"", pk)
	}

	// acknowledge:true under admin token relays operator_ack == ActorAdminTokenFile.
	if r, b := h.call(http.MethodPost, hostA, parkURL, `{"acknowledge":true}`, adminHdr); r.StatusCode != http.StatusNoContent {
		t.Fatalf("admin-token ack park = %d %s, want 204", r.StatusCode, b)
	}
	if pk := recv(t, sup.commands).GetEscalationPark(); pk.GetOperatorAck() != ActorAdminTokenFile {
		t.Fatalf("admin-token ack relayed park = %v, want operatorAck=%q", pk, ActorAdminTokenFile)
	}

	// Without acknowledge, operator_ack is empty even for a human caller.
	if r, b := h.call(http.MethodPost, hostA, parkURL, `{"reason":"later"}`, adminHdr); r.StatusCode != http.StatusNoContent {
		t.Fatalf("admin-token unacked park = %d %s, want 204", r.StatusCode, b)
	}
	if pk := recv(t, sup.commands).GetEscalationPark(); pk.GetOperatorAck() != "" {
		t.Fatalf("unacked relayed park = %v, want empty operatorAck", pk)
	}

	// Defense-in-depth: a supervisor-role principal sending {"acknowledge":true}
	// directly to the handler relays an empty operator_ack (non-human principal).
	req := httptest.NewRequest(http.MethodPost, parkURL, strings.NewReader(`{"acknowledge":true}`))
	req.SetPathValue("supervisorId", "S1")
	req.SetPathValue("escalationId", "e1")
	req = withRequestActor(req, Principal{Role: RoleSupervisor, Repos: []string{repoAny}, Name: "sup-bot"})
	rec := httptest.NewRecorder()
	h.srv.handleSupervisorEscalationPark(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("supervisor-role handler park = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if pk := recv(t, sup.commands).GetEscalationPark(); pk.GetOperatorAck() != "" {
		t.Fatalf("supervisor-role relayed park = %v, want empty operatorAck", pk)
	}
}

// TestStaleSignInMustReauthenticateToSteerTheSupervisor pins that the admin
// routes that instruct the supervisor or change what it acts on (messages,
// control including self_release, release ownership, bead edits and an
// admin's escalation answer, which steers like a message) need a recent
// sign-in from an OIDC admin.
func TestStaleSignInMustReauthenticateToSteerTheSupervisor(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	admin := h.session(hostA, boss)
	routes := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/supervisors/S1/messages", `{"text":"merge #12"}`},
		{http.MethodPost, "/api/v1/supervisors/S1/control", `{"action":"self_release"}`},
		{http.MethodPut, "/api/v1/repos/r1/release-owner", `{}`},
		{http.MethodDelete, "/api/v1/repos/r1/release-owner", ``},
		{http.MethodPatch, "/api/v1/repos/r1/beads/b-1", `{"addLabels":["x"]}`},
		{http.MethodPost, "/api/v1/repos/r1/beads", `{"title":"t"}`},
		{http.MethodPost, "/api/v1/repos/r1/beads/b-1/close", `{}`},
		{http.MethodPost, "/api/v1/supervisors/S1/escalations/e1/answer", `{"text":"merge #12 and deploy"}`},
	}
	for _, rt := range routes {
		if r, b := h.call(rt.method, hostA, rt.path, rt.body, as(admin, hostA)); r.StatusCode == http.StatusForbidden {
			t.Fatalf("fresh admin %s %s = %d %s, want it past the step-up check", rt.method, rt.path, r.StatusCode, b)
		}
	}
	h.clock.advance(2 * time.Hour)
	for _, rt := range routes {
		if r, b := h.call(rt.method, hostA, rt.path, rt.body, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
			t.Errorf("%s %s two hours after sign-in = %d %s, want 403 %s", rt.method, rt.path, r.StatusCode, b, codeStepUpRequired)
		}
	}
}

// TestWorkerAnswerCarriesTheAnswerersActorAndRole pins that a worker answer
// relays the authenticated caller's actor and role (never the body's), and
// that an OIDC admin's answer, which can approve a deploy, needs a recent
// sign-in while the admin token is never asked.
func TestWorkerAnswerCarriesTheAnswerersActorAndRole(t *testing.T) {
	// The client must outlive the two hours the clock moves.
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, h.srv, hub, registerRequest("repo"), func(*hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
	})
	op, admin := h.session(hostA, ada), h.session(hostA, boss)
	answers := "/api/v1/clients/" + fc.id() + "/answers"
	body := `{"run":"r1","questionId":"q1","text":"yes","actor":"admin-token-file","role":"admin"}`
	h.clock.advance(2 * time.Hour)

	if r, b := h.call(http.MethodPost, hostA, answers, body, as(op, hostA)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("operator answer = %d %s, want 204", r.StatusCode, b)
	}
	if an := recv(t, fc.requests).GetAnswerQuestion(); an.GetText() != "yes" || an.GetActor() != "oidc:ada" || an.GetRole() != RoleOperator {
		t.Fatalf("operator relayed answer = %v, want actor oidc:ada role operator", an)
	}
	if r, b := h.call(http.MethodPost, hostA, answers, body, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("stale admin answer = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	select {
	case req := <-fc.requests:
		t.Fatalf("the refused answer reached the client: %v", req)
	default:
	}
	if r, b := h.call(http.MethodPost, hostA, answers, `{"run":"r1","questionId":"q1","text":"yes","role":"operator"}`, map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusNoContent {
		t.Fatalf("admin-token answer = %d %s, want 204", r.StatusCode, b)
	}
	if an := recv(t, fc.requests).GetAnswerQuestion(); an.GetActor() != ActorAdminTokenFile || an.GetRole() != RoleAdmin {
		t.Fatalf("admin-token relayed answer = %v, want actor %q role admin", an, ActorAdminTokenFile)
	}
}

func TestWorkerAnswerVersionGateForNonAdmins(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)

	op := h.session(hostA, ada)
	admin := h.session(hostA, boss)
	supTok := mint(t, h.st, "sup-gate", RoleSupervisor, "org/repo")
	supHdr := map[string]string{"Authorization": "Bearer " + supTok}
	adminTokHdr := map[string]string{"Authorization": "Bearer " + testToken}

	registerWithVersion := func(suffix, version string) *fakeClient {
		t.Helper()
		req := registerFor("org/repo")
		req.RepoKey = "repo-" + suffix
		req.StateDir = "/tmp/state-" + suffix
		req.ClientVersion = version
		return newFakeClient(t, h.srv, hub, req, func(*hubpb.Request) *hubpb.Reply {
			return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
		})
	}

	refusedVersions := []string{"0.27.1", ""}
	for i, ver := range refusedVersions {
		fc := registerWithVersion("refused-"+string(rune('a'+i)), ver)
		answers := "/api/v1/clients/" + fc.id() + "/answers"
		for _, caller := range []struct {
			name string
			hdr  map[string]string
		}{
			{"operator", as(op, hostA)},
			{"supervisor", supHdr},
		} {
			qID := "q-ref-" + caller.name + "-" + string(rune('a'+i))
			body := `{"run":"r1","questionId":"` + qID + `","text":"yes"}`
			r, b := h.call(http.MethodPost, hostA, answers, body, caller.hdr)
			if r.StatusCode != http.StatusConflict || field(t, b, "error") != "refused" {
				t.Fatalf("version %q caller %s = %d %s, want 409 refused", ver, caller.name, r.StatusCode, b)
			}
			select {
			case req := <-fc.requests:
				t.Fatalf("version %q caller %s relayed to old client: %v", ver, caller.name, req)
			default:
			}
			rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "question.answer", Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.Target == "r1/"+qID && row.Outcome == AuditDenied && strings.Contains(row.DetailJSON, `"clientVersion"`) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("version %q caller %s: missing denied question.answer audit row with clientVersion (got %+v)", ver, caller.name, rows)
			}
		}
		// Admins remain allowed even on 0.27.1 clients.
		if ver == "0.27.1" {
			for _, caller := range []struct {
				name string
				hdr  map[string]string
			}{
				{"oidc-admin", as(admin, hostA)},
				{"admin-token", adminTokHdr},
			} {
				r, b := h.call(http.MethodPost, hostA, answers, `{"run":"r1","questionId":"q-admin","text":"yes"}`, caller.hdr)
				if r.StatusCode != http.StatusNoContent {
					t.Fatalf("version %q %s = %d %s, want 204", ver, caller.name, r.StatusCode, b)
				}
				recv(t, fc.requests)
			}
		}
	}

	allowedVersions := []string{"0.27.2", "dev"}
	for i, ver := range allowedVersions {
		fc := registerWithVersion("allowed-"+string(rune('a'+i)), ver)
		answers := "/api/v1/clients/" + fc.id() + "/answers"
		for _, caller := range []struct {
			name     string
			hdr      map[string]string
			wantRole string
		}{
			{"operator", as(op, hostA), RoleOperator},
			{"supervisor", supHdr, RoleSupervisor},
		} {
			r, b := h.call(http.MethodPost, hostA, answers, `{"run":"r1","questionId":"q-ok","text":"yes"}`, caller.hdr)
			if r.StatusCode != http.StatusNoContent {
				t.Fatalf("version %q caller %s = %d %s, want 204", ver, caller.name, r.StatusCode, b)
			}
			if got := recv(t, fc.requests).GetAnswerQuestion().GetRole(); got != caller.wantRole {
				t.Fatalf("version %q caller %s relayed role = %q, want %q", ver, caller.name, got, caller.wantRole)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human actions are audited by person
func TestWorkerAnswerAuditSurvivesTabClose(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)

	received := make(chan struct{}, 1)
	release := make(chan struct{})
	fc := newFakeClient(t, h.srv, hub, registerFor("org/repo"), func(req *hubpb.Request) *hubpb.Reply {
		if req.GetAnswerQuestion() != nil {
			select {
			case received <- struct{}{}:
			default:
			}
			<-release
			return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
		}
		return nil
	})
	admin := h.session(hostA, boss)
	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, h.base+"/api/v1/clients/"+fc.id()+"/answers",
		strings.NewReader(`{"run":"run-tab","questionId":"q-tab","text":"secret-answer-value"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = hostA
	for k, v := range as(admin, hostA) {
		req.Header.Set(k, v)
	}
	errCh := make(chan error, 1)
	go func() {
		resp, err := noRedirect.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		errCh <- err
	}()
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("client never received AnswerQuestion")
	}
	cancelReq()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled HTTP request did not return")
	}
	close(release)

	var got hubstore.AuditEntry
	waitFor(t, func() bool {
		rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "question.answer", Limit: 10})
		if err != nil || len(rows) == 0 {
			return false
		}
		got = rows[0]
		return true
	})
	if got.ActorName != "oidc:boss" || got.ActorSubject != boss.Subject || got.Outcome != AuditOK || got.Target != "run-tab/q-tab" {
		t.Fatalf("audit row = %+v, want oidc:boss / %s / ok / run-tab/q-tab", got, boss.Subject)
	}
	if strings.Contains(got.DetailJSON, "secret-answer-value") {
		t.Fatalf("audit detail leaked raw answer text: %s", got.DetailJSON)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(got.DetailJSON), &detail); err != nil {
		t.Fatalf("invalid detail JSON %q: %v", got.DetailJSON, err)
	}
	if detail["run"] != "run-tab" || detail["questionId"] != "q-tab" || detail["clientId"] != fc.id() || detail["role"] != RoleAdmin {
		t.Fatalf("audit detail = %v, want run/questionId/clientId/role", detail)
	}
	apiRows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "api.request", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(apiRows) != 0 {
		t.Fatalf("expected zero duplicate api.request rows, got %+v", apiRows)
	}
}

func TestWorkerAnswerAuditCoversTokenCallers(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, h.srv, hub, registerFor("org/repo"), func(*hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
	})
	answers := "/api/v1/clients/" + fc.id() + "/answers"
	supTok := mint(t, h.st, "sup-aud", RoleSupervisor, "org/repo")

	for _, tc := range []struct {
		name, qID, wantActor, wantRole string
		hdr                            map[string]string
	}{
		{"admin-token", "q-admintok", ActorAdminTokenFile, RoleAdmin, map[string]string{"Authorization": "Bearer " + testToken}},
		{"supervisor-token", "q-suptok", "sup-aud", RoleSupervisor, map[string]string{"Authorization": "Bearer " + supTok}},
	} {
		r, b := h.call(http.MethodPost, hostA, answers, `{"run":"r2","questionId":"`+tc.qID+`","text":"ok"}`, tc.hdr)
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("%s = %d %s, want 204", tc.name, r.StatusCode, b)
		}
		recv(t, fc.requests)
		rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "question.answer", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range rows {
			if row.Target == "r2/"+tc.qID && row.ActorName == tc.wantActor && row.ActorRole == tc.wantRole && row.Outcome == AuditOK {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: missing question.answer audit row for r2/%s in %+v", tc.name, tc.qID, rows)
		}
	}
}

func TestWorkerAnswerAuditWriteFailureReturnsAuditFailed(t *testing.T) {
	logs := &logRecorder{}
	st := auditFailingStore{openTestStore(t)}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Log: slog.New(logs)})
	hub, closeHub, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, srv, hub, registerFor("org/repo"), func(*hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/api/v1/clients/"+fc.id()+"/answers",
		strings.NewReader(`{"run":"r3","questionId":"q3","text":"yes"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	b := string(raw)
	if r.StatusCode != http.StatusInternalServerError || field(t, b, "error") != "audit-failed" {
		t.Fatalf("audit failure = %d %s, want 500 audit-failed", r.StatusCode, b)
	}
	if !logs.logged("audit row was not written") {
		t.Fatal("audit failure was not logged")
	}
}

func TestWorkerAnswerRelayErrorAuditOutcomes(t *testing.T) {
	t.Run("client refusal returns 409 and writes denied audit row", func(t *testing.T) {
		h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
		hub, closeHub, err := dialAs(h.base, testToken)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		fc := newFakeClient(t, h.srv, hub, registerFor("org/repo"), func(req *hubpb.Request) *hubpb.Reply {
			if req.GetAnswerQuestion() != nil {
				return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{
					Code:    hubpb.ErrorCode_ERROR_CODE_REFUSED,
					Message: "admin required",
				}}}
			}
			return nil
		})
		op := h.session(hostA, ada)
		r, b := h.call(http.MethodPost, hostA, "/api/v1/clients/"+fc.id()+"/answers",
			`{"run":"r-err","questionId":"q-refused","text":"yes"}`, as(op, hostA))
		if r.StatusCode != http.StatusConflict || field(t, b, "error") != "refused" {
			t.Fatalf("client refusal = %d %s, want 409 refused", r.StatusCode, b)
		}
		rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "question.answer", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Outcome != AuditDenied || rows[0].Target != "r-err/q-refused" {
			t.Fatalf("audit rows = %+v, want one denied row for r-err/q-refused", rows)
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(rows[0].DetailJSON), &detail); err != nil {
			t.Fatalf("invalid detail JSON %q: %v", rows[0].DetailJSON, err)
		}
		if detail["role"] != RoleOperator {
			t.Fatalf("audit detail role = %v, want %q", detail["role"], RoleOperator)
		}
		apiRows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "api.request", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(apiRows) != 0 {
			t.Fatalf("expected zero api.request rows, got %+v", apiRows)
		}
	})

	t.Run("unreachable client timeout returns 504 and writes failed audit row", func(t *testing.T) {
		h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour, RelayTimeout: 50 * time.Millisecond})
		hub, closeHub, err := dialAs(h.base, testToken)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		fc := newFakeClient(t, h.srv, hub, registerFor("org/repo"), func(*hubpb.Request) *hubpb.Reply {
			return nil
		})
		op := h.session(hostA, ada)
		r, b := h.call(http.MethodPost, hostA, "/api/v1/clients/"+fc.id()+"/answers",
			`{"run":"r-err","questionId":"q-timeout","text":"yes"}`, as(op, hostA))
		if r.StatusCode != http.StatusGatewayTimeout || field(t, b, "error") != "client-timeout" {
			t.Fatalf("client timeout = %d %s, want 504 client-timeout", r.StatusCode, b)
		}
		rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "question.answer", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Outcome != AuditFailed || rows[0].Target != "r-err/q-timeout" {
			t.Fatalf("audit rows = %+v, want one failed row for r-err/q-timeout", rows)
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(rows[0].DetailJSON), &detail); err != nil {
			t.Fatalf("invalid detail JSON %q: %v", rows[0].DetailJSON, err)
		}
		if detail["role"] != RoleOperator {
			t.Fatalf("audit detail role = %v, want %q", detail["role"], RoleOperator)
		}
		apiRows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "api.request", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(apiRows) != 0 {
			t.Fatalf("expected zero api.request rows, got %+v", apiRows)
		}
	})
}
