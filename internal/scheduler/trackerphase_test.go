package scheduler

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/tracker"
)

const trackerServerStatus = `{"mode":"external","running":true,"host":"db.example.test","port":3307,"database":"beads"}`

// trackerHome gives the test a private HOME, so the tracker identity is read
// from its user layers and never from the real ~/.lotan.
func trackerHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// writeTrackerIdentity sets the server tracker identity for root, a directory
// the calling test created: the shape, host and port in the user layer
// ~/.lotan/overlay/config.toml and the database in root's .beads/metadata.json.
func writeTrackerIdentity(t *testing.T, root string) {
	t.Helper()
	trackerHome(t)
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.UserLayerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "[tracker]\nshape = \"server\"\nserver_host = \"db.example.test\"\nserver_port = 3307\n"
	if err := os.WriteFile(filepath.Join(layout.UserLayerDir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, config.TrackerMetadataRelPath), []byte(`{"dolt_database":"beads"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTrackerWorld(t *testing.T) *world {
	t.Helper()
	return newWorld(t, worldConfig(func(c *config.Config) { c.Tracker.CommitIntervalSeconds = 300 }))
}

func bdCalls(w *world) [][]string {
	var out [][]string
	for _, c := range w.Runner.Calls {
		if len(c) > 0 && c[0] == "bd" {
			out = append(out, c)
		}
	}
	return out
}

func TestTrackerIntervalOffNeverCallsBd(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) { c.Tracker.CommitIntervalSeconds = 0 }))
	w.tick()
	w.advance(time.Hour)
	w.tick()
	if got := bdCalls(w); len(got) != 0 {
		t.Errorf("bd called with the phase off: %v", got)
	}
}

func TestTrackerIntervalFirstTickStampsWithoutCommitting(t *testing.T) {
	w := newTrackerWorld(t)
	w.tick()
	if got := bdCalls(w); len(got) != 0 {
		t.Errorf("first tick called bd: %v", got)
	}
	w.advance(time.Minute)
	w.tick()
	if got := bdCalls(w); len(got) != 0 {
		t.Errorf("tick inside the interval called bd: %v", got)
	}
}

func TestTrackerIntervalDueCommitsADirtyServer(t *testing.T) {
	w := newTrackerWorld(t)
	w.S.Config.RepoRoot = t.TempDir()
	writeTrackerIdentity(t, w.S.Config.RepoRoot)
	w.Runner.Register([]string{"bd", "dolt", "status"}, trackerServerStatus, 0)
	w.Runner.Register([]string{"bd", "sql"}, `[{"table_name":"issues"}]`, 0)
	w.tick()
	w.advance(301 * time.Second)
	w.tick()
	if got := w.Runner.CallsMatching("bd", "dolt", "status", "--json"); len(got) != 1 {
		t.Errorf("status probes = %v", got)
	}
	commit := w.Runner.CallsMatching("bd", "dolt", "commit")
	if len(commit) != 1 || !slices.Equal(commit[0], []string{"bd", "dolt", "commit", "-m", "lotan interval: scheduled tracker commit"}) {
		t.Errorf("commit calls = %v", commit)
	}
	// The clock was stamped: the next tick inside the interval is quiet.
	w.advance(time.Second)
	w.tick()
	if got := w.Runner.CallsMatching("bd", "dolt", "commit"); len(got) != 1 {
		t.Errorf("committed again inside the interval: %v", got)
	}
}

func TestTrackerIntervalDefaultLocalShapeCommitsAnEmbeddedTracker(t *testing.T) {
	trackerHome(t)
	w := newTrackerWorld(t)
	w.S.Config.RepoRoot = t.TempDir()
	w.Runner.Register([]string{"bd", "dolt", "status"}, `{"mode":"embedded"}`, 0)
	w.tick()
	w.advance(301 * time.Second)
	report := &TickReport{}
	w.S.commitTrackerInterval(report)
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none for the built-in local shape", report.Errors)
	}
	commit := w.Runner.CallsMatching("bd", "dolt", "commit")
	if len(commit) != 1 || !slices.Equal(commit[0], []string{"bd", "dolt", "commit", "-m", "lotan interval: scheduled tracker commit"}) {
		t.Errorf("commit calls = %v", commit)
	}
}

func TestTrackerIntervalNotDurableLandsInReportErrors(t *testing.T) {
	old := trackerCommit
	t.Cleanup(func() { trackerCommit = old })
	var req tracker.Request
	trackerCommit = func(_ process.Runner, r tracker.Request) tracker.Result {
		req = r
		return tracker.Result{Durable: false, Reason: "commit-failed"}
	}
	w := newTrackerWorld(t)
	w.tick()
	w.advance(301 * time.Second)
	report := w.tick()
	if !slices.ContainsFunc(report.Errors, func(e string) bool {
		return strings.HasPrefix(e, "tracker interval commit: commit-failed")
	}) {
		t.Errorf("errors = %v", report.Errors)
	}
	if req.Point != tracker.PointInterval || req.Repo != w.S.Config.RepoRoot {
		t.Errorf("request = %+v", req)
	}
}

func TestTrackerIntervalCapsEveryBdTimeout(t *testing.T) {
	w := newTrackerWorld(t)
	w.S.Config.RepoRoot = t.TempDir()
	writeTrackerIdentity(t, w.S.Config.RepoRoot)
	w.Runner.Register([]string{"bd", "dolt", "status"}, trackerServerStatus, 0)
	w.Runner.Register([]string{"bd", "sql"}, `[{"table_name":"issues"}]`, 0)
	w.Runner.Register([]string{"bd", "dolt", "commit"}, "i/o timeout", 1)
	w.tick()
	w.advance(301 * time.Second)
	w.tick()
	n := 0
	for i, c := range w.Runner.Calls {
		if len(c) == 0 || c[0] != "bd" {
			continue
		}
		n++
		got := w.Runner.CallOptions[i].Timeout
		if got <= 0 || got != trackerIntervalCallTimeout {
			t.Errorf("call %v timeout = %v, want %v", c, got, trackerIntervalCallTimeout)
		}
	}
	if n != 4 {
		t.Errorf("bd calls = %v, want 4 (status, sql, commit, sql)", bdCalls(w))
	}
}

func TestTrackerIntervalHungBdIsBoundedOnTheTickPath(t *testing.T) {
	shimDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "bd.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logPath + "'\n" +
		"case \"$*\" in\n" +
		"*\"dolt status\"*) echo '" + trackerServerStatus + "' ;;\n" +
		"sql*) echo '[{\"table_name\":\"issues\"}]' ;;\n" +
		"*) exec sleep 30 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(shimDir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+":"+os.Getenv("PATH"))
	old := trackerIntervalCallTimeout
	t.Cleanup(func() { trackerIntervalCallTimeout = old })
	// 1s, not less: the fast status/sql shim calls share the cap and must
	// not time out under CPU starvation. Worst case is the one hung commit
	// (~1s) plus three fast calls, far under the 5s bound and the 30s hang.
	trackerIntervalCallTimeout = time.Second

	w := newTrackerWorld(t)
	w.S.Runner = process.Default
	w.S.Config.RepoRoot = t.TempDir()
	writeTrackerIdentity(t, w.S.Config.RepoRoot)
	w.S.commitTrackerInterval(&TickReport{})
	w.advance(301 * time.Second)
	report := &TickReport{}
	start := time.Now()
	w.S.commitTrackerInterval(report)
	elapsed := time.Since(start)
	if elapsed >= 5*time.Second {
		t.Errorf("interval commit blocked the tick for %v", elapsed)
	}
	if !slices.Equal(report.Errors, []string{"tracker interval commit: commit-failed"}) {
		t.Errorf("errors = %v", report.Errors)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if got := strings.Count(log, "sql"); got != 2 {
		t.Errorf("sql lines = %d, log:\n%s", got, log)
	}
	if got := strings.Count(log, "dolt commit"); got != 1 {
		t.Errorf("dolt commit lines = %d, log:\n%s", got, log)
	}
}

func stubTrackerCommit(t *testing.T, durable *bool, calls *int, check func(process.Runner)) {
	t.Helper()
	old := trackerCommit
	t.Cleanup(func() { trackerCommit = old })
	trackerCommit = func(r process.Runner, _ tracker.Request) tracker.Result {
		*calls++
		if check != nil {
			check(r)
		}
		if *durable {
			return tracker.Result{Durable: true}
		}
		return tracker.Result{Durable: false, Reason: "commit-failed"}
	}
}

func TestTrackerIntervalBacksOffAfterFailure(t *testing.T) {
	durable, calls := false, 0
	stubTrackerCommit(t, &durable, &calls, func(r process.Runner) {
		c, ok := r.(cappedRunner)
		if !ok {
			t.Errorf("runner is %T, want cappedRunner", r)
			return
		}
		if c.limit != trackerIntervalCallTimeout {
			t.Errorf("limit = %v, want %v", c.limit, trackerIntervalCallTimeout)
		}
	})
	w := newTrackerWorld(t)
	step := func(d time.Duration, wantCalls int, wantErr bool) {
		t.Helper()
		w.advance(d)
		report := w.tick()
		if calls != wantCalls {
			t.Fatalf("after +%v calls = %d, want %d", d, calls, wantCalls)
		}
		hasErr := slices.Contains(report.Errors, "tracker interval commit: commit-failed")
		if wantErr && !hasErr {
			t.Errorf("after +%v missing error: %v", d, report.Errors)
		}
		if !wantErr {
			for _, e := range report.Errors {
				if strings.Contains(e, "tracker interval commit") {
					t.Errorf("after +%v unexpected commit error: %v", d, report.Errors)
				}
			}
		}
	}
	w.tick() // stamp
	step(301*time.Second, 1, true)
	step(301*time.Second, 1, false)
	step(300*time.Second, 2, true)
	durable = true
	step(1201*time.Second, 3, false)
	step(301*time.Second, 4, false)
}

func TestTrackerIntervalBackoffIsClamped(t *testing.T) {
	durable, calls := false, 0
	stubTrackerCommit(t, &durable, &calls, nil)
	w := newTrackerWorld(t)
	w.tick() // stamp
	for i, d := range []time.Duration{301, 601, 1201, 2401, 2401} {
		w.advance(d * time.Second)
		w.tick()
		if calls != i+1 {
			t.Fatalf("failure %d: calls = %d", i+1, calls)
		}
	}
	w.advance(2399 * time.Second)
	w.tick()
	if calls != 5 {
		t.Errorf("attempted at 2399s: calls = %d", calls)
	}
	w.advance(2 * time.Second)
	w.tick()
	if calls != 6 {
		t.Errorf("no attempt at 2401s: calls = %d", calls)
	}
}

type timeoutRecorder struct{ got time.Duration }

func (r *timeoutRecorder) Run(_ []string, opts process.Options) (process.CommandResult, error) {
	r.got = opts.Timeout
	return process.CommandResult{}, nil
}

func TestCappedRunnerOnlyLowersTimeouts(t *testing.T) {
	const limit = 15 * time.Second
	for _, tc := range []struct{ in, want time.Duration }{
		{5 * time.Second, 5 * time.Second},
		{0, limit},
		{20 * time.Second, limit},
		{-time.Second, limit},
	} {
		rec := &timeoutRecorder{}
		if _, err := (cappedRunner{inner: rec, limit: limit}).Run([]string{"bd"}, process.Options{Timeout: tc.in}); err != nil {
			t.Fatal(err)
		}
		if rec.got != tc.want {
			t.Errorf("Timeout %v -> %v, want %v", tc.in, rec.got, tc.want)
		}
	}
}

func TestTrackerIntervalNilRunnerFallsBackToProcessDefault(t *testing.T) {
	durable, calls := true, 0
	var seen process.Runner
	stubTrackerCommit(t, &durable, &calls, func(r process.Runner) { seen = r })
	w := newTrackerWorld(t)
	w.S.Runner = nil
	w.S.commitTrackerInterval(&TickReport{})
	w.advance(301 * time.Second)
	w.S.commitTrackerInterval(&TickReport{})
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	c, ok := seen.(cappedRunner)
	if !ok {
		t.Fatalf("runner is %T, want cappedRunner", seen)
	}
	if c.inner != process.Default {
		t.Errorf("inner is %T, want process.Default", c.inner)
	}
	if c.limit != trackerIntervalCallTimeout {
		t.Errorf("limit = %v, want %v", c.limit, trackerIntervalCallTimeout)
	}
}
