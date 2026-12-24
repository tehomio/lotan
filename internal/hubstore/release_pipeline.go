package hubstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ReleasePlanFreezeFlowName is the hub_flow_state flow_name under which
// pre-freeze release plan states are recorded atomically with a freeze.
const ReleasePlanFreezeFlowName = "release-plan-freeze"

type releasePlanFreezeRecord struct {
	From string `json:"from"`
}

// ReleaseArchetype values allowed in hub_release_plans.archetype.
const (
	ReleaseArchetypeVersionedArtifact = "versioned-artifact"
	ReleaseArchetypeStagedMonorepo    = "staged-monorepo"
	ReleaseArchetypeContinuousGitOps  = "continuous-gitops"
)

// ReleaseTrainKind values allowed in hub_release_plans.train_kind.
const (
	ReleaseTrainKindPatch     = "patch"
	ReleaseTrainKindBatchable = "batchable"
	ReleaseTrainKindSolo      = "solo"
)

// ReleasePlan state values allowed in hub_release_plans.state.
const (
	ReleasePlanDraft                     = "draft"
	ReleasePlanAwaitingPlanApproval      = "awaiting_plan_approval"
	ReleasePlanActive                    = "active"
	ReleasePlanQualifying                = "qualifying"
	ReleasePlanAwaitingPromotionApproval = "awaiting_promotion_approval"
	ReleasePlanPromoting                 = "promoting"
	ReleasePlanSoaking                   = "soaking"
	ReleasePlanReleased                  = "released"
	ReleasePlanFrozen                    = "frozen"
	ReleasePlanNeedsHuman                = "needs_human"
	ReleasePlanCancelled                 = "cancelled"
)

// ReleaseQualification status values allowed in hub_release_qualifications.status.
const (
	ReleaseQualQueued     = "queued"
	ReleaseQualRunning    = "running"
	ReleaseQualPassed     = "passed"
	ReleaseQualFailed     = "failed"
	ReleaseQualWaived     = "waived"
	ReleaseQualSuperseded = "superseded"
)

// ReleaseCheck status values for layer1/layer2/staging/golden columns.
const (
	ReleaseCheckPending = "pending"
	ReleaseCheckRunning = "running"
	ReleaseCheckPassed  = "passed"
	ReleaseCheckFailed  = "failed"
	ReleaseCheckSkipped = "skipped"
)

// ReleaseRing values allowed in hub_release_promotions.ring.
const (
	ReleaseRing0RC       = "ring0_rc"
	ReleaseRing0Staging  = "ring0_staging"
	ReleaseRing1ProdSoak = "ring1_prod_soak"
	ReleaseRing2Fleet    = "ring2_fleet"
)

// ReleasePromotion status values allowed in hub_release_promotions.status.
const (
	ReleasePromoPending        = "pending"
	ReleasePromoDeploying      = "deploying"
	ReleasePromoSoaking        = "soaking"
	ReleasePromoHealthy        = "healthy"
	ReleasePromoRolledBack     = "rolled_back"
	ReleasePromoRollbackFailed = "rollback_failed"
	ReleasePromoFrozen         = "frozen"
)

// ErrReleasePlanExists is returned by PutReleasePlan when a plan with the same
// plan_id already exists.
var ErrReleasePlanExists = errors.New("hubstore: release plan already exists")

// ErrReleasePlanConflict is returned by UpdateReleasePlanIfState when the
// stored plan's current state does not match expectedState.
var ErrReleasePlanConflict = errors.New("hubstore: release plan state conflict")

// ErrReleaseQualConflict is returned by UpsertReleaseQualification and
// UpsertReleaseQualificationAdmin when a supplied qual_id collides with an
// existing qualification row.
var ErrReleaseQualConflict = errors.New("hubstore: release qualification conflict")

// ReleasePlan mirrors a row in hub_release_plans.
type ReleasePlan struct {
	PlanID                  string
	HubRepoID               string
	Archetype               string
	Component               string
	TrainKind               string
	State                   string
	TargetVersion           string
	RiskScore               int
	RiskReasonsJSON         string // "[]" when empty
	ItemsJSON               string // "[]" when empty
	MigrationVersionsJSON   string // "[]" when empty
	CollisionError          string
	RequiresPlanApproval    bool
	RequiresPromoteApproval bool
	RequiresStaging         bool
	PlanApprovalID          string
	PromoteApprovalID       string
	RCTag                   string
	RCHeadSHA               string
	RCCyclesUsed            int
	MaxRCCycles             int // defaults to 2 when <= 0
	FreezeReason            string
	WaitingReason           string
	CreatedBy               string
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// ReleasePlanFilter narrows ListReleasePlans. Zero fields match everything.
type ReleasePlanFilter struct {
	HubRepoID string
	Component string
	States    []string
	Limit     int
}

// ReleaseQualification mirrors a row in hub_release_qualifications.
type ReleaseQualification struct {
	QualID            string
	HubRepoID         string
	PlanID            string
	HeadSHA           string
	RCTag             string
	Component         string
	Cycle             int // defaults to 1 when <= 0
	Status            string
	Layer1Status      string // "pending" when empty
	Layer1DurationMS  int64
	Layer2Status      string // "pending" when empty
	Layer2DurationMS  int64
	StagingStatus     string // "skipped" when empty
	GoldenTierAStatus string // "pending" when empty
	GoldenTierBStatus string // "skipped" when empty
	GoldenCostUSD     float64
	AttestationJSON   string // "{}" when empty
	FiledBeadsJSON    string // "[]" when empty
	WaivedBy          string
	WaiverRole        string
	WaiverReason      string
	StartedAt         time.Time
	CompletedAt       *time.Time
	UpdatedAt         time.Time
}

// ReleaseQualificationFilter narrows ListReleaseQualifications. Zero fields
// match everything.
type ReleaseQualificationFilter struct {
	HubRepoID string
	PlanID    string
	HeadSHA   string
	Component string
	Status    string
	Limit     int
}

// ReleasePromotion mirrors a row in hub_release_promotions.
type ReleasePromotion struct {
	PromoID       string
	HubRepoID     string
	PlanID        string
	ReleaseTag    string
	Component     string
	CommitSHA     string
	Ring          string
	Status        string
	SoakID        string
	OriginEpic    string
	FixBeadID     string
	FailureReason string
	StartedAt     time.Time
	CompletedAt   *time.Time
	UpdatedAt     time.Time
}

// ReleasePromotionFilter narrows ListReleasePromotions. Zero fields match
// everything.
type ReleasePromotionFilter struct {
	HubRepoID  string
	PlanID     string
	ReleaseTag string
	Component  string
	Ring       string
	Status     string
	Limit      int
}

// ReleasePipelineStore persists release plans, RC qualifications, and ringed
// promotions added in schema v9. It is embedded in Store.
type ReleasePipelineStore interface {
	// PutReleasePlan inserts a new release plan. ErrReleasePlanExists on
	// duplicate plan_id; ErrNotFound when the repo does not exist.
	PutReleasePlan(ctx context.Context, p ReleasePlan) (ReleasePlan, error)
	// GetReleasePlan returns a release plan by id (ErrNotFound if absent).
	GetReleasePlan(ctx context.Context, planID string) (ReleasePlan, error)
	// ListReleasePlans returns matching plans newest updated_at first.
	ListReleasePlans(ctx context.Context, f ReleasePlanFilter) ([]ReleasePlan, error)
	// UpdateReleasePlanIfState replaces mutable fields of an existing plan only
	// when its stored state equals expectedState (ErrNotFound if absent,
	// ErrReleasePlanConflict if the stored state differs).
	UpdateReleasePlanIfState(ctx context.Context, p ReleasePlan, expectedState string) error
	// FreezeQueuedReleasePlans transitions all queued/in-flight plans for a repo
	// to frozen with reason and returns the count updated.
	FreezeQueuedReleasePlans(ctx context.Context, hubRepoID, reason string, now time.Time) (int, error)
	// GetReleasePlanFreezeState returns the pre-freeze state recorded for
	// planID in hub_flow_state (ReleasePlanFreezeFlowName), or ("", nil) when
	// no pre-freeze state is recorded.
	GetReleasePlanFreezeState(ctx context.Context, planID string) (string, error)

	// UpsertReleaseQualification inserts or updates a qualification idempotently
	// on (hub_repo_id, head_sha, component, cycle), preserving the original
	// qual_id and started_at on conflict. On conflict with an existing waived
	// row (status = 'waived' or waived_by <> ''), the stored waived row is left
	// untouched and returned. ErrNotFound when the repo does not exist.
	UpsertReleaseQualification(ctx context.Context, q ReleaseQualification) (ReleaseQualification, error)
	// UpsertReleaseQualificationAdmin inserts or updates a qualification
	// idempotently on (hub_repo_id, head_sha, component, cycle) with an explicit
	// admin override that may modify an already-waived row (used for admin
	// waivers and admin re-records). ErrNotFound when the repo does not exist.
	UpsertReleaseQualificationAdmin(ctx context.Context, q ReleaseQualification) (ReleaseQualification, error)
	// GetReleaseQualification returns a qualification by id (ErrNotFound if absent).
	GetReleaseQualification(ctx context.Context, qualID string) (ReleaseQualification, error)
	// LatestQualificationForSHA returns the effective qualification for
	// (hub_repo_id, head_sha, component): an admin waiver of that head when
	// one exists (a later non-admin row for the same head is recorded but
	// never shadows it; only an admin changes the waived row), otherwise the
	// highest-cycle qualification. ErrNotFound if none exists.
	LatestQualificationForSHA(ctx context.Context, hubRepoID, headSHA, component string) (ReleaseQualification, error)
	// ListReleaseQualifications returns matching qualifications newest first.
	ListReleaseQualifications(ctx context.Context, f ReleaseQualificationFilter) ([]ReleaseQualification, error)
	// SupersedeOldQualifications marks non-waived qualifications for
	// (hub_repo_id, component) whose head_sha differs case-insensitively from
	// activeHeadSHA as superseded and returns the count updated. Waived rows
	// (status = 'waived' or waived_by <> '') are never superseded, nor are
	// rows of a head a promoting or soaking plan of the repository and the
	// row's component (or a plan with no component) is pinned to: that head
	// was approved for promotion and a later recording never invalidates it.
	SupersedeOldQualifications(ctx context.Context, hubRepoID, component, activeHeadSHA string, now time.Time) (int, error)
	// SupersedeOldQualificationsBefore is like SupersedeOldQualifications,
	// except when observedAt is non-zero it only supersedes rows whose
	// started_at is at or before observedAt so a stale observation cannot
	// supersede qualifications recorded after it.
	SupersedeOldQualificationsBefore(ctx context.Context, hubRepoID, component, activeHeadSHA string, observedAt, now time.Time) (int, error)

	// UpsertReleasePromotion inserts or updates a promotion row keyed by promo_id.
	// ErrNotFound when the repo does not exist.
	UpsertReleasePromotion(ctx context.Context, p ReleasePromotion) (ReleasePromotion, error)
	// GetReleasePromotion returns a promotion row by id (ErrNotFound if absent).
	GetReleasePromotion(ctx context.Context, promoID string) (ReleasePromotion, error)
	// ListReleasePromotions returns matching promotion rows newest updated_at first.
	ListReleasePromotions(ctx context.Context, f ReleasePromotionFilter) ([]ReleasePromotion, error)
}

var (
	validReleaseArchetypes = map[string]bool{
		ReleaseArchetypeVersionedArtifact: true,
		ReleaseArchetypeStagedMonorepo:    true,
		ReleaseArchetypeContinuousGitOps:  true,
	}
	validReleaseTrainKinds = map[string]bool{
		ReleaseTrainKindPatch:     true,
		ReleaseTrainKindBatchable: true,
		ReleaseTrainKindSolo:      true,
	}
	validReleasePlanStates = map[string]bool{
		ReleasePlanDraft:                     true,
		ReleasePlanAwaitingPlanApproval:      true,
		ReleasePlanActive:                    true,
		ReleasePlanQualifying:                true,
		ReleasePlanAwaitingPromotionApproval: true,
		ReleasePlanPromoting:                 true,
		ReleasePlanSoaking:                   true,
		ReleasePlanReleased:                  true,
		ReleasePlanFrozen:                    true,
		ReleasePlanNeedsHuman:                true,
		ReleasePlanCancelled:                 true,
	}
	validReleaseQualStatuses = map[string]bool{
		ReleaseQualQueued:     true,
		ReleaseQualRunning:    true,
		ReleaseQualPassed:     true,
		ReleaseQualFailed:     true,
		ReleaseQualWaived:     true,
		ReleaseQualSuperseded: true,
	}
	validLayerCheckStatuses = map[string]bool{
		ReleaseCheckPending: true,
		ReleaseCheckRunning: true,
		ReleaseCheckPassed:  true,
		ReleaseCheckFailed:  true,
		ReleaseCheckSkipped: true,
	}
	validGoldenCheckStatuses = map[string]bool{
		ReleaseCheckPending: true,
		ReleaseCheckPassed:  true,
		ReleaseCheckFailed:  true,
		ReleaseCheckSkipped: true,
	}
	validReleaseRings = map[string]bool{
		ReleaseRing0RC:       true,
		ReleaseRing0Staging:  true,
		ReleaseRing1ProdSoak: true,
		ReleaseRing2Fleet:    true,
	}
	validReleasePromoStatuses = map[string]bool{
		ReleasePromoPending:        true,
		ReleasePromoDeploying:      true,
		ReleasePromoSoaking:        true,
		ReleasePromoHealthy:        true,
		ReleasePromoRolledBack:     true,
		ReleasePromoRollbackFailed: true,
		ReleasePromoFrozen:         true,
	}
)

func orEmptyJSONArray(s string) string {
	if s == "" {
		return "[]"
	}
	return s
}

// ---- release plans ----

const releasePlanCols = `plan_id, hub_repo_id, archetype, component, train_kind, state, target_version,
risk_score, risk_reasons_json, items_json, migration_versions_json, collision_error,
requires_plan_approval, requires_promote_approval, requires_staging,
plan_approval_id, promote_approval_id, rc_tag, rc_head_sha, rc_cycles_used, max_rc_cycles,
freeze_reason, waiting_reason, created_by, created_at, updated_at`

func scanReleasePlan(sc scanner) (ReleasePlan, error) {
	var (
		p                               ReleasePlan
		reqPlan, reqPromote, reqStaging int
		createdAt, updatedAt            string
	)
	if err := sc.Scan(
		&p.PlanID, &p.HubRepoID, &p.Archetype, &p.Component, &p.TrainKind, &p.State, &p.TargetVersion,
		&p.RiskScore, &p.RiskReasonsJSON, &p.ItemsJSON, &p.MigrationVersionsJSON, &p.CollisionError,
		&reqPlan, &reqPromote, &reqStaging,
		&p.PlanApprovalID, &p.PromoteApprovalID, &p.RCTag, &p.RCHeadSHA, &p.RCCyclesUsed, &p.MaxRCCycles,
		&p.FreezeReason, &p.WaitingReason, &p.CreatedBy, &createdAt, &updatedAt,
	); err != nil {
		return ReleasePlan{}, err
	}
	p.RequiresPlanApproval = reqPlan != 0
	p.RequiresPromoteApproval = reqPromote != 0
	p.RequiresStaging = reqStaging != 0
	var err error
	if p.CreatedAt, err = parseTime(createdAt); err != nil {
		return ReleasePlan{}, err
	}
	p.UpdatedAt, err = parseTime(updatedAt)
	return p, err
}

func validateReleasePlan(p *ReleasePlan) error {
	switch {
	case !validReleaseArchetypes[p.Archetype]:
		return fmt.Errorf("hubstore: invalid release plan archetype %q", p.Archetype)
	case !validReleaseTrainKinds[p.TrainKind]:
		return fmt.Errorf("hubstore: invalid release plan train_kind %q", p.TrainKind)
	case !validReleasePlanStates[p.State]:
		return fmt.Errorf("hubstore: invalid release plan state %q", p.State)
	}
	p.RiskReasonsJSON = orEmptyJSONArray(p.RiskReasonsJSON)
	p.ItemsJSON = orEmptyJSONArray(p.ItemsJSON)
	p.MigrationVersionsJSON = orEmptyJSONArray(p.MigrationVersionsJSON)
	if p.MaxRCCycles <= 0 {
		p.MaxRCCycles = 2
	}
	return nil
}

func (s *sqlStore) PutReleasePlan(ctx context.Context, p ReleasePlan) (ReleasePlan, error) {
	if p.HubRepoID == "" {
		return ReleasePlan{}, errors.New("hubstore: release plan hub_repo_id is required")
	}
	if err := validateReleasePlan(&p); err != nil {
		return ReleasePlan{}, err
	}
	if p.PlanID == "" {
		p.PlanID = newID()
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.State == ReleasePlanFrozen {
		p.WaitingReason = ""
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = p.CreatedAt
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	_, err := s.exec(ctx, `INSERT INTO hub_release_plans (`+releasePlanCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.PlanID, p.HubRepoID, p.Archetype, p.Component, p.TrainKind, p.State, p.TargetVersion,
		p.RiskScore, p.RiskReasonsJSON, p.ItemsJSON, p.MigrationVersionsJSON, p.CollisionError,
		boolInt(p.RequiresPlanApproval), boolInt(p.RequiresPromoteApproval), boolInt(p.RequiresStaging),
		p.PlanApprovalID, p.PromoteApprovalID, p.RCTag, p.RCHeadSHA, p.RCCyclesUsed, p.MaxRCCycles,
		p.FreezeReason, p.WaitingReason, p.CreatedBy, formatTime(p.CreatedAt), formatTime(p.UpdatedAt),
	)
	switch {
	case s.d.isUnique(err):
		return ReleasePlan{}, ErrReleasePlanExists
	case s.d.isForeignKey(err):
		return ReleasePlan{}, ErrNotFound
	case err != nil:
		return ReleasePlan{}, err
	}
	return p, nil
}

func (s *sqlStore) GetReleasePlan(ctx context.Context, planID string) (ReleasePlan, error) {
	p, err := scanReleasePlan(s.queryRow(ctx, `SELECT `+releasePlanCols+` FROM hub_release_plans WHERE plan_id = ?`, planID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleasePlan{}, ErrNotFound
	}
	return p, err
}

func (s *sqlStore) ListReleasePlans(ctx context.Context, f ReleasePlanFilter) ([]ReleasePlan, error) {
	q, args := `SELECT `+releasePlanCols+` FROM hub_release_plans WHERE 1=1`, []any{}
	if f.HubRepoID != "" {
		q, args = q+` AND hub_repo_id = ?`, append(args, f.HubRepoID)
	}
	if f.Component != "" {
		q, args = q+` AND component = ?`, append(args, f.Component)
	}
	if len(f.States) > 0 {
		q += ` AND state IN ` + placeholders(len(f.States))
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	q += ` ORDER BY updated_at DESC, plan_id DESC`
	if f.Limit > 0 {
		q, args = q+` LIMIT ?`, append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleasePlan
	for rows.Next() {
		p, err := scanReleasePlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *sqlStore) releasePlanCASMiss(ctx context.Context, planID string) error {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM hub_release_plans WHERE plan_id = ?`, planID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrReleasePlanConflict
}

func (s *sqlStore) GetReleasePlanFreezeState(ctx context.Context, planID string) (string, error) {
	if planID == "" {
		return "", nil
	}
	fs, err := s.GetFlowState(ctx, ReleasePlanFreezeFlowName, planID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rec releasePlanFreezeRecord
	if err := json.Unmarshal([]byte(fs.StateJSON), &rec); err != nil {
		return "", fmt.Errorf("hubstore: unreadable release plan freeze state for %s: %w", planID, err)
	}
	return rec.From, nil
}

func (s *sqlStore) upsertPlanFreezeStateTx(ctx context.Context, tx *sql.Tx, planID, from string, now time.Time) error {
	raw, err := json.Marshal(releasePlanFreezeRecord{From: from})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, s.d.rebind(
		`INSERT INTO hub_flow_state (`+flowStateCols+`) VALUES (?, ?, 1, ?, ?)
ON CONFLICT (flow_name, state_key) DO UPDATE SET
  state_json = excluded.state_json,
  updated_at = excluded.updated_at`),
		ReleasePlanFreezeFlowName, planID, string(raw), formatTime(now))
	return err
}

func (s *sqlStore) deletePlanFreezeStateTx(ctx context.Context, tx *sql.Tx, planID string) error {
	_, err := tx.ExecContext(ctx, s.d.rebind(
		`DELETE FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`),
		ReleasePlanFreezeFlowName, planID)
	return err
}

func (s *sqlStore) UpdateReleasePlanIfState(ctx context.Context, p ReleasePlan, expectedState string) error {
	if p.PlanID == "" {
		return errors.New("hubstore: release plan plan_id is required")
	}
	if !validReleasePlanStates[expectedState] {
		return fmt.Errorf("hubstore: invalid expected release plan state %q", expectedState)
	}
	if err := validateReleasePlan(&p); err != nil {
		return err
	}
	if p.State == ReleasePlanFrozen {
		p.WaitingReason = ""
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_release_plans SET
  archetype = ?, component = ?, train_kind = ?, state = ?, target_version = ?,
  risk_score = ?, risk_reasons_json = ?, items_json = ?, migration_versions_json = ?, collision_error = ?,
  requires_plan_approval = ?, requires_promote_approval = ?, requires_staging = ?,
  plan_approval_id = ?, promote_approval_id = ?, rc_tag = ?, rc_head_sha = ?,
  rc_cycles_used = ?, max_rc_cycles = ?, freeze_reason = ?, waiting_reason = ?, updated_at = ?
WHERE plan_id = ? AND state = ?`),
		p.Archetype, p.Component, p.TrainKind, p.State, p.TargetVersion,
		p.RiskScore, p.RiskReasonsJSON, p.ItemsJSON, p.MigrationVersionsJSON, p.CollisionError,
		boolInt(p.RequiresPlanApproval), boolInt(p.RequiresPromoteApproval), boolInt(p.RequiresStaging),
		p.PlanApprovalID, p.PromoteApprovalID, p.RCTag, p.RCHeadSHA,
		p.RCCyclesUsed, p.MaxRCCycles, p.FreezeReason, p.WaitingReason, formatTime(p.UpdatedAt),
		p.PlanID, expectedState,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		_ = tx.Rollback()
		return s.releasePlanCASMiss(ctx, p.PlanID)
	}
	switch {
	case p.State == ReleasePlanFrozen && expectedState != ReleasePlanFrozen:
		if err := s.upsertPlanFreezeStateTx(ctx, tx, p.PlanID, expectedState, p.UpdatedAt); err != nil {
			return err
		}
	case expectedState == ReleasePlanFrozen && p.State != ReleasePlanFrozen:
		if err := s.deletePlanFreezeStateTx(ctx, tx, p.PlanID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlStore) FreezeQueuedReleasePlans(ctx context.Context, hubRepoID, reason string, now time.Time) (int, error) {
	if hubRepoID == "" {
		return 0, errors.New("hubstore: hub_repo_id is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	sel := `SELECT plan_id, state FROM hub_release_plans
WHERE hub_repo_id = ? AND state IN ('draft','awaiting_plan_approval','active','qualifying','awaiting_promotion_approval','promoting','soaking')`
	if s.d.postgres {
		sel += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, s.d.rebind(sel), hubRepoID)
	if err != nil {
		return 0, err
	}
	type frozenTarget struct {
		planID string
		state  string
	}
	var targets []frozenTarget
	for rows.Next() {
		var t frozenTarget
		if err := rows.Scan(&t.planID, &t.state); err != nil {
			_ = rows.Close()
			return 0, err
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, tx.Commit()
	}
	for _, t := range targets {
		if err := s.upsertPlanFreezeStateTx(ctx, tx, t.planID, t.state, now); err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_release_plans
SET state = 'frozen', freeze_reason = ?, waiting_reason = '', updated_at = ?
WHERE hub_repo_id = ? AND state IN ('draft','awaiting_plan_approval','active','qualifying','awaiting_promotion_approval','promoting','soaking')`),
		reason, formatTime(now), hubRepoID,
	)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(affected(res)), nil
}

// ---- release qualifications ----

const releaseQualCols = `qual_id, hub_repo_id, plan_id, head_sha, rc_tag, component, cycle, status,
layer1_status, layer1_duration_ms, layer2_status, layer2_duration_ms, staging_status,
golden_tier_a_status, golden_tier_b_status, golden_cost_usd, attestation_json, filed_beads_json,
waived_by, waiver_role, waiver_reason, started_at, completed_at, updated_at`

func scanReleaseQualification(sc scanner) (ReleaseQualification, error) {
	var (
		q                    ReleaseQualification
		startedAt, updatedAt string
		completedAt          sql.NullString
	)
	if err := sc.Scan(
		&q.QualID, &q.HubRepoID, &q.PlanID, &q.HeadSHA, &q.RCTag, &q.Component, &q.Cycle, &q.Status,
		&q.Layer1Status, &q.Layer1DurationMS, &q.Layer2Status, &q.Layer2DurationMS, &q.StagingStatus,
		&q.GoldenTierAStatus, &q.GoldenTierBStatus, &q.GoldenCostUSD, &q.AttestationJSON, &q.FiledBeadsJSON,
		&q.WaivedBy, &q.WaiverRole, &q.WaiverReason, &startedAt, &completedAt, &updatedAt,
	); err != nil {
		return ReleaseQualification{}, err
	}
	var err error
	if q.StartedAt, err = parseTime(startedAt); err != nil {
		return ReleaseQualification{}, err
	}
	if q.CompletedAt, err = optTime(completedAt); err != nil {
		return ReleaseQualification{}, err
	}
	q.UpdatedAt, err = parseTime(updatedAt)
	return q, err
}

func (s *sqlStore) UpsertReleaseQualification(ctx context.Context, q ReleaseQualification) (ReleaseQualification, error) {
	return s.upsertReleaseQualification(ctx, q, false)
}

func (s *sqlStore) UpsertReleaseQualificationAdmin(ctx context.Context, q ReleaseQualification) (ReleaseQualification, error) {
	return s.upsertReleaseQualification(ctx, q, true)
}

func (s *sqlStore) upsertReleaseQualification(ctx context.Context, q ReleaseQualification, allowOverwriteWaived bool) (ReleaseQualification, error) {
	switch {
	case q.HubRepoID == "":
		return ReleaseQualification{}, errors.New("hubstore: release qualification hub_repo_id is required")
	case q.HeadSHA == "":
		return ReleaseQualification{}, errors.New("hubstore: release qualification head_sha is required")
	case !validReleaseQualStatuses[q.Status]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid release qualification status %q", q.Status)
	}
	suppliedQualID := q.QualID
	if q.QualID == "" {
		q.QualID = newID()
	}
	if q.Cycle <= 0 {
		q.Cycle = 1
	}
	if q.Layer1Status == "" {
		q.Layer1Status = ReleaseCheckPending
	}
	if q.Layer2Status == "" {
		q.Layer2Status = ReleaseCheckPending
	}
	if q.StagingStatus == "" {
		q.StagingStatus = ReleaseCheckSkipped
	}
	if q.GoldenTierAStatus == "" {
		q.GoldenTierAStatus = ReleaseCheckPending
	}
	if q.GoldenTierBStatus == "" {
		q.GoldenTierBStatus = ReleaseCheckSkipped
	}
	switch {
	case !validLayerCheckStatuses[q.Layer1Status]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid layer1_status %q", q.Layer1Status)
	case !validLayerCheckStatuses[q.Layer2Status]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid layer2_status %q", q.Layer2Status)
	case !validLayerCheckStatuses[q.StagingStatus]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid staging_status %q", q.StagingStatus)
	case !validGoldenCheckStatuses[q.GoldenTierAStatus]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid golden_tier_a_status %q", q.GoldenTierAStatus)
	case !validGoldenCheckStatuses[q.GoldenTierBStatus]:
		return ReleaseQualification{}, fmt.Errorf("hubstore: invalid golden_tier_b_status %q", q.GoldenTierBStatus)
	}
	q.AttestationJSON = orEmptyJSON(q.AttestationJSON)
	q.FiledBeadsJSON = orEmptyJSONArray(q.FiledBeadsJSON)
	now := time.Now().UTC()
	if q.StartedAt.IsZero() {
		q.StartedAt = now
	}
	if q.UpdatedAt.IsZero() {
		q.UpdatedAt = now
	}
	query := `INSERT INTO hub_release_qualifications (` + releaseQualCols + `)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id, head_sha, component, cycle) DO UPDATE SET
  plan_id = excluded.plan_id,
  rc_tag = excluded.rc_tag,
  status = excluded.status,
  layer1_status = excluded.layer1_status,
  layer1_duration_ms = excluded.layer1_duration_ms,
  layer2_status = excluded.layer2_status,
  layer2_duration_ms = excluded.layer2_duration_ms,
  staging_status = excluded.staging_status,
  golden_tier_a_status = excluded.golden_tier_a_status,
  golden_tier_b_status = excluded.golden_tier_b_status,
  golden_cost_usd = excluded.golden_cost_usd,
  attestation_json = excluded.attestation_json,
  filed_beads_json = excluded.filed_beads_json,
  waived_by = excluded.waived_by,
  waiver_role = excluded.waiver_role,
  waiver_reason = excluded.waiver_reason,
  completed_at = excluded.completed_at,
  updated_at = excluded.updated_at`
	var where []string
	if !allowOverwriteWaived {
		where = append(where, "hub_release_qualifications.status <> 'waived'", "hub_release_qualifications.waived_by = ''")
	}
	if suppliedQualID != "" {
		where = append(where, "hub_release_qualifications.qual_id = excluded.qual_id")
	}
	if len(where) > 0 {
		query += "\nWHERE " + strings.Join(where, "\n  AND ")
	}
	_, err := s.exec(ctx, query,
		q.QualID, q.HubRepoID, q.PlanID, q.HeadSHA, q.RCTag, q.Component, q.Cycle, q.Status,
		q.Layer1Status, q.Layer1DurationMS, q.Layer2Status, q.Layer2DurationMS, q.StagingStatus,
		q.GoldenTierAStatus, q.GoldenTierBStatus, q.GoldenCostUSD, q.AttestationJSON, q.FiledBeadsJSON,
		q.WaivedBy, q.WaiverRole, q.WaiverReason, formatTime(q.StartedAt), optFormatTime(q.CompletedAt), formatTime(q.UpdatedAt),
	)
	if err != nil {
		if s.d.isUnique(err) {
			return ReleaseQualification{}, ErrReleaseQualConflict
		}
		if s.d.isForeignKey(err) {
			return ReleaseQualification{}, ErrNotFound
		}
		return ReleaseQualification{}, err
	}
	saved, err := scanReleaseQualification(s.queryRow(ctx,
		`SELECT `+releaseQualCols+` FROM hub_release_qualifications WHERE hub_repo_id = ? AND head_sha = ? AND component = ? AND cycle = ?`,
		q.HubRepoID, q.HeadSHA, q.Component, q.Cycle,
	))
	if err != nil {
		return ReleaseQualification{}, err
	}
	if suppliedQualID != "" && saved.QualID != suppliedQualID {
		return ReleaseQualification{}, ErrReleaseQualConflict
	}
	return saved, nil
}

func (s *sqlStore) GetReleaseQualification(ctx context.Context, qualID string) (ReleaseQualification, error) {
	q, err := scanReleaseQualification(s.queryRow(ctx, `SELECT `+releaseQualCols+` FROM hub_release_qualifications WHERE qual_id = ?`, qualID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseQualification{}, ErrNotFound
	}
	return q, err
}

func (s *sqlStore) LatestQualificationForSHA(ctx context.Context, hubRepoID, headSHA, component string) (ReleaseQualification, error) {
	q, err := scanReleaseQualification(s.queryRow(ctx,
		`SELECT `+releaseQualCols+` FROM hub_release_qualifications
WHERE hub_repo_id = ? AND head_sha = ? AND component = ?
ORDER BY CASE WHEN status = 'waived' AND waiver_role = 'admin' AND TRIM(waiver_reason) <> '' THEN 0 ELSE 1 END,
	cycle DESC, updated_at DESC LIMIT 1`,
		hubRepoID, headSHA, component,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseQualification{}, ErrNotFound
	}
	return q, err
}

func (s *sqlStore) ListReleaseQualifications(ctx context.Context, f ReleaseQualificationFilter) ([]ReleaseQualification, error) {
	q, args := `SELECT `+releaseQualCols+` FROM hub_release_qualifications WHERE 1=1`, []any{}
	if f.HubRepoID != "" {
		q, args = q+` AND hub_repo_id = ?`, append(args, f.HubRepoID)
	}
	if f.PlanID != "" {
		q, args = q+` AND plan_id = ?`, append(args, f.PlanID)
	}
	if f.HeadSHA != "" {
		q, args = q+` AND head_sha = ?`, append(args, f.HeadSHA)
	}
	if f.Component != "" {
		q, args = q+` AND component = ?`, append(args, f.Component)
	}
	if f.Status != "" {
		q, args = q+` AND status = ?`, append(args, f.Status)
	}
	q += ` ORDER BY updated_at DESC, cycle DESC, qual_id DESC`
	if f.Limit > 0 {
		q, args = q+` LIMIT ?`, append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleaseQualification
	for rows.Next() {
		item, err := scanReleaseQualification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *sqlStore) SupersedeOldQualifications(ctx context.Context, hubRepoID, component, activeHeadSHA string, now time.Time) (int, error) {
	return s.SupersedeOldQualificationsBefore(ctx, hubRepoID, component, activeHeadSHA, time.Time{}, now)
}

func (s *sqlStore) SupersedeOldQualificationsBefore(ctx context.Context, hubRepoID, component, activeHeadSHA string, observedAt, now time.Time) (int, error) {
	if hubRepoID == "" {
		return 0, errors.New("hubstore: hub_repo_id is required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	q := `UPDATE hub_release_qualifications
SET status = 'superseded', updated_at = ?
WHERE hub_repo_id = ? AND component = ? AND LOWER(head_sha) <> LOWER(?) AND status NOT IN ('superseded', 'waived') AND waived_by = ''
  AND NOT EXISTS (
    SELECT 1 FROM hub_release_plans p
    WHERE p.hub_repo_id = hub_release_qualifications.hub_repo_id
      AND p.state IN ('promoting', 'soaking')
      AND (p.component = '' OR p.component = hub_release_qualifications.component)
      AND p.rc_head_sha <> ''
      AND LOWER(p.rc_head_sha) = LOWER(hub_release_qualifications.head_sha))`
	args := []any{formatTime(now), hubRepoID, component, activeHeadSHA}
	if !observedAt.IsZero() {
		q += ` AND started_at <= ?`
		args = append(args, formatTime(observedAt))
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return int(affected(res)), nil
}

// ---- release promotions ----

const releasePromoCols = `promo_id, hub_repo_id, plan_id, release_tag, component, commit_sha, ring, status,
soak_id, origin_epic, fix_bead_id, failure_reason, started_at, completed_at, updated_at`

func scanReleasePromotion(sc scanner) (ReleasePromotion, error) {
	var (
		p                    ReleasePromotion
		startedAt, updatedAt string
		completedAt          sql.NullString
	)
	if err := sc.Scan(
		&p.PromoID, &p.HubRepoID, &p.PlanID, &p.ReleaseTag, &p.Component, &p.CommitSHA, &p.Ring, &p.Status,
		&p.SoakID, &p.OriginEpic, &p.FixBeadID, &p.FailureReason, &startedAt, &completedAt, &updatedAt,
	); err != nil {
		return ReleasePromotion{}, err
	}
	var err error
	if p.StartedAt, err = parseTime(startedAt); err != nil {
		return ReleasePromotion{}, err
	}
	if p.CompletedAt, err = optTime(completedAt); err != nil {
		return ReleasePromotion{}, err
	}
	p.UpdatedAt, err = parseTime(updatedAt)
	return p, err
}

func (s *sqlStore) UpsertReleasePromotion(ctx context.Context, p ReleasePromotion) (ReleasePromotion, error) {
	switch {
	case p.HubRepoID == "":
		return ReleasePromotion{}, errors.New("hubstore: release promotion hub_repo_id is required")
	case p.ReleaseTag == "":
		return ReleasePromotion{}, errors.New("hubstore: release promotion release_tag is required")
	case p.CommitSHA == "":
		return ReleasePromotion{}, errors.New("hubstore: release promotion commit_sha is required")
	case !validReleaseRings[p.Ring]:
		return ReleasePromotion{}, fmt.Errorf("hubstore: invalid release promotion ring %q", p.Ring)
	case !validReleasePromoStatuses[p.Status]:
		return ReleasePromotion{}, fmt.Errorf("hubstore: invalid release promotion status %q", p.Status)
	}
	if p.PromoID == "" {
		p.PromoID = newID()
	}
	now := time.Now().UTC()
	if p.StartedAt.IsZero() {
		p.StartedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	_, err := s.exec(ctx, `INSERT INTO hub_release_promotions (`+releasePromoCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (promo_id) DO UPDATE SET
  plan_id = excluded.plan_id,
  release_tag = excluded.release_tag,
  component = excluded.component,
  commit_sha = excluded.commit_sha,
  ring = excluded.ring,
  status = excluded.status,
  soak_id = excluded.soak_id,
  origin_epic = excluded.origin_epic,
  fix_bead_id = excluded.fix_bead_id,
  failure_reason = excluded.failure_reason,
  completed_at = excluded.completed_at,
  updated_at = excluded.updated_at`,
		p.PromoID, p.HubRepoID, p.PlanID, p.ReleaseTag, p.Component, p.CommitSHA, p.Ring, p.Status,
		p.SoakID, p.OriginEpic, p.FixBeadID, p.FailureReason,
		formatTime(p.StartedAt), optFormatTime(p.CompletedAt), formatTime(p.UpdatedAt),
	)
	if err != nil {
		if s.d.isForeignKey(err) {
			return ReleasePromotion{}, ErrNotFound
		}
		return ReleasePromotion{}, err
	}
	return s.GetReleasePromotion(ctx, p.PromoID)
}

func (s *sqlStore) GetReleasePromotion(ctx context.Context, promoID string) (ReleasePromotion, error) {
	p, err := scanReleasePromotion(s.queryRow(ctx, `SELECT `+releasePromoCols+` FROM hub_release_promotions WHERE promo_id = ?`, promoID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReleasePromotion{}, ErrNotFound
	}
	return p, err
}

func (s *sqlStore) ListReleasePromotions(ctx context.Context, f ReleasePromotionFilter) ([]ReleasePromotion, error) {
	q, args := `SELECT `+releasePromoCols+` FROM hub_release_promotions WHERE 1=1`, []any{}
	if f.HubRepoID != "" {
		q, args = q+` AND hub_repo_id = ?`, append(args, f.HubRepoID)
	}
	if f.PlanID != "" {
		q, args = q+` AND plan_id = ?`, append(args, f.PlanID)
	}
	if f.ReleaseTag != "" {
		q, args = q+` AND release_tag = ?`, append(args, f.ReleaseTag)
	}
	if f.Component != "" {
		q, args = q+` AND component = ?`, append(args, f.Component)
	}
	if f.Ring != "" {
		q, args = q+` AND ring = ?`, append(args, f.Ring)
	}
	if f.Status != "" {
		q, args = q+` AND status = ?`, append(args, f.Status)
	}
	q += ` ORDER BY updated_at DESC, promo_id DESC`
	if f.Limit > 0 {
		q, args = q+` LIMIT ?`, append(args, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleasePromotion
	for rows.Next() {
		item, err := scanReleasePromotion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
