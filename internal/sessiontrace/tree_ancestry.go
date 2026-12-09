package sessiontrace

// treeBits is an immutable bitset over span indices: with returns a copy, so a
// set can be shared between ancestries.
type treeBits []uint64

// has reports whether i is in the set; a negative i never is.
func (s treeBits) has(i int) bool {
	return i >= 0 && i/64 < len(s) && s[i/64]&(1<<(uint(i)%64)) != 0
}

// with returns a copy of s with i added.
func (s treeBits) with(i int) treeBits {
	out := make(treeBits, max(len(s), i/64+1))
	copy(out, s)
	out[i/64] |= 1 << (uint(i) % 64)
	return out
}

// treeAncestry is what walking up from a molecule reaches: parent steps (by
// index into tree.Steps) and molecules (by index into tree.Workflows).
type treeAncestry struct {
	steps, mols treeBits
}

// resolve finds the parent named by a workflow's first report among the spans
// that already exist, so a workflow can never become its own ancestor.
func (b *treeBuilder) resolve(p string, i int) treeParent {
	if p == "" {
		return treeParent{Kind: treeParentWorker, Report: i}
	}
	if s, ok := b.byBead[p]; ok {
		return treeParent{Kind: treeParentStep, Step: s}
	}
	if _, ok := b.byMol[p]; ok {
		return treeParent{Kind: treeParentWorkflow, Mol: p}
	}
	return treeParent{Kind: treeParentWorker, Report: i}
}

// namesDropped reports whether p names a span the caps did not create: the
// molecule of a dropped workflow or the bead of a step report not applied.
// Uncapped, resolve would have found that span, so the parent is not the
// worker.
func (b *treeBuilder) namesDropped(p string) bool {
	_, mol := b.droppedTop[p]
	return mol || b.droppedBeads[p]
}

// ancestryOf is the ancestry of a workflow created under parent: the parent
// span and, through it, the parent's own ancestry. A workflow's parent never
// changes and resolves against spans that already exist, so each workflow's
// ancestry is computed once, at creation, from its parent's. It reaches
// through parent steps and workflows and stops at a parent step without a
// molecule or at a worker parent.
func (b *treeBuilder) ancestryOf(parent treeParent) treeAncestry {
	switch parent.Kind {
	case treeParentWorkflow:
		pw := b.byMol[parent.Mol]
		return treeAncestry{steps: b.anc[pw].steps, mols: b.anc[pw].mols.with(pw)}
	case treeParentStep:
		pw := b.stepWf[parent.Step]
		if pw < 0 {
			return treeAncestry{steps: treeBits(nil).with(parent.Step)}
		}
		return treeAncestry{steps: b.anc[pw].steps.with(parent.Step), mols: b.anc[pw].mols.with(pw)}
	}
	return treeAncestry{}
}

// stepEndsOn reports whether the open step s ends on a step report carrying
// tok: the same molecule and arm, both mol-less with the same arm, or a
// molecule outside s's scope. A molecule is in s's scope when walking up from
// it (anc) reaches s itself or another step or workflow of s's molecule.
func (b *treeBuilder) stepEndsOn(s int, tok treeTokens, anc treeAncestry) bool {
	step := b.t.Steps[s]
	if tok.Mol == "" {
		return step.Mol == "" && step.Arm == tok.Arm
	}
	if step.Mol == tok.Mol {
		return step.Arm == tok.Arm
	}
	return !anc.steps.has(s) && !anc.mols.has(b.stepWf[s])
}
