package doltbeads

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// requiredSchema is the least this client reads or writes: table -> columns.
var requiredSchema = []struct {
	table   string
	columns []string
}{
	{"issues", []string{
		"id", "title", "description", "notes", "status", "priority", "issue_type", "assignee",
		"created_at", "updated_at", "closed_at", "close_reason", "external_ref", "metadata",
		"defer_until", "started_at", "ephemeral", "pinned", "is_blocked",
	}},
	{"dependencies", []string{"id", "issue_id", "type", "depends_on_issue_id", "created_at", "created_by"}},
	{"labels", []string{"issue_id", "label"}},
	{"comments", []string{"id", "issue_id", "author", "text", "created_at"}},
}

const mysqlNoSuchTable = 1146

// Probe checks that the database has the tables and columns this client
// needs, by SHOW COLUMNS on each. A mismatch is an error matching ErrSchema
// that lists every missing table and column; an unreachable server is
// reported as beads.ErrUnreachable. The result is remembered for Healthy.
func (c *Client) Probe(ctx context.Context) error {
	err := probeSchema(ctx, c.db)
	c.mu.Lock()
	c.probed, c.probeErr = err == nil, err
	c.mu.Unlock()
	return err
}

// Healthy returns the outcome of the latest probe: nil once one passed, the
// probe error until then. A server never probed reports nil. It only reports
// the schema probe: it does no I/O, so a database that went away since the
// last probe still reads healthy until a call fails.
func (c *Client) Healthy() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probeErr
}

// ensureSchema probes on first use, and again after a failed probe, so a
// database that is fixed (or comes back) recovers without a restart.
func (c *Client) ensureSchema(ctx context.Context) error {
	c.mu.Lock()
	ok := c.probed
	c.mu.Unlock()
	if ok {
		return nil
	}
	return c.Probe(ctx)
}

func probeSchema(ctx context.Context, db *sql.DB) error {
	var missing []string
	for _, want := range requiredSchema {
		have, err := showColumns(ctx, db, want.table)
		var my *mysql.MySQLError
		switch {
		case errors.As(err, &my) && my.Number == mysqlNoSuchTable:
			missing = append(missing, "table "+want.table)
			continue
		case err != nil:
			return fail("schema probe", err)
		}
		for _, col := range want.columns {
			if _, ok := have[col]; !ok {
				missing = append(missing, want.table+"."+col)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return newErr(ErrSchema, nil, "dolt schema probe: missing %s", strings.Join(missing, ", "))
	}
	return nil
}

func showColumns(ctx context.Context, db *sql.DB, table string) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, "SHOW COLUMNS FROM `"+table+"`")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	have := map[string]struct{}{}
	for rows.Next() {
		cells := make([]sql.RawBytes, len(cols))
		dest := make([]any, len(cols))
		for i := range cells {
			dest[i] = &cells[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		have[string(cells[0])] = struct{}{} // Field is SHOW COLUMNS' first column
	}
	return have, rows.Err()
}
