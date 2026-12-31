package headless

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// newClient is a client over a temp state dir whose panes are all closed when the test ends.
func newClient(t *testing.T) *Client {
	t.Helper()
	c := NewClient(t.TempDir(), "")
	t.Cleanup(func() {
		s, err := c.load()
		if err != nil {
			return
		}
		for _, p := range s.Panes {
			_ = c.ClosePane(p.ID, "")
		}
	})
	return c
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func spawn(t *testing.T, c *Client, script string) string {
	t.Helper()
	tab, err := c.NewTab("", "fleet-slaves", "")
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.NewPane(tab, "bead-1", []string{"sh", "-c", script}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func screenHas(c *Client, id, want string) func() bool {
	return func() bool {
		got, err := c.DumpScreen(id)
		return err == nil && strings.Contains(got, want)
	}
}

func listed(t *testing.T, c *Client, id string) bool {
	t.Helper()
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	_, ok := snap.Pane(id)
	return ok
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Native macOS limits/pressure and `tmux` / `headless` multiplexers
func TestHeadlessPaneRunsDetachedAndIsTrackedAcrossClients(t *testing.T) {
	c := newClient(t)
	id := spawn(t, c, `echo "I am $LOTAN_HEADLESS_PANE_ID"; sleep 60`)

	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pane, ok := snap.Pane(id)
	if !ok || pane.Title != "bead-1" || pane.TabName != "fleet-slaves" || !pane.IsWorkerCandidate {
		t.Fatalf("pane = %+v, %v", pane, ok)
	}
	if tab, ok := snap.Tab(pane.TabID); !ok || tab.Name != "fleet-slaves" {
		t.Errorf("tab = %+v, %v", tab, ok)
	}
	eventually(t, "the pane's output", screenHas(c, id, "I am "+id))

	info, err := os.Stat(filepath.Join(c.stateDir, "headless", "panes.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("panes.json mode = %v, want 0600", info.Mode().Perm())
	}

	// A restarted scheduler builds a new client over the same state directory.
	again, err := NewClient(c.stateDir, "").Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.Pane(id); !ok {
		t.Error("a second client over the same state dir does not see the pane")
	}
	env := map[string]string{EnvPaneID: id, EnvStateDir: c.stateDir}
	if got := c.PaneIDFromEnv(env); got != id {
		t.Errorf("PaneIDFromEnv = %q, want %q", got, id)
	}
	env[EnvStateDir] = "/elsewhere"
	if got := c.PaneIDFromEnv(env); got != "" {
		t.Errorf("PaneIDFromEnv of another state dir = %q, want empty", got)
	}
	// The legacy SHACHAR_* spellings are not read.
	legacy := map[string]string{"SHACHAR_HEADLESS_PANE_ID": id, "SHACHAR_HEADLESS_STATE_DIR": c.stateDir}
	if got := c.PaneIDFromEnv(legacy); got != "" {
		t.Errorf("PaneIDFromEnv of a legacy SHACHAR_* pair = %q, want empty", got)
	}
}

func TestHeadlessSnapshotDropsAPaneWhoseProcessExited(t *testing.T) {
	c := newClient(t)
	id := spawn(t, c, `echo done`)
	eventually(t, "the pane to leave the snapshot", func() bool { return !listed(t, c, id) })
	if got, err := c.DumpScreen(id); err != nil || got != "" {
		t.Errorf("DumpScreen of a dropped pane = %q, %v; want empty and no error", got, err)
	}
	if err := c.WriteChars(id, "x"); err == nil {
		t.Error("WriteChars into a dropped pane succeeded")
	}
}

func TestHeadlessWriteCharsReachesThePaneStdin(t *testing.T) {
	c := newClient(t)
	id := spawn(t, c, `read line; echo "got:$line"; sleep 60`)
	if err := c.WriteChars(id, "hello world"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pane to echo its input", screenHas(c, id, "got:hello world"))
}

func TestHeadlessClosePaneTerminatesTheProcessGroup(t *testing.T) {
	c := newClient(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	id := spawn(t, c, `sleep 60 & echo $! > `+pidFile+`; wait`)
	eventually(t, "the grandchild to start", func() bool {
		b, err := os.ReadFile(pidFile)
		return err == nil && strings.TrimSpace(string(b)) != ""
	})

	if err := c.ClosePane(id, ""); err != nil {
		t.Fatal(err)
	}
	if listed(t, c, id) {
		t.Error("a closed pane is still in the snapshot")
	}
	b, _ := os.ReadFile(pidFile)
	var grandchild int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &grandchild); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the grandchild to die with its group", func() bool { return syscall.Kill(grandchild, 0) != nil || zombie(grandchild) })
	if err := c.ClosePane(id, ""); err != nil {
		t.Errorf("closing an already-closed pane = %v", err)
	}
}

func TestAliveTreatsAnUnreapedExitedProcessAsDead(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() })
	// Not waited on: the process exits and stays a zombie until Wait.
	eventually(t, "the exited, unreaped process to read as dead", func() bool { return !alive(pid) })
}

func TestHeadlessLogStaysBounded(t *testing.T) {
	c := newClient(t)
	id := spawn(t, c, `yes 0123456789abcdef | head -c 3000000; echo END; sleep 60`)
	// Read the log directly: DumpScreen trims it, and a trim racing the burst
	// can drop END.
	eventually(t, "the burst to finish", func() bool {
		got, err := readTail(c.logPath(id), DumpTail)
		return err == nil && strings.HasSuffix(got, "END\n")
	})
	if _, err := c.Snapshot(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(c.logPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > LogCap {
		t.Errorf("log is %d bytes after a Snapshot, want at most %d", info.Size(), LogCap)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %v, want 0600", info.Mode().Perm())
	}
	got, err := c.DumpScreen(id)
	if err != nil || len(got) > DumpTail || !strings.HasSuffix(got, "END\n") {
		t.Errorf("DumpScreen = %d bytes ending %q, %v; want at most %d bytes ending in the newest output", len(got), got[max(0, len(got)-8):], err, DumpTail)
	}
}

func TestHeadlessHomePaneIsTheSchedulerItself(t *testing.T) {
	c := newClient(t)
	if !c.Inside() || c.RequireInside() != nil {
		t.Fatal("headless is not always inside")
	}
	home, err := c.HomePaneID()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RenameHome(home, "fleet"); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := snap.Pane(home); !ok || p.HomeName != "fleet" {
		t.Errorf("home pane = %+v, %v; want home name fleet", p, ok)
	}
	if snap, err := NewClient(t.TempDir(), "repo").Snapshot(); err != nil {
		t.Fatal(err)
	} else if p, _ := snap.Pane(HomePaneID); p.HomeName != "repo" {
		t.Errorf("home name before any rename = %q, want the name NewClient was given", p.HomeName)
	}
	if err := c.RenameHome("p9", "x"); err == nil {
		t.Error("RenameHome accepted a pane that is not home")
	}
	if err := c.ClosePane(home, ""); err == nil {
		t.Error("ClosePane closed the scheduler's own pane")
	}
	if err := c.WriteChars(home, "x"); err == nil {
		t.Error("WriteChars typed into the home pane")
	}
	if got, err := c.DumpScreen(home); err != nil || got != "" {
		t.Errorf("DumpScreen(home) = %q, %v", got, err)
	}
}

func TestHeadlessNewPaneRefusesWhatCannotRun(t *testing.T) {
	c := newClient(t)
	tab, err := c.NewTab("", "w", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewPane("t99", "n", []string{"sh"}, "", true); err == nil {
		t.Error("NewPane into an unknown tab succeeded")
	}
	if _, err := c.NewPane(tab, "n", []string{"/no/such/program"}, "", true); err == nil {
		t.Error("NewPane of a missing program succeeded")
	}
	if _, err := c.NewPane(tab, "n", nil, "", true); err == nil {
		t.Error("NewPane with no command succeeded")
	}
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Panes) != 1 {
		t.Errorf("panes = %+v; a refused launch left a pane behind", snap.Panes)
	}
	entries, _ := os.ReadDir(filepath.Join(c.stateDir, "headless", "in"))
	if len(entries) != 0 {
		t.Errorf("a refused launch left %d stdin FIFOs behind", len(entries))
	}
}

func TestHeadlessRenamesPanesAndTabs(t *testing.T) {
	c := newClient(t)
	id := spawn(t, c, `sleep 60`)
	snap, _ := c.Snapshot()
	pane, _ := snap.Pane(id)
	if err := c.RenamePane(id, "bead-2"); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameTab(pane.TabID, "fleet-slaves!"); err != nil {
		t.Fatal(err)
	}
	snap, _ = c.Snapshot()
	if p, _ := snap.Pane(id); p.Title != "bead-2" || p.TabName != "fleet-slaves!" {
		t.Errorf("pane = %+v", p)
	}
	if err := c.RenamePane("p404", "x"); err == nil {
		t.Error("RenamePane of an unknown pane succeeded")
	}
}

func TestHeadlessLayoutIsOnePersistentUngroupedTab(t *testing.T) {
	c := newClient(t)
	want := multiplexer.Layout{Grouped: false, WorkersPerTab: 0, TabsCloseWithLastWorker: false, TypesLaunchIntoShell: false}
	if got := c.Layout(); got != want {
		t.Errorf("Layout = %+v, want %+v", got, want)
	}
	if _, err := c.NewGroup("g", "/"); err == nil {
		t.Error("NewGroup succeeded on an ungrouped layout")
	}
	if got, err := c.ServerInstance(true); err != nil || got != "" {
		t.Errorf("ServerInstance = %q, %v; want no instance", got, err)
	}
}
