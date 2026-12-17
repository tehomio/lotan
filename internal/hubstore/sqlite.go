package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

// sqliteConstraint is SQLITE_CONSTRAINT; extended codes carry it in the low byte.
const sqliteConstraint = 19

// openSQLite opens (creating if needed) a SQLite store at dsn: a filesystem
// path (the caller expands "~") or a "file:" URI. WAL, foreign keys and a 5s
// busy timeout are applied to every connection; writes are serialized by
// limiting the pool to one connection.
func openSQLite(ctx context.Context, dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("hubstore: empty sqlite DSN")
	}
	u := url.URL{Scheme: "file"}
	var q url.Values
	switch {
	case strings.HasPrefix(dsn, "file:"):
		parsed, err := url.Parse(dsn)
		if err != nil {
			return nil, fmt.Errorf("hubstore: parse sqlite DSN: %w", err)
		}
		u, q = *parsed, parsed.Query()
	default:
		abs, err := filepath.Abs(dsn)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			return nil, err
		}
		u.Path = filepath.ToSlash(abs)
		q = url.Values{}
	}
	for _, p := range []string{"journal_mode(WAL)", "foreign_keys(1)", "busy_timeout(5000)"} {
		q.Add("_pragma", p)
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hubstore: open sqlite: %w", err)
	}
	return db, nil
}

func sqliteConstraintError(err error, marker string) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) || se.Code()&0xff != sqliteConstraint {
		return false
	}
	return strings.Contains(se.Error(), marker)
}
