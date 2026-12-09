package herdr

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// prefix is the argv a call carries for args under session.
func prefix(session string, args ...string) []string {
	out := []string{Bin}
	if session != "" {
		out = append(out, "--session", session)
	}
	return append(out, args...)
}

// scriptSnapshot registers the measured list fixtures.
func scriptSnapshot(t *testing.T, r *process.RecordingRunner, session string) {
	t.Helper()
	r.Register(prefix(session, "workspace", "list"), fixture(t, "workspace_list.json"), 0)
	r.Register(prefix(session, "tab", "list", "--workspace", "w1"), fixture(t, "tab_list_w1.json"), 0)
	r.Register(prefix(session, "tab", "list", "--workspace", "w2"), fixture(t, "tab_list_w2.json"), 0)
	r.Register(prefix(session, "pane", "list", "--workspace", "w1"), fixture(t, "pane_list_w1.json"), 0)
	r.Register(prefix(session, "pane", "list", "--workspace", "w2"), fixture(t, "pane_list_w2.json"), 0)
}

// fail scripts a failing response with stderr, which Register cannot set.
func fail(r *process.RecordingRunner, p []string, code int, stderr string) {
	r.Responses = append(r.Responses, process.Response{
		Prefix: p,
		Result: process.CommandResult{ReturnCode: code, Stderr: stderr},
	})
}

func assertCalls(t *testing.T, r *process.RecordingRunner, want [][]string) {
	t.Helper()
	if !reflect.DeepEqual(r.Calls, want) {
		t.Fatalf("calls:\n got  %q\n want %q", r.Calls, want)
	}
}

func assertHerdr(t *testing.T, err error, want string) {
	t.Helper()
	if !errors.Is(err, errs.ErrHerdr) {
		t.Fatalf("err = %v, want errs.ErrHerdr", err)
	}
	if want != "" && err.Error() != want {
		t.Fatalf("err = %q, want %q", err.Error(), want)
	}
}

func assertNoFlagEquals(t *testing.T, r *process.RecordingRunner) {
	t.Helper()
	for _, call := range r.Calls {
		for _, el := range call {
			if strings.HasPrefix(el, "--") && strings.Contains(el, "=") {
				t.Errorf("argv element %q uses the --flag=value spelling herdr rejects (call %q)", el, call)
			}
		}
	}
}

func TestHerdrArgvSnapshot(t *testing.T) {
	cases := []struct {
		name    string
		session string
		env     map[string]string
		want    string
	}{
		{"explicit session", "S", map[string]string{EnvSession: "ignored"}, "S"},
		{"no session anywhere", "", map[string]string{}, ""},
		{"session from env", "", map[string]string{EnvSession: "S2"}, "S2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			scriptSnapshot(t, r, tc.want)
			if _, err := NewCLI(r, tc.session, tc.env, 2).Snapshot(); err != nil {
				t.Fatal(err)
			}
			assertCalls(t, r, [][]string{
				prefix(tc.want, "workspace", "list"),
				prefix(tc.want, "tab", "list", "--workspace", "w1"),
				prefix(tc.want, "pane", "list", "--workspace", "w1"),
				prefix(tc.want, "tab", "list", "--workspace", "w2"),
				prefix(tc.want, "pane", "list", "--workspace", "w2"),
			})
			for i, opts := range r.CallOptions {
				if opts.Cwd != "" || opts.Env != nil || opts.Timeout != 0 || opts.NoCheck {
					t.Errorf("call %d ran with non-zero Options", i)
				}
			}
		})
	}
}

func TestHerdrArgvNewTabAndNewPane(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register(prefix("S", "tab", "create"), fixture(t, "tab_create.json"), 0)
	r.Register(prefix("S", "workspace", "create"), fixture(t, "workspace_create.json"), 0)
	r.Register(prefix("S", "pane", "list", "--workspace", "w1"), fixture(t, "pane_list_w1.json"), 0)
	r.Register(prefix("S", "pane", "split"), fixture(t, "pane_split.json"), 0)
	c := NewCLI(r, "S", map[string]string{}, 2)

	tab, err := c.NewTab("w1", "Agentic-slaves-1", "/repo")
	if err != nil || tab != "w1:t2" {
		t.Fatalf("NewTab = %q, %v; want w1:t2", tab, err)
	}
	// Same cwd as the tab: the claimed root pane still cds, because its shell
	// may not be there (a startup file's cd, or herdr's $HOME fallback).
	pane, err := c.NewPane(tab, "build: a", []string{"a", "b'c"}, "/repo", true)
	if err != nil || pane != "w1:p2" {
		t.Fatalf("first NewPane = %q, %v; want w1:p2", pane, err)
	}
	pane, err = c.NewPane(tab, "build: x", []string{"x"}, "/wt2", false)
	if err != nil || pane != "w1:p3" {
		t.Fatalf("second NewPane = %q, %v; want w1:p3", pane, err)
	}
	group, err := c.NewGroup("Agentic", "/repo")
	if err != nil || group != "w1" {
		t.Fatalf("NewGroup = %q, %v; want w1", group, err)
	}
	assertCalls(t, r, [][]string{
		prefix("S", "tab", "create", "--workspace", "w1", "--cwd", "/repo", "--label", "Agentic-slaves-1", "--no-focus"),
		prefix("S", "pane", "rename", "w1:p2", "build: a"),
		prefix("S", "pane", "run", "w1:p2", `cd '/repo' && exec 'a' 'b'\''c'`),
		prefix("S", "pane", "list", "--workspace", "w1"),
		prefix("S", "pane", "split", "w1:p2", "--direction", "right", "--cwd", "/wt2", "--no-focus"),
		prefix("S", "pane", "rename", "w1:p3", "build: x"),
		prefix("S", "pane", "run", "w1:p3", `'x'`),
		prefix("S", "workspace", "create", "--label", "Agentic", "--cwd", "/repo", "--no-focus"),
	})
	assertNoFlagEquals(t, r)

	// An empty cwd omits the --cwd pair rather than passing "".
	r2 := &process.RecordingRunner{}
	r2.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
	if _, err := NewCLI(r2, "", map[string]string{}, 2).NewTab("w1", "-lead", ""); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r2, [][]string{prefix("", "tab", "create", "--workspace", "w1", "--label", "-lead", "--no-focus")})
}

func TestHerdrArgvRenamesHaveNoDoubleDash(t *testing.T) {
	newClient := func(t *testing.T) (*CLI, *process.RecordingRunner) {
		t.Helper()
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		return NewCLI(r, "", map[string]string{}, 2), r
	}
	t.Run("pane, tab and home renames", func(t *testing.T) {
		c, r := newClient(t)
		if err := c.RenamePane("w1:p2", "-x y"); err != nil {
			t.Fatal(err)
		}
		if err := c.RenameTab("w1:t2", "-x y"); err != nil {
			t.Fatal(err)
		}
		if err := c.RenameHome("w1:p2", "-x y"); err != nil {
			t.Fatal(err)
		}
		assertCalls(t, r, [][]string{
			prefix("", "pane", "rename", "w1:p2", "-x y"),
			prefix("", "tab", "rename", "w1:t2", "-x y"),
			prefix("", "workspace", "list"),
			prefix("", "tab", "list", "--workspace", "w1"),
			prefix("", "pane", "list", "--workspace", "w1"),
			prefix("", "tab", "list", "--workspace", "w2"),
			prefix("", "pane", "list", "--workspace", "w2"),
			prefix("", "workspace", "rename", "w1", "-x y"),
		})
		for _, call := range r.Calls {
			for _, el := range call {
				if el == "--" {
					t.Fatalf("call %q carries a \"--\"", call)
				}
			}
		}
	})
	t.Run("a pane in another workspace renames that workspace", func(t *testing.T) {
		c, r := newClient(t)
		if err := c.RenameHome("w2:p1", "-x y"); err != nil {
			t.Fatal(err)
		}
		if got := r.Calls[len(r.Calls)-1]; !reflect.DeepEqual(got, prefix("", "workspace", "rename", "w2", "-x y")) {
			t.Fatalf("RenameHome(w2:p1) ran %q, want workspace rename w2", got)
		}
	})
	t.Run("a pane outside the snapshot cannot name its workspace", func(t *testing.T) {
		c, _ := newClient(t)
		assertHerdr(t, c.RenameHome("w7:p1", "x"), "herdr pane w7:p1 is not in the snapshot; cannot rename its workspace")
	})
	t.Run("control sequences are scrubbed before they reach argv", func(t *testing.T) {
		c, r := newClient(t)
		dirty := "\x1b[31mred"
		if err := c.RenamePane("w1:p2", dirty); err != nil {
			t.Fatal(err)
		}
		if err := c.RenameTab("w1:t2", dirty); err != nil {
			t.Fatal(err)
		}
		if len(r.Calls) != 2 {
			t.Fatalf("calls = %q, want two renames", r.Calls)
		}
		for _, call := range r.Calls {
			last := call[len(call)-1]
			if last != term.ScrubName(dirty) || strings.ContainsRune(last, 0x1b) {
				t.Fatalf("name reached argv as %q, want the scrubbed %q", last, term.ScrubName(dirty))
			}
		}
	})
}

func TestHerdrArgvCloseNeverFocuses(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register(prefix("", "pane", "close"), fixture(t, "pane_close.json"), 0)
	c := NewCLI(r, "", map[string]string{}, 2)

	if err := c.ClosePane("w1:p2", "w1:p1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r, [][]string{prefix("", "pane", "close", "w1:p2")})

	r.Calls = nil
	err := c.FocusPane("w1:p2")
	assertHerdr(t, err, "focus is not used on herdr")
	if len(r.Calls) != 0 {
		t.Fatalf("FocusPane ran %q", r.Calls)
	}

	if err := c.WriteChars("w1:p2", "  hi\n there "); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteChars("w1:p2", "\x1b"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r, [][]string{
		prefix("", "pane", "send-text", "w1:p2", "hi there"),
		prefix("", "pane", "send-keys", "w1:p2", "Enter"),
	})
	for _, call := range r.Calls {
		for _, el := range call {
			if strings.Contains(el, "focus") {
				t.Fatalf("call %q mentions focus", call)
			}
		}
	}
}

func TestHerdrSnapshotParsesMeasuredShapes(t *testing.T) {
	r := &process.RecordingRunner{}
	scriptSnapshot(t, r, "")
	snap, err := NewCLI(r, "", map[string]string{}, 2).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	wantGroups := []multiplexer.GroupInfo{
		{Group: "w1", Name: "Agentic [BLOCKED]", Position: 1},
		{Group: "w2", Name: "Infra", Position: 2},
	}
	if !reflect.DeepEqual(snap.Groups, wantGroups) {
		t.Errorf("Groups = %+v, want %+v", snap.Groups, wantGroups)
	}
	wantTabs := []multiplexer.TabInfo{
		{TabID: "w1:t1", Name: "Agentic", Position: 1, Active: true, Group: "w1"},
		{TabID: "w1:t2", Name: "Agentic-slaves-1", Position: 2, Active: false, Group: "w1"},
		{TabID: "w2:t1", Name: "1", Position: 1, Active: true, Group: "w2"},
	}
	if !reflect.DeepEqual(snap.Tabs, wantTabs) {
		t.Errorf("Tabs = %+v, want %+v", snap.Tabs, wantTabs)
	}
	wantPanes := []multiplexer.PaneInfo{
		{PaneID: "w1:p1", Title: "", TabID: "w1:t1", TabName: "Agentic", Group: "w1", HomeName: "Agentic [BLOCKED]", IsWorkerCandidate: true},
		{PaneID: "w1:p2", Title: "build: tevel-abc12", TabID: "w1:t2", TabName: "Agentic-slaves-1", Group: "w1", HomeName: "Agentic [BLOCKED]", IsWorkerCandidate: true},
		{PaneID: "w1:p3", Title: "", TabID: "w1:t2", TabName: "Agentic-slaves-1", Group: "w1", HomeName: "Agentic [BLOCKED]", IsWorkerCandidate: true},
		{PaneID: "w2:p1", Title: "shell", TabID: "w2:t1", TabName: "1", Group: "w2", HomeName: "Infra", IsWorkerCandidate: true},
	}
	if !reflect.DeepEqual(snap.Panes, wantPanes) {
		t.Errorf("Panes =\n %+v\nwant\n %+v", snap.Panes, wantPanes)
	}

	// Each refusal pins its own message and the number of calls made before
	// it, so a refusal whose check is removed cannot pass by falling through
	// to a later failure (an unscripted call, a different check).
	refusals := []struct {
		name   string
		args   []string
		stdout string
		want   string
		calls  int
	}{
		{"pane without pane_id", []string{"pane", "list", "--workspace", "w1"},
			`{"result":{"type":"pane_list","panes":[{"tab_id":"w1:t1","workspace_id":"w1","label":"x"}]}}`,
			"herdr pane list returned a pane with no pane_id", 3},
		{"pane without tab_id", []string{"pane", "list", "--workspace", "w1"},
			`{"result":{"type":"pane_list","panes":[{"pane_id":"w1:p1","workspace_id":"w1"}]}}`,
			"herdr pane list returned a pane with no tab_id", 3},
		{"pane without workspace_id", []string{"pane", "list", "--workspace", "w1"},
			`{"result":{"type":"pane_list","panes":[{"pane_id":"w1:p1","tab_id":"w1:t1"}]}}`,
			"herdr pane list returned a pane with no workspace_id", 3},
		{"tab without tab_id", []string{"tab", "list", "--workspace", "w1"},
			`{"result":{"type":"tab_list","tabs":[{"workspace_id":"w1","label":"x","number":1}]}}`,
			"herdr tab list returned a tab with no tab_id", 2},
		{"tab with empty workspace_id", []string{"tab", "list", "--workspace", "w1"},
			`{"result":{"type":"tab_list","tabs":[{"tab_id":"w1:t1","workspace_id":"","number":1}]}}`,
			"herdr tab list returned a tab with no workspace_id", 2},
		{"workspace without workspace_id", []string{"workspace", "list"},
			`{"result":{"type":"workspace_list","workspaces":[{"label":"x","number":1}]}}`,
			"herdr workspace list returned a workspace with no workspace_id", 1},
		{"result missing", []string{"workspace", "list"}, `{"id":"cli:workspace:list"}`,
			"herdr workspace list returned no result", 1},
		{"result null", []string{"workspace", "list"}, `{"id":"cli:workspace:list","result":null}`,
			"herdr workspace list returned no result", 1},
		{"workspaces key missing", []string{"workspace", "list"}, `{"result":{"type":"workspace_list"}}`,
			"herdr workspace list returned no workspaces", 1},
		{"tabs key null", []string{"tab", "list", "--workspace", "w1"}, `{"result":{"type":"tab_list","tabs":null}}`,
			"herdr tab list returned no tabs", 2},
		{"panes key missing", []string{"pane", "list", "--workspace", "w1"}, `{"result":{"type":"pane_list"}}`,
			"herdr pane list returned no panes", 3},
		{"trailing data", []string{"workspace", "list"},
			`{"result":{"type":"workspace_list","workspaces":[]}} trailing`,
			`herdr workspace list did not return JSON: "{\"result\":{\"type\":\"workspace_list\",\"workspaces\":[]}} trailing"`, 1},
		{"not json", []string{"workspace", "list"}, "nope",
			`herdr workspace list did not return JSON: "nope"`, 1},
		{"wrong-typed label", []string{"workspace", "list"},
			`{"result":{"type":"workspace_list","workspaces":[{"workspace_id":"w1","label":5,"number":1}]}}`,
			"herdr workspace list returned a result shachar cannot read: json: cannot unmarshal number into Go struct field workspaceRecord.workspaces.label of type string", 1},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			scriptSnapshot(t, r, "")
			r.Register(prefix("", tc.args...), tc.stdout, 0)
			snap, err := NewCLI(r, "", map[string]string{}, 2).Snapshot()
			assertHerdr(t, err, tc.want)
			if len(r.Calls) != tc.calls {
				t.Fatalf("refused after %d calls %q, want %d", len(r.Calls), r.Calls, tc.calls)
			}
			if !reflect.DeepEqual(snap, multiplexer.Snapshot{}) {
				t.Fatalf("a refused snapshot returned data: %+v", snap)
			}
		})
	}
}

func TestHerdrErrorMapping(t *testing.T) {
	notFound := fixture(t, "error_pane_not_found.json")

	t.Run("pane_not_found on read is an empty screen", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "read"), 1, notFound)
		screen, err := NewCLI(r, "", map[string]string{}, 2).DumpScreen("w1:p99")
		if screen != "" || err != nil {
			t.Fatalf("DumpScreen = %q, %v; want \"\", nil", screen, err)
		}
		assertCalls(t, r, [][]string{prefix("", "pane", "read", "w1:p99", "--source", "visible")})
	})
	t.Run("pane_not_found on close is nil", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "close"), 1, notFound)
		if err := NewCLI(r, "", map[string]string{}, 2).ClosePane("w1:p99", ""); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("pane_not_found on rename is an error", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "rename"), 1, notFound)
		err := NewCLI(r, "", map[string]string{}, 2).RenamePane("w1:p99", "x")
		assertHerdr(t, err, "herdr pane rename: pane w1:p99 not found (pane_not_found)")
	})
	t.Run("other codes carry code and message", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "workspace", "list"),
			`{"result":{"type":"workspace_list","workspaces":[{"workspace_id":"w9","label":"x","number":1}]}}`, 0)
		fail(r, prefix("", "tab", "list"), 1,
			`{"error":{"code":"workspace_not_found","message":"workspace w9 not found"},"id":"cli:tab:list"}`)
		_, err := NewCLI(r, "", map[string]string{}, 2).Snapshot()
		assertHerdr(t, err, "")
		msg := err.Error()
		if !strings.HasPrefix(msg, "herdr tab list:") || !strings.Contains(msg, "workspace_not_found") ||
			!strings.Contains(msg, "workspace w9 not found") {
			t.Fatalf("err = %q", msg)
		}
	})
	t.Run("usage error is Describe", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "rename"), 2, "unknown option: --bogus\n")
		err := NewCLI(r, "", map[string]string{}, 2).RenamePane("w1:p1", "x")
		want := process.CommandResult{Argv: r.Calls[0], ReturnCode: 2, Stderr: "unknown option: --bogus\n"}.Describe()
		assertHerdr(t, err, want)
		if !strings.Contains(want, "unknown option: --bogus") {
			t.Fatalf("Describe() lost the stderr: %q", want)
		}
	})
	t.Run("json error without a code is Describe", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "rename"), 1, `{"error":{"message":"odd"}}`)
		err := NewCLI(r, "", map[string]string{}, 2).RenamePane("w1:p1", "x")
		assertHerdr(t, err, process.CommandResult{Argv: r.Calls[0], ReturnCode: 1, Stderr: `{"error":{"message":"odd"}}`}.Describe())
	})
	t.Run("stderr text is scrubbed", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "rename"), 1,
			`{"error":{"code":"bad\u001b[2J","message":"boom\u001b[2Jgone"},"id":"cli:pane:rename"}`)
		err := NewCLI(r, "", map[string]string{}, 2).RenamePane("w1:p1", "x")
		assertHerdr(t, err, "")
		if strings.ContainsRune(err.Error(), 0x1b) {
			t.Fatalf("raw escape reached the error: %q", err.Error())
		}
	})
	t.Run("home pane", func(t *testing.T) {
		r := &process.RecordingRunner{}
		_, err := NewCLI(r, "", map[string]string{}, 2).HomePaneID()
		assertHerdr(t, err, "HERDR_PANE_ID is unset; cannot identify the home pane")
		id, err := NewCLI(r, "", map[string]string{EnvPaneID: "w1:p1", "HERDR_TAB_ID": "w3:tX"}, 2).HomePaneID()
		if err != nil || id != "w1:p1" {
			t.Fatalf("HomePaneID = %q, %v", id, err)
		}
	})
	t.Run("require inside", func(t *testing.T) {
		r := &process.RecordingRunner{}
		outside := NewCLI(r, "", map[string]string{}, 2)
		if outside.Inside() {
			t.Fatal("Inside with an empty env")
		}
		assertHerdr(t, outside.RequireInside(),
			"not running inside a herdr pane — HERDR_ENV is unset; start the scheduler from a herdr pane or pass --multiplexer zellij")
		inside := NewCLI(r, "", map[string]string{EnvInside: ""}, 2)
		if !inside.Inside() || inside.RequireInside() != nil {
			t.Fatal("HERDR_ENV present (even empty) must count as inside")
		}
		if len(r.Calls) != 0 {
			t.Fatalf("calls: %q", r.Calls)
		}
	})
	t.Run("layout", func(t *testing.T) {
		got := NewCLI(&process.RecordingRunner{}, "", map[string]string{}, 3).Layout()
		want := multiplexer.Layout{Grouped: true, WorkersPerTab: 3, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: true}
		if got != want {
			t.Fatalf("Layout = %+v", got)
		}
	})
	t.Run("creation responses missing ids", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "workspace", "create"),
			`{"result":{"type":"workspace_created","workspace":{"label":"x"},"tab":{"tab_id":"w1:t1"},"root_pane":{"pane_id":"w1:p1"}}}`, 0)
		_, err := NewCLI(r, "", map[string]string{}, 2).NewGroup("x", "")
		assertHerdr(t, err, "herdr workspace create returned no workspace id")

		r.Register(prefix("", "workspace", "create"),
			`{"result":{"type":"workspace_created","workspace":{"workspace_id":"w1"},"tab":{"label":"1"},"root_pane":{"pane_id":"w1:p1"}}}`, 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		_, err = c.NewGroup("x", "")
		assertHerdr(t, err, "herdr workspace create returned no tab id")

		r.Register(prefix("", "workspace", "create"),
			`{"result":{"type":"workspace_created","workspace":{"workspace_id":"w1"},"tab":{"tab_id":"w1:t1"}}}`, 0)
		_, err = c.NewGroup("x", "")
		assertHerdr(t, err, "herdr workspace create returned no root pane id")
		// The refused workspaces left no fresh claim and no group behind.
		if len(c.fresh) != 0 || len(c.groupOf) != 0 {
			t.Fatalf("a refused NewGroup recorded state: %v %v", c.fresh, c.groupOf)
		}

		r.Register(prefix("", "tab", "create"),
			`{"result":{"type":"tab_created","tab":{"label":"x"},"root_pane":{"pane_id":"w1:p2"}}}`, 0)
		_, err = NewCLI(r, "", map[string]string{}, 2).NewTab("w1", "x", "")
		assertHerdr(t, err, "herdr tab create returned no tab id")

		r.Register(prefix("", "tab", "create"),
			`{"result":{"type":"tab_created","tab":{"tab_id":"w1:t2"}}}`, 0)
		c = NewCLI(r, "", map[string]string{}, 2)
		_, err = c.NewTab("w1", "x", "")
		assertHerdr(t, err, "herdr tab create returned no root pane id")
		// The refused tab left no fresh claim and no group behind.
		if len(c.fresh) != 0 || len(c.groupOf) != 0 {
			t.Fatalf("a refused NewTab recorded state: %v %v", c.fresh, c.groupOf)
		}

		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		r.Register(prefix("", "pane", "list", "--workspace", "w1"), fixture(t, "pane_list_w1.json"), 0)
		r.Register(prefix("", "pane", "split"), `{"result":{"type":"pane_info","pane":{"tab_id":"w1:t2"}}}`, 0)
		c = NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.NewTab("w1", "x", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := c.NewPane("w1:t2", "a", []string{"a"}, "", false); err != nil {
			t.Fatal(err)
		}
		_, err = c.NewPane("w1:t2", "b", []string{"b"}, "", false)
		assertHerdr(t, err, "herdr pane split returned no pane id")
	})
	t.Run("dump screen is verbatim", func(t *testing.T) {
		r := &process.RecordingRunner{}
		screen := "$ echo hi\nhi\n  \t$ \n\n"
		r.Register(prefix("", "pane", "read"), screen, 0)
		got, err := NewCLI(r, "", map[string]string{}, 2).DumpScreen("w1:p1")
		if err != nil || got != screen {
			t.Fatalf("DumpScreen = %q, %v; want %q", got, err, screen)
		}
	})
}

func TestHerdrNewPaneClaimsTheFreshRootPaneThenSplits(t *testing.T) {
	t.Run("claim then split the first pane of that tab", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		r.Register(prefix("", "pane", "list", "--workspace", "w1"), fixture(t, "pane_list_w1.json"), 0)
		r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		if _, err := c.NewPane(tab, "one", []string{"one"}, "/wt", true); err != nil {
			t.Fatal(err)
		}
		if got := len(r.CallsMatching(Bin, "pane", "split")) + len(r.CallsMatching(Bin, "pane", "list")); got != 0 {
			t.Fatalf("the fresh root pane was not claimed: %q", r.Calls)
		}
		r.Calls = nil
		if _, err := c.NewPane(tab, "two", []string{"two"}, "/wt", true); err != nil {
			t.Fatal(err)
		}
		splits := r.CallsMatching(Bin, "pane", "split")
		// pane_list_w1 lists w1:p1 (tab w1:t1) first; the split target must be
		// w1:p2, the first pane of w1:t2.
		if len(splits) != 1 || splits[0][3] != "w1:p2" {
			t.Fatalf("splits = %q, want one split of w1:p2", splits)
		}
	})
	t.Run("an unknown tab snapshots and refuses", func(t *testing.T) {
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		_, err := NewCLI(r, "", map[string]string{}, 2).NewPane("w9:t1", "x", []string{"x"}, "/wt", true)
		assertHerdr(t, err, "herdr tab w9:t1 is not in any workspace")
		if len(r.CallsMatching(Bin, "workspace", "list")) != 1 {
			t.Fatalf("no snapshot was taken: %q", r.Calls)
		}
		if len(r.CallsMatching(Bin, "pane", "split")) != 0 {
			t.Fatalf("an unknown tab was split: %q", r.Calls)
		}
	})
	t.Run("a tab learned from Snapshot goes straight to list and split", func(t *testing.T) {
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.Snapshot(); err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		if err != nil || pane != "w1:p3" {
			t.Fatalf("NewPane = %q, %v", pane, err)
		}
		assertCalls(t, r, [][]string{
			prefix("", "pane", "list", "--workspace", "w1"),
			prefix("", "pane", "split", "w1:p2", "--direction", "right", "--cwd", "/wt", "--no-focus"),
			prefix("", "pane", "rename", "w1:p3", "x"),
			prefix("", "pane", "run", "w1:p3", "'x'"),
		})
	})
	t.Run("a tab with no pane refuses", func(t *testing.T) {
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		r.Register(prefix("", "pane", "list", "--workspace", "w1"),
			`{"result":{"type":"pane_list","panes":[]}}`, 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		_, err := c.NewPane("w1:t2", "x", []string{"x"}, "", false)
		assertHerdr(t, err, "herdr tab w1:t2 has no pane to split")
	})
}

func TestHerdrNewPaneRefusesControlBytesInArgv(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		cwd  string
	}{
		{"NUL", []string{"a", "t\x00x"}, "/wt"},
		{"ETX", []string{"a", "t\x03x"}, "/wt"},
		{"NAK", []string{"a", "t\x15x"}, "/wt"},
		{"bracketed paste end", []string{"a", "t\x1b[201~x"}, "/wt"},
		{"CR", []string{"a", "t\rx"}, "/wt"},
		{"LF", []string{"a", "t\nx"}, "/wt"},
		{"DEL", []string{"a", "t\x7fx"}, "/wt"},
		{"NEL", []string{"a", "t\u0085x"}, "/wt"},
		{"CSI", []string{"a", "t\u009bx"}, "/wt"},
		{"control in cwd", []string{"a"}, "/w\x03t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
			c := NewCLI(r, "", map[string]string{}, 2)
			tab, err := c.NewTab("w1", "slaves", "/repo")
			if err != nil {
				t.Fatal(err)
			}
			r.Calls = nil
			_, err = c.NewPane(tab, "x", tc.argv, tc.cwd, true)
			assertHerdr(t, err, "")
			if len(r.Calls) != 0 {
				t.Fatalf("a refused launch ran %q", r.Calls)
			}
			pane, err := c.NewPane(tab, "x", []string{"ok"}, "/wt", true)
			if err != nil || pane != "w1:p2" {
				t.Fatalf("the refusal consumed the fresh root pane: %q, %v", pane, err)
			}
			if len(r.CallsMatching(Bin, "pane", "split")) != 0 {
				t.Fatalf("split after a refusal: %q", r.Calls)
			}
		})
	}
	t.Run("positive control", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.NewPane(tab, "x", []string{"é a b"}, "/wt", true); err != nil {
			t.Fatal(err)
		}
		runs := r.CallsMatching(Bin, "pane", "run")
		if len(runs) != 1 || !strings.Contains(runs[0][4], `'é a b'`) {
			t.Fatalf("runs = %q", runs)
		}
	})
}

func TestHerdrNewPaneRefusesNonAbsoluteCwd(t *testing.T) {
	// "cd <cwd>" with a non-absolute cwd is not a plain directory change: "-"
	// returns to $OLDPWD, "-P"/"-L" parse as options, and a relative path
	// consults CDPATH. An absolute path can do none of these.
	for _, cwd := range []string{"-", "-P", "-L", "wt", "./wt", "../wt", "~/wt"} {
		t.Run(cwd, func(t *testing.T) {
			r := &process.RecordingRunner{}
			r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
			c := NewCLI(r, "", map[string]string{}, 2)
			tab, err := c.NewTab("w1", "slaves", "/repo")
			if err != nil {
				t.Fatal(err)
			}
			r.Calls = nil
			_, err = c.NewPane(tab, "x", []string{"a"}, cwd, true)
			assertHerdr(t, err, "cwd is not an absolute path and cannot be typed into a herdr shell")
			if len(r.Calls) != 0 {
				t.Fatalf("a refused launch ran %q", r.Calls)
			}
			pane, err := c.NewPane(tab, "x", []string{"ok"}, "/wt", true)
			if err != nil || pane != "w1:p2" {
				t.Fatalf("the refusal consumed the fresh root pane: %q, %v", pane, err)
			}
		})
	}
}

func TestHerdrNewPaneRefusesALineOverTheTtyLimit(t *testing.T) {
	// "cd '/wt' && exec 'a' '" + x + "'" is 23 bytes plus len(x).
	sized := func(n int) []string { return []string{"a", strings.Repeat("x", n-23)} }
	newTab := func(t *testing.T) (*process.RecordingRunner, *CLI, multiplexer.TabID) {
		t.Helper()
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		return r, c, tab
	}
	t.Run("at the cap is typed whole", func(t *testing.T) {
		r, c, tab := newTab(t)
		argv := sized(maxTypedLine)
		if _, err := c.NewPane(tab, "x", argv, "/wt", true); err != nil {
			t.Fatal(err)
		}
		want := "cd '/wt' && exec 'a' '" + argv[1] + "'"
		runs := r.CallsMatching(Bin, "pane", "run")
		if len(want) != maxTypedLine || len(runs) != 1 || runs[0][4] != want {
			t.Fatalf("runs = %q, want one run typing %d bytes", runs, len(want))
		}
	})
	cases := []struct {
		name string
		argv []string
		cwd  string
		len  int
	}{
		{"one byte over", sized(maxTypedLine + 1), "/wt", maxTypedLine + 1},
		// The argv alone fits; the cd prefix a claimed root pane types does
		// not: "cd '" + cwd + "' && exec 'a'" is 17 bytes plus len(cwd).
		{"cwd pushes it over", []string{"a"}, "/" + strings.Repeat("w", maxTypedLine), maxTypedLine + 18},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, c, tab := newTab(t)
			_, err := c.NewPane(tab, "x", tc.argv, tc.cwd, true)
			assertHerdr(t, err, fmt.Sprintf("pane command line is %d bytes, over the 4000-byte limit a herdr shell can be typed", tc.len))
			if len(r.Calls) != 0 {
				t.Fatalf("a refused launch ran %q", r.Calls)
			}
			pane, err := c.NewPane(tab, "x", []string{"ok"}, "/wt", true)
			if err != nil || pane != "w1:p2" {
				t.Fatalf("the refusal consumed the fresh root pane: %q, %v", pane, err)
			}
		})
	}
}

func TestHerdrNewPaneClaimTypesTheWorktreeCwd(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
	r.Register(prefix("", "pane", "list", "--workspace", "w1"), fixture(t, "pane_list_w1.json"), 0)
	r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
	c := NewCLI(r, "", map[string]string{}, 2)
	tab, err := c.NewTab("w1", "slaves", "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewPane(tab, "a", []string{"a", "b'c"}, "/wt/it's here", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewPane(tab, "x", []string{"x"}, "/wt2", false); err != nil {
		t.Fatal(err)
	}
	runs := r.CallsMatching(Bin, "pane", "run")
	want := [][]string{
		// The claimed root pane's shell is still at /repo, so it cds first.
		prefix("", "pane", "run", "w1:p2", `cd '/wt/it'\''s here' && exec 'a' 'b'\''c'`),
		// A split pane is opened at its cwd and is never cd-prefixed.
		prefix("", "pane", "run", "w1:p3", `'x'`),
	}
	if !reflect.DeepEqual(runs, want) {
		t.Fatalf("runs:\n got  %q\n want %q", runs, want)
	}

	t.Run("without exec", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.NewPane(tab, "a", []string{"a"}, "/wt", false); err != nil {
			t.Fatal(err)
		}
		runs := r.CallsMatching(Bin, "pane", "run")
		if len(runs) != 1 || runs[0][4] != `cd '/wt' && 'a'` {
			t.Fatalf("runs = %q", runs)
		}
	})
	t.Run("the tab's own cwd is still typed", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.NewPane(tab, "a", []string{"a"}, "/repo", true); err != nil {
			t.Fatal(err)
		}
		runs := r.CallsMatching(Bin, "pane", "run")
		if len(runs) != 1 || runs[0][4] != `cd '/repo' && exec 'a'` {
			t.Fatalf("runs = %q", runs)
		}
	})
	t.Run("an empty cwd types no cd", func(t *testing.T) {
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.NewPane(tab, "a", []string{"a"}, "", true); err != nil {
			t.Fatal(err)
		}
		runs := r.CallsMatching(Bin, "pane", "run")
		if len(runs) != 1 || runs[0][4] != `exec 'a'` {
			t.Fatalf("runs = %q", runs)
		}
	})
}

func TestHerdrNewGroupRecordsItsRootPaneAsFresh(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register(prefix("", "workspace", "create"), fixture(t, "workspace_create.json"), 0)
	c := NewCLI(r, "", map[string]string{}, 2)
	group, err := c.NewGroup("shachar", "/repo")
	if err != nil || group != "w1" {
		t.Fatalf("NewGroup = %q, %v; want w1", group, err)
	}
	if g, ok := c.groupFor("w1:t1"); !ok || g != "w1" {
		t.Fatalf("root tab group = %q, %v; want w1", g, ok)
	}
	r.Calls = nil
	pane, err := c.NewPane("w1:t1", "lead", []string{"lead"}, "/wt", true)
	if err != nil || pane != "w1:p1" {
		t.Fatalf("NewPane = %q, %v; want the root pane w1:p1", pane, err)
	}
	// Claimed, not split, and the NewGroup cwd (/repo) differs from /wt.
	assertCalls(t, r, [][]string{
		prefix("", "pane", "rename", "w1:p1", "lead"),
		prefix("", "pane", "run", "w1:p1", `cd '/wt' && exec 'lead'`),
	})
}

const paneBusy = `{"error":{"code":"pane_busy","message":"pane busy"}}`

func TestHerdrNewPaneClosesThePaneWhenRenameOrRunFails(t *testing.T) {
	// splitSetup returns a CLI that knows w1:t2 from a Snapshot and splits.
	splitSetup := func(t *testing.T, failing string) (*CLI, *process.RecordingRunner) {
		t.Helper()
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
		fail(r, prefix("", "pane", failing), 1, paneBusy)
		c := NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.Snapshot(); err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		return c, r
	}
	// rootSetup returns a CLI holding a fresh root pane (w1:p2) on a new tab.
	rootSetup := func(t *testing.T, failing string) (*CLI, *process.RecordingRunner, multiplexer.TabID) {
		t.Helper()
		r := &process.RecordingRunner{}
		r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
		fail(r, prefix("", "pane", failing), 1, paneBusy)
		c := NewCLI(r, "", map[string]string{}, 2)
		tab, err := c.NewTab("w1", "slaves", "/repo")
		if err != nil {
			t.Fatal(err)
		}
		r.Calls = nil
		return c, r, tab
	}
	splitCalls := [][]string{
		prefix("", "pane", "list", "--workspace", "w1"),
		prefix("", "pane", "split", "w1:p2", "--direction", "right", "--cwd", "/wt", "--no-focus"),
		prefix("", "pane", "rename", "w1:p3", "x"),
	}
	withRun := append(append([][]string{}, splitCalls...), prefix("", "pane", "run", "w1:p3", "'x'"))

	t.Run("split pane, rename fails", func(t *testing.T) {
		c, r := splitSetup(t, "rename")
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		if pane != "" {
			t.Fatalf("pane = %q, want empty", pane)
		}
		assertHerdr(t, err, "herdr pane rename: pane busy (pane_busy)")
		assertCalls(t, r, append(append([][]string{}, splitCalls...), prefix("", "pane", "close", "w1:p3")))
	})
	t.Run("split pane, run fails", func(t *testing.T) {
		c, r := splitSetup(t, "run")
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		if pane != "" {
			t.Fatalf("pane = %q, want empty", pane)
		}
		assertHerdr(t, err, "herdr pane run: pane busy (pane_busy)")
		assertCalls(t, r, append(append([][]string{}, withRun...), prefix("", "pane", "close", "w1:p3")))
	})
	t.Run("claimed root pane, rename fails", func(t *testing.T) {
		c, r, tab := rootSetup(t, "rename")
		_, err := c.NewPane(tab, "x", []string{"x"}, "/repo", true)
		assertHerdr(t, err, "herdr pane rename: pane busy (pane_busy)")
		assertCalls(t, r, [][]string{
			prefix("", "pane", "rename", "w1:p2", "x"),
			prefix("", "pane", "close", "w1:p2"),
		})
		if len(c.fresh) != 0 {
			t.Fatalf("the abandoned root pane was recorded as fresh again: %v", c.fresh)
		}
	})
	t.Run("claimed root pane, run fails", func(t *testing.T) {
		c, r, tab := rootSetup(t, "run")
		_, err := c.NewPane(tab, "x", []string{"x"}, "/repo", true)
		assertHerdr(t, err, "herdr pane run: pane busy (pane_busy)")
		assertCalls(t, r, [][]string{
			prefix("", "pane", "rename", "w1:p2", "x"),
			prefix("", "pane", "run", "w1:p2", "cd '/repo' && exec 'x'"),
			prefix("", "pane", "close", "w1:p2"),
		})
		if len(c.fresh) != 0 {
			t.Fatalf("the abandoned root pane was recorded as fresh again: %v", c.fresh)
		}
	})
	t.Run("a gone pane on close is success", func(t *testing.T) {
		c, r := splitSetup(t, "run")
		fail(r, prefix("", "pane", "close"), 1, fixture(t, "error_pane_not_found.json"))
		_, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		assertHerdr(t, err, "herdr pane run: pane busy (pane_busy)")
	})
	t.Run("a failed close follows the cause on one line", func(t *testing.T) {
		c, r := splitSetup(t, "run")
		fail(r, prefix("", "pane", "close"), 1, `{"error":{"code":"server_gone","message":"no server"}}`)
		_, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		assertHerdr(t, err, "herdr pane run: pane busy (pane_busy); herdr pane close: no server (server_gone)")
		if strings.Contains(err.Error(), "\n") {
			t.Fatalf("err = %q, want one line", err.Error())
		}
	})
	t.Run("a failed close keeps both errors reachable", func(t *testing.T) {
		runErr, closeErr := errors.New("run boom"), errors.New("close boom")
		r := &process.RecordingRunner{}
		scriptSnapshot(t, r, "")
		r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
		c := NewCLI(&verbFailRunner{RecordingRunner: r, fails: map[string]error{"run": runErr, "close": closeErr}}, "", map[string]string{}, 2)
		if _, err := c.Snapshot(); err != nil {
			t.Fatal(err)
		}
		_, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		assertHerdr(t, err, "")
		if !errors.Is(err, runErr) || !errors.Is(err, closeErr) {
			t.Fatalf("err %v must reach both the run error and the close error", err)
		}
		if got, want := r.CallsMatching(Bin, "pane", "close"), [][]string{prefix("", "pane", "close", "w1:p3")}; !reflect.DeepEqual(got, want) {
			t.Fatalf("close calls = %q, want %q", got, want)
		}
	})
	// The runner error cannot say whether herdr admitted the line before
	// failing; this pins only that a run error always closes the pane.
	t.Run("a run error after which herdr may have admitted the line still closes the pane", func(t *testing.T) {
		c, r := splitSetup(t, "run")
		fail(r, prefix("", "pane", "run"), 127, "timed out")
		pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		if pane != "" {
			t.Fatalf("pane = %q, want empty", pane)
		}
		// Describe: the argv herdr was run with, the code, stderr's last line.
		assertHerdr(t, err, `"herdr pane run w1:p3 'x'" exited 127: "timed out"`)
		assertCalls(t, r, append(append([][]string{}, withRun...), prefix("", "pane", "close", "w1:p3")))
	})
	t.Run("abandoning a tab's last pane fails the next NewPane there", func(t *testing.T) {
		c, r, tab := rootSetup(t, "run")
		if _, err := c.NewPane(tab, "x", []string{"x"}, "/repo", true); err == nil {
			t.Fatal("the first NewPane succeeded, want a run failure")
		}
		r.Register(prefix("", "pane", "list", "--workspace", "w1"),
			`{"result":{"type":"pane_list","panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1"}]}}`, 0)
		r.Calls = nil
		_, err := c.NewPane(tab, "y", []string{"y"}, "/repo", true)
		assertHerdr(t, err, "herdr tab w1:t2 has no pane to split")
		assertCalls(t, r, [][]string{prefix("", "pane", "list", "--workspace", "w1")})
	})
	t.Run("a failed split closes nothing", func(t *testing.T) {
		c, r := splitSetup(t, "rename")
		fail(r, prefix("", "pane", "split"), 1, paneBusy)
		_, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", false)
		assertHerdr(t, err, "herdr pane split: pane busy (pane_busy)")
		if got := r.CallsMatching(Bin, "pane", "close"); len(got) != 0 {
			t.Fatalf("a pane was closed though none was made: %q", got)
		}
	})
}

// TestHerdrNewPaneAfterARestartNeverClaimsOrClosesALabelLessPane pins the
// documented decision on CLI.fresh.
func TestHerdrNewPaneAfterARestartNeverClaimsOrClosesALabelLessPane(t *testing.T) {
	const labelLess = `{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1","label":null}`
	const other = `{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1","label":"x"},`
	for _, tc := range []struct {
		name        string
		panes       string
		closeOnExit bool
		wantRun     string
	}{
		{"another tab has a pane too", other + labelLess, true, "exec 'x'"},
		{"the label-less pane is the tab's only pane", labelLess, false, "'x'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			scriptSnapshot(t, r, "")
			r.Register(prefix("", "pane", "list", "--workspace", "w1"),
				`{"result":{"type":"pane_list","panes":[`+tc.panes+`]}}`, 0)
			r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
			c := NewCLI(r, "", map[string]string{EnvInside: "", EnvPaneID: "w1:p1"}, 2)
			pane, err := c.NewPane("w1:t2", "x", []string{"x"}, "/wt", tc.closeOnExit)
			if err != nil || pane != "w1:p3" {
				t.Fatalf("NewPane = %q, %v, want w1:p3", pane, err)
			}
			assertCalls(t, &process.RecordingRunner{Calls: r.CallsMatching(Bin, "pane", "split")},
				[][]string{prefix("", "pane", "split", "w1:p2", "--direction", "right", "--cwd", "/wt", "--no-focus")})
			assertCalls(t, &process.RecordingRunner{Calls: r.CallsMatching(Bin, "pane", "run")},
				[][]string{prefix("", "pane", "run", "w1:p3", tc.wantRun)})
			if got := r.CallsMatching(Bin, "pane", "close"); len(got) != 0 {
				t.Fatalf("a pane was closed: %q", got)
			}
			// The label-less pane may be named only as the split's target:
			// compared as whole argv elements, so w1:p20 never matches.
			for _, call := range r.Calls {
				if !slices.Contains(call, "w1:p2") {
					continue
				}
				if !slices.Contains(call, "split") && !slices.Contains(call, "list") {
					t.Fatalf("w1:p2 was touched: %q", call)
				}
			}
		})
	}
}

// verbFailRunner fails the herdr verbs named in fails with a plain runner
// error, and runs everything else through the embedded RecordingRunner.
type verbFailRunner struct {
	*process.RecordingRunner
	fails map[string]error
}

func (r *verbFailRunner) Run(argv []string, o process.Options) (process.CommandResult, error) {
	if i := slices.Index(argv, "pane"); i >= 0 && i+1 < len(argv) {
		if err, ok := r.fails[argv[i+1]]; ok {
			// Record a defensive copy of the Env map, as RecordingRunner.Run
			// does (copyOptions); maps.Clone keeps a nil Env nil.
			o.Env = maps.Clone(o.Env)
			r.Calls = append(r.Calls, slices.Clone(argv))
			r.CallOptions = append(r.CallOptions, o)
			return process.CommandResult{}, err
		}
	}
	return r.RecordingRunner.Run(argv, o)
}

// errRunner fails every call with a plain error, as a runner would that is
// not a *process.CommandFailed.
type errRunner struct {
	cause error
	calls [][]string
}

func (r *errRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.calls = append(r.calls, argv)
	return process.CommandResult{}, r.cause
}

func TestHerdrRunWrapsANonCommandFailedRunnerError(t *testing.T) {
	cause := errors.New("boom")
	for _, tc := range []struct {
		name string
		call func(t *testing.T, c *CLI) error
		argv []string
		want string
	}{
		{
			name: "RenamePane",
			call: func(_ *testing.T, c *CLI) error { return c.RenamePane("w1:p1", "x") },
			argv: prefix("", "pane", "rename", "w1:p1", "x"),
			want: "herdr pane rename failed: boom",
		},
		{
			// An empty code is never mistaken for pane_not_found.
			name: "ClosePane",
			call: func(_ *testing.T, c *CLI) error { return c.ClosePane("w1:p1", "") },
			argv: prefix("", "pane", "close", "w1:p1"),
			want: "herdr pane close failed: boom",
		},
		{
			name: "DumpScreen",
			call: func(t *testing.T, c *CLI) error {
				out, err := c.DumpScreen("w1:p1")
				if out != "" {
					t.Fatalf("DumpScreen = %q, want empty", out)
				}
				return err
			},
			argv: prefix("", "pane", "read", "w1:p1", "--source", "visible"),
			want: "herdr pane read failed: boom",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &errRunner{cause: cause}
			err := tc.call(t, NewCLI(r, "", map[string]string{}, 2))
			assertHerdr(t, err, tc.want)
			if !errors.Is(err, cause) {
				t.Fatalf("err %v does not wrap the runner's cause", err)
			}
			if want := [][]string{tc.argv}; !reflect.DeepEqual(r.calls, want) {
				t.Fatalf("calls:\n got  %q\n want %q", r.calls, want)
			}
		})
	}
}

func TestHerdrCodedErrorTextIsCappedAtErrorCapCodePoints(t *testing.T) {
	msg := strings.Repeat("é", errorCap+50)
	code := strings.Repeat("c", errorCap+50)
	r := &process.RecordingRunner{}
	fail(r, prefix("", "pane", "rename"), 1, `{"error":{"code":"`+code+`","message":"`+msg+`"}}`)
	err := NewCLI(r, "", map[string]string{}, 2).RenamePane("w1:p1", "x")
	want := "herdr pane rename: " + strings.Repeat("é", errorCap) + " (" + strings.Repeat("c", errorCap) + ")"
	assertHerdr(t, err, want)
	if !utf8.ValidString(err.Error()) {
		t.Fatalf("error text is not valid UTF-8: %q", err.Error())
	}
}

func TestHerdrWriteCharsSkipsEnterWhenSendTextFails(t *testing.T) {
	t.Run("send-text fails", func(t *testing.T) {
		r := &process.RecordingRunner{}
		fail(r, prefix("", "pane", "send-text"), 1, fixture(t, "error_pane_not_found.json"))
		err := NewCLI(r, "", map[string]string{}, 2).WriteChars("w1:p99", "hi")
		assertHerdr(t, err, "herdr pane send-text: pane w1:p99 not found (pane_not_found)")
		assertCalls(t, r, [][]string{prefix("", "pane", "send-text", "w1:p99", "hi")})
	})
	t.Run("control: nothing fails", func(t *testing.T) {
		r := &process.RecordingRunner{}
		if err := NewCLI(r, "", map[string]string{}, 2).WriteChars("w1:p1", "hi"); err != nil {
			t.Fatal(err)
		}
		assertCalls(t, r, [][]string{
			prefix("", "pane", "send-text", "w1:p1", "hi"),
			prefix("", "pane", "send-keys", "w1:p1", "Enter"),
		})
	})
}

// lockedRunner serialises a RecordingRunner, which is not goroutine-safe.
type lockedRunner struct {
	mu sync.Mutex
	r  *process.RecordingRunner
}

func (l *lockedRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Run(argv, opts)
}

func TestHerdrConcurrentNewPaneClaimsTheFreshRootPaneOnce(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register(prefix("", "tab", "create"), fixture(t, "tab_create.json"), 0)
	scriptSnapshot(t, r, "")
	r.Register(prefix("", "pane", "split"), fixture(t, "pane_split.json"), 0)
	c := NewCLI(&lockedRunner{r: r}, "", map[string]string{}, 2)
	tab, err := c.NewTab("w1", "slaves", "/repo")
	if err != nil {
		t.Fatal(err)
	}
	const panes, snaps = 8, 4
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		got   = make([]string, panes)
		errsN = make([]error, panes+snaps)
	)
	for i := 0; i < panes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errsN[i] = c.NewPane(tab, "p", []string{"p"}, "/repo", true)
		}()
	}
	for i := 0; i < snaps; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errsN[panes+i] = c.Snapshot()
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errsN {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	claimed, split := 0, 0
	for _, p := range got {
		switch p {
		case "w1:p2":
			claimed++
		case "w1:p3":
			split++
		default:
			t.Fatalf("unexpected pane %q", p)
		}
	}
	if claimed != 1 || split != panes-1 {
		t.Fatalf("claimed %d, split %d; want 1 and %d", claimed, split, panes-1)
	}
	if n := len(r.CallsMatching(Bin, "pane", "split")); n != panes-1 {
		t.Fatalf("splits = %d, want %d", n, panes-1)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.fresh) != 0 {
		t.Fatalf("fresh = %v, want empty", c.fresh)
	}
}

func TestPaneIDFromEnvReadsOnlyTheHerdrVariable(t *testing.T) {
	if got := PaneIDFromEnv(map[string]string{EnvPaneID: "w1:p3"}); got != "w1:p3" {
		t.Fatalf("PaneIDFromEnv = %q, want w1:p3", got)
	}
	if got := PaneIDFromEnv(map[string]string{"ZELLIJ_PANE_ID": "3"}); got != "" {
		t.Fatalf("PaneIDFromEnv(zellij env) = %q, want empty", got)
	}
	c := NewCLI(&process.RecordingRunner{}, "", map[string]string{EnvPaneID: "w1:p1"}, 2)
	if got := c.PaneIDFromEnv(map[string]string{EnvPaneID: "w2:p2"}); got != "w2:p2" {
		t.Fatalf("CLI.PaneIDFromEnv = %q, want w2:p2", got)
	}
}

// A named herdr session exports HERDR_SESSION=<name> into its panes; the
// default session exports none (measured on herdr 0.9.5, tevel-mmt3jw.90).
// Pane ids repeat across sessions, so the CLI names a pane only when the
// environment's session is the one the client is bound to, and an unbound
// client (the default session) names only a pane with no HERDR_SESSION.
func TestCLIPaneIDFromEnvRequiresTheBoundSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session string
		client  map[string]string
		env     map[string]string
		want    string
	}{
		{name: "named session matches", session: "fleet-S",
			env: map[string]string{EnvPaneID: "w1:p3", EnvSession: "fleet-S"}, want: "w1:p3"},
		{name: "session from client env matches", client: map[string]string{EnvSession: "fleet-S"},
			env: map[string]string{EnvPaneID: "w1:p3", EnvSession: "fleet-S"}, want: "w1:p3"},
		{name: "another named session", session: "fleet-S",
			env: map[string]string{EnvPaneID: "w1:p3", EnvSession: "fleet-T"}},
		{name: "default-session pane, named client", session: "fleet-S",
			env: map[string]string{EnvPaneID: "w1:p3"}},
		{name: "default session matches",
			env: map[string]string{EnvPaneID: "w1:p3"}, want: "w1:p3"},
		{name: "named-session pane, default client",
			env: map[string]string{EnvPaneID: "w1:p3", EnvSession: "fleet-T"}},
		{name: "no pane variable", session: "fleet-S",
			env: map[string]string{EnvSession: "fleet-S"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			if client == nil {
				client = map[string]string{}
			}
			c := NewCLI(&process.RecordingRunner{}, tc.session, client, 2)
			if got := c.PaneIDFromEnv(tc.env); got != tc.want {
				t.Fatalf("CLI.PaneIDFromEnv(%v) = %q, want %q", tc.env, got, tc.want)
			}
			if got := PaneIDFromEnvInSession(tc.env, c.session); got != tc.want {
				t.Fatalf("PaneIDFromEnvInSession(%v, %q) = %q, want %q", tc.env, c.session, got, tc.want)
			}
		})
	}
}
