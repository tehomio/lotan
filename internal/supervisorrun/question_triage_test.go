package supervisorrun

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// qt is a Hub client's question carrying every field the triage wake names.
var qt = PendingQuestion{
	RepoID: "c9", ClientID: "c9", RunID: "run-t", BeadID: "lotan-b7", QuestionID: "qt1",
	Question: "Use the mise toolchain fallback?", Options: []string{"yes", "no"}, AskedBy: "worker",
}

var qtKey = QuestionPromptKey("c9", "run-t", "qt1")

// triageTicks advances the reconciler until just before the default triage
// timeout would expire.
func (g *promptRig) triageTicks(n int) {
	g.t.Helper()
	for range n {
		g.tick()
	}
}

func TestNewQuestionWakesSupervisorBeforeAnyPane(t *testing.T) {
	g := newPromptRig(t)
	g.triage = true
	g.src.set(nil, qt)
	g.start()

	if keys := g.launchKeys(); len(keys) != 0 {
		t.Fatalf("launched %q at once, want the supervisor LLM to triage first", keys)
	}
	g.prompt() // bootstrap
	g.settle()
	wake := g.prompt()
	for _, want := range []string{
		`"question_id":"qt1"`, `"question":"Use the mise toolchain fallback?"`, `"options":["yes","no"]`,
		`"client_id":"c9"`, `"run":"run-t"`, `"bead":"lotan-b7"`, `"repo":"c9"`,
		"supervisor question escalate --reason", untrustedQuestionOpen,
	} {
		if !strings.Contains(wake, want) {
			t.Errorf("triage wake lacks %q:\n%s", want, wake)
		}
	}

	// Still in triage on the next pass: no pane, and no second wake.
	g.tick()
	g.settle()
	g.noPrompt()
	if keys := g.launchKeys(); len(keys) != 0 {
		t.Fatalf("launched %q during triage", keys)
	}
}

func TestQuestionAnsweredDuringTriageNeverOpensAPane(t *testing.T) {
	g := newPromptRig(t)
	g.triage = true
	g.src.set(nil, qt)
	g.start()

	g.tick()
	g.src.set(nil) // the supervisor answered it
	// Well past the triage timeout, nothing opens.
	g.triageTicks(int(DefaultQuestionTriageTimeout/PromptReconcileInterval) + 2)
	if keys := g.launchKeys(); len(keys) != 0 {
		t.Fatalf("launched %q for a question answered during triage", keys)
	}
	if recs := g.state().PromptPanes; len(recs) != 0 {
		t.Fatalf("records = %+v, want none once answered", recs)
	}
}

func TestTriageHandsQuestionToOperatorPane(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(*promptRig)
		// open moves the question out of triage; the pane must be open after.
		open func(*promptRig)
	}{
		{"escalated by the supervisor", nil, func(g *promptRig) {
			if _, err := EscalateQuestion(context.Background(), g.store, "qt1", "needs operator credential"); err != nil {
				g.t.Fatal(err)
			}
			g.tick()
		}},
		{"triage timed out", nil, func(g *promptRig) {
			g.triageTicks(int(DefaultQuestionTriageTimeout/PromptReconcileInterval) - 1)
			if keys := g.launchKeys(); len(keys) != 0 {
				g.t.Fatalf("launched %q before the triage timeout", keys)
			}
			g.tick()
		}},
		{"supervisor LLM unavailable", func(g *promptRig) { g.startErr = errBoom }, func(*promptRig) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newPromptRig(t)
			g.triage = true
			if tc.prep != nil {
				tc.prep(g)
			}
			g.src.set(nil, qt)
			g.start()
			tc.open(g)

			if keys := g.launchKeys(); !slices.Equal(keys, []string{qtKey}) {
				t.Fatalf("launched %q, want the operator pane for %s", keys, qtKey)
			}
			if tc.name == "escalated by the supervisor" {
				launches, _, _ := g.l.snapshot()
				raw, err := os.ReadFile(launches[0].PromptFile)
				if err != nil {
					t.Fatalf("read prompt file: %v", err)
				}
				if !strings.Contains(string(raw), "Supervisor escalation reason: needs operator credential\n") {
					t.Fatalf("prompt file lacks escalation reason:\n%s", raw)
				}
			}
			pane := g.state().PromptPanes[qtKey].PaneID
			if pane == "" {
				t.Fatal("no pane recorded")
			}

			// The operator answers: the pane closes and the record goes.
			g.src.set(nil)
			g.tick()
			if _, closed, open := g.l.snapshot(); !slices.Contains(closed, pane) || len(open) != 0 {
				t.Fatalf("pane %s not closed on the answer (closed %q, open %v)", pane, closed, open)
			}
			if recs := g.state().PromptPanes; len(recs) != 0 {
				t.Fatalf("records = %+v, want none once answered", recs)
			}
		})
	}
}

func TestUndeliveredTriageWakeGoesOnlyToTheOperator(t *testing.T) {
	g := newPromptRig(t)
	g.triage = true
	g.src.set(nil, qt)
	g.start()
	g.prompt() // bootstrap

	g.drv.failPrompts(1, errBoom)
	g.settle() // the triage wake's prompt fails; later flushes must not resend it
	g.sync()
	g.noPrompt()

	g.tick()
	if keys := g.launchKeys(); !slices.Equal(keys, []string{qtKey}) {
		t.Fatalf("launched %q, want the operator pane for %s", keys, qtKey)
	}
	g.sync()
	g.noPrompt()
}

func TestEscalateUnknownQuestionFails(t *testing.T) {
	if _, err := EscalateQuestion(context.Background(), NewStore(testHome(t)), "nope", ""); err == nil {
		t.Fatal("escalating an untracked question succeeded")
	}
}
