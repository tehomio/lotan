package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/redact"
)

// ErrSecretEchoBlocked is returned fail-closed by UpsertSecurityFinding,
// UpsertSecurityRotation and UpsertSecurityAudit when a persisted text field,
// detail_json or caller-supplied key/ID column carries a suspected raw
// credential. Nothing is written.
var ErrSecretEchoBlocked = errors.New("hubstore: security record contains a suspected raw credential")

// SecurityFinding is a hub_security_findings row. A finding is unique per
// (HubRepoID, Fingerprint); upserts bump OccurrenceCount.
type SecurityFinding struct {
	FindingID        string
	HubRepoID        string
	Fingerprint      string
	Kind             string // cve, secret_leak, sast, appsec_audit
	Source           string
	ExternalID       string
	Severity         string // critical, high, medium, low, info
	Status           string // open (default), triaged, pr_linked, fixed, dismissed, contained
	Title            string
	AdvisoryID       string
	PackageName      string
	Ecosystem        string
	InstalledVersion string
	FixedVersion     string
	FilePath         string
	LineNumber       int
	CommitSHA        string
	RuleID           string
	SecretType       string
	BeadID           string
	PRNumber         int
	RotationID       string
	OccurrenceCount  int
	FirstSeenAt      time.Time
	LastSeenAt       time.Time
	ResolvedAt       *time.Time
	DetailJSON       string // "{}" when empty
}

// SecurityFindingFilter narrows ListSecurityFindings. Zero fields match all.
type SecurityFindingFilter struct {
	HubRepoID string
	Kind      string
	Severity  string
	Status    string
	Source    string
}

// SecurityRotation is a hub_security_rotations row.
type SecurityRotation struct {
	RotationID   string
	HubRepoID    string
	RuleName     string
	TriggerKind  string // secret_leak, scheduled, manual
	FindingID    string
	ApprovalID   string
	Backend      string // vault_lease_revoke, vault_approle, vault_kv_v2, adapter
	TargetRef    string
	Status       string // pending_approval, running, succeeded, failed, rejected, cooldown_blocked
	VerifyPassed *bool
	Actor        string
	ErrorMessage string
	StartedAt    time.Time
	CompletedAt  *time.Time
	DetailJSON   string // "{}" when empty
}

// SecurityRotationFilter narrows ListSecurityRotations. Zero fields match all.
type SecurityRotationFilter struct {
	HubRepoID string
	RuleName  string
	Status    string
}

// SecurityAudit is a hub_security_audits row.
type SecurityAudit struct {
	AuditID           string
	HubRepoID         string
	HeadSHA           string
	TriggerKind       string // scheduled, manual
	BeadID            string
	Status            string // scheduled, completed, skipped, failed
	MatchedPathsCount int
	FindingsCount     int
	StartedAt         time.Time
	CompletedAt       *time.Time
	Summary           string
}

// SecurityStore persists security findings, containment/rotation attempts and
// periodic audit runs. Writes are zero-echo: see ErrSecretEchoBlocked.
type SecurityStore interface {
	// UpsertSecurityFinding inserts a finding, or on (hub_repo_id, fingerprint)
	// conflict increments occurrence_count, refreshes last_seen_at and the
	// observed fields, and persists the caller's status and linkage. An incoming
	// "open" (the ingest default) reopens a fixed row (clearing resolved_at) and
	// otherwise keeps the stored triage status; empty bead_id, pr_number and
	// rotation_id keep the stored values. Returns the stored row.
	UpsertSecurityFinding(ctx context.Context, f SecurityFinding) (SecurityFinding, error)
	// GetSecurityFinding returns the finding in the repo (ErrNotFound otherwise).
	GetSecurityFinding(ctx context.Context, hubRepoID, findingID string) (SecurityFinding, error)
	GetSecurityFindingByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (SecurityFinding, error)
	// ListSecurityFindings returns matching findings, most recently seen first.
	ListSecurityFindings(ctx context.Context, f SecurityFindingFilter) ([]SecurityFinding, error)
	// MarkMissingSourceFindingsFixed marks active (open, triaged, pr_linked)
	// findings of the repo, kind and source whose fingerprint is not in present
	// as fixed, stamping resolved_at. Returns the number changed.
	MarkMissingSourceFindingsFixed(ctx context.Context, hubRepoID, kind, source string, present []string, now time.Time) (int64, error)

	// UpsertSecurityRotation inserts or updates a rotation attempt by rotation_id.
	UpsertSecurityRotation(ctx context.Context, r SecurityRotation) (SecurityRotation, error)
	GetSecurityRotation(ctx context.Context, hubRepoID, rotationID string) (SecurityRotation, error)
	// LastSecurityRotationForRule returns the most recently started rotation of
	// the rule in any status (ErrNotFound when none).
	LastSecurityRotationForRule(ctx context.Context, hubRepoID, ruleName string) (SecurityRotation, error)
	// ListSecurityRotations returns matching rotations, most recently started first.
	ListSecurityRotations(ctx context.Context, f SecurityRotationFilter) ([]SecurityRotation, error)

	// UpsertSecurityAudit inserts or updates an audit run by audit_id.
	UpsertSecurityAudit(ctx context.Context, a SecurityAudit) (SecurityAudit, error)
	// LastSecurityAudit returns the most recently started audit (ErrNotFound when none).
	LastSecurityAudit(ctx context.Context, hubRepoID string) (SecurityAudit, error)
	// ListSecurityAudits returns the repo's audits, most recently started first.
	ListSecurityAudits(ctx context.Context, hubRepoID string) ([]SecurityAudit, error)

	// PruneSecurityRecords deletes terminal history older than before: fixed or
	// dismissed findings last seen before it, completed rotations started before
	// it (preserving the latest succeeded rotation per repo and rule so
	// schedules with rotate_interval longer than the retention window never lose
	// their last-succeeded anchor), and finished audits started before it
	// (preserving the latest audit per repo). Returns rows deleted. Open and
	// in-flight records are never pruned.
	PruneSecurityRecords(ctx context.Context, before time.Time) (int64, error)

	// Close releases the underlying database.
	Close() error
}

// securityTables are cleaned up by DeleteRepo.
var securityTables = []string{"hub_security_findings", "hub_security_rotations", "hub_security_audits"}

var (
	securityKinds         = enumSet("cve", "secret_leak", "sast", "appsec_audit")
	securitySeverities    = enumSet("critical", "high", "medium", "low", "info")
	securityFindingStatus = enumSet("open", "triaged", "pr_linked", "fixed", "dismissed", "contained")
	rotationTriggers      = enumSet("secret_leak", "scheduled", "manual")
	rotationBackends      = enumSet("vault_lease_revoke", "vault_approle", "vault_kv_v2", "adapter")
	rotationStatuses      = enumSet("pending_approval", "running", "succeeded", "failed", "rejected", "cooldown_blocked")
	auditTriggers         = enumSet("scheduled", "manual")
	auditStatuses         = enumSet("scheduled", "completed", "skipped", "failed")
	xoxTokenRE            = regexp.MustCompile(`xox[bp]-[A-Za-z0-9-]{8,}`)
)

func enumSet(vals ...string) map[string]bool {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return m
}

func checkEnum(field, v string, allowed map[string]bool) error {
	if !allowed[v] {
		return fmt.Errorf("hubstore: invalid %s %q", field, v)
	}
	return nil
}

// assertNoRawSecret fails closed when any field still matches a credential
// signature after redaction would have changed it.
func assertNoRawSecret(fields ...string) error {
	for _, f := range fields {
		if redact.Secrets(f) != f || xoxTokenRE.MatchString(f) {
			return ErrSecretEchoBlocked
		}
	}
	return nil
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func nullBool(b *bool) any {
	if b == nil {
		return nil
	}
	return boolInt(*b)
}

func scanNullBool(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	v := n.Int64 != 0
	return &v
}

// ---- findings ----

const findingCols = `finding_id, hub_repo_id, fingerprint, kind, source, external_id, severity, status, title, advisory_id,
package_name, ecosystem, installed_version, fixed_version, file_path, line_number, commit_sha, rule_id, secret_type,
bead_id, pr_number, rotation_id, occurrence_count, first_seen_at, last_seen_at, resolved_at, detail_json`

func scanFinding(sc scanner) (SecurityFinding, error) {
	var (
		f                   SecurityFinding
		firstSeen, lastSeen string
		resolved            sql.NullString
	)
	if err := sc.Scan(&f.FindingID, &f.HubRepoID, &f.Fingerprint, &f.Kind, &f.Source, &f.ExternalID, &f.Severity,
		&f.Status, &f.Title, &f.AdvisoryID, &f.PackageName, &f.Ecosystem, &f.InstalledVersion, &f.FixedVersion,
		&f.FilePath, &f.LineNumber, &f.CommitSHA, &f.RuleID, &f.SecretType, &f.BeadID, &f.PRNumber, &f.RotationID,
		&f.OccurrenceCount, &firstSeen, &lastSeen, &resolved, &f.DetailJSON); err != nil {
		return SecurityFinding{}, err
	}
	var err error
	if f.FirstSeenAt, err = parseTime(firstSeen); err != nil {
		return SecurityFinding{}, err
	}
	if f.LastSeenAt, err = parseTime(lastSeen); err != nil {
		return SecurityFinding{}, err
	}
	f.ResolvedAt, err = optTime(resolved)
	return f, err
}

func (s *sqlStore) UpsertSecurityFinding(ctx context.Context, f SecurityFinding) (SecurityFinding, error) {
	if f.HubRepoID == "" || f.Fingerprint == "" {
		return SecurityFinding{}, errors.New("hubstore: security finding needs hub_repo_id and fingerprint")
	}
	f.Status = orDefault(f.Status, "open")
	if err := checkEnum("finding kind", f.Kind, securityKinds); err != nil {
		return SecurityFinding{}, err
	}
	if err := checkEnum("finding severity", f.Severity, securitySeverities); err != nil {
		return SecurityFinding{}, err
	}
	if err := checkEnum("finding status", f.Status, securityFindingStatus); err != nil {
		return SecurityFinding{}, err
	}
	f.DetailJSON = orDefault(f.DetailJSON, "{}")
	if err := assertNoRawSecret(f.FindingID, f.HubRepoID, f.Fingerprint, f.Source, f.ExternalID, f.Title, f.AdvisoryID,
		f.PackageName, f.Ecosystem, f.InstalledVersion, f.FixedVersion, f.FilePath, f.CommitSHA, f.RuleID, f.SecretType,
		f.BeadID, f.RotationID, f.DetailJSON); err != nil {
		return SecurityFinding{}, err
	}
	if f.FindingID == "" {
		f.FindingID = newID()
	}
	if f.FirstSeenAt.IsZero() {
		f.FirstSeenAt = time.Now()
	}
	if f.LastSeenAt.IsZero() {
		f.LastSeenAt = f.FirstSeenAt
	}
	if f.Status == "fixed" && f.ResolvedAt == nil {
		now := time.Now()
		f.ResolvedAt = &now
	}
	// Upsert semantics (see SecurityStore.UpsertSecurityFinding):
	// status: the caller's explicit status wins, except an incoming "open"
	// (the ingest default) never clears triage state — it reopens a fixed row
	// and otherwise keeps the stored status.
	// resolved_at: kept only while status is fixed, cleared otherwise.
	// linkage (bead_id, pr_number, rotation_id): an empty incoming value keeps
	// the stored one.
	const newStatus = `CASE WHEN excluded.status = 'open' AND hub_security_findings.status <> 'fixed' THEN hub_security_findings.status ELSE excluded.status END`
	_, err := s.exec(ctx, `INSERT INTO hub_security_findings (`+findingCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id, fingerprint) DO UPDATE SET
  occurrence_count = hub_security_findings.occurrence_count + 1,
  last_seen_at = excluded.last_seen_at,
  kind = excluded.kind,
  source = excluded.source,
  external_id = excluded.external_id,
  severity = excluded.severity,
  title = excluded.title,
  advisory_id = excluded.advisory_id,
  package_name = excluded.package_name,
  ecosystem = excluded.ecosystem,
  installed_version = excluded.installed_version,
  fixed_version = excluded.fixed_version,
  file_path = excluded.file_path,
  line_number = excluded.line_number,
  commit_sha = excluded.commit_sha,
  rule_id = excluded.rule_id,
  secret_type = excluded.secret_type,
  detail_json = excluded.detail_json,
  status = `+newStatus+`,
  resolved_at = CASE WHEN (`+newStatus+`) = 'fixed' THEN COALESCE(excluded.resolved_at, hub_security_findings.resolved_at) ELSE NULL END,
  bead_id = COALESCE(NULLIF(excluded.bead_id, ''), hub_security_findings.bead_id),
  pr_number = COALESCE(NULLIF(excluded.pr_number, 0), hub_security_findings.pr_number),
  rotation_id = COALESCE(NULLIF(excluded.rotation_id, ''), hub_security_findings.rotation_id)`,
		f.FindingID, f.HubRepoID, f.Fingerprint, f.Kind, f.Source, f.ExternalID, f.Severity, f.Status, f.Title,
		f.AdvisoryID, f.PackageName, f.Ecosystem, f.InstalledVersion, f.FixedVersion, f.FilePath, f.LineNumber,
		f.CommitSHA, f.RuleID, f.SecretType, f.BeadID, f.PRNumber, f.RotationID, 1,
		formatTime(f.FirstSeenAt), formatTime(f.LastSeenAt), nullTime(f.ResolvedAt), f.DetailJSON)
	if err != nil {
		return SecurityFinding{}, err
	}
	return s.GetSecurityFindingByFingerprint(ctx, f.HubRepoID, f.Fingerprint)
}

func (s *sqlStore) GetSecurityFinding(ctx context.Context, hubRepoID, findingID string) (SecurityFinding, error) {
	return s.getFinding(ctx, `SELECT `+findingCols+` FROM hub_security_findings WHERE hub_repo_id = ? AND finding_id = ?`, hubRepoID, findingID)
}

func (s *sqlStore) GetSecurityFindingByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (SecurityFinding, error) {
	return s.getFinding(ctx, `SELECT `+findingCols+` FROM hub_security_findings WHERE hub_repo_id = ? AND fingerprint = ?`, hubRepoID, fingerprint)
}

func (s *sqlStore) getFinding(ctx context.Context, q string, args ...any) (SecurityFinding, error) {
	f, err := scanFinding(s.queryRow(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityFinding{}, ErrNotFound
	}
	return f, err
}

func (s *sqlStore) ListSecurityFindings(ctx context.Context, f SecurityFindingFilter) ([]SecurityFinding, error) {
	q := `SELECT ` + findingCols + ` FROM hub_security_findings WHERE 1=1`
	var args []any
	for _, c := range []struct{ col, val string }{{"hub_repo_id", f.HubRepoID}, {"kind", f.Kind},
		{"severity", f.Severity}, {"status", f.Status}, {"source", f.Source}} {
		if c.val != "" {
			q += " AND " + c.col + " = ?"
			args = append(args, c.val)
		}
	}
	q += ` ORDER BY last_seen_at DESC, finding_id`
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SecurityFinding
	for rows.Next() {
		v, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *sqlStore) MarkMissingSourceFindingsFixed(ctx context.Context, hubRepoID, kind, source string, present []string, now time.Time) (int64, error) {
	keep := make(map[string]bool, len(present))
	for _, fp := range present {
		keep[fp] = true
	}
	rows, err := s.query(ctx, `SELECT finding_id, fingerprint FROM hub_security_findings
WHERE hub_repo_id = ? AND kind = ? AND source = ? AND status IN ('open','triaged','pr_linked')`, hubRepoID, kind, source)
	if err != nil {
		return 0, err
	}
	var missing []string
	for rows.Next() {
		var id, fp string
		if err := rows.Scan(&id, &fp); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !keep[fp] {
			missing = append(missing, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	var changed int64
	for _, id := range missing {
		res, err := s.exec(ctx, `UPDATE hub_security_findings SET status = 'fixed', resolved_at = ?
WHERE finding_id = ? AND status IN ('open','triaged','pr_linked')`,
			formatTime(now), id)
		if err != nil {
			return changed, err
		}
		changed += affected(res)
	}
	return changed, nil
}

// ---- rotations ----

const rotationCols = `rotation_id, hub_repo_id, rule_name, trigger_kind, finding_id, approval_id, backend, target_ref, status,
verify_passed, actor, error_message, started_at, completed_at, detail_json`

func scanRotation(sc scanner) (SecurityRotation, error) {
	var (
		r         SecurityRotation
		verify    sql.NullInt64
		started   string
		completed sql.NullString
	)
	if err := sc.Scan(&r.RotationID, &r.HubRepoID, &r.RuleName, &r.TriggerKind, &r.FindingID, &r.ApprovalID,
		&r.Backend, &r.TargetRef, &r.Status, &verify, &r.Actor, &r.ErrorMessage, &started, &completed, &r.DetailJSON); err != nil {
		return SecurityRotation{}, err
	}
	r.VerifyPassed = scanNullBool(verify)
	var err error
	if r.StartedAt, err = parseTime(started); err != nil {
		return SecurityRotation{}, err
	}
	r.CompletedAt, err = optTime(completed)
	return r, err
}

func (s *sqlStore) UpsertSecurityRotation(ctx context.Context, r SecurityRotation) (SecurityRotation, error) {
	if r.HubRepoID == "" || r.RuleName == "" {
		return SecurityRotation{}, errors.New("hubstore: security rotation needs hub_repo_id and rule_name")
	}
	if err := checkEnum("rotation trigger", r.TriggerKind, rotationTriggers); err != nil {
		return SecurityRotation{}, err
	}
	if err := checkEnum("rotation backend", r.Backend, rotationBackends); err != nil {
		return SecurityRotation{}, err
	}
	if err := checkEnum("rotation status", r.Status, rotationStatuses); err != nil {
		return SecurityRotation{}, err
	}
	r.DetailJSON = orDefault(r.DetailJSON, "{}")
	if err := assertNoRawSecret(r.RotationID, r.HubRepoID, r.RuleName, r.FindingID, r.ApprovalID, r.TargetRef, r.Actor,
		r.ErrorMessage, r.DetailJSON); err != nil {
		return SecurityRotation{}, err
	}
	if r.RotationID == "" {
		r.RotationID = newID()
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now()
	}
	_, err := s.exec(ctx, `INSERT INTO hub_security_rotations (`+rotationCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (rotation_id) DO UPDATE SET
  rule_name = excluded.rule_name, trigger_kind = excluded.trigger_kind, finding_id = excluded.finding_id,
  approval_id = excluded.approval_id, backend = excluded.backend, target_ref = excluded.target_ref,
  status = excluded.status, verify_passed = excluded.verify_passed, actor = excluded.actor,
  error_message = excluded.error_message, started_at = excluded.started_at, completed_at = excluded.completed_at,
  detail_json = excluded.detail_json
WHERE hub_security_rotations.hub_repo_id = excluded.hub_repo_id`,
		r.RotationID, r.HubRepoID, r.RuleName, r.TriggerKind, r.FindingID, r.ApprovalID, r.Backend, r.TargetRef,
		r.Status, nullBool(r.VerifyPassed), r.Actor, r.ErrorMessage, formatTime(r.StartedAt), nullTime(r.CompletedAt),
		r.DetailJSON)
	if err != nil {
		return SecurityRotation{}, err
	}
	return s.GetSecurityRotation(ctx, r.HubRepoID, r.RotationID)
}

func (s *sqlStore) GetSecurityRotation(ctx context.Context, hubRepoID, rotationID string) (SecurityRotation, error) {
	r, err := scanRotation(s.queryRow(ctx, `SELECT `+rotationCols+` FROM hub_security_rotations WHERE hub_repo_id = ? AND rotation_id = ?`, hubRepoID, rotationID))
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityRotation{}, ErrNotFound
	}
	return r, err
}

func (s *sqlStore) LastSecurityRotationForRule(ctx context.Context, hubRepoID, ruleName string) (SecurityRotation, error) {
	rs, err := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: hubRepoID, RuleName: ruleName})
	if err != nil {
		return SecurityRotation{}, err
	}
	if len(rs) == 0 {
		return SecurityRotation{}, ErrNotFound
	}
	return rs[0], nil
}

func (s *sqlStore) ListSecurityRotations(ctx context.Context, f SecurityRotationFilter) ([]SecurityRotation, error) {
	q := `SELECT ` + rotationCols + ` FROM hub_security_rotations WHERE 1=1`
	var args []any
	for _, c := range []struct{ col, val string }{{"hub_repo_id", f.HubRepoID}, {"rule_name", f.RuleName}, {"status", f.Status}} {
		if c.val != "" {
			q += " AND " + c.col + " = ?"
			args = append(args, c.val)
		}
	}
	q += ` ORDER BY started_at DESC, rotation_id`
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SecurityRotation
	for rows.Next() {
		v, err := scanRotation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- audits ----

const secAuditCols = `audit_id, hub_repo_id, head_sha, trigger_kind, bead_id, status, matched_paths_count, findings_count,
started_at, completed_at, summary`

func scanAudit(sc scanner) (SecurityAudit, error) {
	var (
		a         SecurityAudit
		started   string
		completed sql.NullString
	)
	if err := sc.Scan(&a.AuditID, &a.HubRepoID, &a.HeadSHA, &a.TriggerKind, &a.BeadID, &a.Status,
		&a.MatchedPathsCount, &a.FindingsCount, &started, &completed, &a.Summary); err != nil {
		return SecurityAudit{}, err
	}
	var err error
	if a.StartedAt, err = parseTime(started); err != nil {
		return SecurityAudit{}, err
	}
	a.CompletedAt, err = optTime(completed)
	return a, err
}

func (s *sqlStore) UpsertSecurityAudit(ctx context.Context, a SecurityAudit) (SecurityAudit, error) {
	if a.HubRepoID == "" {
		return SecurityAudit{}, errors.New("hubstore: security audit needs hub_repo_id")
	}
	if err := checkEnum("audit trigger", a.TriggerKind, auditTriggers); err != nil {
		return SecurityAudit{}, err
	}
	if err := checkEnum("audit status", a.Status, auditStatuses); err != nil {
		return SecurityAudit{}, err
	}
	if err := assertNoRawSecret(a.AuditID, a.HubRepoID, a.HeadSHA, a.BeadID, a.Summary); err != nil {
		return SecurityAudit{}, err
	}
	if a.AuditID == "" {
		a.AuditID = newID()
	}
	if a.StartedAt.IsZero() {
		a.StartedAt = time.Now()
	}
	_, err := s.exec(ctx, `INSERT INTO hub_security_audits (`+secAuditCols+`)
VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (audit_id) DO UPDATE SET
  head_sha = excluded.head_sha, trigger_kind = excluded.trigger_kind, bead_id = excluded.bead_id,
  status = excluded.status, matched_paths_count = excluded.matched_paths_count,
  findings_count = excluded.findings_count, started_at = excluded.started_at,
  completed_at = excluded.completed_at, summary = excluded.summary
WHERE hub_security_audits.hub_repo_id = excluded.hub_repo_id`,
		a.AuditID, a.HubRepoID, a.HeadSHA, a.TriggerKind, a.BeadID, a.Status, a.MatchedPathsCount, a.FindingsCount,
		formatTime(a.StartedAt), nullTime(a.CompletedAt), a.Summary)
	if err != nil {
		return SecurityAudit{}, err
	}
	q := `SELECT ` + secAuditCols + ` FROM hub_security_audits WHERE hub_repo_id = ? AND audit_id = ?`
	out, err := scanAudit(s.queryRow(ctx, q, a.HubRepoID, a.AuditID))
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityAudit{}, ErrNotFound
	}
	return out, err
}

func (s *sqlStore) LastSecurityAudit(ctx context.Context, hubRepoID string) (SecurityAudit, error) {
	as, err := s.ListSecurityAudits(ctx, hubRepoID)
	if err != nil {
		return SecurityAudit{}, err
	}
	if len(as) == 0 {
		return SecurityAudit{}, ErrNotFound
	}
	return as[0], nil
}

func (s *sqlStore) ListSecurityAudits(ctx context.Context, hubRepoID string) ([]SecurityAudit, error) {
	rows, err := s.query(ctx, `SELECT `+secAuditCols+` FROM hub_security_audits WHERE hub_repo_id = ? ORDER BY started_at DESC, audit_id`, hubRepoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SecurityAudit
	for rows.Next() {
		v, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- retention and repo cleanup ----

func (s *sqlStore) PruneSecurityRecords(ctx context.Context, before time.Time) (int64, error) {
	cutoff := formatTime(before)
	var total int64
	for _, q := range []string{
		`DELETE FROM hub_security_findings WHERE last_seen_at < ? AND status IN ('fixed','dismissed')`,
		`DELETE FROM hub_security_rotations
		 WHERE started_at < ?
		   AND status NOT IN ('pending_approval','running')
		   AND (
		     status <> 'succeeded'
		     OR EXISTS (
		       SELECT 1 FROM hub_security_rotations newer
		       WHERE newer.hub_repo_id = hub_security_rotations.hub_repo_id
		         AND newer.rule_name = hub_security_rotations.rule_name
		         AND newer.status = 'succeeded'
		         AND (
		           newer.started_at > hub_security_rotations.started_at
		           OR (newer.started_at = hub_security_rotations.started_at AND newer.rotation_id > hub_security_rotations.rotation_id)
		         )
		     )
		   )`,
		`DELETE FROM hub_security_audits
		 WHERE started_at < ?
		   AND status IN ('completed','skipped','failed')
		   AND EXISTS (
		     SELECT 1 FROM hub_security_audits newer
		     WHERE newer.hub_repo_id = hub_security_audits.hub_repo_id
		       AND (
		         newer.started_at > hub_security_audits.started_at
		         OR (newer.started_at = hub_security_audits.started_at AND newer.audit_id > hub_security_audits.audit_id)
		       )
		   )`,
	} {
		res, err := s.exec(ctx, q, cutoff)
		if err != nil {
			return total, err
		}
		total += affected(res)
	}
	return total, nil
}

// deleteSecurityRows removes every security row of a repo inside tx.
func deleteSecurityRows(ctx context.Context, tx *sql.Tx, d dialect, hubRepoID string) error {
	for _, tbl := range securityTables {
		if _, err := tx.ExecContext(ctx, d.rebind(`DELETE FROM `+tbl+` WHERE hub_repo_id = ?`), hubRepoID); err != nil {
			return err
		}
	}
	return nil
}

// OpenSecuritySQLite opens a standalone SQLite security store at path (a
// filesystem path or file: URI, caller-expanded) with the same migrations and
// queries as the hub. Postgres DSNs are refused.
func OpenSecuritySQLite(ctx context.Context, path string) (SecurityStore, error) {
	p := strings.TrimSpace(path)
	if strings.HasPrefix(p, "postgres://") || strings.HasPrefix(p, "postgresql://") {
		return nil, errors.New("hubstore: OpenSecuritySQLite requires a SQLite path")
	}
	st, err := Open(ctx, Config{Driver: DriverSQLite, DSN: p})
	if err != nil {
		return nil, err
	}
	return st.(*sqlStore), nil
}
