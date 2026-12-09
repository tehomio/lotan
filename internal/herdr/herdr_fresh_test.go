package herdr

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

var freshEnv = map[string]string{}

const (
	rootLabelless = `{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1","label":null}`
	rootLabelled  = `{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1","label":"someone"}`
	siblingPane   = `{"pane_id":"w1:p5","tab_id":"w1:t2","workspace_id":"w1","label":"busy"}`
)

func paneList(panes ...string) string {
	return `{"result":{"type":"pane_list","panes":[` + strings.Join(panes, ",") + `]}}`
}

// freshRunner scripts the creates, the w1 lists and a pane list holding panes.
func freshRunner(t *testing.T, session string, panes ...string) *process.RecordingRunner {
	t.Helper()
	r := &process.RecordingRunner{}
	scriptSnapshot(t, r, session)
	r.Register(prefix(session, "tab", "create"), fixture(t, "tab_create.json"), 0)
	r.Register(prefix(session, "workspace", "create"), fixture(t, "workspace_create.json"), 0)
	r.Register(prefix(session, "pane", "split"), fixture(t, "pane_split.json"), 0)
	r.Register(prefix(session, "pane", "list", "--workspace", "w1"), paneList(panes...), 0)
	return r
}

// recordFromA has CLI A create tab w1:t2 (root w1:p2) in a new state dir.
func recordFromA(t *testing.T, session string) string {
	t.Helper()
	dir := t.TempDir()
	r := freshRunner(t, session)
	a := NewCLIWithState(r, session, freshEnv, 2, dir)
	if _, err := a.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func storedRoots(t *testing.T, dir string) []freshRoot {
	t.Helper()
	roots, err := newFreshStore(dir).read()
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

func callsNaming(r *process.RecordingRunner, verb, pane string) [][]string {
	var out [][]string
	for _, c := range r.Calls {
		if slices.Contains(c, verb) && slices.Contains(c, pane) {
			out = append(out, c)
		}
	}
	return out
}

func TestFreshRestartClaim(t *testing.T) {
	dir := recordFromA(t, "s")
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := b.Snapshot(); err != nil { // learns the tab's workspace
		t.Fatal(err)
	}
	r.Calls = nil
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p2" {
		t.Fatalf("NewPane = %q, %v", pane, err)
	}
	assertCalls(t, r, [][]string{
		prefix("s", "pane", "list", "--workspace", "w1"),
		prefix("s", "pane", "rename", "w1:p2", "x"),
		prefix("s", "pane", "run", "w1:p2", "cd '/wt' && exec 'x'"),
	})
	if got := storedRoots(t, dir); len(got) != 0 {
		t.Fatalf("record left behind: %v", got)
	}
}

func TestFreshRestartClaimResolvesTheWorkspaceWithoutAPriorSnapshot(t *testing.T) {
	dir := recordFromA(t, "s")
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p2" {
		t.Fatalf("NewPane = %q, %v", pane, err)
	}
	if len(r.CallsMatching(Bin, "--session", "s", "pane", "split")) != 0 {
		t.Fatalf("split issued: %q", r.Calls)
	}
}

func TestFreshStaleRecordIsDroppedAndSplit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		panes []string
	}{
		{"labelled", []string{rootLabelled, siblingPane}},
		{"absent", []string{siblingPane}},
		{"other tab", []string{`{"pane_id":"w1:p2","tab_id":"w1:t7","workspace_id":"w1","label":null}`, siblingPane}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordFromA(t, "s")
			r := freshRunner(t, "s", tc.panes...)
			b := NewCLIWithState(r, "s", freshEnv, 2, dir)
			pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
			if err != nil || pane != "w1:p3" {
				t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
			}
			for _, verb := range []string{"rename", "run", "close"} {
				if got := callsNaming(r, verb, "w1:p2"); len(got) != 0 {
					t.Fatalf("w1:p2 was touched: %q", got)
				}
			}
			if len(r.CallsMatching(Bin, "--session", "s", "pane", "split")) != 1 {
				t.Fatalf("want one split: %q", r.Calls)
			}
			if got := storedRoots(t, dir); len(got) != 0 {
				t.Fatalf("stale record kept: %v", got)
			}
		})
	}
}

func TestFreshRecordFromAnotherServerIsNeverClaimed(t *testing.T) {
	dir := recordFromA(t, "s")
	r := freshRunner(t, "other", rootLabelless)
	b := NewCLIWithState(r, "other", freshEnv, 2, dir)
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want a split", pane, err)
	}
	if got := callsNaming(r, "run", "w1:p2"); len(got) != 0 {
		t.Fatalf("typed into the other server's pane: %q", got)
	}
	if got := storedRoots(t, dir); len(got) != 1 || got[0].Server != "session:s" {
		t.Fatalf("A's record changed: %v", got)
	}
	// Without a session the key is the socket path.
	if got := NewCLIWithState(r, "", map[string]string{EnvSocketPath: "/run/h.sock"}, 2, "").serverKey(); got != "socket:/run/h.sock" {
		t.Fatalf("serverKey = %q", got)
	}
}

func TestFreshWorkspaceMismatchDropsTheRecordWithoutAList(t *testing.T) {
	dir := t.TempDir()
	ra := freshRunner(t, "s")
	// A records the tab under workspace w9; herdr lists it in w1.
	if _, err := NewCLIWithState(ra, "s", freshEnv, 2, dir).NewTab("w9", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := b.Snapshot(); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want a split", pane, err)
	}
	// The only pane list is split's own (it names the target); none preceded it.
	if len(r.Calls) < 2 || !slices.Contains(r.Calls[0], "list") || !slices.Contains(r.Calls[1], "split") {
		t.Fatalf("calls = %q, want one list then split first", r.Calls)
	}
	if len(r.CallsMatching(Bin, "--session", "s", "pane", "list")) != 1 {
		t.Fatalf("calls = %q, want exactly one pane list", r.Calls)
	}
	if got := storedRoots(t, dir); len(got) != 0 {
		t.Fatalf("record kept: %v", got)
	}
}

func TestFreshInProcessClaimKeepsTheArgvAndRemovesTheRecord(t *testing.T) {
	dir := t.TempDir()
	r := freshRunner(t, "s", rootLabelless)
	c := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	if got := storedRoots(t, dir); len(got) != 1 || got[0].PaneID != "w1:p2" {
		t.Fatalf("not persisted: %v", got)
	}
	r.Calls = nil
	if _, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r, [][]string{
		prefix("s", "pane", "rename", "w1:p2", "x"),
		prefix("s", "pane", "run", "w1:p2", "cd '/wt' && exec 'x'"),
	})
	if got := storedRoots(t, dir); len(got) != 0 {
		t.Fatalf("record kept: %v", got)
	}
}

// A second process sharing the state dir (a one-shot `shachar tick`, which
// takes no loop.lock) claims the persisted record between the loop's NewTab
// and its NewPane. The loop must then split rather than type a second launch
// line into the pane the other process already started a worker in.
func TestFreshInProcessClaimLostToAnotherProcessSplits(t *testing.T) {
	dir := t.TempDir()
	r := freshRunner(t, "s", rootLabelless)
	loop := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := loop.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	tickRunner := freshRunner(t, "s", rootLabelless)
	tick := NewCLIWithState(tickRunner, "s", freshEnv, 2, dir)
	if pane, err := tick.NewPane("w1:t2", "y", []string{"y"}, "/wt", true); err != nil || pane != "w1:p2" {
		t.Fatalf("tick NewPane = %q, %v, want the root claimed", pane, err)
	}
	r.Calls = nil
	pane, err := loop.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("loop NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, r, "w1:p2")
	if len(r.CallsMatching(Bin, "--session", "s", "pane", "split")) != 1 {
		t.Fatalf("want one split: %q", r.Calls)
	}
}

// An on-disk record naming a different root pane than the in-memory one means
// the tab's record was rewritten elsewhere; the in-memory claim is stale, so
// the loop splits and leaves that record for its owner.
func TestFreshInProcessClaimWithADifferentDiskRecordSplits(t *testing.T) {
	dir := t.TempDir()
	r := freshRunner(t, "s", rootLabelless)
	c := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	other := freshRoot{Server: c.serverKey(), WorkspaceID: "w1", TabID: "w1:t2", PaneID: "w1:p9", CreatedAt: time.Now().Unix()}
	if err := newFreshStore(dir).update(func(roots []freshRoot) ([]freshRoot, bool, error) {
		return upsertFreshRoot(roots, other), true, nil
	}); err != nil {
		t.Fatal(err)
	}
	r.Calls = nil
	pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, r, "w1:p2")
	untouched(t, r, "w1:p9")
	if got := storedRoots(t, dir); len(got) != 1 || got[0] != other {
		t.Fatalf("stored = %v, want only %v", got, other)
	}
}

// breakState replaces the state file with a directory, which load refuses.
func breakState(t *testing.T, dir string) func() {
	t.Helper()
	p := filepath.Join(dir, FreshStateFilename)
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFreshStoreFailureOnClaimTypesNothing(t *testing.T) {
	t.Run("in-memory record survives and claims later", func(t *testing.T) {
		dir := t.TempDir()
		r := freshRunner(t, "s", rootLabelless)
		c := NewCLIWithState(r, "s", freshEnv, 2, dir)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		// The record is kept aside and put back on recovery: the disk record
		// is what an in-memory claim is checked against.
		saved, err := os.ReadFile(filepath.Join(dir, FreshStateFilename))
		if err != nil {
			t.Fatal(err)
		}
		restore := breakState(t, dir)
		r.Calls = nil
		_, err = c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
		assertHerdr(t, err, "")
		for _, verb := range []string{"rename", "run", "split"} {
			if got := r.CallsMatching(Bin, "--session", "s", "pane", verb); len(got) != 0 {
				t.Fatalf("%s issued: %q", verb, got)
			}
		}
		restore()
		if err := os.WriteFile(filepath.Join(dir, FreshStateFilename), saved, 0o644); err != nil {
			t.Fatal(err)
		}
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
		if err != nil || pane != "w1:p2" {
			t.Fatalf("later NewPane = %q, %v, want the root claimed", pane, err)
		}
	})
	t.Run("persisted record", func(t *testing.T) {
		dir := recordFromA(t, "s")
		r := freshRunner(t, "s", rootLabelless)
		b := NewCLIWithState(r, "s", freshEnv, 2, dir)
		if _, err := b.Snapshot(); err != nil {
			t.Fatal(err)
		}
		breakState(t, dir)
		r.Calls = nil
		_, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
		assertHerdr(t, err, "")
		if len(r.Calls) != 0 {
			t.Fatalf("calls after a store failure: %q", r.Calls)
		}
	})
}

func TestFreshNewTabWithUnreadableStoreCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	breakState(t, dir)
	r := freshRunner(t, "s")
	c := NewCLIWithState(r, "s", freshEnv, 2, dir)
	_, err := c.NewTab("w1", "slaves", "/repo")
	assertHerdr(t, err, "")
	if len(r.Calls) != 0 {
		t.Fatalf("calls: %q", r.Calls)
	}
	_, err = c.NewGroup("g", "/repo")
	assertHerdr(t, err, "")
	if len(r.Calls) != 0 {
		t.Fatalf("calls: %q", r.Calls)
	}
}

// breakOnRun wraps a runner and runs hook just before the named verb.
type breakOnRun struct {
	*process.RecordingRunner
	verb string
	hook func()
}

func (b *breakOnRun) Run(argv []string, o process.Options) (process.CommandResult, error) {
	if slices.Contains(argv, b.verb) && b.hook != nil {
		b.hook()
		b.hook = nil
	}
	return b.RecordingRunner.Run(argv, o)
}

func TestFreshNewTabWriteFailureClosesTheRootAndForgetsIt(t *testing.T) {
	t.Run("close succeeds", func(t *testing.T) {
		dir := t.TempDir()
		rec := freshRunner(t, "s", rootLabelless)
		r := &breakOnRun{RecordingRunner: rec, verb: "create", hook: func() { breakState(t, dir) }}
		c := NewCLIWithState(r, "s", freshEnv, 2, dir)
		_, err := c.NewTab("w1", "slaves", "/repo")
		assertHerdr(t, err, "")
		if !strings.Contains(err.Error(), "w1:p2") {
			t.Fatalf("err %q does not name the root pane", err)
		}
		if got := rec.CallsMatching(Bin, "--session", "s", "pane", "close", "w1:p2"); len(got) != 1 {
			t.Fatalf("close calls = %q", got)
		}
		rec.Calls = nil
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
		if err == nil && pane == "w1:p2" {
			t.Fatalf("the unrecorded root was claimed")
		}
	})
	t.Run("close fails too", func(t *testing.T) {
		dir := t.TempDir()
		rec := freshRunner(t, "s")
		fail(rec, prefix("s", "pane", "close"), 1, `{"error":{"code":"boom","message":"no"}}`)
		r := &breakOnRun{RecordingRunner: rec, verb: "create", hook: func() { breakState(t, dir) }}
		c := NewCLIWithState(r, "s", freshEnv, 2, dir)
		_, err := c.NewTab("w1", "slaves", "/repo")
		if !errors.Is(err, errs.ErrHerdr) || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("err = %v, want the write and the close error", err)
		}
		if got := rec.CallsMatching(Bin, "--session", "s", "pane", "close", "w1:p2"); len(got) != 1 {
			t.Fatalf("close calls = %q", got)
		}
	})
}

func TestFreshSnapshotMarksRecordedRootsAsNonCandidates(t *testing.T) {
	candidate := func(t *testing.T, c *CLI, pane string) bool {
		t.Helper()
		snap, err := c.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		p, ok := snap.Pane(pane)
		if !ok {
			t.Fatalf("pane %s missing", pane)
		}
		return p.IsWorkerCandidate
	}
	t.Run("in memory", func(t *testing.T) {
		r := freshRunner(t, "s", rootLabelless)
		c := NewCLI(r, "s", freshEnv, 2)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		if candidate(t, c, "w1:p2") {
			t.Fatal("in-memory root is a candidate")
		}
	})
	t.Run("persisted", func(t *testing.T) {
		dir := recordFromA(t, "s")
		r := freshRunner(t, "s", rootLabelless)
		if candidate(t, NewCLIWithState(r, "s", freshEnv, 2, dir), "w1:p2") {
			t.Fatal("persisted root is a candidate")
		}
	})
	t.Run("labelled stays a candidate", func(t *testing.T) {
		dir := recordFromA(t, "s")
		r := freshRunner(t, "s", rootLabelled)
		if !candidate(t, NewCLIWithState(r, "s", freshEnv, 2, dir), "w1:p2") {
			t.Fatal("labelled pane is not a candidate")
		}
	})
	t.Run("another server stays a candidate", func(t *testing.T) {
		dir := recordFromA(t, "s")
		r := freshRunner(t, "other", rootLabelless)
		if !candidate(t, NewCLIWithState(r, "other", freshEnv, 2, dir), "w1:p2") {
			t.Fatal("other server's record marked the pane")
		}
	})
	t.Run("corrupt store does not fail and memory still applies", func(t *testing.T) {
		dir := t.TempDir()
		r := freshRunner(t, "s", rootLabelless)
		c := NewCLIWithState(r, "s", freshEnv, 2, dir)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		breakState(t, dir)
		if candidate(t, c, "w1:p2") {
			t.Fatal("in-memory marking lost")
		}
	})
	t.Run("never writes", func(t *testing.T) {
		dir := recordFromA(t, "s")
		path := filepath.Join(dir, FreshStateFilename)
		before, _ := os.ReadFile(path)
		bi, _ := os.Stat(path)
		r := freshRunner(t, "s", rootLabelless)
		candidate(t, NewCLIWithState(r, "s", freshEnv, 2, dir), "w1:p2")
		after, _ := os.ReadFile(path)
		ai, _ := os.Stat(path)
		if !bytes.Equal(before, after) || !bi.ModTime().Equal(ai.ModTime()) {
			t.Fatal("Snapshot modified the state file")
		}
		empty := t.TempDir()
		candidate(t, NewCLIWithState(r, "s", freshEnv, 2, empty), "w1:p2")
		if _, err := os.Stat(filepath.Join(empty, FreshStateFilename)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Snapshot created the state file: %v", err)
		}
	})
}

func TestFreshNewGroupPersistsItsRootAndRenameMakesItACandidate(t *testing.T) {
	dir := t.TempDir()
	r := freshRunner(t, "s", rootLabelless)
	r.Register(prefix("s", "pane", "list", "--workspace", "w1"),
		paneList(`{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1","label":null}`), 0)
	r.Register(prefix("s", "tab", "list", "--workspace", "w1"),
		`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"1","number":1}]}}`, 0)
	c := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := c.NewGroup("shachar", "/repo"); err != nil {
		t.Fatal(err)
	}
	roots := storedRoots(t, dir)
	want := freshRoot{Server: "session:s", WorkspaceID: "w1", TabID: "w1:t1", PaneID: "w1:p1"}
	if len(roots) != 1 || roots[0].CreatedAt == 0 {
		t.Fatalf("roots = %v, want one stamped record", roots)
	}
	if roots[0].CreatedAt = 0; roots[0] != want {
		t.Fatalf("roots = %v, want %v", roots, want)
	}
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := snap.Pane("w1:p1"); p.IsWorkerCandidate {
		t.Fatal("console root is a candidate before it is named")
	}
	r.Register(prefix("s", "pane", "list", "--workspace", "w1"),
		paneList(`{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1","label":"console"}`), 0)
	if err := c.RenamePane("w1:p1", "console"); err != nil {
		t.Fatal(err)
	}
	snap, err = c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := snap.Pane("w1:p1"); !p.IsWorkerCandidate {
		t.Fatal("renamed console root is not a candidate")
	}
}

func TestFreshNewCLIWithoutAStateDirCreatesNoFiles(t *testing.T) {
	dir := t.TempDir()
	r := freshRunner(t, "s", rootLabelless)
	c := NewCLI(r, "s", freshEnv, 2)
	if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewPane("w1:t2", "x", []string{"x"}, dir, true); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files created: %v", entries)
	}
}

func untouched(t *testing.T, r *process.RecordingRunner, pane string) {
	t.Helper()
	for _, verb := range []string{"rename", "run", "close"} {
		if got := callsNaming(r, verb, pane); len(got) != 0 {
			t.Fatalf("%s was touched: %q", pane, got)
		}
	}
}

func TestFreshClaimNeedsTheRecordedPaneIDToBeListed(t *testing.T) {
	const decoy = `{"pane_id":"w1:p9","tab_id":"w1:t2","workspace_id":"w1","label":null}`
	dir := recordFromA(t, "s")
	r := freshRunner(t, "s", decoy)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, r, "w1:p9")
	untouched(t, r, "w1:p2")
	if len(r.CallsMatching(Bin, "--session", "s", "pane", "split")) != 1 {
		t.Fatalf("want one split: %q", r.Calls)
	}
}

func TestFreshClaimNeedsTheRecordedWorkspace(t *testing.T) {
	// A pane with the recorded ids but listed in another workspace is no claim.
	const other = `{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w2","label":null}`
	dir := recordFromA(t, "s")
	r := freshRunner(t, "s", other)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, r, "w1:p2")
}

func TestFreshRecordIsGoneBeforeAnythingIsTyped(t *testing.T) {
	for _, verb := range []string{"rename", "run"} {
		t.Run("in memory/"+verb, func(t *testing.T) {
			dir := t.TempDir()
			rec := freshRunner(t, "s", rootLabelless)
			seen := -1
			r := &breakOnRun{RecordingRunner: rec, verb: verb, hook: func() { seen = len(storedRoots(t, dir)) }}
			c := NewCLIWithState(r, "s", freshEnv, 2, dir)
			if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true); err != nil {
				t.Fatal(err)
			}
			if seen != 0 {
				t.Fatalf("records at the first %s = %d, want 0", verb, seen)
			}
		})
		t.Run("persisted/"+verb, func(t *testing.T) {
			dir := recordFromA(t, "s")
			rec := freshRunner(t, "s", rootLabelless)
			seen := -1
			r := &breakOnRun{RecordingRunner: rec, verb: verb, hook: func() { seen = len(storedRoots(t, dir)) }}
			b := NewCLIWithState(r, "s", freshEnv, 2, dir)
			pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
			if err != nil || pane != "w1:p2" {
				t.Fatalf("NewPane = %q, %v", pane, err)
			}
			if seen != 0 {
				t.Fatalf("records at the first %s = %d, want 0", verb, seen)
			}
		})
	}
}

func TestFreshNewTabWriteFailureLeavesNothingToClaimAfterRecovery(t *testing.T) {
	dir := t.TempDir()
	rec := freshRunner(t, "s", siblingPane)
	var restore func()
	r := &breakOnRun{RecordingRunner: rec, verb: "create", hook: func() { restore = breakState(t, dir) }}
	c := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := c.NewTab("w1", "slaves", "/repo"); err == nil {
		t.Fatal("NewTab succeeded with a broken store")
	}
	restore()
	rec.Calls = nil
	pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, rec, "w1:p2")
	if len(rec.CallsMatching(Bin, "--session", "s", "pane", "split")) != 1 {
		t.Fatalf("want one split: %q", rec.Calls)
	}
}

func TestFreshSnapshotNegativeCandidates(t *testing.T) {
	candidate := func(t *testing.T, c *CLI, pane string) bool {
		t.Helper()
		snap, err := c.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		p, ok := snap.Pane(pane)
		if !ok {
			t.Fatalf("pane %s missing", pane)
		}
		return p.IsWorkerCandidate
	}
	persisted := func(t *testing.T, pane string) bool {
		dir := recordFromA(t, "s")
		return candidate(t, NewCLIWithState(freshRunner(t, "s", pane), "s", freshEnv, 2, dir), "w1:p2")
	}
	t.Run("persisted/same pane id in another tab", func(t *testing.T) {
		if !persisted(t, `{"pane_id":"w1:p2","tab_id":"w1:t7","workspace_id":"w1","label":null}`) {
			t.Fatal("not a candidate")
		}
	})
	t.Run("persisted/same ids in another workspace", func(t *testing.T) {
		if !persisted(t, `{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w2","label":null}`) {
			t.Fatal("not a candidate")
		}
	})
	t.Run("persisted/another label-less pane in the tab", func(t *testing.T) {
		dir := recordFromA(t, "s")
		decoy := `{"pane_id":"w1:p9","tab_id":"w1:t2","workspace_id":"w1","label":null}`
		c := NewCLIWithState(freshRunner(t, "s", decoy), "s", freshEnv, 2, dir)
		if !candidate(t, c, "w1:p9") {
			t.Fatal("decoy is not a candidate")
		}
	})
	t.Run("in memory/another label-less pane in the tab", func(t *testing.T) {
		decoy := `{"pane_id":"w1:p9","tab_id":"w1:t2","workspace_id":"w1","label":null}`
		c := NewCLI(freshRunner(t, "s", rootLabelless, decoy), "s", freshEnv, 2)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		if !candidate(t, c, "w1:p9") {
			t.Fatal("decoy is not a candidate")
		}
		if candidate(t, c, "w1:p2") {
			t.Fatal("recorded root is a candidate")
		}
	})
}

func TestFreshPersistedClaimWithFailingPaneListChangesNothing(t *testing.T) {
	dir := recordFromA(t, "s")
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	if _, err := b.Snapshot(); err != nil { // learns the tab's workspace
		t.Fatal(err)
	}
	fail(r, prefix("s", "pane", "list", "--workspace", "w1"), 1, `{"error":{"code":"boom","message":"no"}}`)
	r.Calls = nil
	_, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	assertHerdr(t, err, "")
	for _, verb := range []string{"rename", "run", "split", "close"} {
		if got := r.CallsMatching(Bin, "--session", "s", "pane", verb); len(got) != 0 {
			t.Fatalf("%s issued: %q", verb, got)
		}
	}
	if got := storedRoots(t, dir); len(got) != 1 || got[0].PaneID != "w1:p2" {
		t.Fatalf("record not intact: %v", got)
	}
}

func TestFreshNewCLIDerivesNoStateDirAnywhere(t *testing.T) {
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	r := freshRunner(t, "s", rootLabelless)
	c := NewCLI(r, "s", nil, 2)
	if c.store != nil {
		t.Fatal("NewCLI built a store")
	}
	if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewPane("w1:t2", "x", []string{"x"}, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Snapshot(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{home, tmp} {
		if entries, _ := os.ReadDir(d); len(entries) != 0 {
			t.Fatalf("%s holds %v", d, entries)
		}
	}
}

func TestFreshClosePaneDropsTheRecord(t *testing.T) {
	const gone = `{"error":{"code":"pane_not_found","message":"gone"}}`
	newTab := func(t *testing.T, r *process.RecordingRunner) (*CLI, string) {
		t.Helper()
		dir := t.TempDir()
		c := NewCLIWithState(r, "s", freshEnv, 2, dir)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		return c, dir
	}
	t.Run("in memory", func(t *testing.T) {
		r := freshRunner(t, "s", rootLabelless)
		c := NewCLI(r, "s", freshEnv, 2)
		if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
			t.Fatal(err)
		}
		if err := c.ClosePane("w1:p2", ""); err != nil {
			t.Fatal(err)
		}
		if len(c.fresh) != 0 {
			t.Fatalf("fresh = %v", c.fresh)
		}
		snap, err := c.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		p, ok := snap.Pane("w1:p2")
		if !ok || !p.IsWorkerCandidate {
			t.Fatalf("pane = %+v, %v; want a worker candidate", p, ok)
		}
	})
	t.Run("on disk", func(t *testing.T) {
		c, dir := newTab(t, freshRunner(t, "s", rootLabelless))
		if n := len(storedRoots(t, dir)); n != 1 {
			t.Fatalf("stored = %d, want 1", n)
		}
		if err := c.ClosePane("w1:p2", ""); err != nil {
			t.Fatal(err)
		}
		if n := len(storedRoots(t, dir)); n != 0 {
			t.Fatalf("stored = %d, want 0", n)
		}
	})
	t.Run("gone pane counts", func(t *testing.T) {
		r := freshRunner(t, "s", rootLabelless)
		fail(r, prefix("s", "pane", "close"), 1, gone)
		c, dir := newTab(t, r)
		if err := c.ClosePane("w1:p2", ""); err != nil {
			t.Fatal(err)
		}
		if n := len(storedRoots(t, dir)); n != 0 {
			t.Fatalf("stored = %d, want 0", n)
		}
	})
	t.Run("failed close keeps it", func(t *testing.T) {
		r := freshRunner(t, "s", rootLabelless)
		fail(r, prefix("s", "pane", "close"), 1, `{"error":{"code":"boom","message":"no"}}`)
		c, dir := newTab(t, r)
		if err := c.ClosePane("w1:p2", ""); !errors.Is(err, errs.ErrHerdr) {
			t.Fatalf("err = %v, want ErrHerdr", err)
		}
		if n := len(storedRoots(t, dir)); n != 1 {
			t.Fatalf("stored = %d, want 1", n)
		}
		if c.fresh["w1:t2"] != "w1:p2" {
			t.Fatalf("fresh = %v", c.fresh)
		}
	})
	t.Run("other server kept", func(t *testing.T) {
		c, dir := newTab(t, freshRunner(t, "s", rootLabelless))
		other := freshRoot{Server: "session:other", WorkspaceID: "w1", TabID: "w1:t2", PaneID: "w1:p2", CreatedAt: time.Now().Unix()}
		err := newFreshStore(dir).update(func(r []freshRoot) ([]freshRoot, bool, error) {
			return append(r, other), true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.ClosePane("w1:p2", ""); err != nil {
			t.Fatal(err)
		}
		got := storedRoots(t, dir)
		if len(got) != 1 || got[0] != other {
			t.Fatalf("stored = %v, want only the other server's record", got)
		}
	})
	t.Run("store error ignored", func(t *testing.T) {
		c, dir := newTab(t, freshRunner(t, "s", rootLabelless))
		breakState(t, dir)
		if err := c.ClosePane("w1:p2", ""); err != nil {
			t.Fatalf("ClosePane = %v, want nil", err)
		}
		if len(c.fresh) != 0 {
			t.Fatalf("fresh = %v", c.fresh)
		}
	})
	t.Run("workspace rollback", func(t *testing.T) {
		dir := t.TempDir()
		c := NewCLIWithState(freshRunner(t, "s"), "s", freshEnv, 2, dir)
		if _, err := c.NewGroup("shachar", "/repo"); err != nil {
			t.Fatal(err)
		}
		if n := len(storedRoots(t, dir)); n != 1 {
			t.Fatalf("stored = %d, want 1", n)
		}
		if err := c.ClosePane("w1:p1", ""); err != nil {
			t.Fatal(err)
		}
		if n := len(storedRoots(t, dir)); n != 0 || len(c.fresh) != 0 {
			t.Fatalf("stored = %d, fresh = %v; want none", n, c.fresh)
		}
	})
}

func TestFreshInMemoryRootNeedsItsWorkspace(t *testing.T) {
	r := freshRunner(t, "s", rootLabelless)
	c := NewCLI(r, "s", freshEnv, 2)
	if _, err := c.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	r.Register(prefix("s", "pane", "list", "--workspace", "w1"),
		paneList(`{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w9","label":null}`), 0)
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	p, ok := snap.Pane("w1:p2")
	if !ok || !p.IsWorkerCandidate {
		t.Fatalf("pane = %+v, %v; want a worker candidate", p, ok)
	}
}

// ageStore rewrites every record in dir as created age ago.
func ageStore(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	err := newFreshStore(dir).update(func(r []freshRoot) ([]freshRoot, bool, error) {
		for i := range r {
			r[i].CreatedAt = time.Now().Add(-age).Unix()
		}
		return r, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFreshExpiredRecordIsNeverClaimedAndCountsAsACandidate(t *testing.T) {
	dir := recordFromA(t, "s")
	ageStore(t, dir, FreshRootMaxAge+time.Minute)
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	snap, err := b.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := snap.Pane("w1:p2"); !p.IsWorkerCandidate {
		t.Fatal("an expired root is still hidden from the free-slot count")
	}
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("NewPane = %q, %v, want the split pane w1:p3", pane, err)
	}
	untouched(t, r, "w1:p2")
}

func TestFreshRecordWithinItsLifetimeIsClaimed(t *testing.T) {
	dir := recordFromA(t, "s")
	ageStore(t, dir, FreshRootMaxAge-time.Minute)
	r := freshRunner(t, "s", rootLabelless)
	b := NewCLIWithState(r, "s", freshEnv, 2, dir)
	pane, err := b.NewPane("w1:t2", "x", []string{"x"}, "/wt", true)
	if err != nil || pane != "w1:p2" {
		t.Fatalf("NewPane = %q, %v, want the root w1:p2", pane, err)
	}
}
