package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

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
