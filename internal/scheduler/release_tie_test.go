package scheduler

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
)

// envNamedMux is a Client whose PaneIDFromEnv names lcPaneID for any
// non-nil environment: the "active backend" of the default-tie test. It
// tests non-nil, not non-empty, because ReadProcEnviron returns only the
// tie keys and the test process's own environment may hold none of them; a
// failed read yields nil, so the default tie still fails closed.
type envNamedMux struct{ multiplexer.Client }

func (envNamedMux) PaneIDFromEnv(env map[string]string) string {
	if env != nil {
		return lcPaneID
	}
	return ""
}

// unnamingMux's backend never names a pane from an environment.
type unnamingMux struct{ multiplexer.Client }

func (unnamingMux) PaneIDFromEnv(map[string]string) string { return "" }

// otherPaneMux's backend always names a pane other than lcPaneID.
type otherPaneMux struct{ multiplexer.Client }

func (otherPaneMux) PaneIDFromEnv(map[string]string) string { return lcPaneID + "-other" }

// tieRun is a run bound to lcPaneID with the given recorded wrapper pid.
func tieRun(pid int64) model.RunState {
	pane := lcPaneID
	return model.RunState{RunID: lcRunID, PaneID: &pane, WorkerPID: &pid}
}

func tieScheduler(t *testing.T) (*Scheduler, *killRecorder, multiplexer.Snapshot) {
	t.Helper()
	s, _, _, _ := newLifecycleScheduler(t, beads.NewFake())
	snap := lifecycleAttachPane(t, s, lcPaneID, "worker")
	k := &killRecorder{}
	s.OpenProcess = terminate.KillOpener(k.kill)
	return s, k, snap
}

func releasedDetails(report TickReport) []string {
	var out []string
	for _, a := range report.Actions {
		if a.Kind == "pane-released" {
			out = append(out, a.Detail)
		}
	}
	return out
}

func TestCloseRunPaneUntiedPidIsNotSignalled(t *testing.T) {
	s, k, snap := tieScheduler(t)
	var gotPID int64
	var gotPane string
	s.Tied = func(pid int64, paneID string) bool { gotPID, gotPane = pid, paneID; return false }
	report := &TickReport{}

	if s.closeRunPane(tieRun(4242), snap, lcWorkerTabs(), nil, report) {
		t.Error("closeRunPane = true, want false for an untied pid")
	}
	if len(k.pids) != 0 {
		t.Errorf("kills = %v, want none", k.pids)
	}
	if !lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("pane still present, want the ClosePane fallback to have closed it")
	}
	if gotPID != 4242 || gotPane != lcPaneID {
		t.Errorf("predicate saw (%d, %q), want (4242, %q)", gotPID, gotPane, lcPaneID)
	}
	d := releasedDetails(*report)
	want := "wrapper pid 4242 is not tied to pane " + lcPaneID
	if len(d) != 1 || !strings.Contains(d[0], want) {
		t.Errorf("pane-released details = %q, want one containing %q", d, want)
	}
}

func TestCloseRunPaneTiedPidIsSignalled(t *testing.T) {
	s, k, snap := tieScheduler(t)
	s.Tied = func(int64, string) bool { return true }

	if !s.closeRunPane(tieRun(4242), snap, lcWorkerTabs(), nil, &TickReport{}) {
		t.Error("closeRunPane = false, want true when SIGTERM was delivered")
	}
	if len(k.pids) != 1 || k.pids[0] != 4242 {
		t.Errorf("kills = %v, want [4242]", k.pids)
	}
}

func TestCloseRunPaneDefaultTieOfAGonePidFailsClosed(t *testing.T) {
	s, k, snap := tieScheduler(t)
	s.Tied = nil
	report := &TickReport{}

	if s.closeRunPane(tieRun(1<<30), snap, lcWorkerTabs(), nil, report) {
		t.Error("closeRunPane = true, want false")
	}
	if len(k.pids) != 0 {
		t.Errorf("kills = %v, want none for a pid whose environ cannot be read", k.pids)
	}
	d := releasedDetails(*report)
	want := fmt.Sprintf("wrapper %d is already gone", 1<<30)
	if len(d) != 1 || !strings.Contains(d[0], want) {
		t.Errorf("pane-released details = %q, want one containing %q", d, want)
	}
}

func TestCloseRunPaneDefaultTieReadableButUnnamedFailsClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the production tie reads /proc/<pid>/environ")
	}
	for _, tc := range []struct {
		name string
		wrap func(multiplexer.Client) multiplexer.Client
	}{
		{"names nothing", func(c multiplexer.Client) multiplexer.Client { return unnamingMux{c} }},
		{"names another pane", func(c multiplexer.Client) multiplexer.Client { return otherPaneMux{c} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, k, snap := tieScheduler(t)
			s.Tied = nil
			s.Mux = tc.wrap(s.Mux)
			pid := os.Getpid()
			report := &TickReport{}

			if s.closeRunPane(tieRun(int64(pid)), snap, lcWorkerTabs(), nil, report) {
				t.Error("closeRunPane = true, want false")
			}
			if len(k.pids) != 0 {
				t.Errorf("kills = %v, want none", k.pids)
			}
			if !lifecyclePaneGone(t, s, lcPaneID) {
				t.Error("pane still present, want the ClosePane fallback to have closed it")
			}
			d := releasedDetails(*report)
			want := fmt.Sprintf("wrapper pid %d is not tied to pane %s", pid, lcPaneID)
			if len(d) != 1 || !strings.Contains(d[0], want) {
				t.Errorf("pane-released details = %q, want one containing %q", d, want)
			}
		})
	}
}

func TestCloseRunPaneDefaultTieUsesTheActiveBackend(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the production tie reads /proc/<pid>/environ")
	}
	s, k, snap := tieScheduler(t)
	s.Tied = nil
	s.Mux = envNamedMux{s.Mux}
	pid := os.Getpid()

	// k is a recorder: nothing here reaches syscall.Kill.
	if !s.closeRunPane(tieRun(int64(pid)), snap, lcWorkerTabs(), nil, &TickReport{}) {
		t.Error("closeRunPane = false, want true when the active backend ties the pid")
	}
	if len(k.pids) != 1 || k.pids[0] != pid {
		t.Errorf("kills = %v, want [%d]", k.pids, pid)
	}
}

func TestReapUntiedWrapperStillArchivesViaTheFallback(t *testing.T) {
	s, st, k := reapFixture(t, attachWorker)
	s.Tied = func(int64, string) bool { return false }
	board, _ := st.LoadBoard()
	snap, _ := s.Mux.Snapshot()
	report := &TickReport{}

	if err := s.reap(board, snap, lcWorkerTabs(), nil, report); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if len(k.pids) != 0 {
		t.Errorf("kills = %v, want none", k.pids)
	}
	if !lifecyclePaneGone(t, s, lcPaneID) {
		t.Error("pane still present, want the fallback close")
	}
	if lifecycleRunDirExists(t, s.Config, lcRunID) {
		t.Error("the run was not archived")
	}
	if d := releasedDetails(*report); len(d) != 1 || !strings.Contains(d[0], "is not tied") {
		t.Errorf("pane-released details = %q, want the not-tied fallback", d)
	}
}
