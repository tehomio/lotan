// Package hubstore is the lotan-server hub's persistent store: registered
// repos, drains, dispatch leases, per-worker bearer tokens and server-backed
// supervisor state (approvals, action audit, release train, reset counters,
// Vault lease accessors).
//
// Two backends share one query layer: SQLite (the default, modernc.org/sqlite
// with WAL and foreign keys) and Postgres (pgx/v5 through database/sql, with
// "?" placeholders rebound to "$N"). The schema is forward-only and numbered
// (see migrations.go); every hub-shared row is keyed by the canonical
// cross-host hub_repo_id.
//
// Invariants enforced in the database, not in callers:
//   - at most one non-terminal lease (pending_ack, active, completing) per
//     (hub_repo_id, bead_id), via a partial unique index;
//   - fencing_token of a new lease is one greater than any lease currently
//     recorded for the bead, computed in the inserting statement (a deleted
//     pending_ack rollback was never dispatched, so its token may be reused);
//   - bearer tokens are stored only as lowercase hex SHA-256 hashes.
//
// All timestamps are stored as fixed-width RFC 3339 UTC text (nanosecond
// digits, always nine) so lexical comparison is chronological; callers see
// time.Time. fencing_token is exposed as uint32 to match the wire type.
//
// V1 assumes a single active writer per store (design §12).
package hubstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/model"
)

// Driver names accepted by Config.Driver.
const (
	DriverSQLite   = "sqlite"
	DriverPostgres = "postgres"
)

// Typed errors callers branch on.
var (
	// ErrNotFound is returned when a repo or drain row does not exist.
	ErrNotFound = errors.New("hubstore: not found")
	// ErrRepoPinned is returned by UpsertRepo when a non-override write targets a
	// repo pinned by static server config (config_override = 1).
	ErrRepoPinned = errors.New("hubstore: repo is pinned by server config")
	// ErrActiveLeaseExists is returned by CreateLease when a pending_ack, active
	// or completing lease already exists for the (hub_repo_id, bead_id).
	ErrActiveLeaseExists = errors.New("hubstore: an active lease already exists for this bead")
	// ErrLeaseNotFound is returned when no lease matches the id (or, for
	// ActiveLease, when the bead has no non-terminal lease).
	ErrLeaseNotFound = errors.New("hubstore: lease not found")
	// ErrLeaseFenced is returned by a compare-and-set lease write whose fencing
	// token or required current state does not match the stored row.
	ErrLeaseFenced = errors.New("hubstore: lease fencing token or state mismatch")
	// ErrTokenExists is returned when a token name or hash is already in use.
	ErrTokenExists = errors.New("hubstore: token name or hash already exists")
	// ErrTokenNotFound is returned when no (active) token matches.
	ErrTokenNotFound = errors.New("hubstore: token not found")
	// ErrReleaseOwnerConflict is returned by SetReleaseOwner when
	// expectedGeneration does not match the current stored generation.
	ErrReleaseOwnerConflict = errors.New("hubstore: release owner generation mismatch")
	// ErrReleaseTrainConflict is returned by UpsertReleaseTrainIfUpdatedAt and
	// UpsertReleaseTrainRunHoldIfUpdatedAt when another writer updated the
	// hub_release_train row since it was read.
	ErrReleaseTrainConflict = errors.New("hubstore: release train updated concurrently")
)

// Config selects and locates the backing database.
type Config struct {
	// Driver is "sqlite" (default when empty) or "postgres". A DSN starting with
	// postgres:// or postgresql:// selects Postgres regardless of Driver.
	Driver string
	// DSN is a SQLite file path (or file: URI), or a Postgres connection URL.
	// Callers expand "~" before opening.
	DSN string
}

// LeaseState is a hub lease's lifecycle state.
type LeaseState string

// Lease states (design §7). The first three are non-terminal and count toward
// the single-active-lease-per-bead invariant.
const (
	LeasePendingAck  LeaseState = "pending_ack"
	LeaseActive      LeaseState = "active"
	LeaseCompleting  LeaseState = "completing"
	LeaseReleased    LeaseState = "released"
	LeaseExpired     LeaseState = "expired"
	LeaseAborted     LeaseState = "aborted"
	activeStatesList            = "'pending_ack', 'active', 'completing'"
)

// Token roles and sources.
const (
	RoleWorker     = "worker"
	RoleAdmin      = "admin"
	RoleSupervisor = "supervisor"
	// RoleViewer and RoleOperator are session-only roles (see SessionStore):
	// they are not valid for a bearer token.
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	SourceDB     = "db"
	SourceConfig = "config"
)

// Repo is a hub_repos row.
type Repo struct {
	HubRepoID      string
	RepoName       string
	DoltHost       string
	DoltPort       int
	DoltDatabase   string
	DoltPrefix     string
	GitRemoteURL   string
	DefaultBranch  string // "main" when empty on write
	ConfigOverride bool   // pinned by static server config; workers cannot overwrite
	UpdatedAt      time.Time
}

// Drain is a hub_drains row.
type Drain struct {
	HubRepoID     string
	BeadID        string
	Kind          string // "epic" or "bead"
	Rank          int
	MaxPriority   *int
	Note          string
	SetBy         string
	SetAt         time.Time
	Allowed       []string            // no-auto override bead IDs
	Closeout      *model.EpicCloseout // nil when none
	CloseoutFails int
}

// NextDrainRank is one past the highest rank in existing.
func NextDrainRank(existing []Drain) int {
	rank := 0
	for _, e := range existing {
		rank = max(rank, e.Rank+1)
	}
	return rank
}

// Lease is a hub_leases row.
type Lease struct {
	LeaseID         string
	HubRepoID       string
	BeadID          string
	WorkerClientID  string
	WorkerSessionID string
	FencingToken    uint32
	State           LeaseState
	Workflow        string
	TargetBranch    string
	DrainEpic       string
	ClaimedAt       time.Time
	ExpiresAt       time.Time
	UpdatedAt       time.Time
	ReleaseReason   string
	// ReportOutcome and ReportDetail hold the worker's LeaseReport saved when
	// the lease entered completing; empty until then. The hub re-applies a
	// completing lease's saved report until the tracker accepts it.
	ReportOutcome string
	ReportDetail  string
}

// NewLease is the input to CreateLease. The lease starts pending_ack; its
// fencing token is assigned by the store.
type NewLease struct {
	LeaseID         string // generated when empty
	HubRepoID       string
	BeadID          string
	WorkerClientID  string
	WorkerSessionID string
	Workflow        string // "build" when empty
	TargetBranch    string
	DrainEpic       string
	Now             time.Time
	ExpiresAt       time.Time
}

// LeaseTransition is a compare-and-set state change: it applies only when the
// stored fencing token equals Fencing and the stored state is one of From.
type LeaseTransition struct {
	LeaseID string
	Fencing uint32
	From    []LeaseState
	To      LeaseState
	Reason  string // stored as release_reason
	Now     time.Time
	// ExpiresAt, when non-nil, also refreshes expires_at (pending_ack -> active).
	ExpiresAt *time.Time
	// Report, when non-nil, also saves the worker's report in the same
	// fenced write (active -> completing).
	Report *LeaseReport
}

// LeaseReport is a worker's lease outcome saved on a completing lease.
type LeaseReport struct {
	Outcome string
	Detail  string
}

// LeaseFilter narrows ListLeases. Zero fields match everything.
type LeaseFilter struct {
	HubRepoID string
	States    []LeaseState
}

// Token is a hub_tokens row. The raw secret is never stored.
type Token struct {
	TokenID    string
	Name       string
	TokenHash  string // lowercase hex SHA-256 of the raw secret
	Role       string
	Repos      []string // "owner/repo" entries or ["*"]
	Source     string
	CreatedAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
}

// NewToken is the input to CreateToken (source "db"). Callers hash the raw
// secret with HashToken and discard it.
type NewToken struct {
	TokenID   string // generated when empty
	Name      string
	TokenHash string
	Role      string
	Repos     []string
	Now       time.Time
}

// ConfigToken is one declaratively configured token for SyncConfigTokens.
type ConfigToken struct {
	Name      string
	TokenHash string
	Role      string
	Repos     []string
}

// Store is the hub's persistent state. Implementations are safe for concurrent
// use.
type Store interface {
	// UpsertRepo inserts or updates a repo. A write with ConfigOverride=false
	// against a pinned row returns ErrRepoPinned and changes nothing.
	UpsertRepo(ctx context.Context, r Repo) error
	GetRepo(ctx context.Context, hubRepoID string) (Repo, error) // ErrNotFound
	ListRepos(ctx context.Context) ([]Repo, error)               // by hub_repo_id
	// DeleteRepo removes a repo and, by cascade, its drains and leases, and
	// deletes its security findings, rotations and audits in the same tx.
	DeleteRepo(ctx context.Context, hubRepoID string) error // ErrNotFound

	// ListDrains returns a repo's drains ordered by rank then bead id.
	ListDrains(ctx context.Context, hubRepoID string) ([]Drain, error)
	// PutDrain inserts a drain or updates its kind/rank/max_priority/note/set_by/
	// set_at; an existing row's allowed list and closeout state are preserved.
	// ErrNotFound when the repo does not exist.
	PutDrain(ctx context.Context, d Drain) error
	RemoveDrain(ctx context.Context, hubRepoID, beadID string) error // ErrNotFound
	SetDrainAllowed(ctx context.Context, hubRepoID, beadID string, allowed []string) error
	// SetDrainCloseout persists (or, with nil, clears) the drain's EpicCloseout
	// and closeout failure count.
	SetDrainCloseout(ctx context.Context, hubRepoID, beadID string, c *model.EpicCloseout, fails int) error

	// CreateLease inserts a pending_ack lease with fencing_token one greater
	// than any lease currently recorded for (hub_repo_id, bead_id); a deleted
	// pending_ack rollback was never dispatched, so its token may be reused.
	// ErrActiveLeaseExists when a non-terminal lease exists; ErrNotFound when
	// the repo does not exist.
	CreateLease(ctx context.Context, l NewLease) (Lease, error)
	GetLease(ctx context.Context, leaseID string) (Lease, error) // ErrLeaseNotFound
	// ActiveLease returns the bead's non-terminal lease (ErrLeaseNotFound if none).
	ActiveLease(ctx context.Context, hubRepoID, beadID string) (Lease, error)
	ListLeases(ctx context.Context, f LeaseFilter) ([]Lease, error)
	// TransitionLease is a compare-and-set: ErrLeaseNotFound if the lease does
	// not exist, ErrLeaseFenced if the fencing token or current state mismatch.
	TransitionLease(ctx context.Context, t LeaseTransition) error
	// RenewLease extends an active lease's expires_at under the same fencing
	// check (ErrLeaseNotFound / ErrLeaseFenced).
	RenewLease(ctx context.Context, leaseID string, fencing uint32, expiresAt, now time.Time) error
	// ExpiredLeases returns pending_ack/active leases with expires_at < now,
	// oldest first. A completing lease never expires: it keeps its bead and
	// holds a saved report the hub has yet to apply.
	ExpiredLeases(ctx context.Context, now time.Time) ([]Lease, error)
	// DeleteLease removes a pending_ack lease (rollback after a failed Dolt
	// claim). ErrLeaseNotFound when it does not exist or is no longer pending_ack.
	DeleteLease(ctx context.Context, leaseID string) error

	// CreateToken stores a source="db" token. ErrTokenExists on duplicate name or hash.
	CreateToken(ctx context.Context, t NewToken) (Token, error)
	// LookupTokenByHash returns the non-revoked token with that hash (ErrTokenNotFound otherwise).
	LookupTokenByHash(ctx context.Context, hash string) (Token, error)
	ListTokens(ctx context.Context) ([]Token, error) // includes revoked
	// RevokeToken revokes by token id or name; revoking an already revoked token
	// is a no-op. ErrTokenNotFound when nothing matches.
	RevokeToken(ctx context.Context, idOrName string, now time.Time) error
	TouchTokenUsed(ctx context.Context, tokenID string, now time.Time) error
	// SyncConfigTokens reconciles source="config" tokens with the declared set:
	// it upserts (un-revoking) declared tokens, revokes config tokens absent
	// from the set, and never touches source="db" tokens. Idempotent. A declared
	// name or hash that collides with a db token yields ErrTokenExists.
	SyncConfigTokens(ctx context.Context, tokens []ConfigToken, now time.Time) error

	SupervisorStateStore
	SecurityStore
	DevOpsStore
	DefectStore
	IncidentStore
	ReleasePipelineStore
	ReleaseRunStore
	SessionStore

	// GetReleaseOwner returns the repository's release owner record from
	// hub_flow_state (flow_name = "release-owner"). ErrNotFound means no admin
	// owns the release (the supervisor owns it by default). A corrupt or
	// unreadable record returns a non-ErrNotFound error.
	GetReleaseOwner(ctx context.Context, hubRepoID string) (ReleaseOwner, error)
	// SetReleaseOwner writes or updates the repository's release owner record
	// atomically with an optional expected-generation check. When
	// ExpectedGeneration is non-nil and does not match the stored generation (0
	// when absent), it returns ErrReleaseOwnerConflict without modifying the
	// record.
	SetReleaseOwner(ctx context.Context, u ReleaseOwnerUpdate) (ReleaseOwner, error)
	// TouchReleaseOwner updates lastActiveAt on an existing release owner
	// record without changing generation or takenAt. It is a no-op when no
	// record exists.
	TouchReleaseOwner(ctx context.Context, hubRepoID string, now time.Time) error
	// DeleteReleaseOwner removes the repository's release owner record,
	// returning ownership to the supervisor. Idempotent.
	DeleteReleaseOwner(ctx context.Context, hubRepoID string) error

	Close() error
}

// HashToken returns the lowercase hex SHA-256 of a raw bearer secret: the only
// form in which a token is stored or looked up.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// timeLayout is a fixed-width UTC layout (always nine fractional digits), so
// stored text sorts chronologically. RFC3339Nano trims zeros and would not.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("hubstore: bad stored timestamp %q: %w", s, err)
	}
	return t, nil
}

// dialect captures the few SQL differences between backends.
type dialect struct{ postgres bool }

func (d dialect) rebind(q string) string {
	if d.postgres {
		return rebindQuestion(q)
	}
	return q
}

func (d dialect) isUnique(err error) bool {
	if d.postgres {
		return pgViolation(err, pgUniqueViolation)
	}
	return sqliteConstraintError(err, "UNIQUE constraint failed")
}

func (d dialect) isForeignKey(err error) bool {
	if d.postgres {
		return pgViolation(err, pgForeignKeyViolation)
	}
	return sqliteConstraintError(err, "FOREIGN KEY constraint failed")
}

// Open connects to the configured database and applies pending migrations.
func Open(ctx context.Context, cfg Config) (Store, error) {
	db, d, err := openDB(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db, d, time.Now()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &sqlStore{db: db, d: d}, nil
}

func openDB(ctx context.Context, cfg Config) (*sql.DB, dialect, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	dsn := strings.TrimSpace(cfg.DSN)
	switch {
	case driver == DriverPostgres, strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		db, err := openPostgres(ctx, dsn)
		if err != nil {
			return nil, dialect{}, err
		}
		return db, dialect{postgres: true}, nil
	case driver == "" || driver == DriverSQLite:
		db, err := openSQLite(ctx, dsn)
		if err != nil {
			return nil, dialect{}, err
		}
		return db, dialect{}, nil
	default:
		return nil, dialect{}, fmt.Errorf("hubstore: unsupported driver %q (want sqlite or postgres)", cfg.Driver)
	}
}

type sqlStore struct {
	db *sql.DB
	d  dialect
}

func (s *sqlStore) Close() error { return s.db.Close() }

func (s *sqlStore) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.d.rebind(q), args...)
}

func (s *sqlStore) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.d.rebind(q), args...)
}

func (s *sqlStore) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.d.rebind(q), args...)
}

func affected(res sql.Result) int64 {
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("hubstore: crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

type scanner interface{ Scan(dest ...any) error }

func placeholders(n int) string {
	if n == 0 {
		return "()"
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func marshalList(v []string) (string, error) {
	if v == nil {
		v = []string{}
	}
	b, err := json.Marshal(v)
	return string(b), err
}

// ---- repos ----

const repoCols = `hub_repo_id, repo_name, dolt_host, dolt_port, dolt_database, dolt_prefix, git_remote_url, default_branch, config_override, updated_at`

func scanRepo(sc scanner) (Repo, error) {
	var (
		r        Repo
		override int
		updated  string
	)
	if err := sc.Scan(&r.HubRepoID, &r.RepoName, &r.DoltHost, &r.DoltPort, &r.DoltDatabase, &r.DoltPrefix,
		&r.GitRemoteURL, &r.DefaultBranch, &override, &updated); err != nil {
		return Repo{}, err
	}
	r.ConfigOverride = override != 0
	t, err := parseTime(updated)
	r.UpdatedAt = t
	return r, err
}

func (s *sqlStore) UpsertRepo(ctx context.Context, r Repo) error {
	if r.HubRepoID == "" {
		return errors.New("hubstore: hub_repo_id is required")
	}
	if r.DefaultBranch == "" {
		r.DefaultBranch = "main"
	}
	res, err := s.exec(ctx, `INSERT INTO hub_repos (`+repoCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id) DO UPDATE SET
  repo_name = excluded.repo_name, dolt_host = excluded.dolt_host, dolt_port = excluded.dolt_port,
  dolt_database = excluded.dolt_database, dolt_prefix = excluded.dolt_prefix,
  git_remote_url = excluded.git_remote_url, default_branch = excluded.default_branch,
  config_override = excluded.config_override, updated_at = excluded.updated_at
WHERE hub_repos.config_override = 0 OR excluded.config_override = 1`,
		r.HubRepoID, r.RepoName, r.DoltHost, r.DoltPort, r.DoltDatabase, r.DoltPrefix, r.GitRemoteURL,
		r.DefaultBranch, boolInt(r.ConfigOverride), formatTime(r.UpdatedAt))
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrRepoPinned
	}
	return nil
}

func (s *sqlStore) GetRepo(ctx context.Context, id string) (Repo, error) {
	r, err := scanRepo(s.queryRow(ctx, `SELECT `+repoCols+` FROM hub_repos WHERE hub_repo_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Repo{}, ErrNotFound
	}
	return r, err
}

func (s *sqlStore) ListRepos(ctx context.Context) ([]Repo, error) {
	rows, err := s.query(ctx, `SELECT `+repoCols+` FROM hub_repos ORDER BY hub_repo_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqlStore) DeleteRepo(ctx context.Context, id string) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = deleteSecurityRows(ctx, tx, s.d, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.d.rebind(`DELETE FROM hub_repos WHERE hub_repo_id = ?`), id)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		err = ErrNotFound
		return err
	}
	for _, tbl := range []string{
		"hub_devops_runs", "hub_devops_jobs", "hub_devops_tests", "hub_devops_regressions",
		"hub_defect_retros", "hub_defect_events", "hub_defects", "hub_deploy_soaks",
		// No foreign key reaches these from hub_repos (a standalone watcher
		// shares the schema), so children go before hub_incidents explicitly.
		"hub_incident_events", "hub_incident_actions", "hub_incident_checks", "hub_incidents",
		"hub_notification_log",
	} {
		if _, err = tx.ExecContext(ctx, s.d.rebind(`DELETE FROM `+tbl+` WHERE hub_repo_id = ?`), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- drains ----

const drainCols = `hub_repo_id, bead_id, kind, rank, max_priority, note, set_by, set_at, allowed_json, closeout_json, closeout_fails`

func scanDrain(sc scanner) (Drain, error) {
	var (
		d        Drain
		maxPrio  sql.NullInt64
		setAt    string
		allowed  string
		closeout sql.NullString
	)
	if err := sc.Scan(&d.HubRepoID, &d.BeadID, &d.Kind, &d.Rank, &maxPrio, &d.Note, &d.SetBy, &setAt,
		&allowed, &closeout, &d.CloseoutFails); err != nil {
		return Drain{}, err
	}
	if maxPrio.Valid {
		v := int(maxPrio.Int64)
		d.MaxPriority = &v
	}
	var err error
	if d.SetAt, err = parseTime(setAt); err != nil {
		return Drain{}, err
	}
	if err := json.Unmarshal([]byte(allowed), &d.Allowed); err != nil {
		return Drain{}, fmt.Errorf("hubstore: bad allowed_json: %w", err)
	}
	if closeout.Valid {
		var c model.EpicCloseout
		if err := json.Unmarshal([]byte(closeout.String), &c); err != nil {
			return Drain{}, fmt.Errorf("hubstore: bad closeout_json: %w", err)
		}
		d.Closeout = &c
	}
	return d, nil
}

func (s *sqlStore) ListDrains(ctx context.Context, hubRepoID string) ([]Drain, error) {
	rows, err := s.query(ctx, `SELECT `+drainCols+` FROM hub_drains WHERE hub_repo_id = ? ORDER BY rank, bead_id`, hubRepoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Drain
	for rows.Next() {
		d, err := scanDrain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *sqlStore) PutDrain(ctx context.Context, d Drain) error {
	allowed, err := marshalList(d.Allowed)
	if err != nil {
		return err
	}
	var maxPrio any
	if d.MaxPriority != nil {
		maxPrio = *d.MaxPriority
	}
	_, err = s.exec(ctx, `INSERT INTO hub_drains (hub_repo_id, bead_id, kind, rank, max_priority, note, set_by, set_at, allowed_json)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT (hub_repo_id, bead_id) DO UPDATE SET
  kind = excluded.kind, rank = excluded.rank, max_priority = excluded.max_priority,
  note = excluded.note, set_by = excluded.set_by, set_at = excluded.set_at`,
		d.HubRepoID, d.BeadID, d.Kind, d.Rank, maxPrio, d.Note, d.SetBy, formatTime(d.SetAt), allowed)
	if s.d.isForeignKey(err) {
		return ErrNotFound
	}
	return err
}

func (s *sqlStore) RemoveDrain(ctx context.Context, hubRepoID, beadID string) error {
	res, err := s.exec(ctx, `DELETE FROM hub_drains WHERE hub_repo_id = ? AND bead_id = ?`, hubRepoID, beadID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) SetDrainAllowed(ctx context.Context, hubRepoID, beadID string, allowed []string) error {
	js, err := marshalList(allowed)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `UPDATE hub_drains SET allowed_json = ? WHERE hub_repo_id = ? AND bead_id = ?`, js, hubRepoID, beadID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) SetDrainCloseout(ctx context.Context, hubRepoID, beadID string, c *model.EpicCloseout, fails int) error {
	var js any
	if c != nil {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		js = string(b)
	}
	res, err := s.exec(ctx, `UPDATE hub_drains SET closeout_json = ?, closeout_fails = ? WHERE hub_repo_id = ? AND bead_id = ?`,
		js, fails, hubRepoID, beadID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- leases ----

const leaseCols = `lease_id, hub_repo_id, bead_id, worker_client_id, worker_session_id, fencing_token, state, workflow,
  target_branch, drain_epic, claimed_at, expires_at, updated_at, release_reason, report_outcome, report_detail`

func scanLease(sc scanner) (Lease, error) {
	var (
		l                         Lease
		fencing                   int64
		state                     string
		claimed, expires, updated string
	)
	if err := sc.Scan(&l.LeaseID, &l.HubRepoID, &l.BeadID, &l.WorkerClientID, &l.WorkerSessionID, &fencing, &state,
		&l.Workflow, &l.TargetBranch, &l.DrainEpic, &claimed, &expires, &updated, &l.ReleaseReason,
		&l.ReportOutcome, &l.ReportDetail); err != nil {
		return Lease{}, err
	}
	l.FencingToken = uint32(fencing)
	l.State = LeaseState(state)
	var err error
	if l.ClaimedAt, err = parseTime(claimed); err != nil {
		return Lease{}, err
	}
	if l.ExpiresAt, err = parseTime(expires); err != nil {
		return Lease{}, err
	}
	l.UpdatedAt, err = parseTime(updated)
	return l, err
}

func (s *sqlStore) CreateLease(ctx context.Context, n NewLease) (Lease, error) {
	if n.LeaseID == "" {
		n.LeaseID = newID()
	}
	if n.Workflow == "" {
		n.Workflow = "build"
	}
	var fencing int64
	err := s.queryRow(ctx, `INSERT INTO hub_leases (`+leaseCols+`)
SELECT ?, ?, ?, ?, ?, COALESCE(MAX(fencing_token), 0) + 1, 'pending_ack', ?, ?, ?, ?, ?, ?, '', '', ''
FROM hub_leases WHERE hub_repo_id = ? AND bead_id = ?
RETURNING fencing_token`,
		n.LeaseID, n.HubRepoID, n.BeadID, n.WorkerClientID, n.WorkerSessionID,
		n.Workflow, n.TargetBranch, n.DrainEpic, formatTime(n.Now), formatTime(n.ExpiresAt), formatTime(n.Now),
		n.HubRepoID, n.BeadID).Scan(&fencing)
	switch {
	case err == nil:
	case s.d.isForeignKey(err):
		return Lease{}, ErrNotFound
	case s.d.isUnique(err):
		// The partial index fires for a live lease; a duplicate lease_id fires the
		// primary key. Tell them apart by looking for the live lease.
		if _, aerr := s.ActiveLease(ctx, n.HubRepoID, n.BeadID); aerr == nil {
			return Lease{}, ErrActiveLeaseExists
		}
		return Lease{}, fmt.Errorf("hubstore: create lease: %w", err)
	default:
		return Lease{}, err
	}
	return Lease{
		LeaseID: n.LeaseID, HubRepoID: n.HubRepoID, BeadID: n.BeadID,
		WorkerClientID: n.WorkerClientID, WorkerSessionID: n.WorkerSessionID,
		FencingToken: uint32(fencing), State: LeasePendingAck, Workflow: n.Workflow,
		TargetBranch: n.TargetBranch, DrainEpic: n.DrainEpic,
		ClaimedAt: n.Now.UTC(), ExpiresAt: n.ExpiresAt.UTC(), UpdatedAt: n.Now.UTC(),
	}, nil
}

func (s *sqlStore) GetLease(ctx context.Context, id string) (Lease, error) {
	l, err := scanLease(s.queryRow(ctx, `SELECT `+leaseCols+` FROM hub_leases WHERE lease_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, ErrLeaseNotFound
	}
	return l, err
}

func (s *sqlStore) ActiveLease(ctx context.Context, hubRepoID, beadID string) (Lease, error) {
	l, err := scanLease(s.queryRow(ctx, `SELECT `+leaseCols+` FROM hub_leases
WHERE hub_repo_id = ? AND bead_id = ? AND state IN (`+activeStatesList+`)`, hubRepoID, beadID))
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, ErrLeaseNotFound
	}
	return l, err
}

func (s *sqlStore) ListLeases(ctx context.Context, f LeaseFilter) ([]Lease, error) {
	q := `SELECT ` + leaseCols + ` FROM hub_leases WHERE 1 = 1`
	var args []any
	if f.HubRepoID != "" {
		q += ` AND hub_repo_id = ?`
		args = append(args, f.HubRepoID)
	}
	if len(f.States) > 0 {
		q += ` AND state IN ` + placeholders(len(f.States))
		for _, st := range f.States {
			args = append(args, string(st))
		}
	}
	return s.leases(ctx, q+` ORDER BY claimed_at, lease_id`, args...)
}

func (s *sqlStore) ExpiredLeases(ctx context.Context, now time.Time) ([]Lease, error) {
	return s.leases(ctx, `SELECT `+leaseCols+` FROM hub_leases
WHERE state IN ('pending_ack', 'active') AND expires_at < ? ORDER BY expires_at, lease_id`, formatTime(now))
}

func (s *sqlStore) leases(ctx context.Context, q string, args ...any) ([]Lease, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// leaseCASMiss classifies a zero-row compare-and-set: missing vs fenced.
func (s *sqlStore) leaseCASMiss(ctx context.Context, leaseID string) error {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM hub_leases WHERE lease_id = ?`, leaseID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseNotFound
	}
	if err != nil {
		return err
	}
	return ErrLeaseFenced
}

func (s *sqlStore) TransitionLease(ctx context.Context, t LeaseTransition) error {
	if len(t.From) == 0 {
		return errors.New("hubstore: transition needs at least one From state")
	}
	q := `UPDATE hub_leases SET state = ?, release_reason = ?, updated_at = ?`
	args := []any{string(t.To), t.Reason, formatTime(t.Now)}
	if t.ExpiresAt != nil {
		q += `, expires_at = ?`
		args = append(args, formatTime(*t.ExpiresAt))
	}
	if t.Report != nil {
		q += `, report_outcome = ?, report_detail = ?`
		args = append(args, t.Report.Outcome, t.Report.Detail)
	}
	q += ` WHERE lease_id = ? AND fencing_token = ? AND state IN ` + placeholders(len(t.From))
	args = append(args, t.LeaseID, int64(t.Fencing))
	for _, st := range t.From {
		args = append(args, string(st))
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return s.leaseCASMiss(ctx, t.LeaseID)
	}
	return nil
}

func (s *sqlStore) RenewLease(ctx context.Context, leaseID string, fencing uint32, expiresAt, now time.Time) error {
	res, err := s.exec(ctx, `UPDATE hub_leases SET expires_at = ?, updated_at = ?
WHERE lease_id = ? AND fencing_token = ? AND state = 'active'`,
		formatTime(expiresAt), formatTime(now), leaseID, int64(fencing))
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return s.leaseCASMiss(ctx, leaseID)
	}
	return nil
}

func (s *sqlStore) DeleteLease(ctx context.Context, leaseID string) error {
	res, err := s.exec(ctx, `DELETE FROM hub_leases WHERE lease_id = ? AND state = 'pending_ack'`, leaseID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrLeaseNotFound
	}
	return nil
}

// ---- tokens ----

const tokenCols = `token_id, name, token_hash, role, repos_json, source, created_at, revoked_at, last_used_at`

func scanToken(sc scanner) (Token, error) {
	var (
		t               Token
		repos           string
		created         string
		revoked, lastTS sql.NullString
	)
	if err := sc.Scan(&t.TokenID, &t.Name, &t.TokenHash, &t.Role, &repos, &t.Source, &created, &revoked, &lastTS); err != nil {
		return Token{}, err
	}
	if err := json.Unmarshal([]byte(repos), &t.Repos); err != nil {
		return Token{}, fmt.Errorf("hubstore: bad repos_json: %w", err)
	}
	var err error
	if t.CreatedAt, err = parseTime(created); err != nil {
		return Token{}, err
	}
	for _, f := range []struct {
		src sql.NullString
		dst **time.Time
	}{{revoked, &t.RevokedAt}, {lastTS, &t.LastUsedAt}} {
		if !f.src.Valid {
			continue
		}
		v, err := parseTime(f.src.String)
		if err != nil {
			return Token{}, err
		}
		*f.dst = &v
	}
	return t, nil
}

func validHash(h string) bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	for _, c := range h {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validateTokenFields(name, hash, role string) error {
	switch {
	case name == "":
		return errors.New("hubstore: token name is required")
	case !validHash(hash):
		return errors.New("hubstore: token hash must be lowercase hex SHA-256")
	case role != RoleWorker && role != RoleAdmin && role != RoleSupervisor:
		return fmt.Errorf("hubstore: invalid token role %q", role)
	}
	return nil
}

func (s *sqlStore) CreateToken(ctx context.Context, n NewToken) (Token, error) {
	if err := validateTokenFields(n.Name, n.TokenHash, n.Role); err != nil {
		return Token{}, err
	}
	if n.TokenID == "" {
		n.TokenID = newID()
	}
	repos, err := marshalList(n.Repos)
	if err != nil {
		return Token{}, err
	}
	_, err = s.exec(ctx, `INSERT INTO hub_tokens (token_id, name, token_hash, role, repos_json, source, created_at)
VALUES (?,?,?,?,?,?,?)`, n.TokenID, n.Name, n.TokenHash, n.Role, repos, SourceDB, formatTime(n.Now))
	if s.d.isUnique(err) {
		return Token{}, ErrTokenExists
	}
	if err != nil {
		return Token{}, err
	}
	repoList := n.Repos
	if repoList == nil {
		repoList = []string{}
	}
	return Token{TokenID: n.TokenID, Name: n.Name, TokenHash: n.TokenHash, Role: n.Role, Repos: repoList,
		Source: SourceDB, CreatedAt: n.Now.UTC()}, nil
}

func (s *sqlStore) LookupTokenByHash(ctx context.Context, hash string) (Token, error) {
	t, err := scanToken(s.queryRow(ctx, `SELECT `+tokenCols+` FROM hub_tokens WHERE token_hash = ? AND revoked_at IS NULL`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrTokenNotFound
	}
	return t, err
}

func (s *sqlStore) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := s.query(ctx, `SELECT `+tokenCols+` FROM hub_tokens ORDER BY created_at, name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *sqlStore) RevokeToken(ctx context.Context, idOrName string, now time.Time) error {
	res, err := s.exec(ctx, `UPDATE hub_tokens SET revoked_at = ? WHERE (token_id = ? OR name = ?) AND revoked_at IS NULL`,
		formatTime(now), idOrName, idOrName)
	if err != nil {
		return err
	}
	if affected(res) > 0 {
		return nil
	}
	var one int
	err = s.queryRow(ctx, `SELECT 1 FROM hub_tokens WHERE token_id = ? OR name = ?`, idOrName, idOrName).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTokenNotFound
	}
	return err
}

func (s *sqlStore) TouchTokenUsed(ctx context.Context, tokenID string, now time.Time) error {
	res, err := s.exec(ctx, `UPDATE hub_tokens SET last_used_at = ? WHERE token_id = ?`, formatTime(now), tokenID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrTokenNotFound
	}
	return nil
}

func (s *sqlStore) SyncConfigTokens(ctx context.Context, tokens []ConfigToken, now time.Time) (err error) {
	seen := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		if err := validateTokenFields(t.Name, t.TokenHash, t.Role); err != nil {
			return err
		}
		if _, dup := seen[t.Name]; dup {
			return fmt.Errorf("hubstore: duplicate config token name %q", t.Name)
		}
		seen[t.Name] = struct{}{}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for _, t := range tokens {
		var repos string
		if repos, err = marshalList(t.Repos); err != nil {
			return err
		}
		var res sql.Result
		res, err = tx.ExecContext(ctx, s.d.rebind(`INSERT INTO hub_tokens (token_id, name, token_hash, role, repos_json, source, created_at)
VALUES (?,?,?,?,?,?,?)
ON CONFLICT (name) DO UPDATE SET token_hash = excluded.token_hash, role = excluded.role,
  repos_json = excluded.repos_json, revoked_at = NULL
WHERE hub_tokens.source = 'config'`), newID(), t.Name, t.TokenHash, t.Role, repos, SourceConfig, formatTime(now))
		if s.d.isUnique(err) {
			err = ErrTokenExists
			return err
		}
		if err != nil {
			return err
		}
		if affected(res) == 0 { // name belongs to a db token
			err = ErrTokenExists
			return err
		}
	}
	var stale []string
	rows, qerr := tx.QueryContext(ctx, `SELECT name FROM hub_tokens WHERE source = 'config' AND revoked_at IS NULL`)
	if qerr != nil {
		err = qerr
		return err
	}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		if _, ok := seen[name]; !ok {
			stale = append(stale, name)
		}
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, name := range stale {
		if _, err = tx.ExecContext(ctx, s.d.rebind(`UPDATE hub_tokens SET revoked_at = ? WHERE name = ? AND source = 'config'`),
			formatTime(now), name); err != nil {
			return err
		}
	}
	return tx.Commit()
}
