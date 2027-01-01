//go:build integration

package itest_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/update"
)

// Seam 3: the managed supervisor runtime (`lotan supervisor run`), its
// deterministic flows, durable approvals and the attach/Hub round trip, all
// through the compiled lotan (and lotan-server) binaries. The harness is the
// default `agy acp` (the agy shim; IT-SUP-01 also runs the opt-in `pi --mode
// rpc` harness through the pi shim), the tracker the bd shim, the forge the
// fine-grained-PAT gh shim.

const (
	// supStartTimeout bounds a supervisor's start (a -race build is slower).
	supStartTimeout = 10 * time.Second
	// supFlowTimeout bounds the wait for the runner's first periodic flow
	// poll, which comes supervisorrun.FlowPollInterval after the start.
	supFlowTimeout = supervisorrun.FlowPollInterval + 8*time.Second
	// supStepTimeout bounds one reaction of a running supervisor.
	supStepTimeout = 8 * time.Second
)

// supWorld is one supervisor scenario's world: an Env whose PATH holds only
// the shims and the system directories, so no host agy, pi, gh, bd, hc or
// herdr is ever reached, with the agy, pi, bd and gh shims installed.
type supWorld struct {
	*Env
	t   *testing.T
	ctx context.Context
}

func newSupWorld(t *testing.T, ctx context.Context, bd *BdState, gh *GhState) *supWorld {
	t.Helper()
	e := NewEnv(t)
	e.Setenv("PATH", e.BinDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	// The supervisor's attach socket lives under HOME, and a unix socket
	// path is length-limited: a HOME under the test's (name-derived) temp
	// dir would overflow it, so the scenario gets a short private one.
	home, err := os.MkdirTemp("", "lit-sup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	e.Home = home
	e.Setenv("HOME", home)
	e.Setenv("LOTAN_SUPERVISOR_FLOW_POLL_INTERVAL", "200ms")
	if bd == nil {
		bd = &BdState{}
	}
	if gh == nil {
		gh = &GhState{}
	}
	bd.Actor = "itest"
	e.InstallShim("agy", &AgyState{Reply: "ack"})
	e.InstallShim("pi", &PiState{Reply: "ack"})
	e.InstallShim("bd", bd)
	e.InstallShim("gh", gh)
	return &supWorld{Env: e, t: t, ctx: ctx}
}

// userConfig writes the user-global ~/.lotan/config.toml.
func (w *supWorld) userConfig(body string) {
	w.t.Helper()
	writeFile(w.t, filepath.Join(w.Home, ".lotan", "config.toml"), body, 0o600)
}

// lotan runs the compiled lotan in dir.
func (w *supWorld) lotan(dir string, args ...string) Result {
	w.t.Helper()
	return w.Run(w.ctx, dir, bins.Lotan, args...)
}

// statePath is the supervisor's runtime-state.json under the private HOME.
// The test reads and seeds it as a file: supervisorrun.Store refuses a path
// outside the test process's own HOME.
func (w *supWorld) statePath() string { return config.SupervisorRuntimeStatePath(w.Home) }

func (w *supWorld) loadState() (supervisorrun.RuntimeState, error) {
	var st supervisorrun.RuntimeState
	raw, err := os.ReadFile(w.statePath())
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(raw, &st)
}

func (w *supWorld) state() supervisorrun.RuntimeState {
	w.t.Helper()
	st, err := w.loadState()
	if err != nil {
		w.t.Fatalf("read runtime-state.json: %v", err)
	}
	return st
}

// seedApprovals writes a runtime-state.json holding only the pending approval
// cards recs, before any supervisor runs.
func (w *supWorld) seedApprovals(recs ...supervisorrun.ApprovalRecord) {
	w.t.Helper()
	raw, err := json.Marshal(supervisorrun.RuntimeState{SchemaVersion: 1, PendingApprovals: recs, ResetCounters: map[string]int{}})
	if err != nil {
		w.t.Fatal(err)
	}
	writeFile(w.t, w.statePath(), string(raw), 0o600)
}

// prompts are the texts of every ACP session/prompt the default agy harness
// received: the runner queues input behind a turn that is still active, so a
// message may arrive in a later session/prompt.
func (w *supWorld) prompts() []string { return w.promptsFrom("agy") }

// promptsFrom is prompts for the harness shim tool, "agy" (ACP session/prompt)
// or "pi" (RPC prompt or steer).
func (w *supWorld) promptsFrom(tool string) []string {
	w.t.Helper()
	var out []string
	switch tool {
	case "agy":
		var agy AgyState
		w.ReadShimState("agy", &agy)
		for _, c := range agy.Commands {
			if c.Method == "session/prompt" {
				out = append(out, c.Text)
			}
		}
	case "pi":
		var pi PiState
		w.ReadShimState("pi", &pi)
		for _, c := range pi.Commands {
			if c.Type == "prompt" || c.Type == "steer" {
				out = append(out, c.Message)
			}
		}
	default:
		w.t.Fatalf("no harness shim %q", tool)
	}
	return out
}

// harnessStarts is how many times the harness shim tool was launched.
func (w *supWorld) harnessStarts(tool string) int {
	w.t.Helper()
	switch tool {
	case "agy":
		var agy AgyState
		w.ReadShimState("agy", &agy)
		return len(agy.Calls)
	case "pi":
		var pi PiState
		w.ReadShimState("pi", &pi)
		return len(pi.Calls)
	}
	w.t.Fatalf("no harness shim %q", tool)
	return 0
}

// forgetPrompts drops the harness shim tool's recorded messages.
func (w *supWorld) forgetPrompts(tool string) {
	w.t.Helper()
	switch tool {
	case "agy":
		UpdateShimState(w.Env, "agy", func(st *AgyState) { st.Commands = nil })
	case "pi":
		UpdateShimState(w.Env, "pi", func(st *PiState) { st.Commands = nil })
	default:
		w.t.Fatalf("no harness shim %q", tool)
	}
}

func countContaining(texts []string, sub string) int {
	n := 0
	for _, s := range texts {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func (w *supWorld) bead(id string) BdBead {
	w.t.Helper()
	var st BdState
	w.ReadShimState("bd", &st)
	b := st.find(id)
	if b == nil {
		w.t.Fatalf("bd shim has no bead %s", id)
	}
	return *b
}

func (w *supWorld) ghCalls() []ShimCall {
	w.t.Helper()
	var gh GhState
	w.ReadShimState("gh", &gh)
	return gh.Calls
}

// supProc is a running `lotan supervisor run`.
type supProc struct {
	*Proc
	w  *supWorld
	id string
}

// startSupervisor starts `lotan supervisor run --id id` in dir and waits for
// its attach socket.
func (w *supWorld) startSupervisor(id, dir string) *supProc {
	w.t.Helper()
	p := &supProc{Proc: w.Start("supervisor "+id, dir, bins.Lotan, "supervisor", "run", "--id", id), w: w, id: id}
	socket := config.SupervisorAttachSocketPath(w.Home, id)
	WaitFor(w.t, supStartTimeout, "supervisor "+id+" to serve its attach socket", func() bool {
		if p.Exited() {
			w.t.Fatalf("supervisor %s exited before serving its socket: %v\n%s", id, p.err, p.Output())
		}
		_, err := os.Lstat(socket)
		return err == nil
	})
	return p
}

// terminate sends SIGTERM and requires a clean exit 0 that took the attach
// socket and the local registry entry with it.
func (p *supProc) terminate() {
	t := p.w.t
	t.Helper()
	p.Stop()
	if p.err != nil {
		t.Fatalf("supervisor %s after SIGTERM: %v, want exit 0\n%s", p.id, p.err, p.Output())
	}
	if _, err := os.Lstat(config.SupervisorAttachSocketPath(p.w.Home, p.id)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("supervisor %s left its attach socket behind (lstat: %v)", p.id, err)
	}
	if p.w.registered(p.id) {
		t.Errorf("the local supervisor registry still lists %s after SIGTERM", p.id)
	}
}

// registered reports whether the local supervisor registry lists id.
func (w *supWorld) registered(id string) bool {
	w.t.Helper()
	raw, err := os.ReadFile(config.SupervisorRegistryPath(w.Home))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		w.t.Fatal(err)
	}
	var reg struct {
		Supervisors map[string]json.RawMessage `json:"supervisors"`
	}
	decodeJSON(w.t, "registry.json", string(raw), &reg)
	_, ok := reg.Supervisors[id]
	return ok
}

// waitState polls runtime-state.json until ok holds.
func (w *supWorld) waitState(timeout time.Duration, desc string, ok func(supervisorrun.RuntimeState) bool) supervisorrun.RuntimeState {
	w.t.Helper()
	var st supervisorrun.RuntimeState
	WaitFor(w.t, timeout, desc, func() bool {
		s, err := w.loadState()
		if err != nil {
			return false
		}
		st = s
		return ok(s)
	})
	return st
}

// waitFlowRuns waits until flow has run at least n times.
func (w *supWorld) waitFlowRuns(timeout time.Duration, flow string, n int) supervisorrun.FlowStatus {
	w.t.Helper()
	st := w.waitState(timeout, "flow "+flow+" to run", func(s supervisorrun.RuntimeState) bool { return s.Flows[flow].Runs >= n })
	return st.Flows[flow]
}

func seedBead(id, title, status string, labels ...string) BdBead {
	return BdBead{Record: beads.Record{ID: id, Title: title, Status: status, IssueType: "task", Labels: labels}}
}

// hubRequest sends an admin-authenticated request to the lotan-server.
func hubRequest(t testing.TB, s *Server, method, path, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, s.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func decodeJSON(t testing.TB, what, raw string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", what, err, raw)
	}
}

// ---- IT-SUP-01 --------------------------------------------------------------

func TestITSup01PluginWiringAndStaticDefects(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-622
	// itaudit:drift-reviewed=lotan-7xqnj
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-01",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/supervisor/spec.md#Complete production backings in `lotan supervisor run`",
			"openspec/specs/lotan/cli/supervisor/spec.md#Fail-fast startup invariant for static defects with non-fatal transient outages",
			"openspec/specs/lotan/cli/supervisor/spec.md#The supervisor runtime uses its own hub token",
			"openspec/specs/lotan/cli/release/spec.md#`lotan release owner` shows and changes release ownership",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only supervisor token file",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Unified standalone user-global supervisor loader",
		},
		Invariant:      "wiring:supervisor-backings",
		RegressionBead: "lotan-9fmf",
	})
	w := newSupWorld(t, ctx, nil, nil)
	vault := w.StartVault("s.itest-vault-token")
	writeFile(t, filepath.Join(w.Root, "vault-token"), vault.Token+"\n", 0o600)
	skill := filepath.Join(w.Root, "skills", "backups.md")
	writeFile(t, skill, "# backups\n\nCheck the nightly backups.\n", 0o600)
	srcRepo := filepath.Join(w.Root, "lotan-src")
	if err := os.MkdirAll(filepath.Join(srcRepo, "cmd", "lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	allPlugins := supAllPluginsConfig(w, vault.URL, skill, srcRepo, "")

	// Every built-in plugin and a custom command plugin enabled: the
	// supervisor starts cleanly, drives its harness and shuts down on
	// SIGTERM — inside a repository and outside any. The harness is the
	// default agy ACP one, and again the opt-in pi one.
	outside := filepath.Join(w.Root, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, h := range []struct{ tool, harness string }{{"agy", ""}, {"pi", config.SupervisorHarnessPi}} {
		w.userConfig(supAllPluginsConfig(w, vault.URL, skill, srcRepo, h.harness))
		for _, scope := range []struct{ name, dir string }{{"repo", w.Repo}, {"user", outside}} {
			id := "sup-wire-" + h.tool + "-" + scope.name
			label := h.tool + " " + scope.name
			_, renewedBefore := vault.Counts()
			p := w.startSupervisor(id, scope.dir)
			WaitFor(t, supStepTimeout, "the "+label+"-scope bootstrap prompt to reach the harness", func() bool {
				return countContaining(w.promptsFrom(h.tool), "Supervisor session") > 0
			})
			// The startup Vault renewal lands before SIGTERM, so it cannot be
			// counted against the refused starts below.
			WaitFor(t, supStepTimeout, "the "+label+"-scope startup Vault renewal", func() bool {
				_, r := vault.Counts()
				return r > renewedBefore
			})
			if st := w.state(); st.SupervisorID != id || !slices.ContainsFunc(st.ActivePlugins, func(p supervisorrun.ActivePlugin) bool {
				return p.Name == "defects" && p.Enabled
			}) {
				t.Errorf("%s scope: runtime state supervisor %q with active plugins %+v; want %s with the enabled plugins, defects among them", label, st.SupervisorID, st.ActivePlugins, id)
			}
			p.terminate()
			if out := p.Output(); strings.Contains(out, "not wired") {
				t.Errorf("%s scope: a plugin was reported unwired:\n%s", label, out)
			}
			w.forgetPrompts(h.tool)
		}
	}
	if n := w.harnessStarts("pi"); n != 2 {
		t.Errorf("pi was started %d times; want only by the two opt-in harness = \"pi\" starts", n)
	}

	// Static defects end the start with exit 2 before the harness, the
	// socket or any network dial.
	agyBefore, piBefore := w.harnessStarts("agy"), w.harnessStarts("pi")
	lookups, renewals := vault.Counts()
	missingSkill := strings.Replace(allPlugins, skill, filepath.Join(w.Root, "skills", "missing.md"), 1)
	badSupToken := filepath.Join(w.Root, "sup-token-world-readable")
	writeFile(t, badSupToken, "dummy-sup-token\n", 0o644)
	unsafeSupToken := "[server]\nenabled = true\naddress = \"127.0.0.1:1\"\nsupervisor_token_file = \"" + badSupToken + "\"\n"
	for _, tc := range []struct{ name, config, want string }{
		{"missing custom skill", missingSkill, "supervisor.plugins.backups.skill"},
		{"vault without an address", "[supervisor.vault]\nenabled = true\n", "vault address is not set"},
		{"world-readable supervisor token file", unsafeSupToken, badSupToken},
	} {
		w.userConfig(tc.config)
		res := w.lotan(w.Repo, "supervisor", "run", "--id", "sup-static")
		if res.Code != 2 || !strings.Contains(res.Stderr, tc.want) {
			t.Errorf("%s: supervisor run exit %d stderr %q; want exit 2 naming %q", tc.name, res.Code, res.Stderr, tc.want)
		}
		if _, err := os.Lstat(config.SupervisorAttachSocketPath(w.Home, "sup-static")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the attach socket exists (lstat: %v)", tc.name, err)
		}
	}
	if got := w.harnessStarts("agy") - agyBefore; got != 0 {
		t.Errorf("agy was started %d times by the refused starts; want none", got)
	}
	if got := w.harnessStarts("pi") - piBefore; got != 0 {
		t.Errorf("pi was started %d times by the refused starts; want none", got)
	}
	if l, r := vault.Counts(); l != lookups || r != renewals {
		t.Errorf("the refused starts dialed Vault (%d lookups, %d renewals); want none", l-lookups, r-renewals)
	}

	// Hub credential selection: the supervisor runtime prefers
	// [server] supervisor_token_file and warns on admin fallback.
	dolt := StartDolt(t, DoltIssue{ID: "app-e1", Title: "release epic", IssueType: "epic"})
	hub := w.StartServer("--strict-worker-auth", "--repos-config", hubReposConfig(w.Env, dolt))
	mintSup := w.Run(ctx, w.Root, bins.Server, "token", "mint", "--role", "supervisor", "--name", "sup-itest-1", "--repos", hubRepoName, "--db-dsn", hub.DBPath)
	if mintSup.Code != 0 || strings.TrimSpace(mintSup.Stdout) == "" {
		t.Fatalf("lotan-server token mint --role supervisor: exit %d\n%s\n%s", mintSup.Code, mintSup.Stdout, mintSup.Stderr)
	}
	supTokenFile := filepath.Join(w.Root, "sup-token")
	writeFile(t, supTokenFile, strings.TrimSpace(mintSup.Stdout)+"\n", 0o600)

	// 1. Configured supervisor_token_file wins over admin_token_file.
	w.userConfig("[server]\nenabled = true\naddress = \"" + hub.Addr + "\"\nadmin_token_file = \"" + hub.TokenFile + "\"\nsupervisor_token_file = \"" + supTokenFile + "\"\n")
	pSup := w.startSupervisor("sup-own", w.Repo)
	WaitFor(t, supStepTimeout, "sup-own to register on hub with credentialRole=supervisor", func() bool {
		code, body := hubRequest(t, hub, http.MethodGet, "/api/v1/supervisors", "")
		return code == http.StatusOK && strings.Contains(body, `"supervisorId":"sup-own"`) && strings.Contains(body, `"credentialRole":"supervisor"`)
	})
	pSup.terminate()
	if strings.Contains(pSup.Output(), "using the hub admin token") {
		t.Errorf("sup-own emitted an admin-fallback warning despite supervisor_token_file:\n%s", pSup.Output())
	}

	// 2. Without supervisor_token_file, the supervisor falls back to the admin
	// token and warns once to stderr.
	w.userConfig("[server]\nenabled = true\naddress = \"" + hub.Addr + "\"\nadmin_token_file = \"" + hub.TokenFile + "\"\n")
	pFb := w.startSupervisor("sup-fb", w.Repo)
	WaitFor(t, supStepTimeout, "sup-fb to register on hub with credentialRole=admin", func() bool {
		code, body := hubRequest(t, hub, http.MethodGet, "/api/v1/supervisors", "")
		return code == http.StatusOK && strings.Contains(body, `"supervisorId":"sup-fb"`) && strings.Contains(body, `"credentialRole":"admin"`)
	})
	pFb.terminate()
	if !strings.Contains(pFb.Output(), "using the hub admin token") {
		t.Errorf("sup-fb did not emit the admin-fallback warning:\n%s", pFb.Output())
	}

	// 3. `lotan release owner` shows, takes, and returns release ownership.
	w.userConfig("[server]\nenabled = true\naddress = \"" + hub.Addr + "\"\nadmin_token_file = \"" + hub.TokenFile + "\"\n")
	type ownerDoc struct {
		Schema     string   `json:"schema"`
		OwnerRole  string   `json:"ownerRole"`
		OwnerName  string   `json:"ownerName"`
		Epics      []string `json:"epics"`
		PRs        []int    `json:"prs"`
		Generation int64    `json:"generation"`
	}
	res := w.lotan(w.Repo, "release", "owner", "--hub-repo", hubRepoName, "--json")
	var doc ownerDoc
	decodeJSON(t, "release owner --json", res.Stdout, &doc)
	if res.Code != 0 || doc.Schema != "lotan.release.owner/v1" || doc.OwnerRole != "supervisor" {
		t.Errorf("release owner --json: exit %d %+v stderr %s; want supervisor", res.Code, doc, res.Stderr)
	}
	res = w.lotan(w.Repo, "release", "owner", "take", "--hub-repo", hubRepoName, "--epic", "app-e1", "--pr", "510", "--note", "manual", "--json")
	doc = ownerDoc{}
	decodeJSON(t, "release owner take --json", res.Stdout, &doc)
	if res.Code != 0 || doc.OwnerRole != "admin" || doc.Generation != 1 || !slices.Equal(doc.Epics, []string{"app-e1"}) || !slices.Equal(doc.PRs, []int{510}) {
		t.Errorf("release owner take --json: exit %d %+v stderr %s; want admin gen 1 with app-e1 and PR 510", res.Code, doc, res.Stderr)
	}
	res = w.lotan(w.Repo, "release", "owner", "return", "--hub-repo", hubRepoName, "--json")
	doc = ownerDoc{}
	decodeJSON(t, "release owner return --json", res.Stdout, &doc)
	if res.Code != 0 || doc.OwnerRole != "supervisor" {
		t.Errorf("release owner return --json: exit %d %+v stderr %s; want supervisor", res.Code, doc, res.Stderr)
	}
}

// supAllPluginsConfig enables all nine built-in plugins and one custom
// plugin with a deterministic command hook. A non-empty harness selects it
// explicitly; "" keeps the built-in default.
func supAllPluginsConfig(w *supWorld, vaultURL, skill, srcRepo, harness string) string {
	runtime := "[supervisor.runtime]\nstatus_interval_sec = 600\n"
	if harness != "" {
		runtime += "harness = \"" + harness + "\"\n"
	}
	return runtime + `
[supervisor.closeout]
enabled = true

[supervisor.unblock]
enabled = true

[supervisor.deploy]
enabled = true

[supervisor.self_release]
enabled = true
source_repo = "` + srcRepo + `"

[supervisor.alerts]
enabled = true

[supervisor.renovate]
enabled = true

[supervisor.vault]
enabled = true
address = "` + vaultURL + `"
token_file = "` + filepath.Join(w.Root, "vault-token") + `"

[supervisor.host_hygiene]
enabled = true
tmp_dir = "` + filepath.Join(w.Root, "tmp") + `"

[supervisor.defects]
enabled = true

[supervisor.plugins.backups]
enabled = true
skill = "` + skill + `"
command = ["/bin/true"]
interval_seconds = 3600
`
}

// ---- IT-SUP-04 --------------------------------------------------------------

func TestITSup04HubBridgeAttachAndShutdown(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-506
	// itaudit:drift-reviewed=user-scope-default-install
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-04",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub gRPC `SupervisorConnect` relay and per-supervisor HTTP+SSE API",
			"openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor run` runs the managed supervisor runtime",
			"openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor attach` attaches a local TUI to a running supervisor",
			"openspec/specs/lotan/cli/release/spec.md#`lotan supervisor unblock` read-only inspection and `lotan supervisor self-release run` explicit trigger",
			"openspec/specs/lotan/cli/release/spec.md#Durable approval decisions across `supervisor run`, `attach`, and `self-release run`",
			"openspec/specs/lotan/forge/spec.md#Supervisor merge and write operations are isolated in `internal/supervisorforge`",
			"openspec/specs/lotan/cli/supervisor/spec.md#Complete production backings in `lotan supervisor run`",
		},
		RegressionBead: "lotan-sf8w",
	})
	w := newSupWorld(t, ctx, nil, nil)
	hub := w.StartServer("--strict-worker-auth")

	// [server] token_file holds a per-worker token, which strict auth refuses
	// on every admin surface; the supervisor must connect with the admin
	// token from admin_token_file.
	mint := w.Run(ctx, w.Root, bins.Server, "token", "mint", "--name", "itest-worker", "--repos", "*", "--db-dsn", hub.DBPath)
	if mint.Code != 0 || strings.TrimSpace(mint.Stdout) == "" {
		t.Fatalf("lotan-server token mint: exit %d\n%s\n%s", mint.Code, mint.Stdout, mint.Stderr)
	}
	workerToken := filepath.Join(w.Root, "worker-token")
	writeFile(t, workerToken, strings.TrimSpace(mint.Stdout)+"\n", 0o600)
	w.userConfig(`[server]
enabled = true
address = "` + hub.Addr + `"
token_file = "` + workerToken + `"
admin_token_file = "` + hub.TokenFile + `"
`)
	w.seedApprovals(supervisorrun.ApprovalRecord{
		ID: "apr-hub-1", Kind: "maintenance", Repo: w.Repo, Summary: "Rotate the staging keys", CreatedAt: time.Now().UTC(),
	})

	const id = "sup-hub"
	p := w.startSupervisor(id, w.Repo)

	// The Hub lists the supervisor and projects its runtime state.
	WaitFor(t, supStepTimeout, "the hub to project the supervisor's runtime", func() bool {
		code, body := hubRequest(t, hub, http.MethodGet, "/api/v1/supervisors/"+id+"/runtime", "")
		return code == http.StatusOK && strings.Contains(body, "apr-hub-1")
	})
	if code, body := hubRequest(t, hub, http.MethodGet, "/api/v1/supervisors", ""); code != http.StatusOK || !strings.Contains(body, id) {
		t.Fatalf("GET /api/v1/supervisors = %d %s; want %s listed", code, body, id)
	}

	// A Hub approval is relayed over SupervisorConnect, persisted, and wakes
	// the harness once with the decision.
	code, body := hubRequest(t, hub, http.MethodPost, "/api/v1/supervisors/"+id+"/approvals/apr-hub-1",
		`{"verdict":"SUPERVISOR_APPROVAL_VERDICT_APPROVED","note":"from the hub"}`)
	if code != http.StatusNoContent {
		t.Fatalf("POST approvals/apr-hub-1 = %d %s; want 204", code, body)
	}
	st := w.waitState(supStepTimeout, "the hub approval to persist", func(s supervisorrun.RuntimeState) bool {
		return s.ResolvedApprovals["apr-hub-1"].Decision == "approved"
	})
	if len(st.PendingApprovals) != 0 {
		t.Errorf("pending approvals after the hub decision: %+v; want none", st.PendingApprovals)
	}
	WaitFor(t, supStepTimeout, "the decision to reach the harness", func() bool {
		return countContaining(w.prompts(), "Approval apr-hub-1: approve") == 1
	})

	// A local attach round trip: the TUI shows the supervisor and a chat line
	// reaches the harness.
	att := w.RunInput(ctx, w.Repo, strings.NewReader("hello from attach\n/quit\n"), bins.Lotan, "supervisor", "attach", "--id", id)
	if att.Code != 0 || !strings.Contains(att.Stdout, "supervisor "+id) {
		t.Fatalf("supervisor attach: exit %d\nstdout %s\nstderr %s", att.Code, att.Stdout, att.Stderr)
	}
	WaitFor(t, supStepTimeout, "the attach chat line to reach the harness", func() bool {
		return countContaining(w.prompts(), "hello from attach") == 1
	})

	// SIGTERM: a clean exit that deregisters locally and leaves the Hub with
	// no stream for the supervisor.
	p.terminate()
	WaitFor(t, supStepTimeout, "the hub to see the supervisor offline", func() bool {
		code, _ := hubRequest(t, hub, http.MethodGet, "/api/v1/supervisors/"+id+"/runtime", "")
		return code == http.StatusConflict
	})
	if out := p.Output(); strings.Contains(out, "403") || strings.Contains(out, "PermissionDenied") || strings.Contains(out, "Unauthenticated") {
		t.Errorf("the supervisor's hub bridge was refused:\n%s", out)
	}
	// Formerly IT-SUP-06 (regression bead lotan-jyi3).
	t.Run("release", func(t *testing.T) {
		runITSup06SelfRelease(t, ctx)
	})
	t.Run("flows", func(t *testing.T) {
		runITSup06RenovateAndCloseout(t, ctx)
	})
}

// selfReleaseDoc is the `supervisor self-release run --json` document.
type selfReleaseDoc struct {
	Outcome string   `json:"outcome"`
	Tag     string   `json:"tag"`
	SHA     string   `json:"sha"`
	Wakes   []string `json:"wakes"`
}

func runITSup06SelfRelease(t *testing.T, ctx context.Context) {
	w := newSupWorld(t, ctx, nil, nil)
	originTags := func() string { return w.run("", "git", "--git-dir", w.Origin, "tag", "--list") }

	// The repository is a lotan source checkout released as v0.1.0, whose
	// origin/main now carries RELEASE_HOLD.
	writeFile(t, filepath.Join(w.Repo, "cmd", "lotan", "main.go"), "package main\n\nfunc main() {}\n", 0o644)
	w.Git("add", "-A")
	w.Git("commit", "--quiet", "-m", "feat: lotan")
	w.Git("tag", "--annotate", "--message", "v0.1.0", "v0.1.0")
	writeFile(t, filepath.Join(w.Repo, "RELEASE_HOLD"), "not now\n", 0o644)
	w.Git("add", "RELEASE_HOLD")
	w.Git("commit", "--quiet", "-m", "chore: hold the release")
	w.Git("push", "--quiet", "origin", "main", "--tags")
	w.userConfig("[supervisor.self_release]\nenabled = true\nrequire_approval = true\nsource_repo = \"" + w.Repo + "\"\n")

	// RELEASE_HOLD fails closed: exit 2, no tag cut.
	res := w.lotan(w.Repo, "supervisor", "self-release", "run", "--json")
	if res.Code != 2 || !strings.Contains(res.Stderr, "release-hold-active") {
		t.Fatalf("self-release run under RELEASE_HOLD: exit %d\nstdout %s\nstderr %s; want exit 2 reporting release-hold-active", res.Code, res.Stdout, res.Stderr)
	}
	if tags := originTags(); tags != "v0.1.0" {
		t.Fatalf("origin tags after the held run = %q; want only v0.1.0", tags)
	}

	// Lifting the hold: require_approval publishes a durable card and still
	// cuts nothing.
	w.Git("rm", "--quiet", "RELEASE_HOLD")
	w.Git("commit", "--quiet", "-m", "chore: lift the hold")
	w.Git("push", "--quiet", "origin", "main")
	sha := w.Git("rev-parse", "HEAD")
	var doc selfReleaseDoc
	res = w.lotan(w.Repo, "supervisor", "self-release", "run", "--json")
	decodeJSON(t, "self-release run --json", res.Stdout, &doc)
	if res.Code != 0 || doc.Outcome != "awaiting-approval" || doc.Tag != "v0.1.1" || doc.SHA != sha {
		t.Fatalf("self-release run with require_approval: exit %d %+v stderr %s; want awaiting-approval of v0.1.1 at %s", res.Code, doc, res.Stderr, sha)
	}
	card := "self_release:v0.1.1:" + sha
	if st := w.state(); len(st.PendingApprovals) != 1 || st.PendingApprovals[0].ID != card {
		t.Fatalf("pending approvals = %+v; want the one card %s", st.PendingApprovals, card)
	}
	if tags := originTags(); tags != "v0.1.0" {
		t.Fatalf("origin tags while awaiting approval = %q; want only v0.1.0", tags)
	}

	// The operator approves through a running supervisor: the decision is
	// persisted and resumes the flow, which tags and pushes v0.1.1 and reads
	// the (failed) release.yml run through the gh shim.
	UpdateShimState(w.Env, "gh", func(st *GhState) {
		st.Runs = []GhRun{{DatabaseID: 7, WorkflowName: "release", HeadSha: sha, HeadBranch: "v0.1.1", Event: "push",
			Status: "completed", Conclusion: "failure", URL: "https://github.invalid/runs/7"}}
	})
	p := w.startSupervisor("sup-rel", w.Repo)
	if res := w.lotan(w.Repo, "supervisor", "approve", "--id", "sup-rel", "--note", "ship it", card); res.Code != 0 {
		t.Fatalf("supervisor approve: exit %d %s %s", res.Code, res.Stdout, res.Stderr)
	}
	st := w.waitState(supStepTimeout, "the approval to persist", func(s supervisorrun.RuntimeState) bool {
		return s.ResolvedApprovals[card].Decision == "approved"
	})
	if len(st.PendingApprovals) != 0 {
		t.Errorf("pending approvals after the decision = %+v; want none", st.PendingApprovals)
	}
	fl := w.waitFlowRuns(supStepTimeout, "self_release", 1)
	if fl.LastTrigger != "explicit" || fl.LastError != "" {
		t.Errorf("self_release flow after the approval = %+v; want one clean explicit run", fl)
	}
	if tags := originTags(); tags != "v0.1.0\nv0.1.1" {
		t.Fatalf("origin tags after the approval = %q; want v0.1.0 and v0.1.1", tags)
	}
	WaitFor(t, supStepTimeout, "the release-failed wake to reach the harness", func() bool {
		return countContaining(w.prompts(), "release-failed") == 1
	})
	p.terminate()

	// After the restart the approval still stands: the next run neither asks
	// again nor tags again, and reports the release.yml failure.
	res = w.lotan(w.Repo, "supervisor", "self-release", "run", "--json")
	doc = selfReleaseDoc{}
	decodeJSON(t, "self-release run --json after the restart", res.Stdout, &doc)
	if res.Code != 2 || doc.Outcome != "release-failed" || doc.Tag != "v0.1.1" {
		t.Errorf("self-release run after the restart: exit %d %+v stderr %s; want release-failed of v0.1.1", res.Code, doc, res.Stderr)
	}
	if st := w.state(); len(st.PendingApprovals) != 0 || st.ResolvedApprovals[card].Decision != "approved" {
		t.Errorf("runtime state after the restart: pending %+v, %s resolved %+v; want no card and the approval kept", st.PendingApprovals, card, st.ResolvedApprovals[card])
	}
	if tags := originTags(); tags != "v0.1.0\nv0.1.1" {
		t.Errorf("origin tags after the restart = %q; want v0.1.0 and v0.1.1", tags)
	}
}

// ---- IT-SUP-02 --------------------------------------------------------------

func TestITSup02DeployScopeAndApproval(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-r8fj3
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-02",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/release/spec.md#Durable approval decisions across `supervisor run`, `attach`, and `self-release run`",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence",
		},
		Invariant:      "isolation:deploy-active-drain-scope",
		RegressionBead: "lotan-bne0",
	})
	t.Run("approval", func(t *testing.T) {
		runITSup02ApprovalSingleWake(t, ctx)
	})
	t.Run("scope", func(t *testing.T) {
		runITSup02DeployScopeAndStaleCardPruning(t, ctx)
	})
	// Formerly IT-SUP-12.
	t.Run("blanket_deploy_auth", func(t *testing.T) {
		runITSup12BlanketDeployAuthSupervisorDeploys(t)
	})
}

func runITSup02ApprovalSingleWake(t *testing.T, ctx context.Context) {
	w := newSupWorld(t, ctx, &BdState{Beads: []BdBead{seedBead("dep-1", "Deploy the api", beads.StatusOpen, "deploy")}}, nil)
	w.userConfig("[supervisor.deploy]\nenabled = true\nrequire_approval = true\n")
	if res := w.lotan(w.Repo, "drain", "add", "dep-1"); res.Code != 0 {
		t.Fatalf("drain add dep-1: exit %d %s %s", res.Code, res.Stdout, res.Stderr)
	}
	p := w.startSupervisor("sup-dep", w.Repo)

	// The first deploy tick publishes the card and waits for a person.
	st := w.waitState(supFlowTimeout, "the deploy card", func(s supervisorrun.RuntimeState) bool {
		return len(s.PendingApprovals) == 1 && s.PendingApprovals[0].Kind == "deploy"
	})
	card := st.PendingApprovals[0].ID
	if !strings.HasPrefix(card, "deploy-dep-1-") {
		t.Fatalf("deploy card id %q; want one for dep-1", card)
	}
	if n := countContaining(w.prompts(), "deploy-exec"); n != 0 {
		t.Fatalf("the harness got %d deploy-exec wakes before any approval", n)
	}

	// Approving it resumes the flow at once: exactly one structured
	// deploy-exec wake, and no raw "Approval <id>: approve" prompt racing it.
	if res := w.lotan(w.Repo, "supervisor", "approve", "--id", "sup-dep", "--json", card); res.Code != 0 || !strings.Contains(res.Stdout, `"decision": "approve"`) {
		t.Fatalf("supervisor approve: exit %d %s %s", res.Code, res.Stdout, res.Stderr)
	}
	w.waitFlowRuns(supStepTimeout, "deploy", 2)
	WaitFor(t, supStepTimeout, "the deploy-exec wake to reach the harness", func() bool {
		return countContaining(w.prompts(), "deploy-exec") > 0
	})
	prompts := w.prompts()
	if n := countContaining(prompts, "deploy-exec"); n != 1 {
		t.Errorf("the harness got %d deploy-exec wakes; want exactly 1:\n%q", n, prompts)
	}
	if n := countContaining(prompts, "Approval "+card); n != 0 {
		t.Errorf("the harness got %d raw approval prompts for the flow-owned card; want none:\n%q", n, prompts)
	}
	st = w.state()
	if d := st.ResolvedApprovals[card]; d.Decision != "approved" || d.Kind != "deploy" || d.DecidedBy != "operator" {
		t.Errorf("resolved approval %s = %+v; want approved deploy by the operator", card, d)
	}
	if len(st.PendingApprovals) != 0 {
		t.Errorf("pending approvals after the decision = %+v; want none", st.PendingApprovals)
	}
	if n := st.ResetCounters["deploy:exec:"+card]; n != 1 {
		t.Errorf("deploy dispatch counter = %d; want the one-shot spent once", n)
	}
	// The approval is attested on the deploy bead at the approved commit.
	var meta map[string]struct {
		DecidedBy string `json:"decided_by"`
		Scope     struct {
			Commit string `json:"commit"`
		} `json:"scope"`
	}
	decodeJSON(t, "dep-1 metadata", string(w.bead("dep-1").Metadata), &meta)
	if att := meta["supervisor_deploy_approval"]; att.DecidedBy != "operator" || att.Scope.Commit != w.Git("rev-parse", "HEAD") {
		t.Errorf("dep-1 deploy attestation = %+v; want the operator's approval at HEAD", att)
	}
	p.terminate()
}

func runITSup02DeployScopeAndStaleCardPruning(t *testing.T, ctx context.Context) {
	w := newSupWorld(t, ctx, &BdState{Beads: []BdBead{
		seedBead("dep-live", "Deploy the drained api", beads.StatusOpen, "deploy"),
		seedBead("dep-backlog", "Deploy an old backlog change", beads.StatusOpen, "deploy"),
		seedBead("dep-done", "Deploy that already shipped", beads.StatusClosed, "deploy"),
	}}, nil)
	w.InstallShim("hc", &HcState{})
	w.userConfig("[supervisor]\nmultiplexer = \"herdr-core\"\n\n[supervisor.deploy]\nenabled = true\nrequire_approval = true\n")
	if res := w.lotan(w.Repo, "drain", "add", "dep-live"); res.Code != 0 {
		t.Fatalf("drain add dep-live: exit %d %s %s", res.Code, res.Stdout, res.Stderr)
	}
	// A card for the closed deploy is still pending from an earlier run.
	const stale = "deploy-dep-done-0badc0de"
	w.seedApprovals(supervisorrun.ApprovalRecord{
		ID: stale, Kind: "deploy", Repo: w.Repo, Summary: "Deploy dep-done: Deploy that already shipped", CreatedAt: time.Now().UTC(),
	})

	p := w.startSupervisor("sup-scope", w.Repo)
	// The lingering card has a prompt pane open on herdr-core.
	WaitFor(t, supStepTimeout, "the stale card's prompt pane", func() bool { return len(w.promptPanes(true)) == 1 })

	// The first deploy tick cards only the active-drain deploy, never the
	// undrained backlog one, and withdraws the closed deploy's card.
	st := w.waitFlowRuns(supFlowTimeout, "deploy", 1)
	if st.LastError != "" {
		t.Fatalf("deploy flow run failed: %s", st.LastError)
	}
	state := w.state()
	var cards []string
	for _, a := range state.PendingApprovals {
		cards = append(cards, a.ID)
	}
	if len(cards) != 1 || !strings.HasPrefix(cards[0], "deploy-dep-live-") {
		t.Fatalf("pending deploy cards = %q; want only dep-live's", cards)
	}
	if _, decided := state.ResolvedApprovals[stale]; decided {
		t.Errorf("the stale card was decided (%+v); want it withdrawn undecided", state.ResolvedApprovals[stale])
	}
	// Its prompt pane is killed and removed; the live card got one of its own.
	WaitFor(t, supStepTimeout, "the prompt panes to follow the cards", func() bool {
		panes := w.promptPanes(false)
		return len(panes) == 1 && strings.Contains(panes[0], cards[0]) && len(w.promptPanes(true)) == 1
	})
	if n := countContaining(w.prompts(), "dep-backlog"); n != 0 {
		t.Errorf("the harness heard about the backlog deploy %d times; want never", n)
	}
	p.terminate()
}

// promptPanes lists the hc shim's supervisor prompt terminals (live only, or
// all) as "<address> <prompt key>".
func (w *supWorld) promptPanes(liveOnly bool) []string {
	w.t.Helper()
	var st HcState
	w.ReadShimState("hc", &st)
	var out []string
	for _, term := range st.Terminals {
		key, ok := term.Labels[herdrcore.LabelPromptKey]
		if !ok || (liveOnly && !term.Alive) {
			continue
		}
		out = append(out, term.Address+" "+key)
	}
	return out
}

func runITSup06RenovateAndCloseout(t *testing.T, ctx context.Context) {
	pendingSHA, majorSHA, humanSHA := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	renovatePR := func(number int, title, head string) map[string]any {
		return map[string]any{
			"number": number, "title": title, "body": "", "headRefName": "renovate/" + title, "baseRefName": "main",
			"headRefOid": head, "author": map[string]any{"login": "app/renovate"}, "labels": []any{},
			"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "isDraft": false, "state": "OPEN",
			"url": "https://github.invalid/pr/" + title, "files": []any{map[string]any{"path": "package.json"}},
		}
	}
	human := renovatePR(13, "feat: a person's change", humanSHA)
	human["author"] = map[string]any{"login": "octocat"}
	gh := &GhState{
		PRs: []map[string]any{
			renovatePR(11, "chore(deps): update dependency left-pad to v1.3.1", pendingSHA),
			renovatePR(12, "chore(deps): update dependency express to v5 (major)", majorSHA),
			renovatePR(14, "chore(deps): update dependency lodash to v4.17.22", ""),
			human,
		},
		Runs: []GhRun{
			{DatabaseID: 2, WorkflowDatabaseID: 1, HeadSha: pendingSHA, Status: "in_progress"},
			{DatabaseID: 1, WorkflowDatabaseID: 1, HeadSha: majorSHA, Status: "completed", Conclusion: "success"},
		},
		Statuses: map[string]GhCombinedStatus{majorSHA: {State: "success", Statuses: []json.RawMessage{json.RawMessage(`{"context":"ci","state":"success"}`)}}},
	}
	epic := func(id string) BdBead {
		b := seedBead(id, "Research "+id, beads.StatusOpen)
		b.IssueType = "epic"
		return b
	}
	child := func(id, parent, status string) BdBead {
		b := seedBead(id, "Task "+id, status)
		b.Parent = parent
		return b
	}
	w := newSupWorld(t, ctx, &BdState{Beads: []BdBead{
		epic("rs-done"), child("rs-done.1", "rs-done", beads.StatusClosed),
		epic("rs-open"), child("rs-open.1", "rs-open", beads.StatusOpen),
	}}, gh)
	w.userConfig("[supervisor.renovate]\nenabled = true\n\n[supervisor.closeout]\nenabled = true\n")

	// Two finished-or-not research drains. rs-done's OpenSpec change exists
	// only in the local checkout: origin/main, which the flow fetches over
	// real git, no longer has it, so the change counts as archived.
	for _, d := range []struct{ epic, change string }{{"rs-done", "itest-archived"}, {"rs-open", "itest-open"}} {
		if res := w.Run(ctx, w.Repo, "env", "BEADS_ACTOR=research", bins.Lotan, "drain", "add", d.epic, "--note", "research:"+d.change); res.Code != 0 {
			t.Fatalf("drain add %s: exit %d %s %s", d.epic, res.Code, res.Stdout, res.Stderr)
		}
	}
	writeFile(t, filepath.Join(w.Repo, "openspec", "changes", "itest-archived", "proposal.md"), "# itest-archived\n", 0o644)
	w.Git("add", "-A")
	w.Git("commit", "--quiet", "-m", "docs: a local-only change")

	p := w.startSupervisor("sup-flows", w.Repo)
	ren := w.waitFlowRuns(supFlowTimeout, "renovate", 1)
	clo := w.waitFlowRuns(supStepTimeout, "closeout", 1)
	if ren.LastError != "" || clo.LastError != "" {
		t.Fatalf("flow errors: renovate %q, closeout %q; want clean runs", ren.LastError, clo.LastError)
	}

	// Renovate read checks per head commit through gh run list --commit and
	// the combined commit status — never statusCheckRollup — merged nothing,
	// and asked a person only about the green major update.
	calls := w.ghCalls()
	has := func(args ...string) bool {
		return slices.ContainsFunc(calls, func(c ShimCall) bool {
			return len(c.Args) >= len(args) && slices.Equal(c.Args[:len(args)], args)
		})
	}
	for _, want := range [][]string{
		{"run", "list", "--commit", pendingSHA},
		{"run", "list", "--commit", majorSHA},
		{"api", "repos/{owner}/{repo}/commits/" + majorSHA + "/status"},
	} {
		if !has(want...) {
			t.Errorf("gh calls lack %q:\n%v", want, calls)
		}
	}
	for _, c := range calls {
		argv := strings.Join(c.Args, " ")
		if strings.Contains(argv, "statusCheckRollup") || strings.HasPrefix(argv, "pr merge") || strings.Contains(argv, humanSHA) {
			t.Errorf("gh was asked %q; want no statusCheckRollup, no merge and no checks for a non-Renovate PR", argv)
		}
	}
	WaitFor(t, supStepTimeout, "the major-approval wake to reach the harness", func() bool {
		return countContaining(w.prompts(), "renovate-major-approval") > 0
	})
	prompts := w.prompts()
	if countContaining(prompts, "renovate-major-approval") != 1 || countContaining(prompts, "#11") != 0 || countContaining(prompts, "#14") != 0 {
		t.Errorf("the harness prompts %q; want one major-approval wake for #12 and nothing for the pending #11 or headless #14", prompts)
	}

	// Closeout closed the finished research epic whose change origin/main no
	// longer carries, and left the unfinished one alone.
	if st := w.bead("rs-done").Status; st != beads.StatusClosed {
		t.Errorf("rs-done status %q; want closed by the closeout flow", st)
	}
	if st := w.bead("rs-open").Status; st != beads.StatusOpen {
		t.Errorf("rs-open status %q; want it left open", st)
	}
	p.terminate()
}

// ---- IT-SUP-05 --------------------------------------------------------------

func TestITSup05VaultRenewerAndOIDCAlertsRedaction(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-05",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/supervisor/spec.md#Pure-Go Vault HTTP token renewal in `lotan supervisor run`",
			"openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor vault --json` projects non-secret Vault settings",
			"openspec/specs/lotan/cli/supervisor/spec.md#Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#OIDC token discovery, caching, proactive refresh, and HTTP 401 retry",
		},
		Invariant:      "resilience:alert-source-unavailable-escalation-and-recovery",
		RegressionBead: "lotan-q1ss",
	})
	w := newSupWorld(t, ctx, nil, nil)
	vault := w.StartVault("s.itest-vault-sentinel")
	oidc := w.StartOIDC("itest-oidc-client", "itest-oidc-secret-sentinel")
	tokenFile := filepath.Join(w.Root, "vault-token")
	writeFile(t, tokenFile, vault.Token+"\n", 0o600)
	w.Setenv("ITEST_OIDC_ID", oidc.ClientID)
	w.Setenv("ITEST_OIDC_SECRET", oidc.ClientSecret)
	w.userConfig(`[supervisor.vault]
enabled = true
address = "` + vault.URL + `"
token_file = "` + tokenFile + `"

[supervisor.alerts]
enabled = true

[supervisor.alerts.sources.zaphon]
enabled = true
provider = "custom"
transport = "http"
endpoint = "` + oidc.FeedURL + `"

[supervisor.alerts.sources.zaphon.oidc]
issuer = "` + oidc.URL + `"
client_id_env = "ITEST_OIDC_ID"
client_secret_env = "ITEST_OIDC_SECRET"
`)
	secrets := []string{vault.Token, oidc.ClientSecret, oidc.AccessToken}
	leaks := func(what, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s leaks the secret %q:\n%s", what, s, text)
			}
		}
	}

	// The read-only projections name the settings and the variables, never a
	// value.
	var vaultDoc struct {
		Address   string `json:"address"`
		TokenFile string `json:"token_file"`
	}
	res := w.lotan(w.Repo, "supervisor", "vault", "--json")
	decodeJSON(t, "supervisor vault --json", res.Stdout, &vaultDoc)
	if res.Code != 0 || vaultDoc.Address != vault.URL || vaultDoc.TokenFile != tokenFile {
		t.Errorf("supervisor vault --json: exit %d %+v; want address %s and token_file %s", res.Code, vaultDoc, vault.URL, tokenFile)
	}
	leaks("supervisor vault --json", res.Stdout+res.Stderr)
	for _, args := range [][]string{{"supervisor", "alerts", "--json"}, {"--json", "config"}} {
		res := w.lotan(w.Repo, args...)
		if res.Code != 0 || !strings.Contains(res.Stdout, `"client_secret_env": "ITEST_OIDC_SECRET"`) {
			t.Errorf("%s: exit %d; want the OIDC secret projected by its variable name\n%s\n%s", args, res.Code, res.Stdout, res.Stderr)
		}
		leaks(strings.Join(args, " "), res.Stdout+res.Stderr)
	}

	// The running supervisor renews the Vault token at once over the loopback
	// API and, at its first flow poll, mints an OIDC token and reads the
	// protected alerts feed with it — all quietly.
	p := w.startSupervisor("sup-secrets", w.Repo)
	WaitFor(t, supStepTimeout, "the Vault renewal", func() bool {
		lookups, renewals := vault.Counts()
		return lookups > 0 && renewals > 0
	})
	alerts := w.waitFlowRuns(supFlowTimeout, "alerts", 1)
	if alerts.LastError != "" {
		t.Errorf("alerts flow run failed: %s", alerts.LastError)
	}
	if tokens, reads := oidc.Counts(); tokens == 0 || reads == 0 {
		t.Errorf("OIDC minted %d tokens and served %d feed reads; want the flow to authenticate and read", tokens, reads)
	}
	prompts := w.prompts()
	if countContaining(prompts, "[vault]") != 0 {
		t.Errorf("a healthy Vault renewal woke the supervisor:\n%q", prompts)
	}
	p.terminate()
	leaks("the supervisor's log", p.Output())
	leaks("the harness prompts", strings.Join(prompts, "\n"))
	raw, err := os.ReadFile(w.statePath())
	if err != nil {
		t.Fatal(err)
	}
	leaks("runtime-state.json", string(raw))
	// Formerly IT-SUP-15 (invariant resilience:alert-source-unavailable-escalation-and-recovery,
	// regression bead lotan-nkxcs).
	t.Run("alert_source_unavailable", func(t *testing.T) {
		runITSup15AlertSourceUnavailableEscalationAndRecovery(t, ctx)
	})
}

// ---- IT-SUP-09 --------------------------------------------------------------

// hostRollbackStub is an installed `lotan` stand-in reporting version, logging
// its asset reconcile to log, and answering `verify --user` with verifyExit.
func hostRollbackStub(version, log string, verifyExit int) string {
	return fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n--version) echo %s ;;\nverify) exit %d ;;\nupdate) echo \"%s $*\" >> %q ;;\nesac\nexit 0\n",
		version, verifyExit, version, log)
}

// seedHostSnapshot writes one lotan.rollback.snapshot/v1 pre-upgrade snapshot
// of exe (at body, version) under home's XDG state dir, as `lotan update`
// captures it before swapping binaries, and returns its id.
func seedHostSnapshot(t testing.TB, home, id, version, exe, body string) string {
	t.Helper()
	dir := filepath.Join(home, ".local", "state", "lotan", "rollback", "snapshots", id)
	writeFile(t, filepath.Join(dir, update.Binary), body, 0o600)
	sum := sha256.Sum256([]byte(body))
	raw, err := json.Marshal(update.SnapshotManifest{
		Schema: update.SnapshotSchema, SnapshotID: id, Version: version, CreatedAt: time.Now().UTC().Format(time.RFC3339),
		ExePath: exe, ExeSHA256: hex.EncodeToString(sum[:]), ExePerm: 0o755, ReconcileRecords: []update.ReconcileBackup{},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "manifest.json"), string(raw), 0o600)
	return id
}

// TestITSup09DefectsPluginCLIAndHostRollback: the defects plugin, the operator
// `lotan defect` and `lotan rollback` commands and the host self-rollback,
// through the compiled lotan against a private HOME and a real lotan-server.
// [supervisor.defects] is honoured from the local layer and refused (exit 2)
// with [update] soak_seconds from the committed .agents/lotan.toml; `defect
// list|show --local` read the standalone defects.sqlite; `defect ingest`,
// `defect list` and `defect resume` and `rollback status --hub-repo` are hub
// API clients; and `rollback --host` refuses a tampered pre-upgrade snapshot,
// atomically restores a verified one (re-reconciling assets through the
// restored binary), and pins a failed_rollback hold when the restored binary
// fails its health check, until `rollback clear-hold --host`.
func TestITSup09DefectsPluginCLIAndHostRollback(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-09",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/release/spec.md#Operator defect inspection, ingest, retro, and breaker resume CLI",
			"openspec/specs/lotan/cli/release/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only [supervisor.defects] and [update] rollback/soak policy",
			"openspec/specs/lotan/cli/supervisor/spec.md#Unified read-only `lotan supervisor plugins [--json]` command",
			"openspec/specs/lotan/cli/supervisor/spec.md#Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Unified local-only built-in supervisor plugin tables",
		},
	})
	w := newSupWorld(t, ctx, nil, nil)
	secret := filepath.Join(w.Root, "sentry-secret")
	writeFile(t, secret, "itest-sentry-secret\n", 0o600)
	repos := forgeHubRepos(w.Env, StartDolt(t), w.Origin)
	supCfg := filepath.Join(w.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf("[flows.defects]\nenabled = true\n\n[defects.webhooks.sentry-prod]\nmapper = \"sentry\"\nsecret_file = %q\ntarget_repo = \"org/app\"\n", secret), 0o600)
	hub := w.StartServer("--repos-config", repos, "--supervisor-config", supCfg)
	waitHubRepo(t, hub)
	w.userConfig(`[server]
enabled = true
address = "` + hub.Addr + `"
token_file = "` + hub.TokenFile + `"
admin_token_file = "` + hub.TokenFile + `"

[supervisor.defects]
enabled = true
max_open_defects_per_repo = 3
`)
	lotanJSON := func(what string, v any, args ...string) {
		t.Helper()
		res := w.lotan(w.Repo, args...)
		if res.Code != 0 {
			t.Fatalf("lotan %s: exit %d\nstdout %s\nstderr %s", strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
		}
		decodeJSON(t, what, res.Stdout, v)
	}

	// ---- the defects plugin: local-only policy ----
	var plugins struct {
		Plugins []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"plugins"`
	}
	lotanJSON("supervisor plugins --json", &plugins, "supervisor", "plugins", "--json")
	if !slices.ContainsFunc(plugins.Plugins, func(p struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}) bool {
		return p.Name == "defects" && p.Enabled
	}) {
		t.Errorf("supervisor plugins %+v, want defects present and enabled", plugins.Plugins)
	}
	var policy struct {
		Schema         string `json:"schema"`
		Enabled        bool   `json:"enabled"`
		Store          string `json:"store"`
		MaxOpenDefects int    `json:"max_open_defects_per_repo"`
	}
	lotanJSON("supervisor defects --json", &policy, "supervisor", "defects", "--json")
	if policy.Schema != "lotan.supervisor.defects/v1" || !policy.Enabled || policy.MaxOpenDefects != 3 || policy.Store == "" {
		t.Fatalf("supervisor defects %+v, want the local [supervisor.defects] layer applied", policy)
	}
	committed := filepath.Join(w.Repo, ".agents", "lotan.toml")
	for key, body := range map[string]string{
		"supervisor.defects.enabled": "[supervisor.defects]\nenabled = true\n",
		"update.soak_seconds":        "[update]\nsoak_seconds = 60\n",
	} {
		writeFile(t, committed, body, 0o644)
		if res := w.lotan(w.Repo, "supervisor", "defects", "--json"); res.Code != 2 || !strings.Contains(res.Stderr, key) {
			t.Errorf("committed %s: exit %d, stderr %q; want exit 2 naming it", key, res.Code, res.Stderr)
		}
	}
	if err := os.Remove(committed); err != nil {
		t.Fatal(err)
	}

	// ---- `defect list|show --local`: the standalone defects store ----
	st, err := hubstore.OpenDefectsSQLite(ctx, policy.Store)
	if err != nil {
		t.Fatalf("open %s: %v", policy.Store, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var local struct {
		HubRepo string `json:"hub_repo"`
	}
	lotanJSON("defect list --local", &local, "defect", "list", "--local", "--json")
	now := time.Now().UTC()
	if _, err := st.UpsertDefect(ctx, hubstore.Defect{
		DefectID: "def-local-1", HubRepoID: local.HubRepo, Fingerprint: "0123456789abcdef", SourceKind: "qa-probe",
		Severity: "p1", Status: "open", Title: "cart total off by one", OccurrenceCount: 1,
		OriginEpic: "app-epic1", OriginConfidence: "confirmed", FirstSeenAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	var list struct {
		Schema  string `json:"schema"`
		Target  string `json:"target"`
		Defects []struct {
			DefectID string `json:"defect_id"`
			Title    string `json:"title"`
		} `json:"defects"`
	}
	lotanJSON("defect list --local", &list, "defect", "list", "--local", "--json")
	if list.Schema != "lotan.defect.cli/v1" || list.Target != "local" || len(list.Defects) != 1 || list.Defects[0].DefectID != "def-local-1" {
		t.Errorf("defect list --local %+v, want the seeded defect", list)
	}
	if res := w.lotan(w.Repo, "defect", "show", "--local", "def-local-1"); res.Code != 0 || !strings.Contains(res.Stdout, "cart total off by one") {
		t.Errorf("defect show --local: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}

	// ---- `defect` and `rollback --hub-repo` against the hub ----
	payload := filepath.Join(w.Root, "sentry.json")
	writeFile(t, payload, `{"action":"triggered","project":"web","data":{"event":{"event_id":"evt-1","level":"error","title":"TypeError: id","message":"boom for bob@example.com"}}}`, 0o600)
	var ingested struct {
		Schema   string `json:"schema"`
		Recorded int    `json:"recorded"`
	}
	lotanJSON("defect ingest", &ingested, "defect", "ingest", "--source", "sentry-prod", "--file", payload, "--json")
	if ingested.Schema != "lotan.defect.cli/v1" || ingested.Recorded != 1 {
		t.Errorf("defect ingest %+v, want one recorded event", ingested)
	}
	var hubList struct {
		Breaker *struct {
			StormPaused bool `json:"storm_paused"`
		} `json:"breaker"`
		Defects []struct {
			Title string `json:"title"`
		} `json:"defects"`
	}
	lotanJSON("defect list --hub-repo", &hubList, "defect", "list", "--hub-repo", "org/app", "--json")
	if hubList.Breaker == nil || len(hubList.Defects) != 1 || strings.Contains(hubList.Defects[0].Title, "bob@example.com") {
		t.Errorf("defect list --hub-repo %+v, want the hub's breaker state and the one redacted defect", hubList)
	}
	var resumed struct {
		Command string `json:"command"`
	}
	lotanJSON("defect resume", &resumed, "defect", "resume", "--hub-repo", "org/app", "--json")
	var hubHolds struct {
		Schema     string `json:"schema"`
		Target     string `json:"target"`
		DeployHold bool   `json:"deploy_hold"`
	}
	lotanJSON("rollback status --hub-repo", &hubHolds, "rollback", "status", "--hub-repo", "org/app", "--json")
	if resumed.Command != "resume" || hubHolds.Schema != "lotan.rollback/v1" || hubHolds.Target != "hub" || hubHolds.DeployHold {
		t.Errorf("defect resume %+v and rollback status --hub-repo %+v, want a resume and no deploy hold", resumed, hubHolds)
	}

	// ---- host self-rollback ----
	install := filepath.Join(w.Root, "opt", "lotan")
	reconcileLog := filepath.Join(w.Root, "reconcile.log")
	writeFile(t, install, hostRollbackStub("v1.5.0", reconcileLog, 1), 0o755) // the broken upgrade
	good := hostRollbackStub("v1.4.0", reconcileLog, 0)
	goodID := seedHostSnapshot(t, w.Home, "20260101T000000Z-v1.4.0", "v1.4.0", install, good)
	var snaps struct {
		Snapshots []struct {
			SnapshotID string `json:"snapshot_id"`
		} `json:"snapshots"`
	}
	lotanJSON("rollback list --host", &snaps, "rollback", "list", "--host", "--json")
	if len(snaps.Snapshots) != 1 || snaps.Snapshots[0].SnapshotID != goodID {
		t.Errorf("rollback list --host %+v, want the seeded snapshot", snaps)
	}
	// A tampered snapshot is refused before anything is swapped.
	snapExe := filepath.Join(w.Home, ".local", "state", "lotan", "rollback", "snapshots", goodID, update.Binary)
	writeFile(t, snapExe, good+"# tampered\n", 0o600)
	if res := w.lotan(w.Repo, "rollback", "apply", "--host", "--snapshot", goodID); res.Code != 1 || !strings.Contains(res.Stderr, "checksum") {
		t.Errorf("rollback apply of a tampered snapshot: exit %d, stderr %q; want exit 1 on the checksum", res.Code, res.Stderr)
	}
	if out, _ := os.ReadFile(install); !strings.Contains(string(out), "v1.5.0") {
		t.Fatalf("a refused rollback replaced the installed binary:\n%s", out)
	}
	writeFile(t, snapExe, good, 0o600)
	var applied struct {
		RolledBack  bool   `json:"rolled_back"`
		AssetsReset bool   `json:"assets_reset"`
		HealthOK    bool   `json:"health_ok"`
		Exe         string `json:"exe"`
	}
	lotanJSON("rollback apply --host", &applied, "rollback", "apply", "--host", "--snapshot", goodID, "--reason", "post-update healthcheck failed", "--json")
	if !applied.RolledBack || !applied.AssetsReset || !applied.HealthOK || applied.Exe != install {
		t.Errorf("rollback apply --host %+v, want a healthy restore of %s", applied, install)
	}
	if out, _ := os.ReadFile(install); string(out) != good {
		t.Errorf("installed binary after the restore:\n%s\nwant the snapshot's", out)
	}
	if out, _ := os.ReadFile(reconcileLog); !strings.Contains(string(out), "v1.4.0 update --assets-only") {
		t.Errorf("reconcile log %q, want the restored binary to reset the user assets", out)
	}
	// A restored binary that fails its health check pins failed_rollback.
	badID := seedHostSnapshot(t, w.Home, "20260102T000000Z-v1.3.0", "v1.3.0", install, hostRollbackStub("v1.3.0", reconcileLog, 1))
	if res := w.lotan(w.Repo, "rollback", "apply", "--host", "--snapshot", badID); res.Code != 1 {
		t.Errorf("rollback apply of an unhealthy snapshot: exit %d, want 1\n%s", res.Code, res.Stderr)
	}
	var status struct {
		Held bool `json:"held"`
		Hold *struct {
			FailedRollback bool   `json:"failed_rollback"`
			SnapshotID     string `json:"snapshot_id"`
		} `json:"hold"`
		Snapshots int `json:"snapshots"`
	}
	lotanJSON("rollback status --host", &status, "rollback", "status", "--host", "--json")
	if !status.Held || status.Hold == nil || !status.Hold.FailedRollback || status.Hold.SnapshotID != badID || status.Snapshots != 2 {
		t.Errorf("rollback status --host %+v, want a failed_rollback hold on %s", status, badID)
	}
	var cleared struct {
		Cleared bool `json:"cleared"`
	}
	lotanJSON("rollback clear-hold --host", &cleared, "rollback", "clear-hold", "--host", "--json")
	status.Held = true
	lotanJSON("rollback status --host", &status, "rollback", "status", "--host", "--json")
	if !cleared.Cleared || status.Held {
		t.Errorf("clear-hold %+v then status held=%v, want the hold removed", cleared, status.Held)
	}
}

// ---- IT-SUP-14 --------------------------------------------------------------

// escalationsOf is the escalations of st that match keep.
func escalationsOf(st supervisorrun.RuntimeState, keep func(supervisorrun.EscalationRecord) bool) []supervisorrun.EscalationRecord {
	var out []supervisorrun.EscalationRecord
	for _, e := range st.Escalations {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

// hubSupervisorCounts is the open and triaging escalation counts the Hub
// projects for supervisor id.
func hubSupervisorCounts(t testing.TB, s *Server, id string) (open, triaging int, found bool) {
	t.Helper()
	var list struct {
		Supervisors []struct {
			SupervisorID        string `json:"supervisorId"`
			OpenEscalations     int    `json:"openEscalations"`
			TriagingEscalations int    `json:"triagingEscalations"`
		} `json:"supervisors"`
	}
	hubGetJSON(t, s, "/api/v1/supervisors", &list)
	for _, sup := range list.Supervisors {
		if sup.SupervisorID == id {
			return sup.OpenEscalations, sup.TriagingEscalations, true
		}
	}
	return 0, 0, false
}

type hubEscalation struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	Disposition string `json:"disposition"`
	NeedsYou    bool   `json:"needsYou"`
}

func hubSupervisorEscalations(t testing.TB, s *Server, id string) ([]hubEscalation, bool) {
	t.Helper()
	code, body := hubRequest(t, s, http.MethodGet, "/api/v1/supervisors/"+id+"/runtime", "")
	if code != http.StatusOK {
		return nil, false
	}
	var rt struct {
		Escalations []hubEscalation `json:"escalations"`
	}
	if err := json.Unmarshal([]byte(body), &rt); err != nil {
		t.Fatalf("GET /api/v1/supervisors/%s/runtime: %v\n%s", id, err, body)
	}
	return rt.Escalations, true
}

// TestITSup14ThinTriageLifecycleAndMCP: a committed .agents/lotan.toml that
// sets a supervisor triage timeout or an MCP server stops `supervisor run`
// with exit 2. A thin (headless) `lotan supervisor run` connected to a
// lotan-server whose UnblockFlow reports two wedged epics (whose blocked
// needs-human children also emit parked-needs-human escalations) opens both
// epic-wedged escalations "triaging" (counted as triaging, never as open) and
// both parked-needs-human escalations open + needs_you.
// `supervisor triage extend` extends one exactly once, `escalation update
// --escalate` promotes the other to needs_decision, and a worker's `lotan
// ask` pushed by the Hub is triaged by the LLM (the agy shim), which escalates
// it into a needs_decision "reply" escalation without any prompt pane. The
// configured stdio MCP server reaches ACP session/new with its env_from value
// resolved, and when the harness crashes printing that value the supervisor
// logs its stderr redacted and fails the remaining triaging escalation open.
func TestITSup14ThinTriageLifecycleAndMCP(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-SUP-14",
		Boundary:  "supervisor",
		Invariant: "wiring:supervisor-llm-unblocker-judge-runtime",
	})
	w := newSupWorld(t, ctx, nil, nil)
	UpdateShimState(w.Env, "agy", func(st *AgyState) { st.EscalateTriage = bins.Lotan })

	// ---- committed-layer refusal ----
	committed := filepath.Join(w.Repo, ".agents", "lotan.toml")
	for key, body := range map[string]string{
		"triage_timeout_seconds": "[supervisor.runtime]\ntriage_timeout_seconds = 30\n",
		"mcp_servers":            "[[supervisor.runtime.mcp_servers]]\nname = \"grafana\"\ntype = \"stdio\"\ncommand = \"mcp-grafana\"\n",
	} {
		writeFile(t, committed, body, 0o644)
		if res := w.lotan(w.Repo, "supervisor", "run", "--id", "sup-refused"); res.Code != 2 || !strings.Contains(res.Stderr, key) {
			t.Errorf("supervisor run with a committed %s: exit %d, stderr %q; want exit 2 naming it", key, res.Code, res.Stderr)
		}
	}
	if err := os.Remove(committed); err != nil {
		t.Fatal(err)
	}

	// ---- the hub and its UnblockFlow ----
	const epicA, epicB = "app-wa", "app-wb"
	dolt := StartDolt(t,
		DoltIssue{ID: epicA, Title: "Ship the gadget", IssueType: "epic"},
		DoltIssue{ID: epicA + ".1", Title: "Rack the gadget", Parent: epicA, Status: "blocked", Labels: []string{"needs-human"}},
		DoltIssue{ID: epicB, Title: "Ship the widget", IssueType: "epic"},
		DoltIssue{ID: epicB + ".1", Title: "Rack the widget", Parent: epicB, Status: "blocked", Labels: []string{"needs-human"}},
	)
	repos := hubReposConfig(w.Env, dolt)
	first := w.StartServer("--repos-config", repos)
	waitHubRepo(t, first)
	for _, epic := range []string{epicA, epicB} {
		if code, body := hubCall(t, first, http.MethodPost, hubRepoPath+"/drains", first.Token, map[string]string{"beadId": epic}); code != http.StatusCreated {
			t.Fatalf("POST drains %s = %d %s, want 201", epic, code, body)
		}
	}
	first.Stop()
	supCfg := filepath.Join(w.Root, "supervisor.toml")
	writeFile(t, supCfg, "[flows.unblock]\nenabled = true\n", 0o600)
	s := w.StartServer("--repos-config", repos, "--supervisor-config", supCfg)

	// ---- the thin supervisor ----
	const mcpSecret = "itest-grafana-secret-value-42"
	w.Setenv("HOST_GRAFANA_TOKEN", mcpSecret)
	w.userConfig(`[server]
enabled = true
address = "` + s.Addr + `"
token_file = "` + s.TokenFile + `"
admin_token_file = "` + s.TokenFile + `"

[supervisor.runtime]
triage_timeout_seconds = 3600
question_triage_timeout_seconds = 3600

[[supervisor.runtime.mcp_servers]]
name = "grafana"
type = "stdio"
command = "mcp-grafana"
args = ["--read-only"]
env_from = { GRAFANA_TOKEN = "HOST_GRAFANA_TOKEN" }
`)
	const id = "sup-thin"
	p := w.startSupervisor(id, w.Repo)

	wedged := func(e supervisorrun.EscalationRecord) bool { return e.Kind == "epic-wedged" }
	st := w.waitState(supStepTimeout, "both epic-wedged wakes to open triaging escalations, delivered", func(s supervisorrun.RuntimeState) bool {
		es := escalationsOf(s, wedged)
		return len(es) == 2 && !slices.ContainsFunc(es, func(e supervisorrun.EscalationRecord) bool {
			return !e.IsTriaging() || e.TriageDeliveredAt.IsZero()
		})
	})
	es := escalationsOf(st, wedged)
	slices.SortFunc(es, func(a, b supervisorrun.EscalationRecord) int { return strings.Compare(a.Target, b.Target) })
	if es[0].Target != epicA || es[1].Target != epicB {
		t.Fatalf("triaging escalations target %s and %s, want %s and %s", es[0].Target, es[1].Target, epicA, epicB)
	}
	extendID, escalateID := es[0].ID, es[1].ID
	parked := func(e supervisorrun.EscalationRecord) bool { return e.Kind == "parked-needs-human" }
	st = w.waitState(supStepTimeout, "both parked-needs-human wakes to open needs_decision escalations", func(s supervisorrun.RuntimeState) bool {
		ps := escalationsOf(s, parked)
		return len(ps) == 2 && !slices.ContainsFunc(ps, func(e supervisorrun.EscalationRecord) bool {
			return !e.NeedsDecision()
		})
	})
	ps := escalationsOf(st, parked)
	slices.SortFunc(ps, func(a, b supervisorrun.EscalationRecord) int { return strings.Compare(a.Target, b.Target) })
	if ps[0].Target != epicA+".1" || ps[1].Target != epicB+".1" {
		t.Fatalf("parked-needs-human escalations target %s and %s, want %s and %s", ps[0].Target, ps[1].Target, epicA+".1", epicB+".1")
	}
	WaitFor(t, hubserver.EscalationCheckGrace+supStepTimeout, "the hub to count 2 triaging epic-wedged and 2 open needs_you parked-needs-human escalations", func() bool {
		open, triaging, ok := hubSupervisorCounts(t, s, id)
		if !ok || open != 2 || triaging != 2 {
			return false
		}
		hubEscs, ok := hubSupervisorEscalations(t, s, id)
		if !ok {
			return false
		}
		var wedgedTriaging, wedgedOpen, parkedNeedsYou int
		for _, e := range hubEscs {
			switch e.Kind {
			case "epic-wedged":
				switch e.Disposition {
				case "triaging":
					wedgedTriaging++
				case "", "needs_decision":
					wedgedOpen++
				}
			case "parked-needs-human":
				if (e.Disposition == "" || e.Disposition == "needs_decision") && e.NeedsYou {
					parkedNeedsYou++
				}
			}
		}
		return wedgedTriaging == 2 && wedgedOpen == 0 && parkedNeedsYou == 2
	})
	res := w.lotan(w.Repo, "supervisor", "escalation", "list", "--disposition", "triaging", "--json")
	if res.Code != 0 || !strings.Contains(res.Stdout, extendID) || !strings.Contains(res.Stdout, escalateID) {
		t.Errorf("escalation list --disposition triaging: exit %d\n%s%s\nwant both triaging escalations", res.Code, res.Stdout, res.Stderr)
	}

	// The configured MCP server reached session/new, its env_from resolved.
	var agy AgyState
	w.ReadShimState("agy", &agy)
	i := slices.IndexFunc(agy.Commands, func(c AgyCommand) bool { return c.Method == "session/new" })
	if i < 0 {
		t.Fatal("the agy shim saw no session/new")
	}
	var servers []struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Env     []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env"`
	}
	if err := json.Unmarshal(agy.Commands[i].MCPServers, &servers); err != nil || len(servers) != 1 || servers[0].Name != "grafana" ||
		servers[0].Command != "mcp-grafana" || !slices.Equal(servers[0].Args, []string{"--read-only"}) || len(servers[0].Env) != 1 ||
		servers[0].Env[0].Name != "GRAFANA_TOKEN" || servers[0].Env[0].Value != mcpSecret {
		t.Fatalf("session/new mcpServers = %s (%v); want the grafana stdio server with GRAFANA_TOKEN resolved from the host", agy.Commands[i].MCPServers, err)
	}

	// ---- triage extend: once, then refused ----
	res = w.lotan(w.Repo, "supervisor", "triage", "extend", "--json", extendID)
	var ext struct {
		Schema     string    `json:"schema"`
		Target     string    `json:"target"`
		DeadlineAt time.Time `json:"deadline_at"`
		Extended   bool      `json:"triage_extended"`
	}
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &ext) != nil || ext.Schema != "lotan.supervisor.triage/v1" ||
		ext.Target != "escalation" || !ext.Extended || !ext.DeadlineAt.After(es[0].TriageDeadlineAt) {
		t.Fatalf("triage extend %s: exit %d\n%s%s\nwant the escalation's deadline moved past %s", extendID, res.Code, res.Stdout, res.Stderr, es[0].TriageDeadlineAt)
	}
	if res := w.lotan(w.Repo, "supervisor", "triage", "extend", extendID); res.Code != 1 {
		t.Errorf("a second triage extend %s: exit %d\n%s%s\nwant exit 1", extendID, res.Code, res.Stdout, res.Stderr)
	}
	for _, e := range w.state().Escalations {
		if e.ID == extendID && (!e.TriageExtended || !e.TriageDeadlineAt.Equal(ext.DeadlineAt)) {
			t.Errorf("after the refused second extend %s holds deadline %s extended %v, want %s extended", extendID, e.TriageDeadlineAt, e.TriageExtended, ext.DeadlineAt)
		}
	}

	// ---- escalation update --escalate promotes a genuine human gate ----
	if res := w.lotan(w.Repo, "supervisor", "escalation", "update", "--escalate", "--diagnosis", "the rack needs hands", escalateID); res.Code != 0 {
		t.Fatalf("escalation update --escalate %s: exit %d\n%s%s", escalateID, res.Code, res.Stdout, res.Stderr)
	}
	WaitFor(t, supStepTimeout, "the hub to count 3 open (1 epic-wedged + 2 parked-needs-human) and 1 triaging escalation", func() bool {
		open, triaging, ok := hubSupervisorCounts(t, s, id)
		return ok && open == 3 && triaging == 1
	})

	// ---- a Hub-pushed worker question, triaged headless ----
	e2 := NewEnv(t)
	const question = "Was the vault secret for rffmpeg seeded?"
	startHubConductor(t, e2, s, func(string) {
		e2.Start("lotan ask", e2.Repo, bins.Lotan, "ask", "--run", hubRun, "--question", question, "--timeout", "60")
		WaitForSubprocess(t, hubWait, "lotan ask to journal its question", func() bool {
			return strings.Contains(e2.Lotan(ctx, "--json", "status").Stdout, "rffmpeg seeded")
		})
	})
	st = w.waitState(supStepTimeout, "the LLM-escalated question to open a needs_decision reply escalation", func(s supervisorrun.RuntimeState) bool {
		return len(escalationsOf(s, func(e supervisorrun.EscalationRecord) bool { return e.Flow == "question" })) == 1
	})
	q := escalationsOf(st, func(e supervisorrun.EscalationRecord) bool { return e.Flow == "question" })[0]
	if !q.NeedsDecision() || q.SuggestedAction != "reply" || q.Target == "" || q.RunID != hubRun {
		t.Errorf("question escalation %+v, want needs_decision, action reply, targeting the question of run %s", q, hubRun)
	}
	if n := countContaining(w.prompts(), "lotan.supervisor.question/v1"); n != 1 {
		t.Errorf("%d question triage wakes reached the harness, want 1", n)
	}
	if _, err := os.Stat(supervisorrun.PromptFileDir(w.Home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a headless supervisor created its prompt pane directory (stat: %v)", err)
	}

	// ---- the harness crashes: stderr redacted, triage fails open ----
	UpdateShimState(w.Env, "agy", func(st *AgyState) { st.CrashOn = "itest-crash-now" })
	if code, body := hubRequest(t, s, http.MethodPost, "/api/v1/supervisors/"+id+"/messages", `{"text":"itest-crash-now"}`); code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("POST supervisor message = %d %s", code, body)
	}
	w.waitState(supStepTimeout, "the extended triaging escalation to fail open when the harness dies", func(s supervisorrun.RuntimeState) bool {
		return len(escalationsOf(s, func(e supervisorrun.EscalationRecord) bool { return e.ID == extendID && e.NeedsDecision() })) == 1
	})
	WaitFor(t, supStepTimeout, "the supervisor to log the harness exit", func() bool {
		return strings.Contains(p.Output(), "mcp env GRAFANA_TOKEN=")
	})
	if out := p.Output(); strings.Contains(out, mcpSecret) || !strings.Contains(out, "GRAFANA_TOKEN=[REDACTED]") {
		t.Errorf("supervisor output after the harness crash leaks or misses the redacted MCP env value:\n%s", out)
	}
	WaitFor(t, supStepTimeout, "the hub to count every escalation open", func() bool {
		open, triaging, ok := hubSupervisorCounts(t, s, id)
		return ok && open == 5 && triaging == 0
	})
	p.terminate()
}

// ---- IT-SUP-12 (folded into IT-SUP-02) --------------------------------------

// TestITSup12BlanketDeployAuthSupervisorDeploys: a lotan-server hosting a
// trusted deploy adapter that requires approval, over the Dolt double. A
// supervisor's POST /deploy needs a person's approval until a human admin
// grants the repository a blanket deploy authorization; then it deploys with
// no approval card decided, the grant is attested on the deploy bead
// (decided_by "blanket" with its grant id) and audited. The grant is read live:
// revoking it stops the next deploy, and an operator's explicit rejection of
// the deploy's card is never overridden by it. deploy_hold beats the grant on
// that route too and in the server-hosted deploy flow, which leaves a drained
// deploy bead's card pending while the hold stands and, once it clears, settles
// the card under the grant, runs the adapter and closes the bead with no
// operator decision.
func runITSup12BlanketDeployAuthSupervisorDeploys(t *testing.T) {
	e := NewEnv(t)
	const routeBead, flowBead = "app-route", "app-flow"
	dolt := StartDolt(t,
		DoltIssue{ID: routeBead, Title: "Deploy the api", Labels: []string{"deploy"}},
		DoltIssue{ID: flowBead, Title: "Deploy the web", Labels: []string{"deploy"}},
	)
	// The trusted adapter logs one line per run.
	deployLog := filepath.Join(e.Root, "deploy.log")
	deployScript := filepath.Join(e.Root, "deploy-adapter")
	writeFile(t, deployScript, "#!/bin/sh\nprintf 'deployed\\n' >> \"$1\"\n", 0o700)
	runs := func() int {
		out, _ := os.ReadFile(deployLog)
		return strings.Count(string(out), "deployed\n")
	}
	supervisorConfig := func(flows bool) string {
		path := filepath.Join(e.Root, "supervisor.toml")
		body := fmt.Sprintf("[deploy]\ndefault_adapter = \"marker\"\n\n[deploy.adapters.marker]\ncommand = [%q, %q]\ntimeout = \"30s\"\nrequire_approval = true\n", deployScript, deployLog)
		if flows {
			body = "[flows.deploy]\nenabled = true\n\n" + body
		}
		writeFile(t, path, body, 0o600)
		return path
	}
	repos := forgeHubRepos(e, dolt, e.Origin)
	// The hub deploys only commits that are on the default branch.
	mainSHA := e.Git("--git-dir", e.Origin, "rev-parse", "main")

	// ---- the deploy route ----
	s := e.StartServer("--repos-config", repos, "--supervisor-config", supervisorConfig(false))
	waitHubRepo(t, s)
	supToken := mintToken(t, s, "sup-deploy", "supervisor", hubRepoName)
	type deployReply struct {
		Error      string `json:"error"`
		ApprovalID string `json:"approvalId"`
	}
	deploy := func(bead string) (int, deployReply) {
		t.Helper()
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", supToken, map[string]any{"adapter": "marker", "beadId": bead, "deploySha": mainSHA})
		var out deployReply
		_ = json.Unmarshal(body, &out)
		return code, out
	}
	setGrant := func(body map[string]any) hubDeployAuthView {
		t.Helper()
		code, view := hubDeployAuthCall(t, s, http.MethodPut, s.Token, body)
		if code != http.StatusOK || !view.Effective || view.Grant == nil {
			t.Fatalf("PUT deploy-auth %v = %d %+v, want an effective grant", body, code, view)
		}
		return view
	}
	revoke := func() {
		t.Helper()
		if code, view := hubDeployAuthCall(t, s, http.MethodDelete, s.Token, map[string]any{"note": "freeze"}); code != http.StatusOK || view.Active {
			t.Fatalf("DELETE deploy-auth = %d %+v, want a revoked grant", code, view)
		}
	}

	deployCard := func(id string) (card struct{ ApprovalID, Status, DecidedBy, DecisionNote string }) {
		t.Helper()
		var out struct {
			Approvals []struct {
				ApprovalID   string `json:"approvalId"`
				Status       string `json:"status"`
				DecidedBy    string `json:"decidedBy"`
				DecisionNote string `json:"decisionNote"`
			} `json:"approvals"`
		}
		hubGetJSON(t, s, "/api/v1/approvals?kind=deploy", &out)
		for _, a := range out.Approvals {
			if a.ApprovalID == id {
				return struct{ ApprovalID, Status, DecidedBy, DecisionNote string }(a)
			}
		}
		return card
	}

	// No grant: a person must approve, and the refusal opens the card.
	code, refused := deploy(routeBead)
	if code != http.StatusConflict || refused.Error != "approval-required" || refused.ApprovalID == "" || runs() != 0 {
		t.Fatalf("deploy without a grant = %d %+v after %d runs, want 409 approval-required with a card and no run", code, refused, runs())
	}
	// With a blanket grant the same deploy runs, undecided card and all.
	grant := setGrant(map[string]any{"duration": "1h", "note": "ship the week"})
	if code, out := deploy(routeBead); code != http.StatusOK || runs() != 1 {
		t.Fatalf("deploy under the grant = %d %+v after %d runs, want 200 and one run", code, out, runs())
	}
	if card := deployCard(refused.ApprovalID); card.Status != "pending" {
		t.Errorf("the deploy card is %+v after a blanket deploy, want it still pending (no person decided)", card)
	}
	var attested map[string]struct {
		DecidedBy string                  `json:"decided_by"`
		GrantID   string                  `json:"grant_id"`
		GrantedBy string                  `json:"granted_by"`
		Scope     struct{ Commit string } `json:"scope"`
	}
	bead, _ := dolt.Issue(routeBead)
	if err := json.Unmarshal([]byte(bead.Metadata), &attested); err != nil ||
		attested["supervisor_deploy_approval"].DecidedBy != "blanket" || attested["supervisor_deploy_approval"].GrantID != grant.Grant.GrantID ||
		attested["supervisor_deploy_approval"].GrantedBy == "" || attested["supervisor_deploy_approval"].Scope.Commit != mainSHA {
		t.Errorf("%s metadata %q (%v), want the blanket grant %s attested at the deployed commit", routeBead, bead.Metadata, err, grant.Grant.GrantID)
	}
	blanketRun := func(target string) bool {
		for _, row := range gateAudit(t, s, "deploy.exec") {
			if row.Target == target && row.Outcome == "ok" && strings.Contains(string(row.Detail), `"decidedBy":"blanket"`) {
				return true
			}
		}
		return false
	}
	if !blanketRun(routeBead) {
		t.Errorf("deploy.exec audit %+v, want an ok row for %s naming decidedBy blanket", gateAudit(t, s, "deploy.exec"), routeBead)
	}

	// The grant is read live: revoked, the next deploy needs a person again.
	revoke()
	if code, out := deploy(routeBead); code != http.StatusConflict || out.Error != "approval-required" || runs() != 1 {
		t.Errorf("deploy after the revocation = %d %+v after %d runs, want 409 approval-required and no new run", code, out, runs())
	}
	// An explicit rejection is never overridden by a blanket grant.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+refused.ApprovalID+"/decide", s.Token, map[string]string{"decision": "reject", "note": "not this one"}); code != http.StatusOK {
		t.Fatalf("POST approvals/%s/decide reject = %d %s, want 200", refused.ApprovalID, code, body)
	}
	setGrant(map[string]any{"noExpiry": true})
	if code, out := deploy(routeBead); code != http.StatusConflict || runs() != 1 {
		t.Errorf("deploy of a rejected card under a grant = %d %+v after %d runs, want 409 and no new run", code, out, runs())
	}
	// deploy_hold beats the grant (the adapter-level deploy has no rejected card).
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]any{"deployHold": true, "reason": "incident"}); code != http.StatusOK {
		t.Fatalf("POST release-train/holds = %d %s, want 200", code, body)
	}
	if code, out := deploy(""); code != http.StatusConflict || out.Error != "deploy-hold" || runs() != 1 {
		t.Errorf("deploy under deploy_hold and a grant = %d %+v after %d runs, want 409 deploy-hold and no new run", code, out, runs())
	}
	if _, view := hubDeployAuthCall(t, s, http.MethodGet, s.Token, nil); !view.Active || view.Effective || !view.DeployHold {
		t.Errorf("deploy-auth under a hold = %+v, want the grant active but not effective", view)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/drains", s.Token, &hubpb.HubDrainAddRequest{BeadId: flowBead}); code != http.StatusCreated {
		t.Fatalf("POST drains %s = %d %s, want 201", flowBead, code, body)
	}
	s.Stop()
	// The person's rejection above holds mainSHA back from every blanket
	// deploy, the hosted flow's included (another bead's rejected card of the
	// same adapter and commit), so the flow's deploy is of a newer commit.
	e.Git("commit", "--quiet", "--allow-empty", "-m", "chore: the web release")
	e.Git("push", "--quiet", "origin", "main")
	flowSHA := e.Git("--git-dir", e.Origin, "rev-parse", "main")

	// ---- the server-hosted deploy flow ----
	// Started under the hold, its first tick cards the drained deploy bead and
	// leaves it pending whatever the grant says.
	s = e.StartServer("--repos-config", repos, "--supervisor-config", supervisorConfig(true))
	var flowCard struct {
		ApprovalID, Status, DecidedBy string
	}
	WaitFor(t, hubWait, "DeployFlow to publish the card of "+flowBead, func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/approvals?kind=deploy", s.Token, nil)
		var out struct {
			Approvals []struct {
				ApprovalID string `json:"approvalId"`
				Status     string `json:"status"`
				DecidedBy  string `json:"decidedBy"`
			} `json:"approvals"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
			return false
		}
		for _, a := range out.Approvals {
			if strings.HasPrefix(a.ApprovalID, "deploy-"+flowBead+"-") {
				flowCard.ApprovalID, flowCard.Status, flowCard.DecidedBy = a.ApprovalID, a.Status, a.DecidedBy
				return true
			}
		}
		return false
	})
	if flowCard.Status != "pending" || runs() != 1 {
		t.Fatalf("flow card %+v after %d runs under deploy_hold, want pending and no new run", flowCard, runs())
	}
	if is, _ := dolt.Issue(flowBead); is.Status == "closed" {
		t.Fatalf("%s closed under deploy_hold", flowBead)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/release-train/holds", s.Token, map[string]any{"deployHold": false, "reason": "all clear"}); code != http.StatusOK {
		t.Fatalf("clearing deploy_hold = %d %s, want 200", code, body)
	}
	s.Stop()

	// The next start settles the pending card under the grant: no person
	// decides it, the server runs the adapter and closes the bead.
	s = e.StartServer("--repos-config", repos, "--supervisor-config", supervisorConfig(true))
	WaitFor(t, hubWait, "the blanket-authorized deploy to close "+flowBead, func() bool {
		is, _ := dolt.Issue(flowBead)
		return is.Status == "closed"
	})
	if runs() != 2 {
		t.Errorf("deploy adapter ran %d times, want 2 (the route's and the flow's)", runs())
	}
	if settled := deployCard(flowCard.ApprovalID); settled.Status != "approved" || !strings.Contains(settled.DecisionNote, "blanket deploy authorization") {
		t.Errorf("flow card %s = %+v, want approved under the blanket deploy authorization", flowCard.ApprovalID, settled)
	}
	if !slices.ContainsFunc(dolt.Comments(), func(c string) bool {
		return strings.HasPrefix(c, flowBead+": supervisor deploy approval:") && strings.Contains(c, "decided_by=blanket") && strings.Contains(c, "grant_id=")
	}) {
		t.Errorf("Dolt comments %v, want the blanket grant attested on %s", dolt.Comments(), flowBead)
	}
	if !blanketRun(flowBead) {
		t.Errorf("deploy.exec audit %+v, want an ok row for %s naming decidedBy blanket", gateAudit(t, s, "deploy.exec"), flowBead)
	}
	flowIssue, _ := dolt.Issue(flowBead)
	attested = nil
	if err := json.Unmarshal([]byte(flowIssue.Metadata), &attested); err != nil ||
		attested["supervisor_deploy_approval"].DecidedBy != "blanket" || attested["supervisor_deploy_approval"].Scope.Commit != flowSHA {
		t.Errorf("%s metadata %q (%v), want the blanket grant attested at %s, the commit no rejected card holds", flowBead, flowIssue.Metadata, err, flowSHA)
	}
}

func runITSup15AlertSourceUnavailableEscalationAndRecovery(t *testing.T, ctx context.Context) {
	w := newSupWorld(t, ctx, nil, nil)
	outsideDir := t.TempDir()
	const supID = "sup-alerts-unavail"

	listEscalations := func() []supervisorrun.EscalationRecord {
		t.Helper()
		res := w.lotan(outsideDir, "supervisor", "escalation", "list", "--json")
		if res.Code != 0 {
			t.Fatalf("supervisor escalation list: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
		}
		var doc struct {
			Escalations []supervisorrun.EscalationRecord `json:"escalations"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("parse escalation list %q: %v", res.Stdout, err)
		}
		return doc.Escalations
	}

	// ---- Phase 1: missing MCP server + no target_repo/channel_repos ----
	brokenCfg := `[supervisor.runtime]
harness = "agy"

[supervisor.alerts]
enabled = true
poll_interval_seconds = 60

[supervisor.alerts.sources.zaphon-alerts]
enabled = true
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts*"]
`
	w.userConfig(brokenCfg)

	// Startup no longer raises mcp-server-missing from configuration alone
	// (agy may provide the server itself): only the flow's no-target-repo
	// escalation appears, and the LLM's record after a failed poll adds the
	// second, as sev1.
	p := w.startSupervisor(supID, outsideDir)
	WaitFor(t, supFlowTimeout, "flow no-target-repo escalation", func() bool {
		for _, r := range listEscalations() {
			if r.Flow == "alerts" && r.Kind == "alert-source-unavailable" && r.Target == "zaphon-alerts|no-target-repo" {
				return true
			}
		}
		return false
	})
	if recs := listEscalations(); len(recs) != 1 {
		t.Fatalf("after first run: escalations = %+v, want only no-target-repo (no startup mcp-server-missing)", recs)
	}
	// The skill's LLM record command: mcp-server-missing (its poll failed) is
	// created once as sev1; no-target-repo deduplicates with the flow's.
	for _, tc := range []struct {
		target      string
		summary     string
		wantCreated bool
	}{
		{"zaphon-alerts|mcp-server-missing", "LLM observed missing MCP server zaphon", true},
		{"zaphon-alerts|mcp-server-missing", "LLM observed missing MCP server zaphon again", false},
		{"zaphon-alerts|no-target-repo", "LLM observed missing target repo for zaphon-alerts", false},
	} {
		res := w.lotan(outsideDir, "supervisor", "escalation", "record",
			"--flow", "alerts",
			"--kind", "alert-source-unavailable",
			"--target", tc.target,
			"--summary", tc.summary,
			"--json")
		if res.Code != 0 {
			t.Fatalf("LLM escalation record (%s): exit %d\n%s%s", tc.target, res.Code, res.Stdout, res.Stderr)
		}
		var d struct {
			Created    bool                           `json:"created"`
			Escalation supervisorrun.EscalationRecord `json:"escalation"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &d); err != nil {
			t.Fatalf("parse LLM escalation record %q: %v", res.Stdout, err)
		}
		if d.Created != tc.wantCreated {
			t.Fatalf("LLM escalation record (%s) created = %v, want %v: %s", tc.target, d.Created, tc.wantCreated, res.Stdout)
		}
		if strings.HasSuffix(tc.target, "|mcp-server-missing") && d.Escalation.Severity != "sev1" {
			t.Fatalf("unreadable alerts escalation severity = %q, want sev1: %s", d.Escalation.Severity, res.Stdout)
		}
	}
	if recs := listEscalations(); len(recs) != 2 {
		t.Fatalf("after LLM records: escalations = %+v, want still exactly 2", recs)
	}
	stBeforeRestart, err := w.loadState()
	if err != nil {
		t.Fatalf("load state before restart: %v", err)
	}
	runsBeforeRestart := stBeforeRestart.Flows["alerts"].Runs
	p.terminate()

	// Restarting with the same broken config must keep exactly 1 open
	// escalation per source+reason (zero duplicates).
	p = w.startSupervisor(supID, outsideDir)
	w.waitState(supFlowTimeout, "alerts flow tick after restart", func(s supervisorrun.RuntimeState) bool {
		return s.Flows["alerts"].Runs > runsBeforeRestart
	})
	if recs := listEscalations(); len(recs) != 2 {
		t.Fatalf("after restart with broken config: escalations = %+v, want still exactly 2", recs)
	}
	p.terminate()

	// ---- Phase 2: recovery auto-resolves both escalations ----
	fixedCfg := fmt.Sprintf(`[supervisor.runtime]
harness = "agy"

[[supervisor.runtime.mcp_servers]]
name = "zaphon"
type = "stdio"
command = "mcp-zaphon"

[supervisor.alerts]
enabled = true
poll_interval_seconds = 60

[supervisor.alerts.sources.zaphon-alerts]
enabled = true
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts*"]
target_repo = %q
`, w.Repo)
	w.userConfig(fixedCfg)

	p = w.startSupervisor(supID, outsideDir)
	WaitFor(t, supFlowTimeout, "both alert-source-unavailable escalations to auto-resolve on recovery", func() bool {
		return len(listEscalations()) == 0
	})
	p.terminate()
}

// ---- IT-SUP-11 (folded into IT-SUP-08) --------------------------------------

// TestITSup11ReleasePipelineCLIGoldenSuiteAndConfig exercises the release
// pipeline CLI, two-tier Golden Bug-Bead Regression Suite, and configuration
// trust boundaries through the compiled lotan binary:
//  1. legacy `lotan release --run <id>` teardown coexists with `lotan release
//     plan|golden`;
//  2. committable data-only `[release.pipeline]` in `.agents/lifecycle.toml`
//     resolves cleanly in `lotan release plan --local --json`, while an
//     out-of-range cap (`deterministic_timeout_minutes = 30`) fails closed;
//  3. local-only `[release_pipeline]` in committed `.agents/lotan.toml` is
//     refused with exit 2;
//  4. `lotan release golden scaffold|validate|run|graduate` validates
//     `.agents/benchmarks/release-regression/`, executes Tier A deterministic
//     replays offline with zero model calls against the compiled RC binary
//     (passing and failing closed), graduates a task (and `lotan bench
//     validate` rejects graduated tasks missing `graduated_test`), and
//     refuses `--tier agentic` with exit 2 without `--approve-model-run`.
func runITSup11ReleasePipelineCLIGoldenSuiteAndConfig(t *testing.T, ctx context.Context) {
	p := 1
	w := newSupWorld(t, ctx, &BdState{
		Actor: "itest",
		Beads: []BdBead{{
			Record:   beads.Record{ID: "app-rel-1", Title: "Legacy release run", Status: beads.StatusInProgress, IssueType: "task", Priority: &p},
			Assignee: "itest",
		}},
	}, nil)

	// 1. Legacy `lotan release --run` teardown coexists with release pipeline sub-verbs.
	var cfgDoc struct {
		StateDir string `json:"state_dir"`
	}
	res := w.lotan(w.Repo, "--json", "config")
	if res.Code != 0 {
		t.Fatalf("lotan config --json: exit %d\nstderr: %s", res.Code, res.Stderr)
	}
	decodeJSON(t, "lotan config --json", res.Stdout, &cfgDoc)
	writeFile(t, filepath.Join(cfgDoc.StateDir, "runs", "app-rel-1", "journal.jsonl"),
		`{"seq":1,"ts":"2026-12-22T00:00:00Z","run":"app-rel-1","event":"run.claimed","actor":"scheduler","data":{"bead":"app-rel-1","branch":"main"}}`+"\n", 0o600)
	if res := w.lotan(w.Repo, "release", "--run", "app-rel-1", "--keep-bead", "--reason", "legacy teardown"); res.Code != 0 ||
		!strings.Contains(res.Stdout, "released app-rel-1: legacy teardown") {
		t.Fatalf("legacy lotan release --run: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}

	// 2. Committable data-only [release.pipeline] lifecycle table: valid layering + fail-closed validation.
	lifecyclePath := filepath.Join(w.Repo, ".agents", "lifecycle.toml")
	validLifecycle := `[release.pipeline]
archetype = "versioned-artifact"
deterministic_timeout_minutes = 20
agentic_timeout_minutes = 15
max_rc_cycles = 2
staging_required_for = ["solo", "migration", "ui"]
golden_dataset_dir = ".agents/benchmarks/release-regression"
tier_a_timeout_minutes = 5
tier_b_max_tasks = 6
tier_b_max_cost_usd = 5.0

[release.pipeline.risk_paths]
solo_prefixes = ["internal/hubstore/migrations.go", "proto/"]
solo_tokens = ["auth", "vault"]
migration_files = ["internal/hubstore/migrations.go"]
proto_files = ["proto/lotan/hub/v1/hub.proto"]
`
	writeFile(t, lifecyclePath, validLifecycle, 0o644)

	// Make a feature commit touching migrations.go so `lotan release plan --local --json` scores solo.
	w.Git("checkout", "--quiet", "-b", "feat/mig")
	writeFile(t, filepath.Join(w.Repo, "internal", "hubstore", "migrations.go"), "package hubstore\nvar migrations = []migration{{version: 1}, {version: 2}}\n", 0o644)
	w.Git("add", ".")
	w.Git("commit", "--quiet", "-m", "feat: add migration v2")

	var planDoc struct {
		Schema string `json:"schema"`
		Mode   string `json:"mode"`
		Risk   *struct {
			TrainKind       string `json:"train_kind"`
			Score           int    `json:"score"`
			RequiresStaging bool   `json:"requires_staging"`
		} `json:"risk"`
	}
	res = w.lotan(w.Repo, "release", "plan", "--local", "--base", "origin/main", "--json")
	if res.Code != 0 {
		t.Fatalf("lotan release plan --local --json: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "lotan release plan --local --json", res.Stdout, &planDoc)
	if planDoc.Schema != "lotan.release.plan/v1" || planDoc.Mode != "local" || planDoc.Risk == nil || planDoc.Risk.TrainKind != "solo" {
		t.Fatalf("release plan --local = %+v, want lotan.release.plan/v1 local solo", planDoc)
	}
	if !planDoc.Risk.RequiresStaging {
		t.Fatalf("release plan --local under staging_required_for = [solo migration ui]: requires_staging = false, want true")
	}

	// An explicit empty staging_required_for never requires staging, even on the solo migration commit.
	writeFile(t, lifecyclePath, strings.Replace(validLifecycle, `staging_required_for = ["solo", "migration", "ui"]`, "staging_required_for = []", 1), 0o644)
	res = w.lotan(w.Repo, "release", "plan", "--local", "--base", "origin/main", "--json")
	if res.Code != 0 {
		t.Fatalf("lotan release plan --local --json (staging_required_for = []): exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	planDoc.Risk = nil
	decodeJSON(t, "lotan release plan --local --json (staging_required_for = [])", res.Stdout, &planDoc)
	if planDoc.Risk == nil || planDoc.Risk.TrainKind != "solo" || planDoc.Risk.RequiresStaging {
		t.Fatalf("release plan --local under staging_required_for = []: risk = %+v, want solo with requires_staging=false", planDoc.Risk)
	}
	writeFile(t, lifecyclePath, validLifecycle, 0o644)

	// An out-of-bounds [release.pipeline] cap fails validation closed naming the key.
	writeFile(t, lifecyclePath, "[release.pipeline]\ndeterministic_timeout_minutes = 30\n", 0o644)
	if bad := w.lotan(w.Repo, "release", "plan", "--local", "--base", "origin/main", "--json"); bad.Code == 0 || !strings.Contains(bad.Stderr, "deterministic_timeout_minutes") {
		t.Errorf("invalid [release.pipeline] (deterministic_timeout_minutes): exit %d, stderr %q; want non-zero naming deterministic_timeout_minutes", bad.Code, bad.Stderr)
	}
	writeFile(t, lifecyclePath, validLifecycle, 0o644)

	// 3. Local-only [release_pipeline] in committed .agents/lotan.toml is refused exit 2.
	committedCfg := filepath.Join(w.Repo, ".agents", "lotan.toml")
	writeFile(t, committedCfg, "[release_pipeline]\ngolden_max_cost_usd = 4.0\n", 0o644)
	if bad := w.lotan(w.Repo, "--json", "config"); bad.Code != 2 || !strings.Contains(bad.Stderr, "release_pipeline") {
		t.Errorf("committed [release_pipeline]: exit %d, stderr %q; want exit 2 naming release_pipeline", bad.Code, bad.Stderr)
	}
	if err := os.Remove(committedCfg); err != nil {
		t.Fatal(err)
	}

	// 4. Golden Bug-Bead Regression Suite: scaffold, validate, Tier A run (pass + fail), graduate, Tier B gate.
	datasetDir := filepath.Join(w.Repo, ".agents", "benchmarks", "release-regression")
	writeFile(t, filepath.Join(datasetDir, "bench.toml"), `schema_version = 1
dataset_id = "itest-release-regression"
dataset_version = "2026.12.1"
kind = "release-regression"
default_repeats = 1
default_judge_model = "anthropic/claude-sonnet-5-6"

[guardrails]
max_usd_delta_pct = 25.0
max_token_tax_pct = 30.0
min_cache_hit_ratio = 0.25
min_pass_pow_k_delta = 0.0
max_sign_test_p = 0.10
`, 0o644)

	var scaffoldDoc struct {
		Schema   string `json:"schema"`
		TaskID   string `json:"task_id"`
		TaskFile string `json:"task_file"`
	}
	res = w.lotan(w.Repo, "release", "golden", "scaffold",
		"--bead", "app-bug1",
		"--escaped", "v0.18.0",
		"--tier", "deterministic",
		"--title", "verify RC binary version check",
		"--components", "cli",
		"--risk", "7",
		"--json")
	if res.Code != 0 {
		t.Fatalf("lotan release golden scaffold: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "release golden scaffold", res.Stdout, &scaffoldDoc)
	if scaffoldDoc.Schema != "lotan.release.golden.scaffold/v1" || scaffoldDoc.TaskID != "app-bug1" {
		t.Fatalf("scaffold doc = %+v, want app-bug1", scaffoldDoc)
	}

	var valDoc struct {
		Schema      string `json:"schema"`
		Valid       bool   `json:"valid"`
		ActiveTierA int    `json:"active_tier_a"`
		Graduated   int    `json:"graduated"`
	}
	res = w.lotan(w.Repo, "release", "golden", "validate", "--json")
	if res.Code != 0 {
		t.Fatalf("lotan release golden validate: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "release golden validate", res.Stdout, &valDoc)
	if valDoc.Schema != "lotan.release.golden.validate/v1" || !valDoc.Valid || valDoc.ActiveTierA != 1 || valDoc.Graduated != 0 {
		t.Fatalf("validate doc = %+v, want valid with 1 active Tier A task", valDoc)
	}

	// Replace the starter replay.sh with a real check against $LOTAN_RC_BIN --version, then verify pass and fail-closed.
	replayPath := filepath.Join(datasetDir, "fixtures", "app-bug1", "replay.sh")
	writeFile(t, replayPath, "#!/bin/sh\nset -eu\n\"$LOTAN_RC_BIN\" --version >/dev/null\n", 0o755)
	var runDoc struct {
		Schema     string  `json:"schema"`
		Tier       string  `json:"tier"`
		Status     string  `json:"status"`
		TasksTotal int     `json:"tasks_total"`
		Passed     int     `json:"passed"`
		CostUSD    float64 `json:"cost_usd"`
	}
	res = w.lotan(w.Repo, "release", "golden", "run", "--tier", "deterministic",
		"--rc-bin", bins.Lotan, "--rc-server-bin", bins.Server, "--json")
	if res.Code != 0 {
		t.Fatalf("golden Tier A pass run: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "golden Tier A pass", res.Stdout, &runDoc)
	if runDoc.Schema != "lotan.release.golden.run/v1" || runDoc.Tier != "deterministic" ||
		runDoc.Status != "passed" || runDoc.TasksTotal != 1 || runDoc.Passed != 1 || runDoc.CostUSD != 0 {
		t.Fatalf("golden Tier A pass doc = %+v, want passed 1/1 cost 0", runDoc)
	}

	// Failing replay must fail closed with non-zero exit.
	writeFile(t, replayPath, "#!/bin/sh\nexit 1\n", 0o755)
	if bad := w.lotan(w.Repo, "release", "golden", "run", "--tier", "deterministic",
		"--rc-bin", bins.Lotan, "--rc-server-bin", bins.Server, "--json"); bad.Code == 0 || !strings.Contains(bad.Stdout, `"failed"`) {
		t.Fatalf("golden Tier A fail run: exit %d\nstdout: %s\nstderr: %s\nwant non-zero with status failed", bad.Code, bad.Stdout, bad.Stderr)
	}

	// Graduate the task -> active Tier A drops to 0, graduated becomes 1.
	var gradDoc struct {
		Schema        string `json:"schema"`
		Status        string `json:"status"`
		GraduatedTest string `json:"graduated_test"`
	}
	res = w.lotan(w.Repo, "release", "golden", "graduate", "--task", "app-bug1", "--test", "internal/itest.IT-SUP-11", "--json")
	if res.Code != 0 {
		t.Fatalf("lotan release golden graduate: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "release golden graduate", res.Stdout, &gradDoc)
	if gradDoc.Schema != "lotan.release.golden.graduate/v1" || gradDoc.Status != "graduated" || gradDoc.GraduatedTest != "internal/itest.IT-SUP-11" {
		t.Fatalf("graduate doc = %+v", gradDoc)
	}
	res = w.lotan(w.Repo, "release", "golden", "validate", "--json")
	if res.Code != 0 {
		t.Fatalf("validate after graduate: exit %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
	}
	decodeJSON(t, "validate after graduate", res.Stdout, &valDoc)
	if !valDoc.Valid || valDoc.ActiveTierA != 0 || valDoc.Graduated != 1 {
		t.Fatalf("validate after graduate = %+v, want active_tier_a=0 graduated=1", valDoc)
	}

	// Tier B without --approve-model-run MUST exit 2 before starting any trial.
	if bad := w.lotan(w.Repo, "release", "golden", "run", "--tier", "agentic"); bad.Code != 2 || !strings.Contains(bad.Stderr, "--approve-model-run") {
		t.Fatalf("golden Tier B without approval: exit %d, stderr %q; want exit 2 naming --approve-model-run", bad.Code, bad.Stderr)
	}

	// Clearing graduated_test on a graduated task must fail `lotan bench validate`.
	taskPath := filepath.Join(datasetDir, scaffoldDoc.TaskFile)
	taskRaw, err := os.ReadFile(taskPath)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(taskRaw), `graduated_test = "internal/itest.IT-SUP-11"`, `graduated_test = ""`, 1)
	writeFile(t, taskPath, broken, 0o644)
	if bad := w.lotan(w.Repo, "bench", "validate", datasetDir); bad.Code == 0 || !strings.Contains(bad.Stdout+bad.Stderr, "graduated_test") {
		t.Fatalf("lotan bench validate accepted graduated task with empty graduated_test (exit %d):\nstdout: %s\nstderr: %s", bad.Code, bad.Stdout, bad.Stderr)
	}
}

// ---- IT-SUP-08 --------------------------------------------------------------

// goTestJSON is a `go test -json` stream of one package: tests run back to
// back from start, each for the given seconds. Its wall-clock is their sum.
func goTestJSON(start time.Time, tests ...struct {
	Name    string
	Seconds float64
},
) string {
	var b strings.Builder
	emit := func(at time.Time, action, test string, elapsed float64) {
		ev := map[string]any{"Time": at.Format(time.RFC3339Nano), "Action": action, "Package": "example.com/app"}
		if test != "" {
			ev["Test"] = test
		}
		if elapsed > 0 {
			ev["Elapsed"] = elapsed
		}
		raw, _ := json.Marshal(ev)
		b.Write(raw)
		b.WriteByte('\n')
	}
	at := start
	for _, tc := range tests {
		emit(at, "run", tc.Name, 0)
		at = at.Add(time.Duration(tc.Seconds * float64(time.Second)))
		emit(at, "pass", tc.Name, tc.Seconds)
	}
	emit(at, "pass", "", at.Sub(start).Seconds())
	return b.String()
}

type goTestRow = struct {
	Name    string
	Seconds float64
}

// devopsWakeRE finds the flow-data envelope of a devops wake in a harness prompt.
var devopsWakeRE = regexp.MustCompile(`(?s)<untrusted-flow-data>\s*(\{[^\n]*"flow":"devops"[^\n]*\})\s*</untrusted-flow-data>`)

// devopsCheckDoc is the part of `lotan devops check --json` a scenario reads.
type devopsCheckDoc struct {
	Schema     string `json:"schema"`
	Enabled    bool   `json:"enabled"`
	Passed     bool   `json:"passed"`
	Violations []struct {
		Indicator string `json:"indicator"`
		Test      string `json:"test"`
		ValueMS   int64  `json:"value_ms"`
		LimitMS   int64  `json:"limit_ms"`
	} `json:"violations"`
	OpenRegressions int `json:"open_regressions"`
}

// TestITSup08DevOpsRecordCheckAndStandaloneFlow: the DevOps velocity plugin
// and CLI through the compiled lotan against a private HOME and the gh shim.
// [supervisor.devops] is honoured from the local layer and refused (exit 2)
// from the committed .agents/lotan.toml, and the committable lifecycle
// [devops] SLOs show in `lotan status`. `devops record` turns `go test -json`
// and JUnit into lotan.devops.report/v1 and stores them in the repository's
// local devops.sqlite; `devops check` passes a suite inside its SLO and fails
// exit 1 naming the suite and the test over theirs. A standalone supervisor
// polls the Actions history of the gh shim and wakes its harness once for a
// confirmed commit-attributed regression and, stamped needs_human, once for
// one that matches a never_unattended token; `devops status`, `report` and
// `check --fail-on-regression` then read the same local store.
func TestITSup08DevOpsRecordCheckAndStandaloneFlow(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-750
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-08",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/release/spec.md#DevOps velocity record, check, status, and report subcommands",
			"openspec/specs/lotan/configuration/lifecycle/spec.md#Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy",
			"openspec/specs/lotan/cli/release/spec.md#Release pipeline CLI subcommands preserving legacy run teardown",
			"openspec/specs/lotan/cli/release/spec.md#Two-tier Golden Bug-Bead Regression CLI execution and cost gating",
			"openspec/specs/lotan/configuration/lifecycle/spec.md#Committable data-only `[release.pipeline]` lifecycle table",
			"openspec/specs/lotan/bench/spec.md#Golden Bug-Bead Regression metadata, auto-scaffolding, and graduation atop `internal/bench`",
		},
	})
	now := time.Now().UTC().Truncate(time.Second)
	gh := &GhState{}
	history := devopsHistory(16, now, "ci", "secrets-sync")
	gh.ActionsJobs = map[string][]map[string]any{}
	for i := len(history) - 1; i >= 0; i-- { // the shim lists newest first
		gh.ActionsRuns = append(gh.ActionsRuns, history[i].runWire())
		gh.ActionsJobs[strconv.FormatInt(history[i].ID, 10)] = []map[string]any{history[i].jobWire()}
	}
	w := newSupWorld(t, ctx, nil, gh)
	installLifecycle(w.Env)
	writeFile(t, filepath.Join(w.Repo, ".agents", "lifecycle.toml"), `[devops]
enabled = true
ci_wall_p90_seconds = 1200

[devops.suites.tier1-integration]
max_duration_seconds = 60
p90_seconds = 45
max_test_seconds = 30
`, 0o644)
	w.Git("add", "-A")
	w.Git("commit", "--quiet", "-m", "chore: declare the devops SLOs")
	w.userConfig("[supervisor.devops]\nenabled = true\nmax_open_beads_per_repo = 2\n")
	lotanJSON := func(what string, v any, args ...string) {
		t.Helper()
		res := w.lotan(w.Repo, args...)
		if res.Code != 0 {
			t.Fatalf("lotan %s: exit %d\nstdout %s\nstderr %s", strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
		}
		decodeJSON(t, what, res.Stdout, v)
	}

	// ---- the devops plugin: local-only policy, committable SLOs ----
	var plugins struct {
		Plugins []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"plugins"`
	}
	lotanJSON("supervisor plugins --json", &plugins, "supervisor", "plugins", "--json")
	var devopsPlugin bool
	for _, p := range plugins.Plugins {
		devopsPlugin = devopsPlugin || (p.Name == "devops" && p.Enabled)
	}
	if !devopsPlugin {
		t.Errorf("supervisor plugins %+v, want the devops built-in plugin present and enabled", plugins.Plugins)
	}
	var policy struct {
		Schema              string `json:"schema"`
		Enabled             bool   `json:"enabled"`
		Active              bool   `json:"active"`
		MaxOpenBeadsPerRepo int    `json:"max_open_beads_per_repo"`
		PollIntervalMinutes int    `json:"poll_interval_minutes"`
	}
	lotanJSON("supervisor devops --json", &policy, "supervisor", "devops", "--json")
	if policy.Schema != "lotan.supervisor.devops/v1" || !policy.Enabled || !policy.Active || policy.MaxOpenBeadsPerRepo != 2 || policy.PollIntervalMinutes != 30 {
		t.Fatalf("supervisor devops %+v, want the local [supervisor.devops] layer applied over its defaults", policy)
	}
	if res := w.lotan(w.Repo, "status"); res.Code != 0 || !strings.Contains(res.Stdout, "devops") || !strings.Contains(res.Stdout, "ci_wall_p90_seconds") {
		t.Errorf("lotan status: exit %d\n%s%s\nwant the resolved lifecycle [devops] policy", res.Code, res.Stdout, res.Stderr)
	}
	committed := filepath.Join(w.Repo, ".agents", "lotan.toml")
	writeFile(t, committed, "[supervisor.devops]\nenabled = true\n", 0o644)
	if res := w.lotan(w.Repo, "supervisor", "devops", "--json"); res.Code != 2 || !strings.Contains(res.Stderr, "supervisor.devops") {
		t.Errorf("committed [supervisor.devops]: exit %d, stderr %q; want exit 2 naming it", res.Code, res.Stderr)
	}
	if err := os.Remove(committed); err != nil {
		t.Fatal(err)
	}
	// A bad committed SLO table fails closed naming the key.
	lifecycle := filepath.Join(w.Repo, ".agents", "lifecycle.toml")
	good, err := os.ReadFile(lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, lifecycle, "[devops]\nenabled = true\nci_wall_p50_seconds = 600\nci_wall_p90_seconds = 300\n", 0o644)
	if res := w.lotan(w.Repo, "devops", "check", "--json"); res.Code != 2 || !strings.Contains(res.Stderr, "ci_wall_p90_seconds") {
		t.Errorf("devops check with p90 below p50: exit %d, stderr %q; want a failure naming ci_wall_p90_seconds", res.Code, res.Stderr)
	}
	writeFile(t, lifecycle, string(good), 0o644)

	// ---- record: go test -json and JUnit, into reports and the local store ----
	fast := filepath.Join(w.Root, "fast.jsonl")
	slow := filepath.Join(w.Root, "slow.jsonl")
	writeFile(t, fast, goTestJSON(now.Add(-time.Hour), goTestRow{"TestA", 2}, goTestRow{"TestB", 3}), 0o644)
	writeFile(t, slow, goTestJSON(now.Add(-time.Hour), goTestRow{"TestA", 2}, goTestRow{"TestSlowest", 41}, goTestRow{"TestC", 27}), 0o644)
	fastReport := filepath.Join(w.Root, "fast.json")
	slowReport := filepath.Join(w.Root, "slow.json")
	record := func(input, output, runID string, extra ...string) {
		t.Helper()
		args := append([]string{"devops", "record", "--format", "go-test-json", "--suite", "tier1-integration", "--workflow", "local-tier1",
			"--run-id", runID, "--sha", devopsSHA("record", 1), "--input", input, "--output", output}, extra...)
		if res := w.lotan(w.Repo, args...); res.Code != 0 {
			t.Fatalf("lotan %s: exit %d\nstdout %s\nstderr %s", strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
		}
	}
	record(fast, fastReport, "fast-1", "--store")
	record(slow, slowReport, "slow-1")
	var rep struct {
		Schema     string `json:"schema"`
		Source     string `json:"source"`
		Suite      string `json:"suite"`
		DurationMS int64  `json:"duration_ms"`
		Tests      []struct {
			Name       string `json:"name"`
			DurationMS int64  `json:"duration_ms"`
		} `json:"tests"`
	}
	raw, err := os.ReadFile(slowReport)
	if err != nil {
		t.Fatal(err)
	}
	decodeJSON(t, "slow report", string(raw), &rep)
	if rep.Schema != "lotan.devops.report/v1" || rep.Source != "go-test-json" || rep.Suite != "tier1-integration" || rep.DurationMS != 70_000 || len(rep.Tests) != 3 {
		t.Errorf("slow report %+v, want a 70s go-test-json report of 3 tests for tier1-integration", rep)
	}
	junit := filepath.Join(w.Root, "unit.xml")
	writeFile(t, junit, `<testsuites><testsuite name="unit" tests="2"><testcase classname="pkg/a" name="TestOne" time="1.5"/><testcase classname="pkg/a" name="TestTwo" time="0.5"><failure message="boom"/></testcase></testsuite></testsuites>`, 0o644)
	if res := w.lotan(w.Repo, "devops", "record", "--format", "junit", "--suite", "unit", "--workflow", "local-unit", "--run-id", "junit-1", "--input", junit, "--store", "--output", filepath.Join(w.Root, "unit.json")); res.Code != 0 {
		t.Fatalf("devops record junit: exit %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}

	// The local store holds the recorded tests: 2 (fast) + 2 (junit).
	var local struct {
		Summary struct {
			HubRepoID      string `json:"hubRepoId"`
			TestExecutions int    `json:"testExecutions"`
		} `json:"summary"`
	}
	lotanJSON("devops status --local", &local, "devops", "status", "--local", "--json")
	store := filepath.Join(w.Home, ".lotan", "repos", local.Summary.HubRepoID, "devops.sqlite")
	st, err := hubstore.OpenDevOpsSQLite(ctx, store)
	if err != nil {
		t.Fatalf("open %s: %v", store, err)
	}
	tests, err := st.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: local.Summary.HubRepoID, Limit: 100})
	_ = st.Close()
	if err != nil || len(tests) != 4 {
		t.Errorf("the local devops.sqlite holds %d tests (err %v), want the 4 recorded by --store", len(tests), err)
	}
	if local.Summary.TestExecutions != 4 {
		t.Errorf("devops status --local counts %d test executions, want 4", local.Summary.TestExecutions)
	}

	// ---- check: a suite inside its SLO passes, one over it exits 1 ----
	var doc devopsCheckDoc
	lotanJSON("devops check fast", &doc, "devops", "check", "--suite", "tier1-integration", "--input", fastReport, "--json")
	if doc.Schema != "lotan.devops.check/v1" || !doc.Enabled || !doc.Passed || len(doc.Violations) != 0 {
		t.Errorf("devops check of the 5s suite %+v, want a pass", doc)
	}
	res := w.lotan(w.Repo, "devops", "check", "--suite", "tier1-integration", "--input", slowReport, "--json")
	decodeJSON(t, "devops check slow", res.Stdout, &doc)
	var suiteBreach, testBreach bool
	for _, v := range doc.Violations {
		suiteBreach = suiteBreach || (v.Test == "" && v.ValueMS == 70_000 && v.LimitMS == 60_000)
		testBreach = testBreach || (strings.HasSuffix(v.Test, "TestSlowest") && v.ValueMS == 41_000 && v.LimitMS == 30_000)
	}
	if res.Code != 1 || doc.Passed || !suiteBreach || !testBreach {
		t.Errorf("devops check of the 70s suite: exit %d %+v, want exit 1 with the suite (70s > 60s) and TestSlowest (41s > 30s) breaches", res.Code, doc)
	}
	if res := w.lotan(w.Repo, "devops", "check", "--window", "3d"); res.Code != 2 {
		t.Errorf("devops check --window 3d: exit %d, want 2 (usage)", res.Code)
	}

	// ---- the standalone flow: a supervisor polling the gh shim ----
	p := w.startSupervisor("sup-devops", w.Repo)
	fl := w.waitFlowRuns(supStepTimeout, "devops", 1)
	if fl.LastError != "" {
		t.Errorf("devops flow after its first run = %+v, want a clean run", fl)
	}
	wakes := func() []map[string]any {
		var out []map[string]any
		for _, m := range devopsWakeRE.FindAllStringSubmatch(strings.Join(w.prompts(), "\n"), -1) {
			var wake struct {
				Kind  string         `json:"kind"`
				Facts map[string]any `json:"facts"`
			}
			if err := json.Unmarshal([]byte(m[1]), &wake); err != nil || wake.Kind != "ci-latency-regression" {
				t.Fatalf("devops wake %q: %v", m[1], err)
			}
			out = append(out, wake.Facts)
		}
		return out
	}
	WaitFor(t, supStepTimeout, "the two devops regression wakes to reach the harness", func() bool { return len(wakes()) >= 2 })
	p.terminate()
	byWorkflow := map[string]map[string]any{}
	for _, f := range wakes() {
		byWorkflow[f["subject"].(string)] = f
	}
	plain, guarded := byWorkflow["ci"], byWorkflow["secrets-sync"]
	if len(byWorkflow) != 2 || plain == nil || guarded == nil {
		t.Fatalf("devops wakes %v, want one for ci and one for secrets-sync", byWorkflow)
	}
	if plain["needs_human"] != false || plain["first_bad_sha"] != devopsSHA("ci", 10) || plain["last_good_sha"] != devopsSHA("ci", 9) || plain["drain_mode"] != "auto" {
		t.Errorf("the ci wake facts %v, want a drainable ci_latency regression attributed to run 10 after run 9", plain)
	}
	if guarded["needs_human"] != true || guarded["never_unattended_hit"] != "secrets" || guarded["drain_mode"] != "bead-only" || guarded["first_bad_sha"] != devopsSHA("secrets-sync", 10) {
		t.Errorf("the secrets-sync wake facts %v, want needs_human, bead-only and a never_unattended hit on \"secrets\"", guarded)
	}
	// Jobs are fetched once per run, never repeated.
	var polled GhState
	w.ReadShimState("gh", &polled)
	jobCalls := 0
	for _, c := range polled.Calls {
		if len(c.Args) > 0 && c.Args[0] == "api" && strings.Contains(c.Args[len(c.Args)-1], "/jobs") {
			jobCalls++
		}
	}
	if jobCalls != 32 {
		t.Errorf("the supervisor made %d gh job calls, want 32 (one per run)", jobCalls)
	}

	// ---- the same store, read back ----
	var status struct {
		Schema  string `json:"schema"`
		Source  string `json:"source"`
		Summary struct {
			HasData         bool `json:"hasData"`
			Runs            int  `json:"runs"`
			OpenRegressions int  `json:"openRegressions"`
		} `json:"summary"`
		Regressions []struct {
			Kind        string `json:"kind"`
			Subject     string `json:"subject"`
			Status      string `json:"status"`
			FirstBadSHA string `json:"firstBadSha"`
			LastGoodSHA string `json:"lastGoodSha"`
		} `json:"regressions"`
	}
	lotanJSON("devops report --local", &status, "devops", "report", "--local", "--json")
	if status.Schema != "lotan.devops.report-view/v1" {
		t.Errorf("devops report schema %q, want lotan.devops.report-view/v1", status.Schema)
	}
	if status.Source != "local" || !status.Summary.HasData || status.Summary.Runs != 34 || status.Summary.OpenRegressions != 2 || len(status.Regressions) != 2 {
		t.Errorf("devops report --local %+v, want 32 polled and 2 recorded runs and the 2 open regressions", status)
	}
	for _, r := range status.Regressions {
		if r.Kind != "ci_latency" || r.Status != "open" || r.FirstBadSHA != devopsSHA(r.Subject, 10) || r.LastGoodSHA != devopsSHA(r.Subject, 9) {
			t.Errorf("regression %+v, want an open ci_latency attributed to run 10 of its workflow", r)
		}
	}
	lotanJSON("devops status --local", &status, "devops", "status", "--local", "--json")
	if status.Summary.OpenRegressions != 2 {
		t.Errorf("devops status --local reports %d open regressions, want 2", status.Summary.OpenRegressions)
	}
	res = w.lotan(w.Repo, "devops", "check", "--local", "--fail-on-regression", "--json")
	decodeJSON(t, "devops check --fail-on-regression", res.Stdout, &doc)
	if res.Code != 1 || doc.Passed || doc.OpenRegressions != 2 {
		t.Errorf("devops check --local --fail-on-regression: exit %d %+v, want exit 1 on the 2 open regressions", res.Code, doc)
	}
	if res := w.lotan(w.Repo, "devops", "check", "--local", "--json"); res.Code != 0 {
		t.Errorf("devops check --local without --fail-on-regression: exit %d\n%s%s, want 0 (no SLO breached)", res.Code, res.Stdout, res.Stderr)
	}
	// Formerly IT-SUP-11.
	t.Run("release_pipeline_cli", func(t *testing.T) {
		runITSup11ReleasePipelineCLIGoldenSuiteAndConfig(t, ctx)
	})
}

// ---- IT-SUP-10 --------------------------------------------------------------

// securityWakeRE finds the flow-data envelope of a security wake in a harness
// prompt.
var securityWakeRE = regexp.MustCompile(`(?s)<untrusted-flow-data>\s*(\{[^\n]*"flow":"security"[^\n]*\})\s*</untrusted-flow-data>`)

// securityCLIDoc is the part of a lotan.security.cli/v1 document a scenario
// reads.
type securityCLIDoc struct {
	Schema   string `json:"schema"`
	Command  string `json:"command"`
	Mode     string `json:"mode"`
	Findings []struct {
		FindingID   string `json:"finding_id"`
		Fingerprint string `json:"fingerprint"`
		Kind        string `json:"kind"`
		Source      string `json:"source"`
		Severity    string `json:"severity"`
		Status      string `json:"status"`
		FilePath    string `json:"file_path"`
		LineNumber  int    `json:"line_number"`
		SecretType  string `json:"secret_type"`
		AdvisoryID  string `json:"advisory_id"`
		BeadID      string `json:"bead_id"`
	} `json:"findings"`
	Finding *struct {
		FindingID  string `json:"finding_id"`
		Kind       string `json:"kind"`
		FilePath   string `json:"file_path"`
		LineNumber int    `json:"line_number"`
		BeadID     string `json:"bead_id"`
		Status     string `json:"status"`
	} `json:"finding"`
	Audits []struct {
		Status            string `json:"status"`
		BeadID            string `json:"bead_id"`
		MatchedPathsCount int    `json:"matched_paths_count"`
	} `json:"audits"`
	Counts map[string]int `json:"counts"`
}

// beadPriority is b's priority, -1 when unset.
func beadPriority(b BdBead) int {
	if b.Priority == nil {
		return -1
	}
	return *b.Priority
}

// TestITSup10SecurityPluginStandaloneTriageAndCLI: the built-in security
// plugin and the `lotan security` CLI through the compiled lotan against a
// private HOME, the bd shim and the gh shim. [supervisor.security] is
// honoured from the local layer (shown with no secret by `supervisor
// security --json`) and refused (exit 2) from the committed
// .agents/lotan.toml. `security record` parses a gitleaks report that
// carries the raw secret, keeps only the leak's coordinates in the
// standalone security.sqlite, and `status`,
// `list` and `show` read them back. A standalone supervisor then polls the gh
// shim: Dependabot alerts become CVE findings (a high one with no fix PR
// files one P1 security-cve bead admitted to the drain list, one under a
// never_unattended path files a needs-human bead kept out of it, a medium
// one files nothing), a Secret Scanning 404 is skipped without an error,
// the recorded leak files one P0 needs-human security-secret-leak bead and an
// urgent wake, and the periodic audit files one P2 security-audit bead over
// the [security_trigger] paths of the default branch. Nothing anywhere holds
// the raw secret.
func TestITSup10SecurityPluginStandaloneTriageAndCLI(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-10",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/supervisor/spec.md#Built-in supervisor security plugin verb",
			"openspec/specs/lotan/cli/supervisor/spec.md#Top-level lotan security CLI subcommands",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only supervisor security configuration",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Server-hosted SecurityFlow dual-source ingestion",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Zero-echo secret-leak containment",
			"openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Periodic opt-in AppSec audits and read-only security HTTP/SSE routes",
			"openspec/specs/lotan/testing/spec.md#Security integration journeys and sealed manifests",
		},
	})
	// The raw secret is assembled at run time so no scanner flags this file.
	rawSecret := "ghp_" + strings.Repeat("Zx9Q", 9)
	dependabot := func(number int, ghsa, cve, severity, pkg, fixed, manifest string) map[string]any {
		return map[string]any{
			"number": number, "state": "open", "html_url": "https://github.invalid/alerts/" + strconv.Itoa(number),
			"security_advisory": map[string]any{"ghsa_id": ghsa, "cve_id": cve, "severity": severity, "summary": pkg + " is vulnerable"},
			"security_vulnerability": map[string]any{
				"package": map[string]any{"ecosystem": "npm", "name": pkg}, "severity": severity,
				"first_patched_version": map[string]any{"identifier": fixed},
			},
			"dependency": map[string]any{"manifest_path": manifest, "package": map[string]any{"ecosystem": "npm", "name": pkg}},
		}
	}
	gh := &GhState{
		DependabotAlerts: []map[string]any{
			dependabot(1, "GHSA-aaaa-bbbb-cccc", "CVE-2026-1001", "high", "left-pad", "1.3.1", "package-lock.json"),
			dependabot(2, "GHSA-dddd-eeee-ffff", "CVE-2026-1002", "critical", "tf-provider", "2.0.1", "terraform/modules/package-lock.json"),
			dependabot(3, "GHSA-gggg-hhhh-jjjj", "CVE-2026-1003", "medium", "chalk", "5.0.1", "package-lock.json"),
		},
		SecretScanningStatus: http.StatusNotFound,
	}
	w := newSupWorld(t, ctx, nil, gh)
	writeFile(t, filepath.Join(w.Repo, ".agents", "lifecycle.toml"), "[security_trigger]\nprefixes = [\"internal/auth/\"]\ntokens = [\"webhook\"]\n", 0o644)
	writeFile(t, filepath.Join(w.Repo, "internal", "auth", "token.go"), "package auth\n", 0o644)
	writeFile(t, filepath.Join(w.Repo, "internal", "hooks", "webhook.go"), "package hooks\n", 0o644)
	writeFile(t, filepath.Join(w.Repo, "docs", "readme.md"), "# app\n", 0o644)
	w.Git("add", "-A")
	w.Git("commit", "--quiet", "-m", "chore: declare the security trigger")
	w.Git("push", "--quiet", "origin", "main")
	w.userConfig("[supervisor.security]\nenabled = true\naudit_enabled = true\naudit_interval_days = 7\nmax_open_beads = 3\n")
	lotanJSON := func(what string, v any, args ...string) {
		t.Helper()
		res := w.lotan(w.Repo, args...)
		if res.Code != 0 {
			t.Fatalf("lotan %s: exit %d\nstdout %s\nstderr %s", strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
		}
		if strings.Contains(res.Stdout+res.Stderr, rawSecret) {
			t.Errorf("lotan %s echoed the raw secret", strings.Join(args, " "))
		}
		decodeJSON(t, what, res.Stdout, v)
	}

	// ---- the security plugin: built in, local-only policy ----
	var plugins struct {
		Plugins []struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"plugins"`
	}
	lotanJSON("supervisor plugins --json", &plugins, "supervisor", "plugins", "--json")
	if !slices.ContainsFunc(plugins.Plugins, func(p struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	}) bool {
		return p.Name == "security" && p.Enabled
	}) {
		t.Errorf("supervisor plugins %+v, want the security built-in plugin present and enabled", plugins.Plugins)
	}
	var policy struct {
		Schema            string `json:"schema"`
		Enabled           bool   `json:"enabled"`
		Active            bool   `json:"active"`
		PollGitHub        bool   `json:"poll_github"`
		MinSeverity       string `json:"min_severity"`
		MaxOpenBeads      int    `json:"max_open_beads"`
		AuditEnabled      bool   `json:"audit_enabled"`
		AuditIntervalDays int    `json:"audit_interval_days"`
	}
	lotanJSON("supervisor security --json", &policy, "supervisor", "security", "--json")
	if policy.Schema != "lotan.supervisor.security/v1" || !policy.Enabled || !policy.Active || !policy.PollGitHub ||
		policy.MinSeverity != "high" || policy.MaxOpenBeads != 3 || !policy.AuditEnabled || policy.AuditIntervalDays != 7 {
		t.Fatalf("supervisor security %+v, want the local [supervisor.security] layer applied over its defaults", policy)
	}
	committed := filepath.Join(w.Repo, ".agents", "lotan.toml")
	writeFile(t, committed, "[supervisor.security]\nenabled = true\n", 0o644)
	for _, args := range [][]string{{"supervisor", "security", "--json"}, {"--json", "config"}} {
		if res := w.lotan(w.Repo, args...); res.Code != 2 || !strings.Contains(res.Stderr, "supervisor.security") {
			t.Errorf("lotan %s with a committed [supervisor.security]: exit %d, stderr %q; want exit 2 naming it", strings.Join(args, " "), res.Code, res.Stderr)
		}
	}
	if err := os.Remove(committed); err != nil {
		t.Fatal(err)
	}

	// ---- record: a gitleaks report holding the raw secret, redacted locally ----
	report := filepath.Join(w.Root, "gitleaks.json")
	leakCommit := w.Git("rev-parse", "HEAD")
	raw, err := json.Marshal([]map[string]any{{
		"Description": "GitHub Personal Access Token", "RuleID": "github-pat", "File": "config/app.env", "StartLine": 7,
		"Commit": leakCommit, "Secret": rawSecret, "Match": "TOKEN=" + rawSecret, "Message": "add " + rawSecret,
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, report, string(raw), 0o600)
	var recorded securityCLIDoc
	lotanJSON("security record", &recorded, "security", "record", "--source", "gitleaks", "--json", report)
	if recorded.Schema != "lotan.security.cli/v1" || recorded.Mode != "standalone" || recorded.Counts["stored"] != 1 {
		t.Fatalf("security record %+v, want one finding stored in the standalone store", recorded)
	}
	var listed securityCLIDoc
	lotanJSON("security list", &listed, "security", "list", "--kind", "secret_leak", "--json")
	if len(listed.Findings) != 1 {
		t.Fatalf("security list --kind secret_leak %+v, want the recorded leak", listed)
	}
	leak := listed.Findings[0]
	if leak.Source != "gitleaks" || leak.Severity != "critical" || leak.Status != "open" || leak.FilePath != "config/app.env" || leak.LineNumber != 7 || leak.SecretType != "github-pat" {
		t.Errorf("the recorded leak %+v, want an open critical github-pat leak at config/app.env:7 from gitleaks", leak)
	}

	// ---- the standalone flow: GitHub alerts, the leak and the audit ----
	p := w.startSupervisor("sup-security", w.Repo)
	fl := w.waitFlowRuns(supStepTimeout, "security", 1)
	if fl.LastError != "" {
		t.Errorf("security flow after its first run = %+v, want a clean run (the Secret Scanning 404 is skipped)", fl)
	}
	wakes := func() map[string][]map[string]any {
		out := map[string][]map[string]any{}
		for _, m := range securityWakeRE.FindAllStringSubmatch(strings.Join(w.prompts(), "\n"), -1) {
			var wake struct {
				Kind  string         `json:"kind"`
				Facts map[string]any `json:"facts"`
			}
			if err := json.Unmarshal([]byte(m[1]), &wake); err != nil {
				t.Fatalf("security wake %q: %v", m[1], err)
			}
			out[wake.Kind] = append(out[wake.Kind], wake.Facts)
		}
		return out
	}
	WaitFor(t, supStepTimeout, "the leak, needs-human CVE and audit wakes to reach the harness", func() bool {
		got := wakes()
		return len(got["security-secret-leak"]) > 0 && len(got["security-cve-needs-human"]) > 0 && len(got["security-audit-due"]) > 0
	})
	p.terminate()

	var bd BdState
	w.ReadShimState("bd", &bd)
	byLabel := map[string][]BdBead{}
	for _, b := range bd.Beads {
		for _, l := range b.Labels {
			byLabel[l] = append(byLabel[l], b)
		}
		if strings.Contains(b.Title+b.Description+strings.Join(b.Labels, ","), rawSecret) {
			t.Errorf("bead %s holds the raw secret", b.ID)
		}
	}
	cves, leaks, audits := byLabel["security-cve"], byLabel["security-secret-leak"], byLabel["security-audit"]
	if len(cves) != 2 || len(leaks) != 1 || len(audits) != 1 {
		t.Fatalf("security beads: %d security-cve, %d security-secret-leak, %d security-audit (%+v); want 2, 1 and 1", len(cves), len(leaks), len(audits), bd.Beads)
	}
	var plainCVE, guardedCVE BdBead
	for _, b := range cves {
		if beadPriority(b) != 1 {
			t.Errorf("security-cve bead %s has priority %d, want P1", b.ID, beadPriority(b))
		}
		switch {
		case strings.Contains(b.Title, "CVE-2026-1001"):
			plainCVE = b
		case strings.Contains(b.Title, "CVE-2026-1002"):
			guardedCVE = b
		}
	}
	if plainCVE.ID == "" || slices.Contains(plainCVE.Labels, "needs-human") {
		t.Errorf("the left-pad CVE bead %+v, want a P1 security-cve bead without needs-human", plainCVE)
	}
	if guardedCVE.ID == "" || !slices.Contains(guardedCVE.Labels, "needs-human") {
		t.Errorf("the terraform CVE bead %+v, want needs-human (a never_unattended path)", guardedCVE)
	}
	if l := leaks[0]; beadPriority(l) != 0 || !slices.Contains(l.Labels, "needs-human") || !strings.Contains(l.Description, "config/app.env:7") {
		t.Errorf("the leak bead %+v, want P0 needs-human naming config/app.env:7", l)
	}
	if a := audits[0]; beadPriority(a) != 2 || !strings.Contains(a.Description, "internal/auth/token.go") || !strings.Contains(a.Description, "internal/hooks/webhook.go") || strings.Contains(a.Description, "docs/readme.md") {
		t.Errorf("the audit bead %+v, want P2 over the two [security_trigger] paths only", a)
	}
	// Only the drainable CVE bead is admitted to the drain list.
	drains := w.lotan(w.Repo, "drain", "list")
	if !strings.Contains(drains.Stdout, plainCVE.ID) || (guardedCVE.ID != "" && strings.Contains(drains.Stdout, guardedCVE.ID)) || strings.Contains(drains.Stdout, leaks[0].ID) {
		t.Errorf("drain list:\n%s\nwant the left-pad CVE bead %s admitted, and neither the needs-human CVE bead nor the leak bead", drains.Stdout+drains.Stderr, plainCVE.ID)
	}
	leakWake := wakes()["security-secret-leak"][0]
	if leakWake["bead"] != leaks[0].ID || leakWake["urgent"] != true || leakWake["file_path"] != "config/app.env" || fmt.Sprint(leakWake["at_risk"]) != "[security]" {
		t.Errorf("the leak wake facts %v, want an urgent wake with security at risk (sev1) naming bead %s and config/app.env", leakWake, leaks[0].ID)
	}
	if strings.Contains(strings.Join(w.prompts(), "\n"), rawSecret) {
		t.Error("a harness prompt holds the raw secret")
	}
	var calls []string
	for _, c := range w.ghCalls() {
		calls = append(calls, strings.Join(c.Args, " "))
	}
	for _, want := range []string{"dependabot/alerts", "secret-scanning/alerts"} {
		if !slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, want) }) {
			t.Errorf("gh calls %v lack the %s poll", calls, want)
		}
	}

	// ---- the same store, read back through the CLI ----
	var status securityCLIDoc
	lotanJSON("security status", &status, "security", "status", "--json")
	if status.Counts["open_secret_leaks"] != 1 || status.Counts["kind.cve"] != 3 {
		t.Errorf("security status counts %v, want 1 open secret leak and 3 active CVEs", status.Counts)
	}
	var shown securityCLIDoc
	lotanJSON("security show", &shown, "security", "show", leak.FindingID, "--json")
	if shown.Finding == nil || shown.Finding.BeadID != leaks[0].ID || shown.Finding.FilePath != "config/app.env" {
		t.Errorf("security show %s = %+v, want the leak linked to bead %s", leak.FindingID, shown.Finding, leaks[0].ID)
	}
	var cveList securityCLIDoc
	lotanJSON("security list --kind cve", &cveList, "security", "list", "--kind", "cve", "--json")
	for _, f := range cveList.Findings {
		if f.Source != "dependabot" {
			t.Errorf("CVE finding %+v, want source dependabot", f)
		}
		if f.Severity == "medium" && f.BeadID != "" {
			t.Errorf("the medium CVE %+v filed a bead, want none below the high floor", f)
		}
	}
	var auditList securityCLIDoc
	lotanJSON("security audit --list", &auditList, "security", "audit", "--list", "--json")
	if len(auditList.Audits) != 1 || auditList.Audits[0].Status != "scheduled" || auditList.Audits[0].BeadID != audits[0].ID || auditList.Audits[0].MatchedPathsCount != 2 {
		t.Errorf("security audit --list %+v, want one scheduled audit of 2 paths linked to bead %s", auditList.Audits, audits[0].ID)
	}
	storeDir := filepath.Join(w.Home, ".lotan", "repos")
	scanned := 0
	if err := filepath.WalkDir(storeDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "security.sqlite") {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		if bytes.Contains(body, []byte(rawSecret)) {
			t.Errorf("%s holds the raw secret", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("scanning %s for the raw secret: %v", storeDir, err)
	}
	if scanned == 0 {
		t.Fatalf("no security.sqlite* file under %s, want the standalone store scanned for the raw secret", storeDir)
	}
}
