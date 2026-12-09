package runrecord

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	journalfile "github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/strictjson"
)

// update regenerates the golden record from the Build fixture journal:
//
//	go test ./internal/runrecord -run TestFoldBuildJournal -update
//
// Review the diff of testdata/build.record.json before committing it.
var update = flag.Bool("update", false, "rewrite testdata/build.record.json from the fold")

// readJournal reads a fixture journal the way the scheduler reads journals.
func readJournal(t *testing.T, name string) []events.Event {
	t.Helper()
	evs, err := journalfile.Read(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 {
		t.Fatalf("%s: no events", name)
	}
	return evs
}

// readObject decodes a JSON object file with json.Number numbers, as the
// journal reader decodes event data.
func readObject(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := strictjson.Decode(string(b))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: not a JSON object", path)
	}
	return m
}

func mustMarshal(t *testing.T, r Record) []byte {
	t.Helper()
	b, err := Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func wantGaps(t *testing.T, r Record, want ...string) {
	t.Helper()
	for _, g := range want {
		if !slices.Contains(r.Gaps, g) {
			t.Errorf("gap %q missing from %v", g, r.Gaps)
		}
	}
}

func wantNoGaps(t *testing.T, r Record, notWant ...string) {
	t.Helper()
	for _, g := range notWant {
		if slices.Contains(r.Gaps, g) {
			t.Errorf("unexpected gap %q in %v", g, r.Gaps)
		}
	}
}

func wantCount(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("counts.%s = %v, want %d", name, deref(got), want)
	}
}

// deref renders an optional value for a message.
func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestFoldBuildJournal(t *testing.T) {
	evs := readJournal(t, "build.jsonl")
	in := Inputs{Phases: testPhases(t), Origin: OriginScheduler}
	r := Fold(evs, in)
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	got := mustMarshal(t, r)

	golden := filepath.Join("testdata", "build.record.json")
	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("record differs from %s (rerun with -update and review the diff):\n%s", golden, got)
	}

	shuffled := slices.Clone(evs)
	slices.Reverse(shuffled)
	if again := mustMarshal(t, Fold(shuffled, in)); !bytes.Equal(again, got) {
		t.Error("folding the same events again, in another slice order, gave different bytes")
	}

	wantCount(t, CountSpawns, r.Counts.Spawns, 1)
	wantCount(t, CountQuestions, r.Counts.Questions, 1)
	wantCount(t, CountReviewRounds, r.Counts.ReviewRounds, 2)
	wantCount(t, CountSubagentSpawns, r.Counts.SubagentSpawns, 3)
	if r.Run != "tevel-g1" || r.GoalBead != "tevel-g1" || r.MoleculeRoot != "G" {
		t.Errorf("run, goal_bead, molecule_root = %q, %q, %q", r.Run, r.GoalBead, r.MoleculeRoot)
	}
	if r.Workflow != WorkflowBuild || r.Lane != LaneSingle || r.Outcome != OutcomeCompleted {
		t.Errorf("workflow, lane, outcome = %q, %q, %q", r.Workflow, r.Lane, r.Outcome)
	}
	var nested []string
	for _, w := range r.Workflows {
		if w.Workflow == "review" && w.ParentMolecule != nil && *w.ParentMolecule == "G" {
			nested = append(nested, w.Molecule)
		}
	}
	if !slices.Equal(nested, []string{"R1", "R2"}) {
		t.Errorf("nested review invocations = %v, want one row each for R1 and R2", nested)
	}
	wantNoGaps(t, r, GapTokens, GapTokensSteps, GapTokensSpawn, GapFingerprintFiles, GapFingerprintShacharVersion,
		GapFingerprintHarness, GapQualityReviewFindings, GapQualityCIRedFirstPush, GapPRMergeSHA, GapOutcome)
}

func TestFoldArchivedBackfill(t *testing.T) {
	evs := readJournal(t, "archived.jsonl")
	in := Inputs{
		Phases:      testPhases(t),
		Origin:      OriginScheduler,
		Derived:     true,
		Summary:     readObject(t, filepath.Join("testdata", "archived.summary.json")),
		FoldedUsage: readObject(t, filepath.Join("testdata", "archived.usage.folded.json")),
	}
	r := Fold(evs, in)
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !r.Derived {
		t.Error("derived = false")
	}
	wantGaps(t, r, GapTokensSubagents, GapTokensSteps, GapFingerprintFiles, GapFingerprintShacharVersion,
		GapStepsPhaseUnverified, GapFingerprintFilesSkills)
	if r.Outcome != OutcomeCompleted {
		t.Errorf("outcome = %q, want the summary's completed", r.Outcome)
	}
	for _, s := range r.Steps {
		if s.Phase != PhaseUnknown {
			t.Errorf("step %s phase %q: unverified phases must stay unknown", s.Step, s.Phase)
		}
	}
	if r.Fingerprint.Files != nil || r.Fingerprint.ShacharVersion != nil {
		t.Errorf("fingerprint files %v, version %v: must not be guessed", r.Fingerprint.Files, deref(r.Fingerprint.ShacharVersion))
	}
	for _, row := range r.Tokens {
		if row.Subagent && (row.Input != nil || row.Output != nil || row.Complete) {
			t.Errorf("legacy subagent row %+v carries guessed tokens", row)
		}
		if !row.Subagent && (row.Persona != "senior-engineer" || row.Step != "" || row.Workflow != WorkflowBuild) {
			t.Errorf("legacy own row %+v: want the spawn identity, the record workflow and no step", row)
		}
	}
	wantCount(t, CountSubagentSpawns, r.Counts.SubagentSpawns, 2)

	// Without a worker.usage in the journal, the archived folded usage is
	// read the same way and takes the run's only spawn's identity.
	noUsage := slices.DeleteFunc(slices.Clone(evs), func(e events.Event) bool { return e.Event == workerUsageEvent })
	viaFile := Fold(noUsage, in)
	if !reflect.DeepEqual(viaFile.Tokens, r.Tokens) {
		t.Errorf("folded-usage rows %+v differ from the journal's %+v", viaFile.Tokens, r.Tokens)
	}
	wantNoGaps(t, viaFile, GapTokensSpawn, GapTokens)
	in.FoldedUsage = nil
	none := Fold(noUsage, in)
	wantGaps(t, none, GapTokens, GapCountSubagentSpawns)
	if len(none.Tokens) != 0 || none.Counts.SubagentSpawns != nil {
		t.Errorf("no usage at all: tokens %v, subagent_spawns %v", none.Tokens, deref(none.Counts.SubagentSpawns))
	}
}

func TestFoldManualJournal(t *testing.T) {
	r := Fold(readJournal(t, "manual.jsonl"), Inputs{Phases: testPhases(t), Origin: OriginManual})
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if r.Origin != OriginManual || r.GoalBead != "" || r.Workflow != WorkflowResearch {
		t.Errorf("origin, goal_bead, workflow = %q, %q, %q", r.Origin, r.GoalBead, r.Workflow)
	}
	for name, c := range map[string]*int64{
		CountRespawns: r.Counts.Respawns, CountStalls: r.Counts.Stalls,
		CountLost: r.Counts.Lost, CountRevives: r.Counts.Revives,
	} {
		if c != nil {
			t.Errorf("scheduler-only count %s = %d on a manual run", name, *c)
		}
	}
	wantGaps(t, r, GapCountRespawns, GapCountStalls, GapCountLost, GapCountRevives, GapFingerprintFiles,
		GapQualityReviewFindings, GapCountReviewRounds)
	wantNoGaps(t, r, GapStartedAt, GapEndedAt, GapFingerprintHarness, GapFingerprintShacharVersion)
	if r.WallSeconds != 120 || r.Time.HumanWait == nil || *r.Time.HumanWait != 60 {
		t.Errorf("wall %v, human_wait %v: want the worker.started-to-finished clock with the input wait", r.WallSeconds, deref(r.Time.HumanWait))
	}
	if h := r.Fingerprint.Harness; h == nil || *h != (Harness{Name: "pi", Version: "1.7.0"}) {
		t.Errorf("harness = %v", deref(h))
	}
}

func TestFoldMalformedDataDoesNotPanic(t *testing.T) {
	junk := []any{nil, true, "x", 1.5, -3, []any{1, "a"}, map[string]any{"a": []any{}}}
	keys := []string{
		"spawn", "steps", "subagents", "harness", "input_tokens", "count", "complete", "counts", "rounds",
		"first_push_ci", "foreign_commits", "changes_requested", "merge_sha", "number", "state", "review_decision",
		"shachar_version", "asset_hashes", "persona", "phase", "detail", "bead", "workflow", "human_gate", "blocked_by",
	}
	names := []string{
		events.RunClaimed, events.RunSpawned, events.RunRevived, events.WorkerStarted, events.WorkerPhase,
		workerUsageEvent, events.RunReviewFindings, events.RunPRState, events.RunBlocked, events.RunParked,
		events.WorkerFinished, events.RunArchived,
	}
	for _, v := range junk {
		var evs []events.Event
		for i, name := range names {
			data := map[string]any{}
			for _, k := range keys {
				data[k] = v
			}
			evs = append(evs, events.Event{Seq: int64(len(names) - i), Event: name, TS: "not a time", Data: data})
		}
		evs = append(evs, events.Event{Seq: 99, Event: workerUsageEvent})
		for _, origin := range []string{OriginScheduler, OriginManual, "bogus"} {
			in := Inputs{Origin: origin, Derived: true, Summary: map[string]any{"run": v, "outcome": v}, FoldedUsage: map[string]any{"steps": v}}
			r := Fold(evs, in)
			if err := r.Validate(); err != nil {
				t.Errorf("junk %v, origin %q: Validate: %v", v, origin, err)
			}
			if _, err := Marshal(r); err != nil {
				t.Errorf("junk %v, origin %q: Marshal: %v", v, origin, err)
			}
		}
	}
	if err := Fold(nil, Inputs{}).Validate(); err != nil {
		t.Errorf("empty journal: Validate: %v", err)
	}
}
