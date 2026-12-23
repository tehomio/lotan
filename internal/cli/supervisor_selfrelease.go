package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const supervisorSelfReleaseRunSchema = "lotan.supervisor.self-release.run/v1"

// newSelfReleaseFlow is newSelfReleaseFlowWithStore with no approvals surface,
// so require_approval = true fails closed.
func newSelfReleaseFlow(cfg config.Config) *supervisorflows.SelfReleaseFlow {
	return newSelfReleaseFlowWithStore(cfg, nil)
}

// newSelfReleaseFlowWithStore is Flow #4 with this host's production
// capabilities: git for the source checkout, gh for the release.yml run, and
// the local binary swap. A non-nil store backs the approvals surface with the
// supervisor's durable runtime state; without one require_approval = true
// fails closed.
func newSelfReleaseFlowWithStore(cfg config.Config, store *supervisorrun.Store) *supervisorflows.SelfReleaseFlow {
	home, _ := os.UserHomeDir()
	flow := &supervisorflows.SelfReleaseFlow{
		Git:  gitSelfRelease{run: process.Default},
		CI:   ghReleaseCI{run: forge.NewGHRunner(cfg.Forge, nil)},
		Host: localReleaseHost{run: process.Default, home: home, current: cfg},
	}
	if store != nil {
		flow.Approvals = supervisorrun.NewApprovalStore(store, nil)
	}
	return flow
}

// selfReleaseRunDocument is the `supervisor self-release run --json` document.
type selfReleaseRunDocument struct {
	Schema  string   `json:"schema"`
	Outcome string   `json:"outcome"`
	Tag     string   `json:"tag"`
	SHA     string   `json:"sha"`
	Cleared []string `json:"cleared_runs"`
	Lagging []string `json:"lagging_conductors"`
	Wakes   []string `json:"wakes"`
}

// runSupervisorSelfReleaseRun implements `supervisor self-release run
// [--json]`: one explicit run of the deterministic self-release flow. It
// exits 0 when the release is installed (or is waiting on an approval) and 2
// on a refusal or failure, including release-hold-active, with no tag cut and
// nothing installed when RELEASE_HOLD stops it.
func runSupervisorSelfReleaseRun(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorSelfReleaseVerb + " " + supervisorRunVerb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor self-release run: %s\n", config.Program, term.ScrubTerminalText(err.Error()))
		return exitError
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	cfg, err := supervisorFlowConfig(opts, home)
	if err != nil {
		return fail(err)
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return fail(err)
	}
	logf := func(format string, args ...any) {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor self-release run: %s\n", config.Program, term.ScrubTerminalText(fmt.Sprintf(format, args...)))
	}
	kit, err := newSupervisorFlowKit(cfg, home, server, logf, stderr)
	if err != nil {
		return fail(err)
	}
	ctx, stop := supervisorSignalContext()
	defer stop()

	env := kit.Env
	env.Now, env.Trigger = time.Now().UTC(), supervisorflows.TriggerExplicit
	wakes, err := kit.Registry.Run(ctx, supervisorflows.SelfReleaseFlowName, env)
	if err != nil {
		return fail(err)
	}
	flow, _ := kit.Registry.Get(supervisorflows.SelfReleaseFlowName)
	last := flow.(*supervisorflows.SelfReleaseFlow).Last()
	doc := selfReleaseRunDocument{
		Schema: supervisorSelfReleaseRunSchema, Outcome: last.Outcome, Tag: last.Tag, SHA: last.SHA,
		Cleared: nonNilStrings(last.Cleared), Lagging: nonNilStrings(last.Lagging), Wakes: []string{},
	}
	for _, w := range wakes {
		doc.Wakes = append(doc.Wakes, w.Kind)
	}
	var out []byte
	if asJSON {
		encoded, err := encodeJSONDocument(doc)
		if err != nil {
			return fail(err)
		}
		out = append(encoded, '\n')
	} else {
		text := "self-release: " + doc.Outcome
		if doc.Tag != "" {
			text += " " + doc.Tag
		}
		if len(doc.Wakes) > 0 {
			text += " (needs attention: " + strings.Join(doc.Wakes, ", ") + ")"
		}
		out = []byte(term.ScrubTerminalText(text) + "\n")
	}
	if _, err := stdout.Write(out); err != nil {
		return exitUsage
	}
	switch last.Outcome {
	case supervisorflows.SelfReleaseReleased, supervisorflows.SelfReleaseAwaitingApproval:
		return exitOK
	}
	return exitError
}

var releaseTagRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var hexSHARE = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// gitSelfRelease is SelfReleaseGit over the git CLI.
type gitSelfRelease struct{ run process.Runner }

var _ supervisorflows.SelfReleaseGit = gitSelfRelease{}

func (g gitSelfRelease) git(repo string, args ...string) (string, error) {
	res, err := g.run.Run(append([]string{"git", "-C", repo}, args...), process.Options{Timeout: 2 * time.Minute})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (g gitSelfRelease) HasCmdLotan(_ context.Context, repo string) (bool, error) {
	info, err := os.Stat(filepath.Join(repo, "cmd", "lotan"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && info.IsDir(), err
}

func (g gitSelfRelease) FetchMain(_ context.Context, repo string) (string, error) {
	if _, err := g.git(repo, "fetch", "--tags", "origin", "main"); err != nil {
		return "", err
	}
	sha, err := g.git(repo, "rev-parse", "--verify", "refs/remotes/origin/main^{commit}")
	if err != nil {
		return "", err
	}
	if !hexSHARE.MatchString(sha) {
		return "", fmt.Errorf("git rev-parse origin/main returned %q", sha)
	}
	return sha, nil
}

func (g gitSelfRelease) HoldAt(_ context.Context, repo, sha string) (bool, error) {
	if !hexSHARE.MatchString(sha) {
		return false, fmt.Errorf("invalid commit %q", sha)
	}
	out, err := g.git(repo, "ls-tree", "--name-only", sha, "--", "RELEASE_HOLD")
	return out != "", err
}

func (g gitSelfRelease) Tags(_ context.Context, repo string) ([]supervisorflows.SelfReleaseTag, error) {
	out, err := g.git(repo, "tag", "--list", "--format=%(refname:strip=2) %(objectname) %(*objectname)")
	if err != nil {
		return nil, err
	}
	var tags []supervisorflows.SelfReleaseTag
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		sha := f[1] // lightweight tag: the commit itself
		if len(f) > 2 {
			sha = f[2] // annotated tag: the commit it peels to
		}
		tags = append(tags, supervisorflows.SelfReleaseTag{Name: f[0], SHA: sha})
	}
	return tags, nil
}

func (g gitSelfRelease) TagAndPush(_ context.Context, repo, tag, sha string) error {
	if !releaseTagRE.MatchString(tag) || !hexSHARE.MatchString(sha) {
		return fmt.Errorf("refusing to tag %q at %q", tag, sha)
	}
	if _, err := g.git(repo, "-c", "tag.gpgSign=false", "tag", "--annotate", "--message", tag, tag, sha); err != nil {
		return err
	}
	// A plain push of the one tag ref: git refuses to move an existing tag.
	if _, err := g.git(repo, "push", "origin", "refs/tags/"+tag+":refs/tags/"+tag); err != nil {
		return err
	}
	return nil
}

// ghReleaseCI is SelfReleaseCI over `gh run list`.
type ghReleaseCI struct{ run process.Runner }

var _ supervisorflows.SelfReleaseCI = ghReleaseCI{}

func (c ghReleaseCI) ReleaseRun(_ context.Context, repo, tag, sha string) (supervisorflows.ReleaseRunStatus, error) {
	if !releaseTagRE.MatchString(tag) {
		return supervisorflows.ReleaseRunStatus{}, fmt.Errorf("invalid tag %q", tag)
	}
	res, err := c.run.Run([]string{"gh", "run", "list", "--workflow", "release.yml", "--branch", tag,
		"--json", "status,conclusion,url,headSha", "--limit", "10"}, process.Options{Cwd: repo, Timeout: time.Minute})
	if err != nil {
		return supervisorflows.ReleaseRunStatus{}, err
	}
	var runs []struct {
		Status, Conclusion, URL, HeadSha string
	}
	if err := json.Unmarshal([]byte(res.Stdout), &runs); err != nil {
		return supervisorflows.ReleaseRunStatus{}, fmt.Errorf("parsing gh run list: %w", err)
	}
	for _, r := range runs {
		if r.HeadSha != sha {
			continue
		}
		st := supervisorflows.ReleaseRunStatus{URL: r.URL, State: supervisorflows.ReleaseRunPending}
		if r.Status == "completed" {
			st.State = supervisorflows.ReleaseRunFailure
			if r.Conclusion == "success" {
				st.State = supervisorflows.ReleaseRunSuccess
			}
		}
		return st, nil
	}
	return supervisorflows.ReleaseRunStatus{State: supervisorflows.ReleaseRunNone}, nil
}

// localReleaseHost is SelfReleaseHost for the lotan binary running this
// process. Its conductors are the loops of the registered repositories (and the
// current one) that hold their loop.lock on this host.
type localReleaseHost struct {
	run process.Runner
	// home is the user's home directory, holding the repository registry; ""
	// lists only the current repository.
	home string
	// current is the config of the repository this supervisor runs in; the
	// zero value (no RepoRoot) means it runs outside one.
	current config.Config
	// exeOverride lets tests point localReleaseHost at a temp binary.
	exeOverride string
}

var _ supervisorflows.SelfReleaseHost = localReleaseHost{}

func (h localReleaseHost) exe() (string, error) {
	if h.exeOverride != "" {
		return h.exeOverride, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func (h localReleaseHost) CaptureSnapshot(_ context.Context, currentVersion string) (string, error) {
	exe, err := h.exe()
	if err != nil {
		return "", err
	}
	ver := strings.TrimSpace(currentVersion)
	if ver == "" && h.run != nil {
		if res, rerr := h.run.Run([]string{exe, "--version"}, process.Options{Timeout: reload.PreflightTimeout, NoCheck: true}); rerr == nil && res.ReturnCode == 0 {
			ver = strings.TrimSpace(res.Stdout)
		}
	}
	if ver == "" {
		ver = version
	}
	m, err := update.CaptureSnapshot(update.SnapshotOptions{
		Version: ver,
		ExePath: exe,
	})
	if err != nil {
		return "", err
	}
	return m.SnapshotID, nil
}

func (h localReleaseHost) Rollback(ctx context.Context, snapshotID, blockedVersion, reason string) error {
	exe, err := h.exe()
	if err != nil {
		return err
	}
	_, err = update.Rollback(ctx, update.RollbackRequest{
		SnapshotID:     snapshotID,
		BlockedVersion: blockedVersion,
		Reason:         reason,
		Exe:            exe,
		RepoRoot:       h.current.RepoRoot,
		Runner:         h.run,
	})
	return err
}

func (h localReleaseHost) Install(_ context.Context, candidate, version string) error {
	exe, err := h.exe()
	if err != nil {
		return err
	}
	if err := os.Chmod(candidate, 0o755); err != nil {
		return err
	}
	res, err := h.run.Run([]string{candidate, "--version"}, process.Options{Timeout: reload.PreflightTimeout, NoCheck: true})
	if err != nil {
		return err
	}
	if res.ReturnCode != 0 || strings.TrimSpace(res.Stdout) != version {
		return fmt.Errorf("the downloaded lotan does not report version %s", version)
	}
	// Stage beside the installed binary so the rename is atomic.
	staged, err := os.CreateTemp(filepath.Dir(exe), ".lotan-self-release-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged.Name()) }()
	src, err := os.Open(candidate)
	if err != nil {
		_ = staged.Close()
		return err
	}
	defer func() { _ = src.Close() }()
	if _, err := io.Copy(staged, src); err != nil {
		_ = staged.Close()
		return err
	}
	if err := staged.Close(); err != nil {
		return err
	}
	if err := os.Chmod(staged.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(staged.Name(), exe)
}

func (h localReleaseHost) lotan(dir string, args ...string) error {
	exe, err := h.exe()
	if err != nil {
		return err
	}
	_, err = h.run.Run(append([]string{exe}, args...), process.Options{Cwd: dir, Timeout: 5 * time.Minute})
	return err
}

// userScopeEnvPassthrough is the explicit allowlist of inherited environment
// variables forwarded to self-release user-scope child commands (`init --yes`
// and `verify`). Using an allowlist rather than copying os.Environ keeps
// repository/config selectors (LOTAN_REPO, LOTAN_CONFIG, LOTAN_STATE_DIR,
// GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE, ...) and operator
// secrets out of process.Options.Env (see internal/process/options_env_guard_test.go).
var userScopeEnvPassthrough = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE",
	"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
	"PI_CODING_AGENT_DIR",
	"GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
}

func userScopeEnv() map[string]string {
	env := make(map[string]string, len(userScopeEnvPassthrough))
	for _, name := range userScopeEnvPassthrough {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}

// lotanUser runs the installed binary outside any Git repository with a
// scrubbed environment so scope detection resolves to the user scope (HOME)
// rather than the supervisor's working directory or $LOTAN_REPO. It passes
// --json and fails closed if the child does not report scope "user".
func (h localReleaseHost) lotanUser(args ...string) error {
	exe, err := h.exe()
	if err != nil {
		return err
	}
	base := ""
	if h.home != "" {
		base = h.home
	}
	dir, err := os.MkdirTemp(base, ".lotan-self-release-user-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	argv := append([]string{exe, "--json"}, args...)
	res, err := h.run.Run(argv, process.Options{
		Cwd:     dir,
		Env:     userScopeEnv(),
		Timeout: 5 * time.Minute,
	})
	if err != nil {
		return err
	}
	var doc struct {
		Scope string `json:"scope"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		return fmt.Errorf("self-release user-scope command returned invalid JSON: %w", err)
	}
	if doc.Scope != string(scopeUser) {
		return fmt.Errorf("self-release user-scope command resolved to scope %q, want %q", doc.Scope, scopeUser)
	}
	return nil
}

func (h localReleaseHost) InitUser(context.Context) error {
	return h.lotanUser("init", "--yes")
}

func (h localReleaseHost) Verify(_ context.Context, repo string, user bool) error {
	if user {
		return h.lotanUser("verify")
	}
	return h.lotan(repo, "--repo", repo, "verify")
}

// Conductors implements supervisorflows.SelfReleaseHost. A repository is a
// live conductor when election.Probe finds its loop.lock held; its waiting
// runs are the exhausted ones on its board. A repository that cannot be read
// is skipped, as it cannot be asked to re-exec either.
func (h localReleaseHost) Conductors(ctx context.Context) ([]supervisorflows.SelfReleaseConductor, error) {
	var cfgs []config.Config
	seen := map[string]bool{}
	add := func(cfg config.Config) {
		if cfg.RepoRoot != "" && cfg.StateDir != "" && !seen[cfg.StateDir] {
			seen[cfg.StateDir] = true
			cfgs = append(cfgs, cfg)
		}
	}
	add(h.current)
	if h.home != "" {
		entries, err := repos.List(h.home)
		if err != nil {
			return nil, fmt.Errorf("reading the repository registry: %w", err)
		}
		for _, e := range entries {
			if info, statErr := os.Stat(e.Root); statErr != nil || !info.IsDir() {
				continue
			}
			if cfg, err := config.Load(e.Root, ""); err == nil {
				add(cfg)
			}
		}
	}
	var out []supervisorflows.SelfReleaseConductor
	for _, cfg := range cfgs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		probe, err := election.Probe(cfg.StateDir)
		if err != nil || !probe.Running || probe.PID <= 0 {
			continue // not running, or no pid to ask for its version
		}
		board, err := store.New(cfg, nil).LoadBoard()
		if err != nil {
			continue
		}
		c := supervisorflows.SelfReleaseConductor{Repo: cfg.RepoRoot, ClientID: cfg.RepoRoot, PID: probe.PID}
		if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil && layout.RepoKey != "" {
			c.ClientID = layout.RepoKey
		}
		for _, r := range board.ExhaustedRuns() {
			c.WaitingRuns = append(c.WaitingRuns, r.RunID)
		}
		out = append(out, c)
	}
	return out, nil
}

func (h localReleaseHost) ConductorVersion(ctx context.Context, pid int) (string, error) {
	return supervisorflows.RunningVersion(ctx, pid, func(_ context.Context, argv []string) (string, error) {
		res, err := h.run.Run(argv, process.Options{Timeout: reload.PreflightTimeout})
		return strings.TrimSpace(res.Stdout), err
	})
}
