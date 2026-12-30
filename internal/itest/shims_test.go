//go:build integration

package itest_test

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"text/template"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/oidcclient"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// The external-edge shims. Env.InstallShim(tool, state) seeds
// <ShimDir>/<tool>.json and writes a trampoline <BinDir>/<tool> that re-execs
// this test binary with envShim=<tool>; TestMain then runs the tool's handler
// instead of tests. Every invocation takes an exclusive flock on
// <ShimDir>/<tool>.lock, loads the typed JSON state, acts on it, appends a
// ShimCall, and saves it atomically — so concurrent invocations serialize and
// every effect persists to the next call and to ReadShimState.
//
// A shim answers only the argv shapes lotan actually sends; anything else
// exits 1 naming the argv (still recorded), so a scenario never passes on a
// call the shim silently mis-modelled.

// shimHandlers maps a tool name to its handler.
var shimHandlers = map[string]func(*shimIO) int{
	"bd":  bdShim,
	"gh":  ghShim,
	"pi":  piShim,
	"agy": agyShim,
	"hc":  hcShim,
}

// ShimCall is one recorded invocation.
type ShimCall struct {
	Args []string          `json:"args"`
	Dir  string            `json:"dir,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// shimIO is one shim invocation's argv, state dir and standard streams.
type shimIO struct {
	tool   string
	dir    string
	args   []string
	cwd    string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	env    func(string) string
}

func (s *shimIO) getenv(k string) string {
	if s.env != nil {
		return s.env(k)
	}
	return os.Getenv(k)
}

func (s *shimIO) call() ShimCall { return ShimCall{Args: slices.Clone(s.args), Dir: s.cwd} }

func (s *shimIO) fail(format string, a ...any) int {
	_, _ = fmt.Fprintf(s.stderr, s.tool+" shim: "+format+"\n", a...)
	return 1
}

func (s *shimIO) unsupported() int {
	return s.fail("unsupported argv %q", s.args)
}

func (s *shimIO) printJSON(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return s.fail("encode: %v", err)
	}
	_, _ = s.stdout.Write(append(b, '\n'))
	return 0
}

// runShim is TestMain's dispatch for a trampoline invocation.
func runShim(tool string, args []string) int {
	h, ok := shimHandlers[tool]
	dir := os.Getenv(envShimState)
	if !ok || dir == "" {
		fmt.Fprintf(os.Stderr, "itest shim %q: unknown tool or %s unset\n", tool, envShimState)
		return 127
	}
	cwd, _ := os.Getwd()
	return h(&shimIO{tool: tool, dir: dir, args: args, cwd: cwd, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr})
}

// lockShim takes tool's exclusive flock in dir and returns its release.
func lockShim(dir, tool string) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(dir, tool+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flock(lock, syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return func() {
		_ = flock(lock, syscall.LOCK_UN)
		_ = lock.Close()
	}, nil
}

// flock is syscall.Flock retried while a signal interrupts it (EINTR): the Go
// runtime's preemption signals can land on a blocked flock.
func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// withShimState runs fn on tool's state under the tool's flock and saves the
// state afterwards, whatever fn returned.
func withShimState[S any](dir, tool string, fn func(*S) int) (int, error) {
	unlock, err := lockShim(dir, tool)
	if err != nil {
		return 1, err
	}
	defer unlock()
	var st S
	if err := loadShimState(dir, tool, &st); err != nil {
		return 1, err
	}
	code := fn(&st)
	return code, saveShimState(dir, tool, &st)
}

func shimStatePath(dir, tool string) string { return filepath.Join(dir, tool+".json") }

func loadShimState(dir, tool string, v any) error {
	b, err := os.ReadFile(shimStatePath(dir, tool))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func saveShimState(dir, tool string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeAtomicData(shimStatePath(dir, tool), b, 0o600)
}

// writeAtomicData writes b to a temp file beside path and renames it into
// place, so a concurrent reader sees the old file or the new one, never a torn
// one. Unlike writeAtomic, it does not take syscall.ForkLock because data files
// are never exec'd.
func writeAtomicData(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// writeAtomic writes b to a temp file beside path and renames it into place,
// so a concurrent reader (or exec) sees the old file or the new one, never a
// torn one.
//
// A shim script is executed by parallel scenarios right after it is written.
// syscall.ForkLock is held (read side) while the temp file is open for
// writing so no concurrent fork can inherit that descriptor before its
// close-on-exec takes effect: a child holding it would make the next exec of
// the script fail with ETXTBSY ("text file busy", golang/go#22315).
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	syscall.ForkLock.RLock()
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		syscall.ForkLock.RUnlock()
		return err
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	syscall.ForkLock.RUnlock()
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// runLocked is withShimState for a handler, reporting a state error as exit 1.
func runLocked[S any](s *shimIO, fn func(*S) int) int {
	code, err := withShimState(s.dir, s.tool, fn)
	if err != nil {
		return s.fail("state: %v", err)
	}
	return code
}

// InstallShim seeds tool's state (a *BdState, *GhState, *PiState, *AgyState
// or *HcState; nil keeps the current state) under the tool's flock, then
// atomically puts a trampoline for it first on the scenario PATH. Seeding a
// shim that is already running replaces its state between two invocations,
// never in the middle of one.
func (e *Env) InstallShim(tool string, state any) {
	e.t.Helper()
	if _, ok := shimHandlers[tool]; !ok {
		e.t.Fatalf("InstallShim: no shim for %q", tool)
	}
	if state != nil {
		unlock, err := lockShim(e.ShimDir, tool)
		if err != nil {
			e.t.Fatal(err)
		}
		err = saveShimState(e.ShimDir, tool, state)
		unlock()
		if err != nil {
			e.t.Fatal(err)
		}
	}
	var script string
	if socketShims[tool] && bins.ShimClient != "" && bins.ShimSock != "" {
		script = "#!/bin/sh\nexec " + shellQuote(bins.ShimClient) + " " +
			shellQuote(bins.ShimSock) + " " + shellQuote(tool) + " " + shellQuote(e.ShimDir) + ` "$@"` + "\n"
	} else {
		// GORACE again: a sandboxed or scrubbed environment dropped it, and
		// this race-built binary would then sleep a second at exit.
		script = "#!/bin/sh\nGORACE=" + shellQuote(e.Getenv("GORACE")) + " " + envShim + "=" + shellQuote(tool) + " " + envShimState + "=" + shellQuote(e.ShimDir) +
			" exec " + shellQuote(bins.Self) + ` "$@"` + "\n"
	}
	if err := writeAtomic(filepath.Join(e.BinDir, tool), []byte(script), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

// ReadShimState loads tool's current state into v under the tool's lock.
func (e *Env) ReadShimState(tool string, v any) {
	e.t.Helper()
	unlock, err := lockShim(e.ShimDir, tool)
	if err != nil {
		e.t.Fatal(err)
	}
	defer unlock()
	if err := loadShimState(e.ShimDir, tool, v); err != nil {
		e.t.Fatal(err)
	}
}

// UpdateShimState applies fn to tool's state (S is the tool's state type)
// under the tool's flock and saves it, so a scenario can change a running
// shim's world between two of its invocations.
func UpdateShimState[S any](e *Env, tool string, fn func(*S)) {
	e.t.Helper()
	if _, err := withShimState(e.ShimDir, tool, func(st *S) int { fn(st); return 0 }); err != nil {
		e.t.Fatal(err)
	}
}

// shimRunner is a process.Runner that runs only the shims installed in the
// Env's BinDir, with the scenario environment (and Repo as the default
// working directory), so a test can drive lotan's real tool clients
// (beads.CLI, herdrcore.CLI) against a shim. Any other executable — the
// host's herdr-app, say — is refused as not found (exit 127).
type shimRunner struct{ e *Env }

func (r shimRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	path := filepath.Join(r.e.BinDir, filepath.Base(argv[0]))
	if st, err := os.Stat(path); err != nil || st.IsDir() || argv[0] != filepath.Base(argv[0]) {
		res := process.CommandResult{Argv: slices.Clone(argv), ReturnCode: 127, Stderr: argv[0] + ": no shim installed\n"}
		if opts.NoCheck {
			return res, nil
		}
		return res, &process.CommandFailed{Result: res}
	}
	opts.Env = r.e.envMap()
	if opts.Cwd == "" {
		opts.Cwd = r.e.Repo
	}
	return process.Default.Run(append([]string{path}, argv[1:]...), opts)
}

// envMap is the scenario environment as a map.
func (e *Env) envMap() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.vars)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// splitArgv parses a shim argv into flags (--k=v, --k v for names in valued,
// bare --k as "true") and positionals (non-flag words, and everything after
// a "--").
func splitArgv(args []string, valued ...string) (map[string]string, []string) {
	flags := map[string]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return flags, append(pos, args[i+1:]...)
		case strings.HasPrefix(a, "--") || (strings.HasPrefix(a, "-") && len(a) == 2):
			name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
			if !hasVal && slices.Contains(valued, name) && i+1 < len(args) {
				i++
				val, hasVal = args[i], true
			}
			if !hasVal {
				val = "true"
			}
			flags[name] = val
		default:
			pos = append(pos, a)
		}
	}
	return flags, pos
}

// ---- bd ----------------------------------------------------------------

// BdBead is one tracker record: the shape `bd --json` prints (beads.Record)
// plus the fields the shim keeps for claims and comments.
//
// A dependency may be seeded in either shape bd prints — the `bd list`
// edge {issue_id, depends_on_id, type} or the `bd show` projection
// {id, dependency_type, status} — and a Parent with no parent-child
// dependency counts as one. The shim prints each command's own shape (see
// listDeps and showDeps), with a show dependency's status read live from its
// target.
type BdBead struct {
	beads.Record
	Assignee string   `json:"assignee,omitempty"`
	Comments []string `json:"comments,omitempty"`
}

// BdState is the bd shim's tracker.
type BdState struct {
	// Actor is `bd config get actor` and the claimer's name.
	Actor string `json:"actor"`
	// EnforceActor, when true, makes `bd close` refuse (exit 1) when the bead
	// has a non-empty Assignee that differs from the effective actor (--actor,
	// else $BEADS_ACTOR, else Actor), matching bd v1.3.4.
	EnforceActor bool       `json:"enforce_actor,omitempty"`
	Beads        []BdBead   `json:"beads"`
	Calls        []ShimCall `json:"calls"`
}

func (st *BdState) find(id string) *BdBead {
	for i := range st.Beads {
		if st.Beads[i].ID == id {
			return &st.Beads[i]
		}
	}
	return nil
}

// depTarget and depType read a dependency seeded in either bd shape.
func depTarget(d beads.Dependency) string { return cmp.Or(d.DependsOnID, d.ID) }
func depType(d beads.Dependency) string   { return cmp.Or(d.Type, d.DependencyType) }

// bdParentChild is bd's dependency type tying a child to its parent.
const bdParentChild = "parent-child"

// listDeps is b's dependencies in the `bd list --json` edge shape (what
// beads.BlockingEdges and the --format template read), plus the
// parent-child edge its Parent implies.
func (b BdBead) listDeps() []beads.Dependency {
	out := []beads.Dependency{}
	parented := false
	for _, d := range b.Dependencies {
		out = append(out, beads.Dependency{IssueID: b.ID, DependsOnID: depTarget(d), Type: depType(d)})
		parented = parented || (depType(d) == bdParentChild && depTarget(d) == b.Parent)
	}
	if b.Parent != "" && !parented {
		out = append(out, beads.Dependency{IssueID: b.ID, DependsOnID: b.Parent, Type: bdParentChild})
	}
	return out
}

// showDeps is b's dependencies in the `bd show --json` shape beads.BlockersOf
// reads: the target's id, the type, and the target's live status.
func (st *BdState) showDeps(b BdBead) []beads.Dependency {
	out := []beads.Dependency{}
	for _, d := range b.listDeps() {
		status := ""
		if dep := st.find(d.DependsOnID); dep != nil {
			status = dep.Status
		}
		out = append(out, beads.Dependency{ID: d.DependsOnID, DependencyType: d.Type, Status: status})
	}
	return out
}

// ready is bd's view of workable: open, with every "blocks" dependency closed.
func (st *BdState) ready(b BdBead) bool {
	if b.Status != beads.StatusOpen {
		return false
	}
	for _, d := range b.Dependencies {
		if depType(d) != beads.BlockingDependency {
			continue
		}
		if dep := st.find(depTarget(d)); dep != nil && dep.Status != beads.StatusClosed {
			return false
		}
	}
	return true
}

// withDeps is b with its dependencies in the given shape.
func withDeps(b BdBead, deps []beads.Dependency) BdBead {
	b.Dependencies = deps
	return b
}

func bdShim(s *shimIO) int {
	return runLocked(s, func(st *BdState) int {
		st.Calls = append(st.Calls, s.call())
		if len(s.args) == 0 {
			return s.unsupported()
		}
		flags, pos := splitArgv(s.args[1:], "status", "reason", "limit", "format", "closed-after", "title", "type", "priority", "actor", "assignee")
		switch s.args[0] {
		case "init":
			// `lotan init --stealth` initializes its private tracker; the
			// shim's state is the tracker, so there is nothing to create.
			return 0
		case "create":
			// `bd create --json --title=T [--description=D] [--type=T]
			// [--priority=N] [--labels=a,b]` (the supervisor's bead filers)
			// files an open bead bd-<n> and prints it.
			title := flags["title"]
			if title == "" && len(pos) == 1 {
				title = pos[0]
			}
			if title == "" {
				return s.unsupported()
			}
			priority, _ := strconv.Atoi(cmp.Or(flags["priority"], "2"))
			rec := beads.Record{
				ID: fmt.Sprintf("bd-%d", len(st.Beads)+1), Title: title, Description: flags["description"],
				Status: beads.StatusOpen, IssueType: cmp.Or(flags["type"], "task"), Priority: &priority,
			}
			if l := flags["labels"]; l != "" {
				rec.Labels = strings.Split(l, ",")
			}
			st.Beads = append(st.Beads, BdBead{Record: rec})
			return s.printJSON(rec)
		case "ready":
			out := []BdBead{}
			for _, b := range st.Beads {
				if st.ready(b) {
					out = append(out, withDeps(b, b.listDeps()))
				}
			}
			return s.printJSON(out)
		case "list":
			if tmpl := flags["format"]; tmpl != "" {
				return listFormat(s, tmpl, st.list(flags))
			}
			out := []BdBead{}
			for _, b := range st.list(flags) {
				out = append(out, withDeps(b, b.listDeps()))
			}
			return s.printJSON(out)
		case "show":
			if len(pos) != 1 {
				return s.unsupported()
			}
			b := st.find(pos[0])
			if b == nil {
				return s.fail("no issue found matching %q", pos[0])
			}
			return s.printJSON([]BdBead{withDeps(*b, st.showDeps(*b))})
		case "update":
			return st.update(s, flags, pos)
		case "close":
			if len(pos) == 0 {
				return s.unsupported()
			}
			actor := cmp.Or(flags["actor"], s.getenv("BEADS_ACTOR"), st.Actor)
			for _, id := range pos {
				b := st.find(id)
				if b == nil {
					return s.fail("no issue found matching %q", id)
				}
				if st.EnforceActor && b.Assignee != "" && b.Assignee != actor {
					return s.fail("cannot close %s: assignee is %q, actor is %q; reclaim or use --force to override", id, b.Assignee, actor)
				}
				b.Status = beads.StatusClosed
				b.ClosedAt = "2026-01-01T00:00:00Z"
			}
			return 0
		case "note", "comments":
			if s.args[0] == "comments" && (len(pos) != 3 || pos[0] != "add") {
				return s.unsupported()
			}
			if s.args[0] == "comments" {
				pos = pos[1:]
			}
			if len(pos) != 2 {
				return s.unsupported()
			}
			b := st.find(pos[0])
			if b == nil {
				return s.fail("no issue found matching %q", pos[0])
			}
			if s.args[0] == "note" {
				b.Notes = strings.TrimPrefix(b.Notes+"\n"+pos[1], "\n")
			} else {
				b.Comments = append(b.Comments, pos[1])
			}
			return 0
		case "label":
			if len(pos) != 3 || (pos[0] != "add" && pos[0] != "remove") {
				return s.unsupported()
			}
			b := st.find(pos[1])
			if b == nil {
				return s.fail("no issue found matching %q", pos[1])
			}
			b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == pos[2] })
			if pos[0] == "add" {
				b.Labels = append(b.Labels, pos[2])
			}
			return 0
		case "config":
			if len(pos) != 2 || pos[0] != "get" || pos[1] != "actor" {
				return s.unsupported()
			}
			return s.printJSON(map[string]string{"key": "actor", "value": st.Actor})
		}
		return s.unsupported()
	})
}

// listFormat is `bd list --format <tmpl>`: bd runs the Go template once per
// dependency edge (the `bd list --json` edge shape) of every listed bead and
// ends each edge's output with a newline — so beads.CLI.FocusTree's
// parent-child template prints "<child> <parent>" lines.
func listFormat(s *shimIO, tmpl string, listed []BdBead) int {
	t, err := template.New("format").Parse(tmpl)
	if err != nil {
		return s.fail("--format: %v", err)
	}
	var out strings.Builder
	for _, b := range listed {
		for _, d := range b.listDeps() {
			if err := t.Execute(&out, d); err != nil {
				return s.fail("--format: %v", err)
			}
			out.WriteByte('\n')
		}
	}
	_, _ = io.WriteString(s.stdout, out.String())
	return 0
}

func (st *BdState) list(flags map[string]string) []BdBead {
	var ids []string
	if v := flags["id"]; v != "" {
		ids = strings.Split(v, ",")
	}
	out := []BdBead{}
	for _, b := range st.Beads {
		switch {
		case flags["all"] == "" && flags["status"] == "" && b.Status == beads.StatusClosed,
			flags["status"] != "" && b.Status != flags["status"],
			flags["parent"] != "" && b.Parent != flags["parent"],
			ids != nil && !slices.Contains(ids, b.ID):
			continue
		}
		out = append(out, b)
	}
	return out
}

func (st *BdState) update(s *shimIO, flags map[string]string, pos []string) int {
	if len(pos) != 1 {
		return s.unsupported()
	}
	b := st.find(pos[0])
	if b == nil {
		return s.fail("no issue found matching %q", pos[0])
	}
	switch {
	case flags["claim"] == "true":
		if b.Status == beads.StatusInProgress && b.Assignee != st.Actor {
			return s.fail("%s already claimed by %s", b.ID, b.Assignee)
		}
		b.Status, b.Assignee = beads.StatusInProgress, st.Actor
	case flags["status"] != "":
		b.Status = flags["status"]
		if b.Status == beads.StatusOpen {
			b.Assignee = ""
		}
		if assignee, ok := flags["assignee"]; ok && assignee == "" {
			b.Assignee = ""
		}
	case flags["metadata"] != "":
		if !json.Valid([]byte(flags["metadata"])) {
			return s.fail("--metadata is not JSON")
		}
		b.Metadata = json.RawMessage(flags["metadata"])
	default:
		return s.unsupported()
	}
	return 0
}

// ---- gh ----------------------------------------------------------------

// GhRun is one GitHub Actions run, in `gh run list --json` field names.
type GhRun struct {
	DatabaseID         int64  `json:"databaseId"`
	WorkflowDatabaseID int64  `json:"workflowDatabaseId"`
	WorkflowName       string `json:"workflowName"`
	HeadSha            string `json:"headSha"`
	HeadBranch         string `json:"headBranch"`
	Event              string `json:"event"`
	Status             string `json:"status"`
	Conclusion         string `json:"conclusion"`
	URL                string `json:"url"`
	CreatedAt          string `json:"createdAt"`
}

// GhCombinedStatus is `gh api repos/{owner}/{repo}/commits/<sha>/status`.
type GhCombinedStatus struct {
	State    string            `json:"state"`
	Statuses []json.RawMessage `json:"statuses"`
}

// GhState is the gh shim's forge. PRs are raw `gh pr --json` objects
// (number, state, headRefName, baseRefName, …) so a scenario can model any
// field set lotan asks for.
type GhState struct {
	// Runs are newest-first, as gh lists them.
	Runs     []GhRun                     `json:"runs"`
	Statuses map[string]GhCombinedStatus `json:"statuses"`
	PRs      []map[string]any            `json:"prs"`
	// Releases are the published lotan releases `gh release list|download
	// --repo github.com/tehomio/lotan` serves (internal/update).
	Releases []GhRelease `json:"releases"`
	Calls    []ShimCall  `json:"calls"`
	// ActionsRuns are the raw workflow_runs objects `gh api --include
	// repos/{owner}/{repo}/actions/runs` returns (newest first), and
	// ActionsJobs the jobs of each run by decimal run id.
	ActionsRuns []map[string]any            `json:"actions_runs,omitempty"`
	ActionsJobs map[string][]map[string]any `json:"actions_jobs,omitempty"`
	// DependabotAlerts and SecretScanningAlerts are the raw open alerts
	// `gh api --paginate --slurp repos/{owner}/{repo}/{dependabot,
	// secret-scanning}/alerts` returns (one page), and SecretLocations the
	// locations of each Secret Scanning alert by decimal number. A non-zero
	// DependabotStatus or SecretScanningStatus is the HTTP error that API
	// answers instead (403/404: no GitHub Advanced Security).
	DependabotAlerts     []map[string]any            `json:"dependabot_alerts,omitempty"`
	SecretScanningAlerts []map[string]any            `json:"secret_scanning_alerts,omitempty"`
	SecretLocations      map[string][]map[string]any `json:"secret_locations,omitempty"`
	DependabotStatus     int                         `json:"dependabot_status,omitempty"`
	SecretScanningStatus int                         `json:"secret_scanning_status,omitempty"`
}

// GhRelease is one release of the lotan release repository.
type GhRelease struct {
	Tag        string `json:"tag"`
	Draft      bool   `json:"draft,omitempty"`
	Prerelease bool   `json:"prerelease,omitempty"`
	// Assets maps an asset name to the file whose bytes `gh release
	// download` writes under it.
	Assets map[string]string `json:"assets"`
}

// ghReleaseRepo is the host-pinned --repo of every gh release call lotan
// sends (internal/update's ReleaseHost/ReleaseRepo).
const ghReleaseRepo = "github.com/tehomio/lotan"

// patForbiddenField is what a fine-grained PAT cannot read (checks:read).
// The gh shim refuses any argv naming it the way GitHub does, so a scenario
// proves lotan never asks for it.
const patForbiddenField = "statusCheckRollup"

func ghShim(s *shimIO) int {
	return runLocked(s, func(st *GhState) int {
		st.Calls = append(st.Calls, s.call())
		for _, a := range s.args {
			if strings.Contains(a, patForbiddenField) {
				return s.fail("HTTP 403: Resource not accessible by personal access token (%s needs checks:read)", patForbiddenField)
			}
		}
		if len(s.args) < 2 {
			return s.unsupported()
		}
		flags, pos := splitArgv(s.args[2:], "commit", "limit", "json", "head", "base", "state", "branch")
		switch s.args[0] + " " + s.args[1] {
		case "release list", "release download":
			return st.release(s)
		case "run list":
			return s.printJSON(project(st.runList(flags), flags["json"]))
		case "pr list":
			return s.printJSON(project(st.prList(flags), flags["json"]))
		case "pr view":
			if len(pos) != 1 {
				return s.unsupported()
			}
			for _, pr := range st.PRs {
				if fmt.Sprint(pr["number"]) == pos[0] {
					return s.printJSON(project([]map[string]any{pr}, flags["json"])[0])
				}
			}
			return s.fail("no pull requests found for %q", pos[0])
		}
		if s.args[0] == "api" && slices.Contains(s.args, "--include") {
			return st.actionsAPI(s)
		}
		if s.args[0] == "api" {
			if code, ok := st.securityAPI(s); ok {
				return code
			}
			sha, ok := commitStatusSHA(s.args[1])
			if !ok {
				return s.unsupported()
			}
			cs, ok := st.Statuses[sha]
			if !ok {
				cs = GhCombinedStatus{State: "pending", Statuses: []json.RawMessage{}}
			}
			return s.printJSON(cs)
		}
		return s.unsupported()
	})
}

// release serves the two release calls of internal/update: `release list
// --repo R --exclude-drafts --limit N --json tagName,isDraft,isPrerelease`
// and `release download TAG --repo R --pattern P... --dir D`, which writes
// every asset matching a pattern into D and fails, as gh does, when none
// matches.
func (st *GhState) release(s *shimIO) int {
	var repo, dir, tag string
	var patterns []string
	var excludeDrafts bool
	args := s.args[2:]
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch a := args[i]; a {
		case "--repo":
			repo = next()
		case "--dir":
			dir = next()
		case "--pattern":
			patterns = append(patterns, next())
		case "--limit", "--json":
			next()
		case "--exclude-drafts":
			excludeDrafts = true
		default:
			if strings.HasPrefix(a, "-") || tag != "" {
				return s.unsupported()
			}
			tag = a
		}
	}
	if repo != ghReleaseRepo {
		return s.fail("no releases of %q", repo)
	}
	if s.args[1] == "list" {
		out := []map[string]any{}
		for _, r := range st.Releases {
			if !excludeDrafts || !r.Draft {
				out = append(out, map[string]any{"tagName": r.Tag, "isDraft": r.Draft, "isPrerelease": r.Prerelease})
			}
		}
		return s.printJSON(out)
	}
	i := slices.IndexFunc(st.Releases, func(r GhRelease) bool { return r.Tag == tag })
	if i < 0 || dir == "" || len(patterns) == 0 {
		return s.fail("release not found")
	}
	matched := 0
	for name, src := range st.Releases[i].Assets {
		if !slices.ContainsFunc(patterns, func(p string) bool { ok, _ := filepath.Match(p, name); return ok }) {
			continue
		}
		b, err := os.ReadFile(src)
		if err != nil {
			return s.fail("download %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return s.fail("download %s: %v", name, err)
		}
		matched++
	}
	if matched == 0 {
		return s.fail("no assets match the file pattern")
	}
	return 0
}

// actionsAPI answers `gh api --include` for the Actions run list and the jobs
// of one run attempt: a status line, headers, a blank line and the JSON body.
func (st *GhState) actionsAPI(s *shimIO) int {
	path := s.args[len(s.args)-1]
	var body any
	switch {
	case strings.HasPrefix(path, "repos/{owner}/{repo}/actions/runs?"):
		body = map[string]any{"workflow_runs": st.ActionsRuns}
	case strings.HasPrefix(path, "repos/{owner}/{repo}/actions/runs/") && strings.Contains(path, "/attempts/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(path, "repos/{owner}/{repo}/actions/runs/"), "/")
		body = map[string]any{"jobs": st.ActionsJobs[id]}
	default:
		return s.unsupported()
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return s.fail("encode: %v", err)
	}
	_, _ = fmt.Fprintf(s.stdout, "HTTP/2.0 200 OK\r\nContent-Type: application/json\r\nX-RateLimit-Remaining: 4000\r\n\r\n%s\n", raw)
	return 0
}

// securityAPI answers `gh api` for the Dependabot and Secret Scanning alert
// lists (slurped: an array of pages) and one alert's locations; ok is false
// for any other path.
func (st *GhState) securityAPI(s *shimIO) (code int, ok bool) {
	path := s.args[len(s.args)-1]
	page := func(status int, alerts []map[string]any) int {
		if status != 0 {
			return s.fail("gh: Resource not accessible (HTTP %d)", status)
		}
		if alerts == nil {
			alerts = []map[string]any{}
		}
		return s.printJSON([]any{alerts})
	}
	switch {
	case strings.HasPrefix(path, "repos/{owner}/{repo}/dependabot/alerts?"):
		return page(st.DependabotStatus, st.DependabotAlerts), true
	case strings.HasPrefix(path, "repos/{owner}/{repo}/secret-scanning/alerts?"):
		return page(st.SecretScanningStatus, st.SecretScanningAlerts), true
	case strings.HasPrefix(path, "repos/{owner}/{repo}/secret-scanning/alerts/") && strings.Contains(path, "/locations"):
		n, _, _ := strings.Cut(strings.TrimPrefix(path, "repos/{owner}/{repo}/secret-scanning/alerts/"), "/")
		locs := st.SecretLocations[n]
		if locs == nil {
			locs = []map[string]any{}
		}
		return s.printJSON(locs), true
	}
	return 0, false
}

// commitStatusSHA matches repos/{owner}/{repo}/commits/<sha>/status.
func commitStatusSHA(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "repos/{owner}/{repo}/commits/")
	if !ok {
		return "", false
	}
	sha, ok := strings.CutSuffix(rest, "/status")
	return sha, ok && sha != "" && !strings.Contains(sha, "/")
}

// runList serves both shapes lotan sends: `run list --commit <head>`
// (internal/supervisorforge) and `run list --limit 400` (internal/github).
func (st *GhState) runList(flags map[string]string) []map[string]any {
	out := []map[string]any{}
	limit := 20
	if n, err := strconv.Atoi(flags["limit"]); err == nil {
		limit = n
	}
	for _, r := range st.Runs {
		if len(out) == limit {
			break
		}
		if c := flags["commit"]; c != "" && !strings.EqualFold(c, r.HeadSha) {
			continue
		}
		if b := flags["branch"]; b != "" && b != r.HeadBranch {
			continue
		}
		out = append(out, toMap(r))
	}
	return out
}

func (st *GhState) prList(flags map[string]string) []map[string]any {
	out := []map[string]any{}
	limit := 30
	if n, err := strconv.Atoi(flags["limit"]); err == nil {
		limit = n
	}
	state := strings.ToUpper(flags["state"])
	if state == "" {
		state = "OPEN"
	}
	for _, pr := range st.PRs {
		if len(out) == limit {
			break
		}
		if h := flags["head"]; h != "" && pr["headRefName"] != h {
			continue
		}
		if b := flags["base"]; b != "" && pr["baseRefName"] != b {
			continue
		}
		if state != "ALL" && strings.ToUpper(fmt.Sprint(pr["state"])) != state {
			continue
		}
		out = append(out, pr)
	}
	return out
}

// project keeps only the comma-separated --json fields of each object, as
// gh does; an empty field list keeps everything.
func project(rows []map[string]any, fields string) []map[string]any {
	if fields == "" {
		return rows
	}
	keep := strings.Split(fields, ",")
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := map[string]any{}
		for _, k := range keep {
			if v, ok := r[k]; ok {
				m[k] = v
			}
		}
		out = append(out, m)
	}
	return out
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

// ---- pi ----------------------------------------------------------------

// PiCommand is one `pi --mode rpc` command the shim received.
type PiCommand struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
}

// PiState is the pi shim's harness.
type PiState struct {
	// Reply is the assistant text every prompt gets (default "ok").
	Reply string `json:"reply"`
	// PromptFail429, when true, makes one-shot prompt-mode `pi -p ...` calls
	// fail with HTTP 429 on stderr and exit 1.
	PromptFail429 bool `json:"prompt_fail_429,omitempty"`
	// EscalateTriage, when set to a lotan binary path, causes the RPC shim to
	// run `lotan supervisor question escalate <id>` for every triage wake.
	EscalateTriage string `json:"escalate_triage,omitempty"`
	// Commands are the RPC commands received, in order.
	Commands []PiCommand `json:"commands"`
	// Calls are the process invocations (RPC sessions and prompt-mode runs).
	Calls []ShimCall `json:"calls"`
}

var triageQuestionIDRE = regexp.MustCompile(`"question_id":"([^"]+)"`)

func (st *PiState) reply() string {
	if st.Reply == "" {
		return "ok"
	}
	return st.Reply
}

// piShim is `pi --mode rpc` (JSONL commands on stdin, responses and session
// events on stdout) or, with any other argv, prompt mode: print the reply.
func piShim(s *shimIO) int {
	var reply string
	var promptFail429 bool
	code := runLocked(s, func(st *PiState) int {
		call := s.call()
		call.Env = map[string]string{}
		for _, k := range []string{"LOTAN_ASSETS_ROOT", "LOTAN_RENDERED_ROOT", "LOTAN_TRACKER_IDENTITY"} {
			if v := os.Getenv(k); v != "" {
				call.Env[k] = v
			}
		}
		st.Calls = append(st.Calls, call)
		reply = st.reply()
		promptFail429 = st.PromptFail429
		return 0
	})
	if code != 0 {
		return code
	}
	if i := slices.Index(s.args, "--mode"); i < 0 || i+1 >= len(s.args) || s.args[i+1] != "rpc" {
		if promptFail429 {
			_, _ = fmt.Fprintln(s.stderr, "HTTP 429 Too Many Requests: rate_limit exceeded")
			return 1
		}
		_, _ = fmt.Fprintln(s.stdout, reply)
		return 0
	}
	return piRPC(s)
}

func piRPC(s *shimIO) int {
	in := bufio.NewScanner(s.stdin)
	in.Buffer(make([]byte, 0, 64<<10), 16<<20)
	enc := json.NewEncoder(s.stdout)
	emit := func(v any) { _ = enc.Encode(v) }
	for in.Scan() {
		var cmd PiCommand
		if json.Unmarshal(in.Bytes(), &cmd) != nil || cmd.Type == "" {
			continue
		}
		if cmd.Type == "extension_ui_response" {
			continue
		}
		var reply, escalateBin string
		var count int
		if code := runLocked(s, func(st *PiState) int {
			st.Commands = append(st.Commands, cmd)
			reply, escalateBin, count = st.reply(), st.EscalateTriage, len(st.Commands)
			return 0
		}); code != 0 {
			return code
		}
		resp := map[string]any{"type": "response", "id": cmd.ID, "command": cmd.Type, "success": true}
		switch cmd.Type {
		case "get_state":
			resp["data"] = map[string]any{"sessionId": "itest", "messageCount": count}
		case "new_session":
			resp["data"] = map[string]any{"cancelled": false}
		}
		emit(resp)
		if cmd.Type == "prompt" || cmd.Type == "steer" {
			emit(map[string]any{"type": "agent_start"})
			if escalateBin != "" && strings.Contains(cmd.Message, "lotan.supervisor.question/v1") {
				for _, m := range triageQuestionIDRE.FindAllStringSubmatch(cmd.Message, -1) {
					if out, err := exec.Command(escalateBin, "supervisor", "question", "escalate", m[1]).CombinedOutput(); err != nil {
						_, _ = fmt.Fprintf(s.stderr, "piShim: escalate %s: %v: %s\n", m[1], err, out)
					}
				}
			}
			emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": reply}})
			emit(map[string]any{"type": "message_end", "message": map[string]any{
				"role": "assistant", "stopReason": "stop",
				"content": []map[string]any{{"type": "text", "text": reply}},
			}})
			emit(map[string]any{"type": "agent_end"})
			emit(map[string]any{"type": "agent_settled"})
		}
	}
	return 0
}

// ---- agy ---------------------------------------------------------------

// AgyCommand is one ACP JSON-RPC message the agy shim received on stdin:
// the method, its id ("" for a notification) and the params the supervisor
// driver sends.
type AgyCommand struct {
	ID     string `json:"id,omitempty"`
	Method string `json:"method"`
	// SessionID is params.sessionId (session/set_model, session/prompt,
	// session/cancel, session/close).
	SessionID string `json:"session_id,omitempty"`
	// ModelID is session/set_model's params.modelId.
	ModelID string `json:"model_id,omitempty"`
	// Text is session/prompt's text block.
	Text string `json:"text,omitempty"`
	// Cwd is session/new's params.cwd.
	Cwd string `json:"cwd,omitempty"`
	// SystemPromptAppend is session/new's
	// params._meta.antigravity.systemPrompt.append.
	SystemPromptAppend string `json:"system_prompt_append,omitempty"`
	// MCPServers is session/new's params.mcpServers, verbatim.
	MCPServers json.RawMessage `json:"mcp_servers,omitempty"`
}

// AgySubagentCall records one one-shot `agy --no-server` subagent invocation
// (prompt passed on stdin or via -p/--print).
type AgySubagentCall struct {
	Args   []string `json:"args"`
	Agent  string   `json:"agent,omitempty"`
	Model  string   `json:"model,omitempty"`
	Effort string   `json:"effort,omitempty"`
	Prompt string   `json:"prompt,omitempty"`
}

// AgyState is the agy shim. Invoked as `agy acp ...` it is an ACP agent
// (JSON-RPC 2.0, one message per line): Reply, EscalateTriage, CrashOn,
// UsedTokens and Commands apply. Invoked as `agy usage --json` it prints
// UsageJSON (when set) and exits 0. Invoked with `--no-server` (one-shot
// subagent mode, prompt on stdin or -p) it checks Fail429Families and prints
// JSON or plain Reply. With any other argv it prints Output and exits ExitCode.
type AgyState struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
	// UsageJSON, when set, is printed verbatim for `agy usage --json`.
	UsageJSON string `json:"usage_json,omitempty"`
	// Fail429Families lists model families ("claude", "gemini") or exact model
	// IDs for which one-shot `agy --no-server` calls fail with HTTP 429 on
	// stderr and exit 1.
	Fail429Families []string `json:"fail_429_families,omitempty"`
	// SubagentCalls records each one-shot `agy --no-server` invocation.
	SubagentCalls []AgySubagentCall `json:"subagent_calls,omitempty"`
	// Reply is the assistant text every ACP prompt gets (default "ok").
	Reply string `json:"reply,omitempty"`
	// EscalateTriage, when set to a lotan binary path, causes the ACP shim to
	// run `lotan supervisor question escalate <id>` for every triage wake.
	EscalateTriage string `json:"escalate_triage,omitempty"`
	// CrashOn, when set, makes the first session/prompt whose text contains
	// it crash the process: it prints "mcp env NAME=VALUE" to stderr for every
	// env entry of the session's mcpServers, then exits 1 without answering.
	// It fires once (the shim clears it).
	CrashOn string `json:"crash_on,omitempty"`
	// UsedTokens is the context size each prompt's usage_update reports
	// (default 1000).
	UsedTokens int `json:"used_tokens,omitempty"`
	// HoldOn, when set, holds every session/prompt whose text contains it
	// ("*" holds every prompt): the reply chunk streams but the response
	// waits for a session/cancel naming its session (then stopReason
	// "cancelled"), so the turn, and the process, stay live.
	HoldOn string `json:"hold_on,omitempty"`
	// Sessions counts session/new calls, naming the sessions itest-session-N;
	// Open holds the ones not yet closed.
	Sessions int      `json:"sessions,omitempty"`
	Open     []string `json:"open,omitempty"`
	// Commands are the ACP messages received, in order.
	Commands []AgyCommand `json:"commands,omitempty"`
	// Calls are the process invocations (ACP sessions and one-shot runs).
	Calls []ShimCall `json:"calls"`
}

func (st *AgyState) reply() string {
	if st.Reply == "" {
		return "ok"
	}
	return st.Reply
}

func agyModelFamily(model string) string {
	lower := strings.ToLower(model)
	switch {
	case strings.Contains(lower, "claude"):
		return "claude"
	case strings.Contains(lower, "gemini"):
		return "gemini"
	default:
		return ""
	}
}

func agyShim(s *shimIO) int {
	acp := len(s.args) > 0 && s.args[0] == "acp"
	usageReq := slices.Equal(s.args, []string{"usage", "--json"})
	oneShot := !acp && !usageReq && slices.Contains(s.args, "--no-server")
	var oneShotPrompt string
	var oneShotFlags map[string]string
	if oneShot {
		oneShotFlags, _ = splitArgv(s.args, "agent", "model", "effort", "output-format", "gemini-dir", "app-data-dir", "p", "print")
		oneShotPrompt = cmp.Or(oneShotFlags["p"], oneShotFlags["print"])
		if oneShotPrompt == "" && s.stdin != nil {
			if raw, err := io.ReadAll(s.stdin); err == nil {
				oneShotPrompt = strings.TrimSpace(string(raw))
			}
		}
	}
	code := runLocked(s, func(st *AgyState) int {
		st.Calls = append(st.Calls, s.call())
		if acp {
			return 0
		}
		if usageReq && st.UsageJSON != "" {
			_, _ = fmt.Fprintln(s.stdout, st.UsageJSON)
			return 0
		}
		if oneShot {
			model := oneShotFlags["model"]
			st.SubagentCalls = append(st.SubagentCalls, AgySubagentCall{
				Args:   slices.Clone(s.args),
				Agent:  oneShotFlags["agent"],
				Model:  model,
				Effort: oneShotFlags["effort"],
				Prompt: oneShotPrompt,
			})
			fam := agyModelFamily(model)
			if (fam != "" && slices.Contains(st.Fail429Families, fam)) || (model != "" && slices.Contains(st.Fail429Families, model)) {
				_, _ = fmt.Fprintf(s.stderr, "HTTP 429 Too Many Requests: RESOURCE_EXHAUSTED quota exceeded for %s\n", model)
				return 1
			}
			if oneShotFlags["output-format"] == "json" {
				return s.printJSON(map[string]any{
					"output": st.reply(),
					"model":  model,
					"agent":  oneShotFlags["agent"],
				})
			}
			_, _ = fmt.Fprintln(s.stdout, st.reply())
			return 0
		}
		if st.Output != "" {
			_, _ = fmt.Fprintln(s.stdout, st.Output)
		}
		return st.ExitCode
	})
	if code != 0 || !acp {
		return code
	}
	return agyACP(s)
}

// agyUsageEnvelope builds a valid `agy usage --json` response with the four
// stock quota windows (remaining fractions in [0, 1]).
func agyUsageEnvelope(gemini5hRem, geminiWkRem, claude5hRem, claudeWkRem float64, reset time.Time) string {
	resetStr := reset.UTC().Format(time.RFC3339)
	doc := map[string]any{
		"status": "SUCCESS",
		"command": map[string]any{
			"name": "usage",
			"data": map[string]any{
				"groups": []any{
					map[string]any{
						"buckets": []any{
							map[string]any{"id": "gemini-5h", "remaining_fraction": gemini5hRem, "reset_time": resetStr},
							map[string]any{"id": "gemini-weekly", "remaining_fraction": geminiWkRem, "reset_time": resetStr},
							map[string]any{"id": "3p-5h", "remaining_fraction": claude5hRem, "reset_time": resetStr},
							map[string]any{"id": "3p-weekly", "remaining_fraction": claudeWkRem, "reset_time": resetStr},
						},
					},
				},
			},
		},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// acpRequest is one line of the supervisor driver's ACP traffic.
type acpRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		ModelID   string `json:"modelId"`
		Cwd       string `json:"cwd"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
		MCPServers json.RawMessage `json:"mcpServers"`
		Meta       struct {
			Antigravity struct {
				SystemPrompt struct {
					Append string `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	} `json:"params"`
}

// agyACP is `agy acp`: the ACP messages internal/supervisorrun's AgyACPDriver
// sends (initialize, session/new, session/set_model, session/prompt,
// session/close and the session/cancel notification) answered the way agy
// does, a turn streaming one agent_message_chunk and a usage_update before
// its end_turn response. Requests run one at a time, so a cancel arrives
// after the turn it names has ended. It exits on EOF, as agy does on a closed
// stdin.
func agyACP(s *shimIO) int {
	in := bufio.NewScanner(s.stdin)
	in.Buffer(make([]byte, 0, 64<<10), 16<<20)
	enc := json.NewEncoder(s.stdout)
	enc.SetEscapeHTML(false)
	emit := func(v any) { _ = enc.Encode(v) }
	var mcpServers json.RawMessage       // of the latest session/new
	held := map[string]json.RawMessage{} // session id -> id of its held prompt
	for in.Scan() {
		var req acpRequest
		if json.Unmarshal(in.Bytes(), &req) != nil || req.Method == "" {
			continue
		}
		hasID := len(req.ID) > 0 && string(req.ID) != "null"
		cmd := AgyCommand{Method: req.Method, SessionID: req.Params.SessionID, ModelID: req.Params.ModelID, Cwd: req.Params.Cwd,
			SystemPromptAppend: req.Params.Meta.Antigravity.SystemPrompt.Append}
		if req.Method == "session/new" {
			cmd.MCPServers, mcpServers = req.Params.MCPServers, req.Params.MCPServers
		}
		if hasID {
			cmd.ID = string(req.ID)
		}
		for _, b := range req.Params.Prompt {
			if b.Type == "text" {
				cmd.Text += b.Text
			}
		}
		var result any
		var rpcErr string
		var reply, escalateBin, holdOn string
		var used int
		crash := false
		if code := runLocked(s, func(st *AgyState) int {
			st.Commands = append(st.Commands, cmd)
			if req.Method == "session/prompt" && st.CrashOn != "" && strings.Contains(cmd.Text, st.CrashOn) {
				st.CrashOn, crash = "", true
			}
			reply, escalateBin, used, holdOn = st.reply(), st.EscalateTriage, cmp.Or(st.UsedTokens, 1000), st.HoldOn
			isOpen := slices.Contains(st.Open, req.Params.SessionID)
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}, "agentInfo": map[string]any{"name": "agy", "version": "itest"}}
			case "session/new":
				st.Sessions++
				sid := fmt.Sprintf("itest-session-%d", st.Sessions)
				st.Open = append(st.Open, sid)
				result = map[string]any{"sessionId": sid}
			case "session/set_model":
				if !isOpen {
					rpcErr = "unknown session"
				}
				result = map[string]any{}
			case "session/prompt":
				if !isOpen {
					rpcErr = "unknown session"
				}
			case "session/close":
				if !isOpen {
					rpcErr = "unknown session"
				}
				st.Open = slices.DeleteFunc(st.Open, func(id string) bool { return id == req.Params.SessionID })
				result = map[string]any{}
			case "session/cancel":
			default:
				rpcErr = "method not found"
			}
			return 0
		}); code != 0 {
			return code
		}
		if crash {
			var servers []struct {
				Env []struct{ Name, Value string } `json:"env"`
			}
			_ = json.Unmarshal(mcpServers, &servers)
			for _, srv := range servers {
				for _, kv := range srv.Env {
					_, _ = fmt.Fprintf(s.stderr, "mcp env %s=%s\n", kv.Name, kv.Value)
				}
			}
			return 1
		}
		if !hasID {
			// session/cancel is a notification; it releases a held prompt.
			if id, ok := held[req.Params.SessionID]; ok && req.Method == "session/cancel" {
				delete(held, req.Params.SessionID)
				emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "cancelled"}})
			}
			continue
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch {
		case req.Method == "session/prompt" && rpcErr == "":
			if escalateBin != "" && strings.Contains(cmd.Text, "lotan.supervisor.question/v1") {
				for _, m := range triageQuestionIDRE.FindAllStringSubmatch(cmd.Text, -1) {
					if out, err := exec.Command(escalateBin, "supervisor", "question", "escalate", m[1]).CombinedOutput(); err != nil {
						_, _ = fmt.Fprintf(s.stderr, "agyShim: escalate %s: %v: %s\n", m[1], err, out)
					}
				}
			}
			update := func(u map[string]any) {
				emit(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": req.Params.SessionID, "update": u}})
			}
			update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": reply}})
			update(map[string]any{"sessionUpdate": "usage_update", "used": used, "size": 1000000})
			if holdOn == "*" || (holdOn != "" && strings.Contains(cmd.Text, holdOn)) {
				held[req.Params.SessionID] = req.ID
				continue
			}
			resp["result"] = map[string]any{"stopReason": "end_turn"}
		case rpcErr == "method not found":
			resp["error"] = map[string]any{"code": -32601, "message": rpcErr + ": " + req.Method}
		case rpcErr != "":
			resp["error"] = map[string]any{"code": -32602, "message": rpcErr}
		default:
			resp["result"] = result
		}
		emit(resp)
	}
	return 0
}

// ---- hc -----------------------------------------------------------------

// HcTerminal is one hc terminal the hc shim holds.
type HcTerminal struct {
	// Address is "t1", "t2", ... in creation order, never reused.
	Address string            `json:"address"`
	Name    string            `json:"name,omitempty"`
	Labels  map[string]string `json:"labels"`
	Argv    []string          `json:"argv"`
	Cwd     string            `json:"cwd"`
	// Alive is false once `hc kill` finished it; `hc rm` then removes it.
	Alive bool `json:"alive"`
	// NoParent and Notify record `hc run --no-parent` and the absence of
	// --no-notify.
	NoParent bool `json:"no_parent"`
	Notify   bool `json:"notify"`
	// Sent is every text `hc send` pasted into it; Screen is what `hc read`
	// prints.
	Sent   []string `json:"sent,omitempty"`
	Screen string   `json:"screen,omitempty"`
}

// HcState is the hc shim's core: the terminals herdrcore.CLI drives through
// `hc` on PATH. (Env.StartHC serves the hcrpc socket protocol instead.)
type HcState struct {
	// CoreID and Instance are `hc server status`'s core.id and
	// holder.instance (defaults "itest-core" and "itest-holder").
	CoreID   string `json:"core_id,omitempty"`
	Instance string `json:"instance,omitempty"`
	// Down makes every command fail as an unreachable core would.
	Down      bool         `json:"down,omitempty"`
	NextAddr  int          `json:"next_addr"`
	Terminals []HcTerminal `json:"terminals"`
	Calls     []ShimCall   `json:"calls"`
}

// The options hc accepts (those herdrcore sends); any other is a usage
// error, as in hc.
var (
	hcValueFlags = map[string]bool{"name": true, "cwd": true, "label": true, "lines": true}
	hcBoolFlags  = map[string]bool{"json": true, "all": true, "bg": true, "no-parent": true, "no-notify": true}
)

// hcArgs is one parsed hc command line.
type hcArgs struct {
	values map[string][]string
	bools  map[string]bool
	pos    []string
}

// parseHcArgs parses --flag, --flag=value and --flag value options; "--"
// ends them, and for run so does the first positional.
func parseHcArgs(verb string, args []string) (hcArgs, error) {
	p := hcArgs{values: map[string][]string{}, bools: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			p.pos = append(p.pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") {
			if verb == "run" {
				p.pos = append(p.pos, args[i:]...)
				break
			}
			p.pos = append(p.pos, a)
			continue
		}
		key, val, hasVal := strings.Cut(a[2:], "=")
		switch {
		case hcBoolFlags[key] && !hasVal:
			p.bools[key] = true
		case hcValueFlags[key] && hasVal:
			p.values[key] = append(p.values[key], val)
		case hcValueFlags[key] && i+1 < len(args):
			i++
			p.values[key] = append(p.values[key], args[i])
		default:
			return p, fmt.Errorf("unexpected argument '%s' found", a)
		}
	}
	return p, nil
}

// hcFail prints hc's JSON error reply on stderr and returns code.
func hcFail(s *shimIO, code int, kind, msg string) int {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"hint": "", "kind": kind, "message": msg}})
	_, _ = s.stderr.Write(append(b, '\n'))
	return code
}

// hcPrint prints v as hc does: one compact JSON line, no HTML escaping.
func hcPrint(s *shimIO, v any) int {
	enc := json.NewEncoder(s.stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return s.fail("encode: %v", err)
	}
	return 0
}

func (t *HcTerminal) state() string {
	if t.Alive {
		return "live"
	}
	return "finished"
}

// object is t as `hc get --json` (and `hc run --json`) prints it.
func (t *HcTerminal) object() map[string]any {
	var name any
	if t.Name != "" {
		name = t.Name
	}
	labels := maps.Clone(t.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	return map[string]any{
		"address": t.Address, "argv": append([]string{}, t.Argv...), "cwd": t.Cwd, "die_with_parent": false,
		"labels": labels, "name": name, "notify": t.Notify, "parent": nil, "state": t.state(),
	}
}

// find is the terminal ref names: an address first, then a live terminal's
// name, then a finished one's.
func (st *HcState) find(ref string) *HcTerminal {
	var byName *HcTerminal
	for i := range st.Terminals {
		t := &st.Terminals[i]
		if t.Address == ref {
			return t
		}
		if t.Name != "" && t.Name == ref && (byName == nil || t.Alive) {
			byName = t
		}
	}
	return byName
}

func splitLabel(arg string) (string, string, bool) {
	k, v, ok := strings.Cut(arg, "=")
	return k, v, ok && k != ""
}

// hcShim answers the hc verbs herdrcore.CLI sends (internal/herdrcore
// client.go, hc.go, snapshot.go, prompt.go): server status, ls, get, run,
// label, read, send, kill and rm, shaped like herdrcore.FakeHC's hc 0.1.20
// replies. A gone terminal is kind not_found (exit 3), rm of a live one is
// kind live, and an unknown option is a usage error (exit 2).
func hcShim(s *shimIO) int {
	return runLocked(s, func(st *HcState) int {
		st.Calls = append(st.Calls, s.call())
		if st.Down {
			return hcFail(s, 1, "unavailable", "the hc core is not running")
		}
		if len(s.args) == 0 {
			return hcFail(s, 2, "usage", "a command is required")
		}
		verb, rest := s.args[0], s.args[1:]
		if verb == "server" {
			if len(rest) == 0 || rest[0] != "status" {
				return hcFail(s, 2, "usage", "only hc server status is modelled")
			}
			verb, rest = "server status", rest[1:]
		}
		p, err := parseHcArgs(verb, rest)
		if err != nil {
			return hcFail(s, 2, "usage", err.Error())
		}
		switch verb {
		case "server status":
			return st.status(s)
		case "ls":
			return st.ls(s, p)
		case "run":
			return st.run(s, p)
		}
		if len(p.pos) == 0 {
			return hcFail(s, 2, "usage", "the terminal must be named")
		}
		t := st.find(p.pos[0])
		if t == nil {
			return hcFail(s, 3, "not_found", fmt.Sprintf("no terminal %q", p.pos[0]))
		}
		switch verb {
		case "get":
			return hcPrint(s, t.object())
		case "label":
			return st.label(s, t, p.pos[1:])
		case "read":
			_, _ = io.WriteString(s.stdout, t.Screen)
			return 0
		case "send":
			if len(p.pos) != 2 {
				return hcFail(s, 2, "usage", "hc send takes a terminal and one text")
			}
			if !t.Alive {
				return hcFail(s, 1, "finished", fmt.Sprintf("terminal %s has finished", t.Address))
			}
			t.Sent = append(t.Sent, p.pos[1])
			return hcPrint(s, map[string]string{"address": t.Address})
		case "kill":
			t.Alive = false
			return hcPrint(s, t.object())
		case "rm":
			if t.Alive {
				return hcFail(s, 1, "live", fmt.Sprintf("terminal %s is live: kill it first", t.Address))
			}
			addr := t.Address
			st.Terminals = slices.DeleteFunc(st.Terminals, func(x HcTerminal) bool { return x.Address == addr })
			return hcPrint(s, map[string]string{"removed": addr})
		}
		return hcFail(s, 2, "usage", fmt.Sprintf("unrecognized subcommand '%s'", verb))
	})
}

func (st *HcState) status(s *shimIO) int {
	live := 0
	for _, t := range st.Terminals {
		if t.Alive {
			live++
		}
	}
	holder := map[string]any{"current": true, "instance": cmp.Or(st.Instance, "itest-holder"), "pid": 2, "terminals": live}
	return hcPrint(s, map[string]any{
		"core":   map[string]string{"id": cmp.Or(st.CoreID, "itest-core"), "name": "itest"},
		"holder": holder, "holders": []any{holder},
		"live": live, "finished": len(st.Terminals) - live, "pid": 1, "uptime_ms": 1, "version": "0.1.20",
	})
}

// ls prints no labels, filters by every --label K=V, and hides finished
// terminals (counted in hidden_finished) unless --all.
func (st *HcState) ls(s *shimIO, p hcArgs) int {
	filters := map[string]string{}
	for _, arg := range p.values["label"] {
		k, v, ok := splitLabel(arg)
		if !ok {
			return hcFail(s, 2, "usage", fmt.Sprintf("invalid value '%s' for '--label <K=V>'", arg))
		}
		filters[k] = v
	}
	entries := []map[string]any{}
	hidden := 0
	for _, t := range st.Terminals {
		match := true
		for k, v := range filters {
			if got, ok := t.Labels[k]; !ok || got != v {
				match = false
			}
		}
		switch {
		case !match:
			continue
		case !t.Alive && !p.bools["all"]:
			hidden++
			continue
		}
		agent := "zsh"
		if len(t.Argv) > 0 {
			agent = filepath.Base(t.Argv[0])
		}
		e := map[string]any{"address": t.Address, "agent": agent, "cwd": t.Cwd, "state": t.state(), "turn": 0}
		if t.Name != "" {
			e["name"] = t.Name
		}
		entries = append(entries, e)
	}
	return hcPrint(s, map[string]any{"hidden_finished": hidden, "terminals": entries})
}

func (st *HcState) run(s *shimIO, p hcArgs) int {
	if len(p.pos) == 0 {
		return hcFail(s, 2, "usage", "hc run needs a command")
	}
	name := ""
	if names := p.values["name"]; len(names) > 0 {
		name = names[len(names)-1]
		if t := st.find(name); t != nil && t.Alive && t.Name == name {
			return hcFail(s, 1, "name_taken", fmt.Sprintf("a live terminal is named %q", name))
		}
	}
	labels := map[string]string{}
	for _, arg := range p.values["label"] {
		k, v, ok := splitLabel(arg)
		if !ok {
			return hcFail(s, 2, "usage", fmt.Sprintf("invalid value '%s' for '--label <K=V>'", arg))
		}
		labels[k] = v
	}
	cwd := ""
	if cwds := p.values["cwd"]; len(cwds) > 0 {
		cwd = cwds[len(cwds)-1]
	}
	st.NextAddr++
	st.Terminals = append(st.Terminals, HcTerminal{
		Address: "t" + strconv.Itoa(st.NextAddr), Name: name, Labels: labels, Argv: slices.Clone(p.pos), Cwd: cwd,
		Alive: true, NoParent: p.bools["no-parent"], Notify: !p.bools["no-notify"],
	})
	return hcPrint(s, st.Terminals[len(st.Terminals)-1].object())
}

// label sets each K=V; an empty V removes K.
func (st *HcState) label(s *shimIO, t *HcTerminal, pairs []string) int {
	if len(pairs) == 0 {
		return hcFail(s, 2, "usage", "hc label needs at least one key=value")
	}
	for _, pair := range pairs {
		if _, _, ok := splitLabel(pair); !ok {
			return hcFail(s, 2, "usage", fmt.Sprintf("invalid label %q", pair))
		}
	}
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	for _, pair := range pairs {
		k, v, _ := splitLabel(pair)
		if v == "" {
			delete(t.Labels, k)
			continue
		}
		t.Labels[k] = v
	}
	return hcPrint(s, t.object())
}

// ---- loopback HTTP doubles ---------------------------------------------

// VaultServer is a loopback Vault answering the token lookup-self and
// renew-self endpoints the supervisor's renewer calls.
type VaultServer struct {
	// URL is the Vault address (http://127.0.0.1:<port>).
	URL string
	// Token is the only X-Vault-Token accepted.
	Token string

	mu        sync.Mutex
	renewable bool
	lookups   int
	renewals  int
}

// StartVault serves a Vault accepting token, renewable until SetRenewable.
func (e *Env) StartVault(token string) *VaultServer {
	v := &VaultServer{Token: token, renewable: true}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/auth/token/lookup-self", func(w http.ResponseWriter, r *http.Request) {
		if !v.authorized(w, r) {
			return
		}
		v.mu.Lock()
		v.lookups++
		renewable := v.renewable
		v.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"renewable": renewable, "ttl": 3600}})
	})
	mux.HandleFunc("POST /v1/auth/token/renew-self", func(w http.ResponseWriter, r *http.Request) {
		if !v.authorized(w, r) {
			return
		}
		v.mu.Lock()
		v.renewals++
		renewable := v.renewable
		v.mu.Unlock()
		if !renewable {
			writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{"lease is not renewable"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"auth": map[string]any{"renewable": true, "lease_duration": 3600}})
	})
	srv := httptest.NewServer(mux)
	e.t.Cleanup(srv.Close)
	v.URL = srv.URL
	return v
}

func (v *VaultServer) authorized(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Vault-Token") != v.Token {
		writeJSON(w, http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return false
	}
	return true
}

// SetRenewable makes the token (non-)renewable.
func (v *VaultServer) SetRenewable(ok bool) {
	v.mu.Lock()
	v.renewable = ok
	v.mu.Unlock()
}

// Counts returns how many authorized lookup-self and renew-self calls arrived.
func (v *VaultServer) Counts() (lookups, renewals int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lookups, v.renewals
}

// OIDCServer is a loopback OIDC issuer (discovery + client_credentials token
// endpoint) fronting an alerts feed that demands its access token.
type OIDCServer struct {
	// URL is the issuer; FeedURL is the protected alerts feed.
	URL, FeedURL string
	// ClientID and ClientSecret are the only accepted client credentials
	// (HTTP Basic or form post).
	ClientID, ClientSecret string
	// AccessToken is the bearer token minted and required by the feed.
	AccessToken string

	mu       sync.Mutex
	feed     []byte
	tokens   int
	feedHits int
}

// StartOIDC serves an issuer for clientID/secret with an empty
// lotan.supervisor.alerts.feed/v1 alerts feed.
func (e *Env) StartOIDC(clientID, secret string) *OIDCServer {
	o := &OIDCServer{ClientID: clientID, ClientSecret: secret, AccessToken: "itest-access-token", feed: []byte(`{"schema":"` + supervisorflows.AlertsFeedSchema + `","cursor":"","channels":[],"messages":[]}`)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"issuer": o.URL, "token_endpoint": o.URL + "/token"})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "client_credentials" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		id, sec, basic := r.BasicAuth()
		if !basic {
			id, sec = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		if id != o.ClientID || sec != o.ClientSecret {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
			return
		}
		o.mu.Lock()
		o.tokens++
		o.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"access_token": o.AccessToken, "token_type": "Bearer", "expires_in": 300})
	})
	mux.HandleFunc("GET /feed", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+o.AccessToken {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_token"})
			return
		}
		o.mu.Lock()
		o.feedHits++
		body := slices.Clone(o.feed)
		o.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	e.t.Cleanup(srv.Close)
	o.URL, o.FeedURL = srv.URL, srv.URL+"/feed"
	return o
}

// SetFeed replaces the alerts feed body.
func (o *OIDCServer) SetFeed(body []byte) {
	o.mu.Lock()
	o.feed = slices.Clone(body)
	o.mu.Unlock()
}

// Counts returns how many tokens were minted and authorized feed reads served.
func (o *OIDCServer) Counts() (tokens, feedReads int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.tokens, o.feedHits
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- the shims' self-tests ---------------------------------------------

func TestHarnessShimStatePersists(t *testing.T) {
	t.Parallel()
	ctx := harnessContext(t)
	e := NewEnv(t)
	run := func(name string, args ...string) Result {
		t.Helper()
		return e.Run(ctx, e.Repo, name, args...)
	}

	// bd: effects persist from one invocation to the next. lotan-c's blocker
	// is seeded in the `bd show` shape (id only), the others in the `bd list`
	// shape (depends_on_id); ready must honour both.
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: []BdBead{
		{Record: beads.Record{ID: "lotan-e", Title: "epic", Status: beads.StatusOpen}},
		{Record: beads.Record{ID: "lotan-a", Title: "a", Status: beads.StatusOpen, Parent: "lotan-e"}},
		{Record: beads.Record{ID: "lotan-b", Title: "b", Status: beads.StatusOpen, Parent: "lotan-e", Dependencies: []beads.Dependency{
			{IssueID: "lotan-b", DependsOnID: "lotan-a", Type: "blocks"},
		}}},
		{Record: beads.Record{ID: "lotan-c", Title: "c", Status: beads.StatusOpen, Dependencies: []beads.Dependency{
			{ID: "lotan-a", DependencyType: "blocks"},
		}}},
	}})
	var ready []beads.Record
	if res := run("bd", "ready", "--json", "--limit", "0"); res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &ready) != nil ||
		!slices.Equal(beadIDs(ready), []string{"lotan-e", "lotan-a"}) {
		t.Fatalf("bd ready: exit %d %s %s; want lotan-e and lotan-a (lotan-b and lotan-c are blocked by lotan-a)", res.Code, res.Stdout, res.Stderr)
	}
	if res := run("bd", "update", "--claim", "--", "lotan-a"); res.Code != 0 {
		t.Fatalf("bd update --claim: exit %d %s", res.Code, res.Stderr)
	}
	var shown []BdBead
	if res := run("bd", "show", "--json", "--", "lotan-a"); res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &shown) != nil ||
		len(shown) != 1 || shown[0].Status != beads.StatusInProgress || shown[0].Assignee != "itest" {
		t.Fatalf("bd show after claim: exit %d %s; want lotan-a in_progress held by itest", res.Code, res.Stdout)
	}

	// Concurrent invocations serialize on the flock: none loses its write.
	const writers = 8
	var wg sync.WaitGroup
	codes := make([]int, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.CommandContext(ctx, filepath.Join(e.BinDir, "bd"), "note", "--", "lotan-a", "note-"+strconv.Itoa(i))
			cmd.Env = e.Environ()
			codes[i] = -1
			if err := cmd.Run(); err == nil {
				codes[i] = 0
			}
		}()
	}
	wg.Wait()
	var bd BdState
	e.ReadShimState("bd", &bd)
	for i := range writers {
		if codes[i] != 0 || !strings.Contains(bd.find("lotan-a").Notes, "note-"+strconv.Itoa(i)) {
			t.Errorf("concurrent bd note %d: exit %d, notes %q; want it persisted", i, codes[i], bd.find("lotan-a").Notes)
		}
	}
	if want := 3 + writers; len(bd.Calls) != want {
		t.Errorf("bd recorded %d calls, want %d", len(bd.Calls), want)
	}

	// The real beads client reads the shim's per-command shapes: Blockers
	// from `bd show --json` (live blocker status), FocusTree from the
	// `bd list --format` parent-child edges and a `bd list --json --id=`.
	client := beads.NewCLI(shimRunner{e}, e.Repo)
	if got, err := client.Blockers("lotan-b"); err != nil || !slices.Equal(got, []string{"lotan-a"}) {
		t.Errorf("Blockers(lotan-b) = %v, %v; want [lotan-a]", got, err)
	}
	tree, err := client.FocusTree([]string{"lotan-e"})
	if err != nil {
		t.Fatalf("FocusTree(lotan-e): %v", err)
	}
	if ids := beadIDs(tree); len(ids) != 3 || ids[0] != "lotan-e" || !slices.Contains(ids, "lotan-a") || !slices.Contains(ids, "lotan-b") {
		t.Errorf("FocusTree(lotan-e) = %v; want lotan-e then its children lotan-a and lotan-b", ids)
	}
	if err := client.Close("lotan-a", "done"); err != nil {
		t.Fatalf("Close(lotan-a): %v", err)
	}
	if got, err := client.Blockers("lotan-b"); err != nil || len(got) != 0 {
		t.Errorf("Blockers(lotan-b) after closing lotan-a = %v, %v; want none", got, err)
	}

	// A locked update between invocations is what the next one sees.
	UpdateShimState(e, "bd", func(st *BdState) { st.Actor = "someone-else" })
	if res := run("bd", "config", "get", "actor"); res.Code != 0 || !strings.Contains(res.Stdout, "someone-else") {
		t.Errorf("bd config get actor after UpdateShimState: exit %d %q", res.Code, res.Stdout)
	}

	// gh: both `run list` shapes lotan sends, and the fine-grained-PAT 403.
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	e.InstallShim("gh", &GhState{Runs: []GhRun{
		{DatabaseID: 3, WorkflowDatabaseID: 1, HeadSha: head, Status: "completed", Conclusion: "success"},
		{DatabaseID: 2, WorkflowDatabaseID: 1, HeadSha: head, Status: "completed", Conclusion: "failure"},
		{DatabaseID: 1, WorkflowDatabaseID: 2, HeadSha: other, Status: "in_progress"},
	}})
	const fields = "headSha,status,conclusion,databaseId,workflowDatabaseId"
	var byCommit, all []map[string]any
	if res := run("gh", "run", "list", "--commit", head, "--limit", "100", "--json", fields); res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &byCommit) != nil || len(byCommit) != 2 {
		t.Fatalf("gh run list --commit: exit %d %s; want the 2 runs of head", res.Code, res.Stdout)
	}
	if _, leaked := byCommit[0]["workflowName"]; leaked {
		t.Errorf("gh run list --json %s returned unrequested fields: %v", fields, byCommit[0])
	}
	if res := run("gh", "run", "list", "--limit", "400", "--json", fields); res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &all) != nil || len(all) != 3 {
		t.Fatalf("gh run list --limit 400: exit %d %s; want all 3 runs", res.Code, res.Stdout)
	}
	if res := run("gh", "pr", "view", "1", "--json", "number,statusCheckRollup"); res.Code == 0 || !strings.Contains(res.Stderr, "403") {
		t.Errorf("gh asked for statusCheckRollup: exit %d stderr %q; want a 403 refusal", res.Code, res.Stderr)
	}
	var gh GhState
	e.ReadShimState("gh", &gh)
	if len(gh.Calls) != 3 {
		t.Errorf("gh recorded %d calls, want 3", len(gh.Calls))
	}

	// pi: the real supervisor RPC driver completes a turn against the shim,
	// and prompt mode prints the reply.
	e.InstallShim("pi", &PiState{Reply: "pong"})
	driver := supervisorrun.NewPiRPCDriver(supervisorrun.PiRPCConfig{Command: []string{filepath.Join(e.BinDir, "pi"), "--mode", "rpc"}, Dir: e.Repo})
	if err := driver.Start(ctx, e.Environ()); err != nil {
		t.Fatalf("start pi rpc: %v", err)
	}
	t.Cleanup(func() { _ = driver.Close(context.Background()) })
	if err := driver.Prompt(ctx, "ping"); err != nil {
		t.Fatalf("pi rpc prompt: %v", err)
	}
	var text strings.Builder
	settled := false
	WaitFor(t, 5*time.Second, "the pi rpc turn to settle", func() bool {
		for {
			select {
			case ev := <-driver.Events():
				text.WriteString(ev.Text)
				settled = settled || ev.Kind == supervisorrun.EventAgentEnd
			default:
				return settled
			}
		}
	})
	if !strings.Contains(text.String(), "pong") {
		t.Errorf("pi rpc turn text %q, want the shim's reply", text.String())
	}
	if res := run("pi", "-p", "hello"); res.Code != 0 || strings.TrimSpace(res.Stdout) != "pong" {
		t.Errorf("pi prompt mode: exit %d %q, want pong", res.Code, res.Stdout)
	}
	var pi PiState
	e.ReadShimState("pi", &pi)
	if !slices.ContainsFunc(pi.Commands, func(c PiCommand) bool { return c.Type == "prompt" && c.Message == "ping" }) || len(pi.Calls) != 2 {
		t.Errorf("pi state: commands %+v, %d calls; want the ping prompt and 2 invocations", pi.Commands, len(pi.Calls))
	}

	// agy: scripted output and usage JSON.
	usageBody := agyUsageEnvelope(0.90, 0.95, 0.05, 0.80, time.Now().Add(time.Hour))
	e.InstallShim("agy", &AgyState{
		Output:    "quota exhausted",
		ExitCode:  3,
		UsageJSON: usageBody,
	})
	if res := run("agy", "chat"); res.Code != 3 || !strings.Contains(res.Stdout, "quota exhausted") {
		t.Errorf("agy: exit %d %q, want 3 with the scripted output", res.Code, res.Stdout)
	}
	if res := run("agy", "usage", "--json"); res.Code != 0 || !strings.Contains(res.Stdout, `"3p-5h"`) {
		t.Errorf("agy usage --json: exit %d %q, want 0 with usage envelope", res.Code, res.Stdout)
	}

	// agy acp: the real supervisor ACP driver completes a handshake, a turn
	// and a session switch against the shim.
	e.InstallShim("agy", &AgyState{Reply: "pong", UsedTokens: 4321})
	agy := supervisorrun.NewAgyACPDriver(supervisorrun.AgyACPConfig{
		Command: []string{filepath.Join(e.BinDir, "agy"), "acp", "--dangerously-skip-permissions"}, Dir: e.Repo,
		Model: "itest-model", SystemPromptAppend: "/skills/lotan-supervisor.md",
	})
	if err := agy.Start(ctx, e.Environ()); err != nil {
		t.Fatalf("start agy acp: %v", err)
	}
	t.Cleanup(func() { _ = agy.Close(context.Background()) })
	if err := agy.Prompt(ctx, "ping"); err != nil {
		t.Fatalf("agy acp prompt: %v", err)
	}
	var agyText strings.Builder
	agyTokens, agySettled := 0, false
	WaitFor(t, 5*time.Second, "the agy acp turn to settle", func() bool {
		for {
			select {
			case ev := <-agy.Events():
				agyText.WriteString(ev.Text)
				if ev.Context != nil {
					agyTokens = ev.Context.EstimatedTokens
				}
				agySettled = agySettled || ev.Kind == supervisorrun.EventAgentEnd
			default:
				return agySettled
			}
		}
	})
	if !strings.Contains(agyText.String(), "pong") || agyTokens != 4321 {
		t.Errorf("agy acp turn text %q, %d tokens; want the shim's reply and its usage_update", agyText.String(), agyTokens)
	}
	if err := agy.NewSession(ctx, ""); err != nil {
		t.Fatalf("agy acp new session: %v", err)
	}
	var agySt AgyState
	e.ReadShimState("agy", &agySt)
	var methods []string
	for _, c := range agySt.Commands {
		methods = append(methods, c.Method)
	}
	if want := []string{"initialize", "session/new", "session/set_model", "session/prompt", "session/close", "session/new", "session/set_model"}; !slices.Equal(methods, want) {
		t.Errorf("agy acp methods %v, want %v", methods, want)
	}
	if len(agySt.Commands) == 7 {
		if c := agySt.Commands[2]; c.ModelID != "itest-model" || c.SessionID != "itest-session-1" {
			t.Errorf("agy set_model = %+v, want itest-model on itest-session-1", c)
		}
		if c := agySt.Commands[1]; c.SystemPromptAppend != "/skills/lotan-supervisor.md" || c.Cwd != e.Repo {
			t.Errorf("agy session/new = %+v, want the system prompt append and cwd", c)
		}
		if c := agySt.Commands[3]; c.Text != "ping" {
			t.Errorf("agy prompt = %+v, want ping", c)
		}
	}
	if !slices.Equal(agySt.Open, []string{"itest-session-2"}) {
		t.Errorf("agy open sessions %v, want only the replacement itest-session-2", agySt.Open)
	}
}

// TestHarnessHCShim drives the real herdrcore client through a supervisor
// terminal's whole life against the hc shim.
func TestHarnessHCShim(t *testing.T) {
	t.Parallel()
	ctx := harnessContext(t)
	e := NewEnv(t)
	e.InstallShim("hc", &HcState{CoreID: "core-1", Instance: "holder-1"})
	hc := herdrcore.NewCLI(shimRunner{e}, map[string]string{}, 4, nil)

	if inst, err := hc.ServerInstance(false); err != nil || inst != "core-1/holder-1" {
		t.Fatalf("ServerInstance = %q, %v; want core-1/holder-1", inst, err)
	}
	addr, err := hc.LaunchSupervisor("sup-1", "itest-sup", []string{"pi", "--mode", "rpc"}, e.Repo)
	if err != nil || addr != "t1" {
		t.Fatalf("LaunchSupervisor = %q, %v; want t1", addr, err)
	}
	if live, err := hc.SupervisorLive(addr); err != nil || !live {
		t.Fatalf("SupervisorLive(%s) = %v, %v; want live", addr, live, err)
	}
	if res := e.Run(ctx, e.Repo, "hc", "ls", "--json", "--label=lotan.supervisor=sup-1"); res.Code != 0 || !strings.Contains(res.Stdout, `"address":"t1"`) {
		t.Errorf("hc ls --label=lotan.supervisor=sup-1: exit %d %s %s; want t1", res.Code, res.Stdout, res.Stderr)
	}
	if res := e.Run(ctx, e.Repo, "hc", "ls", "--json", "--label=lotan.supervisor=other"); res.Code != 0 || strings.Contains(res.Stdout, `"t1"`) {
		t.Errorf("hc ls --label=lotan.supervisor=other: exit %d %s; want no terminal", res.Code, res.Stdout)
	}
	if err := hc.WriteChars(addr, "hello"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	UpdateShimState(e, "hc", func(st *HcState) { st.find(addr).Screen = "screen text" })
	if screen, err := hc.DumpScreen(addr); err != nil || screen != "screen text" {
		t.Errorf("DumpScreen = %q, %v; want the seeded screen", screen, err)
	}
	if _, err := hc.Snapshot(); err != nil {
		t.Errorf("Snapshot: %v", err)
	}
	if err := hc.CloseSupervisor(addr); err != nil {
		t.Fatalf("CloseSupervisor: %v", err)
	}
	if live, err := hc.SupervisorLive(addr); err != nil || live {
		t.Errorf("SupervisorLive after close = %v, %v; want gone", live, err)
	}

	var st HcState
	e.ReadShimState("hc", &st)
	if len(st.Terminals) != 0 {
		t.Errorf("terminals after CloseSupervisor: %+v; want none", st.Terminals)
	}
	runCall := slices.IndexFunc(st.Calls, func(c ShimCall) bool { return len(c.Args) > 0 && c.Args[0] == "run" })
	if runCall < 0 || !slices.Contains(st.Calls[runCall].Args, "--label=lotan.supervisor=sup-1") || !slices.Contains(st.Calls[runCall].Args, "--no-parent") {
		t.Errorf("hc calls %v; want an hc run labelled lotan.supervisor=sup-1 with --no-parent", st.Calls)
	}
	for _, verb := range []string{"send", "kill", "rm"} {
		if !slices.ContainsFunc(st.Calls, func(c ShimCall) bool { return len(c.Args) > 0 && c.Args[0] == verb }) {
			t.Errorf("hc calls %v; want an hc %s", st.Calls, verb)
		}
	}

	// An unknown option is hc's usage error, never a silent success.
	if res := e.Run(ctx, e.Repo, "hc", "ls", "--session=x"); res.Code != 2 || !strings.Contains(res.Stderr, `"kind":"usage"`) {
		t.Errorf("hc ls --session=x: exit %d %s; want a usage error", res.Code, res.Stderr)
	}
}

func beadIDs(records []beads.Record) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestHarnessHTTPDoubles(t *testing.T) {
	t.Parallel()
	ctx := harnessContext(t)
	e := NewEnv(t)

	// Vault: the supervisor's real renewer renews against the double.
	vault := e.StartVault("s.itest-vault-token")
	renewer, err := supervisorrun.NewHTTPVaultRenewer(supervisorrun.HTTPVaultConfig{
		Address: vault.URL,
		Env:     func(k string) string { return map[string]string{"VAULT_TOKEN": vault.Token}[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := renewer.Renew(ctx); err != nil {
		t.Fatalf("renew against the Vault double: %v", err)
	}
	if lookups, renewals := vault.Counts(); lookups != 1 || renewals != 1 {
		t.Errorf("vault saw %d lookups, %d renewals; want 1 each", lookups, renewals)
	}

	// OIDC: the supervisor's real alerts-feed client discovers the issuer,
	// mints a client-credentials token, and decodes the protected default
	// feed (lotan.supervisor.alerts.feed/v1) with it.
	oidc := e.StartOIDC("itest-client", "itest-secret")
	creds := map[string]string{"ITEST_ID": oidc.ClientID, "ITEST_SECRET": oidc.ClientSecret}
	feeds := &supervisorflows.AlertsFeedClient{NewProvider: func(cfg oidcclient.Config, opts oidcclient.Options) (oidcclient.TokenProvider, error) {
		opts.LookupEnv = func(k string) (string, bool) { v, ok := creds[k]; return v, ok }
		return oidcclient.NewProvider(cfg, opts)
	}}
	src := config.AlertSource{Transport: "http", Endpoint: oidc.FeedURL, OIDC: &config.AlertSourceOIDC{
		Issuer: oidc.URL, ClientIDEnv: "ITEST_ID", ClientSecretEnv: "ITEST_SECRET", TokenAuthMethod: config.OIDCAuthClientSecretBasic,
	}}
	feed, err := feeds.Poll(ctx, "itest", src, "")
	if err != nil {
		t.Fatalf("poll the OIDC-protected default feed: %v", err)
	}
	if len(feed.Messages) != 0 {
		t.Errorf("default feed messages = %+v, want none", feed.Messages)
	}
	if tokens, reads := oidc.Counts(); tokens != 1 || reads != 1 {
		t.Errorf("oidc minted %d tokens, served %d feed reads; want 1 each", tokens, reads)
	}
}
