package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSupervisorEscalationRecordUpdateResolve drives the store-writing verbs
// through the real command entry point against a private HOME.
func TestSupervisorEscalationRecordUpdateResolve(t *testing.T) {
	t.Setenv("HOME", fitHome(t))

	code, out, errOut := runCapture(t, "supervisor", "escalation", "record", "--kind", "non-transient-exhaustion",
		"--flow", "unblock", "--target", "lotan-1", "--summary", "stuck", "--json")
	if code != exitOK {
		t.Fatalf("record = %d stderr=%q", code, errOut)
	}
	var created struct {
		Schema, Verb string
		Created      bool
		Escalation   struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("record JSON: %v (%q)", err, out)
	}
	if created.Schema != "lotan.supervisor.escalation/v1" || created.Verb != "record" || !created.Created {
		t.Fatalf("record document = %+v", created)
	}
	id := created.Escalation.ID

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list"); code != exitOK || !strings.Contains(out, id+"  unblock/non-transient-exhaustion  lotan-1  stuck") {
		t.Fatalf("list text = %d %q, want flow/kind rendering", code, out)
	}

	if code, _, errOut := runCapture(t, "supervisor", "escalation", "update", "--diagnosis", "root cause", "--action", "clear-exhausted", id); code != exitOK {
		t.Fatalf("update = %d stderr=%q", code, errOut)
	}
	code, out, _ = runCapture(t, "supervisor", "escalation", "list", "--json")
	if code != exitOK || !strings.Contains(out, `"diagnosis": "root cause"`) || !strings.Contains(out, `"suggested_action": "clear-exhausted"`) {
		t.Fatalf("list after update = %d %q", code, out)
	}

	if code, _, _ := runCapture(t, "supervisor", "escalation", "resolve", id); code != exitOK {
		t.Fatalf("resolve = %d", code)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--json"); code != exitOK || !strings.Contains(out, `"escalations": []`) {
		t.Fatalf("list after resolve = %d %q, want empty array", code, out)
	}
}

// TestSupervisorEscalationRefusals pins the exit codes: usage errors and an
// unknown id both exit 2 and name the problem on stderr.
func TestSupervisorEscalationRefusals(t *testing.T) {
	t.Setenv("HOME", fitHome(t))
	for _, argv := range [][]string{
		{"supervisor", "escalation"},
		{"supervisor", "escalation", "bogus"},
		{"supervisor", "escalation", "record", "--kind", "k"},
		{"supervisor", "escalation", "update"},
		{"supervisor", "escalation", "resolve", "esc-000000000000"},
		{"supervisor", "escalation", "update", "--summary", "x", "esc-000000000000"},
	} {
		if code, _, errOut := runCapture(t, argv...); code != exitError && code != exitUsage || errOut == "" {
			t.Fatalf("%v = %d stderr=%q, want a refusal", argv, code, errOut)
		}
	}
}
