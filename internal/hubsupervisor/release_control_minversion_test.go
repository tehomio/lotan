package hubsupervisor_test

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
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// minVersionTracker is a shared beads.Client (for hubdispatch) and
// hubsupervisor.DefectBeadTracker (for ReleaseFixBeads) backed by beads.Fake.
type minVersionTracker struct {
	*beads.Fake
	mu  sync.Mutex
	seq int
}

func newMinVersionTracker(ready ...beads.Record) *minVersionTracker {
	f := beads.NewFake()
	for _, r := range ready {
		if r.Status == "" {
			r.Status = beads.StatusOpen
		}
		f.ReadyBeads = append(f.ReadyBeads, r)
	}
	return &minVersionTracker{Fake: f}
}

func (m *minVersionTracker) addReady(rec beads.Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec.Status == "" {
		rec.Status = beads.StatusOpen
	}
	m.ReadyBeads = append(m.ReadyBeads, rec)
}

func (m *minVersionTracker) closeBead(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ReadyBeads = slices.DeleteFunc(m.ReadyBeads, func(r beads.Record) bool { return r.ID == id })
	m.Closed = append(m.Closed, id)
}

func (m *minVersionTracker) Create(req doltbeads.CreateBeadRequest) (beads.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	rec := beads.Record{
		ID:       fmt.Sprintf("fix-%d", m.seq),
		Title:    req.Title,
		Status:   beads.StatusOpen,
		Labels:   slices.Clone(req.Labels),
		Parent:   req.Parent,
		Metadata: req.Metadata,
	}
	m.ReadyBeads = append(m.ReadyBeads, rec)
	return rec, nil
}

func (m *minVersionTracker) AddLabel(beadID, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.ReadyBeads {
		if m.ReadyBeads[i].ID == beadID {
			if !slices.Contains(m.ReadyBeads[i].Labels, label) {
				m.ReadyBeads[i].Labels = append(m.ReadyBeads[i].Labels, label)
			}
			return nil
		}
	}
	return nil
}

func (m *minVersionTracker) StatusOf(beadID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.ReadyBeads {
		if r.ID == beadID {
			return r.Status, nil
		}
	}
	if slices.Contains(m.Closed, beadID) {
		return beads.StatusClosed, nil
	}
	return "", nil
}

// drainStoreRelay turns ReleaseFixBeads.DrainAdd into a live hub store drain
// so the test's real hubdispatch.Dispatcher sees filed fix beads immediately.
type drainStoreRelay struct {
	supervisorflows.FakeRelay
	st  hubstore.Store
	now func() time.Time
}

func (r *drainStoreRelay) DrainAdd(ctx context.Context, _ string, beadID, _ string) error {
	return r.st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: beadID, Kind: "bead", SetAt: r.now()})
}

// minVersionDispatch is a real hub dispatcher over the rig's store with
// workers whose Connect streams are recorded: what a worker is leased is what
// the dispatcher decides.
type minVersionDispatch struct {
	t       *testing.T
	d       *hubdispatch.Dispatcher
	tracker *minVersionTracker
	st      hubstore.Store
	now     func() time.Time

	mu     sync.Mutex
	leased map[string][]string // bead ids leased, by client id
}

func newMinVersionDispatch(t *testing.T, g *rcRig, beadID string) *minVersionDispatch {
	t.Helper()
	var recs []beads.Record
	if beadID != "" {
		recs = append(recs, beads.Bead(beadID, "a bead of the controlled repository"))
	}
	tracker := newMinVersionTracker(recs...)
	d, err := hubdispatch.New(hubdispatch.Options{
		Store:    g.st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos:    hubdispatch.DefaultReposConfig(),
		LeaseTTL: 5 * time.Minute, Now: g.clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if beadID != "" {
		if err := g.st.PutDrain(context.Background(), hubstore.Drain{HubRepoID: repoID, BeadID: beadID, Kind: "bead", SetAt: g.clk.now()}); err != nil {
			t.Fatal(err)
		}
	}
	return &minVersionDispatch{t: t, d: d, tracker: tracker, st: g.st, now: g.clk.now, leased: map[string][]string{}}
}

// addDrainedBead adds a ready bead to the shared tracker and drains it.
func (m *minVersionDispatch) addDrainedBead(rec beads.Record) {
	m.t.Helper()
	m.tracker.addReady(rec)
	if err := m.st.PutDrain(context.Background(), hubstore.Drain{HubRepoID: repoID, BeadID: rec.ID, Kind: "bead", SetAt: m.now()}); err != nil {
		m.t.Fatal(err)
	}
}

// connect attaches a worker of client version version with slots free slots.
func (m *minVersionDispatch) connect(clientID, version string) {
	m.connectSlots(clientID, version, 1)
}

func (m *minVersionDispatch) connectSlots(clientID, version string, slots int32) {
	m.t.Helper()
	session := clientID + "-s"
	m.d.Attach(hubdispatch.Worker{
		ClientID: clientID, SessionID: session, HubRepoID: repoID, ClientVersion: version,
		Capabilities: &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, Os: "linux", Arch: "amd64"},
		Send: func(msg *hubpb.ConnectResponse) error {
			if l := msg.GetDispatchLease(); l != nil {
				m.mu.Lock()
				m.leased[clientID] = append(m.leased[clientID], l.GetBeadId())
				m.mu.Unlock()
			}
			return nil
		},
	})
	m.d.Capacity(context.Background(), clientID, session, &hubpb.WorkerCapacity{FreeSlots: slots})
}

// leases ticks the dispatcher and returns the beads clientID was leased so far.
func (m *minVersionDispatch) leases(clientID string) []string {
	m.t.Helper()
	if err := m.d.Tick(context.Background()); err != nil {
		m.t.Fatalf("dispatcher tick: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.leased[clientID]...)
}

// minVersionControl plans the lotan 0.16.0 release with its item requiring
// workers from 0.16.0 (the plan's own version).
var minVersionControl = strings.Replace(lotanControl, `"coupling":"companion"`, `"coupling":"companion","minClientVersion":"0.16.0"`, 1)

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestReleaseControlRefusesMinClientVersionAbovePlanVersion(t *testing.T) {
	above := strings.Replace(lotanControl, `"coupling":"companion"`, `"coupling":"companion","minClientVersion":"0.17.0"`, 1)
	g := newRCRig(t, above)
	_, err := g.c.AttachControl(context.Background(), repoID, rcPlan, []byte(above), supActor)
	var rcErr *releasecontrol.Error
	if !errors.As(err, &rcErr) || rcErr.Code != releasecontrol.CodeInvalidControl {
		t.Fatalf("AttachControl(minClientVersion 0.17.0 > plan 0.16.0) = %v, want %s", err, releasecontrol.CodeInvalidControl)
	}
	if _, err := g.c.AttachControl(context.Background(), repoID, rcPlan, []byte(minVersionControl), supActor); err != nil {
		t.Fatalf("AttachControl(minClientVersion 0.16.0 == plan 0.16.0) = %v, want nil", err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestReleaseControlKeepsTheRepositorysBeadsFromWorkersBelowThePlansMinimumClientVersion(t *testing.T) {
	g := newRCRig(t, minVersionControl)
	disp := newMinVersionDispatch(t, g, "b1")
	g.clientVersions = disp.d
	g.c = g.controller(t)

	// Until the rollout is verified live on the hub (before approval and
	// throughout prepare/merge/qualifying/releasing), nothing is held back.
	if _, err := g.c.AttachControl(context.Background(), repoID, rcPlan, []byte(g.control), supActor); err != nil {
		t.Fatal(err)
	}
	g.tick(t)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum before approval = %q, want none", got)
	}

	cards, err := g.st.ListApprovals(context.Background(), hubstore.ApprovalFilter{HubRepoID: repoID, Kind: "release-control-approve", Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("contents cards = %v, %v; want one", cards, err)
	}
	g.approve(t, cards[0].ApprovalID)
	g.tick(t)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum right after approval (before rollout verification) = %q, want none", got)
	}

	// Hold the rollout verification until we confirm rolling_out before
	// verification still does not apply the minimum.
	g.f.onMerge = nil
	run := g.until(t, cards[0].TargetRef, hubstore.ReleaseRunQualifying, 10)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum while qualifying = %q, want none", got)
	}
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 10)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum while rollout merged but not yet verified = %q, want none", got)
	}

	// Once the hub runs 0.16.0 healthy and the rollout verifies live, the
	// minimum applies and holds back regular beads from older workers.
	g.rt.set("0.16.0", "boot-2", g.clk.now())
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 5)
	if got := disp.d.MinClientVersion(repoID); got != "0.16.0" {
		t.Fatalf("minimum after rollout verified live = %q, want 0.16.0", got)
	}
	disp.connect("w-old", "0.15.0")
	if got := disp.leases("w-old"); len(got) != 0 {
		t.Fatalf("a worker below the plan's minimum was leased %v after rollout verification, want nothing", got)
	}

	// A restarted hub has a fresh dispatcher (the minimum is not persisted):
	// the controller applies it again on its next pass.
	restarted := newMinVersionDispatch(t, g, "b1")
	g.clientVersions = restarted.d
	g.c = g.controller(t)
	g.tick(t)
	restarted.connect("w-old", "0.15.0")
	if got := restarted.leases("w-old"); len(got) != 0 {
		t.Fatalf("after a restart the older worker was leased %v, want nothing", got)
	}
	restarted.connect("w-new", "0.16.0")
	if got := restarted.leases("w-new"); len(got) != 1 {
		t.Fatalf("the worker at the minimum was leased %v, want the bead", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestReleaseControlLiftsTheMinimumClientVersionWhenTheRunEnds(t *testing.T) {
	g := newRCRig(t, minVersionControl)
	disp := newMinVersionDispatch(t, g, "b1")
	g.clientVersions = disp.d
	g.c = g.controller(t)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)

	disp.connect("w-old", "0.15.0")
	if got := disp.leases("w-old"); len(got) != 0 {
		t.Fatalf("an older worker was leased %v while soaking, want nothing", got)
	}

	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum after run ended = %q, want none", got)
	}
	if got := disp.leases("w-old"); len(got) != 1 {
		t.Fatalf("after the run ended the older worker was leased %v, want the bead", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestReleaseControlPlanRequiringOwnVersionFinishesThroughConflictAndFailedSoak(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, minVersionControl)
	disp := newMinVersionDispatch(t, g, "")
	g.clientVersions = disp.d
	g.fixBeads = &hubsupervisor.ReleaseFixBeads{
		Beads: &hubsupervisor.HubDefectsAdapter{
			Repos:    g.st,
			Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return disp.tracker, nil },
		},
		Relay:    &drainStoreRelay{st: g.st, now: g.clk.now},
		Counters: g.st,
		Now:      g.clk.now,
	}
	g.c = g.controller(t)

	// Start with only an older (0.15.0) worker and a conflicting planned PR #10.
	g.f.setPR(repoID, 10, func(p *fakeRCPR) {
		p.pr.Mergeable = "CONFLICTING"
		p.pr.MergeStateStatus = "DIRTY"
	})
	disp.connectSlots("w-old", "0.15.0", 4)

	run := g.attach(t)
	// Prepare files and drains a conflict bead; minClientVersion is not
	// applied yet (and conflict beads are exempt anyway), so w-old leases it.
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum while resolving conflict = %q, want none", got)
	}
	leased := disp.leases("w-old")
	if len(leased) != 1 {
		t.Fatalf("w-old leases during conflict = %v, want the filed conflict bead", leased)
	}
	conflictBead := leased[0]

	// Worker resolves the conflict, closes the conflict bead, and a passing
	// combined-change review is recorded at PR #10's new head.
	disp.tracker.closeBead(conflictBead)
	const resolvedSHA = "1212121212121212121212121212121212121212"
	g.f.setPR(repoID, 10, func(p *fakeRCPR) {
		p.pr.HeadSHA = resolvedSHA
		p.pr.Mergeable = "MERGEABLE"
		p.pr.MergeStateStatus = "CLEAN"
	})
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if err := g.c.RecordReview(ctx, run.RunID, 10, resolvedSHA, releasetrain.ReviewPass, "", supActor); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}

	// Qualification, release, and rollout verification proceed to soaking.
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)
	if got := disp.d.MinClientVersion(repoID); got != "0.16.0" {
		t.Fatalf("minimum while soaking = %q, want 0.16.0", got)
	}

	// While 0.16.0 is active, regular beads wait for 0.16.0+ workers, but the
	// run's own fix bead still leases to w-old.
	disp.addDrainedBead(beads.Bead("b-regular", "regular repo work"))
	disp.addDrainedBead(beads.Bead("b-run-fix", "fix soak issue", beads.WithLabels([]string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID})))
	leased = disp.leases("w-old")
	if slices.Contains(leased, "b-regular") {
		t.Fatalf("w-old leased regular bead %v while minimum 0.16.0 is active", leased)
	}
	if !slices.Contains(leased, "b-run-fix") {
		t.Fatalf("w-old leases = %v, want run fix bead b-run-fix even while minimum 0.16.0 is active", leased)
	}

	// Soak fails -> run enters rolling_back -> minimum lifts immediately.
	if _, err := g.c.FailSoak(ctx, run.RunID, "error rate elevated", supActor); err != nil {
		t.Fatalf("FailSoak: %v", err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
		t.Fatalf("state after failed soak = %s, want rolling_back", got.State)
	}
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum during rollback = %q, want lifted immediately", got)
	}
	if got := disp.leases("w-old"); !slices.Contains(got, "b-regular") {
		t.Fatalf("w-old leases after rollback lifted minimum = %v, want b-regular", got)
	}

	// Rollback finishes and enters retrying; minimum stays lifted.
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum while retrying = %q, want none", got)
	}

	// Fix PR merges; attempt 2 runs, verifies rollout live, and finishes released.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): lower error rate", HeadRef: "fix/soak", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/acceptance/run.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.f.releases["v0.16.1"] = &supervisorforge.ReleaseView{TagName: "v0.16.1", Assets: []supervisorforge.ReleaseAsset{{Name: "x"}}}
	g.f.putFile(rcTevel, "lotan-settings-2", rcFile, "spec:\n"+markerLine("v0.15.0")+"\n")
	g.until(t, run.RunID, hubstore.ReleaseRunPreparing, 5)
	g.qualify(t, rcRelSHA2, "0.16.1")
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) {
		p.merged, p.closed = false, false
		p.pr.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	})
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == rcCompanion {
			g.rt.set("0.16.1", "boot-4", g.clk.now())
		}
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)
	if got := disp.d.MinClientVersion(repoID); got != "0.16.0" {
		t.Fatalf("minimum while attempt 2 soaks = %q, want 0.16.0", got)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum after attempt 2 released = %q, want none", got)
	}
}
