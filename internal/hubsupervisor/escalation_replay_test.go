package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// replayClock is the hub's settable clock.
type replayClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *replayClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *replayClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// replaySupervisor is a managed supervisor made of the real runtime pieces: a
// supervisorrun Store in a temp dir, a Runner over a fake harness (which
// seeds escalations from the wakes the hub delivers) and the Dispatcher that
// applies the hub's escalation commands. It is the hub's EscalationRelay and
// WakeSink, and pushes its runtime state into the real hubserver.Registry as
// the hub bridge does.
type replaySupervisor struct {
	t     *testing.T
	id    string
	store *supervisorrun.Store
	esc   *supervisorrun.EscalationStore
	d     *supervisorrun.Dispatcher
	reg   *hubserver.Registry
	now   func() time.Time

	// barrier receives the operator wake settle sends after the hub's wakes.
	barrier chan struct{}

	mu    sync.Mutex
	wakes []*hubpb.SupervisorWake
}

var (
	_ hubsupervisor.EscalationRelay = (*replaySupervisor)(nil)
	_ hubsupervisor.WakeSink        = (*replaySupervisor)(nil)
)

func newReplaySupervisor(t *testing.T, reg *hubserver.Registry, now func() time.Time) *replaySupervisor {
	t.Helper()
	s := &replaySupervisor{t: t, id: "arinn-desktop", reg: reg, now: now, barrier: make(chan struct{}, 16)}
	home := t.TempDir()
	t.Setenv("HOME", home) // the runtime keeps its state under the private home
	s.store = supervisorrun.NewStore(home)
	s.esc = supervisorrun.NewEscalationStore(s.store, nil)
	r, err := supervisorrun.NewRunner(supervisorrun.RunnerConfig{
		SupervisorID: s.id, Runtime: config.DefaultSupervisorRuntime(), Driver: newFakeHarness(), Store: s.store,
		Prompts: supervisorrun.PromptConfig{TriageTimeout: -1},
		OnWake: func(w supervisorrun.Wake) {
			if w.Source == "operator" {
				s.barrier <- struct{}{}
			}
		},
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.d = &supervisorrun.Dispatcher{Sink: r, Store: s.store}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("runner: %v", err)
		}
	})
	if _, ok := reg.ConnectSupervisorAs(s.id, "arinn", hubserver.RoleSupervisor, []string{"*"}, nil); !ok {
		t.Fatal("connecting the supervisor")
	}
	return s
}

// SendSupervisorWake delivers a hub wake to the runner as the hub bridge
// does: the details_json carries the whole exception.
func (s *replaySupervisor) SendSupervisorWake(ctx context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	s.wakes = append(s.wakes, w)
	s.mu.Unlock()
	var e supervisorflows.WakeException
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil {
		return 0, err
	}
	e.Kind, e.Repo, e.Target, e.Summary = w.GetKind(), w.GetHubRepoId(), w.GetTarget(), w.GetSummary()
	if err := s.d.Wake(ctx, e.Normalize(w.GetFlow(), s.now())); err != nil {
		return 0, err
	}
	return 1, nil
}

// settle waits until the runner handled every wake delivered so far: inputs
// are handled in order, so the operator wake sent last is handled after them.
func (s *replaySupervisor) settle() {
	s.t.Helper()
	if err := s.d.Control(context.Background(), "wake"); err != nil {
		s.t.Fatal(err)
	}
	select {
	case <-s.barrier:
	case <-time.After(10 * time.Second):
		s.t.Fatal("the runner did not handle the delivered wakes")
	}
}

// push sends the runtime state to the Registry, as the hub bridge does on
// every change.
func (s *replaySupervisor) push() {
	s.t.Helper()
	st, err := s.store.Load()
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.reg.SetSupervisorRuntime(s.id, supervisorrun.RuntimeStateProto(st, false)); err != nil {
		s.t.Fatal(err)
	}
}

// OpenEscalations implements hubsupervisor.EscalationRelay from the state the
// Registry holds (after a push), as *hubserver.Server does.
func (s *replaySupervisor) OpenEscalations() []hubserver.SupervisorEscalations {
	s.push()
	st, err := s.reg.SupervisorRuntime(s.id)
	if err != nil || len(st.GetEscalations()) == 0 {
		return nil
	}
	return []hubserver.SupervisorEscalations{{SupervisorID: s.id, Escalations: st.GetEscalations()}}
}

// SupervisorCall implements hubsupervisor.EscalationRelay through the real
// Dispatcher, as the hub bridge answers the hub's commands.
func (s *replaySupervisor) SupervisorCall(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	if supervisorID != s.id {
		return nil, fmt.Errorf("unknown supervisor %s", supervisorID)
	}
	var err error
	switch k := cmd.GetKind().(type) {
	case *hubpb.SupervisorCommand_Escalation:
		err = s.d.ResolveEscalation(ctx, k.Escalation.GetEscalationId(), k.Escalation.GetReason(), k.Escalation.GetCauseGone())
	case *hubpb.SupervisorCommand_EscalationAnswer:
		err = s.d.AnswerEscalation(ctx, k.EscalationAnswer.GetEscalationId(), k.EscalationAnswer.GetText())
	case *hubpb.SupervisorCommand_EscalationPark:
		err = s.d.ParkEscalation(ctx, k.EscalationPark.GetEscalationId(), k.EscalationPark.GetReason(), k.EscalationPark.GetResumeCondition())
	case *hubpb.SupervisorCommand_EscalationUnpark:
		err = s.d.UnparkEscalation(ctx, k.EscalationUnpark.GetEscalationId())
	default:
		err = fmt.Errorf("unexpected command %T", k)
	}
	if err != nil {
		return nil, err
	}
	s.push()
	return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Ack{Ack: &hubpb.SupervisorAck{}}}, nil
}

// answer is the operator's answer through the hub's relay.
func (s *replaySupervisor) answer(id, text string) {
	s.t.Helper()
	if _, err := s.SupervisorCall(context.Background(), s.id, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationAnswer{
		EscalationAnswer: &hubpb.SupervisorEscalationAnswer{EscalationId: id, Text: text},
	}}); err != nil {
		s.t.Fatal(err)
	}
}

// record is the supervisor LLM's `lotan supervisor escalation record`.
func (s *replaySupervisor) record(f supervisorrun.EscalationFields) supervisorrun.EscalationRecord {
	s.t.Helper()
	rec, _, err := s.esc.Record(context.Background(), f)
	if err != nil {
		s.t.Fatal(err)
	}
	return rec
}

func (s *replaySupervisor) state() supervisorrun.RuntimeState {
	s.t.Helper()
	st, err := s.store.Load()
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

// served is the escalations the Registry serves, stamped, by id.
func (s *replaySupervisor) served() map[string]*hubpb.SupervisorEscalation {
	s.t.Helper()
	st, err := s.reg.SupervisorRuntime(s.id)
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[string]*hubpb.SupervisorEscalation{}
	for _, e := range st.GetEscalations() {
		out[e.GetId()] = e
	}
	return out
}

// info is the supervisor's SupervisorInfo, with its counts.
func (s *replaySupervisor) info() *hubpb.SupervisorInfo {
	s.t.Helper()
	for _, sv := range s.reg.Supervisors().GetSupervisors() {
		if sv.GetSupervisorId() == s.id {
			return sv
		}
	}
	s.t.Fatal("supervisor not listed")
	return nil
}

func (s *replaySupervisor) wakesOf(flow string) []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*hubpb.SupervisorWake
	for _, w := range s.wakes {
		if w.GetFlow() == flow {
			out = append(out, w)
		}
	}
	return out
}

// wakeFact is fact key of the latest delivered wake whose summary contains sub.
func (s *replaySupervisor) wakeFact(sub, key string) string {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.wakes) - 1; i >= 0; i-- {
		if !strings.Contains(s.wakes[i].GetSummary(), sub) {
			continue
		}
		var e supervisorflows.WakeException
		if err := json.Unmarshal([]byte(s.wakes[i].GetDetailsJson()), &e); err != nil {
			s.t.Fatal(err)
		}
		v, _ := e.Facts[key].(string)
		return v
	}
	s.t.Fatalf("no wake about %q", sub)
	return ""
}

func ptr[T any](v T) *T { return &v }

// TestEscalationReplay20261224 replays the 20 escalations the hub showed on
// 2026-12-24 through the real flows, supervisor runtime, stale reconciler and
// Registry: exactly one (the failing disk) needs a person; the Renovate PRs
// with pending cards raise none; what is over closes by itself; the answered
// chores stay quiet and come back once when due; a worse disk state breaks the
// silence and says what changed.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestEscalationReplay20261224(t *testing.T) {
	ctx := context.Background()
	clock := &replayClock{t: time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)}
	st := newStore(t)
	for _, r := range []hubstore.Repo{
		{HubRepoID: "tevel", RepoName: "tehomio/tevel", DefaultBranch: "main"},
		{HubRepoID: "lotan", RepoName: "tehomio/lotan", DefaultBranch: "main"},
	} {
		if err := st.UpsertRepo(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	chore := func(id, title string) beads.Record {
		return beads.Record{ID: id, Title: title, Status: beads.StatusOpen, Labels: []string{supervisorflows.ChoreLabel},
			Metadata: json.RawMessage(`{"due_at":"2026-12-26"}`)}
	}
	tracker := newFakeDoltTracker("tevel",
		beads.Record{ID: "tevel-j7xx", Title: "Disk scsi2 failing in pool leviathan", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-ncwy", Title: "/boot/efi space", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-keoyec", Title: "API latency", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-sbpkay", Title: "Certificate expiry", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-i2u19t", Title: "Terraform drift", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-9ysr", Title: "Flaky e2e (fix in PR #3652)", Status: beads.StatusInProgress},
		beads.Record{ID: "tevel-254tjl", Title: "Bouncer design", Status: beads.StatusOpen},
		chore("tevel-reboot-greenboi", "Reboot greenboi"),
		chore("tevel-reboot-mac01", "Reboot mac01"),
	)
	empty := newFakeDoltTracker("other")
	trackers := func(r hubstore.Repo) (beads.Client, error) {
		if r.HubRepoID == "tevel" {
			return tracker, nil
		}
		return empty, nil
	}

	renovatePRs := []int{3604, 3605, 3608, 3609, 3612, 3613, 3621, 3624, 3640, 3646}
	fake := supervisorforge.NewFakeClient()
	for _, n := range renovatePRs {
		fake.PRs = append(fake.PRs, supervisorforge.PRSummary{
			Number: n, Author: "renovate[bot]", HeadSHA: fmt.Sprintf("%040x", n), Title: fmt.Sprintf("chore(deps): update module m%d (major)", n),
			Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		})
		fake.Files[n] = []string{"go.mod"}
	}
	// Open, not Renovate's: the fix PR of tevel-9ysr and the parked epic's PR.
	open := append(slices.Clone(fake.PRs), supervisorforge.PRSummary{Number: 3652}, supervisorforge.PRSummary{Number: 628})
	actions := &fakeActions{runs: []forge.ActionsRun{{ID: 1, Workflow: "terraform-drift", Branch: "main", Conclusion: "failure"}}}

	cfg := config.DefaultSupervisor()
	cfg.Renovate.Enabled = true
	cfg.Renovate.Authors = nil
	cfg.Renovate.Labels = nil
	cfg.Alerts.Enabled = true
	cfg.Alerts.Sources = map[string]config.AlertSource{
		"truenas": {Enabled: true, Provider: "custom", Transport: "http", Endpoint: "http://127.0.0.1/feed", TargetRepo: "tevel"},
	}
	var (
		feedMu sync.Mutex
		feed   []supervisorflows.AlertsFeedMessage
	)
	setFeed := func(msgs ...supervisorflows.AlertsFeedMessage) {
		feedMu.Lock()
		defer feedMu.Unlock()
		feed = msgs
	}
	alert := func(id, fp, sev, state, title string) supervisorflows.AlertsFeedMessage {
		return supervisorflows.AlertsFeedMessage{ID: id, ChannelName: "truenas", Timestamp: clock.now().Format(time.RFC3339),
			Fingerprint: fp, Severity: sev, State: state, Title: title}
	}

	reg := hubserver.NewRegistry(time.Minute, 0, clock.now)
	hooked := make(chan *hubpb.SupervisorEscalation, 64)
	reg.SetOnNewSev1(func(_ string, e *hubpb.SupervisorEscalation) { hooked <- e })
	sup := newReplaySupervisor(t, reg, clock.now)
	stale := &hubsupervisor.StaleReconciler{
		Repos: st, Approvals: st, Escalations: sup, Trackers: trackers,
		Forge: fakePRSummaries{&supervisorforge.FakeClient{PRs: open}}, Workflows: actions, Checks: reg, Now: clock.now,
	}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{
			&supervisorflows.RenovateFlow{
				StateStore: &hubsupervisor.HubRenovateStateStore{Store: st},
				Approvals:  &hubsupervisor.HubRenovateApprovals{Store: st},
				Targets: func(context.Context) ([]supervisorflows.RenovateTarget, error) {
					return []supervisorflows.RenovateTarget{{RepoRoot: "tevel", Renovate: cfg.Renovate, Forge: fake}}, nil
				},
			},
			&supervisorflows.AlertsFlow{
				StateStore: &hubsupervisor.HubAlertsStateStore{Store: st},
				Beads:      &hubsupervisor.DoltAlertBeads{Repos: st, Trackers: trackers},
				Poll: func(context.Context, config.AlertSource, string) (supervisorflows.AlertsFeed, error) {
					feedMu.Lock()
					defer feedMu.Unlock()
					return supervisorflows.AlertsFeed{Cursor: clock.now().Format(time.RFC3339), Messages: slices.Clone(feed)}, nil
				},
			},
			func() supervisorflows.Flow {
				c := &hubsupervisor.TrackerChoreBeads{Repos: st, Trackers: trackers}
				return &supervisorflows.ChoresFlow{Beads: c, Repos: c.RepoIDs}
			}(),
		},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sup,
		Stale:    stale,
		Now:      clock.now,
		Tick:     time.Hour,
	})
	run := func(flow string) {
		t.Helper()
		if err := h.RunFlow(ctx, flow); err != nil {
			t.Fatalf("%s: %v", flow, err)
		}
	}
	// checkHooked waits for the n sev1 escalations the Registry hands its
	// hook (on their own goroutines) and runs their pre-show check, as the
	// wiring does with StaleReconciler.CheckOne.
	checkHooked := func(n int) []string {
		t.Helper()
		var ids []string
		for range n {
			select {
			case e := <-hooked:
				ids = append(ids, e.GetId())
				stale.CheckOne(ctx, sup.id, e)
			case <-time.After(10 * time.Second):
				t.Fatalf("the Registry handed %d sev1 escalations to its hook, want %d", len(ids), n)
			}
		}
		return ids
	}
	tick := func() {
		t.Helper()
		if err := stale.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		sup.push()
	}

	// 05:00. Renovate finds ten green major PRs: a card for each, no wake.
	run(supervisorflows.RenovateFlowName)
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != len(renovatePRs) {
		t.Fatalf("pending cards = %d (%v), want %d", len(cards), err, len(renovatePRs))
	}
	if w := sup.wakesOf(supervisorflows.RenovateFlowName); len(w) != 0 {
		t.Fatalf("renovate wakes with pending cards = %v, want none", w)
	}

	// The alert feed: the failing disk (critical) and three warnings.
	setFeed(
		alert("m1", "j7xx", "critical", "firing", "scsi2 FAULTED: pool leviathan DEGRADED"),
		alert("m2", "ncwy", "warning", "firing", "/boot/efi at 42% free"),
		alert("m3", "keoyec", "warning", "firing", "API p99 latency high"),
		alert("m4", "sbpkay", "warning", "firing", "Certificate expires in 20 days"),
	)
	run(supervisorflows.AlertsFlowName)
	sup.settle()
	var disk supervisorrun.EscalationRecord
	for _, e := range sup.state().Escalations {
		if e.Flow == supervisorflows.AlertsFlowName {
			disk = e
		}
	}
	if disk.ID == "" || disk.Severity != supervisorflows.Sev1 || disk.Disposition != supervisorrun.EscalationDispositionNeedsDecision {
		t.Fatalf("disk escalation = %+v, want one sev1 needs_decision seeded at once from the critical alert", sup.state().Escalations)
	}

	// The supervisor LLM files and records the rest, as it did that day.
	if _, err := sup.esc.Update(ctx, disk.ID, supervisorrun.EscalationFields{
		BeadID: "tevel-j7xx", Impact: "Pool leviathan runs degraded: one more disk failure loses data",
		Recommendation: "Replace the scsi2 disk in leviathan", ConditionRank: ptr(1),
	}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ bead, title string }{
		{"tevel-ncwy", "/boot/efi"}, {"tevel-keoyec", "API p99"}, {"tevel-sbpkay", "Certificate"},
	} {
		sup.record(supervisorrun.EscalationFields{
			Kind: "alert-follow-up", Repo: "tevel", Target: a.bead, BeadID: a.bead, Summary: "Alert " + a.title + " needs a look",
			AlertSeverity: "warning", Cause: sup.wakeFact(a.title, supervisorflows.FactCause),
		})
	}
	sup.record(supervisorrun.EscalationFields{Kind: "terraform-drift", Repo: "tevel", Target: "tevel-i2u19t", Summary: "Terraform drift detected", Cause: "workflow:terraform-drift"})
	sup.record(supervisorrun.EscalationFields{Kind: "ci-failure", Repo: "tevel", Target: "tevel-9ysr", BeadID: "tevel-9ysr", Summary: "Flaky e2e; fix PR #3652 open"})
	sup.record(supervisorrun.EscalationFields{Kind: "design-decision", Repo: "tevel", Target: "tevel-254tjl", BeadID: "tevel-254tjl", Summary: "Bouncer design needs a decision"})
	sup.record(supervisorrun.EscalationFields{Flow: supervisorflows.CloseoutFlowName, Kind: "epic-parked", Repo: "lotan", Target: "628", Summary: "PR #628 epic is parked"})
	greenboi := sup.record(supervisorrun.EscalationFields{Kind: "host-reboot", Repo: "tevel", Target: "greenboi", Summary: "greenboi needs a reboot"})
	mac01 := sup.record(supervisorrun.EscalationFields{Kind: "host-reboot", Repo: "tevel", Target: "mac01", Summary: "mac01 needs a reboot"})
	for _, n := range renovatePRs {
		sup.record(supervisorrun.EscalationFields{Flow: supervisorflows.RenovateFlowName, Kind: "renovate-major-approval", Repo: "tevel",
			Target: fmt.Sprint(n), Summary: fmt.Sprintf("Renovate PR #%d needs approval", n)})
	}
	if n := len(sup.state().Escalations); n != 20 {
		t.Fatalf("open escalations = %d, want the 20 of 2026-12-24", n)
	}

	// The hub sees them: the disk waits for its check, then needs you.
	sup.push()
	if got := sup.info().GetNeedsYouEscalations(); got != 0 {
		t.Fatalf("needs you before the check = %d, want 0 (the sev1 waits for its check)", got)
	}
	if got := checkHooked(1); !slices.Equal(got, []string{disk.ID}) {
		t.Fatalf("checked before showing = %v, want only the disk %s", got, disk.ID)
	}
	if got := sup.info().GetNeedsYouEscalations(); got != 1 {
		t.Fatalf("needs you after the check = %d, want 1", got)
	}

	// One reconcile tick: the Renovate duplicates close against their cards;
	// the drift still fails.
	tick()
	if got := sup.info().GetOpenEscalations(); got != 10 {
		t.Fatalf("open escalations after the reconcile = %d, want 10", got)
	}
	for _, c := range sup.state().RecentlyClosed {
		if c.Flow == supervisorflows.RenovateFlowName && !strings.HasPrefix(c.CloseReason, "approval renovate-merge-") {
			t.Fatalf("renovate escalation %s closed for %q, want its pending approval", c.ID, c.CloseReason)
		}
	}
	served := sup.served()
	d := served[disk.ID]
	if !d.GetNeedsYou() || d.GetImpact() == "" || d.GetRecommendation() == "" || d.GetCheckedAt() == "" {
		t.Fatalf("disk = %v, want needs you with impact, recommendation and checked_at", d)
	}
	for id, e := range served {
		if id != disk.ID && e.GetNeedsYou() {
			t.Fatalf("escalation %s (%s) needs you, want only the disk", id, e.GetSummary())
		}
	}

	// The operator answers the accepted reboots.
	sup.answer(greenboi.ID, "I reboot it myself")
	sup.answer(mac01.ID, "I reboot it myself")

	// 05:10: /boot/efi resolves; the flow tick closes its escalation.
	clock.advance(10 * time.Minute)
	setFeed(alert("m5", "ncwy", "warning", "resolved", "/boot/efi at 42% free"))
	run(supervisorflows.AlertsFlowName)
	// 12:10: the two warnings stopped firing past the quiet window.
	clock.advance(7 * time.Hour)
	setFeed()
	run(supervisorflows.AlertsFlowName)
	// The next drift runs pass; the next reconcile tick closes the drift and
	// re-checks what is still open.
	checkedBefore := sup.served()[disk.ID].GetCheckedAt()
	actions.mu.Lock()
	actions.runs = append([]forge.ActionsRun{
		{ID: 3, Workflow: "terraform-drift", Branch: "main", Conclusion: "success"},
		{ID: 2, Workflow: "terraform-drift", Branch: "main", Conclusion: "success"},
	}, actions.runs...)
	actions.mu.Unlock()
	tick()
	if after := sup.served()[disk.ID].GetCheckedAt(); after <= checkedBefore {
		t.Fatalf("disk checked_at = %q after %q, want it to advance on the re-check", after, checkedBefore)
	}
	closed := map[string]string{}
	for _, c := range sup.state().RecentlyClosed {
		closed[c.Target] = c.CloseReason
	}
	for _, target := range []string{"tevel-ncwy", "tevel-keoyec", "tevel-sbpkay", "tevel-i2u19t"} {
		if closed[target] == "" {
			t.Fatalf("%s not closed by itself (closed: %v)", target, closed)
		}
	}
	if !strings.Contains(closed["tevel-i2u19t"], "workflow terraform-drift passed") {
		t.Fatalf("drift close reason = %q", closed["tevel-i2u19t"])
	}

	// Needs you: only the disk. Digest: the fix PR, the design, the parked
	// epic and the answered reboots, none of them waiting.
	info := sup.info()
	if info.GetNeedsYouEscalations() != 1 || info.GetOpenEscalations() != 4 || info.GetDigestEscalations() < 5 {
		t.Fatalf("counts = needs you %d, open %d, digest %d; want 1, 4 (disk, fix PR, design, epic) and the rest in the digest",
			info.GetNeedsYouEscalations(), info.GetOpenEscalations(), info.GetDigestEscalations())
	}
	for _, e := range sup.served() {
		if e.GetNeedsYou() != (e.GetId() == disk.ID) {
			t.Fatalf("escalation %s (%s) needs_you = %v", e.GetId(), e.GetSummary(), e.GetNeedsYou())
		}
	}

	// The reboots raised again stay quiet.
	sup.record(supervisorrun.EscalationFields{Kind: "host-reboot", Repo: "tevel", Target: "greenboi", Summary: "greenboi still needs a reboot"})
	sup.push()
	if e := sup.served()[greenboi.ID]; e.GetDisposition() != supervisorrun.EscalationDispositionAnswered || e.GetNeedsYou() {
		t.Fatalf("re-raised greenboi = %v, want it to stay answered", e)
	}
	// Once due, each chore comes back exactly once, in the digest.
	clock.advance(72 * time.Hour)
	for range 4 {
		run(supervisorflows.ChoresFlowName)
	}
	sup.settle()
	if w := sup.wakesOf(supervisorflows.ChoresFlowName); len(w) != 2 {
		t.Fatalf("chore wakes = %d, want one per overdue chore", len(w))
	}
	sup.push()
	var overdue int
	for _, e := range sup.served() {
		if e.GetKind() == supervisorflows.WakeChoreOverdue {
			overdue++
			if e.GetNeedsYou() {
				t.Fatalf("overdue chore %v needs you, want it in the digest", e)
			}
		}
	}
	if overdue != 2 || sup.info().GetNeedsYouEscalations() != 1 {
		t.Fatalf("overdue chores = %d, needs you %d; want 2 and still 1", overdue, sup.info().GetNeedsYouEscalations())
	}

	// The disk: "replacement is on the way" quiets it; a second failing disk
	// breaks the silence and says what changed.
	sup.answer(disk.ID, "Replacement is on the way")
	if got := sup.info().GetNeedsYouEscalations(); got != 0 {
		t.Fatalf("needs you after the answer = %d, want 0", got)
	}
	sup.record(supervisorrun.EscalationFields{Flow: disk.Flow, Kind: disk.Kind, Repo: disk.Repo, Target: disk.Target,
		Summary: "scsi3 FAULTED too: pool leviathan has no redundancy left", ConditionRank: ptr(2)})
	sup.push()
	if got := checkHooked(1); !slices.Equal(got, []string{disk.ID}) {
		t.Fatalf("checked before showing the worse disk = %v, want %s", got, disk.ID)
	}
	d = sup.served()[disk.ID]
	if !d.GetNeedsYou() || !strings.Contains(d.GetWhatChanged(), "condition 1->2") || sup.info().GetNeedsYouEscalations() != 1 {
		t.Fatalf("worse disk = %v (needs you %d), want needs you again with what_changed condition 1->2", d, sup.info().GetNeedsYouEscalations())
	}
}
