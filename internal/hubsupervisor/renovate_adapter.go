package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	renovateStateKey = "default"
	renovateFixLabel = "renovate-fix"
)

// HubRenovateStateStore persists RenovateFlow state in hub_flow_state under
// ("renovate", "default").
type HubRenovateStateStore struct {
	Store FlowStateStore
}

var _ supervisorflows.RenovateStateStore = (*HubRenovateStateStore)(nil)

// Load implements supervisorflows.RenovateStateStore.
func (s *HubRenovateStateStore) Load(ctx context.Context) ([]byte, bool, error) {
	if s.Store == nil {
		return nil, false, errors.New("renovate state store: hub store is not configured")
	}
	fs, err := s.Store.GetFlowState(ctx, supervisorflows.RenovateFlowName, renovateStateKey)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(fs.StateJSON), true, nil
}

// Save implements supervisorflows.RenovateStateStore.
func (s *HubRenovateStateStore) Save(ctx context.Context, schemaVersion int, raw []byte, now time.Time) error {
	if s.Store == nil {
		return errors.New("renovate state store: hub store is not configured")
	}
	return s.Store.PutFlowState(ctx, hubstore.FlowState{
		FlowName:      supervisorflows.RenovateFlowName,
		StateKey:      renovateStateKey,
		SchemaVersion: schemaVersion,
		StateJSON:     string(raw),
		UpdatedAt:     now,
	})
}

// FixBeadTracker is the Dolt tracker subset used by DoltFixBeads;
// *doltbeads.Client implements it.
type FixBeadTracker interface {
	Unfinished() ([]beads.Record, error)
	Create(req doltbeads.CreateBeadRequest) (beads.Record, error)
}

var _ FixBeadTracker = (*doltbeads.Client)(nil)

// DoltFixBeads implements supervisorflows.FixBeads over the server's Dolt
// trackers.
type DoltFixBeads struct {
	Repos    RepoStore
	Trackers func(repo hubstore.Repo) (FixBeadTracker, error)
}

var _ supervisorflows.FixBeads = (*DoltFixBeads)(nil)

// OpenFixBeads implements supervisorflows.FixBeads: lists unfinished beads
// carrying the renovate-fix label.
func (b *DoltFixBeads) OpenFixBeads(ctx context.Context, repoRef string) ([]supervisorflows.FixBead, error) {
	if b.Trackers == nil {
		return nil, errors.New("fix beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return nil, fmt.Errorf("fix beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("fix beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("fix beads: %w", err)
	}
	out := make([]supervisorflows.FixBead, 0)
	for _, r := range records {
		if slices.Contains(r.Labels, renovateFixLabel) {
			out = append(out, supervisorflows.FixBead{
				ID:          r.ID,
				Title:       r.Title,
				Description: r.Description,
			})
		}
	}
	return out, nil
}

// FileFixBead implements supervisorflows.FixBeads: creates a fix bead in Dolt
// and returns its id.
func (b *DoltFixBeads) FileFixBead(ctx context.Context, repoRef string, spec supervisorflows.FixBeadSpec) (string, error) {
	if strings.TrimSpace(spec.Title) == "" {
		return "", errors.New("fix beads: a fix bead needs a title")
	}
	if b.Trackers == nil {
		return "", errors.New("fix beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return "", fmt.Errorf("fix beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return "", fmt.Errorf("fix beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	prio := spec.Priority
	rec, err := cli.Create(doltbeads.CreateBeadRequest{
		Title:       spec.Title,
		Description: spec.Description,
		IssueType:   spec.Type,
		Priority:    &prio,
		Labels:      slices.Clone(spec.Labels),
	})
	if err != nil {
		return "", fmt.Errorf("fix beads: creating bead: %w", err)
	}
	return rec.ID, nil
}

// RenovateRepoOverride holds optional per-repository renovate and guardrail
// overrides from --supervisor-config.
type RenovateRepoOverride struct {
	Enabled         *bool
	AutoMergeMajors *bool
	MergeMethod     string
	MaxFixAttempts  *int
	Authors         []string
	Labels          []string
	Guardrails      config.Guardrails
}

// RenovateRolloutReader is the hubstore subset ServerRenovateTargets reads to
// hold Renovate merges while a release train hold, deploy soak, or release
// rollout/soak is active. *hubstore.Store implements it.
type RenovateRolloutReader interface {
	GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error)
	ActiveDeploySoak(ctx context.Context, hubRepoID string) (hubstore.DeploySoak, bool, error)
	ListReleaseRuns(ctx context.Context, f hubstore.ReleaseRunFilter) ([]hubstore.ReleaseRun, error)
	ListReleaseSteps(ctx context.Context, runID string, attempt int) ([]hubstore.ReleaseStep, error)
}

// ServerRenovateTargets builds RenovateFlow.Targets from hubstore.ListRepos
// merged with optional per-repo overrides, bound to Forge (normally
// ServerForge) and ClientID = "hub:<hub_repo_id>".
type ServerRenovateTargets struct {
	Repos      RepoStore
	Forge      supervisorforge.Client
	Config     config.SupervisorRenovate
	Guardrails config.Guardrails
	Override   func(repo hubstore.Repo) *RenovateRepoOverride
	// Owners reads each repository's release owner record so the flow does not
	// merge owner-held pull requests. Nil means no repository is held.
	Owners ReleaseOwnerReader
	// DeploysOnMerge reports whether merges to repo's default branch deploy
	// live (continuous-gitops, staged-monorepo, deploy adapter, or named as
	// another repo's release_control.rollout_repo). Nil treats no repository
	// as explicitly deploy-on-merge (stateful/live PR heuristics and rollout
	// holds still apply).
	DeploysOnMerge func(repo hubstore.Repo) bool
	// RolloutRepoFor returns the configured release_control.rollout_repo for a
	// release run's hubRepoID ("" when none), so a rollout/soak in one
	// repository holds Renovate merges in its rollout repository.
	RolloutRepoFor func(hubRepoID string) string
	// Rollout reads release train holds, deploy soaks, and active release runs
	// so RenovateFlow holds merges while a rollout, soak, or hold is active,
	// failing closed when unreadable. Nil skips rollout/soak checks.
	Rollout RenovateRolloutReader
}

// Targets lists all hub repositories as RenovateTargets.
func (t *ServerRenovateTargets) Targets(ctx context.Context) ([]supervisorflows.RenovateTarget, error) {
	if t.Repos == nil {
		return nil, errors.New("renovate targets: repo store is not configured")
	}
	if t.Forge == nil {
		return nil, errors.New("renovate targets: forge is not configured")
	}
	repos, err := t.Repos.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var (
		activeRuns    []hubstore.ReleaseRun
		activeRunsErr error
	)
	if t.Rollout != nil {
		activeRuns, activeRunsErr = t.Rollout.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{
			States: []string{hubstore.ReleaseRunRollingOut, hubstore.ReleaseRunSoaking},
		})
	}
	out := make([]supervisorflows.RenovateTarget, 0, len(repos))
	for _, repo := range repos {
		cfg := t.Config
		cfg.Authors = slices.Clone(cfg.Authors)
		cfg.Labels = slices.Clone(cfg.Labels)
		guard := config.Guardrails{
			NeverUnattended: slices.Clone(t.Guardrails.NeverUnattended),
		}
		if t.Override != nil {
			if ov := t.Override(repo); ov != nil {
				if ov.Enabled != nil {
					cfg.Enabled = *ov.Enabled
				}
				if ov.AutoMergeMajors != nil {
					cfg.AutoMergeMajors = *ov.AutoMergeMajors
				}
				if ov.MergeMethod != "" {
					cfg.MergeMethod = ov.MergeMethod
				}
				if ov.MaxFixAttempts != nil {
					cfg.MaxFixAttempts = *ov.MaxFixAttempts
				}
				if len(ov.Authors) > 0 {
					cfg.Authors = slices.Clone(ov.Authors)
				}
				if len(ov.Labels) > 0 {
					cfg.Labels = slices.Clone(ov.Labels)
				}
				for _, tok := range ov.Guardrails.NeverUnattended {
					if tok != "" && !slices.Contains(guard.NeverUnattended, tok) {
						guard.NeverUnattended = append(guard.NeverUnattended, tok)
					}
				}
			}
		}
		target := supervisorflows.RenovateTarget{
			RepoRoot:       repo.HubRepoID,
			Renovate:       cfg,
			Guardrails:     guard,
			Forge:          t.Forge,
			ClientID:       hubClientPrefix + repo.HubRepoID,
			DeploysOnMerge: t.DeploysOnMerge != nil && t.DeploysOnMerge(repo),
		}
		t.applyReleaseOwner(ctx, repo.HubRepoID, &target)
		t.applyRolloutHold(ctx, repo, activeRuns, activeRunsErr, &target)
		out = append(out, target)
	}
	return out, nil
}

// applyRolloutHold holds Renovate merges for repo while a release hold,
// deploy hold, active deploy soak, or active rolling_out/soaking release run
// (for repo or targeting repo as its rollout repository) is present. Any
// unreadable state fails closed by holding merges.
func (t *ServerRenovateTargets) applyRolloutHold(ctx context.Context, repo hubstore.Repo, activeRuns []hubstore.ReleaseRun, activeRunsErr error, target *supervisorflows.RenovateTarget) {
	if t.Rollout == nil {
		return
	}
	rt, err := t.Rollout.GetReleaseTrain(ctx, repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		target.RolloutHold = true
		target.RolloutHoldReason = "release train state unreadable (failing closed)"
		return
	case rt.ReleaseHold:
		target.RolloutHold = true
		target.RolloutHoldReason = "release hold is active"
		return
	case rt.DeployHold:
		target.RolloutHold = true
		target.RolloutHoldReason = "deploy hold is active"
		return
	}
	soak, active, err := t.Rollout.ActiveDeploySoak(ctx, repo.HubRepoID)
	if err != nil {
		target.RolloutHold = true
		target.RolloutHoldReason = "deploy soak state unreadable (failing closed)"
		return
	}
	if active {
		target.RolloutHold = true
		target.RolloutHoldReason = fmt.Sprintf("deploy soak %s is %s", soak.SoakID, soak.Status)
		return
	}
	if activeRunsErr != nil {
		target.RolloutHold = true
		target.RolloutHoldReason = "release run state unreadable (failing closed)"
		return
	}
	for _, run := range activeRuns {
		if renovateRepoMatches(run.HubRepoID, repo) || (t.RolloutRepoFor != nil && renovateRepoMatches(t.RolloutRepoFor(run.HubRepoID), repo)) {
			target.RolloutHold = true
			target.RolloutHoldReason = fmt.Sprintf("release run %s (%s) is %s", run.RunID, run.HubRepoID, run.State)
			return
		}
		steps, err := t.Rollout.ListReleaseSteps(ctx, run.RunID, run.Attempt)
		if err != nil {
			target.RolloutHold = true
			target.RolloutHoldReason = "release run steps unreadable (failing closed)"
			return
		}
		for _, step := range steps {
			if renovateRepoMatches(step.TargetRepo, repo) {
				target.RolloutHold = true
				target.RolloutHoldReason = fmt.Sprintf("release run %s (%s) is %s in %s", run.RunID, run.HubRepoID, run.State, repo.HubRepoID)
				return
			}
		}
	}
}

func renovateRepoMatches(ref string, repo hubstore.Repo) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	return strings.EqualFold(ref, repo.HubRepoID) || (repo.RepoName != "" && strings.EqualFold(ref, repo.RepoName))
}

// applyReleaseOwner records the repository's release owner state on target:
// an admin owner holds its listed and Release Please PRs, and an unreadable
// record holds every merge.
func (t *ServerRenovateTargets) applyReleaseOwner(ctx context.Context, hubRepoID string, target *supervisorflows.RenovateTarget) {
	if t.Owners == nil {
		return
	}
	owner, err := t.Owners.GetReleaseOwner(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		target.ReleaseOwnerHoldAll = true
	case owner.OwnerRole == hubserver.RoleAdmin:
		target.ReleaseOwnerHeld = true
		target.ReleaseOwnerPRs = slices.Clone(owner.PRs)
	}
}

// HubRenovateApprovals implements supervisorflows.RenovateApprovals over
// hub_approvals, publishing ChangeApprovals SSE updates on create and
// withdraw.
type HubRenovateApprovals struct {
	Store ApprovalStore
	// OnChange, when set, is called after a renovate-merge approval card is
	// created or withdrawn (the Hub's SSE ChangeApprovals update).
	OnChange func(hubRepoID string)
	// Actor is decided_by when withdrawing stale cards; "" is DefaultActor.
	Actor string
	// Now stamps created_at and resolved_at; nil is time.Now.
	Now func() time.Time
}

var _ supervisorflows.RenovateApprovals = (*HubRenovateApprovals)(nil)

func (a *HubRenovateApprovals) actor() string {
	if a.Actor != "" {
		return a.Actor
	}
	return DefaultActor
}

func (a *HubRenovateApprovals) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *HubRenovateApprovals) notify(hubRepoID string) {
	if a.OnChange != nil && hubRepoID != "" {
		a.OnChange(hubRepoID)
	}
}

// EnsureCard implements supervisorflows.RenovateApprovals: inserts a pending
// renovate-merge card under its deterministic ApprovalID, treating
// ErrApprovalExists as a no-op so decided cards are never reopened for the
// same head SHA.
func (a *HubRenovateApprovals) EnsureCard(ctx context.Context, card supervisorflows.RenovateApprovalCard) error {
	if a.Store == nil {
		return errors.New("renovate approvals: hub store is not configured")
	}
	details, err := json.Marshal(card.Details)
	if err != nil {
		return fmt.Errorf("renovate approvals: marshaling details: %w", err)
	}
	_, err = a.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  card.ID,
		HubRepoID:   card.Repo,
		Kind:        supervisorflows.RenovateMergeApprovalKind,
		TargetRef:   card.TargetRef,
		Summary:     card.Summary,
		DetailsJSON: string(details),
		CreatedAt:   a.now(),
	})
	if errors.Is(err, hubstore.ErrApprovalExists) {
		return nil
	}
	if err != nil {
		return err
	}
	a.notify(card.Repo)
	return nil
}

// WithdrawStale implements supervisorflows.RenovateApprovals: withdraws any
// pending renovate-merge cards for repo whose ApprovalID is not in keepIDs.
func (a *HubRenovateApprovals) WithdrawStale(ctx context.Context, repo string, keepIDs map[string]bool) error {
	if a.Store == nil {
		return errors.New("renovate approvals: hub store is not configured")
	}
	pending, err := a.Store.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repo,
		Kind:      supervisorflows.RenovateMergeApprovalKind,
		Status:    hubstore.ApprovalPending,
	})
	if err != nil {
		return err
	}
	var (
		changed bool
		errs    []error
	)
	for _, row := range pending {
		if keepIDs[row.ApprovalID] {
			continue
		}
		err := a.Store.WithdrawApproval(ctx, row.ApprovalID, a.actor(), "PR closed, merged, or updated to a new head SHA", a.now())
		if errors.Is(err, hubstore.ErrApprovalNotPending) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		changed = true
	}
	if changed {
		a.notify(repo)
	}
	return errors.Join(errs...)
}
