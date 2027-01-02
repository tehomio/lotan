package hubdispatch

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	accEpic  = "lot-9"
	accTip   = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	accOther = "1234512345123451234512345123451234512345"
)

// accHarness is a dispatcher with the acceptance gate wired: one finished
// epic drain carrying an OpenSpec change, its epic/<id> at accTip, and the
// escalation wakes recorded.
type accHarness struct {
	*harness
	mu    sync.Mutex
	wakes []supervisorflows.WakeException
}

func newAccHarness(t *testing.T, never []string, metadata string, tweaks ...func(*Options)) *accHarness {
	t.Helper()
	a := &accHarness{}
	a.harness = newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
		o.Acceptance = &AcceptanceHooks{
			EpicBranchTip: func(_ context.Context, _ hubstore.Repo, epicID string) (string, error) {
				if epicID != accEpic {
					return "", nil
				}
				return accTip, nil
			},
			ResolveAcceptance: func(hubstore.Repo) (lifecycleconfig.Acceptance, error) {
				return lifecycleconfig.Acceptance{
					Mode:                 lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired},
					MaxRemediationRounds: lifecycleconfig.Point[int]{Value: 2},
				}, nil
			},
			NeverUnattended: func(hubstore.Repo) []string { return never },
			EmitWake: func(_ context.Context, e supervisorflows.WakeException) {
				a.mu.Lock()
				defer a.mu.Unlock()
				a.wakes = append(a.wakes, e)
			},
		}
		for _, tweak := range tweaks {
			tweak(o)
		}
	})
	epic := beads.Bead(accEpic, "Epic", beads.WithField("issue_type", "epic"), beads.WithField("notes", "openspec=my-change"))
	if metadata != "" {
		epic.Metadata = json.RawMessage(metadata)
	}
	a.tracker.ChildrenByParent["root"] = []beads.Record{epic}
	a.tracker.Records[accEpic] = epic
	a.repoWithDrains(hubstore.Drain{BeadID: accEpic, Kind: "epic"})
	return a
}

func (a *accHarness) state() *acceptance.State {
	a.t.Helper()
	rec, err := a.tracker.Show(accEpic)
	if err != nil {
		a.t.Fatal(err)
	}
	st, err := acceptance.ReadState(rec)
	if err != nil {
		a.t.Fatal(err)
	}
	return st
}

// dispatch connects a worker, ticks and returns its single acceptance lease,
// acknowledged.
func (a *accHarness) dispatch(clientID string) (*hubpb.DispatchLease, string) {
	a.t.Helper()
	sess := a.connect(clientID, 1, linux())
	a.tick()
	got := a.leases(clientID)
	if len(got) != 1 {
		a.t.Fatalf("leases = %v, want one acceptance lease", got)
	}
	a.d.LeaseAck(a.ctx, clientID, sess, &hubpb.LeaseAck{LeaseId: got[0].GetLeaseId(), FencingToken: got[0].GetFencingToken(), Accepted: true})
	return got[0], sess
}

func (a *accHarness) report(clientID, sess string, l *hubpb.DispatchLease, reason string) {
	a.d.LeaseReport(a.ctx, clientID, sess, &hubpb.LeaseReport{
		LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Outcome: OutcomeCompleted, Reason: reason,
	})
}

func leaseReason(t *testing.T, rep acceptance.Report) string {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	reason, err := acceptance.FormatLeaseReason(raw)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func failReport(gaps ...acceptance.Gap) acceptance.Report {
	return acceptance.Report{
		Schema: acceptance.ReportSchemaV1, EpicID: accEpic, HeadSHA: accTip, Verdict: acceptance.VerdictFail,
		Summary: "gaps found", Gaps: gaps,
	}
}

func gap(id, category string, labels ...string) acceptance.Gap {
	return acceptance.Gap{
		ID: id, Title: "Fix " + id, Severity: acceptance.SeverityBlocking, Category: category,
		Summary: "missing " + id, Labels: labels,
	}
}

func TestFinishedOpenSpecEpicDispatchesOneAcceptanceLeasePinnedToTip(t *testing.T) {
	a := newAccHarness(t, nil, `{"openspec_change":"my-change","terminal_gate":"merged-pr"}`)

	l, _ := a.dispatch("w")

	if l.GetBeadId() != accEpic || l.GetWorkflow() != events.WorkflowAcceptance ||
		l.GetTargetBranch() != "epic/"+accEpic || l.GetDrainEpic() != accEpic {
		t.Fatalf("lease = %v, want %s workflow=acceptance target=epic/%s drain=%s", l, accEpic, accEpic, accEpic)
	}
	st := a.state()
	if st == nil || st.Status != acceptance.StatusRunning || st.HeadSHA != accTip || st.MaxRounds != 2 {
		t.Fatalf("acceptance_json = %+v, want running at %s with max_rounds 2", st, accTip)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(a.tracker.Records[accEpic].Metadata, &meta); err != nil || string(meta["terminal_gate"]) != `"merged-pr"` {
		t.Fatalf("metadata = %s, want sibling keys kept", a.tracker.Records[accEpic].Metadata)
	}

	// A second worker and tick lease nothing more while the run is live.
	a.connect("w2", 1, linux())
	a.tick()
	if got := a.leases("w2"); len(got) != 0 {
		t.Fatalf("second tick leased %v, want nothing (one live acceptance lease)", got)
	}
}

func TestPostIntegrationCloseoutSkipsAcceptanceDispatch(t *testing.T) {
	cases := []struct {
		name     string
		closeout model.EpicCloseout
		wantSkip bool
	}{
		{
			name:     "release-failed with merge sha",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutReleaseFailed, MergeSHA: "c7108f8b"},
			wantSkip: true,
		},
		{
			name:     "release-failed without merge sha",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutReleaseFailed},
			wantSkip: true,
		},
		{
			name:     "awaiting-release-pr",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutAwaitingReleasePR},
			wantSkip: true,
		},
		{
			name:     "awaiting-release",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutAwaitingRelease},
			wantSkip: true,
		},
		{
			name:     "post-merge",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutPostMerge},
			wantSkip: true,
		},
		{
			name:     "non-empty merge sha regardless of stage",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutPROpen, MergeSHA: " c7108f8b "},
			wantSkip: true,
		},
		{
			name:     "pr-open with whitespace merge sha still dispatches",
			closeout: model.EpicCloseout{Epic: accEpic, Stage: model.CloseoutPROpen, MergeSHA: "   "},
			wantSkip: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccHarness(t, nil, "")
			co := tc.closeout
			if err := a.store.SetDrainCloseout(a.ctx, testRepo, accEpic, &co, 0); err != nil {
				t.Fatal(err)
			}
			a.connect("w", 1, linux())
			a.tick()
			got := a.leases("w")
			if tc.wantSkip {
				if len(got) != 0 {
					t.Fatalf("leases = %v, want acceptance skipped for closeout %+v", got, co)
				}
				if st := a.state(); st != nil {
					t.Fatalf("acceptance_json = %+v, want untouched when skipped", st)
				}
				return
			}
			if len(got) != 1 || got[0].GetBeadId() != accEpic || got[0].GetWorkflow() != events.WorkflowAcceptance {
				t.Fatalf("leases = %v, want acceptance lease for closeout %+v", got, co)
			}
		})
	}
}

func TestPassReportPersistsPassedAtTipAndReleasesEpic(t *testing.T) {
	a := newAccHarness(t, nil, "")
	l, sess := a.dispatch("w")

	a.report("w", sess, l, leaseReason(t, acceptance.Report{
		Schema: acceptance.ReportSchemaV1, EpicID: accEpic, HeadSHA: accTip, Verdict: acceptance.VerdictPass, Summary: "all good",
	}))

	if st := a.state(); st == nil || st.Status != acceptance.StatusPassed || st.HeadSHA != accTip || !st.SatisfiedFor(accTip) {
		t.Fatalf("acceptance_json = %+v, want passed at %s", st, accTip)
	}
	if got, _ := a.tracker.StatusOf(accEpic); got != beads.StatusOpen {
		t.Fatalf("epic status = %s, want open", got)
	}
	if note := a.tracker.ReleasedReasons[accEpic]; !strings.HasPrefix(note, NoteAcceptance) {
		t.Fatalf("release note = %q, want %s", note, NoteAcceptance)
	}
	if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
		t.Fatalf("lease state = %s, want released", st)
	}
	a.tick()
	if got := a.leases("w"); len(got) != 0 || len(a.tracker.Created) != 0 || len(a.wakes) != 0 {
		t.Fatalf("after pass: leases %v, created %v, wakes %v; want none", got, a.tracker.Created, a.wakes)
	}
}

func TestFailReportFilesDeduplicatedRemediationChildren(t *testing.T) {
	a := newAccHarness(t, nil, "")
	l, sess := a.dispatch("w")
	// A remediation for gap-1 at this tip already exists (a retried report).
	dup := beads.Bead("lot-9.old", "[acceptance] Fix gap-1",
		beads.WithField("description", acceptance.DedupLine(acceptance.DedupKey(accEpic, accTip, "gap-1"))+"\n\nmissing"))
	a.tracker.ChildrenByParent[accEpic] = []beads.Record{dup}

	a.report("w", sess, l, leaseReason(t, failReport(gap("gap-1", "missing-requirement"), gap("gap-2", "missing-test"))))

	if len(a.tracker.Created) != 1 {
		t.Fatalf("created = %+v, want only the gap-2 remediation", a.tracker.Created)
	}
	c := a.tracker.Created[0]
	if c.Parent != accEpic || !acceptance.HasDedupKey(c.Description, acceptance.DedupKey(accEpic, accTip, "gap-2")) {
		t.Fatalf("created = %+v, want a child of %s carrying gap-2's dedup line", c, accEpic)
	}
	st := a.state()
	if st == nil || st.Status != acceptance.StatusRemediating || st.RoundsUsed != 1 || len(st.RemediationBeads) != 2 {
		t.Fatalf("acceptance_json = %+v, want remediating round 1 covering 2 beads", st)
	}
	if got, _ := a.tracker.StatusOf(accEpic); got != beads.StatusOpen || len(a.wakes) != 0 {
		t.Fatalf("epic status %s, wakes %v; want open and no wake", got, a.wakes)
	}
	// The remediation children keep the epic unfinished: no new acceptance run.
	a.tick()
	if got := a.leases("w"); len(got) != 0 {
		t.Fatalf("leases while remediating = %v, want none", got)
	}
}

func TestEscalatesWithoutChildBeadsAndWakes(t *testing.T) {
	capped := `{"acceptance_json":{"schema_version":1,"status":"remediating","head_sha":"` + accOther +
		`","rounds_used":2,"max_rounds":2,"updated_at":"2026-12-17T00:00:00Z"}}`
	wrongSHA := failReport(gap("g", "missing-requirement"))
	wrongSHA.HeadSHA = accOther
	cases := []struct {
		name     string
		never    []string
		metadata string
		reason   func(t *testing.T) string
	}{
		{"guardrail label", []string{"security-review"}, "", func(t *testing.T) string {
			return leaseReason(t, failReport(gap("g", "missing-requirement", "security-review")))
		}},
		{"round cap exhausted", nil, capped, func(t *testing.T) string {
			return leaseReason(t, failReport(gap("g", "missing-requirement")))
		}},
		{"malformed report", nil, "", func(*testing.T) string { return acceptance.LeaseReportPrefix + `{"schema":` }},
		{"missing report", nil, "", func(*testing.T) string { return "worker finished" }},
		{"wrong head_sha", nil, "", func(t *testing.T) string { return leaseReason(t, wrongSHA) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccHarness(t, tc.never, tc.metadata)
			l, sess := a.dispatch("w")

			a.report("w", sess, l, tc.reason(t))

			st := a.state()
			if st == nil || st.Status != acceptance.StatusEscalated || st.EscalationReason == "" {
				t.Fatalf("acceptance_json = %+v, want escalated with a reason", st)
			}
			if len(a.tracker.Created) != 0 {
				t.Fatalf("created = %+v, want no child beads", a.tracker.Created)
			}
			if len(a.wakes) != 1 || a.wakes[0].Kind != supervisorflows.WakeAcceptanceEscalated || a.wakes[0].Target != accEpic {
				t.Fatalf("wakes = %+v, want one %s for %s", a.wakes, supervisorflows.WakeAcceptanceEscalated, accEpic)
			}
			if got, _ := a.tracker.StatusOf(accEpic); got != beads.StatusOpen {
				t.Fatalf("epic status = %s, want open", got)
			}
			a.tick()
			if got := a.leases("w"); len(got) != 0 {
				t.Fatalf("leases after escalation = %v, want none at the same tip", got)
			}
		})
	}
}

func TestRefusedAcceptanceLeaseResetsToPendingAndRedispatches(t *testing.T) {
	a := newAccHarness(t, nil, "")
	sess := a.connect("w-a", 1, linux())
	a.tick()
	first := a.leases("w-a")
	if len(first) != 1 {
		t.Fatalf("leases = %v, want one", first)
	}

	a.d.LeaseAck(a.ctx, "w-a", sess, &hubpb.LeaseAck{LeaseId: first[0].GetLeaseId(), FencingToken: first[0].GetFencingToken(), Accepted: false})

	if st := a.state(); st == nil || st.Status != acceptance.StatusPending || st.HeadSHA != accTip {
		t.Fatalf("acceptance_json after refusal = %+v, want pending at %s", st, accTip)
	}
	a.connect("w-b", 1, linux())
	a.tick()
	if got := a.leases("w-b"); len(got) != 1 || got[0].GetWorkflow() != events.WorkflowAcceptance {
		t.Fatalf("re-dispatch = %v, want one acceptance lease to w-b", got)
	}
	if st := a.state(); st == nil || st.Status != acceptance.StatusRunning {
		t.Fatalf("acceptance_json after re-dispatch = %+v, want running", st)
	}
}

func TestPendingAcceptanceRunTakesTheNextFreeSlotAheadOfReadyBeads(t *testing.T) {
	a := newAccHarness(t, nil, "")
	// Two earlier-ranked, higher-priority bead drains keep more beads ready
	// than the one free slot.
	for i, id := range []string{"b-hot-1", "b-hot-2"} {
		ready(a.harness, beads.Bead(id, "urgent", beads.WithPriority(0)))
		if err := a.store.PutDrain(a.ctx, hubstore.Drain{HubRepoID: testRepo, BeadID: id, Kind: "bead", Rank: i - 2, SetAt: a.now}); err != nil {
			t.Fatal(err)
		}
	}
	a.connect("w", 1, linux())

	a.tick()

	got := a.leases("w")
	if len(got) != 1 || got[0].GetBeadId() != accEpic || got[0].GetWorkflow() != events.WorkflowAcceptance {
		t.Fatalf("leases = %v, want the one free slot to go to %s's acceptance run", got, accEpic)
	}
	if slices.Contains(a.tracker.Claimed, "b-hot-1") || slices.Contains(a.tracker.Claimed, "b-hot-2") {
		t.Fatalf("claims = %v, want no bead leased ahead of the acceptance run", a.tracker.Claimed)
	}
}

func TestFreeSlotIsHeldForAnAcceptanceRunWhoseTipIsStillBeingRead(t *testing.T) {
	a := newAccHarness(t, nil, "")
	tipKnown := false
	a.d.opts.Acceptance.EpicBranchTip = func(context.Context, hubstore.Repo, string) (string, error) {
		if !tipKnown {
			return "", ErrEpicTipPending
		}
		return accTip, nil
	}
	ready(a.harness, beads.Bead("b-hot", "urgent", beads.WithPriority(0)))
	if err := a.store.PutDrain(a.ctx, hubstore.Drain{HubRepoID: testRepo, BeadID: "b-hot", Kind: "bead", Rank: -1, SetAt: a.now}); err != nil {
		t.Fatal(err)
	}
	a.connect("w", 1, linux())

	a.tick()
	if got := a.leases("w"); len(got) != 0 {
		t.Fatalf("leases while %s's tip is being read = %v, want the one free slot held for its acceptance run", accEpic, got)
	}

	tipKnown = true
	a.tick()
	got := a.leases("w")
	if len(got) != 1 || got[0].GetBeadId() != accEpic || got[0].GetWorkflow() != events.WorkflowAcceptance {
		t.Fatalf("leases once the tip is known = %v, want %s's acceptance run", got, accEpic)
	}
}

func TestOnlyAsManySlotsAsPendingTipsAreHeldBack(t *testing.T) {
	a := newAccHarness(t, nil, "")
	a.d.opts.Acceptance.EpicBranchTip = func(context.Context, hubstore.Repo, string) (string, error) {
		return "", ErrEpicTipPending
	}
	ready(a.harness, beads.Bead("b-hot", "urgent", beads.WithPriority(0)))
	if err := a.store.PutDrain(a.ctx, hubstore.Drain{HubRepoID: testRepo, BeadID: "b-hot", Kind: "bead", Rank: -1, SetAt: a.now}); err != nil {
		t.Fatal(err)
	}
	a.connect("w", 2, linux())

	a.tick()
	if got := a.leases("w"); len(got) != 1 || got[0].GetBeadId() != "b-hot" {
		t.Fatalf("leases = %v, want b-hot in the slot not held for %s", got, accEpic)
	}
}

func TestNoSlotIsHeldForAnAcceptanceRunNoConnectedWorkerCouldTake(t *testing.T) {
	a := newAccHarness(t, nil, "")
	epic := beads.Bead(accEpic, "Epic", beads.WithField("issue_type", "epic"), beads.WithField("notes", "openspec=my-change"),
		beads.WithLabels([]string{LabelOS + "darwin"}))
	a.tracker.ChildrenByParent["root"] = []beads.Record{epic}
	a.tracker.Records[accEpic] = epic
	a.d.opts.Acceptance.EpicBranchTip = func(context.Context, hubstore.Repo, string) (string, error) {
		return "", ErrEpicTipPending
	}
	ready(a.harness, beads.Bead("b-hot", "urgent", beads.WithPriority(0)))
	if err := a.store.PutDrain(a.ctx, hubstore.Drain{HubRepoID: testRepo, BeadID: "b-hot", Kind: "bead", Rank: -1, SetAt: a.now}); err != nil {
		t.Fatal(err)
	}
	a.connect("w", 1, linux())

	a.tick()
	if got := a.leases("w"); len(got) != 1 || got[0].GetBeadId() != "b-hot" {
		t.Fatalf("leases = %v, want b-hot: no linux worker could take %s's darwin-only acceptance run", got, accEpic)
	}
}

func TestAcceptanceReportDuringTrackerOutageIsAppliedOnceTheTrackerIsBack(t *testing.T) {
	pass := acceptance.Report{
		Schema: acceptance.ReportSchemaV1, EpicID: accEpic, HeadSHA: accTip, Verdict: acceptance.VerdictPass, Summary: "all good",
	}

	t.Run("pass while the epic cannot be read", func(t *testing.T) {
		a := newAccHarness(t, nil, "")
		l, sess := a.dispatch("w")
		writes := len(a.tracker.MetadataWrites[accEpic])
		a.tracker.ShowErrors = map[string]error{accEpic: errUnreachable}

		a.report("w", sess, l, leaseReason(t, pass))
		if err := a.d.Tick(a.ctx); !errors.Is(err, beads.ErrUnreachable) {
			t.Fatalf("Tick during outage = %v, want the pending report's tracker error", err)
		}
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseCompleting {
			t.Fatalf("lease during outage = %s, want completing", st)
		}
		if n := len(a.tracker.MetadataWrites[accEpic]); n != writes {
			t.Fatalf("acceptance writes during outage = %d, want %d", n, writes)
		}

		clear(a.tracker.ShowErrors)
		a.tick()
		a.tick()

		if st := a.state(); st == nil || st.Status != acceptance.StatusPassed || st.HeadSHA != accTip {
			t.Fatalf("acceptance_json = %+v, want passed at %s", st, accTip)
		}
		if n := len(a.tracker.MetadataWrites[accEpic]); n != writes+1 {
			t.Fatalf("acceptance writes = %d, want one more than %d", n, writes)
		}
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease = %s, want released", st)
		}
		if got, _ := a.tracker.StatusOf(accEpic); got != beads.StatusOpen {
			t.Fatalf("epic status = %s, want open", got)
		}
		if got := a.leases("w"); len(got) != 0 {
			t.Fatalf("leases after pass = %v, want none", got)
		}
	})

	t.Run("remediation whose verdict write fails files its children once", func(t *testing.T) {
		a := newAccHarness(t, nil, "")
		l, sess := a.dispatch("w")
		a.tracker.MetadataErr[accEpic] = errUnreachable

		a.report("w", sess, l, leaseReason(t, failReport(gap("gap-1", "missing-requirement"))))
		if err := a.d.Tick(a.ctx); !errors.Is(err, beads.ErrUnreachable) {
			t.Fatalf("Tick during outage = %v, want the pending report's tracker error", err)
		}
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseCompleting {
			t.Fatalf("lease during outage = %s, want completing", st)
		}

		delete(a.tracker.MetadataErr, accEpic)
		a.tick()

		if len(a.tracker.Created) != 1 {
			t.Fatalf("created = %+v, want the remediation filed once", a.tracker.Created)
		}
		if st := a.state(); st == nil || st.Status != acceptance.StatusRemediating || len(st.RemediationBeads) != 1 {
			t.Fatalf("acceptance_json = %+v, want remediating with one bead", st)
		}
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease = %s, want released", st)
		}
	})

	t.Run("escalation whose epic release fails still wakes", func(t *testing.T) {
		fails := map[string]error{}
		a := newAccHarness(t, nil, "", withOutage(fails))
		l, sess := a.dispatch("w")
		fails["Release"] = errUnreachable

		a.report("w", sess, l, "worker finished")
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseCompleting {
			t.Fatalf("lease during outage = %s, want completing", st)
		}

		clear(fails)
		a.tick()

		if st := a.state(); st == nil || st.Status != acceptance.StatusEscalated {
			t.Fatalf("acceptance_json = %+v, want escalated", st)
		}
		if len(a.wakes) != 1 || a.wakes[0].Kind != supervisorflows.WakeAcceptanceEscalated {
			t.Fatalf("wakes = %+v, want one %s", a.wakes, supervisorflows.WakeAcceptanceEscalated)
		}
		if st := a.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease = %s, want released", st)
		}
	})
}
