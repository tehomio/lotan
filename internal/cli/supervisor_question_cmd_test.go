package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorrun"
)

// TestSupervisorQuestionEscalate drives `supervisor question escalate`
// against a private HOME: a question in triage is marked for its operator
// pane, and an untracked one is refused.
func TestSupervisorQuestionEscalate(t *testing.T) {
	t.Setenv("HOME", fitHome(t))
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	store := supervisorrun.NewStore(home)
	key := supervisorrun.QuestionPromptKey("r1", "run-a", "q1")
	if _, err := store.Update(func(s *supervisorrun.RuntimeState) {
		s.PromptPanes = map[string]supervisorrun.PromptPaneRecord{key: {
			Key: key, Kind: "question", QuestionID: "q1", TriageStartedAt: time.Now().UTC(),
		}}
	}); err != nil {
		t.Fatal(err)
	}

	// Plain escalation without --reason or --json keeps plain-text output and omits reason.
	if code, out, errOut := runCapture(t, "supervisor", "question", "escalate", "q1"); code != exitOK || out != "escalated q1\n" {
		t.Fatalf("plain escalate = %d out=%q stderr=%q", code, out, errOut)
	}
	if st, err := store.Load(); err != nil || !st.PromptPanes[key].Escalated || st.PromptPanes[key].EscalationReason != "" {
		t.Fatalf("record after plain escalate = %+v (err %v), want escalated without reason", st.PromptPanes[key], err)
	}

	// --reason is scrubbed, trimmed, and bounded at persistence and --json output.
	// A ~700-byte reason is preserved verbatim after scrubbing; >2048 bytes is bounded.
	shortReason := "  needs \x1b[31mhardware\x07\nmove " + strings.Repeat("x", 680) + "  "
	if code, out, errOut := runCapture(t, "supervisor", "question", "escalate", "--reason", shortReason, "--json", "q1"); code != exitOK {
		t.Fatalf("escalate = %d out=%q stderr=%q", code, out, errOut)
	} else {
		var doc supervisorQuestionDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode escalate json: %v (%q)", err, out)
		}
		if doc.QuestionID != "q1" || strings.ContainsAny(doc.Reason, "\x1b\x07\n\r") || !strings.HasPrefix(doc.Reason, "needs ") || !strings.Contains(doc.Reason, "hardware move") || !strings.HasSuffix(doc.Reason, strings.Repeat("x", 680)) {
			t.Fatalf("doc = %+v, want q1 with scrubbed single-line ~700-byte reason verbatim", doc)
		}
	}
	if st, err := store.Load(); err != nil || !st.PromptPanes[key].Escalated || strings.ContainsAny(st.PromptPanes[key].EscalationReason, "\x1b\x07\n\r") || !strings.HasSuffix(st.PromptPanes[key].EscalationReason, strings.Repeat("x", 680)) {
		t.Fatalf("record after escalate = %+v (err %v), want escalated with scrubbed ~700-byte reason", st.PromptPanes[key], err)
	}

	overLimitReason := "  needs \x1b[31mhardware\x07\nmove " + strings.Repeat("x", 2200) + "  "
	if code, out, errOut := runCapture(t, "supervisor", "question", "escalate", "--reason", overLimitReason, "--json", "q1"); code != exitOK {
		t.Fatalf("escalate over-limit = %d out=%q stderr=%q", code, out, errOut)
	} else {
		var doc supervisorQuestionDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode over-limit escalate json: %v (%q)", err, out)
		}
		if doc.QuestionID != "q1" || strings.ContainsAny(doc.Reason, "\x1b\x07\n\r") || len(doc.Reason) > 2048 || !strings.HasSuffix(doc.Reason, "…") {
			t.Fatalf("over-limit doc = %+v, want scrubbed reason <= 2048 bytes ending with ellipsis", doc)
		}
	}
	if st, err := store.Load(); err != nil || !st.PromptPanes[key].Escalated || len(st.PromptPanes[key].EscalationReason) > 2048 || !strings.HasSuffix(st.PromptPanes[key].EscalationReason, "…") {
		t.Fatalf("record after over-limit escalate = %+v (err %v), want bounded <= 2048 bytes", st.PromptPanes[key], err)
	}

	if code, _, errOut := runCapture(t, "supervisor", "question", "escalate", "q9"); code != exitError || !strings.Contains(errOut, "q9 is not pending") {
		t.Fatalf("unknown escalate = %d stderr=%q, want exit %d naming q9", code, errOut, exitError)
	}
	if code, _, _ := runCapture(t, "supervisor", "question", "escalate"); code != exitUsage {
		t.Fatalf("escalate without an id = %d, want %d", code, exitUsage)
	}
}
