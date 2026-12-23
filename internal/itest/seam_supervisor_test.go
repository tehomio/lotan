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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubpb"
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
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-01",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Complete production backings in `lotan supervisor run`",
			"openspec/specs/lotan/cli/spec.md#Fail-fast startup invariant for static defects with non-fatal transient outages",
			"openspec/specs/lotan/configuration/spec.md#Unified standalone user-global supervisor loader",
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
	for _, tc := range []struct{ name, config, want string }{
		{"missing custom skill", missingSkill, "supervisor.plugins.backups.skill"},
		{"vault without an address", "[supervisor.vault]\nenabled = true\n", "vault address is not set"},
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
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-04",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/web/spec.md#Hub gRPC `SupervisorConnect` relay and per-supervisor HTTP+SSE API",
			"openspec/specs/lotan/cli/spec.md#`lotan supervisor run` runs the managed supervisor runtime",
			"openspec/specs/lotan/cli/spec.md#`lotan supervisor attach` attaches a local TUI to a running supervisor",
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
}

// ---- IT-SUP-06 --------------------------------------------------------------

// selfReleaseDoc is the `supervisor self-release run --json` document.
type selfReleaseDoc struct {
	Outcome string   `json:"outcome"`
	Tag     string   `json:"tag"`
	SHA     string   `json:"sha"`
	Wakes   []string `json:"wakes"`
}

func TestITSup06SelfReleaseHoldAndDurableApproval(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-06",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#`lotan supervisor unblock` read-only inspection and `lotan supervisor self-release run` explicit trigger",
			"openspec/specs/lotan/cli/spec.md#Durable approval decisions across `supervisor run`, `attach`, and `self-release run`",
		},
		RegressionBead: "lotan-jyi3",
	})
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

// ---- IT-SUP-03 --------------------------------------------------------------

func TestITSup03DeployApprovalSingleWake(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-03",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Durable approval decisions across `supervisor run`, `attach`, and `self-release run`",
		},
		Invariant:      "concurrency:single-approval-wake",
		RegressionBead: "lotan-bne0",
	})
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

// ---- IT-SUP-02 --------------------------------------------------------------

func TestITSup02DeployScopeAndStaleCardPruning(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-02",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Durable approval decisions across `supervisor run`, `attach`, and `self-release run`",
		},
		Invariant:      "isolation:deploy-active-drain-scope",
		RegressionBead: "lotan-bne0",
	})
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

// ---- IT-SUP-07 --------------------------------------------------------------

func TestITSup07RenovateAndCloseoutFlows(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-622
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-07",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/forge/spec.md#Supervisor merge and write operations are isolated in `internal/supervisorforge`",
			"openspec/specs/lotan/cli/spec.md#Complete production backings in `lotan supervisor run`",
		},
		RegressionBead: "lotan-zr5x",
	})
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
			"openspec/specs/lotan/cli/spec.md#Pure-Go Vault HTTP token renewal in `lotan supervisor run`",
			"openspec/specs/lotan/cli/spec.md#`lotan supervisor vault --json` projects non-secret Vault settings",
			"openspec/specs/lotan/cli/spec.md#Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`",
			"openspec/specs/lotan/configuration/spec.md#OIDC token discovery, caching, proactive refresh, and HTTP 401 retry",
		},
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
			"openspec/specs/lotan/cli/spec.md#Operator defect inspection, ingest, retro, and breaker resume CLI",
			"openspec/specs/lotan/cli/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI",
			"openspec/specs/lotan/configuration/spec.md#Local-only [supervisor.defects] and [update] rollback/soak policy",
			"openspec/specs/lotan/cli/spec.md#Unified read-only `lotan supervisor plugins [--json]` command",
			"openspec/specs/lotan/cli/spec.md#Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin",
			"openspec/specs/lotan/configuration/spec.md#Unified local-only built-in supervisor plugin tables",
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
	if out, _ := os.ReadFile(reconcileLog); !strings.Contains(string(out), "v1.4.0 update --assets-only --user") {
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

// TestITSup14ThinTriageLifecycleAndMCP: a committed .agents/lotan.toml that
// sets a supervisor triage timeout or an MCP server stops `supervisor run`
// with exit 2. A thin (headless) `lotan supervisor run` connected to a
// lotan-server whose UnblockFlow reports two wedged epics opens both
// escalations "triaging": the Hub counts them as triaging, never as open.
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
	WaitFor(t, supStepTimeout, "the hub to count 2 triaging and 0 open escalations", func() bool {
		open, triaging, ok := hubSupervisorCounts(t, s, id)
		return ok && open == 0 && triaging == 2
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
	WaitFor(t, supStepTimeout, "the hub to count 1 open and 1 triaging escalation", func() bool {
		open, triaging, ok := hubSupervisorCounts(t, s, id)
		return ok && open == 1 && triaging == 1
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
		return ok && open == 3 && triaging == 0
	})
	p.terminate()
}

// ---- IT-SUP-12 --------------------------------------------------------------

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
func TestITSup12BlanketDeployAuthSupervisorDeploys(t *testing.T) {
	t.Parallel()
	itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-12",
		Boundary: "supervisor",
		// The drain-deploy-authorization change's requirements have no
		// canonical heading until it is archived, so itaudit cannot resolve a
		// SpecRef to them yet (the IT-TRUST-04 precedent); rebind to the
		// canonical requirements when the change archives.
		Invariant: "wiring:blanket-deploy-auth-supervisor",
	})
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
		code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", supToken, map[string]any{"adapter": "marker", "beadId": bead, "deploySha": strings.Repeat("a", 40)})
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
		attested["supervisor_deploy_approval"].GrantedBy == "" || attested["supervisor_deploy_approval"].Scope.Commit != strings.Repeat("a", 40) {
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
}
