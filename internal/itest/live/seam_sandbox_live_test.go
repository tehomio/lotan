//go:build integration_live

package itestlive_test

// IT-LIVE-03: the compiled `lotan worker` wrapping a real agent in the real
// OS sandbox — bwrap on Linux, Seatbelt (sandbox-exec) on macOS — under
// network = "proxy-only". The agent is this test binary (agentArg), which
// probes what the sandbox lets it read, write and reach and reports it.
// internal/sandbox's own live tests drive the wrapper library directly; this
// journey proves the binary wires config, credential opt-ins and the proxy
// relay into it end to end.

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	if len(args) == 0 || args[0] != "probe" {
		fmt.Fprintln(os.Stderr, "itest live agent: usage: probe --out <file> --home <dir> --git-dir <dir> --upstream <host:port>")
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
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-03",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/worker/spec.md#In-sandbox Git escape hardening",
			"openspec/specs/lotan/configuration/spec.md#Sandbox proxy URL and credential opt-in configuration",
			"openspec/specs/lotan/worker/spec.md#Private home root and expanded credential confinement",
			"openspec/specs/lotan/worker/spec.md#Cross-platform proxy-only sandbox network relay",
		},
		MaxDuration: 2 * time.Minute,
	})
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

	// A fleet's scheduler has created the private state tree (0700) before
	// it spawns any worker; a hand-run worker on a fresh repository would
	// create runs/ through the journal's default mode instead.
	var cfg struct {
		StateDir string `json:"state_dir"`
	}
	if out := e.Must(e.Repo, bins.Lotan, "--json", "config"); json.Unmarshal([]byte(out), &cfg) != nil || cfg.StateDir == "" {
		t.Fatalf("lotan --json config = %s, want a state_dir", out)
	}
	if err := os.MkdirAll(filepath.Join(cfg.StateDir, "runs", "_scheduler"), 0o700); err != nil {
		t.Fatal(err)
	}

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
