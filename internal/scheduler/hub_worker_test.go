// Whole-tick suite for hub-worker mode ([server] mode = "worker"): the loop
// runs only lotan-server's leases, never selects, claims or closes an epic
// locally, refuses a lease its local guardrails refuse, and fences the
// tracker once the hub aborts a lease.
package scheduler

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worker"
)

// countingBeads counts the local selection and listing calls a worker must
// never make, over the world's fake.
type countingBeads struct {
	*beads.Fake
	ready, unfinished, focusTree int
}

func (c *countingBeads) Ready() ([]beads.Record, error) {
	c.ready++
	return c.Fake.Ready()
}

func (c *countingBeads) Unfinished() ([]beads.Record, error) {
	c.unfinished++
	return c.Fake.Unfinished()
}

func (c *countingBeads) FocusTree(roots []string) ([]beads.Record, error) {
	c.focusTree++
	return c.Fake.FocusTree(roots)
}

// newWorkerWorld is a drains world with a ready, drained bead tevel-local
// that a standalone loop would claim, put in hub-worker mode.
func newWorkerWorld(t *testing.T, opts ...worldOption) (*world, *HubWorker, *countingBeads) {
	t.Helper()
	w := newDrainsWorld(t, opts...)
	w.ready(drainBead("tevel-local", "a bead only the hub may lease"))
	counting := &countingBeads{Fake: w.Beads}
	w.S.Beads = counting
	hw := NewHubWorker()
	w.S.UseHubWorker(hw)
	return w, hw, counting
}

func lease(id, bead string, labels ...string) *hubpb.DispatchLease {
	return &hubpb.DispatchLease{
		LeaseId: id, FencingToken: 3, HubRepoId: "org/app", BeadId: bead, Workflow: "build",
		BeadTitle: "leased " + bead, BeadLabels: labels,
	}
}

// acks and reports split an outbox.
func acks(msgs []*hubpb.ConnectRequest) []*hubpb.LeaseAck {
	var out []*hubpb.LeaseAck
	for _, m := range msgs {
		if a := m.GetLeaseAck(); a != nil {
			out = append(out, a)
		}
	}
	return out
}

func reports(msgs []*hubpb.ConnectRequest) []*hubpb.LeaseReport {
	var out []*hubpb.LeaseReport
	for _, m := range msgs {
		if r := m.GetLeaseReport(); r != nil {
			out = append(out, r)
		}
	}
	return out
}

func assertNoLocalTrackerWrites(t *testing.T, w *world, c *countingBeads) {
	t.Helper()
	if c.ready != 0 || len(w.Beads.ClaimCalls) != 0 {
		t.Errorf("local selection: Ready called %d times, Claim calls %v; want none", c.ready, w.Beads.ClaimCalls)
	}
	if len(w.Beads.Released) != 0 || len(w.Beads.Blocked) != 0 {
		t.Errorf("local tracker writes: released %v, blocked %v; want none", w.Beads.Released, w.Beads.Blocked)
	}
}

func TestHubWorkerWithoutLeasesNeverSelectsClaimsOrClosesLocally(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	// A drained epic: a standalone loop lists the unfinished beads to resolve
	// the drains and close finished epics on every tick.
	drainsEpic(w, "tevel-ep", 1)
	drainsSet(w, "tevel-ep", true)

	w.tick()
	w.tick()

	assertNoLocalTrackerWrites(t, w, counting)
	if len(w.Beads.Closed) != 0 {
		t.Errorf("the worker closed %v locally", w.Beads.Closed)
	}
	if counting.unfinished != 0 || counting.focusTree != 0 {
		t.Errorf("drain and epic listings: Unfinished %d, FocusTree %d; want none", counting.unfinished, counting.focusTree)
	}
	if titles := w.paneTitles(worldSlavesTab); titles != "" {
		t.Errorf("worker panes = %q, want none", titles)
	}
	if c := hw.Capacity(); c.GetFreeSlots() != 2 || c.GetHoldReason() != "" {
		t.Errorf("capacity = %v, want 2 free slots and no hold", c)
	}
}

func TestHubWorkerStartsALeaseWithoutClaimingAndAcksIt(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))

	w.tick()

	assertNoLocalTrackerWrites(t, w, counting)
	if titles := w.paneTitles(worldSlavesTab); !strings.Contains(titles, "tevel-h1") || strings.Contains(titles, "tevel-local") {
		t.Fatalf("worker panes = %q, want the leased bead's pane only", titles)
	}
	claimed := findEvent(w.journal("tevel-h1"), events.RunClaimed)
	if claimed == nil {
		t.Fatal("no run.claimed journalled for the lease")
	}
	if claimed.Data[events.RunClaimedLeaseIDKey] != "lease-1" || fencingOf(claimed.Data[events.RunClaimedFencingTokenKey]) != 3 {
		t.Errorf("run.claimed data = %v, want lease_id lease-1 and fencing_token 3", claimed.Data)
	}
	got := acks(hw.TakeOutbox())
	if len(got) != 1 || !got[0].GetAccepted() || got[0].GetRunId() != "tevel-h1" || got[0].GetFencingToken() != 3 {
		t.Fatalf("acks = %v, want one accepted ack for run tevel-h1", got)
	}
	c := hw.Capacity()
	if c.GetFreeSlots() != 1 || len(c.GetActiveLeases()) != 1 || c.GetActiveLeases()[0].GetLeaseId() != "lease-1" {
		t.Errorf("capacity = %v, want 1 free slot and lease-1 active", c)
	}
	if ids := hw.RenewIDs(); len(ids) != 1 || ids[0] != "lease-1" {
		t.Errorf("renew ids = %v, want [lease-1]", ids)
	}
}

func TestHubWorkerRefusesALeaseItsLocalGuardrailsRefuse(t *testing.T) {
	cases := []struct {
		name   string
		opts   []worldOption
		probe  func() *pressure.Snapshot
		labels []string
		want   string
	}{
		{
			name:   "never_unattended label",
			opts:   []worldOption{worldConfig(func(c *config.Config) { c.Guardrails.NeverUnattended = []string{"security"} })},
			labels: []string{"security"},
			want:   "may not run unattended",
		},
		{
			name: "require_worktree without worktrees",
			opts: []worldOption{worldConfig(func(c *config.Config) {
				c.Worktree.Enabled = false
				c.Guardrails.RequireWorktree = true
			})},
			want: "require_worktree",
		},
		{
			name:  "memory hold",
			opts:  []worldOption{admissionThresholds(1024, 0)},
			probe: func() *pressure.Snapshot { return admissionSnapshot(512) },
			want:  "memory",
		},
		{
			name: "no free pane",
			opts: []worldOption{worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 0 })},
			want: workableNoFreePanes,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, hw, counting := newWorkerWorld(t, tc.opts...)
			if tc.probe != nil {
				w.S.MemoryProbe = tc.probe
			}
			hw.Lease(lease("lease-1", "tevel-h1", tc.labels...))

			w.tick()

			got := acks(hw.TakeOutbox())
			if len(got) != 1 || got[0].GetAccepted() || !strings.Contains(strings.ToLower(got[0].GetReason()), tc.want) {
				t.Fatalf("acks = %v, want one refusal mentioning %q", got, tc.want)
			}
			assertNoLocalTrackerWrites(t, w, counting)
			if titles := w.paneTitles(worldSlavesTab); titles != "" {
				t.Errorf("worker panes = %q, want none", titles)
			}
			if _, err := w.Store.LoadRun("tevel-h1"); err == nil {
				if run := w.run("tevel-h1"); run.Active() {
					t.Errorf("a refused lease left an active run: %+v", run)
				}
			}
			if c := hw.Capacity(); len(c.GetActiveLeases()) != 0 {
				t.Errorf("capacity holds %v, want no lease", c.GetActiveLeases())
			}
		})
	}
}

func TestHubWorkerAbortEndsThePaneWithoutTouchingTheTracker(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()
	hw.TakeOutbox()

	hw.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "lease expired"})
	// The fenced bead's tracker writes are dropped from the abort on, even
	// before the tick ends the pane.
	if err := w.S.Beads.Release("tevel-h1", "late"); err != nil {
		t.Fatalf("release of a fenced bead: %v", err)
	}
	report := w.tick()

	assertNoLocalTrackerWrites(t, w, counting)
	if titles := w.paneTitles(worldSlavesTab); strings.Contains(titles, "tevel-h1") {
		t.Errorf("worker panes = %q, want the aborted pane gone", titles)
	}
	if run := w.run("tevel-h1"); run.Active() {
		t.Errorf("aborted run still active: lifecycle %s", run.Lifecycle)
	}
	if !hasAction(report, LeaseAbortedKind) {
		t.Errorf("report actions = %v, want a %s action", report.Actions, LeaseAbortedKind)
	}
	if out := hw.TakeOutbox(); len(out) != 0 {
		t.Errorf("outbox = %v, want nothing sent for an aborted lease", out)
	}
	if c := hw.Capacity(); len(c.GetActiveLeases()) != 0 {
		t.Errorf("capacity still holds %v", c.GetActiveLeases())
	}
}

func TestHubWorkerReportsLeaseOutcomesInsteadOfWritingTheTracker(t *testing.T) {
	t.Run("a released lease is reported failed", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		if err := w.S.Beads.Release("tevel-h1", "worker died"); err != nil {
			t.Fatal(err)
		}

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetOutcome() != LeaseOutcomeFailed || got[0].GetLeaseId() != "lease-1" {
			t.Fatalf("reports = %v, want lease-1 failed", got)
		}
		assertNoLocalTrackerWrites(t, w, counting)
	})
	t.Run("a manually released and archived run is reported failed, not completed", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		// Simulate an out-of-process `lotan release --run tevel-h1` that
		// closes the pane, journals run.released, and archives the run
		// without calling the loop's hubBeads decorator.
		if pane := w.run("tevel-h1").PaneID; pane != nil && *pane != "" {
			if err := w.Zellij.ClosePane(*pane, ""); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := w.Store.Record("tevel-h1", events.RunReleased, map[string]any{"reason": "released by hand"}, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
		if _, err := w.S.archiveRun("tevel-h1", &TickReport{}, nil); err != nil {
			t.Fatal(err)
		}
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetOutcome() != LeaseOutcomeFailed || got[0].GetLeaseId() != "lease-1" {
			t.Fatalf("reports = %v, want lease-1 failed (never completed)", got)
		}
		assertNoLocalTrackerWrites(t, w, counting)
	})
	t.Run("a finished run is reported completed", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		w.Beads.WorkerCloses("tevel-h1")
		w.tick()
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetOutcome() != LeaseOutcomeCompleted || got[0].GetBranch() == "" {
			t.Fatalf("reports = %v, want lease-1 completed with its branch", got)
		}
		if counting.ready != 0 || len(w.Beads.ClaimCalls) != 0 {
			t.Errorf("local selection after completion: Ready %d, Claim %v", counting.ready, w.Beads.ClaimCalls)
		}
	})
}

func TestHubWorkerRestoresLeasesAfterARestart(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()

	// A fresh process: a new seam over the same journals.
	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	w.tick()

	if ids := restarted.RenewIDs(); len(ids) != 1 || ids[0] != "lease-1" {
		t.Fatalf("renew ids after restart = %v, want [lease-1]", ids)
	}
	if c := restarted.Capacity(); len(c.GetActiveLeases()) != 1 || c.GetActiveLeases()[0].GetFencingToken() != 3 {
		t.Errorf("capacity after restart = %v, want lease-1 at fencing 3", c)
	}
}

func TestHubWorkerReAcksARestoredLease(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()
	// The process dies before the hub client sends the accepted ack.

	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	w.tick()

	got := acks(restarted.TakeOutbox())
	if len(got) != 1 || !got[0].GetAccepted() || got[0].GetLeaseId() != "lease-1" ||
		got[0].GetFencingToken() != 3 || got[0].GetRunId() != "tevel-h1" {
		t.Fatalf("acks after restart = %v, want lease-1 accepted again at fencing 3", got)
	}
}

func TestHubWorkerResendsAnUnsentReportAfterARestart(t *testing.T) {
	// parkedBeforeRestart leases tevel-h1, parks it through the decorator
	// and ends its run, all while the hub is unreachable (nothing is taken
	// from the outbox, or only what sent says).
	parkedBeforeRestart := func(t *testing.T, sent bool) (*world, *HubWorker) {
		t.Helper()
		w, hw, counting := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		if err := w.S.Beads.Block("tevel-h1", "needs a human"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Store.Record("tevel-h1", events.RunReleased, map[string]any{"reason": "parked"}, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
		if sent {
			for _, m := range hw.TakeOutbox() {
				hw.Sent(m)
			}
		}
		assertNoLocalTrackerWrites(t, w, counting)

		restarted := NewHubWorker()
		w.S.UseHubWorker(restarted)
		w.tick()
		return w, restarted
	}

	t.Run("an unsent parked report is sent after the restart", func(t *testing.T) {
		_, restarted := parkedBeforeRestart(t, false)

		out := restarted.TakeOutbox()
		got := reports(out)
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeParked ||
			got[0].GetFencingToken() != 3 || got[0].GetReason() != "needs a human" {
			t.Fatalf("reports after restart = %v, want lease-1 parked at fencing 3", got)
		}
		if a := acks(out); len(a) != 0 {
			t.Errorf("acks after restart = %v, want none for an ended lease", a)
		}
		if ids := restarted.RenewIDs(); len(ids) != 0 {
			t.Errorf("renew ids after restart = %v, want none for an ended lease", ids)
		}
	})
	t.Run("a sent report is not sent again", func(t *testing.T) {
		_, restarted := parkedBeforeRestart(t, true)

		if got := reports(restarted.TakeOutbox()); len(got) != 0 {
			t.Fatalf("reports after restart = %v, want none: the report was sent", got)
		}
	})
}

// TestHubWorkerHandsALeasedRunItsVaultTokenFileOnly: the leased pane's wrapper
// is told the path of a 0600 token file plus the Vault address and namespace,
// the token itself is on no argv and in no state file, and the file goes away
// with the lease. A lease without a token adds none of it.
func TestHubWorkerHandsALeasedRunItsVaultTokenFileOnly(t *testing.T) {
	const secret = "hvs.CAESIJ-leased-secret"
	w, hw, _ := newWorkerWorld(t)
	leased := lease("lease-1", "tevel-h1")
	leased.VaultToken = &hubpb.LeaseVaultToken{
		Token: secret, Address: "https://vault.example:8200", Namespace: "team", ExpiresAt: "2026-12-01T13:00:00Z",
	}
	hw.Lease(leased)
	hw.Lease(lease("lease-2", "tevel-h2"))

	w.tick()

	argv := func(bead string) []string {
		t.Helper()
		for _, spawn := range w.Zellij.Spawns {
			if slices.Contains(spawn.Argv, bead) {
				return spawn.Argv
			}
		}
		t.Fatalf("no pane for %s", bead)
		return nil
	}
	got := argv("tevel-h1")
	// Each lease's token is its own unique file in the run's directory.
	tokenPath := flagValue(got, worker.FlagVaultTokenFile)
	if filepath.Dir(tokenPath) != w.S.Config.RunDir("tevel-h1") || !strings.HasPrefix(filepath.Base(tokenPath), vaultTokenPrefix) ||
		flagValue(got, worker.FlagVaultAddr) != "https://vault.example:8200" ||
		flagValue(got, worker.FlagVaultNamespace) != "team" {
		t.Errorf("leased argv = %q, want a token file under the run dir, address and namespace", got)
	}
	if plain := argv("tevel-h2"); slices.ContainsFunc(plain, func(a string) bool { return strings.Contains(a, "vault") }) {
		t.Errorf("a lease without a token got vault flags: %q", plain)
	}
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, want 0600", info.Mode().Perm())
	}
	if b, _ := os.ReadFile(tokenPath); string(b) != secret {
		t.Errorf("token file holds %q, want the lease's token", b)
	}

	// The token is in the token file and nowhere else: no argv, no journal,
	// no report or other state file.
	for _, spawn := range w.Zellij.Spawns {
		if strings.Contains(strings.Join(spawn.Argv, "\x00"), secret) {
			t.Errorf("argv carries the token: %q", spawn.Argv)
		}
	}
	err = filepath.WalkDir(w.S.Config.StateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == tokenPath {
			return err
		}
		if b, rerr := os.ReadFile(path); rerr == nil && strings.Contains(string(b), secret) {
			t.Errorf("%s contains the token", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	hw.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "lease expired"})
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Errorf("token file survives the aborted lease: %v", err)
	}
	w.tick()
}

// TestArchivingALeasedRunLeavesNoVaultTokenInTheArchive: a token file the
// lease's own cleanup missed is swept before the run directory moves.
func TestArchivingALeasedRunLeavesNoVaultTokenInTheArchive(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	leased := lease("lease-1", "tevel-h1")
	leased.VaultToken = &hubpb.LeaseVaultToken{Token: "hvs.stranded", Address: "https://vault.example:8200"}
	hw.Lease(leased)
	w.tick()

	path, err := w.S.archiveRun("tevel-h1", &TickReport{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), vaultTokenPrefix) {
			t.Errorf("archive holds %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestHubWorkerRefusesExcessLeasesBeforeStartingAny: with max_spawns_per_tick
// 1, the second lease's refusal is queued before the first lease's (slow)
// start answers it accepted, so the hub re-dispatches it at once rather than
// after its ack timeout.
func TestHubWorkerRefusesExcessLeasesBeforeStartingAny(t *testing.T) {
	w, hw, _ := newWorkerWorld(t, worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
	hw.Lease(lease("lease-1", "tevel-h1"))
	hw.Lease(lease("lease-2", "tevel-h2"))

	w.tick()

	got := acks(hw.TakeOutbox())
	if len(got) != 2 || got[0].GetLeaseId() != "lease-2" || got[0].GetAccepted() ||
		!strings.Contains(got[0].GetReason(), "max_spawns_per_tick") ||
		got[1].GetLeaseId() != "lease-1" || !got[1].GetAccepted() {
		t.Fatalf("acks = %v, want lease-2 refused before lease-1 is accepted", got)
	}
}

// TestHubWorkerAdvertisesOnlyTheLeasesItsNextTickAdmits: the free slots the
// worker advertises are what its next tick would start (free panes capped by
// max_spawns_per_tick) less the leases already waiting or being started, so
// the hub is never told of a slot whose lease the worker would refuse.
func TestHubWorkerAdvertisesOnlyTheLeasesItsNextTickAdmits(t *testing.T) {
	w, hw, _ := newWorkerWorld(t, worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = 4
		c.Guardrails.MaxSpawnsPerTick = 1
	}))
	w.tick()
	if got := hw.Capacity().GetFreeSlots(); got != 1 {
		t.Fatalf("advertised free slots = %d, want 1 (4 free panes, one spawn per tick)", got)
	}

	hw.Lease(lease("lease-1", "tevel-h1"))
	if got := hw.Capacity().GetFreeSlots(); got != 0 {
		t.Fatalf("advertised free slots with a lease waiting = %d, want 0", got)
	}
	if got := hw.TakeOutbox(); len(got) != 0 {
		t.Fatalf("outbox on receipt = %v, want nothing before the tick", got)
	}

	// While the tick starts the lease, the worker still advertises no slot.
	midTick := int32(-1)
	w.S.Runner = &abortingRunner{abort: func() { midTick = hw.Capacity().GetFreeSlots() }}
	w.tick()
	if midTick != 0 {
		t.Errorf("advertised free slots mid-start = %d, want 0", midTick)
	}
	if got := acks(hw.TakeOutbox()); len(got) != 1 || !got[0].GetAccepted() {
		t.Fatalf("acks = %v, want lease-1 accepted", got)
	}
	if got := hw.Capacity().GetFreeSlots(); got != 1 {
		t.Errorf("advertised free slots after the tick = %d, want 1 (3 free panes, one spawn per tick)", got)
	}
}

// abortingRunner is a git runner that runs abort once, when the lease's
// worktree is being created: the hub aborting a lease mid-start.
type abortingRunner struct {
	process.RecordingRunner
	abort func()
}

func (r *abortingRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if r.abort != nil && slices.Contains(argv, "worktree") && slices.Contains(argv, "add") {
		r.abort()
		r.abort = nil
	}
	return r.RecordingRunner.Run(argv, opts)
}

// TestHubWorkerSpawnsNoPaneForALeaseAbortedDuringItsStart: an AbortLease
// (the hub's ack timeout) that arrives while the lease's worktree is created
// leaves it with no pane, no ack and no tracker write; the worktree that
// start created is removed and the run archived, so nothing pins its path.
func TestHubWorkerSpawnsNoPaneForALeaseAbortedDuringItsStart(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	runner := &abortingRunner{abort: func() {
		hw.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "ack timeout"})
	}}
	w.S.Runner = runner
	hw.Lease(lease("lease-1", "tevel-h1"))

	report := w.tick()

	if titles := w.paneTitles(worldSlavesTab); strings.Contains(titles, "tevel-h1") {
		t.Fatalf("worker panes = %q, want none for the aborted lease", titles)
	}
	has := func(kind string) bool {
		return slices.ContainsFunc(report.Actions, func(a Action) bool { return a.Kind == kind && a.RunID == "tevel-h1" })
	}
	if !has(LeaseAbortedKind) || !has("archived") {
		t.Errorf("actions = %v, want tevel-h1 lease-aborted and archived", report.Actions)
	}
	if got := acks(hw.TakeOutbox()); len(got) != 0 {
		t.Errorf("acks = %v, want none for an aborted lease", got)
	}
	removed := slices.ContainsFunc(runner.Calls, func(argv []string) bool {
		return slices.Contains(argv, "worktree") && slices.Contains(argv, "remove")
	})
	if !removed || !has(worktreeRemovedKind) {
		t.Errorf("git calls = %v, want the aborted lease's new worktree removed", runner.Calls)
	}
	if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); !os.IsNotExist(err) {
		t.Errorf("run directory still in runs/ (%v), want it archived", err)
	}
	assertNoLocalTrackerWrites(t, w, counting)
	w.tick()
}

// failingWorktreeRunner fails every `git worktree add` with a plain error,
// which fails the tick after the lease was taken.
type failingWorktreeRunner struct{ process.RecordingRunner }

func (r *failingWorktreeRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if slices.Contains(argv, "worktree") && slices.Contains(argv, "add") {
		return process.CommandResult{}, errors.New("disk on fire")
	}
	return r.RecordingRunner.Run(argv, opts)
}

// advertised is the capacity the hub client would send now: the worker's
// capacity when Changed fired since the last call, else nil (nothing sent).
func advertised(hw *HubWorker) *hubpb.WorkerCapacity {
	select {
	case <-hw.Changed():
		return hw.Capacity()
	default:
		return nil
	}
}

// TestHubWorkerReadvertisesItsSlotsAfterATickFailedMidStart: a tick that
// fails after taking a lease advertises no slot for it while it is in flight;
// the next healthy tick advertises the slots again even though it measured
// what the last good tick published, so the hub is not left at zero.
func TestHubWorkerReadvertisesItsSlotsAfterATickFailedMidStart(t *testing.T) {
	w, hw, _ := newWorkerWorld(t, worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
	w.tick()
	if c := advertised(hw); c.GetFreeSlots() != 1 {
		t.Fatalf("advertised after the first tick = %v, want 1 free slot", c)
	}

	w.S.Runner = &failingWorktreeRunner{}
	hw.Lease(lease("lease-1", "tevel-h1"))
	if _, err := w.tickErr(nil, nil); err == nil {
		t.Fatal("the tick with a failing worktree did not fail")
	}
	if c := advertised(hw); c == nil || c.GetFreeSlots() != 0 {
		t.Fatalf("advertised after the failed tick = %v, want 0 free slots", c)
	}
	_ = hw.TakeOutbox()

	w.S.Runner = &process.RecordingRunner{}
	w.tick()
	if c := advertised(hw); c == nil || c.GetFreeSlots() != 1 {
		t.Fatalf("advertised after the healthy tick = %v, want 1 free slot again", c)
	}
}

// TestHubWorkerReadvertisesAPendingLeaseTheHubAborted: a lease the hub aborts
// before the tick takes it stops counting against the advertised slots at
// once.
func TestHubWorkerReadvertisesAPendingLeaseTheHubAborted(t *testing.T) {
	w, hw, _ := newWorkerWorld(t, worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
	w.tick()
	_ = advertised(hw)
	hw.Lease(lease("lease-1", "tevel-h1"))

	hw.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "ack timeout"})

	if c := advertised(hw); c == nil || c.GetFreeSlots() != 1 {
		t.Fatalf("advertised after the abort = %v, want 1 free slot", c)
	}
}

// TestHubWorkerParksALeasedRunAndReportsParked: parking a hub-leased run
// (via lotan blocked, bd status=blocked, or run.exhausted) queues one
// LeaseReport{outcome: "parked"}, drops the lease from RenewIDs() and
// Capacity(), removes its Vault token file, frees the worker slot, keeps
// ParkLabel on the bead, and archives the run so a later hub re-dispatch
// starts afresh without unauthorized revive or manual lease abort.
func TestHubWorkerParksALeasedRunAndReportsParked(t *testing.T) {
	t.Run("lotan blocked reports parked, revokes vault file, frees slot and keeps needs-human", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		leased := lease("lease-1", "tevel-h1")
		leased.VaultToken = &hubpb.LeaseVaultToken{Token: "hvs.parked-secret", Address: "https://vault.example:8200"}
		hw.Lease(leased)
		w.tick()
		hw.TakeOutbox()

		tokenPath := ""
		for _, spawn := range w.Zellij.Spawns {
			if slices.Contains(spawn.Argv, "tevel-h1") {
				tokenPath = flagValue(spawn.Argv, worker.FlagVaultTokenFile)
			}
		}
		if tokenPath == "" {
			t.Fatal("expected vault token file on leased pane argv")
		}

		if _, err := w.Store.Record("tevel-h1", events.RunBlocked, map[string]any{"reason": "waiting on schema"}, events.ActorWorker); err != nil {
			t.Fatal(err)
		}
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetFencingToken() != 3 ||
			got[0].GetOutcome() != LeaseOutcomeParked || !strings.Contains(got[0].GetReason(), "waiting on schema") {
			t.Fatalf("reports = %v, want one parked report for lease-1", got)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("renew ids = %v, want none", ids)
		}
		if c := hw.Capacity(); c.GetFreeSlots() != 2 || len(c.GetActiveLeases()) != 0 {
			t.Errorf("capacity = %v, want 2 free slots and no active leases", c)
		}
		if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
			t.Errorf("vault token file survives park: %v", err)
		}
		if titles := w.paneTitles(worldSlavesTab); strings.Contains(titles, "tevel-h1") {
			t.Errorf("worker panes = %q, want parked pane culled", titles)
		}
		if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); !os.IsNotExist(err) {
			t.Errorf("run directory still in runs/ (%v), want it archived", err)
		}
		if !slices.Contains(w.Beads.LabelsAdded["tevel-h1"], ParkLabel) || slices.Contains(w.Beads.LabelsRemoved["tevel-h1"], ParkLabel) {
			t.Errorf("labels added=%v removed=%v, want %q added and kept for human follow-up",
				w.Beads.LabelsAdded["tevel-h1"], w.Beads.LabelsRemoved["tevel-h1"], ParkLabel)
		}
		assertNoLocalTrackerWrites(t, w, counting)

		// A follow-up tick sends no duplicate report.
		w.tick()
		if dup := reports(hw.TakeOutbox()); len(dup) != 0 {
			t.Errorf("follow-up tick reports = %v, want none", dup)
		}
	})

	t.Run("bd status=blocked reports parked and clean re-dispatch succeeds after unblock", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		w.S.ReviveEnabled = true
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		w.Beads.Statuses["tevel-h1"] = beads.StatusBlocked
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" ||
			got[0].GetOutcome() != LeaseOutcomeParked || !strings.Contains(got[0].GetReason(), bdStatusBlockedReason) {
			t.Fatalf("reports = %v, want one parked report for bd status=blocked", got)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("renew ids = %v, want none", ids)
		}
		if c := hw.Capacity(); c.GetFreeSlots() != 2 || len(c.GetActiveLeases()) != 0 {
			t.Errorf("capacity = %v, want 2 free slots and no active leases", c)
		}
		assertNoLocalTrackerWrites(t, w, counting)

		// Human clears the block and label in Dolt: worker must not revive
		// without a new hub lease.
		w.Beads.Statuses["tevel-h1"] = beads.StatusOpen
		if err := w.Beads.RemoveLabel("tevel-h1", ParkLabel); err != nil {
			t.Fatal(err)
		}
		w.tick()
		if titles := w.paneTitles(worldSlavesTab); strings.Contains(titles, "tevel-h1") {
			t.Fatalf("worker panes = %q, want no unleased revive after unblock", titles)
		}

		// Hub re-dispatches tevel-h1 on a fresh lease to the same worker.
		redispatch := lease("lease-2", "tevel-h1")
		redispatch.FencingToken = 4
		hw.Lease(redispatch)
		w.tick()

		gotAcks := acks(hw.TakeOutbox())
		if len(gotAcks) != 1 || !gotAcks[0].GetAccepted() || gotAcks[0].GetLeaseId() != "lease-2" || gotAcks[0].GetFencingToken() != 4 {
			t.Fatalf("re-dispatch acks = %v, want lease-2 accepted at fencing 4", gotAcks)
		}
		if ids := hw.RenewIDs(); len(ids) != 1 || ids[0] != "lease-2" {
			t.Errorf("renew ids after re-dispatch = %v, want [lease-2]", ids)
		}
		if titles := w.paneTitles(worldSlavesTab); !strings.Contains(titles, "tevel-h1") {
			t.Errorf("worker panes = %q, want re-dispatched pane running", titles)
		}
		// Next tick keeps lease-2 running (no stale blocked state re-parking it).
		w.tick()
		if dup := reports(hw.TakeOutbox()); len(dup) != 0 {
			t.Errorf("reports after re-dispatch tick = %v, want none", dup)
		}
		if ids := hw.RenewIDs(); len(ids) != 1 || ids[0] != "lease-2" {
			t.Errorf("renew ids on next tick = %v, want [lease-2]", ids)
		}
	})

	t.Run("exhausted run reports parked and leaves RenewIDs", func(t *testing.T) {
		w, hw, _ := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		if _, err := w.Store.Record("tevel-h1", events.RunExhausted, map[string]any{"reason": "spawn-budget"}, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeParked ||
			!strings.Contains(got[0].GetReason(), "spawn-budget") {
			t.Fatalf("reports = %v, want one parked report mentioning spawn-budget", got)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("renew ids = %v, want none", ids)
		}
	})

	t.Run("off-workflow Build run reports parked, drops lease, and archives", func(t *testing.T) {
		w, hw, counting := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		owShowPR(t, w, "tevel-h1", 91, model.PrOpen)
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeParked ||
			!strings.Contains(got[0].GetReason(), "off-workflow") {
			t.Fatalf("reports = %v, want one parked report for off-workflow park", got)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("renew ids = %v, want none", ids)
		}
		if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); !os.IsNotExist(err) {
			t.Errorf("run directory still in runs/ (%v), want it archived", err)
		}
		if !slices.Contains(w.Beads.LabelsAdded["tevel-h1"], ParkLabel) || slices.Contains(w.Beads.LabelsRemoved["tevel-h1"], ParkLabel) {
			t.Errorf("labels added=%v removed=%v, want %q added and kept",
				w.Beads.LabelsAdded["tevel-h1"], w.Beads.LabelsRemoved["tevel-h1"], ParkLabel)
		}
		assertNoLocalTrackerWrites(t, w, counting)
	})

	t.Run("transient park-flag and label failures keep run active until bd recovers", func(t *testing.T) {
		w, hw, _ := newWorkerWorld(t)
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()
		hw.TakeOutbox()

		if _, err := w.Store.Record("tevel-h1", events.RunBlocked, map[string]any{"reason": "needs schema"}, events.ActorWorker); err != nil {
			t.Fatal(err)
		}

		// Tick 1: Comment fails (flagParked deferred, !ParkFlagged).
		// Lease still ends immediately, but run stays active for retry.
		w.Beads.CommentError = errors.New("bd comment failed")
		w.tick()

		got := reports(hw.TakeOutbox())
		if len(got) != 1 || got[0].GetLeaseId() != "lease-1" || got[0].GetOutcome() != LeaseOutcomeParked {
			t.Fatalf("tick 1 reports = %v, want one parked report", got)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("tick 1 renew ids = %v, want none", ids)
		}
		if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); err != nil {
			t.Fatalf("tick 1 run dir stat = %v, want active (unarchived) run after comment failure", err)
		}

		// Tick 2: Comment succeeds, AddLabel fails (ParkFlagged && ParkLabelPending).
		// Still not archived; no duplicate report.
		w.Beads.CommentError = nil
		w.Beads.LabelError = errors.New("bd label add failed")
		w.tick()

		if dup := reports(hw.TakeOutbox()); len(dup) != 0 {
			t.Errorf("tick 2 reports = %v, want none (lease already ended)", dup)
		}
		if ids := hw.RenewIDs(); len(ids) != 0 {
			t.Errorf("tick 2 renew ids = %v, want none", ids)
		}
		if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); err != nil {
			t.Fatalf("tick 2 run dir stat = %v, want active (unarchived) run while ParkLabelPending", err)
		}
		if slices.Contains(w.Beads.LabelsAdded["tevel-h1"], ParkLabel) {
			t.Errorf("tick 2 labels added = %v, want %q not yet applied", w.Beads.LabelsAdded["tevel-h1"], ParkLabel)
		}

		// Tick 3: bd healthy -> applies ParkLabel and archives without stripping it.
		w.Beads.LabelError = nil
		w.tick()

		if dup := reports(hw.TakeOutbox()); len(dup) != 0 {
			t.Errorf("tick 3 reports = %v, want none", dup)
		}
		if !slices.Contains(w.Beads.LabelsAdded["tevel-h1"], ParkLabel) || slices.Contains(w.Beads.LabelsRemoved["tevel-h1"], ParkLabel) {
			t.Errorf("tick 3 labels added=%v removed=%v, want %q applied and kept",
				w.Beads.LabelsAdded["tevel-h1"], w.Beads.LabelsRemoved["tevel-h1"], ParkLabel)
		}
		if _, err := os.Stat(w.S.Config.RunDir("tevel-h1")); !os.IsNotExist(err) {
			t.Errorf("tick 3 run directory still in runs/ (%v), want it archived once fully flagged", err)
		}
	})
}

func TestHubWorkerHeldLeaseDirsTracksStartedRestoredAndEndedLeases(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()

	wantDir := worker.HeldLeaseDir{
		LeaseID:      "lease-1",
		FencingToken: 3,
		RunID:        "tevel-h1",
		RunDir:       w.S.Config.RunDir("tevel-h1"),
	}
	if got := hw.HeldLeaseDirs(); !slices.Equal(got, []worker.HeldLeaseDir{wantDir}) {
		t.Fatalf("HeldLeaseDirs after start = %+v, want [%+v]", got, wantDir)
	}

	// A restarted HubWorker restores the lease's run directory from active runs.
	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	w.tick()
	if got := restarted.HeldLeaseDirs(); !slices.Equal(got, []worker.HeldLeaseDir{wantDir}) {
		t.Fatalf("HeldLeaseDirs after restart = %+v, want [%+v]", got, wantDir)
	}

	// Aborting the lease removes it from HeldLeaseDirs immediately.
	restarted.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "expired"})
	if got := restarted.HeldLeaseDirs(); len(got) != 0 {
		t.Fatalf("HeldLeaseDirs after abort = %+v, want empty", got)
	}
}

func TestRemoveRunVaultFilesRemovesVaultProbeIPCFiles(t *testing.T) {
	runDir := t.TempDir()
	for _, name := range []string{
		vaultTokenPrefix + "abc",
		"vault-probe-req-0123456789abcdef.json",
		"vault-probe-req-0123456789abcdef.json.inflight",
		"vault-probe-resp-0123456789abcdef.json",
		".vault-probe-req-0123456789abcdef.tmp",
		".vault-probe-resp-0123456789abcdef.tmp",
		"journal.jsonl",
	} {
		if err := os.WriteFile(filepath.Join(runDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	RemoveRunVaultFiles(runDir)
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{"journal.jsonl"}) {
		t.Fatalf("files left after RemoveRunVaultFiles = %v, want [journal.jsonl]", left)
	}
}

// Regression test for lotan-q81xw.6: the usage throttle cap and its admission
// hold reason must reach lotan-server through WorkerCapacity.FreeSlots and
// HoldReason, and leases arriving while held must be refused with that hold.
func TestHubWorkerAdvertisesThrottleCapAndHoldReason(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	w.S.Config.Zellij.MaxPanes = 8
	w.S.Config.Guardrails.MaxSpawnsPerTick = 8

	// Under cap 2 with 0 active panes, only 2 free slots reach the hub (not 8).
	capTwo := 2
	w.tickAs(throttleCtx(ThrottleOrders{Level: "80%"}), &capTwo)
	if c := hw.Capacity(); c.GetFreeSlots() != 2 || c.GetHoldReason() != "" {
		t.Fatalf("capacity under cap 2 = free=%d hold=%q, want free=2 hold=\"\"", c.GetFreeSlots(), c.GetHoldReason())
	}

	// When the throttle cap holds admission (budget 0, AdmissionHold set),
	// FreeSlots is 0, HoldReason names the throttle hold, and a pending lease
	// is refused with that reason.
	const hold = "throttle cap 2 of 8: anthropic 80%"
	zero := 0
	hw.Lease(lease("lease-over-cap", "tevel-h1"))
	w.tickAs(throttleCtx(ThrottleOrders{Level: "80%", AdmissionHold: hold}), &zero)
	if c := hw.Capacity(); c.GetFreeSlots() != 0 || c.GetHoldReason() != hold {
		t.Fatalf("capacity under throttle hold = free=%d hold=%q, want free=0 hold=%q", c.GetFreeSlots(), c.GetHoldReason(), hold)
	}
	gotAcks := acks(hw.TakeOutbox())
	if len(gotAcks) != 1 || gotAcks[0].GetAccepted() || gotAcks[0].GetReason() != hold {
		t.Fatalf("refusal acks = %v, want one refusal with reason %q", gotAcks, hold)
	}
}

func assertNoVaultRefreshTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), vaultTokenRefreshPrefix) {
			t.Errorf("leftover refresh temp file in %s: %s", dir, e.Name())
		}
	}
}

func assertNoTokenBytesInState(t *testing.T, stateDir, allowedTokenPath string, tokens ...string) {
	t.Helper()
	err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == allowedTokenPath {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, tok := range tokens {
			if tok != "" && strings.Contains(string(b), tok) {
				t.Errorf("%s contains raw Vault token", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHubWorkerRenewedRefreshesVaultTokenAtomicallyAndUpdatesExpiry(t *testing.T) {
	const (
		tok1 = "hvs.CAESIJ-initial-secret"
		tok2 = "hvs.CAESIJ-refreshed-secret"
		exp1 = "2026-12-01T13:00:00Z"
		exp2 = "2026-12-01T14:00:00Z"
	)
	w, hw, _ := newWorkerWorld(t)
	leased := lease("lease-1", "tevel-h1")
	leased.VaultToken = &hubpb.LeaseVaultToken{
		Token: tok1, Address: "https://vault.example:8200", Namespace: "team", ExpiresAt: exp1,
	}
	hw.Lease(leased)
	w.tick()

	var tokenPath string
	for _, spawn := range w.Zellij.Spawns {
		if slices.Contains(spawn.Argv, "tevel-h1") {
			tokenPath = flagValue(spawn.Argv, worker.FlagVaultTokenFile)
		}
	}
	if tokenPath == "" {
		t.Fatal("expected vault token file on leased pane argv")
	}

	if got := hw.VaultTokenExpiries(); len(got) != 1 || got["lease-1"] != exp1 {
		t.Fatalf("VaultTokenExpiries before refresh = %v, want lease-1=%s", got, exp1)
	}

	hw.Renewed(&hubpb.LeaseRenewed{
		LeaseId:      "lease-1",
		FencingToken: 3,
		Valid:        true,
		VaultToken: &hubpb.LeaseVaultToken{
			Token:     tok2,
			Address:   "https://vault.example:8200",
			ExpiresAt: exp2,
		},
	})

	info, err := os.Lstat(tokenPath)
	if err != nil {
		t.Fatalf("stat refreshed token file: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("refreshed token file mode = %v, want regular 0600", info.Mode())
	}
	if b, err := os.ReadFile(tokenPath); err != nil || string(b) != tok2 {
		t.Fatalf("refreshed token file = %q (%v), want %q", b, err, tok2)
	}
	if got := hw.VaultTokenExpiries(); len(got) != 1 || got["lease-1"] != exp2 {
		t.Fatalf("VaultTokenExpiries after refresh = %v, want lease-1=%s", got, exp2)
	}
	if errs := hw.takeErrors(); len(errs) != 0 {
		t.Errorf("unexpected hubWorker errors: %v", errs)
	}
	assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))
	assertNoTokenBytesInState(t, w.S.Config.StateDir, tokenPath, tok1, tok2)
}

func TestHubWorkerRenewedRefusesStaleFencingMissingTargetAndSymlink(t *testing.T) {
	const (
		tok1 = "hvs.CAESIJ-initial-secret"
		tok2 = "hvs.CAESIJ-refreshed-secret"
		exp1 = "2026-12-01T13:00:00Z"
		exp2 = "2026-12-01T14:00:00Z"
	)

	startVaultLease := func(t *testing.T) (*world, *HubWorker, string) {
		t.Helper()
		w, hw, _ := newWorkerWorld(t)
		leased := lease("lease-1", "tevel-h1")
		leased.VaultToken = &hubpb.LeaseVaultToken{
			Token: tok1, Address: "https://vault.example:8200", ExpiresAt: exp1,
		}
		hw.Lease(leased)
		w.tick()
		for _, spawn := range w.Zellij.Spawns {
			if slices.Contains(spawn.Argv, "tevel-h1") {
				return w, hw, flagValue(spawn.Argv, worker.FlagVaultTokenFile)
			}
		}
		t.Fatal("expected vault token file on leased pane argv")
		return nil, nil, ""
	}

	t.Run("stale fencing token is ignored", func(t *testing.T) {
		_, hw, tokenPath := startVaultLease(t)
		hw.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 2,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})
		if b, err := os.ReadFile(tokenPath); err != nil || string(b) != tok1 {
			t.Fatalf("token file = %q (%v), want unchanged %q", b, err, tok1)
		}
		if got := hw.VaultTokenExpiries(); got["lease-1"] != exp1 {
			t.Fatalf("VaultTokenExpiries = %v, want unchanged %s", got, exp1)
		}
		assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))
	})

	t.Run("missing target file while held is not resurrected and stops reporting expiry", func(t *testing.T) {
		_, hw, tokenPath := startVaultLease(t)
		// Simulate the wrapper exiting and deleting its vault-token-* file while
		// the lease is still held by the scheduler.
		if err := os.Remove(tokenPath); err != nil {
			t.Fatal(err)
		}

		hw.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 3,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})

		if _, err := os.Lstat(tokenPath); !os.IsNotExist(err) {
			t.Fatalf("missing token file was resurrected: stat err = %v", err)
		}
		if got := hw.VaultTokenExpiries(); len(got) != 0 {
			t.Fatalf("VaultTokenExpiries after ENOENT = %v, want empty to avoid re-mint storm", got)
		}
		errs := hw.takeErrors()
		if len(errs) != 1 {
			t.Fatalf("takeErrors = %v, want 1 sanitized error", errs)
		}
		if strings.Contains(errs[0], tok2) {
			t.Errorf("error string leaked token bytes: %q", errs[0])
		}
		assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))

		// Subsequent Renewed for the same lease is a clean no-op (vaultFile cleared).
		hw.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 3,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})
		if _, err := os.Lstat(tokenPath); !os.IsNotExist(err) {
			t.Fatalf("second Renewed resurrected token file: %v", err)
		}
		if errs := hw.takeErrors(); len(errs) != 0 {
			t.Errorf("second Renewed recorded unexpected errors: %v", errs)
		}
	})

	t.Run("symlink at target path is refused without overwriting target", func(t *testing.T) {
		_, hw, tokenPath := startVaultLease(t)
		decoy := filepath.Join(t.TempDir(), "decoy")
		if err := os.WriteFile(decoy, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(tokenPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(decoy, tokenPath); err != nil {
			t.Fatal(err)
		}

		hw.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 3,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})

		info, err := os.Lstat(tokenPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink to remain untouched, got mode=%v err=%v", info.Mode(), err)
		}
		if b, err := os.ReadFile(decoy); err != nil || string(b) != "keep-me" {
			t.Fatalf("symlink target was modified: %q (%v)", b, err)
		}
		if got := hw.VaultTokenExpiries(); got["lease-1"] != exp1 {
			t.Fatalf("VaultTokenExpiries = %v, want unchanged %s", got, exp1)
		}
		errs := hw.takeErrors()
		if len(errs) != 1 || strings.Contains(errs[0], tok2) {
			t.Fatalf("takeErrors = %v, want 1 sanitized error without token bytes", errs)
		}
		assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))
	})

	t.Run("concurrent Renewed and Abort never races, resurrects, or leaves temp files", func(t *testing.T) {
		_, hw, tokenPath := startVaultLease(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 20 {
				hw.Renewed(&hubpb.LeaseRenewed{
					LeaseId:      "lease-1",
					FencingToken: 3,
					Valid:        true,
					VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
				})
			}
		}()
		go func() {
			defer wg.Done()
			hw.Abort(&hubpb.AbortLease{LeaseId: "lease-1", FencingToken: 3, Reason: "aborted"})
		}()
		wg.Wait()

		if _, err := os.Lstat(tokenPath); !os.IsNotExist(err) {
			t.Fatalf("token file survived concurrent Abort: %v", err)
		}
		assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))
	})
}

func TestHubWorkerRestoreLeasesRecoversVaultTokenFileAcrossRestart(t *testing.T) {
	const (
		tok1 = "hvs.CAESIJ-before-restart"
		tok2 = "hvs.CAESIJ-after-restart"
		exp1 = "2026-12-01T13:00:00Z"
		exp2 = "2026-12-01T14:00:00Z"
	)

	t.Run("via run.claimed metadata", func(t *testing.T) {
		w, hw, _ := newWorkerWorld(t)
		leased := lease("lease-1", "tevel-h1")
		leased.VaultToken = &hubpb.LeaseVaultToken{
			Token: tok1, Address: "https://vault.example:8200", ExpiresAt: exp1,
		}
		hw.Lease(leased)
		w.tick()

		var tokenPath string
		for _, spawn := range w.Zellij.Spawns {
			if slices.Contains(spawn.Argv, "tevel-h1") {
				tokenPath = flagValue(spawn.Argv, worker.FlagVaultTokenFile)
			}
		}
		if tokenPath == "" {
			t.Fatal("expected vault token file on leased pane argv")
		}

		// Simulate scheduler restart with a fresh HubWorker over the same state.
		restarted := NewHubWorker()
		w.S.UseHubWorker(restarted)
		w.tick()

		if got := restarted.VaultTokenExpiries(); len(got) != 1 || got["lease-1"] != exp1 {
			t.Fatalf("VaultTokenExpiries after restart = %v, want lease-1=%s", got, exp1)
		}

		restarted.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 3,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})
		if b, err := os.ReadFile(tokenPath); err != nil || string(b) != tok2 {
			t.Fatalf("recovered token file after Renewed = %q (%v), want %q", b, err, tok2)
		}
		if got := restarted.VaultTokenExpiries(); len(got) != 1 || got["lease-1"] != exp2 {
			t.Fatalf("VaultTokenExpiries after post-restart refresh = %v, want lease-1=%s", got, exp2)
		}
		assertNoTokenBytesInState(t, w.S.Config.StateDir, tokenPath, tok1, tok2)
	})

	t.Run("pre-upgrade single-file fallback excludes refresh temp files", func(t *testing.T) {
		w, hw, _ := newWorkerWorld(t)
		// Start a lease without VaultToken so run.claimed has no vault_token_file key.
		hw.Lease(lease("lease-1", "tevel-h1"))
		w.tick()

		runDir := w.S.Config.RunDir("tevel-h1")
		legacyPath := filepath.Join(runDir, vaultTokenPrefix+"legacy123")
		if err := os.WriteFile(legacyPath, []byte(tok1), 0o600); err != nil {
			t.Fatal(err)
		}
		// A stray refresh temp file must be ignored by the single-file fallback.
		if err := os.WriteFile(filepath.Join(runDir, vaultTokenRefreshPrefix+"stray"), []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewHubWorker()
		w.S.UseHubWorker(restarted)
		w.tick()

		// Pre-upgrade fallback starts with empty vaultExpiresAt until refreshed.
		if got := restarted.VaultTokenExpiries(); len(got) != 0 {
			t.Fatalf("VaultTokenExpiries for pre-upgrade fallback = %v, want empty", got)
		}

		restarted.Renewed(&hubpb.LeaseRenewed{
			LeaseId:      "lease-1",
			FencingToken: 3,
			Valid:        true,
			VaultToken:   &hubpb.LeaseVaultToken{Token: tok2, ExpiresAt: exp2},
		})
		if b, err := os.ReadFile(legacyPath); err != nil || string(b) != tok2 {
			t.Fatalf("fallback token file after Renewed = %q (%v), want %q", b, err, tok2)
		}
		if got := restarted.VaultTokenExpiries(); len(got) != 1 || got["lease-1"] != exp2 {
			t.Fatalf("VaultTokenExpiries after fallback refresh = %v, want lease-1=%s", got, exp2)
		}
	})

	t.Run("rejects unsafe basenames, symlinks, and ambiguous fallback files", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), vaultTokenPrefix+"outside")
		if err := os.WriteFile(outside, []byte(tok1), 0o600); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(dir, vaultTokenPrefix+"sym")
		if err := os.Symlink(outside, sym); err != nil {
			t.Fatal(err)
		}

		for _, bad := range []string{
			"../" + vaultTokenPrefix + "outside",
			"sub/" + vaultTokenPrefix + "x",
			vaultTokenPrefix + "sym",
			vaultTokenRefreshPrefix + "tmp",
			"not-a-vault-token",
		} {
			if f, exp := restoreLeaseVaultFile(dir, bad, exp1); f != "" || exp != "" {
				t.Errorf("restoreLeaseVaultFile(%q) = (%q, %q), want empty", bad, f, exp)
			}
		}

		// Two regular vault-token-* files make pre-upgrade fallback ambiguous.
		if err := os.WriteFile(filepath.Join(dir, vaultTokenPrefix+"a"), []byte(tok1), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, vaultTokenPrefix+"b"), []byte(tok1), 0o600); err != nil {
			t.Fatal(err)
		}
		if f, exp := restoreLeaseVaultFile(dir, "", ""); f != "" || exp != "" {
			t.Errorf("ambiguous fallback = (%q, %q), want empty", f, exp)
		}
	})
}

func TestHubWorkerAcceptsDeployLeaseAndElevatesPlaceholderVaultToken(t *testing.T) {
	const (
		elevatedTok = "hvs.CAESIJ-elevated-deploy"
		elevatedExp = "2026-12-01T15:00:00Z"
		vaultAddr   = "https://vault.example:8200"
		vaultNS     = "deploy-ns"
	)

	w, hw, _ := newWorkerWorld(t)
	w.S.Lifecycle = lifecycleStub("merged-pr", nil)
	leased := lease("lease-deploy", "tevel-h1")
	leased.Workflow = events.WorkflowDeploy
	leased.VaultToken = &hubpb.LeaseVaultToken{
		Address:   vaultAddr,
		Namespace: vaultNS,
	}
	hw.Lease(leased)
	w.tick()

	gotAcks := acks(hw.TakeOutbox())
	if len(gotAcks) != 1 || !gotAcks[0].GetAccepted() || gotAcks[0].GetRunId() != "tevel-h1" {
		t.Fatalf("acks = %v, want accepted deploy lease ack", gotAcks)
	}

	claimed := findEvent(w.journal("tevel-h1"), events.RunClaimed)
	if claimed == nil {
		t.Fatal("no run.claimed journalled for deploy lease")
	}
	if claimed.Data[events.RunClaimedWorkflowKey] != events.WorkflowDeploy {
		t.Errorf("run.claimed workflow = %v, want %q", claimed.Data[events.RunClaimedWorkflowKey], events.WorkflowDeploy)
	}
	if gate, _ := claimed.Data[events.RunClaimedTerminalGateKey].(string); gate != "merged-pr" {
		t.Errorf("run.claimed %s = %q, want %q", events.RunClaimedTerminalGateKey, gate, "merged-pr")
	}

	var spawnArgv []string
	for _, spawn := range w.Zellij.Spawns {
		if slices.Contains(spawn.Argv, "tevel-h1") {
			spawnArgv = spawn.Argv
		}
	}
	tokenPath := flagValue(spawnArgv, worker.FlagVaultTokenFile)
	if tokenPath == "" ||
		flagValue(spawnArgv, worker.FlagVaultAddr) != vaultAddr ||
		flagValue(spawnArgv, worker.FlagVaultNamespace) != vaultNS {
		t.Fatalf("spawn argv = %q, want vault token file, addr %q, namespace %q", spawnArgv, vaultAddr, vaultNS)
	}
	info, err := os.Lstat(tokenPath)
	if err != nil {
		t.Fatalf("stat placeholder token file: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("placeholder token file mode = %v, want regular 0600", info.Mode())
	}
	if b, err := os.ReadFile(tokenPath); err != nil || len(b) != 0 {
		t.Fatalf("placeholder token file = %q (%v), want empty", b, err)
	}

	// Simulate worker restart before approval/elevation arrives; restoreLeases
	// must recover the empty placeholder token file so Renewed can elevate it.
	restarted := NewHubWorker()
	w.S.UseHubWorker(restarted)
	w.tick()

	restarted.Renewed(&hubpb.LeaseRenewed{
		LeaseId:      "lease-deploy",
		FencingToken: 3,
		Valid:        true,
		VaultToken: &hubpb.LeaseVaultToken{
			Token:     elevatedTok,
			Address:   vaultAddr,
			Namespace: vaultNS,
			ExpiresAt: elevatedExp,
		},
	})

	if b, err := os.ReadFile(tokenPath); err != nil || string(b) != elevatedTok {
		t.Fatalf("elevated token file = %q (%v), want %q", b, err, elevatedTok)
	}
	if got := restarted.VaultTokenExpiries(); len(got) != 1 || got["lease-deploy"] != elevatedExp {
		t.Fatalf("VaultTokenExpiries after elevation = %v, want lease-deploy=%s", got, elevatedExp)
	}
	if errs := restarted.takeErrors(); len(errs) != 0 {
		t.Errorf("unexpected hubWorker errors: %v", errs)
	}
	assertNoVaultRefreshTempFiles(t, filepath.Dir(tokenPath))
	assertNoTokenBytesInState(t, w.S.Config.StateDir, tokenPath, elevatedTok)
}
