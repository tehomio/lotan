package supervisorflows

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
)

// DefectsFlowName is the flow's registry name and its wake Flow field.
const DefectsFlowName = "defects"

// Wake kinds the defects flow emits besides the breaker wakes of package
// defects (defects.WakeStormPaused, WakeOscillation, WakeRollbackFailed,
// WakeRetroDue and the level kind defects.ReasonCapReached).
const (
	// WakeDefectSoakRolledBack: soak-correlated defects reached the soak's
	// error threshold and the runtime was rolled back to the previous
	// deploy; a forward-fix bead follows. Lotan never reverts main.
	WakeDefectSoakRolledBack = "defect-soak-rolled-back"
	// WakeDefectSoakBreach: a soak breached its threshold but this flow has
	// no rollback capability; a human must roll the runtime back.
	WakeDefectSoakBreach = "defect-soak-breach"
	// WakeDefectDrainAsk: drain_mode = "ask" filed a defect bead; the LLM
	// asks the operator before admitting it.
	WakeDefectDrainAsk = "defect-drain-ask"
	// WakeDefectUnfiled: a defect is due a bead but no bead capability is
	// wired, or filing failed.
	WakeDefectUnfiled = "defect-unfiled"
)

const (
	defectsStateV = 1
	// defectsMaxSightings bounds the storm breaker's stored sliding window.
	defectsMaxSightings = 1000
	// defectsSoakScan bounds how many recent soaks a tick inspects.
	defectsSoakScan = 50
	// defectsDrainScan bounds how many pending defects one tick drains.
	defectsDrainScan = 100
	// defectsTitleBytes bounds a filed bead's title.
	defectsTitleBytes = 200
)

// DefectsStore is the persistence the flow needs: the hubstore migration v7
// defect tables plus hub_flow_state for per-repository breaker state.
// hubstore.Store satisfies it on the server (shared Postgres or SQLite) and in
// standalone mode (hubstore.OpenDefectsSQLite).
type DefectsStore interface {
	UpsertDeploySoak(ctx context.Context, s hubstore.DeploySoak) error
	ActiveDeploySoak(ctx context.Context, hubRepoID string) (hubstore.DeploySoak, bool, error)
	ListDeploySoaks(ctx context.Context, hubRepoID string, limit int) ([]hubstore.DeploySoak, error)
	UpsertDefect(ctx context.Context, d hubstore.Defect) (hubstore.Defect, error)
	GetDefectByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (hubstore.Defect, error)
	ListDefects(ctx context.Context, f hubstore.DefectFilter) ([]hubstore.Defect, error)
	AppendDefectEvent(ctx context.Context, e hubstore.DefectEvent) error
	ListDefectEvents(ctx context.Context, defectID string, limit int) ([]hubstore.DefectEvent, error)
	PruneDefects(ctx context.Context, hubRepoID string, olderThan time.Time) (int64, error)
	GetFlowState(ctx context.Context, flowName, stateKey string) (hubstore.FlowState, error)
	PutFlowState(ctx context.Context, fs hubstore.FlowState) error
}

var _ DefectsStore = hubstore.Store(nil)

// DefectBeadSpec is the forward-fix bead the flow asks the filer to create.
// Description carries the sanitized lotan.defect.evidence/v1 bundle inside
// <untrusted-flow-data> delimiters.
type DefectBeadSpec struct {
	Title       string
	Description string
	Type        string
	Priority    int
	Labels      []string
	// CausedBy are the non-blocking caused-by targets (the originating epic).
	CausedBy []string
	// Parent, when set, is the epic the bead is filed under, so it is
	// worked on that epic's integration branch.
	Parent string
	// Metadata is a JSON object (defect_origin and the defect's identity).
	Metadata json.RawMessage
}

// DefectBeads files defect beads and reads their state. The flow never shells
// out to bd itself.
type DefectBeads interface {
	// FileDefectBead creates the bead in the target's tracker and returns its id.
	FileDefectBead(ctx context.Context, t DefectsTarget, spec DefectBeadSpec) (string, error)
	// DefectBeadClosed reports whether bead id is closed (its fix merged).
	DefectBeadClosed(ctx context.Context, t DefectsTarget, id string) (bool, error)
	// AnnotateDefectOrigin records an origin a later pass attributed on the
	// already-filed bead id exactly as filing would have (AnnotateDefectOrigin).
	AnnotateDefectOrigin(ctx context.Context, t DefectsTarget, id string, o defects.Origin) error
}

// DefectsRollback rolls a deploy's runtime back to the soak's previous_sha
// with the trusted adapter's rollback_command and re-verifies it. It never
// touches main.
type DefectsRollback interface {
	RollbackSoak(ctx context.Context, t DefectsTarget, soak hubstore.DeploySoak, reason string) (defects.RollbackOutcome, error)
}

// DefectsRevertSource reports inbound `git revert` commits as normalized
// git-revert defect events. Lotan only reads them; it never reverts.
type DefectsRevertSource interface {
	// RevertEvents returns the revert events committed after the since ref,
	// oldest first, and the ref to resume from. An empty since returns no
	// events and only the current ref.
	RevertEvents(ctx context.Context, t DefectsTarget, since string) ([]defects.Event, string, error)
}

// DefectsTarget is one repository the flow watches.
type DefectsTarget struct {
	// RepoID keys the repository in the store: the hub repo id on the server,
	// the layout repo key in standalone mode.
	RepoID string
	// RepoRoot is the local checkout the revert poll reads; "" for none.
	RepoRoot string
	// ClientID names the loop a drained bead is admitted on; a local relay
	// ignores it.
	ClientID string
	// Policy is the repository's [supervisor.defects]; a target whose Policy
	// is not Enabled is skipped.
	Policy config.SupervisorDefects
	// Store overrides DefectsFlow.Store for this target (a standalone
	// repository's own defects.sqlite).
	Store DefectsStore
}

// DefectsIngestResult is the outcome of one IngestEvent.
type DefectsIngestResult struct {
	DefectID    string
	Fingerprint string
	Status      string
	BeadID      string
	// Correlated is true when the event collapsed onto an active soak's
	// deploy-regression defect.
	Correlated bool
	Wakes      []WakeException
}

// DefectsFlow is the deterministic escaped-defect flow (built-in supervisor
// plugin "defects"): it records sanitized runtime defect events, collapses
// soak-correlated alerts onto one deploy regression and rolls the runtime back
// at the soak threshold, enforces the storm, cap, oscillation and
// failed-rollback breakers, files repro-first forward-fix beads, promotes
// healthy soaks, polls inbound git reverts and wakes the LLM for post-fix
// escape retros. Every wake carries only sanitized data and reaches the LLM
// inside <untrusted-flow-data>.
type DefectsFlow struct {
	// Store is the default store for targets without their own.
	Store DefectsStore
	// Beads files and inspects defect beads; nil degrades filing to a wake.
	Beads DefectBeads
	// Rollback runs soak-breach rollbacks; nil escalates the breach instead.
	Rollback DefectsRollback
	// Reverts polls inbound reverts; nil disables the poll.
	Reverts DefectsRevertSource
	// Origins correlates a defect's deploy with its originating epic; nil
	// leaves every deployed defect on the legacy-unattributed fallback.
	Origins DefectsOrigins
	// Targets lists the repositories to watch each tick. When nil the flow
	// watches env.RepoRoot with env.Config.Defects.
	Targets func(ctx context.Context) ([]DefectsTarget, error)

	keyMu    sync.Mutex
	keyLocks map[string]*sync.Mutex
}

// Name implements Flow.
func (f *DefectsFlow) Name() string { return DefectsFlowName }

// Enabled implements Flow.
func (f *DefectsFlow) Enabled(cfg config.Supervisor) bool { return cfg.Defects.Enabled }

// Interval implements Flow.
func (f *DefectsFlow) Interval(cfg config.Supervisor) time.Duration {
	return cfg.Defects.PollIntervalDuration()
}

// LevelKinds implements LevelFlow: a cap stays reached, and is re-emitted,
// every tick a pending defect waits on it.
func (f *DefectsFlow) LevelKinds() []string { return []string{defects.ReasonCapReached} }

// defectsRepoState is the per-repository breaker state kept in hub_flow_state.
type defectsRepoState struct {
	SchemaVersion int `json:"schema_version"`
	// StormPaused and StormPausedAt are the storm breaker's pause.
	StormPaused   bool      `json:"storm_paused"`
	StormPausedAt time.Time `json:"storm_paused_at,omitzero"`
	// Halted stops every autonomous action after a failed rollback.
	Halted     bool      `json:"halted"`
	HaltReason string    `json:"halt_reason,omitempty"`
	HaltedAt   time.Time `json:"halted_at,omitzero"`
	// Sightings are the recent firing fingerprints of the storm window.
	Sightings []defectsSighting `json:"sightings,omitempty"`
	// RevertRef is the revert poll's resume point.
	RevertRef string `json:"revert_ref,omitempty"`
	// Day and AutoDrains count today's (UTC) automatic drains.
	Day        string `json:"day,omitempty"`
	AutoDrains int    `json:"auto_drains"`
	// FixedAt records when each defect's fix bead closed.
	FixedAt map[string]time.Time `json:"fixed_at,omitempty"`
}

type defectsSighting struct {
	Fingerprint string    `json:"fingerprint"`
	At          time.Time `json:"at"`
}

// DefectsRepoStatus is a repository's breaker state as operators see it.
type DefectsRepoStatus struct {
	StormPaused   bool
	StormPausedAt time.Time
	Halted        bool
	HaltReason    string
	AutoDrains    int
}

// run is one locked operation on a repository: its target, store and state.
type defectsRun struct {
	f      *DefectsFlow
	env    Env
	t      DefectsTarget
	store  DefectsStore
	st     *defectsRepoState
	now    time.Time
	wakes  []WakeException
	policy config.SupervisorDefects
}

// Tick implements Flow.
func (f *DefectsFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	now := flowNow(env)
	targets, err := f.targets(ctx, env)
	if err != nil {
		return nil, err
	}
	var (
		wakes []WakeException
		errs  []error
	)
	for _, t := range targets {
		if !t.Policy.Enabled {
			continue
		}
		w, err := f.withRepo(ctx, env, t, now, func(r *defectsRun) error { return r.tick(ctx) })
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "defects: repo %s: %v", t.RepoID, err)
			errs = append(errs, fmt.Errorf("repo %s: %w", t.RepoID, err))
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

// IngestEvent records one normalized, sanitized lotan.defect.event/v1 for
// target and applies every breaker to it. The returned wakes are not yet
// normalized; the caller routes them.
func (f *DefectsFlow) IngestEvent(ctx context.Context, env Env, t DefectsTarget, ev defects.Event) (DefectsIngestResult, error) {
	if err := ev.Validate(); err != nil {
		return DefectsIngestResult{}, fmt.Errorf("defects: invalid event: %w", err)
	}
	var res DefectsIngestResult
	wakes, err := f.withRepo(ctx, env, t, flowNow(env), func(r *defectsRun) error {
		var err error
		res, err = r.ingest(ctx, ev)
		return err
	})
	res.Wakes = wakes
	return res, err
}

// Resume clears target's storm pause and failed-rollback halt: the
// operator's (RoleAdmin) explicit decision that autonomous drains may resume.
func (f *DefectsFlow) Resume(ctx context.Context, env Env, t DefectsTarget) error {
	_, err := f.withRepo(ctx, env, t, flowNow(env), func(r *defectsRun) error {
		r.st.StormPaused, r.st.StormPausedAt = false, time.Time{}
		r.st.Halted, r.st.HaltReason, r.st.HaltedAt = false, "", time.Time{}
		r.st.Sightings = nil
		return nil
	})
	return err
}

// Halt stops target's autonomous defect actions (drains and rollbacks) until
// Resume: a rollback that did not leave a verified runtime, reported by the
// deploy path that ran it rather than by this flow's own soak handling.
func (f *DefectsFlow) Halt(ctx context.Context, env Env, t DefectsTarget, reason string) error {
	_, err := f.withRepo(ctx, env, t, flowNow(env), func(r *defectsRun) error {
		r.st.Halted, r.st.HaltReason, r.st.HaltedAt = true, Scrub(reason, defectsTitleBytes), r.now
		return nil
	})
	return err
}

// Status reports target's breaker state.
func (f *DefectsFlow) Status(ctx context.Context, env Env, t DefectsTarget) (DefectsRepoStatus, error) {
	var out DefectsRepoStatus
	_, err := f.withRepo(ctx, env, t, flowNow(env), func(r *defectsRun) error {
		out = DefectsRepoStatus{
			StormPaused: r.st.StormPaused, StormPausedAt: r.st.StormPausedAt,
			Halted: r.st.Halted, HaltReason: r.st.HaltReason, AutoDrains: r.autoDrainsToday(),
		}
		return nil
	})
	return out, err
}

func flowNow(env Env) time.Time {
	if env.Now.IsZero() {
		return time.Now().UTC()
	}
	return env.Now.UTC()
}

func (f *DefectsFlow) targets(ctx context.Context, env Env) ([]DefectsTarget, error) {
	if f.Targets != nil {
		return f.Targets(ctx)
	}
	if env.RepoRoot == "" {
		return nil, nil
	}
	return []DefectsTarget{{RepoID: env.RepoRoot, RepoRoot: env.RepoRoot, Policy: env.Config.Defects}}, nil
}

// withRepo runs fn holding target's lock with its state loaded, then saves
// the state when fn changed it, even when fn failed part-way.
func (f *DefectsFlow) withRepo(ctx context.Context, env Env, t DefectsTarget, now time.Time, fn func(*defectsRun) error) ([]WakeException, error) {
	if t.RepoID == "" {
		return nil, errors.New("defects: target has no repo id")
	}
	store := t.Store
	if store == nil {
		store = f.Store
	}
	if store == nil {
		return nil, errors.New("defects: no defect store is configured")
	}
	unlock := f.lockKey(t.RepoID)
	defer unlock()
	st, err := loadDefectsState(ctx, store, t.RepoID, env)
	if err != nil {
		return nil, err
	}
	before, _ := json.Marshal(st)
	policy := t.Policy
	if !policy.Enabled {
		policy = env.Config.Defects
	}
	r := &defectsRun{f: f, env: env, t: t, store: store, st: st, now: now, policy: policy}
	runErr := fn(r)
	if after, _ := json.Marshal(st); string(after) != string(before) {
		if err := store.PutFlowState(ctx, hubstore.FlowState{
			FlowName: DefectsFlowName, StateKey: t.RepoID, SchemaVersion: defectsStateV,
			StateJSON: string(after), UpdatedAt: now,
		}); err != nil {
			return r.wakes, errors.Join(runErr, fmt.Errorf("defects: saving state: %w", err))
		}
	}
	return r.wakes, runErr
}

func (f *DefectsFlow) lockKey(key string) func() {
	f.keyMu.Lock()
	if f.keyLocks == nil {
		f.keyLocks = map[string]*sync.Mutex{}
	}
	mu, ok := f.keyLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		f.keyLocks[key] = mu
	}
	f.keyMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func loadDefectsState(ctx context.Context, store DefectsStore, repoID string, env Env) (*defectsRepoState, error) {
	st := &defectsRepoState{SchemaVersion: defectsStateV}
	fs, err := store.GetFlowState(ctx, DefectsFlowName, repoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("defects: loading state: %w", err)
	}
	if err := json.Unmarshal([]byte(fs.StateJSON), st); err != nil {
		logf(env, "defects: stored state for %s was corrupt; starting clean", repoID)
		return &defectsRepoState{SchemaVersion: defectsStateV}, nil
	}
	st.SchemaVersion = defectsStateV
	return st, nil
}

// ---- ingest ----

func (r *defectsRun) ingest(ctx context.Context, ev defects.Event) (DefectsIngestResult, error) {
	repo := r.t.RepoID
	fp := ev.Fingerprint
	firing := ev.State == defects.StateFiring

	// Breaker 3a: collapse an event inside an active soak onto the deploy's
	// single regression defect.
	var (
		soak    hubstore.DeploySoak
		decided defects.SoakDecision
	)
	if firing {
		s, ok, err := r.store.ActiveDeploySoak(ctx, repo)
		if err != nil {
			return DefectsIngestResult{}, fmt.Errorf("reading active soak: %w", err)
		}
		if ok {
			decided = defects.SoakCollapse(defects.SoakInput{
				Soak: soakWindow(s), EventAt: ev.OccurredAt, EventDeploySHA: ev.DeploySHA,
			})
			if decided.Correlated {
				soak = s
				fp = regressionFingerprint(s)
			}
		}
	}

	defectID := defectIDFor(repo, fp)
	payload, err := json.Marshal(ev)
	if err != nil {
		return DefectsIngestResult{}, fmt.Errorf("encoding event: %w", err)
	}
	// The event row is written first: a redelivered event_id fails here and
	// changes nothing else.
	if err := r.store.AppendDefectEvent(ctx, hubstore.DefectEvent{
		EventID: ev.EventID, DefectID: defectID, HubRepoID: repo, Source: ev.Source,
		SourceKind: string(ev.SourceKind), Fingerprint: fp, DeploySHA: ev.DeploySHA,
		SoakID: soak.SoakID, Severity: string(ev.Severity), OccurredAt: ev.OccurredAt,
		IngestedAt: r.now, PayloadJSON: string(payload),
	}); err != nil {
		return DefectsIngestResult{}, fmt.Errorf("recording event: %w", err)
	}

	d, isNew, err := r.loadDefect(ctx, fp)
	if err != nil {
		return DefectsIngestResult{}, err
	}
	if isNew {
		d = newDefectRecord(repo, defectID, fp, ev, r.now)
		if decided.Correlated {
			d.Title = "Deploy regression at " + soakSHA(soak.DeploySHA)
			d.Service = soak.Adapter
			d.DeploySHA = soak.DeploySHA
		}
	}
	res := DefectsIngestResult{DefectID: d.DefectID, Fingerprint: fp, Correlated: decided.Correlated}
	if !firing && isNew {
		// A resolution of a defect never seen firing records only its event:
		// persisting it would file and drain a fix for nothing.
		return res, nil
	}
	if !firing {
		d.LastSeenAt = r.now
		if d, err = r.store.UpsertDefect(ctx, d); err != nil {
			return res, fmt.Errorf("saving defect: %w", err)
		}
		res.Status, res.BeadID = d.Status, d.BeadID
		return res, nil
	}

	if !isNew {
		d.OccurrenceCount++
	}
	d.LastSeenAt = r.now
	if moreUrgent(string(ev.Severity), d.Severity) {
		d.Severity = string(ev.Severity)
	}
	if d.DeploySHA == "" {
		d.DeploySHA = ev.DeploySHA
	}
	if ev.SourceKind == defects.SourceGitRevert && d.OriginCommit == "" {
		// A revert names the commit that broke production: the origin.
		d.OriginCommit = ev.DeploySHA
	}
	if decided.Correlated {
		d.SoakID = soak.SoakID
	}
	if !isNew {
		r.applyRecurrence(ctx, &d, ev)
	}
	if d.BeadID == "" {
		if isNew {
			r.attribute(ctx, &d, &ev)
		} else {
			// A held defect firing again: its origin is the deploy it
			// first fired in, not this event's.
			r.reattribute(ctx, &d)
		}
	}

	r.recordSighting(fp)
	r.evaluateStorm()

	if decided.Correlated {
		if err := r.applySoakBreach(ctx, soak, decided); err != nil {
			return res, err
		}
	}

	if d.Status == string(defects.DefectOpen) && d.BeadID == "" {
		r.drain(ctx, &d, &ev, false)
	}
	saved, err := r.store.UpsertDefect(ctx, d)
	if err != nil {
		return res, fmt.Errorf("saving defect: %w", err)
	}
	res.Status, res.BeadID = saved.Status, saved.BeadID
	return res, nil
}

func (r *defectsRun) loadDefect(ctx context.Context, fp string) (hubstore.Defect, bool, error) {
	d, err := r.store.GetDefectByFingerprint(ctx, r.t.RepoID, fp)
	if errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.Defect{}, true, nil
	}
	if err != nil {
		return hubstore.Defect{}, false, fmt.Errorf("reading defect: %w", err)
	}
	return d, false, nil
}

func newDefectRecord(repo, id, fp string, ev defects.Event, now time.Time) hubstore.Defect {
	first := firstSeenOf(ev, now)
	return hubstore.Defect{
		DefectID: id, HubRepoID: repo, Fingerprint: fp, SourceKind: string(ev.SourceKind),
		Service: ev.Service, Severity: string(ev.Severity), Status: string(defects.DefectOpen),
		Title: ev.Title, OccurrenceCount: 1,
		FirstSeenAt: first, LastSeenAt: now,
	}
}

// firstSeenOf is when a defect first ingested at now with ev was first
// seen: the event's occurrence time, clamped to now.
func firstSeenOf(ev defects.Event, now time.Time) time.Time {
	first := ev.OccurredAt.UTC()
	if first.IsZero() || first.After(now) {
		first = now
	}
	return first
}

// applyRecurrence is Breaker 4 for a firing event on a known defect: a
// recurrence after the fix deployed (or past max_fix_attempts) marks it
// oscillating; one outside the recurrence window reopens it.
func (r *defectsRun) applyRecurrence(ctx context.Context, d *hubstore.Defect, ev defects.Event) {
	switch defects.DefectStatus(d.Status) {
	case defects.DefectSoaking, defects.DefectResolved:
	default:
		// open/remediating dedupe; fixed is not deployed yet; oscillating,
		// suppressed and unreproducible stay with the human.
		return
	}
	deployedAt := r.fixDeployedAt(ctx, *d)
	if !deployedAt.IsZero() && !ev.OccurredAt.After(deployedAt) {
		// A stale event (e.g. an Alertmanager repeat carrying its original
		// startsAt) predates the fix going live: it is not a recurrence.
		return
	}
	dec := defects.RecurrenceBreaker(defects.RecurrenceInput{
		FixDeployedAt:    deployedAt,
		FixAttempts:      d.FixAttempts,
		MaxFixAttempts:   r.policy.MaxFixAttempts,
		RecurrenceWindow: r.policy.RecurrenceWindowDuration(),
		EventAt:          ev.OccurredAt,
	})
	if dec.Oscillating {
		d.Status = string(defects.DefectOscillating)
		r.wake(WakeException{
			Kind: defects.WakeOscillation, Severity: WakeEscalate, Repo: r.t.RepoID, Target: d.Fingerprint,
			Summary: fmt.Sprintf("Defect %s recurred after its fix (%s); autonomous drains stopped, needs a human", d.DefectID, dec.Reason),
			Facts: map[string]any{
				"defect_id": d.DefectID, "fingerprint": d.Fingerprint, "bead": d.BeadID, "reason": dec.Reason,
				"fix_attempts": d.FixAttempts, "fix_deploy_sha": d.FixDeploySHA, "client": r.t.ClientID,
				"labels": []string{defects.LabelNeedsHuman}, "title": d.Title,
			},
		})
		return
	}
	d.Status = string(defects.DefectOpen)
	d.BeadID = ""
	d.ResolvedAt = nil
	d.RecurrenceCount++
}

// fixDeployedAt is when d's fix went live: the start of the soak that
// deployed fix_deploy_sha, else when it resolved.
func (r *defectsRun) fixDeployedAt(ctx context.Context, d hubstore.Defect) time.Time {
	if d.FixDeploySHA != "" {
		if soaks, err := r.store.ListDeploySoaks(ctx, r.t.RepoID, defectsSoakScan); err == nil {
			for _, s := range soaks {
				if s.DeploySHA == d.FixDeploySHA {
					return s.StartedAt
				}
			}
		}
	}
	if d.ResolvedAt != nil {
		return *d.ResolvedAt
	}
	if t, ok := r.st.FixedAt[d.DefectID]; ok {
		return t
	}
	return time.Time{}
}

func (r *defectsRun) recordSighting(fp string) {
	r.st.Sightings = append(r.st.Sightings, defectsSighting{Fingerprint: fp, At: r.now})
	r.pruneSightings()
}

func (r *defectsRun) pruneSightings() {
	window := r.policy.StormWindowDuration()
	if window <= 0 {
		window = defects.DefaultStormWindow
	}
	cut := r.now.Add(-window)
	r.st.Sightings = slices.DeleteFunc(r.st.Sightings, func(s defectsSighting) bool { return s.At.Before(cut) })
	if n := len(r.st.Sightings); n > defectsMaxSightings {
		r.st.Sightings = slices.Clone(r.st.Sightings[n-defectsMaxSightings:])
	}
	if len(r.st.Sightings) == 0 {
		r.st.Sightings = nil
	}
}

// evaluateStorm is Breaker 3b: enough distinct fingerprints inside the storm
// window pause new drains, once, until the cooldown or an operator resume.
func (r *defectsRun) evaluateStorm() {
	seen := make([]defects.Sighting, len(r.st.Sightings))
	for i, s := range r.st.Sightings {
		seen[i] = defects.Sighting{Fingerprint: s.Fingerprint, At: s.At}
	}
	dec := defects.StormBreaker(defects.StormInput{
		Now: r.now, Seen: seen,
		Window: r.policy.StormWindowDuration(), Threshold: r.policy.StormThreshold,
		Cooldown: r.policy.StormCooldownDuration(),
		Paused:   r.st.StormPaused, PausedAt: r.st.StormPausedAt,
	})
	switch {
	case dec.Tripped:
		r.st.StormPaused, r.st.StormPausedAt = true, r.now
		r.wake(WakeException{
			Kind: defects.WakeStormPaused, Severity: WakeEscalate, Repo: r.t.RepoID, Target: r.t.RepoID,
			Summary: fmt.Sprintf("%d distinct defects within %s: new defect drains are paused until the cooldown or an operator resume",
				dec.Distinct, r.policy.StormWindow),
			Facts:    map[string]any{"distinct": dec.Distinct, "cooldown": r.policy.StormCooldown, "client": r.t.ClientID},
			DedupKey: DefectsFlowName + "|" + defects.WakeStormPaused + "|" + r.t.RepoID + "|" + r.now.Format(time.RFC3339),
		})
	case dec.Resumed:
		r.st.StormPaused, r.st.StormPausedAt = false, time.Time{}
		logf(r.env, "defects: %s: storm cooldown elapsed; drains resume", r.t.RepoID)
	}
}

// applySoakBreach records the soak's new error count and, at the threshold,
// rolls the runtime back (Breaker 4b when that fails).
func (r *defectsRun) applySoakBreach(ctx context.Context, soak hubstore.DeploySoak, dec defects.SoakDecision) error {
	soak.ErrorCount = dec.ErrorCount
	trigger := dec.TriggerRollback && soak.Status == string(defects.SoakSoaking)
	if !trigger {
		return r.saveSoak(ctx, soak)
	}
	reason := fmt.Sprintf("soak error threshold reached (%d/%d)", soak.ErrorCount, max(soak.ErrorThreshold, 1))
	facts := map[string]any{
		"soak_id": soak.SoakID, "deploy_sha": soak.DeploySHA, "previous_sha": soak.PreviousSHA,
		"adapter": soak.Adapter, "error_count": soak.ErrorCount, "client": r.t.ClientID,
	}
	if r.f.Rollback == nil || r.st.Halted {
		r.wake(WakeException{
			Kind: WakeDefectSoakBreach, Severity: WakeEscalate, Repo: r.t.RepoID, Target: soak.SoakID,
			Summary: "Deploy " + soakSHA(soak.DeploySHA) + " breached its soak; no automatic rollback is available, roll the runtime back to " + soakSHA(soak.PreviousSHA),
			Facts:   facts,
		})
		soak.RollbackReason = reason
		return r.saveSoak(ctx, soak)
	}
	outcome, err := r.f.Rollback.RollbackSoak(ctx, r.t, soak, reason)
	if err != nil {
		logf(r.env, "defects: %s: rollback of %s: %v", r.t.RepoID, soak.SoakID, err)
		outcome = defects.RollbackOutcome{}
	}
	verdict := defects.FailedRollbackBreaker(outcome)
	completed := r.now
	soak.Status, soak.CompletedAt, soak.RollbackReason = string(verdict.SoakStatus), &completed, reason
	if verdict.Failed {
		r.st.Halted, r.st.HaltReason, r.st.HaltedAt = true, "rollback of "+soak.SoakID+" failed", r.now
		r.wake(WakeException{
			Kind: verdict.Wake, Severity: WakeEscalate, Repo: r.t.RepoID, Target: soak.SoakID,
			Summary: "Rollback of deploy " + soakSHA(soak.DeploySHA) + " failed; holds stay set and autonomous defect actions are halted",
			Facts:   facts,
		})
	} else {
		r.wake(WakeException{
			Kind: WakeDefectSoakRolledBack, Severity: WakeEscalate, Repo: r.t.RepoID, Target: soak.SoakID,
			Summary: "Deploy " + soakSHA(soak.DeploySHA) + " breached its soak and the runtime was rolled back to " + soakSHA(soak.PreviousSHA) + "; a forward-fix defect bead follows",
			Facts:   facts,
		})
	}
	return r.saveSoak(ctx, soak)
}

func (r *defectsRun) saveSoak(ctx context.Context, s hubstore.DeploySoak) error {
	if err := r.store.UpsertDeploySoak(ctx, s); err != nil {
		return fmt.Errorf("saving soak %s: %w", s.SoakID, err)
	}
	return nil
}

// ---- drain ----

// drain files the forward-fix bead of an open defect unless a breaker holds
// it (halt, storm pause, caps), then admits, offers or only files it per the
// drain mode. ev is the defect's latest event, for the evidence bundle. held
// marks a defect a breaker held back earlier: its still unset attribution is
// retried (reattribute) against the deploy context it first fired in.
func (r *defectsRun) drain(ctx context.Context, d *hubstore.Defect, ev *defects.Event, held bool) {
	if r.st.Halted || r.st.StormPaused {
		return
	}
	open, err := r.store.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: r.t.RepoID, Status: string(defects.DefectRemediating)})
	if err != nil {
		logf(r.env, "defects: %s: counting open defects: %v", r.t.RepoID, err)
		return
	}
	caps := defects.RepoCaps(defects.CapsInput{
		OpenDefects: len(open), DailyAutoPRs: r.autoDrainsToday(),
		MaxOpenDefects: r.policy.MaxOpenDefectsPerRepo, MaxDailyAutoPRs: r.policy.MaxDailyAutoPRsPerRepo,
	})
	if !caps.Allowed {
		r.wake(WakeException{
			Kind: defects.ReasonCapReached, Severity: WakeEscalate, Repo: r.t.RepoID, Target: r.t.RepoID + "|" + caps.Cap,
			Summary: "Defect auto-drain suppressed: the " + caps.Cap + " cap is reached",
			Facts:   map[string]any{"cap": caps.Cap, "open_defects": len(open), "auto_drains_today": r.autoDrainsToday(), "client": r.t.ClientID},
		})
		return
	}
	if r.f.Beads == nil {
		r.wake(WakeException{
			Kind: WakeDefectUnfiled, Severity: WakeActionable, Repo: r.t.RepoID, Target: d.DefectID,
			Summary: "Defect " + d.DefectID + " needs a forward-fix bead and no bead filer is wired",
			Facts:   map[string]any{"defect_id": d.DefectID, "fingerprint": d.Fingerprint, "severity": d.Severity, "title": d.Title},
		})
		return
	}
	if held {
		r.reattribute(ctx, d)
	}
	spec, err := r.beadSpec(*d, ev)
	if err != nil {
		logf(r.env, "defects: %s: building bead for %s: %v", r.t.RepoID, d.DefectID, err)
		return
	}
	id, err := r.f.Beads.FileDefectBead(ctx, r.t, spec)
	if err != nil {
		logf(r.env, "defects: %s: filing bead for %s: %v", r.t.RepoID, d.DefectID, err)
		r.wake(WakeException{
			Kind: WakeDefectUnfiled, Severity: WakeActionable, Repo: r.t.RepoID, Target: d.DefectID,
			Summary: "Filing the forward-fix bead of defect " + d.DefectID + " failed",
			Facts:   map[string]any{"defect_id": d.DefectID, "fingerprint": d.Fingerprint, "severity": d.Severity},
		})
		return
	}
	d.BeadID = id
	d.Status = string(defects.DefectRemediating)
	d.FixAttempts++

	switch r.drainMode(*d) {
	case config.AlertDrainAuto:
		if r.env.Relay == nil {
			logf(r.env, "defects: %s: no relay; %s filed but not admitted", r.t.RepoID, id)
			return
		}
		reason := Scrub("defects: forward fix of "+d.DefectID, 256)
		if err := r.env.Relay.DrainAdd(ctx, r.t.ClientID, id, reason); err != nil {
			logf(r.env, "defects: %s: admitting %s: %v", r.t.RepoID, id, err)
			return
		}
		r.countAutoDrain()
	case config.AlertDrainAsk:
		r.wake(WakeException{
			Kind: WakeDefectDrainAsk, Severity: WakeApproval, Repo: r.t.RepoID, Target: id,
			Summary: "Defect bead " + id + " (" + d.Severity + ") is filed; ask the operator whether to drain it",
			Facts:   map[string]any{"bead": id, "defect_id": d.DefectID, "severity": d.Severity, "title": d.Title, "client": r.t.ClientID},
		})
	}
}

func (r *defectsRun) drainMode(d hubstore.Defect) string {
	mode := r.policy.DrainMode
	if mode == "" {
		mode = config.AlertDrainAuto
	}
	if p := r.policy.MaxDrainPriority; p != nil && severityPriority(d.Severity) > *p {
		return config.AlertDrainBeadOnly
	}
	return mode
}

func (r *defectsRun) autoDrainsToday() int {
	if r.st.Day != r.now.Format(time.DateOnly) {
		return 0
	}
	return r.st.AutoDrains
}

func (r *defectsRun) countAutoDrain() {
	day := r.now.Format(time.DateOnly)
	if r.st.Day != day {
		r.st.Day, r.st.AutoDrains = day, 0
	}
	r.st.AutoDrains++
}

// beadSpec is the repro-first forward-fix bead of d: the sanitized evidence
// inside <untrusted-flow-data>, the defect labels, and the caused-by edge and
// metadata.defect_origin when the origin is attributed.
func (r *defectsRun) beadSpec(d hubstore.Defect, ev *defects.Event) (DefectBeadSpec, error) {
	origin := defects.Origin{
		Schema: defects.OriginSchema, OriginEpic: d.OriginEpic, OriginBead: d.OriginBead,
		OriginCommit: d.OriginCommit, OriginConfidence: defects.Confidence(d.OriginConfidence),
	}
	event := defects.Event{
		Fingerprint: d.Fingerprint, SourceKind: defects.SourceKind(d.SourceKind), Severity: defects.Severity(d.Severity),
		Title: d.Title, Service: d.Service, DeploySHA: d.DeploySHA,
	}
	if ev != nil {
		event = *ev
		event.Fingerprint, event.Title = d.Fingerprint, d.Title
		event.Service, event.DeploySHA = cmp.Or(event.Service, d.Service), cmp.Or(event.DeploySHA, d.DeploySHA)
	}
	evidence, err := defects.NewEvidence(defects.EvidenceInput{
		DefectID: d.DefectID, SoakID: d.SoakID, Origin: origin, Event: event,
		OccurrenceCount: d.OccurrenceCount, FirstSeenAt: d.FirstSeenAt, LastSeenAt: d.LastSeenAt,
	}).Format()
	if err != nil {
		return DefectBeadSpec{}, err
	}
	labels := []string{defects.LabelDefect, defects.LabelReproRequired, defects.FingerprintLabel(d.Fingerprint)}
	meta := map[string]any{"defect_id": d.DefectID, "fingerprint": d.Fingerprint, "hub_repo_id": d.HubRepoID}
	var causedBy []string
	if origin.Validate() == nil {
		meta[defects.OriginMetadataKey] = origin
		labels = append(labels, origin.Labels()...)
		causedBy = OriginCausedBy(origin)
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return DefectBeadSpec{}, err
	}
	return DefectBeadSpec{
		Title:       Scrub("defect: "+d.Title, defectsTitleBytes),
		Description: evidence,
		Type:        "bug",
		Priority:    severityPriority(d.Severity),
		Labels:      labels,
		CausedBy:    causedBy,
		Metadata:    raw,
	}, nil
}

// OriginCausedBy is the caused-by target of an attributed origin: its epic,
// else the originating bead itself; none for the legacy fallback.
func OriginCausedBy(o defects.Origin) []string {
	if o.OriginConfidence == defects.ConfidenceLegacy {
		return nil
	}
	for _, id := range []string{o.OriginEpic, o.OriginBead} {
		if beads.ValidID(id) {
			return []string{id}
		}
	}
	return nil
}

// attribute correlates a new, unattributed defect at ingest with its
// originating epic from the deploy it fired against: the commit an inbound
// revert named or the defect's deploy_sha, the soak it collapsed onto, the
// repository's currently running deploy (active soaking/verifying soak or
// latest healthy soak), and the event's release_version or stack frames;
// when none yields a commit, repository default-branch HEAD supplies only
// origin_commit for the legacy-unattributed fallback (never epic/bead
// attribution). An epic or bead the tracker confirms makes the origin
// "correlated"; a resolved commit that maps to none falls back to
// origin_commit plus legacy-unattributed. A failed lookup (the soak list
// included) is logged and leaves attribution unset for a later pass
// (reattribute) rather than applying legacy-unattributed or the HEAD
// fallback, and never stops the defect being filed. An unreadable soak list
// skips correlation entirely: without the soak's deploy bead, a
// lower-priority source (a merge-commit subject, a release, a stack frame, or
// HEAD) may name the wrong origin, and an attributed defect is never
// re-attributed.
func (r *defectsRun) attribute(ctx context.Context, d *hubstore.Defect, ev *defects.Event) {
	r.attributeIn(ctx, d, originContext{commit: cmp.Or(d.OriginCommit, d.DeploySHA), soakID: d.SoakID, ev: ev})
}

// originContext is the deploy context a defect is attributed against.
type originContext struct {
	// commit is the deploy (or reverted) commit the event named.
	commit string
	// soakID is the soak the event collapsed onto.
	soakID string
	// ev supplies the release_version and stack frames.
	ev *defects.Event
	// firstSeen, set on a later pass, is when the defect first fired: a
	// defect naming no deploy takes the deploy running then, not now, and
	// the HEAD fallback never applies.
	firstSeen time.Time
	// noStackFrames drops the stack-frame lookup: a defect whose fix bead
	// is filed may have its file history name the fix.
	noStackFrames bool
}

// attributeIn is attribute against oc. A soak oc names (by ID or deploy
// commit) supplies its deploy bead whenever it started; only the
// running-deploy guess of a defect naming neither is tied to a time.
func (r *defectsRun) attributeIn(ctx context.Context, d *hubstore.Defect, oc originContext) {
	if d.OriginEpic != "" || d.OriginBead != "" || d.OriginConfidence != "" {
		return
	}
	later := !oc.firstSeen.IsZero()
	q := DeployOriginQuery{DeploySHA: oc.commit, NoHeadFallback: later}
	if oc.ev != nil {
		q.ReleaseVersion = oc.ev.ReleaseVersion
		if !oc.noStackFrames {
			q.StackFrames = stackFramesOf(*oc.ev)
		}
	}
	soaks, err := r.store.ListDeploySoaks(ctx, r.t.RepoID, defectsSoakScan)
	if err != nil {
		logf(r.env, "defects: %s: reading soaks for %s: %v", r.t.RepoID, d.DefectID, err)
		return
	}
	if oc.commit != "" || oc.soakID != "" {
		matched := false
		for _, s := range soaks {
			if (oc.soakID != "" && s.SoakID == oc.soakID) || (oc.soakID == "" && sameCommit(s.DeploySHA, oc.commit)) {
				q.DeployBeadID = s.DeployBeadID
				if q.DeploySHA == "" {
					q.DeploySHA = s.DeploySHA
				}
				matched = true
				break
			}
		}
		if later && oc.soakID != "" && !matched {
			// The soak it collapsed onto is no longer listed: its deploy is unknown.
			return
		}
	} else {
		running, ok := runningDeploySoak(soaks)
		if later {
			running, ok = runningDeploySoakAt(soaksStartedBy(soaks, oc.firstSeen))
		}
		if ok {
			q.DeployBeadID = running.DeployBeadID
			q.DeploySHA = running.DeploySHA
		}
	}
	noContext := q.DeploySHA == "" && q.DeployBeadID == "" && q.ReleaseVersion == "" && len(q.StackFrames) == 0
	if noContext && (later || r.f.Origins == nil) {
		return
	}
	var (
		origin    DeployOrigin
		lookupErr error
	)
	if r.f.Origins != nil {
		o, err := r.f.Origins.DeployOrigin(ctx, r.t, q)
		if err != nil {
			lookupErr = err
			logf(r.env, "defects: %s: correlating the origin of %s: %v", r.t.RepoID, d.DefectID, err)
		}
		if o.Found() && (o.Epic == "" || beads.ValidID(o.Epic)) && (o.Bead == "" || beads.ValidID(o.Bead)) {
			origin = o
		} else if ValidDeploySHA(o.Commit) {
			origin.Commit = o.Commit
		}
	}
	resolvedCommit := cmp.Or(origin.Commit, q.DeploySHA)
	switch {
	case origin.Found():
		d.OriginEpic, d.OriginBead = origin.Epic, origin.Bead
		d.OriginCommit = cmp.Or(d.OriginCommit, resolvedCommit)
		d.OriginConfidence = string(defects.ConfidenceCorrelated)
	case lookupErr != nil:
		// Do not label legacy-unattributed when the origin lookup errored:
		// keep filing the bead and leave attribution for a later pass.
	case resolvedCommit != "":
		d.OriginCommit = cmp.Or(d.OriginCommit, resolvedCommit)
		d.OriginConfidence = string(defects.ConfidenceLegacy)
	}
}

// runningDeploySoak returns the repository's currently running deploy from
// newest-first soaks: an active soaking/verifying soak, else the latest
// healthy soak.
func runningDeploySoak(soaks []hubstore.DeploySoak) (hubstore.DeploySoak, bool) {
	for _, s := range soaks {
		if s.Status == string(defects.SoakSoaking) || s.Status == string(defects.SoakVerifying) {
			return s, true
		}
	}
	for _, s := range soaks {
		if s.Status == string(defects.SoakHealthy) {
			return s, true
		}
	}
	return hubstore.DeploySoak{}, false
}

// soaksStartedBy keeps the newest-first soaks started at or before t.
func soaksStartedBy(soaks []hubstore.DeploySoak, t time.Time) []hubstore.DeploySoak {
	var out []hubstore.DeploySoak
	for _, s := range soaks {
		if !s.StartedAt.After(t) {
			out = append(out, s)
		}
	}
	return out
}

// runningDeploySoakAt returns the deploy that was running when the newest of
// newest-first soaks (all started by then) was current: that soak, unless it
// was since rolled back, which leaves the running deploy unknown.
func runningDeploySoakAt(soaks []hubstore.DeploySoak) (hubstore.DeploySoak, bool) {
	if len(soaks) == 0 {
		return hubstore.DeploySoak{}, false
	}
	switch defects.SoakStatus(soaks[0].Status) {
	case defects.SoakSoaking, defects.SoakVerifying, defects.SoakHealthy:
		return soaks[0], true
	}
	return hubstore.DeploySoak{}, false
}

func stackFramesOf(ev defects.Event) []string {
	var out []string
	if ev.TopFrame != "" {
		out = append(out, ev.TopFrame)
	}
	for _, f := range ev.StackTrace {
		if f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// ---- tick ----

func (r *defectsRun) tick(ctx context.Context) error {
	if r.st.StormPaused {
		r.evaluateStorm()
	}
	r.pruneSightings()
	if days := r.policy.RetentionDays; days > 0 {
		if _, err := r.store.PruneDefects(ctx, r.t.RepoID, r.now.AddDate(0, 0, -days)); err != nil {
			logf(r.env, "defects: %s: pruning: %v", r.t.RepoID, err)
		}
	}
	soaks, err := r.promoteSoaks(ctx)
	if err != nil {
		return err
	}
	if err := r.advanceFixes(ctx, soaks); err != nil {
		return err
	}
	if err := r.pollReverts(ctx); err != nil {
		logf(r.env, "defects: %s: revert poll: %v", r.t.RepoID, err)
	}
	return r.drainPending(ctx)
}

// promoteSoaks marks an expired soaking deploy healthy and returns the
// repository's recent soaks.
func (r *defectsRun) promoteSoaks(ctx context.Context) ([]hubstore.DeploySoak, error) {
	soaks, err := r.store.ListDeploySoaks(ctx, r.t.RepoID, defectsSoakScan)
	if err != nil {
		return nil, fmt.Errorf("listing soaks: %w", err)
	}
	for i, s := range soaks {
		if s.Status != string(defects.SoakSoaking) || s.SoakEndsAt.IsZero() || !r.now.After(s.SoakEndsAt) {
			continue
		}
		completed := r.now
		s.Status, s.CompletedAt = string(defects.SoakHealthy), &completed
		if err := r.saveSoak(ctx, s); err != nil {
			return nil, err
		}
		soaks[i] = s
	}
	return soaks, nil
}

// advanceFixes moves remediating defects whose bead closed to fixed, fixed
// ones onto the deploy that shipped them, and soaking ones to resolved once
// that deploy's soak is healthy, waking the LLM for the escape retro.
func (r *defectsRun) advanceFixes(ctx context.Context, soaks []hubstore.DeploySoak) error {
	var errs []error
	stillFixed := map[string]bool{}
	for _, status := range []defects.DefectStatus{defects.DefectRemediating, defects.DefectFixed, defects.DefectSoaking} {
		list, err := r.store.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: r.t.RepoID, Status: string(status)})
		if err != nil {
			return fmt.Errorf("listing %s defects: %w", status, err)
		}
		for _, d := range list {
			attributed := r.reattribute(ctx, &d)
			// advance leaves d untouched when it errors, so a recovered
			// attribution is still saved.
			changed, err := r.advance(ctx, &d, soaks)
			if err != nil {
				errs = append(errs, fmt.Errorf("defect %s: %w", d.DefectID, err))
			}
			if changed || attributed {
				if _, err := r.store.UpsertDefect(ctx, d); err != nil {
					errs = append(errs, fmt.Errorf("saving defect %s: %w", d.DefectID, err))
				}
			}
			stillFixed[d.DefectID] = d.Status == string(defects.DefectFixed)
		}
	}
	for id := range r.st.FixedAt {
		if !stillFixed[id] {
			delete(r.st.FixedAt, id)
		}
	}
	if len(r.st.FixedAt) == 0 {
		r.st.FixedAt = nil
	}
	return errors.Join(errs...)
}

func (r *defectsRun) advance(ctx context.Context, d *hubstore.Defect, soaks []hubstore.DeploySoak) (bool, error) {
	switch defects.DefectStatus(d.Status) {
	case defects.DefectRemediating:
		if r.f.Beads == nil || d.BeadID == "" {
			return false, nil
		}
		closed, err := r.f.Beads.DefectBeadClosed(ctx, r.t, d.BeadID)
		if err != nil || !closed {
			return false, err
		}
		d.Status = string(defects.DefectFixed)
		r.markFixed(d.DefectID)
		return true, nil
	case defects.DefectFixed:
		fixedAt := r.st.FixedAt[d.DefectID]
		if fixedAt.IsZero() {
			// Lost fix time: only a deploy from now on can ship the fix, so
			// an older healthy soak never resolves it.
			fixedAt = r.now
			r.markFixed(d.DefectID)
		}
		if len(soaks) == 0 {
			// No deploy pipeline reports soaks for this repository: the
			// merged fix is the last signal there will be.
			r.resolve(d)
			return true, nil
		}
		// The newest deploy started after the fix merged ships it.
		for _, s := range soaks {
			if s.StartedAt.Before(fixedAt) {
				continue
			}
			switch defects.SoakStatus(s.Status) {
			case defects.SoakVerifying, defects.SoakSoaking:
				d.Status, d.FixDeploySHA, d.SoakID = string(defects.DefectSoaking), s.DeploySHA, s.SoakID
				return true, nil
			case defects.SoakHealthy:
				d.FixDeploySHA, d.SoakID = s.DeploySHA, s.SoakID
				r.resolve(d)
				return true, nil
			}
		}
		return false, nil
	case defects.DefectSoaking:
		for _, s := range soaks {
			if s.SoakID != d.SoakID {
				continue
			}
			switch defects.SoakStatus(s.Status) {
			case defects.SoakHealthy:
				r.resolve(d)
				return true, nil
			case defects.SoakRolledBack, defects.SoakRollbackFailed:
				// The deploy carrying the fix is gone: the fix is merged
				// but not live, and only a later deploy can ship it.
				d.Status, d.FixDeploySHA, d.SoakID = string(defects.DefectFixed), "", ""
				r.markFixed(d.DefectID)
				return true, nil
			}
		}
	}
	return false, nil
}

// reattribute retries, on a later pass, the attribution a failed or held
// ingest left unset, so the bead and the escape retro see its origin. It uses
// only the context the defect first fired in (firstFiredContext), never the
// current deploy or fields filled in after filing, and leaves attribution
// unset when that context cannot be established. It reports whether the
// attribution changed.
func (r *defectsRun) reattribute(ctx context.Context, d *hubstore.Defect) bool {
	if d.OriginEpic != "" || d.OriginBead != "" || d.OriginConfidence != "" {
		return false
	}
	oc, ok := r.firstFiredContext(ctx, *d)
	if !ok {
		return false
	}
	if d.Status != string(defects.DefectOpen) {
		// Stack frames resolve to the latest commit touching the file now,
		// which once a fix bead is out may be the fix itself.
		oc.noStackFrames = true
	}
	before := *d
	r.attributeIn(ctx, d, oc)
	if d.OriginConfidence == "" {
		return false
	}
	if d.BeadID != "" && !r.annotateFiledBead(ctx, *d) {
		// Retry the whole attribution next pass rather than record an
		// origin the bead does not carry.
		d.OriginEpic, d.OriginBead = before.OriginEpic, before.OriginBead
		d.OriginCommit, d.OriginConfidence = before.OriginCommit, before.OriginConfidence
		return false
	}
	return true
}

// annotateFiledBead records d's newly attributed origin on its already-filed
// bead (caused-by, metadata.defect_origin, legacy-unattributed), as filing
// does. It reports false when the bead could not be updated.
func (r *defectsRun) annotateFiledBead(ctx context.Context, d hubstore.Defect) bool {
	origin := defects.Origin{
		Schema: defects.OriginSchema, OriginEpic: d.OriginEpic, OriginBead: d.OriginBead,
		OriginCommit: d.OriginCommit, OriginConfidence: defects.Confidence(d.OriginConfidence),
	}
	if origin.Validate() != nil {
		// Filing would not have recorded it either.
		return true
	}
	if r.f.Beads == nil {
		return false
	}
	if err := r.f.Beads.AnnotateDefectOrigin(ctx, r.t, d.BeadID, origin); err != nil {
		logf(r.env, "defects: %s: recording the origin of %s on %s: %v", r.t.RepoID, d.DefectID, d.BeadID, err)
		return false
	}
	return true
}

// firstFiredContext is the deploy context of d's first firing event row: its
// deploy_sha, soak_id, release_version and stack frames, as of d.FirstSeenAt.
// The row is the oldest firing one whose occurrence time is d.FirstSeenAt;
// none (pruned, unreadable) leaves the context unknown.
func (r *defectsRun) firstFiredContext(ctx context.Context, d hubstore.Defect) (originContext, bool) {
	if d.FirstSeenAt.IsZero() {
		return originContext{}, false
	}
	rows, err := r.store.ListDefectEvents(ctx, d.DefectID, 0)
	if err != nil {
		logf(r.env, "defects: %s: reading events of %s: %v", r.t.RepoID, d.DefectID, err)
		return originContext{}, false
	}
	for _, row := range slices.Backward(rows) { // oldest first
		var ev defects.Event
		if json.Unmarshal([]byte(row.PayloadJSON), &ev) != nil {
			continue
		}
		if ev.State != defects.StateFiring || !firstSeenOf(ev, row.IngestedAt).Equal(d.FirstSeenAt) {
			continue
		}
		return originContext{commit: row.DeploySHA, soakID: row.SoakID, ev: &ev, firstSeen: d.FirstSeenAt}, true
	}
	return originContext{}, false
}

// markFixed records now as when defect id's fix became eligible to ship: a
// deploy started before it never carries the fix.
func (r *defectsRun) markFixed(id string) {
	if r.st.FixedAt == nil {
		r.st.FixedAt = map[string]time.Time{}
	}
	r.st.FixedAt[id] = r.now
}

// resolve marks d resolved and wakes the LLM for its escape retro.
func (r *defectsRun) resolve(d *hubstore.Defect) {
	resolved := r.now
	d.Status, d.ResolvedAt = string(defects.DefectResolved), &resolved
	r.wake(WakeException{
		Kind: defects.WakeRetroDue, Severity: WakeActionable, Repo: r.t.RepoID, Target: d.DefectID,
		Summary: "Escaped defect " + d.DefectID + " is fixed and its deploy is healthy; run the read-only escape retro",
		Facts: map[string]any{
			"defect_id": d.DefectID, "fingerprint": d.Fingerprint, "bead": d.BeadID, "severity": d.Severity,
			"title": d.Title, "source_kind": d.SourceKind, "fix_deploy_sha": d.FixDeploySHA,
			"origin_epic": d.OriginEpic, "origin_bead": d.OriginBead, "origin_commit": d.OriginCommit,
			"origin_confidence": d.OriginConfidence, "escape_class": d.EscapeClass,
			"fix_attempts": d.FixAttempts, "client": r.t.ClientID,
		},
	})
}

// pollReverts ingests the inbound git reverts committed since the last poll.
// The first poll only records where to start.
func (r *defectsRun) pollReverts(ctx context.Context) error {
	if !r.policy.InboundRevertPoll || r.f.Reverts == nil || r.t.RepoRoot == "" {
		return nil
	}
	events, ref, err := r.f.Reverts.RevertEvents(ctx, r.t, r.st.RevertRef)
	errs := []error{err}
	for _, ev := range events {
		if err := ev.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := r.ingest(ctx, ev); err != nil {
			errs = append(errs, err)
		}
	}
	// A source that lost the old ref still reports where to resume.
	if ref != "" {
		r.st.RevertRef = ref
	}
	return errors.Join(errs...)
}

// drainPending files beads for open defects a breaker held back earlier,
// most urgent first.
func (r *defectsRun) drainPending(ctx context.Context) error {
	if r.st.Halted || r.st.StormPaused {
		return nil
	}
	pending, err := r.store.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: r.t.RepoID, Status: string(defects.DefectOpen), Limit: defectsDrainScan})
	if err != nil {
		return fmt.Errorf("listing open defects: %w", err)
	}
	pending = slices.DeleteFunc(pending, func(d hubstore.Defect) bool { return d.BeadID != "" })
	slices.SortStableFunc(pending, func(a, b hubstore.Defect) int {
		return cmp.Or(cmp.Compare(severityPriority(a.Severity), severityPriority(b.Severity)), a.FirstSeenAt.Compare(b.FirstSeenAt))
	})
	var errs []error
	for _, d := range pending {
		ev := r.latestEvent(ctx, d.DefectID)
		before := len(r.wakes)
		r.drain(ctx, &d, ev, true)
		if d.BeadID == "" {
			if len(r.wakes) > before && r.wakes[len(r.wakes)-1].Kind == defects.ReasonCapReached {
				break // one cap wake per tick; the rest wait on the same cap
			}
			continue
		}
		if _, err := r.store.UpsertDefect(ctx, d); err != nil {
			errs = append(errs, fmt.Errorf("saving defect %s: %w", d.DefectID, err))
		}
	}
	return errors.Join(errs...)
}

func (r *defectsRun) latestEvent(ctx context.Context, defectID string) *defects.Event {
	rows, err := r.store.ListDefectEvents(ctx, defectID, 1)
	if err != nil || len(rows) == 0 {
		return nil
	}
	var ev defects.Event
	if json.Unmarshal([]byte(rows[0].PayloadJSON), &ev) != nil {
		return nil
	}
	return &ev
}

func (r *defectsRun) wake(w WakeException) { r.wakes = append(r.wakes, w) }

// ---- helpers ----

func soakWindow(s hubstore.DeploySoak) defects.SoakWindow {
	return defects.SoakWindow{
		SoakID: s.SoakID, DeploySHA: s.DeploySHA, Status: defects.SoakStatus(s.Status),
		ErrorCount: s.ErrorCount, ErrorThreshold: s.ErrorThreshold, StartedAt: s.StartedAt, EndsAt: s.SoakEndsAt,
	}
}

// regressionFingerprint is the one defect every alert inside a soak
// collapses onto.
func regressionFingerprint(s hubstore.DeploySoak) string {
	sum := sha256.Sum256([]byte("deploy-regression\x00" + s.SoakID + "\x00" + s.DeploySHA))
	return hex.EncodeToString(sum[:])[:16]
}

// DefectID is the id of the defect with fingerprint fp in repository repo, for
// a caller that files a defect row itself (the retro's latent siblings).
func DefectID(repo, fp string) string { return defectIDFor(repo, fp) }

func defectIDFor(repo, fp string) string {
	sum := sha256.Sum256([]byte(repo + "\x00" + fp))
	return "def-" + hex.EncodeToString(sum[:])[:16]
}

// soakSHA is a short SHA for wake text; "(unknown)" when empty.
func soakSHA(s string) string {
	if s == "" {
		return "(unknown)"
	}
	return shortSHA(s)
}

// severityPriority maps p0..p4 to bead priorities 0..4; unknown is 2.
func severityPriority(s string) int {
	if len(s) == 2 && s[0] == 'p' && s[1] >= '0' && s[1] <= '4' {
		return int(s[1] - '0')
	}
	return 2
}

func moreUrgent(a, b string) bool { return severityPriority(a) < severityPriority(b) }
