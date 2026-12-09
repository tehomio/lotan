package runrecord

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

// validRecord is a balanced Build record: every class and count is observed,
// so Validate accepts it and each test breaks exactly one thing.
func validRecord() Record {
	return Record{
		SchemaVersion: SchemaVersion,
		Run:           "run-1",
		Origin:        OriginScheduler,
		Workflow:      WorkflowBuild,
		Lane:          LaneSingle,
		Outcome:       OutcomeCompleted,
		GoalBead:      "tevel-1",
		MoleculeRoot:  "mol-1",
		StartedAt:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		EndedAt:       time.Date(2026, 1, 2, 4, 4, 5, 0, time.UTC),
		WallSeconds:   100,
		Time: TimeClasses{
			HumanWait:         ptr(10.0),
			CIMergeWait:       ptr(20.0),
			SchedulerOverhead: ptr(10.0),
			AgentActive:       ptr(55.0),
			Unattributed:      ptr(5.0),
		},
		TimeDetail: TimeDetail{DependencyWait: 4},
		Counts: Counts{
			Spawns: ptr(int64(2)), SubagentSpawns: ptr(int64(3)), ReviewRounds: ptr(int64(1)),
			Questions: ptr(int64(0)), Respawns: ptr(int64(0)), Stalls: ptr(int64(0)),
			Lost: ptr(int64(0)), Revives: ptr(int64(1)),
		},
		Quality: Quality{
			ReviewFindings:   map[string]int64{"build:nit": 2},
			ChangesRequested: ptr(int64(2)),
		},
	}
}

func marshalKeys(t *testing.T, r Record) map[string]json.RawMessage {
	t.Helper()
	b, err := Marshal(r)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return m
}

func TestMarshalKeepsEveryTopLevelKey(t *testing.T) {
	m := marshalKeys(t, validRecord())
	want := []string{
		"schema_version", "run", "origin", "derived", "gaps", "controlled", "workflow", "lane",
		"outcome", "goal_bead", "molecule_root", "started_at", "ended_at", "wall_seconds", "time",
		"time_detail", "counts", "workflows", "steps", "phases", "tokens", "quality", "pr",
		"fingerprint",
	}
	var got []string
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("top-level keys = %v, want %v", got, want)
	}
	for _, k := range []string{"gaps", "workflows", "steps", "phases", "tokens"} {
		if string(m[k]) != "[]" {
			t.Errorf("%s = %s, want []", k, m[k])
		}
	}
	// Nested lists of the fingerprint also encode as lists, never null.
	var fp map[string]json.RawMessage
	if err := json.Unmarshal(m["fingerprint"], &fp); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"personas", "drift"} {
		if string(fp[k]) != "[]" {
			t.Errorf("fingerprint.%s = %s, want []", k, fp[k])
		}
	}
	var counts map[string]json.RawMessage
	if err := json.Unmarshal(m["counts"], &counts); err != nil {
		t.Fatal(err)
	}
	if len(counts) != 8 {
		t.Errorf("counts has %d keys, want 8", len(counts))
	}
	var td map[string]json.RawMessage
	if err := json.Unmarshal(m["time_detail"], &td); err != nil || string(td["dependency_wait"]) != "4" {
		t.Errorf("time_detail = %s (%v)", m["time_detail"], err)
	}
}

func TestChangesRequestedIsAnInteger(t *testing.T) {
	m := marshalKeys(t, validRecord())
	var q map[string]json.RawMessage
	if err := json.Unmarshal(m["quality"], &q); err != nil {
		t.Fatal(err)
	}
	if string(q["changes_requested"]) != "2" {
		t.Fatalf("changes_requested = %s, want the integer 2", q["changes_requested"])
	}
	r := validRecord()
	r.Quality = Quality{}
	q = nil
	if err := json.Unmarshal(marshalKeys(t, r)["quality"], &q); err != nil {
		t.Fatal(err)
	}
	if string(q["review_findings"]) != "null" || string(q["changes_requested"]) != "null" {
		t.Fatalf("unset quality = %v, want null review_findings and changes_requested", q)
	}
}

func TestMarshalIsIndentedWithTrailingNewlineAndUTC(t *testing.T) {
	r := validRecord()
	zone := time.FixedZone("x", 3*3600)
	r.StartedAt = r.StartedAt.In(zone)
	r.PR = PR{MergedAt: ptr(r.EndedAt.In(zone))}
	r.Workflows = []WorkflowRow{{Molecule: "mol-1", Workflow: "build", StartedAt: r.StartedAt, EndedAt: r.EndedAt.In(zone)}}
	b, err := Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(b, []byte("}\n")) || !bytes.Contains(b, []byte("\n  \"run\": ")) {
		t.Fatalf("not indented JSON with trailing newline:\n%s", b)
	}
	if n := strings.Count(string(b), "+03:00"); n != 0 {
		t.Fatalf("%d non-UTC timestamps in output:\n%s", n, b)
	}
	if !strings.Contains(string(b), `"started_at": "2026-01-02T03:04:05Z"`) {
		t.Fatalf("started_at is not RFC3339 UTC:\n%s", b)
	}
}

func TestRoundTripIsStable(t *testing.T) {
	r := validRecord()
	r.Gaps = []string{GapTimeAgentActive}
	r.Workflows = []WorkflowRow{{
		Molecule: "mol-1", Workflow: "build", StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		Outcome: OutcomeCompleted, Origin: OriginScheduler, ParentMolecule: ptr(""),
	}}
	r.Steps = []StepRow{{Molecule: "mol-1", Workflow: "build", Step: "plan", Arm: "a", Phase: "plan", Rounds: 1, Time: r.Time}}
	r.Phases = []PhaseRow{{Workflow: "build", Phase: "plan", Rounds: 1, Time: r.Time}}
	r.Tokens = []TokenRow{{Persona: "p", Input: ptr(int64(5)), Complete: true}}
	r.PR = PR{Number: ptr(int64(7)), MergeSHA: ptr("abc"), MergedAt: ptr(r.EndedAt)}
	r.Fingerprint = ComputeFingerprint(Components{ShacharVersion: ptr("1")})
	first, err := Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unmarshal(first)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("round trip changed the record:\n%s\n---\n%s", first, second)
	}
	if !got.StartedAt.Equal(r.StartedAt) || got.Workflows[0].StartedAt.Location() != time.UTC {
		t.Fatalf("times not preserved as UTC: %v", got.StartedAt)
	}
}

func TestUnmarshalRefusesOtherSchemaVersions(t *testing.T) {
	b, err := Marshal(validRecord())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Unmarshal(b); err != nil {
		t.Fatalf("version 1: %v", err)
	}
	for _, v := range []string{`"schema_version": 2`, `"schema_version": 0`} {
		bad := strings.Replace(string(b), `"schema_version": 1`, v, 1)
		if _, err := Unmarshal([]byte(bad)); err == nil {
			t.Errorf("%s accepted", v)
		}
	}
	if _, err := Unmarshal([]byte(`{"run":"x"}`)); err == nil {
		t.Error("record without schema_version accepted")
	}
	if _, err := Unmarshal([]byte(`not json`)); err == nil {
		t.Error("garbage accepted")
	}
}

func TestMarshalRefusesOtherSchemaVersions(t *testing.T) {
	r := validRecord()
	r.SchemaVersion = 2
	if _, err := Marshal(r); err == nil {
		t.Fatal("Marshal wrote a record Unmarshal would refuse")
	}
}

func TestValidate(t *testing.T) {
	if err := validRecord().Validate(); err != nil {
		t.Fatalf("valid record rejected: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*Record)
		want   string
	}{
		{"bad origin", func(r *Record) { r.Origin = "cron" }, "origin"},
		{"bad workflow", func(r *Record) { r.Workflow = "ship" }, "workflow"},
		{"bad lane", func(r *Record) { r.Lane = "huge" }, "lane"},
		{"bad outcome", func(r *Record) { r.Outcome = "done" }, "outcome"},
		{"lane on research", func(r *Record) { r.Workflow = WorkflowResearch }, "lane"},
		{"lane on deploy", func(r *Record) { r.Workflow = WorkflowDeploy }, "lane"},
		{"unknown lane without gap", func(r *Record) { r.Lane = LaneUnknown }, "lane"},
		{"classes not summing to wall", func(r *Record) { r.WallSeconds = 101 }, "wall_seconds"},
		{"blocker key", func(r *Record) { r.Quality.ReviewFindings = map[string]int64{"blocker": 1} }, "blocker"},
		{"build blocker key", func(r *Record) { r.Quality.ReviewFindings = map[string]int64{"build:blocker": 1} }, "build:blocker"},
		{"negative finding count", func(r *Record) { r.Quality.ReviewFindings = map[string]int64{"build:nit": -1} }, "build:nit"},
		{"negative count", func(r *Record) { r.Counts.Stalls = ptr(int64(-1)) }, "counts.stalls"},
		{"null agent_active without gap", func(r *Record) {
			r.Time.AgentActive = nil
			r.WallSeconds = 45
		}, "time.agent_active"},
		{"null count without gap", func(r *Record) { r.Counts.Lost = nil }, "counts.lost"},
		{"dependency_wait above overhead", func(r *Record) { r.TimeDetail.DependencyWait = 10.5 }, "dependency_wait"},
		{"dependency_wait with null overhead", func(r *Record) {
			r.Time.SchedulerOverhead = nil
			r.Gaps = []string{GapTimeSchedulerOverhead}
			r.WallSeconds = 90
		}, "dependency_wait"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := validRecord()
			tc.mutate(&r)
			err := r.Validate()
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestValidateAcceptsNullsNamedInGaps(t *testing.T) {
	r := validRecord()
	r.Time.AgentActive = nil
	r.WallSeconds = 45 // the non-null classes still balance
	r.Counts.Respawns = nil
	r.Lane = LaneUnknown
	r.Gaps = []string{GapTimeAgentActive, GapCountRespawns, GapLane}
	if err := r.Validate(); err != nil {
		t.Fatalf("record with null agent_active and gaps rejected: %v", err)
	}
}

func TestValidateSumToleranceIsRelative(t *testing.T) {
	r := validRecord()
	r.WallSeconds = 1e9
	r.Time = TimeClasses{
		HumanWait: ptr(1e9 - 100), CIMergeWait: ptr(0.0), SchedulerOverhead: ptr(100.0),
		AgentActive: ptr(1e-4), Unattributed: ptr(0.0),
	}
	r.TimeDetail = TimeDetail{}
	if err := r.Validate(); err != nil {
		t.Fatalf("within 1e-6 relative: %v", err)
	}
	r.WallSeconds = 1e9 * (1 + 1e-5)
	if err := r.Validate(); err == nil {
		t.Fatal("1e-5 relative error accepted")
	}
}

func TestTimeClasses(t *testing.T) {
	tc := TimeClasses{HumanWait: ptr(1.5), AgentActive: ptr(2.0)}
	if got := tc.Sum(); got != 3.5 {
		t.Errorf("Sum = %v, want 3.5", got)
	}
	if !tc.HasNull() {
		t.Error("HasNull = false with unset classes")
	}
	full := validRecord().Time
	if full.HasNull() || full.Sum() != 100 {
		t.Errorf("full classes: HasNull=%v Sum=%v", full.HasNull(), full.Sum())
	}
}
