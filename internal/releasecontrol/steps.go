package releasecontrol

import (
	"fmt"
	"slices"
)

// Archetype is a repository type of the release pipeline
// (hub_release_plans.archetype).
type Archetype string

// Repository types: lotan, a zaphon component and tevel.
const (
	ArchetypeVersionedArtifact Archetype = "versioned-artifact"
	ArchetypeStagedMonorepo    Archetype = "staged-monorepo"
	ArchetypeContinuousGitOps  Archetype = "continuous-gitops"
)

func archetypeName(a Archetype) string {
	if a == "" {
		return "(unset)"
	}
	return string(a)
}

// StepKind is the kind of one release step (hub_release_steps.kind).
type StepKind string

// Step kinds, in the order of the design's step table, plus the rollback.
const (
	StepPrepare       StepKind = "prepare"
	StepMerge         StepKind = "merge"
	StepMainCI        StepKind = "main_ci"
	StepQualification StepKind = "qualification"
	StepPromote       StepKind = "promote"
	StepRelease       StepKind = "release"
	StepRollout       StepKind = "rollout"
	StepOperator      StepKind = "operator"
	StepSoak          StepKind = "soak"
	StepFleet         StepKind = "fleet"
	// StepRollback reverts the rollout; it is not part of the forward table.
	StepRollback StepKind = "rollback"
	// StepCIRerun records a bounded failed-jobs rerun for an attempt; it is not
	// part of the forward table.
	StepCIRerun StepKind = "ci_rerun"
	// StepApprovalGrant records a single-gate plan-approval grant on attempt 1
	// (seq -2); it is not part of the forward table.
	StepApprovalGrant StepKind = "approval_grant"
)

// Variants say how a step runs for a repository type.
const (
	VariantRCSandboxStaging = "rc-sandbox+staging"
	VariantDevInstances     = "dev-instances"
	VariantOnPullRequest    = "on-pull-request"
	VariantGitOpsPR         = "gitops-pr"
	VariantInstancePinPR    = "instance-pin-pr"
	VariantCIApply          = "ci-apply+flux"
)

// StepSpec is one planned step of an attempt.
type StepSpec struct {
	// Seq is the 1-based position within the attempt (hub_release_steps.seq).
	Seq  int
	Kind StepKind
	// Target is the operator target of a StepOperator.
	Target string
	// Variant says how the step runs for the repository type.
	Variant string
	// State is the run state while the step is current.
	State RunState
}

// StepOptions are the run facts that shape the step table.
type StepOptions struct {
	// PromoteRequired adds the promote approval of a solo release.
	PromoteRequired bool
	// Fleet adds the fleet update; only a versioned-artifact repository has one.
	Fleet bool
	// OperatorSteps are placed right after the step each names in After, in
	// plan order.
	OperatorSteps []OperatorStep
}

type row struct {
	kind    StepKind
	variant string
}

func baseRows(a Archetype) ([]row, error) {
	switch a {
	case ArchetypeVersionedArtifact:
		return []row{{StepPrepare, ""}, {StepMerge, ""}, {StepMainCI, ""}, {StepQualification, VariantRCSandboxStaging},
			{StepPromote, ""}, {StepRelease, ""}, {StepRollout, VariantGitOpsPR}, {StepSoak, ""}, {StepFleet, ""}}, nil
	case ArchetypeStagedMonorepo:
		return []row{{StepPrepare, ""}, {StepMerge, ""}, {StepMainCI, ""}, {StepQualification, VariantDevInstances},
			{StepPromote, ""}, {StepRelease, ""}, {StepRollout, VariantInstancePinPR}, {StepSoak, ""}}, nil
	case ArchetypeContinuousGitOps:
		// Qualification and the promote approval happen on the pull request,
		// before the merge; there is no release.
		return []row{{StepPrepare, ""}, {StepQualification, VariantOnPullRequest}, {StepPromote, ""},
			{StepMerge, ""}, {StepMainCI, ""}, {StepRollout, VariantCIApply}, {StepSoak, ""}}, nil
	}
	return nil, fmt.Errorf("unknown repository type %q", archetypeName(a))
}

// operatorAfters are the step kinds an operator step may follow for a
// repository type: every kind of its table except prepare and promote, which
// are not always present at a fixed point, and the fleet update unless the
// repository has one.
func operatorAfters(a Archetype, fleet bool) []StepKind {
	rows, err := baseRows(a)
	if err != nil {
		return nil
	}
	var out []StepKind
	for _, r := range rows {
		if r.kind != StepPrepare && r.kind != StepPromote && (r.kind != StepFleet || fleet) {
			out = append(out, r.kind)
		}
	}
	return out
}

// Steps returns the ordered steps of one attempt for a repository type.
// Every attempt, including a retry, runs the whole table: already merged
// pull requests make the prepare and merge steps no-ops, and the run's fix
// pull requests go through them. An operator step that would not be placed,
// such as one after a fleet update the run does not have, is refused.
func Steps(a Archetype, o StepOptions) ([]StepSpec, error) {
	rows, err := baseRows(a)
	if err != nil {
		return nil, err
	}
	if o.Fleet && a != ArchetypeVersionedArtifact {
		return nil, fmt.Errorf("a %s repository has no fleet update", a)
	}
	afters := operatorAfters(a, o.Fleet)
	for _, op := range o.OperatorSteps {
		if !slices.Contains(afters, op.After) {
			return nil, fmt.Errorf("operator target %q runs after %q, which this %s run does not have", op.Target, op.After, a)
		}
	}
	var out []StepSpec
	placed := 0
	for _, r := range rows {
		if (r.kind == StepPromote && !o.PromoteRequired) || (r.kind == StepFleet && !o.Fleet) {
			continue
		}
		state := stateOfKind(r.kind)
		out = append(out, StepSpec{Kind: r.kind, Variant: r.variant, State: state})
		for _, op := range o.OperatorSteps {
			if op.After == r.kind {
				out = append(out, StepSpec{Kind: StepOperator, Target: op.Target, State: state})
				placed++
			}
		}
	}
	if placed != len(o.OperatorSteps) {
		return nil, fmt.Errorf("placed %d of %d operator steps", placed, len(o.OperatorSteps))
	}
	for i := range out {
		out[i].Seq = i + 1
	}
	return out, nil
}

func stateOfKind(k StepKind) RunState {
	switch k {
	case StepPrepare:
		return StatePreparing
	case StepMerge, StepMainCI:
		return StateMerging
	case StepQualification:
		return StateQualifying
	case StepPromote:
		return StateAwaitingPromotion
	case StepRelease:
		return StateReleasing
	case StepRollout:
		return StateRollingOut
	case StepSoak:
		return StateSoaking
	case StepFleet:
		return StateUpdatingFleet
	case StepRollback:
		return StateRollingBack
	}
	return ""
}

// Lookup is how the outside result of an unfinished step is found before the
// step may act again.
type Lookup string

// Lookups.
const (
	// LookupBeadByDedup finds a filed conflict or fix bead by its dedup key.
	LookupBeadByDedup Lookup = "bead-by-dedup"
	// LookupPRByBranch finds an opened pull request by its branch name.
	LookupPRByBranch Lookup = "pr-by-branch"
	// LookupMergeByHead finds a merge by the head commit it merged.
	LookupMergeByHead Lookup = "merge-by-head"
	// LookupWorkflowRun finds a workflow run (CI rerun, operator dispatch).
	LookupWorkflowRun Lookup = "workflow-run"
	// LookupRelease finds a published release, its tag, assets and image.
	LookupRelease Lookup = "release"
	// LookupHubRecord rereads the hub's own record (qualification, approval
	// card, soak, fleet target).
	LookupHubRecord Lookup = "hub-record"
)

// Lookups returns what the controller looks up for an unfinished step of
// kind k, in order, before it adopts the result or acts again.
func Lookups(k StepKind) []Lookup {
	switch k {
	case StepPrepare:
		return []Lookup{LookupBeadByDedup, LookupPRByBranch}
	case StepMerge:
		return []Lookup{LookupMergeByHead}
	case StepMainCI, StepOperator:
		return []Lookup{LookupWorkflowRun}
	case StepRelease:
		return []Lookup{LookupPRByBranch, LookupMergeByHead, LookupRelease}
	case StepRollout, StepRollback:
		return []Lookup{LookupPRByBranch, LookupMergeByHead}
	case StepQualification, StepPromote, StepSoak, StepFleet:
		return []Lookup{LookupHubRecord}
	}
	return nil
}
