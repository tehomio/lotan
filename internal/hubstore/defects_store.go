package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DeploySoak mirrors a row in hub_deploy_soaks.
type DeploySoak struct {
	SoakID         string
	HubRepoID      string
	Adapter        string
	DeployBeadID   string
	DeploySHA      string
	PreviousSHA    string
	Status         string
	ErrorCount     int
	ErrorThreshold int
	StartedAt      time.Time
	SoakEndsAt     time.Time
	CompletedAt    *time.Time
	RollbackReason string
	DetailJSON     string
}

// Defect mirrors a row in hub_defects.
type Defect struct {
	DefectID         string
	HubRepoID        string
	Fingerprint      string
	SourceKind       string
	Service          string
	Severity         string
	Status           string
	Title            string
	BeadID           string
	SoakID           string
	DeploySHA        string
	FixPRNumber      int
	FixDeploySHA     string
	FixAttempts      int
	RecurrenceCount  int
	OccurrenceCount  int
	OriginEpic       string
	OriginBead       string
	OriginCommit     string
	OriginConfidence string
	EscapeClass      string
	FirstSeenAt      time.Time
	LastSeenAt       time.Time
	ResolvedAt       *time.Time
	EvidenceJSON     string
}

// DefectFilter scopes ListDefects.
type DefectFilter struct {
	HubRepoID  string
	Status     string
	OriginEpic string
	Limit      int
}

// DefectEvent mirrors a row in hub_defect_events.
type DefectEvent struct {
	EventID     string
	DefectID    string
	HubRepoID   string
	Source      string
	SourceKind  string
	Fingerprint string
	DeploySHA   string
	SoakID      string
	Severity    string
	OccurredAt  time.Time
	IngestedAt  time.Time
	PayloadJSON string
}

// DefectRetro mirrors a row in hub_defect_retros.
type DefectRetro struct {
	RetroID       string
	DefectID      string
	HubRepoID     string
	OriginEpic    string
	EscapeStage   string
	EscapeClass   string
	Summary       string
	SiblingsFound int
	SiblingsFiled int
	Tier2Eligible bool
	Tier2BeadID   string
	CreatedAt     time.Time
	ReportJSON    string
}

// DefectStore persists deploy soaks, defects, defect events, and defect retros.
type DefectStore interface {
	UpsertDeploySoak(ctx context.Context, s DeploySoak) error
	GetDeploySoak(ctx context.Context, soakID string) (DeploySoak, error)
	ActiveDeploySoak(ctx context.Context, hubRepoID string) (DeploySoak, bool, error)
	LastHealthyDeploySoak(ctx context.Context, hubRepoID string) (DeploySoak, bool, error)
	ListDeploySoaks(ctx context.Context, hubRepoID string, limit int) ([]DeploySoak, error)

	UpsertDefect(ctx context.Context, d Defect) (Defect, error)
	GetDefect(ctx context.Context, defectID string) (Defect, error)
	GetDefectByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (Defect, error)
	ListDefects(ctx context.Context, f DefectFilter) ([]Defect, error)

	AppendDefectEvent(ctx context.Context, e DefectEvent) error
	ListDefectEvents(ctx context.Context, defectID string, limit int) ([]DefectEvent, error)
	CountDistinctFingerprintsSince(ctx context.Context, hubRepoID string, since time.Time) (int, error)

	UpsertDefectRetro(ctx context.Context, r DefectRetro) error
	ListDefectRetros(ctx context.Context, hubRepoID, originEpic string, limit int) ([]DefectRetro, error)
	CountRetrosByClassOrEpic(ctx context.Context, hubRepoID, escapeClass, originEpic string) (int, error)

	PruneDefects(ctx context.Context, hubRepoID string, olderThan time.Time) (int64, error)
}

// OpenDefectsSQLite opens a standalone SQLite defect store at path, applying
// the same migrations as Open.
func OpenDefectsSQLite(ctx context.Context, path string) (Store, error) {
	return Open(ctx, Config{Driver: DriverSQLite, DSN: path})
}

const deploySoakCols = `soak_id, hub_repo_id, adapter, deploy_bead_id, deploy_sha, previous_sha, status, error_count, error_threshold, started_at, soak_ends_at, completed_at, rollback_reason, detail_json`

func scanDeploySoak(sc scanner) (DeploySoak, error) {
	var (
		s           DeploySoak
		startedAt   string
		soakEndsAt  string
		completedAt sql.NullString
	)
	if err := sc.Scan(
		&s.SoakID, &s.HubRepoID, &s.Adapter, &s.DeployBeadID, &s.DeploySHA, &s.PreviousSHA,
		&s.Status, &s.ErrorCount, &s.ErrorThreshold, &startedAt, &soakEndsAt, &completedAt,
		&s.RollbackReason, &s.DetailJSON,
	); err != nil {
		return DeploySoak{}, err
	}
	var err error
	if s.StartedAt, err = parseTime(startedAt); err != nil {
		return DeploySoak{}, err
	}
	if s.SoakEndsAt, err = parseTime(soakEndsAt); err != nil {
		return DeploySoak{}, err
	}
	if completedAt.Valid && completedAt.String != "" {
		t, err := parseTime(completedAt.String)
		if err != nil {
			return DeploySoak{}, err
		}
		s.CompletedAt = &t
	}
	return s, nil
}

func (s *sqlStore) UpsertDeploySoak(ctx context.Context, d DeploySoak) error {
	detail := d.DetailJSON
	if detail == "" {
		detail = "{}"
	}
	var completedAt any
	if d.CompletedAt != nil {
		completedAt = formatTime(*d.CompletedAt)
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_deploy_soaks (
  soak_id, hub_repo_id, adapter, deploy_bead_id, deploy_sha, previous_sha,
  status, error_count, error_threshold, started_at, soak_ends_at, completed_at,
  rollback_reason, detail_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (soak_id) DO UPDATE SET
  adapter = excluded.adapter,
  deploy_bead_id = excluded.deploy_bead_id,
  deploy_sha = excluded.deploy_sha,
  previous_sha = excluded.previous_sha,
  status = excluded.status,
  error_count = excluded.error_count,
  error_threshold = excluded.error_threshold,
  started_at = excluded.started_at,
  soak_ends_at = excluded.soak_ends_at,
  completed_at = excluded.completed_at,
  rollback_reason = excluded.rollback_reason,
  detail_json = excluded.detail_json`,
		d.SoakID, d.HubRepoID, d.Adapter, d.DeployBeadID, d.DeploySHA, d.PreviousSHA,
		d.Status, d.ErrorCount, d.ErrorThreshold, formatTime(d.StartedAt), formatTime(d.SoakEndsAt), completedAt,
		d.RollbackReason, detail,
	)
	return err
}

func (s *sqlStore) GetDeploySoak(ctx context.Context, soakID string) (DeploySoak, error) {
	out, err := scanDeploySoak(s.queryRow(ctx, `SELECT `+deploySoakCols+` FROM hub_deploy_soaks WHERE soak_id = ?`, soakID))
	if errors.Is(err, sql.ErrNoRows) {
		return DeploySoak{}, ErrNotFound
	}
	return out, err
}

func (s *sqlStore) ActiveDeploySoak(ctx context.Context, hubRepoID string) (DeploySoak, bool, error) {
	out, err := scanDeploySoak(s.queryRow(ctx,
		`SELECT `+deploySoakCols+` FROM hub_deploy_soaks WHERE hub_repo_id = ? AND status IN ('verifying','soaking') ORDER BY started_at DESC LIMIT 1`,
		hubRepoID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return DeploySoak{}, false, nil
	}
	if err != nil {
		return DeploySoak{}, false, err
	}
	return out, true, nil
}

func (s *sqlStore) LastHealthyDeploySoak(ctx context.Context, hubRepoID string) (DeploySoak, bool, error) {
	out, err := scanDeploySoak(s.queryRow(ctx,
		`SELECT `+deploySoakCols+` FROM hub_deploy_soaks WHERE hub_repo_id = ? AND status = 'healthy' ORDER BY started_at DESC LIMIT 1`,
		hubRepoID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return DeploySoak{}, false, nil
	}
	if err != nil {
		return DeploySoak{}, false, err
	}
	return out, true, nil
}

func (s *sqlStore) ListDeploySoaks(ctx context.Context, hubRepoID string, limit int) ([]DeploySoak, error) {
	q := `SELECT ` + deploySoakCols + ` FROM hub_deploy_soaks WHERE hub_repo_id = ? ORDER BY started_at DESC`
	args := []any{hubRepoID}
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DeploySoak
	for rows.Next() {
		item, err := scanDeploySoak(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

const defectCols = `defect_id, hub_repo_id, fingerprint, source_kind, service, severity, status, title, bead_id, soak_id, deploy_sha, fix_pr_number, fix_deploy_sha, fix_attempts, recurrence_count, occurrence_count, origin_epic, origin_bead, origin_commit, origin_confidence, escape_class, first_seen_at, last_seen_at, resolved_at, evidence_json`

func scanDefect(sc scanner) (Defect, error) {
	var (
		d          Defect
		firstSeen  string
		lastSeen   string
		resolvedAt sql.NullString
	)
	if err := sc.Scan(
		&d.DefectID, &d.HubRepoID, &d.Fingerprint, &d.SourceKind, &d.Service, &d.Severity, &d.Status, &d.Title,
		&d.BeadID, &d.SoakID, &d.DeploySHA, &d.FixPRNumber, &d.FixDeploySHA, &d.FixAttempts,
		&d.RecurrenceCount, &d.OccurrenceCount, &d.OriginEpic, &d.OriginBead, &d.OriginCommit,
		&d.OriginConfidence, &d.EscapeClass, &firstSeen, &lastSeen, &resolvedAt, &d.EvidenceJSON,
	); err != nil {
		return Defect{}, err
	}
	var err error
	if d.FirstSeenAt, err = parseTime(firstSeen); err != nil {
		return Defect{}, err
	}
	if d.LastSeenAt, err = parseTime(lastSeen); err != nil {
		return Defect{}, err
	}
	if resolvedAt.Valid && resolvedAt.String != "" {
		t, err := parseTime(resolvedAt.String)
		if err != nil {
			return Defect{}, err
		}
		d.ResolvedAt = &t
	}
	if d.OriginEpic == "" && d.OriginBead == "" && d.OriginConfidence == "correlated" {
		// Migration v7 requires a non-empty origin_confidence CHECK value, so
		// UpsertDefect stores "correlated" as the placeholder for unattributed
		// rows. A real correlated origin always names an epic or bead.
		d.OriginConfidence = ""
	}
	return d, nil
}

func (s *sqlStore) UpsertDefect(ctx context.Context, d Defect) (Defect, error) {
	evidence := d.EvidenceJSON
	if evidence == "" {
		evidence = "{}"
	}
	confidence := d.OriginConfidence
	if confidence == "" {
		confidence = "correlated"
	}
	occ := d.OccurrenceCount
	if occ <= 0 {
		occ = 1
	}
	var resolvedAt any
	if d.ResolvedAt != nil {
		resolvedAt = formatTime(*d.ResolvedAt)
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_defects (
  defect_id, hub_repo_id, fingerprint, source_kind, service, severity, status, title,
  bead_id, soak_id, deploy_sha, fix_pr_number, fix_deploy_sha, fix_attempts,
  recurrence_count, occurrence_count, origin_epic, origin_bead, origin_commit,
  origin_confidence, escape_class, first_seen_at, last_seen_at, resolved_at, evidence_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, fingerprint) DO UPDATE SET
  source_kind = excluded.source_kind,
  service = excluded.service,
  severity = excluded.severity,
  status = excluded.status,
  title = excluded.title,
  bead_id = excluded.bead_id,
  soak_id = excluded.soak_id,
  deploy_sha = excluded.deploy_sha,
  fix_pr_number = excluded.fix_pr_number,
  fix_deploy_sha = excluded.fix_deploy_sha,
  fix_attempts = excluded.fix_attempts,
  recurrence_count = excluded.recurrence_count,
  occurrence_count = excluded.occurrence_count,
  origin_epic = excluded.origin_epic,
  origin_bead = excluded.origin_bead,
  origin_commit = excluded.origin_commit,
  origin_confidence = excluded.origin_confidence,
  escape_class = excluded.escape_class,
  last_seen_at = excluded.last_seen_at,
  resolved_at = excluded.resolved_at,
  evidence_json = excluded.evidence_json`,
		d.DefectID, d.HubRepoID, d.Fingerprint, d.SourceKind, d.Service, d.Severity, d.Status, d.Title,
		d.BeadID, d.SoakID, d.DeploySHA, d.FixPRNumber, d.FixDeploySHA, d.FixAttempts,
		d.RecurrenceCount, occ, d.OriginEpic, d.OriginBead, d.OriginCommit,
		confidence, d.EscapeClass, formatTime(d.FirstSeenAt), formatTime(d.LastSeenAt), resolvedAt, evidence,
	)
	if err != nil {
		return Defect{}, err
	}
	return s.GetDefectByFingerprint(ctx, d.HubRepoID, d.Fingerprint)
}

func (s *sqlStore) GetDefect(ctx context.Context, defectID string) (Defect, error) {
	out, err := scanDefect(s.queryRow(ctx, `SELECT `+defectCols+` FROM hub_defects WHERE defect_id = ?`, defectID))
	if errors.Is(err, sql.ErrNoRows) {
		return Defect{}, ErrNotFound
	}
	return out, err
}

func (s *sqlStore) GetDefectByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (Defect, error) {
	out, err := scanDefect(s.queryRow(ctx, `SELECT `+defectCols+` FROM hub_defects WHERE hub_repo_id = ? AND fingerprint = ?`, hubRepoID, fingerprint))
	if errors.Is(err, sql.ErrNoRows) {
		return Defect{}, ErrNotFound
	}
	return out, err
}

func (s *sqlStore) ListDefects(ctx context.Context, f DefectFilter) ([]Defect, error) {
	var where []string
	var args []any
	if f.HubRepoID != "" {
		where = append(where, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	if f.OriginEpic != "" {
		where = append(where, "origin_epic = ?")
		args = append(args, f.OriginEpic)
	}
	q := `SELECT ` + defectCols + ` FROM hub_defects`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY last_seen_at DESC`
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Defect
	for rows.Next() {
		item, err := scanDefect(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

const defectEventCols = `event_id, defect_id, hub_repo_id, source, source_kind, fingerprint, deploy_sha, soak_id, severity, occurred_at, ingested_at, payload_json`

func scanDefectEvent(sc scanner) (DefectEvent, error) {
	var (
		e          DefectEvent
		occurredAt string
		ingestedAt string
	)
	if err := sc.Scan(
		&e.EventID, &e.DefectID, &e.HubRepoID, &e.Source, &e.SourceKind, &e.Fingerprint,
		&e.DeploySHA, &e.SoakID, &e.Severity, &occurredAt, &ingestedAt, &e.PayloadJSON,
	); err != nil {
		return DefectEvent{}, err
	}
	var err error
	if e.OccurredAt, err = parseTime(occurredAt); err != nil {
		return DefectEvent{}, err
	}
	if e.IngestedAt, err = parseTime(ingestedAt); err != nil {
		return DefectEvent{}, err
	}
	return e, nil
}

func (s *sqlStore) AppendDefectEvent(ctx context.Context, e DefectEvent) error {
	payload := e.PayloadJSON
	if payload == "" {
		payload = "{}"
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_defect_events (
  event_id, defect_id, hub_repo_id, source, source_kind, fingerprint,
  deploy_sha, soak_id, severity, occurred_at, ingested_at, payload_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.EventID, e.DefectID, e.HubRepoID, e.Source, e.SourceKind, e.Fingerprint,
		e.DeploySHA, e.SoakID, e.Severity, formatTime(e.OccurredAt), formatTime(e.IngestedAt), payload,
	)
	return err
}

func (s *sqlStore) ListDefectEvents(ctx context.Context, defectID string, limit int) ([]DefectEvent, error) {
	q := `SELECT ` + defectEventCols + ` FROM hub_defect_events WHERE defect_id = ? ORDER BY ingested_at DESC`
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := s.query(ctx, q, defectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DefectEvent
	for rows.Next() {
		item, err := scanDefectEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *sqlStore) CountDistinctFingerprintsSince(ctx context.Context, hubRepoID string, since time.Time) (int, error) {
	var n int
	if err := s.queryRow(ctx,
		`SELECT COUNT(DISTINCT fingerprint) FROM hub_defect_events WHERE hub_repo_id = ? AND ingested_at >= ?`,
		hubRepoID, formatTime(since),
	).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

const defectRetroCols = `retro_id, defect_id, hub_repo_id, origin_epic, escape_stage, escape_class, summary, siblings_found, siblings_filed, tier2_eligible, tier2_bead_id, created_at, report_json`

func scanDefectRetro(sc scanner) (DefectRetro, error) {
	var (
		r         DefectRetro
		tier2Int  int
		createdAt string
	)
	if err := sc.Scan(
		&r.RetroID, &r.DefectID, &r.HubRepoID, &r.OriginEpic, &r.EscapeStage, &r.EscapeClass,
		&r.Summary, &r.SiblingsFound, &r.SiblingsFiled, &tier2Int, &r.Tier2BeadID, &createdAt, &r.ReportJSON,
	); err != nil {
		return DefectRetro{}, err
	}
	r.Tier2Eligible = tier2Int != 0
	var err error
	if r.CreatedAt, err = parseTime(createdAt); err != nil {
		return DefectRetro{}, err
	}
	return r, nil
}

func (s *sqlStore) UpsertDefectRetro(ctx context.Context, r DefectRetro) error {
	report := r.ReportJSON
	if report == "" {
		report = "{}"
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_defect_retros (
  retro_id, defect_id, hub_repo_id, origin_epic, escape_stage, escape_class,
  summary, siblings_found, siblings_filed, tier2_eligible, tier2_bead_id, created_at, report_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (retro_id) DO UPDATE SET
  origin_epic = excluded.origin_epic,
  escape_stage = excluded.escape_stage,
  escape_class = excluded.escape_class,
  summary = excluded.summary,
  siblings_found = excluded.siblings_found,
  siblings_filed = excluded.siblings_filed,
  tier2_eligible = excluded.tier2_eligible,
  tier2_bead_id = excluded.tier2_bead_id,
  created_at = excluded.created_at,
  report_json = excluded.report_json`,
		r.RetroID, r.DefectID, r.HubRepoID, r.OriginEpic, r.EscapeStage, r.EscapeClass,
		r.Summary, r.SiblingsFound, r.SiblingsFiled, boolInt(r.Tier2Eligible), r.Tier2BeadID, formatTime(r.CreatedAt), report,
	)
	return err
}

func (s *sqlStore) ListDefectRetros(ctx context.Context, hubRepoID, originEpic string, limit int) ([]DefectRetro, error) {
	q := `SELECT ` + defectRetroCols + ` FROM hub_defect_retros WHERE hub_repo_id = ?`
	args := []any{hubRepoID}
	if originEpic != "" {
		q += ` AND origin_epic = ?`
		args = append(args, originEpic)
	}
	q += ` ORDER BY created_at DESC`
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DefectRetro
	for rows.Next() {
		item, err := scanDefectRetro(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *sqlStore) CountRetrosByClassOrEpic(ctx context.Context, hubRepoID, escapeClass, originEpic string) (int, error) {
	var conds []string
	args := []any{hubRepoID}
	if escapeClass != "" {
		conds = append(conds, "escape_class = ?")
		args = append(args, escapeClass)
	}
	if originEpic != "" {
		conds = append(conds, "origin_epic = ?")
		args = append(args, originEpic)
	}
	if len(conds) == 0 {
		return 0, nil
	}
	q := `SELECT COUNT(*) FROM hub_defect_retros WHERE hub_repo_id = ? AND (` + strings.Join(conds, " OR ") + `)`
	var n int
	if err := s.queryRow(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *sqlStore) PruneDefects(ctx context.Context, hubRepoID string, olderThan time.Time) (int64, error) {
	cutoff := formatTime(olderThan)
	var total int64
	res, err := s.exec(ctx,
		`DELETE FROM hub_defect_events WHERE hub_repo_id = ? AND ingested_at < ?`,
		hubRepoID, cutoff,
	)
	if err != nil {
		return 0, err
	}
	total += affected(res)
	res, err = s.exec(ctx,
		`DELETE FROM hub_defects WHERE hub_repo_id = ? AND status IN ('resolved','suppressed','unreproducible') AND last_seen_at < ?`,
		hubRepoID, cutoff,
	)
	if err != nil {
		return 0, err
	}
	total += affected(res)
	return total, nil
}
