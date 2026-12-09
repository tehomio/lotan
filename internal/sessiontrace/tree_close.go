package sessiontrace

import (
	"sort"
	"time"

	"github.com/tehomio/lotan/internal/telemetry"
)

// treeCloseAcc accumulates the latest end and open-ness of a workflow's own
// steps and direct child workflows.
type treeCloseAcc struct {
	seen, open bool
	end        time.Time
}

func (a *treeCloseAcc) take(e time.Time, open bool) {
	if !a.seen || e.After(a.end) {
		a.end = e
	}
	a.seen = true
	a.open = a.open || open
}

// close ends every span still open at end: steps get End = end and
// OpenAtEnd, and every workflow without an end report is abandoned, ending at
// the latest end of its own steps and direct child workflows (at its start
// when it has none), open at end when any of them is. Call it at most once.
func (t *tree) close(end time.Time) {
	t.closeSteps(end)
	idx := make(map[string]int, len(t.Workflows))
	for wi := range t.Workflows {
		idx[t.Workflows[wi].Mol] = wi
	}
	acc := t.accumulateStepEnds(idx)
	t.closeWorkflows(idx, acc)
}

// closeSteps ends every step without an end report at end, open at end.
func (t *tree) closeSteps(end time.Time) {
	for s := range t.Steps {
		if t.Steps[s].EndReport < 0 {
			t.Steps[s].End = end
			t.Steps[s].OpenAtEnd = true
		}
	}
}

// accumulateStepEnds folds each step's end into the workflow of its molecule.
func (t *tree) accumulateStepEnds(idx map[string]int) []treeCloseAcc {
	acc := make([]treeCloseAcc, len(t.Workflows))
	for s := range t.Steps {
		if wi, ok := idx[t.Steps[s].Mol]; ok {
			acc[wi].take(t.Steps[s].End, t.Steps[s].OpenAtEnd)
		}
	}
	return acc
}

// closeWorkflows abandons every workflow without an end report and folds each
// workflow's end into its parent. A child resolves its parent against spans
// that already exist, so it always sits later in Workflows and is final before
// its parent.
func (t *tree) closeWorkflows(idx map[string]int, acc []treeCloseAcc) {
	for wi := len(t.Workflows) - 1; wi >= 0; wi-- {
		w := &t.Workflows[wi]
		w.OpenAtEnd = false
		if w.EndReport < 0 {
			w.Outcome = telemetry.WorkflowAbandoned
			w.End = w.Start
			if acc[wi].seen {
				w.End = acc[wi].end
			}
			w.OpenAtEnd = acc[wi].open
		}
		if pi, ok := idx[t.parentMol(w.Parent)]; ok {
			acc[pi].take(w.End, w.OpenAtEnd)
		}
	}
}

// parentMol is the molecule of the span p points at, or "" when none.
func (t *tree) parentMol(p treeParent) string {
	switch p.Kind {
	case treeParentWorkflow:
		return p.Mol
	case treeParentStep:
		return t.Steps[p.Step].Mol
	}
	return ""
}

// currentBefore is the current step after the last report whose seq is below
// seq, or -1 when no report precedes it. O(log n) via minSeqFrom, exact for
// non-monotone seqs.
func (t *tree) currentBefore(seq int64) int {
	j := sort.Search(len(t.minSeqFrom), func(j int) bool { return t.minSeqFrom[j] >= seq })
	if j == 0 {
		return -1
	}
	return t.Current[j-1]
}

func (b *treeBuilder) endStep(s, i int) {
	b.t.Steps[s].EndReport = i
	b.t.Steps[s].End = b.t.Reports[i].Time
	b.openByMol[b.t.Steps[s].Mol]--
	b.openByArm[treeMolArm{b.t.Steps[s].Mol, b.t.Steps[s].Arm}]--
}

// endOpen ends, at report i, every open step for which ends is true and drops
// it from the open index, preserving the order of the rest.
func (b *treeBuilder) endOpen(i int, ends func(s int) bool) {
	kept := b.open[:0]
	for _, s := range b.open {
		if ends(s) {
			b.endStep(s, i)
		} else {
			kept = append(kept, s)
		}
	}
	b.open = kept
}

// hasOpenMatch reports whether a step matching tok (its molecule, and its arm
// when tok names one) is still open.
func (b *treeBuilder) hasOpenMatch(tok treeTokens) bool {
	if tok.Arm != "" {
		return b.openByArm[treeMolArm{tok.Mol, tok.Arm}] > 0
	}
	return b.openByMol[tok.Mol] > 0
}
