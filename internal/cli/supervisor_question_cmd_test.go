package cli

import (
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

	if code, out, errOut := runCapture(t, "supervisor", "question", "escalate", "q1"); code != exitOK || out != "escalated q1\n" {
		t.Fatalf("escalate = %d out=%q stderr=%q", code, out, errOut)
	}
	if st, err := store.Load(); err != nil || !st.PromptPanes[key].Escalated {
		t.Fatalf("record after escalate = %+v (err %v), want escalated", st.PromptPanes[key], err)
	}

	if code, _, errOut := runCapture(t, "supervisor", "question", "escalate", "q9"); code != exitError || !strings.Contains(errOut, "q9 is not pending") {
		t.Fatalf("unknown escalate = %d stderr=%q, want exit %d naming q9", code, errOut, exitError)
	}
	if code, _, _ := runCapture(t, "supervisor", "question", "escalate"); code != exitUsage {
		t.Fatalf("escalate without an id = %d, want %d", code, exitUsage)
	}
}
