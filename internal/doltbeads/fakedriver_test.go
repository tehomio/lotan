package doltbeads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDolt is a scripted database/sql driver: it records every statement the
// client sends and answers it from the first registered rule whose text the
// statement contains. A statement no rule answers fails the test, so a
// client that strays from the SQL a test expects is caught, not ignored.
type fakeDolt struct {
	t     *testing.T
	mu    sync.Mutex
	rules []rule
	log   []stmt
	// commitErr, when set, fails every transaction commit.
	commitErr error
}

type stmt struct {
	kind string // query, exec, begin, commit, rollback
	sql  string
	args []driver.Value
}

type rule struct {
	contains string
	answer   func(args []driver.Value) (reply, error)
}

type reply struct {
	cols     []string
	rows     [][]driver.Value
	affected int64
}

func rowsOf(cols []string, rows ...[]driver.Value) reply { return reply{cols: cols, rows: rows} }
func affected(n int64) reply                             { return reply{affected: n} }

// newFakeDolt returns a database with a complete bd schema, a DOLT_COMMIT
// that always succeeds, and nothing else answered.
func newFakeDolt(t *testing.T) (*fakeDolt, *Client) {
	t.Helper()
	return newFakeDoltWith(t, Config{Actor: "worker-a"})
}

// newFakeDoltWith builds the client through the public New constructor with cfg.
func newFakeDoltWith(t *testing.T, cfg Config) (*fakeDolt, *Client) {
	t.Helper()
	f := &fakeDolt{t: t}
	for _, want := range requiredSchema {
		f.respond("SHOW COLUMNS FROM `"+want.table+"`", showColumnsReply(want.columns...))
	}
	f.respond("CALL DOLT_COMMIT", affected(0))
	db := sql.OpenDB(fakeConnector{f})
	t.Cleanup(func() { _ = db.Close() })
	c := New(db, cfg)
	c.now = func() time.Time { return time.Date(2026, 12, 17, 21, 0, 0, 500, time.UTC) }
	return f, c
}

func showColumnsReply(fields ...string) reply {
	r := reply{cols: []string{"Field", "Type", "Null", "Key", "Default", "Extra"}}
	for _, name := range fields {
		r.rows = append(r.rows, []driver.Value{name, "varchar(255)", "YES", "", nil, ""})
	}
	return r
}

// respond answers statements containing contains with r, ahead of earlier rules.
func (f *fakeDolt) respond(contains string, r reply) {
	f.answer(contains, func([]driver.Value) (reply, error) { return r, nil })
}

func (f *fakeDolt) fail(contains string, err error) {
	f.answer(contains, func([]driver.Value) (reply, error) { return reply{}, err })
}

func (f *fakeDolt) answer(contains string, fn func([]driver.Value) (reply, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append([]rule{{contains: normalize(contains), answer: fn}}, f.rules...)
}

func normalize(s string) string { return strings.Join(strings.Fields(s), " ") }

// statements returns the recorded SQL of kinds query/exec, in order.
func (f *fakeDolt) statements() []stmt {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []stmt
	for _, s := range f.log {
		if s.kind == "query" || s.kind == "exec" {
			out = append(out, s)
		}
	}
	return out
}

// events returns every recorded event as "kind" or "kind: first-40-chars".
func (f *fakeDolt) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.log {
		if s.sql == "" {
			out = append(out, s.kind)
			continue
		}
		out = append(out, s.kind+": "+s.sql[:min(len(s.sql), 40)])
	}
	return out
}

// sent returns the recorded statements containing contains.
func (f *fakeDolt) sent(contains string) []stmt {
	var out []stmt
	for _, s := range f.statements() {
		if strings.Contains(s.sql, normalize(contains)) {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeDolt) handle(kind, query string, named []driver.NamedValue) (reply, error) {
	args := make([]driver.Value, len(named))
	for i, a := range named {
		args[i] = a.Value
	}
	query = normalize(query)
	f.mu.Lock()
	f.log = append(f.log, stmt{kind: kind, sql: query, args: args})
	var answer func([]driver.Value) (reply, error)
	for _, r := range f.rules {
		if strings.Contains(query, r.contains) {
			answer = r.answer
			break
		}
	}
	f.mu.Unlock()
	if answer == nil {
		f.t.Errorf("fake dolt: unexpected statement: %s", query)
		return reply{}, errors.New("fake dolt: unexpected statement")
	}
	return answer(args)
}

func (f *fakeDolt) note(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, stmt{kind: kind})
}

type fakeConnector struct{ f *fakeDolt }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn(c), nil }
func (c fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use the connector") }

type fakeConn struct{ f *fakeDolt }

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake dolt: no prepare") }
func (fakeConn) Close() error                        { return nil }
func (c fakeConn) Begin() (driver.Tx, error)         { c.f.note("begin"); return fakeTx(c), nil }
func (c fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.Begin()
}

func (c fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := c.f.handle("query", query, args)
	if err != nil {
		return nil, err
	}
	return &fakeRows{r: r}, nil
}

func (c fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.f.handle("exec", query, args)
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(r.affected), nil
}

type fakeTx struct{ f *fakeDolt }

func (t fakeTx) Commit() error {
	t.f.note("commit")
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	return t.f.commitErr
}
func (t fakeTx) Rollback() error { t.f.note("rollback"); return nil }

type fakeRows struct {
	r reply
	i int
}

func (r *fakeRows) Columns() []string { return r.r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.r.rows) {
		return io.EOF
	}
	copy(dest, r.r.rows[r.i])
	r.i++
	return nil
}
