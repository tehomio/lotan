package conductor

import (
	"fmt"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/throttle"
	"reflect"
	"testing"
	"time"
)

// deriveCeiling turns on the per-pane cgroup layer with a slice that derives a
// memory ceiling of sliceGiB/paneGiB panes, through an inert platform so the
// slice is never imposed on the host.
func (tw *throttleWorld) deriveCeiling(sliceHigh, paneHigh string) {
	tw.config.Worker.Limits.Cgroup = true
	tw.config.Fleet.MemoryHigh = sliceHigh
	tw.config.Worker.Limits.MemoryHigh = paneHigh
	tw.seams.Platform = limits.Platform{Run: &process.RecordingRunner{}}
}

// The normative tables are defined on the CONFIGURED width (zellij.max_panes),
// never on a memory-derived ceiling above it. Every row runs under a derived
// ceiling of 9, which the pre-fix controller used as the table's max: 75% then
// capped at 6 (no budget at all for a lone fleet) and 80% at 5.
func TestThrottleTableIsOnTheConfiguredWidthUnderADerivedCeiling(t *testing.T) {
	for _, row := range []struct {
		maxPanes int
		pct      float64
		want     *int // the lone fleet's budget with nothing live: the cap, nil = uncapped
	}{
		{6, 10, nil}, {6, 76, intRef(4)}, {6, 82, intRef(3)}, {6, 92, intRef(2)}, {6, 97, intRef(0)},
		{4, 10, nil}, {4, 76, intRef(3)}, {4, 82, intRef(2)}, {4, 92, intRef(1)}, {4, 97, intRef(0)},
	} {
		t.Run(fmt.Sprintf("max_panes=%d at %v%%", row.maxPanes, row.pct), func(t *testing.T) {
			tw := newThrottleWorld(t, row.maxPanes)
			tw.deriveCeiling("9G", "1G")
			// Fixture honesty: the derived ceiling really is above max_panes.
			if got := New(tw.config, tw.store, tw.seams, false, false).Ceiling(); got != 9 {
				t.Fatalf("fixture: derived ceiling = %d, want 9", got)
			}
			tw.useThrottle(nil)
			tw.obs = throttle.Observation{Known: true, Detected: true, Pct: row.pct,
				ResetAt: harnessNow.Add(2 * time.Hour), At: harnessNow}
			tw.rotate()
			got := tw.budgets[0]
			if (got == nil) != (row.want == nil) || (got != nil && *got != *row.want) {
				t.Fatalf("budget = %s, want %s", fmtBudget(got), fmtBudget(row.want))
			}
			recs, err := journal.Read(tw.config.UsageJournalPath())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range recs {
				if r.Event == throttle.EvLevel && fmt.Sprint(r.Data["max"]) != fmt.Sprint(row.maxPanes) {
					t.Fatalf("level journaled against max %v, want the configured %d", r.Data["max"], row.maxPanes)
				}
			}
		})
	}
}

// 75% then 80% with six live under max_panes=6 and a derived ceiling of 9: the
// 75% rotation budgets nothing (cap 4 under 6 live), and the 80% one hardens to
// 75%'s cap of 4, retiring two. Against the derived 9 it hardened to 6 and
// retired nobody.
func TestThrottleForceCapIsOnTheConfiguredWidthUnderADerivedCeiling(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.deriveCeiling("9G", "1G")
	tw.useThrottle(map[string]int{"bead-1": 4, "bead-2": 3})
	tw.runs(6, testFleet)
	tw.obs = throttle.Observation{Known: true, Detected: true, Pct: 76, At: harnessNow}
	tw.rotate()
	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("75%%: cap 4 under 6 live must budget 0, got %s", fmtBudget(tw.budgets[0]))
	}
	if n := len(tw.contexts[0].Throttle.RequestHandoff); n != 0 {
		t.Fatalf("75%% only soft-lowers, but %d handoffs were requested", n)
	}
	tw.obs = level80()
	tw.rotate()
	if got := targetRuns(tw.contexts[0].Throttle); !reflect.DeepEqual(got, []string{"run-1", "run-2"}) {
		t.Fatalf("80%% targets = %v, want two retired to the force cap of 4", got)
	}
	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("80%%: cap 3 under 6 live must budget 0, got %s", fmtBudget(tw.budgets[0]))
	}
}

func intRef(v int) *int { return &v }

func fmtBudget(b *int) string {
	if b == nil {
		return "nil"
	}
	return fmt.Sprint(*b)
}
