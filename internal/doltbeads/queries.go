package doltbeads

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
)

// The statements below are the whole SQL surface. Reads select ids first and
// then fetch records, labels and dependency edges for those ids in batches,
// so a listing costs a fixed number of statements whatever its size.

const (
	// blockedCTE defines blocked_transitively as bd's ready_issues view does:
	// every bead with an unsatisfied "blocks" edge, plus the descendants of
	// such a bead down parent-child edges.
	blockedCTE = `WITH RECURSIVE blocked_directly AS (
  SELECT DISTINCT d.issue_id
  FROM dependencies d
  JOIN issues blocker ON blocker.id = d.depends_on_issue_id
  WHERE d.type = 'blocks' AND blocker.status NOT IN ('closed', 'pinned')
), blocked_transitively AS (
  SELECT issue_id, 0 AS depth FROM blocked_directly
  UNION ALL
  SELECT d.issue_id, bt.depth + 1
  FROM blocked_transitively bt
  JOIN dependencies d ON d.depends_on_issue_id = bt.issue_id
  WHERE d.type = 'parent-child' AND bt.depth < 50
)
`

	// sqlReadyIDs selects what `bd ready` returns: open, not ephemeral, not
	// pinned, not a molecule, not deferred (nor under a deferred parent), and
	// with no unsatisfied "blocks" edge, directly or inherited down
	// parent-child edges. It is verified id-for-id against `bd ready --json
	// --limit 0` on a live tracker.
	sqlReadyIDs = blockedCTE + `SELECT i.id FROM issues i
WHERE i.status = 'open'
  AND (i.ephemeral = 0 OR i.ephemeral IS NULL)
  AND (i.pinned = 0 OR i.pinned IS NULL)
  AND i.issue_type <> 'molecule'
  AND (i.defer_until IS NULL OR i.defer_until <= UTC_TIMESTAMP())
  AND NOT EXISTS (SELECT 1 FROM blocked_transitively bt WHERE bt.issue_id = i.id)
  AND NOT EXISTS (
    SELECT 1 FROM dependencies d_parent
    JOIN issues parent ON parent.id = d_parent.depends_on_issue_id
    WHERE d_parent.issue_id = i.id AND d_parent.type = 'parent-child'
      AND parent.defer_until IS NOT NULL AND parent.defer_until > UTC_TIMESTAMP())
ORDER BY i.priority, i.created_at, i.id`

	// sqlRecomputeBlocked refreshes the stored is_blocked flag that `bd
	// ready` reads, which bd itself maintains on every dependency or status
	// change. Closed beads are never blocked.
	sqlRecomputeBlocked = blockedCTE + `UPDATE issues SET is_blocked = (status <> 'closed' AND id IN (SELECT issue_id FROM blocked_transitively))
WHERE is_blocked <> (status <> 'closed' AND id IN (SELECT issue_id FROM blocked_transitively))`

	sqlUnfinishedIDs = `SELECT id FROM issues
WHERE status <> 'closed' AND (ephemeral = 0 OR ephemeral IS NULL)
ORDER BY priority, created_at, id`

	sqlCommentRows = `SELECT id, issue_id, author, text, created_at FROM comments
WHERE issue_id = ? ORDER BY created_at, id`

	sqlChildIDs = `SELECT i.id FROM issues i
JOIN dependencies d ON d.issue_id = i.id AND d.type = 'parent-child' AND d.depends_on_issue_id = ?
WHERE i.status <> 'closed'
ORDER BY i.priority, i.created_at, i.id`

	sqlParentEdges = `SELECT issue_id, depends_on_issue_id FROM dependencies
WHERE type = 'parent-child' AND depends_on_issue_id IS NOT NULL
ORDER BY depends_on_issue_id, created_at, issue_id`

	sqlResearchRoots = `SELECT id, metadata FROM issues
WHERE JSON_EXTRACT(metadata, '$.goal_bead') IS NOT NULL
  AND JSON_UNQUOTE(JSON_EXTRACT(metadata, '$.workflow')) = 'research'
ORDER BY created_at, id`

	sqlHolder = `SELECT status, COALESCE(assignee, '') FROM issues WHERE id = ?`

	sqlIssueRows = `SELECT id, title, description, external_ref, notes, status, issue_type, priority, created_at, closed_at, metadata
FROM issues WHERE id IN (%s)`

	sqlLabelRows = `SELECT issue_id, label FROM labels WHERE issue_id IN (%s) ORDER BY issue_id, label`

	sqlDependencyRows = `SELECT d.issue_id, d.depends_on_issue_id, d.type, COALESCE(t.status, '')
FROM dependencies d
LEFT JOIN issues t ON t.id = d.depends_on_issue_id
WHERE d.issue_id IN (%s) AND d.depends_on_issue_id IS NOT NULL
ORDER BY d.issue_id, d.created_at, d.depends_on_issue_id`

	sqlClaim = `UPDATE issues SET status = 'in_progress', assignee = ?, started_at = ?, updated_at = ?
WHERE id = ? AND status = 'open'`

	sqlRelease = `UPDATE issues SET status = 'open', assignee = '', updated_at = ?
WHERE id = ? AND status IN ('open', 'in_progress')`

	sqlReopen = `UPDATE issues SET status = 'open', assignee = '', updated_at = ?
WHERE id = ? AND status IN ('open', 'in_progress', 'blocked')`

	sqlBlock = `UPDATE issues SET status = 'blocked', assignee = '', updated_at = ? WHERE id = ?`

	sqlClose = `UPDATE issues SET status = 'closed', closed_at = ?, close_reason = ?, updated_at = ?
WHERE id = ? AND status <> 'closed'`

	sqlAppendNote = `UPDATE issues
SET notes = CASE WHEN notes IS NULL OR notes = '' THEN ? ELSE CONCAT(notes, '\n', ?) END, updated_at = ?
WHERE id = ?`

	sqlAddLabel    = `INSERT IGNORE INTO labels (issue_id, label) VALUES (?, ?)`
	sqlRemoveLabel = `DELETE FROM labels WHERE issue_id = ? AND label = ?`

	sqlComment = `INSERT INTO comments (id, issue_id, author, text, created_at) VALUES (?, ?, ?, ?, ?)`

	sqlSetMetadata = `UPDATE issues SET metadata = ?, updated_at = ? WHERE id = ?`

	sqlIssueExists = `SELECT id FROM issues WHERE id = ?`

	sqlIssuePrefix = "SELECT value FROM config WHERE `key` = 'issue_prefix'"

	sqlCreateIssue = `INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type, created_at, updated_at, is_blocked)
VALUES (?, ?, ?, '', '', '', 'open', ?, ?, ?, ?, 0)`

	// sqlAddDependency inserts an edge unless that exact edge exists:
	// dependencies has no uniqueness constraint beyond its row id.
	sqlAddDependency = `INSERT INTO dependencies (id, issue_id, type, depends_on_issue_id, created_at, created_by)
SELECT ?, ?, ?, ?, ?, ? FROM DUAL
WHERE NOT EXISTS (SELECT 1 FROM dependencies WHERE issue_id = ? AND depends_on_issue_id = ? AND type = ?)`

	// sqlRemoveDependency deletes one exact edge.
	sqlRemoveDependency = `DELETE FROM dependencies WHERE issue_id = ? AND depends_on_issue_id = ? AND type = ?`

	sqlDoltCommit = `CALL DOLT_COMMIT('-Am', ?)`
)

// sqlClosedSince counts the distinct beads closed at or after the first
// argument that carry any of the n labels that follow.
func sqlClosedSince(n int) string {
	return `SELECT COUNT(DISTINCT i.id) FROM issues i
JOIN labels l ON l.issue_id = i.id
WHERE i.status = 'closed' AND i.closed_at >= ? AND l.label IN (` + placeholders(n) + `)`
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// listArgs is the normalized form of a ListFilter: statuses is nil for "all
// statuses" and the default otherwise, and limit is already clamped.
type listArgs struct {
	statuses  []string
	label     string
	issueType string
	parent    string
	query     string
	limit     int
}

// sqlListIDs builds the List id query. Ephemeral wisps are always excluded;
// every other filter is an optional clause, bound as an argument.
func sqlListIDs(a listArgs) (string, []any) {
	var (
		where []string
		args  []any
	)
	where = append(where, "(i.ephemeral = 0 OR i.ephemeral IS NULL)")
	if len(a.statuses) > 0 {
		where = append(where, "i.status IN ("+placeholders(len(a.statuses))+")")
		for _, s := range a.statuses {
			args = append(args, s)
		}
	} else if a.statuses == nil {
		where = append(where, "i.status <> 'closed'")
	}
	if a.label != "" {
		where = append(where, "EXISTS (SELECT 1 FROM labels l WHERE l.issue_id = i.id AND l.label = ?)")
		args = append(args, a.label)
	}
	if a.issueType != "" {
		where = append(where, "i.issue_type = ?")
		args = append(args, a.issueType)
	}
	if a.parent != "" {
		where = append(where, "EXISTS (SELECT 1 FROM dependencies d WHERE d.issue_id = i.id AND d.type = 'parent-child' AND d.depends_on_issue_id = ?)")
		args = append(args, a.parent)
	}
	if a.query != "" {
		pattern := "%" + likeEscaper.Replace(strings.ToLower(a.query)) + "%"
		where = append(where, `(LOWER(i.id) LIKE ? OR LOWER(i.title) LIKE ? OR EXISTS (SELECT 1 FROM labels l WHERE l.issue_id = i.id AND LOWER(l.label) LIKE ?))`)
		args = append(args, pattern, pattern, pattern)
	}
	args = append(args, a.limit)
	return `SELECT i.id FROM issues i
WHERE ` + strings.Join(where, "\n  AND ") + `
ORDER BY i.priority, i.created_at, i.id
LIMIT ?`, args
}

// likeEscaper escapes LIKE wildcards and the escape character itself.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// shape picks which of beads.Dependency's two field sets a record carries:
// the `bd show` shape {id, dependency_type, status} or the `bd list` shape
// {issue_id, depends_on_id, type}.
type shape int

const (
	listShape shape = iota
	showShape
)

func queryIDs(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// parentEdges maps every parent in the tracker, any status, to its direct
// children's ids.
func parentEdges(ctx context.Context, q querier) (map[string][]string, error) {
	rows, err := q.QueryContext(ctx, sqlParentEdges)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		out[parent] = append(out[parent], child)
	}
	return out, rows.Err()
}

// fetchRecords returns the records for ids, in ids order, skipping ids that
// no longer exist. Each carries its labels, its dependencies in the given
// shape and its parent (the target of its parent-child edge).
func fetchRecords(ctx context.Context, q querier, ids []string, sh shape) ([]beads.Record, error) {
	byID := make(map[string]*beads.Record, len(ids))
	for start := 0; start < len(ids); start += fetchBatch {
		batch := ids[start:min(start+fetchBatch, len(ids))]
		if err := fetchBatchInto(ctx, q, batch, sh, byID); err != nil {
			return nil, err
		}
	}
	out := make([]beads.Record, 0, len(ids))
	for _, id := range ids {
		if rec, ok := byID[id]; ok {
			out = append(out, *rec)
			delete(byID, id) // a repeated id yields one record
		}
	}
	return out, nil
}

func fetchBatchInto(ctx context.Context, q querier, batch []string, sh shape, byID map[string]*beads.Record) error {
	in := placeholders(len(batch))
	args := make([]any, len(batch))
	for i, id := range batch {
		args[i] = id
	}

	rows, err := q.QueryContext(ctx, strings.Replace(sqlIssueRows, "%s", in, 1), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var (
			rec                                  beads.Record
			external, notes, issueType, metadata sql.NullString
			description                          sql.NullString
			priority                             sql.NullInt64
			created, closed                      sql.NullTime
		)
		if err := rows.Scan(&rec.ID, &rec.Title, &description, &external, &notes, &rec.Status, &issueType, &priority, &created, &closed, &metadata); err != nil {
			_ = rows.Close()
			return err
		}
		rec.Description, rec.ExternalRef, rec.Notes, rec.IssueType = description.String, external.String, notes.String, issueType.String
		if priority.Valid {
			p := int(priority.Int64)
			rec.Priority = &p
		}
		rec.CreatedAt, rec.ClosedAt = rfc3339(created), rfc3339(closed)
		rec.Metadata = rawMetadata(metadata.String)
		byID[rec.ID] = &rec
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	rows, err = q.QueryContext(ctx, strings.Replace(sqlLabelRows, "%s", in, 1), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			_ = rows.Close()
			return err
		}
		if rec, ok := byID[id]; ok {
			rec.Labels = append(rec.Labels, label)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	rows, err = q.QueryContext(ctx, strings.Replace(sqlDependencyRows, "%s", in, 1), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issue, target, kind, status string
		if err := rows.Scan(&issue, &target, &kind, &status); err != nil {
			return err
		}
		rec, ok := byID[issue]
		if !ok {
			continue
		}
		if kind == "parent-child" && rec.Parent == "" {
			rec.Parent = target
		}
		if sh == showShape {
			rec.Dependencies = append(rec.Dependencies, beads.Dependency{ID: target, DependencyType: kind, Status: status})
		} else {
			rec.Dependencies = append(rec.Dependencies, beads.Dependency{IssueID: issue, DependsOnID: target, Type: kind})
		}
	}
	return rows.Err()
}

func rfc3339(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.UTC().Format(time.RFC3339)
}

// rawMetadata keeps the stored JSON as-is; absent, empty and JSON null are
// nil, as beads.Record documents.
func rawMetadata(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return nil
	}
	return json.RawMessage(s)
}
