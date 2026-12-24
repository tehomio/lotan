package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// TrackerChoreBeads implements supervisorflows.ChoreBeads over the hub's bead
// trackers: the unfinished beads labelled human-chore of a hub repository,
// with the due date `lotan supervisor bead create --type chore --due` stamps
// in metadata.due_at. Repos names the repositories the chores flow scans.
type TrackerChoreBeads struct {
	Repos    RepoStore
	Trackers func(repo hubstore.Repo) (beads.Client, error)
}

var _ supervisorflows.ChoreBeads = (*TrackerChoreBeads)(nil)

// OpenChores implements supervisorflows.ChoreBeads; repoRef is a hub repo id
// or name.
func (b *TrackerChoreBeads) OpenChores(ctx context.Context, repoRef string) ([]supervisorflows.ChoreBead, error) {
	if b.Trackers == nil {
		return nil, errors.New("chore beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return nil, fmt.Errorf("chore beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("chore beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("chore beads: %w", err)
	}
	out := []supervisorflows.ChoreBead{}
	for _, r := range records {
		if slices.Contains(r.Labels, supervisorflows.ChoreLabel) {
			out = append(out, supervisorflows.ChoreBead{ID: r.ID, Title: r.Title, DueAt: choreDueAt(r.Metadata)})
		}
	}
	return out, nil
}

// RepoIDs lists every hub repository's id: the repositories the hub's
// chores flow scans (ChoresFlow.Repos).
func (b *TrackerChoreBeads) RepoIDs(ctx context.Context) ([]string, error) {
	repos, err := b.Repos.ListRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("chore beads: listing repos: %w", err)
	}
	ids := make([]string, 0, len(repos))
	for _, r := range repos {
		ids = append(ids, r.HubRepoID)
	}
	return ids, nil
}

// choreDueAt reads metadata.due_at; "" when the metadata is absent, not an
// object, or holds no string there.
func choreDueAt(raw json.RawMessage) string {
	var meta struct {
		DueAt string `json:"due_at"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &meta) != nil {
		return ""
	}
	return meta.DueAt
}
