// Package doltbeads is a beads.Client that talks to a shared remote Dolt SQL
// server directly, over database/sql and the MySQL wire protocol, instead of
// shelling out to `bd`. lotan-server uses it to select and claim beads for
// repositories whose tracker lives in a remote Dolt database, with no `bd`
// binary and no `.beads/` directory on the server.
//
// Semantics deliberately mirror the bd-CLI-backed beads.CLI: the same Record
// shapes (see Record's two Dependency shapes: Show and ShowBounded return the
// `bd show` shape, every listing the `bd list` shape), the same error
// classes (errs.ErrBeads plus beads.ErrNotFound, beads.ErrTransport,
// beads.ErrUnreachable, beads.ErrClaimAdopted) and the same idempotency.
//
// # Schema assumptions
//
// The package reads and writes the bd 1.2.x Dolt schema, observed on a live
// bd database:
//
//   - issues(id, title, description, notes, status, priority, issue_type,
//     assignee, created_at, updated_at, closed_at, close_reason, external_ref,
//     metadata JSON, defer_until, started_at, ephemeral, pinned, is_blocked),
//     all datetimes UTC. is_blocked is the flag `bd ready` reads; Close
//     recomputes it.
//   - dependencies(id CHAR(36), issue_id, type, depends_on_issue_id,
//     created_at, created_by, ...): a parent-child
//     edge points a child (issue_id) at its parent (depends_on_issue_id); a
//     "blocks" edge points the blocked bead at its blocker. Rows whose target
//     is a wisp or an external reference (depends_on_issue_id NULL) are not
//     read: they name nothing this client can resolve.
//   - config(key, value): Create reads issue_prefix (unless Config.Prefix is
//     set) to build new bead ids.
//   - labels(issue_id, label) and comments(id CHAR(36), issue_id, author,
//     text, created_at).
//
// Ephemeral wisps live in separate wisps* tables in bd and are out of scope:
// they are never offered as work, and Show of a wisp id reports
// beads.ErrNotFound. The first use of a Client probes the schema (SHOW
// COLUMNS on the four tables) and fails with ErrSchema, naming what is
// missing, rather than misread a drifted database; Healthy reports the last
// probe result so a caller can mark that repo's tracker unhealthy.
//
// # Writes
//
// Every write runs in one SQL transaction followed by CALL DOLT_COMMIT('-Am',
// ...), so the change is a Dolt commit visible to bd clients. A write that
// changes nothing (a label already present, a close of a closed bead, a
// dependency edge that already exists) skips the commit. Create and AddDep
// also recompute is_blocked in that transaction. Claim is a compare-and-set: UPDATE ... WHERE status = 'open'.
//
// # Connections
//
// Open shares one *sql.DB per (host, port, database, user): the Clients Open
// returns for the same tracker share that pool. New wraps a caller-owned
// *sql.DB instead.
package doltbeads

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
)

// ErrAlreadyClaimed marks a Claim that lost the compare-and-set: the bead is
// not open (another worker holds it, or a person moved it) and is not held by
// this client's actor. Nothing was written.
var ErrAlreadyClaimed = errors.New("bead is already claimed or not open")

// ErrSchema marks a database whose schema lacks a table or column this
// client needs (see the schema probe). Nothing was read or written.
var ErrSchema = errors.New("tracker schema incompatible")

const (
	defaultPort        = 3306
	defaultActor       = "lotan-hub"
	defaultCallTimeout = 30 * time.Second
	// rereadTimeout bounds the read that settles a claim whose outcome is
	// unknown (the CLI's claimRereadTimeout).
	rereadTimeout = 15 * time.Second
	// fetchBatch is the most ids one record fetch binds, which keeps the
	// statement inside the server's packet limit.
	fetchBatch = 500
)

// Config addresses one tracker database and names the acting identity.
type Config struct {
	Host     string
	Port     int // 0 means 3306
	Database string
	User     string
	Password string
	// TLS is the go-sql-driver tls setting: "", "true", "skip-verify",
	// "preferred", or the name of a config registered with
	// mysql.RegisterTLSConfig.
	TLS string
	// Actor is the identity Claim assigns and Comment authors as; empty means
	// "lotan-hub".
	Actor string
	// CallTimeout caps each interface call; 0 means 30s.
	CallTimeout time.Duration
	// Prefix is the bead id prefix Create uses ("lotan" gives "lotan-ab12");
	// empty means the tracker's issue_prefix config row.
	Prefix string
}

// Client is the Dolt-SQL beads.Client.
type Client struct {
	db      *sql.DB
	actor   string
	prefix  string
	timeout time.Duration
	now     func() time.Time

	mu       sync.Mutex
	probed   bool
	probeErr error
}

var _ beads.Client = (*Client)(nil)

// New wraps a caller-owned pool. The caller closes db. The pool must be
// opened with clientFoundRows=true (mysql.Config.ClientFoundRows): the client
// reads RowsAffected as "rows matched", so without it an UPDATE that rewrites
// a row to its current values would be misread as "no such bead". The pool's
// read and write timeouts should also be at least cfg.CallTimeout.
func New(db *sql.DB, cfg Config) *Client {
	c := &Client{db: db, actor: cfg.Actor, prefix: strings.TrimSpace(cfg.Prefix), timeout: cfg.CallTimeout, now: time.Now}
	if c.actor == "" {
		c.actor = defaultActor
	}
	if c.timeout <= 0 {
		c.timeout = defaultCallTimeout
	}
	return c
}

type poolKey struct {
	host     string
	port     int
	database string
	user     string
}

type pool struct {
	db          *sql.DB
	fingerprint string
}

var pools = struct {
	sync.Mutex
	byKey map[poolKey]pool
}{byKey: map[poolKey]pool{}}

// Open returns a Client over the pooled connections for cfg's (host, port,
// database, user). It does not connect: the first call does, and probes the
// schema. Opening the same tracker with a different password or TLS setting
// is refused (errs.ErrConfig) rather than silently reusing the first pool.
func Open(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Host) == "" || strings.TrimSpace(cfg.Database) == "" {
		return nil, errs.Configf("doltbeads: host and database are required")
	}
	if cfg.Port == 0 {
		cfg.Port = defaultPort
	}
	key := poolKey{cfg.Host, cfg.Port, cfg.Database, cfg.User}
	fingerprint := cfg.Password + "\x00" + cfg.TLS
	pools.Lock()
	defer pools.Unlock()
	if p, ok := pools.byKey[key]; ok {
		if p.fingerprint != fingerprint {
			return nil, errs.Configf("doltbeads: %s:%d/%s is already open with different credentials", cfg.Host, cfg.Port, cfg.Database)
		}
		return New(p.db, cfg), nil
	}
	my := mysql.NewConfig()
	my.User, my.Passwd, my.Net = cfg.User, cfg.Password, "tcp"
	my.Addr = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	my.DBName = cfg.Database
	my.ParseTime = true
	my.Loc = time.UTC
	my.InterpolateParams = true // CALL DOLT_COMMIT is not reliably server-preparable
	my.ClientFoundRows = true   // RowsAffected counts matched rows: 0 means no such bead
	my.TLSConfig = cfg.TLS
	my.Timeout = 10 * time.Second
	my.ReadTimeout = max(cfg.CallTimeout, defaultCallTimeout)
	my.WriteTimeout = my.ReadTimeout
	connector, err := mysql.NewConnector(my)
	if err != nil {
		return nil, errs.Configf("doltbeads: %v", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	pools.byKey[key] = pool{db: db, fingerprint: fingerprint}
	return New(db, cfg), nil
}

// ClosePools closes every pool Open created, for process shutdown. Clients
// opened before the call must not be used after it.
func ClosePools() {
	pools.Lock()
	defer pools.Unlock()
	for key, p := range pools.byKey {
		_ = p.db.Close()
		delete(pools.byKey, key)
	}
}

// ---- errors ----------------------------------------------------------------

// trackerError is an errs.ErrBeads error that also matches the cause and an
// optional class sentinel (beads.ErrNotFound, ErrTransport, ErrUnreachable,
// ErrSchema, ErrAlreadyClaimed).
type trackerError struct {
	base     error
	cause    error
	sentinel error
}

func (e *trackerError) Error() string { return e.base.Error() }
func (e *trackerError) Unwrap() []error {
	out := []error{e.base}
	if e.cause != nil {
		out = append(out, e.cause)
	}
	if e.sentinel != nil {
		out = append(out, e.sentinel)
	}
	return out
}

func newErr(sentinel, cause error, format string, a ...any) error {
	return &trackerError{base: errs.Beadsf(format, a...), cause: cause, sentinel: sentinel}
}

func notFound(id string) error {
	return newErr(beads.ErrNotFound, nil, "%s: not found", id)
}

// fail turns a driver error from operation op into the package's error
// classes. An error this package already shaped passes through.
func fail(op string, err error) error {
	if err == nil {
		return nil
	}
	var te *trackerError
	if errors.As(err, &te) {
		return err
	}
	switch {
	case isUnreachable(err):
		return newErr(beads.ErrUnreachable, err, "dolt %s: tracker unreachable: %v", op, err)
	case isTransport(err):
		return newErr(beads.ErrTransport, err, "dolt %s: %v", op, err)
	}
	return newErr(nil, err, "dolt %s: %v", op, err)
}

func isUnreachable(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

func isTransport(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, mysql.ErrInvalidConn) {
		return true
	}
	var nerr net.Error
	if errors.As(err, &nerr) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"bad connection", "invalid connection", "connection reset", "broken pipe", "unexpected eof", "i/o timeout"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// ---- plumbing --------------------------------------------------------------

// querier is the read/write surface *sql.DB and *sql.Tx share.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// call runs fn under the per-call timeout after the schema probe passed.
func (c *Client) call(op string, timeout time.Duration, fn func(ctx context.Context) error) error {
	if timeout <= 0 {
		timeout = c.timeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := c.ensureSchema(ctx); err != nil {
		return err
	}
	return fail(op, fn(ctx))
}

// write runs fn in a transaction and, when fn reports a change, records it as
// a Dolt commit before committing the SQL transaction. fn returning
// (false, nil) means nothing changed: the transaction rolls back.
func (c *Client) write(op, message string, timeout time.Duration, fn func(ctx context.Context, tx *sql.Tx) (bool, error)) error {
	return c.commitWrite(op, timeout, func(ctx context.Context, tx *sql.Tx) (bool, string, error) {
		changed, err := fn(ctx, tx)
		return changed, message, err
	})
}

// commitWrite is write for a change whose commit message depends on what fn
// did (Create names the id it generated).
func (c *Client) commitWrite(op string, timeout time.Duration, fn func(ctx context.Context, tx *sql.Tx) (bool, string, error)) error {
	return c.call(op, timeout, func(ctx context.Context) error {
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		changed, message, err := fn(ctx, tx)
		if err != nil || !changed {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx, sqlDoltCommit, message); err != nil && !nothingToCommit(err) {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	})
}

func nothingToCommit(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "nothing to commit")
}

func (c *Client) stamp() time.Time { return c.now().UTC().Truncate(time.Second) }

func requireID(op, id string) error {
	if strings.TrimSpace(id) == "" {
		return errs.Beadsf("%s: empty bead id", op)
	}
	return nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:]), nil
}

// holder reads a bead's status and assignee; a missing bead is ErrNotFound.
func holder(ctx context.Context, q querier, id string) (status, assignee string, err error) {
	err = q.QueryRowContext(ctx, sqlHolder, id).Scan(&status, &assignee)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", notFound(id)
	}
	return status, assignee, err
}

// ---- reads -----------------------------------------------------------------

// Ready returns the open, undeferred beads with no unsatisfied blocker (a
// blocker held up through a parent counts, as in bd's ready_issues view).
func (c *Client) Ready() ([]beads.Record, error) {
	var out []beads.Record
	err := c.call("ready", 0, func(ctx context.Context) error {
		ids, err := queryIDs(ctx, c.db, sqlReadyIDs)
		if err != nil {
			return err
		}
		out, err = fetchRecords(ctx, c.db, ids, listShape)
		return err
	})
	return out, err
}

// Unfinished returns every bead that is not closed, each with its parent.
func (c *Client) Unfinished() ([]beads.Record, error) {
	var out []beads.Record
	err := c.call("unfinished", 0, func(ctx context.Context) error {
		ids, err := queryIDs(ctx, c.db, sqlUnfinishedIDs)
		if err != nil {
			return err
		}
		out, err = fetchRecords(ctx, c.db, ids, listShape)
		return err
	})
	return out, err
}

// Show returns beadID's record in the `bd show` shape. A missing bead is
// errs.ErrBeads matching beads.ErrNotFound.
func (c *Client) Show(beadID string) (beads.Record, error) { return c.show(beadID, 0) }

// ShowBounded is Show capped at 15s, for settling a claim of unknown outcome.
func (c *Client) ShowBounded(beadID string) (beads.Record, error) {
	return c.show(beadID, rereadTimeout)
}

func (c *Client) show(beadID string, timeout time.Duration) (beads.Record, error) {
	var rec beads.Record
	err := c.call("show", timeout, func(ctx context.Context) error {
		records, err := fetchRecords(ctx, c.db, []string{beadID}, showShape)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			return notFound(beadID)
		}
		rec = records[0]
		return nil
	})
	if err != nil {
		return beads.Record{}, err
	}
	return rec, nil
}

// Blockers returns the ids of beadID's unsatisfied blocking dependencies.
func (c *Client) Blockers(beadID string) ([]string, error) {
	rec, err := c.Show(beadID)
	if err != nil {
		return nil, err
	}
	return beads.BlockersOf(rec), nil
}

// StatusOf returns beadID's current status.
func (c *Client) StatusOf(beadID string) (string, error) {
	rec, err := c.Show(beadID)
	if err != nil {
		return "", err
	}
	return rec.Status, nil
}

// Subtree returns every unfinished descendant of root, at any depth.
func (c *Client) Subtree(root string) ([]beads.Record, error) {
	unfinished, err := c.Unfinished()
	if err != nil {
		return nil, err
	}
	return beads.SubtreeOf(unfinished, root), nil
}

// Children returns beadID's unfinished direct children, each with its parent.
func (c *Client) Children(beadID string) ([]beads.Record, error) {
	if err := requireID("children", beadID); err != nil {
		return nil, err
	}
	var out []beads.Record
	err := c.call("children", 0, func(ctx context.Context) error {
		ids, err := queryIDs(ctx, c.db, sqlChildIDs, beadID)
		if err != nil {
			return err
		}
		listed, err := fetchRecords(ctx, c.db, ids, listShape)
		if err != nil {
			return err
		}
		out = make([]beads.Record, 0, len(listed))
		for _, rec := range listed {
			if rec.ID == "" || rec.ID == beadID || strings.EqualFold(strings.TrimSpace(rec.Status), beads.StatusClosed) {
				continue
			}
			if rec.Parent == "" {
				rec.Parent = beadID
			}
			out = append(out, rec)
		}
		return nil
	})
	return out, err
}

// Comment is one note left on a bead with Client.Comment.
type Comment struct {
	ID        string `json:"id"`
	IssueID   string `json:"issue_id"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

// ListFilter selects beads for Client.List. The zero value lists every
// unfinished, non-ephemeral bead, up to 100 of them.
type ListFilter struct {
	// Statuses limits the listing to these statuses. Nil means unfinished
	// (not closed); a single "all" entry means every status.
	Statuses []string
	// Label, IssueType and Parent, when set, must all match.
	Label     string
	IssueType string
	Parent    string
	// Query is a case-insensitive substring matched against id, title and labels.
	Query string
	// Limit caps the result: 0 means the default 100, and values above
	// listMax are clamped to it.
	Limit int
}

const (
	listDefault = 100
	listMax     = 500
)

// Comments returns beadID's comments in the order they were written. A
// missing bead is beads.ErrNotFound; a bead with none yields an empty slice.
func (c *Client) Comments(beadID string) ([]Comment, error) {
	if err := requireID("comments", beadID); err != nil {
		return nil, err
	}
	out := []Comment{}
	err := c.call("comments", 0, func(ctx context.Context) error {
		exists, err := queryIDs(ctx, c.db, sqlIssueExists, beadID)
		if err != nil {
			return err
		}
		if len(exists) == 0 {
			return notFound(beadID)
		}
		rows, err := c.db.QueryContext(ctx, sqlCommentRows, beadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				cm           Comment
				author, text sql.NullString
				created      sql.NullTime
			)
			if err := rows.Scan(&cm.ID, &cm.IssueID, &author, &text, &created); err != nil {
				return err
			}
			cm.Author, cm.Text, cm.CreatedAt = author.String, text.String, rfc3339(created)
			out = append(out, cm)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// List returns the beads matching filter, each with its labels, dependencies
// and parent, in priority then creation order. Ephemeral wisps are never listed.
func (c *Client) List(filter ListFilter) ([]beads.Record, error) {
	args := listArgs{
		label:     strings.TrimSpace(filter.Label),
		issueType: strings.TrimSpace(filter.IssueType),
		parent:    strings.TrimSpace(filter.Parent),
		query:     strings.TrimSpace(filter.Query),
		limit:     filter.Limit,
	}
	switch {
	case args.limit <= 0:
		args.limit = listDefault
	case args.limit > listMax:
		args.limit = listMax
	}
	args.statuses = normalizeStatuses(filter.Statuses)
	var out []beads.Record
	err := c.call("list", 0, func(ctx context.Context) error {
		query, qargs := sqlListIDs(args)
		rows, err := c.db.QueryContext(ctx, query, qargs...)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		out, err = fetchRecords(ctx, c.db, ids, listShape)
		return err
	})
	return out, err
}

// normalizeStatuses lowercases and trims the requested statuses. No status
// gives nil, meaning unfinished; "all" gives an empty non-nil slice, which
// sqlListIDs reads as no status filter.
func normalizeStatuses(in []string) []string {
	var out []string
	for _, s := range in {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if s == "all" {
			return []string{}
		}
		out = append(out, s)
	}
	return out
}

// FocusTree returns each root's own record (any status) followed by every
// descendant of every root at any depth, closed ones included.
func (c *Client) FocusTree(roots []string) ([]beads.Record, error) {
	ids := uniqueIDs(roots)
	if len(ids) == 0 {
		return []beads.Record{}, nil
	}
	var out []beads.Record
	err := c.call("focus tree", 0, func(ctx context.Context) error {
		children, err := parentEdges(ctx, c.db)
		if err != nil {
			return err
		}
		parents, order := descendants(children, ids)
		listing, err := fetchRecords(ctx, c.db, order, listShape)
		if err != nil {
			return err
		}
		for i := range listing {
			if parent, ok := parents[listing[i].ID]; ok {
				listing[i].Parent = parent
			}
		}
		out = beads.FocusTreeOf(listing, ids)
		return nil
	})
	return out, err
}

func uniqueIDs(roots []string) []string {
	var ids []string
	seen := map[string]struct{}{}
	for _, id := range roots {
		if _, dup := seen[id]; id != "" && !dup {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	return ids
}

// descendants walks children down from roots breadth-first, once per id.
func descendants(children map[string][]string, roots []string) (parents map[string]string, order []string) {
	parents = map[string]string{}
	seen := map[string]struct{}{}
	for _, id := range roots {
		seen[id] = struct{}{}
	}
	order = append([]string(nil), roots...)
	for i := 0; i < len(order); i++ {
		for _, id := range children[order[i]] {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			parents[id] = order[i]
			order = append(order, id)
		}
	}
	return parents, order
}

// ClosedSince counts beads closed at or after since carrying ANY of labels,
// matched exactly and case-sensitively. With no non-empty label it answers 0
// without querying.
func (c *Client) ClosedSince(since time.Time, labels []string) (int, error) {
	var wanted []any
	for _, l := range labels {
		if l != "" {
			wanted = append(wanted, l)
		}
	}
	if len(wanted) == 0 {
		return 0, nil
	}
	// closed_at has whole-second precision: "closed_at >= since" is
	// "closed_at >= ceil(since)".
	bound := since.UTC().Truncate(time.Second)
	if bound.Before(since.UTC()) {
		bound = bound.Add(time.Second)
	}
	var n int
	err := c.call("closed since", 0, func(ctx context.Context) error {
		args := append([]any{bound}, wanted...)
		return c.db.QueryRowContext(ctx, sqlClosedSince(len(wanted)), args...).Scan(&n)
	})
	return n, err
}

// ResearchGoals maps the goal bead of every Research root, open or closed, to
// the root's id; the first root listed wins when two name one goal.
func (c *Client) ResearchGoals() (map[string]string, error) {
	goals := map[string]string{}
	err := c.call("research goals", 0, func(ctx context.Context) error {
		rows, err := c.db.QueryContext(ctx, sqlResearchRoots)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			var raw sql.NullString
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			var meta map[string]any
			if json.Unmarshal([]byte(raw.String), &meta) != nil {
				continue
			}
			goal, _ := meta[beads.ResearchGoalMetadataKey].(string)
			goal = strings.TrimSpace(goal)
			if _, seen := goals[goal]; id != "" && goal != "" && !seen {
				goals[goal] = id
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return goals, nil
}

// ---- writes ----------------------------------------------------------------

// Claim atomically takes beadID: UPDATE ... WHERE status = 'open' plus a Dolt
// commit. Idempotent when this actor already holds it. A bead that is not
// open and not ours is ErrAlreadyClaimed; a missing one beads.ErrNotFound. A
// transport-class failure is re-read: the returned error matches
// beads.ErrTransport, and one that landed for this actor also matches
// beads.ErrClaimAdopted.
func (c *Client) Claim(beadID string) error {
	if err := requireID("claim", beadID); err != nil {
		return err
	}
	err := c.write("claim", "lotan-hub: claim "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		now := c.stamp()
		res, err := tx.ExecContext(ctx, sqlClaim, c.actor, now, now, beadID)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return false, err
		} else if n > 0 {
			return true, nil
		}
		status, assignee, err := holder(ctx, tx, beadID)
		if err != nil {
			return false, err
		}
		if status == beads.StatusInProgress && strings.TrimSpace(assignee) == c.actor {
			return false, nil
		}
		return false, newErr(ErrAlreadyClaimed, nil, "%s: %s (assignee %q), not open", beadID, status, assignee)
	})
	if err == nil || !errors.Is(err, beads.ErrTransport) {
		return err
	}
	return c.claimOutcome(beadID, err)
}

// claimOutcome re-reads beadID after a transport-errored claim; failed is
// always wrapped so the result still matches beads.ErrTransport.
func (c *Client) claimOutcome(beadID string, failed error) error {
	var status, assignee string
	rerr := c.call("claim re-read", rereadTimeout, func(ctx context.Context) error {
		var err error
		status, assignee, err = holder(ctx, c.db, beadID)
		return err
	})
	if rerr != nil {
		return fmt.Errorf("%w; claim outcome unknown, re-read failed: %v", failed, rerr)
	}
	if status != beads.StatusInProgress {
		return fmt.Errorf("%w; re-read shows %s %s: the claim did not land", failed, beadID, status)
	}
	if strings.TrimSpace(assignee) != c.actor {
		return fmt.Errorf("%w; re-read shows %s in_progress held by %q, not this actor %q: left alone", failed, beadID, assignee, c.actor)
	}
	return fmt.Errorf("%w; re-read shows %s in_progress held by %q: %w", failed, beadID, c.actor, beads.ErrClaimAdopted)
}

// Release hands beadID back to open with assignee cleared, only while its
// status is in beads.WorkableStatuses: a bead somebody else moved (blocked,
// closed, ...) is left untouched, nothing is noted, and Release returns nil.
// A non-empty reason is appended to the bead's notes in the same Dolt commit.
func (c *Client) Release(beadID, reason string) error {
	if err := requireID("release", beadID); err != nil {
		return err
	}
	return c.write("release", "lotan-hub: release "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, sqlRelease, c.stamp(), beadID)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 0 {
			// Missing is an error; present but not workable is a decision
			// somebody else made, which stays.
			_, _, err := holder(ctx, tx, beadID)
			return false, err
		}
		return true, appendNote(ctx, tx, beadID, reason, c.stamp())
	})
}

// Reopen returns beadID to open with assignee cleared from open,
// in_progress or blocked, appending reason to its notes in the same Dolt
// commit: the governed unblock of a parked bead, which Release leaves alone.
// A missing bead is beads.ErrNotFound; a closed (or otherwise finished) bead
// is left untouched and reported as an error.
func (c *Client) Reopen(beadID, reason string) error {
	if err := requireID("reopen", beadID); err != nil {
		return err
	}
	return c.write("reopen", "lotan-hub: reopen "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, sqlReopen, c.stamp(), beadID)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 0 {
			status, _, err := holder(ctx, tx, beadID)
			if err != nil {
				return false, err
			}
			return false, newErr(nil, nil, "%s: %s, not reopenable", beadID, status)
		}
		return true, appendNote(ctx, tx, beadID, reason, c.stamp())
	})
}

// Block sets beadID to blocked with reason appended to its notes.
func (c *Client) Block(beadID, reason string) error {
	if err := requireID("block", beadID); err != nil {
		return err
	}
	return c.write("block", "lotan-hub: block "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, sqlBlock, c.stamp(), beadID)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return false, orNotFound(err, beadID)
		}
		return true, appendNote(ctx, tx, beadID, reason, c.stamp())
	})
}

// Close closes beadID with reason as its close reason. Closing a closed bead
// is a no-op.
func (c *Client) Close(beadID, reason string) error {
	if err := requireID("close", beadID); err != nil {
		return err
	}
	return c.write("close", "lotan-hub: close "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		now := c.stamp()
		res, err := tx.ExecContext(ctx, sqlClose, now, reason, now, beadID)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 0 {
			_, _, err := holder(ctx, tx, beadID)
			return false, err
		}
		// bd ready reads the stored is_blocked flag, so closing a blocker
		// must release its dependents in the same commit.
		if _, err := tx.ExecContext(ctx, sqlRecomputeBlocked); err != nil {
			return false, err
		}
		return true, nil
	})
}

// Note appends text to beadID's notes.
func (c *Client) Note(beadID, text string) error {
	if err := requireID("note", beadID); err != nil {
		return err
	}
	return c.write("note", "lotan-hub: note "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if _, _, err := holder(ctx, tx, beadID); err != nil {
			return false, err
		}
		return true, appendNote(ctx, tx, beadID, text, c.stamp())
	})
}

// appendNote appends text to the bead's notes, newline-separated; empty text
// appends nothing.
func appendNote(ctx context.Context, tx *sql.Tx, beadID, text string, now time.Time) error {
	if text == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, sqlAppendNote, text, text, now, beadID)
	return err
}

func orNotFound(err error, beadID string) error {
	if err != nil {
		return err
	}
	return notFound(beadID)
}

// AddLabel adds label to beadID; adding one already present is a no-op.
func (c *Client) AddLabel(beadID, label string) error {
	if err := requireID("label add", beadID); err != nil {
		return err
	}
	if strings.TrimSpace(label) == "" {
		return errs.Beadsf("label add: empty label")
	}
	return c.write("label add", "lotan-hub: label "+beadID+" +"+label, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if _, _, err := holder(ctx, tx, beadID); err != nil {
			return false, err
		}
		res, err := tx.ExecContext(ctx, sqlAddLabel, beadID, label)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n > 0, err
	})
}

// RemoveLabel removes label from beadID; removing one not carried is a no-op.
func (c *Client) RemoveLabel(beadID, label string) error {
	if err := requireID("label remove", beadID); err != nil {
		return err
	}
	return c.write("label remove", "lotan-hub: label "+beadID+" -"+label, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, sqlRemoveLabel, beadID, label)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n > 0, err
	})
}

// Comment appends a comment to beadID, authored by this client's actor.
func (c *Client) Comment(beadID, text string) error {
	if err := requireID("comment", beadID); err != nil {
		return err
	}
	return c.write("comment", "lotan-hub: comment "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if _, _, err := holder(ctx, tx, beadID); err != nil {
			return false, err
		}
		id, err := newUUID()
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, sqlComment, id, beadID, c.actor, text, c.stamp())
		return err == nil, err
	})
}

func compactMetadataObject(metadata json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(metadata))
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return "", errs.Beadsf("invalid metadata object")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(trimmed)); err != nil {
		return "", errs.Beadsf("invalid metadata: %v", err)
	}
	return compact.String(), nil
}

// SetMetadata replaces beadID's metadata with a JSON object.
func (c *Client) SetMetadata(beadID string, metadata json.RawMessage) error {
	if strings.TrimSpace(beadID) == "" {
		return errs.Beadsf("invalid bead id or metadata object")
	}
	compact, err := compactMetadataObject(metadata)
	if err != nil {
		return err
	}
	return c.write("set metadata", "lotan-hub: metadata "+beadID, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, sqlSetMetadata, compact, c.stamp(), beadID)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return false, orNotFound(err, beadID)
		}
		return true, nil
	})
}

// CreateBeadRequest describes a bead for Create.
type CreateBeadRequest struct {
	// Title is required.
	Title       string
	Description string
	// IssueType defaults to "task".
	IssueType string
	// Priority is 0..4; nil means 2.
	Priority *int
	// Labels are attached as given, minus blanks and duplicates.
	Labels []string
	// Parent, when set, is the id of an existing bead the new one is a child
	// of (a parent-child edge from the new bead to Parent).
	Parent string
	// Blockers are ids of existing beads that block the new one (a blocks
	// edge from the new bead to each).
	Blockers []string
	// CausedBy are ids of existing beads/epics that caused the new one
	// (a non-blocking caused-by edge from the new bead to each).
	CausedBy []string
	// Metadata, when non-empty, is a JSON object persisted on the new bead.
	Metadata json.RawMessage
}

// idAttempts bounds the random ids Create tries before giving up on a
// crowded id space.
const idAttempts = 8

// Create inserts a new open bead with its labels, optional Metadata, and
// optional parent-child, blocks, and caused-by edges, recomputes is_blocked,
// and records it all as one Dolt commit in one SQL transaction. The id is
// "<prefix>-<4 base36 chars>", regenerated while it collides with an existing
// bead. An absent parent, blocker, or caused-by target is beads.ErrNotFound
// and nothing is written. The returned record is in the `bd show` shape.
func (c *Client) Create(req CreateBeadRequest) (beads.Record, error) {
	if strings.TrimSpace(req.Title) == "" {
		return beads.Record{}, errs.Beadsf("create: empty title")
	}
	priority := 2
	if req.Priority != nil {
		priority = *req.Priority
	}
	if priority < 0 || priority > 4 {
		return beads.Record{}, errs.Beadsf("create: priority %d out of range 0..4", priority)
	}
	issueType := strings.TrimSpace(req.IssueType)
	if issueType == "" {
		issueType = "task"
	}
	var compactMeta string
	if len(bytes.TrimSpace(req.Metadata)) > 0 {
		var err error
		compactMeta, err = compactMetadataObject(req.Metadata)
		if err != nil {
			return beads.Record{}, err
		}
	}
	parent := strings.TrimSpace(req.Parent)
	targets := []dependencyTarget{}
	if parent != "" {
		targets = append(targets, dependencyTarget{parent, depParentChild})
	}
	for _, id := range uniqueIDs(req.Blockers) {
		targets = append(targets, dependencyTarget{id, depBlocks})
	}
	for _, id := range uniqueIDs(req.CausedBy) {
		targets = append(targets, dependencyTarget{id, depCausedBy})
	}
	var labels []string
	for _, l := range uniqueIDs(req.Labels) {
		if strings.TrimSpace(l) != "" {
			labels = append(labels, l)
		}
	}

	var rec beads.Record
	err := c.commitWrite("create", 0, func(ctx context.Context, tx *sql.Tx) (bool, string, error) {
		for _, t := range targets {
			if err := requireIssue(ctx, tx, t.id); err != nil {
				return false, "", err
			}
		}
		id, err := c.freeID(ctx, tx)
		if err != nil {
			return false, "", err
		}
		now := c.stamp()
		if _, err := tx.ExecContext(ctx, sqlCreateIssue, id, req.Title, req.Description, priority, issueType, now, now); err != nil {
			return false, "", err
		}
		if compactMeta != "" {
			if _, err := tx.ExecContext(ctx, sqlSetMetadata, compactMeta, now, id); err != nil {
				return false, "", err
			}
		}
		for _, l := range labels {
			if _, err := tx.ExecContext(ctx, sqlAddLabel, id, l); err != nil {
				return false, "", err
			}
		}
		for _, t := range targets {
			if _, err := c.insertDependency(ctx, tx, id, t.id, t.kind); err != nil {
				return false, "", err
			}
		}
		if _, err := tx.ExecContext(ctx, sqlRecomputeBlocked); err != nil {
			return false, "", err
		}
		records, err := fetchRecords(ctx, tx, []string{id}, showShape)
		if err != nil {
			return false, "", err
		}
		if len(records) == 0 {
			return false, "", errs.Beadsf("create: %s vanished after insert", id)
		}
		rec = records[0]
		return true, "lotan-hub: create " + id, nil
	})
	if err != nil {
		return beads.Record{}, err
	}
	return rec, nil
}

const (
	depBlocks      = "blocks"
	depParentChild = "parent-child"
	depCausedBy    = "caused-by"
	// depDiscoveredFrom is the non-blocking edge a detached chore keeps to
	// the parent it was discovered from.
	depDiscoveredFrom = "discovered-from"
)

type dependencyTarget struct{ id, kind string }

// AddDep makes issueID depend on dependsOnID: depType "blocks" (dependsOnID
// blocks issueID), "parent-child" (dependsOnID is issueID's parent), or
// non-blocking "caused-by" (dependsOnID caused issueID) or "discovered-from"
// (issueID was discovered while working dependsOnID). Both beads must exist
// (beads.ErrNotFound otherwise). An edge already present is a no-op. Otherwise
// it recomputes is_blocked and commits.
func (c *Client) AddDep(issueID, dependsOnID, depType string) error {
	if err := requireID("add dep", issueID); err != nil {
		return err
	}
	if err := requireID("add dep", dependsOnID); err != nil {
		return err
	}
	if depType != depBlocks && depType != depParentChild && depType != depCausedBy && depType != depDiscoveredFrom {
		return errs.Beadsf("add dep: unsupported dependency type %q (want %q, %q, %q, or %q)", depType, depBlocks, depParentChild, depCausedBy, depDiscoveredFrom)
	}
	if issueID == dependsOnID {
		return errs.Beadsf("add dep: %s cannot depend on itself", issueID)
	}
	message := "lotan-hub: dep " + issueID + " " + depType + " " + dependsOnID
	return c.write("add dep", message, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		for _, id := range []string{issueID, dependsOnID} {
			if err := requireIssue(ctx, tx, id); err != nil {
				return false, err
			}
		}
		inserted, err := c.insertDependency(ctx, tx, issueID, dependsOnID, depType)
		if err != nil || !inserted {
			return false, err
		}
		_, err = tx.ExecContext(ctx, sqlRecomputeBlocked)
		return err == nil, err
	})
}

// DetachChildToDiscoveredFrom converts childID's parent-child edge to parentID
// into a non-blocking discovered-from edge, so closing parentID no longer
// waits on childID while childID keeps its link back to it. The delete, the
// insert and the is_blocked recompute share one transaction and one Dolt
// commit. Both beads must exist (beads.ErrNotFound otherwise). With no
// parent-child edge to remove the call succeeds only when the discovered-from
// edge is already there (a retry); otherwise it is an error and nothing is
// written.
func (c *Client) DetachChildToDiscoveredFrom(childID, parentID string) error {
	childID, parentID = strings.TrimSpace(childID), strings.TrimSpace(parentID)
	if err := requireID("detach child", childID); err != nil {
		return err
	}
	if err := requireID("detach child", parentID); err != nil {
		return err
	}
	if childID == parentID {
		return errs.Beadsf("detach child: %s cannot be its own parent", childID)
	}
	message := "lotan-hub: detach " + childID + " from " + parentID
	return c.write("detach child", message, 0, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		for _, id := range []string{childID, parentID} {
			if err := requireIssue(ctx, tx, id); err != nil {
				return false, err
			}
		}
		res, err := tx.ExecContext(ctx, sqlRemoveDependency, childID, parentID, depParentChild)
		if err != nil {
			return false, err
		}
		removed, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		inserted, err := c.insertDependency(ctx, tx, childID, parentID, depDiscoveredFrom)
		if err != nil {
			return false, err
		}
		if removed == 0 && !inserted {
			return false, nil // already detached
		}
		if removed == 0 {
			return false, errs.Beadsf("detach child: %s is not a child of %s", childID, parentID)
		}
		_, err = tx.ExecContext(ctx, sqlRecomputeBlocked)
		return err == nil, err
	})
}

// insertDependency adds the edge unless it exists and reports whether it
// inserted one; the table has no uniqueness constraint to lean on.
func (c *Client) insertDependency(ctx context.Context, q querier, issueID, dependsOnID, depType string) (bool, error) {
	id, err := newUUID()
	if err != nil {
		return false, err
	}
	res, err := q.ExecContext(ctx, sqlAddDependency, id, issueID, depType, dependsOnID, c.stamp(), c.actor, issueID, dependsOnID, depType)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// requireIssue is beads.ErrNotFound unless id names a bead.
func requireIssue(ctx context.Context, q querier, id string) error {
	found, err := queryIDs(ctx, q, sqlIssueExists, id)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return notFound(id)
	}
	return nil
}

// freeID returns an unused "<prefix>-<4 base36 chars>" bead id.
func (c *Client) freeID(ctx context.Context, q querier) (string, error) {
	prefix, err := c.idPrefix(ctx, q)
	if err != nil {
		return "", err
	}
	for range idAttempts {
		suffix, err := randomSuffix(4)
		if err != nil {
			return "", err
		}
		id := prefix + "-" + suffix
		found, err := queryIDs(ctx, q, sqlIssueExists, id)
		if err != nil {
			return "", err
		}
		if len(found) == 0 {
			return id, nil
		}
	}
	return "", errs.Beadsf("create: no free bead id after %d attempts", idAttempts)
}

// idPrefix is Config.Prefix, else the tracker's issue_prefix (remembered).
func (c *Client) idPrefix(ctx context.Context, q querier) (string, error) {
	c.mu.Lock()
	prefix := c.prefix
	c.mu.Unlock()
	if prefix != "" {
		return prefix, nil
	}
	var value sql.NullString
	err := q.QueryRowContext(ctx, sqlIssuePrefix).Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	prefix = strings.TrimSpace(value.String)
	if prefix == "" {
		return "", errs.Configf("doltbeads: no bead id prefix: set Config.Prefix or the tracker's issue_prefix")
	}
	c.mu.Lock()
	c.prefix = prefix
	c.mu.Unlock()
	return prefix, nil
}

const base36 = "0123456789abcdefghijklmnopqrstuvwxyz"

func randomSuffix(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	for i, b := range raw {
		raw[i] = base36[int(b)%len(base36)]
	}
	return string(raw), nil
}
