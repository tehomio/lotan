//go:build integration

package itest_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/oidcclient"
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
}

// ShimCall is one recorded invocation.
type ShimCall struct {
	Args []string `json:"args"`
	Dir  string   `json:"dir,omitempty"`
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

// withShimState runs fn on tool's state under the tool's flock and saves the
// state afterwards, whatever fn returned.
func withShimState[S any](dir, tool string, fn func(*S) int) (int, error) {
	lock, err := os.OpenFile(filepath.Join(dir, tool+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 1, err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 1, err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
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
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tool+".json.*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), shimStatePath(dir, tool))
}

// runLocked is withShimState for a handler, reporting a state error as exit 1.
func runLocked[S any](s *shimIO, fn func(*S) int) int {
	code, err := withShimState(s.dir, s.tool, fn)
	if err != nil {
		return s.fail("state: %v", err)
	}
	return code
}

// InstallShim seeds tool's state (a *BdState, *GhState, *PiState or
// *AgyState; nil keeps the zero state) and puts a trampoline for it first on
// the scenario PATH.
func (e *Env) InstallShim(tool string, state any) {
	e.t.Helper()
	if _, ok := shimHandlers[tool]; !ok {
		e.t.Fatalf("InstallShim: no shim for %q", tool)
	}
	if state != nil {
		if err := saveShimState(e.ShimDir, tool, state); err != nil {
			e.t.Fatal(err)
		}
	}
	script := "#!/bin/sh\n" + envShim + "=" + shellQuote(tool) + " " + envShimState + "=" + shellQuote(e.ShimDir) +
		" exec " + shellQuote(bins.Self) + ` "$@"` + "\n"
	writeFile(e.t, filepath.Join(e.BinDir, tool), script, 0o755)
}

// ReadShimState loads tool's current state into v under the tool's lock.
func (e *Env) ReadShimState(tool string, v any) {
	e.t.Helper()
	lock, err := os.OpenFile(filepath.Join(e.ShimDir, tool+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		e.t.Fatal(err)
	}
	if err := loadShimState(e.ShimDir, tool, v); err != nil {
		e.t.Fatal(err)
	}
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
type BdBead struct {
	beads.Record
	Assignee string   `json:"assignee,omitempty"`
	Comments []string `json:"comments,omitempty"`
}

// BdState is the bd shim's tracker.
type BdState struct {
	// Actor is `bd config get actor` and the claimer's name.
	Actor string     `json:"actor"`
	Beads []BdBead   `json:"beads"`
	Calls []ShimCall `json:"calls"`
}

func (st *BdState) find(id string) *BdBead {
	for i := range st.Beads {
		if st.Beads[i].ID == id {
			return &st.Beads[i]
		}
	}
	return nil
}

// ready is bd's view of workable: open, with every "blocks" dependency closed.
func (st *BdState) ready(b BdBead) bool {
	if b.Status != beads.StatusOpen {
		return false
	}
	for _, d := range b.Dependencies {
		if d.Type != "blocks" && d.DependencyType != "blocks" {
			continue
		}
		if dep := st.find(d.DependsOnID); dep != nil && dep.Status != beads.StatusClosed {
			return false
		}
	}
	return true
}

func bdShim(s *shimIO) int {
	return runLocked(s, func(st *BdState) int {
		st.Calls = append(st.Calls, s.call())
		if len(s.args) == 0 {
			return s.unsupported()
		}
		flags, pos := splitArgv(s.args[1:], "status", "reason", "limit", "format", "closed-after", "title", "type", "priority")
		switch s.args[0] {
		case "ready":
			out := []BdBead{}
			for _, b := range st.Beads {
				if st.ready(b) {
					out = append(out, b)
				}
			}
			return s.printJSON(out)
		case "list":
			return s.printJSON(st.list(flags))
		case "show":
			if len(pos) != 1 {
				return s.unsupported()
			}
			b := st.find(pos[0])
			if b == nil {
				return s.fail("no issue found matching %q", pos[0])
			}
			return s.printJSON([]BdBead{*b})
		case "update":
			return st.update(s, flags, pos)
		case "close":
			if len(pos) == 0 {
				return s.unsupported()
			}
			for _, id := range pos {
				b := st.find(id)
				if b == nil {
					return s.fail("no issue found matching %q", id)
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
	Calls    []ShimCall                  `json:"calls"`
}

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
		if s.args[0] == "api" {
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
	// Commands are the RPC commands received, in order.
	Commands []PiCommand `json:"commands"`
	// Calls are the process invocations (RPC sessions and prompt-mode runs).
	Calls []ShimCall `json:"calls"`
}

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
	code := runLocked(s, func(st *PiState) int {
		st.Calls = append(st.Calls, s.call())
		reply = st.reply()
		return 0
	})
	if code != 0 {
		return code
	}
	if i := slices.Index(s.args, "--mode"); i < 0 || i+1 >= len(s.args) || s.args[i+1] != "rpc" {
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
		var reply string
		var count int
		if code := runLocked(s, func(st *PiState) int {
			st.Commands = append(st.Commands, cmd)
			reply, count = st.reply(), len(st.Commands)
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

// AgyState is the agy shim: every run prints Output and exits ExitCode.
type AgyState struct {
	Output   string     `json:"output"`
	ExitCode int        `json:"exit_code"`
	Calls    []ShimCall `json:"calls"`
}

func agyShim(s *shimIO) int {
	return runLocked(s, func(st *AgyState) int {
		st.Calls = append(st.Calls, s.call())
		if st.Output != "" {
			_, _ = fmt.Fprintln(s.stdout, st.Output)
		}
		return st.ExitCode
	})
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

// StartOIDC serves an issuer for clientID/secret with an empty alerts feed.
func (e *Env) StartOIDC(clientID, secret string) *OIDCServer {
	o := &OIDCServer{ClientID: clientID, ClientSecret: secret, AccessToken: "itest-access-token", feed: []byte(`{"messages":[]}`)}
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

// ---- the shims' own scenarios ------------------------------------------

func TestITHarnessShimStatePersists(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-HARN-03",
		Boundary:  "harness",
		Invariant: "concurrency:itest-shim-state-serialized",
	})
	e := NewEnv(t)
	run := func(name string, args ...string) Result {
		t.Helper()
		return e.Run(ctx, e.Repo, name, args...)
	}

	// bd: effects persist from one invocation to the next.
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: []BdBead{
		{Record: beads.Record{ID: "lotan-a", Title: "a", Status: beads.StatusOpen}},
		{Record: beads.Record{ID: "lotan-b", Title: "b", Status: beads.StatusOpen, Dependencies: []beads.Dependency{
			{IssueID: "lotan-b", DependsOnID: "lotan-a", Type: "blocks"},
		}}},
	}})
	if res := run("bd", "ready", "--json", "--limit", "0"); res.Code != 0 || !strings.Contains(res.Stdout, `"lotan-a"`) || strings.Contains(res.Stdout, `"lotan-b"`) {
		t.Fatalf("bd ready: exit %d %s %s; want only lotan-a (lotan-b is blocked by it)", res.Code, res.Stdout, res.Stderr)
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

	// agy: scripted output and exit code.
	e.InstallShim("agy", &AgyState{Output: "quota exhausted", ExitCode: 3})
	if res := run("agy", "chat"); res.Code != 3 || !strings.Contains(res.Stdout, "quota exhausted") {
		t.Errorf("agy: exit %d %q, want 3 with the scripted output", res.Code, res.Stdout)
	}
}

func TestITHarnessHTTPDoubles(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-HARN-04",
		Boundary:  "harness",
		Invariant: "wiring:itest-http-doubles",
	})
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

	// OIDC: the real provider discovers, mints, and the token opens the feed.
	oidc := e.StartOIDC("itest-client", "itest-secret")
	provider, err := oidcclient.NewProvider(oidcclient.Config{
		SourceName: "itest", Issuer: oidc.URL, ClientIDEnv: "ITEST_ID", ClientSecretEnv: "ITEST_SECRET",
	}, oidcclient.Options{LookupEnv: func(k string) (string, bool) {
		v, ok := map[string]string{"ITEST_ID": oidc.ClientID, "ITEST_SECRET": oidc.ClientSecret}[k]
		return v, ok
	}})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := provider.Token(ctx)
	if err != nil || tok != oidc.AccessToken {
		t.Fatalf("mint against the OIDC double: %q, %v", tok, err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, oidc.FeedURL, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("feed with the minted token = %d, want 200", resp.StatusCode)
	}
	if tokens, reads := oidc.Counts(); tokens != 1 || reads != 1 {
		t.Errorf("oidc minted %d tokens, served %d feed reads; want 1 each", tokens, reads)
	}
}
