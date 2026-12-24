package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/repos"
)

// runGit runs git and reports its stdout, or ok=false if it could not be run
// or exited nonzero.
//
// A package-level variable so a test can stub the git toplevel lookup without
// a process or a real repository. This is the MINIMAL seam, not the design:
// PR 3 brings the injected command-runner adapter, and this variable goes away
// into it then.
//
// The timeout is not optional: without a deadline, `git rev-parse
// --show-toplevel` wedging on a stale gitdir or an unresponsive NFS mount
// hangs `shachar config` forever. Expiry reports ok=false WITH a
// lastGitFailure, so discoverRepo refuses rather than falling back to the
// working directory: only a definitive "not a git repository" does that.
var gitTimeout = 60 * time.Second

// lastGitFailure is why the most recent runGit returned ok=false when the cause was NOT a
// definitive "not a git repository": git missing, a timeout, a broken or unreadable repository, a
// refused ownership check, an unrecognised answer. discoverRepo reads it to fail closed instead of
// quietly treating the working directory as a plain directory. It is nil after a success and after
// a definitive miss.
var lastGitFailure error

// runGit runs git under the scrubbed environment every layout probe uses (see config.GitEnv), so
// an inherited GIT_DIR, GIT_WORK_TREE or GIT_INDEX_FILE cannot choose the checkout this very
// first probe reports. See the notes above for the timeout.
var runGit = func(args ...string) (string, bool) {
	lastGitFailure = nil
	out, stderr, exit, err := config.RunGit(gitTimeout, "", args...)
	switch {
	case err != nil:
		lastGitFailure = err
		return "", false
	case exit == 0:
		return out, true
	case config.NotAGitRepository("", exit, stderr):
		return "", false
	}
	lastGitFailure = fmt.Errorf("git %s exited %d", strings.Join(args, " "), exit)
	return "", false
}

// discoverRepo finds the repository root: --repo, else $LOTAN_REPO,
// else the git toplevel of the working directory, else the working directory.
//
// --repo is a target (resolveRepoTarget): a path, else a registered repository's
// key, alias, owner/repo or unique basename from ~/.lotan/repos.json.
//
// Every branch is RESOLVED — made absolute, with symlinks resolved over the
// longest existing prefix — because repo_root is PRINTED in the `config`
// payload. A dangling symlink on the way is refused.
func discoverRepo(explicit string) (string, error) {
	if explicit != "" {
		return resolveRepoTarget(explicit, "--repo")
	}
	if env := os.Getenv(repoEnv); env != "" {
		// NOT expanded, deliberately: the flag is expanded and resolved but
		// the environment value is only resolved, so a $LOTAN_REPO
		// of "~/x" names a directory literally called "~" under the cwd.
		//
		// It LOOKS UNINTENTIONAL — discoverStateDir, the function next to it,
		// expands on BOTH of its branches — but it is kept, and the wrapper
		// exports this variable into a pane, so what it means has to stay
		// fixed. Recorded here rather than quietly fixed so a change to it is
		// a deliberate decision.
		return fspath.ResolvePrefix(env)
	}
	lastGitFailure = nil
	out, ok := runGit("rev-parse", "--show-toplevel")
	if ok {
		// Whitespace-only output names nothing. Otherwise only the terminator is trimmed: a path
		// may legitimately end in whitespace.
		if strings.TrimSpace(out) != "" {
			return fspath.ResolvePrefix(strings.TrimSuffix(out, "\n"))
		}
	} else if lastGitFailure != nil {
		// The working directory falls back to itself only on definitive evidence that it is not
		// in a repository; anything ambiguous is a refusal.
		return "", fmt.Errorf("cannot determine the repository root (%w); pass --repo to choose it", lastGitFailure)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("could not determine the current directory: %w", err)
	}
	return fspath.ResolvePrefix(cwd)
}

// resolveRepoTarget maps a --repo style target to a repository root through
// repos.Resolve: an existing or path-like value is a path (expanded and
// resolved exactly as before), otherwise the registry is consulted in the order
// key, alias, owner/repo, unique basename. An ambiguous or unknown target is an
// error naming it (and every conflicting root). It never writes.
func resolveRepoTarget(target, label string) (string, error) {
	if _, ok := expandUser(target); !ok {
		return "", homeDirError(label, target)
	}
	home, err := registryHome()
	if err != nil {
		// No usable home means no registry: only a path can be meant.
		return expandAndResolve(target, label)
	}
	res, err := repos.Resolve(home, target)
	if err != nil {
		return "", err
	}
	return res.Root, nil
}

// registryHome is the canonical user home the repository registry lives under
// (config.Layout.HomeDir resolves it the same way).
func registryHome() (string, error) {
	home, ok := expandUser("~")
	if !ok || home == "" {
		return "", errors.New("the user's home directory is unavailable")
	}
	return fspath.ResolvePrefix(home)
}

// discoverStateDir finds the state directory override: --state-dir, else
// $LOTAN_STATE_DIR, else ok=false meaning
// "take whatever the config layers give".
//
// Both branches expand a leading "~" here, unlike discoverRepo's environment
// branch.
func discoverStateDir(explicit string) (string, bool, error) {
	raw, label := explicit, "--state-dir"
	if raw == "" {
		raw, label = os.Getenv(config.StateDirEnv), config.StateDirEnv
	}
	if raw == "" {
		return "", false, nil
	}
	resolved, err := expandAndResolve(raw, label)
	if err != nil {
		return "", false, err
	}
	return resolved, true, nil
}

// buildConfig ports cli.build_config: load the layers for the discovered
// repository root, then let an explicit state directory override whatever
// they resolved to. It is the normal runtime path: when the effective state
// directory is the home-layout default it is prepared privately here, before
// any consumer's own mkdir, so nothing creates ~/.lotan/... with looser
// permissions first. An explicit state directory keeps its current
// create/path behavior and is not touched.
func buildConfig(opts options) (config.Config, error) {
	return buildConfigWith(opts, config.LoadOptions{}, false)
}

// buildWorkerClientConfig is buildConfig for the subcommands a worker runs from inside its OS
// sandbox (report, pr, done, blocked, exhausted, ask, molecule). The sandbox may hide or deny
// ~/.lotan, so when the pane's environment (or flags) already names BOTH the repository and the
// state directory and no extra config file was requested, an unreadable user-global or home-local
// config layer counts as absent, tier bindings are not validated, and a permission error preparing
// the default state directory is tolerated (the host wrapper prepared it before entering the
// sandbox). Every other invocation is exactly buildConfig, so an explicit --config or
// LOTAN_CONFIG, and the layers they add, behave as outside a sandbox.
func buildWorkerClientConfig(opts options) (config.Config, error) {
	if envCfg, _ := os.LookupEnv(config.ConfigPathEnv); opts.config != "" || envCfg != "" {
		return buildConfig(opts)
	}
	if opts.repo == "" && os.Getenv(repoEnv) == "" {
		return buildConfig(opts)
	}
	if envState, _ := os.LookupEnv(config.StateDirEnv); opts.stateDir == "" && envState == "" {
		return buildConfig(opts)
	}
	return buildConfigWith(opts, config.LoadOptions{TolerateUnreadableHome: true}, true)
}

func buildConfigWith(opts options, load config.LoadOptions, tolerateStatePermission bool) (config.Config, error) {
	cfg, layout, err := resolveConfigWithLayout(opts, load)
	if err != nil {
		return config.Config{}, err
	}
	if cfg.StateDir == layout.DefaultStateDir {
		if err := fspath.EnsurePrivateDir(cfg.StateDir); err != nil &&
			(!tolerateStatePermission || !errors.Is(err, fs.ErrPermission)) {
			return config.Config{}, errs.Configf("%s: cannot prepare the default state directory: %v", cfg.StateDir, err)
		}
	}
	// Runtime access to a real Git repository registers it in ~/.lotan/repos.json, best effort:
	// a registry failure never fails the command. Never from inside a worker sandbox, which
	// may not see ~/.lotan, and never for a plain non-Git directory.
	if !tolerateStatePermission && layout.GitCommonDir != "" {
		_, _ = repos.Touch(layout, time.Now())
	}
	return cfg, nil
}

// resolveConfig is buildConfig without the side effect: the same layers, the
// same trust and legacy-state refusals and the same state-dir precedence
// (--state-dir > LOTAN_STATE_DIR > TOML > default), but it creates
// nothing. Config inspection and diagnostics use it.
//
// The --config path is expanded but NOT resolved: the explicit layer is fatal when missing,
// and the operator's own spelling is what belongs in that message.
func resolveConfig(opts options) (config.Config, error) {
	cfg, _, err := resolveConfigWithLayout(opts, config.LoadOptions{})
	return cfg, err
}

func resolveConfigWithLayout(opts options, load config.LoadOptions) (config.Config, config.Layout, error) {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return config.Config{}, config.Layout{}, err
	}
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return config.Config{}, config.Layout{}, homeDirError("--config", opts.config)
		}
		explicit = expanded
	}
	cfg, err := config.LoadWithOptions(repoRoot, explicit, load)
	if err != nil {
		return config.Config{}, config.Layout{}, err
	}
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return config.Config{}, config.Layout{}, err
	}
	stateDir, ok, err := discoverStateDir(opts.stateDir)
	if err != nil {
		return config.Config{}, config.Layout{}, err
	}
	if ok {
		cfg.StateDir = stateDir
	}
	return cfg, layout, nil
}

// resolveUserConfig is resolveConfig for a command running in the user scope regardless of its
// repository selectors (the deprecated --user): it loads only the user-global layers plus
// $LOTAN_CONFIG and --config, never calls discoverRepo, and creates nothing. --state-dir and
// $LOTAN_STATE_DIR still override the state directory, as in resolveConfig.
func resolveUserConfig(opts options) (config.Config, error) {
	home, err := registryHome()
	if err != nil {
		return config.Config{}, err
	}
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return config.Config{}, homeDirError("--config", opts.config)
		}
		explicit = expanded
	}
	cfg, err := config.LoadUser(home, explicit, config.LoadOptions{})
	if err != nil {
		return config.Config{}, err
	}
	stateDir, ok, err := discoverStateDir(opts.stateDir)
	if err != nil {
		return config.Config{}, err
	}
	if ok {
		cfg.StateDir = stateDir
	}
	return cfg, nil
}

// expandAndResolve expands a leading "~" and resolves the result, for a value
// that came from the command line or the environment.
func expandAndResolve(value, label string) (string, error) {
	expanded, ok := expandUser(value)
	if !ok {
		return "", homeDirError(label, value)
	}
	return fspath.ResolvePrefix(expanded)
}

// homeDirError is what an unexpandable "~name" (or an undeterminable home)
// becomes: a refusal that names the setting, exit 2.
func homeDirError(label, value string) error {
	return fmt.Errorf(
		"%s names a home directory that cannot be resolved: %q — only \"~\" and \"~/...\" are expanded",
		label, value)
}

// expandUser expands "~" and "~/..." only; an empty HOME means "/" and an
// unset HOME falls back to the passwd entry.
func expandUser(path string) (string, bool) {
	return fspath.ExpandUser(path)
}
