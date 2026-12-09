package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/terminate"
)

func lifecycleWorkerSnapshot(paneID string) multiplexer.Snapshot {
	return lifecyclePaneSnapshot(paneID, "Agentic-slaves", true)
}

func lifecyclePaneSnapshot(paneID, tab string, candidate bool) multiplexer.Snapshot {
	return multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: paneID, TabName: tab, IsWorkerCandidate: candidate}}}
}

func TestWorkerPaneInClassifiesPanes(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	marker := scheduler.MarkersOf(cfg).NeedsInput
	for _, tc := range []struct {
		name          string
		snapshot      multiplexer.Snapshot
		wantFound     bool
		wantWorkerOut bool
	}{
		{"absent", multiplexer.Snapshot{}, false, false},
		{"worker tab", lifecyclePaneSnapshot("p", "Agentic-slaves", true), true, true},
		{"numbered herdr tab", lifecyclePaneSnapshot("p", "Agentic-slaves-2", true), true, true},
		{"marker decorated", lifecyclePaneSnapshot("p", "Agentic-slaves"+marker, true), true, true},
		{"another fleet's worker tab", lifecyclePaneSnapshot("p", "Rust-slaves", true), true, true},
		{"home tab", lifecyclePaneSnapshot("p", "Agentic", true), true, false},
		{"non candidate", lifecyclePaneSnapshot("p", "Agentic-slaves", false), true, false},
		{"leading zero number", lifecyclePaneSnapshot("p", "Agentic-slaves-01", true), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, worker := workerPaneIn(cfg, tc.snapshot, "p")
			if found != tc.wantFound || worker != tc.wantWorkerOut {
				t.Fatalf("found=%v worker=%v", found, worker)
			}
		})
	}
}

func TestBriefRefusesAPaneThatIsNotAWorkerPaneInTheBoundSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot multiplexer.Snapshot
		want     string
	}{
		{"absent", multiplexer.Snapshot{}, "is not in the bound session"},
		{"home tab", lifecyclePaneSnapshot("terminal_1", "Agentic", true), "is not a worker pane"},
		{"slaves tab non candidate", lifecyclePaneSnapshot("terminal_1", "Agentic-slaves", false), "is not a worker pane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-a1"
			lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
			lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
			client := &lifecycleFakeZellij{snapshot: tc.snapshot}
			lifecycleFakeClient(t, client)
			var out, errb bytes.Buffer
			if got := runBriefSubcommand([]string{"--run", runID, "instruction"}, opts, &out, &errb); got != exitError || !strings.Contains(errb.String(), tc.want) {
				t.Fatalf("exit=%d stderr=%q", got, errb.String())
			}
			if len(client.written) != 0 {
				t.Fatalf("writes=%#v", client.written)
			}
			cfg := config.DefaultConfig(t.TempDir())
			cfg.StateDir = state
			records, err := journal.Read(store.New(cfg, time.Now).JournalPath(runID))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range records {
				if r.Event == events.RunBriefed {
					t.Fatalf("journalled %s", r.Event)
				}
			}
		})
	}
}

func TestBriefTypesIntoAWorkerPane(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-a1"
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot("terminal_1")}
	lifecycleFakeClient(t, client)
	var out, errb bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", runID, "instruction"}, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	if len(client.written) != 1 {
		t.Fatalf("writes=%#v", client.written)
	}
}

func TestReleaseLeavesANonWorkerPaneOpenAndStillReleases(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot multiplexer.Snapshot
		keepBead bool
	}{
		{"home tab keep bead", lifecyclePaneSnapshot("terminal_9", "Agentic", true), true},
		{"home tab releases bead", lifecyclePaneSnapshot("terminal_9", "Agentic", true), false},
		{"slaves tab non candidate", lifecyclePaneSnapshot("terminal_9", "Agentic-slaves", false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-release"
			lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "terminal_9", "spawn": "spawn-9"})
			lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
			client := &lifecycleFakeZellij{snapshot: tc.snapshot, home: "home"}
			lifecycleFakeClient(t, client)
			fake := new(lifecycleFakeBeads)
			oldBeads, oldOpen := newLifecycleBeads, lifecycleOpenProcess
			newLifecycleBeads = func(string) lifecycleBeads { return fake }
			killed := 0
			lifecycleOpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { killed++; return nil })
			t.Cleanup(func() { newLifecycleBeads, lifecycleOpenProcess = oldBeads, oldOpen })
			args := []string{"--run", runID}
			if tc.keepBead {
				args = append(args, "--keep-bead")
			}
			var out, errb bytes.Buffer
			if got := runReleaseSubcommand(args, opts, &out, &errb); got != exitOK {
				t.Fatalf("exit=%d stderr=%q", got, errb.String())
			}
			if killed != 0 || len(client.closed) != 0 {
				t.Fatalf("killed=%d closed=%v", killed, client.closed)
			}
			if !strings.Contains(errb.String(), "is not a worker pane in the bound session; leaving it open") || !strings.Contains(out.String(), "released "+runID) {
				t.Fatalf("stdout=%q stderr=%q", out.String(), errb.String())
			}
			if wantBead := !tc.keepBead; (len(fake.released) == 1) != wantBead || len(fake.released) > 1 {
				t.Fatalf("bead releases=%#v keepBead=%v", fake.released, tc.keepBead)
			}
			if sum := releaseTelemetrySummary(t, opts, runID); sum["run_id"] != runID {
				t.Fatalf("summary=%#v", sum)
			}
			cfg, err := buildConfig(opts)
			if err != nil {
				t.Fatal(err)
			}
			matches, err := filepath.Glob(filepath.Join(cfg.ArchiveDir(), runID+"-*", journal.JournalFilename))
			if err != nil || len(matches) != 1 {
				t.Fatalf("archived journals=%v err=%v", matches, err)
			}
			records, err := journal.Read(matches[0])
			if err != nil {
				t.Fatal(err)
			}
			released := false
			for _, r := range records {
				released = released || r.Event == events.RunReleased
			}
			if !released {
				t.Fatalf("no %s record in %#v", events.RunReleased, records)
			}
		})
	}
}

func TestBriefRefusesWhenSnapshotFails(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-a1"
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	client := &lifecycleFakeZellij{snapshotErr: errors.New("snapshot boom")}
	lifecycleFakeClient(t, client)
	var out, errb bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", runID, "instruction"}, opts, &out, &errb); got != exitError {
		t.Fatalf("exit=%d stderr=%q", got, errb.String())
	}
	if len(client.written) != 0 {
		t.Fatalf("writes=%#v", client.written)
	}
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = state
	records, err := journal.Read(store.New(cfg, time.Now).JournalPath(runID))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Event == events.RunBriefed {
			t.Fatalf("journalled %s", r.Event)
		}
	}
}
