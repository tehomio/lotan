package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/blastradius"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/webview"
)

const deployFilesMetadataKey = "files"

// DeployRepoPolicy holds per-repository deploy and guardrail overrides from
// --supervisor-config.
type DeployRepoPolicy struct {
	Enabled         *bool
	RequireApproval *bool
	NeverUnattended []string
	ExtraPatterns   []string
}

// DeployStore is the part of hubstore.Store used by ServerDeploySource.
type DeployStore interface {
	RepoStore
	ReleaseTrainReader
	DeployAuthReader
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
	ListLeases(ctx context.Context, f hubstore.LeaseFilter) ([]hubstore.Lease, error)
}

var _ DeployStore = hubstore.Store(nil)

type waitingClientRun struct {
	clientID string
	runID    string
	beadID   string
}

// ServerDeploySource implements supervisorflows.DeploySource and
// supervisorflows.DeployAttester on lotan-server: it scans hub_drains +
// hub_leases + doltbeads, sets stable DeployBead.ClientID = hubRepoID for
// card IDs while carrying real worker ClientIDs on DeployDependent, evaluates
// Go-native blastradius.Evaluate, reads HeadCommit via Mirrors.WithContext,
// and records attestations in Dolt metadata + comments.
type ServerDeploySource struct {
	Store    DeployStore
	Trackers func(repo hubstore.Repo) (beads.Client, error)
	Mirrors  *hubcloseout.Mirrors
	Registry ClientRegistry
	Counters *Counters
	Policy   func(repo hubstore.Repo) DeployRepoPolicy
	Log      *slog.Logger
	Now      func() time.Time
}

var (
	_ supervisorflows.DeploySource   = (*ServerDeploySource)(nil)
	_ supervisorflows.DeployAttester = (*ServerDeploySource)(nil)
)

func (s *ServerDeploySource) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *ServerDeploySource) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Deploys implements supervisorflows.DeploySource. Partial repository failures
// are reported via *supervisorflows.DeployListError so DeployFlow preserves
// pending cards for unread repositories.
func (s *ServerDeploySource) Deploys(ctx context.Context) ([]supervisorflows.DeployBead, error) {
	if s.Store == nil || s.Trackers == nil {
		return nil, errors.New("deploy source: store and trackers are required")
	}
	repos, err := s.Store.ListRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("deploy source: listing repos: %w", err)
	}
	waitingByRepo := s.waitingRunsByRepo(ctx)

	var (
		out      []supervisorflows.DeployBead
		failures []error
		failed   []string
		tried    int
	)
	for _, repo := range repos {
		var policy DeployRepoPolicy
		if s.Policy != nil {
			policy = s.Policy(repo)
		}
		if policy.Enabled != nil && !*policy.Enabled {
			continue
		}
		tried++
		found, err := s.repoDeploys(ctx, repo, policy, waitingByRepo[repo.HubRepoID])
		if err != nil {
			s.log().Warn("deploy: repo skipped", "repo", repo.HubRepoID, "err", err)
			failures = append(failures, fmt.Errorf("%s: %w", repo.HubRepoID, err))
			failed = append(failed, repo.HubRepoID)
			continue
		}
		out = append(out, found...)
	}
	switch {
	case len(out) == 0 && tried > 0 && len(failures) == tried:
		return nil, errors.Join(failures...)
	case len(failures) > 0:
		return out, &supervisorflows.DeployListError{Repos: failed, Err: errors.Join(failures...)}
	}
	return out, nil
}

func (s *ServerDeploySource) waitingRunsByRepo(ctx context.Context) map[string][]waitingClientRun {
	out := map[string][]waitingClientRun{}
	if s.Registry == nil {
		return out
	}
	list := s.Registry.List()
	if list == nil {
		return out
	}
	for _, ci := range list.GetClients() {
		if ci.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || ci.GetClientId() == "" {
			continue
		}
		clientID := ci.GetClientId()
		hubRepoID := ""
		if id, _, _, err := s.Registry.Dispatched(clientID); err == nil && id != "" {
			hubRepoID = id
		} else if ci.GetRepoName() != "" {
			if repo, err := resolveRepo(ctx, s.Store, ci.GetRepoName()); err == nil {
				hubRepoID = repo.HubRepoID
			}
		}
		if hubRepoID == "" {
			continue
		}
		state, err := s.Registry.State(clientID)
		if err != nil || state == nil {
			continue
		}
		for _, att := range state.GetBoard().GetFleet().GetAttention() {
			if att.GetKind() != webview.KindExhausted && att.GetKind() != webview.KindBlocked {
				continue
			}
			if att.GetRun() == "" || att.GetBead() == "" {
				continue
			}
			out[hubRepoID] = append(out[hubRepoID], waitingClientRun{
				clientID: clientID,
				runID:    att.GetRun(),
				beadID:   att.GetBead(),
			})
		}
	}
	return out
}

func (s *ServerDeploySource) repoDeploys(ctx context.Context, repo hubstore.Repo, policy DeployRepoPolicy, waiting []waitingClientRun) ([]supervisorflows.DeployBead, error) {
	drainRows, err := s.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil {
		return nil, fmt.Errorf("listing drains: %w", err)
	}
	leases, err := s.Store.ListLeases(ctx, hubstore.LeaseFilter{
		HubRepoID: repo.HubRepoID,
		States:    []hubstore.LeaseState{hubstore.LeasePendingAck, hubstore.LeaseActive, hubstore.LeaseCompleting},
	})
	if err != nil {
		return nil, fmt.Errorf("listing leases: %w", err)
	}
	cli, err := s.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("opening tracker: %w", err)
	}
	unfinished, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("listing unfinished beads: %w", err)
	}
	rt, err := releaseTrain(ctx, s.Store, repo.HubRepoID)
	if err != nil {
		return nil, fmt.Errorf("reading release train: %w", err)
	}
	blanketAuth, err := s.liveBlanketAuth(ctx, repo.HubRepoID)
	if err != nil {
		return nil, fmt.Errorf("reading deploy auth: %w", err)
	}
	if rt.ReleaseHold {
		// A frozen release train (a person's release_hold, or a release
		// run's freeze after a failed soak) settles no card under the grant.
		blanketAuth = nil
	}

	edges := beads.BlockingEdges(unfinished)
	scope := serverDeployScope(drainRows, leases, unfinished, edges)
	withheld := withheldHubPostMerge(drainRows, unfinished)
	worked := make(map[string]bool, len(leases))
	for _, l := range leases {
		worked[l.BeadID] = true
	}
	titles := make(map[string]string, len(unfinished))
	for _, rec := range unfinished {
		titles[rec.ID] = rec.Title
	}

	var out []supervisorflows.DeployBead
	listed := map[string]bool{}
	for _, rec := range unfinished {
		if !isDeployRecord(rec) {
			continue
		}
		blocked := rec.Status == beads.StatusBlocked
		if !blocked && rec.Status != beads.StatusOpen && rec.Status != beads.StatusInProgress {
			continue
		}
		d := supervisorflows.DeployBead{
			ClientID:        repo.HubRepoID,
			Repo:            repo.HubRepoID,
			Bead:            rec.ID,
			Title:           rec.Title,
			Labels:          slices.Clone(rec.Labels),
			Description:     rec.Description,
			Parent:          rec.Parent,
			ParentTitle:     titles[rec.Parent],
			ExternalRef:     rec.ExternalRef,
			Files:           deployFiles(rec),
			Unblocked:       !blocked && len(edges[rec.ID]) == 0 && !withheld[rec.ID],
			Finished:        !worked[rec.ID],
			Running:         worked[rec.ID],
			InDrain:         scope[rec.ID],
			RequireApproval: policy.RequireApproval,
			NeverUnattended: slices.Clone(policy.NeverUnattended),
			DeployHold:      rt.DeployHold,
			BlanketAuth:     blanketAuth,
		}
		if !scope[rec.ID] && !worked[rec.ID] && !s.dispatched(ctx, d) {
			continue
		}
		d.Dependents = serverDeployDependents(rec.ID, waiting, edges)
		listed[rec.ID] = true
		out = append(out, d)
	}

	// Include closed deploy beads that still have waiting runs blocking on them
	// so DeployFlow clears their dependents.
	for _, w := range waiting {
		rec, err := cli.Show(w.beadID)
		if err != nil {
			s.log().Debug("deploy: reading waiting run bead failed", "repo", repo.HubRepoID, "bead", w.beadID, "err", err)
			continue
		}
		for _, id := range blockingIDs(rec) {
			if listed[id] {
				continue
			}
			dep, err := cli.Show(id)
			if err != nil || !isDeployRecord(dep) || dep.Status != beads.StatusClosed {
				continue
			}
			listed[id] = true
			out = append(out, supervisorflows.DeployBead{
				ClientID:        repo.HubRepoID,
				Repo:            repo.HubRepoID,
				Bead:            id,
				Title:           dep.Title,
				Labels:          slices.Clone(dep.Labels),
				Files:           deployFiles(dep),
				Closed:          true,
				Finished:        !worked[id],
				RequireApproval: policy.RequireApproval,
				NeverUnattended: slices.Clone(policy.NeverUnattended),
				Dependents:      serverClosedDependents(id, waiting, cli),
			})
		}
	}
	return out, nil
}

func (s *ServerDeploySource) liveBlanketAuth(ctx context.Context, hubRepoID string) (*supervisorflows.BlanketDeployAuth, error) {
	auth, err := s.Store.GetDeployAuth(ctx, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !auth.ActiveAt(s.now()) || releaseOwnerHeld(ctx, s.Store, hubRepoID) {
		return nil, nil
	}
	out := &supervisorflows.BlanketDeployAuth{
		GrantID:   auth.GrantID,
		GrantedBy: auth.GrantedBy,
		GrantedAt: auth.GrantedAt,
		NoExpiry:  auth.NoExpiry,
		Note:      auth.Note,
	}
	if auth.ExpiresAt != nil {
		out.ExpiresAt = *auth.ExpiresAt
	}
	if auth.RevokedAt != nil {
		out.RevokedAt = *auth.RevokedAt
	}
	return out, nil
}

func (s *ServerDeploySource) dispatched(ctx context.Context, d supervisorflows.DeployBead) bool {
	if s.Counters == nil {
		return false
	}
	execCount, err := s.Counters.get(ctx, supervisorflows.DeployExecKey(d))
	if err != nil || execCount <= 0 {
		return false
	}
	doneCount, err := s.Counters.get(ctx, supervisorflows.DeployDoneKey(d))
	return err == nil && doneCount == 0
}

// withheldHubPostMerge returns the unfinished post-merge beads of every epic
// drain whose integration has not landed (closeout not in CloseoutPostMerge):
// they must not deploy until epic/<id> reaches the default branch.
func withheldHubPostMerge(drainRows []hubstore.Drain, unfinished []beads.Record) map[string]bool {
	out := map[string]bool{}
	for _, d := range drainRows {
		if d.Kind != string(drains.KindEpic) {
			continue
		}
		if d.Closeout != nil && d.Closeout.Stage == model.CloseoutPostMerge {
			continue
		}
		for id := range selection.PostMergeSet(d.BeadID, unfinished) {
			out[id] = true
		}
	}
	return out
}

func serverDeployScope(drainRows []hubstore.Drain, leases []hubstore.Lease, unfinished []beads.Record, edges map[string][]string) map[string]bool {
	children := beads.IndexChildren(unfinished)
	var roots []string
	for _, d := range drainRows {
		roots = append(roots, d.BeadID)
		if d.Kind != string(drains.KindBead) {
			for _, sub := range children.Subtree(d.BeadID) {
				roots = append(roots, sub.ID)
			}
		}
	}
	for _, l := range leases {
		roots = append(roots, l.BeadID)
	}
	scope := map[string]bool{}
	for len(roots) > 0 {
		id := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if id == "" || scope[id] {
			continue
		}
		scope[id] = true
		roots = append(roots, edges[id]...)
	}
	return scope
}

func isDeployRecord(rec beads.Record) bool {
	return selection.IsDeployBead(selection.Candidate{Labels: rec.Labels})
}

func deployFiles(rec beads.Record) []string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(rec.Metadata, &fields) != nil {
		return nil
	}
	var files []string
	if json.Unmarshal(fields[deployFilesMetadataKey], &files) != nil {
		return nil
	}
	return files
}

func serverDeployDependents(deployID string, waiting []waitingClientRun, edges map[string][]string) []supervisorflows.DeployDependent {
	var out []supervisorflows.DeployDependent
	for _, w := range waiting {
		if slices.Contains(edges[w.beadID], deployID) {
			out = append(out, supervisorflows.DeployDependent{ClientID: w.clientID, RunID: w.runID})
		}
	}
	return out
}

func serverClosedDependents(deployID string, waiting []waitingClientRun, cli beads.Client) []supervisorflows.DeployDependent {
	var out []supervisorflows.DeployDependent
	for _, w := range waiting {
		rec, err := cli.Show(w.beadID)
		if err == nil && slices.Contains(blockingIDs(rec), deployID) {
			out = append(out, supervisorflows.DeployDependent{ClientID: w.clientID, RunID: w.runID})
		}
	}
	return out
}

func blockingIDs(rec beads.Record) []string {
	var ids []string
	for _, dep := range rec.Dependencies {
		kind, id := dep.Type, dep.DependsOnID
		if kind == "" {
			kind, id = dep.DependencyType, dep.ID
		}
		if strings.EqualFold(kind, beads.BlockingDependency) && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// BlastRadius implements supervisorflows.DeploySource using Go-native
// blastradius.Evaluate (never executes untrusted repository scripts).
func (s *ServerDeploySource) BlastRadius(ctx context.Context, d supervisorflows.DeployBead) (*supervisorflows.DeployBlastRadius, error) {
	var extra []string
	if s.Policy != nil && s.Store != nil {
		if repo, err := resolveRepo(ctx, s.Store, d.Repo); err == nil {
			extra = s.Policy(repo).ExtraPatterns
		}
	}
	res := blastradius.Evaluate(d.Files, extra)
	return &res, nil
}

// HeadCommit implements supervisorflows.DeployAttester by reading
// origin/<default_branch> from the repository's bare mirror.
func (s *ServerDeploySource) HeadCommit(ctx context.Context, d supervisorflows.DeployBead) (string, error) {
	if s.Mirrors == nil {
		return "", errors.New("deploy attester: mirrors are not configured")
	}
	repo, err := resolveRepo(ctx, s.Store, d.Repo)
	if err != nil {
		return "", fmt.Errorf("deploy attester: %w", err)
	}
	branch := repo.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	ref := "origin/" + branch + "^{commit}"
	var commit string
	err = s.Mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "rev-parse", "--verify", ref}, process.Options{})
		if err != nil {
			return fmt.Errorf("git rev-parse %s: %w", ref, err)
		}
		commit = strings.TrimSpace(res.Stdout)
		if commit == "" {
			return fmt.Errorf("git rev-parse %s returned empty commit", ref)
		}
		return nil
	})
	if hubcloseout.OnlyMirrorNotReady(err) {
		// Transient: the flow publishes no card and retries once cloned.
		return "", &supervisorflows.NotReadyError{Err: err}
	}
	return commit, err
}

// AttestDeploy implements supervisorflows.DeployAttester: verifies HEAD still
// matches a.Scope.Commit, persists the attestation in bead metadata, and
// appends an audit comment.
func (s *ServerDeploySource) AttestDeploy(ctx context.Context, d supervisorflows.DeployBead, a supervisorflows.DeployAttestation) (supervisorflows.DeployAttestation, error) {
	if a.Scope.Commit == "" {
		return a, errors.New("deploy attester: approval names no commit")
	}
	if s.Trackers == nil {
		return a, errors.New("deploy attester: no tracker opener configured")
	}
	head, err := s.HeadCommit(ctx, d)
	if err != nil {
		return a, err
	}
	if head != a.Scope.Commit {
		return a, fmt.Errorf("deploy attester: HEAD moved from approved commit %s to %s", a.Scope.Commit, head)
	}
	repo, err := resolveRepo(ctx, s.Store, d.Repo)
	if err != nil {
		return a, fmt.Errorf("deploy attester: %w", err)
	}
	cli, err := s.Trackers(repo)
	if err != nil {
		return a, fmt.Errorf("deploy attester: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	rec, err := cli.Show(d.Bead)
	if err != nil {
		return a, fmt.Errorf("deploy attester: reading %s: %w", d.Bead, err)
	}
	meta, err := beads.MergeMetadataJSON(rec.Metadata, supervisorflows.DeployAttestationMetadataKey, a)
	if err != nil {
		return a, err
	}
	if err := cli.SetMetadata(d.Bead, meta); err != nil {
		return a, fmt.Errorf("deploy attester: setting metadata on %s: %w", d.Bead, err)
	}
	comment := fmt.Sprintf("supervisor deploy approval: approval_id=%s verdict=%s decided_by=%s at=%s commit=%s",
		a.ApprovalID, a.Verdict, a.DecidedBy, a.ApprovedAt.Format(time.RFC3339), a.Scope.Commit)
	if a.DecidedBy == supervisorflows.DeployDecidedByBlanket {
		if a.GrantID != "" {
			comment += " grant_id=" + a.GrantID
		}
		if a.GrantedBy != "" {
			comment += " granted_by=" + strings.Join(strings.Fields(a.GrantedBy), " ")
		}
	}
	if a.Note != "" {
		comment += " note=" + strings.Join(strings.Fields(a.Note), " ")
	}
	if err := cli.Comment(d.Bead, comment); err != nil {
		s.log().Warn("deploy attester: commenting approval failed", "repo", repo.HubRepoID, "bead", d.Bead, "err", err)
	}
	return a, nil
}
