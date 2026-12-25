package webview

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/testutil"
)

func golden(t *testing.T, v View) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Golden(t, "testdata/golden/"+t.Name()+".golden", append(b, '\n'))
}

func runIDs(rs []RunView) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.Run)
	}
	return out
}

func TestComposeDrainModeGolden(t *testing.T) {
	f := newFixture(t)
	f.addDrain()
	in := f.inputs()
	in.Drains = []drainstatus.Entry{
		{ID: "d-b1", Kind: "bead", Title: "loose bead", Status: "open", Rank: 1, Note: "loose bead", Total: 1, Workable: 1, Blocked: []string{}, NeedsHuman: []string{}, NoAuto: []string{}, PulledIn: []string{}, Outside: []drainstatus.Blocker{}},
		{ID: "d-e1", Kind: "epic", Title: "outer epic", Status: "open", Rank: 2, Note: "outer epic", Priority: 1, MaxPriority: intp(2), Total: 3, Closed: 1, Workable: 1, Blocked: []string{"d-a3"}, NeedsHuman: []string{}, NoAuto: []string{}, PulledIn: []string{}, Outside: []drainstatus.Blocker{}},
	}
	golden(t, Compose(in))
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Per-fleet sections
// @spec-ref: openspec/specs/lotan/web/spec.md#Questions outside every fleet
func TestComposeAttentionQuestionsRequestsGolden(t *testing.T) {
	f := newFixture(t)
	f.addAttention()
	v := Compose(f.inputs())
	golden(t, v)

	al := v.Fleet
	var kinds []string
	for _, r := range al.Attention {
		kinds = append(kinds, r.Run+":"+r.Kind+":"+r.Reason)
	}
	wantKinds := []string{
		"run-a-blocked:blocked:needs a decision",
		"run-a-exhausted:exhausted:out of attempts",
		"run-a-handoff:handoff-stuck:pane never closed",
		"run-a-stalled:stalled:screen unchanged",
		"run-parked:blocked:on hold",
	}
	if !slices.Equal(kinds, wantKinds) {
		t.Errorf("attention = %v, want %v", kinds, wantKinds)
	}
	for _, r := range al.Attention {
		if r.Since == "" {
			t.Errorf("%s: since empty", r.Run)
		}
	}
	if got := runIDs(al.InProgress); !slices.Equal(got, []string{"run-a-blocked", "run-a-exhausted", "run-a-handoff", "run-a-ok", "run-a-stalled", "run-u"}) {
		t.Errorf("in_progress = %v, want all six active non-parked runs", got)
	}
	var questions []string
	for _, q := range al.Questions {
		questions = append(questions, q.Run+"/"+q.QuestionID)
	}
	if !slices.Equal(questions, []string{"run-a-ok/q-1", "run-u/q-2", "_scheduler/q-3"}) || !slices.Equal(al.Questions[0].Options, []string{"left", "right"}) {
		t.Errorf("questions = %+v", al.Questions)
	}
	if len(al.ResearchPending) != 2 || al.ResearchPending[0].Bead != "t-7" || al.ResearchPending[1].Bead != "t-8" {
		t.Errorf("research_pending = %+v", al.ResearchPending)
	}
	if !v.Scheduler.Failing || v.Scheduler.FailingSince == "" || v.Scheduler.Error != "bd unreachable" {
		t.Errorf("scheduler = %+v", v.Scheduler)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Tracker failure and hostile text
func TestComposeTrackerUnavailableGolden(t *testing.T) {
	f := newFixture(t)
	f.addDrain()
	f.addAttention()
	f.bead("x", "open", "needs-spec")
	in := f.inputs()
	in.Drains = []drainstatus.Entry{{ID: "partial", Rank: 1, Closed: 1}}
	in.TrackerErr = errors.New("bd list: connection refused")
	golden(t, Compose(in))
}

func TestComposePreservesEpicCloseoutOnDrains(t *testing.T) {
	closeout := model.EpicCloseout{Epic: "d-e1", Stage: model.CloseoutReleaseFailed, PRNumber: 7, PRURL: "https://gh/pr/7", Detail: "release run failed"}
	want := &drainstatus.Closeout{Stage: "release-failed", PRNumber: 7, PRURL: "https://gh/pr/7", Detail: "release run failed"}
	f := newFixture(t)
	f.addDrain()
	in := f.inputs()
	in.Board.EpicCloseouts = map[string]model.EpicCloseout{"d-e1": closeout}
	in.Drains = []drainstatus.Entry{{ID: "d-b1", Rank: 0}, {ID: "d-e1", Rank: 1}}
	in.TrackerErr = errors.New("bd list: connection refused")
	byID := map[string]DrainView{}
	for _, d := range Compose(in).Drains {
		byID[d.ID] = d
	}
	if got := byID["d-e1"].Closeout; !reflect.DeepEqual(got, want) {
		t.Errorf("epic closeout = %+v, want %+v", got, want)
	}
	if got := byID["d-b1"].Closeout; got != nil {
		t.Errorf("drain without a closeout got %+v", got)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Requesting Research from the console
func TestComposeResearchEligible(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	f.bead("e-ok", "open", "needs-spec")
	f.bead("e-blk", "blocked", "domain:beta", "needs-spec")
	f.bead("e-run", "open", "needs-spec")
	f.bead("e-req", "open", "needs-spec")
	f.bead("e-goal", "open", "needs-spec")
	f.run("run-e", "e-run", "alpha", spawned("pane-e"))
	f.sched(researchRequested("e-req", "t", "alpha"))
	f.goals["e-goal"] = "goal-bead"
	got := Compose(f.inputs()).Fleet.ResearchEligible
	want := []BeadView{{Bead: "e-ok", Title: "title of e-ok", Priority: 2}, {Bead: "e-blk", Title: "title of e-blk", Priority: 2}}
	if !slices.Equal(got, want) {
		t.Errorf("eligible = %+v, want %+v", got, want)
	}
}

func TestComposeIsPureAcrossCalls(t *testing.T) {
	f := newFixture(t)
	f.addDrain()
	f.addAttention()
	in := f.inputs()
	boardBefore := f.board()
	unfinishedBefore := slices.Clone(in.Unfinished)
	goalsBefore := maps.Clone(in.ResearchGoals)
	if !reflect.DeepEqual(Compose(in), Compose(in)) {
		t.Error("two Compose calls on the same Inputs differ")
	}
	if !reflect.DeepEqual(in.Board, boardBefore) || !reflect.DeepEqual(in.Unfinished, unfinishedBefore) || !reflect.DeepEqual(in.ResearchGoals, goalsBefore) {
		t.Error("Compose mutated its input")
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Per-fleet sections
func TestComposeEmptyBoardMarshalsEmptyArrays(t *testing.T) {
	b, err := json.Marshal(Compose(Inputs{Mode: config.SelectionModeDrains}))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, key := range []string{"drains", "in_progress", "attention", "questions", "research_pending", "research_eligible"} {
		if !strings.Contains(s, `"`+key+`":[]`) {
			t.Errorf("%s is not []: %s", key, s)
		}
	}
	if strings.Contains(s, "null") || strings.Contains(s, `"backlog"`) || strings.Contains(s, `"fleets"`) {
		t.Errorf("zero view contains null: %s", s)
	}
	if !strings.Contains(s, `"mode":"drains"`) || !strings.Contains(s, `"ok":true`) {
		t.Errorf("zero view = %s", s)
	}
}

func TestComposeNoNullSlicesWithFleet(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	f.run("run-q", "x-1", "alpha", spawned("p"), question("q", "no options"))
	b, err := json.Marshal(Compose(f.inputs()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "null") {
		t.Errorf("view contains null: %s", b)
	}
}

func TestAttentionTakesFirstMatchingKind(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	handoff := ev{event: events.RunHandoffStuck, data: map[string]any{"kind": "forced", "reason": "handoff why"}}
	f.run("run-p1", "p-1", "alpha", spawned("p"), handoff,
		marker(events.RunStalled, "stalled why"), marker(events.RunExhausted, "exhausted why"), marker(events.RunBlocked, "blocked why"))
	f.run("run-p2", "p-2", "alpha", spawned("p"), handoff,
		marker(events.RunStalled, "stalled why"), marker(events.RunExhausted, "exhausted why"))
	f.run("run-p3", "p-3", "alpha", spawned("p"), handoff, marker(events.RunStalled, "stalled why"))
	f.run("run-p4", "p-4", "alpha", spawned("p"), handoff)
	f.run("run-p5", "p-5", "alpha", spawned("p"), marker(events.RunStalled, "stalled why"), marker(events.RunBlocked, "blocked why"))
	in := f.inputs()
	for id, r := range in.Board.Runs {
		if !r.Blocked && !r.Exhausted && !r.Stalled && !r.HandoffStuck {
			t.Fatalf("fixture: %s carries no flag", id)
		}
	}
	if r := in.Board.Runs["run-p1"]; !r.Blocked || !r.Exhausted || !r.Stalled || !r.HandoffStuck {
		t.Fatalf("fixture: run-p1 must carry all four flags: %+v", r)
	}
	if r := in.Board.Runs["run-p2"]; !r.Exhausted || !r.Stalled || !r.HandoffStuck {
		t.Fatalf("fixture: run-p2 must carry exhausted, stalled, handoff: %+v", r)
	}
	var got []string
	for _, r := range Compose(in).Fleet.Attention {
		got = append(got, r.Run+":"+r.Kind+":"+r.Reason)
	}
	want := []string{
		"run-p1:blocked:blocked why",
		"run-p2:exhausted:exhausted why",
		"run-p3:stalled:stalled why",
		"run-p4:handoff-stuck:handoff why",
		"run-p5:blocked:blocked why",
	}
	if !slices.Equal(got, want) {
		t.Errorf("attention = %v, want %v", got, want)
	}
}

func TestSortRunsActiveFirstThenRunID(t *testing.T) {
	f := newFixture(t)
	f.run("a", "s-a", "alpha", spawned("p"), ev{event: events.RunReleased})
	f.run("b", "s-b", "alpha", spawned("p"))
	f.run("c", "s-c", "alpha", spawned("p"))
	f.run("d", "s-d", "alpha", spawned("p"), ev{event: events.RunReleased})
	board := f.board()
	if board.Runs["a"].Active() || !board.Runs["b"].Active() {
		t.Fatal("fixture: lifecycles do not give the intended activity")
	}
	views := []RunView{{Run: "d"}, {Run: "c"}, {Run: "a"}, {Run: "b"}}
	sortRuns(views, board)
	if got := runIDs(views); !slices.Equal(got, []string{"b", "c", "a", "d"}) {
		t.Errorf("sortRuns = %v, want active b,c then inactive a,d", got)
	}
}

func TestComposeJoinsRunTerminalByPaneID(t *testing.T) {
	f := newFixture(t)
	f.addAttention()
	in := f.inputs()
	in.Terminals = []string{"pane-5", "t-unrelated"}
	v := Compose(in)
	for _, r := range v.Fleet.InProgress {
		switch {
		case r.Run == "run-a-ok":
			if r.Terminal == nil || *r.Terminal != (TerminalRef{Machine: LocalMachine, Terminal: "pane-5"}) {
				t.Errorf("run-a-ok terminal = %+v, want local/pane-5", r.Terminal)
			}
		case r.Terminal != nil:
			t.Errorf("%s joined %+v without a matching pane", r.Run, r.Terminal)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
func TestComposeProjectsQuestionAdminOnly(t *testing.T) {
	f := newFixture(t)
	f.registration = reg("alpha", nil)
	f.run("run-q", "x-1", "alpha", spawned("p"),
		question("q-routine", "Continue?"),
		ev{event: events.InputRequested, actor: events.ActorWorker, data: map[string]any{
			"question_id":                     "q-admin",
			"question":                        "Approve this deploy?",
			events.InputRequestedAdminOnlyKey: true,
		}},
	)
	qs := Compose(f.inputs()).Fleet.Questions
	if len(qs) != 2 {
		t.Fatalf("questions = %+v, want 2", qs)
	}
	byID := map[string]QuestionView{}
	for _, q := range qs {
		byID[q.QuestionID] = q
	}
	if byID["q-routine"].AdminOnly {
		t.Errorf("q-routine AdminOnly = true, want false")
	}
	if !byID["q-admin"].AdminOnly {
		t.Errorf("q-admin AdminOnly = false, want true")
	}
	routineJSON, err := json.Marshal(byID["q-routine"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(routineJSON), `"admin_only"`) {
		t.Errorf("routine question JSON should omit admin_only: %s", routineJSON)
	}
	adminJSON, err := json.Marshal(byID["q-admin"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(adminJSON), `"admin_only":true`) {
		t.Errorf("admin-only question JSON lacks admin_only:true: %s", adminJSON)
	}
}
