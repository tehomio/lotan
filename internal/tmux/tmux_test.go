package tmux

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

const sep = "\x1f"

// row is one `list-panes -F` line as tmux prints it for a pane a Lotan
// scheduler marked (@lotan_fresh, @lotan_title).
func row(pane, window, windowName, index, active, sessionID, sessionName, fresh, title, ownTitle string) string {
	return strings.Join([]string{pane, window, windowName, index, active, sessionID, sessionName, fresh, title, "", "", ownTitle}, sep) + "\n"
}

// legacyRow is row for a pane a pre-Lotan scheduler marked (@shachar_fresh, @shachar_title).
func legacyRow(pane, window, windowName, index, active, sessionID, sessionName, fresh, title, ownTitle string) string {
	return strings.Join([]string{pane, window, windowName, index, active, sessionID, sessionName, "", "", fresh, title, ownTitle}, sep) + "\n"
}

func insideEnv() map[string]string {
	return map[string]string{EnvInside: "/tmp/tmux-1000/default,4242,0", EnvPane: "%1"}
}

func newClient(r *process.RecordingRunner, session string, env map[string]string) *CLI {
	return NewCLI(r, session, env, 2)
}

func TestTmuxSnapshotScopesToTheHomeSession(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"},
		row("%1", "@1", "fleet", "0", "1", "$1", "main", "", "", "host")+
			row("%2", "@2", "fleet-slaves-1", "1", "0", "$1", "main", "1", "", "tail")+
			row("%3", "@2", "fleet-slaves-1", "1", "0", "$1", "main", "", "bead-a", "ignored")+
			row("%4", "@2", "fleet-slaves-1", "1", "0", "$1", "main", "", "", "vim ./x")+
			row("%9", "@7", "other", "0", "1", "$2", "elsewhere", "", "", "x"), 0)
	snap, err := newClient(r, "", insideEnv()).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Panes) != 4 || len(snap.Tabs) != 2 || len(snap.Groups) != 0 {
		t.Fatalf("snapshot = %+v, want 4 panes in 2 tabs of the home session, no groups", snap)
	}
	if _, found := snap.Pane("%9"); found {
		t.Error("a pane of another tmux session is in the snapshot")
	}
	if p, _ := snap.Pane("%2"); p.IsWorkerCandidate {
		t.Error("the fresh root pane is a worker candidate")
	}
	if p, _ := snap.Pane("%3"); !p.IsWorkerCandidate || p.Title != "bead-a" || p.TabName != "fleet-slaves-1" || p.HomeName != "fleet-slaves-1" || p.TabID != "@2" {
		t.Errorf("worker pane = %+v", p)
	}
	if p, _ := snap.Pane("%4"); p.Title != "vim ./x" {
		t.Errorf("a pane with no shachar title reports the terminal title, got %q", p.Title)
	}
	if tab, _ := snap.Tab("@1"); !tab.Active || tab.Name != "fleet" || tab.Position != 0 {
		t.Errorf("home tab = %+v", tab)
	}
}

func TestTmuxSnapshotReadsEscapedSeparators(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"}, `%5\037@3\037w\0372\037\037$1\037s\037\037t\\u\037\037\037own`+"\n", 0)
	snap, err := newClient(r, "", nil).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := snap.Pane("%5"); !ok || p.Title != `t\u` || p.TabID != "@3" {
		t.Fatalf("pane = %+v, %v; want title %q in @3", p, ok, `t\u`)
	}
}

// TestTmuxSnapshotReadsLegacyShacharOptions pins the Expand dual-read: panes
// a pre-Lotan scheduler marked with @shachar_fresh / @shachar_title keep
// reading as a fresh root and a titled worker.
func TestTmuxSnapshotReadsLegacyShacharOptions(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"},
		legacyRow("%2", "@2", "fleet-slaves-1", "1", "0", "$1", "main", "1", "", "tail")+
			legacyRow("%3", "@2", "fleet-slaves-1", "1", "0", "$1", "main", "", "bead-old", "ignored"), 0)
	snap, err := newClient(r, "", nil).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := snap.Pane("%2"); p.IsWorkerCandidate {
		t.Error("a root pane marked @shachar_fresh is a worker candidate")
	}
	if p, _ := snap.Pane("%3"); !p.IsWorkerCandidate || p.Title != "bead-old" {
		t.Errorf("legacy worker pane = %+v, want the @shachar_title title", p)
	}
}

func TestTmuxSnapshotOfABoundSessionIgnoresTheHomeSession(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"},
		row("%1", "@1", "home", "0", "1", "$1", "main", "", "", "")+row("%9", "@7", "w", "0", "1", "$2", "fleet-b", "", "t", ""), 0)
	snap, err := newClient(r, "fleet-b", insideEnv()).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Panes) != 1 || snap.Panes[0].PaneID != "%9" {
		t.Fatalf("panes = %+v, want only the bound session's %%9", snap.Panes)
	}
}

func TestTmuxSnapshotRefusesAnUnreadableRow(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"}, "garbage\n", 0)
	if _, err := newClient(r, "", nil).Snapshot(); err == nil {
		t.Fatal("Snapshot accepted an unreadable row")
	}
}

func TestTmuxNewPaneClaimsTheFreshRootThenSplits(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "new-window"}, "@5 %9\n", 0)
	r.Register([]string{Bin, "split-window"}, "%10\n", 0)
	c := newClient(r, "", insideEnv())

	tab, err := c.NewTab("", "fleet-slaves-1", "/repo")
	if err != nil || tab != "@5" {
		t.Fatalf("NewTab = %q, %v; want @5", tab, err)
	}
	if got := r.CallsMatching(Bin, "set-option", "-p", "-t", "%9", optFresh, "1"); len(got) != 1 {
		t.Errorf("the placeholder root was not marked fresh: %q", r.Calls)
	}

	r.Register([]string{Bin, "list-panes", "-t", "@5"}, row("%9", "@5", "fleet-slaves-1", "1", "0", "$1", "main", "1", "", "tail"), 0)
	pane, err := c.NewPane(tab, "bead-a", []string{"/opt/my worker"}, "/repo/wt", true)
	if err != nil || pane != "%9" {
		t.Fatalf("NewPane into a fresh tab = %q, %v; want the root pane %%9", pane, err)
	}
	respawn := r.CallsMatching(Bin, "respawn-pane")
	if len(respawn) != 1 || !slices.Equal(respawn[0], []string{Bin, "respawn-pane", "-k", "-t", "%9", "-c", "/repo/wt", "env", "--", "/opt/my worker"}) {
		t.Errorf("respawn-pane calls = %q; a lone word must be wrapped so tmux does not shell-parse it", respawn)
	}
	if len(r.CallsMatching(Bin, "split-window")) != 0 {
		t.Error("a fresh root was split instead of claimed")
	}
	if len(r.CallsMatching(Bin, "set-option", "-p", "-u", "-t", "%9", optFresh)) != 1 ||
		len(r.CallsMatching(Bin, "set-option", "-p", "-u", "-t", "%9", legacyOptFresh)) != 1 {
		t.Error("the claimed root is still marked fresh under @lotan_fresh or @shachar_fresh")
	}
	if len(r.CallsMatching(Bin, "set-option", "-p", "-t", "%9", "--", optTitle, "bead-a")) != 1 {
		t.Error("the claimed root was not titled")
	}

	r.Register([]string{Bin, "list-panes", "-t", "@5"}, row("%9", "@5", "fleet-slaves-1", "1", "0", "$1", "main", "", "bead-a", ""), 0)
	pane, err = c.NewPane(tab, "bead-b", []string{"pi", "--flag", "x"}, "", false)
	if err != nil || pane != "%10" {
		t.Fatalf("NewPane into a used tab = %q, %v; want the split pane %%10", pane, err)
	}
	split := r.CallsMatching(Bin, "split-window")
	if len(split) != 1 || !slices.Equal(split[0], []string{Bin, "split-window", "-d", "-P", "-F", "#{pane_id}", "-t", "@5", "pi", "--flag", "x"}) {
		t.Errorf("split-window calls = %q; argv must be exec'd directly", split)
	}
	if len(r.CallsMatching(Bin, "set-option", "-p", "-t", "%10", "remain-on-exit", "on")) != 1 {
		t.Error("a pane that must outlive its command was not kept")
	}
}

func TestTmuxNewPaneKillsAWorkerItCouldNotTitle(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "split-window"}, "%10\n", 0)
	r.Register([]string{Bin, "set-option", "-p", "-t", "%10", "--", optTitle}, "", 1)
	c := newClient(r, "", insideEnv())
	if _, err := c.NewPane("@5", "bead", []string{"a", "b"}, "", true); err == nil {
		t.Fatal("NewPane succeeded though the pane could not be titled")
	}
	if len(r.CallsMatching(Bin, "kill-pane", "-t", "%10")) != 1 {
		t.Error("an untitled worker pane was left running")
	}
}

func TestTmuxRefusesIDsThatAreNotTmuxIDs(t *testing.T) {
	r := &process.RecordingRunner{}
	c := newClient(r, "", insideEnv())
	if _, err := c.NewPane("-t", "n", []string{"a", "b"}, "", true); err == nil {
		t.Error("NewPane accepted a non-window id")
	}
	if err := c.WriteChars("-t%1", "x"); err == nil {
		t.Error("WriteChars accepted a non-pane id")
	}
	if err := c.ClosePane("%1; x", ""); err == nil {
		t.Error("ClosePane accepted a non-pane id")
	}
	if _, err := c.NewPane("@1", "n", nil, "", true); err == nil {
		t.Error("NewPane accepted an empty argv")
	}
	if len(r.Calls) != 0 {
		t.Errorf("a refused call reached tmux: %q", r.Calls)
	}
}

func TestTmuxDumpScreen(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "capture-pane", "-p", "-t", "%3"}, "hello\nworld\n", 0)
	r.Responses = append(r.Responses, process.Response{
		Prefix: []string{Bin, "capture-pane", "-p", "-t", "%4"},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "can't find pane: %4\n"},
	}, process.Response{
		Prefix: []string{Bin, "capture-pane", "-p", "-t", "%5"},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "something else broke\n"},
	})
	c := newClient(r, "", nil)
	if got, err := c.DumpScreen("%3"); err != nil || got != "hello\nworld\n" {
		t.Errorf("DumpScreen(%%3) = %q, %v", got, err)
	}
	if got, err := c.DumpScreen("%4"); err != nil || got != "" {
		t.Errorf("DumpScreen of a gone pane = %q, %v; want empty and no error", got, err)
	}
	if _, err := c.DumpScreen("%5"); err == nil {
		t.Error("DumpScreen swallowed a real failure")
	}
}

func TestTmuxWriteCharsTypesLiterallyThenEnter(t *testing.T) {
	r := &process.RecordingRunner{}
	c := newClient(r, "", nil)
	if err := c.WriteChars("%3", "-C Enter"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{Bin, "send-keys", "-t", "%3", "-l", "--", "-C Enter"},
		{Bin, "send-keys", "-t", "%3", "Enter"},
	}
	if !slices.EqualFunc(r.Calls, want, slices.Equal) {
		t.Errorf("calls = %q, want %q", r.Calls, want)
	}
}

func TestTmuxClosePaneTreatsAGonePaneAsClosed(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Responses = append(r.Responses, process.Response{
		Prefix: []string{Bin, "kill-pane", "-t", "%4"},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "can't find pane: %4\n"},
	}, process.Response{
		Prefix: []string{Bin, "kill-pane", "-t", "%5"},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "permission denied\n"},
	})
	c := newClient(r, "", nil)
	if err := c.ClosePane("%3", "%1"); err != nil {
		t.Errorf("ClosePane = %v", err)
	}
	if err := c.ClosePane("%4", ""); err != nil {
		t.Errorf("ClosePane of a gone pane = %v", err)
	}
	if err := c.ClosePane("%5", ""); err == nil {
		t.Error("ClosePane swallowed a real failure")
	}
}

func TestTmuxIdentityComesFromTheEnvironment(t *testing.T) {
	c := newClient(&process.RecordingRunner{}, "", insideEnv())
	if !c.Inside() || c.RequireInside() != nil {
		t.Fatal("a client with $TMUX is not inside")
	}
	if id, err := c.HomePaneID(); err != nil || id != "%1" {
		t.Errorf("HomePaneID = %q, %v", id, err)
	}
	same := map[string]string{EnvInside: "/tmp/tmux-1000/default,999,3", EnvPane: "%8"}
	if got := c.PaneIDFromEnv(same); got != "%8" {
		t.Errorf("PaneIDFromEnv(same server) = %q", got)
	}
	other := map[string]string{EnvInside: "/tmp/tmux-1000/other,999,3", EnvPane: "%8"}
	if got := c.PaneIDFromEnv(other); got != "" {
		t.Errorf("PaneIDFromEnv(another server) = %q, want empty", got)
	}
	outside := newClient(&process.RecordingRunner{}, "", nil)
	if outside.Inside() || outside.RequireInside() == nil {
		t.Error("a client without $TMUX is inside")
	}
	if _, err := outside.HomePaneID(); err == nil {
		t.Error("HomePaneID succeeded outside tmux")
	}
	if got := Endpoint(insideEnv()); got != "tmux:/tmp/tmux-1000/default" {
		t.Errorf("Endpoint = %q", got)
	}
}

func TestTmuxLayoutIsUngroupedAndTabsCloseWithTheirLastWorker(t *testing.T) {
	c := NewCLI(&process.RecordingRunner{}, "", nil, 3)
	want := multiplexer.Layout{Grouped: false, WorkersPerTab: 3, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: false}
	if got := c.Layout(); got != want {
		t.Errorf("Layout = %+v, want %+v", got, want)
	}
	if _, err := c.NewGroup("g", "/"); err == nil {
		t.Error("NewGroup succeeded on an ungrouped layout")
	}
}

func TestTmuxRenameHomeRenamesTheHomeWindowAndRefusesAForeignPane(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "list-panes", "-a"}, row("%1", "@1", "old", "0", "1", "$1", "main", "", "", ""), 0)
	c := newClient(r, "", insideEnv())
	if err := c.RenameHome("%1", "fleet"); err != nil {
		t.Fatal(err)
	}
	if len(r.CallsMatching(Bin, "rename-window", "-t", "@1", "--", "fleet")) != 1 {
		t.Errorf("calls = %q", r.Calls)
	}
	if err := c.RenameHome("%77", "fleet"); err == nil {
		t.Error("RenameHome accepted a pane outside the session")
	}
}

func TestTmuxNewTabInABoundSession(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "new-window"}, "@5 %9\n", 0)
	c := newClient(r, "fleet-b", nil)
	if _, err := c.NewTab("", "w", ""); err != nil {
		t.Fatal(err)
	}
	got := r.CallsMatching(Bin, "new-window")
	if len(got) != 1 || !slices.Contains(got[0], "=fleet-b:") {
		t.Errorf("new-window = %q, want the bound session as an exact target", got)
	}
}
