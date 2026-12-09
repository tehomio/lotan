package main

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
)

// A multiplexer that cannot even be constructed (an unknown --multiplexer, say)
// must not stop the release: the pane is reported as unchecked, nothing is
// signalled, and the run is still released and archived.
func TestReleaseReportsAnUnbuildableMultiplexerAndStillReleases(t *testing.T) {
	opts, state := lifecycleOptions(t)
	const runID = "tevel-release"
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "w1:p3", "spawn": "spawn-9"})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
	old := newLifecycleMux
	var gotFlag string
	newLifecycleMux = func(_ config.Config, flag, _ string) (lifecycleMux, error) {
		gotFlag = flag
		return nil, errors.New("unknown multiplexer backend")
	}
	t.Cleanup(func() { newLifecycleMux = old })
	oldOpen := lifecycleOpenProcess
	var signals []int
	lifecycleOpenProcess = terminate.KillOpener(func(pid int, _ syscall.Signal) error { signals = append(signals, pid); return nil })
	t.Cleanup(func() { lifecycleOpenProcess = oldOpen })
	opts.multiplexer = "bogus"

	var out, stderr bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &stderr); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), stderr.String())
	}
	if gotFlag != "bogus" {
		t.Fatalf("newLifecycleMux flag = %q, want the --multiplexer value", gotFlag)
	}
	if want := "could not check pane w1:p3: unknown multiplexer backend\n"; !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr=%q, want %q", stderr.String(), want)
	}
	if len(signals) != 0 {
		t.Fatalf("signals=%v, want none when the pane could not be checked", signals)
	}
	if !strings.Contains(out.String(), "released "+runID) {
		t.Fatalf("stdout=%q, want the release confirmation", out.String())
	}
}

// herdr pane ids carry a workspace prefix and a colon (w1:p3). Release must
// match, signal and close them exactly as it does a zellij terminal_N id.
func TestReleaseHandlesHerdrShapedPaneIDs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withWorker  bool
		wantSignals []int
		wantClosed  [][2]string
	}{
		{name: "live wrapper receives SIGTERM", withWorker: true, wantSignals: []int{4242}},
		{name: "no wrapper closes the pane", wantClosed: [][2]string{{"w1:p3", "w1:p1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			const runID = "tevel-release"
			lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "w1:p3", "spawn": "spawn-9"})
			if tc.withWorker {
				lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
			}
			client := &lifecycleFakeZellij{
				snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{
					{PaneID: "w1:p1", TabID: "w1:t1", TabName: "Agentic"},
					{PaneID: "w1:p3", TabID: "w1:t2", TabName: "Agentic-slaves-1", IsWorkerCandidate: true},
				}},
				home:   "w1:p1",
				paneOf: herdr.PaneIDFromEnv,
			}
			lifecycleFakeClient(t, client)
			lifecycleTiePID(t, map[string]string{"HERDR_PANE_ID": "w1:p3"})
			oldOpen := lifecycleOpenProcess
			var signals []int
			lifecycleOpenProcess = terminate.KillOpener(func(pid int, _ syscall.Signal) error { signals = append(signals, pid); return nil })
			t.Cleanup(func() { lifecycleOpenProcess = oldOpen })

			var out, stderr bytes.Buffer
			if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &stderr); got != exitOK {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), stderr.String())
			}
			if !slices.Equal(signals, tc.wantSignals) || !slices.Equal(client.closed, tc.wantClosed) {
				t.Fatalf("signals=%v closed=%v stderr=%q", signals, client.closed, stderr.String())
			}
			if strings.Contains(stderr.String(), "could not") {
				t.Fatalf("stderr=%q, want no check/close failure", stderr.String())
			}
		})
	}
}
