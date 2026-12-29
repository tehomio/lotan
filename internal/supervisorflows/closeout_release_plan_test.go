package supervisorflows

import (
	"testing"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// coPlan is an approved plan of run-1 naming epic e1 and fix PR 8, at its
// release step.
func coPlan() *releasetrain.PlanAuthorization {
	return &releasetrain.PlanAuthorization{
		PlanID: "plan-1", RunID: "run-1", Approved: true, ApprovedDigest: "sha256:aa", CurrentDigest: "sha256:aa",
		Epics: []string{"e1"}, FixPRs: []int{8}, FixPRHeads: map[int]string{8: coHead}, ReleaseStep: true,
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release-train capability gate and PR classification
// @spec-drift-reviewed: lotan-cxpa7.14
func TestCloseoutPreparesAPlannedPRAndLeavesItsMergeToTheRun(t *testing.T) {
	epic := epicPR(gateMergedPR)
	epic.TrainMode, epic.ReleasePlan = string(releasetrain.ModePatchOnly), coPlan()
	h := newCoHarness(epic)
	openPR(h, func(p *supervisorforge.PRSummary) {
		p.Title, p.Mergeable, p.MergeStateStatus = "feat: planned", "CONFLICTING", "DIRTY"
	})
	h.git.Active["origin/epic/e1|chg"] = true

	// Patch-only no longer holds it: the change is archived and pushed.
	wantKinds(t, h.tick(t))
	if len(h.git.Calls) == 0 || h.git.Calls[0] != "archive chg" {
		t.Fatalf("git calls = %v, want the planned PR archived", h.git.Calls)
	}

	// A conflicting sync is left to the run's conflict fix bead: no wake.
	h.git.Active["origin/epic/e1|chg"] = false
	h.git.Calls = nil
	h.git.Merge = MergeResult{Conflict: true, Files: []string{"a.go"}}
	wantKinds(t, h.tick(t))
	if len(h.git.Calls) == 0 || h.git.Calls[0] != "merge origin/main" {
		t.Fatalf("git calls = %v, want the base merged into the planned PR", h.git.Calls)
	}

	// Green and clean, it still waits for the release run to merge it.
	h.forge.PRs[0].Mergeable, h.forge.PRs[0].MergeStateStatus = "MERGEABLE", "CLEAN"
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 0 {
		t.Fatalf("closeout merged a planned item out of plan order: %+v", h.forge.Merges)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
func TestCloseoutMergesOnlyTheRunsOwnFixPRThroughItsHold(t *testing.T) {
	for name, tc := range map[string]struct {
		holdRun  string
		hubHold  bool
		wantMerg bool
	}{
		"its own run's hold":   {holdRun: "run-1", hubHold: true, wantMerg: true},
		"another run's hold":   {holdRun: "run-2", hubHold: true},
		"a hold set by person": {holdRun: "run-1"},
	} {
		t.Run(name, func(t *testing.T) {
			epic := epicPR(gateMergedPR)
			epic.Epic, epic.Branch, epic.Change = "fix1", "fix/soak", ""
			epic.ReleaseHold, epic.HoldRunID, epic.HoldSetByHub, epic.ReleasePlan = true, tc.holdRun, tc.hubHold, coPlan()
			h := newCoHarness(epic)
			openPR(h, func(p *supervisorforge.PRSummary) {
				p.Number, p.HeadRef, p.Title = 8, "fix/soak", "fix: soak regression"
			})
			h.forge.Files[8] = []string{"internal/x.go"}
			wantKinds(t, h.tick(t))
			if got := len(h.forge.Merges) == 1; got != tc.wantMerg {
				t.Fatalf("merges = %+v, want merged=%v", h.forge.Merges, tc.wantMerg)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release Please merge approval cards and fail-closed server execution
// @spec-drift-reviewed: lotan-cxpa7.14
func TestCloseoutApprovedPlanReplacesTheReleasePRApproval(t *testing.T) {
	h := newCoHarness(func() CloseoutEpic { e := releaseEpic("human"); e.ReleasePlan = coPlan(); return e }())
	openReleasePR(h)
	h.gh.CI[coHead] = model.CiSuccess
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 1 || h.forge.Merges[0].Number != 9 {
		t.Fatalf("merges = %+v, want the run's release PR merged without an approval wake", h.forge.Merges)
	}

	// A major release still asks a person.
	h = newCoHarness(func() CloseoutEpic { e := releaseEpic("human"); e.ReleasePlan = coPlan(); return e }())
	openReleasePR(h)
	h.forge.PRs[0].Title = "chore(main): release 1.0.0"
	h.gh.CI[coHead] = model.CiSuccess
	wantKinds(t, h.tick(t), WakeReleasePRApproval)
	if len(h.forge.Merges) != 0 {
		t.Fatalf("major release merged on the plan's authority: %+v", h.forge.Merges)
	}
}
