package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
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

	refusedVersions := []string{"0.27.0", "v0.27.0", "", "0.27.1-nightly.20261224000000.abc1234"}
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
		// Admins remain allowed even on 0.27.0 clients.
		if ver == "0.27.0" {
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

	allowedVersions := []string{"0.27.1", "v0.27.1", "dev"}
	for i, ver := range allowedVersions {
		fc := registerWithVersion("allowed-"+string(rune('a'+i)), ver)
		answers := "/api/v1/clients/" + fc.id() + "/answers"
		for _, caller := range []struct {
			name string
			hdr  map[string]string
		}{
			{"operator", as(op, hostA)},
			{"supervisor", supHdr},
		} {
			r, b := h.call(http.MethodPost, hostA, answers, `{"run":"r1","questionId":"q-ok","text":"yes"}`, caller.hdr)
			if r.StatusCode != http.StatusNoContent {
				t.Fatalf("version %q caller %s = %d %s, want 204", ver, caller.name, r.StatusCode, b)
			}
			recv(t, fc.requests)
		}
	}
}

type failingAuditStore struct {
	hubstore.Store
	err error
}

func (s *failingAuditStore) AppendAudit(context.Context, hubstore.AuditEntry) (hubstore.AuditEntry, error) {
	return hubstore.AuditEntry{}, s.err
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human actions are audited by person
func TestWorkerAnswerAuditSurvivesTabCloseAndCoversAllCallers(t *testing.T) {
	// 1. Mid-flight tab close (request context canceled after client receives
	// AnswerQuestion) still writes one question.answer row and no api.request row.
	t.Run("tab close keeps audit row", func(t *testing.T) {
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
	})

	// 2. Admin-token and supervisor-token answers also write question.answer rows.
	t.Run("admin token and supervisor token audited", func(t *testing.T) {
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
	})

	// 3. Audit write failure after client ack returns 500 audit-failed (not refused) and logs Error.
	t.Run("audit write failure returns 500 audit-failed", func(t *testing.T) {
		logs := &logRecorder{}
		st := &failingAuditStore{Store: openTestStore(t), err: errors.New("audit disk full")}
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
		if !strings.Contains(b, "the action was applied but its audit row could not be written") {
			t.Fatalf("audit failure body = %s, want standard message", b)
		}
		if !logs.logged("audit row was not written") {
			t.Fatal("audit failure was not logged")
		}
	})

	// 4. Store-less hub (Store: nil) still returns 204.
	t.Run("storeless hub returns 204", func(t *testing.T) {
		srv, base := startServer(t, Options{AuthToken: testToken})
		hub, closeHub, err := dialAs(base, testToken)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		fc := newFakeClient(t, srv, hub, registerFor("org/repo"), func(*hubpb.Request) *hubpb.Reply {
			return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
		})
		r := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/clients/"+fc.id()+"/answers",
			`{"run":"r4","questionId":"q4","text":"yes"}`, map[string]string{"Authorization": "Bearer " + testToken})
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("storeless answer = %d, want 204", r.StatusCode)
		}
	})
}
