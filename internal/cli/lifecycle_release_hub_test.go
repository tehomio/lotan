package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/scheduler"
)

// A run whose claim is a lotan-server lease is held by the hub, so bd refuses
// to reassign its bead: `release --run` hands the lease back to the hub (a
// failed LeaseReport the worker loop sends) instead of calling bd release.
func TestReleaseOfAHubHeldRunReturnsTheLeaseInsteadOfReleasingThroughBd(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-h1"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{
		"bead": runID, events.RunClaimedLeaseIDKey: "lease-1", events.RunClaimedFencingTokenKey: 3,
	})
	fake := new(lifecycleFakeBeads)
	oldBeads := newLifecycleBeads
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	t.Cleanup(func() { newLifecycleBeads = oldBeads })

	var out, errOut bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errOut.String())
	}
	if len(fake.released) != 0 {
		t.Errorf("bd release calls = %v, want none for a hub-held bead", fake.released)
	}
	if !strings.Contains(out.String(), "returned hub lease lease-1") {
		t.Errorf("stdout = %q, want the returned lease named", out.String())
	}
	records, err := journal.Read(filepath.Join(state, "runs", config.SchedulerRunID, journal.JournalFilename))
	if err != nil {
		t.Fatal(err)
	}
	var queued []events.Event
	for _, r := range records {
		if r.Event == events.LeaseReportQueued {
			queued = append(queued, r)
		}
	}
	if len(queued) != 1 {
		t.Fatalf("%s records = %v, want one", events.LeaseReportQueued, queued)
	}
	data := queued[0].NormalizedData()
	if data[events.LeaseReportLeaseIDKey] != "lease-1" || data[events.LeaseReportOutcomeKey] != scheduler.LeaseOutcomeFailed ||
		data[events.LeaseReportRunKey] != runID {
		t.Errorf("queued report = %v, want lease-1 failed for %s", data, runID)
	}
}
