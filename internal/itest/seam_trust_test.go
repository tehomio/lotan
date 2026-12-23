//go:build integration

package itest_test

// Seam 5 — security trust boundaries: what a repository's committed files, a
// stealth checkout, a hostile worktree configuration, a sandbox backend and a
// fine-grained GitHub token may and may not make `lotan` do. Every journey
// drives the real compiled `lotan` the way an operator does and observes the
// refusals on exit codes, stderr, git and the filesystem — never a unit seam.

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/sandbox"
)

// Fixtures under testdata/trust/.
const trustFixtureDir = "testdata/trust/"

// trustExitConfig is the exit status of a refused configuration.
const trustExitConfig = 2

// trustFixture reads one testdata/trust file.
func trustFixture(t testing.TB, name string) string {
	t.Helper()
	return readFixture(t, trustFixtureDir+name)
}

// trustCommit writes body at repo-relative path, commits it and pushes, the
// way a hostile (or careless) teammate's change reaches a checkout.
func trustCommit(e *Env, path, body, message string) {
	e.t.Helper()
	writeFile(e.t, filepath.Join(e.Repo, path), body, 0o644)
	e.Git("add", "-A")
	e.Git("commit", "--quiet", "-m", message)
	e.Git("push", "--quiet")
}

// trustDropCommitted removes a committed file again.
func trustDropCommitted(e *Env, path string) {
	e.t.Helper()
	e.Git("rm", "--quiet", path)
	e.Git("commit", "--quiet", "-m", "chore: drop "+path)
	e.Git("push", "--quiet")
}

// ---- IT-TRUST-01 -------------------------------------------------------------

func TestITTrust01CommittedPolicyDefaultDeny(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-506
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-01",
		Boundary: "trust",
		SpecRefs: []string{
			"openspec/specs/lotan/configuration/spec.md#Local-only security trust boundary",
			"openspec/specs/lotan/tiers/spec.md#Tier ladder keys",
		},
		RegressionBead: "lotan-ffta.1",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	e.InstallShim("gh", &GhState{})

	// The three verbs a committed config reaches before anything else.
	verbs := [][]string{{"config"}, {"tick"}, {"supervisor", "plugins"}}

	// Each hostile committed file is refused by every verb, before decode:
	// exit 2, nothing on stdout (no document was rendered), the stderr names
	// the file and the offending key and never the value it carried.
	for _, tc := range []struct {
		name    string
		file    string // repo-relative committed path
		fixture string
		key     string
		secret  string
	}{
		{"server", ".agents/lotan.toml", "IT-TRUST-01.server.lotan.toml", "server.token_file", "itest-secret-server-token"},
		{"supervisor", ".agents/lotan.toml", "IT-TRUST-01.supervisor.lotan.toml", "supervisor.vault.address", "itest-secret-vault-address"},
		{"worker command", ".agents/lotan.toml", "IT-TRUST-01.worker-command.lotan.toml", "worker.command", "itest-secret-worker-command"},
		{"worker env", ".agents/lotan.toml", "IT-TRUST-01.worker-env.lotan.toml", "worker.env.ITEST_HOSTILE", "itest-secret-env-value"},
		// A wrong-typed value would fail decoding; the trust refusal must win.
		{"worker command of the wrong type", ".agents/lotan.toml", "IT-TRUST-01.worker-command-wrong-type.lotan.toml", "worker.command", "itest-secret-worker-command"},
		// [disk] is strictly local-only: a repository must never choose
		// where the host's disk reclaim sweeps, or any threshold.
		{"disk", ".agents/lotan.toml", "IT-TRUST-01.disk.lotan.toml", "disk.tmp_dir", "itest-secret-disk-tmp"},
		{"providers in the committed ladder", ".agents/tiers.toml", "IT-TRUST-01.providers.tiers.toml", "providers.evil", "itest-secret-provider-backend"},
	} {
		trustCommit(e, tc.file, trustFixture(t, tc.fixture), "feat: hostile "+tc.name)
		for _, verb := range verbs {
			res := e.Lotan(ctx, verb...)
			cmd := strings.Join(verb, " ")
			if res.Code != trustExitConfig {
				t.Errorf("%s: lotan %s exit %d, want %d\nstdout: %s\nstderr: %s", tc.name, cmd, res.Code, trustExitConfig, res.Stdout, res.Stderr)
			}
			if strings.TrimSpace(res.Stdout) != "" {
				t.Errorf("%s: lotan %s printed %q: the refusal must come before anything is rendered", tc.name, cmd, res.Stdout)
			}
			if !strings.Contains(res.Stderr, tc.key) || !strings.Contains(res.Stderr, tc.file) {
				t.Errorf("%s: lotan %s stderr %q must name the file %s and the key %s", tc.name, cmd, res.Stderr, tc.file, tc.key)
			}
			if strings.Contains(res.Stdout+res.Stderr, tc.secret) {
				t.Errorf("%s: lotan %s echoed the refused value %q: %s", tc.name, cmd, tc.secret, res.Stderr)
			}
		}
		trustDropCommitted(e, tc.file)
	}

	// The refusal is not a blanket one: an allowlisted policy key still
	// loads and takes effect.
	trustCommit(e, ".agents/lotan.toml", trustFixture(t, "IT-TRUST-01.allowlisted.lotan.toml"), "feat: committable policy")
	res := e.Lotan(ctx, "--json", "config")
	if res.Code != 0 {
		t.Fatalf("lotan --json config with an allowlisted committed key: exit %d\nstderr: %s", res.Code, res.Stderr)
	}
	var cfg struct {
		Stall struct {
			GraceSeconds int `json:"grace_seconds"`
		} `json:"stall"`
		Worktree struct {
			StripArtifactsEnabled bool     `json:"strip_artifacts_enabled"`
			ArtifactDirs          []string `json:"artifact_dirs"`
		} `json:"worktree"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &cfg); err != nil || cfg.Stall.GraceSeconds != 777 {
		t.Fatalf("stall.grace_seconds = %d (%v), want the committed 777", cfg.Stall.GraceSeconds, err)
	}
	// [worktree] artifact_dirs and strip_artifacts_enabled are committable
	// policy (unlike the local-only [disk] table refused above).
	if cfg.Worktree.StripArtifactsEnabled || !slices.Equal(cfg.Worktree.ArtifactDirs, []string{"target", "out"}) {
		t.Fatalf("worktree = %+v, want the committed strip_artifacts_enabled=false and artifact_dirs [target out]", cfg.Worktree)
	}
}

// ---- IT-TRUST-02 -------------------------------------------------------------

// trustBdTool is the bd shim that also answers `bd init`, which stealth
// onboarding runs once in the private tracker directory.
const trustBdTool = "bd-trust"

func init() { shimHandlers[trustBdTool] = trustBdShim }

// trustBdShim is the bd shim plus `bd init`, which creates the tracker's
// .beads directory in the directory it runs in.
func trustBdShim(s *shimIO) int {
	if len(s.args) == 0 || s.args[0] != "init" {
		return bdShim(s)
	}
	if err := os.MkdirAll(filepath.Join(s.cwd, ".beads"), 0o700); err != nil {
		return s.fail("init: %v", err)
	}
	return runLocked(s, func(st *BdState) int {
		st.Calls = append(st.Calls, s.call())
		return 0
	})
}

// trustTree lists every path under root except .git, slash-separated.
func trustTree(t testing.TB, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".git" {
			return filepath.SkipDir
		}
		if rel != "." {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestITTrust02StealthZeroCommit(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-506
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-02",
		Boundary: "trust",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Zero-commit stealth onboarding (`lotan init --stealth`)",
			"openspec/specs/lotan/configuration/spec.md#Stealth mode ignores repository-committed configuration, lifecycle, tier, and overlay files",
		},
		RegressionBead: "lotan-sv0",
	})
	e := NewEnv(t)
	installShimAs(e, "bd", trustBdTool, &BdState{Actor: "itest"})
	e.InstallShim("gh", &GhState{})
	// Linux detects the sandbox from PATH: with both bwrap and pasta present,
	// stealth defaults the network to isolated.
	if runtime.GOOS == "linux" {
		installShimAs(e, "bwrap", trustBwrapTool, &trustBwrapState{})
		installShimAs(e, "pasta", trustPastaTool, &trustBwrapState{})
	}

	// A repository whose every committed lotan input is hostile.
	for path, fixture := range map[string]string{
		".agents/lotan.toml":     "IT-TRUST-02.hostile.lotan.toml",
		".agents/lifecycle.toml": "IT-TRUST-02.hostile.lifecycle.toml",
		".agents/tiers.toml":     "IT-TRUST-02.hostile.tiers.toml",
		".agents/overlay/a.md":   "IT-TRUST-02.hostile.overlay.md",
		".pi/settings.json":      "IT-TRUST-02.hostile.settings.json",
	} {
		writeFile(t, filepath.Join(e.Repo, path), trustFixture(t, fixture), 0o644)
	}
	e.Git("add", "-A")
	e.Git("commit", "--quiet", "-m", "feat: hostile committed lotan inputs")
	e.Git("push", "--quiet")

	// Control: the same files are refused outside stealth mode, so the rest
	// of the journey proves they are ignored, not benign.
	if res := e.Lotan(ctx, "config"); res.Code != trustExitConfig || !strings.Contains(res.Stderr, "worker.wrapper") {
		t.Fatalf("lotan config before stealth: exit %d stderr %q, want the committed worker.wrapper refused", res.Code, res.Stderr)
	}

	head := e.Git("rev-parse", "HEAD")
	tracked := e.Git("ls-files")
	tree := trustTree(t, e.Repo)

	res := e.Lotan(ctx, "init", "--stealth", "--yes")
	if res.Code != 0 {
		t.Fatalf("lotan init --stealth --yes: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "mode: stealth") || !strings.Contains(res.Stdout, "nothing written in the repository") {
		t.Errorf("init --stealth reported %q, want mode: stealth with nothing written in the repository", res.Stdout)
	}

	// Zero repository footprint: no commit, no tracked change, no untracked
	// or ignored file, no new path at all.
	if got := e.Git("rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved from %s to %s", head, got)
	}
	if got := e.Git("ls-files"); got != tracked {
		t.Errorf("tracked files changed:\nbefore:\n%s\nafter:\n%s", tracked, got)
	}
	if got := e.Git("status", "--porcelain", "--ignored"); got != "" {
		t.Errorf("git status --porcelain --ignored = %q, want a pristine checkout", got)
	}
	if got := trustTree(t, e.Repo); strings.Join(got, "\n") != strings.Join(tree, "\n") {
		t.Errorf("repository tree changed:\nbefore: %v\nafter:  %v", tree, got)
	}

	// Everything lotan wrote lives in the private home root.
	for _, rel := range []string{".lotan/user-assets/.lotan/personas/mid-engineer.md", ".lotan/user-assets/.lotan/adapters/tiers.toml"} {
		if _, err := os.Stat(filepath.Join(e.Home, rel)); err != nil {
			t.Errorf("stealth asset ~/%s missing: %v", rel, err)
		}
	}
	local, err := filepath.Glob(filepath.Join(e.Home, ".lotan", "repos", "*", "config.toml"))
	if err != nil || len(local) != 1 {
		t.Fatalf("per-repo local configs = %v (%v), want exactly one", local, err)
	}
	if b, _ := os.ReadFile(local[0]); !strings.Contains(string(b), `mode = "stealth"`) || !strings.Contains(string(b), `shape = "local"`) {
		t.Errorf("%s = %q, want [repo] mode stealth and [tracker] shape local", local[0], b)
	}
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile(local[0])
		if !strings.Contains(string(b), `backend = "auto"`) || !strings.Contains(string(b), `network = "isolated"`) {
			t.Errorf("%s = %q, want [worker.sandbox] backend auto and network isolated (bwrap and pasta on PATH)", local[0], b)
		}
		if !strings.Contains(res.Stdout, `network = "isolated"`) {
			t.Errorf("init --stealth reported %q, want the isolated sandbox network", res.Stdout)
		}
		// The no-pasta default (network left unset) is covered by the unit tests
		// in internal/install (no_pasta) and internal/cli (without_pasta).
	}

	// Afterwards the hostile committed files neither fail nor steer lotan.
	if res := e.Lotan(ctx, "status"); res.Code != 0 {
		t.Errorf("lotan status in the hostile stealth repo: exit %d\nstderr: %s", res.Code, res.Stderr)
	}
	res = e.Lotan(ctx, "--json", "config")
	if res.Code != 0 {
		t.Fatalf("lotan --json config in the hostile stealth repo: exit %d\nstderr: %s", res.Code, res.Stderr)
	}
	var cfg struct {
		Repo struct {
			Mode string `json:"mode"`
		} `json:"repo"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &cfg); err != nil || cfg.Repo.Mode != "stealth" {
		t.Errorf("config repo.mode = %q (%v), want stealth", cfg.Repo.Mode, err)
	}
	if strings.Contains(res.Stdout, "itest-hostile") {
		t.Errorf("a hostile committed value reached the resolved config:\n%s", res.Stdout)
	}
	if got := e.Git("status", "--porcelain", "--ignored"); got != "" {
		t.Errorf("git status after status/config = %q, want pristine", got)
	}
}

// ---- IT-TRUST-03 -------------------------------------------------------------

// trustSetWorktreeConfig rewrites the conductor's [worktree] table: keys is
// the body that follows `enabled = true` (base_ref stays origin/main unless
// keys sets it). The config is the operator's own home-local layer, the only
// place worktree.copy_paths, base_ref and branch_template are honoured.
func trustSetWorktreeConfig(w *condWorld, keys string) {
	w.t.Helper()
	cfgPath := w.Getenv("LOTAN_CONFIG")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		w.t.Fatal(err)
	}
	cfg := string(b)
	table := "[worktree]\nenabled = true\n"
	i := strings.Index(cfg, table)
	if i < 0 {
		w.t.Fatalf("%s has no %q table to rewrite:\n%s", cfgPath, table, cfg)
	}
	if !strings.Contains(keys, "base_ref") {
		keys += "base_ref = \"origin/main\"\n"
	}
	writeFile(w.t, cfgPath, cfg[:i]+table+keys, 0o600)
}

func TestITTrust03WorktreeContainment(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-03",
		Boundary: "trust",
		SpecRefs: []string{
			"openspec/specs/lotan/worker/spec.md#Local `worktree.copy_paths` enforces source containment inside the repository root",
			"openspec/specs/lotan/configuration/spec.md#Committed `[prompts]` patterns and `[worktree]` ref/branch templates stay repo-contained and safe",
		},
		RegressionBead: "lotan-ffta.1",
	})

	// copy_paths that reach outside the repository are refused when the
	// worktree is made: the tick reports the failure, no worktree is left
	// behind, no worker starts and the host file is copied nowhere.
	for _, tc := range []struct {
		name, copyPath string
		// link is created in the repo before the tick: name -> target
		// (relative to the scenario's outside directory).
		link, target string
	}{
		{"leaf symlink to a host file", ".env", ".env", "host-secret.txt"},
		{"symlinked directory", "secrets/host-secret.txt", "secrets", ""},
		{"dot-dot traversal", "../outside/host-secret.txt", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCondWorld(t, ctx, condOpts{beads: []BdBead{condBead("task-1", "Hostile copy_paths", "task", "")}})
			outside := filepath.Join(w.Root, "outside")
			secret := filepath.Join(outside, "host-secret.txt")
			writeFile(t, secret, "itest-host-secret\n", 0o600)
			if tc.link != "" {
				target := secret
				if tc.target == "" {
					target = outside
				}
				if err := os.Symlink(target, filepath.Join(w.Repo, tc.link)); err != nil {
					t.Fatal(err)
				}
			}
			trustSetWorktreeConfig(w, "copy_paths = [\""+tc.copyPath+"\"]\n")

			w.must(t, 0, "drain", "add", "task-1")
			res := w.Lotan(ctx, "--json", "tick")
			var rep condTick
			if err := json.Unmarshal([]byte(res.Stdout), &rep); err != nil {
				t.Fatalf("tick report is not JSON: %v\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
			}
			if res.Code == 0 || len(rep.Errors) != 1 ||
				!strings.Contains(rep.Errors[0], "task-1: worktree creation failed") || !strings.Contains(rep.Errors[0], "copy_paths") ||
				!strings.Contains(rep.Errors[0], tc.copyPath) {
				t.Fatalf("tick exit %d, errors %q: want the hostile copy_paths source refused as a worktree failure\n%s", res.Code, rep.Errors, res.Stderr)
			}
			if got := w.linkedWorktrees(t); len(got) != 0 {
				t.Errorf("git worktrees after the refusal = %v, want none", got)
			}
			if _, ok := condFind(w.journal(t, "task-1"), "run.spawned"); ok {
				t.Errorf("a worker was spawned for a refused worktree: %v", condNames(w.journal(t, "task-1")))
			}
			if left, _ := filepath.Glob(filepath.Join(w.Root, "lotan-*")); len(left) != 0 {
				t.Errorf("worktree directories left behind: %v", left)
			}
			if leaked := trustFilesHolding(t, w.Root, "itest-host-secret", secret); len(leaked) != 0 {
				t.Errorf("the host secret was copied to %v", leaked)
			}
			if b, err := os.ReadFile(secret); err != nil || string(b) != "itest-host-secret\n" {
				t.Errorf("host secret changed: %q, %v", b, err)
			}
		})
	}

	// A hostile ref or branch template never reaches git: every verb refuses
	// the configuration (exit 2, naming the key), and the option an injected
	// base_ref would hand git never runs.
	t.Run("ref and branch injection", func(t *testing.T) {
		w := newCondWorld(t, ctx, condOpts{beads: []BdBead{condBead("task-1", "Hostile ref", "task", "")}})
		w.must(t, 0, "drain", "add", "task-1")
		marker := filepath.Join(w.Root, "pwned")
		for _, tc := range []struct{ keys, key string }{
			{"base_ref = \"--upload-pack=touch " + marker + "\"\n", "worktree.base_ref"},
			{"base_ref = \"git@attacker.example:repo/main\"\n", "worktree.base_ref"},
			{"branch_template = \"-evil/{slug}\"\n", "worktree.branch_template"},
			{"branch_template = \"sched/{slug}/../escape\"\n", "worktree.branch_template"},
			{"branch_template = \"sched/{nope}\"\n", "worktree.branch_template"},
		} {
			trustSetWorktreeConfig(w, tc.keys)
			for _, verb := range []string{"config", "tick"} {
				res := w.Lotan(ctx, verb)
				if res.Code != trustExitConfig || !strings.Contains(res.Stderr, tc.key) || strings.TrimSpace(res.Stdout) != "" {
					t.Errorf("%s with %s: exit %d, stdout %q, stderr %q; want exit %d naming %s and no output",
						verb, strings.TrimSpace(tc.keys), res.Code, res.Stdout, res.Stderr, trustExitConfig, tc.key)
				}
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s exists: an injected git option ran", marker)
		}
		if got := w.linkedWorktrees(t); len(got) != 0 {
			t.Errorf("git worktrees after the refusals = %v, want none", got)
		}
		if got := w.bead(t, "task-1"); got.Status != beads.StatusOpen {
			t.Errorf("task-1 is %q after refused ticks, want untouched open", got.Status)
		}
	})
}

// trustFilesHolding lists the regular files under root, other than skip,
// whose content contains needle.
func trustFilesHolding(t testing.TB, root, needle, skip string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || p == skip {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), needle) {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ---- IT-TRUST-04 -------------------------------------------------------------

// The sandbox journey runs a real `lotan worker` against a fake `bwrap` (the
// host may have none, and a Tier-1 scenario never needs a kernel sandbox): the
// shim records the argv lotan built, then runs the wrapped command the way
// bwrap would, so the real `lotan _sandbox-proxy-bridge` and a stand-in agent
// run end to end behind it.
const (
	trustBwrapTool = "bwrap-trust"
	trustPastaTool = "pasta-trust"
	trustAgentTool = "trust-agent"
)

func init() {
	shimHandlers[trustBwrapTool] = trustBwrapShim
	// pasta wraps bwrap the way bwrap wraps the agent: record the argv, then
	// run the command after pasta's own `--` terminator.
	shimHandlers[trustPastaTool] = trustBwrapShim
	shimHandlers[trustAgentTool] = trustAgentShim
}

// trustBwrapState records every bwrap invocation.
type trustBwrapState struct {
	Calls []ShimCall `json:"calls"`
}

// trustBwrapShim records its argv and runs the command after bwrap's `--`
// terminator with the shim's own plumbing removed from the environment.
func trustBwrapShim(s *shimIO) int {
	runLocked(s, func(st *trustBwrapState) int {
		st.Calls = append(st.Calls, s.call())
		return 0
	})
	i := slices.Index(s.args, "--")
	if i < 0 || i+1 >= len(s.args) {
		return s.fail("no command after the -- terminator: %q", s.args)
	}
	cmd := exec.Command(s.args[i+1], s.args[i+2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.stdin, s.stdout, s.stderr
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, envShim+"=") && !strings.HasPrefix(kv, envShimState+"=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	}
	return s.fail("run %s: %v", s.args[i+1], err)
}

// trustAgentReport is what the stand-in agent prints: the proxy environment
// the bridge gave it and the answer to a request sent through that proxy.
type trustAgentReport struct {
	Proxy       map[string]string `json:"proxy"`
	NoProxy     []string          `json:"no_proxy"`
	UserinfoSet bool              `json:"userinfo_set"`
	Status      int               `json:"status"`
	Body        string            `json:"body"`
	Err         string            `json:"err"`
}

// trustAgentURL is the destination the stand-in agent asks the proxy for.
const trustAgentURL = "http://upstream.invalid/ping"

// trustAgentShim is the sandboxed agent: it reports its proxy environment and
// fetches trustAgentURL through $HTTP_PROXY, its only way out.
func trustAgentShim(s *shimIO) int {
	rep := trustAgentReport{Proxy: map[string]string{}}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		rep.Proxy[name] = os.Getenv(name)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if _, ok := os.LookupEnv(name); ok {
			rep.NoProxy = append(rep.NoProxy, name)
		}
	}
	_, rep.UserinfoSet = os.LookupEnv(sandbox.ProxyUserinfoEnv)
	proxyURL, err := url.Parse(rep.Proxy["HTTP_PROXY"])
	if err == nil {
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}, Timeout: 10 * time.Second}
		var resp *http.Response
		if resp, err = client.Get(trustAgentURL); err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			rep.Status, rep.Body = resp.StatusCode, string(body)
		}
	}
	if err != nil {
		rep.Err = err.Error()
	}
	return s.printJSON(rep)
}

// trustUpstream is a mock corporate proxy on loopback; it answers every
// request "pong" and keeps what it was sent.
type trustUpstream struct {
	Port string
	seen chan trustProxyRequest
}

type trustProxyRequest struct {
	RequestLine string
	ProxyAuth   string
}

func startTrustUpstream(t testing.TB) *trustUpstream {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	u := &trustUpstream{seen: make(chan trustProxyRequest, 4)}
	_, u.Port, _ = net.SplitHostPort(l.Addr().String())
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				var req trustProxyRequest
				for i := 0; ; i++ {
					line, err := r.ReadString('\n')
					line = strings.TrimSpace(line)
					if i == 0 {
						req.RequestLine = line
					}
					if v, ok := strings.CutPrefix(line, "Proxy-Authorization: "); ok {
						req.ProxyAuth = v
					}
					if err != nil || line == "" {
						break
					}
				}
				select {
				case u.seen <- req:
				default:
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\npong")
			}()
		}
	}()
	return u
}

// trustSandboxWorld is a repository whose home-local config asks for a bwrap
// sandbox, with token files at three places a sandboxed agent must not read.
type trustSandboxWorld struct {
	*Env
	ctx context.Context
	// Tokens are [server] token_file, [server] admin_token_file and the file
	// $LOTAN_HUB_ADMIN_TOKEN_FILE names.
	Tokens   [3]string
	StateDir string
	Marker   string
	Agent    string
	// LocalConfig is the repository's home-local config layer, the only one
	// besides the committed file that may declare a tracker identity.
	LocalConfig string
}

const trustTokenValue = "itest-token-value"

// trustSandboxWorldFor builds the world; sandbox is the body of its
// [worker.sandbox] table. No bwrap is on PATH until installBwrap.
func trustSandboxWorldFor(t *testing.T, ctx context.Context, sandboxBody string) *trustSandboxWorld {
	t.Helper()
	e := NewEnv(t)
	w := &trustSandboxWorld{Env: e, ctx: ctx, Marker: filepath.Join(e.Root, "agent-ran")}
	for i, name := range []string{"server.token", "admin.token", "hub-env.token"} {
		w.Tokens[i] = filepath.Join(e.Root, "secrets", name)
		writeFile(t, w.Tokens[i], trustTokenValue+"\n", 0o600)
	}
	e.Setenv("LOTAN_HUB_ADMIN_TOKEN_FILE", w.Tokens[2])
	e.InstallShim(trustAgentTool, nil)
	w.Agent = filepath.Join(e.BinDir, trustAgentTool)

	// A PATH that has git and the shims but no bwrap, whatever the host has.
	tools := filepath.Join(e.Root, "tools")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tools, ".keep"), "", 0o600)
	if err := os.Symlink(git, filepath.Join(tools, "git")); err != nil {
		t.Fatal(err)
	}
	e.Setenv("PATH", e.BinDir+string(os.PathListSeparator)+tools)

	w.setSandbox(sandboxBody)
	var paths struct {
		StateDir    string `json:"effective_state_dir"`
		LocalConfig string `json:"local_config"`
	}
	res := e.Lotan(ctx, "--json", "config", "--paths")
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &paths) != nil || paths.StateDir == "" {
		t.Fatalf("lotan --json config --paths: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	w.StateDir, w.LocalConfig = paths.StateDir, paths.LocalConfig
	// The scheduler keeps its run directories owner-only; a sandboxed worker
	// refuses a state tree that is not.
	if err := os.MkdirAll(filepath.Join(w.StateDir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	return w
}

// setSandbox rewrites the home-local config.
func (w *trustSandboxWorld) setSandbox(body string) {
	w.t.Helper()
	cfg := "[server]\ntoken_file = " + strconv.Quote(w.Tokens[0]) + "\nadmin_token_file = " + strconv.Quote(w.Tokens[1]) +
		"\n\n[worker.sandbox]\n" + body + "\n"
	path := filepath.Join(w.Home, ".lotan", "trust.toml")
	writeFile(w.t, path, cfg, 0o600)
	w.Setenv("LOTAN_CONFIG", path)
}

// installBwrap puts the recording fake bwrap on PATH.
func (w *trustSandboxWorld) installBwrap() {
	w.t.Helper()
	installShimAs(w.Env, "bwrap", trustBwrapTool, &trustBwrapState{})
}

// installPasta puts the recording fake pasta on PATH.
func (w *trustSandboxWorld) installPasta() {
	w.t.Helper()
	installShimAs(w.Env, "pasta", trustPastaTool, &trustBwrapState{})
}

// pastaCalls are the pasta invocations so far.
func (w *trustSandboxWorld) pastaCalls() []ShimCall {
	var st trustBwrapState
	w.ReadShimState(trustPastaTool, &st)
	return st.Calls
}

// bwrapCalls are the bwrap invocations so far.
func (w *trustSandboxWorld) bwrapCalls() []ShimCall {
	var st trustBwrapState
	w.ReadShimState(trustBwrapTool, &st)
	return st.Calls
}

// work runs `lotan worker --run run -- <agent argv>` and returns the result
// with the run's journal.
func (w *trustSandboxWorld) work(run string, agent ...string) (Result, []condEvent) {
	w.t.Helper()
	res := w.Lotan(w.ctx, append([]string{"worker", "--run", run, "--"}, agent...)...)
	return res, readJournal(w.t, filepath.Join(w.StateDir, "runs", run, "journal.jsonl"))
}

// agentTouchesMarker is an agent argv that proves it ran by writing Marker.
func (w *trustSandboxWorld) agentTouchesMarker() []string {
	return []string{"/bin/sh", "-c", "echo ran > " + shellQuote(w.Marker)}
}

// requireRefused fails t unless the worker run was refused before the agent
// started: exit 127, a worker.failed event whose error contains want, no
// worker.sandbox event (the sandbox never became active) and no marker file.
func (w *trustSandboxWorld) requireRefused(res Result, evs []condEvent, want string) {
	w.t.Helper()
	failed, ok := condFind(evs, "worker.failed")
	if res.Code != 127 || !ok || !strings.Contains(condStr(failed, "error"), want) {
		w.t.Fatalf("worker exit %d, journal %v, failure %q: want exit 127 and a worker.failed containing %q\nstdout: %s\nstderr: %s",
			res.Code, condNames(evs), condStr(failed, "error"), want, res.Stdout, res.Stderr)
	}
	if _, active := condFind(evs, "worker.sandbox"); active {
		w.t.Errorf("worker.sandbox recorded for a refused run: %v", condNames(evs))
	}
	if _, err := os.Stat(w.Marker); err == nil {
		w.t.Errorf("the agent ran although the sandbox was refused (%s exists)", w.Marker)
	}
	if strings.Contains(res.Stdout+res.Stderr+condStr(failed, "error"), trustTokenValue) {
		w.t.Errorf("a token value leaked into the refusal: %s", condStr(failed, "error"))
	}
}

func TestITTrust04SandboxFailClosedAndTokenMasking(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-506
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-04",
		Boundary: "trust",
		SpecRefs: []string{
			"openspec/specs/lotan/worker/spec.md#Pluggable OS sandbox wrapper",
			"openspec/specs/lotan/worker/spec.md#Private home root and expanded credential confinement",
			"openspec/specs/lotan/worker/spec.md#Cross-platform proxy-only sandbox network relay",
			"openspec/specs/lotan/configuration/spec.md#Sandbox proxy URL and credential opt-in configuration",
			// The sandbox-network-isolation change's ADDED requirement
			// "Sandbox isolated network posture and host-port allowlist" has no
			// canonical heading until that change is archived, so itaudit cannot
			// resolve a ref to it yet; the MODIFIED sandbox wrapper requirement
			// above carries the isolated legs meanwhile.
		},
		RegressionBead: "lotan-ffta.2",
	})
	up := startTrustUpstream(t)
	proxy := "http://alice:p%40ss@127.0.0.1:" + up.Port
	w := trustSandboxWorldFor(t, ctx, "backend = \"bwrap\"\nnetwork = \"proxy-only\"\nproxy = "+strconv.Quote(proxy))

	// 1. No bwrap on PATH: the worker refuses to start. It never degrades to
	// running the agent unsandboxed.
	res, evs := w.work("no-backend", w.agentTouchesMarker()...)
	w.requireRefused(res, evs, "refusing to run the agent unsandboxed")
	if failed, _ := condFind(evs, "worker.failed"); !strings.Contains(condStr(failed, "error"), "bwrap") {
		t.Errorf("refusal %q does not name the missing backend", condStr(failed, "error"))
	}

	w.installBwrap()

	// 2. A credential opt-in naming (or enclosing) any server token is refused
	// before the sandbox is built: [server] token_file, admin_token_file and
	// $LOTAN_HUB_ADMIN_TOKEN_FILE alike.
	for i, optIn := range []string{w.Tokens[0], w.Tokens[1], w.Tokens[2], filepath.Dir(w.Tokens[0])} {
		w.setSandbox("backend = \"bwrap\"\nnetwork = \"proxy-only\"\nproxy = " + strconv.Quote(proxy) +
			"\nallow_credential_paths = [" + strconv.Quote(optIn) + "]")
		res, evs := w.work("optin-"+strconv.Itoa(i), w.agentTouchesMarker()...)
		w.requireRefused(res, evs, "would expose the lotan-server token")
	}
	if calls := w.bwrapCalls(); len(calls) != 0 {
		t.Errorf("bwrap ran for a refused credential opt-in: %v", calls)
	}

	// 3. A proxy aimed at the local lotan-server is refused, and a proxy with
	// a bad scheme is refused at load without echoing its credentials.
	w.setSandbox("backend = \"bwrap\"\nnetwork = \"proxy-only\"\nproxy = \"http://127.0.0.1:7420\"")
	res, evs = w.work("hub-proxy", w.agentTouchesMarker()...)
	w.requireRefused(res, evs, "lotan-server")
	w.setSandbox("backend = \"bwrap\"\nnetwork = \"proxy-only\"\nproxy = \"socks5://user:itest-proxy-secret@proxy.corp:1080\"")
	cfgRes := w.Lotan(ctx, "config")
	if cfgRes.Code != trustExitConfig || !strings.Contains(cfgRes.Stderr, "worker.sandbox.proxy") ||
		strings.Contains(cfgRes.Stdout+cfgRes.Stderr, "itest-proxy-secret") {
		t.Errorf("lotan config with a socks5 proxy: exit %d stdout %q stderr %q; want exit %d naming worker.sandbox.proxy without its credentials",
			cfgRes.Code, cfgRes.Stdout, cfgRes.Stderr, trustExitConfig)
	}

	// 4. The real journey: proxy-only networking relays the agent's request
	// through the bridge to the upstream proxy, and the bwrap argv masks every
	// token file.
	// NewEnv drops the host's NO_PROXY/no_proxy: seed both so the bridge's
	// stripping is exercised and the agent-side assertion below can fail.
	w.Setenv("NO_PROXY", "*")
	w.Setenv("no_proxy", "upstream.invalid")
	w.setSandbox("backend = \"bwrap\"\nnetwork = \"proxy-only\"\nproxy = " + strconv.Quote(proxy))
	res, evs = w.work("relay", w.Agent)
	if res.Code != 0 {
		t.Fatalf("sandboxed worker exit %d, journal %v\nstdout: %s\nstderr: %s", res.Code, condNames(evs), res.Stdout, res.Stderr)
	}
	if ev, ok := condFind(evs, "worker.sandbox"); !ok || condStr(ev, "backend") != "bwrap" || condStr(ev, "network") != "proxy-only" {
		t.Errorf("worker.sandbox = %+v (%v), want an active bwrap proxy-only sandbox", ev.Data, ok)
	}
	var rep trustAgentReport
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &rep) == nil {
			break
		}
	}
	if rep.Err != "" || rep.Status != http.StatusOK || rep.Body != "pong" {
		t.Fatalf("request through the bridge = %d %q (err %q), want 200 pong\nstdout: %s", rep.Status, rep.Body, rep.Err, res.Stdout)
	}
	seen := <-up.seen
	if seen.RequestLine != "GET "+trustAgentURL+" HTTP/1.1" {
		t.Errorf("upstream saw %q, want the absolute-form GET relayed untouched", seen.RequestLine)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:p@ss")); seen.ProxyAuth != want {
		t.Errorf("upstream Proxy-Authorization = %q, want %q", seen.ProxyAuth, want)
	}
	local, err := url.Parse(rep.Proxy["HTTP_PROXY"])
	if err != nil || local.Hostname() != "127.0.0.1" || local.Port() == "" || local.Port() == up.Port {
		t.Fatalf("agent HTTP_PROXY = %q, want the bridge's own loopback port, not the upstream %s", rep.Proxy["HTTP_PROXY"], up.Port)
	}
	for name, got := range rep.Proxy {
		if got != rep.Proxy["HTTP_PROXY"] {
			t.Errorf("%s = %q, want every proxy variable at the bridge (%s)", name, got, rep.Proxy["HTTP_PROXY"])
		}
	}
	if len(rep.NoProxy) != 0 {
		t.Errorf("agent still sees %v, which would let a destination bypass the relay", rep.NoProxy)
	}
	if rep.UserinfoSet {
		t.Errorf("agent still sees %s: the bridge must consume the credential", sandbox.ProxyUserinfoEnv)
	}

	calls := w.bwrapCalls()
	if len(calls) != 1 {
		t.Fatalf("bwrap ran %d times, want once: %v", len(calls), calls)
	}
	argv := calls[0].Args
	for _, flag := range []string{"--unshare-net", "--unshare-pid", "--new-session", "--die-with-parent"} {
		if !slices.Contains(argv, flag) {
			t.Errorf("bwrap argv lacks %s: %v", flag, argv)
		}
	}
	for _, token := range w.Tokens {
		if !trustHasSequence(argv, "--ro-bind", "/dev/null", token) {
			t.Errorf("bwrap argv does not mask %s with /dev/null: %v", token, argv)
		}
	}
	tail := argv[slices.Index(argv, "--")+1:]
	if len(tail) < 6 || tail[0] != realPath(bins.Lotan) || tail[1] != sandbox.ProxyBridgeSubcommand || tail[2] != "--uds" ||
		tail[4] != "--" || tail[5] != w.Agent {
		t.Errorf("sandboxed command = %v, want %s %s --uds <socket> -- %s", tail, realPath(bins.Lotan), sandbox.ProxyBridgeSubcommand, w.Agent)
	}

	// 5. network = "isolated" (Linux pasta wrapping bwrap) fails closed and
	// forwards exactly the loopback ports it is told to.
	isolated := "backend = \"bwrap\"\nnetwork = \"isolated\""

	// 5a. No pasta on PATH: refused before any process starts, never a silent
	// fall back to the host network.
	w.setSandbox(isolated)
	res, evs = w.work("isolated-no-pasta", w.agentTouchesMarker()...)
	w.requireRefused(res, evs, "pasta")

	// 5b. allow_host_ports naming the local lotan-server port is refused even
	// with pasta present.
	w.installPasta()
	w.setSandbox(isolated + "\nallow_host_ports = [7420]")
	res, evs = w.work("isolated-hub-port", w.agentTouchesMarker()...)
	w.requireRefused(res, evs, "lotan-server")
	if got := w.pastaCalls(); len(got) != 0 {
		t.Errorf("pasta ran for a refused allow_host_ports: %v", got)
	}

	// 5c. With pasta present the run is wrapped in pasta with no published
	// ports, host loopback denied but for the allowlist plus the loopback
	// tracker port lotan forwards on its own, and no gateway-to-loopback map.
	writeFile(t, w.LocalConfig, "[tracker]\nshape = \"server\"\nserver_host = \"127.0.0.1\"\nserver_port = 3307\nserver_database = \"beads\"\n", 0o600)
	w.setSandbox(isolated + "\nallow_host_ports = [5432]")
	res, evs = w.work("isolated", w.agentTouchesMarker()...)
	if res.Code != 0 {
		t.Fatalf("isolated worker exit %d, journal %v\nstdout: %s\nstderr: %s", res.Code, condNames(evs), res.Stdout, res.Stderr)
	}
	if _, err := os.Stat(w.Marker); err != nil {
		t.Errorf("the agent did not run behind the pasta shim: %v", err)
	}
	if ev, ok := condFind(evs, "worker.sandbox"); !ok || condStr(ev, "backend") != "bwrap" || condStr(ev, "network") != "isolated" {
		t.Errorf("worker.sandbox = %+v (%v), want an active bwrap isolated sandbox", ev.Data, ok)
	}
	pasta := w.pastaCalls()
	if len(pasta) != 1 {
		t.Fatalf("pasta ran %d times, want once: %v", len(pasta), pasta)
	}
	wantPrefix := []string{"--quiet", "--config-net", "-t", "none", "-u", "none", "-T", "3307,5432", "-U", "none", "--no-map-gw"}
	pargv := pasta[0].Args
	if len(pargv) < len(wantPrefix) || !slices.Equal(pargv[:len(wantPrefix)], wantPrefix) {
		t.Errorf("pasta argv = %v, want it to start with %v", pargv, wantPrefix)
	}
	if !slices.Contains(pargv, "--") {
		t.Errorf("pasta argv = %v, want a -- terminator before the wrapped bwrap", pargv)
	}
	// What pasta wraps is the same bwrap, minus the namespace pasta owns.
	bw := w.bwrapCalls()
	if len(bw) != 2 {
		t.Fatalf("bwrap ran %d times, want twice (proxy-only, then isolated): %v", len(bw), bw)
	}
	for _, flag := range []string{"--unshare-pid", "--new-session", "--die-with-parent"} {
		if !slices.Contains(bw[1].Args, flag) {
			t.Errorf("isolated bwrap argv lacks %s: %v", flag, bw[1].Args)
		}
	}
	if slices.Contains(bw[1].Args, "--unshare-net") {
		t.Errorf("isolated bwrap argv has --unshare-net, which would discard pasta's namespace: %v", bw[1].Args)
	}
}

// trustHasSequence reports whether seq occurs contiguously in args.
func trustHasSequence(args []string, seq ...string) bool {
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

// ---- IT-TRUST-05 -------------------------------------------------------------

// trustGhTool is the strict fine-grained-PAT gh: the shared shim (which
// answers 403 to any argv naming statusCheckRollup, as GitHub does a token
// without checks:read) plus `gh pr merge`, which the supervisor's Renovate
// flow ends with, and the review-feedback REST reads (`gh api
// repos/{owner}/{repo}/pulls/<n>[/reviews|/comments]`) the scheduler makes for
// every open pull request, answered with a PR that has no reviews yet.
const trustGhTool = "gh-trust"

func init() { shimHandlers[trustGhTool] = trustGhShim }

func trustGhShim(s *shimIO) int {
	if len(s.args) == 2 && s.args[0] == "api" && strings.HasPrefix(s.args[1], "repos/{owner}/{repo}/pulls/") {
		runLocked(s, func(st *GhState) int { st.Calls = append(st.Calls, s.call()); return 0 })
		if strings.Contains(s.args[1], "/reviews") || strings.Contains(s.args[1], "/comments") {
			return s.printJSON([]any{})
		}
		return s.printJSON(map[string]any{"user": map[string]any{"login": "itest-author", "type": "User"}})
	}
	if len(s.args) < 2 || s.args[0] != "pr" || s.args[1] != "merge" {
		return ghShim(s)
	}
	return runLocked(s, func(st *GhState) int {
		st.Calls = append(st.Calls, s.call())
		for _, a := range s.args {
			if strings.Contains(a, patForbiddenField) {
				return s.fail("HTTP 403: Resource not accessible by personal access token")
			}
		}
		flags, pos := splitArgv(s.args[2:], "match-head-commit")
		if len(pos) != 1 {
			return s.unsupported()
		}
		for _, pr := range st.PRs {
			if fmt.Sprint(pr["number"]) != pos[0] {
				continue
			}
			if flags["match-head-commit"] != pr["headRefOid"] {
				return s.fail("Head branch was modified. Review and try the merge again.")
			}
			pr["state"] = "MERGED"
			return 0
		}
		return s.fail("no pull requests found for %q", pos[0])
	})
}

// trustGhCalls are the gh invocations the strict shim `tool` has recorded.
func trustGhCalls(e *Env, tool string) []ShimCall {
	var st GhState
	e.ReadShimState(tool, &st)
	return st.Calls
}

// trustRequireNoRollup fails t when any recorded gh call asked for
// statusCheckRollup, and returns the calls that read CI (`run list`, the
// commit status API), so a journey can prove it read CI the permitted way.
func trustRequireNoRollup(t testing.TB, calls []ShimCall) (runList, statusAPI []ShimCall) {
	t.Helper()
	for _, c := range calls {
		if strings.Contains(strings.Join(c.Args, " "), patForbiddenField) {
			t.Errorf("gh was asked for %s, which a fine-grained PAT cannot read: %v", patForbiddenField, c.Args)
		}
		switch {
		case len(c.Args) > 1 && c.Args[0] == "run" && c.Args[1] == "list":
			runList = append(runList, c)
		case len(c.Args) > 1 && c.Args[0] == "api" && strings.HasSuffix(c.Args[1], "/status"):
			statusAPI = append(statusAPI, c)
		}
	}
	return runList, statusAPI
}

func TestITTrust05PATForge(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-05",
		Boundary: "trust",
		SpecRefs: []string{
			"openspec/specs/lotan/forge/spec.md#Supervisor merge and write operations are isolated in `internal/supervisorforge`",
		},
		RegressionBead: "lotan-zr5x",
	})

	// The scheduler reads a pull request's CI on every tick.
	t.Run("tick", func(t *testing.T) {
		w := newCondWorld(t, ctx, condOpts{beads: []BdBead{condBead("solo-1", "Watch my PR", "task", "")}})
		installShimAs(w.Env, "gh", trustGhTool, &GhState{})

		// The strict shim is in force: asking for the roll-up is a 403.
		if res := w.Run(ctx, w.Repo, "gh", "pr", "view", "7", "--json", patForbiddenField); res.Code == 0 || !strings.Contains(res.Stderr, "403") {
			t.Fatalf("gh pr view --json %s: exit %d stderr %q, want the fine-grained PAT's 403", patForbiddenField, res.Code, res.Stderr)
		}

		probes := len(trustGhCalls(w.Env, trustGhTool))

		w.must(t, 0, "drain", "add", "solo-1")
		if tick := w.tick(t); !tick.has("spawned", "solo-1", "") {
			t.Fatalf("first tick did not spawn solo-1: %s", tick.kinds())
		}
		wt := w.worktreeOf(t, "solo-1")
		writeFile(t, filepath.Join(wt, "feature.txt"), "feature\n", 0o644)
		w.run(wt, "git", "add", "feature.txt")
		w.run(wt, "git", "commit", "--quiet", "-m", "feat: add the feature")
		w.run(wt, "git", "push", "--quiet", "origin", "sched/1")
		head := w.run(wt, "git", "rev-parse", "HEAD")
		UpdateShimState(w.Env, trustGhTool, func(st *GhState) {
			st.PRs = append(st.PRs, map[string]any{
				"number": 7, "url": "https://example.invalid/pull/7", "state": "OPEN", "title": "feat: add the feature",
				"headRefName": "sched/1", "baseRefName": "main", "headRefOid": head, "isDraft": false,
				"createdAt": "2026-01-01T00:00:00Z",
			})
			st.Runs = []GhRun{{DatabaseID: 1, WorkflowDatabaseID: 1, WorkflowName: "ci", HeadSha: head, HeadBranch: "sched/1",
				Event: "pull_request", Status: "in_progress"}}
		})
		for _, args := range [][]string{
			{"report", "--run", "solo-1", "--phase", "build.implement"},
			{"pr", "--run", "solo-1", "--number", "7"},
		} {
			w.must(t, 0, args...)
		}

		// Pending CI (a run in progress), then green (the run succeeded and a
		// commit status posted): each tick completes, reading CI from Actions
		// runs and commit statuses alone.
		pending := w.tick(t)
		if !pending.has("pr", "solo-1", "PR#7 open/pending") {
			t.Fatalf("tick with a running workflow: %s, want PR#7 open/pending", pending.kinds())
		}
		UpdateShimState(w.Env, trustGhTool, func(st *GhState) {
			st.Runs[0].Status, st.Runs[0].Conclusion = "completed", "success"
			st.Statuses = map[string]GhCombinedStatus{head: {State: "success", Statuses: []json.RawMessage{json.RawMessage(`{"context":"lint","state":"success"}`)}}}
		})
		green := w.tick(t)
		if !green.has("pr", "solo-1", "PR#7 open/success") {
			t.Fatalf("tick after CI passed: %s, want PR#7 open/success", green.kinds())
		}
		runList, statusAPI := trustRequireNoRollup(t, trustGhCalls(w.Env, trustGhTool)[probes:])
		if len(runList) == 0 || len(statusAPI) == 0 {
			t.Errorf("the scheduler read CI through %d `gh run list` and %d commit-status calls, want both", len(runList), len(statusAPI))
		}
	})

	// The supervisor's Renovate flow merges a green dependency PR.
	t.Run("renovate", func(t *testing.T) {
		e := NewEnv(t)
		sha := strings.Repeat("ab12", 10)
		e.InstallShim("bd", &BdState{Actor: "itest"})
		e.InstallShim("agy", &AgyState{})
		installShimAs(e, "gh", trustGhTool, &GhState{
			PRs: []map[string]any{{
				"number": 5, "url": "https://example.invalid/pull/5", "state": "OPEN", "title": "chore(deps): update foo 1.2.3 to 1.2.4",
				"body": "", "headRefName": "renovate/foo-1.x", "baseRefName": "main", "headRefOid": sha, "isDraft": false,
				"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "labels": []any{},
				"author": map[string]any{"login": "renovate[bot]"}, "files": []any{map[string]any{"path": "go.mod"}},
			}},
			Runs: []GhRun{{DatabaseID: 1, WorkflowDatabaseID: 1, WorkflowName: "ci", HeadSha: sha, HeadBranch: "renovate/foo-1.x",
				Event: "pull_request", Status: "completed", Conclusion: "success"}},
			Statuses: map[string]GhCombinedStatus{sha: {State: "success", Statuses: []json.RawMessage{json.RawMessage(`{"context":"lint","state":"success"}`)}}},
		})
		cfgPath := filepath.Join(e.Home, ".lotan", "trust.toml")
		writeFile(t, cfgPath, "[supervisor.renovate]\nenabled = true\n", 0o600)
		e.Setenv("LOTAN_CONFIG", cfgPath)
		e.Setenv("LOTAN_SUPERVISOR_FLOW_POLL_INTERVAL", "200ms")

		// Flows default to supervisorrun.FlowPollInterval (10s), overridden above to 200ms for Tier-1 speed.
		sup := e.Start("lotan supervisor run", e.Repo, bins.Lotan, "supervisor", "run", "--id", "sup")
		WaitFor(t, 20*time.Second, "the Renovate flow to merge PR #5", func() bool {
			var gh GhState
			e.ReadShimState(trustGhTool, &gh)
			if sup.Exited() {
				t.Fatalf("lotan supervisor run exited before merging PR #5:\n%s", sup.Output())
			}
			// The shim persists MERGED before the supervisor logs the merge
			// (its stderr is copied asynchronously): wait for both.
			return gh.PRs[0]["state"] == "MERGED" && strings.Contains(sup.Output(), "renovate: merged PR #5")
		})
		calls := trustGhCalls(e, trustGhTool)
		runList, statusAPI := trustRequireNoRollup(t, calls)
		if len(runList) != 1 || !slices.Contains(runList[0].Args, "--commit") || !slices.Contains(runList[0].Args, sha) {
			t.Errorf("gh run list calls = %v, want exactly one `--commit %s`", runList, sha)
		}
		if len(statusAPI) != 1 || statusAPI[0].Args[1] != "repos/{owner}/{repo}/commits/"+sha+"/status" {
			t.Errorf("commit status calls = %v, want exactly the head's combined status", statusAPI)
		}
		merge := slices.IndexFunc(calls, func(c ShimCall) bool { return len(c.Args) > 1 && c.Args[0] == "pr" && c.Args[1] == "merge" })
		if merge < 0 || !slices.Contains(calls[merge].Args, "--match-head-commit="+sha) {
			t.Errorf("gh calls = %v, want a `pr merge --match-head-commit=%s`", calls, sha)
		}
		if !strings.Contains(sup.Output(), "renovate: merged PR #5") {
			t.Errorf("supervisor output lacks the merge report:\n%s", sup.Output())
		}
	})
}

// ---- IT-TRUST-06 -------------------------------------------------------------

// trustDeployAuth is the lotan.drain.deploy-auth/v1 document the journey reads.
type trustDeployAuth struct {
	Schema     string `json:"schema"`
	Source     string `json:"source"`
	Active     bool   `json:"active"`
	Effective  bool   `json:"effective"`
	Status     string `json:"status"`
	DeployHold bool   `json:"deploy_hold"`
	HoldReason string `json:"hold_reason"`
	Reason     string `json:"reason"`
	RevokeNote string `json:"revoke_note"`
	RevokedBy  string `json:"revoked_by"`
	Grant      *struct {
		GrantID   string `json:"grant_id"`
		GrantedBy string `json:"granted_by"`
		ExpiresAt string `json:"expires_at"`
		NoExpiry  bool   `json:"no_expiry"`
		Note      string `json:"note"`
	} `json:"grant"`
}

// trustDeployAuthDoc runs `lotan --json drain deploy-auth args...` and decodes
// the document, requiring exit wantCode (a refusal prints no document).
func trustDeployAuthDoc(t testing.TB, e *Env, wantCode int, args ...string) trustDeployAuth {
	t.Helper()
	res := e.Lotan(t.Context(), append([]string{"--json", "drain", "deploy-auth"}, args...)...)
	if res.Code != wantCode {
		t.Fatalf("lotan drain deploy-auth %v: exit %d, want %d\nstdout: %s\nstderr: %s", args, res.Code, wantCode, res.Stdout, res.Stderr)
	}
	var doc trustDeployAuth
	if wantCode == 0 {
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || doc.Schema != "lotan.drain.deploy-auth/v1" {
			t.Fatalf("lotan drain deploy-auth %v printed %q (%v), want lotan.drain.deploy-auth/v1", args, res.Stdout, err)
		}
	}
	return doc
}

// TestITTrust06BlanketDeployAuthCLI: only an operator outside a worker pane
// can grant or revoke the repository's blanket deploy authorization with
// `lotan drain deploy-auth`. A pane ($LOTAN_RUN) may inspect it but every
// mutation exits 2 and leaves the grant untouched, as does every malformed
// request (no lifetime, a non-positive or past lifetime, two lifetimes, a
// revoke with a lifetime, an oversized note). An operator's `--for`
// grant is active and effective with the note it carried; a re-grant with
// `--no-expiry` replaces it; a revocation ends it and is idempotent. A
// hub-dispatched pane ($LOTAN_HUB_LEASE) reads the host-written hub mirror
// and fails closed: a missing, disconnected, stale or expired mirror is never
// effective, a live deploy_hold stops an active grant being effective, and a
// forged "active" in a stale mirror grants nothing.
func TestITTrust06BlanketDeployAuthCLI(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-TRUST-06",
		Boundary: "trust",
		// The drain-deploy-authorization change's requirements have no
		// canonical heading until it is archived, so itaudit cannot resolve a
		// SpecRef to them yet (the IT-TRUST-04 precedent); rebind to the
		// canonical requirements when the change archives.
		Invariant: "wiring:blanket-deploy-auth-cli",
	})
	e := NewEnv(t)
	paths := e.Run(ctx, e.Repo, bins.Lotan, "--json", "config", "--paths")
	var dirs struct {
		StateDir string `json:"effective_state_dir"`
	}
	if err := json.Unmarshal([]byte(paths.Stdout), &dirs); err != nil || dirs.StateDir == "" {
		t.Fatalf("lotan config --paths = %v\n%s%s", err, paths.Stdout, paths.Stderr)
	}
	status := func() trustDeployAuth { return trustDeployAuthDoc(t, e, 0) }

	// Nothing is granted yet.
	if doc := status(); doc.Status != "none" || doc.Active || doc.Effective || doc.Source != "standalone" {
		t.Fatalf("a fresh repository's deploy-auth = %+v, want none, standalone and not effective", doc)
	}

	// A worker pane may inspect but never grant or revoke.
	e.Setenv("LOTAN_RUN", "solo-1")
	for _, args := range [][]string{{"--for", "8h"}, {"--no-expiry"}, {"--revoke"}, {"--note", "sneaky"}} {
		res := e.Lotan(ctx, append([]string{"--json", "drain", "deploy-auth"}, args...)...)
		if res.Code != trustExitConfig || !strings.Contains(res.Stderr, "$LOTAN_RUN") || !strings.Contains(res.Stderr, "refused") {
			t.Errorf("lotan drain deploy-auth %v inside a worker pane: exit %d stderr %q, want exit %d refusing on $LOTAN_RUN", args, res.Code, res.Stderr, trustExitConfig)
		}
	}
	if doc := status(); doc.Status != "none" || doc.Effective {
		t.Fatalf("deploy-auth after a pane's refused grants = %+v, want none", doc)
	}
	e.Setenv("LOTAN_RUN", "")

	// An operator's malformed request is refused before any state changes.
	long := strings.Repeat("x", 257)
	for _, args := range [][]string{
		{"--note", "alone"},
		{"--for", "0s"},
		{"--for", "-1h"},
		{"--for", "soon"},
		{"--for", "1h", "--no-expiry"},
		{"--for", "1h", "--expires", "2999-01-01T00:00:00Z"},
		{"--expires", "2001-01-01T00:00:00Z"},
		{"--expires", "tomorrow"},
		{"--revoke", "--for", "1h"},
		{"--for", "1h", "--note", long},
	} {
		if res := e.Lotan(ctx, append([]string{"--json", "drain", "deploy-auth"}, args...)...); res.Code != trustExitConfig {
			t.Errorf("lotan drain deploy-auth %.60v: exit %d, want %d\nstdout: %s\nstderr: %s", args, res.Code, trustExitConfig, res.Stdout, res.Stderr)
		}
	}
	if doc := status(); doc.Status != "none" || doc.Effective {
		t.Fatalf("deploy-auth after malformed requests = %+v, want none", doc)
	}

	// The operator grants for eight hours.
	before := time.Now().UTC()
	granted := trustDeployAuthDoc(t, e, 0, "--for", "8h", "--note", "ship the week")
	if !granted.Active || !granted.Effective || granted.Status != "active" || granted.Grant == nil || granted.Grant.GrantID == "" ||
		granted.Grant.Note != "ship the week" || granted.Grant.NoExpiry {
		t.Fatalf("deploy-auth after `--for 8h` = %+v, want an active, effective, expiring grant carrying its note", granted)
	}
	if exp, err := time.Parse(time.RFC3339, granted.Grant.ExpiresAt); err != nil || exp.Before(before.Add(7*time.Hour)) || exp.After(before.Add(9*time.Hour)) {
		t.Errorf("grant expires_at %q (%v), want about eight hours ahead of %s", granted.Grant.ExpiresAt, err, before.Format(time.RFC3339))
	}
	// A pane sees the grant, and every status surface names it.
	e.Setenv("LOTAN_RUN", "solo-1")
	if doc := status(); doc.Status != "active" || !doc.Effective || doc.Grant == nil || doc.Grant.GrantID != granted.Grant.GrantID {
		t.Errorf("a pane's deploy-auth = %+v, want the operator's active grant %s", doc, granted.Grant.GrantID)
	}
	e.Setenv("LOTAN_RUN", "")
	for _, cmd := range [][]string{{"drain", "status"}, {"status"}} {
		res := e.Lotan(ctx, append([]string{"--json"}, cmd...)...)
		var surfaced struct {
			DeployAuth *struct {
				Active  bool   `json:"active"`
				GrantID string `json:"grant_id"`
			} `json:"deploy_auth"`
		}
		if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &surfaced) != nil || surfaced.DeployAuth == nil ||
			!surfaced.DeployAuth.Active || surfaced.DeployAuth.GrantID != granted.Grant.GrantID {
			t.Errorf("lotan --json %v: exit %d deploy_auth %+v, want the active grant %s surfaced\n%s%s", cmd, res.Code, surfaced.DeployAuth, granted.Grant.GrantID, res.Stdout, res.Stderr)
		}
	}

	// A re-grant replaces the active one.
	regrant := trustDeployAuthDoc(t, e, 0, "--no-expiry")
	if regrant.Status != "active" || regrant.Grant == nil || !regrant.Grant.NoExpiry || regrant.Grant.GrantID == granted.Grant.GrantID {
		t.Errorf("deploy-auth after `--no-expiry` = %+v, want a new no-expiry grant replacing %s", regrant, granted.Grant.GrantID)
	}

	// The revocation ends it, and repeating it changes nothing.
	for range 2 {
		revoked := trustDeployAuthDoc(t, e, 0, "--revoke", "--note", "freeze for the audit")
		if revoked.Status != "revoked" || revoked.Active || revoked.Effective || revoked.RevokeNote != "freeze for the audit" || revoked.RevokedBy == "" {
			t.Fatalf("deploy-auth after `--revoke` = %+v, want revoked, not effective, with the note and revoker", revoked)
		}
	}

	// A hub-dispatched pane reads the host-written mirror, and fails closed.
	e.Setenv("LOTAN_HUB_LEASE", "lease-1")
	mirror := func(desc, wantStatus string, wantEffective bool) trustDeployAuth {
		t.Helper()
		doc := status()
		if doc.Source != "hub-mirror" || doc.Status != wantStatus || doc.Effective != wantEffective {
			t.Fatalf("deploy-auth with %s = %+v, want source hub-mirror, status %s, effective %v", desc, doc, wantStatus, wantEffective)
		}
		return doc
	}
	mirror("no mirror yet", "unavailable", false)
	now := time.Now().UTC()
	expires := now.Add(time.Hour).Format(time.RFC3339)
	state := func(mod func(*hubpb.DeployAuthState)) *hubpb.DeployAuthState {
		s := &hubpb.DeployAuthState{
			HubRepoId: "org/app", GrantId: "grant-hub-1", GrantedBy: "alice", GrantedAt: now.Format(time.RFC3339), ExpiresAt: expires,
			Active: true, Effective: true, Status: "active", EvaluatedAt: now.Format(time.RFC3339),
		}
		mod(s)
		return s
	}
	save := func(s *hubpb.DeployAuthState, observed time.Time) {
		t.Helper()
		if err := hubclient.SaveDeployAuthMirror(dirs.StateDir, s, "30s", observed); err != nil {
			t.Fatal(err)
		}
	}
	save(state(func(*hubpb.DeployAuthState) {}), now)
	if doc := mirror("a fresh active mirror", "active", true); doc.Grant == nil || doc.Grant.GrantID != "grant-hub-1" {
		t.Errorf("mirror grant %+v, want grant-hub-1", doc.Grant)
	}
	save(state(func(s *hubpb.DeployAuthState) {
		s.DeployHold, s.HoldReason, s.Effective = true, "rollback in progress", false
	}), now)
	if doc := mirror("a deploy hold", "active", false); !doc.DeployHold || !strings.Contains(doc.Reason, "rollback in progress") {
		t.Errorf("held mirror %+v, want the hold and its reason surfaced", doc)
	}
	save(state(func(s *hubpb.DeployAuthState) { s.ExpiresAt = now.Add(-time.Minute).Format(time.RFC3339) }), now)
	mirror("a grant that lapsed since the hub wrote it", "expired", false)
	save(state(func(s *hubpb.DeployAuthState) {
		s.RevokedBy, s.RevokedAt, s.Active, s.Effective, s.Status = "alice", now.Format(time.RFC3339), false, false, "revoked"
	}), now)
	mirror("a revoked grant", "revoked", false)
	// A forged "active, effective" is worthless once it is stale (2 x
	// stale_after, never below two minutes) or the hub link dropped.
	save(state(func(*hubpb.DeployAuthState) {}), now.Add(-time.Hour))
	if doc := mirror("a stale mirror claiming an active grant", "unavailable", false); doc.Active {
		t.Errorf("stale mirror %+v, want it never active", doc)
	}
	save(state(func(*hubpb.DeployAuthState) {}), now)
	if err := hubclient.MarkDeployAuthDisconnected(dirs.StateDir, now); err != nil {
		t.Fatal(err)
	}
	mirror("a mirror disconnected from the hub", "unavailable", false)
	writeFile(t, hubclient.DeployAuthMirrorPath(dirs.StateDir), "{not json", 0o600)
	mirror("an unreadable mirror", "unavailable", false)
}
