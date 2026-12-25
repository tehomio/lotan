// Package hubcloseout is the Hub's server-side epic closeout: for every
// repository with epic drains in hub_drains it keeps a bare git
// mirror (Mirrors), runs the shared closeout gate (internal/closeout) over
// each finished epic bottom-up, persists the closeout in flight and its
// failure count in hub_drains so it survives a restart, closes finished epics
// in the tracker, removes completed drains and publishes a drains update for
// each change.
//
// The gate is internal/closeout, the same code the standalone Scheduler runs,
// so the integration-PR, release and OpenSpec-guard semantics are identical.
// The runner takes everything environmental through interfaces (store,
// tracker, forge, release policy, publisher), so it neither opens the store
// nor depends on the dispatch loop.
package hubcloseout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/worktrees"
)

// DefaultInterval is how often the closeout pass runs.
const DefaultInterval = 30 * time.Second

// maxCloseFailures is how many consecutive failed closes of one drain's epics
// the runner tolerates before it labels the epic parkLabel and ends the
// drain, as the Scheduler's epic close engine does.
const maxCloseFailures = 3

// parkLabel is the label that parks an epic for a person (the Scheduler's
// ParkLabel).
const parkLabel = "needs-human"

// closedReason is passed as the tracker close reason.
const closedReason = "nothing unfinished is left under it"

// Store is the part of hubstore.Store the runner uses.
type Store interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
	SetDrainCloseout(ctx context.Context, hubRepoID, beadID string, c *model.EpicCloseout, fails int) error
	RemoveDrain(ctx context.Context, hubRepoID, beadID string) error
}

var _ Store = hubstore.Store(nil)

// Publisher receives a notification each time a repo's drains changed (the
// SSE `drains` event).
type Publisher interface {
	PublishDrains(hubRepoID string)
}

// Options configures a Runner.
type Options struct {
	Store   Store
	Mirrors *Mirrors
	// Beads is the repo's tracker (internal/doltbeads in the server).
	Beads func(repo hubstore.Repo) (beads.Client, error)
	// Forge is the repo's code forge, working against the repo's mirror.
	Forge func(repo hubstore.Repo, mirrorPath string) (forge.Forge, error)
	// ReleaseResolver is the lifecycle [release] policy for an epic's labels.
	// It must not read a checkout of the repo: the hub has none, and a repo's
	// own files are untrusted there.
	ReleaseResolver func(repo hubstore.Repo, labels []string) (lifecycleconfig.Release, error)
	// ProbeEnv is the scrubbed environment a command-mode release probe runs
	// under; nil is empty.
	ProbeEnv func() map[string]string
	// ArchiveLabels is the labels an archive-only closeout pull request
	// carries (e.g. patch-only while the repo's release train is in
	// patch-only); nil carries none.
	ArchiveLabels func(ctx context.Context, repo hubstore.Repo) []string
	// AcceptanceResolver is the repo's lifecycle [acceptance] policy. When
	// set, a drain epic carrying an OpenSpec change under mode "required"
	// stays open until its acceptance is satisfied (passed or RoleAdmin
	// waived at the epic branch's head), and its closeout carries the
	// acceptance stage, head and round. Nil applies no acceptance gate.
	AcceptanceResolver func(repo hubstore.Repo) (lifecycleconfig.Acceptance, error)
	Publisher          Publisher // nil publishes nothing
	Now                func() time.Time
	Interval           time.Duration
	Log                *slog.Logger
}

// rateLimitAware is optionally implemented by a forge.Forge (such as
// hubforge's adapter) that tracks installation-wide rate-limit backoff.
type rateLimitAware interface {
	RateLimitWait() time.Duration
}

// errStopTick ends a closeout tick cleanly after a forge rate limit.
var errStopTick = errors.New("hub epic closeout: rate limited")

// Runner is the server-side closeout loop.
type Runner struct {
	o    Options
	wake chan struct{}

	mu         sync.Mutex
	retryAfter time.Time
}

// New returns a Runner.
func New(o Options) *Runner {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Runner{o: o, wake: make(chan struct{}, 1)}
}

// Wake makes Run tick at once rather than at the next Interval, as when a
// mirror a tick skipped (NoCloneWait) finished its first clone.
func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run runs Tick every Interval, and on Wake, until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(r.o.Interval)
	defer t.Stop()
	for {
		if err := r.Tick(ctx); err != nil {
			r.o.Log.Warn("hub epic closeout", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-r.wake:
		}
	}
}

func (r *Runner) backingOff(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.retryAfter)
}

func (r *Runner) backOff(until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if until.After(r.retryAfter) {
		r.retryAfter = until
	}
}

func (r *Runner) noteRateLimit(err error, fg forge.Forge, now time.Time) bool {
	var rl *supervisorforge.RateLimitError
	if errors.As(err, &rl) {
		if rl.RetryAfter > 0 {
			r.backOff(now.Add(rl.RetryAfter))
		}
		r.o.Log.Warn("hub epic closeout: forge rate limited; backing off", "retry_after", rl.RetryAfter)
		return true
	}
	if aware, ok := fg.(rateLimitAware); ok {
		if wait := aware.RateLimitWait(); wait > 0 {
			r.backOff(now.Add(wait))
			r.o.Log.Warn("hub epic closeout: forge rate limited; backing off", "retry_after", wait)
			return true
		}
	}
	return false
}

// Tick runs one closeout pass over every repo with an epic drain. A failing
// repo does not stop the others; the errors are joined. A rate-limited forge
// ends the tick cleanly and pauses the runner until its retry time. A repo
// whose mirror is still being cloned (or backing off after a failed clone)
// is skipped quietly without waiting, so a slow first clone never delays the
// repos after it; the mirror logs its own failures.
func (r *Runner) Tick(ctx context.Context) error {
	ctx = NoCloneWait(ctx)
	now := r.o.Now()
	if r.backingOff(now) {
		return nil
	}
	repos, err := r.o.Store.ListRepos(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range repos {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		err := r.closeRepo(ctx, repo, now)
		if errors.Is(err, errStopTick) {
			break
		}
		if err != nil && !OnlyMirrorNotReady(err) {
			errs = append(errs, fmt.Errorf("repo %s: %w", repo.HubRepoID, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) closeRepo(ctx context.Context, repo hubstore.Repo, now time.Time) error {
	drains, err := r.o.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil {
		return err
	}
	var epics []hubstore.Drain
	for _, d := range drains {
		if d.Kind == "epic" && !d.HoldCloseout {
			epics = append(epics, d)
		}
	}
	if len(epics) == 0 {
		return nil
	}
	bc, err := r.o.Beads(repo)
	if err != nil {
		return fmt.Errorf("tracker: %w", err)
	}
	return r.o.Mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		fg, err := r.o.Forge(repo, path)
		if err != nil {
			return fmt.Errorf("forge: %w", err)
		}
		if r.noteRateLimit(nil, fg, now) {
			return errStopTick
		}
		unfinished, err := bc.Unfinished()
		if err != nil {
			return fmt.Errorf("cannot list unfinished beads: %w", err)
		}
		rp := &repoPass{r: r, repo: repo, bc: bc, fg: fg, path: path, runner: runner, closed: map[string]struct{}{}}
		var errs []error
		for _, d := range epics {
			err := rp.drain(ctx, d, unfinished)
			if errors.Is(err, errStopTick) || r.noteRateLimit(err, fg, now) {
				return errStopTick
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("drain %s: %w", d.BeadID, err))
			}
		}
		return errors.Join(errs...)
	})
}

// repoPass is one repo's closeout pass.
type repoPass struct {
	r      *Runner
	repo   hubstore.Repo
	bc     beads.Client
	fg     forge.Forge
	path   string
	runner process.Runner
	// closed is every epic closed this pass, across drains.
	closed map[string]struct{}
}

func (p *repoPass) publish() {
	if p.r.o.Publisher != nil {
		p.r.o.Publisher.PublishDrains(p.repo.HubRepoID)
	}
}

// drainPass is one drain's closeout state for the pass: the persisted
// closeout and failure count, written back whenever they change.
type drainPass struct {
	*repoPass
	ctx      context.Context
	drain    hubstore.Drain
	closeout *model.EpicCloseout
	fails    int
	// root is the drain epic's record; acc its acceptance view, read once
	// per pass (acceptance.go).
	root beads.Record
	acc  *acceptanceView
}

// persist writes the drain's closeout and failure count and publishes. A
// drain removed meanwhile is not an error.
func (d *drainPass) persist() error {
	err := d.r.o.Store.SetDrainCloseout(d.ctx, d.repo.HubRepoID, d.drain.BeadID, d.closeout, d.fails)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return err
	}
	d.publish()
	return nil
}

// drain runs one epic drain: it closes the finished epics of the drain's
// subtree bottom-up, each through the closeout gate, and removes the drain
// once its epic is closed (or gone).
func (p *repoPass) drain(ctx context.Context, drain hubstore.Drain, unfinished []beads.Record) error {
	if drain.HoldCloseout {
		return nil
	}
	d := &drainPass{repoPass: p, ctx: ctx, drain: drain, closeout: drain.Closeout, fails: drain.CloseoutFails}
	remaining := without(unfinished, p.closed)
	index := map[string]beads.Record{}
	for _, rec := range remaining {
		if _, seen := index[rec.ID]; !seen && rec.ID != "" {
			index[rec.ID] = rec
		}
	}
	root, listed := index[drain.BeadID]
	if !listed {
		return d.rootGone()
	}
	d.root = root
	if _, refused := selection.UnfocusableStatuses[normStatus(root.Status)]; refused {
		return nil
	}
	guard := closeout.NewOpenSpecGuard(d.runner, d.path, d.base(), d.logGuardError)
	aware := closeout.AwareHold(guard, drain.BeadID,
		func(id string) bool { return id == drain.BeadID && d.closeout != nil },
		func(rec beads.Record) bool {
			g, _, err := d.gate(rec)
			return err == nil && g.IntegrationAhead()
		})
	// archive is the drain's own finished (or pre-merge-finished) epic when
	// nothing but its active OpenSpec change holds it: no closeout is in
	// flight and its integration branch has nothing left to land.
	var archive *beads.Record
	hold := func(rec beads.Record) (string, bool) {
		cause, held := aware(rec)
		if held && rec.ID == drain.BeadID && d.closeout == nil {
			if _, verdict, _ := guard(rec); verdict == closeout.VerdictActive {
				archive = &rec
			}
		}
		return cause, held
	}
	plan := selection.FinishedEpics(drain.BeadID, remaining, index, hold)
	for _, id := range plan.Close {
		done, err := d.closeOne(id, index[id])
		if err != nil || !done {
			return err
		}
	}
	if plan.RootFinished {
		return nil
	}
	if archive != nil {
		return d.archiveCloseout(*archive)
	}
	if d.closeout != nil && d.closeout.Stage == model.CloseoutPostMerge {
		return d.closeAfterPostMerge(drain.BeadID, root, without(unfinished, p.closed), index, hold)
	}
	remaining = without(unfinished, p.closed)
	prePlan := selection.PreMergeFinishedEpics(drain.BeadID, remaining, index, hold)
	if prePlan.RootFinished {
		return d.integratePreMerge(drain.BeadID, root)
	}
	if archive != nil {
		return d.archiveCloseout(*archive)
	}
	return nil
}

// rootGone settles a drain whose epic is not in the unfinished listing: a
// closed or non-existent epic ends the drain; a tracker failure leaves it for
// the next pass.
func (d *drainPass) rootGone() error {
	status, err := d.bc.StatusOf(d.drain.BeadID)
	switch {
	case errors.Is(err, beads.ErrNotFound):
	case err != nil:
		return fmt.Errorf("cannot re-read the epic to end its drain: %w", err)
	default:
		if _, refused := selection.UnfocusableStatuses[normStatus(status)]; !refused {
			return nil
		}
	}
	return d.end()
}

// end removes the drain (and with it its closeout) and publishes.
func (d *drainPass) end() error {
	if err := d.r.o.Store.RemoveDrain(d.ctx, d.repo.HubRepoID, d.drain.BeadID); err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return err
	}
	d.publish()
	return nil
}

func (d *drainPass) base() string { return mirrorRemote + "/" + defaultBranch(d.repo) }

// defaultBranch is repo's default branch ("main" when unset).
func defaultBranch(repo hubstore.Repo) string {
	if repo.DefaultBranch == "" {
		return "main"
	}
	return repo.DefaultBranch
}

func (d *drainPass) logGuardError(msg string) {
	d.r.o.Log.Warn("hub epic closeout", "repo", d.repo.HubRepoID, "drain", d.drain.BeadID, "detail", msg)
}

// closeOne gates and closes one epic of the plan. done is false when the epic
// stays open this pass (held, deferred or failed), which stops the plan: an
// ancestor is never closed over a child still open.
func (d *drainPass) closeOne(id string, rec beads.Record) (done bool, err error) {
	if rec.ID == "" {
		rec = beads.Record{ID: id}
	}
	children, cerr := d.bc.Children(id)
	if cerr != nil {
		d.r.o.Log.Warn("hub epic closeout: cannot re-read children", "epic", id, "err", cerr)
		return false, nil
	}
	if len(children) > 0 {
		return false, nil
	}
	g, _, gerr := d.gate(rec)
	if gerr != nil {
		d.r.o.Log.Warn("hub epic closeout: held", "epic", id, "err", gerr)
		return false, nil
	}
	hold, engaged, gerr := g.Run()
	if gerr != nil {
		return false, gerr
	}
	if hold {
		return false, nil
	}
	if engaged && id == d.drain.BeadID {
		if held, aerr := d.holdForAcceptance(); held || aerr != nil {
			return false, aerr
		}
	}
	if engaged {
		guard := closeout.NewOpenSpecGuard(d.runner, d.path, d.base(), d.logGuardError)
		if _, _, held := guard(rec); held {
			if id == d.drain.BeadID && d.closeout != nil {
				d.closeout = nil
				return false, d.persist()
			}
			return false, nil
		}
	}
	if cerr := d.bc.Close(id, closedReason); cerr != nil {
		return false, d.closeFailed(id, cerr)
	}
	d.closed[id] = struct{}{}
	if id == d.drain.BeadID {
		return true, d.end()
	}
	if d.fails != 0 {
		d.fails = 0
		return true, d.persist()
	}
	return true, nil
}

// preMergeReady reports whether all non-PostMergeSet descendants of rec are
// closed and how many post-merge beads remain.
func (d *drainPass) preMergeReady(rec beads.Record) (ready bool, postMergeRemaining int) {
	ready, _, blockingCount, chores := d.preMergeState(rec)
	return ready, blockingCount + len(chores)
}

// preMergeState re-reads rec's unfinished subtree from the tracker and reports
// whether all non-PostMergeSet descendants are closed, along with the fresh
// subtree, the count of remaining blocking post-merge beads, and the
// non-blocking post-merge chore set. A tracker read error logs and returns
// ready == false.
func (d *drainPass) preMergeState(rec beads.Record) (ready bool, subtree []beads.Record, blockingCount int, chores map[string]struct{}) {
	subtree, err := d.bc.Subtree(rec.ID)
	if err != nil {
		d.r.o.Log.Warn("hub epic closeout: cannot re-read subtree", "epic", rec.ID, "err", err)
		return false, nil, 0, nil
	}
	plan := selection.PreMergeFinishedEpics(rec.ID, subtree, map[string]beads.Record{rec.ID: rec}, nil)
	if !plan.RootFinished {
		return false, nil, 0, nil
	}
	blocking := selection.PostMergeBlockingSet(rec.ID, subtree)
	chores = selection.PostMergeChoreSet(rec.ID, subtree)
	n := 0
	for _, r := range subtree {
		if _, ok := blocking[r.ID]; ok && !selection.IsEpic(selection.ParseBead(r)) {
			n++
		}
	}
	if n == 0 {
		n = len(blocking)
	}
	return true, subtree, n, chores
}

// integratePreMerge gates a pre-merge-finished drain epic whose only remaining
// unfinished descendants are in PostMergeSet. Once the closeout gate (and,
// when engaged, a fresh OpenSpec re-check) passes:
//   - when blocking post-merge beads remain, it persists model.CloseoutPostMerge
//     without closing the epic so those beads unlock targeting the default branch;
//   - when only non-blocking post-merge-chore beads remain, it detaches them as
//     discovered-from follow-ups with a merge-SHA handoff note, closes the parent
//     epic immediately, and ends the drain.
func (d *drainPass) integratePreMerge(id string, rec beads.Record) error {
	if rec.ID == "" {
		rec = beads.Record{ID: id}
	}
	ready, subtree, blockingCount, chores := d.preMergeState(rec)
	if !ready || (blockingCount == 0 && len(chores) == 0) {
		return nil
	}
	g, sink, gerr := d.gate(rec)
	if gerr != nil {
		d.r.o.Log.Warn("hub epic closeout: held", "epic", id, "err", gerr)
		return nil
	}
	hold, engaged, gerr := g.Run()
	if gerr != nil {
		return gerr
	}
	if hold {
		return nil
	}
	if engaged && blockingCount == 0 && id == d.drain.BeadID {
		if held, aerr := d.holdForAcceptance(); held || aerr != nil {
			return aerr
		}
	}
	if engaged {
		guard := closeout.NewOpenSpecGuard(d.runner, d.path, d.base(), d.logGuardError)
		if _, _, held := guard(rec); held {
			if id == d.drain.BeadID && d.closeout != nil {
				d.closeout = nil
				return d.persist()
			}
			return nil
		}
	}
	if blockingCount == 0 {
		if err := d.detachPostMergeChores(id, subtree, chores, sink.facts.PRNumber, sink.facts.MergeSHA, map[string]struct{}{}); err != nil {
			return err
		}
		if cerr := d.bc.Close(id, closedReason); cerr != nil {
			return d.closeFailed(id, cerr)
		}
		d.closed[id] = struct{}{}
		return d.end()
	}
	d.fails = 0
	return sink.Upsert(model.EpicCloseout{
		Epic:        id,
		Stage:       model.CloseoutPostMerge,
		PRNumber:    sink.facts.PRNumber,
		PRURL:       sink.facts.PRURL,
		MergeSHA:    sink.facts.MergeSHA,
		ReleaseMode: sink.facts.ReleaseMode,
		ReleaseTag:  sink.facts.ReleaseTag,
		Detail:      fmt.Sprintf("integration landed; %d post-merge bead(s) remaining", blockingCount),
	})
}

// closeAfterPostMerge closes an epic already in model.CloseoutPostMerge once
// every blocking post-merge child has finished and only non-blocking
// post-merge-chore children remain, detaching those chores first.
func (d *drainPass) closeAfterPostMerge(
	id string, rec beads.Record, remaining []beads.Record, index map[string]beads.Record, hold selection.HoldFunc,
) error {
	postPlan := selection.PostMergeFinishedEpics(id, remaining, index, hold)
	if !postPlan.RootFinished {
		return nil
	}
	subtree, err := d.bc.Subtree(id)
	if err != nil {
		d.r.o.Log.Warn("hub epic closeout: cannot re-read subtree", "epic", id, "err", err)
		return nil
	}
	if !selection.PostMergeFinishedEpics(id, subtree, map[string]beads.Record{id: rec}, nil).RootFinished {
		return nil
	}
	if len(selection.PostMergeBlockingSet(id, subtree)) > 0 {
		return nil
	}
	chores := selection.PostMergeChoreSet(id, subtree)
	if len(chores) > 0 {
		if err := d.detachPostMergeChores(id, subtree, chores, d.closeout.PRNumber, d.closeout.MergeSHA, map[string]struct{}{}); err != nil {
			return err
		}
	}
	if cerr := d.bc.Close(id, closedReason); cerr != nil {
		return d.closeFailed(id, cerr)
	}
	d.closed[id] = struct{}{}
	return d.end()
}

// detachPostMergeChores detaches direct chore children of parentID via
// DetachChildToDiscoveredFrom, attaches a merge-SHA handoff note, and
// recursively detaches/closes any non-chore sub-epics under parentID whose
// remaining children were chores.
func (d *drainPass) detachPostMergeChores(
	parentID string, subtree []beads.Record, chores map[string]struct{}, prNumber int, mergeSHA string, visited map[string]struct{},
) error {
	if _, seen := visited[parentID]; seen {
		return nil
	}
	visited[parentID] = struct{}{}
	children := beads.IndexChildren(subtree)
	note := choreDetachNote(parentID, defaultBranch(d.repo), mergeSHA, prNumber)
	for _, ch := range children[parentID] {
		if _, isChore := chores[ch.ID]; isChore {
			if err := d.bc.DetachChildToDiscoveredFrom(ch.ID, parentID); err != nil {
				return fmt.Errorf("detaching post-merge-chore %s from %s: %w", ch.ID, parentID, err)
			}
			if nerr := d.bc.Note(ch.ID, note); nerr != nil {
				d.r.o.Log.Warn("hub epic closeout: noting detached chore", "chore", ch.ID, "epic", parentID, "err", nerr)
			}
			continue
		}
		if selection.IsEpic(selection.ParseBead(ch)) {
			if err := d.detachPostMergeChores(ch.ID, subtree, chores, prNumber, mergeSHA, visited); err != nil {
				return err
			}
			if cerr := d.bc.Close(ch.ID, closedReason); cerr != nil {
				return fmt.Errorf("closing sub-epic %s after chore detach: %w", ch.ID, cerr)
			}
			d.closed[ch.ID] = struct{}{}
		}
	}
	return nil
}

func choreDetachNote(parentID, branch, mergeSHA string, prNumber int) string {
	parts := []string{fmt.Sprintf("detached from epic %s as post-merge-chore after integration", parentID)}
	if prNumber > 0 {
		parts = append(parts, fmt.Sprintf("PR #%d", prNumber))
	}
	if mergeSHA != "" {
		parts = append(parts, "merge_sha "+mergeSHA)
	}
	if branch != "" {
		parts = append(parts, "target "+branch)
	}
	return "[post-merge-chore] " + strings.Join(parts, "; ")
}

// closeFailed counts a failed tracker close against the drain, persisted so
// the count survives a restart. On the maxCloseFailures-th consecutive
// failure the epic is labelled parkLabel and the drain ended.
func (d *drainPass) closeFailed(id string, cerr error) error {
	d.fails++
	d.r.o.Log.Warn("hub epic closeout: close failed", "epic", id, "consecutive", d.fails, "err", cerr)
	if d.fails < maxCloseFailures {
		return d.persist()
	}
	if lerr := d.bc.AddLabel(id, parkLabel); lerr != nil {
		return errors.Join(fmt.Errorf("cannot add %s after %d failed closes: %w", parkLabel, d.fails, lerr), d.persist())
	}
	return d.end()
}

// gate builds the shared closeout gate for rec. Only the drain's own epic has
// a closeout persisted in hub_drains; a nested epic's gate starts from no
// closeout each pass and is not persisted.
func (d *drainPass) gate(rec beads.Record) (*closeout.Gate, *drainSink, error) {
	own := rec.ID == d.drain.BeadID
	head, err := worktrees.EpicBranchName(&config.Config{}, rec.ID)
	if err != nil {
		return nil, nil, err
	}
	sink := &drainSink{d: d, epic: rec.ID, own: own}
	g := &closeout.Gate{
		Rec: rec, Forge: d.fg, Runner: d.runner, Repo: d.path,
		Base: d.base(), Remote: mirrorRemote, Head: head, DefaultBranch: defaultBranch(d.repo),
		Now: d.r.o.Now,
		ResolveRelease: func(labels []string) (lifecycleconfig.Release, error) {
			if d.r.o.ReleaseResolver == nil {
				return lifecycleconfig.Release{}, errors.New("no release policy resolver is configured")
			}
			return d.r.o.ReleaseResolver(d.repo, labels)
		},
		ProbeEnv: d.r.o.ProbeEnv,
		Sink:     sink,
	}
	if own && d.closeout != nil {
		g.Prev, g.Active = *d.closeout, true
		if d.closeout.Head != "" {
			g.Head = d.closeout.Head // an archive-only closeout
		}
	}
	return g, sink, nil
}

// drainSink reports one epic's gate to the log and, for the drain's own epic,
// to hub_drains.
type drainSink struct {
	d     *drainPass
	epic  string
	own   bool
	facts closeout.Facts
}

func (k *drainSink) log(msg string, args ...any) {
	k.d.r.o.Log.Info("hub epic closeout: "+msg, append([]any{"repo", k.d.repo.HubRepoID, "epic", k.epic}, args...)...)
}

func (k *drainSink) Hold(kind, detail string) { k.log("held", "kind", kind, "detail", detail) }

func (k *drainSink) Error(msg string) { k.d.r.o.Log.Warn("hub epic closeout: " + msg) }

func (k *drainSink) Passed(f closeout.Facts) {
	k.facts = f
	k.log("gate passed", "pr", f.PRNumber, "merge_sha", f.MergeSHA, "release_tag", f.ReleaseTag)
}

// Upsert stamps the closeout as the Scheduler's journal fold does (StartedAt
// carries across same-stage updates, UpdatedAt is now) and persists it. A
// pr-open closeout of an epic under the acceptance gate is projected onto its
// acceptance stage first (acceptance-queued, -running, -remediating or
// -escalated while unsatisfied) with the acceptance status, head and round.
func (k *drainSink) Upsert(next model.EpicCloseout) error {
	if !k.own {
		return nil
	}
	if next.Stage == model.CloseoutPROpen {
		if v := k.d.acceptance(); v.required {
			if v.unknown {
				// Unreadable this pass: keep the acceptance stage recorded.
				if prev := k.d.closeout; prev != nil && isAcceptanceStage(prev.Stage) {
					next.Stage, next.Detail = prev.Stage, prev.Detail
					next.AcceptanceStatus, next.AcceptanceHeadSHA, next.AcceptanceRound = prev.AcceptanceStatus, prev.AcceptanceHeadSHA, prev.AcceptanceRound
				}
			} else {
				v.project(&next)
			}
			if k.d.closeout != nil && sameCloseout(*k.d.closeout, next) {
				return nil
			}
		}
	}
	return k.d.putCloseout(next)
}

// putCloseout stamps next as the Scheduler's journal fold does and persists
// it as the drain's closeout.
func (d *drainPass) putCloseout(next model.EpicCloseout) error {
	now := events.FormatTS(d.r.o.Now())
	next.StartedAt, next.UpdatedAt = now, now
	if prev := d.closeout; prev != nil {
		if prev.Stage == next.Stage {
			next.StartedAt = prev.StartedAt
		}
		next.AlertedAt = prev.AlertedAt
	}
	d.closeout = &next
	return d.persist()
}

func (k *drainSink) Clear(reason string) error {
	if !k.own {
		return nil
	}
	k.log("closeout cleared", "reason", reason)
	k.d.closeout = nil
	return k.d.persist()
}

// normStatus normalises a tracker status for selection.UnfocusableStatuses.
func normStatus(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// without is records minus those whose id is in drop.
func without(records []beads.Record, drop map[string]struct{}) []beads.Record {
	out := make([]beads.Record, 0, len(records))
	for _, rec := range records {
		if _, gone := drop[rec.ID]; !gone {
			out = append(out, rec)
		}
	}
	return out
}

// acceptanceView is the drain epic's epic acceptance gate as one pass sees
// it: whether it applies, the recorded acceptance_json and the epic branch's
// tip.
type acceptanceView struct {
	// required: the epic carries an OpenSpec change under [acceptance] mode
	// "required".
	required bool
	// unknown: something could not be read this pass; the epic is held and
	// nothing is projected.
	unknown bool
	state   *acceptance.State
	// corrupt is why acceptance_json could not be decoded (fail closed:
	// escalated).
	corrupt error
	// tip is origin/epic/<id>'s commit, "" when the branch is gone.
	tip string
}

// acceptance reads the drain epic's acceptance view once per pass. An
// archive-only closeout (its integration branch already merged) is past the
// gate.
func (d *drainPass) acceptance() *acceptanceView {
	if d.acc != nil {
		return d.acc
	}
	v := &acceptanceView{}
	d.acc = v
	if d.r.o.AcceptanceResolver == nil || (d.closeout != nil && d.closeout.Head != "") {
		return v
	}
	if _, has := closeout.OpenSpecChangeOf(d.root); !has {
		return v
	}
	warn := func(what string, err error) {
		d.r.o.Log.Warn("hub epic closeout: acceptance "+what, "repo", d.repo.HubRepoID, "epic", d.drain.BeadID, "err", err)
	}
	policy, err := d.r.o.AcceptanceResolver(d.repo)
	if err != nil {
		warn("policy unresolved; held", err)
		v.required, v.unknown = true, true
		return v
	}
	if policy.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
		return v
	}
	v.required = true
	rec, err := d.bc.Show(d.drain.BeadID)
	if err != nil {
		warn("state unreadable; held", err)
		v.unknown = true
		return v
	}
	v.state, v.corrupt = acceptance.ReadState(rec)
	head, err := worktrees.EpicBranchName(&config.Config{}, d.drain.BeadID)
	if err != nil {
		warn("branch unnamed; held", err)
		v.unknown = true
		return v
	}
	tip, exists, err := closeout.RemoteBranchTip(d.runner, d.path, mirrorRemote, head)
	if err != nil {
		warn("branch tip unreadable; held", err)
		v.unknown = true
		return v
	}
	if exists {
		v.tip = strings.ToLower(tip)
	}
	return v
}

// satisfied reports whether the gate lets the epic close: passed or waived at
// the branch tip, or, with the branch gone, at the head it was recorded for.
func (v *acceptanceView) satisfied() bool {
	switch {
	case !v.required:
		return true
	case v.unknown || v.corrupt != nil || v.state == nil:
		return false
	case v.tip != "":
		return v.state.SatisfiedFor(v.tip)
	case v.state.SatisfiedFor(v.state.HeadSHA):
		return true
	default:
		return v.state.Waiver != nil && v.state.SatisfiedFor(v.state.Waiver.HeadSHA)
	}
}

// stage is the closeout stage an unsatisfied gate projects; "" when
// satisfied. It is acceptance-running only while acceptance_json is running at
// this head: the dispatcher stamps running when it leases the run and turns
// it back to pending when the lease drops. A run that is due but not leased
// yet (no state, an older head, pending) is acceptance-queued.
func (v *acceptanceView) stage() model.CloseoutStage {
	switch {
	case v.corrupt != nil:
		return model.CloseoutAcceptanceEscalated
	case v.satisfied():
		return ""
	case v.state == nil, v.tip != "" && !strings.EqualFold(v.state.HeadSHA, v.tip):
		return model.CloseoutAcceptanceQueued // not yet run at this head
	case v.state.Status == acceptance.StatusEscalated:
		return model.CloseoutAcceptanceEscalated
	case v.state.Status == acceptance.StatusRemediating:
		return model.CloseoutAcceptanceRemediating
	case v.state.Status == acceptance.StatusRunning:
		return model.CloseoutAcceptanceRunning
	default:
		return model.CloseoutAcceptanceQueued
	}
}

// project writes the acceptance status, head and round onto next and, while
// the gate is unsatisfied, its acceptance stage.
func (v *acceptanceView) project(next *model.EpicCloseout) {
	next.AcceptanceStatus, next.AcceptanceHeadSHA, next.AcceptanceRound = "", v.tip, 0
	if v.state != nil {
		next.AcceptanceStatus = string(v.state.Status)
		next.AcceptanceHeadSHA = v.state.HeadSHA
		next.AcceptanceRound = v.state.RoundsUsed
	}
	stage := v.stage()
	if stage == "" {
		return
	}
	next.Stage = stage
	if stage == model.CloseoutAcceptanceQueued && v.tip != "" {
		// Queued at this tip: an older head's status no longer applies.
		next.AcceptanceStatus, next.AcceptanceHeadSHA = string(acceptance.StatusPending), v.tip
	}
	if stage != model.CloseoutAcceptanceEscalated {
		next.Detail = "" // drop a stale escalation reason
	} else {
		switch {
		case v.corrupt != nil:
			next.Detail = "corrupt acceptance_json: " + v.corrupt.Error()
		case v.state.EscalationReason != "":
			next.Detail = v.state.EscalationReason
		default:
			next.Detail = "acceptance escalated for human review"
		}
	}
}

// holdForAcceptance keeps the drain epic open while its acceptance gate is
// unsatisfied, recording the acceptance stage on its closeout.
func (d *drainPass) holdForAcceptance() (bool, error) {
	v := d.acceptance()
	if v.satisfied() {
		return false, nil
	}
	d.r.o.Log.Info("hub epic closeout: held for acceptance", "repo", d.repo.HubRepoID, "epic", d.drain.BeadID)
	if v.unknown {
		return true, nil
	}
	next := model.EpicCloseout{Epic: d.drain.BeadID}
	if d.closeout != nil {
		next = *d.closeout
	}
	v.project(&next)
	if d.closeout != nil && sameCloseout(*d.closeout, next) {
		return true, nil
	}
	return true, d.putCloseout(next)
}

// sameCloseout compares two closeouts, ignoring the fold's timestamps.
func sameCloseout(a, b model.EpicCloseout) bool {
	a.StartedAt, a.UpdatedAt, a.AlertedAt = "", "", ""
	b.StartedAt, b.UpdatedAt, b.AlertedAt = "", "", ""
	return a == b
}

func isAcceptanceStage(s model.CloseoutStage) bool {
	switch s {
	case model.CloseoutAcceptanceQueued, model.CloseoutAcceptanceRunning, model.CloseoutAcceptanceRemediating, model.CloseoutAcceptanceEscalated:
		return true
	}
	return false
}
