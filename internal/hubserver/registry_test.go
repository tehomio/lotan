package hubserver

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func drain(ch <-chan Change) []Change {
	var out []Change
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestRegistryLifecycle(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	events, cancel := reg.Subscribe()
	defer cancel()

	id, oldSession := reg.Register(registerRequest("tevel"))
	oldDone, err := reg.Session(id, oldSession)
	if err != nil {
		t.Fatal(err)
	}
	id2, session := reg.Register(registerRequest("tevel"))
	if id2 != id {
		t.Fatalf("re-register changed the id: %s -> %s", id, id2)
	}
	if other, _ := reg.Register(registerRequest("other")); other == id {
		t.Fatal("a different repo key got the same client id")
	}
	select {
	case <-oldDone:
	default:
		t.Fatal("superseded session's done channel is still open")
	}
	if err := reg.Touch(id, oldSession); !errors.Is(err, ErrSupersededSession) {
		t.Fatalf("Touch(old session) = %v, want ErrSupersededSession", err)
	}
	if err := reg.Forget(id); !errors.Is(err, ErrClientLive) {
		t.Fatalf("Forget(live) = %v, want ErrClientLive", err)
	}
	if _, err := reg.State(id); !errors.Is(err, ErrNoState) {
		t.Fatalf("State before push = %v, want ErrNoState", err)
	}
	if err := reg.SetState(id, session, &hubpb.RepoState{ComposedAt: "2026-12-07T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	drain(events)

	// Silence past staleAfter: stale, published once, state kept.
	clock.t = clock.t.Add(31 * time.Second)
	reg.Sweep()
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeClients {
		t.Fatalf("sweep events = %v, want one clients change", got)
	}
	if st := reg.List().GetClients()[1]; st.GetClientId() != id || st.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_STALE {
		t.Fatalf("client after silence = %v, want stale", st)
	}
	if st, err := reg.State(id); err != nil || st.GetComposedAt() != "2026-12-07T10:00:00Z" {
		t.Fatalf("State while stale = %v, %v", st, err)
	}

	// A heartbeat revives it; then a stale client can be forgotten.
	if err := reg.Touch(id, session); err != nil {
		t.Fatal(err)
	}
	if live, _ := reg.Live(id); !live {
		t.Fatal("heartbeat did not make the client live again")
	}
	clock.t = clock.t.Add(31 * time.Second)
	if err := reg.Forget(id); err != nil {
		t.Fatalf("Forget(stale) = %v", err)
	}
	if _, err := reg.State(id); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("State after Forget = %v, want ErrClientNotFound", err)
	}

	// forgetAfter drops the remaining silent client.
	clock.t = clock.t.Add(2 * time.Hour)
	reg.Sweep()
	if n := len(reg.List().GetClients()); n != 0 {
		t.Fatalf("%d clients left after forgetAfter, want 0", n)
	}
}

func TestSlowSubscriberGetsResyncWithoutBlocking(t *testing.T) {
	reg := NewRegistry(time.Minute, 0, nil)
	events, cancel := reg.Subscribe()
	defer cancel()
	for range subscriberBuffer + 10 {
		reg.Register(registerRequest("tevel"))
	}
	got := drain(events)
	if len(got) == 0 || got[0].Kind != ChangeResync {
		t.Fatalf("slow subscriber events %v, want a resync in place of the dropped changes", got)
	}
}

func TestRegistrySupervisorLifecycle(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	reg.SetSupervisorTimeouts(5*time.Minute, 30*time.Minute)
	events, cancel := reg.Subscribe()
	defer cancel()

	info := reg.HeartbeatSupervisor(&hubpb.SupervisorHeartbeat{
		SupervisorId:     "host-1:term-1",
		Host:             "host-1",
		StatusText:       "watching 2 repos",
		TerminalClientId: "client-1",
		TerminalId:       "term-1",
		ManagedRepos:     []string{"tehomio/tevel"},
	})
	if info.GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE || info.GetTerminalMachine() != "local" {
		t.Fatalf("HeartbeatSupervisor = %v, want live with default machine local", info)
	}
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("heartbeat events = %v, want one supervisors change", got)
	}

	// Silence past stale threshold: stale, published once.
	clock.t = clock.t.Add(6 * time.Minute)
	reg.Sweep()
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("stale sweep events = %v, want one supervisors change", got)
	}
	list := reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE {
		t.Fatalf("Supervisors after silence = %v, want stale", list)
	}

	// Silence past forget threshold: dropped.
	clock.t = clock.t.Add(30 * time.Minute)
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("forget sweep events = %v, want one supervisors change", got)
	}
	if got := reg.Supervisors().GetSupervisors(); len(got) != 0 {
		t.Fatalf("Supervisors after forget = %v, want empty", got)
	}

	// Explicit removal of unknown supervisor returns ErrSupervisorNotFound.
	if err := reg.RemoveSupervisor("missing"); !errors.Is(err, ErrSupervisorNotFound) {
		t.Fatalf("RemoveSupervisor(missing) = %v, want ErrSupervisorNotFound", err)
	}
}

func TestRegistryManagedSupervisorDegradedStatus(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	reg.SetSupervisorTimeouts(5*time.Minute, 30*time.Minute)

	reg.ConnectSupervisorAs("sup-1", "arinn-desktop", "supervisor", nil, nil)
	if err := reg.SetSupervisorRuntime("sup-1", &hubpb.SupervisorRuntimeState{
		SupervisorId:   "sup-1",
		Degraded:       true,
		DegradedReason: "session recycle loop: 3 consecutive sessions recycled within 10m0s without completing a wake",
	}); err != nil {
		t.Fatal(err)
	}

	list := reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_DEGRADED ||
		!strings.Contains(list[0].GetDegradedReason(), "recycle loop") {
		t.Fatalf("Supervisors while degraded = %v, want DEGRADED with reason", list)
	}

	// Silence past stale threshold must report STALE, not DEGRADED.
	clock.t = clock.t.Add(6 * time.Minute)
	list = reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE || list[0].GetDegradedReason() != "" {
		t.Fatalf("Supervisors after silence = %v, want STALE with empty reason", list)
	}

	// Recovering clears degraded and reports LIVE again.
	if err := reg.SetSupervisorRuntime("sup-1", &hubpb.SupervisorRuntimeState{
		SupervisorId: "sup-1",
		Degraded:     false,
	}); err != nil {
		t.Fatal(err)
	}
	list = reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE || list[0].GetDegradedReason() != "" {
		t.Fatalf("Supervisors after recovery = %v, want LIVE with empty reason", list)
	}
}

func TestRegistryDisconnectedDegradedSupervisorNeverLive(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	reg.SetSupervisorTimeouts(5*time.Minute, 30*time.Minute)

	reg.ConnectSupervisorAs("sup-1", "arinn-desktop", "supervisor", nil, nil)
	if err := reg.SetSupervisorRuntime("sup-1", &hubpb.SupervisorRuntimeState{
		SupervisorId:   "sup-1",
		Degraded:       true,
		DegradedReason: "session recycle loop",
	}); err != nil {
		t.Fatal(err)
	}

	// Dropping the managed stream must never flip a degraded supervisor to LIVE.
	reg.DisconnectSupervisor("sup-1")
	list := reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_DEGRADED {
		t.Fatalf("Supervisors after degraded disconnect = %v, want DEGRADED (not LIVE)", list)
	}

	// A terminal heartbeat reusing the same supervisor id must not inherit the stale degraded state.
	reg.HeartbeatSupervisor(&hubpb.SupervisorHeartbeat{SupervisorId: "sup-1", Host: "term-box"})
	list = reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE || list[0].GetDegradedReason() != "" {
		t.Fatalf("Supervisors after terminal heartbeat = %v, want LIVE with empty DegradedReason", list)
	}
}

// TestRegistryNeedsYouCountsOnlyCheckedSev1: needs-you holds only an open,
// unanswered sev1 (or a legacy empty severity), and only once the hub checked
// it or the check grace passed; everything else open and not triaging, plus
// the recently closed, is digest. A new or worsened sev1 goes to the hook.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-e0sn4
func TestRegistryNeedsYouCountsOnlyCheckedSev1(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)}
	r := NewRegistry(time.Minute, 0, clock.now)
	hooked := make(chan string, 8)
	r.SetOnNewSev1(func(_ string, e *hubpb.SupervisorEscalation) { hooked <- e.GetId() })
	if _, ok := r.ConnectSupervisorAs("s1", "box", RoleSupervisor, nil, nil); !ok {
		t.Fatal("connect")
	}
	push := func(escs ...*hubpb.SupervisorEscalation) {
		t.Helper()
		if err := r.SetSupervisorRuntime("s1", &hubpb.SupervisorRuntimeState{
			Escalations:    escs,
			RecentlyClosed: []*hubpb.SupervisorEscalation{{Id: "gone", CloseReason: "cause cleared"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	counts := func() (needsYou, open, digest int32) {
		info := r.Supervisors().GetSupervisors()[0]
		return info.GetNeedsYouEscalations(), info.GetOpenEscalations(), info.GetDigestEscalations()
	}
	disk := &hubpb.SupervisorEscalation{Id: "disk", Severity: "sev1", Disposition: "needs_decision"}
	legacy := &hubpb.SupervisorEscalation{Id: "legacy"} // older runner: no severity, counted fail safe
	rest := []*hubpb.SupervisorEscalation{
		{Id: "fyi", Severity: "sev3"},
		{Id: "decide", Severity: "sev2", Disposition: "needs_decision"},
		{Id: "said", Severity: "sev1", Disposition: "answered", Answer: "replacement on the way"},
		{Id: "later", Severity: "sev1", Disposition: "parked"},
		{Id: "verify", Severity: "sev1", Disposition: "triaging"},
	}
	push(append([]*hubpb.SupervisorEscalation{disk, legacy}, rest...)...)
	hooks := []string{<-hooked, <-hooked}
	if !slices.Contains(hooks, "disk") || !slices.Contains(hooks, "legacy") {
		t.Fatalf("hooked = %v, want disk and legacy", hooks)
	}
	// Before the check, the sev1s wait (and sit in the digest).
	if n, open, digest := counts(); n != 0 || open != 4 || digest != 7 {
		t.Fatalf("before the check: needs you %d open %d digest %d, want 0, 4, 7", n, open, digest)
	}
	r.MarkEscalationChecked("s1", "disk", clock.t)
	st, err := r.SupervisorRuntime("s1")
	if err != nil {
		t.Fatal(err)
	}
	if e := st.GetEscalations()[0]; !e.GetNeedsYou() || e.GetCheckedAt() != "2026-12-24T05:00:00Z" {
		t.Fatalf("checked disk = %v, want needs you with checked_at", e)
	}
	if n, _, digest := counts(); n != 1 || digest != 6 {
		t.Fatalf("after the check: needs you %d digest %d, want 1 and 6", n, digest)
	}
	// The unchecked legacy one fails open after the grace.
	clock.t = clock.t.Add(EscalationCheckGrace)
	if n, _, _ := counts(); n != 2 {
		t.Fatalf("after the grace: needs you %d, want 2", n)
	}
	// The same state again is not new; a worsening re-arms the check.
	push(append([]*hubpb.SupervisorEscalation{disk, legacy}, rest...)...)
	worse := &hubpb.SupervisorEscalation{Id: "disk", Severity: "sev1", WhatChanged: "condition 1->2"}
	push(worse, legacy)
	if got := <-hooked; got != "disk" {
		t.Fatalf("hooked = %q, want the worsened disk", got)
	}
	select {
	case got := <-hooked:
		t.Fatalf("unexpected hook for %q", got)
	default:
	}
	if n, _, _ := counts(); n != 1 {
		t.Fatalf("after the worsening: needs you %d, want 1 (the legacy one; the disk waits for its check)", n)
	}
}

// TestRegistryPublishesNeedsYouWhenTheCheckGraceRunsOut: a sev1 that starts
// counting as needs-you because its check grace ran out is published, by the
// sweep or by a late check, once, so the live badge never waits for the next
// runtime push.
func TestRegistryPublishesNeedsYouWhenTheCheckGraceRunsOut(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)}
	r := NewRegistry(time.Minute, 0, clock.now)
	if _, ok := r.ConnectSupervisorAs("s1", "box", RoleSupervisor, nil, nil); !ok {
		t.Fatal("connect")
	}
	events, cancel := r.Subscribe()
	defer cancel()
	updates, cancelSup, err := r.SubscribeSupervisor("s1")
	if err != nil {
		t.Fatal(err)
	}
	defer cancelSup()
	push := func(ids ...string) {
		t.Helper()
		var escs []*hubpb.SupervisorEscalation
		for _, id := range ids {
			escs = append(escs, &hubpb.SupervisorEscalation{Id: id, Severity: "sev1", Disposition: "needs_decision"})
		}
		if err := r.SetSupervisorRuntime("s1", &hubpb.SupervisorRuntimeState{Escalations: escs}); err != nil {
			t.Fatal(err)
		}
		drain(events)
		drainUpdates(updates)
	}
	published := func(what string, want bool) {
		t.Helper()
		got, ups := drain(events), drainUpdates(updates)
		if !want {
			if len(got) != 0 || len(ups) != 0 {
				t.Fatalf("%s: events %v, supervisor updates %v, want none", what, got, ups)
			}
			return
		}
		if len(got) != 1 || got[0].Kind != ChangeSupervisors {
			t.Fatalf("%s: events %v, want one supervisors change", what, got)
		}
		if len(ups) != 1 || ups[0].State == nil {
			t.Fatalf("%s: supervisor updates %v, want one stamped state", what, ups)
		}
		for _, e := range ups[0].State.GetEscalations() {
			if !e.GetNeedsYou() {
				t.Fatalf("%s: escalation %s does not need you in the published state", what, e.GetId())
			}
		}
	}

	// The sweep publishes the grace running out, once.
	push("disk")
	clock.t = clock.t.Add(EscalationCheckGrace)
	r.Sweep()
	published("sweep after the grace", true)
	r.Sweep()
	published("second sweep", false)
	r.MarkEscalationChecked("s1", "disk", clock.t)
	published("check of a sev1 already published", false)

	// A check stamped after the grace, before any sweep, publishes it too.
	push("disk", "pool")
	clock.t = clock.t.Add(EscalationCheckGrace + time.Second)
	r.MarkEscalationChecked("s1", "pool", clock.t)
	published("late check after the grace", true)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestRegistryNeedsYouIncludesOwnerDecisionsRegardlessOfSeverity(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)}
	r := NewRegistry(time.Minute, 0, clock.now)
	hooked := make(chan string, 16)
	r.SetOnNewSev1(func(_ string, e *hubpb.SupervisorEscalation) { hooked <- e.GetId() })
	if _, ok := r.ConnectSupervisorAs("s1", "box", RoleSupervisor, nil, nil); !ok {
		t.Fatal("connect")
	}
	push := func(escs ...*hubpb.SupervisorEscalation) {
		t.Helper()
		if err := r.SetSupervisorRuntime("s1", &hubpb.SupervisorRuntimeState{Escalations: escs}); err != nil {
			t.Fatal(err)
		}
	}
	counts := func() (needsYou, digest int32) {
		info := r.Supervisors().GetSupervisors()[0]
		return info.GetNeedsYouEscalations(), info.GetDigestEscalations()
	}

	q := &hubpb.SupervisorEscalation{
		Id: "q-cost", Flow: "question", Kind: "worker-question", Severity: "sev2",
		Disposition: "needs_decision", Summary: "Approve $20 eval spend?",
	}
	parked := &hubpb.SupervisorEscalation{
		Id: "p-human", Flow: "unblock", Kind: "parked-needs-human", Severity: "sev2",
		Disposition: "needs_decision", Summary: "parked bead b-1 needs human decision",
	}
	decision := &hubpb.SupervisorEscalation{
		Id: "d-waiver", Flow: "release-pipeline", Kind: "release-plan-blocked", SuggestedAction: "owner-decision", Severity: "sev2",
		Disposition: "needs_decision", Summary: "Release plan blocked by release_hold",
	}
	held := &hubpb.SupervisorEscalation{
		Id: "h-blocker", Flow: "unblock", Kind: "blocker-held", Severity: "sev2",
		Disposition: "needs_decision", Summary: "blocker up1 carries no-auto",
	}
	routine := &hubpb.SupervisorEscalation{
		Id: "r-routine", Flow: "unblock", Kind: "epic-wedged", Severity: "sev2",
		Disposition: "needs_decision", Summary: "routine sev2 stays in digest",
	}
	retryingRelease := &hubpb.SupervisorEscalation{
		Id: "r-diag", Flow: "release-run", Kind: "release-needs-human", Severity: "sev2",
		Disposition: "needs_decision", Summary: "retrying diagnosis card without owner-decision stays in digest",
	}
	parkedDisp := &hubpb.SupervisorEscalation{
		Id: "q-parked", Flow: "question", Kind: "worker-question", Severity: "sev2",
		Disposition: "parked",
	}

	push(q, parked, decision, held, routine, retryingRelease, parkedDisp)
	wantHooks := []string{"d-waiver", "h-blocker", "p-human", "q-cost"}
	hooks := make([]string, 0, len(wantHooks))
	for range wantHooks {
		select {
		case id := <-hooked:
			hooks = append(hooks, id)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for hooks: received %v, want %v", hooks, wantHooks)
		}
	}
	slices.Sort(hooks)
	if !slices.Equal(hooks, wantHooks) {
		t.Fatalf("hooked = %v, want %v", hooks, wantHooks)
	}

	// Before check/grace, nothing counts as needs-you yet.
	if n, digest := counts(); n != 0 || digest != 7 {
		t.Fatalf("before check: needs_you=%d digest=%d, want 0, 7", n, digest)
	}

	// Check q-cost explicitly; the rest fail open after EscalationCheckGrace.
	r.MarkEscalationChecked("s1", "q-cost", clock.t)
	if n, digest := counts(); n != 1 || digest != 6 {
		t.Fatalf("after checking q-cost: needs_you=%d digest=%d, want 1, 6", n, digest)
	}
	clock.t = clock.t.Add(EscalationCheckGrace)
	if n, digest := counts(); n != 4 || digest != 3 {
		t.Fatalf("after grace: needs_you=%d digest=%d, want 4, 3", n, digest)
	}

	// Verify stamped runtime state: owner decisions are needs_you with severity still sev2;
	// routine sev2, non-owner-decision release card, and parked disposition stay needs_you=false.
	st, err := r.SupervisorRuntime("s1")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*hubpb.SupervisorEscalation{}
	for _, e := range st.GetEscalations() {
		byID[e.GetId()] = e
	}
	for _, id := range []string{"q-cost", "p-human", "d-waiver", "h-blocker"} {
		e := byID[id]
		if !e.GetNeedsYou() || e.GetSeverity() != "sev2" {
			t.Errorf("%s: needs_you=%v severity=%q, want true and sev2", id, e.GetNeedsYou(), e.GetSeverity())
		}
	}
	for _, id := range []string{"r-routine", "r-diag", "q-parked"} {
		if byID[id].GetNeedsYou() {
			t.Errorf("%s unexpectedly marked needs_you", id)
		}
	}

	// Re-pushing the same state does not re-trigger the hook (shown once).
	push(q, parked, decision, held, routine, retryingRelease, parkedDisp)
	select {
	case id := <-hooked:
		t.Fatalf("unexpected re-hook for unchanged escalation %q", id)
	default:
	}

	// Answering q-cost clears its needs_you and moves it to digest.
	qAnswered := &hubpb.SupervisorEscalation{
		Id: "q-cost", Flow: "question", Kind: "worker-question", Severity: "sev2",
		Disposition: "answered", Answer: "approved",
	}
	push(qAnswered, parked, decision, held, routine, retryingRelease, parkedDisp)
	if n, digest := counts(); n != 3 || digest != 4 {
		t.Fatalf("after answering q-cost: needs_you=%d digest=%d, want 3, 4", n, digest)
	}
	st, _ = r.SupervisorRuntime("s1")
	for _, e := range st.GetEscalations() {
		if e.GetId() == "q-cost" && e.GetNeedsYou() {
			t.Error("answered q-cost still marked needs_you")
		}
	}

	// Closing p-human removes it from needs_you.
	push(qAnswered, decision, held, routine, retryingRelease, parkedDisp)
	if n, digest := counts(); n != 2 || digest != 4 {
		t.Fatalf("after closing p-human: needs_you=%d digest=%d, want 2, 4", n, digest)
	}
}

func drainUpdates(ch <-chan SupervisorUpdate) []SupervisorUpdate {
	var out []SupervisorUpdate
	for {
		select {
		case u := <-ch:
			out = append(out, u)
		default:
			return out
		}
	}
}
