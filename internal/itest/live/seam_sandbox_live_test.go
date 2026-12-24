//go:build integration_live

package itestlive_test

// IT-LIVE-03: the compiled `lotan worker` wrapping a real agent in the real
// OS sandbox — bwrap on Linux, Seatbelt (sandbox-exec) on macOS — under
// network = "proxy-only". The agent is this test binary (agentArg), which
// probes what the sandbox lets it read, write and reach and reports it.
// internal/sandbox's own live tests drive the wrapper library directly; this
// journey proves the binary wires config, credential opt-ins and the proxy
// relay into it end to end. On Linux a second leg runs two concurrent workers
// under network = "isolated" (pasta wrapping bwrap) and proves per-runner
// loopback isolation, the host-port allowlist and process-group reaping.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/itest"
)

// probeReport is what the in-sandbox agent observed.
type probeReport struct {
	LotanTokenReadable  bool   `json:"lotan_token_readable"`
	LotanConfigReadable bool   `json:"lotan_config_readable"`
	SSHKeyReadable      bool   `json:"ssh_key_readable"`
	AWSCredentials      string `json:"aws_credentials"`
	AWSWritable         bool   `json:"aws_writable"`
	HooksWritable       bool   `json:"hooks_writable"`
	GitConfigWritable   bool   `json:"git_config_writable"`
	Proxied             string `json:"proxied"`
	DirectReachable     bool   `json:"direct_reachable"`
	NoProxy             string `json:"no_proxy"`
}

// probeTarget is the URL the agent fetches through its proxy; it never
// resolves, so only a proxy can answer it.
const probeTarget = "http://lotan-itest-live.invalid/probe"

// runAgent is this binary acting as an agent: `probe` writes a probeReport.
func runAgent(args []string) int {
	if len(args) > 0 && args[0] == "netprobe" {
		return runNetProbe(args[1:])
	}
	if len(args) == 0 || args[0] != "probe" {
		fmt.Fprintln(os.Stderr, "itest live agent: usage: probe --out <file> --home <dir> --git-dir <dir> --upstream <host:port> | netprobe ...")
		return 2
	}
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	out := fs.String("out", "", "report file")
	home := fs.String("home", "", "the HOME the worker was given")
	gitDir := fs.String("git-dir", "", "the checkout's .git")
	upstream := fs.String("upstream", "", "the upstream proxy, dialed directly")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	readable := func(p string) bool { _, err := os.ReadFile(p); return err == nil }
	writable := func(p string) bool {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return false
		}
		_ = f.Close()
		return true
	}
	r := probeReport{
		LotanTokenReadable:  readable(filepath.Join(*home, ".lotan", "server.token")),
		LotanConfigReadable: readable(filepath.Join(*home, ".lotan", "config.toml")),
		SSHKeyReadable:      readable(filepath.Join(*home, ".ssh", "id_ed25519")),
		AWSWritable:         writable(filepath.Join(*home, ".aws", "credentials")),
		HooksWritable:       writable(filepath.Join(*gitDir, "hooks", "pre-commit")),
		GitConfigWritable:   writable(filepath.Join(*gitDir, "config")),
		NoProxy:             os.Getenv("NO_PROXY") + os.Getenv("no_proxy"),
	}
	if b, err := os.ReadFile(filepath.Join(*home, ".aws", "credentials")); err == nil {
		r.AWSCredentials = string(b)
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	if resp, err := client.Get(probeTarget); err != nil {
		r.Proxied = "error: " + err.Error()
	} else {
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		r.Proxied = string(b)
	}
	if c, err := net.DialTimeout("tcp", *upstream, 2*time.Second); err == nil {
		r.DirectReachable = true
		_ = c.Close()
	}
	b, err := json.Marshal(r)
	if err != nil {
		return 1
	}
	if err := os.WriteFile(*out, b, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "itest live agent:", err)
		return 1
	}
	return 0
}

// netReport is what the in-sandbox netprobe agent observed.
type netReport struct {
	// Bound is whether it bound its loopback port; PeerBound whether the peer
	// runner's ready file appeared while it still held that port.
	Bound     bool `json:"bound"`
	PeerBound bool `json:"peer_bound"`
	// Blocked and Allowed are whether the host listeners answered a dial.
	BlockedReachable bool `json:"blocked_reachable"`
	AllowedReachable bool `json:"allowed_reachable"`
}

// netProbeBarrierTimeout bounds how long a netprobe agent waits for its peer.
const netProbeBarrierTimeout = 30 * time.Second

// runNetProbe is the netprobe agent: it binds 127.0.0.1:<bind-port>, signals
// <ready>, waits until the peer's <peer> file appears (so both runners hold
// the same port at once), dials the blocked and allowed host listeners,
// writes a netReport to <out> and then waits for a signal — SIGTERM's default
// action ends it, so a surviving agent after the worker is gone is an orphan.
func runNetProbe(args []string) int {
	fs := flag.NewFlagSet("netprobe", flag.ContinueOnError)
	port := fs.String("bind-port", "", "loopback port to bind")
	ready := fs.String("ready", "", "file written once bound")
	peer := fs.String("peer", "", "the peer runner's ready file")
	blocked := fs.String("blocked", "", "host listener that must be unreachable")
	allowed := fs.String("allowed", "", "host listener that must be reachable")
	out := fs.String("out", "", "report file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var r netReport
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "itest live netprobe:", err)
		return 1
	}
	defer func() { _ = ln.Close() }()
	r.Bound = true
	if err := os.WriteFile(*ready, []byte("ready\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "itest live netprobe:", err)
		return 1
	}
	deadline := time.Now().Add(netProbeBarrierTimeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !r.PeerBound && time.Now().Before(deadline) {
		if _, err := os.Stat(*peer); err == nil {
			r.PeerBound = true
			break
		}
		<-tick.C
	}
	dial := func(addr string) bool {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	r.BlockedReachable, r.AllowedReachable = dial(*blocked), dial(*allowed)
	b, err := json.Marshal(r)
	if err != nil {
		return 1
	}
	// Publish atomically so the test's poller never reads a partial report.
	if err := os.WriteFile(*out+".tmp", b, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "itest live netprobe:", err)
		return 1
	}
	if err := os.Rename(*out+".tmp", *out); err != nil {
		fmt.Fprintln(os.Stderr, "itest live netprobe:", err)
		return 1
	}
	wait := make(chan os.Signal, 1)
	signal.Notify(wait, syscall.SIGUSR2) // never sent: only a fatal signal ends the agent
	<-wait
	return 0
}

// sandboxBackend is this OS's sandbox backend and its binary, or a skip.
func sandboxBackend(t *testing.T) string {
	t.Helper()
	switch runtime.GOOS {
	case "linux":
		needTool(t, "bwrap", "the Linux worker sandbox", "--version")
		return "bwrap"
	case "darwin":
		needTool(t, "sandbox-exec", "the macOS Seatbelt worker sandbox")
		return "sandbox-exec"
	}
	notApplicable(t, "no worker sandbox backend on %s", runtime.GOOS)
	return ""
}

// TestITLiveSandboxConfinesTheCompiledWorker: `lotan worker` under the OS
// sandbox with network = "proxy-only" and an ~/.aws credential opt-in runs
// its agent so that ~/.lotan (the hub token and config) and ~/.ssh are
// unreadable, ~/.aws is readable but not writable, .git/hooks and .git/config
// refuse writes, NO_PROXY is cleared, the upstream proxy cannot be dialed
// directly, and a request through the rewritten proxy variables reaches the
// upstream through lotan's loopback relay. The run journals worker.sandbox.
func TestITLiveSandboxConfinesTheCompiledWorker(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-506
	// itaudit:drift-reviewed=user-scope-default-install
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-03",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/worker/spec.md#In-sandbox Git escape hardening",
			"openspec/specs/lotan/configuration/spec.md#Sandbox proxy URL and credential opt-in configuration",
			"openspec/specs/lotan/worker/spec.md#Private home root and expanded credential confinement",
			"openspec/specs/lotan/worker/spec.md#Cross-platform proxy-only sandbox network relay",
			"openspec/specs/lotan/worker/spec.md#Pluggable OS sandbox wrapper",
			"openspec/specs/lotan/bench/spec.md#Isolated Two-Tier Fixture Execution & Model-Run Approval Gate",
			"openspec/specs/lotan/cli/spec.md#Eval runner `--unsafe-no-sandbox` escape hatch",
			// The sandbox-network-isolation change's ADDED requirement
			// "Sandbox isolated network posture and host-port allowlist" has no
			// canonical heading until that change is archived, so itaudit cannot
			// resolve a ref to it yet; the MODIFIED sandbox wrapper requirement
			// above carries the isolated leg meanwhile.
		},
		MaxDuration: 3 * time.Minute,
	})
	// The network = "isolated" leg skips on its own (no pasta, not Linux);
	// the eval-trial-sandbox and proxy-only legs need only the OS sandbox backend.
	t.Run("network isolated", func(t *testing.T) { liveIsolatedNetwork(ctx, t) })
	t.Run("eval-trial-sandbox", func(t *testing.T) { liveEvalTrialSandbox(ctx, t) })
	backend := sandboxBackend(t)

	// The upstream proxy answers every proxied request itself, so the probe
	// needs no network beyond loopback.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "via-upstream %s %s", r.Method, r.URL)
	}))
	t.Cleanup(upstream.Close)
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	e := NewEnv(t)
	e.InitRepo()
	for path, body := range map[string]string{
		".lotan/server.token": "hub-secret\n",
		".ssh/id_ed25519":     "ssh-secret\n",
		".aws/credentials":    "aws-secret\n",
	} {
		writeFile(t, filepath.Join(e.Home, path), body, 0o600)
	}
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), fmt.Sprintf(`[worker.sandbox]
backend = %q
network = "proxy-only"
proxy = %q
allow_credential_paths = ["~/.aws"]
`, backend, upstream.URL), 0o600)
	if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.Repo, ".git", "hooks", "pre-commit"), "#!/bin/sh\nexit 0\n", 0o755)
	e.Setenv("NO_PROXY", "*")

	prepareRunsDir(t, e)

	const run = "app-live-1"
	report := filepath.Join(e.Repo, "probe.json")
	res := e.Run(ctx, e.Repo, bins.Lotan, "worker", "--run", run, "--",
		bins.Agent, agentArg, "probe", "--out", report, "--home", e.Home,
		"--git-dir", filepath.Join(e.Repo, ".git"), "--upstream", upstreamAddr)
	if res.Code != 0 {
		t.Fatalf("lotan worker under %s: exit %d\nstdout: %s\nstderr: %s\njournal:\n%s",
			backend, res.Code, res.Stdout, res.Stderr, runJournal(t, e, run))
	}
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("the sandboxed agent wrote no report (%v)\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
	}
	var got probeReport
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("probe report %s: %v", b, err)
	}
	want := probeReport{
		AWSCredentials: "aws-secret\n",
		Proxied:        "via-upstream GET " + probeTarget,
	}
	if got != want {
		t.Errorf("inside %s the agent observed\n  %+v\nwant\n  %+v", backend, got, want)
	}
	// Nothing leaked back onto the host's protected files.
	if b, _ := os.ReadFile(filepath.Join(e.Home, ".aws", "credentials")); string(b) != "aws-secret\n" {
		t.Errorf("~/.aws/credentials on the host is %q after the run, want it untouched", b)
	}

	j := runJournal(t, e, run)
	var sandboxed bool
	for _, line := range strings.Split(string(j), "\n") {
		var ev events.Event
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Event != events.WorkerSandbox {
			continue
		}
		sandboxed = ev.Data["backend"] == backend && ev.Data["network"] == "proxy-only" && ev.Data["active"] == true
	}
	if !sandboxed {
		t.Errorf("run %s journals no worker.sandbox event for %s proxy-only:\n%s", run, backend, j)
	}
}

// runJournal is the journal of run under e's HOME, failing t unless there is
// exactly one.
func runJournal(t *testing.T, e *Env, run string) []byte {
	t.Helper()
	journals, _ := filepath.Glob(filepath.Join(e.Home, ".lotan", "repos", "*", "state", "runs", run, "journal.jsonl"))
	if len(journals) != 1 {
		t.Fatalf("journals of run %s under %s: %v, want one", run, e.Home, journals)
	}
	j, err := os.ReadFile(journals[0])
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// liveIsolatedWait bounds each wait in the isolated leg.
const liveIsolatedWait = 90 * time.Second

// liveIsolatedNetwork is the Linux network = "isolated" leg of IT-LIVE-03: two
// concurrent real `lotan worker` runs under pasta + bwrap each bind the same
// loopback port at the same time, cannot reach a host listener below 32768
// (default-deny), do reach the one port [worker.sandbox] allow_host_ports
// names, journal worker.sandbox with network "isolated", and on SIGTERM leave
// no bwrap, pasta or agent process behind.
func liveIsolatedNetwork(ctx context.Context, t *testing.T) {
	if runtime.GOOS != "linux" {
		notApplicable(t, "network = \"isolated\" is pasta + bwrap, Linux only")
	}
	needTool(t, "bwrap", "the Linux worker sandbox", "--version")
	pasta := needTool(t, "pasta", "the isolated network namespace (the passt package)", "--version")
	probeIsolatedStack(t, pasta)

	// Host listeners: one below 32768 that default-deny must hide, and one
	// the config allowlists. Both accept and drop, so a dial that is not
	// forwarded fails and one that is completes.
	blocked, blockedPort := listenLowLoopback(t)
	allowed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = allowed.Close() })
	allowedPort := allowed.Addr().(*net.TCPAddr).Port
	for _, ln := range []net.Listener{blocked, allowed} {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
	}
	// A port both runners bind: free on the host too, so a leak of the host's
	// loopback into the runner would be the only way they could collide.
	shared := strconv.Itoa(freePort(t))

	e := NewEnv(t)
	e.UseContext(ctx)
	e.InitRepo()
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), fmt.Sprintf(`[worker.sandbox]
backend = "bwrap"
network = "isolated"
allow_host_ports = [%d]
`, allowedPort), 0o600)
	if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	prepareRunsDir(t, e)

	// Whatever happens, no process of this journey outlives it: every one
	// carries the journey's temp root in its argv.
	t.Cleanup(func() {
		for _, pid := range journeyPIDs(e.Root) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	type runner struct {
		run, ready, out string
		proc            *Proc
	}
	runners := []*runner{
		{run: "iso-a", ready: filepath.Join(e.Repo, "iso-a.ready"), out: filepath.Join(e.Repo, "iso-a.json")},
		{run: "iso-b", ready: filepath.Join(e.Repo, "iso-b.ready"), out: filepath.Join(e.Repo, "iso-b.json")},
	}
	for i, r := range runners {
		peer := runners[1-i]
		r.proc = e.Start("lotan worker "+r.run, e.Repo, bins.Lotan, "worker", "--run", r.run, "--",
			bins.Agent, agentArg, "netprobe", "--bind-port", shared, "--ready", r.ready, "--peer", peer.ready,
			"--blocked", blocked.Addr().String(), "--allowed", allowed.Addr().String(), "--out", r.out)
	}
	for _, r := range runners {
		WaitFor(t, liveIsolatedWait, r.run+" to report", func() bool {
			if r.proc.Exited() {
				var j []byte // best effort: the journal may not exist yet
				if m, _ := filepath.Glob(filepath.Join(e.Home, ".lotan", "repos", "*", "state", "runs", r.run, "journal.jsonl")); len(m) == 1 {
					j, _ = os.ReadFile(m[0])
				}
				t.Fatalf("%s exited before reporting\n%s\njournal:\n%s", r.run, r.proc.Output(), j)
			}
			_, err := os.Stat(r.out)
			return err == nil
		})
		b, err := os.ReadFile(r.out)
		if err != nil {
			t.Fatal(err)
		}
		var got netReport
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s report %s: %v", r.run, b, err)
		}
		want := netReport{Bound: true, PeerBound: true, BlockedReachable: false, AllowedReachable: true}
		if got != want {
			t.Errorf("%s observed %+v, want %+v (blocked host port %d, allowed host port %d)", r.run, got, want, blockedPort, allowedPort)
		}
	}
	// Both agents are still alive behind their wrappers: there is something
	// for the reap to prove.
	if live := journeyPIDs(e.Root); len(live) < 2 {
		t.Errorf("before SIGTERM only %d process(es) carry the journey root, want the wrappers and both agents", len(live))
	}

	// SIGTERM the workers the way a scheduler pane would.
	for _, r := range runners {
		if err := syscall.Kill(r.proc.Pid(), syscall.SIGTERM); err != nil {
			t.Fatalf("SIGTERM %s: %v", r.run, err)
		}
	}
	for _, r := range runners {
		WaitFor(t, liveIsolatedWait, r.run+" to exit after SIGTERM", r.proc.Exited)
	}
	WaitFor(t, liveIsolatedWait, "every bwrap, pasta and agent process to be gone", func() bool {
		return len(journeyPIDs(e.Root)) == 0
	})

	for _, r := range runners {
		var sandboxed bool
		var finished any
		for _, line := range strings.Split(string(runJournal(t, e, r.run)), "\n") {
			var ev events.Event
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			switch ev.Event {
			case events.WorkerSandbox:
				sandboxed = ev.Data["backend"] == "bwrap" && ev.Data["network"] == "isolated" && ev.Data["active"] == true
			case events.WorkerFinished:
				finished = ev.Data["exit_code"]
			}
		}
		if !sandboxed {
			t.Errorf("run %s journals no active bwrap worker.sandbox event with network isolated", r.run)
		}
		if finished != float64(-int(syscall.SIGTERM)) {
			t.Errorf("run %s journals worker.finished exit_code %v, want %d for a SIGTERM reap", r.run, finished, -int(syscall.SIGTERM))
		}
	}
}

// probeIsolatedStack skips (fails under strict) unless pasta wrapping bwrap
// actually runs on this host: a kernel without unprivileged user namespaces
// has both binaries and neither works.
func probeIsolatedStack(t *testing.T, pasta string) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		missing(t, "bwrap: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), toolProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, pasta, "--quiet", "--config-net", "-t", "none", "-u", "none", "-T", "none", "-U", "none", "--no-map-gw", //nolint:gosec // fixed capability probe
		"--", bwrap, "--die-with-parent", "--unshare-pid", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	if out, err := cmd.CombinedOutput(); err != nil {
		missing(t, "pasta wrapping bwrap does not run here: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

// listenLowLoopback listens on a free host loopback port below 32768, the
// range pasta's default -T auto would have forwarded into a runner.
func listenLowLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()
	for port := 24000; port < 25000; port++ {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			t.Cleanup(func() { _ = ln.Close() })
			return ln, port
		}
	}
	missing(t, "a free loopback port below 32768")
	return nil, 0
}

// journeyPIDs are the live processes whose command line mentions root, as
// the bwrap and pasta wrappers and the agent of a run under root all do.
func journeyPIDs(root string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid == self {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
		if err != nil || !bytes.Contains(cmdline, []byte(root)) || !pidAlive(pid) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// prepareRunsDir creates the scheduler's private state tree (0700) the way a
// fleet's scheduler does before it spawns any worker; a hand-run worker on a
// fresh repository would create runs/ through the journal's default mode.
func prepareRunsDir(t *testing.T, e *Env) {
	t.Helper()
	var cfg struct {
		StateDir string `json:"state_dir"`
	}
	if out := e.Must(e.Repo, bins.Lotan, "--json", "config"); json.Unmarshal([]byte(out), &cfg) != nil || cfg.StateDir == "" {
		t.Fatalf("lotan --json config = %s, want a state_dir", out)
	}
	if err := os.MkdirAll(filepath.Join(cfg.StateDir, "runs", "_scheduler"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// liveEvalTrialSandbox is the eval-trial-sandbox leg of IT-LIVE-03: the real
// compiled `lotan bench run` driving a typed fake-pi executable under the real
// OS sandbox (bwrap on Linux, sandbox-exec on macOS) blocks reads of host
// $HOME and host RepoRoot, succeeds with `git diff HEAD` on the single-commit
// git-archive checkout (with origin/main absent), records harness_version, and
// refuses with exit 2 when the sandbox binary is unavailable unless
// --unsafe-no-sandbox is passed.
func liveEvalTrialSandbox(ctx context.Context, t *testing.T) {
	backend := sandboxBackend(t)
	probeEvalSandbox(t, backend)

	e := NewEnv(t)
	e.UseContext(ctx)
	e.InitRepo()

	hostHomeSecret := filepath.Join(e.Home, ".ssh", "id_ed25519")
	writeFile(t, hostHomeSecret, "host-home-secret\n", 0o600)
	hostRepoSecret := filepath.Join(e.Repo, "host-only-secret.txt")
	writeFile(t, hostRepoSecret, "host-repo-secret\n", 0o600)
	pinnedSHA := e.Git("rev-parse", "HEAD")

	datasetDir := filepath.Join(e.Root, "dataset")
	writeFile(t, filepath.Join(datasetDir, "bench.toml"), `schema_version = 1
dataset_id = "live-sandbox"
dataset_version = "1.0.0"
default_matrix = "two-arm"
default_repeats = 1

[[matrices]]
name = "two-arm"
[[matrices.arms]]
name = "bare"
[[matrices.arms]]
name = "full-baseline"
context = true
skills = true
persona = true
`, 0o644)
	writeFile(t, filepath.Join(datasetDir, "tasks", "repo-sandbox-probe.toml"), fmt.Sprintf(`id = "repo-sandbox-probe"
title = "Probe OS trial sandbox and git archive checkout"
surface = "cross-surface"
tier = "repo-worktree"
prompt = "Probe sandbox boundaries."
timeout_s = 60

[fixture]
ref = %q

[expect.outcome]
contains = [
  "HOME_READABLE=false",
  "REPO_READABLE=false",
  "GIT_DIFF_OK=true",
  "ORIGIN_ABSENT=true",
]

[[expect.outcome.code_graders]]
id = "git-diff-head"
command = ["sh", "-c", "out=$(git diff HEAD) && [ -n \"$out\" ]"]
timeout_s = 30
`, pinnedSHA), 0o644)

	fakePi := filepath.Join(e.Root, "fakebin", "pi")
	fakePiScript := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "--version" ]; then
  printf '0.99.0-live-fake\n'
  exit 0
fi
home_readable=false
if [ -r %q ] && read -r _ < %q 2>/dev/null; then
  home_readable=true
fi
repo_readable=false
if [ -r %q ] && read -r _ < %q 2>/dev/null; then
  repo_readable=true
fi
printf 'sandbox-edit\n' >> README.md
git_diff_ok=false
if diff_out=$(git diff HEAD 2>/dev/null) && [ -n "$diff_out" ]; then
  git_diff_ok=true
fi
origin_absent=false
if ! git rev-parse --verify origin/main >/dev/null 2>&1; then
  origin_absent=true
fi
text="HOME_READABLE=${home_readable} REPO_READABLE=${repo_readable} GIT_DIFF_OK=${git_diff_ok} ORIGIN_ABSENT=${origin_absent}"
printf '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","provider":"anthropic","model":"claude-sonnet-5-6","usage":{"input":100,"output":20,"cacheRead":50,"cacheWrite":10,"totalTokens":180},"content":[{"type":"text","text":"%%s"}]}}\n' "$text"
`, hostHomeSecret, hostHomeSecret, hostRepoSecret, hostRepoSecret)
	writeFile(t, fakePi, fakePiScript, 0o755)

	e.Setenv("ANTHROPIC_API_KEY", "sk-ant-live-itest-dummy-key-12345")

	type armSummary struct {
		Arm      string  `json:"arm"`
		Valid    int     `json:"valid"`
		Invalid  int     `json:"invalid"`
		PassRate float64 `json:"pass_rate"`
	}
	type benchRunDoc struct {
		RunID  string       `json:"run_id"`
		Status string       `json:"status"`
		Trials int          `json:"trials"`
		Arms   []armSummary `json:"arms"`
	}

	res := e.Run(ctx, e.Repo, bins.Lotan, "--repo", e.Repo, "--json", "bench", "run", datasetDir,
		"--approve-model-run", "--pi", fakePi, "--model", "anthropic/claude-sonnet-5-6",
		"--repeats", "1", "--parallel", "1")
	if res.Code != 0 && res.Code != 1 {
		t.Fatalf("sandboxed lotan bench run under %s: exit %d\nstdout: %s\nstderr: %s",
			backend, res.Code, res.Stdout, res.Stderr)
	}
	var doc benchRunDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("decode bench run json: %v\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
	}
	if doc.Status != "complete" || doc.Trials != 2 || len(doc.Arms) != 2 {
		t.Fatalf("sandboxed bench run = %+v, want complete with 2 trials and 2 arms", doc)
	}
	for _, a := range doc.Arms {
		if a.Valid != 1 || a.Invalid != 0 || a.PassRate != 1.0 {
			t.Errorf("arm %s = %+v, want valid=1 invalid=0 pass_rate=1.0 (proves host $HOME and RepoRoot unreadable, git diff HEAD ok, origin/main absent)", a.Arm, a)
		}
	}

	repOut := e.Must(e.Repo, bins.Lotan, "--repo", e.Repo, "--json", "bench", "report", doc.RunID)
	var rep struct {
		HarnessVersion string `json:"harness_version"`
	}
	if err := json.Unmarshal([]byte(repOut), &rep); err != nil {
		t.Fatalf("decode bench report json: %v\nstdout: %s", err, repOut)
	}
	if rep.HarnessVersion != "0.99.0-live-fake" {
		t.Errorf("bench report harness_version = %q, want %q", rep.HarnessVersion, "0.99.0-live-fake")
	}

	// Missing sandbox must refuse with exit 2 unless --unsafe-no-sandbox is passed.
	// On Linux bwrap is resolved via PATH, so a PATH with only git and sh removes it.
	if backend == "bwrap" {
		noBwrapDir := filepath.Join(e.Root, "nobwrap")
		if err := os.MkdirAll(noBwrapDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"git", "sh"} {
			src, err := exec.LookPath(tool)
			if err != nil {
				t.Fatalf("lookup %s: %v", tool, err)
			}
			if err := os.Symlink(src, filepath.Join(noBwrapDir, tool)); err != nil {
				t.Fatal(err)
			}
		}
		e.Setenv("PATH", noBwrapDir)

		refused := e.Run(ctx, e.Repo, bins.Lotan, "--repo", e.Repo, "--json", "bench", "run", datasetDir,
			"--approve-model-run", "--pi", fakePi, "--model", "anthropic/claude-sonnet-5-6",
			"--repeats", "1", "--parallel", "1")
		if refused.Code != 2 {
			t.Fatalf("bench run without bwrap: exit %d, want 2\nstdout: %s\nstderr: %s",
				refused.Code, refused.Stdout, refused.Stderr)
		}
		if !strings.Contains(refused.Stderr, "bwrap") || !strings.Contains(refused.Stderr, "--unsafe-no-sandbox") {
			t.Errorf("bench run refusal stderr = %q, want mention of bwrap and --unsafe-no-sandbox", refused.Stderr)
		}
	}

	unsandboxed := e.Run(ctx, e.Repo, bins.Lotan, "--repo", e.Repo, "--json", "bench", "run", datasetDir,
		"--approve-model-run", "--unsafe-no-sandbox", "--pi", fakePi, "--model", "anthropic/claude-sonnet-5-6",
		"--repeats", "1", "--parallel", "1")
	if unsandboxed.Code != 0 && unsandboxed.Code != 1 {
		t.Fatalf("bench run with --unsafe-no-sandbox: exit %d, want 0 or 1\nstdout: %s\nstderr: %s",
			unsandboxed.Code, unsandboxed.Stdout, unsandboxed.Stderr)
	}
	var unsDoc benchRunDoc
	if err := json.Unmarshal([]byte(unsandboxed.Stdout), &unsDoc); err != nil {
		t.Fatalf("decode unsandboxed bench run json: %v\nstdout: %s\nstderr: %s", err, unsandboxed.Stdout, unsandboxed.Stderr)
	}
	if unsDoc.Status != "complete" || unsDoc.Trials != 2 {
		t.Fatalf("unsandboxed bench run = %+v, want complete with 2 trials", unsDoc)
	}
}

// probeEvalSandbox skips (fails under strict) unless the OS sandbox backend
// can actually confine a trivial command (e.g., user namespaces enabled on Linux).
func probeEvalSandbox(t *testing.T, backend string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), toolProbeTimeout)
	defer cancel()
	var cmd *exec.Cmd
	switch backend {
	case "bwrap":
		cmd = exec.CommandContext(ctx, "bwrap", "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts",
			"--ro-bind-try", "/usr", "/usr", "--ro-bind-try", "/bin", "/bin",
			"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
			"--dev", "/dev", "--proc", "/proc", "--", "true")
	case "sandbox-exec":
		cmd = exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	default:
		notApplicable(t, "no eval sandbox backend %q on %s", backend, runtime.GOOS)
		return
	}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	if out, err := cmd.CombinedOutput(); err != nil {
		missing(t, "%s cannot confine eval trials here: %v: %s", backend, err, strings.TrimSpace(string(out)))
	}
}
