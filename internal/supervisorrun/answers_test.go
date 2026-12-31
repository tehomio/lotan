package supervisorrun

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// alertWake is an alerts-flow wake about disk key in pool "leviathan".
func alertWake(sev supervisorflows.WakeSeverity, alertSeverity string, rank int, now time.Time) supervisorflows.WakeException {
	return supervisorflows.WakeException{
		Kind: "new-alert", Severity: sev, Repo: "hub-1", Target: "disk-1", Summary: "disk failing in leviathan",
		Facts: map[string]any{
			supervisorflows.FactAlertKey: "disk-1", supervisorflows.FactSource: "truenas",
			supervisorflows.FactAlertSeverity: alertSeverity, supervisorflows.FactAlertState: "firing",
			supervisorflows.FactConditionRank: rank,
		},
	}.Normalize(supervisorflows.AlertsFlowName, now)
}

func TestSev1WakeSkipsTriageAndAnsweredSubjectWakesOnlyWhenWorse(t *testing.T) {
	ctx := context.Background()
	g := newTriageRig(t)
	g.prompt() // bootstrap
	g.settle()
	send := func(e supervisorflows.WakeException) {
		t.Helper()
		if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	// An actionable critical alert is sev1: seeded at once, needs_decision.
	send(alertWake(supervisorflows.WakeActionable, "critical", 1, g.clock.Now()))
	if wake := g.prompt(); !strings.Contains(wake, "new-alert exception (actionable) [escalation ") {
		t.Fatalf("wake = %q, want it to name the seeded escalation", wake)
	}
	g.settle()
	rec := g.escalation()
	if rec.Severity != supervisorflows.Sev1 || !rec.NeedsDecision() || rec.Cause != "alert:truenas|disk-1" || rec.Subject != "hub-1|alert|disk-1" {
		t.Fatalf("seeded = %+v, want a sev1 needs_decision with cause and subject", rec)
	}

	// A judgeable wake that is sev1 skips triage too.
	send(supervisorflows.WakeException{
		Kind: supervisorflows.WakeEpicWedged, Severity: supervisorflows.WakeEscalate, Repo: "hub-1", Target: "e-1", Summary: "wedged",
		Facts: map[string]any{"epic": "e-1", supervisorflows.FactAtRisk: []any{"release"}, supervisorflows.FactBlocking: true},
	}.Normalize(supervisorflows.UnblockFlowName, g.clock.Now()))
	if wake := g.prompt(); strings.Contains(wake, "[triaging") || !strings.Contains(wake, "[escalation ") {
		t.Fatalf("sev1 judgeable wake = %q, want an untriaged escalation", wake)
	}
	g.settle()

	if _, err := NewEscalationStore(g.store, g.clock).Answer(ctx, rec.ID, "replacement is on the way", "", "", ""); err != nil {
		t.Fatal(err)
	}
	// The same state again: quiet. The marker wake proves nothing came before it.
	send(alertWake(supervisorflows.WakeActionable, "critical", 1, g.clock.Now()))
	send(supervisorflows.WakeException{Kind: "deploy-exec", Severity: supervisorflows.WakeActionable, Target: "lotan-10"}.Normalize("deploy", g.clock.Now()))
	if wake := g.prompt(); strings.Contains(wake, "new-alert") || !strings.Contains(wake, "deploy-exec") {
		t.Fatalf("wake = %q, want only the marker: the answered subject must stay quiet", wake)
	}
	g.settle()
	if got := escalationByID(t, g.state(), rec.ID); !got.IsAnswered() {
		t.Fatalf("after the same state = %+v, want it still answered", got)
	}

	// A second failing disk is worse: it reopens and says what changed.
	send(alertWake(supervisorflows.WakeActionable, "critical", 2, g.clock.Now()))
	if wake := g.prompt(); !strings.Contains(wake, "[escalation "+rec.ID+"] [worsened]") {
		t.Fatalf("worse wake = %q, want it tagged worsened", wake)
	}
	if got := escalationByID(t, g.state(), rec.ID); !got.NeedsDecision() || got.WhatChanged != "condition 1->2" || got.Answer != "replacement is on the way" {
		t.Fatalf("after a worse state = %+v, want needs_decision with what_changed", got)
	}
}

func escalationByID(t *testing.T, s RuntimeState, id string) EscalationRecord {
	t.Helper()
	i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id })
	if i < 0 {
		t.Fatalf("escalation %s not open: %+v", id, s.Escalations)
	}
	return s.Escalations[i]
}

func TestOneSubjectIsOneEscalationAcrossHeadSHAs(t *testing.T) {
	now := newFakeClock().Now()
	var s RuntimeState
	wake := func(sha string) supervisorflows.WakeException {
		return supervisorflows.WakeException{
			Kind: "renovate-major", Severity: supervisorflows.WakeEscalate, Repo: "tehomio/tevel", Target: "#3604", Summary: "major bump",
			DedupKey: "renovate|renovate-major|tehomio/tevel|3604|" + sha,
		}.Normalize("renovate", now)
	}
	first := seedEscalation(&s, wake("aaa"), true, now, time.Time{})
	second := seedEscalation(&s, wake("bbb"), true, now, time.Time{})
	if len(s.Escalations) != 1 || first.ID != second.ID {
		t.Fatalf("escalations = %+v, want one for the PR", s.Escalations)
	}
	if r := s.Escalations[0]; r.Severity != supervisorflows.Sev3 || r.Subject != "tehomio/tevel|pr|#3604" {
		t.Fatalf("record = %+v, want a sev3 on the PR subject", r)
	}
	// A level prune keeps it while the merged key is still emitted.
	rep := supervisorflows.FlowReport{Emitted: map[string]bool{wake("bbb").DedupKey: true}}
	if closed := pruneEscalations(&s, "renovate", rep, now); len(closed) != 0 {
		t.Fatalf("pruned %+v while its merged key is emitted", closed)
	}
}

// TestAMergedKeyOfAnotherFlowKeepsTheCard pins that a closeout release-failed
// sev1 merged into an open unblock epic-wedged card on the same epic survives
// the unblock flow's level prune: only closeout's run can say its key is
// gone, and its repeat key never wakes again.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this merged-key prune unchanged; new behavior pinned elsewhere)
func TestAMergedKeyOfAnotherFlowKeepsTheCard(t *testing.T) {
	now := newFakeClock().Now()
	var s RuntimeState
	wedged := supervisorflows.WakeException{
		Kind: supervisorflows.WakeEpicWedged, Severity: supervisorflows.WakeEscalate, Repo: "r1", Target: "e1", Summary: "epic drain e1 is wedged",
		Facts: map[string]any{"epic": "e1"}, DedupKey: "unblock|epic-wedged|c1|e1",
	}.Normalize(supervisorflows.UnblockFlowName, now)
	failed := supervisorflows.WakeException{
		Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate, Repo: "r1", Target: "e1", Summary: "release failed for epic e1",
		Facts: map[string]any{
			"epic": "e1", supervisorflows.FactAtRisk: []string{supervisorflows.AtRiskRelease}, supervisorflows.FactBlocking: true,
		},
		DedupKey: "closeout|release-failed|e1|https://ci/run/1",
	}.Normalize(supervisorflows.CloseoutFlowName, now)
	seedEscalation(&s, wedged, true, now, time.Time{})
	seedEscalation(&s, failed, true, now, time.Time{})
	if len(s.Escalations) != 1 || s.Escalations[0].Severity != supervisorflows.Sev1 || s.Escalations[0].Flow != supervisorflows.UnblockFlowName {
		t.Fatalf("escalations = %+v, want one sev1 unblock card for the epic", s.Escalations)
	}
	if closed := pruneEscalations(&s, supervisorflows.UnblockFlowName, supervisorflows.FlowReport{Emitted: map[string]bool{}}, now); len(closed) != 0 {
		t.Fatalf("unblock prune closed %+v while closeout still owns its merged key", closed)
	}
	if got := RuntimeStateProto(s, false).GetEscalations(); len(got) != 1 || !slices.Contains(got[0].GetMergedKeys(), failed.DedupKey) {
		t.Fatalf("hub escalations = %v, want the card with closeout's merged key", got)
	}
}

func TestDismissKeepsTheAnswerAndCauseGoneForgetsIt(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	es := NewEscalationStore(NewStore(testHome(t)), clock)
	raise := func() EscalationRecord {
		t.Helper()
		rec, _, err := es.Record(ctx, EscalationFields{Kind: "reboot-needed", Repo: "r", Target: "greenboi", Summary: "reboot", Cause: "bead:c-1"})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	rec := raise()
	if _, err := es.Answer(ctx, rec.ID, "I reboot it myself", "c-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Resolve(ctx, rec.ID, "dismissed", false); err != nil {
		t.Fatal(err)
	}
	st, _ := es.Store.Load()
	if len(st.RecentlyClosed) != 1 || st.RecentlyClosed[0].CloseReason != "dismissed" || st.RecentlyClosed[0].ClosedAt.IsZero() {
		t.Fatalf("recently closed = %+v", st.RecentlyClosed)
	}
	if mem, ok := st.Answers[rec.Subject]; !ok || mem.ChoreBead != "c-1" {
		t.Fatalf("answers = %+v, want the dismissal to keep the memory", st.Answers)
	}
	if again := raise(); !again.IsAnswered() || again.Answer != "I reboot it myself" {
		t.Fatalf("recorded again = %+v, want it quiet (answered)", again)
	}

	clock.Advance(time.Minute)
	if _, err := es.Resolve(ctx, rec.ID, "rebooted", true); err != nil {
		t.Fatal(err)
	}
	st, _ = es.Store.Load()
	if len(st.Answers) != 0 || len(st.RecentlyClosed) != 2 || st.RecentlyClosed[0].CloseReason != "rebooted" {
		t.Fatalf("after cause_gone: answers %+v, closed %+v", st.Answers, st.RecentlyClosed)
	}
	if again := raise(); !again.NeedsDecision() {
		t.Fatalf("recurrence after cause_gone = %+v, want a new needs_decision episode", again)
	}
}

// TestAnswerKeepsTheAnswererAndRole pins that the Hub-authenticated actor
// and role stay with the answer on the record and its memory, so a record the
// memory reattaches to after a dismissal still says a non-admin answer is
// information only; an admin role in any case is not.
func TestAnswerKeepsTheAnswererAndRole(t *testing.T) {
	ctx := context.Background()
	es := NewEscalationStore(NewStore(testHome(t)), newFakeClock())
	cycle := func(target, actor, role string) (answered, again EscalationRecord) {
		t.Helper()
		rec, _, err := es.Record(ctx, EscalationFields{Kind: "reboot-needed", Repo: "r", Target: target, Summary: "reboot"})
		if err != nil {
			t.Fatal(err)
		}
		if answered, err = es.Answer(ctx, rec.ID, "merge #12", "", actor, role); err != nil {
			t.Fatal(err)
		}
		if _, err := es.Resolve(ctx, rec.ID, "dismissed", false); err != nil {
			t.Fatal(err)
		}
		if again, _, err = es.Record(ctx, EscalationFields{Kind: "reboot-needed", Repo: "r", Target: target, Summary: "reboot"}); err != nil {
			t.Fatal(err)
		}
		return answered, again
	}

	answered, again := cycle("greenboi", " oidc:ada ", "operator")
	for name, r := range map[string]EscalationRecord{"answered": answered, "reattached": again} {
		if r.Answer != "merge #12" || r.AnsweredBy != "oidc:ada" || r.AnswerRole != "operator" || !r.AnswerInformationOnly {
			t.Fatalf("%s record = %+v, want oidc:ada's operator answer marked information only", name, r)
		}
	}
	if !again.IsAnswered() {
		t.Fatalf("reattached record = %+v, want it quiet (answered)", again)
	}

	if answered, again := cycle("blueboi", "oidc:boss", "Admin"); answered.AnswerInformationOnly || again.AnswerInformationOnly || again.AnswerRole != "Admin" {
		t.Fatalf("admin answer = %+v, reattached %+v, want it not information only", answered, again)
	}

	// A worse wake reopening a dismissed answer through its memory keeps the
	// answerer and role too.
	seed := func(rank int) seedResult {
		t.Helper()
		e := supervisorflows.WakeException{
			Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate, Repo: "r", Target: "ep-2", Summary: "release failed",
			Facts: map[string]any{"epic": "ep-2", supervisorflows.FactConditionRank: rank},
		}.Normalize(supervisorflows.CloseoutFlowName, es.Clock.Now())
		var out seedResult
		if _, err := es.Store.Update(func(s *RuntimeState) { out = seedEscalation(s, e, false, es.Clock.Now(), time.Time{}) }); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := seed(1)
	if _, err := es.Answer(ctx, first.ID, "rerunning the release", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Resolve(ctx, first.ID, "dismissed", false); err != nil {
		t.Fatal(err)
	}
	res := seed(2)
	if res.ID == "" || res.WhatChanged == "" {
		t.Fatalf("worse release failure = %+v, want it to reopen the card", res)
	}
	st, err := es.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := escalationByID(t, st, res.ID); got.Answer != "rerunning the release" || got.AnsweredBy != "oidc:ada" || got.AnswerRole != "operator" || !got.AnswerInformationOnly {
		t.Fatalf("reopened = %+v, want oidc:ada's operator answer marked information only", got)
	}
}

func TestClearedCausesCloseTheirEscalations(t *testing.T) {
	now := newFakeClock().Now()
	s := RuntimeState{Answers: map[string]AnswerMemory{"r|alert|gone": {Text: "x", Cause: "alert:nas|gone"}}}
	seedEscalation(&s, alertWake(supervisorflows.WakeEscalate, "warning", 0, now), false, now, time.Time{})
	s.Escalations = append(s.Escalations, EscalationRecord{ID: "esc-other", Flow: "closeout", Kind: "k", Cause: "alert:truenas|disk-1"})
	closed := clearCauses(&s, supervisorflows.AlertsFlowName, []string{"alert:truenas|disk-1", "alert:nas|gone"}, now)
	if len(closed) != 1 || closed[0].CloseReason != "cause cleared: alert:truenas|disk-1" {
		t.Fatalf("closed = %+v, want the alerts escalation only", closed)
	}
	if len(s.Escalations) != 1 || s.Escalations[0].ID != "esc-other" || len(s.RecentlyClosed) != 1 || len(s.Answers) != 0 {
		t.Fatalf("state = open %+v, closed %+v, answers %+v", s.Escalations, s.RecentlyClosed, s.Answers)
	}
}

func TestEscalationCapNeverEvictsASev1(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	es := NewEscalationStore(NewStore(testHome(t)), clock)
	record := func(i int, atRisk []string) {
		t.Helper()
		if _, _, err := es.Record(ctx, EscalationFields{Kind: "k", Target: fmt.Sprint(i), Summary: "s", AtRisk: atRisk}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Second)
	}
	for i := range 3 {
		record(i, []string{"data"})
	}
	for i := 3; i < maxEscalations+10; i++ {
		record(i, nil)
	}
	l, _ := es.List(ctx)
	if len(l) != maxEscalations || l[0].Target != "0" || l[2].Severity != supervisorflows.Sev1 {
		t.Fatalf("after the cap: %d records, first %+v", len(l), l[0])
	}
	for i := maxEscalations + 10; i < 2*maxEscalations+10; i++ {
		record(i, []string{"security"})
	}
	l, _ = es.List(ctx)
	if n := len(l); n != maxEscalations+3 || slices.ContainsFunc(l, func(r EscalationRecord) bool { return !r.IsSev1() }) {
		t.Fatalf("with only sev1 left: %d records, want every sev1 kept", n)
	}
}

func TestLegacyEscalationDerivesSeverityOnLoad(t *testing.T) {
	store := NewStore(testHome(t))
	if _, err := store.Update(func(s *RuntimeState) {
		s.Escalations = []EscalationRecord{
			{ID: "esc-a", Flow: "renovate", Kind: "renovate-major", Repo: "r", Target: "#5", Summary: "s"},
			{ID: "esc-b", Flow: "unblock", Kind: "epic-wedged", Repo: "r", Target: "e-1", BeadID: "e-1", Summary: "s"},
		}
	}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// An older binary stored no facts: a Renovate card derives sev3, any other
	// needs_decision card stays sev1 (shown) until it is classified again.
	if a, b := st.Escalations[0], st.Escalations[1]; a.Severity != supervisorflows.Sev3 || a.Subject != "r|pr|#5" || b.Severity != supervisorflows.Sev1 || b.Subject != "r|bead|e-1" {
		t.Fatalf("legacy records = %+v / %+v, want renovate sev3 and the other sev1", a, b)
	}
	es := NewEscalationStore(store, newFakeClock())
	got, err := es.Update(context.Background(), "esc-b", EscalationFields{Summary: "still wedged"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Severity != supervisorflows.Sev1 {
		t.Fatalf("after a fact-less update = %+v, want it still sev1", got)
	}
	if got, err = es.Update(context.Background(), "esc-b", EscalationFields{AtRisk: []string{"release"}}); err != nil {
		t.Fatal(err)
	}
	if got.Severity != supervisorflows.Sev2 {
		t.Fatalf("after reclassification = %+v, want sev2 from its facts", got)
	}
}

func TestAnsweredEscalationReopensWhenWorseAcrossReposAndAfterMemoryExpires(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	es := NewEscalationStore(NewStore(testHome(t)), clock)
	answered := func(repo string) EscalationRecord {
		t.Helper()
		rec, _, err := es.Record(ctx, EscalationFields{Flow: "ci", Kind: "fail", Repo: repo, Target: "#5", Summary: "ci failing"})
		if err != nil {
			t.Fatal(err)
		}
		if rec, err = es.Answer(ctx, rec.ID, "known flake", "", "", ""); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	a, b := answered("o/a"), answered("o/b")

	// o/a's cleared cause (pr:#5) must not forget o/b's answer.
	if _, err := es.Resolve(ctx, a.ID, "merged", true); err != nil {
		t.Fatal(err)
	}
	st, _ := es.Store.Load()
	if _, ok := st.Answers[b.Subject]; !ok {
		t.Fatalf("answers = %+v, want o/b's memory kept after o/a's cause_gone", st.Answers)
	}

	// With the memory expired, a worse update still reopens: never permanently quiet.
	clock.Advance(answerTTL + time.Hour)
	if _, err := es.Update(ctx, b.ID, EscalationFields{Summary: "still failing"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = es.Store.Load(); len(st.Answers) != 0 || !escalationByID(t, st, b.ID).IsAnswered() {
		t.Fatalf("after expiry: answers %+v, escalations %+v, want no memory and o/b still answered", st.Answers, st.Escalations)
	}
	got, err := es.Update(ctx, b.ID, EscalationFields{AtRisk: []string{"security"}, Impact: "token leaked"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Severity != supervisorflows.Sev1 || !got.NeedsDecision() || got.WhatChanged == "" {
		t.Fatalf("worse update after memory expiry = %+v, want a sev1 needs_decision with what_changed", got)
	}
}

// TestAnsweredAlertReopensWhenTheSameAlertTurnsCritical drives the real alerts
// flow into the runner: an answered warning alert stays quiet while it keeps
// firing as a warning, and reopens as a sev1 saying what changed when the same
// alert key fires critical.
func TestAnsweredAlertReopensWhenTheSameAlertTurnsCritical(t *testing.T) {
	ctx := context.Background()
	g := newTriageRig(t)
	g.prompt() // bootstrap
	g.settle()
	flow := &supervisorflows.AlertsFlow{StateStore: &supervisorflows.FakeAlertsStateStore{}}
	src := config.AlertSource{Enabled: true, Provider: "truenas", Transport: "http", TargetRepo: "hub-1", ChannelPatterns: config.StringList{"alerts-*"}}
	ingest := func(id, severity string) []supervisorflows.WakeException {
		t.Helper()
		msg := supervisorflows.AlertsFeedMessage{ID: id, ChannelName: "alerts-truenas", Timestamp: g.clock.Now().Format(time.RFC3339),
			Fingerprint: "temp", Severity: severity, State: "firing", Title: "CPU temperature high"}
		env := supervisorflows.Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Now: g.clock.Now(), Guardrails: config.DefaultGuardrails()}
		res, err := flow.IngestMessages(ctx, env, "truenas", "webhook:truenas", src, []supervisorflows.AlertsFeedMessage{msg})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range res.Wakes {
			e = e.Normalize(supervisorflows.AlertsFlowName, g.clock.Now())
			if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &e}); err != nil {
				t.Fatal(err)
			}
		}
		return res.Wakes
	}

	first := ingest("w1", "warning")
	if len(first) != 1 {
		t.Fatalf("warning wakes = %+v, want one", first)
	}
	g.prompt()
	g.settle()
	// The supervisor records its follow-up under its own kind, with the
	// alert's cause, and the operator answers it.
	es := NewEscalationStore(g.store, g.clock)
	rec, _, err := es.Record(ctx, EscalationFields{Kind: "alert-follow-up", Repo: "hub-1", Target: "temp", Summary: "CPU temperature high",
		AlertSeverity: "warning", Cause: first[0].Facts[supervisorflows.FactCause].(string)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, rec.ID, "fan replacement is on the way", "", "", ""); err != nil {
		t.Fatal(err)
	}

	g.clock.Advance(10 * time.Minute)
	if w := ingest("w2", "warning"); len(w) != 0 {
		t.Fatalf("same warning again woke %+v, want quiet", w)
	}
	g.clock.Advance(10 * time.Minute)
	if w := ingest("w3", "critical"); len(w) != 1 {
		t.Fatalf("critical firing wakes = %+v, want one", w)
	}
	if wake := g.prompt(); !strings.Contains(wake, "[escalation "+rec.ID+"] [worsened]") {
		t.Fatalf("critical wake = %q, want it to reopen escalation %s", wake, rec.ID)
	}
	got := escalationByID(t, g.state(), rec.ID)
	if !got.NeedsDecision() || got.Severity != supervisorflows.Sev1 || !strings.Contains(got.WhatChanged, "alert severity warning->critical") {
		t.Fatalf("after the critical firing = %+v, want a sev1 needs_decision saying alert severity warning->critical", got)
	}
}

// TestParkedEscalationReopensWhenItGetsWorse: a parked card covers the state it
// was parked in. A second failing disk on the same bead (wake, record or
// update) is worse and shows the card again at once, saying what changed; the
// same state stays parked.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestParkedEscalationReopensWhenItGetsWorse(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	es := NewEscalationStore(NewStore(testHome(t)), clock)
	parked := func(kind string) EscalationRecord {
		t.Helper()
		rec, _, err := es.Record(ctx, EscalationFields{Kind: kind, Repo: "tehomio/tevel", Target: "leviathan", BeadID: "tevel-j7xx",
			Summary: "pool leviathan degraded", AtRisk: []string{"redundancy"}, ConditionRank: new(1)})
		if err != nil {
			t.Fatal(err)
		}
		if rec, err = es.ParkWithOptions(ctx, rec.ID, "replacement disk ordered", "a second leviathan disk shows errors", ParkOptions{OperatorAck: "operator"}); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	assertReopened := func(name string, got EscalationRecord) {
		t.Helper()
		if !got.NeedsDecision() || got.WhatChanged != "condition 1->2" || got.ParkedReason != "" || !got.ParkedAt.IsZero() {
			t.Fatalf("%s: %+v, want needs_decision saying condition 1->2 with the park cleared", name, got)
		}
	}

	// Record of the same subject, not worse: stays parked.
	rec := parked("disk-errors")
	same, _, err := es.Record(ctx, EscalationFields{Kind: "pool-degraded", Repo: "tehomio/tevel", Target: "leviathan", BeadID: "tevel-j7xx",
		Summary: "pool leviathan degraded", AtRisk: []string{"redundancy"}, ConditionRank: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	if same.ID != rec.ID || !same.IsParked() {
		t.Fatalf("same state = %+v, want it merged and still parked", same)
	}
	// Record of the same bead with a second failing disk: reopens.
	worse, _, err := es.Record(ctx, EscalationFields{Kind: "pool-degraded", Repo: "tehomio/tevel", Target: "leviathan", BeadID: "tevel-j7xx",
		Summary: "second disk failing", AtRisk: []string{"redundancy"}, ConditionRank: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	if worse.ID != rec.ID {
		t.Fatalf("worse record opened %s, want it merged into %s", worse.ID, rec.ID)
	}
	assertReopened("record", worse)

	// Update with a worse state: reopens.
	if _, err := es.Resolve(ctx, rec.ID, "test", true); err != nil {
		t.Fatal(err)
	}
	rec = parked("disk-errors")
	got, err := es.Update(ctx, rec.ID, EscalationFields{ConditionRank: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	assertReopened("update", got)

	// A flow wake about the same bead with a worse state: reopens and is
	// tagged worsened.
	now := clock.Now()
	var s RuntimeState
	wake := func(rank int) supervisorflows.WakeException {
		return supervisorflows.WakeException{
			Kind: "pool-degraded", Severity: supervisorflows.WakeEscalate, Repo: "tehomio/tevel", Target: "leviathan", Summary: "pool degraded",
			Facts: map[string]any{supervisorflows.FactBead: "tevel-j7xx", supervisorflows.FactAtRisk: []any{"redundancy"}, supervisorflows.FactConditionRank: rank},
		}.Normalize("alerts", now)
	}
	first := seedEscalation(&s, wake(1), false, now, time.Time{})
	s.Escalations[0].Disposition, s.Escalations[0].ParkedReason, s.Escalations[0].ParkedAt = EscalationDispositionParked, "ordered", now
	if res := seedEscalation(&s, wake(1), false, now, time.Time{}); res.WhatChanged != "" || !s.Escalations[0].IsParked() {
		t.Fatalf("same wake: %+v / %+v, want it still parked", res, s.Escalations[0])
	}
	res := seedEscalation(&s, wake(2), false, now, time.Time{})
	if res.ID != first.ID || res.WhatChanged != "condition 1->2" {
		t.Fatalf("worse wake = %+v, want it to reopen %s worsened", res, first.ID)
	}
	assertReopened("wake", s.Escalations[0])
}

// TestQuietAlertNeverClosesASev1 drives the real alerts flow: two warning
// alerts go quiet past the quiet window. The one the supervisor marked
// redundancy at risk (a sev1) stays open, silence is not a fix; the plain
// warning closes, and the answer to the sev1 is kept. A resolve of the
// sev1's alert closes it and forgets the answer.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestQuietAlertNeverClosesASev1(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock()
	es := NewEscalationStore(NewStore(testHome(t)), clock)
	flow := &supervisorflows.AlertsFlow{StateStore: &supervisorflows.FakeAlertsStateStore{}}
	src := config.AlertSource{Enabled: true, Provider: "grafana", Transport: "http", TargetRepo: "hub-1", ChannelPatterns: config.StringList{"alerts-*"}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	env := func(cleared *[]string) supervisorflows.Env {
		return supervisorflows.Env{Config: cfg, Now: clock.Now(), Guardrails: config.DefaultGuardrails(),
			Clear: func(c string) { *cleared = append(*cleared, c) }}
	}
	ingest := func(id, fp, title, state string) []string {
		t.Helper()
		var cleared []string
		msg := supervisorflows.AlertsFeedMessage{ID: id, ChannelName: "alerts-grafana", Timestamp: clock.Now().Format(time.RFC3339),
			Fingerprint: fp, Severity: "warning", State: state, Title: title}
		res, err := flow.IngestMessages(ctx, env(&cleared), "grafana", "webhook:grafana", src, []supervisorflows.AlertsFeedMessage{msg})
		if err != nil {
			t.Fatal(err)
		}
		if state == "firing" {
			cause, _ := res.Wakes[0].Facts[supervisorflows.FactCause].(string)
			return []string{cause}
		}
		return cleared
	}
	record := func(cause string, atRisk []string) EscalationRecord {
		t.Helper()
		rec, _, err := es.Record(ctx, EscalationFields{Kind: "alert-follow-up", Repo: "hub-1", Target: cause, Summary: "alert", Cause: cause, AtRisk: atRisk})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	apply := func(cleared []string) {
		t.Helper()
		if _, err := es.Store.Update(func(s *RuntimeState) { clearCauses(s, supervisorflows.AlertsFlowName, cleared, clock.Now()) }); err != nil {
			t.Fatal(err)
		}
	}
	risky := record(ingest("m1", "nas-temp", "NAS fan stopped", "firing")[0], []string{"redundancy"})
	plain := record(ingest("m2", "api-latency", "API latency high", "firing")[0], nil)
	if risky.Severity != supervisorflows.Sev1 || plain.Severity != supervisorflows.Sev2 {
		t.Fatalf("records = %s / %s, want sev1 and sev2", risky.Severity, plain.Severity)
	}
	if _, err := es.Answer(ctx, risky.ID, "disk ordered", "", "", ""); err != nil {
		t.Fatal(err)
	}

	clock.Advance(time.Duration(config.DefaultQuietClearMinutes+60) * time.Minute)
	var cleared []string
	if _, err := flow.Tick(ctx, env(&cleared)); err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 2 {
		t.Fatalf("quiet tick cleared %v, want both alerts", cleared)
	}
	apply(cleared)
	st, _ := es.Store.Load()
	if len(st.Escalations) != 1 || st.Escalations[0].ID != risky.ID {
		t.Fatalf("after the quiet window = %+v, want only the sev1 left open", st.Escalations)
	}
	if _, ok := st.Answers[st.Escalations[0].Subject]; !ok {
		t.Fatalf("after the quiet window answers = %+v, want the answer to the open sev1 kept", st.Answers)
	}

	apply(ingest("m3", "nas-temp", "NAS fan stopped", "resolved"))
	if st, _ = es.Store.Load(); len(st.Escalations) != 0 || len(st.Answers) != 0 {
		t.Fatalf("after the resolve = %+v, answers %+v, want the sev1 closed and its answer forgotten", st.Escalations, st.Answers)
	}
}

// TestWorseAlertNeverLowersASev1 drives the real alerts flow: the supervisor
// marks a warning alert redundancy at risk (a sev1), the operator parks or
// answers it, and the same alert fires again as major. Getting worse reopens
// the card and keeps it sev1 with redundancy still at risk: the new wake's
// own facts (a major, nothing named at risk) never lower it. A blocking
// release failure answered and dismissed, then worse without the blocking
// fact, reopens from the answer memory still blocking: a later write that
// re-derives its severity keeps it sev1.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestWorseAlertNeverLowersASev1(t *testing.T) {
	for _, settle := range []string{"parked", "answered", "answered and dismissed"} {
		t.Run(settle, func(t *testing.T) {
			ctx := context.Background()
			clock := newFakeClock()
			es := NewEscalationStore(NewStore(testHome(t)), clock)
			flow := &supervisorflows.AlertsFlow{StateStore: &supervisorflows.FakeAlertsStateStore{}}
			src := config.AlertSource{Enabled: true, Provider: "grafana", Transport: "http", TargetRepo: "hub-1", ChannelPatterns: config.StringList{"alerts-*"}}
			env := supervisorflows.Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Guardrails: config.DefaultGuardrails()}
			seed := func(id, severity string) seedResult {
				t.Helper()
				env.Now = clock.Now()
				msg := supervisorflows.AlertsFeedMessage{ID: id, ChannelName: "alerts-grafana", Timestamp: clock.Now().Format(time.RFC3339),
					Fingerprint: "nas-fan", Severity: severity, State: "firing", Title: "NAS fan stopped"}
				res, err := flow.IngestMessages(ctx, env, "grafana", "webhook:grafana", src, []supervisorflows.AlertsFeedMessage{msg})
				if err != nil || len(res.Wakes) != 1 {
					t.Fatalf("IngestMessages(%s) = %+v, %v, want one wake", severity, res.Wakes, err)
				}
				e := res.Wakes[0].Normalize(supervisorflows.AlertsFlowName, clock.Now())
				var out seedResult
				if _, err := es.Store.Update(func(s *RuntimeState) { out = seedEscalation(s, e, false, clock.Now(), time.Time{}) }); err != nil {
					t.Fatal(err)
				}
				return out
			}
			first := seed("m1", "warning")
			rec, err := es.Update(ctx, first.ID, EscalationFields{AtRisk: []string{"redundancy"}, Escalate: true})
			if err != nil || rec.Severity != supervisorflows.Sev1 {
				t.Fatalf("Update = %+v, %v, want a sev1", rec, err)
			}
			if settle == "parked" {
				_, err = es.ParkWithOptions(ctx, rec.ID, "replacement fan ordered", "fan replaced", ParkOptions{OperatorAck: "operator"})
			} else {
				_, err = es.Answer(ctx, rec.ID, "replacement fan ordered", "", "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if settle == "answered and dismissed" { // only the answer memory is left
				if _, err := es.Resolve(ctx, rec.ID, "dismissed", false); err != nil {
					t.Fatal(err)
				}
			}

			clock.Advance(10 * time.Minute)
			res := seed("m2", "major")
			if res.ID == "" || res.WhatChanged == "" {
				t.Fatalf("major firing = %+v, want it to reopen the card", res)
			}
			st, err := es.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			got := escalationByID(t, st, res.ID)
			if !got.NeedsDecision() || got.Severity != supervisorflows.Sev1 || !slices.Contains(got.AtRisk, "redundancy") {
				t.Fatalf("after the major firing = %+v, want a sev1 needs_decision with redundancy at risk", got)
			}
		})
	}

	t.Run("blocking answered and dismissed", func(t *testing.T) {
		ctx := context.Background()
		clock := newFakeClock()
		es := NewEscalationStore(NewStore(testHome(t)), clock)
		seed := func(facts map[string]any) seedResult {
			t.Helper()
			e := supervisorflows.WakeException{
				Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate, Repo: "hub-1", Target: "ep-2", Summary: "release failed",
				Facts: facts,
			}.Normalize(supervisorflows.CloseoutFlowName, clock.Now())
			var out seedResult
			if _, err := es.Store.Update(func(s *RuntimeState) { out = seedEscalation(s, e, false, clock.Now(), time.Time{}) }); err != nil {
				t.Fatal(err)
			}
			return out
		}
		first := seed(map[string]any{"epic": "ep-2", supervisorflows.FactAtRisk: []any{"release"}, supervisorflows.FactBlocking: true, supervisorflows.FactConditionRank: 1})
		if _, err := es.Answer(ctx, first.ID, "rerunning the release", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := es.Resolve(ctx, first.ID, "dismissed", false); err != nil {
			t.Fatal(err)
		}
		clock.Advance(10 * time.Minute)
		res := seed(map[string]any{"epic": "ep-2", supervisorflows.FactAtRisk: []any{"release"}, supervisorflows.FactConditionRank: 2})
		if res.ID == "" || res.WhatChanged == "" {
			t.Fatalf("worse release failure = %+v, want it to reopen the card", res)
		}
		rec, err := es.Update(ctx, res.ID, EscalationFields{Diagnosis: "x"})
		if err != nil || !rec.NeedsDecision() || rec.Severity != supervisorflows.Sev1 || !rec.Blocking {
			t.Fatalf("after a diagnosis = %+v, %v, want a blocking sev1 needs_decision", rec, err)
		}
	})
}

// TestWarningDiskAlertOpensASev1Card drives the real alerts flow into the
// runner: a failing-disk alert labelled only "warning" is an actionable
// new-alert wake, and still opens a sev1 card at once.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestWarningDiskAlertOpensASev1Card(t *testing.T) {
	ctx := context.Background()
	g := newTriageRig(t)
	g.prompt() // bootstrap
	g.settle()
	flow := &supervisorflows.AlertsFlow{StateStore: &supervisorflows.FakeAlertsStateStore{}}
	src := config.AlertSource{Enabled: true, Provider: "grafana", Transport: "http", TargetRepo: "hub-1", ChannelPatterns: config.StringList{"alerts-*"}}
	msg := supervisorflows.AlertsFeedMessage{ID: "d1", ChannelName: "alerts-storage", Timestamp: g.clock.Now().Format(time.RFC3339),
		Fingerprint: "sda", Severity: "warning", State: "firing", Title: "ProxmoxSmartSectorErrors"}
	env := supervisorflows.Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Now: g.clock.Now(), Guardrails: config.DefaultGuardrails()}
	res, err := flow.IngestMessages(ctx, env, "grafana", "webhook:grafana", src, []supervisorflows.AlertsFeedMessage{msg})
	if err != nil || len(res.Wakes) != 1 || res.Wakes[0].Severity != supervisorflows.WakeActionable {
		t.Fatalf("IngestMessages = %+v, %v, want one actionable wake", res.Wakes, err)
	}
	e := res.Wakes[0].Normalize(supervisorflows.AlertsFlowName, g.clock.Now())
	if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &e}); err != nil {
		t.Fatal(err)
	}
	if wake := g.prompt(); !strings.Contains(wake, "[escalation ") {
		t.Fatalf("wake = %q, want it to name the card it opened", wake)
	}
	g.settle()
	if rec := g.escalation(); rec.Severity != supervisorflows.Sev1 || !rec.NeedsDecision() {
		t.Fatalf("card = %+v, want a sev1 needs_decision", rec)
	}
}

// TestUnattributedReanswerPreservesOperatorAttributionAndAdminOverrides pins
// that re-answering an escalation without actor/role (such as a local CLI
// `escalation answer` call) preserves an existing non-admin answerer's
// attribution and information-only mark on both the record and answer memory,
// while an explicit admin answer supersedes it.
func TestUnattributedReanswerPreservesOperatorAttributionAndAdminOverrides(t *testing.T) {
	ctx := context.Background()
	es := NewEscalationStore(NewStore(testHome(t)), newFakeClock())

	// Fresh escalation answered locally (no actor/role) remains trusted.
	fresh, _, err := es.Record(ctx, EscalationFields{Kind: "reboot-needed", Repo: "r", Target: "local-1", Summary: "reboot"})
	if err != nil {
		t.Fatal(err)
	}
	localAns, err := es.Answer(ctx, fresh.ID, "handled locally", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if localAns.AnsweredBy != "" || localAns.AnswerRole != "" || localAns.AnswerInformationOnly {
		t.Fatalf("fresh local answer = %+v, want empty actor/role and not information-only", localAns)
	}

	// Operator answers via Hub, then local CLI re-records with a chore bead.
	rec, _, err := es.Record(ctx, EscalationFields{Kind: "reboot-needed", Repo: "r", Target: "op-1", Summary: "reboot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, rec.ID, "yes, deploy", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	reanswered, err := es.Answer(ctx, rec.ID, "noted in chat", "lotan-c1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if reanswered.AnsweredBy != "oidc:ada" || reanswered.AnswerRole != "operator" || !reanswered.AnswerInformationOnly {
		t.Fatalf("reanswered record = %+v, want oidc:ada/operator with AnswerInformationOnly=true", reanswered)
	}
	st, err := es.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	mem, ok := st.Answers[rec.Subject]
	if !ok || mem.Actor != "oidc:ada" || mem.Role != "operator" || mem.ChoreBead != "lotan-c1" || mem.Text != "noted in chat" {
		t.Fatalf("answer memory = %+v (ok=%v), want oidc:ada/operator with chore bead lotan-c1", mem, ok)
	}

	// Explicit Hub admin answer supersedes operator attribution and clears AnswerInformationOnly.
	overridden, err := es.Answer(ctx, rec.ID, "approved by admin", "", "oidc:boss", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if overridden.AnsweredBy != "oidc:boss" || overridden.AnswerRole != "admin" || overridden.AnswerInformationOnly {
		t.Fatalf("admin override = %+v, want oidc:boss/admin with AnswerInformationOnly=false", overridden)
	}
	st, err = es.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if mem := st.Answers[rec.Subject]; mem.Actor != "oidc:boss" || mem.Role != "admin" {
		t.Fatalf("memory after admin override = %+v, want oidc:boss/admin", mem)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestReleaseFailedInProgressTriagesSev2AndPromotesToSev1OnFailure(t *testing.T) {
	ctx := context.Background()
	g := newTriageRig(t)
	g.prompt() // bootstrap
	g.settle()
	send := func(e supervisorflows.WakeException) {
		t.Helper()
		if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &e}); err != nil {
			t.Fatal(err)
		}
	}

	// Non-blocking release-failed (in-progress CI past 5m wait) seeds as triaging sev2.
	send(supervisorflows.WakeException{
		Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate,
		Repo: "hub-1", Target: "20", Summary: "Release Please PR #20: CI is still running after 5 minutes",
		DedupKey: "closeout|release-failed|hub-1|20|sha1|pending",
		Facts: map[string]any{
			"pr": 20, "head_sha": "sha1", "ci_state": "pending",
			supervisorflows.FactAtRisk: []any{supervisorflows.AtRiskRelease},
			supervisorflows.FactImpact: "Release Please PR #20 is still waiting for CI to finish before it can merge",
		},
	}.Normalize(supervisorflows.CloseoutFlowName, g.clock.Now()))
	if wake := g.prompt(); !strings.Contains(wake, "[triaging escalation ") {
		t.Fatalf("in-progress release-failed wake = %q, want triaging escalation", wake)
	}
	g.settle()
	rec := g.escalation()
	if rec.Severity != supervisorflows.Sev2 || !rec.IsTriaging() || rec.Blocking {
		t.Fatalf("seeded in-progress = %+v, want sev2 triaging non-blocking", rec)
	}

	// Subsequent actual CI failure on the same PR subject promotes the triaging record to sev1 needs_decision.
	send(supervisorflows.WakeException{
		Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate,
		Repo: "hub-1", Target: "20", Summary: "Release Please PR #20: CI is red on the Release Please PR",
		DedupKey: "closeout|release-failed|hub-1|20|sha1",
		Facts: map[string]any{
			"pr": 20, "head_sha": "sha1", "ci_state": "failure",
			supervisorflows.FactAtRisk:   []any{supervisorflows.AtRiskRelease},
			supervisorflows.FactBlocking: true,
			supervisorflows.FactImpact:   "Release Please PR #20 cannot merge: the release is stuck and nothing behind it ships",
		},
	}.Normalize(supervisorflows.CloseoutFlowName, g.clock.Now()))
	if wake := g.prompt(); strings.Contains(wake, "[triaging") || !strings.Contains(wake, "[escalation "+rec.ID+"]") {
		t.Fatalf("promoted failure wake = %q, want untriaged escalation %s", wake, rec.ID)
	}
	g.settle()
	got := escalationByID(t, g.state(), rec.ID)
	if got.Severity != supervisorflows.Sev1 || !got.NeedsDecision() || !got.Blocking {
		t.Fatalf("after CI failure = %+v, want sev1 needs_decision blocking", got)
	}

	// A self_release release-failed wake (actual release.yml failure, sev2)
	// is not closeout's pending CI wait and opens untriaged (needs_decision).
	send(supervisorflows.WakeException{
		Kind: supervisorflows.WakeReleaseFailed, Severity: supervisorflows.WakeEscalate,
		Repo: "hub-1", Target: "v0.1.2", Summary: "self-release v0.1.2 failed: release.yml failure",
		DedupKey: "self_release|release-failed|v0.1.2|https://example/run/7|release.yml failure",
		Facts: map[string]any{
			"tag": "v0.1.2", "sha": "sha2", "detail": "release.yml failure", "run_url": "https://example/run/7",
		},
	}.Normalize(supervisorflows.SelfReleaseFlowName, g.clock.Now()))
	if wake := g.prompt(); strings.Contains(wake, "[triaging") || !strings.Contains(wake, "[escalation ") {
		t.Fatalf("self_release release-failed wake = %q, want untriaged escalation", wake)
	}
	g.settle()
	var selfRel *EscalationRecord
	for i := range g.state().Escalations {
		e := g.state().Escalations[i]
		if e.Flow == supervisorflows.SelfReleaseFlowName && e.Target == "v0.1.2" {
			selfRel = &e
			break
		}
	}
	if selfRel == nil || !selfRel.NeedsDecision() || selfRel.IsTriaging() {
		t.Fatalf("self_release release-failed record = %+v, want open needs_decision (not triaging)", selfRel)
	}
}
