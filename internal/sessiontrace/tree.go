package sessiontrace

import (
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// treeGrammar is the position grammar a worker.phase must match to name a
// workflow step: "<workflow>.<step>", both lowercase kebab tokens.
var treeGrammar = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`)

// treeSplitPhase splits a grammar-matching phase into its workflow and step.
// ok is false (and both parts empty) when the phase does not match.
func treeSplitPhase(phase string) (workflow, step string, ok bool) {
	if !treeGrammar.MatchString(phase) {
		return "", "", false
	}
	workflow, step, _ = strings.Cut(phase, ".")
	return workflow, step, true
}

// treeTokens are the position-detail tokens a worker.phase detail carries.
// An empty field means the token was absent, empty or rejected by
// telemetry.SafeToken.
type treeTokens struct {
	Step, Mol, Arm, Parent, Domain, Bead, Outcome string
}

// treeParseDetail reads the space-separated key=value tokens of a position
// detail. A token without "=" is ignored, the key is split at the first "=",
// keys outside the seven known ones are ignored, every value passes through
// telemetry.SafeToken, and a repeated key keeps its last occurrence.
func treeParseDetail(detail string) treeTokens {
	var tok treeTokens
	for _, field := range strings.Fields(detail) {
		key, value, found := strings.Cut(field, "=")
		if !found {
			continue
		}
		var dst *string
		switch key {
		case "step":
			dst = &tok.Step
		case "mol":
			dst = &tok.Mol
		case "arm":
			dst = &tok.Arm
		case "parent":
			dst = &tok.Parent
		case "domain":
			dst = &tok.Domain
		case "bead":
			dst = &tok.Bead
		case "outcome":
			dst = &tok.Outcome
		default:
			continue
		}
		*dst, _ = telemetry.SafeToken(value)
	}
	return tok
}

// treeEndStep is the step name of an end report ("<workflow>.end"), which
// ends a workflow rather than entering a step.
const treeEndStep = "end"

// treeReport is one worker.phase position report.
type treeReport struct {
	Seq           int64
	Time          time.Time
	Phase, Detail string
}

// treeReportsOf extracts every worker.phase record, in record order, with its
// time taken from times (parallel to records). Non-grammar phases are kept;
// treeBuild skips them.
func treeReportsOf(records []events.Event, times []time.Time) []treeReport {
	var out []treeReport
	for i, r := range records {
		if r.Event != events.WorkerPhase {
			continue
		}
		phase, _ := r.Data["phase"].(string)
		detail, _ := r.Data["detail"].(string)
		out = append(out, treeReport{Seq: r.Seq, Time: times[i], Phase: phase, Detail: detail})
	}
	return out
}

// treeParentKind says what a step or workflow span hangs under.
type treeParentKind int

// The treeParentKind values.
const (
	treeParentWorker treeParentKind = iota
	treeParentStep
	treeParentWorkflow
	// treeParentDropped: the parent token names a span the caps did not
	// create (namesDropped). Placed under the worker like treeParentWorker
	// (Report set), but not top-level: uncapped it would hang under that span.
	treeParentDropped
)

// treeParent is the parent of a step or workflow span.
type treeParent struct {
	Kind   treeParentKind
	Step   int    // index into tree.Steps when Kind == treeParentStep
	Mol    string // when Kind == treeParentWorkflow
	Report int    // treeParentWorker, treeParentDropped: index of the report whose spawn decides the worker
}

// treeStep is one step span: one entry into a workflow step.
type treeStep struct {
	Seq            int64 // identity step:<Seq>
	Report         int   // index into the input reports
	Workflow, Step string
	Round          int
	Arm, Bead, Mol string // tokens arm, step and mol ("" = absent)
	Parent         treeParent
	Start, End     time.Time
	EndReport      int  // index of the closing report; -1 while open or closed by session end
	OpenAtEnd      bool // set by close() for steps still open
}

// treeWorkflow is one workflow span: one molecule.
type treeWorkflow struct {
	Mol, Workflow string
	FirstReport   int
	Start         time.Time
	ParentStep    string // the first report's parent token ("" absent)
	Parent        treeParent
	EndReport     int // index of the end report that ended it, -1 none
	Outcome       telemetry.WorkflowOutcome
	Steps         int // number of step spans carrying this Mol
	End           time.Time
	OpenAtEnd     bool
}

// treeTop is what a top-level end report says about the run.
type treeTop struct {
	Present    bool
	Outcome    telemetry.WorkflowOutcome
	Supersedes bool
}

// tree is the workflow/step tree built online from position reports.
type tree struct {
	Reports   []treeReport
	Steps     []treeStep     // in creation (report) order
	Workflows []treeWorkflow // in first-report order
	Current   []int          // per report: index into Steps of the current step after it, -1 none
	Top       treeTop
	// Truncated: a step or workflow the reports name was not created
	// (treeMaxSteps / treeMaxWorkflows), including a step report for a
	// workflow the workflow cap dropped.
	Truncated bool
	// minSeqFrom[j] is the minimum Seq of Reports[j:]; built by treeBuild.
	minSeqFrom []int64
}

// treeRoundKey keys the round counter: the full phase and the arm.
type treeRoundKey struct{ phase, arm string }

// treeMaxSteps caps the step spans one session's tree creates.
const treeMaxSteps = 2000

// treeMaxWorkflows caps the workflow spans one session's tree creates.
const treeMaxWorkflows = 2000

// treeMolArm keys the open-step counts by molecule and arm.
type treeMolArm struct{ mol, arm string }

// treeBuilder carries the online state treeBuild needs beyond the tree.
type treeBuilder struct {
	t       *tree
	rounds  map[treeRoundKey]int
	byMol   map[string]int // mol → index into t.Workflows
	sawMol  bool           // an earlier grammar-matching report carried a mol
	current int
	open    []int          // indices into t.Steps of open steps, ascending
	byBead  map[string]int // step bead token -> index of the latest step carrying it

	anc    []treeAncestry // per workflow: its ancestry, fixed at creation
	stepWf []int          // per step: index into t.Workflows of its Mol, -1 mol-less

	// lost: a step report could not create its step, because the step cap was
	// reached or its molecule's workflow was dropped by the workflow cap. The
	// true current step is then unknown (uncapped, that report would have
	// opened it and ended steps outside its scope), so later step reports are
	// not applied and every later position is -1.
	lost bool
	// droppedTop: mol of a workflow the workflow cap did not create. Presence
	// means "dropped at the cap"; the value means "top-level": its first report
	// named no parent, or one that resolves to no span, created or dropped
	// (see namesDropped). A child of a dropped workflow is never top-level, as
	// it would not be uncapped.
	droppedTop   map[string]bool
	droppedBeads map[string]bool    // step bead token of a step report that was not applied
	openByMol    map[string]int     // open-step count per Mol ("" = mol-less)
	openByArm    map[treeMolArm]int // open-step count per (Mol, Arm)
}

// treeBuild applies the tree rules to reports, in order. Every report is read,
// so end reports, the top-level outcome and positions are still processed on a
// long input; only what the tree creates is capped (see openWorkflow and
// stepReport), and Truncated is set when a creation was dropped.
func treeBuild(reports []treeReport) *tree {
	b := &treeBuilder{
		t:            &tree{Reports: reports, Current: make([]int, len(reports))},
		rounds:       map[treeRoundKey]int{},
		byMol:        map[string]int{},
		current:      -1,
		byBead:       map[string]int{},
		droppedTop:   map[string]bool{},
		droppedBeads: map[string]bool{},
		openByMol:    map[string]int{},
		openByArm:    map[treeMolArm]int{},
	}
	for i := range reports {
		b.report(i)
		b.t.Current[i] = b.current
	}
	n := len(reports)
	b.t.minSeqFrom = make([]int64, n)
	for j := n - 1; j >= 0; j-- {
		b.t.minSeqFrom[j] = reports[j].Seq
		if j+1 < n && b.t.minSeqFrom[j+1] < reports[j].Seq {
			b.t.minSeqFrom[j] = b.t.minSeqFrom[j+1]
		}
	}
	return b.t
}

// repeatsPrevious reports whether report i duplicates the one before it: same
// phase, step and arm. Such a report is skipped, so it opens and closes nothing.
func (b *treeBuilder) repeatsPrevious(i int, tok treeTokens) bool {
	if i == 0 {
		return false
	}
	prev := b.t.Reports[i-1]
	prevTok := treeParseDetail(prev.Detail)
	return b.t.Reports[i].Phase == prev.Phase && tok.Step == prevTok.Step && tok.Arm == prevTok.Arm
}

func (b *treeBuilder) report(i int) {
	t := b.t
	r := t.Reports[i]
	wf, st, ok := treeSplitPhase(r.Phase)
	if !ok {
		return
	}
	tok := treeParseDetail(r.Detail)
	if st != treeEndStep && b.repeatsPrevious(i, tok) {
		return
	}
	outcome := telemetry.WorkflowOutcome(tok.Outcome)
	if !outcome.Valid() {
		outcome = telemetry.WorkflowCompleted
	}
	prePour := !b.sawMol
	if tok.Mol != "" {
		b.sawMol = true
		b.openWorkflow(i, wf, tok)
	}

	if st == treeEndStep {
		b.endReport(i, tok, outcome, prePour)
	} else {
		b.stepOrDrop(i, wf, st, tok)
	}
	// The highest-index open step is the current one, unless a step report
	// was dropped: the true current step is then unknown.
	b.current = -1
	if !b.lost && len(b.open) > 0 {
		b.current = b.open[len(b.open)-1]
	}
}

// openWorkflow creates the workflow of tok.Mol on its first report. The parent
// resolves before the workflow is registered, so a report naming its own
// molecule as parent falls back to the worker instead of parenting itself.
func (b *treeBuilder) openWorkflow(i int, wf string, tok treeTokens) {
	if _, exists := b.byMol[tok.Mol]; exists {
		return
	}
	if _, dropped := b.droppedTop[tok.Mol]; dropped {
		return
	}
	parent := b.resolve(tok.Parent, i)
	// A worker fallback for a parent the caps dropped is not top-level, created
	// or not: uncapped, resolve would have found that span, so its end would
	// not set Top. Its span still hangs under the worker (workflowParent's
	// default). Truncated is set, as when that span was dropped.
	if parent.Kind == treeParentWorker && b.namesDropped(tok.Parent) {
		parent.Kind = treeParentDropped
		b.t.Truncated = true
	}
	if len(b.t.Workflows) >= treeMaxWorkflows {
		b.t.Truncated = true
		b.droppedTop[tok.Mol] = parent.Kind == treeParentWorker
		return
	}
	b.anc = append(b.anc, b.ancestryOf(parent))
	b.byMol[tok.Mol] = len(b.t.Workflows)
	b.t.Workflows = append(b.t.Workflows, treeWorkflow{
		Mol: tok.Mol, Workflow: wf, FirstReport: i, Start: b.t.Reports[i].Time,
		ParentStep: tok.Parent, EndReport: -1, Parent: parent,
	})
}

// endUnknownMol handles a workflow end for a molecule with no workflow. The
// top outcome is set only when the molecule was dropped at the cap (present in
// droppedTop) and its value is true, i.e. the workflow was top-level; a
// dropped child workflow, or any unknown molecule, sets nothing.
func (b *treeBuilder) endUnknownMol(mol string, outcome telemetry.WorkflowOutcome) {
	if b.droppedTop[mol] {
		b.t.Top = treeTop{Present: true, Outcome: outcome, Supersedes: true}
	}
}

func (b *treeBuilder) endReport(i int, tok treeTokens, outcome telemetry.WorkflowOutcome, prePour bool) {
	t := b.t
	if tok.Mol == "" {
		t.Top = treeTop{Present: true, Outcome: outcome, Supersedes: prePour}
		return
	}
	// Only scan when a matching step is open: endOpen with none is a no-op,
	// so every scan ends at least one step.
	if b.hasOpenMatch(tok) {
		b.endOpen(i, func(s int) bool {
			st := &t.Steps[s]
			return st.Mol == tok.Mol && (tok.Arm == "" || st.Arm == tok.Arm)
		})
	}
	if tok.Arm != "" {
		return
	}
	wi, ok := b.byMol[tok.Mol]
	if !ok {
		b.endUnknownMol(tok.Mol, outcome)
		return
	}
	w := &t.Workflows[wi]
	if w.EndReport < 0 {
		w.EndReport = i
		w.End = t.Reports[i].Time
		w.Outcome = outcome
	}
	if w.Parent.Kind == treeParentWorker {
		t.Top = treeTop{Present: true, Outcome: outcome, Supersedes: true}
	}
}

// stepOrDrop applies a step report, or drops it once one was lost (see lost),
// remembering its bead so a later workflow naming it is not taken as
// top-level (openWorkflow: dropped at the cap, or created as treeParentDropped).
func (b *treeBuilder) stepOrDrop(i int, wf, st string, tok treeTokens) {
	if !b.lost {
		b.stepReport(i, wf, st, tok)
	}
	if b.lost && tok.Step != "" {
		b.droppedBeads[tok.Step] = true
	}
}

// stepReport creates the step of a step report, or sets lost when the step
// cap is reached or its molecule's workflow was dropped. Every molecule a
// report names was opened by openWorkflow first, so an unknown one here is
// always a workflow-cap drop.
func (b *treeBuilder) stepReport(i int, wf, st string, tok treeTokens) {
	t := b.t
	wi, known := b.byMol[tok.Mol]
	if len(t.Steps) >= treeMaxSteps || (tok.Mol != "" && !known) {
		t.Truncated = true
		b.lost = true
		return
	}
	var anc treeAncestry
	if tok.Mol != "" {
		anc = b.anc[wi]
	}
	b.endOpen(i, func(s int) bool { return b.stepEndsOn(s, tok, anc) })
	key := treeRoundKey{phase: t.Reports[i].Phase, arm: tok.Arm}
	b.rounds[key]++
	parent := treeParent{Kind: treeParentWorker, Report: i}
	if !known {
		wi = -1
	} else {
		parent = treeParent{Kind: treeParentWorkflow, Mol: tok.Mol}
		t.Workflows[wi].Steps++
	}
	b.stepWf = append(b.stepWf, wi)
	idx := len(t.Steps)
	b.open = append(b.open, idx)
	b.openByMol[tok.Mol]++
	b.openByArm[treeMolArm{tok.Mol, tok.Arm}]++
	if tok.Step != "" {
		b.byBead[tok.Step] = idx
	}
	t.Steps = append(t.Steps, treeStep{
		Seq: t.Reports[i].Seq, Report: i, Workflow: wf, Step: st, Round: b.rounds[key],
		Arm: tok.Arm, Bead: tok.Step, Mol: tok.Mol, Parent: parent,
		Start: t.Reports[i].Time, EndReport: -1,
	})
}
