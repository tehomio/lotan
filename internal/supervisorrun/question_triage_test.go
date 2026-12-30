package supervisorrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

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
	// Ephemeral question-triage wakes are never persisted to PendingWakes.
	if pending := g.state().PendingWakes; len(pending) != 0 {
		t.Fatalf("PendingWakes while triage wake is queued = %+v, want empty", pending)
	}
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
			// The bootstrap turn never ends, so the wake is never delivered;
			// question triage caps the undelivered queue wait at 60s.
			g.triageTicks(int(DefaultQuestionTriageMaxQueueWait/PromptReconcileInterval) - 1)
			if keys := g.launchKeys(); len(keys) != 0 {
				g.t.Fatalf("launched %q before the queue backstop", keys)
			}
			if escs := g.state().Escalations; len(escs) != 0 {
				g.t.Fatalf("escalations before 60s = %+v, want none", escs)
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
			if tc.name == "triage wake starved in the queue" {
				st := g.state()
				if len(st.Escalations) != 1 {
					t.Fatalf("escalations = %+v, want 1", st.Escalations)
				}
				esc := st.Escalations[0]
				if !esc.NeedsDecision() || esc.Severity != supervisorflows.Sev2 || esc.Flow != QuestionWakeFlow || esc.Kind != QuestionWakeKind ||
					esc.Target != qt.QuestionID || !strings.Contains(esc.Summary, qt.Question) {
					t.Fatalf("desktop escalation = %+v, want sev2 needs_decision worker-question with question text %q", esc, qt.Question)
				}
				if rec := st.PromptPanes[qtKey]; rec.EscalationID != esc.ID {
					t.Fatalf("prompt record EscalationID = %q, want %q", rec.EscalationID, esc.ID)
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
			if st := g.state(); len(st.PromptPanes) != 0 || len(st.Escalations) != 0 {
				t.Fatalf("after answer: records = %+v, escalations = %+v; want none", st.PromptPanes, st.Escalations)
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
	g := newTriageRig(t, qt)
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
	g := newTriageRig(t, qt)
	g.prompt() // bootstrap; the startup pass already queued the triage wake
	g.settle()
	g.prompt() // the triage wake reaches the session that is about to die

	g.drv.events <- DriverEvent{Kind: EventProcessExit, Err: "boom"}
	g.sync()
	if esc := g.escalation(); !esc.NeedsDecision() || esc.Target != "qt1" || !strings.Contains(esc.Diagnosis, "unavailable") {
		t.Fatalf("after the harness died = %+v, want a needs_decision reply escalation", esc)
	}
}

func TestAdminOnlyTriageWakeCarriesAdminOnlyJSONField(t *testing.T) {
	extractJSON := func(t *testing.T, detail string) map[string]any {
		t.Helper()
		_, rest, ok := strings.Cut(detail, untrustedQuestionOpen+"\n")
		if !ok {
			t.Fatalf("wake detail missing %s:\n%s", untrustedQuestionOpen, detail)
		}
		raw, _, ok := strings.Cut(rest, "\n"+untrustedQuestionClose)
		if !ok {
			t.Fatalf("wake detail missing %s:\n%s", untrustedQuestionClose, detail)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("unmarshal triage json %q: %v", raw, err)
		}
		return obj
	}

	adminQ := qt
	adminQ.AdminOnly = true
	adminWake := buildTriageWake(PromptConfig{}, adminQ)
	adminObj := extractJSON(t, adminWake.Detail)
	if v, ok := adminObj["admin_only"].(bool); !ok || !v {
		t.Fatalf("admin-only triage JSON = %v, want admin_only=true", adminObj)
	}
}

func TestHeadlessAdminOnlyQuestionEscalationAndAutoReopen(t *testing.T) {
	adminQ := qt
	adminQ.QuestionID = "qt-admin"
	adminQ.Question = "Approve production deploy?"
	adminQ.AdminOnly = true
	adminKey := QuestionPromptKey(adminQ.RepoID, adminQ.RunID, adminQ.QuestionID)

	g := newTriageRig(t, adminQ)
	g.prompt() // bootstrap
	g.settle()
	g.sync()
	g.noPrompt() // admin-only skips LLM triage and opens the escalation at once

	esc := g.escalation()
	if !esc.NeedsDecision() || esc.Target != adminQ.QuestionID || !strings.Contains(esc.Summary, adminQ.Question) || esc.Recommendation == "" {
		t.Fatalf("headless admin-only escalation = %+v, want needs_decision for %s with question text and non-empty Recommendation", esc, adminQ.QuestionID)
	}
	if rec := g.state().PromptPanes[adminKey]; rec.EscalationID != esc.ID || inTriage(rec) {
		t.Fatalf("prompt record = %+v, want EscalationID=%s and not in triage", rec, esc.ID)
	}
	d := &Dispatcher{Sink: newFakeSink(), Store: g.store, Feed: NewFeed()}
	if err := d.AnswerEscalation(context.Background(), esc.ID, "yes, deploy", "oidc:boss", "admin"); !errors.Is(err, ErrEscalationRefused) {
		t.Fatalf("AnswerEscalation = %v, want ErrEscalationRefused", err)
	}

	// Simulate an answered state (e.g., from an older client/path) while the admin-only question is still pending.
	es := NewEscalationStore(g.store, g.clock)
	if _, err := es.Answer(context.Background(), esc.ID, "yes, deploy", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	if got := g.escalation(); !got.IsAnswered() {
		t.Fatalf("precondition: escalation = %+v, want answered", got)
	}

	// Next headless promptPass must reopen it to needs_decision with WhatChanged while preserving answer attribution.
	g.tick()
	reopened := g.escalation()
	if !reopened.NeedsDecision() || reopened.WhatChanged == "" || reopened.Recommendation == "" {
		t.Fatalf("reopened escalation = %+v, want needs_decision with WhatChanged and Recommendation", reopened)
	}
	if reopened.Answer != "yes, deploy" || reopened.AnsweredBy != "oidc:ada" || reopened.AnswerRole != "operator" || !reopened.AnswerInformationOnly {
		t.Fatalf("reopened escalation lost answer attribution: %+v", reopened)
	}
}

func TestReopenQuestionEscalationReopensAnsweredAndPreservesAttribution(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	store := NewStore(testHome(t))
	es := NewEscalationStore(store, clock)

	// Case 1: matched via PromptPanes.
	q1 := PendingQuestion{RepoID: "r1", ClientID: "c1", RunID: "run-1", QuestionID: "q-reopen-1", Question: "Deploy?", AdminOnly: true}
	var id1 string
	if _, err := store.Update(func(s *RuntimeState) {
		id1 = upsertQuestionEscalation(s, q1, "needs admin", clock.Now())
		mergePromptRecord(s, PromptPaneRecord{
			Key: QuestionPromptKey(q1.RepoID, q1.RunID, q1.QuestionID), Kind: promptKindQuestion,
			QuestionID: q1.QuestionID, EscalationID: id1, AdminOnly: true,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, id1, "go ahead", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	rec, reopened, err := es.ReopenQuestionEscalation(ctx, q1.QuestionID, "supervisor relay refused", "Answer directly in Hub Questions")
	if err != nil || !reopened {
		t.Fatalf("ReopenQuestionEscalation(q1) = %+v, %v, %v; want reopened=true", rec, reopened, err)
	}
	if !rec.NeedsDecision() || rec.WhatChanged != "supervisor relay refused" || rec.Recommendation != "Answer directly in Hub Questions" ||
		rec.Answer != "go ahead" || rec.AnsweredBy != "oidc:ada" || rec.AnswerRole != "operator" || !rec.AnswerInformationOnly {
		t.Fatalf("reopened q1 = %+v", rec)
	}
	// Already needs_decision: second call is a no-op returning reopened=false.
	if _, reopenedAgain, err := es.ReopenQuestionEscalation(ctx, q1.QuestionID, "again", "rec"); err != nil || reopenedAgain {
		t.Fatalf("second ReopenQuestionEscalation = %v, %v; want false, nil", reopenedAgain, err)
	}

	// Case 2: matched via Flow == QuestionWakeFlow && Target == questionID (no PromptPanes entry).
	q2 := PendingQuestion{RepoID: "r1", ClientID: "c1", RunID: "run-2", QuestionID: "q-reopen-2", Question: "Deploy 2?", AdminOnly: true}
	var id2 string
	if _, err := store.Update(func(s *RuntimeState) {
		id2 = upsertQuestionEscalation(s, q2, "needs admin", clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, id2, "ship it", "", "oidc:boss", "admin"); err != nil {
		t.Fatal(err)
	}
	rec2, reopened2, err := es.ReopenQuestionEscalation(ctx, q2.QuestionID, "refused", "Answer directly")
	if err != nil || !reopened2 || !rec2.NeedsDecision() || rec2.WhatChanged != "refused" || rec2.AnsweredBy != "oidc:boss" || rec2.AnswerRole != "admin" {
		t.Fatalf("ReopenQuestionEscalation(q2) = %+v, %v, %v", rec2, reopened2, err)
	}
}

func TestQuestionBehindLongTurnHandsToOwnerWithinOneMinute(t *testing.T) {
	t.Run("headless", func(t *testing.T) {
		g := newTriageRig(t, qt)
		g.prompt() // bootstrap stays active (long turn blocks flushWakes)
		g.sync()   // wait for startup prompt pass to start triage at t=0

		// Before 60s, still in triage.
		for range int(DefaultQuestionTriageMaxQueueWait/PromptReconcileInterval) - 1 {
			g.tick()
		}
		if escs := g.state().Escalations; len(escs) != 0 {
			t.Fatalf("escalations before 60s = %+v, want none", escs)
		}

		// At 60s, hands to owner with one sev2 worker-question escalation carrying the exact question text.
		g.tick()
		esc := g.escalation()
		if !esc.NeedsDecision() || esc.Severity != supervisorflows.Sev2 || esc.Flow != QuestionWakeFlow || esc.Kind != QuestionWakeKind ||
			esc.Target != qt.QuestionID || !strings.Contains(esc.Summary, qt.Question) {
			t.Fatalf("headless escalation = %+v, want sev2 needs_decision worker-question with question text %q", esc, qt.Question)
		}

		// Answering closes it.
		g.src.set(nil)
		g.tick()
		if st := g.state(); len(st.Escalations) != 0 || len(st.PromptPanes) != 0 {
			t.Fatalf("after answer: escalations=%+v prompt_panes=%+v, want empty", st.Escalations, st.PromptPanes)
		}

		// A question pushed mid-tick (5s after a reconcile tick) hands off at
		// exactly +60s via the one-shot deadline timer, without waiting for
		// the next 15s reconcile tick at +75s.
		g.clock.Advance(5 * time.Second)
		g.sync()
		mid := PendingQuestion{RepoID: "repo-a", RunID: "run-mid", QuestionID: "qt-mid", Question: "Ship mid-tick?"}
		g.src.set(nil, mid)
		g.pushQuestion()
		midKey := QuestionPromptKey(mid.RepoID, mid.RunID, mid.QuestionID)
		eventually(t, "mid-tick question enters triage", func() bool {
			return inTriage(g.state().PromptPanes[midKey])
		})
		g.clock.waitFor(DefaultQuestionTriageMaxQueueWait)
		g.clock.Advance(DefaultQuestionTriageMaxQueueWait - time.Second)
		g.sync()
		if escs := g.state().Escalations; len(escs) != 0 {
			t.Fatalf("mid-tick escalations before 60s = %+v, want none", escs)
		}
		g.clock.Advance(time.Second)
		eventually(t, "mid-tick question hands off at 60s without waiting for reconcile tick", func() bool {
			return len(g.state().Escalations) == 1
		})
		if esc := g.escalation(); !esc.NeedsDecision() || esc.Target != mid.QuestionID {
			t.Fatalf("mid-tick escalation = %+v, want needs_decision for %s", esc, mid.QuestionID)
		}
	})
}

func TestQuestionWakeOrderedBeforeOtherPendingWakes(t *testing.T) {
	g := newTriageRig(t)
	g.prompt() // bootstrap stays active so wakes queue in r.pending

	// Queue a non-question wake first.
	if err := g.runner.Send(context.Background(), Input{Kind: InputControl, Action: "wake"}); err != nil {
		t.Fatal(err)
	}
	g.sync()

	// Now a worker question arrives while the turn is still active.
	g.src.set(nil, qt)
	g.tick()

	// When the turn settles, flushWakes must place the question wake ahead of the earlier non-question wake.
	g.settle()
	flushed := g.prompt()
	qPos := strings.Index(flushed, "- [question]")
	opPos := strings.Index(flushed, "- [operator]")
	if qPos < 0 || opPos < 0 || qPos >= opPos {
		t.Fatalf("flushed wake did not order [question] before [operator] (qPos=%d, opPos=%d):\n%s", qPos, opPos, flushed)
	}
}

func TestAdminOnlyQuestionSkipsTriageAndOpensEscalationImmediately(t *testing.T) {
	adminQ := qt
	adminQ.QuestionID = "qt-admin-fast"
	adminQ.Question = "Approve production cost increase?"
	adminQ.AdminOnly = true
	adminKey := QuestionPromptKey(adminQ.RepoID, adminQ.RunID, adminQ.QuestionID)

	t.Run("desktop launcher", func(t *testing.T) {
		g := newPromptRig(t)
		g.triage = true
		g.src.set(nil, adminQ)
		g.start()
		g.prompt() // bootstrap
		g.settle()
		g.sync()
		g.noPrompt() // never wakes the LLM for triage

		if keys := g.launchKeys(); !slices.Equal(keys, []string{adminKey}) {
			t.Fatalf("launched %q, want %s immediately", keys, adminKey)
		}
		st := g.state()
		if len(st.Escalations) != 1 {
			t.Fatalf("escalations = %+v, want 1 immediately", st.Escalations)
		}
		esc := st.Escalations[0]
		if !esc.NeedsDecision() || esc.Target != adminQ.QuestionID || !strings.Contains(esc.Summary, adminQ.Question) || esc.Recommendation == "" {
			t.Fatalf("admin-only escalation = %+v", esc)
		}
		if rec := st.PromptPanes[adminKey]; rec.EscalationID != esc.ID || inTriage(rec) {
			t.Fatalf("prompt record = %+v, want EscalationID=%s and not in triage", rec, esc.ID)
		}
	})
}

func TestPushedQuestionFallbackWhenPendingQuestionsFails(t *testing.T) {
	g := newTriageRig(t)
	g.prompt() // bootstrap
	// PendingQuestions fails (e.g. hub client unreachable), so only the pushed wake carries the question.
	g.src.set(errBoom)

	e := supervisorflows.WakeException{
		Kind: QuestionWakeKind, Severity: supervisorflows.WakeActionable, Repo: "tehomio/lotan", Target: "q-push-1",
		Summary: "worker question from run run-p in tehomio/lotan: Ship release now?",
		Facts: map[string]any{
			"client_id":   "c-push",
			"repo_key":    "tehomio/lotan",
			"run":         "run-p",
			"bead":        "lotan-42",
			"question_id": "q-push-1",
			"question":    "Ship release now?",
			"asked_by":    "worker",
			"options":     []any{"yes", "no"},
			"admin_only":  false,
		},
	}.Normalize(QuestionWakeFlow, g.clock.Now())
	if err := g.runner.Send(context.Background(), Input{Kind: InputWake, Exception: &e}); err != nil {
		t.Fatal(err)
	}
	pushKey := QuestionPromptKey("tehomio/lotan", "run-p", "q-push-1")
	eventually(t, "pushed fallback question enters triage", func() bool {
		s, err := g.store.Load()
		return err == nil && inTriage(s.PromptPanes[pushKey])
	})

	// Bootstrap stays active past 60s while PendingQuestions still fails: must hand over with exact question text.
	for range int(DefaultQuestionTriageMaxQueueWait / PromptReconcileInterval) {
		g.tick()
	}
	esc := g.escalation()
	if !esc.NeedsDecision() || esc.Target != "q-push-1" || !strings.Contains(esc.Summary, "Ship release now?") {
		t.Fatalf("fallback escalation = %+v, want needs_decision for q-push-1 with question text", esc)
	}

	// Once PendingQuestions recovers and returns empty (answered), the escalation closes.
	g.src.set(nil)
	g.tick()
	if st := g.state(); len(st.Escalations) != 0 || len(st.PromptPanes) != 0 {
		t.Fatalf("after recovery and answer: escalations=%+v prompt_panes=%+v, want empty", st.Escalations, st.PromptPanes)
	}
}

func TestPendingQuestionFromWakeRepoNameAndEscalateReasonPreserved(t *testing.T) {
	e := supervisorflows.WakeException{
		Target: "q-wake",
		Repo:   "fallback/repo",
		Facts: map[string]any{
			"question_id": "q-wake",
			"question":    "Ship?",
			"client_id":   "c-1",
			"repo_key":    "rk-1",
			"repo_name":   "tehomio/tevel",
		},
	}
	pq, ok := pendingQuestionFromWake(e)
	if !ok {
		t.Fatal("pendingQuestionFromWake returned false")
	}
	if pq.RepoName != "tehomio/tevel" {
		t.Fatalf("RepoName = %q, want tehomio/tevel", pq.RepoName)
	}

	store := NewStore(testHome(t))
	key := QuestionPromptKey("rk-1", "run-1", "q-wake")
	if _, err := store.Update(func(s *RuntimeState) {
		s.PromptPanes = map[string]PromptPaneRecord{
			key: {Key: key, Kind: promptKindQuestion, QuestionID: "q-wake"},
		}
	}); err != nil {
		t.Fatal(err)
	}
	reason700 := strings.Repeat("a", 700)
	recs, err := EscalateQuestion(context.Background(), store, "q-wake", reason700)
	if err != nil {
		t.Fatalf("EscalateQuestion: %v", err)
	}
	if len(recs) != 1 || recs[0].EscalationReason != reason700 {
		t.Fatalf("EscalationReason len = %d, want %d verbatim", len(recs[0].EscalationReason), len(reason700))
	}
}
