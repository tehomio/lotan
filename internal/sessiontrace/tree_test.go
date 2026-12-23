package sessiontrace

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// treeTestBase is the time of report 0 in every tree test; report i is at
// treeTestBase + i seconds and the session ends at treeTestBase + len seconds.
var treeTestBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// treeR is a test shorthand for one report: phase and detail.
type treeR struct{ phase, detail string }

// treeReportsFor builds reports with Seq = i+1 and Time = base + i seconds.
func treeReportsFor(rs ...treeR) []treeReport {
	out := make([]treeReport, len(rs))
	for i, r := range rs {
		out[i] = treeReport{
			Seq: int64(i + 1), Time: treeTestBase.Add(time.Duration(i) * time.Second),
			Phase: r.phase, Detail: r.detail,
		}
	}
	return out
}

// treeSessionEnd is the clean session end of a report sequence.
func treeSessionEnd(reports []treeReport) time.Time {
	return treeTestBase.Add(time.Duration(len(reports)) * time.Second)
}

// treeBuildClosed builds the tree and closes it at the session end.
func treeBuildClosed(rs ...treeR) *tree {
	reports := treeReportsFor(rs...)
	t := treeBuild(reports)
	t.close(treeSessionEnd(reports))
	return t
}

// treeWorkflowIndex returns the index of mol's workflow, failing when absent.
func treeWorkflowIndex(t *testing.T, tr *tree, mol string) int {
	t.Helper()
	for i, w := range tr.Workflows {
		if w.Mol == mol {
			return i
		}
	}
	t.Fatalf("no workflow %q in %+v", mol, tr.Workflows)
	return -1
}

// treeStepAt returns the index of the step opened by report r, failing when
// that report opened none.
func treeStepAt(t *testing.T, tr *tree, r int) int {
	t.Helper()
	for i, s := range tr.Steps {
		if s.Report == r {
			return i
		}
	}
	t.Fatalf("report %d opened no step", r)
	return -1
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow keys (R9)
func TestTreeSplitPhase(t *testing.T) {
	cases := []struct {
		phase, wf, step string
		ok              bool
	}{
		{"build.intake", "build", "intake", true},
		{"review-panel.end", "review-panel", "end", true},
		{"a1.b2-c", "a1", "b2-c", true},
		{"build", "", "", false},
		{"Build.intake", "", "", false},
		{"build.verify.extra", "", "", false},
		{"build.", "", "", false},
		{".intake", "", "", false},
		{"1build.intake", "", "", false},
		{"build.intake\n", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		wf, st, ok := treeSplitPhase(c.phase)
		if wf != c.wf || st != c.step || ok != c.ok {
			t.Errorf("treeSplitPhase(%q) = (%q, %q, %v), want (%q, %q, %v)", c.phase, wf, st, ok, c.wf, c.step, c.ok)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Position detail tokens (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Position report detail (R9)
func TestDetailParsingMatchesContractVectors(t *testing.T) {
	raw, err := os.ReadFile("../telemetry/testdata/contract-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Details []struct {
			Detail string                     `json:"detail"`
			Tokens map[string]json.RawMessage `json:"tokens"`
		} `json:"details"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	keys := []string{"step", "mol", "arm", "parent", "domain", "bead", "outcome"}
	compared := 0
	for _, d := range file.Details {
		var want treeTokens
		dst := map[string]*string{
			"step": &want.Step, "mol": &want.Mol, "arm": &want.Arm, "parent": &want.Parent,
			"domain": &want.Domain, "bead": &want.Bead, "outcome": &want.Outcome,
		}
		if len(d.Tokens) != len(keys) {
			t.Fatalf("detail %q: tokens has %d keys, want the %d known ones", d.Detail, len(d.Tokens), len(keys))
		}
		for _, k := range keys {
			v, ok := d.Tokens[k]
			if !ok {
				t.Fatalf("detail %q: tokens lacks %q", d.Detail, k)
			}
			var s *string
			if err := json.Unmarshal(v, &s); err != nil {
				t.Fatalf("detail %q token %q: %v", d.Detail, k, err)
			}
			if s != nil {
				*dst[k] = *s
			}
		}
		if got := treeParseDetail(d.Detail); got != want {
			t.Errorf("treeParseDetail(%q) = %+v, want %+v", d.Detail, got, want)
		}
		compared++
	}
	if compared < 9 {
		t.Fatalf("compared %d contract detail vectors, want >= 9", compared)
	}

	own := []struct {
		detail string
		want   treeTokens
	}{
		{"step=tevel-mol-a step=tevel-mol-b", treeTokens{Step: "tevel-mol-b"}},
		{"arm=pkg-a arm=Bad", treeTokens{}},
		{"mol=k=v=w arm=pkg-a", treeTokens{Arm: "pkg-a"}},
		// The key ends at the FIRST "=": a later arm whose value holds "=" is
		// still the arm key, rejected, and (last wins) clears the earlier one.
		{"arm=pkg-a arm=x=y", treeTokens{}},
		{"barewordmol mol=tevel-mol-x", treeTokens{Mol: "tevel-mol-x"}},
		{"mol", treeTokens{}},
		{"  bead=tevel-x1\toutcome=blocked\n", treeTokens{Bead: "tevel-x1", Outcome: "blocked"}},
	}
	for _, c := range own {
		if got := treeParseDetail(c.detail); got != c.want {
			t.Errorf("treeParseDetail(%q) = %+v, want %+v", c.detail, got, c.want)
		}
	}
}

func TestTreeReportsOfKeepsOnlyPositionReports(t *testing.T) {
	t0 := treeTestBase
	records := []events.Event{
		{Seq: 3, Event: events.RunClaimed, Data: map[string]any{"phase": "build.intake"}},
		{Seq: 4, Event: events.WorkerPhase, Data: map[string]any{"phase": "build.intake", "detail": "mol=tevel-mol-b1"}},
		{Seq: 7, Event: events.WorkerPhase, Data: map[string]any{"phase": 7, "detail": []any{"x"}}},
		{Seq: 9, Event: events.WorkerPhase, Data: map[string]any{"phase": "planning"}},
		{Seq: 10, Event: events.WorkerFinished},
	}
	times := []time.Time{t0, t0.Add(time.Second), t0.Add(2 * time.Second), t0.Add(3 * time.Second), t0.Add(4 * time.Second)}
	want := []treeReport{
		{Seq: 4, Time: times[1], Phase: "build.intake", Detail: "mol=tevel-mol-b1"},
		{Seq: 7, Time: times[2]},
		{Seq: 9, Time: times[3], Phase: "planning"},
	}
	if got := treeReportsOf(records, times); !reflect.DeepEqual(got, want) {
		t.Fatalf("treeReportsOf = %+v, want %+v", got, want)
	}
}

// treeDiffSpans reports every expected span subject lacks or got differently,
// and every extra span it has. Shared by the tree and fold vector tests.
func treeDiffSpans[V any](t *testing.T, subject string, got, want map[string]V, equal func(g, w V) bool) {
	t.Helper()
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("span %s is expected but the %s has none", k, subject)
			continue
		}
		if !equal(g, w) {
			t.Errorf("span %s = %+v, want %+v", k, g, w)
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s has extra span %s = %+v", subject, k, g)
		}
	}
}

// treeCheckCurrent compares the current step key after each report, gotAt(i)
// ("null" for none), against the fixture's want (nil for none).
func treeCheckCurrent(t *testing.T, want []*string, gotAt func(i int) string) {
	t.Helper()
	for i, c := range want {
		wantKey := "null"
		if c != nil {
			wantKey = *c
		}
		if gotKey := gotAt(i); gotKey != wantKey {
			t.Errorf("current after report %d = %s, want %s", i, gotKey, wantKey)
		}
	}
}

// treeNestReports is a build molecule with two package arms, its review-gate
// step, and review-panel wisped twice under that step, each panel bonding two
// specialist arms that report the panel root as mol, then the next build
// report.
var treeNestReports = []treeR{
	{"build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1 arm=pkg-a"},              // 0
	{"build.implement", "step=tevel-mol-s2 mol=tevel-mol-b1 arm=pkg-b"},              // 1
	{"build.review-gate", "step=tevel-mol-s3 mol=tevel-mol-b1 parent="},              // 2
	{"review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s3"}, // 3
	{"review-panel.review", "step=tevel-mol-p2 mol=tevel-mol-ra arm=security"},       // 4
	{"review-panel.review", "step=tevel-mol-p3 mol=tevel-mol-ra arm=perf"},           // 5
	{"review-panel.scope", "step=tevel-mol-q1 mol=tevel-mol-rb parent=tevel-mol-s3"}, // 6
	{"review-panel.review", "step=tevel-mol-q2 mol=tevel-mol-rb arm=security"},       // 7
	{"review-panel.review", "step=tevel-mol-q3 mol=tevel-mol-rb arm=perf"},           // 8
	{"build.merge", "step=tevel-mol-s4 mol=tevel-mol-b1 parent="},                    // 9
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow envelope spans (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow span parenting (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Nested invocations name their parent step (R9)
func TestWorkflowSpansNestUnderTheInvokingStep(t *testing.T) {
	tr := treeBuildClosed(treeNestReports...)

	if len(tr.Workflows) != 3 {
		t.Fatalf("workflows = %+v, want one build and two review-panel", tr.Workflows)
	}
	b1, ra, rb := treeWorkflowIndex(t, tr, "tevel-mol-b1"), treeWorkflowIndex(t, tr, "tevel-mol-ra"), treeWorkflowIndex(t, tr, "tevel-mol-rb")
	if tr.Workflows[b1].Workflow != "build" || tr.Workflows[ra].Workflow != "review-panel" || tr.Workflows[rb].Workflow != "review-panel" {
		t.Fatalf("workflow names = %+v", tr.Workflows)
	}
	gate := treeStepAt(t, tr, 2)
	for _, w := range []int{ra, rb} {
		if p := tr.Workflows[w].Parent; p.Kind != treeParentStep || p.Step != gate {
			t.Errorf("%s parent = %+v, want the review-gate step %d", tr.Workflows[w].Mol, p, gate)
		}
		if tr.Workflows[w].ParentStep != "tevel-mol-s3" {
			t.Errorf("%s ParentStep = %q", tr.Workflows[w].Mol, tr.Workflows[w].ParentStep)
		}
	}
	if p := tr.Workflows[b1].Parent; p.Kind != treeParentWorker {
		t.Errorf("build parent = %+v, want the worker", p)
	}

	steps := map[string]int{}
	for _, s := range tr.Steps {
		if p := s.Parent; p.Kind != treeParentWorkflow || p.Mol != s.Mol {
			t.Errorf("step %d parent = %+v, want workflow %s", s.Report, p, s.Mol)
		}
		treeWorkflowIndex(t, tr, s.Mol)
		steps[s.Mol]++
	}
	for _, w := range tr.Workflows {
		if w.Steps != steps[w.Mol] {
			t.Errorf("%s Steps = %d, want %d", w.Mol, w.Steps, steps[w.Mol])
		}
	}
	if steps["tevel-mol-b1"] != 4 || steps["tevel-mol-ra"] != 3 || steps["tevel-mol-rb"] != 3 {
		t.Errorf("step counts = %v, want b1 4, ra 3, rb 3", steps)
	}

	// The first panel's still-open steps all end at the second panel's first
	// report, not at its own later reports or the session end.
	for _, r := range []int{3, 4, 5} {
		if s := tr.Steps[treeStepAt(t, tr, r)]; s.EndReport != 6 {
			t.Errorf("first panel step at report %d EndReport = %d, want 6", r, s.EndReport)
		}
	}
	// The second panel's steps end at the next build report.
	for _, r := range []int{6, 7, 8} {
		if s := tr.Steps[treeStepAt(t, tr, r)]; s.EndReport != 9 || s.OpenAtEnd {
			t.Errorf("second panel step at report %d EndReport = %d OpenAtEnd = %v, want 9", r, s.EndReport, s.OpenAtEnd)
		}
	}
	// The review-gate step stays open through both panels and closes at the
	// next build report; the package-arm steps survive the panels.
	if s := tr.Steps[gate]; s.EndReport != 9 {
		t.Errorf("review-gate EndReport = %d, want 9", s.EndReport)
	}
	for _, r := range []int{0, 1} {
		if s := tr.Steps[treeStepAt(t, tr, r)]; !s.OpenAtEnd {
			t.Errorf("package-arm step at report %d closed at %d, want open at session end", r, s.EndReport)
		}
	}

	rounds := map[[2]string][]int{}
	for _, s := range tr.Steps {
		k := [2]string{s.Workflow + "." + s.Step, s.Arm}
		rounds[k] = append(rounds[k], s.Round)
	}
	wantRounds := map[[2]string][]int{
		{"build.implement", "pkg-a"}:        {1},
		{"build.implement", "pkg-b"}:        {1},
		{"build.review-gate", ""}:           {1},
		{"review-panel.scope", ""}:          {1, 2},
		{"review-panel.review", "security"}: {1, 2},
		{"review-panel.review", "perf"}:     {1, 2},
		{"build.merge", ""}:                 {1},
	}
	if !reflect.DeepEqual(rounds, wantRounds) {
		t.Errorf("rounds per (phase, arm) = %v, want %v", rounds, wantRounds)
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Step span parenting (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow envelope spans (R2)
func TestStepWithoutMolKeepsTheWorkerParentAndNoWorkflowSpan(t *testing.T) {
	tr := treeBuildClosed(
		treeR{"build.intake", "step=tevel-mol-s1 domain=agentic bead=tevel-x1"},
		treeR{"build.implement", "step=tevel-mol-s2"},
		treeR{"build.implement", "arm=pkg-a"},
	)
	if len(tr.Workflows) != 0 {
		t.Fatalf("workflows = %+v, want none", tr.Workflows)
	}
	if len(tr.Steps) != 3 {
		t.Fatalf("steps = %+v, want 3", tr.Steps)
	}
	for i, s := range tr.Steps {
		if s.Parent.Kind != treeParentWorker || s.Parent.Report != i || s.Mol != "" {
			t.Errorf("step %d parent = %+v mol %q, want worker of report %d", i, s.Parent, s.Mol, i)
		}
	}
	if tr.Steps[0].EndReport != 1 || tr.Steps[0].Bead != "tevel-mol-s1" {
		t.Errorf("first mol-less step = %+v, want closed at report 1 by the next same-arm mol-less step", tr.Steps[0])
	}
	// A different arm does not close the mol-less step of the empty arm.
	if !tr.Steps[1].OpenAtEnd || !tr.Steps[2].OpenAtEnd || tr.Steps[2].Round != 1 {
		t.Errorf("steps = %+v, want both implement arms open at end, each round 1", tr.Steps[1:])
	}
}

func TestUnknownParentFallsBackToTheWorker(t *testing.T) {
	tr := treeBuildClosed(
		treeR{"build.review-gate", "step=tevel-mol-s1 mol=tevel-mol-b1"},
		treeR{"review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-nobody"},
	)
	w := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-ra")]
	if w.Parent.Kind != treeParentWorker || w.Parent.Report != 1 {
		t.Fatalf("parent = %+v, want the worker of report 1", w.Parent)
	}
	if w.ParentStep != "tevel-mol-nobody" {
		t.Errorf("ParentStep = %q, want the raw token", w.ParentStep)
	}
	// Being top-level, its report closes the build step it does not descend from.
	if tr.Steps[0].EndReport != 1 {
		t.Errorf("build step EndReport = %d, want 1", tr.Steps[0].EndReport)
	}
}

func TestWorkflowNamingItselfAsParentFallsBackToTheWorker(t *testing.T) {
	tr := treeBuildClosed(
		treeR{"build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1 parent=tevel-mol-b1"},
		treeR{"build.end", "step=tevel-mol-s2 mol=tevel-mol-b1 outcome=completed"},
	)
	w := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-b1")]
	if w.Parent.Kind != treeParentWorker || w.Parent.Report != 0 {
		t.Fatalf("parent = %+v, want the worker of report 0, never the workflow itself", w.Parent)
	}
	if w.ParentStep != "tevel-mol-b1" {
		t.Errorf("ParentStep = %q, want the raw token", w.ParentStep)
	}
	// As a top-level workflow, its end report speaks for the run.
	if !tr.Top.Present || tr.Top.Outcome != telemetry.WorkflowCompleted || !tr.Top.Supersedes {
		t.Errorf("Top = %+v, want present, completed, superseding", tr.Top)
	}
}

func TestParentResolutionPrefersTheLatestStepThenAMolecule(t *testing.T) {
	tr := treeBuildClosed(
		treeR{"build.verify", "step=tevel-mol-s1 mol=tevel-mol-b1"},                           // 0
		treeR{"build.check", "step=tevel-mol-s1 mol=tevel-mol-b1"},                            // 1: same bead, later step
		treeR{"review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s1"}, // 2
		treeR{"review-specialist.read", "mol=tevel-mol-rc parent=tevel-mol-b1"},               // 3
		treeR{"review-panel.again", "mol=tevel-mol-ra parent=tevel-mol-zz"},                   // 4: not a first report
	)
	ra := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-ra")]
	if ra.Parent.Kind != treeParentStep || tr.Steps[ra.Parent.Step].Report != 1 {
		t.Errorf("ra parent = %+v, want the later of the two steps with bead s1 (report 1)", ra.Parent)
	}
	rc := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-rc")]
	if rc.Parent != (treeParent{Kind: treeParentWorkflow, Mol: "tevel-mol-b1"}) {
		t.Errorf("rc parent = %+v, want workflow b1", rc.Parent)
	}
	if ra.ParentStep != "tevel-mol-s1" {
		t.Errorf("ra ParentStep = %q, want the first report's parent token", ra.ParentStep)
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow end report closes the workflow (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Terminal steps report the workflow end (R9)
func TestEndReportClosesTheWorkflow(t *testing.T) {
	reports := treeReportsFor(
		treeR{"build.review-gate", "step=tevel-mol-s1 mol=tevel-mol-b1"},                           // 0
		treeR{"review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s1"},      // 1
		treeR{"review-panel.synthesize", "step=tevel-mol-p2 mol=tevel-mol-ra parent=tevel-mol-s1"}, // 2
		treeR{"review-panel.end", "step=tevel-mol-p3 mol=tevel-mol-ra outcome=superseded"},         // 3
	)
	tr := treeBuild(reports)
	if len(tr.Steps) != 3 {
		t.Fatalf("steps = %+v, want 3 (the end report opens none)", tr.Steps)
	}
	for _, s := range tr.Steps {
		if s.Step == "end" {
			t.Errorf("a step was created for the end report: %+v", s)
		}
	}
	// "No round was counted" is not separately observable: a phase whose step
	// is "end" never opens a step, so its counter is never read.
	last := tr.Steps[2]
	if last.Step != "synthesize" || last.EndReport != 3 || !last.End.Equal(reports[3].Time) {
		t.Errorf("panel's last step = %+v, want ended by report 3", last)
	}
	w := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-ra")]
	if w.EndReport != 3 || !w.End.Equal(reports[3].Time) || w.Outcome != telemetry.WorkflowSuperseded {
		t.Errorf("workflow = %+v, want ended by report 3 with outcome superseded", w)
	}
	if tr.Current[3] != 0 {
		t.Errorf("current after the end report = %d, want the invoking build step 0", tr.Current[3])
	}
	if tr.Top.Present {
		t.Errorf("Top = %+v, want unset by a nested end report", tr.Top)
	}

	tr.close(treeSessionEnd(reports))
	w = tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-ra")]
	if w.OpenAtEnd || w.Outcome != telemetry.WorkflowSuperseded || !w.End.Equal(reports[3].Time) {
		t.Errorf("after close workflow = %+v, want its end report's End and outcome, not open", w)
	}
	if !tr.Steps[0].OpenAtEnd {
		t.Error("the invoking build step should be open at the session end")
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Early exits report the workflow end (R9)
func TestMolLessEndReportSetsTopAndClosesNothing(t *testing.T) {
	pre := treeBuildClosed(
		treeR{"build.intake", "step=tevel-mol-s1"},
		treeR{"build.end", "outcome=superseded"},
	)
	if pre.Top != (treeTop{Present: true, Outcome: telemetry.WorkflowSuperseded, Supersedes: true}) {
		t.Errorf("pre-pour Top = %+v, want superseded and Supersedes", pre.Top)
	}
	if !pre.Steps[0].OpenAtEnd || len(pre.Steps) != 1 {
		t.Errorf("steps = %+v, want the mol-less step untouched", pre.Steps)
	}
	if pre.Current[1] != 0 {
		t.Errorf("current after a mol-less end report = %d, want 0", pre.Current[1])
	}

	post := treeBuildClosed(
		treeR{"build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1"},
		treeR{"build.end", "outcome=blocked"},
	)
	if post.Top != (treeTop{Present: true, Outcome: telemetry.WorkflowBlocked}) {
		t.Errorf("post-pour Top = %+v, want blocked without Supersedes", post.Top)
	}
	if !post.Steps[0].OpenAtEnd || post.Workflows[0].EndReport != -1 {
		t.Errorf("tree = %+v, want nothing closed by a mol-less end report", post)
	}

	// A non-grammar report carrying a mol does not count as poured.
	ng := treeBuildClosed(
		treeR{"Build.Intake", "mol=tevel-mol-b1"},
		treeR{"build.end", ""},
	)
	if ng.Top != (treeTop{Present: true, Outcome: telemetry.WorkflowCompleted, Supersedes: true}) {
		t.Errorf("Top after only a non-grammar mol = %+v, want pre-pour", ng.Top)
	}
}

func TestArmEndReportClosesOnlyThatArm(t *testing.T) {
	tr := treeBuildClosed(
		treeR{"build.intake", "step=tevel-mol-s0 mol=tevel-mol-b1"},           // 0, arm ""
		treeR{"build.verify", "step=tevel-mol-s1 mol=tevel-mol-b1 arm=pkg-a"}, // 1
		treeR{"build.verify", "step=tevel-mol-s2 mol=tevel-mol-b1 arm=pkg-b"}, // 2
		treeR{"build.end", "mol=tevel-mol-b1 arm=pkg-a outcome=blocked"},      // 3
	)
	if tr.Steps[1].EndReport != 3 {
		t.Errorf("pkg-a step EndReport = %d, want 3", tr.Steps[1].EndReport)
	}
	if !tr.Steps[0].OpenAtEnd || !tr.Steps[2].OpenAtEnd {
		t.Errorf("steps = %+v, want the empty arm and pkg-b untouched", tr.Steps)
	}
	w := tr.Workflows[0]
	if w.EndReport != -1 || w.Outcome != telemetry.WorkflowAbandoned {
		t.Errorf("workflow = %+v, want not ended by an arm end report", w)
	}
	if tr.Top.Present {
		t.Errorf("Top = %+v, want unchanged by an arm end report", tr.Top)
	}
	if tr.Current[3] != 2 {
		t.Errorf("current after the arm end = %d, want pkg-b's step 2", tr.Current[3])
	}
}

func TestSecondEndReportDoesNotChangeOutcome(t *testing.T) {
	reports := treeReportsFor(
		treeR{"build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1"},
		treeR{"build.end", "mol=tevel-mol-b1 outcome=blocked"},
		treeR{"build.verify", "step=tevel-mol-s2 mol=tevel-mol-b1"},
		treeR{"build.end", "mol=tevel-mol-b1 outcome=completed"},
	)
	tr := treeBuild(reports)
	tr.close(treeSessionEnd(reports))
	w := tr.Workflows[0]
	if w.EndReport != 1 || w.Outcome != telemetry.WorkflowBlocked || !w.End.Equal(reports[1].Time) || w.OpenAtEnd {
		t.Errorf("workflow = %+v, want the first end report's outcome and end", w)
	}
	if tr.Steps[1].EndReport != 3 {
		t.Errorf("the later end report should still close steps: %+v", tr.Steps[1])
	}
	if tr.Top.Outcome != telemetry.WorkflowCompleted {
		t.Errorf("Top = %+v, want the latest top-level end report's outcome", tr.Top)
	}
}

func TestEndReportOutcomeDefaultsToCompleted(t *testing.T) {
	for _, detail := range []string{"mol=tevel-mol-b1", "mol=tevel-mol-b1 outcome=done", "mol=tevel-mol-b1 outcome=Blocked"} {
		tr := treeBuildClosed(
			treeR{"build.intake", "mol=tevel-mol-b1"},
			treeR{"build.end", detail},
		)
		if got := tr.Workflows[0].Outcome; got != telemetry.WorkflowCompleted {
			t.Errorf("%q: outcome = %q, want completed", detail, got)
		}
	}
}

func TestAbandonedWorkflowEndsAtTheLatestStepOrChildEnd(t *testing.T) {
	reports := treeReportsFor(
		treeR{"build.review-gate", "step=tevel-mol-s1 mol=tevel-mol-b1"},                      // 0
		treeR{"review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s1"}, // 1
		treeR{"review-specialist.read", "mol=tevel-mol-rc parent=tevel-mol-ra"},               // 2
		treeR{"review-specialist.end", "mol=tevel-mol-rc"},                                    // 3
		treeR{"build.end", "mol=tevel-mol-zz"},                                                // 4: a stray, step-less workflow
		treeR{"other.step", "mol=tevel-mol-yy"},                                               // 5: top-level, closes ra's scope
	)
	tr := treeBuild(reports)
	tr.close(treeSessionEnd(reports))
	ra := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-ra")]
	// ra's own scope step ends at report 5; its child rc ended at report 3.
	if ra.Outcome != telemetry.WorkflowAbandoned || !ra.End.Equal(reports[5].Time) || ra.OpenAtEnd {
		t.Errorf("ra = %+v, want abandoned, ending at its scope step's end (report 5)", ra)
	}
	b1 := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-b1")]
	// b1's gate step closes at 5 too, and its child ra ends at 5: not open.
	if b1.Outcome != telemetry.WorkflowAbandoned || !b1.End.Equal(reports[5].Time) || b1.OpenAtEnd {
		t.Errorf("b1 = %+v, want abandoned ending at report 5", b1)
	}
	zz := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-zz")]
	if zz.Outcome != telemetry.WorkflowCompleted || zz.Steps != 0 || !zz.End.Equal(reports[4].Time) {
		t.Errorf("zz = %+v, want completed by its own end report with no steps", zz)
	}
	yy := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-yy")]
	if !yy.OpenAtEnd || !yy.End.Equal(treeSessionEnd(reports)) {
		t.Errorf("yy = %+v, want open at the session end", yy)
	}

	// A child-only workflow ends at its child's end, and one with neither steps
	// nor children ends at its own start.
	reports = treeReportsFor(
		treeR{"build.end", "mol=tevel-mol-b1 arm=pkg-a"},                    // 0: creates b1 with no steps
		treeR{"review-panel.scope", "mol=tevel-mol-ra parent=tevel-mol-b1"}, // 1
		treeR{"review-panel.end", "mol=tevel-mol-ra"},                       // 2
		treeR{"plan.end", "mol=tevel-mol-cc arm=x"},                         // 3: no steps, no children
	)
	tr = treeBuild(reports)
	tr.close(treeSessionEnd(reports))
	b1 = tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-b1")]
	if b1.Outcome != telemetry.WorkflowAbandoned || !b1.End.Equal(reports[2].Time) || b1.OpenAtEnd {
		t.Errorf("child-only b1 = %+v, want ending at its child's end (report 2)", b1)
	}
	cc := tr.Workflows[treeWorkflowIndex(t, tr, "tevel-mol-cc")]
	if !cc.End.Equal(cc.Start) || cc.OpenAtEnd || cc.Outcome != telemetry.WorkflowAbandoned {
		t.Errorf("empty cc = %+v, want End = Start", cc)
	}
}

func TestCurrentBefore(t *testing.T) {
	reports := []treeReport{
		{Seq: 4, Time: treeTestBase, Phase: "build.intake"},
		{Seq: 9, Time: treeTestBase.Add(time.Second), Phase: "nope"},
		{Seq: 12, Time: treeTestBase.Add(2 * time.Second), Phase: "build.verify"},
	}
	tr := treeBuild(reports)
	if !slices.Equal(tr.Current, []int{0, 0, 1}) {
		t.Fatalf("Current = %v", tr.Current)
	}
	cases := map[int64]int{1: -1, 4: -1, 5: 0, 9: 0, 10: 0, 12: 0, 13: 1, 1 << 40: 1}
	for seq, want := range cases {
		if got := tr.currentBefore(seq); got != want {
			t.Errorf("currentBefore(%d) = %d, want %d", seq, got, want)
		}
	}
	if got := treeBuild(nil).currentBefore(5); got != -1 {
		t.Errorf("empty tree currentBefore = %d, want -1", got)
	}
}

// treeCapStepReports is n mol-less step reports, alternating two steps.
func treeCapStepReports(n int) []treeR {
	rs := make([]treeR, n)
	for i := range rs {
		rs[i] = treeR{[]string{"build.a", "build.b"}[i%2], ""}
	}
	return rs
}

func TestTreeCapStepsStopCreatingButEveryReportIsRead(t *testing.T) {
	rs := append(treeCapStepReports(treeMaxSteps+1),
		treeR{"build.end", "outcome=blocked"})
	tr := treeBuild(treeReportsFor(rs...))
	if len(tr.Reports) != len(rs) || len(tr.Current) != len(rs) {
		t.Fatalf("reports=%d current=%d, want %d", len(tr.Reports), len(tr.Current), len(rs))
	}
	if len(tr.Steps) != treeMaxSteps || !tr.Truncated {
		t.Fatalf("steps=%d truncated=%v", len(tr.Steps), tr.Truncated)
	}
	if !tr.Top.Present || tr.Top.Outcome != telemetry.WorkflowBlocked || !tr.Top.Supersedes {
		t.Fatalf("late top-level end lost: %+v", tr.Top)
	}
	for i := 0; i < treeMaxSteps; i++ {
		if tr.Current[i] != i {
			t.Fatalf("Current[%d] = %d before the cap, want %d", i, tr.Current[i], i)
		}
	}
	for i := treeMaxSteps; i < len(rs); i++ {
		if tr.Current[i] != -1 {
			t.Fatalf("Current[%d] = %d after the first dropped step report, want -1", i, tr.Current[i])
		}
	}
	if tr := treeBuild(treeReportsFor(treeCapStepReports(treeMaxSteps)...)); tr.Truncated || len(tr.Steps) != treeMaxSteps {
		t.Fatalf("exactly the cap: truncated=%v steps=%d", tr.Truncated, len(tr.Steps))
	}
}

func TestTreeCapLateWorkflowEndAndTopStillApply(t *testing.T) {
	rs := []treeR{{"build.a", "mol=m1"}}
	rs = append(rs, treeCapStepReports(treeMaxSteps+3)...)
	rs = append(rs,
		treeR{"build.end", "mol=m1 outcome=blocked"},
		treeR{"build.end", "outcome=abandoned"})
	reports := treeReportsFor(rs...)
	tr := treeBuild(reports)
	if !tr.Truncated || len(tr.Steps) != treeMaxSteps {
		t.Fatalf("truncated=%v steps=%d", tr.Truncated, len(tr.Steps))
	}
	w := tr.Workflows[treeWorkflowIndex(t, tr, "m1")]
	if w.EndReport != len(rs)-2 || w.Outcome != telemetry.WorkflowBlocked {
		t.Fatalf("workflow end = report %d outcome %q, want report %d failed", w.EndReport, w.Outcome, len(rs)-2)
	}
	if !tr.Top.Present || tr.Top.Outcome != telemetry.WorkflowAbandoned || tr.Top.Supersedes {
		t.Fatalf("top = %+v, want the late mol-less end (abandoned, not superseding)", tr.Top)
	}
}

func TestTreeCapWorkflowsStopCreating(t *testing.T) {
	ends := func(n int) []treeR {
		rs := make([]treeR, n)
		for i := range rs {
			rs[i] = treeR{"w.end", fmt.Sprintf("mol=m%d", i)}
		}
		return rs
	}
	t.Run("exactly the cap", func(t *testing.T) {
		tr := treeBuild(treeReportsFor(ends(treeMaxWorkflows)...))
		if tr.Truncated || len(tr.Workflows) != treeMaxWorkflows {
			t.Fatalf("truncated=%v workflows=%d", tr.Truncated, len(tr.Workflows))
		}
	})
	t.Run("dropped worker-parented mol still sets Top", func(t *testing.T) {
		rs := append(ends(treeMaxWorkflows+1),
			treeR{"w.end", "outcome=abandoned"},
			treeR{"w.end", fmt.Sprintf("mol=m%d outcome=blocked", treeMaxWorkflows)})
		tr := treeBuild(treeReportsFor(rs...))
		if len(tr.Workflows) != treeMaxWorkflows || !tr.Truncated {
			t.Fatalf("workflows=%d truncated=%v", len(tr.Workflows), tr.Truncated)
		}
		if !tr.Top.Present || tr.Top.Outcome != telemetry.WorkflowBlocked || !tr.Top.Supersedes {
			t.Fatalf("top = %+v, want blocked/superseding from the dropped mol's end", tr.Top)
		}
	})
	t.Run("dropped mol under an existing parent does not set Top", func(t *testing.T) {
		rs := append(ends(treeMaxWorkflows),
			treeR{"w.end", "outcome=abandoned"},
			treeR{"w.end", "mol=my parent=m0 outcome=blocked"},
			treeR{"w.end", "mol=my outcome=blocked"})
		tr := treeBuild(treeReportsFor(rs...))
		if len(tr.Workflows) != treeMaxWorkflows || !tr.Truncated {
			t.Fatalf("workflows=%d truncated=%v", len(tr.Workflows), tr.Truncated)
		}
		if tr.Top.Outcome != telemetry.WorkflowAbandoned || tr.Top.Supersedes {
			t.Fatalf("top = %+v, want the mol-less abandoned end untouched", tr.Top)
		}
	})
	t.Run("later mol-less step is still created", func(t *testing.T) {
		rs := append(ends(treeMaxWorkflows+1), treeR{"build.a", ""})
		tr := treeBuild(treeReportsFor(rs...))
		if len(tr.Steps) != 1 || tr.Current[len(rs)-1] != 0 || !tr.Truncated {
			t.Fatalf("steps=%d current=%d truncated=%v", len(tr.Steps), tr.Current[len(rs)-1], tr.Truncated)
		}
	})
	t.Run("step of a dropped mol is not applied", func(t *testing.T) {
		rs := append(ends(treeMaxWorkflows+1), treeR{"w.a", fmt.Sprintf("mol=m%d", treeMaxWorkflows)}, treeR{"build.a", ""})
		tr := treeBuild(treeReportsFor(rs...))
		if len(tr.Steps) != 0 || tr.Current[len(rs)-1] != -1 {
			t.Fatalf("steps=%d current=%d, want none and -1", len(tr.Steps), tr.Current[len(rs)-1])
		}
	})
}

func TestTreeCapJunkPhasesDoNotCountAgainstTheCap(t *testing.T) {
	rs := make([]treeR, 5000, 5001)
	for i := range rs {
		rs[i] = treeR{"not a phase", ""}
	}
	rs = append(rs, treeR{"build.a", ""})
	tr := treeBuild(treeReportsFor(rs...))
	if tr.Truncated || len(tr.Steps) != 1 || tr.Current[len(rs)-1] != 0 {
		t.Fatalf("truncated=%v steps=%d current=%d", tr.Truncated, len(tr.Steps), tr.Current[len(rs)-1])
	}
}

// treeCapLateEnds is 2000 open steps of one mol with distinct arms followed by
// n end reports for an arm no step carries.
func treeCapLateEnds(n int) []treeReport {
	rs := make([]treeR, 0, treeMaxSteps+n)
	for i := 0; i < treeMaxSteps; i++ {
		rs = append(rs, treeR{"build.a", fmt.Sprintf("mol=m1 arm=a%d", i)})
	}
	for i := 0; i < n; i++ {
		rs = append(rs, treeR{"w.end", "mol=m1 arm=zz"})
	}
	return treeReportsFor(rs...)
}

func BenchmarkTreeCapLateEnds(b *testing.B) {
	for _, n := range []int{20000, 200000} {
		reports := treeCapLateEnds(n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				treeBuild(reports)
			}
		})
	}
}

func BenchmarkTreeCapBuild(b *testing.B) {
	rs := make([]treeR, treeMaxSteps)
	for i := range rs {
		rs[i] = treeR{"build.a", fmt.Sprintf("arm=a%d", i)}
	}
	reports := treeReportsFor(rs...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		treeBuild(reports)
	}
}

// treeCapFillWorkflows is n worker-parented workflows, each opened and ended by
// one end report, filling the workflow cap when n == treeMaxWorkflows.
func treeCapFillWorkflows(n int) []treeR {
	rs := make([]treeR, n)
	for i := range rs {
		rs[i] = treeR{"w.end", fmt.Sprintf("mol=m%d", i)}
	}
	return rs
}

// A workflow dropped at the cap is top-level exactly when, uncapped, it would
// have been worker-parented: a child of a dropped workflow or of a dropped
// step's bead is not, so its end does not override the run outcome.
func TestTreeCapDroppedChildOfDroppedParentIsNotTopLevel(t *testing.T) {
	cases := map[string][]treeR{
		"child of a dropped mol": {
			{"w.end", "mol=mp arm=x"},
			{"w.end", "mol=mc parent=mp arm=x"},
			{"w.end", "mol=mp outcome=completed"},
			{"w.end", "mol=mc outcome=blocked"},
		},
		"grandchild of a dropped mol": {
			{"w.end", "mol=mp arm=x"},
			{"w.end", "mol=mc parent=mp arm=x"},
			{"w.end", "mol=mg parent=mc arm=x"},
			{"w.end", "mol=mp outcome=completed"},
			{"w.end", "mol=mg outcome=blocked"},
		},
		"child of a dropped step's bead": {
			{"w.a", "mol=mp step=b1"},
			{"w.end", "mol=mc parent=b1 arm=x"},
			{"w.end", "mol=mp outcome=completed"},
			{"w.end", "mol=mc outcome=blocked"},
		},
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			reports := treeReportsFor(append(treeCapFillWorkflows(treeMaxWorkflows), tail...)...)
			tr := treeBuild(reports)
			if !tr.Truncated || len(tr.Workflows) != treeMaxWorkflows {
				t.Fatalf("truncated=%v workflows=%d", tr.Truncated, len(tr.Workflows))
			}
			want := treeTop{Present: true, Outcome: telemetry.WorkflowCompleted, Supersedes: true}
			if tr.Top != want {
				t.Fatalf("top = %+v, want the dropped root's completed end %+v", tr.Top, want)
			}
		})
	}
	t.Run("dropped self-parent stays top-level", func(t *testing.T) {
		rs := append(treeCapFillWorkflows(treeMaxWorkflows),
			treeR{"w.end", "mol=ms parent=ms outcome=blocked"})
		reports := treeReportsFor(rs...)
		tr := treeBuild(reports)
		if !tr.Top.Present || tr.Top.Outcome != telemetry.WorkflowBlocked {
			t.Fatalf("top = %+v, want blocked", tr.Top)
		}
	})
}

// treeCapDroppedBeadTail fills the step cap under the top-level mp, drops the
// step report carrying bead bx, then creates mc (parent=bx) before the workflow
// cap: mp ends completed, then mc ends blocked.
func treeCapDroppedBeadTail() []treeR {
	rs := treeCapRepeat(treeMaxSteps, treeR{"w.a", "mol=mp"})
	for i := range rs {
		rs[i].detail = fmt.Sprintf("mol=mp step=cap%d", i)
	}
	return append(rs,
		treeR{"w.b", "mol=mp step=bx"},
		treeR{"w.end", "mol=mc parent=bx arm=x"},
		treeR{"w.end", "mol=mp outcome=completed"},
		treeR{"w.end", "mol=mc outcome=blocked"},
	)
}

// A workflow the workflow cap created, whose parent token names a step bead
// the step cap dropped, is not top-level: uncapped it hangs under that step,
// so its blocked end must not override the top-level completed end.
func TestTreeCapCreatedChildOfDroppedBeadIsNotTopLevel(t *testing.T) {
	reports := treeReportsFor(treeCapDroppedBeadTail()...)
	tr := treeBuild(reports)
	if !tr.Truncated || len(tr.Steps) != treeMaxSteps || len(tr.Workflows) != 2 {
		t.Fatalf("truncated=%v steps=%d workflows=%d", tr.Truncated, len(tr.Steps), len(tr.Workflows))
	}
	mc := tr.Workflows[1]
	if mc.Mol != "mc" || mc.Parent.Kind != treeParentDropped || mc.Parent.Report != treeMaxSteps+1 {
		t.Fatalf("mc = %+v, want a dropped-parent workflow placed by its first report", mc)
	}
	if mc.Outcome != telemetry.WorkflowBlocked {
		t.Fatalf("mc outcome = %q, want blocked", mc.Outcome)
	}
	want := treeTop{Present: true, Outcome: telemetry.WorkflowCompleted, Supersedes: true}
	if tr.Top != want {
		t.Fatalf("top = %+v, want the top-level completed end %+v", tr.Top, want)
	}
}

// treeCapRepeat is n copies of r.
func treeCapRepeat(n int, r treeR) []treeR {
	rs := make([]treeR, n)
	for i := range rs {
		rs[i] = r
	}
	return rs
}

// treeCapDeepChain is a chain of treeMaxWorkflows workflows, each parented by
// the previous one when chained, followed by n step reports on the last.
func treeCapDeepChain(n int, chained bool) []treeReport {
	var rs []treeR
	for i := 0; i < treeMaxWorkflows; i++ {
		d := fmt.Sprintf("mol=m%d arm=x", i)
		if chained && i > 0 {
			d += fmt.Sprintf(" parent=m%d", i-1)
		}
		rs = append(rs, treeR{"w.end", d})
	}
	for i := 0; i < n; i++ {
		rs = append(rs, treeR{"w.a", fmt.Sprintf("mol=m%d", treeMaxWorkflows-1)})
	}
	return treeReportsFor(rs...)
}

func BenchmarkTreeCapDeepChain(b *testing.B) {
	for _, chained := range []bool{false, true} {
		reports := treeCapDeepChain(treeMaxSteps, chained)
		b.Run(fmt.Sprintf("chained=%v", chained), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				treeBuild(reports)
			}
		})
	}
}
