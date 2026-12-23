package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
)

// The fixture journals below are written out by hand and the expected score
// beside them is what a reader counts off the records; it is never computed by
// calling adherence.Score.
const (
	adhFleetRun  = "tevel-fleet1"
	adhParkedRun = "tevel-parked1"

	adhWantFleet  = `{"final_verb":"completed","personas_spawned":7,"position_reports":4,"poured":true,"review_gate_ran":true}`
	adhWantParked = `{"final_verb":"none","personas_spawned":0,"position_reports":0,"poured":false,"review_gate_ran":false}`
)

type adhFixture struct {
	t    *testing.T
	opts options
	cfg  config.Config
	now  time.Time
}

func newAdhFixture(t *testing.T) *adhFixture {
	t.Helper()
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	opts := options{repo: repo, stateDir: t.TempDir()}
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	return &adhFixture{t: t, opts: opts, cfg: cfg, now: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)}
}

func (f *adhFixture) record(run, actor, event string, data map[string]any) {
	f.t.Helper()
	st := store.New(f.cfg, func() time.Time { f.now = f.now.Add(time.Second); return f.now })
	if _, err := st.Record(run, event, data, actor); err != nil {
		f.t.Fatalf("record %s/%s: %v", run, event, err)
	}
}

func (f *adhFixture) phase(run, p string) {
	f.t.Helper()
	f.record(run, events.ActorWorker, events.WorkerPhase, map[string]any{"phase": p, "detail": "step=x"})
}

func (f *adhFixture) usage(run string, calls int) {
	f.t.Helper()
	f.record(run, events.ActorWorker, telemetry.WorkerUsageEvent, map[string]any{"persona": "mid-engineer", "subagent_calls": calls})
}

// seed writes a closed fleet-lane run, a parked run that reported no Build
// position, and the scheduler journal's molecule declarations.
func (f *adhFixture) seed() {
	f.t.Helper()
	f.record(adhFleetRun, events.ActorScheduler, events.RunClaimed, map[string]any{"bead": adhFleetRun})
	f.record(adhFleetRun, events.ActorScheduler, events.RunSpawned, map[string]any{
		"pane_id": "p1", "persona": "mid-engineer", "model": "m1", "persona_source": "orchestrator", "effort": "high",
	})
	for _, p := range []string{"build.claim", "starting", "build.implement"} {
		f.phase(adhFleetRun, p)
	}
	f.usage(adhFleetRun, 3)
	f.phase(adhFleetRun, "build.review-gate")
	f.usage(adhFleetRun, 4)
	f.phase(adhFleetRun, "build.end")
	f.record(adhFleetRun, events.ActorWorker, events.WorkerCompleted, map[string]any{"reason": "done"})

	f.record(adhParkedRun, events.ActorScheduler, events.RunClaimed, map[string]any{"bead": adhParkedRun})
	f.phase(adhParkedRun, "starting")

	f.record(config.SchedulerRunID, events.ActorWorker, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-1", "beads": []any{"tevel-mol-1.a"}, "poured_by": adhFleetRun,
	})
	f.record(config.SchedulerRunID, events.ActorWorker, events.MoleculePoured, map[string]any{
		"root": "tevel-mol-2", "beads": []any{"tevel-mol-2.a"}, "poured_by": "tevel-someone-else",
	})
}

// snapshot is every file under the state directory, by relative path.
func (f *adhFixture) snapshot() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(f.opts.stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(f.opts.stateDir, path)
		if d.IsDir() {
			out[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		f.t.Fatalf("snapshot: %v", err)
	}
	return out
}

// exec runs the lotan binary's run() over the fixture's repo and state
// directory; global holds options that precede the subcommand.
func (f *adhFixture) exec(global []string, argv ...string) (int, string, string) {
	f.t.Helper()
	full := append([]string{"--repo", f.opts.repo, "--state-dir", f.opts.stateDir}, global...)
	full = append(full, argv...)
	var stdout, stderr bytes.Buffer
	code := run(full, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// adhJSON decodes the --json document and returns the re-encoded adherence map.
func adhJSON(t *testing.T, stdout string) (map[string]any, string) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout)
	}
	adh, ok := doc["adherence"]
	if !ok {
		t.Fatalf("JSON has no adherence key: %s", stdout)
	}
	b, err := json.Marshal(adh)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return doc, string(b)
}

// TestAdherenceFromJournalsCommand reads the score of a closed run and of a
// parked off-workflow run from the journals alone: both renderings carry the
// hand-counted values, and every file under the state directory is
// byte-identical before and after ("Orchestration adherence is readable for a
// run with no summary").
// @spec-ref: openspec/specs/lotan/journal/spec.md#Orchestration adherence is readable for a run with no summary
func TestAdherenceFromJournalsCommand(t *testing.T) {
	cases := []struct{ run, want string }{
		{adhFleetRun, adhWantFleet},
		{adhParkedRun, adhWantParked},
	}
	for _, tc := range cases {
		t.Run(tc.run, func(t *testing.T) {
			f := newAdhFixture(t)
			f.seed()
			before := f.snapshot()

			code, stdout, stderr := f.exec([]string{"--json"}, "adherence", tc.run)
			if code != exitOK || stderr != "" {
				t.Fatalf("exit %d, stderr %q", code, stderr)
			}
			if _, got := adhJSON(t, stdout); got != tc.want {
				t.Errorf("--json adherence = %s, want %s", got, tc.want)
			}

			code, stdout, stderr = f.exec(nil, "adherence", tc.run, "--json")
			if code != exitOK || stderr != "" {
				t.Fatalf("subcommand --json: exit %d, stderr %q", code, stderr)
			}
			if _, got := adhJSON(t, stdout); got != tc.want {
				t.Errorf("adherence --json = %s, want %s", got, tc.want)
			}

			code, text, stderr := f.exec(nil, "adherence", tc.run)
			if code != exitOK || stderr != "" {
				t.Fatalf("text: exit %d, stderr %q", code, stderr)
			}
			var want map[string]any
			_ = json.Unmarshal([]byte(tc.want), &want)
			for key, v := range want {
				line := key + ": " + strings.ToLower(strings.TrimSpace(jsonScalar(v)))
				if !hasLine(text, line) {
					t.Errorf("text output lacks the line %q:\n%s", line, text)
				}
			}

			if after := f.snapshot(); !reflect.DeepEqual(before, after) {
				t.Errorf("the command changed the state directory")
			}
		})
	}
}

func jsonScalar(v any) string {
	b, _ := json.Marshal(v)
	return strings.Trim(string(b), `"`)
}

func hasLine(text, want string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

// TestAdherenceUnknownRunIsOneLineError: a run id with no journal exits
// non-zero with one line on stderr, prints nothing and writes nothing —
// not even the run's directory.
func TestAdherenceUnknownRunIsOneLineError(t *testing.T) {
	f := newAdhFixture(t)
	f.seed()
	before := f.snapshot()
	for _, argv := range [][]string{
		{"adherence", "tevel-nobody"},
		{"--json", "adherence", "tevel-nobody"},
	} {
		var code int
		var stdout, stderr string
		if argv[0] == "--json" {
			code, stdout, stderr = f.exec([]string{"--json"}, argv[1:]...)
		} else {
			code, stdout, stderr = f.exec(nil, argv...)
		}
		if code != exitError {
			t.Errorf("%v: exit %d, want %d", argv, code, exitError)
		}
		if stdout != "" {
			t.Errorf("%v: stdout %q, want none", argv, stdout)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "tevel-nobody") {
			t.Errorf("%v: stderr %q, want one line naming the run", argv, stderr)
		}
	}
	if after := f.snapshot(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused read changed the state directory")
	}
}

// TestAdherenceRefusals: the scheduler's own journal, a research run and a
// missing run id are refused without a write.
func TestAdherenceRefusals(t *testing.T) {
	f := newAdhFixture(t)
	f.seed()
	f.record("tevel-res1", events.ActorScheduler, events.RunClaimed, map[string]any{
		"bead": "tevel-res1", events.RunClaimedWorkflowKey: events.WorkflowResearch,
	})
	before := f.snapshot()
	for _, argv := range [][]string{
		{"adherence", config.SchedulerRunID},
		{"adherence", "tevel-res1"},
		{"adherence"},
		{"adherence", adhFleetRun, "extra"},
	} {
		code, stdout, stderr := f.exec(nil, argv...)
		if code == exitOK || stdout != "" || stderr == "" || strings.Contains(stderr, "unknown subcommand") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want a refusal", argv, code, stdout, stderr)
		}
	}
	if after := f.snapshot(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused read changed the state directory")
	}
}

// TestAdherenceAttributionAcceptsBothSpawnGenerations: persona, model and
// effort are printed from run.spawned whether the record carries the older
// persona_source label or fallback (with fallback_reason) or orchestrator; a
// spawn without the keys prints no attribution.
func TestAdherenceAttributionAcceptsBothSpawnGenerations(t *testing.T) {
	cases := []struct {
		name  string
		spawn map[string]any
		want  map[string]any
	}{
		{"label", map[string]any{"persona": "senior-engineer", "model": "m-label", "persona_source": "label", "effort": "high"},
			map[string]any{"persona": "senior-engineer", "model": "m-label", "effort": "high"}},
		{"fallback", map[string]any{"persona": "mid-engineer", "model": "m-fb", "persona_source": "fallback", "fallback_reason": "unbound"},
			map[string]any{"persona": "mid-engineer", "model": "m-fb"}},
		{"orchestrator", map[string]any{"persona": "orchestrator", "model": "m-orch", "persona_source": "orchestrator", "effort": "xhigh"},
			map[string]any{"persona": "orchestrator", "model": "m-orch", "effort": "xhigh"}},
		{"legacy", map[string]any{"pane_id": "p1"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdhFixture(t)
			run := "tevel-" + tc.name
			f.record(run, events.ActorScheduler, events.RunClaimed, map[string]any{"bead": run})
			f.record(run, events.ActorScheduler, events.RunSpawned, tc.spawn)
			code, stdout, stderr := f.exec([]string{"--json"}, "adherence", run)
			if code != exitOK || stderr != "" {
				t.Fatalf("exit %d, stderr %q", code, stderr)
			}
			doc, _ := adhJSON(t, stdout)
			got, present := doc["attribution"]
			if tc.want == nil {
				if present {
					t.Errorf("attribution = %v, want none", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("attribution = %v, want %v", got, tc.want)
			}
			_, text, _ := f.exec(nil, "adherence", run)
			for key, v := range tc.want {
				if !hasLine(text, key+": "+v.(string)) {
					t.Errorf("text output lacks %s: %v:\n%s", key, v, text)
				}
			}
		})
	}
}
