package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/tracker"
)

func stubTracker(t *testing.T, res tracker.Result) *[]tracker.Request {
	t.Helper()
	var got []tracker.Request
	prev := trackerCommit
	trackerCommit = func(_ process.Runner, req tracker.Request) tracker.Result {
		got = append(got, req)
		return res
	}
	t.Cleanup(func() { trackerCommit = prev })
	return &got
}

func TestTrackerCommitDurable(t *testing.T) {
	res := tracker.Result{Point: tracker.PointClaim, Mode: "server", Durable: true, Committed: true, Attempts: []string{"a"}}
	got := stubTracker(t, res)
	code, out, errs := runCapture(t, "tracker", "commit", "--repo", "/r", "--point", "claim", "--message", "m", "--bead", "x")
	want, _ := json.Marshal(res)
	if code != 0 || out != string(want)+"\n" || errs != "" {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	req := (*got)[0]
	if req.Repo != "/r" || req.Point != tracker.PointClaim || req.Message != "m" || req.Bead != "x" {
		t.Fatalf("request %+v", req)
	}
}

func TestTrackerCommitNotDurable(t *testing.T) {
	stubTracker(t, tracker.Result{Point: tracker.PointHandoff, Reason: "push-failed"})
	code, out, _ := runCapture(t, "tracker", "commit", "--point", "handoff", "--message", "m")
	var res tracker.Result
	if code != 2 || json.Unmarshal([]byte(out), &res) != nil || res.Reason != "push-failed" || !strings.HasSuffix(out, "}\n") {
		t.Fatalf("code %d out %q", code, out)
	}
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, `"attempts":[]`) {
		t.Fatalf("out %q", out)
	}
}

func TestTrackerCommitUsageErrors(t *testing.T) {
	got := stubTracker(t, tracker.Result{Durable: true})
	cases := [][]string{
		{"tracker"},
		{"tracker", "nope"},
		{"tracker", "commit", "--message", "m"},
		{"tracker", "commit", "--point", "claim"},
		{"tracker", "commit", "--point", "claim", "--message", "  "},
		{"tracker", "commit", "--point", "bogus", "--message", "m"},
		{"tracker", "commit", "--point", "claim", "--message", "m", "--bead", "-bad"},
		{"tracker", "commit", "--point", "claim", "--message", "m", "--bead", "a b"},
		{"tracker", "commit", "--point", "claim", "--message", "m", "extra"},
	}
	for _, argv := range cases {
		code, out, errs := runCapture(t, argv...)
		if code != 2 || out != "" || !strings.Contains(errs, "usage: ") {
			t.Errorf("%v: code %d out %q err %q", argv, code, out, errs)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("committed on usage error: %+v", *got)
	}
}

func TestTrackerCommitIsLoopIndependent(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LOTAN_RUN", "")
	if err := os.Unsetenv("LOTAN_RUN"); err != nil {
		t.Fatal(err)
	}
	stubTracker(t, tracker.Result{Point: tracker.PointInterval, Durable: true})
	code, out, errs := runCapture(t, "tracker", "commit", "--point", "interval", "--message", "m")
	if code != 0 || errs != "" || !strings.HasPrefix(out, "{") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	entries, _ := os.ReadDir(".")
	if len(entries) != 0 {
		t.Fatalf("command wrote to cwd: %v", entries)
	}
}

// userLayerRepo is a temp repository under a fresh HOME whose user layer
// (~/.lotan/overlay/config.toml) holds body.
func userLayerRepo(t *testing.T, body string) string {
	t.Helper()
	home := fitHome(t)
	t.Setenv("HOME", home)
	dir := t.TempDir()
	layout, err := config.ResolveLayout(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.UserLayerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.UserLayerDir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestTrackerCommitSeamFollowsAUserLayerLocalIdentity(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "dolt", "status"}, `{"mode":"embedded"}`, 0)
	runner.Register([]string{"bd", "dolt", "commit"}, "", 0)
	res := trackerCommit(runner, tracker.Request{
		Point: tracker.PointClaim, Message: "m", Repo: userLayerRepo(t, "[tracker]\nshape = \"local\"\n"),
	})
	if !res.Durable || !res.Committed || res.Mode != "embedded" || res.Pushed || res.Reason != "" {
		t.Fatalf("result %+v", res)
	}
	if len(runner.CallsMatching("bd", "dolt", "remote")) != 0 || len(runner.CallsMatching("bd", "dolt", "push")) != 0 {
		t.Fatalf("ran a remote or push command: %v", runner.Calls)
	}
}

func TestTrackerCommitSeamRefusesAnInvalidUserLayerIdentity(t *testing.T) {
	runner := &process.RecordingRunner{}
	res := trackerCommit(runner, tracker.Request{
		Point: tracker.PointClaim, Message: "m", Repo: userLayerRepo(t, "[tracker]\nshape = \"server\"\n"),
	})
	if res.Durable || res.Reason != "identity-invalid" || len(runner.Calls) != 0 {
		t.Fatalf("result %+v calls %v", res, runner.Calls)
	}
}
