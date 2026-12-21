package hubsupervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/doltbeads"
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

// ServerRenovateTargets builds RenovateFlow.Targets from hubstore.ListRepos
// merged with optional per-repo overrides, bound to Forge (normally
// ServerForge) and ClientID = "hub:<hub_repo_id>".
type ServerRenovateTargets struct {
	Repos      RepoStore
	Forge      supervisorforge.Client
	Config     config.SupervisorRenovate
	Guardrails config.Guardrails
	Override   func(repo hubstore.Repo) *RenovateRepoOverride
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
		out = append(out, supervisorflows.RenovateTarget{
			RepoRoot:   repo.HubRepoID,
			Renovate:   cfg,
			Guardrails: guard,
			Forge:      t.Forge,
			ClientID:   hubClientPrefix + repo.HubRepoID,
		})
	}
	return out, nil
}
