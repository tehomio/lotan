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

// ErrIncidentLink is returned by LinkIncidentParent when the link would be
// self-referential, cross repositories, point at a missing incident, or
// create a cycle.
var ErrIncidentLink = errors.New("hubstore: invalid incident parent link")

// Default retention windows applied by PruneIncidents for a zero field.
const (
	DefaultIncidentRetention      = 90 * 24 * time.Hour
	DefaultIncidentCheckRetention = 14 * 24 * time.Hour
	DefaultNotificationRetention  = 30 * 24 * time.Hour
)

// Notification statuses used by the hold-and-flush queue.
const (
	NotificationPending    = "pending"
	NotificationHeldQuiet  = "held_quiet"
	NotificationSent       = "sent"
	NotificationFailed     = "failed"
	NotificationSuppressed = "suppressed"
)

// Incident mirrors a row in hub_incidents.
type Incident struct {
	IncidentID          string
	HubRepoID           string
	Fingerprint         string
	ParentIncidentID    string
	Source              string
	SourceKind          string
	Service             string
	CheckName           string
	Severity            string
	Status              string
	Title               string
	Summary             string
	Diagnosis           string
	RunbookRef          string
	BeadID              string
	PostmortemBeadID    string
	ApprovalID          string
	EscalationKey       string
	OccurrenceCount     int
	ResolvedCount       int
	RemediationAttempts int
	CircuitOpenUntil    *time.Time
	SuppressedBy        string
	FirstSeenAt         time.Time
	LastSeenAt          time.Time
	ResolvedAt          *time.Time
	UpdatedAt           time.Time
	EvidenceJSON        string
}

// IncidentUpsert reports what UpsertIncident did to the (repo, fingerprint)
// row. Created and Reopened are mutually exclusive; neither set means an
// existing live incident recurred.
type IncidentUpsert struct {
	Incident Incident
	Created  bool
	Reopened bool
}

// IncidentFilter scopes ListIncidents. Zero fields match everything.
type IncidentFilter struct {
	HubRepoID        string
	Statuses         []string
	ActiveOnly       bool // excludes resolved and suppressed incidents
	ParentIncidentID string
	RootsOnly        bool // only incidents without a parent
	Service          string
	SourceKind       string
	FirstSeenSince   time.Time
	Limit            int
}

// IncidentEvent mirrors a row in hub_incident_events.
type IncidentEvent struct {
	EventID    string
	IncidentID string
	HubRepoID  string
	Kind       string
	Actor      string
	Summary    string
	DetailJSON string
	OccurredAt time.Time
}

// IncidentCheck mirrors a row in hub_incident_checks.
type IncidentCheck struct {
	CheckRunID          string
	HubRepoID           string
	CheckName           string
	Plugin              string
	RunnerClientID      string
	Status              string
	Severity            string
	ConsecutiveFailures int
	SuppressedBy        string
	IncidentID          string
	DurationMS          int64
	Summary             string
	EvidenceJSON        string
	CheckedAt           time.Time
}

// IncidentAction mirrors a row in hub_incident_actions. DeadlineAt is when a
// dispatched action is abandoned (see ReconcileExpiredActions).
type IncidentAction struct {
	ActionID       string
	IncidentID     string
	HubRepoID      string
	Playbook       string
	Plugin         string
	TargetRef      string
	Tier           int
	Status         string
	ApprovalID     string
	JobID          string
	RunnerClientID string
	PreCheckOK     *bool
	PostVerifyOK   *bool
	Actor          string
	ErrorMessage   string
	ParamsJSON     string
	ResultJSON     string
	StartedAt      time.Time
	DeadlineAt     *time.Time
	CompletedAt    *time.Time
}

// IncidentActionFilter scopes ListIncidentActions. Zero fields match everything.
type IncidentActionFilter struct {
	HubRepoID  string
	IncidentID string
	Status     string
	Limit      int
}

// NotificationLog mirrors a row in hub_notification_log.
type NotificationLog struct {
	NotificationID string
	HubRepoID      string
	Notifier       string
	EventKind      string
	DedupKey       string
	Severity       string
	Status         string
	Attempts       int
	LastError      string
	PayloadJSON    string
	HoldUntil      *time.Time
	CreatedAt      time.Time
	SentAt         *time.Time
}

// NotificationFilter scopes ListNotifications. Zero fields match everything.
type NotificationFilter struct {
	HubRepoID   string
	Notifier    string
	Status      string
	OldestFirst bool // delivery-queue order instead of newest first
	Limit       int
}

// RecurringIncident is an incident with the number of resolutions recorded in
// a window.
type RecurringIncident struct {
	Incident    Incident
	Resolutions int
}

// IncidentRetention sets PruneIncidents retention. A zero field takes its
// Default* value.
type IncidentRetention struct {
	Incidents     time.Duration // resolved and suppressed incidents
	Checks        time.Duration // check runs (the latest per check is always kept)
	Notifications time.Duration // terminal (sent, failed, suppressed) notifications
}

// IncidentPruneResult counts rows removed by PruneIncidents. Events and
// actions of a pruned incident cascade with it and are not counted.
type IncidentPruneResult struct {
	Incidents     int64
	Checks        int64
	Notifications int64
}

// IncidentStore persists the incident ledger: incidents keyed by
// (hub_repo_id, fingerprint), their timelines, patrol check runs,
// remediation actions, and the outbound notification queue. Nothing here has
// a foreign key to hub_repos; DeleteRepo removes the rows explicitly.
type IncidentStore interface {
	// UpsertIncident inserts the incident or folds the observation into the
	// existing (hub_repo_id, fingerprint) row. A new row logs "detected"; a
	// live row increments occurrence_count and logs "recurred"; a resolved row
	// reopens (status open, occurrence_count+1, resolved_at cleared) and logs
	// "reopened". The existing incident_id, first_seen_at, counters, links and
	// workflow fields are preserved. Empty severity, title, summary, service,
	// check_name and evidence on the observation keep the stored values.
	UpsertIncident(ctx context.Context, in Incident) (IncidentUpsert, error)
	GetIncident(ctx context.Context, incidentID string) (Incident, error) // ErrNotFound
	GetIncidentByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (Incident, error)
	ListIncidents(ctx context.Context, f IncidentFilter) ([]Incident, error)
	// UpdateIncident writes the workflow fields (severity, status, title,
	// summary, diagnosis, runbook_ref, bead_id, postmortem_bead_id,
	// approval_id, escalation_key, remediation_attempts, circuit_open_until,
	// suppressed_by, resolved_at, evidence_json) and updated_at. It never
	// touches identity, counters, first/last seen, or the parent link. Use
	// ResolveIncident to resolve so resolved_count stays accurate.
	UpdateIncident(ctx context.Context, in Incident) error
	// UpdateActiveIncident writes the workflow fields like UpdateIncident, but
	// atomically updates the row only while its current status is neither
	// "resolved" nor "suppressed". It returns (true, nil) when updated and
	// (false, nil) when the incident is missing or already inactive.
	UpdateActiveIncident(ctx context.Context, in Incident) (bool, error)
	// ResolveIncident marks the incident resolved, increments resolved_count
	// and logs "resolved". Resolving a resolved incident is a no-op.
	ResolveIncident(ctx context.Context, incidentID, actor, summary string, now time.Time) (Incident, error)

	// LinkIncidentParent sets child.parent_incident_id and logs "correlated"
	// on the child. Re-linking to the same parent is a no-op.
	LinkIncidentParent(ctx context.Context, childID, parentID, actor, summary string, now time.Time) error
	// UnlinkIncidentParent clears the parent link (a no-op when none is set).
	UnlinkIncidentParent(ctx context.Context, childID, actor string, now time.Time) error
	ListChildIncidents(ctx context.Context, parentID string) ([]Incident, error)

	AppendIncidentEvent(ctx context.Context, e IncidentEvent) error
	ListIncidentEvents(ctx context.Context, incidentID string, limit int) ([]IncidentEvent, error)
	// CountIncidentEventsSince counts the incident's events of the given kinds
	// at or after since.
	CountIncidentEventsSince(ctx context.Context, incidentID string, kinds []string, since time.Time) (int, error)
	// ListRecurringIncidents returns the repo's incidents with at least
	// minResolutions "resolved" events at or after since, most resolved first.
	ListRecurringIncidents(ctx context.Context, hubRepoID string, since time.Time, minResolutions int) ([]RecurringIncident, error)

	AppendIncidentCheck(ctx context.Context, c IncidentCheck) error
	// ListIncidentChecks returns check runs newest first; an empty hubRepoID
	// matches every repo and an empty checkName matches every check.
	ListIncidentChecks(ctx context.Context, hubRepoID, checkName string, limit int) ([]IncidentCheck, error)
	LatestIncidentCheck(ctx context.Context, hubRepoID, checkName string) (IncidentCheck, bool, error)
	// LatestIncidentChecks returns the newest run of each check; an empty
	// hubRepoID matches every repo.
	LatestIncidentChecks(ctx context.Context, hubRepoID string) ([]IncidentCheck, error)

	UpsertIncidentAction(ctx context.Context, a IncidentAction) error
	// TransitionIncidentAction atomically updates an existing action only when
	// its current status equals expectedStatus (compare-and-swap). It returns
	// (true, nil) when the row was updated and (false, nil) when no row matched
	// (missing action_id or status already changed by a concurrent caller).
	TransitionIncidentAction(ctx context.Context, expectedStatus string, a IncidentAction) (bool, error)
	GetIncidentAction(ctx context.Context, actionID string) (IncidentAction, error) // ErrNotFound
	// GetIncidentActionByApproval returns the newest action carrying the approval id.
	GetIncidentActionByApproval(ctx context.Context, approvalID string) (IncidentAction, error)
	ListIncidentActions(ctx context.Context, f IncidentActionFilter) ([]IncidentAction, error)
	// CountIncidentActionsSince counts attempts (dispatched, succeeded, failed
	// or aborted actions) of a playbook against a target started at or after
	// since: the rolling attempt-window cap. Blocked, rejected and pending
	// rows are not attempts.
	CountIncidentActionsSince(ctx context.Context, hubRepoID, playbook, targetRef string, since time.Time) (int, error)
	// LatestIncidentAction returns the newest attempt of a playbook against a
	// target, for cooldown checks.
	LatestIncidentAction(ctx context.Context, hubRepoID, playbook, targetRef string) (IncidentAction, bool, error)
	// ConsecutiveIncidentActionFailures counts the failed or aborted attempts
	// since the last success, for exponential backoff.
	ConsecutiveIncidentActionFailures(ctx context.Context, hubRepoID, playbook, targetRef string) (int, error)
	// TripIncidentCircuit opens the incident's circuit breaker until the given
	// time and logs "circuit_tripped".
	TripIncidentCircuit(ctx context.Context, incidentID string, until time.Time, actor, summary string, now time.Time) error
	// ListCircuitOpenIncidents returns incidents whose circuit is open at now;
	// an empty hubRepoID matches every repo.
	ListCircuitOpenIncidents(ctx context.Context, hubRepoID string, now time.Time) ([]Incident, error)
	// ReconcileExpiredActions aborts actions still dispatched past deadline_at
	// (never retrying them), logs "remediation_failed" on each incident, and
	// returns the aborted rows. An empty hubRepoID matches every repo.
	ReconcileExpiredActions(ctx context.Context, hubRepoID string, now time.Time) ([]IncidentAction, error)

	// EnqueueNotification inserts the notification unless a pending, held or
	// sent row with the same (notifier, dedup_key) was created within
	// dedupWindow before n.CreatedAt (any age when dedupWindow <= 0). It
	// returns the stored row and whether this call created it. A held_quiet
	// notification must carry HoldUntil.
	EnqueueNotification(ctx context.Context, n NotificationLog, dedupWindow time.Duration) (NotificationLog, bool, error)
	GetNotification(ctx context.Context, notificationID string) (NotificationLog, error) // ErrNotFound
	ListNotifications(ctx context.Context, f NotificationFilter) ([]NotificationLog, error)
	// FlushHeldNotifications moves held_quiet rows with hold_until <= now to
	// pending and returns them, oldest hold first. Rows still inside their
	// quiet window are untouched.
	FlushHeldNotifications(ctx context.Context, now time.Time) ([]NotificationLog, error)
	// RecordNotificationAttempt increments attempts and sets the status and
	// last_error; a "sent" status stamps sent_at.
	RecordNotificationAttempt(ctx context.Context, notificationID, status, lastError string, now time.Time) error

	// PruneIncidents deletes resolved and suppressed incidents (and their
	// events and actions) past retention, check runs past retention except the
	// newest run of each (repo, check), and terminal notifications past
	// retention. Children of a pruned incident lose their parent link.
	PruneIncidents(ctx context.Context, now time.Time, r IncidentRetention) (IncidentPruneResult, error)
}

const incidentCols = `incident_id, hub_repo_id, fingerprint, parent_incident_id, source, source_kind, service, check_name, severity, status, title, summary, diagnosis, runbook_ref, bead_id, postmortem_bead_id, approval_id, escalation_key, occurrence_count, resolved_count, remediation_attempts, circuit_open_until, suppressed_by, first_seen_at, last_seen_at, resolved_at, updated_at, evidence_json`

// queryer is the read/write surface shared by *sql.DB and *sql.Tx.
type queryer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func jsonOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func scanIncident(sc scanner) (Incident, error) {
	var (
		in                           Incident
		circuit, resolved            sql.NullString
		firstSeen, lastSeen, updated string
	)
	if err := sc.Scan(
		&in.IncidentID, &in.HubRepoID, &in.Fingerprint, &in.ParentIncidentID, &in.Source, &in.SourceKind,
		&in.Service, &in.CheckName, &in.Severity, &in.Status, &in.Title, &in.Summary, &in.Diagnosis,
		&in.RunbookRef, &in.BeadID, &in.PostmortemBeadID, &in.ApprovalID, &in.EscalationKey,
		&in.OccurrenceCount, &in.ResolvedCount, &in.RemediationAttempts, &circuit, &in.SuppressedBy,
		&firstSeen, &lastSeen, &resolved, &updated, &in.EvidenceJSON,
	); err != nil {
		return Incident{}, err
	}
	var err error
	if in.CircuitOpenUntil, err = optTime(circuit); err != nil {
		return Incident{}, err
	}
	if in.ResolvedAt, err = optTime(resolved); err != nil {
		return Incident{}, err
	}
	if in.FirstSeenAt, err = parseTime(firstSeen); err != nil {
		return Incident{}, err
	}
	if in.LastSeenAt, err = parseTime(lastSeen); err != nil {
		return Incident{}, err
	}
	if in.UpdatedAt, err = parseTime(updated); err != nil {
		return Incident{}, err
	}
	return in, nil
}

func getIncidentQ(ctx context.Context, q queryer, d dialect, where string, args ...any) (Incident, error) {
	in, err := scanIncident(q.QueryRowContext(ctx, d.rebind(`SELECT `+incidentCols+` FROM hub_incidents WHERE `+where), args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Incident{}, ErrNotFound
	}
	return in, err
}

func appendIncidentEventQ(ctx context.Context, q queryer, d dialect, e IncidentEvent) error {
	if e.EventID == "" {
		e.EventID = newID()
	}
	_, err := q.ExecContext(ctx, d.rebind(`
INSERT INTO hub_incident_events (event_id, incident_id, hub_repo_id, kind, actor, summary, detail_json, occurred_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`),
		e.EventID, e.IncidentID, e.HubRepoID, e.Kind, e.Actor, e.Summary, jsonOr(e.DetailJSON, "{}"), formatTime(e.OccurredAt),
	)
	return err
}

// inTx runs fn in a transaction, rolling back on error.
func (s *sqlStore) inTx(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sqlStore) UpsertIncident(ctx context.Context, in Incident) (IncidentUpsert, error) {
	if in.HubRepoID == "" || in.Fingerprint == "" {
		return IncidentUpsert{}, errors.New("hubstore: incident requires hub_repo_id and fingerprint")
	}
	if in.FirstSeenAt.IsZero() && in.LastSeenAt.IsZero() {
		return IncidentUpsert{}, errors.New("hubstore: incident requires first_seen_at or last_seen_at")
	}
	if in.FirstSeenAt.IsZero() {
		in.FirstSeenAt = in.LastSeenAt
	}
	if in.LastSeenAt.IsZero() {
		in.LastSeenAt = in.FirstSeenAt
	}
	if in.UpdatedAt.IsZero() {
		in.UpdatedAt = in.LastSeenAt
	}
	if in.IncidentID == "" {
		in.IncidentID = newID()
	}
	if in.Status == "" {
		in.Status = "open"
	}
	if in.OccurrenceCount <= 0 {
		in.OccurrenceCount = 1
	}
	var out IncidentUpsert
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		eventKind, summary, at := "detected", in.Title, in.FirstSeenAt
		// Fold the observation into an existing row first. Empty fields keep
		// the stored value, and each statement is atomic, so concurrent
		// observers never lose an occurrence. Only when no row exists is one
		// inserted; losing that race to another inserter loops back to fold.
		for attempt := 0; ; attempt++ {
			const fold = `
  occurrence_count = occurrence_count + 1,
  last_seen_at = ?,
  updated_at = ?,
  severity = COALESCE(NULLIF(CAST(? AS TEXT), ''), severity),
  title = COALESCE(NULLIF(CAST(? AS TEXT), ''), title),
  summary = COALESCE(NULLIF(CAST(? AS TEXT), ''), summary),
  service = COALESCE(NULLIF(CAST(? AS TEXT), ''), service),
  check_name = COALESCE(NULLIF(CAST(? AS TEXT), ''), check_name),
  evidence_json = COALESCE(NULLIF(CAST(? AS TEXT), ''), evidence_json)
WHERE hub_repo_id = ? AND fingerprint = ?`
			args := []any{
				formatTime(in.LastSeenAt), formatTime(in.UpdatedAt), in.Severity, in.Title, in.Summary,
				in.Service, in.CheckName, in.EvidenceJSON, in.HubRepoID, in.Fingerprint,
			}
			res, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_incidents SET status = 'open', resolved_at = NULL,`+fold+` AND status = 'resolved'`), args...)
			if err != nil {
				return err
			}
			if affected(res) == 1 {
				out.Reopened = true
				eventKind, summary, at = "reopened", "incident reopened after recurrence", in.LastSeenAt
				break
			}
			if res, err = tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_incidents SET`+fold+` AND status <> 'resolved'`), args...); err != nil {
				return err
			}
			if affected(res) == 1 {
				eventKind, summary, at = "recurred", "incident recurred", in.LastSeenAt
				break
			}
			if attempt > 0 {
				return fmt.Errorf("hubstore: incident %s/%s vanished during upsert", in.HubRepoID, in.Fingerprint)
			}
			if res, err = tx.ExecContext(ctx, s.d.rebind(`
INSERT INTO hub_incidents (
  incident_id, hub_repo_id, fingerprint, parent_incident_id, source, source_kind, service, check_name,
  severity, status, title, summary, diagnosis, runbook_ref, bead_id, postmortem_bead_id, approval_id,
  escalation_key, occurrence_count, resolved_count, remediation_attempts, circuit_open_until,
  suppressed_by, first_seen_at, last_seen_at, resolved_at, updated_at, evidence_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (hub_repo_id, fingerprint) DO NOTHING`),
				in.IncidentID, in.HubRepoID, in.Fingerprint, in.ParentIncidentID, in.Source, in.SourceKind, in.Service, in.CheckName,
				in.Severity, in.Status, in.Title, in.Summary, in.Diagnosis, in.RunbookRef, in.BeadID, in.PostmortemBeadID, in.ApprovalID,
				in.EscalationKey, in.OccurrenceCount, in.ResolvedCount, in.RemediationAttempts, nullTime(in.CircuitOpenUntil),
				in.SuppressedBy, formatTime(in.FirstSeenAt), formatTime(in.LastSeenAt), nullTime(in.ResolvedAt), formatTime(in.UpdatedAt),
				jsonOr(in.EvidenceJSON, "{}"),
			); err != nil {
				return err
			}
			if affected(res) == 1 {
				out.Created = true
				break
			}
		}
		stored, err := getIncidentQ(ctx, tx, s.d, `hub_repo_id = ? AND fingerprint = ?`, in.HubRepoID, in.Fingerprint)
		if err != nil {
			return err
		}
		out.Incident = stored
		return appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
			IncidentID: stored.IncidentID, HubRepoID: stored.HubRepoID, Kind: eventKind, Summary: summary, OccurredAt: at,
		})
	})
	if err != nil {
		return IncidentUpsert{}, err
	}
	return out, nil
}

func (s *sqlStore) GetIncident(ctx context.Context, incidentID string) (Incident, error) {
	return getIncidentQ(ctx, s.db, s.d, `incident_id = ?`, incidentID)
}

func (s *sqlStore) GetIncidentByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (Incident, error) {
	return getIncidentQ(ctx, s.db, s.d, `hub_repo_id = ? AND fingerprint = ?`, hubRepoID, fingerprint)
}

func (s *sqlStore) queryIncidents(ctx context.Context, where string, tail string, args ...any) ([]Incident, error) {
	q := `SELECT ` + incidentCols + ` FROM hub_incidents`
	if where != "" {
		q += ` WHERE ` + where
	}
	rows, err := s.query(ctx, q+tail, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Incident
	for rows.Next() {
		in, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func limitClause(limit int) string {
	if limit > 0 {
		return fmt.Sprintf(` LIMIT %d`, limit)
	}
	return ""
}

func (s *sqlStore) ListIncidents(ctx context.Context, f IncidentFilter) ([]Incident, error) {
	var where []string
	var args []any
	if f.HubRepoID != "" {
		where = append(where, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status IN "+placeholders(len(f.Statuses)))
		for _, st := range f.Statuses {
			args = append(args, st)
		}
	}
	if f.ActiveOnly {
		where = append(where, "status NOT IN ('resolved','suppressed')")
	}
	if f.ParentIncidentID != "" {
		where = append(where, "parent_incident_id = ?")
		args = append(args, f.ParentIncidentID)
	}
	if f.RootsOnly {
		where = append(where, "parent_incident_id = ''")
	}
	if f.Service != "" {
		where = append(where, "service = ?")
		args = append(args, f.Service)
	}
	if f.SourceKind != "" {
		where = append(where, "source_kind = ?")
		args = append(args, f.SourceKind)
	}
	if !f.FirstSeenSince.IsZero() {
		where = append(where, "first_seen_at >= ?")
		args = append(args, formatTime(f.FirstSeenSince))
	}
	return s.queryIncidents(ctx, strings.Join(where, " AND "), ` ORDER BY last_seen_at DESC, incident_id`+limitClause(f.Limit), args...)
}

func (s *sqlStore) UpdateIncident(ctx context.Context, in Incident) error {
	if in.UpdatedAt.IsZero() {
		return errors.New("hubstore: UpdateIncident requires updated_at")
	}
	res, err := s.exec(ctx, `
UPDATE hub_incidents SET
  severity = ?, status = ?, title = ?, summary = ?, diagnosis = ?, runbook_ref = ?, bead_id = ?,
  postmortem_bead_id = ?, approval_id = ?, escalation_key = ?, remediation_attempts = ?,
  circuit_open_until = ?, suppressed_by = ?, resolved_at = ?, evidence_json = ?, updated_at = ?
WHERE incident_id = ?`,
		in.Severity, in.Status, in.Title, in.Summary, in.Diagnosis, in.RunbookRef, in.BeadID,
		in.PostmortemBeadID, in.ApprovalID, in.EscalationKey, in.RemediationAttempts,
		nullTime(in.CircuitOpenUntil), in.SuppressedBy, nullTime(in.ResolvedAt), jsonOr(in.EvidenceJSON, "{}"),
		formatTime(in.UpdatedAt), in.IncidentID,
	)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) UpdateActiveIncident(ctx context.Context, in Incident) (bool, error) {
	if in.UpdatedAt.IsZero() {
		return false, errors.New("hubstore: UpdateActiveIncident requires updated_at")
	}
	res, err := s.exec(ctx, `
UPDATE hub_incidents SET
  severity = ?, status = ?, title = ?, summary = ?, diagnosis = ?, runbook_ref = ?, bead_id = ?,
  postmortem_bead_id = ?, approval_id = ?, escalation_key = ?, remediation_attempts = ?,
  circuit_open_until = ?, suppressed_by = ?, resolved_at = ?, evidence_json = ?, updated_at = ?
WHERE incident_id = ? AND status NOT IN ('resolved', 'suppressed')`,
		in.Severity, in.Status, in.Title, in.Summary, in.Diagnosis, in.RunbookRef, in.BeadID,
		in.PostmortemBeadID, in.ApprovalID, in.EscalationKey, in.RemediationAttempts,
		nullTime(in.CircuitOpenUntil), in.SuppressedBy, nullTime(in.ResolvedAt), jsonOr(in.EvidenceJSON, "{}"),
		formatTime(in.UpdatedAt), in.IncidentID,
	)
	if err != nil {
		return false, err
	}
	return affected(res) > 0, nil
}

func (s *sqlStore) ResolveIncident(ctx context.Context, incidentID, actor, summary string, now time.Time) (Incident, error) {
	var out Incident
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.d.rebind(`
UPDATE hub_incidents SET status = 'resolved', resolved_at = ?, resolved_count = resolved_count + 1, updated_at = ?
WHERE incident_id = ? AND status <> 'resolved'`), formatTime(now), formatTime(now), incidentID)
		if err != nil {
			return err
		}
		in, err := getIncidentQ(ctx, tx, s.d, `incident_id = ?`, incidentID)
		if err != nil {
			return err
		}
		out = in
		if affected(res) == 0 {
			return nil
		}
		return appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
			IncidentID: in.IncidentID, HubRepoID: in.HubRepoID, Kind: "resolved", Actor: actor, Summary: summary, OccurredAt: now,
		})
	})
	if err != nil {
		return Incident{}, err
	}
	return out, nil
}

func (s *sqlStore) LinkIncidentParent(ctx context.Context, childID, parentID, actor, summary string, now time.Time) error {
	if childID == parentID {
		return fmt.Errorf("%w: incident %s cannot be its own parent", ErrIncidentLink, childID)
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		child, err := getIncidentQ(ctx, tx, s.d, `incident_id = ?`, childID)
		if err != nil {
			return err
		}
		parent, err := getIncidentQ(ctx, tx, s.d, `incident_id = ?`, parentID)
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: parent %s not found", ErrIncidentLink, parentID)
		}
		if err != nil {
			return err
		}
		if parent.HubRepoID != child.HubRepoID {
			return fmt.Errorf("%w: parent %s belongs to another repository", ErrIncidentLink, parentID)
		}
		if child.ParentIncidentID == parentID {
			return nil
		}
		// Walk the parent's ancestry: the child must not be among them.
		for cur, hops := parent, 0; cur.ParentIncidentID != ""; hops++ {
			if cur.ParentIncidentID == childID || hops > 64 {
				return fmt.Errorf("%w: %s under %s would form a cycle", ErrIncidentLink, childID, parentID)
			}
			if cur, err = getIncidentQ(ctx, tx, s.d, `incident_id = ?`, cur.ParentIncidentID); err != nil {
				if errors.Is(err, ErrNotFound) {
					break
				}
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_incidents SET parent_incident_id = ?, updated_at = ? WHERE incident_id = ?`),
			parentID, formatTime(now), childID); err != nil {
			return err
		}
		detail, err := json.Marshal(map[string]string{"parent_incident_id": parentID})
		if err != nil {
			return err
		}
		return appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
			IncidentID: childID, HubRepoID: child.HubRepoID, Kind: "correlated", Actor: actor, Summary: summary,
			DetailJSON: string(detail), OccurredAt: now,
		})
	})
}

func (s *sqlStore) UnlinkIncidentParent(ctx context.Context, childID, actor string, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		child, err := getIncidentQ(ctx, tx, s.d, `incident_id = ?`, childID)
		if err != nil {
			return err
		}
		if child.ParentIncidentID == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_incidents SET parent_incident_id = '', updated_at = ? WHERE incident_id = ?`),
			formatTime(now), childID); err != nil {
			return err
		}
		detail, err := json.Marshal(map[string]string{"parent_incident_id": child.ParentIncidentID})
		if err != nil {
			return err
		}
		return appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
			IncidentID: childID, HubRepoID: child.HubRepoID, Kind: "comment", Actor: actor,
			Summary: "parent incident link cleared", DetailJSON: string(detail), OccurredAt: now,
		})
	})
}

func (s *sqlStore) ListChildIncidents(ctx context.Context, parentID string) ([]Incident, error) {
	return s.ListIncidents(ctx, IncidentFilter{ParentIncidentID: parentID})
}

// ---- events ----

const incidentEventCols = `event_id, incident_id, hub_repo_id, kind, actor, summary, detail_json, occurred_at`

func scanIncidentEvent(sc scanner) (IncidentEvent, error) {
	var (
		e          IncidentEvent
		occurredAt string
	)
	if err := sc.Scan(&e.EventID, &e.IncidentID, &e.HubRepoID, &e.Kind, &e.Actor, &e.Summary, &e.DetailJSON, &occurredAt); err != nil {
		return IncidentEvent{}, err
	}
	var err error
	if e.OccurredAt, err = parseTime(occurredAt); err != nil {
		return IncidentEvent{}, err
	}
	return e, nil
}

func (s *sqlStore) AppendIncidentEvent(ctx context.Context, e IncidentEvent) error {
	return appendIncidentEventQ(ctx, s.db, s.d, e)
}

func (s *sqlStore) ListIncidentEvents(ctx context.Context, incidentID string, limit int) ([]IncidentEvent, error) {
	rows, err := s.query(ctx,
		`SELECT `+incidentEventCols+` FROM hub_incident_events WHERE incident_id = ? ORDER BY occurred_at DESC, event_id DESC`+limitClause(limit),
		incidentID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []IncidentEvent
	for rows.Next() {
		e, err := scanIncidentEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *sqlStore) CountIncidentEventsSince(ctx context.Context, incidentID string, kinds []string, since time.Time) (int, error) {
	if len(kinds) == 0 {
		return 0, nil
	}
	args := []any{incidentID, formatTime(since)}
	for _, k := range kinds {
		args = append(args, k)
	}
	var n int
	err := s.queryRow(ctx,
		`SELECT COUNT(*) FROM hub_incident_events WHERE incident_id = ? AND occurred_at >= ? AND kind IN `+placeholders(len(kinds)),
		args...).Scan(&n)
	return n, err
}

func (s *sqlStore) ListRecurringIncidents(ctx context.Context, hubRepoID string, since time.Time, minResolutions int) ([]RecurringIncident, error) {
	if minResolutions < 1 {
		minResolutions = 1
	}
	rows, err := s.query(ctx, `
SELECT incident_id, COUNT(*) FROM hub_incident_events
WHERE hub_repo_id = ? AND kind = 'resolved' AND occurred_at >= ?
GROUP BY incident_id HAVING COUNT(*) >= ?
ORDER BY COUNT(*) DESC, incident_id`, hubRepoID, formatTime(since), minResolutions)
	if err != nil {
		return nil, err
	}
	type tally struct {
		id string
		n  int
	}
	var tallies []tally
	for rows.Next() {
		var t tally
		if err := rows.Scan(&t.id, &t.n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		tallies = append(tallies, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]RecurringIncident, 0, len(tallies))
	for _, t := range tallies {
		in, err := s.GetIncident(ctx, t.id)
		if err != nil {
			return nil, err
		}
		out = append(out, RecurringIncident{Incident: in, Resolutions: t.n})
	}
	return out, nil
}

// ---- checks ----

const incidentCheckCols = `check_run_id, hub_repo_id, check_name, plugin, runner_client_id, status, severity, consecutive_failures, suppressed_by, incident_id, duration_ms, summary, evidence_json, checked_at`

func scanIncidentCheck(sc scanner) (IncidentCheck, error) {
	var (
		c         IncidentCheck
		checkedAt string
	)
	if err := sc.Scan(&c.CheckRunID, &c.HubRepoID, &c.CheckName, &c.Plugin, &c.RunnerClientID, &c.Status, &c.Severity,
		&c.ConsecutiveFailures, &c.SuppressedBy, &c.IncidentID, &c.DurationMS, &c.Summary, &c.EvidenceJSON, &checkedAt); err != nil {
		return IncidentCheck{}, err
	}
	var err error
	if c.CheckedAt, err = parseTime(checkedAt); err != nil {
		return IncidentCheck{}, err
	}
	return c, nil
}

func (s *sqlStore) AppendIncidentCheck(ctx context.Context, c IncidentCheck) error {
	if c.CheckRunID == "" {
		c.CheckRunID = newID()
	}
	if c.Severity == "" {
		c.Severity = "info"
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_incident_checks (
  check_run_id, hub_repo_id, check_name, plugin, runner_client_id, status, severity,
  consecutive_failures, suppressed_by, incident_id, duration_ms, summary, evidence_json, checked_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CheckRunID, c.HubRepoID, c.CheckName, c.Plugin, c.RunnerClientID, c.Status, c.Severity,
		c.ConsecutiveFailures, c.SuppressedBy, c.IncidentID, c.DurationMS, c.Summary, jsonOr(c.EvidenceJSON, "{}"), formatTime(c.CheckedAt),
	)
	return err
}

func (s *sqlStore) queryIncidentChecks(ctx context.Context, q string, args ...any) ([]IncidentCheck, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []IncidentCheck
	for rows.Next() {
		c, err := scanIncidentCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *sqlStore) ListIncidentChecks(ctx context.Context, hubRepoID, checkName string, limit int) ([]IncidentCheck, error) {
	var where []string
	var args []any
	if hubRepoID != "" {
		where = append(where, `hub_repo_id = ?`)
		args = append(args, hubRepoID)
	}
	if checkName != "" {
		where = append(where, `check_name = ?`)
		args = append(args, checkName)
	}
	q := `SELECT ` + incidentCheckCols + ` FROM hub_incident_checks`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	return s.queryIncidentChecks(ctx, q+` ORDER BY checked_at DESC, check_run_id DESC`+limitClause(limit), args...)
}

func (s *sqlStore) LatestIncidentCheck(ctx context.Context, hubRepoID, checkName string) (IncidentCheck, bool, error) {
	out, err := s.ListIncidentChecks(ctx, hubRepoID, checkName, 1)
	if err != nil || len(out) == 0 {
		return IncidentCheck{}, false, err
	}
	return out[0], true, nil
}

func (s *sqlStore) LatestIncidentChecks(ctx context.Context, hubRepoID string) ([]IncidentCheck, error) {
	if hubRepoID == "" {
		return s.queryIncidentChecks(ctx, `
SELECT `+incidentCheckCols+` FROM hub_incident_checks c
WHERE NOT EXISTS (
  SELECT 1 FROM hub_incident_checks n
  WHERE n.hub_repo_id = c.hub_repo_id AND n.check_name = c.check_name
    AND (n.checked_at > c.checked_at OR (n.checked_at = c.checked_at AND n.check_run_id > c.check_run_id)))
ORDER BY c.hub_repo_id, c.check_name`)
	}
	return s.queryIncidentChecks(ctx, `
SELECT `+incidentCheckCols+` FROM hub_incident_checks c
WHERE c.hub_repo_id = ? AND NOT EXISTS (
  SELECT 1 FROM hub_incident_checks n
  WHERE n.hub_repo_id = c.hub_repo_id AND n.check_name = c.check_name
    AND (n.checked_at > c.checked_at OR (n.checked_at = c.checked_at AND n.check_run_id > c.check_run_id)))
ORDER BY c.check_name`, hubRepoID)
}

// ---- actions ----

const incidentActionCols = `action_id, incident_id, hub_repo_id, playbook, plugin, target_ref, tier, status, approval_id, job_id, runner_client_id, pre_check_ok, post_verify_ok, actor, error_message, params_json, result_json, started_at, deadline_at, completed_at`

// attemptStatuses are the action statuses that count as a remediation attempt.
const attemptStatuses = `('dispatched','succeeded','failed','aborted')`

func scanIncidentAction(sc scanner) (IncidentAction, error) {
	var (
		a                    IncidentAction
		preOK, postOK        sql.NullInt64
		started              string
		deadline, completion sql.NullString
	)
	if err := sc.Scan(&a.ActionID, &a.IncidentID, &a.HubRepoID, &a.Playbook, &a.Plugin, &a.TargetRef, &a.Tier, &a.Status,
		&a.ApprovalID, &a.JobID, &a.RunnerClientID, &preOK, &postOK, &a.Actor, &a.ErrorMessage, &a.ParamsJSON,
		&a.ResultJSON, &started, &deadline, &completion); err != nil {
		return IncidentAction{}, err
	}
	a.PreCheckOK, a.PostVerifyOK = scanNullBool(preOK), scanNullBool(postOK)
	var err error
	if a.StartedAt, err = parseTime(started); err != nil {
		return IncidentAction{}, err
	}
	if a.DeadlineAt, err = optTime(deadline); err != nil {
		return IncidentAction{}, err
	}
	if a.CompletedAt, err = optTime(completion); err != nil {
		return IncidentAction{}, err
	}
	return a, nil
}

func (s *sqlStore) UpsertIncidentAction(ctx context.Context, a IncidentAction) error {
	if a.ActionID == "" {
		return errors.New("hubstore: incident action requires action_id")
	}
	_, err := s.exec(ctx, `
INSERT INTO hub_incident_actions (
  action_id, incident_id, hub_repo_id, playbook, plugin, target_ref, tier, status, approval_id, job_id,
  runner_client_id, pre_check_ok, post_verify_ok, actor, error_message, params_json, result_json,
  started_at, deadline_at, completed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (action_id) DO UPDATE SET
  status = excluded.status,
  approval_id = excluded.approval_id,
  job_id = excluded.job_id,
  runner_client_id = excluded.runner_client_id,
  pre_check_ok = excluded.pre_check_ok,
  post_verify_ok = excluded.post_verify_ok,
  actor = excluded.actor,
  error_message = excluded.error_message,
  params_json = excluded.params_json,
  result_json = excluded.result_json,
  started_at = excluded.started_at,
  deadline_at = excluded.deadline_at,
  completed_at = excluded.completed_at`,
		a.ActionID, a.IncidentID, a.HubRepoID, a.Playbook, a.Plugin, a.TargetRef, a.Tier, a.Status, a.ApprovalID, a.JobID,
		a.RunnerClientID, nullBool(a.PreCheckOK), nullBool(a.PostVerifyOK), a.Actor, a.ErrorMessage,
		jsonOr(a.ParamsJSON, "{}"), jsonOr(a.ResultJSON, "{}"),
		formatTime(a.StartedAt), nullTime(a.DeadlineAt), nullTime(a.CompletedAt),
	)
	return err
}

func (s *sqlStore) TransitionIncidentAction(ctx context.Context, expectedStatus string, a IncidentAction) (bool, error) {
	if a.ActionID == "" {
		return false, errors.New("hubstore: incident action requires action_id")
	}
	if expectedStatus == "" || a.Status == "" {
		return false, errors.New("hubstore: incident action transition requires expected and target status")
	}
	res, err := s.exec(ctx, `
UPDATE hub_incident_actions SET
  status = ?,
  approval_id = ?,
  job_id = ?,
  runner_client_id = ?,
  pre_check_ok = ?,
  post_verify_ok = ?,
  actor = ?,
  error_message = ?,
  params_json = ?,
  result_json = ?,
  started_at = ?,
  deadline_at = ?,
  completed_at = ?
WHERE action_id = ? AND status = ?`,
		a.Status, a.ApprovalID, a.JobID, a.RunnerClientID,
		nullBool(a.PreCheckOK), nullBool(a.PostVerifyOK), a.Actor, a.ErrorMessage,
		jsonOr(a.ParamsJSON, "{}"), jsonOr(a.ResultJSON, "{}"),
		formatTime(a.StartedAt), nullTime(a.DeadlineAt), nullTime(a.CompletedAt),
		a.ActionID, expectedStatus,
	)
	if err != nil {
		return false, err
	}
	return affected(res) > 0, nil
}

func (s *sqlStore) GetIncidentAction(ctx context.Context, actionID string) (IncidentAction, error) {
	a, err := scanIncidentAction(s.queryRow(ctx, `SELECT `+incidentActionCols+` FROM hub_incident_actions WHERE action_id = ?`, actionID))
	if errors.Is(err, sql.ErrNoRows) {
		return IncidentAction{}, ErrNotFound
	}
	return a, err
}

func (s *sqlStore) GetIncidentActionByApproval(ctx context.Context, approvalID string) (IncidentAction, error) {
	if approvalID == "" {
		return IncidentAction{}, ErrNotFound
	}
	a, err := scanIncidentAction(s.queryRow(ctx,
		`SELECT `+incidentActionCols+` FROM hub_incident_actions WHERE approval_id = ? ORDER BY started_at DESC, action_id DESC LIMIT 1`, approvalID))
	if errors.Is(err, sql.ErrNoRows) {
		return IncidentAction{}, ErrNotFound
	}
	return a, err
}

func (s *sqlStore) queryIncidentActions(ctx context.Context, q queryer, where, tail string, args ...any) ([]IncidentAction, error) {
	query := `SELECT ` + incidentActionCols + ` FROM hub_incident_actions`
	if where != "" {
		query += ` WHERE ` + where
	}
	rows, err := q.QueryContext(ctx, s.d.rebind(query+tail), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []IncidentAction
	for rows.Next() {
		a, err := scanIncidentAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *sqlStore) ListIncidentActions(ctx context.Context, f IncidentActionFilter) ([]IncidentAction, error) {
	var where []string
	var args []any
	if f.HubRepoID != "" {
		where = append(where, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.IncidentID != "" {
		where = append(where, "incident_id = ?")
		args = append(args, f.IncidentID)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	return s.queryIncidentActions(ctx, s.db, strings.Join(where, " AND "),
		` ORDER BY started_at DESC, action_id DESC`+limitClause(f.Limit), args...)
}

func (s *sqlStore) CountIncidentActionsSince(ctx context.Context, hubRepoID, playbook, targetRef string, since time.Time) (int, error) {
	var n int
	err := s.queryRow(ctx,
		`SELECT COUNT(*) FROM hub_incident_actions WHERE hub_repo_id = ? AND playbook = ? AND target_ref = ? AND started_at >= ? AND status IN `+attemptStatuses,
		hubRepoID, playbook, targetRef, formatTime(since)).Scan(&n)
	return n, err
}

func (s *sqlStore) LatestIncidentAction(ctx context.Context, hubRepoID, playbook, targetRef string) (IncidentAction, bool, error) {
	a, err := scanIncidentAction(s.queryRow(ctx,
		`SELECT `+incidentActionCols+` FROM hub_incident_actions WHERE hub_repo_id = ? AND playbook = ? AND target_ref = ? AND status IN `+attemptStatuses+
			` ORDER BY started_at DESC, action_id DESC LIMIT 1`, hubRepoID, playbook, targetRef))
	if errors.Is(err, sql.ErrNoRows) {
		return IncidentAction{}, false, nil
	}
	if err != nil {
		return IncidentAction{}, false, err
	}
	return a, true, nil
}

func (s *sqlStore) ConsecutiveIncidentActionFailures(ctx context.Context, hubRepoID, playbook, targetRef string) (int, error) {
	rows, err := s.query(ctx,
		`SELECT status FROM hub_incident_actions WHERE hub_repo_id = ? AND playbook = ? AND target_ref = ? AND status IN ('succeeded','failed','aborted')
 ORDER BY started_at DESC, action_id DESC`, hubRepoID, playbook, targetRef)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return 0, err
		}
		if st == "succeeded" {
			break
		}
		n++
	}
	return n, rows.Err()
}

func (s *sqlStore) TripIncidentCircuit(ctx context.Context, incidentID string, until time.Time, actor, summary string, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		in, err := getIncidentQ(ctx, tx, s.d, `incident_id = ?`, incidentID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_incidents SET circuit_open_until = ?, updated_at = ? WHERE incident_id = ?`),
			formatTime(until), formatTime(now), incidentID); err != nil {
			return err
		}
		detail, err := json.Marshal(map[string]string{"circuit_open_until": formatTime(until)})
		if err != nil {
			return err
		}
		return appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
			IncidentID: incidentID, HubRepoID: in.HubRepoID, Kind: "circuit_tripped", Actor: actor, Summary: summary,
			DetailJSON: string(detail), OccurredAt: now,
		})
	})
}

func (s *sqlStore) ListCircuitOpenIncidents(ctx context.Context, hubRepoID string, now time.Time) ([]Incident, error) {
	where := `circuit_open_until IS NOT NULL AND circuit_open_until > ?`
	args := []any{formatTime(now)}
	if hubRepoID != "" {
		where += ` AND hub_repo_id = ?`
		args = append(args, hubRepoID)
	}
	return s.queryIncidents(ctx, where, ` ORDER BY circuit_open_until, incident_id`, args...)
}

func (s *sqlStore) ReconcileExpiredActions(ctx context.Context, hubRepoID string, now time.Time) ([]IncidentAction, error) {
	var out []IncidentAction
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		where := `status = 'dispatched' AND deadline_at IS NOT NULL AND deadline_at < ?`
		args := []any{formatTime(now)}
		if hubRepoID != "" {
			where += ` AND hub_repo_id = ?`
			args = append(args, hubRepoID)
		}
		expired, err := s.queryIncidentActions(ctx, tx, where, ` ORDER BY started_at, action_id`, args...)
		if err != nil {
			return err
		}
		const reason = "dispatched action passed its deadline; aborted without retry"
		for _, a := range expired {
			res, err := tx.ExecContext(ctx, s.d.rebind(`
UPDATE hub_incident_actions SET status = 'aborted', completed_at = ?,
  error_message = CASE WHEN error_message = '' THEN ? ELSE error_message END
WHERE action_id = ? AND status = 'dispatched'`), formatTime(now), reason, a.ActionID)
			if err != nil {
				return err
			}
			if affected(res) == 0 {
				continue
			}
			if err := appendIncidentEventQ(ctx, tx, s.d, IncidentEvent{
				IncidentID: a.IncidentID, HubRepoID: a.HubRepoID, Kind: "remediation_failed", Actor: "reconciler",
				Summary: reason, OccurredAt: now,
			}); err != nil {
				return err
			}
			a.Status, a.CompletedAt = "aborted", &now
			if a.ErrorMessage == "" {
				a.ErrorMessage = reason
			}
			out = append(out, a)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---- notifications ----

const notificationCols = `notification_id, hub_repo_id, notifier, event_kind, dedup_key, severity, status, attempts, last_error, payload_json, hold_until, created_at, sent_at`

func scanNotification(sc scanner) (NotificationLog, error) {
	var (
		n          NotificationLog
		hold, sent sql.NullString
		createdAt  string
	)
	if err := sc.Scan(&n.NotificationID, &n.HubRepoID, &n.Notifier, &n.EventKind, &n.DedupKey, &n.Severity, &n.Status,
		&n.Attempts, &n.LastError, &n.PayloadJSON, &hold, &createdAt, &sent); err != nil {
		return NotificationLog{}, err
	}
	var err error
	if n.HoldUntil, err = optTime(hold); err != nil {
		return NotificationLog{}, err
	}
	if n.SentAt, err = optTime(sent); err != nil {
		return NotificationLog{}, err
	}
	if n.CreatedAt, err = parseTime(createdAt); err != nil {
		return NotificationLog{}, err
	}
	return n, nil
}

func (s *sqlStore) EnqueueNotification(ctx context.Context, n NotificationLog, dedupWindow time.Duration) (NotificationLog, bool, error) {
	if n.Notifier == "" || n.DedupKey == "" {
		return NotificationLog{}, false, errors.New("hubstore: notification requires notifier and dedup_key")
	}
	if n.Status == "" {
		n.Status = NotificationPending
	}
	if n.Status == NotificationHeldQuiet && n.HoldUntil == nil {
		return NotificationLog{}, false, errors.New("hubstore: held_quiet notification requires hold_until")
	}
	if n.NotificationID == "" {
		n.NotificationID = newID()
	}
	var (
		out     NotificationLog
		created bool
	)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		q := `SELECT ` + notificationCols + ` FROM hub_notification_log WHERE notifier = ? AND dedup_key = ? AND status IN ('pending','held_quiet','sent')`
		args := []any{n.Notifier, n.DedupKey}
		if dedupWindow > 0 {
			q += ` AND created_at >= ?`
			args = append(args, formatTime(n.CreatedAt.Add(-dedupWindow)))
		}
		existing, err := scanNotification(tx.QueryRowContext(ctx, s.d.rebind(q+` ORDER BY created_at DESC, notification_id DESC LIMIT 1`), args...))
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.d.rebind(`
INSERT INTO hub_notification_log (
  notification_id, hub_repo_id, notifier, event_kind, dedup_key, severity, status, attempts,
  last_error, payload_json, hold_until, created_at, sent_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			n.NotificationID, n.HubRepoID, n.Notifier, n.EventKind, n.DedupKey, n.Severity, n.Status, n.Attempts,
			n.LastError, jsonOr(n.PayloadJSON, "{}"), nullTime(n.HoldUntil), formatTime(n.CreatedAt), nullTime(n.SentAt),
		); err != nil {
			return err
		}
		created = true
		out, err = scanNotification(tx.QueryRowContext(ctx,
			s.d.rebind(`SELECT `+notificationCols+` FROM hub_notification_log WHERE notification_id = ?`), n.NotificationID))
		return err
	})
	if err != nil {
		return NotificationLog{}, false, err
	}
	return out, created, nil
}

func (s *sqlStore) GetNotification(ctx context.Context, notificationID string) (NotificationLog, error) {
	n, err := scanNotification(s.queryRow(ctx, `SELECT `+notificationCols+` FROM hub_notification_log WHERE notification_id = ?`, notificationID))
	if errors.Is(err, sql.ErrNoRows) {
		return NotificationLog{}, ErrNotFound
	}
	return n, err
}

func (s *sqlStore) ListNotifications(ctx context.Context, f NotificationFilter) ([]NotificationLog, error) {
	var where []string
	var args []any
	if f.HubRepoID != "" {
		where = append(where, "hub_repo_id = ?")
		args = append(args, f.HubRepoID)
	}
	if f.Notifier != "" {
		where = append(where, "notifier = ?")
		args = append(args, f.Notifier)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	q := `SELECT ` + notificationCols + ` FROM hub_notification_log`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	if f.OldestFirst {
		q += ` ORDER BY created_at, notification_id`
	} else {
		q += ` ORDER BY created_at DESC, notification_id DESC`
	}
	rows, err := s.query(ctx, q+limitClause(f.Limit), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []NotificationLog
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *sqlStore) FlushHeldNotifications(ctx context.Context, now time.Time) ([]NotificationLog, error) {
	var out []NotificationLog
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, s.d.rebind(`SELECT `+notificationCols+` FROM hub_notification_log
WHERE status = 'held_quiet' AND hold_until IS NOT NULL AND hold_until <= ? ORDER BY hold_until, created_at, notification_id`), formatTime(now))
		if err != nil {
			return err
		}
		var due []NotificationLog
		for rows.Next() {
			n, err := scanNotification(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			due = append(due, n)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, n := range due {
			res, err := tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_notification_log SET status = 'pending' WHERE notification_id = ? AND status = 'held_quiet'`), n.NotificationID)
			if err != nil {
				return err
			}
			if affected(res) == 1 {
				n.Status = NotificationPending
				out = append(out, n)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *sqlStore) RecordNotificationAttempt(ctx context.Context, notificationID, status, lastError string, now time.Time) error {
	var sentAt any
	if status == NotificationSent {
		sentAt = formatTime(now)
	}
	res, err := s.exec(ctx, `
UPDATE hub_notification_log SET attempts = attempts + 1, status = ?, last_error = ?, sent_at = COALESCE(CAST(? AS TEXT), sent_at)
WHERE notification_id = ?`, status, lastError, sentAt, notificationID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- retention ----

func (s *sqlStore) PruneIncidents(ctx context.Context, now time.Time, r IncidentRetention) (IncidentPruneResult, error) {
	if r.Incidents <= 0 {
		r.Incidents = DefaultIncidentRetention
	}
	if r.Checks <= 0 {
		r.Checks = DefaultIncidentCheckRetention
	}
	if r.Notifications <= 0 {
		r.Notifications = DefaultNotificationRetention
	}
	var out IncidentPruneResult
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		const expired = `status IN ('resolved','suppressed') AND last_seen_at < ?`
		cutoff := formatTime(now.Add(-r.Incidents))
		if _, err := tx.ExecContext(ctx, s.d.rebind(
			`UPDATE hub_incidents SET parent_incident_id = '' WHERE parent_incident_id IN (SELECT incident_id FROM hub_incidents WHERE `+expired+`)`), cutoff); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, s.d.rebind(`DELETE FROM hub_incidents WHERE `+expired), cutoff)
		if err != nil {
			return err
		}
		out.Incidents = affected(res)
		// The newest run of each (repo, check) survives so failure streaks do.
		res, err = tx.ExecContext(ctx, s.d.rebind(`
DELETE FROM hub_incident_checks WHERE checked_at < ? AND EXISTS (
  SELECT 1 FROM hub_incident_checks n
  WHERE n.hub_repo_id = hub_incident_checks.hub_repo_id AND n.check_name = hub_incident_checks.check_name
    AND (n.checked_at > hub_incident_checks.checked_at
      OR (n.checked_at = hub_incident_checks.checked_at AND n.check_run_id > hub_incident_checks.check_run_id)))`),
			formatTime(now.Add(-r.Checks)))
		if err != nil {
			return err
		}
		out.Checks = affected(res)
		res, err = tx.ExecContext(ctx, s.d.rebind(
			`DELETE FROM hub_notification_log WHERE status IN ('sent','failed','suppressed') AND created_at < ?`),
			formatTime(now.Add(-r.Notifications)))
		if err != nil {
			return err
		}
		out.Notifications = affected(res)
		return nil
	})
	if err != nil {
		return IncidentPruneResult{}, err
	}
	return out, nil
}
