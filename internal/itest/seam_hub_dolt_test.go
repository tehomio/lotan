//go:build integration

package itest_test

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// DoltServer is the hub seam's external Dolt edge: a loopback MySQL-wire
// server holding an in-memory bd tracker. lotan-server reads and claims
// beads of a shared-Dolt repository over database/sql (internal/doltbeads,
// go-sql-driver with interpolateParams, so every statement arrives as one
// text-protocol COM_QUERY); this double answers exactly the statements
// doltbeads sends and refuses any other one by name (MySQL error 1105), so
// a drift in doltbeads' SQL fails a scenario instead of passing silently.
//
// It models the bd 1.2.x schema only as far as doltbeads reads it: issues
// with status, priority, type, assignee, description, notes, metadata,
// labels and the ephemeral flag, parent-child, blocks and caused-by edges,
// comments, and the issue_prefix config row Create mints ids from. It
// answers the filtered List query, the ordered comment read and Create's
// inserts. Every write and Dolt commit message is kept for the scenario to
// inspect.
type DoltServer struct {
	// Addr is 127.0.0.1:<port>; Port is the port alone.
	Addr string
	Port int

	l    net.Listener
	wg   sync.WaitGroup
	mu   sync.Mutex
	seq  int // creation order of issues
	byID map[string]*DoltIssue
	// commits are the CALL DOLT_COMMIT messages, in order.
	commits []string
	// comments are every comment, seeded or written, in insertion order.
	comments []doltComment
	// Prefix is the tracker's issue_prefix ("app" unless set before use).
	Prefix string
	conns  map[net.Conn]struct{}
	closed bool
}

// doltComment is one row of the comments table.
type doltComment struct {
	id, issue, author, text string
	created                 time.Time
}

// DoltIssue is one bead in the Dolt double.
type DoltIssue struct {
	ID, Title, Status, IssueType, Assignee, Notes string
	// Description is the bead's description; Metadata its metadata JSON
	// object ("" for none), written by SetMetadata and read by Show.
	Description, Metadata string
	Priority              int
	Labels                []string
	// Ephemeral marks a wisp, which List never returns.
	Ephemeral bool
	// Parent is the parent-child target; Blockers are "blocks" targets;
	// CausedBy are the non-blocking "caused-by" targets; DiscoveredFrom are
	// the non-blocking "discovered-from" targets.
	Parent         string
	Blockers       []string
	CausedBy       []string
	DiscoveredFrom []string

	created time.Time
	closed  time.Time
	// inserted marks an issue written by INSERT INTO issues (Create).
	inserted bool
}

// StartDolt serves a Dolt double on a loopback port until the test ends.
func StartDolt(t testing.TB, issues ...DoltIssue) *DoltServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &DoltServer{l: l, Addr: l.Addr().String(), Port: l.Addr().(*net.TCPAddr).Port,
		byID: map[string]*DoltIssue{}, conns: map[net.Conn]struct{}{}, Prefix: "app"}
	for _, is := range issues {
		d.Put(is)
	}
	d.wg.Add(1)
	go d.accept()
	t.Cleanup(d.Close)
	return d
}

// Put inserts or replaces one issue.
func (d *DoltServer) Put(is DoltIssue) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if is.Status == "" {
		is.Status = "open"
	}
	if is.IssueType == "" {
		is.IssueType = "task"
	}
	if old := d.byID[is.ID]; old != nil {
		is.created = old.created
	} else {
		d.seq++
		is.created = time.Date(2026, 1, 1, 0, 0, d.seq, 0, time.UTC)
	}
	cp := is
	cp.Labels = slices.Clone(is.Labels)
	cp.Blockers = slices.Clone(is.Blockers)
	cp.CausedBy = slices.Clone(is.CausedBy)
	cp.DiscoveredFrom = slices.Clone(is.DiscoveredFrom)
	d.byID[is.ID] = &cp
}

// Issue returns a copy of id's issue.
func (d *DoltServer) Issue(id string) (DoltIssue, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	is, ok := d.byID[id]
	if !ok {
		return DoltIssue{}, false
	}
	cp := *is
	cp.Labels = slices.Clone(is.Labels)
	cp.Blockers = slices.Clone(is.Blockers)
	cp.CausedBy = slices.Clone(is.CausedBy)
	cp.DiscoveredFrom = slices.Clone(is.DiscoveredFrom)
	return cp, true
}

// Issues returns a copy of every issue, in creation order.
func (d *DoltServer) Issues() []DoltIssue {
	d.mu.Lock()
	ids := make([]string, 0, len(d.byID))
	for _, is := range d.sortedLocked(func(*DoltIssue) bool { return true }) {
		ids = append(ids, is.ID)
	}
	d.mu.Unlock()
	out := make([]DoltIssue, 0, len(ids))
	for _, id := range ids {
		if is, ok := d.Issue(id); ok {
			out = append(out, is)
		}
	}
	return out
}

// Commits returns the Dolt commit messages so far.
func (d *DoltServer) Commits() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.commits)
}

// Comments returns the "issue: text" of every bead comment so far.
func (d *DoltServer) Comments() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.comments))
	for _, c := range d.comments {
		out = append(out, c.issue+": "+c.text)
	}
	return out
}

// AddComment seeds a comment by author on issue, created at the given
// offset from the double's epoch so a scenario controls the read order.
func (d *DoltServer) AddComment(issue, id, author, text string, at time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.comments = append(d.comments, doltComment{id: id, issue: issue, author: author, text: text,
		created: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(at)})
}

// Created returns the ids of the issues Create inserted, in order.
func (d *DoltServer) Created() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, is := range d.sortedLocked(func(is *DoltIssue) bool { return is.inserted }) {
		out = append(out, is.ID)
	}
	slices.SortFunc(out, func(a, b string) int { return d.byID[a].created.Compare(d.byID[b].created) })
	return out
}

// Close stops the server and drops every connection.
func (d *DoltServer) Close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	for c := range d.conns {
		_ = c.Close()
	}
	d.mu.Unlock()
	_ = d.l.Close()
	d.wg.Wait()
}

func (d *DoltServer) accept() {
	defer d.wg.Done()
	for id := uint32(1); ; id++ {
		c, err := d.l.Accept()
		if err != nil {
			return
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			_ = c.Close()
			return
		}
		d.conns[c] = struct{}{}
		d.mu.Unlock()
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer func() {
				d.mu.Lock()
				delete(d.conns, c)
				d.mu.Unlock()
				_ = c.Close()
			}()
			_ = d.serve(c, id)
		}()
	}
}

// ---- MySQL wire protocol (the subset go-sql-driver speaks) ---------------

const (
	myClientMySQL         = 1 << 0
	myClientFoundRows     = 1 << 1
	myClientLongFlag      = 1 << 2
	myClientConnectWithDB = 1 << 3
	myClientProtocol41    = 1 << 9
	myClientTransactions  = 1 << 13
	myClientSecureConn    = 1 << 15
	myClientPluginAuth    = 1 << 19
	myClientConnectAttrs  = 1 << 20
	myClientPluginLenEnc  = 1 << 21

	myStatusAutocommit = 0x0002

	myComQuit   = 0x01
	myComInitDB = 0x02
	myComQuery  = 0x03
	myComPing   = 0x0e

	myTypeLongLong = 0x08
	myTypeDatetime = 0x0c
	myTypeVarStr   = 0xfd

	myCharsetUTF8 = 33
)

// myConn frames MySQL packets: a 3-byte length, a sequence id, the payload.
type myConn struct {
	r   *bufio.Reader
	w   io.Writer
	seq byte
}

func (m *myConn) read() ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(m.r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	m.seq = hdr[3] + 1
	b := make([]byte, n)
	_, err := io.ReadFull(m.r, b)
	return b, err
}

func (m *myConn) write(payload []byte) error {
	hdr := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), m.seq}
	m.seq++
	_, err := m.w.Write(append(hdr, payload...))
	return err
}

func lenencInt(b []byte, n uint64) []byte {
	switch {
	case n < 251:
		return append(b, byte(n))
	case n < 1<<16:
		return append(b, 0xfc, byte(n), byte(n>>8))
	case n < 1<<24:
		return append(b, 0xfd, byte(n), byte(n>>8), byte(n>>16))
	}
	b = append(b, 0xfe)
	return binary.LittleEndian.AppendUint64(b, n)
}

func lenencStr(b []byte, s string) []byte { return append(lenencInt(b, uint64(len(s))), s...) }

func (m *myConn) ok(affected int) error {
	b := lenencInt([]byte{0x00}, uint64(affected)) //nolint:gosec // non-negative
	b = lenencInt(b, 0)
	b = binary.LittleEndian.AppendUint16(b, myStatusAutocommit)
	return m.write(binary.LittleEndian.AppendUint16(b, 0))
}

func (m *myConn) eof() error {
	return m.write([]byte{0xfe, 0, 0, myStatusAutocommit, 0})
}

func (m *myConn) fail(code uint16, msg string) error {
	b := binary.LittleEndian.AppendUint16([]byte{0xff}, code)
	b = append(b, "#HY000"...)
	return m.write(append(b, msg...))
}

// myCol is one result-set column.
type myCol struct {
	name string
	typ  byte
}

func strCols(names ...string) []myCol {
	out := make([]myCol, len(names))
	for i, n := range names {
		out[i] = myCol{n, myTypeVarStr}
	}
	return out
}

// rows writes a text-protocol result set; a nil *string cell is NULL.
func (m *myConn) rows(cols []myCol, rows [][]*string) error {
	if err := m.write(lenencInt(nil, uint64(len(cols)))); err != nil {
		return err
	}
	for _, c := range cols {
		b := lenencStr(nil, "def")
		b = lenencStr(b, "app")
		b = lenencStr(b, "")
		b = lenencStr(b, "")
		b = lenencStr(b, c.name)
		b = lenencStr(b, c.name)
		b = append(b, 0x0c)
		b = binary.LittleEndian.AppendUint16(b, myCharsetUTF8)
		b = binary.LittleEndian.AppendUint32(b, 1024)
		b = append(b, c.typ, 0, 0, 0, 0, 0)
		if err := m.write(b); err != nil {
			return err
		}
	}
	if err := m.eof(); err != nil {
		return err
	}
	for _, r := range rows {
		var b []byte
		for _, cell := range r {
			if cell == nil {
				b = append(b, 0xfb)
				continue
			}
			b = lenencStr(b, *cell)
		}
		if err := m.write(b); err != nil {
			return err
		}
	}
	return m.eof()
}

func (d *DoltServer) serve(c net.Conn, id uint32) error {
	m := &myConn{r: bufio.NewReader(c), w: c}
	caps := uint32(myClientMySQL | myClientFoundRows | myClientLongFlag | myClientConnectWithDB | myClientProtocol41 |
		myClientTransactions | myClientSecureConn | myClientPluginAuth | myClientConnectAttrs | myClientPluginLenEnc)
	hello := append([]byte{10}, "8.0.33-itest-dolt\x00"...)
	hello = binary.LittleEndian.AppendUint32(hello, id)
	hello = append(hello, "abcdefgh"...) // scramble, part 1
	hello = append(hello, 0)
	hello = binary.LittleEndian.AppendUint16(hello, uint16(caps))
	hello = append(hello, myCharsetUTF8)
	hello = binary.LittleEndian.AppendUint16(hello, myStatusAutocommit)
	hello = binary.LittleEndian.AppendUint16(hello, uint16(caps>>16))
	hello = append(hello, 21)
	hello = append(hello, make([]byte, 10)...)
	hello = append(hello, "ijklmnopqrst\x00"...) // scramble, part 2
	hello = append(hello, "mysql_native_password\x00"...)
	m.seq = 0
	if err := m.write(hello); err != nil {
		return err
	}
	if _, err := m.read(); err != nil { // the handshake response: any credentials pass
		return err
	}
	if err := m.ok(0); err != nil {
		return err
	}
	for {
		pkt, err := m.read()
		if err != nil {
			return err
		}
		if len(pkt) == 0 {
			return errors.New("empty command packet")
		}
		switch pkt[0] {
		case myComQuit:
			return nil
		case myComPing, myComInitDB:
			err = m.ok(0)
		case myComQuery:
			err = d.query(m, string(pkt[1:]))
		default:
			err = m.fail(1047, fmt.Sprintf("itest dolt double: unsupported command 0x%02x", pkt[0]))
		}
		if err != nil {
			return err
		}
	}
}

// ---- statements ---------------------------------------------------------

// doltColumns is what SHOW COLUMNS reports: doltbeads' requiredSchema.
var doltColumns = map[string][]string{
	"issues": {"id", "title", "description", "notes", "status", "priority", "issue_type", "assignee",
		"created_at", "updated_at", "closed_at", "close_reason", "external_ref", "metadata",
		"defer_until", "started_at", "ephemeral", "pinned", "is_blocked"},
	"dependencies": {"id", "issue_id", "type", "depends_on_issue_id", "created_at", "created_by"},
	"labels":       {"issue_id", "label"},
	"comments":     {"id", "issue_id", "author", "text", "created_at"},
}

// sqlLiterals returns the quoted string literals of an interpolated
// statement, unescaped, in order (backtick identifiers skipped).
func sqlLiterals(q string) []string {
	var out []string
	for i := 0; i < len(q); i++ {
		switch q[i] {
		case '`':
			if j := strings.IndexByte(q[i+1:], '`'); j >= 0 {
				i += j + 1
			}
		case '\'':
			var b strings.Builder
			for i++; i < len(q); i++ {
				ch := q[i]
				if ch == '\\' && i+1 < len(q) {
					i++
					switch q[i] {
					case '0':
						b.WriteByte(0)
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 'Z':
						b.WriteByte(0x1a)
					default:
						b.WriteByte(q[i])
					}
					continue
				}
				if ch == '\'' {
					if i+1 < len(q) && q[i+1] == '\'' {
						b.WriteByte('\'')
						i++
						continue
					}
					break
				}
				b.WriteByte(ch)
			}
			out = append(out, b.String())
		}
	}
	return out
}

func strp(s string) *string { return &s }

// query answers one COM_QUERY.
func (d *DoltServer) query(m *myConn, raw string) error {
	q := strings.Join(strings.Fields(raw), " ")
	lits := sqlLiterals(q)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case strings.HasPrefix(q, "SHOW COLUMNS FROM `"):
		table := strings.TrimSuffix(strings.TrimPrefix(q, "SHOW COLUMNS FROM `"), "`")
		cols, ok := doltColumns[table]
		if !ok {
			return m.fail(1146, "table '"+table+"' doesn't exist")
		}
		var rows [][]*string
		for _, c := range cols {
			rows = append(rows, []*string{strp(c), strp("text"), strp("YES"), strp(""), nil, strp("")})
		}
		return m.rows(strCols("Field", "Type", "Null", "Key", "Default", "Extra"), rows)
	case q == "START TRANSACTION", q == "BEGIN", q == "COMMIT", q == "ROLLBACK", strings.HasPrefix(q, "SET "):
		return m.ok(0)
	case q == "SELECT @@max_allowed_packet":
		return m.rows([]myCol{{"@@max_allowed_packet", myTypeLongLong}}, [][]*string{{strp("67108864")}})
	case strings.HasPrefix(q, "CALL DOLT_COMMIT("):
		d.commits = append(d.commits, lits[len(lits)-1])
		return m.ok(0)
	case strings.HasPrefix(q, "WITH RECURSIVE") && strings.Contains(q, "UPDATE issues SET is_blocked"):
		return m.ok(0)
	case strings.HasPrefix(q, "WITH RECURSIVE") && strings.Contains(q, "SELECT i.id FROM issues i"):
		return m.rows(strCols("id"), idRows(d.readyLocked()))
	case strings.HasPrefix(q, "SELECT id FROM issues WHERE status <> 'closed'"):
		return m.rows(strCols("id"), idRows(d.sortedLocked(func(is *DoltIssue) bool { return is.Status != "closed" && !is.Ephemeral })))
	case strings.HasPrefix(q, "SELECT i.id FROM issues i JOIN dependencies d"):
		parent := lits[1]
		return m.rows(strCols("id"), idRows(d.sortedLocked(func(is *DoltIssue) bool {
			return is.Parent == parent && is.Status != "closed"
		})))
	case strings.HasPrefix(q, "SELECT issue_id, depends_on_issue_id FROM dependencies"):
		var rows [][]*string
		for _, is := range d.sortedLocked(func(is *DoltIssue) bool { return is.Parent != "" }) {
			rows = append(rows, []*string{strp(is.ID), strp(is.Parent)})
		}
		return m.rows(strCols("issue_id", "depends_on_issue_id"), rows)
	case strings.HasPrefix(q, "SELECT id, metadata FROM issues"):
		return m.rows(strCols("id", "metadata"), nil)
	case strings.HasPrefix(q, "SELECT status, COALESCE(assignee, '') FROM issues WHERE id ="):
		is := d.byID[lits[len(lits)-1]]
		if is == nil {
			return m.rows(strCols("status", "assignee"), nil)
		}
		return m.rows(strCols("status", "assignee"), [][]*string{{strp(is.Status), strp(is.Assignee)}})
	case strings.HasPrefix(q, "SELECT id, title, description,"):
		return d.issueRowsLocked(m, lits)
	case strings.HasPrefix(q, "SELECT issue_id, label FROM labels"):
		var rows [][]*string
		for _, id := range lits {
			if is := d.byID[id]; is != nil {
				for _, l := range slices.Sorted(slices.Values(is.Labels)) {
					rows = append(rows, []*string{strp(id), strp(l)})
				}
			}
		}
		return m.rows(strCols("issue_id", "label"), rows)
	case strings.HasPrefix(q, "SELECT d.issue_id, d.depends_on_issue_id, d.type,"):
		var rows [][]*string
		for _, id := range lits[1:] { // lits[0] is COALESCE's ''
			is := d.byID[id]
			if is == nil {
				continue
			}
			edge := func(target, kind string) {
				status := ""
				if t := d.byID[target]; t != nil {
					status = t.Status
				}
				rows = append(rows, []*string{strp(id), strp(target), strp(kind), strp(status)})
			}
			if is.Parent != "" {
				edge(is.Parent, "parent-child")
			}
			for _, b := range is.Blockers {
				edge(b, "blocks")
			}
			for _, c := range is.CausedBy {
				edge(c, "caused-by")
			}
			for _, df := range is.DiscoveredFrom {
				edge(df, "discovered-from")
			}
		}
		return m.rows(strCols("issue_id", "depends_on_issue_id", "type", "status"), rows)
	case strings.HasPrefix(q, "SELECT COUNT(DISTINCT i.id) FROM issues i"):
		n := 0
		for _, is := range d.byID {
			if is.Status == "closed" && slices.ContainsFunc(is.Labels, func(l string) bool { return slices.Contains(lits[2:], l) }) {
				n++
			}
		}
		return m.rows([]myCol{{"n", myTypeLongLong}}, [][]*string{{strp(strconv.Itoa(n))}})
	case strings.HasPrefix(q, "UPDATE issues SET status = 'in_progress', assignee ="): // claim
		is := d.byID[lits[4]]
		if is == nil || is.Status != "open" {
			return m.ok(0)
		}
		is.Status, is.Assignee = "in_progress", lits[1]
		return m.ok(1)
	case strings.HasPrefix(q, "UPDATE issues SET status = 'open', assignee = ''"): // release
		is := d.byID[lits[3]]
		if is == nil || (is.Status != "open" && is.Status != "in_progress") {
			return m.ok(0)
		}
		is.Status, is.Assignee = "open", ""
		return m.ok(1)
	case strings.HasPrefix(q, "UPDATE issues SET status = 'blocked', assignee = ''"): // block
		is := d.byID[lits[3]]
		if is == nil {
			return m.ok(0)
		}
		is.Status, is.Assignee = "blocked", ""
		return m.ok(1)
	case strings.HasPrefix(q, "UPDATE issues SET status = 'closed'"):
		is := d.byID[lits[4]]
		if is == nil || is.Status == "closed" {
			return m.ok(0)
		}
		is.Status, is.closed = "closed", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		return m.ok(1)
	case strings.HasPrefix(q, "UPDATE issues SET notes ="):
		is := d.byID[lits[len(lits)-1]]
		if is == nil {
			return m.ok(0)
		}
		is.Notes = strings.TrimPrefix(is.Notes+"\n"+lits[1], "\n")
		return m.ok(1)
	case strings.HasPrefix(q, "INSERT IGNORE INTO labels"):
		is := d.byID[lits[0]]
		if is == nil || slices.Contains(is.Labels, lits[1]) {
			return m.ok(0)
		}
		is.Labels = append(is.Labels, lits[1])
		return m.ok(1)
	case strings.HasPrefix(q, "DELETE FROM labels"):
		if is := d.byID[lits[0]]; is != nil && slices.Contains(is.Labels, lits[1]) {
			is.Labels = slices.DeleteFunc(is.Labels, func(l string) bool { return l == lits[1] })
			return m.ok(1)
		}
		return m.ok(0)
	case strings.HasPrefix(q, "INSERT INTO comments"):
		created, _ := time.Parse(time.DateTime, lits[4])
		d.comments = append(d.comments, doltComment{id: lits[0], issue: lits[1], author: lits[2], text: lits[3], created: created})
		return m.ok(1)
	case strings.HasPrefix(q, "SELECT id, issue_id, author, text, created_at FROM comments WHERE issue_id ="):
		return d.commentRowsLocked(m, lits[0])
	case strings.HasPrefix(q, "SELECT id FROM issues WHERE id ="):
		if d.byID[lits[0]] == nil {
			return m.rows(strCols("id"), nil)
		}
		return m.rows(strCols("id"), [][]*string{{strp(lits[0])}})
	case strings.HasPrefix(q, "SELECT value FROM config WHERE `key` = 'issue_prefix'"):
		return m.rows(strCols("value"), [][]*string{{strp(d.prefixLocked())}})
	case strings.HasPrefix(q, "SELECT i.id FROM issues i WHERE (i.ephemeral = 0 OR i.ephemeral IS NULL)"):
		return m.rows(strCols("id"), idRows(d.listLocked(q, lits)))
	case strings.HasPrefix(q, "INSERT INTO issues"):
		return d.insertIssueLocked(m, q, lits)
	case strings.HasPrefix(q, "INSERT INTO dependencies"):
		return d.insertDependencyLocked(m, lits)
	case strings.HasPrefix(q, "DELETE FROM dependencies"):
		return d.deleteDependencyLocked(m, lits)
	case strings.HasPrefix(q, "UPDATE issues SET metadata ="):
		is := d.byID[lits[len(lits)-1]]
		if is == nil {
			return m.ok(0)
		}
		is.Metadata = lits[0]
		return m.ok(1)
	}
	return m.fail(1105, "itest dolt double: unsupported statement: "+q)
}

// prefixLocked is the tracker's issue_prefix: Prefix when set, else that of
// its issues, else "app".
func (d *DoltServer) prefixLocked() string {
	if d.Prefix != "" {
		return d.Prefix
	}
	for id := range d.byID {
		if i := strings.IndexByte(id, '-'); i > 0 {
			return id[:i]
		}
	}
	return "app"
}

// Children returns the open and closed children of parent, in creation order.
func (d *DoltServer) Children(parent string) []DoltIssue {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []DoltIssue
	for _, is := range d.sortedLocked(func(is *DoltIssue) bool { return is.Parent == parent }) {
		out = append(out, *is)
	}
	return out
}

func idRows(issues []*DoltIssue) [][]*string {
	out := make([][]*string, 0, len(issues))
	for _, is := range issues {
		out = append(out, []*string{strp(is.ID)})
	}
	return out
}

// sortedLocked is the issues keep admits, by priority then creation then id.
func (d *DoltServer) sortedLocked(keep func(*DoltIssue) bool) []*DoltIssue {
	var out []*DoltIssue
	for _, is := range d.byID {
		if keep(is) {
			out = append(out, is)
		}
	}
	slices.SortFunc(out, func(a, b *DoltIssue) int {
		if a.Priority != b.Priority {
			return a.Priority - b.Priority
		}
		if c := a.created.Compare(b.created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// readyLocked is bd's ready set: open, not a molecule, and neither blocked
// nor under a blocked ancestor.
func (d *DoltServer) readyLocked() []*DoltIssue {
	var blocked func(is *DoltIssue, depth int) bool
	blocked = func(is *DoltIssue, depth int) bool {
		for _, b := range is.Blockers {
			if t := d.byID[b]; t != nil && t.Status != "closed" && t.Status != "pinned" {
				return true
			}
		}
		if p := d.byID[is.Parent]; p != nil && depth < 50 {
			return blocked(p, depth+1)
		}
		return false
	}
	return d.sortedLocked(func(is *DoltIssue) bool {
		return is.Status == "open" && is.IssueType != "molecule" && !is.Ephemeral && !blocked(is, 0)
	})
}

// issueRowsLocked answers the record fetch for the ids in lits.
func (d *DoltServer) issueRowsLocked(m *myConn, ids []string) error {
	cols := strCols("id", "title", "description", "external_ref", "notes", "status", "issue_type", "priority",
		"created_at", "closed_at", "metadata")
	cols[7].typ = myTypeLongLong
	cols[8].typ, cols[9].typ = myTypeDatetime, myTypeDatetime
	var rows [][]*string
	for _, id := range ids {
		is := d.byID[id]
		if is == nil {
			continue
		}
		var closed *string
		if !is.closed.IsZero() {
			closed = strp(is.closed.Format(time.DateTime))
		}
		var metadata *string
		if is.Metadata != "" {
			metadata = strp(is.Metadata)
		}
		rows = append(rows, []*string{strp(is.ID), strp(is.Title), strp(is.Description), nil, strp(is.Notes), strp(is.Status),
			strp(is.IssueType), strp(strconv.Itoa(is.Priority)), strp(is.created.Format(time.DateTime)), closed, metadata})
	}
	return m.rows(cols, rows)
}

// commentRowsLocked answers Comments' read: issue's comments in
// (created_at, id) order.
func (d *DoltServer) commentRowsLocked(m *myConn, issue string) error {
	var cs []doltComment
	for _, c := range d.comments {
		if c.issue == issue {
			cs = append(cs, c)
		}
	}
	slices.SortStableFunc(cs, func(a, b doltComment) int {
		if c := a.created.Compare(b.created); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	cols := strCols("id", "issue_id", "author", "text", "created_at")
	cols[4].typ = myTypeDatetime
	rows := make([][]*string, 0, len(cs))
	for _, c := range cs {
		rows = append(rows, []*string{strp(c.id), strp(c.issue), strp(c.author), strp(c.text), strp(c.created.Format(time.DateTime))})
	}
	return m.rows(cols, rows)
}

var (
	listLimitRE    = regexp.MustCompile(`LIMIT (\d+)$`)
	listStatusInRE = regexp.MustCompile(`i\.status IN \(([^)]*)\)`)
	insertPrioRE   = regexp.MustCompile(`'open', (\d+), '`)
)

// listLocked answers List's id query. Its optional clauses come in a fixed
// order (status, label, type, parent, query), so their bound literals are
// consumed in that order; the literals the SQL text itself holds ('closed',
// 'parent-child') are skipped where they occur.
func (d *DoltServer) listLocked(q string, lits []string) []*DoltIssue {
	pos := 0
	next := func() string {
		if pos >= len(lits) {
			return ""
		}
		pos++
		return lits[pos-1]
	}
	var statuses []string
	unfinished := false
	if m := listStatusInRE.FindStringSubmatch(q); m != nil {
		for range sqlLiterals(m[1]) {
			statuses = append(statuses, next())
		}
	} else if strings.Contains(q, "i.status <> 'closed'") {
		unfinished = true
		next()
	}
	var label, issueType, parent, query string
	if strings.Contains(q, "AND l.label = ") {
		label = next()
	}
	if strings.Contains(q, "i.issue_type = ") {
		issueType = next()
	}
	if strings.Contains(q, "d.type = 'parent-child' AND d.depends_on_issue_id = ") {
		next()
		parent = next()
	}
	if strings.Contains(q, "LOWER(i.id) LIKE ") {
		raw := strings.TrimSuffix(strings.TrimPrefix(next(), "%"), "%")
		next()
		next()
		var b strings.Builder
		for i := 0; i < len(raw); i++ {
			if raw[i] == '\\' && i+1 < len(raw) {
				i++
			}
			b.WriteByte(raw[i])
		}
		query = b.String()
	}
	limit := len(d.byID)
	if m := listLimitRE.FindStringSubmatch(q); m != nil {
		limit, _ = strconv.Atoi(m[1])
	}
	out := d.sortedLocked(func(is *DoltIssue) bool {
		switch {
		case is.Ephemeral,
			unfinished && is.Status == "closed",
			len(statuses) > 0 && !slices.Contains(statuses, is.Status),
			label != "" && !slices.Contains(is.Labels, label),
			issueType != "" && is.IssueType != issueType,
			parent != "" && is.Parent != parent:
			return false
		case query == "":
			return true
		}
		hay := append([]string{is.ID, is.Title}, is.Labels...)
		return slices.ContainsFunc(hay, func(s string) bool { return strings.Contains(strings.ToLower(s), query) })
	})
	return out[:min(limit, len(out))]
}

// insertIssueLocked answers Create's INSERT INTO issues: the literals are
// id, title, description, three empty texts, 'open', the issue type and two
// timestamps; the priority is the bare number after 'open'. A create
// missing any of them is refused, so drift in sqlCreateIssue fails loudly.
func (d *DoltServer) insertIssueLocked(m *myConn, q string, lits []string) error {
	pm := insertPrioRE.FindStringSubmatch(q)
	if len(lits) < 10 || pm == nil {
		return m.fail(1105, "itest dolt double: malformed create: "+q)
	}
	if d.byID[lits[0]] != nil {
		return m.fail(1062, "Duplicate entry '"+lits[0]+"' for key 'PRIMARY'")
	}
	prio, _ := strconv.Atoi(pm[1])
	d.seq++
	d.byID[lits[0]] = &DoltIssue{ID: lits[0], Title: lits[1], Description: lits[2], Status: "open", IssueType: lits[7],
		Priority: prio, created: time.Date(2026, 1, 1, 0, 0, d.seq, 0, time.UTC), inserted: true}
	return m.ok(1)
}

// insertDependencyLocked answers the insert-unless-present edge write: the
// literals open with the row id, issue, type and target.
func (d *DoltServer) insertDependencyLocked(m *myConn, lits []string) error {
	if len(lits) < 4 {
		return m.fail(1105, "itest dolt double: malformed dependency insert")
	}
	is := d.byID[lits[1]]
	if is == nil {
		return m.ok(0)
	}
	switch target := lits[3]; lits[2] {
	case "parent-child":
		if is.Parent == target {
			return m.ok(0)
		}
		is.Parent = target
	case "blocks":
		if slices.Contains(is.Blockers, target) {
			return m.ok(0)
		}
		is.Blockers = append(is.Blockers, target)
	case "caused-by":
		if slices.Contains(is.CausedBy, target) {
			return m.ok(0)
		}
		is.CausedBy = append(is.CausedBy, target)
	case "discovered-from":
		if slices.Contains(is.DiscoveredFrom, target) {
			return m.ok(0)
		}
		is.DiscoveredFrom = append(is.DiscoveredFrom, target)
	default:
		return m.fail(1105, "itest dolt double: unsupported dependency type "+lits[2])
	}
	return m.ok(1)
}

func (d *DoltServer) deleteDependencyLocked(m *myConn, lits []string) error {
	if len(lits) < 3 {
		return m.fail(1105, "itest dolt double: malformed dependency delete")
	}
	is := d.byID[lits[0]]
	if is == nil {
		return m.ok(0)
	}
	target, kind := lits[1], lits[2]
	switch kind {
	case "parent-child":
		if is.Parent != target {
			return m.ok(0)
		}
		is.Parent = ""
		return m.ok(1)
	case "blocks":
		n := len(is.Blockers)
		is.Blockers = slices.DeleteFunc(is.Blockers, func(s string) bool { return s == target })
		return m.ok(n - len(is.Blockers))
	case "caused-by":
		n := len(is.CausedBy)
		is.CausedBy = slices.DeleteFunc(is.CausedBy, func(s string) bool { return s == target })
		return m.ok(n - len(is.CausedBy))
	case "discovered-from":
		n := len(is.DiscoveredFrom)
		is.DiscoveredFrom = slices.DeleteFunc(is.DiscoveredFrom, func(s string) bool { return s == target })
		return m.ok(n - len(is.DiscoveredFrom))
	default:
		return m.fail(1105, "itest dolt double: unsupported dependency delete type "+kind)
	}
}
