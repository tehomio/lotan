package supervisorflows

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// FakeDeploySource scripts DeploySource.
type FakeDeploySource struct {
	List []DeployBead
	// ListErr is returned by Deploys alongside List.
	ListErr error
	Blast   *DeployBlastRadius
	// BlastErr is returned by BlastRadius.
	BlastErr error
	// BlastRuns counts BlastRadius calls.
	BlastRuns int
	// Commit is the repository HEAD HeadCommit reports; AttestDeploy fails
	// closed, like the production attester, when the scope's commit is empty
	// or no longer Commit. AttestCalls counts every AttestDeploy call,
	// including rejected ones; Attested records each recorded attestation;
	// AttestErr fails every AttestDeploy.
	Commit      string
	AttestCalls int
	Attested    []DeployAttestation
	AttestErr   error
	// HeadErr, when set, fails HeadCommit.
	HeadErr error
}

// Deploys implements DeploySource.
func (f *FakeDeploySource) Deploys(context.Context) ([]DeployBead, error) {
	return slices.Clone(f.List), f.ListErr
}

// BlastRadius implements DeploySource.
func (f *FakeDeploySource) BlastRadius(context.Context, DeployBead) (*DeployBlastRadius, error) {
	f.BlastRuns++
	return f.Blast, f.BlastErr
}

// HeadCommit implements DeployAttester.
func (f *FakeDeploySource) HeadCommit(context.Context, DeployBead) (string, error) {
	if f.HeadErr != nil {
		return "", f.HeadErr
	}
	if f.Commit == "" {
		return "", errors.New("no HEAD commit")
	}
	return f.Commit, nil
}

// AttestDeploy implements DeployAttester.
func (f *FakeDeploySource) AttestDeploy(_ context.Context, _ DeployBead, a DeployAttestation) (DeployAttestation, error) {
	f.AttestCalls++
	switch {
	case f.AttestErr != nil:
		return DeployAttestation{}, f.AttestErr
	case a.Scope.Commit == "" || a.Scope.Commit != f.Commit:
		return DeployAttestation{}, errors.New("the approved commit is not the repository HEAD")
	}
	f.Attested = append(f.Attested, a)
	return a, nil
}

var (
	_ DeploySource   = (*FakeDeploySource)(nil)
	_ DeployAttester = (*FakeDeploySource)(nil)
)

// FakeDeployApprovals is an in-memory DeployApprovals. Notes holds the audit
// note of each resolved card; DecidedBy, when set, names who decided a card.
type FakeDeployApprovals struct {
	Cards     map[string]DeployCard
	Decisions map[string]DeployDecision
	Notes     map[string]string
	DecidedBy map[string]string
}

// Get implements DeployApprovals.
func (f *FakeDeployApprovals) Get(_ context.Context, id string) (DeployCard, DeployDecision, error) {
	c, ok := f.Cards[id]
	if !ok {
		return DeployCard{}, DeployNone, nil
	}
	c.Note, c.DecidedBy = f.Notes[id], f.DecidedBy[id]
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

// Pending implements DeployApprovals.
func (f *FakeDeployApprovals) Pending(context.Context) ([]DeployCard, error) {
	var out []DeployCard
	for _, id := range slices.Sorted(maps.Keys(f.Cards)) {
		if f.Decisions[id] == DeployPending && f.Cards[id].Kind == DeployCardKind {
			out = append(out, f.Cards[id])
		}
	}
	return out, nil
}

// Withdraw implements DeployApprovals.
func (f *FakeDeployApprovals) Withdraw(_ context.Context, id string) error {
	if f.Decisions[id] == DeployPending {
		delete(f.Cards, id)
		delete(f.Decisions, id)
	}
	return nil
}

var _ DeployApprovals = (*FakeDeployApprovals)(nil)
