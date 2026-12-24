package hubstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrSessionNotFound is returned when no usable session matches: unknown,
	// revoked, past its idle deadline or past its absolute deadline.
	ErrSessionNotFound = errors.New("hubstore: session not found")
	// ErrSessionExists is returned when a session with that secret hash or id
	// already exists.
	ErrSessionExists = errors.New("hubstore: session already exists")
)

// Session is a hub_sessions row: one browser sign-in. It never carries the
// cookie secret, which the store does not keep; SessionID is a separate,
// non-secret identifier for listing and revoking.
type Session struct {
	SessionID string
	Subject   string // identity provider subject
	Username  string
	Role      string // RoleViewer, RoleOperator or RoleAdmin, fixed for the session
	Host      string // public host the session belongs to
	// AuthTime is when the person last authenticated, for step-up checks.
	AuthTime          time.Time
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleTimeout       time.Duration
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	RevokedAt         *time.Time
}

// ActiveAt reports whether the session is neither revoked nor past a deadline
// at now. Deadlines are exclusive: a session is expired at its deadline.
func (s Session) ActiveAt(now time.Time) bool {
	return s.RevokedAt == nil && now.Before(s.IdleExpiresAt) && now.Before(s.AbsoluteExpiresAt)
}

// NewSession is the input to CreateSession. The store applies no lifetime
// defaults: the caller supplies the idle timeout and the absolute deadline.
type NewSession struct {
	// SessionID is generated when empty.
	SessionID string
	// IDHash is HashToken of the secret placed in the browser cookie (see
	// NewSessionSecret). The secret itself is never passed to the store.
	IDHash   string
	Subject  string
	Username string
	Role     string
	Host     string
	// AuthTime is when the person authenticated; Now when zero.
	AuthTime time.Time
	// IdleTimeout is how long the session survives without use. Each
	// successful lookup extends the idle deadline by this much, never past
	// AbsoluteExpiresAt.
	IdleTimeout time.Duration
	// AbsoluteExpiresAt is the hard deadline, after which the session is dead
	// however recently it was used. It must be after Now.
	AbsoluteExpiresAt time.Time
	Now               time.Time
}

// SessionStore persists browser sessions. Implementations are safe for
// concurrent use.
type SessionStore interface {
	// CreateSession stores a session under the hash of its cookie secret.
	// ErrSessionExists on a duplicate hash or id.
	CreateSession(ctx context.Context, n NewSession) (Session, error)
	// LookupSessionByHash returns the usable session with that secret hash and
	// slides its idle deadline to now plus the idle timeout, capped at the
	// absolute deadline. ErrSessionNotFound when the session is unknown,
	// revoked or past its idle or absolute deadline.
	LookupSessionByHash(ctx context.Context, hash string, now time.Time) (Session, error)
	// GetSession returns the session with that id as stored, revoked and
	// expired ones included, without sliding its idle deadline: a re-check
	// of a session already in use is not a use. ErrSessionNotFound when no
	// session has that id.
	GetSession(ctx context.Context, sessionID string) (Session, error)
	// RevokeSession revokes by session id; revoking an already revoked session
	// is a no-op. ErrSessionNotFound when no session has that id.
	RevokeSession(ctx context.Context, sessionID string, now time.Time) error
	// RevokeSessionByHash revokes the session holding that secret hash (sign
	// out); the same semantics as RevokeSession.
	RevokeSessionByHash(ctx context.Context, hash string, now time.Time) error
	// RevokeSubjectSessions revokes every session of the subject and returns
	// how many were newly revoked. ErrSessionNotFound when the subject has no
	// session at all.
	RevokeSubjectSessions(ctx context.Context, subject string, now time.Time) (int, error)
	// ListSessions returns every stored session, including revoked and expired
	// ones, newest first.
	ListSessions(ctx context.Context) ([]Session, error)
	// PruneSessions deletes sessions that were revoked or expired before the
	// given time and returns how many were removed.
	PruneSessions(ctx context.Context, before time.Time) (int, error)
}

// NewSessionSecret returns a fresh random cookie secret and its hash. Only the
// hash goes to the store; the secret is returned to the browser once.
func NewSessionSecret() (secret, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("hubstore: session secret: %w", err)
	}
	secret = base64.RawURLEncoding.EncodeToString(b[:])
	return secret, HashToken(secret), nil
}

func validateNewSession(n NewSession) error {
	switch {
	case !validHash(n.IDHash):
		return errors.New("hubstore: session hash must be lowercase hex SHA-256")
	case strings.TrimSpace(n.Subject) == "":
		return errors.New("hubstore: session subject is required")
	case strings.TrimSpace(n.Username) == "":
		return errors.New("hubstore: session username is required")
	case n.Role != RoleViewer && n.Role != RoleOperator && n.Role != RoleAdmin:
		return fmt.Errorf("hubstore: invalid session role %q", n.Role)
	case strings.TrimSpace(n.Host) == "":
		return errors.New("hubstore: session host is required")
	case n.IdleTimeout < time.Millisecond:
		return errors.New("hubstore: session idle timeout must be positive")
	case n.Now.IsZero():
		return errors.New("hubstore: session creation time is required")
	case !n.AbsoluteExpiresAt.After(n.Now):
		return errors.New("hubstore: session absolute expiry must be after creation")
	}
	return nil
}

// slideIdle is the idle deadline for a session used at now.
func slideIdle(now time.Time, idle time.Duration, absolute time.Time) time.Time {
	d := now.Add(idle)
	if d.After(absolute) {
		return absolute
	}
	return d
}

const sessionCols = `session_id, subject, username, role, host, auth_time, created_at, last_seen_at, idle_timeout_ms,
  idle_expires_at, absolute_expires_at, revoked_at`

func scanSession(r scanner) (Session, error) {
	var (
		s                              Session
		auth, created, seen, idle, abs string
		idleMS                         int64
		revoked                        sql.NullString
	)
	if err := r.Scan(&s.SessionID, &s.Subject, &s.Username, &s.Role, &s.Host, &auth, &created, &seen, &idleMS,
		&idle, &abs, &revoked); err != nil {
		return Session{}, err
	}
	s.IdleTimeout = time.Duration(idleMS) * time.Millisecond
	for _, f := range []struct {
		src string
		dst *time.Time
	}{{auth, &s.AuthTime}, {created, &s.CreatedAt}, {seen, &s.LastSeenAt}, {idle, &s.IdleExpiresAt}, {abs, &s.AbsoluteExpiresAt}} {
		v, err := parseTime(f.src)
		if err != nil {
			return Session{}, err
		}
		*f.dst = v
	}
	if revoked.Valid {
		v, err := parseTime(revoked.String)
		if err != nil {
			return Session{}, err
		}
		s.RevokedAt = &v
	}
	return s, nil
}

func (s *sqlStore) CreateSession(ctx context.Context, n NewSession) (Session, error) {
	if err := validateNewSession(n); err != nil {
		return Session{}, err
	}
	if n.SessionID == "" {
		n.SessionID = newID()
	}
	if n.AuthTime.IsZero() {
		n.AuthTime = n.Now
	}
	now := n.Now.UTC()
	sess := Session{
		SessionID: n.SessionID, Subject: n.Subject, Username: n.Username, Role: n.Role, Host: n.Host,
		AuthTime: n.AuthTime.UTC(), CreatedAt: now, LastSeenAt: now,
		IdleTimeout:       n.IdleTimeout.Truncate(time.Millisecond),
		IdleExpiresAt:     slideIdle(now, n.IdleTimeout.Truncate(time.Millisecond), n.AbsoluteExpiresAt.UTC()),
		AbsoluteExpiresAt: n.AbsoluteExpiresAt.UTC(),
	}
	_, err := s.exec(ctx, `INSERT INTO hub_sessions (session_id, session_hash, subject, username, role, host, auth_time,
  created_at, last_seen_at, idle_timeout_ms, idle_expires_at, absolute_expires_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		sess.SessionID, n.IDHash, sess.Subject, sess.Username, sess.Role, sess.Host, formatTime(sess.AuthTime),
		formatTime(sess.CreatedAt), formatTime(sess.LastSeenAt), sess.IdleTimeout.Milliseconds(),
		formatTime(sess.IdleExpiresAt), formatTime(sess.AbsoluteExpiresAt))
	if s.d.isUnique(err) {
		return Session{}, ErrSessionExists
	}
	if err != nil {
		return Session{}, err
	}
	return sess, nil
}

func (s *sqlStore) LookupSessionByHash(ctx context.Context, hash string, now time.Time) (Session, error) {
	if !validHash(hash) {
		return Session{}, ErrSessionNotFound
	}
	sess, err := scanSession(s.queryRow(ctx, `SELECT `+sessionCols+` FROM hub_sessions WHERE session_hash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, err
	}
	if !sess.ActiveAt(now) {
		return Session{}, ErrSessionNotFound
	}
	now = now.UTC()
	idle := slideIdle(now, sess.IdleTimeout, sess.AbsoluteExpiresAt)
	// The guard repeats the liveness checks so a revoke or expiry that lands
	// between the read and this write wins.
	res, err := s.exec(ctx, `UPDATE hub_sessions SET last_seen_at = ?, idle_expires_at = ?
WHERE session_id = ? AND revoked_at IS NULL AND idle_expires_at > ? AND absolute_expires_at > ?`,
		formatTime(now), formatTime(idle), sess.SessionID, formatTime(now), formatTime(now))
	if err != nil {
		return Session{}, err
	}
	if affected(res) == 0 {
		return Session{}, ErrSessionNotFound
	}
	sess.LastSeenAt, sess.IdleExpiresAt = now, idle
	return sess, nil
}

func (s *sqlStore) GetSession(ctx context.Context, sessionID string) (Session, error) {
	sess, err := scanSession(s.queryRow(ctx, `SELECT `+sessionCols+` FROM hub_sessions WHERE session_id = ?`, sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	return sess, err
}

func (s *sqlStore) revokeSessionWhere(ctx context.Context, col, val string, now time.Time) error {
	res, err := s.exec(ctx, `UPDATE hub_sessions SET revoked_at = ? WHERE `+col+` = ? AND revoked_at IS NULL`,
		formatTime(now), val)
	if err != nil {
		return err
	}
	if affected(res) > 0 {
		return nil
	}
	var one int
	err = s.queryRow(ctx, `SELECT 1 FROM hub_sessions WHERE `+col+` = ?`, val).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionNotFound
	}
	return err
}

func (s *sqlStore) RevokeSession(ctx context.Context, sessionID string, now time.Time) error {
	return s.revokeSessionWhere(ctx, "session_id", sessionID, now)
}

func (s *sqlStore) RevokeSessionByHash(ctx context.Context, hash string, now time.Time) error {
	return s.revokeSessionWhere(ctx, "session_hash", hash, now)
}

func (s *sqlStore) RevokeSubjectSessions(ctx context.Context, subject string, now time.Time) (int, error) {
	res, err := s.exec(ctx, `UPDATE hub_sessions SET revoked_at = ? WHERE subject = ? AND revoked_at IS NULL`,
		formatTime(now), subject)
	if err != nil {
		return 0, err
	}
	if n := affected(res); n > 0 {
		return int(n), nil
	}
	var one int
	err = s.queryRow(ctx, `SELECT 1 FROM hub_sessions WHERE subject = ?`, subject).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrSessionNotFound
	}
	return 0, err
}

func (s *sqlStore) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.query(ctx, `SELECT `+sessionCols+` FROM hub_sessions ORDER BY created_at DESC, session_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *sqlStore) PruneSessions(ctx context.Context, before time.Time) (int, error) {
	b := formatTime(before)
	res, err := s.exec(ctx, `DELETE FROM hub_sessions
WHERE revoked_at <= ? OR idle_expires_at <= ? OR absolute_expires_at <= ?`, b, b, b)
	if err != nil {
		return 0, err
	}
	return int(affected(res)), nil
}
