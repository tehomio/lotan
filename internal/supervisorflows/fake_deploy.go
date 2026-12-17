package supervisorflows

import (
	"context"
	"slices"
)

// FakeDeploySource scripts DeploySource.
type FakeDeploySource struct {
	List  []DeployBead
	Blast *DeployBlastRadius
	// BlastErr is returned by BlastRadius.
	BlastErr error
	// BlastRuns counts BlastRadius calls.
	BlastRuns int
}

// Deploys implements DeploySource.
func (f *FakeDeploySource) Deploys(context.Context) ([]DeployBead, error) {
	return slices.Clone(f.List), nil
}

// BlastRadius implements DeploySource.
func (f *FakeDeploySource) BlastRadius(context.Context, DeployBead) (*DeployBlastRadius, error) {
	f.BlastRuns++
	return f.Blast, f.BlastErr
}

var _ DeploySource = (*FakeDeploySource)(nil)

// FakeDeployApprovals is an in-memory DeployApprovals. Notes holds the audit
// note of each resolved card.
type FakeDeployApprovals struct {
	Cards     map[string]DeployCard
	Decisions map[string]DeployDecision
	Notes     map[string]string
}

// Get implements DeployApprovals.
func (f *FakeDeployApprovals) Get(_ context.Context, id string) (DeployCard, DeployDecision, error) {
	c, ok := f.Cards[id]
	if !ok {
		return DeployCard{}, DeployNone, nil
	}
	return c, f.Decisions[id], nil
}

// Publish implements DeployApprovals.
func (f *FakeDeployApprovals) Publish(_ context.Context, c DeployCard) error {
	if f.Cards == nil {
		f.Cards, f.Decisions, f.Notes = map[string]DeployCard{}, map[string]DeployDecision{}, map[string]string{}
	}
	if _, ok := f.Cards[c.ID]; !ok {
		f.Cards[c.ID], f.Decisions[c.ID] = c, DeployPending
	}
	return nil
}

// Resolve implements DeployApprovals.
func (f *FakeDeployApprovals) Resolve(_ context.Context, id string, d DeployDecision, note string) error {
	f.Decisions[id], f.Notes[id] = d, note
	return nil
}

var _ DeployApprovals = (*FakeDeployApprovals)(nil)
