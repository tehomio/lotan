package conductor

import (
	"bytes"
	"os"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
)

// staleFollowSelf is a pane-bringing loop self-registration for testFleet,
// stamped with this process's pid.
func staleFollowSelf() *fleets.Registration {
	own := os.Getpid()
	now := events.FormatTS(events.Utcnow())
	pane := cycleHomePane
	return &fleets.Registration{
		Domain: testFleet, TabBase: testTab, Source: fleets.SourceLoop,
		HomePaneID: &pane, LoopPID: &own, RegisteredAt: now, UpdatedAt: now,
	}
}

func staleFollowPID(t *testing.T, stateDir string) *int {
	t.Helper()
	reg, err := fleets.ReadRegistration(stateDir, testFleet)
	if err != nil || reg == nil {
		t.Fatalf("read the registration: %v, %v", reg, err)
	}
	return reg.LoopPID
}

// A follower (it lost the election) whose registration a sibling loop
// re-stamped with its pid and then exited is re-stamped with this process's
// pid within one poll, so the conductor does not drop a live loop's fleet.
func TestFollowerReStampsItsOwnStaleRegistrationWithinOnePoll(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = staleDeadSignal
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	pane := cycleHomePane
	dead := staleDeadPID
	own := os.Getpid()
	healed := false

	w.rec.hooks = append(w.rec.hooks,
		func() { staleRegister(t, cfg, testFleet, testTab, &pane, &dead) },
		func() {
			if got := staleFollowPID(t, cfg.StateDir); got == nil || *got != own {
				t.Errorf("after one poll LoopPID = %v, want %d", got, own)
			} else {
				healed = true
			}
			if err := incumbent.Release(); err != nil {
				t.Errorf("incumbent release: %v", err)
			}
		},
	)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, staleFollowSelf()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !healed {
		t.Errorf("the follower never re-stamped its registration")
	}
	if staleNotes(w, "not serving") != 0 {
		t.Errorf("own domain was noted as stale: %v", w.rec.notes)
	}
}

// A follower whose stamp is live never rewrites it: the per-poll check costs a
// read, not a write.
func TestFollowerDoesNotRewriteItsLiveRegistration(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = staleDeadSignal
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 5)
	var before []byte
	compare := func() {
		if after := staleFile(t, cfg, testFleet); !bytes.Equal(before, after) {
			t.Errorf("registration rewritten:\nbefore %s\nafter  %s", before, after)
		}
	}

	w.rec.hooks = append(w.rec.hooks,
		func() { before = staleFile(t, cfg, testFleet) },
		compare,
		func() {
			compare()
			if err := incumbent.Release(); err != nil {
				t.Errorf("incumbent release: %v", err)
			}
		},
	)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, staleFollowSelf()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if before == nil {
		t.Fatal("the follow never polled")
	}
}

// With no Signal the follower heal is off: a dead-pid stamp is left as found.
func TestFollowerWithNoSignalLeavesItsRegistrationAlone(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = nil
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	pane := cycleHomePane
	dead := staleDeadPID

	w.rec.hooks = append(w.rec.hooks,
		func() { staleRegister(t, cfg, testFleet, testTab, &pane, &dead) },
		func() {
			if got := staleFollowPID(t, cfg.StateDir); got == nil || *got != dead {
				t.Errorf("LoopPID = %v, want the untouched %d", got, dead)
			}
			if err := incumbent.Release(); err != nil {
				t.Errorf("incumbent release: %v", err)
			}
		},
	)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, staleFollowSelf()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}
