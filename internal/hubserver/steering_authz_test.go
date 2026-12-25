package hubserver

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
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
