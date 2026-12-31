package hubsupervisor_test

import (
	"context"
	"encoding/json"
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

// TestEscalationReplay20261224 replays the 20 escalations the hub showed on
// 2026-12-24 through the real flows, supervisor runtime, stale reconciler and
// Registry: exactly one (the failing disk) needs a person; the Renovate PRs
// with pending cards raise none; what is over closes by itself; the answered
// chores stay quiet and come back once when due; a worse disk state breaks the
// silence and says what changed.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this 2026-12-24 replay unchanged; new behavior pinned elsewhere)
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
	actions := &fakeActions{runs: []forge.ActionsRun{{ID: 1, WorkflowID: 1, Workflow: "terraform-drift", Branch: "main", Conclusion: "failure"}}}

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
	// The next drift runs, started after the escalation, pass; the next
	// reconcile tick closes the drift and re-checks what is still open.
	checkedBefore := sup.served()[disk.ID].GetCheckedAt()
	actions.mu.Lock()
	actions.runs = append([]forge.ActionsRun{
		{ID: 3, WorkflowID: 1, Workflow: "terraform-drift", Branch: "main", Conclusion: "success", StartedAt: clock.now()},
		{ID: 2, WorkflowID: 1, Workflow: "terraform-drift", Branch: "main", Conclusion: "success", StartedAt: clock.now()},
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
	if info.GetNeedsYouEscalations() != 1 || info.GetOpenEscalations() != 4 || info.GetDigestEscalations() != 19 {
		t.Fatalf("counts = needs you %d, open %d, digest %d; want 1, 4 (disk, fix PR, design, epic), 19 (the rest in the digest)",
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
