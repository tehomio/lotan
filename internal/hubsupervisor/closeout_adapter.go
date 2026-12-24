package hubsupervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	closeoutResearchSetBy = "research"
	defaultTerminalGate   = "merged-pr"
)

var closeoutRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// CloseoutRepoPolicy holds per-repository closeout overrides from
// --supervisor-config.
type CloseoutRepoPolicy struct {
	// Enabled, when non-nil, overrides whether CloseoutFlow acts on this repo.
	Enabled *bool
	// TerminalGate overrides the default ("merged-pr") terminal gate.
	TerminalGate string
}

// CloseoutStore is the part of hubstore.Store used by ServerCloseoutSource.
type CloseoutStore interface {
	RepoStore
	ReleaseOwnerReader
	ReleaseHoldReader
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
	RemoveDrain(ctx context.Context, hubRepoID, beadID string) error
}

var _ CloseoutStore = hubstore.Store(nil)

// ServerCloseoutSource implements supervisorflows.CloseoutSource on
// lotan-server: it enumerates drained epics in closeout stages (pr-open,
// acceptance-queued, acceptance-running, acceptance-remediating,
// acceptance-escalated, awaiting-release-pr, awaiting-release, release-failed) and finished research
// drains (set_by == "research" with 0 unfinished children), and closes epics
// in Dolt while removing their drain idempotently.
type ServerCloseoutSource struct {
	Store    CloseoutStore
	Trackers func(repo hubstore.Repo) (beads.Client, error)
	Policy   func(repo hubstore.Repo) CloseoutRepoPolicy
	// Acceptance is the repository's [acceptance] policy: an epic carrying
	// an OpenSpec change under mode "required" has its acceptance gate
	// filled from its metadata acceptance_json (a policy that cannot be
	// resolved requires it). Nil applies no acceptance gate.
	Acceptance     func(repo hubstore.Repo) (lifecycleconfig.Acceptance, error)
	OnDrainsChange func(hubRepoID string)
	// Trains, when set, stamps each epic with its repository's release
	// train, so the flow leaves a PR the train intentionally holds alone
	// rather than escalating it.
	Trains ReleaseTrainReader
	// Plans, when set, stamps each epic with its repository's approved
	// release plan authorization, so a planned PR is prepared rather than
	// held and the release hold keeps its run-scoped exception.
	Plans ReleasePlanSource
	Log   *slog.Logger
}

var _ supervisorflows.CloseoutSource = (*ServerCloseoutSource)(nil)

func (s *ServerCloseoutSource) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Epics implements supervisorflows.CloseoutSource.
func (s *ServerCloseoutSource) Epics(ctx context.Context) ([]supervisorflows.CloseoutEpic, error) {
	if s.Store == nil || s.Trackers == nil {
		return nil, errors.New("closeout source: store and trackers are required")
	}
	repos, err := s.Store.ListRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("closeout source: listing repos: %w", err)
	}
	var (
		out      []supervisorflows.CloseoutEpic
		failures []error
		failed   []string
		tried    int
	)
	for _, repo := range repos {
		var policy CloseoutRepoPolicy
		if s.Policy != nil {
			policy = s.Policy(repo)
		}
		if policy.Enabled != nil && !*policy.Enabled {
			continue
		}
		tried++
		epics, err := s.repoEpics(ctx, repo, policy)
		if err != nil {
			s.log().Warn("closeout: repo not fully read", "repo", repo.HubRepoID, "err", err)
			failures = append(failures, fmt.Errorf("%s: %w", repo.HubRepoID, err))
			failed = append(failed, repo.HubRepoID)
		}
		out = append(out, epics...)
	}
	switch {
	case len(out) == 0 && tried > 0 && len(failures) == tried:
		return nil, errors.Join(failures...)
	case len(failures) > 0:
		return out, &supervisorflows.CloseoutListError{Repos: failed, Err: errors.Join(failures...)}
	}
	return out, nil
}

func isCloseoutFlowStage(stage model.CloseoutStage) bool {
	switch stage {
	case model.CloseoutPROpen, model.CloseoutAcceptanceQueued, model.CloseoutAcceptanceRunning, model.CloseoutAcceptanceRemediating, model.CloseoutAcceptanceEscalated,
		model.CloseoutAwaitingReleasePR, model.CloseoutAwaitingRelease, model.CloseoutReleaseFailed:
		return true
	default:
		return false
	}
}

func (s *ServerCloseoutSource) repoEpics(ctx context.Context, repo hubstore.Repo, policy CloseoutRepoPolicy) ([]supervisorflows.CloseoutEpic, error) {
	drainRows, err := s.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil || len(drainRows) == 0 {
		return nil, err
	}
	var (
		inFlight []hubstore.Drain
		research []hubstore.Drain
	)
	for _, d := range drainRows {
		switch {
		case d.Closeout != nil && isCloseoutFlowStage(d.Closeout.Stage):
			inFlight = append(inFlight, d)
		case d.Kind == string(drains.KindEpic) && d.SetBy == closeoutResearchSetBy && d.Closeout == nil:
			research = append(research, d)
		}
	}
	if len(inFlight) == 0 && len(research) == 0 {
		return nil, nil
	}

	cli, err := s.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("opening tracker: %w", err)
	}
	baseBranch := repo.DefaultBranch
	if baseBranch == "" {
		baseBranch = "main"
	}
	baseRef := "origin/" + baseBranch
	gate := policy.TerminalGate
	if gate == "" {
		gate = defaultTerminalGate
	}
	var train hubstore.ReleaseTrain
	if s.Trains != nil {
		if train, err = releaseTrain(ctx, s.Trains, repo.HubRepoID); err != nil {
			s.log().Warn("closeout: release train unreadable; no PR is treated as held", "repo", repo.HubRepoID, "err", err)
			train = hubstore.ReleaseTrain{}
		}
	}
	hold, err := trainHold(ctx, s.Store, train, "")
	if err != nil {
		// Fail closed: the hold stands without its run-scoped exception.
		s.log().Warn("closeout: hold_run_id unreadable; the release hold has no exception", "repo", repo.HubRepoID, "err", err)
		hold = releasetrain.Hold{Active: train.ReleaseHold}
	}
	plan, err := releasePlan(ctx, s.Plans, repo)
	if err != nil {
		return nil, err
	}
	var (
		ownerHeld bool
		ownerPRs  []int
	)
	owner, err := s.Store.GetReleaseOwner(ctx, repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		return nil, fmt.Errorf("reading release owner: %w", err)
	case owner.OwnerRole == hubserver.RoleAdmin:
		ownerHeld = true
		ownerPRs = owner.PRs
	}

	var (
		out     []supervisorflows.CloseoutEpic
		skipped []error
	)
	for _, d := range inFlight {
		c := d.Closeout
		rec, err := cli.Show(d.BeadID)
		if err != nil {
			skipped = append(skipped, fmt.Errorf("epic %s: %w", d.BeadID, err))
			continue
		}
		change, _ := closeout.OpenSpecChangeOf(rec)
		e := supervisorflows.CloseoutEpic{
			Repo:             repo.HubRepoID,
			Epic:             d.BeadID,
			Stage:            c.Stage,
			Change:           change,
			Branch:           "epic/" + d.BeadID,
			BaseRef:          baseRef,
			PRNumber:         c.PRNumber,
			TerminalGate:     gate,
			ReleaseMode:      c.ReleaseMode,
			ReleasePRMerge:   c.ReleasePRMerge,
			ReleasePRNumber:  c.ReleasePRNumber,
			Detail:           c.Detail,
			ReleaseRunURL:    c.ReleaseRunURL,
			TrainMode:        train.Mode,
			ReleaseHold:      train.ReleaseHold,
			HoldRunID:        hold.RunID,
			HoldSetByHub:     hold.SetByHub,
			ReleasePlan:      plan,
			ReleaseOwnerHeld: ownerHeld,
			ReleaseOwnerPRs:  ownerPRs,
		}
		if change != "" {
			s.fillAcceptance(repo, rec, &e)
		}
		out = append(out, e)
	}

	if len(research) > 0 {
		unfinished, err := cli.Unfinished()
		if err != nil {
			return out, errors.Join(append(skipped, fmt.Errorf("research drains: listing unfinished beads: %w", err))...)
		}
		children := beads.IndexChildren(unfinished)
		for _, d := range research {
			if len(children.Subtree(d.BeadID)) > 0 {
				continue
			}
			rec, err := cli.Show(d.BeadID)
			if err != nil {
				skipped = append(skipped, fmt.Errorf("research epic %s: %w", d.BeadID, err))
				continue
			}
			if rec.Status == beads.StatusClosed {
				continue
			}
			change, ok := closeout.OpenSpecChangeOf(rec)
			if !ok {
				if name, found := strings.CutPrefix(d.Note, "research:"); found && closeout.SafeOpenSpecChange.MatchString(name) {
					change = name
				}
			}
			out = append(out, supervisorflows.CloseoutEpic{
				Repo:             repo.HubRepoID,
				Epic:             d.BeadID,
				Research:         true,
				Change:           change,
				BaseRef:          baseRef,
				TrainMode:        train.Mode,
				ReleaseHold:      train.ReleaseHold,
				HoldRunID:        hold.RunID,
				HoldSetByHub:     hold.SetByHub,
				ReleasePlan:      plan,
				ReleaseOwnerHeld: ownerHeld,
				ReleaseOwnerPRs:  ownerPRs,
			})
		}
	}
	return out, errors.Join(skipped...)
}

// fillAcceptance fills e's acceptance gate from rec's acceptance_json when
// the repository's [acceptance] mode is "required". It fails closed: an
// unresolvable policy requires the gate, and a corrupt acceptance_json reads
// as escalated.
func (s *ServerCloseoutSource) fillAcceptance(repo hubstore.Repo, rec beads.Record, e *supervisorflows.CloseoutEpic) {
	if s.Acceptance == nil {
		return
	}
	policy, err := s.Acceptance(repo)
	if err != nil {
		s.log().Warn("closeout: [acceptance] unresolved; gate required", "repo", repo.HubRepoID, "epic", e.Epic, "err", err)
	} else if policy.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
		return
	}
	e.AcceptanceRequired = true
	st, err := acceptance.ReadState(rec)
	if err != nil {
		e.AcceptanceStatus = acceptance.StatusEscalated
		e.AcceptanceDetail = "corrupt acceptance_json: " + err.Error()
		return
	}
	if st == nil {
		return
	}
	e.AcceptanceStatus, e.AcceptanceHeadSHA, e.AcceptanceDetail = st.Status, st.HeadSHA, st.EscalationReason
	if w := st.Waiver; w != nil && strings.EqualFold(strings.TrimSpace(w.ActorRole), acceptance.RoleAdmin) && strings.TrimSpace(w.Reason) != "" {
		e.AcceptanceWaivedSHA = w.HeadSHA
	}
}

// CloseEpic implements supervisorflows.CloseoutSource: closes the epic in
// Dolt, removes its drain idempotently, and publishes a drains change.
func (s *ServerCloseoutSource) CloseEpic(ctx context.Context, repoRef, epic, reason string) error {
	if s.Store == nil || s.Trackers == nil {
		return errors.New("closeout source: store and trackers are required")
	}
	repo, err := resolveRepo(ctx, s.Store, repoRef)
	if err != nil {
		return fmt.Errorf("closeout: %w", err)
	}
	cli, err := s.Trackers(repo)
	if err != nil {
		return fmt.Errorf("closeout: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	if err := cli.Close(epic, reason); err != nil {
		return fmt.Errorf("closeout: closing %s: %w", epic, err)
	}
	err = s.Store.RemoveDrain(ctx, repo.HubRepoID, epic)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return fmt.Errorf("closeout: removing drain %s: %w", epic, err)
	}
	if err == nil && s.OnDrainsChange != nil {
		s.OnDrainsChange(repo.HubRepoID)
	}
	return nil
}

// CloseoutPRCreator opens pull requests for archived research specs;
// *hubforge.Client implements it.
type CloseoutPRCreator interface {
	CreatePR(ctx context.Context, repo hubstore.Repo, head, base, title, body string, draft bool) (*hubforge.CreatedPR, error)
}

var _ CloseoutPRCreator = (*hubforge.Client)(nil)

// ServerCloseoutGit implements supervisorflows.CloseoutGit over the server's
// bare mirrors (hubcloseout.Mirrors) with Go-native OpenSpec archiving,
// hookless worktrees, merge-only updates, and pure-Go PR creation.
type ServerCloseoutGit struct {
	Repos   RepoStore
	Mirrors *hubcloseout.Mirrors
	Forge   CloseoutPRCreator
}

var _ supervisorflows.CloseoutGit = (*ServerCloseoutGit)(nil)

// ChangeActive implements supervisorflows.CloseoutGit.
func (g *ServerCloseoutGit) ChangeActive(ctx context.Context, repoRef, ref, change string) (bool, error) {
	if g.Mirrors == nil {
		return false, errors.New("closeout git: mirrors are not configured")
	}
	if !closeoutRefPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return false, fmt.Errorf("closeout git: unsafe ref %q", supervisorflows.Scrub(ref, 64))
	}
	if !closeout.SafeOpenSpecChange.MatchString(change) {
		return false, fmt.Errorf("closeout git: unsafe OpenSpec change %q", supervisorflows.Scrub(change, 64))
	}
	repo, err := resolveRepo(ctx, g.Repos, repoRef)
	if err != nil {
		return false, fmt.Errorf("closeout git: %w", err)
	}
	var active bool
	err = g.Mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "ls-tree", "--name-only", ref, "--", "openspec/changes/" + change}, process.Options{})
		if err != nil {
			return err
		}
		active = strings.TrimSpace(res.Stdout) != ""
		return nil
	})
	return active, err
}

// OpenTree implements supervisorflows.CloseoutGit.
func (g *ServerCloseoutGit) OpenTree(ctx context.Context, repoRef, ref string) (supervisorflows.CloseoutTree, error) {
	if g.Mirrors == nil {
		return nil, errors.New("closeout git: mirrors are not configured")
	}
	repo, err := resolveRepo(ctx, g.Repos, repoRef)
	if err != nil {
		return nil, fmt.Errorf("closeout git: %w", err)
	}
	wt, err := g.Mirrors.AcquireWorktree(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	return &serverCloseoutTree{repo: repo, wt: wt, forge: g.Forge}, nil
}

type serverCloseoutTree struct {
	repo  hubstore.Repo
	wt    *hubcloseout.ManagedWorktree
	forge CloseoutPRCreator
}

var _ supervisorflows.CloseoutTree = (*serverCloseoutTree)(nil)

func (t *serverCloseoutTree) Archive(ctx context.Context, change, epic string) error {
	return t.wt.Archive(ctx, change, epic)
}

func (t *serverCloseoutTree) Merge(ctx context.Context, onto string) (supervisorflows.MergeResult, error) {
	return t.wt.Merge(ctx, onto)
}

func (t *serverCloseoutTree) Push(ctx context.Context, branch string) error {
	return t.wt.Push(ctx, branch)
}

func (t *serverCloseoutTree) PublishArchive(ctx context.Context, branch, base, title string) (int, error) {
	if t.forge == nil {
		return 0, errors.New("closeout git: no forge configured to publish archive PR")
	}
	if err := t.wt.Push(ctx, branch); err != nil {
		return 0, err
	}
	pr, err := t.forge.CreatePR(ctx, t.repo, branch, base, title, "", false)
	if err != nil {
		return 0, err
	}
	return pr.Number, nil
}

func (t *serverCloseoutTree) Close() error {
	return t.wt.Close()
}

// CloseoutForgeGH is the pure-Go forge surface ServerCloseoutGH delegates to;
// *hubforge.Client implements it.
type CloseoutForgeGH interface {
	CIState(ctx context.Context, repo hubstore.Repo, headSHA string) (model.CiState, error)
	MarkReady(ctx context.Context, repo hubstore.Repo, number int) error
}

var _ CloseoutForgeGH = (*hubforge.Client)(nil)

// ServerCloseoutGH implements supervisorflows.CloseoutGH over *hubforge.Client.
type ServerCloseoutGH struct {
	Repos RepoStore
	Forge CloseoutForgeGH
}

var _ supervisorflows.CloseoutGH = (*ServerCloseoutGH)(nil)

// CIState implements supervisorflows.CloseoutGH.
func (g *ServerCloseoutGH) CIState(ctx context.Context, repoRef, headSHA string) (model.CiState, error) {
	if g.Forge == nil {
		return model.CiUnknown, errors.New("closeout gh: forge is not configured")
	}
	repo, err := resolveRepo(ctx, g.Repos, repoRef)
	if err != nil {
		return model.CiUnknown, fmt.Errorf("closeout gh: %w", err)
	}
	return g.Forge.CIState(ctx, repo, headSHA)
}

// ReadyPR implements supervisorflows.CloseoutGH.
func (g *ServerCloseoutGH) ReadyPR(ctx context.Context, repoRef string, number int) error {
	if g.Forge == nil {
		return errors.New("closeout gh: forge is not configured")
	}
	repo, err := resolveRepo(ctx, g.Repos, repoRef)
	if err != nil {
		return fmt.Errorf("closeout gh: %w", err)
	}
	return g.Forge.MarkReady(ctx, repo, number)
}
