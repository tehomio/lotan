// THE CAPACITY ARM'S OWN SUITE: the ceiling and the budget the one fleet is
// served with.
//
// No row here may call t.Parallel(): see harness_test.go's header; the rows
// are kept consistent with one another.
package conductor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/store"
)

// orderNameTooLong is a single path component past NAME_MAX (255 on every Linux
// filesystem this runs on). It is how this file makes store.LoadBoard fail
// WITHOUT chmod: a 0o000 directory does not deny uid 0, and CI runs the Go
// suite as root, so a permission fixture would silently skip exactly where it
// most needs to hold.
var orderNameTooLong = strings.Repeat("n", 300)

// orderReg is the one fleet's registration, the shape a registry scan hands the
// rotation.
func orderReg() fleets.Registration {
	return fleets.Registration{Domain: testFleet, TabBase: testTab}
}

// orderShowBudget renders a *int budget the way an assertion wants to read it —
// "nil (no cap)" or the number — because %v on a *int prints an address.
func orderShowBudget(b *int) string {
	if b == nil {
		return "nil (no cap)"
	}
	return fmt.Sprintf("%d", *b)
}

// newOrderConductor is a conductor over a real store and this package's own
// world, with no fleet built: every row here calls a pure or board-reading
// method, none of them tick.
func newOrderConductor(t *testing.T, mutate func(*config.Config)) (*Conductor, *world) {
	t.Helper()
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	if mutate != nil {
		mutate(&cfg)
	}
	w := buildWorld(t, cfg)
	return New(cfg, w.store, w.seams, false, false), w
}

// --- Ceiling ----------------------------------------------------------------

// TestCeilingDerivesFromTheSliceOnlyWhenThePerPaneLayerIsOn: the rows differ
// only in the two memory numbers and the cgroup flag, and each kills a distinct
// mutant: dropping the cgroup gate (which would shrink the fleet on every host
// without delegation), dropping the derivation (which lets the admission number
// drift from the memory budget), and dropping the "derivable" check (which
// would cap the fleet at nothing when the sizes cannot be parsed).
func TestCeilingDerivesFromTheSliceOnlyWhenThePerPaneLayerIsOn(t *testing.T) {
	for _, row := range []struct {
		name       string
		cgroup     bool
		sliceHigh  string
		workerHigh string
		want       int
	}{
		// newTestConfig pins zellij.max_panes at 2.
		{"the fallback is max_panes", false, "", "", 2},
		{"a 8G slice at 2G a pane admits four", true, "8G", "2G", 4},
		{"the same two numbers are inert with the per-pane layer off", false, "8G", "2G", 2},
		{"an underivable pair falls back rather than capping at nothing", true, "4G", "", 2},
	} {
		t.Run(row.name, func(t *testing.T) {
			c, _ := newOrderConductor(t, func(cfg *config.Config) {
				cfg.Worker.Limits.Cgroup = row.cgroup
				cfg.Worker.Limits.MemoryHigh = row.workerHigh
				cfg.Fleet.MemoryHigh = row.sliceHigh
			})
			if got := c.Ceiling(); got != row.want {
				t.Errorf("Ceiling() = %d, want %d", got, row.want)
			}
		})
	}
}

// --- budget, running, owns, boardOrNone -------------------------------------

// orderClaimRunFor journals one active run attributed to the given domain. A claim
// is enough: LifecycleClaimed is an ACTIVE lifecycle, so the run holds a slot
// on the board exactly as a spawned one does, and the pre-tick count is what
// budget reads.
func orderClaimRunFor(t *testing.T, st *store.Store, runID, domain string) {
	t.Helper()
	if _, err := st.Record(runID, events.RunClaimed,
		map[string]any{"bead": runID, "domain": domain}, events.ActorScheduler); err != nil {
		t.Fatalf("record run.claimed for %s: %v", runID, err)
	}
}

// TestBudgetIsUncappedOnlyUnderTheFallbackCeiling is THE compatibility line:
// nil means "no cap", and it is reachable from exactly one shape — a ceiling at
// least zellij.max_panes. A mutant that drops the condition either re-caps
// today's loop (costing it a refill per completion — 32 beads to its 40) or
// uncaps a throttled or slice-derived ceiling.
func TestBudgetIsUncappedOnlyUnderTheFallbackCeiling(t *testing.T) {
	reg := orderReg()

	t.Run("the fallback ceiling is uncapped", func(t *testing.T) {
		c, _ := newOrderConductor(t, nil)
		if got := c.budget(reg, c.Config.Zellij.MaxPanes, 5); got != nil {
			t.Errorf("budget = %d, want nil (no cap)", *got)
		}
	})
	t.Run("and above it", func(t *testing.T) {
		c, _ := newOrderConductor(t, nil)
		if got := c.budget(reg, c.Config.Zellij.MaxPanes+1, 5); got != nil {
			t.Errorf("budget = %d, want nil (no cap)", *got)
		}
	})
	t.Run("a ceiling below max_panes is capped", func(t *testing.T) {
		c, _ := newOrderConductor(t, nil)
		got := c.budget(reg, c.Config.Zellij.MaxPanes-1, 5)
		if got == nil {
			t.Fatal("budget = nil (no cap), want a number: a ceiling below " +
				"max_panes has no compatibility debt to pay")
		}
	})
}

// TestBudgetIsTheFreeRoomUnderTheCeilingBoundedByTheAllowance: under a ceiling
// below max_panes the budget is min(remaining, ceiling - running), never
// negative, and a ceiling or allowance of 0 grants nothing (how a halted
// throttle drains its excess panes).
func TestBudgetIsTheFreeRoomUnderTheCeilingBoundedByTheAllowance(t *testing.T) {
	for _, row := range []struct {
		name                      string
		running, ceiling, remains int
		want                      int
	}{
		{"an idle board grants the whole ceiling", 0, 2, 5, 2},
		{"a remaining under the free room binds the turn", 0, 2, 1, 1},
		{"a spent allowance grants nothing at all", 0, 2, 0, 0},
		{"a ceiling of nothing grants nothing", 0, 0, 5, 0},
		{"live panes take their room", 1, 2, 5, 1},
		{"a ceiling already filled grants nothing", 2, 2, 5, 0},
		{"a ceiling cut below the live count never goes negative", 2, 1, 5, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			c, w := newOrderConductor(t, func(cfg *config.Config) { cfg.Zellij.MaxPanes = 4 })
			for i := 0; i < row.running; i++ {
				orderClaimRunFor(t, w.store, fmt.Sprintf("tevel-r%d", i), testFleet)
			}
			got := c.budget(orderReg(), row.ceiling, row.remains)
			if got == nil || *got != row.want {
				t.Fatalf("budget(running=%d, ceiling=%d, remaining=%d) = %s, want %d",
					row.running, row.ceiling, row.remains, orderShowBudget(got), row.want)
			}
		})
	}
}

// TestBudgetCountsEveryRunningPaneForTheSingleFleet pins that the pre-tick
// count goes through owns(): the single fleet owns every run on the board, so a
// run holding the slot counts whatever domain it carries. A mutant that counts
// under the registration's own name grants the slot a run stamped for another
// domain already holds.
func TestBudgetCountsEveryRunningPaneForTheSingleFleet(t *testing.T) {
	reg := orderReg()

	for name, runDomain := range map[string]string{
		"a run stamped with a domain":  "shared",
		"a run stamped with the fleet": testFleet,
	} {
		t.Run(name, func(t *testing.T) {
			c, w := newOrderConductor(t, nil)
			orderClaimRunFor(t, w.store, "tevel-s1", runDomain)
			got := c.budget(reg, 1, 5)
			if got == nil || *got != 0 {
				t.Fatalf("budget = %s, want 0: the one slot is held by a run this fleet OWNS", orderShowBudget(got))
			}
		})
	}
}

// TestBoardOrNoneSwallowsAnUnreadableBoardAndRunningThenCountsZero is the one
// backstop this package keeps: the board is the single read whose failure would
// stop the fleet reconciling.
//
// The fixture makes store.LoadBoard genuinely fail (an over-long path
// component, which denies root as well as anyone else) and asserts that first,
// so the row cannot pass by reading an empty-but-fine board.
//
// One fixture is the whole branch, and that is a fact about the code rather
// than a gap: every error store.LoadBoard can report is an I/O one and they all
// reach boardOrNone's single `return nil`. A CORRUPT journal is not among them
// — journal.Read skips malformed lines instead of failing — so there is no
// second class of failure to exercise. See boardOrNone's own comment.
func TestBoardOrNoneSwallowsAnUnreadableBoardAndRunningThenCountsZero(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	cfg := newTestConfig(t, repo)
	// The directory ABOVE the over-long component must exist, or the walk stops
	// at ENOENT — which discovery reads as "no runs" and the row passes for the
	// exact reason it exists to rule out.
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", cfg.StateDir, err)
	}
	cfg.StateDir = filepath.Join(cfg.StateDir, orderNameTooLong)
	w := buildWorld(t, cfg)
	c := New(cfg, store.New(cfg, nil), w.seams, false, false)

	if _, err := c.Store.LoadBoard(); err == nil {
		t.Fatal("fixture is inert: LoadBoard returned no error, so nothing is being swallowed")
	}
	if board := c.boardOrNone(); board != nil {
		t.Errorf("boardOrNone = %v, want nil", board)
	}
	if got := c.running(nil, orderReg()); got != 0 {
		t.Errorf("running(nil board) = %d, want 0", got)
	}
	// And the whole budget path survives it rather than failing the rotation.
	if got := c.budget(orderReg(), 1, 5); got == nil || *got != 1 {
		t.Errorf("budget over an unreadable board = %s, want 1 — an unreadable board "+
			"counts as no running panes, not as a refusal", orderShowBudget(got))
	}
}
