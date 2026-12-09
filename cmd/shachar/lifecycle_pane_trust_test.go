package main

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/terminate"
)

// lifecycleTiePID makes lifecyclePIDEnviron report env for every pid, restoring it on cleanup.
func lifecycleTiePID(t *testing.T, env map[string]string) {
	t.Helper()
	old := lifecyclePIDEnviron
	lifecyclePIDEnviron = func(int) (map[string]string, error) { return maps.Clone(env), nil }
	t.Cleanup(func() { lifecyclePIDEnviron = old })
}

const hostilePaneID = "terminal_9\x1b]0;pwn\x07"

func requireNoControlBytes(t *testing.T, text string) {
	t.Helper()
	if strings.ContainsAny(text, "\x1b\x07") {
		t.Fatalf("output %q carries a control byte", text)
	}
}

func TestBriefScrubsRunFilePaneIDInRefusals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot multiplexer.Snapshot
		want     string
	}{
		{"absent", multiplexer.Snapshot{}, "is not in the bound session"},
		{"not worker", lifecyclePaneSnapshot(hostilePaneID, "Agentic", false), "is not a worker pane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": hostilePaneID, "tab_id": 1})
			lifecycleRecord(t, state, "tevel-a1", events.WorkerStarted, map[string]any{})
			lifecycleFakeClient(t, &lifecycleFakeZellij{snapshot: tc.snapshot})
			var out, errOut bytes.Buffer
			if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &errOut); got != exitUsage && got != exitError {
				t.Fatalf("exit=%d, want a refusal; stderr=%q", got, errOut.String())
			}
			requireNoControlBytes(t, errOut.String()+out.String())
			if !strings.Contains(errOut.String(), term.ScrubName(hostilePaneID)) || !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("stderr=%q", errOut.String())
			}
		})
	}
}

func TestBriefScrubsRunFilePaneIDWithoutWorkerEvent(t *testing.T) {
	opts, state := lifecycleOptions(t)
	lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": hostilePaneID, "tab_id": 1})
	lifecycleFakeClient(t, &lifecycleFakeZellij{})
	var out, errOut bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &errOut); got == exitOK {
		t.Fatalf("exit=%d, want a refusal", got)
	}
	requireNoControlBytes(t, errOut.String())
	if !strings.Contains(errOut.String(), "never journalled a worker event") {
		t.Fatalf("stderr=%q", errOut.String())
	}
}

func TestBriefScrubsRunFilePaneIDInSuccessLine(t *testing.T) {
	opts, state := lifecycleOptions(t)
	lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": hostilePaneID, "tab_id": 1})
	lifecycleRecord(t, state, "tevel-a1", events.WorkerStarted, map[string]any{})
	client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot(hostilePaneID)}
	lifecycleFakeClient(t, client)
	var out, errOut bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errOut.String())
	}
	requireNoControlBytes(t, out.String())
	if len(client.written) != 1 || client.written[0][0] != hostilePaneID {
		t.Fatalf("written=%q, want the raw pane id", client.written)
	}
}

func TestReleaseScrubsRunFilePaneIDWhenMuxErrors(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-release"
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": hostilePaneID, "spawn": "spawn-9"})
	lifecycleFakeClient(t, &lifecycleFakeZellij{snapshotErr: errors.New("boom")})
	var out, errOut bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errOut.String())
	}
	requireNoControlBytes(t, errOut.String())
	if want := "could not check pane " + term.ScrubName(hostilePaneID) + ": boom"; !strings.Contains(errOut.String(), want) {
		t.Fatalf("stderr=%q, want %q", errOut.String(), want)
	}
}

type releaseTieOutcome struct {
	signals  []int
	envReads int
	client   *lifecycleFakeZellij
	stdout   string
	stderr   string
}

func releaseWithTie(t *testing.T, paneID string, inSnapshot bool, pidEnv func(int) (map[string]string, error), paneOf func(map[string]string) string) releaseTieOutcome {
	t.Helper()
	opts, state := lifecycleOptions(t)
	const runID = "tevel-release"
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": paneID, "spawn": "spawn-9"})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
	client := &lifecycleFakeZellij{home: "home", paneOf: paneOf}
	if inSnapshot {
		client.snapshot = lifecycleWorkerSnapshot(paneID)
	}
	lifecycleFakeClient(t, client)
	oldOpen, oldEnv := lifecycleOpenProcess, lifecyclePIDEnviron
	var signals []int
	lifecycleOpenProcess = terminate.KillOpener(func(pid int, _ syscall.Signal) error { signals = append(signals, pid); return nil })
	envReads := 0
	lifecyclePIDEnviron = func(pid int) (map[string]string, error) { envReads++; return pidEnv(pid) }
	t.Cleanup(func() { lifecycleOpenProcess, lifecyclePIDEnviron = oldOpen, oldEnv })
	var out, errOut bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "released") {
		t.Fatalf("stdout=%q", out.String())
	}
	return releaseTieOutcome{signals, envReads, client, out.String(), errOut.String()}
}

func envReturning(env map[string]string, err error) func(int) (map[string]string, error) {
	return func(int) (map[string]string, error) { return env, err }
}

func TestReleaseDoesNotSignalAnUntiedOrGonePid(t *testing.T) {
	const notTied = "closed pane w1:p3 directly (wrapper pid 4242 is not tied to pane w1:p3)\n"
	for _, tc := range []struct {
		name string
		env  func(int) (map[string]string, error)
		want string
	}{
		{"mismatch", envReturning(map[string]string{"HERDR_PANE_ID": "w1:p9"}, nil), notTied},
		{"read error", envReturning(nil, errors.New("permission denied")), notTied},
		{"gone", envReturning(nil, os.ErrNotExist), "closed pane w1:p3 directly (wrapper 4242 is already gone)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := releaseWithTie(t, "w1:p3", true, tc.env, herdr.PaneIDFromEnv)
			if len(got.signals) != 0 {
				t.Fatalf("signals=%v", got.signals)
			}
			if !strings.Contains(got.stderr, tc.want) {
				t.Fatalf("stderr=%q, want %q", got.stderr, tc.want)
			}
			if len(got.client.closed) != 1 || got.client.closed[0][0] != "w1:p3" {
				t.Fatalf("closed=%v", got.client.closed)
			}
		})
	}
}

func TestReleaseSignalsATiedHerdrPid(t *testing.T) {
	got := releaseWithTie(t, "w1:p3", true, envReturning(map[string]string{"HERDR_PANE_ID": "w1:p3"}, nil), herdr.PaneIDFromEnv)
	if !slices.Equal(got.signals, []int{4242}) || len(got.client.closed) != 0 || strings.Contains(got.stderr, "not tied") {
		t.Fatalf("signals=%v closed=%v stderr=%q", got.signals, got.client.closed, got.stderr)
	}
}

func TestReleaseSignalsATiedZellijPidOnly(t *testing.T) {
	got := releaseWithTie(t, "terminal_3", true, envReturning(map[string]string{"ZELLIJ_PANE_ID": "3"}, nil), nil)
	if !slices.Equal(got.signals, []int{4242}) {
		t.Fatalf("tied: signals=%v stderr=%q", got.signals, got.stderr)
	}
	got = releaseWithTie(t, "terminal_3", true, envReturning(map[string]string{"ZELLIJ_PANE_ID": "4"}, nil), nil)
	if len(got.signals) != 0 {
		t.Fatalf("untied: signals=%v", got.signals)
	}
	if want := "closed pane terminal_3 directly (wrapper pid 4242 is not tied to pane terminal_3)\n"; got.stderr != want {
		t.Fatalf("untied: stderr=%q, want %q", got.stderr, want)
	}
	if want := [][2]string{{"terminal_3", ""}}; !slices.Equal(got.client.closed, want) {
		t.Fatalf("untied: closed=%q, want %q", got.client.closed, want)
	}
}

func TestReleaseOfAnAbsentPaneNeitherSignalsNorNotes(t *testing.T) {
	got := releaseWithTie(t, "w1:p3", false, envReturning(map[string]string{"HERDR_PANE_ID": "w1:p9"}, nil), herdr.PaneIDFromEnv)
	if len(got.signals) != 0 || got.envReads != 0 || strings.Contains(got.stderr, "not tied") {
		t.Fatalf("signals=%v stderr=%q", got.signals, got.stderr)
	}
}

func TestReleaseTieReadsOnlyTheActiveBackendVariable(t *testing.T) {
	got := releaseWithTie(t, "w1:p3", true, envReturning(map[string]string{"HERDR_PANE_ID": "w1:p3"}, nil), nil)
	if len(got.signals) != 0 || len(got.client.closed) != 1 || !strings.Contains(got.stderr, "not tied") {
		t.Fatalf("zellij backend: signals=%v closed=%v stderr=%q", got.signals, got.client.closed, got.stderr)
	}
	got = releaseWithTie(t, "terminal_3", true, envReturning(map[string]string{"ZELLIJ_PANE_ID": "3"}, nil), herdr.PaneIDFromEnv)
	if len(got.signals) != 0 || len(got.client.closed) != 1 || !strings.Contains(got.stderr, "not tied") {
		t.Fatalf("herdr backend: signals=%v closed=%v stderr=%q", got.signals, got.client.closed, got.stderr)
	}
}

func TestReleaseScrubsRunFilePaneIDInUntiedReason(t *testing.T) {
	got := releaseWithTie(t, hostilePaneID, true, envReturning(map[string]string{"ZELLIJ_PANE_ID": "4"}, nil), nil)
	requireNoControlBytes(t, got.stderr)
	shown := term.ScrubName(hostilePaneID)
	if want := "closed pane " + shown + " directly (wrapper pid 4242 is not tied to pane " + shown + ")\n"; len(got.signals) != 0 || got.stderr != want {
		t.Fatalf("signals=%v stderr=%q, want %q", got.signals, got.stderr, want)
	}
	if len(got.client.closed) != 1 || got.client.closed[0][0] != hostilePaneID {
		t.Fatalf("closed=%q, want the raw pane id", got.client.closed)
	}
}

// releaseHostile releases a run whose run file names hostilePaneID, against client,
// and returns stderr; the release itself must still succeed.
func releaseHostile(t *testing.T, client *lifecycleFakeZellij) string {
	t.Helper()
	opts, state := lifecycleOptions(t)
	const runID = "tevel-release"
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": hostilePaneID, "spawn": "spawn-9"})
	lifecycleFakeClient(t, client)
	var out, errOut bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errOut.String())
	}
	requireNoControlBytes(t, errOut.String()+out.String())
	return errOut.String()
}

func TestReleaseScrubsRunFilePaneIDWhenNotAWorkerPane(t *testing.T) {
	client := &lifecycleFakeZellij{snapshot: lifecyclePaneSnapshot(hostilePaneID, "Agentic", false)}
	stderr := releaseHostile(t, client)
	if want := "pane " + term.ScrubName(hostilePaneID) + " is not a worker pane in the bound session; leaving it open\n"; stderr != want {
		t.Fatalf("stderr=%q, want %q", stderr, want)
	}
	if len(client.closed) != 0 {
		t.Fatalf("closed=%q, want the pane left open", client.closed)
	}
}

func TestReleaseScrubsRunFilePaneIDWhenClosePaneFails(t *testing.T) {
	client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot(hostilePaneID), closeErr: errors.New("boom")}
	stderr := releaseHostile(t, client)
	if want := "could not close pane " + term.ScrubName(hostilePaneID) + ": boom\n"; stderr != want {
		t.Fatalf("stderr=%q, want %q", stderr, want)
	}
	if len(client.closed) != 1 || client.closed[0][0] != hostilePaneID {
		t.Fatalf("closed=%q, want the raw pane id", client.closed)
	}
}

func TestReleaseScrubsRunFilePaneIDWhenClosedDirectly(t *testing.T) {
	client := &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot(hostilePaneID)}
	stderr := releaseHostile(t, client)
	if want := "closed pane " + term.ScrubName(hostilePaneID) + " directly ("; !strings.HasPrefix(stderr, want) {
		t.Fatalf("stderr=%q, want prefix %q", stderr, want)
	}
	if len(client.closed) != 1 || client.closed[0][0] != hostilePaneID {
		t.Fatalf("closed=%q, want the raw pane id", client.closed)
	}
}
