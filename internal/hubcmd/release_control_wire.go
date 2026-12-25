package hubcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release control wiring (supervisor-release-control design §1 and §10): the
// ReleaseController of internal/hubsupervisor and the hub's release run
// routes of internal/hubserver, joined at startup for the repositories whose
// trusted [repos."<id>".release_control] is enabled.

// releaseControlLink joins the release control options of the hub server,
// which is built first, to the controller supervisorHost builds after it:
// the controller needs the release pipeline manager, and the server's own
// fleet and client registry, that do not exist yet when the options are
// read. Everything is bound before the server accepts a request.
type releaseControlLink struct {
	// Process is this lotan-server process, for the rollout check and the
	// soak's health and restart signals.
	Process *hubProcess
	// Logs counts the hub's own WARN and ERROR lines for the soak.
	Logs *LogCounter
	// Ctx bounds the controller runs an operator job's report starts early.
	Ctx context.Context

	// API is hubserver.Options.ReleaseRuns; its controller is bound by
	// supervisorHost.
	API *hubsupervisor.ReleaseRunAPI
	// Plans is hubserver.Options.ReleasePlans.
	Plans *releasePlans

	// Now is the controller's clock (the WithClock seam); nil is time.Now.
	Now func() time.Time
	// Interval is the host's controller cadence (the
	// WithReleaseControlInterval seam); zero keeps the default.
	Interval time.Duration
}

func newReleaseControlLink(p *hubProcess, logs *LogCounter) *releaseControlLink {
	return &releaseControlLink{Process: p, Logs: logs, Ctx: context.Background(), API: &hubsupervisor.ReleaseRunAPI{}, Plans: &releasePlans{}}
}

func (l *releaseControlLink) bind(c *hubsupervisor.ReleaseController) {
	l.API.Controller = c
	l.Plans.c = c
}

// releasePlans is hubserver's ReleasePlanSource and
// ReleasePlanApprovalChecker over a controller bound after the server is
// built. Unbound it authorizes nothing.
type releasePlans struct {
	c *hubsupervisor.ReleaseController
}

var (
	_ hubserver.ReleasePlanSource          = (*releasePlans)(nil)
	_ hubserver.ReleasePlanApprovalChecker = (*releasePlans)(nil)
)

func (p *releasePlans) PlanAuthorization(ctx context.Context, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	if p.c == nil {
		return nil, nil
	}
	return p.c.PlanAuthorization(ctx, repo)
}

func (p *releasePlans) CheckPlanApproval(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan) error {
	if p.c == nil {
		return nil
	}
	return p.c.CheckPlanApproval(ctx, repo, plan)
}

var _ hubsupervisor.ReleaseClientVersions = (*hubdispatch.Dispatcher)(nil)

// releaseControlDeps are what the controller is built from.
type releaseControlDeps struct {
	Store    hubstore.Store
	Forge    *hubforge.Client
	Mirrors  *hubcloseout.Mirrors
	Trackers hubdispatch.TrackerFunc
	Pipeline *hubsupervisor.ReleasePipelineManager
	Fixes    *hubsupervisor.ReleaseFixBeads
	Relay    supervisorflows.ActionRelay
	// ClientVersions is the dispatcher, whose minimum client version the
	// controller applies from the approved plan.
	ClientVersions hubsupervisor.ReleaseClientVersions
	Registry       *hubserver.Registry
	// Server pushes the deploy authorization after a run's hold changed;
	// nil pushes nothing.
	Server hubServerBridge
	Fleet  hubsupervisor.HubFleetServer
	Link   *releaseControlLink
	Host   func() *hubsupervisor.Host
	Log    *slog.Logger
}

// releaseController builds the release controller of c's repositories with
// release control. It requires the server forge, the release pipeline manager
// and the fix bead filer.
func (c SupervisorConfig) releaseController(d releaseControlDeps) (*hubsupervisor.ReleaseController, error) {
	switch {
	case d.Forge == nil:
		return nil, errors.New("release control: needs a server forge ([forge] or --forge-*)")
	case d.Pipeline == nil:
		return nil, errors.New("release control: needs the release pipeline")
	case d.Fixes == nil:
		return nil, errors.New("release control: needs a bead tracker to file fix beads")
	case d.Link == nil:
		return nil, errors.New("release control: no link to the hub server")
	case d.ClientVersions == nil:
		return nil, errors.New("release control: needs the dispatcher to apply a plan's minimum client version")
	}
	soak := &soakReaders{process: d.Link.Process, logs: d.Link.Logs, registry: d.Registry, store: d.Store, forge: d.Forge}
	o := hubsupervisor.ReleaseControllerOptions{
		Store:    d.Store,
		Forge:    d.Forge,
		Reverter: d.Mirrors,
		Policy: func(repo hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy {
			p := c.ReleaseControlPolicy(repo)
			if p.Enabled {
				p.Soak = soak.sources(repo, p)
			}
			return p
		},
		Pipeline: d.Pipeline,
		FixBeads: d.Fixes,
		Sides:    d.Mirrors,
		History:  mirrorHistory{mirrors: d.Mirrors},
		ItemRisk: releaseItemRisk{forge: d.Forge},
		Acceptance: releaseMergeAcceptance{
			trackers: d.Trackers, policy: c.acceptanceResolver,
		},
		Runtime: d.Link.Process,
		Relay:   d.Relay,
		// The dispatcher holds the minimum in memory only, so the controller
		// applies it again every pass.
		ClientVersions: d.ClientVersions,
		OnChange: func(hubRepoID string) {
			d.Registry.PublishHubChange(hubserver.ChangeReleaseRuns, hubRepoID)
		},
		OnStepReported: func(string, string) { d.syncSoon() },
		Now:            d.Link.Now,
		Log:            d.Log,
	}
	if d.Server != nil {
		o.DeployHoldChanged = d.Server.DeployHoldChanged
		o.LockReleaseState = d.Server.LockReleaseState
	}
	if d.Fleet != nil {
		o.Fleet = hubsupervisor.HubFleet{Server: d.Fleet}
	}
	return hubsupervisor.NewReleaseController(o)
}

// wireReleaseControl builds the controller and hands it to every component
// that follows the approved plan: the closeout, the branch syncer, the
// Release Please PR manager and the release pipeline manager, and binds it to
// the hub server's release run routes. o is the supervisor host's options,
// whose BranchSync and ReleasePRs are already set.
func (c SupervisorConfig) wireReleaseControl(deps supervisorHostDeps, o *hubsupervisor.Options, relay supervisorflows.ActionRelay,
	pipeline *hubsupervisor.ReleasePipelineManager, beads hubsupervisor.ReleaseBeadFiler, closeoutSource *hubsupervisor.ServerCloseoutSource,
) (*hubsupervisor.ReleaseController, error) {
	if deps.ReleaseControl == nil {
		return nil, errors.New("release control: no link to the hub server")
	}
	var fixes *hubsupervisor.ReleaseFixBeads
	if tracker, ok := beads.(hubsupervisor.ReleaseFixBeadTracker); ok {
		fixes = &hubsupervisor.ReleaseFixBeads{Beads: tracker, Relay: relay, Counters: deps.Store}
	}
	ctl, err := c.releaseController(releaseControlDeps{
		Store: deps.Store, Forge: deps.Forge, Mirrors: deps.Mirrors, Trackers: deps.Trackers, Pipeline: pipeline,
		Fixes: fixes, Relay: relay, ClientVersions: deps.ClientVersions, Registry: deps.Changes, Server: deps.Server, Fleet: deps.Fleet, Link: deps.ReleaseControl, Host: deps.Host, Log: deps.Log,
	})
	if err != nil {
		return nil, err
	}
	pipeline.Control = ctl
	if closeoutSource != nil {
		closeoutSource.Plans = ctl
	}
	if o.BranchSync != nil {
		o.BranchSync.Plans, o.BranchSync.Fixes = ctl, fixes
	}
	if o.ReleasePRs != nil {
		o.ReleasePRs.Plans = ctl
	}
	deps.ReleaseControl.bind(ctl)
	return ctl, nil
}

// syncSoon runs the release controller once now, in the background, after an
// operator job's claim or result changed a step. The host's own interval
// would read it anyway.
func (d releaseControlDeps) syncSoon() {
	h := lateHost(d.Host)
	if h == nil {
		return
	}
	ctx := d.Link.Ctx
	go func() {
		if err := h.SyncReleaseControl(ctx); err != nil && ctx.Err() == nil && d.Log != nil {
			d.Log.Warn("release control: run after a reported step failed", "err", err)
		}
	}()
}

// shaPattern is a commit id as the forge reports it.
var shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// mirrorHistory lists what landed on the default branch between two commits
// from the repository's bare mirror, so a retry sees everything merged since
// the failed attempt, not only its own fix pull requests.
type mirrorHistory struct{ mirrors *hubcloseout.Mirrors }

var _ hubsupervisor.ReleaseHistory = mirrorHistory{}

func (h mirrorHistory) MergedBetween(ctx context.Context, repo hubstore.Repo, fromSHA, toSHA string) ([]hubsupervisor.ReleaseMergedChange, error) {
	if h.mirrors == nil {
		return nil, errors.New("no mirror store is configured")
	}
	for _, sha := range []string{fromSHA, toSHA} {
		if !shaPattern.MatchString(sha) {
			return nil, fmt.Errorf("%q is not a commit id", sha)
		}
	}
	var out []hubsupervisor.ReleaseMergedChange
	err := h.mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "log", "--first-parent", "--reverse", "--format=%s", fromSHA + ".." + toSHA, "--"}, process.Options{})
		if err != nil {
			return fmt.Errorf("listing %s..%s: %w", fromSHA, toSHA, err)
		}
		for line := range strings.SplitSeq(res.Stdout, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, hubsupervisor.ReleaseMergedChange{Subject: line})
			}
		}
		return nil
	})
	return out, err
}

// releaseItemRisk scores the planned pull requests for the plan digest from
// their files, titles and labels (releaseplan.ScoreCandidate), so a pull
// request whose risk class rises or that gains a migration changes the
// digest.
type releaseItemRisk struct{ forge *hubforge.Client }

var _ hubsupervisor.ReleaseItemRisk = releaseItemRisk{}

// migrationsDir is the hubstore directory holding migration*.go files.
const migrationsDir = "internal/hubstore"

func (r releaseItemRisk) ItemRisks(ctx context.Context, repo hubstore.Repo, _ hubstore.ReleasePlan, c releasecontrol.Control) ([]releasecontrol.ItemRisk, error) {
	var out []releasecontrol.ItemRisk
	// The versions on a base ref, read once per ref for all the items.
	bases := map[string][]int{}
	for _, it := range c.Items {
		if it.PR <= 0 {
			continue
		}
		pr, _, _, err := r.forge.GetPR(ctx, repo, it.PR)
		if err != nil {
			return nil, fmt.Errorf("reading #%d: %w", it.PR, err)
		}
		files, err := r.forge.PRFiles(ctx, repo, it.PR)
		if err != nil {
			return nil, fmt.Errorf("reading the files of #%d: %w", it.PR, err)
		}
		cand := releaseplan.Candidate{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels, ChangedFiles: files}
		if slices.ContainsFunc(files, releaseplan.IsMigrationFile) {
			// The migration versions the pull request adds are part of the
			// digest: a migration pushed after approval must change it.
			headFiles, err := r.migrationFiles(ctx, repo, pr.HeadSHA)
			if err != nil {
				return nil, fmt.Errorf("reading the migrations of #%d: %w", it.PR, err)
			}
			cand.MigrationFiles = headFiles
			baseRef := cmp.Or(pr.BaseSHA, pr.BaseRef, repo.DefaultBranch, "main")
			if _, ok := bases[baseRef]; !ok {
				if bases[baseRef], err = r.baseMigrationVersions(ctx, repo, baseRef); err != nil {
					return nil, fmt.Errorf("reading the migrations of #%d: %w", it.PR, err)
				}
			}
			cand.MainMigrationVersions = bases[baseRef]
		}
		p := releaseplan.ScoreCandidate(cand)
		out = append(out, releasecontrol.ItemRisk{PR: it.PR, RiskClass: p.TrainKind, MigrationVersions: p.MigrationVersions})
	}
	return out, nil
}

// migrationFiles reads every internal/hubstore/migration*.go file on ref.
// A ref without the directory has none; any other failure is an error.
func (r releaseItemRisk) migrationFiles(ctx context.Context, repo hubstore.Repo, ref string) (map[string][]byte, error) {
	paths, err := r.forge.ListDir(ctx, repo, ref, migrationsDir)
	if apiErr := (*hubforge.APIError)(nil); errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing %s on %s: %w", migrationsDir, ref, err)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		if !releaseplan.IsMigrationFile(p) {
			continue
		}
		f, err := r.forge.GetFile(ctx, repo, ref, p)
		if err != nil {
			return nil, fmt.Errorf("reading %s on %s: %w", p, ref, err)
		}
		out[p] = f.Content
	}
	return out, nil
}

// baseMigrationVersions are the migration versions on ref. A base without
// migration files has none; any other failure to read them is an error, never
// "none".
func (r releaseItemRisk) baseMigrationVersions(ctx context.Context, repo hubstore.Repo, ref string) ([]int, error) {
	files, err := r.migrationFiles(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	versions, err := releaseplan.DetectMigrationVersionsFromFiles(files)
	if err != nil {
		return nil, fmt.Errorf("reading %s on %s: %w", migrationsDir, ref, err)
	}
	return versions, nil
}

// releaseMergeAcceptance resolves the epic acceptance gate of a planned
// epic/<id> pull request as the hub's merge route does: when the epic
// carries an OpenSpec change under [acceptance] mode "required" its recorded
// state gates the merge. Anything it cannot read fails closed.
type releaseMergeAcceptance struct {
	trackers hubdispatch.TrackerFunc
	policy   func(hubstore.Repo) (lifecycleconfig.Acceptance, error)
}

var _ hubsupervisor.ReleaseMergeAcceptance = releaseMergeAcceptance{}

func (a releaseMergeAcceptance) MergeAcceptance(_ context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) (bool, *acceptance.State, error) {
	epicID, ok := strings.CutPrefix(pr.HeadRef, "epic/")
	if !ok {
		return false, nil, nil
	}
	if epicID == "" {
		return false, nil, errors.New("epic integration branch names no epic")
	}
	if a.trackers == nil {
		return false, nil, errors.New("no bead tracker is configured")
	}
	cli, err := a.trackers(repo)
	if err != nil {
		return false, nil, fmt.Errorf("epic acceptance gate: %w", err)
	}
	rec, err := cli.Show(epicID)
	if err != nil {
		return false, nil, fmt.Errorf("epic acceptance gate: read epic %s: %w", epicID, err)
	}
	if _, has := closeout.OpenSpecChangeOf(rec); !has {
		return false, nil, nil
	}
	pol, err := a.policy(repo)
	if err != nil {
		return false, nil, fmt.Errorf("epic acceptance gate: resolve [acceptance]: %w", err)
	}
	if pol.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
		return false, nil, nil
	}
	st, err := acceptance.ReadState(rec)
	if err != nil {
		return false, nil, fmt.Errorf("epic acceptance gate: epic %s: %w", epicID, err)
	}
	return true, st, nil
}
