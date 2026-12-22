package supervisorrun

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/supervisorflows"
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
			g.prompt() // bootstrap
			g.settle() // the triage wake is delivered now: its SLA starts
			g.prompt()
			g.triageTicks(int(DefaultQuestionTriageTimeout/PromptReconcileInterval) - 1)
			if keys := g.launchKeys(); len(keys) != 0 {
				g.t.Fatalf("launched %q before the triage timeout", keys)
			}
			g.tick()
		}},
		{"triage wake starved in the queue", nil, func(g *promptRig) {
			// The bootstrap turn never ends, so the wake is never delivered.
			g.triageTicks(int(DefaultTriageMaxQueueWait/PromptReconcileInterval) - 1)
			if keys := g.launchKeys(); len(keys) != 0 {
				g.t.Fatalf("launched %q before the queue backstop", keys)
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

// pushQuestion sends the Hub's worker-question wake for qt.
func (g *triageRig) pushQuestion() {
	g.t.Helper()
	e := supervisorflows.WakeException{
		Kind: QuestionWakeKind, Severity: supervisorflows.WakeActionable, Repo: qt.RepoID, Target: qt.QuestionID,
		Summary: "worker asked a question",
	}.Normalize(QuestionWakeFlow, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
		g.t.Fatal(err)
	}
}

func TestHeadlessPushedQuestionTriagesEscalatesAndAutoResolves(t *testing.T) {
	g := newTriageRig(t) // a question source and no launcher
	g.prompt()           // bootstrap
	g.src.set(nil, qt)
	g.pushQuestion()
	// No tick: the push starts triage at once.
	eventually(t, "the pushed question in triage", func() bool {
		s, err := g.store.Load()
		return err == nil && inTriage(s.PromptPanes[qtKey])
	})
	g.settle()
	if wake := g.prompt(); !strings.Contains(wake, `"question_id":"qt1"`) {
		t.Fatalf("triage wake = %q", wake)
	}
	if rec := g.state().PromptPanes[qtKey]; !rec.TriageDeadlineAt.Equal(g.clock.Now().Add(DefaultQuestionTriageTimeout)) {
		t.Fatalf("question record = %+v, want the SLA anchored at delivery", rec)
	}

	if _, err := EscalateQuestion(context.Background(), g.store, "qt1", "needs the operator's cloud login"); err != nil {
		t.Fatal(err)
	}
	g.tick()
	esc := g.escalation()
	if !esc.NeedsDecision() || esc.Flow != QuestionWakeFlow || esc.Kind != QuestionWakeKind || esc.Target != "qt1" ||
		esc.SuggestedAction != EscalationActionReply || esc.ClientID != "c9" || esc.RunID != "run-t" ||
		!strings.Contains(esc.Diagnosis, "needs the operator's cloud login") {
		t.Fatalf("headless escalation = %+v", esc)
	}
	if exists(PromptFileDir(g.store.home)) {
		t.Fatal("a headless runner created the prompt file directory")
	}

	g.src.set(nil) // the operator answered
	g.tick()
	if st := g.state(); len(st.Escalations) != 0 || len(st.PromptPanes) != 0 {
		t.Fatalf("after the answer: escalations %+v, records %+v; want none", st.Escalations, st.PromptPanes)
	}
}

func TestHeadlessQuestionTriageExtendsOnceThenFailsOpen(t *testing.T) {
	g := newTriageRig(t)
	g.src.set(nil, qt)
	g.prompt() // bootstrap; the startup pass already queued the triage wake
	g.settle()
	g.prompt()
	es := NewEscalationStore(g.store, g.clock)
	ext, err := es.ExtendTriage(context.Background(), "qt1", 0)
	if err != nil || !ext.DeadlineAt.Equal(g.clock.Now().Add(DefaultQuestionTriageTimeout+DefaultTriageExtend)) {
		t.Fatalf("ExtendTriage = %+v, %v", ext, err)
	}
	if _, err := es.ExtendTriage(context.Background(), "qt1", 0); !errors.Is(err, ErrTriageAlreadyExtended) {
		t.Fatalf("second ExtendTriage = %v, want ErrTriageAlreadyExtended", err)
	}

	g.ticksUntil(ext.DeadlineAt.Add(-PromptReconcileInterval))
	if esc := g.state().Escalations; len(esc) != 0 {
		t.Fatalf("escalated before the extended deadline: %+v", esc)
	}
	g.tick()
	if esc := g.escalation(); !esc.NeedsDecision() || esc.Target != "qt1" || !strings.Contains(esc.Diagnosis, "not triaged within") {
		t.Fatalf("at the deadline = %+v, want a needs_decision reply escalation", esc)
	}
	if exists(PromptFileDir(g.store.home)) {
		t.Fatal("a headless runner created the prompt file directory")
	}
}

func TestQuestionInTriageFailsOpenWhenTheHarnessExits(t *testing.T) {
	g := newTriageRig(t)
	g.src.set(nil, qt)
	g.prompt() // bootstrap; the startup pass already queued the triage wake
	g.settle()
	g.prompt() // the triage wake reaches the session that is about to die

	g.drv.events <- DriverEvent{Kind: EventProcessExit, Err: "boom"}
	g.sync()
	if esc := g.escalation(); !esc.NeedsDecision() || esc.Target != "qt1" || !strings.Contains(esc.Diagnosis, "unavailable") {
		t.Fatalf("after the harness died = %+v, want a needs_decision reply escalation", esc)
	}
}
