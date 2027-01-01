package hubdispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func linux() *hubpb.WorkerCapabilities {
	return &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", Arch: "amd64"}
}

func mac() *hubpb.WorkerCapabilities {
	return &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "darwin", Arch: "arm64", Tags: []string{"xcode"}}
}

func ready(h *harness, records ...beads.Record) {
	h.tracker.ReadyBeads = append(h.tracker.ReadyBeads, records...)
}

func TestRoutesOnlyToWorkersWhoseCapabilitiesMatch(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h,
		beads.Bead("b-mac", "needs a mac", beads.WithLabels([]string{"os:darwin", "worker-tag:xcode"})),
		beads.Bead("b-gpu", "needs a gpu", beads.WithLabels([]string{"worker-tag:gpu"})),
	)
	h.repoWithDrains(hubstore.Drain{BeadID: "b-mac"}, hubstore.Drain{BeadID: "b-gpu"})
	h.connect("w-linux", 4, linux())
	h.connect("w-mac", 1, mac())

	h.tick()

	if got := h.leases("w-linux"); len(got) != 0 {
		t.Fatalf("linux worker got %v, want nothing (no bead it can run)", got)
	}
	got := h.leases("w-mac")
	if len(got) != 1 || got[0].GetBeadId() != "b-mac" || got[0].GetFencingToken() != 1 || got[0].GetHubRepoId() != testRepo {
		t.Fatalf("mac worker got %v, want one lease of b-mac with fencing 1", got)
	}
	if strings.Join(h.tracker.Claimed, ",") != "b-mac" {
		t.Fatalf("Dolt claims = %v, want only b-mac (no worker can run b-gpu)", h.tracker.Claimed)
	}
}

func TestSpreadsLeasesAcrossEquallyCapableWorkers(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "one"), beads.Bead("b2", "two"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"}, hubstore.Drain{BeadID: "b2"})
	h.connect("w-a", 2, linux())
	h.connect("w-b", 2, linux())

	h.tick()

	a, b := h.leases("w-a"), h.leases("w-b")
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("leases a=%v b=%v, want one each", a, b)
	}
}

func TestDispatchFollowsDrainRank(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	h.tracker.ChildrenByParent["epic-late"] = []beads.Record{beads.Bead("late-1", "late work")}
	h.tracker.ChildrenByParent["epic-first"] = []beads.Record{beads.Bead("first-1", "first work")}
	ready(h, beads.Bead("late-1", "late work"), beads.Bead("first-1", "first work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "epic-first", Kind: "epic"}, hubstore.Drain{BeadID: "epic-late", Kind: "epic"})
	h.connect("w", 1, linux())

	h.tick()

	got := h.leases("w")
	if len(got) != 1 || got[0].GetBeadId() != "first-1" || got[0].GetDrainEpic() != "epic-first" {
		t.Fatalf("leases = %v, want first-1 from the rank-0 drain epic-first", got)
	}
}

func TestExpiredLeaseIsReleasedRedispatchedWithNextFencingAndStaleWorkerAborted(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sessA := h.connect("w-a", 1, linux())
	h.tick()
	first := h.leases("w-a")
	if len(first) != 1 {
		t.Fatalf("first dispatch = %v, want one lease", first)
	}
	l1 := first[0]
	h.d.LeaseAck(h.ctx, "w-a", sessA, &hubpb.LeaseAck{LeaseId: l1.GetLeaseId(), FencingToken: 1, Accepted: true})

	// A renewal within the TTL extends the lease.
	h.advance(4 * time.Minute)
	h.d.LeaseRenew(h.ctx, "w-a", sessA, &hubpb.LeaseRenew{LeaseIds: []string{l1.GetLeaseId()}})
	renewed := h.take("w-a")
	if len(renewed) != 1 || !renewed[0].GetLeaseRenewed().GetValid() {
		t.Fatalf("renewal answer = %v, want valid LeaseRenewed", renewed)
	}
	h.advance(4 * time.Minute) // within the renewed TTL
	h.tick()
	if st := h.lease(l1.GetLeaseId()).State; st != hubstore.LeaseActive {
		t.Fatalf("renewed lease state = %s, want active", st)
	}

	// Worker A vanishes; worker B is available when the TTL lapses.
	h.disconnect("w-a")
	sessB := h.connect("w-b", 1, linux())
	h.advance(2 * time.Minute)
	h.tick()

	if st := h.lease(l1.GetLeaseId()).State; st != hubstore.LeaseExpired {
		t.Fatalf("lease 1 state = %s, want expired", st)
	}
	if note := h.tracker.ReleasedReasons["b1"]; !strings.HasPrefix(note, NoteLeaseExpired) {
		t.Fatalf("Dolt release note = %q, want a %s handoff note", note, NoteLeaseExpired)
	}
	second := h.leases("w-b")
	if len(second) != 1 || second[0].GetBeadId() != "b1" || second[0].GetFencingToken() != 2 {
		t.Fatalf("re-dispatch = %v, want b1 to w-b with fencing 2", second)
	}
	h.d.LeaseAck(h.ctx, "w-b", sessB, &hubpb.LeaseAck{LeaseId: second[0].GetLeaseId(), FencingToken: 2, Accepted: true})

	// Worker A reconnects still holding lease 1: it is told to abort, its
	// renewal is refused, and its late report changes nothing.
	sessA2 := h.connect("w-a", 0, linux(), &hubpb.ActiveLeaseStatus{LeaseId: l1.GetLeaseId(), FencingToken: 1, BeadId: "b1"})
	msgs := h.take("w-a")
	if len(msgs) != 1 || msgs[0].GetAbortLease().GetLeaseId() != l1.GetLeaseId() {
		t.Fatalf("on reconnect worker A got %v, want AbortLease for lease 1", msgs)
	}
	h.d.LeaseRenew(h.ctx, "w-a", sessA2, &hubpb.LeaseRenew{LeaseIds: []string{l1.GetLeaseId()}})
	var gotInvalid, gotAbort bool
	for _, m := range h.take("w-a") {
		gotInvalid = gotInvalid || (m.GetLeaseRenewed() != nil && !m.GetLeaseRenewed().GetValid())
		gotAbort = gotAbort || m.GetAbortLease() != nil
	}
	if !gotInvalid || !gotAbort {
		t.Fatalf("stale renewal answered invalid=%v abort=%v, want both", gotInvalid, gotAbort)
	}
	releases := len(h.tracker.Released)
	h.d.LeaseReport(h.ctx, "w-a", sessA2, &hubpb.LeaseReport{LeaseId: l1.GetLeaseId(), FencingToken: 1, Outcome: OutcomeFailed})
	if len(h.tracker.Released) != releases {
		t.Fatalf("a fenced report released the bead in Dolt: %v", h.tracker.Released)
	}
	if st := h.lease(second[0].GetLeaseId()).State; st != hubstore.LeaseActive {
		t.Fatalf("lease 2 state = %s after the stale report, want active", st)
	}
}

func TestRefusedLeaseIsReleasedAndOfferedToAnotherWorker(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sessA := h.connect("w-a", 1, linux())
	h.tick()
	first := h.leases("w-a")
	if len(first) != 1 {
		t.Fatalf("first dispatch = %v, want one lease to w-a", first)
	}
	h.connect("w-b", 1, linux())

	h.d.LeaseAck(h.ctx, "w-a", sessA, &hubpb.LeaseAck{LeaseId: first[0].GetLeaseId(), FencingToken: 1, Accepted: false, Reason: "memory gate"})

	if st := h.lease(first[0].GetLeaseId()).State; st != hubstore.LeaseReleased {
		t.Fatalf("refused lease state = %s, want released", st)
	}
	if got := h.tracker.ReleasedReasons["b1"]; got != "" {
		t.Fatalf("refusal released b1 with note %q, want no handoff note", got)
	}
	h.tick()
	if got := h.leases("w-a"); len(got) != 0 {
		t.Fatalf("refusing worker was offered %v again", got)
	}
	if got := h.leases("w-b"); len(got) != 1 || got[0].GetFencingToken() != 2 {
		t.Fatalf("w-b got %v, want b1 with fencing 2", got)
	}
}

func TestUnacknowledgedLeaseIsReleasedAfterAckTimeout(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	h.connect("w", 1, linux())
	h.tick()
	l := h.leases("w")
	if len(l) != 1 {
		t.Fatalf("dispatch = %v, want one lease", l)
	}

	h.advance(16 * time.Second)
	h.tick()

	if st := h.lease(l[0].GetLeaseId()).State; st != hubstore.LeaseReleased {
		t.Fatalf("lease state = %s, want released", st)
	}
	if note := h.tracker.ReleasedReasons["b1"]; !strings.HasPrefix(note, NoteLeaseAckTimeout) {
		t.Fatalf("Dolt release note = %q, want %s", note, NoteLeaseAckTimeout)
	}
	if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetAbortLease().GetLeaseId() != l[0].GetLeaseId() {
		t.Fatalf("worker got %v, want AbortLease for the timed-out lease", msgs)
	}
}

func TestLeaseReportOutcomes(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b-done", "done"), beads.Bead("b-fail", "fails"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b-done"}, hubstore.Drain{BeadID: "b-fail"})
	sess := h.connect("w", 2, linux())
	h.tick()
	byBead := map[string]*hubpb.DispatchLease{}
	for _, l := range h.leases("w") {
		byBead[l.GetBeadId()] = l
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Accepted: true})
	}
	if len(byBead) != 2 {
		t.Fatalf("leases = %v, want both beads", byBead)
	}

	done, fail := byBead["b-done"], byBead["b-fail"]
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: done.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: fail.GetLeaseId(), FencingToken: 1, Outcome: OutcomeFailed, Reason: "tests red"})

	for _, l := range []*hubpb.DispatchLease{done, fail} {
		if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease of %s state = %s, want released", l.GetBeadId(), st)
		}
	}
	if strings.Join(h.tracker.Released, ",") != "b-fail" {
		t.Fatalf("Dolt releases = %v, want only the failed bead", h.tracker.Released)
	}
	if note := h.tracker.ReleasedReasons["b-fail"]; !strings.HasPrefix(note, NoteLeaseFailed) {
		t.Fatalf("failed release note = %q, want %s", note, NoteLeaseFailed)
	}
	if st := h.tracker.Statuses["b-done"]; st != beads.StatusClosed {
		t.Fatalf("Dolt status of b-done = %q, want %q", st, beads.StatusClosed)
	}
	if reason := h.tracker.CloseReasons["b-done"]; !strings.HasPrefix(reason, NoteLeaseCompleted) {
		t.Fatalf("completed close reason = %q, want %s prefix", reason, NoteLeaseCompleted)
	}
}

func TestLeaseReportCompletedIdempotentAndSkipsResearch(t *testing.T) {
	t.Run("already closed bead is left untouched", func(t *testing.T) {
		h := newHarness(t, DefaultReposConfig())
		ready(h, beads.Bead("b-closed", "already closed"))
		h.repoWithDrains(hubstore.Drain{BeadID: "b-closed"})
		sess := h.connect("w", 1, linux())
		h.tick()
		l := h.leases("w")[0]
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

		// Worker already closed the bead with its own reason.
		if err := h.tracker.Close("b-closed", "PR #1 merged"); err != nil {
			t.Fatal(err)
		}
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted, Reason: "the run finished",
		})

		if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease state = %s, want released", st)
		}
		if len(h.tracker.Closed) != 1 || h.tracker.CloseReasons["b-closed"] != "PR #1 merged" {
			t.Fatalf("closed = %v reasons = %v, want single worker close preserved", h.tracker.Closed, h.tracker.CloseReasons)
		}
	})

	t.Run("research lease does not close its goal bead", func(t *testing.T) {
		h := newHarness(t, DefaultReposConfig())
		ready(h, beads.Bead("b-res", "needs spec"))
		h.repoWithDrains()
		sess := h.connect("w", 1, linux())
		now := h.d.now()
		l, err := h.store.CreateLease(h.ctx, hubstore.NewLease{
			HubRepoID: testRepo, BeadID: "b-res", WorkerClientID: "w", WorkerSessionID: sess,
			Workflow: "research", Now: now, ExpiresAt: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.LeaseID, FencingToken: l.FencingToken, Accepted: true})
		// Research hands its goal bead back to open before exiting.
		h.tracker.Statuses["b-res"] = beads.StatusOpen
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.LeaseID, FencingToken: l.FencingToken, Outcome: OutcomeCompleted, Reason: "the run finished",
		})

		if st := h.lease(l.LeaseID).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease state = %s, want released", st)
		}
		if st := h.tracker.Statuses["b-res"]; st != beads.StatusOpen {
			t.Fatalf("research goal bead status = %q, want open (not closed by hub)", st)
		}
	})
}

func TestResolveRepo(t *testing.T) {
	cfg, err := ParseReposConfig(`
[[repos]]
repo_name = "Org/Pinned"
dolt_host = "dolt.internal"
dolt_database = "pinned"
`)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, cfg)

	// A static entry wins over what the worker advertises.
	id, err := h.d.ResolveRepo(h.ctx, "org/pinned.git", &hubpb.RepoTrackerInfo{DoltHost: "elsewhere", DoltDatabase: "other"})
	if err != nil || id != "org/pinned" {
		t.Fatalf("ResolveRepo(pinned) = %q, %v; want org/pinned", id, err)
	}
	repo, err := h.store.GetRepo(h.ctx, id)
	if err != nil || repo.DoltHost != "dolt.internal" || repo.DoltDatabase != "pinned" || repo.DoltPort != 3306 || !repo.ConfigOverride {
		t.Fatalf("stored pinned repo = %+v, %v; want the static mapping", repo, err)
	}

	// An unlisted repository is admitted with its advertised tracker; one
	// with no owner/repo name is keyed by its tracker.
	id, err = h.d.ResolveRepo(h.ctx, "Org/Other", &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltPort: 3307, DoltDatabase: "other"})
	if err != nil || id != "org/other" {
		t.Fatalf("ResolveRepo(advertised) = %q, %v; want org/other", id, err)
	}
	id, err = h.d.ResolveRepo(h.ctx, "", &hubpb.RepoTrackerInfo{DoltHost: "Dolt.Example", DoltDatabase: "beads"})
	if err != nil || id != "dolt.example:3306/beads" {
		t.Fatalf("ResolveRepo(unnamed) = %q, %v; want dolt.example:3306/beads", id, err)
	}
	if _, err := h.d.ResolveRepo(h.ctx, "org/none", &hubpb.RepoTrackerInfo{}); !errors.Is(err, ErrNoTracker) {
		t.Fatalf("ResolveRepo(no tracker) err = %v, want ErrNoTracker", err)
	}

	// Allowlist mode refuses anything not listed.
	strict, err := ParseReposConfig("allow_worker_advertised = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newHarness(t, strict).d.ResolveRepo(h.ctx, "org/other", &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "other"}); !errors.Is(err, ErrRepoNotAllowed) {
		t.Fatalf("allowlist ResolveRepo err = %v, want ErrRepoNotAllowed", err)
	}
}

func TestOperatorAbortReleasesTheBeadAndOrdersTheWorkerToKillTheRun(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sess := h.connect("w", 1, linux())
	h.tick()
	l := h.leases("w")
	if len(l) != 1 {
		t.Fatalf("dispatch = %v, want one lease", l)
	}
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l[0].GetLeaseId(), FencingToken: 1, Accepted: true})

	if err := h.d.AbortLease(h.ctx, l[0].GetLeaseId(), "stuck"); err != nil {
		t.Fatalf("AbortLease: %v", err)
	}

	got := h.lease(l[0].GetLeaseId())
	if got.State != hubstore.LeaseAborted || got.ReleaseReason != "stuck" {
		t.Fatalf("lease = %s %q, want aborted: stuck", got.State, got.ReleaseReason)
	}
	if note := h.tracker.ReleasedReasons["b1"]; !strings.HasPrefix(note, NoteLeaseAborted) {
		t.Fatalf("Dolt release note = %q, want a %s handoff note", note, NoteLeaseAborted)
	}
	if msgs := h.take("w"); len(msgs) != 1 || msgs[0].GetAbortLease().GetLeaseId() != l[0].GetLeaseId() {
		t.Fatalf("worker got %v, want AbortLease", msgs)
	}
	if err := h.d.AbortLease(h.ctx, l[0].GetLeaseId(), ""); !errors.Is(err, ErrLeaseNotLive) {
		t.Fatalf("second abort err = %v, want ErrLeaseNotLive", err)
	}
	if err := h.d.AbortLease(h.ctx, "nope", ""); !errors.Is(err, hubstore.ErrLeaseNotFound) {
		t.Fatalf("unknown abort err = %v, want ErrLeaseNotFound", err)
	}
}

func TestHostLabelsPinABeadToNamedWorkerHosts(t *testing.T) {
	macTagged := func() *hubpb.WorkerCapabilities { c := linux(); c.Tags = []string{"xcode"}; return c }
	tests := []struct {
		name   string
		labels []string
		want   []string // client ids that may receive the lease
	}{
		{"single host", []string{"host:alpha"}, []string{"w-alpha"}},
		{"case-insensitive", []string{"HOST:Alpha"}, []string{"w-alpha"}},
		{"multiple hosts exclude unlisted ones", []string{"host:gamma", "host:BETA"}, []string{"w-beta"}},
		{"unknown host matches nobody", []string{"host:gamma"}, nil},
		{"host with worker-tag needs both", []string{"host:beta", "worker-tag:xcode"}, []string{"w-beta"}},
		{"host that lacks the tag matches nobody", []string{"host:alpha", "worker-tag:xcode"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, DefaultReposConfig())
			h.hosts["w-alpha"], h.hosts["w-beta"] = "Alpha", "beta"
			ready(h, beads.Bead("b1", "work", beads.WithLabels(tc.labels)))
			h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
			h.connect("w-alpha", 1, linux())
			h.connect("w-beta", 1, macTagged())
			h.connect("w-nohost", 1, linux())

			h.tick()

			var got []string
			for _, id := range []string{"w-alpha", "w-beta", "w-nohost"} {
				if len(h.leases(id)) > 0 {
					got = append(got, id)
				}
			}
			if len(got) > 1 {
				t.Fatalf("one bead leased to %v", got)
			}
			if len(tc.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("leased to %v, want no eligible worker", got)
				}
				return
			}
			if len(got) != 1 || !slices.Contains(tc.want, got[0]) {
				t.Fatalf("leased to %v, want one of %v", got, tc.want)
			}
		})
	}
}

func TestPostMergeWithheldUntilCloseoutPostMergeThenTargetsDefaultBranch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		defaultBranch string
		wantTarget    string
	}{
		{"repo default branch unset falls back to main", "", "main"},
		{"repo custom default branch honored", "trunk", "trunk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, DefaultReposConfig())
			pre := beads.Bead("e-pre", "pre-merge work")
			pm := beads.Bead("e-pm", "post-merge deploy", beads.WithLabels([]string{"post-merge"}))
			dep := beads.Bead("e-dep", "blocked by post-merge", beads.WithField("dependencies", []beads.Dependency{
				{IssueID: "e-dep", DependsOnID: "e-pm", Type: beads.BlockingDependency},
			}))
			after := beads.Bead("e-after", "added after integration")
			h.tracker.ChildrenByParent["epic-1"] = []beads.Record{pre, pm, dep}
			ready(h, pre, pm, dep)
			h.repoWithDrains(hubstore.Drain{BeadID: "epic-1", Kind: "epic"})
			if tc.defaultBranch != "" {
				repo, err := h.store.GetRepo(h.ctx, testRepo)
				if err != nil {
					t.Fatal(err)
				}
				repo.DefaultBranch = tc.defaultBranch
				if err := h.store.UpsertRepo(h.ctx, repo); err != nil {
					t.Fatal(err)
				}
			}
			h.connect("w", 4, linux())

			// Before CloseoutPostMerge: only pre-merge child is leased, with
			// empty TargetBranch; post-merge child and its dependent are withheld.
			h.tick()
			got := h.leases("w")
			if len(got) != 1 || got[0].GetBeadId() != "e-pre" || got[0].GetDrainEpic() != "epic-1" || got[0].GetTargetBranch() != "" {
				t.Fatalf("pre-merge leases = %v, want only e-pre on epic-1 with empty target_branch", got)
			}

			// Even with pre-merge closed and closeout in pr-open, post-merge
			// remains withheld (Integrated is gated strictly on CloseoutPostMerge).
			h.tracker.Statuses["e-pre"] = beads.StatusClosed
			h.tracker.ReadyBeads = []beads.Record{pm, dep}
			if err := h.store.SetDrainCloseout(h.ctx, testRepo, "epic-1", &model.EpicCloseout{
				Epic: "epic-1", Stage: model.CloseoutPROpen, PRNumber: 7,
			}, 0); err != nil {
				t.Fatal(err)
			}
			h.tick()
			if got := h.leases("w"); len(got) != 0 {
				t.Fatalf("leases during pr-open = %v, want none while not yet post-merge", got)
			}

			// Once CloseoutPostMerge is persisted, post-merge beads and any
			// post-integration additions dispatch targeting defaultBranch while
			// preserving DrainEpic.
			h.tracker.ChildrenByParent["epic-1"] = append(h.tracker.ChildrenByParent["epic-1"], after)
			h.tracker.ReadyBeads = []beads.Record{pm, dep, after}
			if err := h.store.SetDrainCloseout(h.ctx, testRepo, "epic-1", &model.EpicCloseout{
				Epic: "epic-1", Stage: model.CloseoutPostMerge, PRNumber: 7,
			}, 0); err != nil {
				t.Fatal(err)
			}
			h.tick()
			got = h.leases("w")
			if len(got) != 3 {
				t.Fatalf("post-merge leases = %v, want all 3 remaining beads", got)
			}
			for _, l := range got {
				if l.GetTargetBranch() != tc.wantTarget || l.GetDrainEpic() != "epic-1" {
					t.Errorf("lease %s: target_branch=%q drain_epic=%q, want %q / %q",
						l.GetBeadId(), l.GetTargetBranch(), l.GetDrainEpic(), tc.wantTarget, "epic-1")
				}
			}
		})
	}
}

// TestRefusalNeverRaisesAWorkersSlotsPastItsAdvertisedCapacity: a refused
// lease hands its slot back only up to the free slots the worker last
// advertised, so refusals cannot inflate the slots the hub pushes leases into.
func TestRefusalNeverRaisesAWorkersSlotsPastItsAdvertisedCapacity(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "one"), beads.Bead("b2", "two"), beads.Bead("b3", "three"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"}, hubstore.Drain{BeadID: "b2"}, hubstore.Drain{BeadID: "b3"})
	sess := h.connect("w", 1, linux())
	h.tick()
	first := h.leases("w")
	if len(first) != 1 {
		t.Fatalf("first dispatch = %v, want one lease", first)
	}
	// The worker re-advertises one slot, then refuses the first lease.
	h.d.Capacity(h.ctx, "w", sess, &hubpb.WorkerCapacity{FreeSlots: 1})
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: first[0].GetLeaseId(), FencingToken: 1, Reason: "max_spawns_per_tick reached on this tick"})

	h.tick()

	if got := h.leases("w"); len(got) != 1 {
		t.Fatalf("after the refusal the worker got %v, want one lease (its advertised capacity)", got)
	}
}

// TestAckTimeoutHandsTheLeasesSlotBack: a lease taken back for an ack
// timeout returns its slot to the worker (which may advertise the same
// capacity as before and so never re-advertise it), and its bead is offered
// to other workers first.
func TestAckTimeoutHandsTheLeasesSlotBack(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	ready(h, beads.Bead("b1", "one"), beads.Bead("b2", "two"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"}, hubstore.Drain{BeadID: "b2"})
	h.connect("w", 1, linux())
	h.tick()
	if got := h.leases("w"); len(got) != 1 {
		t.Fatalf("first dispatch = %v, want one lease", got)
	}

	h.advance(16 * time.Second)
	h.tick()

	var aborted int
	var leased []string
	for _, m := range h.take("w") {
		if m.GetAbortLease() != nil {
			aborted++
		}
		if l := m.GetDispatchLease(); l != nil {
			leased = append(leased, l.GetBeadId())
		}
	}
	// The timed-out bead itself waits out the refusal cooldown on this worker.
	if aborted != 1 || len(leased) != 1 || leased[0] != "b2" {
		t.Fatalf("after the ack timeout the worker got %d aborts and leases of %v, want 1 abort and b2", aborted, leased)
	}
}

func TestClosedBeadDrainsAutoRemovedAndEpicDrainsPreserved(t *testing.T) {
	t.Run("LeaseReport completed removes standalone bead drain but keeps failed and epic drains", func(t *testing.T) {
		h := newHarness(t, DefaultReposConfig())
		h.tracker.ChildrenByParent["epic-1"] = []beads.Record{beads.Bead("epic-child", "child")}
		ready(h, beads.Bead("b-done", "done"), beads.Bead("b-fail", "fails"), beads.Bead("epic-child", "child"))
		h.repoWithDrains(
			hubstore.Drain{BeadID: "b-done", Kind: "bead"},
			hubstore.Drain{BeadID: "b-fail", Kind: "bead"},
			hubstore.Drain{BeadID: "epic-1", Kind: "epic"},
		)
		sess := h.connect("w", 3, linux())
		h.tick()
		byBead := map[string]*hubpb.DispatchLease{}
		for _, l := range h.leases("w") {
			byBead[l.GetBeadId()] = l
			h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Accepted: true})
		}

		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: byBead["b-done"].GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: byBead["b-fail"].GetLeaseId(), FencingToken: 1, Outcome: OutcomeFailed, Reason: "red"})
		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: byBead["epic-child"].GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})

		drains, err := h.store.ListDrains(h.ctx, testRepo)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, dr := range drains {
			ids = append(ids, dr.BeadID)
		}
		if !slices.Equal(ids, []string{"b-fail", "epic-1"}) {
			t.Fatalf("remaining drains = %v, want [b-fail epic-1]", ids)
		}
	})

	t.Run("tick reconciliation removes externally closed bead drains with or without workers and preserves epic drains", func(t *testing.T) {
		var lookupCalls []string
		h := newHarnessWith(t, DefaultReposConfig(), func(opts *Options) {
			orig := opts.Trackers
			opts.Trackers = func(repo hubstore.Repo) (beads.Client, error) {
				tr, err := orig(repo)
				if err != nil {
					return nil, err
				}
				return &statusSpyTracker{Client: tr, calls: &lookupCalls}, nil
			}
		})
		openRec := beads.Bead("b-open", "still open")
		h.tracker.ChildrenByParent[""] = []beads.Record{openRec}
		h.tracker.ReadyBeads = []beads.Record{openRec}
		h.tracker.Statuses["b-ext-closed"] = beads.StatusClosed
		h.tracker.Statuses["epic-closed"] = beads.StatusClosed
		h.repoWithDrains(
			hubstore.Drain{BeadID: "b-ext-closed", Kind: "bead"},
			hubstore.Drain{BeadID: "b-open", Kind: "bead"},
			hubstore.Drain{BeadID: "epic-closed", Kind: "epic"},
		)

		// No worker attached: idle reconciliation removes b-ext-closed and
		// skips per-bead lookups for b-open because it is already unfinished.
		h.tick()

		drains, err := h.store.ListDrains(h.ctx, testRepo)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, dr := range drains {
			ids = append(ids, dr.BeadID)
		}
		if !slices.Equal(ids, []string{"b-open", "epic-closed"}) {
			t.Fatalf("after idle tick drains = %v, want [b-open epic-closed]", ids)
		}
		if slices.Contains(lookupCalls, "b-open") {
			t.Fatalf("idle tick per-bead lookup calls = %v, must not query open bead b-open", lookupCalls)
		}

		// A subsequent idle tick with only open bead and epic drains makes no per-bead lookup calls.
		lookupCalls = nil
		h.tick()
		if len(lookupCalls) != 0 {
			t.Fatalf("second idle tick per-bead lookup calls = %v, want none", lookupCalls)
		}

		// With an available worker: closing b-open externally removes it on dispatch tick.
		h.tracker.ReadyBeads = nil
		h.tracker.Statuses["b-open"] = beads.StatusClosed
		h.connect("w", 1, linux())
		h.tick()

		drains, err = h.store.ListDrains(h.ctx, testRepo)
		if err != nil {
			t.Fatal(err)
		}
		ids = nil
		for _, dr := range drains {
			ids = append(ids, dr.BeadID)
		}
		if !slices.Equal(ids, []string{"epic-closed"}) {
			t.Fatalf("after worker tick drains = %v, want [epic-closed]", ids)
		}
	})
}

type statusSpyTracker struct {
	beads.Client
	calls *[]string
}

func (s *statusSpyTracker) StatusOf(id string) (string, error) {
	*s.calls = append(*s.calls, id)
	return s.Client.StatusOf(id)
}

func (s *statusSpyTracker) Show(id string) (beads.Record, error) {
	*s.calls = append(*s.calls, id)
	return s.Client.Show(id)
}

func TestDispatchServesTheHigherPriorityDrainFirstWhateverItsRank(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	h.tracker.ChildrenByParent["root"] = []beads.Record{
		beads.Bead("epic-old", "older drain", beads.WithField("issue_type", "epic"), beads.WithPriority(2)),
		beads.Bead("epic-new", "newer drain", beads.WithField("issue_type", "epic"), beads.WithPriority(0)),
	}
	h.tracker.ChildrenByParent["epic-old"] = []beads.Record{beads.Bead("old-1", "old work", beads.WithPriority(2))}
	h.tracker.ChildrenByParent["epic-new"] = []beads.Record{beads.Bead("new-1", "new work", beads.WithPriority(0))}
	ready(h, beads.Bead("old-1", "old work", beads.WithPriority(2)), beads.Bead("new-1", "new work", beads.WithPriority(0)))
	h.repoWithDrains(hubstore.Drain{BeadID: "epic-old", Kind: "epic"}, hubstore.Drain{BeadID: "epic-new", Kind: "epic"})
	h.connect("w", 1, linux())

	h.tick()

	got := h.leases("w")
	if len(got) != 1 || got[0].GetBeadId() != "new-1" || got[0].GetDrainEpic() != "epic-new" {
		t.Fatalf("leases = %v, want new-1 from the P0 drain epic-new ahead of the earlier-ranked P2 drain", got)
	}
}

// TestNeverLeasesAChildOfABlockedEpic: the fake lists the gated child as
// ready (as a tracker that did not apply parent blocks would), so only the
// dispatcher's own guard can keep it from being leased.
func TestNeverLeasesAChildOfABlockedEpic(t *testing.T) {
	t.Run("grandchild under a sub-epic blocked by a sibling is not leased", func(t *testing.T) {
		h := newHarness(t, DefaultReposConfig())
		h.tracker.ChildrenByParent["root"] = []beads.Record{
			beads.Bead("E", "drain epic", beads.WithField("issue_type", "epic")),
		}
		h.tracker.ChildrenByParent["E"] = []beads.Record{
			beads.Bead("S", "sub epic", beads.WithField("issue_type", "epic"), beads.WithBlockedBy("t")),
			beads.Bead("t", "sibling blocker"),
		}
		h.tracker.ChildrenByParent["S"] = []beads.Record{beads.Bead("g", "grandchild work")}
		ready(h, beads.Bead("t", "sibling blocker"), beads.Bead("g", "grandchild work"))
		h.repoWithDrains(hubstore.Drain{BeadID: "E", Kind: "epic"})
		h.connect("w", 2, linux())

		h.tick()

		got := h.leases("w")
		if len(got) != 1 || got[0].GetBeadId() != "t" {
			t.Fatalf("leases = %v, want only t; g sits under sub-epic S blocked by t", got)
		}
	})

	t.Run("child of a blocked epic is withheld until the blocker closes", func(t *testing.T) {
		h := newHarness(t, DefaultReposConfig())
		h.tracker.ChildrenByParent["root"] = []beads.Record{
			beads.Bead("E", "blocked epic", beads.WithField("issue_type", "epic"), beads.WithBlockedBy("X")),
			beads.Bead("X", "blocker epic", beads.WithField("issue_type", "epic")),
		}
		h.tracker.ChildrenByParent["E"] = []beads.Record{beads.Bead("c1", "child work")}
		ready(h, beads.Bead("c1", "child work"))
		h.repoWithDrains(hubstore.Drain{BeadID: "E", Kind: "epic"})
		h.connect("w", 1, linux())

		h.tick()
		if got := h.leases("w"); len(got) != 0 {
			t.Fatalf("leases before X closes = %v, want none", got)
		}

		h.tracker.Statuses["X"] = beads.StatusClosed
		h.tick()

		got := h.leases("w")
		if len(got) != 1 || got[0].GetBeadId() != "c1" {
			t.Fatalf("leases after X closes = %v, want c1", got)
		}
	})
}

func TestCeilingDrainNeverPullsInAHigherPriorityBeadDrainsBead(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	x := beads.Bead("x", "outside blocker", beads.WithPriority(0))
	mid := beads.Bead("mid", "competing work", beads.WithPriority(1))
	h.tracker.ChildrenByParent["root"] = []beads.Record{
		beads.Bead("epic-c", "ceiling epic", beads.WithField("issue_type", "epic"), beads.WithPriority(2)), x, mid,
	}
	h.tracker.ChildrenByParent["epic-c"] = []beads.Record{
		beads.Bead("c-1", "ceiling work", beads.WithPriority(1), beads.WithBlockedBy("x")),
	}
	ready(h, x, mid)
	// The P2 ceiling drain is ranked first and would pull in its outside
	// blocker x; x's own bead drain is P0 and must keep it, so x outranks the
	// P1 drain on mid for the one slot.
	two := 2
	h.repoWithDrains(
		hubstore.Drain{BeadID: "epic-c", Kind: "epic", MaxPriority: &two},
		hubstore.Drain{BeadID: "mid"},
		hubstore.Drain{BeadID: "x"},
	)
	h.connect("w", 1, linux())

	h.tick()

	got := h.leases("w")
	if len(got) != 1 || got[0].GetBeadId() != "x" || got[0].GetDrainEpic() != "" {
		t.Fatalf("leases = %v, want x from its P0 bead drain, not pulled into the P2 ceiling drain", got)
	}
}

// reportDuringOutage leases b1 to worker w, then has w report outcome while
// StatusOf and Close are unreachable; it returns the lease and w's session.
func reportDuringOutage(t *testing.T, h *harness, fails map[string]error, outcome string) (*hubpb.DispatchLease, string) {
	t.Helper()
	ready(h, beads.Bead("b1", "work"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"})
	sess := h.connect("w", 1, linux())
	h.tick()
	got := h.leases("w")
	if len(got) != 1 {
		t.Fatalf("dispatch = %v, want one lease", got)
	}
	h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: got[0].GetLeaseId(), FencingToken: 1, Accepted: true})
	fails["StatusOf"], fails["Close"] = errUnreachable, errUnreachable
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
		LeaseId: got[0].GetLeaseId(), FencingToken: 1, Outcome: outcome, Reason: "PR merged",
	})
	l := h.lease(got[0].GetLeaseId())
	if l.State != hubstore.LeaseCompleting || l.ReportOutcome != outcome || l.ReportDetail != "PR merged" {
		t.Fatalf("lease after report during outage = %s %q/%q, want completing with the saved report", l.State, l.ReportOutcome, l.ReportDetail)
	}
	if len(h.tracker.Closed) != 0 {
		t.Fatalf("closed during outage = %v, want none", h.tracker.Closed)
	}
	return got[0], sess
}

func TestCompletedReportDuringTrackerOutageIsAppliedOnceTheTrackerIsBack(t *testing.T) {
	fails := map[string]error{}
	h := newHarnessWith(t, DefaultReposConfig(), withOutage(fails))
	l, _ := reportDuringOutage(t, h, fails, OutcomeCompleted)

	// Past the TTL with another worker free: the lease neither expires nor
	// gives its bead to someone else.
	h.connect("w2", 1, linux())
	h.advance(h.d.opts.LeaseTTL + time.Minute)
	if err := h.d.Tick(h.ctx); !errors.Is(err, beads.ErrUnreachable) {
		t.Fatalf("Tick during outage = %v, want the pending report's tracker error", err)
	}
	if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseCompleting {
		t.Fatalf("lease after TTL during outage = %s, want completing", st)
	}
	if got := h.leases("w2"); len(got) != 0 {
		t.Fatalf("re-dispatch during outage = %v, want none", got)
	}

	clear(fails)
	h.tick()
	h.tick()

	if !slices.Equal(h.tracker.Closed, []string{"b1"}) || len(h.tracker.Released) != 0 {
		t.Fatalf("closed = %v released = %v, want b1 closed once and nothing released", h.tracker.Closed, h.tracker.Released)
	}
	got := h.lease(l.GetLeaseId())
	if got.State != hubstore.LeaseReleased || !strings.HasPrefix(got.ReleaseReason, OutcomeCompleted) {
		t.Fatalf("lease = %s %q, want released with a %s reason", got.State, got.ReleaseReason, OutcomeCompleted)
	}
	drains, err := h.store.ListDrains(h.ctx, testRepo)
	if err != nil || len(drains) != 0 {
		t.Fatalf("drains = %v, %v; want the closed bead's drain removed", drains, err)
	}
}

func TestReportSavedDuringTrackerOutageIsAppliedAfterAHubRestart(t *testing.T) {
	fails := map[string]error{}
	h := newHarnessWith(t, DefaultReposConfig(), withOutage(fails))
	l, _ := reportDuringOutage(t, h, fails, OutcomeCompleted)

	// A fresh hub over the same store, with the tracker back and no worker.
	restarted, err := New(Options{
		Store:    h.store,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return h.tracker, nil },
		Repos:    DefaultReposConfig(),
		LeaseTTL: 5 * time.Minute, AckTimeout: 15 * time.Second,
		Now: h.d.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Tick(h.ctx); err != nil {
		t.Fatalf("first Tick after restart: %v", err)
	}
	if err := restarted.Tick(h.ctx); err != nil {
		t.Fatalf("second Tick after restart: %v", err)
	}

	if !slices.Equal(h.tracker.Closed, []string{"b1"}) {
		t.Fatalf("closed = %v, want b1 closed once", h.tracker.Closed)
	}
	if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
		t.Fatalf("lease = %s, want released", st)
	}
}

func TestCompletingLeaseKeepsItsFirstReportAndStillFencesStaleReports(t *testing.T) {
	fails := map[string]error{}
	h := newHarnessWith(t, DefaultReposConfig(), withOutage(fails))
	l, sess := reportDuringOutage(t, h, fails, OutcomeCompleted)

	// A repeated report with another outcome retries the saved one.
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeFailed, Reason: "late"})
	// A stale fencing token is ignored.
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 9, Outcome: OutcomeParked, Reason: "stale"})
	got := h.lease(l.GetLeaseId())
	if got.State != hubstore.LeaseCompleting || got.ReportOutcome != OutcomeCompleted || got.ReportDetail != "PR merged" {
		t.Fatalf("lease = %s %q/%q, want completing with the first report", got.State, got.ReportOutcome, got.ReportDetail)
	}

	// An operator abort throws the saved report away; a later report of the
	// aborted lease and later sweeps never close the bead.
	clear(fails)
	if err := h.d.AbortLease(h.ctx, l.GetLeaseId(), "stuck"); err != nil {
		t.Fatalf("AbortLease of a completing lease: %v", err)
	}
	h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeCompleted})
	h.tick()
	if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseAborted {
		t.Fatalf("lease = %s, want aborted", st)
	}
	if len(h.tracker.Closed) != 0 || len(h.tracker.Blocked) != 0 || !slices.Equal(h.tracker.Released, []string{"b1"}) {
		t.Fatalf("closed = %v blocked = %v released = %v, want only the abort's release", h.tracker.Closed, h.tracker.Blocked, h.tracker.Released)
	}
}

func TestReportOfADeletedBeadIsDroppedAndTheLeaseReleased(t *testing.T) {
	fails := map[string]error{}
	h := newHarnessWith(t, DefaultReposConfig(), withOutage(fails))
	l, _ := reportDuringOutage(t, h, fails, OutcomeCompleted)

	clear(fails)
	fails["StatusOf"] = fmt.Errorf("b1: %w", beads.ErrNotFound)
	h.tick()

	got := h.lease(l.GetLeaseId())
	if got.State != hubstore.LeaseReleased || !strings.Contains(got.ReleaseReason, "bead not found; report dropped") {
		t.Fatalf("lease = %s %q, want released with the report dropped", got.State, got.ReleaseReason)
	}
	if len(h.tracker.Closed) != 0 {
		t.Fatalf("closed = %v, want none", h.tracker.Closed)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Asset updates wait for the repository's workers
func TestMinimumClientVersionHoldsARepositorysBeadsBackFromOlderWorkers(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	h.versions["w-old"], h.versions["w-dev"], h.versions["w-new"] = "0.20.3", "dev", "0.21.0"
	ready(h, beads.Bead("b1", "one"), beads.Bead("b2", "two"))
	h.repoWithDrains(hubstore.Drain{BeadID: "b1"}, hubstore.Drain{BeadID: "b2"})
	if err := h.d.SetMinClientVersion(testRepo, "v1"); err == nil {
		t.Fatal("SetMinClientVersion(v1) succeeded, want a refused non-release version")
	}
	if err := h.d.SetMinClientVersion(testRepo, "0.21.0"); err != nil {
		t.Fatal(err)
	}
	h.connect("w-old", 2, linux())
	h.connect("w-dev", 2, linux())
	h.connect("w-new", 1, linux())

	h.tick()

	if got := append(h.leases("w-old"), h.leases("w-dev")...); len(got) != 0 {
		t.Fatalf("workers below the minimum got %v, want nothing", got)
	}
	if got := h.leases("w-new"); len(got) != 1 {
		t.Fatalf("worker at the minimum got %v, want one lease", got)
	}

	// Clearing the minimum hands the rest to the older workers again.
	if err := h.d.SetMinClientVersion(testRepo, ""); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if got := append(h.leases("w-old"), h.leases("w-dev")...); len(got) != 1 {
		t.Fatalf("after clearing the minimum the older workers got %v, want the remaining bead", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Asset updates wait for the repository's workers
func TestMinimumClientVersionExemptsReleaseFixConflictAndReviewBeads(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	h.versions["w-old"] = "0.20.3"
	regular := beads.Bead("b-reg", "regular work")
	conflict := beads.Bead("b-conflict", "resolve conflict", beads.WithLabels([]string{"release-conflict"}))
	review := beads.Bead("b-review", "fix combined review", beads.WithLabels([]string{"release-combined-review"}))
	runFix := beads.Bead("b-fix", "fix failed soak", beads.WithLabels([]string{"release-run:run-1"}))
	ready(h, regular, conflict, review, runFix)
	h.repoWithDrains(
		hubstore.Drain{BeadID: "b-reg"},
		hubstore.Drain{BeadID: "b-conflict"},
		hubstore.Drain{BeadID: "b-review"},
		hubstore.Drain{BeadID: "b-fix"},
	)
	if err := h.d.SetMinClientVersion(testRepo, "0.21.0"); err != nil {
		t.Fatal(err)
	}
	h.connect("w-old", 4, linux())
	h.tick()

	var got []string
	for _, l := range h.leases("w-old") {
		got = append(got, l.GetBeadId())
	}
	if slices.Contains(got, "b-reg") {
		t.Fatalf("older worker leased regular bead %v while minimum 0.21.0 is set", got)
	}
	for _, id := range []string{"b-conflict", "b-review", "b-fix"} {
		if !slices.Contains(got, id) {
			t.Fatalf("older worker leases = %v, want exempt release bead %s", got, id)
		}
	}
}

func TestLeaseReportParkedEmitsParkedNeedsHumanWake(t *testing.T) {
	t.Run("no open blockers emits immediate parked-needs-human wake matching UnblockFlow key", func(t *testing.T) {
		var mu sync.Mutex
		var wakes []supervisorflows.WakeException
		h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
			o.Acceptance = &AcceptanceHooks{
				EmitWake: func(_ context.Context, e supervisorflows.WakeException) {
					mu.Lock()
					wakes = append(wakes, e)
					mu.Unlock()
				},
			}
		})
		bead := beads.Bead("b-parked", "needs human choice", beads.WithLabels([]string{"needs-human"}))
		ready(h, bead)
		h.tracker.Records["b-parked"] = bead
		h.repoWithDrains(hubstore.Drain{BeadID: "b-parked"})
		sess := h.connect("w", 1, linux())
		h.tick()
		l := h.leases("w")[0]
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeParked, Reason: "needs human decision",
		})

		if st := h.lease(l.GetLeaseId()).State; st != hubstore.LeaseReleased {
			t.Fatalf("lease state = %s, want released", st)
		}
		mu.Lock()
		got := slices.Clone(wakes)
		mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("emitted wakes = %+v, want 1 parked-needs-human wake", got)
		}
		want := supervisorflows.ParkedNeedsHumanWake("hub:"+testRepo, testRepo, supervisorflows.UnblockParked{
			Bead:   "b-parked",
			Reason: "needs human decision",
			Labels: []string{"needs-human"},
		})
		w := got[0]
		if w.Flow != supervisorflows.UnblockFlowName || w.Kind != supervisorflows.WakeParkedNeedsHuman || w.Severity != supervisorflows.WakeEscalate {
			t.Fatalf("wake identity = (%q, %q, %q), want (%q, %q, %q)", w.Flow, w.Kind, w.Severity, supervisorflows.UnblockFlowName, supervisorflows.WakeParkedNeedsHuman, supervisorflows.WakeEscalate)
		}
		if w.DedupKey != want.DedupKey {
			t.Fatalf("wake DedupKey = %q, want %q (matching UnblockFlow)", w.DedupKey, want.DedupKey)
		}
		if w.Repo != testRepo || w.Target != "b-parked" {
			t.Fatalf("wake repo/target = (%q, %q), want (%q, %q)", w.Repo, w.Target, testRepo, "b-parked")
		}
		if !strings.Contains(w.Summary, "needs human decision") {
			t.Fatalf("wake Summary = %q, want park reason", w.Summary)
		}
		if w.Facts["client"] != "hub:"+testRepo || w.Facts["bead"] != "b-parked" || w.Facts["reason"] != "needs human decision" || w.Facts["worker_client"] != "w" {
			t.Fatalf("wake Facts = %#v, want client/bead/reason/worker_client", w.Facts)
		}
	})

	t.Run("bead with open blocking dependency emits no wake", func(t *testing.T) {
		var mu sync.Mutex
		var wakes []supervisorflows.WakeException
		h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
			o.Acceptance = &AcceptanceHooks{
				EmitWake: func(_ context.Context, e supervisorflows.WakeException) {
					mu.Lock()
					wakes = append(wakes, e)
					mu.Unlock()
				},
			}
		})
		bead := beads.Bead("b-blocked", "waiting on dep")
		ready(h, bead)
		h.tracker.Records["b-blocked"] = bead
		h.repoWithDrains(hubstore.Drain{BeadID: "b-blocked"})
		sess := h.connect("w", 1, linux())
		h.tick()
		l := h.leases("w")[0]
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

		// Worker added an open blocking dependency before parking the lease.
		h.tracker.BlockersByBead["b-blocked"] = []string{"b-upstream"}
		h.tracker.Statuses["b-upstream"] = beads.StatusOpen

		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeParked, Reason: "blocked on b-upstream",
		})

		mu.Lock()
		got := slices.Clone(wakes)
		mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("emitted wakes = %+v, want none when bead has an open blocker", got)
		}
	})

	t.Run("reason referencing a PR emits no wake", func(t *testing.T) {
		var mu sync.Mutex
		var wakes []supervisorflows.WakeException
		h := newHarnessWith(t, DefaultReposConfig(), func(o *Options) {
			o.Acceptance = &AcceptanceHooks{
				EmitWake: func(_ context.Context, e supervisorflows.WakeException) {
					mu.Lock()
					wakes = append(wakes, e)
					mu.Unlock()
				},
			}
		})
		bead := beads.Bead("b-pr", "waiting on pull request")
		ready(h, bead)
		h.tracker.Records["b-pr"] = bead
		h.repoWithDrains(hubstore.Drain{BeadID: "b-pr"})
		sess := h.connect("w", 1, linux())
		h.tick()
		l := h.leases("w")[0]
		h.d.LeaseAck(h.ctx, "w", sess, &hubpb.LeaseAck{LeaseId: l.GetLeaseId(), FencingToken: 1, Accepted: true})

		h.d.LeaseReport(h.ctx, "w", sess, &hubpb.LeaseReport{
			LeaseId: l.GetLeaseId(), FencingToken: 1, Outcome: OutcomeParked, Reason: "awaiting PR #12",
		})

		mu.Lock()
		got := slices.Clone(wakes)
		mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("emitted wakes = %+v, want none when park reason references a PR", got)
		}
	})
}

func TestDispatchAssignsDeployWorkflow(t *testing.T) {
	h := newHarness(t, DefaultReposConfig())
	deployBead := beads.Bead("b-deploy", "deploy service", beads.WithLabels([]string{"deploy"}))
	pm := beads.Bead("e-pm", "post-merge deploy", beads.WithLabels([]string{"post-merge"}))
	dep := beads.Bead("e-dep", "blocked by post-merge", beads.WithField("dependencies", []beads.Dependency{
		{IssueID: "e-dep", DependsOnID: "e-pm", Type: beads.BlockingDependency},
	}))
	after := beads.Bead("e-after", "ordinary post-integration bead")

	h.tracker.ChildrenByParent["epic-1"] = []beads.Record{pm, dep, after}
	ready(h, deployBead, pm, dep, after)
	h.repoWithDrains(
		hubstore.Drain{BeadID: "b-deploy", Kind: "bead"},
		hubstore.Drain{BeadID: "epic-1", Kind: "epic"},
	)
	if err := h.store.SetDrainCloseout(h.ctx, testRepo, "epic-1", &model.EpicCloseout{
		Epic: "epic-1", Stage: model.CloseoutPostMerge, PRNumber: 7,
	}, 0); err != nil {
		t.Fatal(err)
	}
	h.connect("w", 4, linux())
	h.tick()

	got := map[string]string{}
	for _, l := range h.leases("w") {
		got[l.GetBeadId()] = l.GetWorkflow()
	}
	want := map[string]string{
		"b-deploy": events.WorkflowDeploy,
		"e-pm":     events.WorkflowDeploy,
		"e-dep":    events.WorkflowDeploy,
		"e-after":  events.WorkflowBuild,
	}
	for id, wf := range want {
		if got[id] != wf {
			t.Errorf("lease %s workflow = %q, want %q (all=%v)", id, got[id], wf, got)
		}
	}
}
