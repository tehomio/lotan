package cli

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
)

// pauseFixture is a temp repository and state directory with a clocked store
// for seeding journal records whose timestamps a test can name.
type pauseFixture struct {
	t    *testing.T
	opts options
	cfg  config.Config
	now  time.Time
}

func newPauseFixture(t *testing.T, schedulerTOML string) *pauseFixture {
	t.Helper()
	isolateEnvironment(t)
	t.Setenv("BEADS_ACTOR", "operator")
	repo := writeTempRepo(t, minimalSchedulerTOML+schedulerTOML)
	opts := options{repo: repo, stateDir: t.TempDir()}
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	return &pauseFixture{t: t, opts: opts, cfg: cfg, now: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)}
}

// record appends one record and returns its timestamp.
func (f *pauseFixture) record(run, event string, data map[string]any) string {
	f.t.Helper()
	st := store.New(f.cfg, func() time.Time { f.now = f.now.Add(time.Second); return f.now })
	rec, err := st.Record(run, event, data, events.ActorScheduler)
	if err != nil {
		f.t.Fatalf("record %s/%s: %v", run, event, err)
	}
	return rec.TS
}

// pause seeds a pause.set; an empty domain is a pause on every fleet.
func (f *pauseFixture) pause(domain, setBy, note string) string {
	f.t.Helper()
	data := map[string]any{"set_by": setBy, "note": note}
	if domain != "" {
		data[events.PauseDomainKey] = domain
	}
	return f.record(config.SchedulerRunID, events.PauseSet, data)
}

// holdPane seeds a run owned by domain that holds a pane.
func (f *pauseFixture) holdPane(run, domain string) {
	f.t.Helper()
	f.record(run, events.RunClaimed, map[string]any{"bead": "bead-" + run, "title": run, "domain": domain})
	f.record(run, events.RunSpawned, map[string]any{"pane_id": "pane-" + run})
}

func (f *pauseFixture) journal() []events.Event {
	f.t.Helper()
	return admissionJournal(f.t, f.opts)
}

func (f *pauseFixture) run(asJSON bool, argv ...string) (int, string, string) {
	opts := f.opts
	opts.json = asJSON
	var stdout, stderr bytes.Buffer
	code := runPauseSubcommand(argv, opts, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// mustRun runs pause and requires exit 0, empty stderr and stdout want.
func (f *pauseFixture) mustRun(want string, argv ...string) {
	f.t.Helper()
	code, out, errOut := f.run(false, argv...)
	if code != exitOK || errOut != "" || out != want {
		f.t.Fatalf("pause %v = %d\nstdout=%q\nstderr=%q\nwant stdout=%q", argv, code, out, errOut, want)
	}
}

// expectRefusal requires exit 2, empty stdout, stderr want and an unchanged
// _scheduler journal.
func (f *pauseFixture) expectRefusal(want string, argv ...string) {
	f.t.Helper()
	before := f.journal()
	code, out, errOut := f.run(false, argv...)
	if code != exitError || out != "" || errOut != want {
		f.t.Fatalf("pause %v = %d\nstdout=%q\nstderr=%q\nwant stderr=%q", argv, code, out, errOut, want)
	}
	if after := f.journal(); !reflect.DeepEqual(before, after) {
		f.t.Fatalf("journal changed on refusal: %#v -> %#v", before, after)
	}
}

// expectUnchanged runs fn and requires the _scheduler journal unchanged.
func (f *pauseFixture) expectUnchanged(fn func()) {
	f.t.Helper()
	before := f.journal()
	fn()
	if after := f.journal(); !reflect.DeepEqual(before, after) {
		f.t.Fatalf("journal changed: %#v -> %#v", before, after)
	}
}

// lastRecord returns the last _scheduler record, requiring the journal to
// have grown by exactly one since before.
func (f *pauseFixture) lastRecord(before []events.Event) events.Event {
	f.t.Helper()
	after := f.journal()
	if len(after) != len(before)+1 {
		f.t.Fatalf("journal grew by %d record(s), want 1: %#v", len(after)-len(before), after)
	}
	return after[len(after)-1]
}

func expectPauseRecord(t *testing.T, rec events.Event, event string, data map[string]any) {
	t.Helper()
	if rec.Event != event || rec.Actor != events.ActorScheduler || !reflect.DeepEqual(rec.Data, data) {
		t.Fatalf("record = %s by %s %#v, want %s by %s %#v", rec.Event, rec.Actor, rec.Data, event, events.ActorScheduler, data)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`pause` pauses every fleet
func TestPauseSetsAGlobalPause(t *testing.T) {
	f := newPauseFixture(t, "")
	f.holdPane("one", "rust")
	f.holdPane("two", "infra")
	before := f.journal()
	f.mustRun("paused every fleet: no new work will be admitted; runs in flight keep draining and lost runs are still revived\n"+
		"  2 run(s) currently hold a pane\n"+
		"  lotan pause --clear resumes admission\n", "--note", "why")
	expectPauseRecord(t, f.lastRecord(before), events.PauseSet, map[string]any{"set_by": "operator", "note": "why"})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`pause` pauses every fleet
func TestPauseIsIdempotent(t *testing.T) {
	f := newPauseFixture(t, "")
	at := f.pause("", "first", "")
	infraAt := f.pause("infra", "second", "")
	f.expectUnchanged(func() {
		f.mustRun("already paused every fleet (set by first at " + at + ")\n" +
			"  drained — no run holds a pane\n" +
			"  legacy scoped pause infra (cleared by pause --clear) (set by second at " + infraAt + ")\n" +
			"  lotan pause --clear resumes admission\n")
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Bare `pause --clear` lifts every pause
func TestPauseClearLiftsEveryPauseOneEventPerScope(t *testing.T) {
	f := newPauseFixture(t, "")
	f.pause("", "op", "")
	f.pause("infra", "op", "")
	before := f.journal()
	f.mustRun("cleared 2 pause(s) (every fleet, infra); every fleet admits new work from its next tick\n", "--clear", "--note", "done")
	after := f.journal()
	if len(after) != len(before)+2 {
		t.Fatalf("journal grew by %d record(s), want 2: %#v", len(after)-len(before), after)
	}
	expectPauseRecord(t, after[len(before)], events.PauseCleared, map[string]any{"reason": "done"})
	expectPauseRecord(t, after[len(before)+1], events.PauseCleared, map[string]any{events.PauseDomainKey: "infra", "reason": "done"})
	f.mustRun("no pause is set — every fleet admits new work\n", "--status")
}

func TestPauseClearLiftsALegacyScopedPauseAlone(t *testing.T) {
	f := newPauseFixture(t, "")
	f.pause("old", "op", "")
	before := f.journal()
	f.mustRun("cleared 1 pause(s) (old); every fleet admits new work from its next tick\n", "--clear")
	expectPauseRecord(t, f.lastRecord(before), events.PauseCleared, map[string]any{events.PauseDomainKey: "old", "reason": "cleared by hand"})
	f.mustRun("no pause is set — every fleet admits new work\n", "--status")
}

func TestPauseClearWithNoPauseSaysSo(t *testing.T) {
	f := newPauseFixture(t, "")
	f.expectUnchanged(func() { f.mustRun("no pause is set\n", "--clear") })
}

func decodePauses(t *testing.T, out string) []pausePayload {
	t.Helper()
	var got []pausePayload
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out)
	}
	return got
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Bare `pause --clear` lifts every pause
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`pause --status` shows pauses read-only
func TestPauseStatusListsPauses(t *testing.T) {
	f := newPauseFixture(t, "")
	f.expectUnchanged(func() {
		f.mustRun("no pause is set — every fleet admits new work\n", "--status")
		if code, out, errOut := f.run(true, "--status"); code != exitOK || errOut != "" || out != "[]\n" {
			t.Fatalf("--json --status = %d stdout=%q stderr=%q", code, out, errOut)
		}
	})
	f.holdPane("one", "infra")
	f.holdPane("two", "rust")
	at := f.pause("", "op", "global note")
	infraAt := f.pause("infra", "op2", "")
	f.expectUnchanged(func() {
		f.mustRun("paused: every fleet\n  set by op at "+at+"\n  global note\n  2 run(s) hold a pane\n"+
			"legacy scoped pause infra (cleared by pause --clear)\n  set by op2 at "+infraAt+"\n  1 run(s) hold a pane\n", "--status")
		code, out, errOut := f.run(true, "--status")
		if code != exitOK || errOut != "" {
			t.Fatalf("--json --status = %d stderr=%q", code, errOut)
		}
		want := []pausePayload{
			{Scope: "global", Domain: "", SetBy: "op", SetAt: at, Note: "global note", Active: 2},
			{Scope: "domain", Domain: "infra", SetBy: "op2", SetAt: infraAt, Note: "", Active: 1},
		}
		if got := decodePauses(t, out); !reflect.DeepEqual(got, want) {
			t.Fatalf("--json --status = %#v, want %#v", got, want)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`pause --status` shows pauses read-only
func TestPauseStatusRefusesNoteAndClear(t *testing.T) {
	f := newPauseFixture(t, "")
	f.pause("", "op", "")
	var usage bytes.Buffer
	pauseParserUsage(&usage)
	want := "lotan: --status is read-only and takes no other option\n" + usage.String()
	f.expectRefusal(want, "--status", "--note", "x")
	f.expectRefusal(want, "--status", "--clear")
}

func TestPauseClearIsTextUnderJSON(t *testing.T) {
	f := newPauseFixture(t, "")
	f.pause("", "op", "")
	code, out, errOut := f.run(true, "--clear")
	if want := "cleared 1 pause(s) (every fleet); every fleet admits new work from its next tick\n"; code != exitOK || errOut != "" || out != want {
		t.Fatalf("--json --clear = %d stdout=%q stderr=%q, want %q", code, out, errOut, want)
	}
	if code, out, _ := f.run(true, "--clear"); code != exitOK || out != "no pause is set\n" {
		t.Fatalf("--json --clear with none = %d stdout=%q", code, out)
	}
}

func TestPauseSetUnderJSONPrintsTheStateAfter(t *testing.T) {
	f := newPauseFixture(t, "")
	code, out, errOut := f.run(true)
	if code != exitOK || errOut != "" {
		t.Fatalf("--json pause = %d stderr=%q", code, errOut)
	}
	got := decodePauses(t, out)
	if len(got) != 1 || got[0].Scope != "global" || got[0].Domain != "" || got[0].SetBy != "operator" {
		t.Fatalf("--json pause = %#v", got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#No command accepts `--domain`
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`pause` pauses every fleet
func TestPauseRefusesTheDomainFlagAndExtras(t *testing.T) {
	f := newPauseFixture(t, "")
	before := f.journal()
	for _, argv := range [][]string{{"--domain", "infra"}, {"--clear", "--domain", "infra"}, {"--status", "--domain=infra"}} {
		if code, out, errOut := f.run(false, argv...); code != exitUsage || out != "" || !strings.Contains(errOut, "unrecognized arguments: --domain") {
			t.Fatalf("pause %v = %d stdout=%q stderr=%q", argv, code, out, errOut)
		}
	}
	if code, _, errOut := f.run(false, "extra"); code != exitUsage || !strings.HasSuffix(errOut, "lotan: error: unrecognized arguments: extra\n") {
		t.Fatalf("positional = %d stderr=%q", code, errOut)
	}
	if after := f.journal(); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed: %#v -> %#v", before, after)
	}
}

// pauseHostile carries an OSC title-set ending in BEL and a CSI clear-screen.
const pauseHostile = "\x1b]0;x\x07\x1b[2J"

func expectNoTerminalControls(t *testing.T, name, s string) {
	t.Helper()
	if strings.ContainsAny(s, "\x1b\x07") {
		t.Fatalf("%s carries ESC or BEL: %q", name, s)
	}
}

func TestPauseScrubsOperatorText(t *testing.T) {
	f := newPauseFixture(t, "")
	f.pause("", pauseHostile, pauseHostile)
	_, status, _ := f.run(false, "--status")
	expectNoTerminalControls(t, "pause --status", status)
	_, again, _ := f.run(false)
	expectNoTerminalControls(t, "idempotent pause", again)
	if !strings.Contains(again, "already paused every fleet") {
		t.Fatalf("idempotent pause = %q", again)
	}
	var out, errOut bytes.Buffer
	if code := runStatusSubcommand(nil, f.opts, &out, &errOut); code != exitOK {
		t.Fatalf("status = %d: %q", code, errOut.String())
	}
	expectNoTerminalControls(t, "status", out.String())
	if !strings.Contains(out.String(), "PAUSED, DRAINED — every fleet") {
		t.Fatalf("status = %q", out.String())
	}
}
