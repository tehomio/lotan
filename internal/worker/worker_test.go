package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/process"
)

// frozen is the clock every test here runs on, so a journal line is a
// function of the wrapper's behaviour and nothing else.
func frozen() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) }

func journalPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "journal.jsonl")
}

func readJournal(t *testing.T, path string) []events.Event {
	t.Helper()
	records, err := journal.Read(path)
	if err != nil {
		t.Fatalf("journal.Read(%s): %v", path, err)
	}
	return records
}

func eventNames(records []events.Event) []string {
	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, record.Event)
	}
	return names
}

func recordNamed(t *testing.T, records []events.Event, name string) events.Event {
	t.Helper()
	for _, record := range records {
		if record.Event == name {
			return record
		}
	}
	t.Fatalf("no %s record in %v", name, eventNames(records))
	return events.Event{}
}

// readyWriter closes a channel the first time anything is written to it, so a
// test can wait for the child to have actually reached its own code rather
// than sleeping and hoping.
type readyWriter struct {
	once  sync.Once
	ready chan struct{}
	buf   bytes.Buffer
	mu    sync.Mutex
}

func newReadyWriter() *readyWriter {
	return &readyWriter{ready: make(chan struct{})}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	w.once.Do(func() { close(w.ready) })
	return n, err
}

func (w *readyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// --- the bracket ------------------------------------------------------

func TestRunBracketsTheAgentWithStartedAndFinished(t *testing.T) {
	path := journalPath(t)
	code := Run(Options{
		RunID:       "tevel-run",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "exit 3"},
		Clock:       frozen,
		SpawnToken:  "abcd1234",
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 3 {
		t.Fatalf("Run returned %d, want the child's own 3", code)
	}

	records := readJournal(t, path)
	if got := eventNames(records); len(got) != 2 ||
		got[0] != events.WorkerStarted || got[1] != events.WorkerFinished {
		t.Fatalf("journalled %v, want exactly [worker.started worker.finished]", got)
	}
	for _, record := range records {
		if record.Actor != events.ActorWorker {
			t.Errorf("%s written by actor %q, want %q", record.Event, record.Actor, events.ActorWorker)
		}
		// The spawn token is stamped on EVERY event: it is what lets the fold
		// tell this wrapper's exit from one that outlived its pane.
		if got := record.Data["spawn"]; got != "abcd1234" {
			t.Errorf("%s carries spawn %#v, want abcd1234", record.Event, got)
		}
	}

	started := recordNamed(t, records, events.WorkerStarted)
	if got := numberField(t, started, "pid"); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("worker.started pid is %s, want this process's %d", got, os.Getpid())
	}
}

// TestRunDoesNotRecreateAnArchivedRunDirectory reproduces reap archiving
// runs/<id> while the wrapper is still winding down: the child moves the run
// directory away (as archive.Move does) and exits. The late worker.finished
// must not resurrect runs/<id>/journal.jsonl as a ghost run; it is dropped
// with a diagnostic line instead.
func TestRunDoesNotRecreateAnArchivedRunDirectory(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "runs", "tevel-run")
	archived := filepath.Join(root, "archive", "tevel-run")
	if err := os.MkdirAll(filepath.Dir(archived), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runDir, journal.JournalFilename)
	var errw bytes.Buffer
	code := Run(Options{
		RunID:       "tevel-run",
		JournalFile: path,
		Argv:        []string{"mv", runDir, archived},
		Clock:       frozen,
		SpawnToken:  "abcd1234",
		stdout:      &bytes.Buffer{},
		stderr:      &errw,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0 (stderr: %s)", code, errw.String())
	}
	if _, err := os.Lstat(runDir); !os.IsNotExist(err) {
		t.Fatalf("runs/tevel-run exists after the archive (stat err %v): the late append made a ghost", err)
	}
	if got := eventNames(readJournal(t, filepath.Join(archived, journal.JournalFilename))); len(got) != 1 ||
		got[0] != events.WorkerStarted {
		t.Errorf("archived journal holds %v, want only [worker.started]", got)
	}
	if !strings.Contains(errw.String(), "dropped worker.finished") {
		t.Errorf("stderr = %q, want the dropped worker.finished diagnostic", errw.String())
	}
}

// numberField reads a JSON number out of a journalled payload. journal.Read
// decodes in UseNumber mode, so a number arrives as its original literal text
// rather than a float64 that has already lost the distinction.
func numberField(t *testing.T, record events.Event, key string) string {
	t.Helper()
	number, ok := record.Data[key].(json.Number)
	if !ok {
		t.Fatalf("%s data[%q] = %#v, want a JSON number", record.Event, key, record.Data[key])
	}
	return number.String()
}

func firstLineFor(t *testing.T, path, event string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.Contains(line, `"event":"`+event+`"`) {
			return line
		}
	}
	t.Fatalf("no %s line in:\n%s", event, raw)
	return ""
}

// TestWorkerStartedLandsBeforeTheChildIsSpawned proves the ordering that makes
// silence past guardrails.silent_pane_seconds a real fault rather than an
// unstarted process: the CHILD ITSELF reads the journal and finds its own
// started record already there.
func TestWorkerStartedLandsBeforeTheChildIsSpawned(t *testing.T) {
	path := journalPath(t)
	var out bytes.Buffer
	Run(Options{
		RunID:       "tevel-run",
		JournalFile: path,
		Argv:        []string{"sh", "-c", `cat "$LOTAN_JOURNAL"`},
		Clock:       frozen,
		SpawnToken:  "tok",
		stdout:      &out,
		stderr:      &bytes.Buffer{},
	})
	if !strings.Contains(out.String(), `"event":"worker.started"`) {
		t.Fatalf("the child read a journal without its own worker.started in it:\n%s", out.String())
	}
	if strings.Contains(out.String(), `"event":"worker.finished"`) {
		t.Fatalf("the child somehow read worker.finished, which cannot exist yet:\n%s", out.String())
	}
}

// --- the environment --------------------------------------------------

func TestEnvSetsTheFourKeysAndSortsByKey(t *testing.T) {
	rendered := Env(nil, "run-1", "/state", "/state/journal.jsonl", "/repo", "", nil)
	got := map[string]string{}
	for i, entry := range rendered {
		key, value, _ := strings.Cut(entry, "=")
		got[key] = value
		if i > 0 {
			prev, _, _ := strings.Cut(rendered[i-1], "=")
			if prev > key {
				t.Fatalf("Env is not sorted by key: %q precedes %q", prev, key)
			}
		}
	}
	for key, want := range map[string]string{
		EnvRun:      "run-1",
		EnvStateDir: "/state",
		EnvJournal:  "/state/journal.jsonl",
		EnvRepo:     "/repo",
	} {
		if got[key] != want {
			t.Errorf("Env[%s] = %q, want %q", key, got[key], want)
		}
	}
}

// TestEnvExportsLotanNamesOnly pins that every worker variable reaches the child under its
// LOTAN_* name, that the pre-Lotan TEVEL_SCHEDULER_* / SHACHAR_* names are not
// exported alongside, and that an empty spawn token leaves no EnvSpawn behind.
func TestEnvExportsLotanNamesOnly(t *testing.T) {
	ambient := map[string]string{"LOTAN_RUN": "stale-parent", "LOTAN_RENDERED_ROOT": "/rendered"}
	rendered := Env(ambient, "r1", "/s", "/j", "/repo", "tok", map[string]string{
		"LOTAN_EPIC_ID":         "epic-1",
		"LOTAN_PR_URL":          "https://pr/2",
		"LOTAN_ASSETS_ROOT":     "/canonical",
		"LOTAN_COMPACT_NONCE":   "n1",
		"UNRELATED_EXTRA_VALUE": "x",
	})
	got := map[string]string{}
	for _, entry := range rendered {
		key, value, _ := strings.Cut(entry, "=")
		got[key] = value
		if strings.HasPrefix(key, "TEVEL_") || strings.HasPrefix(key, "SHACHAR_") {
			t.Errorf("legacy variable %s exported to the child", key)
		}
	}
	for name, want := range map[string]string{
		"LOTAN_RUN":           "r1",
		"LOTAN_REPO":          "/repo",
		"LOTAN_SPAWN":         "tok",
		"LOTAN_USAGE_FILE":    UsageFilePath("/j"),
		"LOTAN_EPIC_ID":       "epic-1",
		"LOTAN_PR_URL":        "https://pr/2",
		"LOTAN_ASSETS_ROOT":   "/canonical",
		"LOTAN_RENDERED_ROOT": "/rendered",
		"LOTAN_COMPACT_NONCE": "n1",
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}

	rendered = Env(map[string]string{"LOTAN_SPAWN": "inherited"}, "r1", "/s", "/j", "/repo", "", nil)
	for _, entry := range rendered {
		if strings.HasPrefix(entry, EnvSpawn+"=") {
			t.Errorf("an empty spawn token left %q in the child environment", entry)
		}
	}
}

// TestEnvExtraOverridesTheFour pins that extra overrides the base keys,
// rather than Go's "a later duplicate entry wins" rule.
func TestEnvExtraOverridesTheFour(t *testing.T) {
	rendered := Env(nil, "run-1", "/state", "/j", "/repo", "", map[string]string{
		EnvRun:    "overridden",
		"EXTRA_K": "v",
	})
	seen := 0
	for _, entry := range rendered {
		if strings.HasPrefix(entry, EnvRun+"=") {
			seen++
			if entry != EnvRun+"=overridden" {
				t.Errorf("got %q, want the extra value to win", entry)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("%s appears %d times; the map must be resolved before rendering", EnvRun, seen)
	}
}

// TestEnvCleansTheThreePaths kills the "assign the string verbatim" mutant:
// each of the three exported paths goes through filepath.Clean, so duplicate
// separators, "." components and ".." collapse and "" becomes ".".
func TestEnvCleansTheThreePaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"empty_is_dot", "", "."},
		{"dotdot_collapsed", "/tmp/a/../b", "/tmp/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every one of the three, one at a time, so a normalisation
			// applied to only some of them is still caught.
			for key, rendered := range map[string][]string{
				EnvStateDir: Env(nil, "run-1", tc.in, "/j", "/repo", "", nil),
				EnvJournal:  Env(nil, "run-1", "/state", tc.in, "/repo", "", nil),
				EnvRepo:     Env(nil, "run-1", "/state", "/j", tc.in, "", nil),
			} {
				if got := envValue(t, rendered, key); got != tc.want {
					t.Errorf("Env[%s] = %q for input %q, want %q (filepath.Clean)", key, got, tc.in, tc.want)
				}
			}
		})
	}
}

func envValue(t *testing.T, rendered []string, key string) string {
	t.Helper()
	for _, entry := range rendered {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value
		}
	}
	t.Fatalf("%s is absent from the rendered environment", key)
	return ""
}

func TestRunExportsTheSchedulerEnvironmentToTheChild(t *testing.T) {
	path := journalPath(t)
	var out bytes.Buffer
	Run(Options{
		RunID:       "run-9",
		JournalFile: path,
		StateDir:    "/state/dir",
		Repo:        "/the/repo",
		Argv: []string{"sh", "-c",
			`printf '%s|%s|%s|%s|%s\n' "$LOTAN_RUN" "$LOTAN_STATE_DIR" ` +
				`"$LOTAN_JOURNAL" "$LOTAN_REPO" "$EXTRA_ONE"`},
		ExtraEnv: map[string]string{"EXTRA_ONE": "yes"},
		Clock:    frozen,
		stdout:   &out,
		stderr:   &bytes.Buffer{},
	})
	want := strings.Join([]string{"run-9", "/state/dir", path, "/the/repo", "yes"}, "|") + "\n"
	if out.String() != want {
		t.Fatalf("child saw %q, want %q", out.String(), want)
	}
}

func TestEnvExportsTheSpawnTokenOnlyWhenGiven(t *testing.T) {
	ambient := map[string]string{EnvSpawn: "parent-token"}
	if got := envValue(t, Env(ambient, "r", "/s", "/j", "/repo", "tok-1", nil), EnvSpawn); got != "tok-1" {
		t.Errorf("Env[%s] = %q, want tok-1", EnvSpawn, got)
	}
	for _, entry := range Env(ambient, "r", "/s", "/j", "/repo", "", nil) {
		if strings.HasPrefix(entry, EnvSpawn+"=") {
			t.Errorf("empty token must delete the inherited key, got %q", entry)
		}
	}
}

func TestEnvExtraCannotOverrideTheSpawnToken(t *testing.T) {
	count := func(rendered []string, key string) (int, string) {
		n, last := 0, ""
		for _, entry := range rendered {
			if strings.HasPrefix(entry, key+"=") {
				n++
				last = entry
			}
		}
		return n, last
	}
	extra := map[string]string{EnvSpawn: "extra", EnvRun: "extra-run"}
	rendered := Env(nil, "r", "/s", "/j", "/repo", "tok-1", extra)
	if n, e := count(rendered, EnvSpawn); n != 1 || e != EnvSpawn+"=tok-1" {
		t.Errorf("spawn: n=%d entry=%q, want the token to win", n, e)
	}
	if n, e := count(rendered, EnvRun); n != 1 || e != EnvRun+"=extra-run" {
		t.Errorf("run: n=%d entry=%q, want extra to still override", n, e)
	}
	rendered = Env(nil, "r", "/s", "/j", "/repo", "", extra)
	if n, e := count(rendered, EnvSpawn); n != 0 {
		t.Errorf("empty token must delete an extra-supplied spawn, got %q", e)
	}
}

// countEnv returns how many rendered entries are named key and the value of the last one.
func countEnv(rendered []string, key string) (int, string) {
	n, last := 0, ""
	for _, entry := range rendered {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			n++
			last = value
		}
	}
	return n, last
}

func TestChildEnvExportsTheSpawnBudgetExactlyOnce(t *testing.T) {
	// Fixture honesty: the other keys childEnv builds are present, so a zero
	// result below cannot be an empty environment.
	env := childEnv(Options{RunID: "r", StateDir: "/s", JournalFile: "/j", Repo: "/repo", SpawnBudgetSeconds: 3600})
	if n, v := countEnv(env, EnvSpawnBudget); n != 1 || v != "3600" {
		t.Fatalf("%s: n=%d value=%q, want exactly one entry equal to 3600", EnvSpawnBudget, n, v)
	}
	if n, v := countEnv(env, EnvRun); n != 1 || v != "r" {
		t.Fatalf("%s: n=%d value=%q, want the run id, so the fixture is a real environment", EnvRun, n, v)
	}
}

func TestChildEnvSpawnBudgetBeatsExtraEnvAndTelemetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]string
		tel   map[string]string
	}{
		{name: "ExtraEnv", extra: map[string]string{EnvSpawnBudget: "5"}},
		{name: "Telemetry", tel: map[string]string{EnvSpawnBudget: "9"}},
		{name: "both", extra: map[string]string{EnvSpawnBudget: "5"}, tel: map[string]string{EnvSpawnBudget: "9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{RunID: "r", ExtraEnv: tc.extra, Telemetry: tc.tel, SpawnBudgetSeconds: 3600}
			env := childEnv(opts)
			if n, v := countEnv(env, EnvSpawnBudget); n != 1 || v != "3600" {
				t.Fatalf("%s: n=%d value=%q, want one entry equal to 3600", EnvSpawnBudget, n, v)
			}
			if tc.extra != nil && tc.extra[EnvSpawnBudget] != "5" {
				t.Errorf("opts.ExtraEnv was mutated: %v", tc.extra)
			}
			if tc.tel != nil && tc.tel[EnvSpawnBudget] != "9" {
				t.Errorf("opts.Telemetry was mutated: %v", tc.tel)
			}
		})
	}
}

func TestChildEnvWithoutABudgetLeavesTheInheritedValueAlone(t *testing.T) {
	t.Setenv(EnvSpawnBudget, "77")
	for _, budget := range []int64{0, -1} {
		env := childEnv(Options{RunID: "r", SpawnBudgetSeconds: budget, EnvPolicy: config.EnvPolicy{Mode: config.EnvPolicyInherit}})
		if n, v := countEnv(env, EnvSpawnBudget); n != 1 || v != "77" {
			t.Errorf("budget %d: %s n=%d value=%q, want the inherited 77", budget, EnvSpawnBudget, n, v)
		}
	}
}

func TestChildEnvStillDropsAnInheritedTraceparentForAnEmptyTelemetry(t *testing.T) {
	t.Setenv(envTraceparent, "00-inherited")
	inherit := config.EnvPolicy{Mode: config.EnvPolicyInherit}
	if n, _ := countEnv(childEnv(Options{RunID: "r", Telemetry: map[string]string{}, SpawnBudgetSeconds: 5, EnvPolicy: inherit}), envTraceparent); n != 0 {
		t.Errorf("TRACEPARENT survived a non-nil Telemetry without it (n=%d)", n)
	}
	if n, v := countEnv(childEnv(Options{RunID: "r", SpawnBudgetSeconds: 5, EnvPolicy: inherit}), envTraceparent); n != 1 || v != "00-inherited" {
		t.Errorf("nil Telemetry must leave TRACEPARENT alone, got n=%d value=%q", n, v)
	}
}

func TestChildEnvHonorsTheOperatorOtelKillSwitchUnderScrub(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "TRUE")
	env := childEnv(Options{
		RunID:     "r",
		EnvPolicy: config.EnvPolicy{Mode: config.EnvPolicyScrub},
		Telemetry: map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318",
			envTraceparent:                "00-repo",
		},
	})
	if n, v := countEnv(env, "OTEL_SDK_DISABLED"); n != 1 || v != "true" {
		t.Errorf("OTEL_SDK_DISABLED n=%d value=%q, want one true", n, v)
	}
	for _, e := range env {
		if name, _, _ := strings.Cut(e, "="); isTelemetryExportKey(name) {
			t.Errorf("export key survived the operator kill switch: %s", e)
		}
	}
}

func TestRunExportsTheSpawnBudgetToTheChild(t *testing.T) {
	var out bytes.Buffer
	Run(Options{
		RunID:              "run-b",
		JournalFile:        journalPath(t),
		SpawnBudgetSeconds: 1234,
		Argv:               []string{"sh", "-c", `printf '%s' "$LOTAN_SPAWN_BUDGET_SECONDS"`},
		Clock:              frozen,
		stdout:             &out,
		stderr:             &bytes.Buffer{},
	})
	if out.String() != "1234" {
		t.Fatalf("child saw %q, want 1234", out.String())
	}
}

func TestRunExportsTheStampedSpawnTokenToTheChild(t *testing.T) {
	path := journalPath(t)
	var out bytes.Buffer
	Run(Options{
		RunID:       "run-s",
		JournalFile: path,
		SpawnToken:  "tok-spawn-7",
		Argv:        []string{"sh", "-c", `printf '%s' "$LOTAN_SPAWN"`},
		Clock:       frozen,
		stdout:      &out,
		stderr:      &bytes.Buffer{},
	})
	if out.String() != "tok-spawn-7" {
		t.Fatalf("child saw %q, want tok-spawn-7", out.String())
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"spawn":"tok-spawn-7"`) {
		t.Fatalf("worker.started must stamp the same token; err=%v journal=%s", err, data)
	}
}

// --- stdio ------------------------------------------------------------

// TestRunWiresStdioRatherThanDiscardingIt is the DIRECT statement of the
// wiring: leaving cmd.Stdin/Stdout/Stderr nil defaults every stream to
// /dev/null in Go's exec.Cmd whereas the child must inherit the
// parent's, so a wrapper that forgets this discards the agent's entire output
// — the very thing lingering exists to keep on screen.
//
// It is not the only test the mutant trips: several others in this file hand
// the child a buffer and read what it wrote, and go red too. This one is here
// because it names the behaviour and asserts all THREE streams, including the
// stdin the others never exercise — so it is the row that says WHAT broke
// rather than merely that something did.
func TestRunWiresStdioRatherThanDiscardingIt(t *testing.T) {
	path := journalPath(t)
	var out, errOut bytes.Buffer
	code := Run(Options{
		RunID:       "run-io",
		JournalFile: path,
		Argv:        []string{"sh", "-c", `printf 'to-stdout'; printf 'to-stderr' >&2; read line; printf "%s" "$line"`},
		Clock:       frozen,
		stdin:       strings.NewReader("from-stdin\n"),
		stdout:      &out,
		stderr:      &errOut,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0", code)
	}
	if out.String() != "to-stdoutfrom-stdin" {
		t.Errorf("stdout = %q, want the child's own output plus what it read from stdin", out.String())
	}
	if errOut.String() != "to-stderr" {
		t.Errorf("stderr = %q, want to-stderr", errOut.String())
	}
}

// TestWireStdioFallsBackToThisProcessOnEveryNilStream pins the NIL half of
// wireStdio's contract, on all three streams rather than the two that had it.
//
// Run cannot reach this case: childStdio never returns a nil stderr, so a
// missing stderr fallback was invisible to every row above while the doc
// comment above wireStdio promised one — and a later caller spelling
// wireStdio(cmd, in, out, nil) would have got the /dev/null stderr the whole
// surrounding paragraph exists to prevent. The unit is exercised directly
// because directly is the only level at which the nil case exists.
func TestWireStdioFallsBackToThisProcessOnEveryNilStream(t *testing.T) {
	cmd := exec.Command("true")
	wireStdio(cmd, nil, nil, nil)

	if cmd.Stdin != os.Stdin {
		t.Errorf("cmd.Stdin = %v, want os.Stdin", cmd.Stdin)
	}
	if cmd.Stdout != os.Stdout {
		t.Errorf("cmd.Stdout = %v, want os.Stdout", cmd.Stdout)
	}
	if cmd.Stderr != os.Stderr {
		t.Errorf("cmd.Stderr = %v, want os.Stderr — a nil stderr must inherit "+
			"this process's own, not be discarded into /dev/null", cmd.Stderr)
	}
}

// --- the failure path -------------------------------------------------

func TestRunJournalsWorkerFailedNamingLaunchZeroAndReturns127(t *testing.T) {
	path := journalPath(t)
	code := Run(Options{
		RunID:       "run-x",
		JournalFile: path,
		Argv:        []string{"/definitely/not/a/program", "--flag"},
		Clock:       frozen,
		SpawnToken:  "tok",
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 127 {
		t.Fatalf("Run returned %d, want 127", code)
	}
	records := readJournal(t, path)
	if got := eventNames(records); len(got) != 2 ||
		got[0] != events.WorkerStarted || got[1] != events.WorkerFailed {
		t.Fatalf("journalled %v, want [worker.started worker.failed]", got)
	}
	failed := recordNamed(t, records, events.WorkerFailed)
	message, _ := failed.Data["error"].(string)
	if !strings.HasPrefix(message, `could not start "/definitely/not/a/program": `) {
		t.Fatalf("worker.failed error = %q, want it to open with Go %%q quoting of launch[0]", message)
	}
	if failed.Data["spawn"] != "tok" {
		t.Errorf("worker.failed spawn = %#v, want tok", failed.Data["spawn"])
	}
}

// TestRunFailedNamesTheScopeBinaryNotTheAgent pins the launch[0]-not-Argv[0]
// rule: with a limits prefix in play the thing that could not be exec'd is the
// scope binary, and naming the agent would send a reader on a long detour.
func TestRunFailedNamesTheScopeBinaryNotTheAgent(t *testing.T) {
	path := journalPath(t)
	platform := fakePlatform(&fakeSeams{
		which:     "/definitely/not/systemd-run",
		probeExit: 0,
	})
	code := Run(Options{
		RunID:       "run-x",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Limits:      &config.Limits{Cgroup: true, MemoryHigh: "1G"},
		Platform:    &platform,
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 127 {
		t.Fatalf("Run returned %d, want 127", code)
	}
	failed := recordNamed(t, readJournal(t, path), events.WorkerFailed)
	message, _ := failed.Data["error"].(string)
	if !strings.Contains(message, "/definitely/not/systemd-run") {
		t.Fatalf("worker.failed error = %q, want it to name the scope binary", message)
	}
	if strings.Contains(message, "'sh'") {
		t.Fatalf("worker.failed error = %q, want launch[0] rather than the agent", message)
	}
}

// --- the signalled exit code ------------------------------------------

// TestSignalledChildJournalsMinusSignum IS THE MUTANT-KILLER for D6. Go's
// ProcessState.ExitCode() returns -1 for ANY signalled child; the journal
// wants -signum. A test asserting -1 here is exactly the mutant this row exists
// to kill: with it, every reaped pane in the fleet would journal exit_code -1
// where -15 is wanted, and internal/model folds that value. Both signals are exercised so the row is not a
// single-constant coincidence.
func TestSignalledChildJournalsMinusSignum(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		want int
	}{
		{"sigterm", syscall.SIGTERM, -15},
		{"sigint", syscall.SIGINT, -2},
		// SIGHUP is here for a SECOND reason, and it is the only row that
		// carries it: it is the guard on MEMBERSHIP of installTerminating's
		// signal.Notify set. The shared forwarding path is only REACHED for
		// signals in that set, so no amount of SIGTERM/SIGINT coverage can
		// notice SIGHUP being dropped from the Notify call — with it dropped,
		// the default disposition kills this process on the self-kill below
		// instead of the child dying on a forwarded signal. (The want of -1
		// coincides with Go's ExitCode()-for-any-signal value, so this row is
		// deliberately NOT the one that kills that mutant; the two above are.)
		{"sighup", syscall.SIGHUP, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := journalPath(t)
			ready := newReadyWriter()
			regime := make(chan *terminating, 1)
			done := make(chan int, 1)
			go func() {
				done <- Run(Options{
					RunID:       "run-sig",
					JournalFile: path,
					// printf then a long sleep: the write is what tells the
					// test the child is live and past exec, so the signal
					// below lands on a running process every time.
					Argv:       []string{"sh", "-c", `printf up; exec sleep 30`},
					Clock:      frozen,
					SpawnToken: "tok",
					stdout:     ready,
					stderr:     &bytes.Buffer{},
					// Hands the test the live regime and nothing more: it
					// does not delay publication, it only lets the test
					// observe it below.
					afterStart: func(term *terminating) { regime <- term },
				})
			}()
			<-ready.ready
			// The child's output alone is NOT enough to signal on. It proves
			// the child is past exec, not that Run has published it: under
			// load the Run goroutine can still be between Start and publish
			// when the child's printf arrives. A signal processed in that
			// window finds no child, and publish's catch-up then sends
			// SIGTERM — correctly — so this row would see
			// -15 for SIGINT and SIGHUP (tevel-m9zu6.168). That window has
			// its own test, TestSignalBetweenStartAndPublicationStillReachesTheChild;
			// this row is about the FORWARDED signal, so it waits it out.
			awaitPublished(t, <-regime)
			// Delivered to THIS process: the wrapper's own regime is what
			// forwards it to the child, which is the behaviour under test as
			// much as the exit code is.
			if err := syscall.Kill(os.Getpid(), tc.sig); err != nil {
				t.Fatalf("kill self: %v", err)
			}
			code := waitCode(t, done)
			if code != tc.want {
				t.Fatalf("Run returned %d, want %d (NOT -1: that is Go's ExitCode() and the mutant)", code, tc.want)
			}
			finished := recordNamed(t, readJournal(t, path), events.WorkerFinished)
			if got := numberField(t, finished, "exit_code"); got != strconv.Itoa(tc.want) {
				t.Fatalf("worker.finished exit_code = %s, want %d", got, tc.want)
			}
		})
	}
}

// hasChild reports whether Run has published its child to the regime, after
// which any signal the goroutine processes is forwarded as itself rather
// than caught up as SIGTERM. Test-only, like hasFired.
func (t *terminating) hasChild() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.child != nil
}

// awaitPublished blocks until term has a child to forward to, so a signal
// sent afterwards cannot land in the Start-to-publish catch-up window.
func awaitPublished(t *testing.T, term *terminating) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !term.hasChild() {
		if time.Now().After(deadline) {
			t.Fatal("Run did not publish its child within 30s")
		}
		runtime.Gosched()
	}
}

func waitCode(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return within 30s")
		return 0
	}
}

// --- the signal invariants --------------------------------------------

// (a) A signal delivered while the child is alive is FORWARDED (the child dies
// on it) AND leaves a lingering Run returning rather than blocking. One
// delivery, both halves — that is the whole of the one-regime design.
func TestSignalForwardsToTheChildAndEndsALinger(t *testing.T) {
	path := journalPath(t)
	ready := newReadyWriter()
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "run-linger",
			JournalFile: path,
			Argv:        []string{"sh", "-c", `printf up; exec sleep 30`},
			Clock:       frozen,
			Linger:      true,
			stdout:      ready,
			stderr:      &bytes.Buffer{},
		})
	}()
	<-ready.ready
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("kill self: %v", err)
	}
	if code := waitCode(t, done); code != -15 {
		t.Fatalf("Run returned %d, want -15 (forwarded, child died on it)", code)
	}
}

// (b) THE ORDINARY REAP PATH. The signal is delivered while the child is still
// alive, and by the time the linger is reached the flag is long since set — so
// Run returns promptly rather than hanging. This is the interleaving the
// two-regime design lost: the signal did its forwarding half and touched
// nothing that would later tell a lingering wrapper to stop.
func TestLingerReturnsWhenTheSignalPrecededIt(t *testing.T) {
	path := journalPath(t)
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "run-early",
			JournalFile: path,
			Argv:        []string{"sh", "-c", "exit 0"},
			Clock:       frozen,
			Linger:      true,
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
			// Delivered after Start, so it lands squarely inside Run's life
			// with a child that is about to exit on its own.
			afterStart: func(*terminating) { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) },
		})
	}()
	if code := waitCode(t, done); code != 0 && code != -15 {
		t.Fatalf("Run returned %d; want the child's own outcome, and above all not a hang", code)
	}
}

// (c) With Linger false, Run returns the instant its child does — no signal
// anywhere. Every in-process caller depends on this.
func TestWithoutLingerRunReturnsWithItsChild(t *testing.T) {
	path := journalPath(t)
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "run-nolinger",
			JournalFile: path,
			Argv:        []string{"sh", "-c", "exit 7"},
			Clock:       frozen,
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
		})
	}()
	if code := waitCode(t, done); code != 7 {
		t.Fatalf("Run returned %d, want 7", code)
	}
}

// (d) The disposition is RESTORED before Run returns, which is what protects the
// in-process callers. Asserted the
// robust way the acceptance row allows: Run is called twice in one process and
// behaves correctly both times, which a leaked regime (a still-registered
// channel with a retired goroutine, or a stop flag left closed) would break.
func TestRunCanBeCalledTwiceInOneProcess(t *testing.T) {
	for i := range 2 {
		path := journalPath(t)
		ready := newReadyWriter()
		done := make(chan int, 1)
		go func() {
			done <- Run(Options{
				RunID:       "run-twice",
				JournalFile: path,
				Argv:        []string{"sh", "-c", `printf up; exec sleep 30`},
				Clock:       frozen,
				Linger:      true,
				stdout:      ready,
				stderr:      &bytes.Buffer{},
			})
		}()
		<-ready.ready
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("call %d: kill self: %v", i, err)
		}
		if code := waitCode(t, done); code != -15 {
			t.Fatalf("call %d returned %d, want -15", i, code)
		}
	}
}

// TestSignalBetweenStartAndPublicationStillReachesTheChild provokes THE
// CATCH-UP WINDOW deterministically through the afterStart seam: the signal
// lands after Start returned and before the child is published, so the
// forwarding half finds no child and is gone. Unguarded, the wait below would
// block for the child's entire natural lifetime — 30s here, hours for a real
// agent — with the pane and the agent both still alive and the scheduler's
// terminate having already reported ok=true.
func TestSignalBetweenStartAndPublicationStillReachesTheChild(t *testing.T) {
	path := journalPath(t)
	fired := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "run-window",
			JournalFile: path,
			Argv:        []string{"sleep", "30"},
			Clock:       frozen,
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
			afterStart: func(term *terminating) {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				// The signal must have been PROCESSED — flag set, no child
				// found, handler gone — BEFORE publication, or this is not
				// the window under test but a plain forward that any wrapper
				// would survive. Polling the regime's own flag is what makes
				// it a deterministic interleaving: MEASURED, a version that
				// only sends the signal and returns passes even with the
				// catch-up removed entirely.
				for !term.hasFired() {
					runtime.Gosched()
				}
				close(fired)
			},
		})
	}()
	<-fired
	start := time.Now()
	if code := waitCode(t, done); code != -15 {
		t.Fatalf("Run returned %d, want -15: the catch-up SIGTERM must reach the child", code)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("Run waited %s — the child was waited on for its natural lifetime", elapsed)
	}
}

// --- limits -----------------------------------------------------------

// fakeSeams records what the limits layer was actually asked for.
type fakeSeams struct {
	mu        sync.Mutex
	cpus      []int
	niced     int
	argvs     [][]string
	which     string
	whichErr  error
	probeExit int
}

func fakePlatform(seams *fakeSeams) limits.Platform {
	return limits.Platform{
		OnlineCPUs: func() ([]int, error) { return []int{0, 1, 2, 3}, nil },
		SetAffinity: func(cpus []int) error {
			seams.mu.Lock()
			defer seams.mu.Unlock()
			seams.cpus = append([]int{}, cpus...)
			return nil
		},
		SetNice: func(increment int) (int, error) {
			seams.mu.Lock()
			defer seams.mu.Unlock()
			seams.niced = increment
			return increment, nil
		},
		Which: func(string) (string, error) { return seams.which, seams.whichErr },
		Run: runnerFunc(func(argv []string, _ process.Options) (process.CommandResult, error) {
			seams.mu.Lock()
			defer seams.mu.Unlock()
			seams.argvs = append(seams.argvs, append([]string{}, argv...))
			return process.CommandResult{Argv: argv, ReturnCode: seams.probeExit}, nil
		}),
		ReadCgroup: func(int, string) map[string]string { return map[string]string{} },
		Sleep:      func(time.Duration) {},
	}
}

type runnerFunc func(argv []string, opts process.Options) (process.CommandResult, error)

func (f runnerFunc) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	return f(argv, opts)
}

// TestNilLimitsImposesNothingAtAll pins the reason nil is the default: Layer 1
// repins THIS VERY PROCESS, so an in-process caller that did not opt in must
// see no syscall, no probe and no extra journal event.
func TestNilLimitsImposesNothingAtAll(t *testing.T) {
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	Run(Options{
		RunID:       "run-nolimits",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Limits:      nil,
		Platform:    &platform,
		// Ignored with Limits nil, same as every other limit.
		ReserveExtra: 2,
		SliceName:    "fleet",
		stdout:       &bytes.Buffer{},
		stderr:       &bytes.Buffer{},
	})
	for _, record := range readJournal(t, path) {
		if record.Event == events.WorkerLimits {
			t.Fatal("a worker.limits event was written with Limits nil")
		}
	}
	seams.mu.Lock()
	defer seams.mu.Unlock()
	if seams.cpus != nil || len(seams.argvs) != 0 {
		t.Fatalf("limits seams were touched with Limits nil: cpus=%v runs=%v", seams.cpus, seams.argvs)
	}
}

func TestLimitsJournalsTheReadBack(t *testing.T) {
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	Run(Options{
		RunID:       "run-limits",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		SpawnToken:  "tok",
		Limits:      &config.Limits{Cpu: true, ReserveCores: 1},
		Platform:    &platform,
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	records := readJournal(t, path)
	if got := eventNames(records); len(got) != 3 || got[1] != events.WorkerLimits {
		t.Fatalf("journalled %v, want worker.limits between started and finished", got)
	}
	limitsRecord := recordNamed(t, records, events.WorkerLimits)
	for _, key := range []string{"applied", "dropped", "unknown", "unit", "spawn"} {
		if _, ok := limitsRecord.Data[key]; !ok {
			t.Errorf("worker.limits is missing %q; has %v", key, limitsRecord.Data)
		}
	}
	if limitsRecord.Data["spawn"] != "tok" {
		t.Errorf("worker.limits spawn = %#v, want tok", limitsRecord.Data["spawn"])
	}
	line := firstLineFor(t, path, events.WorkerLimits)
	// A non-nil slice, not nil: the journal wants [] and the fold reads a list.
	if !strings.Contains(line, `"applied":[`) || !strings.Contains(line, `"dropped":[`) {
		t.Fatalf("worker.limits line = %s, want JSON arrays rather than null", line)
	}
}

func TestReserveExtraIsAddedToReserveCores(t *testing.T) {
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	Run(Options{
		RunID:        "run-reserve",
		JournalFile:  path,
		Argv:         []string{"sh", "-c", "true"},
		Clock:        frozen,
		Limits:       &config.Limits{Cpu: true, ReserveCores: 1},
		Platform:     &platform,
		ReserveExtra: 2,
		stdout:       &bytes.Buffer{},
		stderr:       &bytes.Buffer{},
	})
	seams.mu.Lock()
	defer seams.mu.Unlock()
	// Four online CPUs, three reserved: only CPU 3 is left for the pool.
	if len(seams.cpus) != 1 || seams.cpus[0] != 3 {
		t.Fatalf("pinned to %v, want [3] — reserve_cores 1 + reserve_extra 2", seams.cpus)
	}
}

// TestReserveExtraIsClampedAtZero pins max(0, ...): a caller handing back more
// cores than the config reserved must never produce a NEGATIVE reserve.
//
// THE AFFINITY MASK ALONE CANNOT PROVE THIS, and asserting on it is the
// tautology to avoid: limits.CpuPool clamps a nonsensical reserve of its own
// accord, so all four CPUs are pinned whether Run clamps or not. What the
// clamp actually changes is the JOURNAL — CpuPool RETURNS its clamp and
// applyCPU reports it as "cpu.reserve clamped from N to M", precisely so an
// unhonourable reserve is visible rather than swallowed. A wrapper that
// forwarded -8 would file a clamp report against a number no operator ever
// configured, on every pane, forever. MEASURED: dropping max(0, ...) makes
// this fail and leaves the mask assertion green.
func TestReserveExtraIsClampedAtZero(t *testing.T) {
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	Run(Options{
		RunID:       "run-clamp",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Limits:      &config.Limits{Cpu: true, ReserveCores: 1},
		Platform:    &platform,
		// One more than the config reserves, so the sum is -8 unclamped.
		ReserveExtra: -9,
		stdout:       &bytes.Buffer{},
		stderr:       &bytes.Buffer{},
	})
	line := firstLineFor(t, path, events.WorkerLimits)
	if strings.Contains(line, "cpu.reserve clamped") {
		t.Fatalf("worker.limits line = %s, want no clamp report: Run must hand limits.Apply "+
			"a reserve of 0 rather than a negative one for it to clamp", line)
	}
	seams.mu.Lock()
	defer seams.mu.Unlock()
	if len(seams.cpus) != 4 {
		t.Fatalf("pinned to %v, want all four CPUs", seams.cpus)
	}
}

func TestSliceNameReachesTheScopeArgv(t *testing.T) {
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	Run(Options{
		RunID:       "run-slice",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Limits:      &config.Limits{Cgroup: true, MemoryHigh: "1G"},
		Platform:    &platform,
		SliceName:   "tevel-fleet",
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	seams.mu.Lock()
	defer seams.mu.Unlock()
	if len(seams.argvs) == 0 {
		t.Fatal("the scope probe never ran")
	}
	if !containsArg(seams.argvs[0], "--slice=tevel-fleet.slice") {
		t.Fatalf("probe argv %v, want --slice=tevel-fleet.slice", seams.argvs[0])
	}
}

func containsArg(argv []string, want string) bool {
	for _, arg := range argv {
		if arg == want {
			return true
		}
	}
	return false
}

// --- tokens -----------------------------------------------------------

func TestNewSpawnTokenIsEightLowerHexAndUnique(t *testing.T) {
	seen := map[string]struct{}{}
	for range 200 {
		token := NewSpawnToken()
		if len(token) != 8 {
			t.Fatalf("token %q is %d characters, want a width of 8", token, len(token))
		}
		if strings.Trim(token, "0123456789abcdef") != "" {
			t.Fatalf("token %q is not lower hex", token)
		}
		if _, dup := seen[token]; dup {
			t.Fatalf("token %q repeated within 200 draws", token)
		}
		seen[token] = struct{}{}
	}
}

// --- the shared stderr writer -----------------------------------------

// TestRunDoesNotRaceTheChildsStderrCopier pins childStdio's whole reason for
// existing. Run's own diagnostic writer and the child's stderr are ONE
// caller-supplied io.Writer, and os/exec spawns a copier goroutine for any
// Stderr that is not an *os.File — live from Start until Wait returns, which
// is exactly the window step 7's worker.limits append sits in.
//
// The recipe is the whole test: JournalFile names a DIRECTORY so every append
// fails and step 7 really does write its diagnostic inside that window, and
// the child writes to stderr throughout so the copier is really running
// against it. Under `go test -race` this reports a data race on a Run that
// hands the caller's bare writer to both.
func TestRunDoesNotRaceTheChildsStderrCopier(t *testing.T) {
	platform := fakePlatform(&fakeSeams{})
	var shared bytes.Buffer
	code := Run(Options{
		RunID: "run-race",
		// A directory, so journal.Append fails on every event.
		JournalFile: t.TempDir(),
		Argv:        []string{"sh", "-c", `i=0; while [ $i -lt 300 ]; do printf 'noise\n' >&2; i=$((i+1)); done`},
		Clock:       frozen,
		Limits:      &config.Limits{Cpu: true},
		Platform:    &platform,
		stdout:      &bytes.Buffer{},
		stderr:      &shared,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0", code)
	}
	got := shared.String()
	if !strings.Contains(got, "noise") {
		t.Errorf("shared stderr = %q, want the child's own output in it", got)
	}
	if !strings.Contains(got, "journal: could not append") {
		t.Errorf("shared stderr = %q, want the wrapper's journal diagnostics in it — "+
			"without them step 7 never wrote inside the live window and this proves nothing", got)
	}
}

// TestRunKeepsOneWriterGivenAsBothStdoutAndStderrUnsplit guards the arm of
// childStdio that would otherwise be a regression of its own: os/exec dedups
// an interface-equal Stdout and Stderr onto ONE pipe and ONE copier
// goroutine, so guarding only stderr would split them into two goroutines
// over one caller buffer — the very race being removed, in a place that never
// had it. Under -race an unguarded split reports one.
func TestRunKeepsOneWriterGivenAsBothStdoutAndStderrUnsplit(t *testing.T) {
	platform := fakePlatform(&fakeSeams{})
	var both bytes.Buffer
	code := Run(Options{
		RunID:       "run-both",
		JournalFile: t.TempDir(),
		Argv:        []string{"sh", "-c", `i=0; while [ $i -lt 300 ]; do printf 'out\n'; printf 'err\n' >&2; i=$((i+1)); done`},
		Clock:       frozen,
		Limits:      &config.Limits{Cpu: true},
		Platform:    &platform,
		stdout:      &both,
		stderr:      &both,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0", code)
	}
	got := both.String()
	if !strings.Contains(got, "out\n") || !strings.Contains(got, "err\n") {
		t.Errorf("shared writer = %q, want both of the child's streams in it", got)
	}
}

func TestRunGivesALeasedChildItsVaultTokenFileAndRemovesItAfterwards(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "vault-token")
	if err := os.WriteFile(tokenFile, []byte("s.leased"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvVaultToken, "s.ambient")
	var out bytes.Buffer
	Run(Options{
		RunID:       "run-9",
		JournalFile: journalPath(t),
		Argv: []string{"sh", "-c",
			`printf '%s|%s|%s|%s|%s' "$VAULT_ADDR" "$VAULT_NAMESPACE" "$(cat "$VAULT_TOKEN_FILE")" "${VAULT_TOKEN-unset}" "$VAULT_TOKEN_FILE"`},
		EnvPolicy:      config.EnvPolicy{Mode: config.EnvPolicyInherit},
		VaultTokenFile: tokenFile, VaultAddr: "https://vault.example:8200", VaultNamespace: "team",
		Clock:  frozen,
		stdout: &out,
		stderr: &bytes.Buffer{},
	})
	want := "https://vault.example:8200|team|s.leased|unset|" + tokenFile
	if out.String() != want {
		t.Fatalf("child saw %q, want %q", out.String(), want)
	}
	if _, err := os.Stat(tokenFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("token file still present after the agent exited: %v", err)
	}
}

func TestRunDropsInheritedVaultAddressAndNamespaceTheLeaseDoesNotSupply(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "vault-token-x")
	if err := os.WriteFile(tokenFile, []byte("s.leased"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvVaultAddr, "https://other.example:8200")
	t.Setenv(EnvVaultNamespace, "other")
	var out bytes.Buffer
	Run(Options{
		RunID:          "run-9",
		JournalFile:    journalPath(t),
		Argv:           []string{"sh", "-c", `printf '%s|%s' "${VAULT_ADDR-unset}" "${VAULT_NAMESPACE-unset}"`},
		EnvPolicy:      config.EnvPolicy{Mode: config.EnvPolicyInherit},
		VaultTokenFile: tokenFile,
		Clock:          frozen,
		stdout:         &out,
		stderr:         &bytes.Buffer{},
	})
	if out.String() != "unset|unset" {
		t.Fatalf("child saw %q, want the inherited address and namespace dropped", out.String())
	}
}

func TestRunExportsHubLeaseActorAndStripsMarkerWhenStandalone(t *testing.T) {
	t.Run("hub-leased run exports LOTAN_HUB_LEASE and BEADS_ACTOR=lotan-hub", func(t *testing.T) {
		t.Setenv(EnvBeadsActor, "aaron")
		var out bytes.Buffer
		code := Run(Options{
			RunID:       "run-lease",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", `printf '%s|%s' "$LOTAN_HUB_LEASE" "$BEADS_ACTOR"`},
			EnvPolicy:   config.EnvPolicy{Mode: config.EnvPolicyInherit},
			ExtraEnv:    map[string]string{EnvBeadsActor: "config-actor"},
			HubLeaseID:  "lease-42",
			Clock:       frozen,
			stdout:      &out,
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("Run = %d, want 0", code)
		}
		if got, want := out.String(), "lease-42|"+HubLeaseActor; got != want {
			t.Fatalf("child saw %q, want %q", got, want)
		}
	})

	t.Run("standalone run strips inherited LOTAN_HUB_LEASE", func(t *testing.T) {
		t.Setenv(EnvHubLease, "stale-lease")
		t.Setenv(EnvBeadsActor, "aaron")
		var out bytes.Buffer
		code := Run(Options{
			RunID:       "run-standalone",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", `printf '%s|%s' "${LOTAN_HUB_LEASE-unset}" "$BEADS_ACTOR"`},
			EnvPolicy:   config.EnvPolicy{Mode: config.EnvPolicyInherit},
			Clock:       frozen,
			stdout:      &out,
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("Run = %d, want 0", code)
		}
		if got, want := out.String(), "unset|aaron"; got != want {
			t.Fatalf("child saw %q, want %q", got, want)
		}
	})
}

func TestRunAcceptanceEnvPassthrough(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	outPath := filepath.Join(t.TempDir(), "acceptance-report.json")
	var out bytes.Buffer
	code := Run(Options{
		RunID:             "lotan-epic",
		JournalFile:       journalPath(t),
		Argv:              []string{"sh", "-c", `printf '%s|%s|%s' "$LOTAN_WORKFLOW" "$LOTAN_ACCEPTANCE_HEAD_SHA" "$LOTAN_ACCEPTANCE_OUTPUT"`},
		EnvPolicy:         config.DefaultEnvPolicy(), // scrubbed
		ExtraEnv:          map[string]string{EnvWorkflow: "spoofed", EnvAcceptanceHeadSHA: "spoofed"},
		Workflow:          events.WorkflowAcceptance,
		AcceptanceHeadSHA: sha,
		AcceptanceOutput:  outPath,
		Clock:             frozen,
		stdout:            &out,
		stderr:            &bytes.Buffer{},
	})
	if code != 0 {
		t.Fatalf("Run = %d, want 0", code)
	}
	want := events.WorkflowAcceptance + "|" + sha + "|" + outPath
	if got := out.String(); got != want {
		t.Fatalf("child saw %q, want %q", got, want)
	}
}
