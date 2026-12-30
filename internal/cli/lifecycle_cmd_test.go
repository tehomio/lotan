package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/zellij"
)

type lifecycleFakeZellij struct {
	snapshot      multiplexer.Snapshot
	snapshotErr   error
	snapshotCalls int
	inside        error
	written       [][2]string
	closed        [][2]string
	closeErr      error
	home          string
	homeErr       error
	homeCalls     int
	paneOf        func(map[string]string) string
}

func (f *lifecycleFakeZellij) Snapshot() (multiplexer.Snapshot, error) {
	f.snapshotCalls++
	return f.snapshot, f.snapshotErr
}
func (f *lifecycleFakeZellij) RequireInside() error { return f.inside }
func (f *lifecycleFakeZellij) WriteChars(pane, text string) error {
	f.written = append(f.written, [2]string{pane, text})
	return nil
}
func (f *lifecycleFakeZellij) ClosePane(pane, restoreFocusTo string) error {
	f.closed = append(f.closed, [2]string{pane, restoreFocusTo})
	return f.closeErr
}
func (f *lifecycleFakeZellij) HomePaneID() (string, error) {
	f.homeCalls++
	return f.home, f.homeErr
}

// PaneIDFromEnv models zellij unless paneOf overrides it.
func (f *lifecycleFakeZellij) PaneIDFromEnv(env map[string]string) string {
	if f.paneOf != nil {
		return f.paneOf(env)
	}
	return zellij.PaneIDFromEnv(env)
}

type lifecycleFakeBeads struct {
	released  [][2]string
	onRelease func()
	// labelsRemoved is every RemoveLabel call as {bead, label}; labelErr fails them.
	labelsRemoved [][2]string
	labelErr      error
}

func (f *lifecycleFakeBeads) RemoveLabel(id, label string) error {
	f.labelsRemoved = append(f.labelsRemoved, [2]string{id, label})
	return f.labelErr
}

func (f *lifecycleFakeBeads) Release(id, reason string) error {
	f.released = append(f.released, [2]string{id, reason})
	if f.onRelease != nil {
		f.onRelease()
	}
	return nil
}

func lifecycleOptions(t *testing.T) (options, string) {
	t.Helper()
	isolateEnvironment(t)
	repo, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	return options{repo: repo, stateDir: state}, state
}
func lifecycleRecord(t *testing.T, state, run, event string, data map[string]any) {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = state
	if _, err := store.New(cfg, func() time.Time { return time.Unix(1, 0) }).Record(run, event, data, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
}
func lifecycleFakeClient(t *testing.T, client lifecycleMux) {
	t.Helper()
	old := newLifecycleMux
	newLifecycleMux = func(config.Config, string, string) (lifecycleMux, error) { return client, nil }
	t.Cleanup(func() { newLifecycleMux = old })
}

func TestAdoptRejectsResidueAndHonorsLateHelpBeforeSideEffects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		argv       []string
		wantCode   int
		wantStream string
	}{
		{name: "trailing positional", argv: []string{"--pane", "terminal_1", "extra"}, wantCode: exitUsage, wantStream: "adopt accepts no positional arguments"},
		{name: "the retired --domain flag", argv: []string{"--pane", "terminal_1", "--domain", "infra"}, wantCode: exitUsage, wantStream: "unrecognized arguments: --domain"},
		{name: "late short help", argv: []string{"--pane", "terminal_1", "-h"}, wantCode: exitOK, wantStream: "usage: lotan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			client := &lifecycleFakeZellij{snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_1", Title: "tevel-a1 work", TabID: "1"}}}}
			lifecycleFakeClient(t, client)
			var stdout, stderr bytes.Buffer
			if got := runAdoptSubcommand(tc.argv, opts, &stdout, &stderr); got != tc.wantCode {
				t.Fatalf("exit=%d, want %d; stdout=%q stderr=%q", got, tc.wantCode, stdout.String(), stderr.String())
			}
			combined := stdout.String() + stderr.String()
			if !strings.Contains(combined, tc.wantStream) {
				t.Fatalf("stdout=%q stderr=%q, want %q", stdout.String(), stderr.String(), tc.wantStream)
			}
			if client.snapshotCalls != 0 {
				t.Fatalf("rejected/help argv queried zellij %d times", client.snapshotCalls)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("rejected/help argv changed state directory %s: %v", state, err)
			}
		})
	}
}

func TestAdoptUsesTitleAndRefusesUnsafeDerivedRun(t *testing.T) {
	opts, _ := lifecycleOptions(t)
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	if err := os.WriteFile(configFile, []byte("[selection]\nbead_id_pattern = \".+\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts.config = configFile
	client := &lifecycleFakeZellij{snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_1", Title: "../../outside", TabID: "1"}}}}
	lifecycleFakeClient(t, client)
	var out, err bytes.Buffer
	if got := runAdoptSubcommand([]string{"--pane", "terminal_1"}, opts, &out, &err); got != exitError {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	if !strings.Contains(err.String(), "single path component") {
		t.Fatalf("stderr=%q", err.String())
	}
}

// The one fleet owns every run and stamps none: adopting a pane in a named
// slaves tab journals the adoption and attributes the run to no domain.
func TestAdoptRecordsRunWithoutAttribution(t *testing.T) {
	opts, state := lifecycleOptions(t)
	client := &lifecycleFakeZellij{snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_1", Title: "tevel-a1 work", TabID: "2", TabName: "Agentic-slaves"}}}}
	lifecycleFakeClient(t, client)
	var out, err bytes.Buffer
	if got := runAdoptSubcommand([]string{"--pane", "terminal_1"}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	run, loadErr := store.New(configForState(t, opts.repo, state), nil).LoadRun("tevel-a1")
	if loadErr != nil || run.PaneID == nil || *run.PaneID != "terminal_1" || run.Attributed() {
		t.Fatalf("run=%#v err=%v", run, loadErr)
	}
	if tab, ok := adoptedRecord(t, opts, state, "tevel-a1").Data["tab_id"].(json.Number); !ok || tab != "2" {
		t.Fatalf("zellij tab_id did not journal as the number 2: %#v", adoptedRecord(t, opts, state, "tevel-a1").Data)
	}
}

func adoptedRecord(t *testing.T, opts options, state, runID string) events.Event {
	t.Helper()
	records, err := journal.Read(store.New(configForState(t, opts.repo, state), nil).JournalPath(runID))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Event == events.RunAdopted {
			return r
		}
	}
	t.Fatalf("no %s record in %#v", events.RunAdopted, records)
	return events.Event{}
}

func TestAdoptRecordsStringTabIDOnHerdr(t *testing.T) {
	opts, state := lifecycleOptions(t)
	client := &lifecycleFakeZellij{snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{
		PaneID: "w1:p3", Title: "tevel-a1 work", TabID: "w1:t2", TabName: "rust-slaves-1", HomeName: "rust-slaves-1", IsWorkerCandidate: true,
	}}}}
	lifecycleFakeClient(t, client)
	var out, err bytes.Buffer
	if got := runAdoptSubcommand([]string{"--pane", "w1:p3"}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	if out.String() != "adopted tevel-a1 -> w1:p3\n" {
		t.Fatalf("stdout=%q", out.String())
	}
	data := adoptedRecord(t, opts, state, "tevel-a1").Data
	if data["tab_id"] != "w1:t2" || data["domain"] != "" {
		t.Fatalf("adopted data = %#v, want string tab_id w1:t2 and no domain", data)
	}
}

func TestBriefRequiresLiveWorkerThenWritesAndRecords(t *testing.T) {
	opts, state := lifecycleOptions(t)
	var out, err bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &err); got != exitUsage || !strings.Contains(err.String(), "has no live pane") {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, "tevel-a1", events.WorkerStarted, map[string]any{})
	client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot("terminal_1")}
	lifecycleFakeClient(t, client)
	instruction := "  retain leading space\nsecond line\t "
	out.Reset()
	err.Reset()
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", instruction}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	if len(client.written) != 1 || client.written[0] != [2]string{"terminal_1", instruction} {
		t.Fatalf("writes=%#v", client.written)
	}
}

func TestReleaseUsesWorkerRunAndHonoursKeepBead(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-worker"
	t.Setenv(worker.EnvRun, runID)
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
	fake := new(lifecycleFakeBeads)
	old := newLifecycleBeads
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	t.Cleanup(func() { newLifecycleBeads = old })
	var out, err bytes.Buffer
	if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, err.String())
	}
	if len(fake.released) != 0 || !strings.Contains(out.String(), runID) {
		t.Fatalf("released=%#v stdout=%q", fake.released, out.String())
	}
}

func TestArchiveBuildsTheCompleteArchiveTreeAndRecordsRunArchived(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-worker"
	t.Setenv(worker.EnvRun, runID)
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})

	oldClock := lifecycleClock
	lifecycleClock = func() time.Time { return time.Date(2026, 9, 13, 1, 2, 3, 0, time.UTC) }
	t.Cleanup(func() { lifecycleClock = oldClock })

	var out, err bytes.Buffer
	if got := runArchiveSubcommand(nil, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
	}
	archivePath := filepath.Join(state, "archive", "tevel-worker-20260913T010203Z")
	if out.String() != "archived tevel-worker -> "+archivePath+"\n" {
		t.Fatalf("stdout=%q", out.String())
	}
	if _, statErr := os.Stat(filepath.Join(state, "runs", runID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("live run directory still exists: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(archivePath, "summary.json")); statErr != nil {
		t.Fatalf("archive summary missing: %v", statErr)
	}
	records, readErr := journal.Read(filepath.Join(archivePath, journal.JournalFilename))
	if readErr != nil {
		t.Fatalf("read archived journal: %v", readErr)
	}
	// The archive route finalizes the run's record before it files the run.
	if _, statErr := os.Stat(filepath.Join(archivePath, "record.json")); statErr != nil {
		t.Fatalf("archive record missing: %v", statErr)
	}
	if len(records) != 3 || records[1].Event != events.RunRecord ||
		records[2].Event != events.RunArchived || records[2].Data["path"] != archivePath {
		t.Fatalf("archived journal records=%#v", records)
	}
}

func TestArchiveArgumentErrorsHaveNoSideEffects(t *testing.T) {
	opts, state := lifecycleOptions(t)
	var out, err bytes.Buffer
	if got := runArchiveSubcommand([]string{"--run", "tevel-a1", "extra"}, opts, &out, &err); got != exitUsage {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
	}
	if out.Len() != 0 || !strings.Contains(err.String(), "archive accepts no positional arguments") {
		t.Fatalf("stdout=%q stderr=%q", out.String(), err.String())
	}
	if _, statErr := os.Stat(state); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("argument error created scheduler state at %s: %v", state, statErr)
	}
}

// TestUndeclaredOptionAfterPositionalIsNamedAlone pins the
// decision of tevel-1zon4: pflag refuses an undeclared option wherever it
// stands, so `archive extra -x` names "-x" alone (not the residue "extra -x"),
// and `report extra -x` names "-x" rather than the missing --phase. Status 2,
// on stderr.
func TestUndeclaredOptionAfterPositionalIsNamedAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
	}{
		{"archive", runArchiveSubcommand},
		{"report", runReportSubcommand},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			var out, err bytes.Buffer
			if got := c.run([]string{"extra", "-x"}, opts, &out, &err); got != exitUsage {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
			}
			if out.Len() != 0 || !strings.Contains(err.String(), "unrecognized arguments: -x\n") {
				t.Fatalf("stdout=%q stderr=%q", out.String(), err.String())
			}
			if _, statErr := os.Stat(state); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("argument error created scheduler state at %s: %v", state, statErr)
			}
		})
	}
}

func TestBriefDoesNotTypeWhenSessionGuardRefuses(t *testing.T) {
	opts, state := lifecycleOptions(t)
	lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, "tevel-a1", events.WorkerStarted, map[string]any{})
	client := &lifecycleFakeZellij{inside: errors.New("outside zellij")}
	lifecycleFakeClient(t, client)
	var out, err bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &err); got != exitError || len(client.written) != 0 {
		t.Fatalf("exit=%d writes=%#v stderr=%q", got, client.written, err.String())
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestBriefDeliversViaSteerIPCForActiveACPWorker(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "lotan-acp-1"
	lifecycleRecord(t, state, runID, events.RunClaimed, map[string]any{"spawn": "sp-acp-1"})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})

	cfg := configForState(t, opts.repo, state)
	runDir := cfg.RunDir(runID)
	if err := worker.WriteACPMarker(runDir, worker.ACPMarker{
		PID: os.Getpid(), Spawn: "sp-acp-1", Harness: "agy", StartedAt: "2026-12-28T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}

	// Mux must not be touched at all for active ACP workers (even outside zellij / headless).
	oldMux := newLifecycleMux
	newLifecycleMux = func(config.Config, string, string) (lifecycleMux, error) {
		t.Fatalf("newLifecycleMux must not be called for an active ACP worker")
		return nil, errors.New("unexpected mux call")
	}
	t.Cleanup(func() { newLifecycleMux = oldMux })

	var out, errBuf bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", runID, "check edge case"}, opts, &out, &errBuf); got != exitOK || errBuf.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "briefed ACP worker") {
		t.Fatalf("stdout=%q, want ACP brief confirmation", out.String())
	}

	claimed, err := worker.ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Err != nil {
		t.Fatalf("claimed = %#v, want 1 valid steer file", claimed)
	}
	defer claimed[0].Remove()
	if claimed[0].Message.Kind != "brief" || claimed[0].Message.Text != "check edge case" {
		t.Fatalf("steer message = %#v", claimed[0].Message)
	}

	records, readErr := journal.Read(filepath.Join(runDir, journal.JournalFilename))
	if readErr != nil {
		t.Fatal(readErr)
	}
	last := records[len(records)-1]
	if last.Event != events.RunBriefed || last.Data["text"] != "check edge case" {
		t.Fatalf("last journal event = %#v, want run.briefed", last)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestBriefFallsBackWhenACPMarkerStaleOrUnspawned(t *testing.T) {
	t.Run("never-spawned run with stray marker is refused without creating journal", func(t *testing.T) {
		opts, state := lifecycleOptions(t)
		const runID = "lotan-unspawned"
		cfg := configForState(t, opts.repo, state)
		runDir := cfg.RunDir(runID)
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.WriteACPMarker(runDir, worker.ACPMarker{
			PID: os.Getpid(), Spawn: "sp-stray", Harness: "agy", StartedAt: "2026-12-28T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}

		var out, errBuf bytes.Buffer
		if got := runBriefSubcommand([]string{"--run", runID, "hello"}, opts, &out, &errBuf); got != exitError {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want %d", got, out.String(), errBuf.String(), exitError)
		}
		if worker.HasPendingSteerFiles(runDir) {
			t.Fatalf("unspawned run wrote a steer file")
		}
		if _, err := os.Stat(filepath.Join(runDir, journal.JournalFilename)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unspawned run created a journal: %v", err)
		}
	})

	t.Run("dead ACP marker PID falls back to mux path", func(t *testing.T) {
		opts, state := lifecycleOptions(t)
		const runID = "lotan-stale-acp"
		lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
		lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})

		cfg := configForState(t, opts.repo, state)
		runDir := cfg.RunDir(runID)
		if err := worker.WriteACPMarker(runDir, worker.ACPMarker{
			PID: 99999, Spawn: "sp-dead", Harness: "agy", StartedAt: "2026-12-28T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}

		oldOpen := lifecycleOpenProcess
		lifecycleOpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { return syscall.ESRCH })
		t.Cleanup(func() { lifecycleOpenProcess = oldOpen })

		client := &lifecycleFakeZellij{inside: errors.New("outside zellij")}
		lifecycleFakeClient(t, client)

		var out, errBuf bytes.Buffer
		if got := runBriefSubcommand([]string{"--run", runID, "hello"}, opts, &out, &errBuf); got != exitError {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want fallback mux error", got, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "outside zellij") {
			t.Fatalf("stderr=%q, want mux fallback error", errBuf.String())
		}
		if worker.HasPendingSteerFiles(runDir) {
			t.Fatalf("dead ACP marker wrote a steer file instead of falling back")
		}
	})
}

func configForState(t *testing.T, repo, state string) config.Config {
	t.Helper()
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	return cfg
}
