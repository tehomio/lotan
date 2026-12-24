package hubsupervisor_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// minVersionDispatch is a real hub dispatcher over the rig's store with one
// ready bead of the controlled repository and workers whose Connect streams
// are recorded: what a worker is leased is what the dispatcher decides.
type minVersionDispatch struct {
	t *testing.T
	d *hubdispatch.Dispatcher

	mu     sync.Mutex
	leased map[string][]string // bead ids leased, by client id
}

func newMinVersionDispatch(t *testing.T, g *rcRig, beadID string) *minVersionDispatch {
	t.Helper()
	tracker := beads.NewFake()
	tracker.ReadyBeads = append(tracker.ReadyBeads, beads.Bead(beadID, "a bead of the controlled repository"))
	d, err := hubdispatch.New(hubdispatch.Options{
		Store:    g.st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos:    hubdispatch.DefaultReposConfig(),
		LeaseTTL: 5 * time.Minute, Now: g.clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.st.PutDrain(context.Background(), hubstore.Drain{HubRepoID: repoID, BeadID: beadID, Kind: "bead", SetAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	return &minVersionDispatch{t: t, d: d, leased: map[string][]string{}}
}

// connect attaches a worker of client version version with one free slot.
func (m *minVersionDispatch) connect(clientID, version string) {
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
	m.d.Capacity(context.Background(), clientID, session, &hubpb.WorkerCapacity{FreeSlots: 1})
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

// minVersionControl plans the lotan release with its item requiring workers
// from 0.17.0.
var minVersionControl = strings.Replace(lotanControl, `"coupling":"companion"`, `"coupling":"companion","minClientVersion":"0.17.0"`, 1)

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestReleaseControlKeepsTheRepositorysBeadsFromWorkersBelowThePlansMinimumClientVersion(t *testing.T) {
	g := newRCRig(t, minVersionControl)
	disp := newMinVersionDispatch(t, g, "b1")
	g.clientVersions = disp.d
	g.c = g.controller(t)

	// Until the contents are approved nothing is held back.
	if _, err := g.c.AttachControl(context.Background(), repoID, rcPlan, []byte(g.control), supActor); err != nil {
		t.Fatal(err)
	}
	g.tick(t)
	if got := disp.d.MinClientVersion(repoID); got != "" {
		t.Fatalf("minimum before the approval = %q, want none", got)
	}

	// Once bound, an older worker is not leased the repository's bead.
	cards, err := g.st.ListApprovals(context.Background(), hubstore.ApprovalFilter{HubRepoID: repoID, Kind: "release-control-approve", Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("contents cards = %v, %v; want one", cards, err)
	}
	g.approve(t, cards[0].ApprovalID)
	g.tick(t)
	disp.connect("w-old", "0.16.0")
	if got := disp.leases("w-old"); len(got) != 0 {
		t.Fatalf("a worker below the plan's minimum was leased %v, want nothing", got)
	}

	// A restarted hub has a fresh dispatcher (the minimum is not persisted):
	// the controller applies it again on its next pass.
	restarted := newMinVersionDispatch(t, g, "b1")
	g.clientVersions = restarted.d
	g.c = g.controller(t)
	g.tick(t)
	// The older worker is checked alone: with both attached the tie would go
	// to the lower client id whether or not a minimum is set.
	restarted.connect("w-old", "0.16.0")
	if got := restarted.leases("w-old"); len(got) != 0 {
		t.Fatalf("after a restart the older worker was leased %v, want nothing", got)
	}
	restarted.connect("w-new", "0.17.0")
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
	disp.connect("w-old", "0.16.0")
	if got := disp.leases("w-old"); len(got) != 0 {
		t.Fatalf("an older worker was leased %v during the run, want nothing", got)
	}

	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, "released", 60)

	if got := disp.leases("w-old"); len(got) != 1 {
		t.Fatalf("after the run ended the older worker was leased %v, want the bead", got)
	}
}
