package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ReleaseRun state values allowed in hub_release_runs.state (design §3, §9).
const (
	ReleaseRunPreparing         = "preparing"
	ReleaseRunMerging           = "merging"
	ReleaseRunQualifying        = "qualifying"
	ReleaseRunAwaitingPromotion = "awaiting_promotion"
	ReleaseRunReleasing         = "releasing"
	ReleaseRunRollingOut        = "rolling_out"
	ReleaseRunSoaking           = "soaking"
	ReleaseRunUpdatingFleet     = "updating_fleet"
	ReleaseRunReleased          = "released"
	ReleaseRunRollingBack       = "rolling_back"
	ReleaseRunFixing            = "fixing"
	ReleaseRunRetrying          = "retrying"
	ReleaseRunNeedsHuman        = "needs_human"
	ReleaseRunCancelled         = "cancelled"
)

// RenovateHoldReleaseRunStates returns every non-terminal post-merge release
// run state during which Renovate merges must be held (rollout, soak, fleet
// update, rollback, or an escalated/retrying/fixing run).
func RenovateHoldReleaseRunStates() []string {
	return []string{
		ReleaseRunRollingOut,
		ReleaseRunSoaking,
		ReleaseRunUpdatingFleet,
		ReleaseRunRollingBack,
		ReleaseRunNeedsHuman,
		ReleaseRunFixing,
		ReleaseRunRetrying,
	}
}

// ReleaseRunHoldsRenovate reports whether a release run in state must hold
// Renovate merges. Pre-rollout and terminal states return false; every
// non-terminal post-merge state (and any unknown state, failing closed)
// returns true.
func ReleaseRunHoldsRenovate(state string) bool {
	switch state {
	case "", ReleaseRunPreparing, ReleaseRunMerging, ReleaseRunQualifying,
		ReleaseRunAwaitingPromotion, ReleaseRunReleasing,
		ReleaseRunReleased, ReleaseRunCancelled:
		return false
	default:
		return true
	}
}

// ReleaseStep status values allowed in hub_release_steps.status (design §3, §6).
const (
	ReleaseStepPending    = "pending"
	ReleaseStepDispatched = "dispatched"
	ReleaseStepRunning    = "running"
	ReleaseStepWaiting    = "waiting"
	ReleaseStepSucceeded  = "succeeded"
	ReleaseStepFailed     = "failed"
	ReleaseStepSkipped    = "skipped"
	ReleaseStepCancelled  = "cancelled"
)

// DefaultReleaseStepLockTTL is the default duration a step row lock is held
// before another server instance may take it over during a rolling update
// (design §12).
const DefaultReleaseStepLockTTL = 2 * time.Minute

// Typed errors returned by ReleaseRunStore methods.
var (
	// ErrReleaseRunExists is returned by CreateReleaseRun when a run with the
	// same run_id already exists, and by CreateReleaseRunForPlan when the
	// plan already has a live run.
	ErrReleaseRunExists = errors.New("hubstore: release run already exists")
	// ErrReleaseRunConflict is returned by UpdateReleaseRunIfState when the
	// stored run's current state or updated_at does not match the expected
	// one.
	ErrReleaseRunConflict = errors.New("hubstore: release run state conflict")
	// ErrReleaseStepExists is returned by CreateReleaseStep when a step with
	// the same step_id or (run_id, attempt, seq) already exists.
	ErrReleaseStepExists = errors.New("hubstore: release step already exists")
	// ErrReleaseStepLocked is returned by AcquireReleaseStepLock,
	// RenewReleaseStepLock, or ReleaseReleaseStepLock when another instance
	// holds an unexpired lock on the step (or the caller does not hold it).
	ErrReleaseStepLocked = errors.New("hubstore: release step lock held by another instance")
	// ErrReleaseStepConflict is returned by TransitionReleaseStepStatus when
	// the stored step's status does not match expectedStatus.
	ErrReleaseStepConflict = errors.New("hubstore: release step status conflict")
)

// ReleaseRun mirrors a row in hub_release_runs (design §3).
type ReleaseRun struct {
	RunID         string
	PlanID        string
	HubRepoID     string
	Attempt       int // defaults to 1 when <= 0
	State         string
	ControlJSON   string // "{}" when empty
	ControlDigest string
	BaselineJSON  string // "{}" when empty
	SoakJSON      string // "{}" when empty
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ReleaseRunFilter narrows ListReleaseRuns. Zero fields match everything.
type ReleaseRunFilter struct {
	HubRepoID string
	PlanID    string
	States    []string
	Limit     int
}

// ReleaseStep mirrors a row in hub_release_steps (design §3, §12).
type ReleaseStep struct {
	StepID        string
	RunID         string
	Attempt       int // defaults to 1 when <= 0
	Seq           int
	Kind          string
	TargetRepo    string
	Status        string // ReleaseStepPending when empty on create
	ExternalRef   string
	DetailJSON    string // "{}" when empty
	LockHolder    string
	LockExpiresAt *time.Time // nil when unlocked
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ReleaseRunStore persists release runs, ordered steps with row-level instance
// locks, and the run-scoped hold_run_id column on hub_release_train (schema
// v13; design §3, §9, §12). It is embedded in Store.
type ReleaseRunStore interface {
	// CreateReleaseRun inserts a new release run. RunID is generated when empty
	// and Attempt defaults to 1 when <= 0. Returns ErrReleaseRunExists on
	// duplicate run_id and ErrNotFound when hub_repo_id does not exist.
	CreateReleaseRun(ctx context.Context, r ReleaseRun) (ReleaseRun, error)
	// CreateReleaseRunForPlan inserts r like CreateReleaseRun, but only
	// while plan r.PlanID of r.HubRepoID has no run in one of liveStates:
	// two concurrent calls for one plan create one run. Returns
	// ErrReleaseRunExists when the plan has a live run (or on a duplicate
	// run_id) and ErrNotFound when hub_repo_id does not exist.
	CreateReleaseRunForPlan(ctx context.Context, r ReleaseRun, liveStates []string) (ReleaseRun, error)
	// GetReleaseRun returns a release run by id (ErrNotFound if absent).
	GetReleaseRun(ctx context.Context, runID string) (ReleaseRun, error)
	// ListReleaseRuns returns matching release runs newest updated_at first.
	ListReleaseRuns(ctx context.Context, f ReleaseRunFilter) ([]ReleaseRun, error)
	// UpdateReleaseRun replaces mutable fields of an existing release run
	// (attempt, state, control_json, control_digest, baseline_json, soak_json,
	// updated_at). Returns ErrNotFound if absent.
	UpdateReleaseRun(ctx context.Context, r ReleaseRun) error
	// UpdateReleaseRunIfState is a compare-and-set update: it replaces mutable
	// fields only when the stored state equals expectedState and the stored
	// updated_at equals expectedUpdatedAt, so a write another writer made
	// since the run was read (a soak action that keeps the state) is never
	// overwritten. Returns ErrNotFound if absent, ErrReleaseRunConflict if the
	// stored state or updated_at differs.
	UpdateReleaseRunIfState(ctx context.Context, r ReleaseRun, expectedState string, expectedUpdatedAt time.Time) error
	// ReplaceReleaseRunControl replaces control_json and updated_at of a run
	// only while its state equals expectedState and no approval is bound to
	// its contents (control_digest is empty). Returns ErrNotFound if absent,
	// ErrReleaseRunConflict if the state moved or a digest was bound.
	ReplaceReleaseRunControl(ctx context.Context, runID, expectedState, controlJSON string, now time.Time) error

	// CreateReleaseStep records a step's intent before acting (design §3).
	// StepID is generated when empty, Attempt defaults to 1 when <= 0, and
	// Status defaults to ReleaseStepPending when empty. Returns
	// ErrReleaseStepExists on duplicate step_id or (run_id, attempt, seq), and
	// ErrNotFound when run_id does not exist.
	CreateReleaseStep(ctx context.Context, st ReleaseStep) (ReleaseStep, error)
	// GetReleaseStep returns a step by id (ErrNotFound if absent).
	GetReleaseStep(ctx context.Context, stepID string) (ReleaseStep, error)
	// UpdateReleaseStepResult records a step's outcome after acting (status,
	// external_ref, detail_json, updated_at). Returns ErrNotFound if absent.
	UpdateReleaseStepResult(ctx context.Context, stepID, status, externalRef, detailJSON string, now time.Time) error
	// TransitionReleaseStepStatus atomically moves a step from expectedStatus
	// to newStatus while updating external_ref, detail_json, and updated_at
	// (e.g. dispatched -> running on OIDC claim, design §6). Returns
	// ErrNotFound if absent, ErrReleaseStepConflict if stored status differs.
	TransitionReleaseStepStatus(ctx context.Context, stepID, expectedStatus, newStatus, externalRef, detailJSON string, now time.Time) error
	// ListReleaseSteps returns all steps for (runID, attempt) ordered by seq ASC.
	ListReleaseSteps(ctx context.Context, runID string, attempt int) ([]ReleaseStep, error)
	// FindUnfinishedReleaseStep returns the earliest (lowest seq) unfinished
	// step (status in pending, dispatched, running, waiting) for (runID,
	// attempt) so the controller can adopt it after a restart (design §3).
	// Returns ErrNotFound when none exists.
	FindUnfinishedReleaseStep(ctx context.Context, runID string, attempt int) (ReleaseStep, error)

	// AcquireReleaseStepLock atomically acquires (or re-acquires for the same
	// holder) the row lock on stepID with expiry now+ttl (defaulting to
	// DefaultReleaseStepLockTTL when ttl <= 0). Succeeds when the step is
	// unlocked, its existing lock is expired (lock_expires_at <= now), or
	// lock_holder already equals instanceID. Returns ErrNotFound if stepID
	// does not exist, ErrReleaseStepLocked if another instance holds an
	// unexpired lock.
	AcquireReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time, ttl time.Duration) (ReleaseStep, error)
	// RenewReleaseStepLock extends lock_expires_at to now+ttl for a step
	// currently locked by instanceID with an unexpired lock. Returns
	// ErrNotFound if stepID does not exist, ErrReleaseStepLocked if instanceID
	// does not hold an unexpired lock.
	RenewReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time, ttl time.Duration) (ReleaseStep, error)
	// ReleaseReleaseStepLock clears lock_holder and lock_expires_at if held by
	// instanceID (or already unlocked/expired). Returns ErrNotFound if stepID
	// does not exist, ErrReleaseStepLocked if another instance holds an
	// unexpired lock.
	ReleaseReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time) error

	// GetReleaseTrainHoldRunID returns hub_release_train.hold_run_id for
	// hubRepoID (empty string when NULL). Returns ErrNotFound when no
	// hub_release_train row exists for hubRepoID.
	GetReleaseTrainHoldRunID(ctx context.Context, hubRepoID string) (string, error)
	// SetReleaseTrainHoldRunID sets hub_release_train.hold_run_id for
	// hubRepoID (NULL when runID is empty). Returns ErrNotFound when no
	// hub_release_train row exists for hubRepoID.
	SetReleaseTrainHoldRunID(ctx context.Context, hubRepoID, runID string) error
	// UpsertReleaseTrainRunHold writes rt as UpsertReleaseTrain does and
	// hub_release_train.hold_run_id (NULL when runID is empty) in the same
	// statement, so a release hold never stands without the run it names
	// (a failed write stores neither). Returns ErrNotFound when rt's
	// repository does not exist.
	UpsertReleaseTrainRunHold(ctx context.Context, rt ReleaseTrain, runID string) error
	// UpsertReleaseTrainRunHoldIfUpdatedAt is the compare-and-set form of
	// UpsertReleaseTrainRunHold: when expectedUpdatedAt is zero it inserts
	// only if no row exists (or updates a legacy zero-timestamp row); when
	// non-zero it updates only if stored updated_at equals expectedUpdatedAt.
	// Returns ErrNotFound when the repo/row is absent, or
	// ErrReleaseTrainConflict on concurrent modification.
	UpsertReleaseTrainRunHoldIfUpdatedAt(ctx context.Context, rt ReleaseTrain, runID string, expectedUpdatedAt time.Time) error
	// ClearReleaseTrainHoldRunID clears hub_release_train.hold_run_id to NULL
	// for hubRepoID (design §9: every holds route call clears hold_run_id).
	// Idempotent: a no-op when no hub_release_train row exists.
	ClearReleaseTrainHoldRunID(ctx context.Context, hubRepoID string) error
}

var (
	validReleaseRunStates = map[string]bool{
		ReleaseRunPreparing:         true,
		ReleaseRunMerging:           true,
		ReleaseRunQualifying:        true,
		ReleaseRunAwaitingPromotion: true,
		ReleaseRunReleasing:         true,
		ReleaseRunRollingOut:        true,
		ReleaseRunSoaking:           true,
		ReleaseRunUpdatingFleet:     true,
		ReleaseRunReleased:          true,
		ReleaseRunRollingBack:       true,
		ReleaseRunFixing:            true,
		ReleaseRunRetrying:          true,
		ReleaseRunNeedsHuman:        true,
		ReleaseRunCancelled:         true,
	}
	validReleaseStepStatuses = map[string]bool{
		ReleaseStepPending:    true,
		ReleaseStepDispatched: true,
		ReleaseStepRunning:    true,
		ReleaseStepWaiting:    true,
		ReleaseStepSucceeded:  true,
		ReleaseStepFailed:     true,
		ReleaseStepSkipped:    true,
		ReleaseStepCancelled:  true,
	}
)

// ---- release runs ----

const releaseRunCols = `run_id, plan_id, hub_repo_id, attempt, state,
control_json, control_digest, baseline_json, soak_json, created_at, updated_at`

func scanReleaseRun(sc scanner) (ReleaseRun, error) {
	var (
		r                    ReleaseRun
		createdAt, updatedAt string
	)
	if err := sc.Scan(
		&r.RunID, &r.PlanID, &r.HubRepoID, &r.Attempt, &r.State,
		&r.ControlJSON, &r.ControlDigest, &r.BaselineJSON, &r.SoakJSON,
		&createdAt, &updatedAt,
	); err != nil {
		return ReleaseRun{}, err
	}
	var err error
	if r.CreatedAt, err = parseTime(createdAt); err != nil {
		return ReleaseRun{}, err
	}
	r.UpdatedAt, err = parseTime(updatedAt)
	return r, err
}

func validateReleaseRun(r *ReleaseRun) error {
	if !validReleaseRunStates[r.State] {
		return fmt.Errorf("hubstore: invalid release run state %q", r.State)
	}
	if r.Attempt <= 0 {
		r.Attempt = 1
	}
	r.ControlJSON = orEmptyJSON(r.ControlJSON)
	r.BaselineJSON = orEmptyJSON(r.BaselineJSON)
	r.SoakJSON = orEmptyJSON(r.SoakJSON)
	return nil
}

// newReleaseRunRow validates r and fills its defaults for an insert.
func newReleaseRunRow(r ReleaseRun) (ReleaseRun, error) {
	if r.HubRepoID == "" {
		return ReleaseRun{}, errors.New("hubstore: release run hub_repo_id is required")
	}
	if err := validateReleaseRun(&r); err != nil {
		return ReleaseRun{}, err
	}
	if r.RunID == "" {
		r.RunID = newID()
	}
	now := time.Now().UTC()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	r.CreatedAt = r.CreatedAt.UTC()
	r.UpdatedAt = r.UpdatedAt.UTC()
	return r, nil
}

func releaseRunArgs(r ReleaseRun) []any {
	return []any{
		r.RunID, r.PlanID, r.HubRepoID, r.Attempt, r.State,
		r.ControlJSON, r.ControlDigest, r.BaselineJSON, r.SoakJSON,
		formatTime(r.CreatedAt), formatTime(r.UpdatedAt),
	}
}

func (s *sqlStore) releaseRunInsertErr(err error) error {
	switch {
	case s.d.isUnique(err):
		return ErrReleaseRunExists
	case s.d.isForeignKey(err):
		return ErrNotFound
	}
	return err
}

func (s *sqlStore) CreateReleaseRun(ctx context.Context, r ReleaseRun) (ReleaseRun, error) {
	r, err := newReleaseRunRow(r)
	if err != nil {
		return ReleaseRun{}, err
	}
	if _, err := s.exec(ctx, `INSERT INTO hub_release_runs (`+releaseRunCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?)`, releaseRunArgs(r)...); err != nil {
		return ReleaseRun{}, s.releaseRunInsertErr(err)
	}
	return r, nil
}

// CreateReleaseRunForPlan inserts with one conditional statement. SQLite
// runs one writer at a time, which makes the statement atomic; on Postgres
// a transaction-scoped advisory lock on the plan serializes the check and
// the insert of concurrent callers. The cast gives Postgres the type of the
// one non-text parameter, which a SELECT list cannot infer from the target.
func (s *sqlStore) CreateReleaseRunForPlan(ctx context.Context, r ReleaseRun, liveStates []string) (ReleaseRun, error) {
	if r.PlanID == "" {
		return ReleaseRun{}, errors.New("hubstore: release run plan_id is required")
	}
	if len(liveStates) == 0 {
		return ReleaseRun{}, errors.New("hubstore: live release run states are required")
	}
	for _, st := range liveStates {
		if !validReleaseRunStates[st] {
			return ReleaseRun{}, fmt.Errorf("hubstore: invalid release run state %q", st)
		}
	}
	r, err := newReleaseRunRow(r)
	if err != nil {
		return ReleaseRun{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReleaseRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if s.d.postgres {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "hub_release_runs:"+r.HubRepoID+":"+r.PlanID); err != nil {
			return ReleaseRun{}, err
		}
	}
	args := releaseRunArgs(r)
	args = append(args, r.HubRepoID, r.PlanID)
	for _, st := range liveStates {
		args = append(args, st)
	}
	res, err := tx.ExecContext(ctx, s.d.rebind(`INSERT INTO hub_release_runs (`+releaseRunCols+`)
SELECT ?,?,?,CAST(? AS INTEGER),?,?,?,?,?,?,?
WHERE NOT EXISTS (SELECT 1 FROM hub_release_runs WHERE hub_repo_id = ? AND plan_id = ? AND state IN `+placeholders(len(liveStates))+`)`), args...)
	if err != nil {
		return ReleaseRun{}, s.releaseRunInsertErr(err)
	}
	if affected(res) == 0 {
		return ReleaseRun{}, ErrReleaseRunExists
	}
	if err := tx.Commit(); err != nil {
		return ReleaseRun{}, err
	}
	return r, nil
}

func (s *sqlStore) GetReleaseRun(ctx context.Context, runID string) (ReleaseRun, error) {
	r, err := scanReleaseRun(s.queryRow(ctx, `SELECT `+releaseRunCols+` FROM hub_release_runs WHERE run_id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseRun{}, ErrNotFound
	}
	return r, err
}

func (s *sqlStore) ListReleaseRuns(ctx context.Context, f ReleaseRunFilter) ([]ReleaseRun, error) {
	var (
		clauses []string
		args    []any
	)
	if f.HubRepoID != "" {
		clauses = append(clauses, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.PlanID != "" {
		clauses = append(clauses, "plan_id = ?")
		args = append(args, f.PlanID)
	}
	if len(f.States) > 0 {
		clauses = append(clauses, "state IN "+placeholders(len(f.States)))
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q := `SELECT ` + releaseRunCols + ` FROM hub_release_runs`
	if len(clauses) > 0 {
		q += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	q += ` ORDER BY updated_at DESC, run_id ASC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleaseRun
	for rows.Next() {
		r, err := scanReleaseRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqlStore) UpdateReleaseRun(ctx context.Context, r ReleaseRun) error {
	if r.RunID == "" {
		return errors.New("hubstore: release run run_id is required")
	}
	if err := validateReleaseRun(&r); err != nil {
		return err
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now()
	}
	r.UpdatedAt = r.UpdatedAt.UTC()
	res, err := s.exec(ctx, `UPDATE hub_release_runs SET
  attempt = ?, state = ?, control_json = ?, control_digest = ?,
  baseline_json = ?, soak_json = ?, updated_at = ?
WHERE run_id = ?`,
		r.Attempt, r.State, r.ControlJSON, r.ControlDigest,
		r.BaselineJSON, r.SoakJSON, formatTime(r.UpdatedAt),
		r.RunID,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) releaseRunCASMiss(ctx context.Context, runID string) error {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM hub_release_runs WHERE run_id = ?`, runID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrReleaseRunConflict
}

func (s *sqlStore) UpdateReleaseRunIfState(ctx context.Context, r ReleaseRun, expectedState string, expectedUpdatedAt time.Time) error {
	if r.RunID == "" {
		return errors.New("hubstore: release run run_id is required")
	}
	if !validReleaseRunStates[expectedState] {
		return fmt.Errorf("hubstore: invalid expected release run state %q", expectedState)
	}
	if err := validateReleaseRun(&r); err != nil {
		return err
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now()
	}
	r.UpdatedAt = r.UpdatedAt.UTC()
	res, err := s.exec(ctx, `UPDATE hub_release_runs SET
  attempt = ?, state = ?, control_json = ?, control_digest = ?,
  baseline_json = ?, soak_json = ?, updated_at = ?
WHERE run_id = ? AND state = ? AND updated_at = ?`,
		r.Attempt, r.State, r.ControlJSON, r.ControlDigest,
		r.BaselineJSON, r.SoakJSON, formatTime(r.UpdatedAt),
		r.RunID, expectedState, formatTime(expectedUpdatedAt),
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return s.releaseRunCASMiss(ctx, r.RunID)
	}
	return nil
}

func (s *sqlStore) ReplaceReleaseRunControl(ctx context.Context, runID, expectedState, controlJSON string, now time.Time) error {
	if runID == "" {
		return errors.New("hubstore: release run run_id is required")
	}
	if !validReleaseRunStates[expectedState] {
		return fmt.Errorf("hubstore: invalid expected release run state %q", expectedState)
	}
	if now.IsZero() {
		now = time.Now()
	}
	res, err := s.exec(ctx, `UPDATE hub_release_runs SET control_json = ?, updated_at = ?
WHERE run_id = ? AND state = ? AND control_digest = ''`,
		orEmptyJSON(controlJSON), formatTime(now.UTC()), runID, expectedState)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return s.releaseRunCASMiss(ctx, runID)
	}
	return nil
}

// ---- release steps ----

const releaseStepCols = `step_id, run_id, attempt, seq, kind, target_repo,
status, external_ref, detail_json, lock_holder, lock_expires_at, created_at, updated_at`

func scanReleaseStep(sc scanner) (ReleaseStep, error) {
	var (
		st                   ReleaseStep
		lockExpires          sql.NullString
		createdAt, updatedAt string
	)
	if err := sc.Scan(
		&st.StepID, &st.RunID, &st.Attempt, &st.Seq, &st.Kind, &st.TargetRepo,
		&st.Status, &st.ExternalRef, &st.DetailJSON, &st.LockHolder, &lockExpires,
		&createdAt, &updatedAt,
	); err != nil {
		return ReleaseStep{}, err
	}
	var err error
	if st.LockExpiresAt, err = optTime(lockExpires); err != nil {
		return ReleaseStep{}, err
	}
	if st.CreatedAt, err = parseTime(createdAt); err != nil {
		return ReleaseStep{}, err
	}
	st.UpdatedAt, err = parseTime(updatedAt)
	return st, err
}

func (s *sqlStore) CreateReleaseStep(ctx context.Context, st ReleaseStep) (ReleaseStep, error) {
	if st.RunID == "" {
		return ReleaseStep{}, errors.New("hubstore: release step run_id is required")
	}
	if st.Kind == "" {
		return ReleaseStep{}, errors.New("hubstore: release step kind is required")
	}
	if st.Attempt <= 0 {
		st.Attempt = 1
	}
	if st.Status == "" {
		st.Status = ReleaseStepPending
	}
	if !validReleaseStepStatuses[st.Status] {
		return ReleaseStep{}, fmt.Errorf("hubstore: invalid release step status %q", st.Status)
	}
	if st.StepID == "" {
		st.StepID = newID()
	}
	st.DetailJSON = orEmptyJSON(st.DetailJSON)
	now := time.Now().UTC()
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	if st.UpdatedAt.IsZero() {
		st.UpdatedAt = st.CreatedAt
	}
	st.CreatedAt = st.CreatedAt.UTC()
	st.UpdatedAt = st.UpdatedAt.UTC()

	var lockExp any
	if st.LockExpiresAt != nil {
		t := st.LockExpiresAt.UTC()
		st.LockExpiresAt = &t
		lockExp = formatTime(t)
	}

	_, err := s.exec(ctx, `INSERT INTO hub_release_steps (`+releaseStepCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		st.StepID, st.RunID, st.Attempt, st.Seq, st.Kind, st.TargetRepo,
		st.Status, st.ExternalRef, st.DetailJSON, st.LockHolder, lockExp,
		formatTime(st.CreatedAt), formatTime(st.UpdatedAt),
	)
	switch {
	case s.d.isUnique(err):
		return ReleaseStep{}, ErrReleaseStepExists
	case s.d.isForeignKey(err):
		return ReleaseStep{}, ErrNotFound
	case err != nil:
		return ReleaseStep{}, err
	}
	return st, nil
}

func (s *sqlStore) GetReleaseStep(ctx context.Context, stepID string) (ReleaseStep, error) {
	st, err := scanReleaseStep(s.queryRow(ctx, `SELECT `+releaseStepCols+` FROM hub_release_steps WHERE step_id = ?`, stepID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseStep{}, ErrNotFound
	}
	return st, err
}

func (s *sqlStore) UpdateReleaseStepResult(ctx context.Context, stepID, status, externalRef, detailJSON string, now time.Time) error {
	if stepID == "" {
		return errors.New("hubstore: release step step_id is required")
	}
	if !validReleaseStepStatuses[status] {
		return fmt.Errorf("hubstore: invalid release step status %q", status)
	}
	if now.IsZero() {
		now = time.Now()
	}
	res, err := s.exec(ctx, `UPDATE hub_release_steps SET
  status = ?, external_ref = ?, detail_json = ?, updated_at = ?
WHERE step_id = ?`,
		status, externalRef, orEmptyJSON(detailJSON), formatTime(now.UTC()), stepID,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) releaseStepExists(ctx context.Context, stepID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM hub_release_steps WHERE step_id = ?`, stepID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *sqlStore) TransitionReleaseStepStatus(ctx context.Context, stepID, expectedStatus, newStatus, externalRef, detailJSON string, now time.Time) error {
	if stepID == "" {
		return errors.New("hubstore: release step step_id is required")
	}
	if !validReleaseStepStatuses[expectedStatus] {
		return fmt.Errorf("hubstore: invalid expected release step status %q", expectedStatus)
	}
	if !validReleaseStepStatuses[newStatus] {
		return fmt.Errorf("hubstore: invalid release step status %q", newStatus)
	}
	if now.IsZero() {
		now = time.Now()
	}
	res, err := s.exec(ctx, `UPDATE hub_release_steps SET
  status = ?, external_ref = ?, detail_json = ?, updated_at = ?
WHERE step_id = ? AND status = ?`,
		newStatus, externalRef, orEmptyJSON(detailJSON), formatTime(now.UTC()), stepID, expectedStatus,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		exists, err := s.releaseStepExists(ctx, stepID)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		return ErrReleaseStepConflict
	}
	return nil
}

func (s *sqlStore) ListReleaseSteps(ctx context.Context, runID string, attempt int) ([]ReleaseStep, error) {
	if attempt <= 0 {
		attempt = 1
	}
	rows, err := s.query(ctx, `SELECT `+releaseStepCols+` FROM hub_release_steps
WHERE run_id = ? AND attempt = ?
ORDER BY seq ASC`, runID, attempt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleaseStep
	for rows.Next() {
		st, err := scanReleaseStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *sqlStore) FindUnfinishedReleaseStep(ctx context.Context, runID string, attempt int) (ReleaseStep, error) {
	if attempt <= 0 {
		attempt = 1
	}
	st, err := scanReleaseStep(s.queryRow(ctx, `SELECT `+releaseStepCols+` FROM hub_release_steps
WHERE run_id = ? AND attempt = ? AND status IN ('pending','dispatched','running','waiting')
ORDER BY seq ASC
LIMIT 1`, runID, attempt))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseStep{}, ErrNotFound
	}
	return st, err
}

// ---- step row locks (design §12) ----

func (s *sqlStore) AcquireReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time, ttl time.Duration) (ReleaseStep, error) {
	if stepID == "" {
		return ReleaseStep{}, errors.New("hubstore: release step step_id is required")
	}
	if instanceID == "" {
		return ReleaseStep{}, errors.New("hubstore: release step lock instanceID is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if ttl <= 0 {
		ttl = DefaultReleaseStepLockTTL
	}
	nowStr := formatTime(now)
	expStr := formatTime(now.Add(ttl))

	res, err := s.exec(ctx, `UPDATE hub_release_steps SET
  lock_holder = ?, lock_expires_at = ?, updated_at = ?
WHERE step_id = ?
  AND (lock_holder = '' OR lock_holder = ? OR lock_expires_at IS NULL OR lock_expires_at <= ?)`,
		instanceID, expStr, nowStr, stepID, instanceID, nowStr,
	)
	if err != nil {
		return ReleaseStep{}, err
	}
	if affected(res) == 0 {
		exists, err := s.releaseStepExists(ctx, stepID)
		if err != nil {
			return ReleaseStep{}, err
		}
		if !exists {
			return ReleaseStep{}, ErrNotFound
		}
		return ReleaseStep{}, ErrReleaseStepLocked
	}
	return s.GetReleaseStep(ctx, stepID)
}

func (s *sqlStore) RenewReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time, ttl time.Duration) (ReleaseStep, error) {
	if stepID == "" {
		return ReleaseStep{}, errors.New("hubstore: release step step_id is required")
	}
	if instanceID == "" {
		return ReleaseStep{}, errors.New("hubstore: release step lock instanceID is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if ttl <= 0 {
		ttl = DefaultReleaseStepLockTTL
	}
	nowStr := formatTime(now)
	expStr := formatTime(now.Add(ttl))

	res, err := s.exec(ctx, `UPDATE hub_release_steps SET
  lock_expires_at = ?, updated_at = ?
WHERE step_id = ?
  AND lock_holder = ?
  AND lock_expires_at IS NOT NULL
  AND lock_expires_at > ?`,
		expStr, nowStr, stepID, instanceID, nowStr,
	)
	if err != nil {
		return ReleaseStep{}, err
	}
	if affected(res) == 0 {
		exists, err := s.releaseStepExists(ctx, stepID)
		if err != nil {
			return ReleaseStep{}, err
		}
		if !exists {
			return ReleaseStep{}, ErrNotFound
		}
		return ReleaseStep{}, ErrReleaseStepLocked
	}
	return s.GetReleaseStep(ctx, stepID)
}

func (s *sqlStore) ReleaseReleaseStepLock(ctx context.Context, stepID, instanceID string, now time.Time) error {
	if stepID == "" {
		return errors.New("hubstore: release step step_id is required")
	}
	if instanceID == "" {
		return errors.New("hubstore: release step lock instanceID is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowStr := formatTime(now.UTC())

	res, err := s.exec(ctx, `UPDATE hub_release_steps SET
  lock_holder = '', lock_expires_at = NULL, updated_at = ?
WHERE step_id = ?
  AND (lock_holder = '' OR lock_holder = ? OR lock_expires_at IS NULL OR lock_expires_at <= ?)`,
		nowStr, stepID, instanceID, nowStr,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		exists, err := s.releaseStepExists(ctx, stepID)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		return ErrReleaseStepLocked
	}
	return nil
}

// ---- hub_release_train.hold_run_id (design §9) ----

func (s *sqlStore) GetReleaseTrainHoldRunID(ctx context.Context, hubRepoID string) (string, error) {
	var holdRunID sql.NullString
	err := s.queryRow(ctx, `SELECT hold_run_id FROM hub_release_train WHERE hub_repo_id = ?`, hubRepoID).Scan(&holdRunID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return holdRunID.String, nil
}

func (s *sqlStore) SetReleaseTrainHoldRunID(ctx context.Context, hubRepoID, runID string) error {
	if hubRepoID == "" {
		return errors.New("hubstore: release train hub_repo_id is required")
	}
	res, err := s.exec(ctx, `UPDATE hub_release_train SET hold_run_id = ? WHERE hub_repo_id = ?`,
		sql.NullString{String: runID, Valid: runID != ""}, hubRepoID,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) UpsertReleaseTrainRunHold(ctx context.Context, rt ReleaseTrain, runID string) error {
	if err := validateReleaseTrain(&rt); err != nil {
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO hub_release_train (`+releaseTrainCols+`, hold_run_id) VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id) DO UPDATE SET
  mode = excluded.mode, last_major_tag = excluded.last_major_tag, deploy_hold = excluded.deploy_hold,
  release_hold = excluded.release_hold, hold_reason = excluded.hold_reason,
  prompt_approval_id = excluded.prompt_approval_id, updated_by = excluded.updated_by, updated_at = excluded.updated_at,
  hold_run_id = excluded.hold_run_id`,
		rt.HubRepoID, rt.Mode, rt.LastMajorTag, boolInt(rt.DeployHold), boolInt(rt.ReleaseHold), rt.HoldReason,
		rt.PromptApprovalID, rt.UpdatedBy, formatTime(rt.UpdatedAt), sql.NullString{String: runID, Valid: runID != ""})
	if s.d.isForeignKey(err) {
		return ErrNotFound
	}
	return err
}

func (s *sqlStore) UpsertReleaseTrainRunHoldIfUpdatedAt(ctx context.Context, rt ReleaseTrain, runID string, expectedUpdatedAt time.Time) error {
	if err := validateReleaseTrain(&rt); err != nil {
		return err
	}
	if rt.UpdatedAt.IsZero() {
		rt.UpdatedAt = time.Now().UTC()
	}
	holdID := sql.NullString{String: runID, Valid: runID != ""}
	if expectedUpdatedAt.IsZero() {
		res, err := s.exec(ctx, `INSERT INTO hub_release_train (`+releaseTrainCols+`, hold_run_id) VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id) DO NOTHING`,
			rt.HubRepoID, rt.Mode, rt.LastMajorTag, boolInt(rt.DeployHold), boolInt(rt.ReleaseHold), rt.HoldReason,
			rt.PromptApprovalID, rt.UpdatedBy, formatTime(rt.UpdatedAt), holdID)
		if s.d.isForeignKey(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if affected(res) > 0 {
			return nil
		}
		// A row already exists: only succeed if it carries the legacy zero timestamp.
		res, err = s.exec(ctx, `UPDATE hub_release_train SET
  mode = ?, last_major_tag = ?, deploy_hold = ?, release_hold = ?, hold_reason = ?,
  prompt_approval_id = ?, updated_by = ?, updated_at = ?, hold_run_id = ?
WHERE hub_repo_id = ? AND updated_at = ?`,
			rt.Mode, rt.LastMajorTag, boolInt(rt.DeployHold), boolInt(rt.ReleaseHold), rt.HoldReason,
			rt.PromptApprovalID, rt.UpdatedBy, formatTime(rt.UpdatedAt), holdID,
			rt.HubRepoID, formatTime(time.Time{}))
		if err != nil {
			return err
		}
		if affected(res) == 0 {
			return ErrReleaseTrainConflict
		}
		return nil
	}
	res, err := s.exec(ctx, `UPDATE hub_release_train SET
  mode = ?, last_major_tag = ?, deploy_hold = ?, release_hold = ?, hold_reason = ?,
  prompt_approval_id = ?, updated_by = ?, updated_at = ?, hold_run_id = ?
WHERE hub_repo_id = ? AND updated_at = ?`,
		rt.Mode, rt.LastMajorTag, boolInt(rt.DeployHold), boolInt(rt.ReleaseHold), rt.HoldReason,
		rt.PromptApprovalID, rt.UpdatedBy, formatTime(rt.UpdatedAt), holdID,
		rt.HubRepoID, formatTime(expectedUpdatedAt))
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return s.releaseTrainCASMiss(ctx, rt.HubRepoID)
	}
	return nil
}

func (s *sqlStore) ClearReleaseTrainHoldRunID(ctx context.Context, hubRepoID string) error {
	if hubRepoID == "" {
		return errors.New("hubstore: release train hub_repo_id is required")
	}
	_, err := s.exec(ctx, `UPDATE hub_release_train SET hold_run_id = NULL WHERE hub_repo_id = ?`, hubRepoID)
	return err
}
