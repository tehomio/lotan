package herdrcore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/herdrapp"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

// herdrAppReply is one measured herdr-app 0.1.15 reply, read from the
// herdrapp package's testdata, where Research recorded it.
func herdrAppReply(t *testing.T, probe string) process.CommandResult {
	t.Helper()
	read := func(ext string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", "herdrapp", "testdata", probe+"."+ext))
		if err != nil {
			t.Fatalf("read recorded herdr-app reply: %v", err)
		}
		return string(b)
	}
	code, err := strconv.Atoi(strings.TrimSpace(read("exit")))
	if err != nil {
		t.Fatalf("exit code of %s: %v", probe, err)
	}
	return process.CommandResult{ReturnCode: code, Stdout: read("stdout"), Stderr: read("stderr")}
}

// run drives the fake directly at the Runner boundary.
func run(t *testing.T, f *FakeHC, noCheck bool, argv ...string) (process.CommandResult, error) {
	t.Helper()
	return f.Run(argv, process.Options{NoCheck: noCheck})
}

func TestFakeHCRunListLabelKillRemove(t *testing.T) {
	f := NewFakeHC()
	res, err := run(t, f, false, Bin, "run", "--bg", "--json", "--name", "w1", "--cwd=/tmp/x",
		"--no-parent", "--no-notify", "--label", "k=v", "--label=a=b=c", "--", "echo", "--hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var started struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &started); err != nil || started.Address == "" {
		t.Fatalf("run reply %q: %v", res.Stdout, err)
	}
	addr := started.Address
	term := terminal(t, f, addr)
	if term.Name != "w1" || term.Cwd != "/tmp/x" || !reflect.DeepEqual(term.Argv, []string{"echo", "--hi"}) ||
		!term.NoParent || term.Notify || !reflect.DeepEqual(term.Labels, map[string]string{"k": "v", "a": "b=c"}) {
		t.Errorf("started terminal = %+v", term)
	}
	if _, err := run(t, f, false, Bin, "run", "--bg", "--json", "--name=w1", "--", "x"); err == nil {
		t.Error("a second terminal named w1 was started")
	} else {
		var failed *process.CommandFailed
		if !errors.As(err, &failed) || !strings.Contains(failed.Result.Stderr, `"kind":"name_taken"`) {
			t.Errorf("name collision = %v, want CommandFailed with kind name_taken", err)
		}
	}

	// ls lists live terminals WITHOUT labels, as hc 0.1.20 does.
	res, _ = run(t, f, false, Bin, "ls", "--json")
	var listed struct {
		HiddenFinished int              `json:"hidden_finished"`
		Terminals      []map[string]any `json:"terminals"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &listed); err != nil || len(listed.Terminals) != 1 {
		t.Fatalf("ls = %q, %v", res.Stdout, err)
	}
	if _, ok := listed.Terminals[0]["labels"]; ok || listed.Terminals[0]["address"] != addr {
		t.Errorf("ls entry = %v, want %s and no labels", listed.Terminals[0], addr)
	}

	// get shows labels; label sets and (with an empty value) removes.
	if _, err := run(t, f, false, Bin, "label", "--json", "--", addr, "k=", "n=1"); err != nil {
		t.Fatalf("label: %v", err)
	}
	res, _ = run(t, f, false, Bin, "get", "--json", "--", addr)
	var got struct {
		Labels map[string]string `json:"labels"`
		State  string            `json:"state"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &got); err != nil ||
		!reflect.DeepEqual(got.Labels, map[string]string{"a": "b=c", "n": "1"}) || got.State != "live" {
		t.Errorf("get after label = %q, %v", res.Stdout, err)
	}

	// rm refuses a live terminal; kill finishes it; ls hides it; rm removes it.
	if _, err := run(t, f, false, Bin, "rm", "--json", "--", addr); err == nil {
		t.Error("rm removed a live terminal")
	}
	if _, err := run(t, f, false, Bin, "kill", "--json", "--", addr); err != nil {
		t.Fatalf("kill: %v", err)
	}
	res, _ = run(t, f, false, Bin, "ls", "--json")
	if err := json.Unmarshal([]byte(res.Stdout), &listed); err != nil || len(listed.Terminals) != 0 || listed.HiddenFinished != 1 {
		t.Errorf("ls after kill = %q", res.Stdout)
	}
	res, _ = run(t, f, false, Bin, "ls", "--all", "--json", "--label=n=1")
	if err := json.Unmarshal([]byte(res.Stdout), &listed); err != nil || len(listed.Terminals) != 1 || listed.Terminals[0]["state"] != "finished" {
		t.Errorf("ls --all --label=n=1 after kill = %q", res.Stdout)
	}
	if _, err := run(t, f, false, Bin, "rm", "--json", "--", addr); err != nil {
		t.Fatalf("rm: %v", err)
	}
	if hasTerminal(f, addr) {
		t.Error("rm left the terminal")
	}

	// A gone terminal answers with hc's measured not_found reply.
	measured, err := os.ReadFile(filepath.Join("testdata", "get_not_found.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	res, err = run(t, f, true, Bin, "get", "--json", "--", "tzz999")
	if err != nil || res.ReturnCode != 3 || res.Stdout != "" || res.Stderr != string(measured) {
		t.Errorf("get of a gone terminal = %+v, %v; want exit 3 and stderr %q", res, err, measured)
	}
	if _, err := run(t, f, false, Bin, "read", "--", "tzz999"); err == nil {
		t.Error("read of a gone terminal succeeded without NoCheck")
	}
}

func TestCLISatisfiesClientThroughFakeHC(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha", LabelSpace: "spe1"})
	var c multiplexer.Client = NewCLI(f, homeEnv(home), 2, testMarkers)
	if err := c.RequireInside(); err != nil {
		t.Fatalf("RequireInside: %v", err)
	}
	id, err := c.HomePaneID()
	if err != nil || id != home {
		t.Fatalf("HomePaneID = %q, %v", id, err)
	}
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	homePane, ok := snap.Pane(home)
	if !ok || homePane.HomeName != "alpha" {
		t.Fatalf("home pane = %+v", homePane)
	}
	tab, err := c.NewTab(homePane.Group, "alpha-slaves-1", "/repo")
	if err != nil {
		t.Fatal(err)
	}
	pane, err := c.NewPane(tab, "tevel-a: one", []string{"pi"}, "/repo", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RenamePane(pane, "tevel-a: one [!]"); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameTab(tab, "alpha-slaves-1 [!]"); err != nil {
		t.Fatal(err)
	}
	snap, err = c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if panes := snap.PanesInTab(tab); len(panes) != 1 || panes[0].Title != "tevel-a: one [!]" || panes[0].TabName != "alpha-slaves-1 [!]" {
		t.Errorf("worker = %+v", panes)
	}
	if c.PaneIDFromEnv(map[string]string{EnvTerminalID: pane, EnvTerminalSocket: "/run/hc-test.sock"}) != pane {
		t.Error("a worker's own environment does not name its pane")
	}
	if err := c.ClosePane(pane, home); err != nil {
		t.Fatal(err)
	}
	snap, err = c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.Tab(tab); ok || len(snap.Panes) != 1 {
		t.Errorf("after close: tabs %+v panes %+v", snap.Tabs, snap.Panes)
	}
	if labels := terminal(t, f, home).Labels; labels[LabelSpace] != "spe1" || labels[LabelFleet] != "alpha" {
		t.Errorf("home labels disturbed: %v", labels)
	}
}

func TestFakeHCHerdrAppNoWindowReplyMatchesRecordedReply(t *testing.T) {
	status := herdrAppReply(t, "status-no-window-no-such-file")
	do := herdrAppReply(t, "do-tab-rename-no-window")
	f := NewFakeHC()
	for _, tc := range []struct {
		argv []string
		want process.CommandResult
	}{
		{[]string{"herdr-app", "status"}, status},
		{[]string{"herdr-app", "do", "tab.rename", `{"id":"tab-1","name":"x"}`}, do},
	} {
		res, err := f.Run(tc.argv, process.Options{NoCheck: true})
		if err != nil || res.ReturnCode != tc.want.ReturnCode || res.Stdout != tc.want.Stdout || res.Stderr != tc.want.Stderr {
			t.Errorf("NoCheck %q = %+v, %v; want exit %d stdout %q stderr %q", tc.argv, res, err,
				tc.want.ReturnCode, tc.want.Stdout, tc.want.Stderr)
		}
		if tc.want.ReturnCode != 2 || tc.want.Stdout != "" ||
			!strings.HasSuffix(strings.TrimSpace(tc.want.Stderr), "No such file or directory (os error 2)") {
			t.Errorf("recorded reply %+v is not the measured exit-2 no-window reply", tc.want)
		}
		_, err = f.Run(tc.argv, process.Options{})
		var failed *process.CommandFailed
		if !errors.As(err, &failed) || failed.Result.ReturnCode != tc.want.ReturnCode ||
			failed.Result.Stdout != tc.want.Stdout || failed.Result.Stderr != tc.want.Stderr {
			t.Errorf("checked %q = %v; want *process.CommandFailed carrying the recorded reply", tc.argv, err)
		}
	}
	if got := callsOf(f, "herdr-app", "do"); len(got) != 2 {
		t.Errorf("herdr-app do calls recorded = %q, want both", got)
	}
}

func TestFakeHCNoWindowReplySkipsRealHerdrAppRenameTab(t *testing.T) {
	f := NewFakeHC()
	if err := herdrapp.NewClient(f, map[string]string{}).RenameTab("tab-1", "alpha-slaves-1"); err != nil {
		t.Fatalf("RenameTab over a default FakeHC = %v, want nil (no window)", err)
	}
	if want := [][]string{{"herdr-app", "status"}}; !reflect.DeepEqual(f.Calls(), want) {
		t.Errorf("calls = %q, want exactly %q", f.Calls(), want)
	}
}

func TestFakeHCWindowLetsRealHerdrAppRenameTab(t *testing.T) {
	f := NewFakeHC()
	f.SetWindow(true)
	if err := herdrapp.NewClient(f, map[string]string{}).RenameTab("tab-1", "alpha-slaves-1"); err != nil {
		t.Fatalf("RenameTab with a window = %v, want nil", err)
	}
	want := [][]string{
		{"herdr-app", "status"},
		{"herdr-app", "do", "tab.rename", `{"id":"tab-1","name":"alpha-slaves-1"}`},
	}
	if !reflect.DeepEqual(f.Calls(), want) {
		t.Errorf("calls = %q, want exactly %q", f.Calls(), want)
	}
	res, err := f.Run([]string{"herdr-app", "status"}, process.Options{})
	if err != nil || res.ReturnCode != 0 || res.Stderr != "" || strings.Contains(res.Stdout, "no Herdr window at") {
		t.Errorf("status with a window = %+v, %v", res, err)
	}
}

// fixture reads one recorded hc 0.1.20 reply (see testdata/README.md).
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRecordedHCRepliesParse(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "server", "status"}, fixture(t, "server_status.json"), 0)
	c := NewCLI(r, headlessEnv(), 2, nil)
	got, err := c.ServerInstance(multiplexer.AskServer)
	var status struct {
		Core   struct{ ID string }
		Holder struct{ Instance string }
	}
	if jerr := json.Unmarshal([]byte(fixture(t, "server_status.json")), &status); jerr != nil {
		t.Fatal(jerr)
	}
	if want := status.Core.ID + "/" + status.Holder.Instance; err != nil || got != want || status.Core.ID == "" {
		t.Errorf("ServerInstance(recorded) = %q, %v; want %q", got, err, want)
	}

	// The recorded ls carries no labels, so each live terminal is read with
	// get; the recorded get of a foreign terminal keeps nothing.
	r = &process.RecordingRunner{}
	r.Register([]string{Bin, "ls"}, fixture(t, "ls.json"), 0)
	r.Register([]string{Bin, "get"}, fixture(t, "get_live.json"), 0)
	snap, err := NewCLI(r, headlessEnv(), 2, nil).Snapshot()
	if err != nil || len(snap.Panes) != 0 {
		t.Errorf("Snapshot(recorded) = %+v, %v; want no panes", snap, err)
	}
	if gets := r.CallsMatching(Bin, "get"); len(gets) != 3 {
		t.Errorf("recorded ls of 3 live terminals led to gets %q", gets)
	}

	// hc's recorded not_found reply reads as a gone terminal.
	r = &process.RecordingRunner{}
	r.Responses = append(r.Responses, process.Response{Prefix: []string{Bin, "read"}, Result: process.CommandResult{
		ReturnCode: 3, Stderr: fixture(t, "get_not_found.stderr"),
	}})
	if out, err := NewCLI(r, headlessEnv(), 2, nil).DumpScreen("tzz999"); out != "" || err != nil {
		t.Errorf("DumpScreen(recorded not_found) = %q, %v", out, err)
	}
}

func TestTrailingDataAfterJSONIsRefused(t *testing.T) {
	status := strings.TrimSpace(fixture(t, "server_status.json"))
	for _, reply := range []string{status + " {}", status + "\nnope", `{"core":{"id":"a"},"holder":null}`, `{"core":{"id":"a"}}`} {
		r := &process.RecordingRunner{}
		r.Register([]string{Bin, "server", "status"}, reply, 0)
		got, err := NewCLI(r, headlessEnv(), 2, nil).ServerInstance(multiplexer.AskServer)
		assertHerdrCore(t, "ServerInstance("+reply+")", err)
		if got != "" {
			t.Errorf("ServerInstance(%q) = %q, want \"\"", reply, got)
		}
	}
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "ls"}, `{"hidden_finished":0,"terminals":[]} {"terminals":[]}`, 0)
	_, err := NewCLI(r, headlessEnv(), 2, nil).Snapshot()
	assertHerdrCore(t, "Snapshot of an ls reply with trailing data", err)
}

func TestClosePaneRetriesRemoveWhileTerminalIsStillLive(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{Bin, "get"}, `{"address":"t5","state":"live","labels":{"shachar.fleet":"alpha","shachar.bead":"b"}}`, 0)
	live := process.CommandResult{ReturnCode: 1, Stderr: `{"error":{"kind":"live","message":"t5 is still running"}}` + "\n"}
	r.Register([]string{Bin, "rm"}, `{"removed":"t5"}`, 0)
	r.Responses = append(r.Responses, process.Response{Prefix: []string{Bin, "rm"}, Result: live})
	c := NewCLI(r, headlessEnv(), 2, nil)
	pauses := 0
	c.pause = func(d time.Duration) {
		pauses++
		if pauses == 2 {
			// The terminal finishes: later removals succeed.
			r.Responses = r.Responses[:len(r.Responses)-1]
		}
	}
	if err := c.ClosePane("t5", ""); err != nil {
		t.Fatalf("ClosePane = %v", err)
	}
	if rms := r.CallsMatching(Bin, "rm"); len(rms) != 3 || pauses != 2 {
		t.Errorf("rm calls %q after %d pauses, want 3 after 2", rms, pauses)
	}
}

// keysOf is the top-level keys of a JSON object.
func keysOf(t *testing.T, raw string) map[string]bool {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("not a JSON object: %q: %v", raw, err)
	}
	keys := map[string]bool{}
	for k := range obj {
		keys[k] = true
	}
	return keys
}

// TestFakeHCRepliesHaveRecordedShapes holds FakeHC's replies to the recorded
// hc 0.1.20 ones: every key FakeHC prints in an ls entry or a get reply is a
// key hc printed there, and the usage error has hc's exit code.
func TestFakeHCRepliesHaveRecordedShapes(t *testing.T) {
	var recordedLs struct {
		Terminals []json.RawMessage `json:"terminals"`
	}
	if err := json.Unmarshal([]byte(fixture(t, "ls_all.json")), &recordedLs); err != nil {
		t.Fatal(err)
	}
	lsKeys := map[string]bool{}
	for _, entry := range recordedLs.Terminals {
		for k := range keysOf(t, string(entry)) {
			lsKeys[k] = true
		}
	}
	getKeys := keysOf(t, fixture(t, "get_live.json"))
	for k := range keysOf(t, fixture(t, "get_finished.json")) {
		getKeys[k] = true
	}

	f := NewFakeHC()
	addr := f.AddTerminal("named", map[string]string{"k": "v"})
	f.AddTerminal("", nil)
	f.Finish(addr)
	res, err := run(t, f, false, Bin, "ls", "--all", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var fakeLs struct {
		Terminals []json.RawMessage `json:"terminals"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &fakeLs); err != nil || len(fakeLs.Terminals) != 2 {
		t.Fatalf("fake ls --all = %q, %v", res.Stdout, err)
	}
	if got := keysOf(t, res.Stdout); !reflect.DeepEqual(got, keysOf(t, fixture(t, "ls_all.json"))) {
		t.Errorf("fake ls keys %v, recorded %v", got, keysOf(t, fixture(t, "ls_all.json")))
	}
	for _, entry := range fakeLs.Terminals {
		for k := range keysOf(t, string(entry)) {
			if !lsKeys[k] {
				t.Errorf("fake ls entry key %q is not in the recorded ls entries", k)
			}
		}
	}
	res, err = run(t, f, false, Bin, "get", "--json", "--", addr)
	if err != nil {
		t.Fatal(err)
	}
	for k := range keysOf(t, res.Stdout) {
		if !getKeys[k] {
			t.Errorf("fake get key %q is not in the recorded get replies", k)
		}
	}
	res, _ = run(t, f, true, Bin, "ls", "--json", "--label", "nolabel")
	if want := strings.TrimSpace(fixture(t, "ls_usage.exit")); strconv.Itoa(res.ReturnCode) != want ||
		!strings.Contains(res.Stderr, `"kind":"usage"`) || !strings.Contains(fixture(t, "ls_usage.stderr"), `"kind":"usage"`) {
		t.Errorf("fake usage error = %+v, want exit %s and kind usage", res, want)
	}
}
