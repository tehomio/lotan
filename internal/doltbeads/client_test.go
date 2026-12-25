package doltbeads

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
)

var (
	issueCols = []string{"id", "title", "description", "external_ref", "notes", "status", "issue_type", "priority", "created_at", "closed_at", "metadata"}
	created   = time.Date(2026, 12, 15, 4, 25, 19, 0, time.UTC)
	closedAt  = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
)

func issue(id, status string) []driver.Value {
	return []driver.Value{id, "title " + id, "", nil, "", status, "task", int64(2), created, nil, []byte(`{}`)}
}

func closedIssue(id string) []driver.Value {
	row := issue(id, "closed")
	row[9] = closedAt
	return row
}

// serveRecords answers the three statements a record fetch runs.
func serveRecords(f *fakeDolt, issues, labels, deps [][]driver.Value) {
	f.respond("FROM issues WHERE id IN", rowsOf(issueCols, issues...))
	f.respond("FROM labels WHERE issue_id IN", rowsOf([]string{"issue_id", "label"}, labels...))
	f.respond("FROM dependencies d LEFT JOIN issues t", rowsOf([]string{"issue_id", "depends_on_issue_id", "type", "status"}, deps...))
}

func ids(ids ...string) reply {
	r := reply{cols: []string{"id"}}
	for _, id := range ids {
		r.rows = append(r.rows, []driver.Value{id})
	}
	return r
}

func holderIs(f *fakeDolt, status, assignee string) {
	f.respond("SELECT status, COALESCE(assignee", rowsOf([]string{"status", "assignee"}, []driver.Value{status, assignee}))
}

func noHolder(f *fakeDolt) {
	f.respond("SELECT status, COALESCE(assignee", rowsOf([]string{"status", "assignee"}))
}

func ended(f *fakeDolt) string {
	ev := f.events()
	return ev[len(ev)-1]
}

func ids2(recs []beads.Record) []string {
	out := []string{}
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

func TestSchemaProbe(t *testing.T) {
	t.Run("missing column and table are named in an ErrSchema", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("SHOW COLUMNS FROM `labels`", showColumnsReply("issue_id")) // no label
		f.fail("SHOW COLUMNS FROM `comments`", &mysql.MySQLError{Number: 1146, Message: "table not found: comments"})
		_, err := c.Ready()
		if !errors.Is(err, ErrSchema) || !errors.Is(err, errs.ErrBeads) {
			t.Fatalf("Ready() = %v, want ErrSchema and errs.ErrBeads", err)
		}
		for _, want := range []string{"labels.label", "table comments"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %q", err, want)
			}
		}
		if got := c.Healthy(); !errors.Is(got, ErrSchema) {
			t.Errorf("Healthy() = %v, want the probe error", got)
		}
		if len(f.sent("FROM issues")) != 0 {
			t.Error("a record query ran against a database that failed the probe")
		}
	})

	t.Run("an unreachable server is ErrUnreachable and recovers once reachable", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.fail("SHOW COLUMNS FROM `issues`", &net.OpError{Op: "dial", Err: errors.New("connection refused")})
		if _, err := c.Ready(); !errors.Is(err, beads.ErrUnreachable) {
			t.Fatalf("Ready() = %v, want beads.ErrUnreachable", err)
		}
		f.respond("SHOW COLUMNS FROM `issues`", showColumnsReply(requiredSchema[0].columns...))
		f.respond("WITH RECURSIVE", ids())
		serveRecords(f, nil, nil, nil)
		if _, err := c.Ready(); err != nil {
			t.Fatalf("Ready() after the server returned = %v", err)
		}
		if err := c.Healthy(); err != nil {
			t.Errorf("Healthy() = %v after a passing probe", err)
		}
	})
}

func TestReadsCarryBothDependencyShapes(t *testing.T) {
	f, c := newFakeDolt(t)
	f.respond("WITH RECURSIVE", ids("a"))
	f.respond("SELECT id FROM issues WHERE status <> 'closed'", ids("a", "b"))
	a := issue("a", "open")
	a[7] = nil
	serveRecords(f,
		[][]driver.Value{a, issue("b", "open")},
		[][]driver.Value{{"a", "domain:lotan"}, {"a", "persona:mid-engineer"}},
		[][]driver.Value{
			{"a", "p", "parent-child", "open"},
			{"a", "x", "blocks", "open"},
			{"a", "y", "blocks", "closed"},
		})

	ready, err := c.Ready()
	if err != nil {
		t.Fatal(err)
	}
	ready0 := ready[0]
	if ready0.ID != "a" || ready0.Parent != "p" || ready0.Priority != nil || ready0.CreatedAt != "2026-12-15T04:25:19Z" ||
		!slices.Equal(ready0.Labels, []string{"domain:lotan", "persona:mid-engineer"}) {
		t.Errorf("Ready()[0] = %+v", ready0)
	}
	if string(ready0.Metadata) != `{}` {
		t.Errorf("metadata = %s, want {}", ready0.Metadata)
	}
	// The listing shape: only what BlockingEdges reads.
	wantList := []beads.Dependency{
		{IssueID: "a", DependsOnID: "p", Type: "parent-child"},
		{IssueID: "a", DependsOnID: "x", Type: "blocks"},
		{IssueID: "a", DependsOnID: "y", Type: "blocks"},
	}
	if !reflect.DeepEqual(ready0.Dependencies, wantList) {
		t.Errorf("Ready dependencies = %+v, want %+v", ready0.Dependencies, wantList)
	}

	unfinished, err := c.Unfinished()
	if err != nil {
		t.Fatal(err)
	}
	if got := ids2(unfinished); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Unfinished() ids = %v", got)
	}

	// Show carries the `bd show` shape, which BlockersOf reads: the closed
	// blocker is satisfied.
	shown, err := c.Show("a")
	if err != nil {
		t.Fatal(err)
	}
	wantShow := []beads.Dependency{
		{ID: "p", DependencyType: "parent-child", Status: "open"},
		{ID: "x", DependencyType: "blocks", Status: "open"},
		{ID: "y", DependencyType: "blocks", Status: "closed"},
	}
	if !reflect.DeepEqual(shown.Dependencies, wantShow) {
		t.Errorf("Show dependencies = %+v, want %+v", shown.Dependencies, wantShow)
	}
	if got, err := c.Blockers("a"); err != nil || !slices.Equal(got, []string{"x"}) {
		t.Errorf("Blockers(a) = %v, %v, want [x]", got, err)
	}
	if got, err := c.StatusOf("a"); err != nil || got != "open" {
		t.Errorf("StatusOf(a) = %q, %v", got, err)
	}
}

func TestShowMissingBeadIsNotFound(t *testing.T) {
	f, c := newFakeDolt(t)
	serveRecords(f, nil, nil, nil)
	for name, call := range map[string]func() error{
		"Show":        func() error { _, err := c.Show("gone"); return err },
		"ShowBounded": func() error { _, err := c.ShowBounded("gone"); return err },
		"Blockers":    func() error { _, err := c.Blockers("gone"); return err },
		"StatusOf":    func() error { _, err := c.StatusOf("gone"); return err },
	} {
		if err := call(); !errors.Is(err, beads.ErrNotFound) || !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s(gone) = %v, want beads.ErrNotFound and errs.ErrBeads", name, err)
		}
	}
}

func TestTreeReads(t *testing.T) {
	f, c := newFakeDolt(t)
	f.respond("SELECT id FROM issues WHERE status <> 'closed'", ids("c1", "g1", "other"))
	f.respond("JOIN dependencies d ON d.issue_id = i.id AND d.type = 'parent-child'", ids("c1"))
	f.respond("FROM dependencies WHERE type = 'parent-child'", rowsOf([]string{"issue_id", "depends_on_issue_id"},
		[]driver.Value{"c1", "epic"}, []driver.Value{"g1", "c1"}, []driver.Value{"cdone", "epic"}))
	serveRecords(f,
		[][]driver.Value{issue("epic", "open"), issue("c1", "open"), closedIssue("cdone"), issue("g1", "open"), issue("other", "open")},
		nil,
		[][]driver.Value{
			{"c1", "epic", "parent-child", "open"},
			{"g1", "c1", "parent-child", "open"},
			{"cdone", "epic", "parent-child", "open"},
		})

	subtree, err := c.Subtree("epic")
	if err != nil {
		t.Fatal(err)
	}
	if got := ids2(subtree); !slices.Equal(got, []string{"c1", "g1"}) {
		t.Errorf("Subtree(epic) = %v, want [c1 g1]", got)
	}

	children, err := c.Children("epic")
	if err != nil {
		t.Fatal(err)
	}
	if got := ids2(children); !slices.Equal(got, []string{"c1"}) || children[0].Parent != "epic" {
		t.Errorf("Children(epic) = %v (parent %q), want [c1] under epic", got, children[0].Parent)
	}
	if _, err := c.Children(" "); !errors.Is(err, errs.ErrBeads) {
		t.Errorf("Children(blank) = %v, want errs.ErrBeads", err)
	}

	// FocusTree keeps closed descendants and each root's own record first.
	tree, err := c.FocusTree([]string{"epic", "", "epic"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids2(tree); !slices.Equal(got, []string{"epic", "c1", "cdone", "g1"}) {
		t.Errorf("FocusTree(epic) = %v, want [epic c1 cdone g1]", got)
	}
	if got, err := c.FocusTree(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("FocusTree(nil) = %v, %v, want empty non-nil", got, err)
	}
}

func TestClosedSince(t *testing.T) {
	f, c := newFakeDolt(t)
	if n, err := c.ClosedSince(time.Now(), []string{"", ""}); n != 0 || err != nil || len(f.statements()) != 0 {
		t.Errorf("ClosedSince with no labels = %d, %v after %d statements, want 0 without querying", n, err, len(f.statements()))
	}
	f.respond("COUNT(DISTINCT i.id)", rowsOf([]string{"n"}, []driver.Value{int64(3)}))
	since := time.Date(2026, 12, 17, 20, 59, 59, 300_000_000, time.UTC)
	n, err := c.ClosedSince(since, []string{"domain:lotan", "", "domain:x"})
	if err != nil || n != 3 {
		t.Fatalf("ClosedSince = %d, %v, want 3", n, err)
	}
	q := f.sent("COUNT(DISTINCT i.id)")[0]
	// closed_at has second precision: the bound is since ceiled to the second.
	want := []driver.Value{time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC), "domain:lotan", "domain:x"}
	if !reflect.DeepEqual(q.args, want) || !strings.Contains(q.sql, "l.label IN (?,?)") {
		t.Errorf("closed-since query = %q args %v, want args %v", q.sql, q.args, want)
	}
}

func TestResearchGoals(t *testing.T) {
	f, c := newFakeDolt(t)
	f.respond("JSON_EXTRACT(metadata, '$.goal_bead')", rowsOf([]string{"id", "metadata"},
		[]driver.Value{"r1", []byte(`{"goal_bead":" g1 ","workflow":"research"}`)},
		[]driver.Value{"r2", []byte(`{"goal_bead":"g1","workflow":"research"}`)}, // same goal: first listed wins
		[]driver.Value{"r3", []byte(`{"goal_bead":7}`)},                          // not a string: names no goal
		[]driver.Value{"r4", []byte(`{"goal_bead":"g2"}`)},
	))
	got, err := c.ResearchGoals()
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"g1": "r1", "g2": "r4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ResearchGoals() = %v, want %v", got, want)
	}
}

func TestClaim(t *testing.T) {
	t.Run("claims an open bead and records a Dolt commit in one transaction", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'in_progress'", affected(1))
		if err := c.Claim("b-1"); err != nil {
			t.Fatal(err)
		}
		up := f.sent("UPDATE issues SET status = 'in_progress'")
		if len(up) != 1 || !strings.Contains(up[0].sql, "WHERE id = ? AND status = 'open'") {
			t.Fatalf("claim statements = %+v, want one conditional update", up)
		}
		if up[0].args[0] != "worker-a" || up[0].args[3] != "b-1" {
			t.Errorf("claim args = %v, want actor worker-a and bead b-1", up[0].args)
		}
		var tail []string
		for _, e := range f.events() {
			if !strings.HasPrefix(e, "query: SHOW") {
				tail = append(tail, e)
			}
		}
		if len(tail) != 4 || tail[0] != "begin" || !strings.HasPrefix(tail[1], "exec: UPDATE issues") ||
			!strings.HasPrefix(tail[2], "exec: CALL DOLT_COMMIT") || tail[3] != "commit" {
			t.Errorf("claim events = %v, want begin, update, DOLT_COMMIT, commit", tail)
		}
	})

	t.Run("a bead held by someone else is ErrAlreadyClaimed and nothing is committed", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'in_progress'", affected(0))
		holderIs(f, "in_progress", "worker-b")
		err := c.Claim("b-1")
		if !errors.Is(err, ErrAlreadyClaimed) || !errors.Is(err, errs.ErrBeads) {
			t.Fatalf("Claim = %v, want ErrAlreadyClaimed", err)
		}
		if len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v, want a rollback and no DOLT_COMMIT", f.events())
		}
	})

	t.Run("a bead this actor already holds is claimed again without a commit", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'in_progress'", affected(0))
		holderIs(f, "in_progress", "worker-a")
		if err := c.Claim("b-1"); err != nil {
			t.Fatalf("Claim of own bead = %v, want nil", err)
		}
		if len(f.sent("DOLT_COMMIT")) != 0 {
			t.Error("an idempotent claim committed")
		}
	})

	t.Run("a missing bead is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'in_progress'", affected(0))
		noHolder(f)
		if err := c.Claim("b-1"); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Claim = %v, want beads.ErrNotFound", err)
		}
	})

	t.Run("a transport error is re-read and an adopted claim is reported", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'in_progress'", affected(1))
		f.commitErr = &net.DNSError{IsTimeout: true, Err: "i/o timeout"}
		holderIs(f, "in_progress", "worker-a")
		err := c.Claim("b-1")
		if !errors.Is(err, beads.ErrTransport) || !errors.Is(err, beads.ErrClaimAdopted) {
			t.Fatalf("Claim = %v, want ErrTransport and ErrClaimAdopted", err)
		}

		holderIs(f, "open", "")
		err = c.Claim("b-1")
		if !errors.Is(err, beads.ErrTransport) || errors.Is(err, beads.ErrClaimAdopted) {
			t.Fatalf("Claim with a claim that did not land = %v, want ErrTransport only", err)
		}
	})
}

func TestReleaseOnlyMovesWorkableBeads(t *testing.T) {
	t.Run("a held bead goes back to open with the handoff note", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(1))
		f.respond("UPDATE issues SET notes", affected(1))
		if err := c.Release("b-1", "[hub-lease-expired] worker=w1 fencing=1"); err != nil {
			t.Fatal(err)
		}
		rel := f.sent("UPDATE issues SET status = 'open'")
		if len(rel) != 1 || !strings.Contains(rel[0].sql, "assignee = ''") || !strings.Contains(rel[0].sql, "status IN ('open', 'in_progress')") {
			t.Errorf("release statement = %+v", rel)
		}
		note := f.sent("UPDATE issues SET notes")
		if len(note) != 1 || note[0].args[0] != "[hub-lease-expired] worker=w1 fencing=1" {
			t.Errorf("handoff note = %+v", note)
		}
		if len(f.sent("DOLT_COMMIT")) != 1 || ended(f) != "commit" {
			t.Errorf("events = %v, want one DOLT_COMMIT then commit", f.events())
		}
	})

	t.Run("a bead somebody else moved is left alone, un-noted and uncommitted", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(0))
		holderIs(f, beads.StatusBlocked, "")
		if err := c.Release("b-1", "handoff"); err != nil {
			t.Fatalf("Release of a blocked bead = %v, want nil", err)
		}
		if len(f.sent("SET notes")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v, want nothing written", f.events())
		}
	})

	t.Run("a missing bead is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(0))
		noHolder(f)
		if err := c.Release("b-1", ""); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Release = %v, want beads.ErrNotFound", err)
		}
	})

	t.Run("an empty reason writes no note", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(1))
		if err := c.Release("b-1", ""); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("SET notes")) != 0 {
			t.Error("a note was written for an empty reason")
		}
	})
}

func TestReopenMovesParkedBeadsBackToOpen(t *testing.T) {
	t.Run("a blocked bead goes back to open with the note", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(1))
		f.respond("UPDATE issues SET notes", affected(1))
		if err := c.Reopen("b-1", "prerequisite landed"); err != nil {
			t.Fatal(err)
		}
		reopen := f.sent("UPDATE issues SET status = 'open'")
		if len(reopen) != 1 || !strings.Contains(reopen[0].sql, "assignee = ''") || !strings.Contains(reopen[0].sql, "'blocked'") {
			t.Errorf("reopen statement = %+v", reopen)
		}
		note := f.sent("UPDATE issues SET notes")
		if len(note) != 1 || note[0].args[0] != "prerequisite landed" {
			t.Errorf("note = %+v", note)
		}
		if len(f.sent("DOLT_COMMIT")) != 1 || ended(f) != "commit" {
			t.Errorf("events = %v, want one DOLT_COMMIT then commit", f.events())
		}
	})

	t.Run("a closed bead is left untouched and reported", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(0))
		holderIs(f, beads.StatusClosed, "")
		if err := c.Reopen("b-1", "why"); err == nil || errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Reopen of a closed bead = %v, want a non-not-found error", err)
		}
		if len(f.sent("SET notes")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v, want nothing written", f.events())
		}
	})

	t.Run("a missing bead is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'open'", affected(0))
		noHolder(f)
		if err := c.Reopen("b-1", "why"); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Reopen = %v, want beads.ErrNotFound", err)
		}
	})
}

func TestBlockCloseNoteWrites(t *testing.T) {
	t.Run("Block blocks with the reason noted", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'blocked'", affected(1))
		f.respond("UPDATE issues SET notes", affected(1))
		if err := c.Block("b-1", "circuit open"); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("SET status = 'blocked', assignee = ''")) != 1 || f.sent("SET notes")[0].args[0] != "circuit open" || len(f.sent("DOLT_COMMIT")) != 1 {
			t.Errorf("events = %v", f.events())
		}
	})

	t.Run("Block of a missing bead is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'blocked'", affected(0))
		if err := c.Block("b-1", "r"); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("Block = %v, want beads.ErrNotFound", err)
		}
	})

	t.Run("Close records the reason and a Dolt commit", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'closed'", affected(1))
		f.respond("UPDATE issues SET is_blocked", affected(2))
		if err := c.Close("b-1", "merged PR #1"); err != nil {
			t.Fatal(err)
		}
		up := f.sent("SET status = 'closed'")[0]
		if up.args[1] != "merged PR #1" || up.args[3] != "b-1" || len(f.sent("DOLT_COMMIT")) != 1 {
			t.Errorf("close = %+v, events %v", up, f.events())
		}
		// Dependents are released in the same commit: bd ready reads is_blocked.
		var order []string
		for _, e := range f.events() {
			switch {
			case strings.Contains(e, "UPDATE issues SET status = 'c"):
				order = append(order, "close")
			case strings.Contains(e, "WITH RECURSIVE"):
				order = append(order, "recompute")
			case strings.Contains(e, "DOLT_COMMIT"):
				order = append(order, "commit")
			}
		}
		if got := strings.Join(order, ","); got != "close,recompute,commit" {
			t.Errorf("close statements = %s (events %v), want close, recompute, commit", got, f.events())
		}
	})

	t.Run("Close of a closed bead is a quiet no-op", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET status = 'closed'", affected(0))
		holderIs(f, beads.StatusClosed, "")
		if err := c.Close("b-1", "again"); err != nil || len(f.sent("DOLT_COMMIT")) != 0 {
			t.Errorf("Close of closed = %v, events %v", err, f.events())
		}
	})

	t.Run("Close refuses an empty id without touching the database", func(t *testing.T) {
		f, c := newFakeDolt(t)
		if err := c.Close("  ", "r"); !errors.Is(err, errs.ErrBeads) || len(f.statements()) != 0 {
			t.Errorf("Close(blank) = %v after %d statements", err, len(f.statements()))
		}
	})

	t.Run("Note appends text to a bead", func(t *testing.T) {
		f, c := newFakeDolt(t)
		holderIs(f, "open", "")
		f.respond("UPDATE issues SET notes", affected(1))
		if err := c.Note("b-1", "hello"); err != nil {
			t.Fatal(err)
		}
		n := f.sent("SET notes")[0]
		if !strings.Contains(n.sql, "CONCAT(notes, '\\n', ?)") || n.args[0] != "hello" || n.args[3] != "b-1" {
			t.Errorf("note = %+v", n)
		}
	})
}

func TestLabelsAndComments(t *testing.T) {
	t.Run("AddLabel commits only when the label is new", func(t *testing.T) {
		f, c := newFakeDolt(t)
		holderIs(f, "open", "")
		f.respond("INSERT IGNORE INTO labels", affected(1))
		if err := c.AddLabel("b-1", "needs-spec"); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("DOLT_COMMIT")) != 1 {
			t.Errorf("new label events = %v", f.events())
		}
		f.respond("INSERT IGNORE INTO labels", affected(0))
		if err := c.AddLabel("b-1", "needs-spec"); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("DOLT_COMMIT")) != 1 {
			t.Error("re-adding a present label committed")
		}
	})

	t.Run("AddLabel on a missing bead is ErrNotFound and an empty label is refused", func(t *testing.T) {
		f, c := newFakeDolt(t)
		noHolder(f)
		if err := c.AddLabel("b-1", "x"); !errors.Is(err, beads.ErrNotFound) {
			t.Errorf("AddLabel = %v, want beads.ErrNotFound", err)
		}
		if err := c.AddLabel("b-1", " "); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("AddLabel(blank) = %v, want errs.ErrBeads", err)
		}
	})

	t.Run("RemoveLabel is idempotent", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("DELETE FROM labels", affected(0))
		if err := c.RemoveLabel("b-1", "no-auto"); err != nil || len(f.sent("DOLT_COMMIT")) != 0 {
			t.Fatalf("RemoveLabel of absent = %v, events %v", err, f.events())
		}
		f.respond("DELETE FROM labels", affected(1))
		if err := c.RemoveLabel("b-1", "no-auto"); err != nil || len(f.sent("DOLT_COMMIT")) != 1 {
			t.Fatalf("RemoveLabel = %v, events %v", err, f.events())
		}
	})

	t.Run("Comment is authored by the actor with a fresh uuid", func(t *testing.T) {
		f, c := newFakeDolt(t)
		holderIs(f, "open", "")
		f.respond("INSERT INTO comments", affected(1))
		if err := c.Comment("b-1", "looks good"); err != nil {
			t.Fatal(err)
		}
		args := f.sent("INSERT INTO comments")[0].args
		id, _ := args[0].(string)
		if len(id) != 36 || id[14] != '4' || args[1] != "b-1" || args[2] != "worker-a" || args[3] != "looks good" {
			t.Errorf("comment args = %v", args)
		}
	})
}

func TestSetMetadata(t *testing.T) {
	t.Run("replaces metadata with the compacted object", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET metadata", affected(1))
		if err := c.SetMetadata("b-1", json.RawMessage(" {\n \"deploy_run\": \"r1\" } ")); err != nil {
			t.Fatal(err)
		}
		if got := f.sent("SET metadata")[0].args[0]; got != `{"deploy_run":"r1"}` {
			t.Errorf("metadata arg = %v", got)
		}
	})

	t.Run("refuses a non-object or an empty id without touching the database", func(t *testing.T) {
		f, c := newFakeDolt(t)
		for _, bad := range []json.RawMessage{nil, json.RawMessage(`[1]`), json.RawMessage(`{"a":`), json.RawMessage(`"s"`)} {
			if err := c.SetMetadata("b-1", bad); !errors.Is(err, errs.ErrBeads) {
				t.Errorf("SetMetadata(%s) = %v, want errs.ErrBeads", bad, err)
			}
		}
		if err := c.SetMetadata("", json.RawMessage(`{}`)); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("SetMetadata(empty id) = %v", err)
		}
		if len(f.statements()) != 0 {
			t.Errorf("statements = %v, want none", f.statements())
		}
	})

	t.Run("a missing bead is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("UPDATE issues SET metadata", affected(0))
		if err := c.SetMetadata("b-1", json.RawMessage(`{}`)); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("SetMetadata = %v", err)
		}
	})
}

func TestDoltCommitWithNothingToCommitIsNotAFailure(t *testing.T) {
	f, c := newFakeDolt(t)
	f.respond("UPDATE issues SET metadata", affected(1))
	f.fail("CALL DOLT_COMMIT", &mysql.MySQLError{Number: 1105, Message: "nothing to commit"})
	if err := c.SetMetadata("b-1", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("SetMetadata = %v, want nil when Dolt has nothing to commit", err)
	}
	f.fail("CALL DOLT_COMMIT", &mysql.MySQLError{Number: 1105, Message: "boom"})
	if err := c.SetMetadata("b-1", json.RawMessage(`{}`)); err == nil || ended(f) != "rollback" {
		t.Fatalf("SetMetadata with a failing DOLT_COMMIT = %v, events %v, want an error and a rollback", err, f.events())
	}
}

func TestOpenSharesOnePoolPerTracker(t *testing.T) {
	t.Cleanup(ClosePools)
	base := Config{Host: "dolt.example", Database: "lotan", User: "bd", Password: "pw"}
	a, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	if a.db != b.db {
		t.Error("two Opens of one (host, port, database, user) built two pools")
	}
	other := base
	other.Database = "other"
	c, err := Open(other)
	if err != nil {
		t.Fatal(err)
	}
	if c.db == a.db {
		t.Error("two databases share a pool")
	}
	wrong := base
	wrong.Password = "rotated"
	if _, err := Open(wrong); !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Open with different credentials = %v, want errs.ErrConfig", err)
	}
	if _, err := Open(Config{Host: "h"}); !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Open without a database = %v, want errs.ErrConfig", err)
	}
}

// beadsExist answers the existence probe Create and AddDep run: only the
// listed ids exist.
func beadsExist(f *fakeDolt, existing ...string) {
	f.answer("SELECT id FROM issues WHERE id = ?", func(args []driver.Value) (reply, error) {
		for _, id := range existing {
			if args[0] == id {
				return ids(id), nil
			}
		}
		return ids(), nil
	})
}

// serveCreated answers the record fetch for whatever id Create generated.
func serveCreated(f *fakeDolt) {
	serveRecords(f, nil, nil, nil)
	f.answer("FROM issues WHERE id IN", func(args []driver.Value) (reply, error) {
		return rowsOf(issueCols, issue(args[0].(string), "open")), nil
	})
}

func TestCreate(t *testing.T) {
	t.Run("inserts the bead, labels and edges, recomputes is_blocked and commits in one transaction", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("FROM config", rowsOf([]string{"value"}, []driver.Value{"lotan"}))
		beadsExist(f, "lotan-par1", "lotan-blk1", "lotan-blk2", "lotan-cause1")
		f.respond("INSERT INTO issues", affected(1))
		f.respond("UPDATE issues SET metadata", affected(1))
		f.respond("INSERT IGNORE INTO labels", affected(1))
		f.respond("INSERT INTO dependencies", affected(1))
		f.respond("UPDATE issues SET is_blocked", affected(1))
		serveCreated(f)
		prio := 1
		rec, err := c.Create(CreateBeadRequest{
			Title: "Do it", Description: "body", Priority: &prio,
			Labels:   []string{"host:a", "", "host:a", "worker-tag:gpu"},
			Parent:   "lotan-par1",
			Blockers: []string{"lotan-blk1", "lotan-blk2", "lotan-blk1"},
			CausedBy: []string{"lotan-cause1"},
			Metadata: json.RawMessage(`{ "a": 1 }`),
		})
		if err != nil {
			t.Fatal(err)
		}
		inserted := f.sent("INSERT INTO issues")
		if len(inserted) != 1 {
			t.Fatalf("issue inserts = %d, want 1", len(inserted))
		}
		id := inserted[0].args[0].(string)
		if rec.ID != id || rec.Status != "open" {
			t.Errorf("record = %+v, want the created bead %s", rec, id)
		}
		a := inserted[0].args
		if !regexp.MustCompile(`^lotan-[0-9a-z]{4}$`).MatchString(id) || a[1] != "Do it" || a[2] != "body" || a[3] != int64(1) || a[4] != "task" {
			t.Errorf("issue insert args = %v", a)
		}
		var labels []any
		for _, s := range f.sent("INSERT IGNORE INTO labels") {
			if s.args[0] != id {
				t.Errorf("label row for %v, want %s", s.args[0], id)
			}
			labels = append(labels, s.args[1])
		}
		if !reflect.DeepEqual(labels, []any{"host:a", "worker-tag:gpu"}) {
			t.Errorf("labels = %v", labels)
		}
		var edges []string
		for _, s := range f.sent("INSERT INTO dependencies") {
			if s.args[1] != id {
				t.Errorf("edge from %v, want %s", s.args[1], id)
			}
			edges = append(edges, s.args[2].(string)+">"+s.args[3].(string))
		}
		if want := []string{"parent-child>lotan-par1", "blocks>lotan-blk1", "blocks>lotan-blk2", "caused-by>lotan-cause1"}; !slices.Equal(edges, want) {
			t.Errorf("edges = %v, want %v", edges, want)
		}
		metaWrites := f.sent("UPDATE issues SET metadata")
		if len(metaWrites) != 1 || metaWrites[0].args[0] != `{"a":1}` {
			t.Errorf("metadata writes = %+v", metaWrites)
		}
		commit := f.sent("CALL DOLT_COMMIT")
		if len(commit) != 1 || commit[0].args[0] != "lotan-hub: create "+id {
			t.Errorf("commit = %v", commit)
		}
		// Phase order: one transaction wrapping inserts and metadata update,
		// then the is_blocked recompute, then the Dolt commit.
		var begins, commits int
		firstInsert, metaUpdate, lastInsert, recompute, doltCommit, commitAt, beginAt := -1, -1, -1, -1, -1, -1, -1
		for i, e := range f.events() {
			switch {
			case e == "begin":
				begins++
				beginAt = i
			case e == "commit":
				commits++
				commitAt = i
			case strings.HasPrefix(e, "exec: INSERT INTO issues"), strings.HasPrefix(e, "exec: INSERT INTO dependencies"):
				if firstInsert < 0 {
					firstInsert = i
				}
				lastInsert = i
			case strings.HasPrefix(e, "exec: UPDATE issues SET metadata"):
				metaUpdate = i
			case strings.HasPrefix(e, "exec: WITH RECURSIVE"):
				recompute = i
			case strings.HasPrefix(e, "exec: CALL DOLT_COMMIT"):
				doltCommit = i
			}
		}
		if begins != 1 || commits != 1 || firstInsert < 0 || metaUpdate < 0 || beginAt >= firstInsert || firstInsert >= metaUpdate || metaUpdate >= doltCommit || doltCommit >= commitAt {
			t.Errorf("begins = %d at %d, commits = %d at %d, firstInsert = %d, metaUpdate = %d, doltCommit = %d; want begins=1, commits=1, beginAt < firstInsert < metaUpdate < doltCommit < commitAt (events %v)",
				begins, beginAt, commits, commitAt, firstInsert, metaUpdate, doltCommit, f.events())
		}
		if lastInsert >= recompute || recompute >= doltCommit || doltCommit >= commitAt {
			t.Errorf("phase order lastInsert %d, recompute %d, dolt commit %d, commit %d; want lastInsert < recompute < dolt commit < commit (events %v)",
				lastInsert, recompute, doltCommit, commitAt, f.events())
		}
		metaUpdates := f.sent("UPDATE issues SET metadata")
		if len(metaUpdates) != 1 || metaUpdates[0].args[2] != rec.ID {
			t.Errorf("metadata updates = %v, want one for %s", metaUpdates, rec.ID)
		}
	})

	t.Run("a configured prefix skips the config read and a taken id is regenerated", func(t *testing.T) {
		f, c := newFakeDoltWith(t, Config{Prefix: "proj"})
		takenID := ""
		f.answer("SELECT id FROM issues WHERE id = ?", func(args []driver.Value) (reply, error) {
			if takenID == "" {
				takenID = args[0].(string)
				return ids(takenID), nil
			}
			return ids(), nil
		})
		f.respond("INSERT INTO issues", affected(1))
		f.respond("UPDATE issues SET is_blocked", affected(0))
		serveCreated(f)
		rec, err := c.Create(CreateBeadRequest{Title: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if takenID == "" || !strings.HasPrefix(rec.ID, "proj-") || rec.ID == takenID {
			t.Errorf("record id = %q, taken id = %q, want a fresh proj- id", rec.ID, takenID)
		}
		inserted := f.sent("INSERT INTO issues")
		if len(inserted) != 1 || inserted[0].args[0] != rec.ID {
			t.Errorf("issue inserts = %v, want one for %s", inserted, rec.ID)
		}
		if len(f.sent("FROM config")) != 0 {
			t.Errorf("config was read with a configured prefix: events = %v", f.events())
		}
		if prio := inserted[0].args[3]; prio != int64(2) {
			t.Errorf("default priority = %v, want 2", prio)
		}
	})

	t.Run("a missing parent, blocker, or caused-by target is ErrNotFound and nothing is written", func(t *testing.T) {
		for _, req := range []CreateBeadRequest{
			{Title: "t", Parent: "lotan-gone"},
			{Title: "t", Blockers: []string{"lotan-gone"}},
			{Title: "t", CausedBy: []string{"lotan-gone"}},
		} {
			f, c := newFakeDolt(t)
			c.prefix = "lotan"
			beadsExist(f)
			if _, err := c.Create(req); !errors.Is(err, beads.ErrNotFound) || !errors.Is(err, errs.ErrBeads) {
				t.Fatalf("Create(%+v) = %v, want ErrNotFound", req, err)
			}
			if len(f.sent("INSERT")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
				t.Errorf("events = %v", f.events())
			}
		}
	})

	t.Run("invalid requests are refused before the database is touched", func(t *testing.T) {
		bad := 9
		for _, req := range []CreateBeadRequest{
			{Title: " "},
			{Title: "t", Priority: &bad},
			{Title: "t", Metadata: []byte("[]")},
			{Title: "t", Metadata: []byte("{bad")},
		} {
			f, c := newFakeDolt(t)
			if _, err := c.Create(req); !errors.Is(err, errs.ErrBeads) {
				t.Errorf("Create(%+v) = %v, want errs.ErrBeads", req, err)
			}
			if len(f.events()) != 0 {
				t.Errorf("events = %v", f.events())
			}
		}
	})

	t.Run("no configured prefix is a config error", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("FROM config", rowsOf([]string{"value"}))
		if _, err := c.Create(CreateBeadRequest{Title: "t"}); !errors.Is(err, errs.ErrConfig) {
			t.Fatalf("Create = %v, want errs.ErrConfig", err)
		}
		if ended(f) != "rollback" {
			t.Errorf("events = %v", f.events())
		}
	})
}

func TestAddDep(t *testing.T) {
	for _, kind := range []string{"blocks", "parent-child", "caused-by", "discovered-from"} {
		t.Run(kind+" inserts the edge, recomputes is_blocked and commits", func(t *testing.T) {
			f, c := newFakeDolt(t)
			beadsExist(f, "b-1", "b-2")
			f.respond("INSERT INTO dependencies", affected(1))
			f.respond("UPDATE issues SET is_blocked", affected(1))
			if err := c.AddDep("b-1", "b-2", kind); err != nil {
				t.Fatal(err)
			}
			ins := f.sent("INSERT INTO dependencies")
			if len(ins) != 1 || ins[0].args[1] != "b-1" || ins[0].args[2] != kind || ins[0].args[3] != "b-2" || ins[0].args[5] != "worker-a" {
				t.Fatalf("insert = %+v", ins)
			}
			commit := f.sent("CALL DOLT_COMMIT")
			if len(f.sent("UPDATE issues SET is_blocked")) != 1 || len(commit) != 1 || commit[0].args[0] != "lotan-hub: dep b-1 "+kind+" b-2" || ended(f) != "commit" {
				t.Errorf("events = %v", f.events())
			}
		})
	}

	t.Run("an existing edge is a no-op: no recompute, no commit", func(t *testing.T) {
		f, c := newFakeDolt(t)
		beadsExist(f, "b-1", "b-2")
		f.respond("INSERT INTO dependencies", affected(0))
		if err := c.AddDep("b-1", "b-2", "blocks"); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("is_blocked")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v", f.events())
		}
	})

	t.Run("a missing either end is ErrNotFound and nothing is written", func(t *testing.T) {
		for _, existing := range [][]string{{"b-1"}, {"b-2"}} {
			f, c := newFakeDolt(t)
			beadsExist(f, existing...)
			if err := c.AddDep("b-1", "b-2", "blocks"); !errors.Is(err, beads.ErrNotFound) {
				t.Fatalf("AddDep with only %v = %v, want ErrNotFound", existing, err)
			}
			if len(f.sent("INSERT")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 {
				t.Errorf("events = %v", f.events())
			}
		}
	})

	t.Run("an unsupported type, empty id or self edge is refused before the database is touched", func(t *testing.T) {
		for _, a := range [][3]string{{"b-1", "b-2", "related"}, {"b-1", "b-2", ""}, {"", "b-2", "blocks"}, {"b-1", " ", "blocks"}, {"b-1", "b-1", "blocks"}} {
			f, c := newFakeDolt(t)
			if err := c.AddDep(a[0], a[1], a[2]); !errors.Is(err, errs.ErrBeads) {
				t.Errorf("AddDep%v = %v, want errs.ErrBeads", a, err)
			}
			if len(f.events()) != 0 {
				t.Errorf("events = %v", f.events())
			}
		}
	})
}

func TestDetachChildToDiscoveredFrom(t *testing.T) {
	t.Run("swaps parent-child for discovered-from, recomputes is_blocked and commits in one transaction", func(t *testing.T) {
		f, c := newFakeDolt(t)
		beadsExist(f, "chore-1", "epic-1")
		f.respond("DELETE FROM dependencies", affected(1))
		f.respond("INSERT INTO dependencies", affected(1))
		f.respond("UPDATE issues SET is_blocked", affected(1))
		if err := c.DetachChildToDiscoveredFrom("chore-1", "epic-1"); err != nil {
			t.Fatal(err)
		}
		del := f.sent("DELETE FROM dependencies")
		if len(del) != 1 || del[0].args[0] != "chore-1" || del[0].args[1] != "epic-1" || del[0].args[2] != "parent-child" {
			t.Fatalf("delete = %+v", del)
		}
		ins := f.sent("INSERT INTO dependencies")
		if len(ins) != 1 || ins[0].args[1] != "chore-1" || ins[0].args[2] != "discovered-from" || ins[0].args[3] != "epic-1" {
			t.Fatalf("insert = %+v", ins)
		}
		commit := f.sent("CALL DOLT_COMMIT")
		if len(f.sent("UPDATE issues SET is_blocked")) != 1 || len(commit) != 1 || commit[0].args[0] != "lotan-hub: detach chore-1 from epic-1" || ended(f) != "commit" {
			t.Errorf("events = %v", f.events())
		}
		// The delete and insert precede the recompute and the commit, so the
		// epic's containment is gone before is_blocked is derived.
		events := f.events()
		pos := func(sub string) int {
			for i, e := range events {
				if strings.Contains(e, sub) {
					return i
				}
			}
			return -1
		}
		if del, ins, rec, com := pos("DELETE FROM dependencies"), pos("INSERT INTO dependencies"), pos("WITH RECURSIVE"), pos("DOLT_COMMIT"); del < 0 || del >= ins || ins >= rec || rec >= com {
			t.Errorf("events out of order: %v", events)
		}
	})

	t.Run("an already detached child is a no-op", func(t *testing.T) {
		f, c := newFakeDolt(t)
		beadsExist(f, "chore-1", "epic-1")
		f.respond("DELETE FROM dependencies", affected(0))
		f.respond("INSERT INTO dependencies", affected(0))
		if err := c.DetachChildToDiscoveredFrom("chore-1", "epic-1"); err != nil {
			t.Fatal(err)
		}
		if len(f.sent("is_blocked")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v", f.events())
		}
	})

	t.Run("a bead that is not a child is refused and nothing is written", func(t *testing.T) {
		f, c := newFakeDolt(t)
		beadsExist(f, "chore-1", "epic-1")
		f.respond("DELETE FROM dependencies", affected(0))
		f.respond("INSERT INTO dependencies", affected(1))
		if err := c.DetachChildToDiscoveredFrom("chore-1", "epic-1"); !errors.Is(err, errs.ErrBeads) {
			t.Fatalf("err = %v, want errs.ErrBeads", err)
		}
		if len(f.sent("DOLT_COMMIT")) != 0 || ended(f) != "rollback" {
			t.Errorf("events = %v", f.events())
		}
	})

	t.Run("a missing either end is ErrNotFound and nothing is written", func(t *testing.T) {
		for _, existing := range [][]string{{"chore-1"}, {"epic-1"}} {
			f, c := newFakeDolt(t)
			beadsExist(f, existing...)
			if err := c.DetachChildToDiscoveredFrom("chore-1", "epic-1"); !errors.Is(err, beads.ErrNotFound) {
				t.Fatalf("with only %v = %v, want ErrNotFound", existing, err)
			}
			if len(f.sent("DELETE")) != 0 || len(f.sent("INSERT")) != 0 || len(f.sent("DOLT_COMMIT")) != 0 {
				t.Errorf("events = %v", f.events())
			}
		}
	})

	t.Run("an empty id or self edge is refused before the database is touched", func(t *testing.T) {
		for _, a := range [][2]string{{"", "epic-1"}, {"chore-1", " "}, {"chore-1", "chore-1"}} {
			f, c := newFakeDolt(t)
			if err := c.DetachChildToDiscoveredFrom(a[0], a[1]); !errors.Is(err, errs.ErrBeads) {
				t.Errorf("Detach%v = %v, want errs.ErrBeads", a, err)
			}
			if len(f.events()) != 0 {
				t.Errorf("events = %v", f.events())
			}
		}
	})
}

func TestCommentsOrderAndNotFound(t *testing.T) {
	t.Run("comments come back in write order with their fields", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("SELECT id FROM issues WHERE id = ?", ids("b-1"))
		f.respond("FROM comments WHERE issue_id = ?", rowsOf([]string{"id", "issue_id", "author", "text", "created_at"},
			[]driver.Value{"c1", "b-1", "alice", "first", created},
			[]driver.Value{"c2", "b-1", nil, "second", closedAt}))
		got, err := c.Comments("b-1")
		if err != nil {
			t.Fatal(err)
		}
		want := []Comment{
			{ID: "c1", IssueID: "b-1", Author: "alice", Text: "first", CreatedAt: "2026-12-15T04:25:19Z"},
			{ID: "c2", IssueID: "b-1", Author: "", Text: "second", CreatedAt: "2026-12-16T09:00:00Z"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Comments(b-1) = %+v, want %+v", got, want)
		}
		if sent := f.sent("FROM comments WHERE issue_id = ?"); len(sent) != 1 || !strings.Contains(sent[0].sql, "ORDER BY created_at, id") {
			t.Errorf("comments query = %v, want ORDER BY created_at, id", sent)
		}
	})

	t.Run("an issue with no comments yields an empty slice", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("SELECT id FROM issues WHERE id = ?", ids("b-1"))
		f.respond("FROM comments WHERE issue_id = ?", rowsOf([]string{"id", "issue_id", "author", "text", "created_at"}))
		got, err := c.Comments("b-1")
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("Comments(b-1) = %v, %v, want empty non-nil", got, err)
		}
	})

	t.Run("a missing issue is ErrNotFound", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("SELECT id FROM issues WHERE id = ?", ids())
		if _, err := c.Comments("gone"); !errors.Is(err, beads.ErrNotFound) || !errors.Is(err, errs.ErrBeads) {
			t.Errorf("Comments(gone) = %v, want beads.ErrNotFound and errs.ErrBeads", err)
		}
		if len(f.sent("FROM comments")) != 0 {
			t.Error("comments were read for a missing issue")
		}
	})

	t.Run("a blank id is refused", func(t *testing.T) {
		_, c := newFakeDolt(t)
		if _, err := c.Comments(" "); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("Comments(blank) = %v, want errs.ErrBeads", err)
		}
	})
}

func TestListFiltersAndLimit(t *testing.T) {
	listRows := func(f *fakeDolt, found ...string) {
		f.respond("SELECT i.id FROM issues i", ids(found...))
		serveRecords(f, nil, nil, nil)
	}

	t.Run("default lists unfinished non-ephemeral beads up to 100", func(t *testing.T) {
		f, c := newFakeDolt(t)
		listRows(f)
		if _, err := c.List(ListFilter{}); err != nil {
			t.Fatal(err)
		}
		sent := f.sent("SELECT i.id FROM issues i")
		if len(sent) != 1 {
			t.Fatalf("list ran %d times", len(sent))
		}
		q := sent[0].sql
		if !strings.Contains(q, "i.status <> 'closed'") || !strings.Contains(q, "i.ephemeral = 0 OR i.ephemeral IS NULL") {
			t.Errorf("default query = %s, want unfinished and non-ephemeral", q)
		}
		if last := sent[0].args[len(sent[0].args)-1]; last != int64(100) {
			t.Errorf("default limit = %v, want 100", last)
		}
	})

	t.Run("statuses select exactly those, and all drops the status filter", func(t *testing.T) {
		f, c := newFakeDolt(t)
		listRows(f)
		if _, err := c.List(ListFilter{Statuses: []string{" Open", "blocked"}}); err != nil {
			t.Fatal(err)
		}
		sent := f.sent("SELECT i.id FROM issues i")
		if !strings.Contains(sent[0].sql, "i.status IN (?,?)") || sent[0].args[0] != "open" || sent[0].args[1] != "blocked" {
			t.Errorf("status query = %s args %v", sent[0].sql, sent[0].args)
		}
		if _, err := c.List(ListFilter{Statuses: []string{"all"}}); err != nil {
			t.Fatal(err)
		}
		all := f.sent("SELECT i.id FROM issues i")[1]
		if strings.Contains(all.sql, "status") {
			t.Errorf("all-statuses query still filters status: %s", all.sql)
		}
	})

	t.Run("label, type, parent and query are bound as arguments", func(t *testing.T) {
		f, c := newFakeDolt(t)
		listRows(f)
		_, err := c.List(ListFilter{Label: "domain:lotan", IssueType: "task", Parent: "epic-1", Query: "50%_off", Limit: 7})
		if err != nil {
			t.Fatal(err)
		}
		sent := f.sent("SELECT i.id FROM issues i")[0]
		for _, want := range []string{"l.label = ?", "i.issue_type = ?", "d.depends_on_issue_id = ?", "LOWER(i.title) LIKE ?"} {
			if !strings.Contains(sent.sql, want) {
				t.Errorf("query %s lacks %q", sent.sql, want)
			}
		}
		want := []driver.Value{"domain:lotan", "task", "epic-1", `%50\%\_off%`, `%50\%\_off%`, `%50\%\_off%`, int64(7)}
		if !reflect.DeepEqual(sent.args, want) {
			t.Errorf("args = %v, want %v", sent.args, want)
		}
	})

	t.Run("limit is clamped to 500", func(t *testing.T) {
		f, c := newFakeDolt(t)
		listRows(f)
		if _, err := c.List(ListFilter{Limit: 9000}); err != nil {
			t.Fatal(err)
		}
		if last := f.sent("SELECT i.id FROM issues i")[0].args; last[len(last)-1] != int64(500) {
			t.Errorf("limit arg = %v, want 500", last[len(last)-1])
		}
	})

	t.Run("records come back hydrated in the id order the query chose", func(t *testing.T) {
		f, c := newFakeDolt(t)
		f.respond("SELECT i.id FROM issues i", ids("b", "a"))
		serveRecords(f,
			[][]driver.Value{issue("a", "open"), issue("b", "open")},
			[][]driver.Value{{"a", "domain:lotan"}},
			[][]driver.Value{{"a", "p", "parent-child", "open"}})
		got, err := c.List(ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if g := ids2(got); !slices.Equal(g, []string{"b", "a"}) {
			t.Fatalf("List ids = %v, want [b a]", g)
		}
		if got[1].Parent != "p" || !slices.Equal(got[1].Labels, []string{"domain:lotan"}) {
			t.Errorf("List()[1] = %+v, want label and parent hydrated", got[1])
		}
	})
}
