//go:build integration_live

package itestlive_test

// IT-LIVE-01: real bd over a real Dolt SQL server, and lotan-server's
// worker-mode dispatch claiming and completing a bead in it through
// internal/doltbeads — the edge the Tier-1 Dolt double only imitates.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/itest"
)

// liveRepoName is the owner/repo the journey's repository advertises.
const liveRepoName = "org/app"

// liveRepoPath is the escaped /api/v1/repos/{repoId} path of liveRepoName.
var liveRepoPath = "/api/v1/repos/" + strings.ReplaceAll(liveRepoName, "/", "%2F")

// doltWait bounds one observable Dolt or hub transition; a real Dolt server
// answers in milliseconds, but a cold first query and a -race lotan do not.
const doltWait = 60 * time.Second

// liveLifecycle is the repository's .lotan/adapters/lifecycle.toml: a loop
// refuses every claim without one. Only the required tables.
const liveLifecycle = `[quality_gates]
test = "true"
lint = "true"
format = "true"

[terminal_gate]
default = "commit"
allowed = ["commit"]

[handoff]
default = "branch"
allowed = ["branch"]

[review]
stance = "pragmatic"
rounds = 1

[release]
mode = "none"
allowed = ["none"]

[security_trigger]
tokens = []
prefixes = []
suffixes = []
basenames = []
live_apply_roots = []

[[package_owners]]
persona = "senior-engineer"
engineer_tier = "senior"
paths = []
`

// startDolt starts a real `dolt sql-server` on a loopback port with its data
// under e.Root and returns the port once it accepts connections.
func startDolt(t *testing.T, e *Env) int {
	t.Helper()
	data := filepath.Join(e.Root, "dolt")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	e.Must(data, "dolt", "config", "--global", "--add", "user.name", "Lotan Live Itest")
	e.Must(data, "dolt", "config", "--global", "--add", "user.email", "itest@lotan.invalid")
	port := freePort(t)
	srv := e.Start("dolt sql-server", data, "dolt", "sql-server", "--host", "127.0.0.1", "--port", strconv.Itoa(port))
	WaitFor(t, doltWait, "dolt sql-server to accept connections", func() bool {
		if srv.Exited() {
			t.Fatalf("dolt sql-server exited: %v\n%s", srv.err, srv.Output())
		}
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	return port
}

// bdIssue is the part of `bd show --json` the journey reads.
type bdIssue struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Assignee string `json:"assignee"`
}

// bdShow reads one bead through the real bd.
func bdShow(t *testing.T, e *Env, id string) bdIssue {
	t.Helper()
	out := e.Must(e.Repo, "bd", "show", id, "--json")
	var list []bdIssue
	if err := json.Unmarshal([]byte(out), &list); err == nil && len(list) == 1 {
		return list[0]
	}
	var one bdIssue
	if err := json.Unmarshal([]byte(out), &one); err != nil || one.ID != id {
		t.Fatalf("bd show %s --json = %s (%v), want the bead", id, out, err)
	}
	return one
}

// leaseWith waits for bead's lease with fencing token fencing to reach state
// (with a release reason starting with reason) and returns it.
func leaseWith(t *testing.T, s *Server, bead string, fencing uint32, state, reason string) *hubpb.LeaseInfo {
	t.Helper()
	var found *hubpb.LeaseInfo
	WaitFor(t, doltWait, fmt.Sprintf("lease %d of %s to be %s %s", fencing, bead, state, reason), func() bool {
		var list hubpb.LeaseList
		s.Get(t, "/api/v1/leases?state=all", &list)
		for _, l := range list.GetLeases() {
			if l.GetBeadId() == bead && l.GetFencingToken() == fencing && l.GetState() == state &&
				strings.HasPrefix(l.GetReleaseReason(), reason) {
				found = l
				return true
			}
		}
		return false
	})
	return found
}

// killHeadlessPanes SIGKILLs every pane a headless loop under e's HOME still
// records: a pane runs in its own session, out of the loop's process group.
func killHeadlessPanes(e *Env) {
	states, _ := filepath.Glob(filepath.Join(e.Home, ".lotan", "repos", "*", "state", "headless", "panes.json"))
	for _, path := range states {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var st struct {
			Panes []struct {
				PID int `json:"pid"`
			} `json:"panes"`
		}
		if json.Unmarshal(b, &st) != nil {
			continue
		}
		for _, p := range st.Panes {
			if p.PID > 1 {
				_ = killGroup(p.PID, syscall.SIGKILL)
			}
		}
	}
}

// TestITLiveDoltHubDispatchClaimsAndClosesRealBeads: a bead created with the
// real bd in a real Dolt SQL server is drained on a strict-auth lotan-server,
// which selects it, claims it in Dolt through internal/doltbeads and leases
// it (fencing token 1) to a worker-mode lotan loop. An operator abort of that
// live lease hands the bead back open with no assignee in Dolt (lotan-wyzs: a
// release that left assignee=lotan-hub refused the re-dispatch claim); once
// drained again it is re-claimed and leased with fencing token 2, the
// worker's agent closes it with the real bd, and the hub releases the lease as
// completed.
func TestITLiveDoltHubDispatchClaimsAndClosesRealBeads(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-01",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/admission/research-and-hub/spec.md#Centralized hub bead dispatch and capability-aware routing",
		},
		RegressionBead: "lotan-wyzs",
		MaxDuration:    4 * time.Minute,
	})
	needTool(t, "dolt", "the shared Dolt SQL server the hub dispatches from", "version")
	needTool(t, "bd", "the beads CLI over that server", "version")

	e := NewEnv(t)
	e.UseContext(ctx)
	e.InitRepo()
	port := startDolt(t, e)

	// The repository's tracker is the real Dolt server, created by bd. A
	// journey never reports usage metrics from the private HOME.
	e.Setenv("DO_NOT_TRACK", "1")
	e.Must(e.Repo, "bd", "metrics", "off")
	e.Must(e.Repo, "bd", "init", "--server", "--external", "--server-host", "127.0.0.1",
		"--server-port", strconv.Itoa(port), "--prefix", "app", "--non-interactive", "--skip-agents", "--skip-hooks", "--quiet")
	// The tracker identity: shape, host and port in the user layer, the
	// database in the .beads/metadata.json bd just wrote (and lotan only reads).
	writeFile(t, filepath.Join(e.Home, ".lotan", "overlay", "config.toml"), fmt.Sprintf(
		"[tracker]\nshape = \"server\"\nserver_host = \"127.0.0.1\"\nserver_port = %d\n", port), 0o600)
	var meta struct {
		DoltDatabase string `json:"dolt_database"`
	}
	if raw, err := os.ReadFile(filepath.Join(e.Repo, ".beads", "metadata.json")); err != nil || json.Unmarshal(raw, &meta) != nil || meta.DoltDatabase != "app" {
		t.Fatalf("bd init's .beads/metadata.json = %q (%v), want dolt_database \"app\"", raw, err)
	}
	e.Git("add", "-A")
	e.Git("commit", "--quiet", "--allow-empty", "-m", "shared tracker")
	e.Git("push", "--quiet", "origin", "main")
	// origin is a local bare path naming no owner/repo; the loop falls back
	// to the next remote for its repository name.
	e.Git("remote", "add", "hub", "git@example.com:"+liveRepoName+".git")
	writeFile(t, filepath.Join(e.Home, ".lotan", "user-assets", ".lotan", "adapters", "lifecycle.toml"), liveLifecycle, 0o644)

	var created bdIssue
	out := e.Must(e.Repo, "bd", "create", "live dispatch", "-p", "1", "--json")
	if err := json.Unmarshal([]byte(out), &created); err != nil || created.ID == "" {
		t.Fatalf("bd create --json = %s (%v), want the new bead", out, err)
	}
	bead := created.ID

	hubDir := filepath.Join(e.Root, "hub")
	repos := filepath.Join(e.Root, "repos.toml")
	writeFile(t, repos, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		liveRepoName, port), 0o600)
	// dolt sql-server's only account is root, without a password.
	e.Setenv("LOTAN_SERVER_DOLT_USER", "root")
	s := e.StartServer(hubDir, filepath.Join(hubDir, "hub.sqlite"),
		"--strict-worker-auth", "--repos-config", repos, "--dispatch-interval", "200ms")
	tokenFile := filepath.Join(e.Root, "worker.token")
	writeFile(t, tokenFile, s.MintWorkerToken(t, "w1", liveRepoName)+"\n", 0o600)

	// The agent (named pi: the [worker] command must name it) records its
	// start, holds the pane until the journey lets it finish, then closes
	// its bead with the real bd and exits.
	agentDir := filepath.Join(e.Root, "agent")
	agent := filepath.Join(agentDir, "pi")
	writeFile(t, agent, fmt.Sprintf(`#!/bin/sh
dir=%s
echo start >> "$dir/starts"
# Polls: this stands in for pi; it is not the journey's Go code.
while [ ! -e "$dir/finish" ]; do sleep 0.05; done
exec bd close %s
`, shellQuote(agentDir), shellQuote(bead)), 0o755)
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), fmt.Sprintf(`[multiplexer]
backend = "headless"

[zellij]
max_panes = 1

[server]
enabled = true
address = %q
token_file = %q
mode = "worker"

[worker]
command = [%q]
`, s.Addr, tokenFile, agent), 0o600)
	if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killHeadlessPanes(e) }) // runs after the loop stopped
	loop := e.Start("lotan loop (worker)", e.Repo, bins.Lotan, "loop", "--no-reload", "--interval", "1")

	var worker *hubpb.ClientInfo
	WaitFor(t, doltWait, "the worker-mode loop to register and connect", func() bool {
		if loop.Exited() {
			t.Fatalf("the worker loop exited: %v\n%s", loop.err, loop.Output())
		}
		var list hubpb.ClientList
		s.Get(t, "/api/v1/clients", &list)
		for _, c := range list.GetClients() {
			if c.GetMode() == "worker" && c.GetStatus() == hubpb.ClientStatus_CLIENT_STATUS_LIVE {
				worker = c
				return true
			}
		}
		return false
	})

	if code, body := s.Call(t, http.MethodPost, liveRepoPath+"/drains", &hubpb.HubDrainAddRequest{BeadId: bead}); code != http.StatusCreated {
		t.Fatalf("POST %s/drains = %d %s, want 201", liveRepoPath, code, body)
	}
	lease := leaseWith(t, s, bead, 1, "active", "")
	if lease.GetWorkerClientId() != worker.GetClientId() || lease.GetHubRepoId() != liveRepoName {
		t.Fatalf("lease 1 = %v, want it held by worker %s for %s", lease, worker.GetClientId(), liveRepoName)
	}
	// The hub's claim is a real Dolt write that the real bd reads back.
	if got := bdShow(t, e, bead); got.Status != "in_progress" || got.Assignee != "lotan-hub" {
		t.Fatalf("bd show %s after dispatch = %+v, want in_progress claimed by lotan-hub", bead, got)
	}
	WaitFor(t, doltWait, "the worker to spawn the leased pane", func() bool {
		b, _ := os.ReadFile(filepath.Join(agentDir, "starts"))
		return strings.Count(string(b), "start\n") == 1
	})

	// Release -> re-dispatch -> claim (lotan-wyzs). The drain is removed first
	// so the released bead is observable before the hub claims it again.
	if code, body := s.Call(t, http.MethodDelete, liveRepoPath+"/drains/"+bead, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE %s/drains/%s = %d %s, want 204", liveRepoPath, bead, code, body)
	}
	if code, body := s.Call(t, http.MethodPost, "/api/v1/leases/"+lease.GetLeaseId()+"/abort",
		&hubpb.LeaseAbortRequest{Reason: "live release"}); code != http.StatusOK {
		t.Fatalf("POST abort of lease 1 = %d %s, want 200", code, body)
	}
	leaseWith(t, s, bead, 1, "aborted", "live release")
	if got := bdShow(t, e, bead); got.Status != "open" || got.Assignee != "" {
		t.Fatalf("bd show %s after the hub released its lease = %+v, want open with no assignee", bead, got)
	}
	if code, body := s.Call(t, http.MethodPost, liveRepoPath+"/drains", &hubpb.HubDrainAddRequest{BeadId: bead}); code != http.StatusCreated {
		t.Fatalf("POST %s/drains again = %d %s, want 201", liveRepoPath, code, body)
	}
	if lease2 := leaseWith(t, s, bead, 2, "active", ""); lease2.GetWorkerClientId() != worker.GetClientId() {
		t.Fatalf("lease 2 = %v, want it held by worker %s", lease2, worker.GetClientId())
	}
	if got := bdShow(t, e, bead); got.Status != "in_progress" || got.Assignee != "lotan-hub" {
		t.Fatalf("bd show %s after re-dispatch = %+v, want in_progress claimed by lotan-hub", bead, got)
	}
	WaitFor(t, doltWait, "the worker to spawn the re-leased pane", func() bool {
		b, _ := os.ReadFile(filepath.Join(agentDir, "starts"))
		return strings.Count(string(b), "start\n") == 2
	})

	// The agent closes the bead with the real bd; the hub sees it done.
	writeFile(t, filepath.Join(agentDir, "finish"), "", 0o600)
	leaseWith(t, s, bead, 2, "released", "completed")
	if got := bdShow(t, e, bead); got.Status != "closed" {
		t.Fatalf("bd show %s after completion = %+v, want closed", bead, got)
	}
}
