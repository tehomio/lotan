package hubserver

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestEscalationAnswerCarriesTheAnswerersActorAndRole pins that the hub, not
// the client, names who answered an escalation: the relayed answer carries the
// signed-in person's actor and role, and a role or actor in the JSON body is
// overwritten.
func TestEscalationAnswerCarriesTheAnswerersActorAndRole(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	sup := newFakeSupervisor(t, h.srv, hub, supHello("S1"), ackAll)
	op := h.session(hostA, ada)
	admin := h.session(hostA, boss)
	answer := "/api/v1/supervisors/S1/escalations/e1/answer"

	for _, c := range []struct {
		name, cookie, actor, role string
	}{
		{"operator", op, "oidc:ada", RoleOperator},
		{"admin", admin, "oidc:boss", RoleAdmin},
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
// control including self_release, release ownership and bead label edits)
// need a recent sign-in from an OIDC admin; the admin token is never asked.
func TestStaleSignInMustReauthenticateToSteerTheSupervisor(t *testing.T) {
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	admin := h.session(hostA, boss)
	routes := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/supervisors/S1/messages", `{"text":"merge #12"}`},
		{http.MethodPost, "/api/v1/supervisors/S1/control", `{"action":"self_release"}`},
		{http.MethodPut, "/api/v1/repos/r1/release-owner", `{}`},
		{http.MethodDelete, "/api/v1/repos/r1/release-owner", ``},
		{http.MethodPatch, "/api/v1/repos/r1/beads/b-1", `{"addLabels":["x"]}`},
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
		if r, b := h.call(rt.method, hostA, rt.path, rt.body, map[string]string{"Authorization": "Bearer " + testToken, "Content-Type": "application/json"}); r.StatusCode == http.StatusForbidden {
			t.Errorf("admin-token %s %s = %d %s, want no step-up", rt.method, rt.path, r.StatusCode, b)
		}
	}
}
