package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorrun"
)

// seedTriage writes a triaging escalation and a question in triage into the
// runtime state under home, as a running supervisor would have, and returns
// their ids.
func seedTriage(t *testing.T, home string, deadline time.Time) (escalationID, questionID string) {
	t.Helper()
	escalationID, questionID = "esc-aaaaaaaaaaaa", "q-1"
	_, err := supervisorrun.NewStore(home).Update(func(s *supervisorrun.RuntimeState) {
		s.Escalations = append(s.Escalations, supervisorrun.EscalationRecord{
			ID: escalationID, Kind: "non-transient-exhaustion", Summary: "stuck", Disposition: supervisorrun.EscalationDispositionTriaging,
			TriageDeadlineAt: deadline,
		})
		s.PromptPanes = map[string]supervisorrun.PromptPaneRecord{"question:q-1": {
			Key: "question:q-1", Kind: "question", QuestionID: questionID, TriageStartedAt: deadline.Add(-time.Minute), TriageDeadlineAt: deadline,
		}}
	})
	if err != nil {
		t.Fatal(err)
	}
	return escalationID, questionID
}

// triageHome is a private HOME holding the given user-global config body, with
// the repo-selecting environment cleared and git stubbed to "not in a work
// tree", so the verb resolves the user scope whatever the ambient environment.
func triageHome(t *testing.T, body string) string {
	t.Helper()
	home := alertsHome(t, body)
	stubGit(t, "", false)
	return home
}

type triageDoc struct {
	Schema     string    `json:"schema"`
	Verb       string    `json:"verb"`
	ID         string    `json:"id"`
	Target     string    `json:"target"`
	DeadlineAt time.Time `json:"deadline_at"`
	Extended   bool      `json:"triage_extended"`
}

// TestSupervisorTriageExtendExtendsOnceThenRefuses drives the verb through the
// command entry point against a private HOME: the first call moves the
// deadline by triage_extend_seconds, the second exits 1 and moves nothing.
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Local supervisor triage extension and escalation promotion CLI controls
func TestSupervisorTriageExtendExtendsOnceThenRefuses(t *testing.T) {
	home := triageHome(t, "")
	deadline := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	escID, qID := seedTriage(t, home, deadline)

	for _, tc := range []struct{ id, target string }{{escID, "escalation"}, {qID, "question"}} {
		code, out, errOut := runCapture(t, "supervisor", "triage", "extend", "--json", tc.id)
		if code != exitOK || errOut != "" {
			t.Fatalf("extend %s = %d stderr=%q", tc.id, code, errOut)
		}
		var doc triageDoc
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("extend JSON: %v (%q)", err, out)
		}
		if doc.Schema != "lotan.supervisor.triage/v1" || doc.Verb != "extend" || doc.ID != tc.id || doc.Target != tc.target || !doc.Extended {
			t.Fatalf("document = %+v", doc)
		}
		if want := deadline.Add(180 * time.Second); !doc.DeadlineAt.Equal(want) {
			t.Fatalf("deadline = %s, want the default triage_extend_seconds (180s) past %s", doc.DeadlineAt, deadline)
		}

		code, out, errOut = runCapture(t, "supervisor", "triage", "extend", tc.id)
		if code != exitTickFailed || out != "" || !strings.Contains(errOut, "already extended") {
			t.Fatalf("second extend %s = %d out=%q stderr=%q, want exit 1 naming the prior extension", tc.id, code, out, errOut)
		}
	}
	st, err := supervisorrun.NewStore(home).Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Escalations[0].TriageDeadlineAt; !got.Equal(deadline.Add(180 * time.Second)) {
		t.Fatalf("a refused second extend moved the deadline to %s", got)
	}
}

func TestSupervisorTriageExtendHonoursTheConfiguredExtension(t *testing.T) {
	home := triageHome(t, "[supervisor.runtime]\ntriage_extend_seconds = 60\n")
	deadline := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	escID, _ := seedTriage(t, home, deadline)

	code, out, errOut := runCapture(t, "supervisor", "triage", "extend", "--json", escID)
	var doc triageDoc
	if code != exitOK || json.Unmarshal([]byte(out), &doc) != nil || !doc.DeadlineAt.Equal(deadline.Add(60*time.Second)) {
		t.Fatalf("extend = %d out=%q stderr=%q, want a 60s extension", code, out, errOut)
	}
}

func TestSupervisorTriageExtendRefusals(t *testing.T) {
	home := triageHome(t, "")
	escID, _ := seedTriage(t, home, time.Now().Add(time.Minute))
	if code, _, errOut := runCapture(t, "supervisor", "escalation", "update", "--escalate", escID); code != exitOK {
		t.Fatalf("escalate = %d stderr=%q", code, errOut)
	}
	for _, tc := range []struct {
		argv []string
		code int
		want string
	}{
		{[]string{"supervisor", "triage", "extend", escID}, exitTickFailed, "no longer in triage"},
		{[]string{"supervisor", "triage", "extend", "esc-000000000000"}, exitTickFailed, "not a triaging escalation"},
		{[]string{"supervisor", "triage"}, exitUsage, "usage:"},
		{[]string{"supervisor", "triage", "bogus"}, exitUsage, "usage:"},
		{[]string{"supervisor", "triage", "extend"}, exitUsage, "usage:"},
		{[]string{"supervisor", "triage", "extend", "a", "b"}, exitUsage, "usage:"},
	} {
		if code, out, errOut := runCapture(t, tc.argv...); code != tc.code || out != "" || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v = %d out=%q stderr=%q, want exit %d with %q", tc.argv, code, out, errOut, tc.code, tc.want)
		}
	}
	if code, out, _ := runCapture(t, "supervisor", "triage", "--help"); code != exitOK || !strings.Contains(out, "triage extend") {
		t.Errorf("--help = %d %q, want usage on stdout", code, out)
	}
}
