package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
)

// A release command has to take its own fresh snapshot before trusting a
// journalled PID: the PID can have been reused after zellij lost the pane.
func TestReleaseDoesNotSignalOrCloseWhenItsSnapshotCannotConfirmThePane(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *lifecycleFakeZellij
	}{
		{name: "snapshot fails", client: &lifecycleFakeZellij{snapshotErr: errors.New("zellij unavailable")}},
		{name: "pane absent", client: &lifecycleFakeZellij{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-release"
			lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "terminal_9", "spawn": "spawn-9"})
			lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
			lifecycleFakeClient(t, tc.client)
			oldOpen := lifecycleOpenProcess
			var signals []int
			lifecycleOpenProcess = terminate.KillOpener(func(pid int, _ syscall.Signal) error { signals = append(signals, pid); return nil })
			t.Cleanup(func() { lifecycleOpenProcess = oldOpen })

			var out, err bytes.Buffer
			if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &err); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
			}
			if len(signals) != 0 || len(tc.client.closed) != 0 || tc.client.homeCalls != 0 {
				t.Fatalf("signals=%v closed=%v homeCalls=%d", signals, tc.client.closed, tc.client.homeCalls)
			}
		})
	}
}

func TestReleaseSignalsAPresentWrapperAndFallsBackForALegacyPane(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withWorker  bool
		wantSignals []int
		wantClosed  [][2]string
		wantHome    int
	}{
		{name: "live wrapper receives SIGTERM", withWorker: true, wantSignals: []int{4242}},
		{name: "no wrapper falls back to close pane", wantClosed: [][2]string{{"terminal_9", "home"}}, wantHome: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-release"
			lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "terminal_9", "spawn": "spawn-9"})
			if tc.withWorker {
				lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
			}
			snapshot := lifecycleWorkerSnapshot("terminal_9")
			snapshot.Panes = append(snapshot.Panes, multiplexer.PaneInfo{PaneID: "home", TabName: "Agentic"})
			client := &lifecycleFakeZellij{snapshot: snapshot, home: "home"}
			lifecycleFakeClient(t, client)
			lifecycleTiePID(t, map[string]string{"ZELLIJ_PANE_ID": "9"})
			oldOpen := lifecycleOpenProcess
			var signals []int
			lifecycleOpenProcess = terminate.KillOpener(func(pid int, sig syscall.Signal) error {
				if sig != syscall.SIGTERM {
					t.Errorf("signal=%v, want SIGTERM", sig)
				}
				signals = append(signals, pid)
				return nil
			})
			t.Cleanup(func() { lifecycleOpenProcess = oldOpen })

			var out, err bytes.Buffer
			if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &err); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
			}
			if !slices.Equal(signals, tc.wantSignals) || !slices.Equal(client.closed, tc.wantClosed) || client.homeCalls != tc.wantHome {
				t.Fatalf("signals=%v closed=%v homeCalls=%d", signals, client.closed, client.homeCalls)
			}
		})
	}
}

// The fallback close refocuses the home pane only when the BOUND session's
// snapshot holds it: the ambient home id belongs to the launching session,
// --session may name another, and pane ids are not unique across sessions.
// An unconfirmed home pane (absent, empty, or erroring) closes with no refocus.
func TestReleaseFallbackRefocusesOnlyAHomePaneInTheBoundSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		home    string
		homeErr error
	}{
		{name: "home pane from another session", home: "w9:p9"},
		{name: "no home pane", home: ""},
		{name: "home pane lookup fails", home: "terminal_1", homeErr: errors.New("not inside")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-release"
			lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "terminal_9", "spawn": "spawn-9"})
			snapshot := lifecycleWorkerSnapshot("terminal_9")
			snapshot.Panes = append(snapshot.Panes, multiplexer.PaneInfo{PaneID: "terminal_1", TabName: "Agentic"})
			client := &lifecycleFakeZellij{snapshot: snapshot, home: tc.home, homeErr: tc.homeErr}
			lifecycleFakeClient(t, client)

			var out, err bytes.Buffer
			if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &err); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
			}
			if want := [][2]string{{"terminal_9", ""}}; !slices.Equal(client.closed, want) {
				t.Fatalf("closed=%v, want %v (no refocus)", client.closed, want)
			}
		})
	}
}

func TestReleaseJournalsReleaseBeforeArchivingAfterBeadAndWorktreeSideEffects(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-worker"
	t.Setenv(worker.EnvRun, runID)
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
	lifecycleRecord(t, state, runID, events.RunWorktreeReady, map[string]any{"path": t.TempDir()})

	oldClock := lifecycleClock
	lifecycleClock = func() time.Time { return time.Date(2026, 9, 13, 1, 2, 3, 0, time.UTC) }
	t.Cleanup(func() { lifecycleClock = oldClock })
	archivePath := filepath.Join(state, "archive", "tevel-worker-20260913T010203Z")
	assertBeforeArchive := func(sideEffect string) {
		t.Helper()
		if _, err := os.Stat(archivePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s happened after archive path %s was created: %v", sideEffect, archivePath, err)
		}
		records, err := journal.Read(filepath.Join(state, "runs", runID, journal.JournalFilename))
		if err != nil {
			t.Fatalf("read live journal during %s: %v", sideEffect, err)
		}
		if len(records) == 0 || records[len(records)-1].Event != events.RunReleased {
			t.Fatalf("live journal during %s = %#v, want trailing %s", sideEffect, records, events.RunReleased)
		}
	}
	var sideEffects []string
	fake := &lifecycleFakeBeads{onRelease: func() {
		sideEffects = append(sideEffects, "bead release")
		assertBeforeArchive("bead release")
	}}
	oldBeads, oldRemove := newLifecycleBeads, removeWorktree
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	removeWorktree = func(*config.Config, string) bool {
		sideEffects = append(sideEffects, "worktree removal")
		assertBeforeArchive("worktree removal")
		return true
	}
	t.Cleanup(func() { newLifecycleBeads, removeWorktree = oldBeads, oldRemove })

	var out, err bytes.Buffer
	if got := runReleaseSubcommand([]string{"--remove-worktree"}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
	}
	if !slices.Equal(sideEffects, []string{"bead release", "worktree removal"}) {
		t.Fatalf("side effects=%v", sideEffects)
	}
	records, readErr := journal.Read(filepath.Join(archivePath, journal.JournalFilename))
	if readErr != nil {
		t.Fatalf("read archived journal: %v", readErr)
	}
	var releasedAt, archivedAt = -1, -1
	for index, record := range records {
		switch record.Event {
		case events.RunReleased:
			releasedAt = index
		case events.RunArchived:
			archivedAt = index
		}
	}
	if releasedAt < 0 || archivedAt < 0 || releasedAt >= archivedAt {
		t.Fatalf("archived journal does not order %s before %s: %#v", events.RunReleased, events.RunArchived, records)
	}
}

func TestReleaseFlagCombinationsKeepSideEffectsIndependent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		argv         []string
		wantReleased bool
		wantRemoved  bool
	}{
		{name: "default releases bead", wantReleased: true},
		{name: "keep bead only", argv: []string{"--keep-bead"}},
		{name: "remove worktree still releases bead", argv: []string{"--remove-worktree"}, wantReleased: true, wantRemoved: true},
		{name: "both flags", argv: []string{"--keep-bead", "--remove-worktree"}, wantRemoved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-worker"
			t.Setenv(worker.EnvRun, runID)
			lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
			lifecycleRecord(t, state, runID, events.RunWorktreeReady, map[string]any{"path": t.TempDir()})
			fake := new(lifecycleFakeBeads)
			oldBeads, oldRemove := newLifecycleBeads, removeWorktree
			newLifecycleBeads = func(string) lifecycleBeads { return fake }
			removed := false
			removeWorktree = func(*config.Config, string) bool { removed = true; return true }
			t.Cleanup(func() { newLifecycleBeads, removeWorktree = oldBeads, oldRemove })

			var out, err bytes.Buffer
			if got := runReleaseSubcommand(tc.argv, opts, &out, &err); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
			}
			if gotReleased := len(fake.released) == 1; gotReleased != tc.wantReleased || removed != tc.wantRemoved {
				t.Fatalf("released=%#v removed=%t; want released=%t removed=%t", fake.released, removed, tc.wantReleased, tc.wantRemoved)
			}
			if tc.wantReleased && fake.released[0] != [2]string{runID, "scheduler: released by hand"} {
				t.Fatalf("released=%#v", fake.released)
			}
		})
	}
}

// `adopt --pane -h` (tevel-m9zu6.141): pflag takes "-h" as the pane value,
// and it must never print help/0.
func TestAdoptPaneDashHIsTakenAsPaneValue(t *testing.T) {
	opts, _ := lifecycleOptions(t)
	client := &lifecycleFakeZellij{}
	lifecycleFakeClient(t, client)
	var stdout, stderr bytes.Buffer
	got := runAdoptSubcommand([]string{"--pane", "-h", "--run", "tevel-a1"}, opts, &stdout, &stderr)
	if got != exitUsage || stdout.Len() != 0 || stderr.String() != "shachar: no such pane: -h\n" {
		t.Errorf("adopt --pane -h = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
}

func TestBriefArgvGrid(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{nil, "the following arguments are required: text"},
		{[]string{"a", "b"}, "unrecognized arguments: b"},
	} {
		var stdout, stderr bytes.Buffer
		if got := runBriefSubcommand(tc.argv, options{}, &stdout, &stderr); got != exitUsage || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%v = %d stderr=%q", tc.argv, got, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if got := runBriefSubcommand([]string{"--nope", "x"}, options{}, &stdout, &stderr); got != exitUsage ||
		stderr.String() != admissionRootUsage+"shachar: error: unrecognized arguments: --nope\n" {
		t.Errorf("--nope = %d stderr=%q", got, stderr.String())
	}
}

func TestLifecycleNoPositionalResidueGrid(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		v    []string
	}{
		{adoptSubcommand, runAdoptSubcommand, []string{"--pane", "terminal_1", "--run", "tevel-a1"}},
		{releaseSubcommand, runReleaseSubcommand, []string{"--run", "tevel-a1"}},
		{archiveSubcommand, runArchiveSubcommand, []string{"--run", "tevel-a1"}},
	} {
		for _, argv := range [][]string{
			append(append([]string{}, tc.v...), "--"),
			append(append([]string{}, tc.v...), "--", "extra"),
			append([]string{"extra"}, tc.v...),
		} {
			var stdout, stderr bytes.Buffer
			if got := tc.run(argv, options{}, &stdout, &stderr); got != exitError || !strings.Contains(stderr.String(), tc.name+" accepts no positional arguments") {
				t.Errorf("%s %v = %d stderr=%q", tc.name, argv, got, stderr.String())
			}
		}
		var stdout, stderr bytes.Buffer
		if got := tc.run(append(append([]string{}, tc.v...), "--nope"), options{}, &stdout, &stderr); got != exitUsage || !strings.Contains(stderr.String(), "unrecognized arguments: --nope") {
			t.Errorf("%s --nope = %d stderr=%q", tc.name, got, stderr.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if got := runAdoptSubcommand([]string{"--"}, options{}, &stdout, &stderr); got != exitError || !strings.Contains(stderr.String(), "the following arguments are required: --pane") {
		t.Errorf("adopt -- = %d stderr=%q", got, stderr.String())
	}
	for _, argv := range [][]string{{"-h"}, {"--pane", "x", "-h"}} {
		stdout.Reset()
		stderr.Reset()
		if got := runAdoptSubcommand(argv, options{}, &stdout, &stderr); got != exitOK || !strings.HasPrefix(stdout.String(), "usage: ") || stderr.Len() != 0 {
			t.Errorf("adopt %v = %d stdout=%q stderr=%q", argv, got, stdout.String(), stderr.String())
		}
	}
}

func TestBriefParserAcceptsRunAfterTextWithoutWeakeningTerminator(t *testing.T) {
	for _, tc := range []struct {
		name       string
		argv       []string
		wantRun    string
		wantText   string
		wantCode   int
		wantParsed bool
	}{
		{name: "run after text", argv: []string{"hello", "--run", "tevel-a1"}, wantRun: "tevel-a1", wantText: "hello", wantCode: exitOK, wantParsed: true},
		{name: "terminator leaves flag-like text positional", argv: []string{"--", "--run"}, wantText: "--run", wantCode: exitOK, wantParsed: true},
		{name: "run after terminator is residue", argv: []string{"hello", "--", "--run", "tevel-a1"}, wantCode: exitError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			runID, text, code, parsed := parseBriefFlags(tc.argv, &stdout, &stderr)
			if runID != tc.wantRun || text != tc.wantText || code != tc.wantCode || parsed != tc.wantParsed {
				t.Fatalf("parseBriefFlags(%v) = (%q, %q, %d, %t), want (%q, %q, %d, %t); stdout=%q stderr=%q",
					tc.argv, runID, text, code, parsed, tc.wantRun, tc.wantText, tc.wantCode, tc.wantParsed, stdout.String(), stderr.String())
			}
		})
	}
}

func TestBriefOperandAndEndOfOptionsMatrix(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-a1"
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{})
	for _, tc := range []struct {
		name      string
		argv      []string
		wantExit  int
		wantWrite string
		wantHelp  bool
	}{
		{name: "dash help after text", argv: []string{"--run", runID, "hello", "-h"}, wantExit: exitOK, wantHelp: true},
		{name: "help before later missing run value", argv: []string{"hello", "--help", "--run"}, wantExit: exitOK, wantHelp: true},
		{name: "end marker after text is accepted", argv: []string{"--run", runID, "hello", "--"}, wantExit: exitOK, wantWrite: "hello"},
		{name: "bare brief", argv: []string{"--run", runID}, wantExit: exitUsage},
		{name: "end marker without text", argv: []string{"--run", runID, "--"}, wantExit: exitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot("terminal_1")}
			lifecycleFakeClient(t, client)
			var out, err bytes.Buffer
			if got := runBriefSubcommand(tc.argv, opts, &out, &err); got != tc.wantExit {
				t.Fatalf("exit=%d stderr=%q", got, err.String())
			}
			if tc.wantHelp {
				if len(client.written) != 0 || out.Len() == 0 || err.Len() != 0 {
					t.Fatalf("writes=%#v stdout=%q stderr=%q", client.written, out.String(), err.String())
				}
			} else if tc.wantWrite == "" {
				const missingText = "usage: shachar brief [-h] [--run RUN] text\nshachar brief: error: the following arguments are required: text\n"
				if len(client.written) != 0 || err.String() != missingText {
					t.Fatalf("writes=%#v stderr=%q", client.written, err.String())
				}
			} else if len(client.written) != 1 || client.written[0] != [2]string{"terminal_1", tc.wantWrite} {
				t.Fatalf("writes=%#v", client.written)
			}
		})
	}
}

func TestBriefNoLivePanePrecedesSessionFailureWithUsageStatus(t *testing.T) {
	opts, _ := lifecycleOptions(t)
	t.Setenv("ZELLIJ_SESSION_NAME", "")
	var out, err bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &err); got != exitUsage {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
	}
	if err.String() != "shachar: tevel-a1: has no live pane to brief\n" {
		t.Fatalf("stderr=%q", err.String())
	}
}

func TestReleaseUsesOnlyItsIsolatedConfiguredWorld(t *testing.T) {
	isolateEnvironment(t)
	repo, state, configFile := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "scheduler.toml")
	if err := os.WriteFile(configFile, []byte("[zellij]\nsession = \"configured-session\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	const runID = "tevel-isolated"
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
	lifecycleRecord(t, state, runID, events.RunWorktreeReady, map[string]any{"path": t.TempDir()})
	fake := new(lifecycleFakeBeads)
	oldBeads, oldRemove := newLifecycleBeads, removeWorktree
	var beadsCWD string
	var removedWith config.Config
	newLifecycleBeads = func(cwd string) lifecycleBeads { beadsCWD = cwd; return fake }
	removeWorktree = func(cfg *config.Config, _ string) bool { removedWith = *cfg; return true }
	t.Cleanup(func() { newLifecycleBeads, removeWorktree = oldBeads, oldRemove })

	var out, err bytes.Buffer
	opts := options{repo: repo, stateDir: state, config: configFile}
	if got := runReleaseSubcommand([]string{"--run", runID, "--remove-worktree"}, opts, &out, &err); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), err.String())
	}
	if beadsCWD != repo || len(fake.released) != 1 || fake.released[0] != [2]string{runID, "scheduler: released by hand"} {
		t.Fatalf("beadsCWD=%q released=%#v", beadsCWD, fake.released)
	}
	if removedWith.RepoRoot != repo || removedWith.StateDir != state || removedWith.Zellij.Session != "configured-session" {
		t.Fatalf("resolved config=%#v", removedWith)
	}
	if _, statErr := os.Stat(filepath.Join(state, "archive")); statErr != nil {
		t.Fatalf("isolated state archive missing: %v", statErr)
	}
}
