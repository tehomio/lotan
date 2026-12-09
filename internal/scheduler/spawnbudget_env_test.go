// The spawn budget each pane is handed (spawnpane.go: resolvePaneBudget,
// wholeBudgetSeconds, workerArgv's --spawn-budget): the whole-second
// conversion, the orchestrator persona / Research / persona-less
// resolution (a Build pane's budget persona is the orchestrator persona,
// never the bead's label), the
// unresolved-tier fallback note, the wrapper argv, and the run.spawned /
// run.revived record.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/tiers"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	// budgetSettings binds the personas to models for the pane model. Spawn
	// budgets never read it: frontier membership is the resolved tier's, from
	// the ladder writeTierLadder lays down, in which the orchestrator persona
	// is capable (not frontier).
	budgetSettings = `{
  "subagents": {"agentOverrides": {
    "build-orchestrator": {"model": "anthropic/mid-model"},
    "mid-engineer": {"model": "anthropic/mid-model"},
    "senior-engineer": {"model": "anthropic/top-model"},
    "junior-engineer": {"model": "anthropic/top-model"},
    ` + orchestratorMechanicals + `
  }}
}`
	budgetDefault  = 1234.5
	budgetFrontier = 7777.9
)

// budgetWorld is the pane-model world with a Default != Frontier budget, the
// fully tiered ladder of writeTierLadder and "frontier" as the top tier.
func budgetWorld(t *testing.T, settings string, personas map[string]float64) *world {
	t.Helper()
	w := paneModelWorld(t, settings)
	writeTierLadder(t, w.S.Config.RepoRoot)
	w.S.Config.TopTier = config.TopTier{Tier: "frontier", TierSet: true}
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: budgetDefault, FrontierSeconds: budgetFrontier, Personas: personas,
	}
	return w
}

// budgetFlag is the value that follows the spawn-budget flag in argv, and
// whether the flag is present.
func budgetFlag(argv []string) (string, bool) {
	i := slices.Index(argv, "--"+worker.FlagSpawnBudget)
	if i < 0 || i+1 >= len(argv) {
		return "", false
	}
	return argv[i+1], true
}

// budgetNotes is the scheduler-journal notes resolvePaneBudget wrote (the
// scheduler journals unrelated notes too, such as tab creation).
func budgetNotes(w *world) []events.Event {
	w.t.Helper()
	var out []events.Event
	for _, ev := range w.schedulerEvents(events.Note) {
		if msg, _ := ev.Data["message"].(string); strings.HasPrefix(msg, "spawn budget for ") {
			out = append(out, ev)
		}
	}
	return out
}

func journaledBudget(t *testing.T, data map[string]any) (json.Number, any) {
	t.Helper()
	seconds, ok := data[spawnBudgetSecondsKey].(json.Number)
	if !ok {
		t.Fatalf("%s = %#v, want a json.Number: %v", spawnBudgetSecondsKey, data[spawnBudgetSecondsKey], data)
	}
	persona, ok := data[spawnBudgetPersonaKey]
	if !ok {
		t.Fatalf("payload has no %s: %v", spawnBudgetPersonaKey, data)
	}
	return seconds, persona
}

// TestWholeBudgetSeconds pins the exact integer conversion on its boundary
// values: floor, at least 1, at most MaxInt32, NaN is 1.
func TestWholeBudgetSeconds(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want int64
	}{
		{0.5, 1},
		{1, 1},
		{1.999, 1},
		{2.5, 2},
		{math.NaN(), 1},
		{-5, 1},
		{math.MaxInt32 - 1, math.MaxInt32 - 1},
		{math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 0.5, math.MaxInt32},
		{1e300, math.MaxInt32},
		{math.Inf(1), math.MaxInt32},
	} {
		if got := wholeBudgetSeconds(tc.in); got != tc.want {
			t.Errorf("wholeBudgetSeconds(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// A plain Build command resolves no persona: DefaultSeconds, persona "", and
// no tier is looked up (no scheduler note is journaled).
func TestSpawnBudgetPlainBuildCommand(t *testing.T) {
	w := budgetWorld(t, "", nil)
	w.S.Config.Worker.Command = []string{"pi", "/build {bead}"}
	// A persona label is present but the command never asks for it.
	w.tickOne("persona:senior-engineer")

	argv := w.lastSpawnArgv()
	if got, ok := budgetFlag(argv); !ok || got != "1234" {
		t.Fatalf("spawn-budget flag = %q, %v in %q, want 1234", got, ok, argv)
	}
	if i := slices.Index(argv, "--"+worker.FlagSpawnBudget); argv[i+2] != "--" {
		t.Errorf("argv = %q, want the flag and value immediately before %q", argv, "--")
	}
	seconds, persona := journaledBudget(t, w.spawnedData())
	if seconds != json.Number("1234") || persona != "" {
		t.Errorf("run.spawned budget = %v, %q; want 1234 and no persona", seconds, persona)
	}
	if notes := budgetNotes(w); len(notes) != 0 {
		t.Errorf("spawn budget notes = %+v, want none: a persona-less pane looks up no tier", notes)
	}
}

// The budget keys on the orchestrator persona: its [spawn_budget] personas
// override applies whatever persona the bead's label names, and the
// labelled persona's override never does.
func TestSpawnBudgetPersonaOverride(t *testing.T) {
	for name, labels := range map[string][]string{
		"labelled senior": {"persona:senior-engineer"},
		"labelled mid":    {"persona:mid-engineer"},
		"unlabelled":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := budgetWorld(t, budgetSettings, map[string]float64{
				orchestratorTestPersona: 42, "senior-engineer": 7, "mid-engineer": 9,
			})
			w.tickOne(labels...)

			if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "42" {
				t.Fatalf("spawn-budget flag = %q, %v, want 42 (the orchestrator persona's override)", got, ok)
			}
			seconds, persona := journaledBudget(t, w.spawnedData())
			if seconds != json.Number("42") || persona != orchestratorTestPersona {
				t.Errorf("run.spawned budget = %v, %q; want 42 and %s", seconds, persona, orchestratorTestPersona)
			}
			if notes := budgetNotes(w); len(notes) != 0 {
				t.Errorf("spawn budget notes = %+v, want none: the ladder carries the persona", notes)
			}
		})
	}
}

// The orchestrator persona gets FrontierSeconds when the ladder assigns it the
// top tier and DefaultSeconds otherwise, whatever the bead's label: a label
// naming a frontier persona (top-one) does not lift a non-frontier
// orchestrator, and a label naming a non-frontier persona (cap-one) does not
// lower a frontier one.
func TestSpawnBudgetFrontierAndTwin(t *testing.T) {
	for _, tc := range []struct {
		name, orchestratorTier, label, want string
	}{
		{"orchestrator frontier, label capable", "frontier", "persona:cap-one", "7777"},
		{"orchestrator not frontier, label frontier", "capable", "persona:top-one", "1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := budgetWorld(t, budgetSettings, nil)
			writeTierFile(t, w.S.Config.RepoRoot, tiers.DefaultPath, strings.Replace(tierLadder,
				"[personas.build-orchestrator]\ntier = \"capable\"",
				"[personas.build-orchestrator]\ntier = \""+tc.orchestratorTier+"\"", 1))
			w.tickOne(tc.label)

			if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != tc.want {
				t.Fatalf("spawn-budget flag = %q, %v, want %s", got, ok, tc.want)
			}
			seconds, persona := journaledBudget(t, w.spawnedData())
			if seconds != json.Number(tc.want) || persona != orchestratorTestPersona {
				t.Errorf("run.spawned budget = %v, %q; want %s and %s", seconds, persona, tc.want, orchestratorTestPersona)
			}
		})
	}
}

// A Research pane gets FrontierSeconds and persona "", even though Default
// differs and no settings exist.
func TestSpawnBudgetResearchRun(t *testing.T) {
	w := researchWorld(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: budgetDefault, FrontierSeconds: budgetFrontier, Personas: map[string]float64{},
	}
	w.tick()

	if len(w.Zellij.Spawns) != 1 {
		t.Fatalf("spawns = %d, want the one research pane", len(w.Zellij.Spawns))
	}
	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "7777" {
		t.Fatalf("spawn-budget flag = %q, %v, want 7777 (FrontierSeconds)", got, ok)
	}
	var data map[string]any
	for _, ev := range w.journal(researchBead) {
		if ev.Event == events.RunSpawned {
			data = ev.Data
		}
	}
	if data == nil {
		t.Fatal("research run has no run.spawned")
	}
	seconds, persona := journaledBudget(t, data)
	if seconds != json.Number("7777") || persona != "" {
		t.Errorf("run.spawned budget = %v, %q; want 7777 and no persona", seconds, persona)
	}
}

// A revive re-resolves the budget for the orchestrator persona, hands it to
// the new pane and journals it on run.revived, which still carries no
// "persona".
func TestSpawnBudgetRevive(t *testing.T) {
	w := budgetWorld(t, budgetSettings, map[string]float64{orchestratorTestPersona: 42, "senior-engineer": 7})
	w.tickOne("persona:senior-engineer")
	w.Beads.ReadyBeads = nil
	w.Beads.Records[paneModelBead] = beads.Bead(paneModelBead, "Do a thing",
		beads.WithLabels([]any{"persona:senior-engineer"}))
	spawnsBefore := len(w.Zellij.Spawns)

	w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
	report := w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if len(w.Zellij.Spawns) != spawnsBefore+1 {
		t.Fatalf("spawns = %d, want one more than %d", len(w.Zellij.Spawns), spawnsBefore)
	}
	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "42" {
		t.Errorf("revived spawn-budget flag = %q, %v, want 42", got, ok)
	}
	var revived *events.Event
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunRevived {
			revived = &ev
		}
	}
	if revived == nil {
		t.Fatal("no run.revived event")
	}
	seconds, persona := journaledBudget(t, revived.Data)
	if seconds != json.Number("42") || persona != orchestratorTestPersona {
		t.Errorf("run.revived budget = %v, %q; want 42 and %s", seconds, persona, orchestratorTestPersona)
	}
	if _, has := revived.Data["persona"]; has {
		t.Errorf("run.revived payload gained persona: %v", revived.Data)
	}
}

// A revive of a Research run hands out FrontierSeconds too.
func TestSpawnBudgetReviveResearchRun(t *testing.T) {
	w := researchWorld(t)
	w.S.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: budgetDefault, FrontierSeconds: budgetFrontier, Personas: map[string]float64{},
	}
	w.tick()
	w.Zellij.RemovePane(paneOrEmpty(w.run(researchBead).PaneID))
	if report := w.tick(); !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "7777" {
		t.Errorf("revived spawn-budget flag = %q, %v, want 7777", got, ok)
	}
	var data map[string]any
	for _, ev := range w.journal(researchBead) {
		if ev.Event == events.RunRevived {
			data = ev.Data
		}
	}
	if data == nil {
		t.Fatal("no run.revived event")
	}
	if seconds, persona := journaledBudget(t, data); seconds != json.Number("7777") || persona != "" {
		t.Errorf("run.revived budget = %v, %q; want 7777 and no persona", seconds, persona)
	}
}

// resolvePaneBudget directly: a Research workflow wins over a persona, and
// a persona whose tier cannot be resolved falls back to spawnBudgetFor's value
// with one note.
func TestResolvePaneBudgetResearchIgnoresPersona(t *testing.T) {
	w := budgetWorld(t, budgetSettings, map[string]float64{"mid-engineer": 42})
	got := w.S.resolvePaneBudget("tevel-r1", events.WorkflowResearch, "mid-engineer", &TickReport{})
	if want := (paneBudget{Persona: "", Seconds: 7777}); got != want {
		t.Errorf("resolvePaneBudget(research) = %+v, want %+v", got, want)
	}
}

func TestResolvePaneBudgetFallbackNote(t *testing.T) {
	for _, tc := range []struct {
		name     string
		personas map[string]float64
		want     int64
	}{
		{"default seconds", nil, 1234},
		{"persona override", map[string]float64{"x": 42}, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// "x" is outside the ladder's persona set: it resolves no tier.
			w := budgetWorld(t, "", tc.personas)
			report := &TickReport{}
			got := w.S.resolvePaneBudget(paneModelBead, events.WorkflowBuild, "x", report)

			if want := (paneBudget{Persona: "x", Seconds: tc.want}); got != want {
				t.Errorf("resolvePaneBudget = %+v, want %+v", got, want)
			}
			if tc.want != wholeBudgetSeconds(s0(tc.personas, "x", budgetDefault)) {
				t.Fatalf("fixture: want %d does not follow from the config", tc.want)
			}
			notes := budgetNotes(w)
			if len(notes) != 1 {
				t.Fatalf("spawn budget notes = %+v, want exactly one", notes)
			}
			if notes[0].Data["run"] != paneModelBead {
				t.Errorf("note run = %v, want %s", notes[0].Data["run"], paneModelBead)
			}
			if msg, _ := notes[0].Data["message"].(string); !strings.Contains(msg, `persona "x"`) {
				t.Errorf("note message = %q, want it to name persona \"x\"", msg)
			}
			if len(report.Errors) != 0 {
				t.Errorf("report.Errors = %v, want none", report.Errors)
			}
		})
	}
}

// s0 is the configured seconds for persona: its override, else def.
func s0(personas map[string]float64, persona string, def float64) float64 {
	if v, ok := personas[persona]; ok {
		return v
	}
	return def
}

// A failed note write is reported, never blocks, and the budget is still
// returned.
func TestResolvePaneBudgetNoteWriteFailureIsReported(t *testing.T) {
	w := budgetWorld(t, "", nil)
	// The scheduler journal path is a directory: Record cannot append to it.
	if err := os.MkdirAll(w.S.Store.JournalPath(config.SchedulerRunID), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	report := &TickReport{}
	got := w.S.resolvePaneBudget(paneModelBead, events.WorkflowBuild, "x", report)

	if want := (paneBudget{Persona: "x", Seconds: 1234}); got != want {
		t.Errorf("resolvePaneBudget = %+v, want %+v", got, want)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], paneModelBead+": could not journal the spawn budget note:") {
		t.Errorf("report.Errors = %q, want one could-not-journal line for %s", report.Errors, paneModelBead)
	}
}

// workerArgv with a budget puts the flag after --reserve-extra and before
// "--"; the exported WorkerArgv never carries it.
func TestWorkerArgvSpawnBudgetFlag(t *testing.T) {
	w := budgetWorld(t, "", nil)
	w.S.Config.Worker.Command = []string{"pi"}
	w.S.ReserveExtra = 2
	cfg := w.S.Config

	got, err := w.S.workerArgv("bead-1", "T", "/wt", "tok", false, events.WorkflowBuild, "", "", 7)
	if err != nil {
		t.Fatalf("workerArgv: %v", err)
	}
	want := []string{
		"wrap", "--repo", cfg.RepoRoot, "--state-dir", cfg.StateDir, "worker",
		"--run", "bead-1", "--spawn", "tok", "--reserve-extra", "2", "--spawn-budget", "7", "--", "pi",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("workerArgv = %q, want %q", got, want)
	}
	i := slices.Index(got, "7")
	if got[i-1] != "--"+worker.FlagSpawnBudget {
		t.Errorf("flag token = %q, want %q", got[i-1], "--"+worker.FlagSpawnBudget)
	}

	exported, err := w.S.WorkerArgv("bead-1", "T", "/wt", "tok", false, events.WorkflowBuild, "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	if _, has := budgetFlag(exported); has {
		t.Errorf("WorkerArgv = %q, want no spawn-budget flag", exported)
	}
	if zero, _ := w.S.workerArgv("bead-1", "T", "/wt", "tok", false, events.WorkflowBuild, "", "", 0); !reflect.DeepEqual(zero, exported) {
		t.Errorf("workerArgv(budget 0) = %q, want WorkerArgv's %q", zero, exported)
	}
}
