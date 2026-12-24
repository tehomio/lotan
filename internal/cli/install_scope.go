package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/store"
)

// detectedScope is the one install scope a command invocation resolves to.
type detectedScope string

const (
	scopeSource   detectedScope = "source"
	scopeConsumer detectedScope = "consumer"
	scopeUser     detectedScope = "user"
)

// resolvedScope holds the detected scope, its config.Layout and its install.Target.
type resolvedScope struct {
	scope  detectedScope
	layout config.Layout
	target install.Target
	inRepo bool
}

// removedScopeFlags holds the hidden --user and --stealth flags registered on
// init, update, verify, activate and tiers resolve. --stealth exits 2 naming
// the plain command before any read or write on all five. --user does the same
// on activate and tiers resolve (check); on init, update and verify it is the
// deprecated user-scope alias an older release still sends (checkLegacyUser).
type removedScopeFlags struct {
	user    *bool
	stealth *bool
}

// addRemovedScopeFlags registers hidden --user and --stealth flags on fs.
func addRemovedScopeFlags(fs *pflag.FlagSet) removedScopeFlags {
	u := fs.Bool("user", false, "")
	s := fs.Bool("stealth", false, "")
	_ = fs.MarkHidden("user")
	_ = fs.MarkHidden("stealth")
	return removedScopeFlags{user: u, stealth: s}
}

// check returns (exitUsage, false) when --user or --stealth was passed,
// printing the standard migration message to stderr before any read or write.
func (f removedScopeFlags) check(cmd string, stderr io.Writer) (int, bool) {
	if (f.user != nil && *f.user) || (f.stealth != nil && *f.stealth) {
		_, _ = fmt.Fprintf(stderr, "%s: --user/--stealth were removed; run %s %s\n", config.Program, config.Program, cmd)
		return exitUsage, false
	}
	return 0, true
}

// checkLegacyUser is check for init, update and verify. --stealth exits 2 naming
// the plain command before any read or write and wins over --user, with no
// deprecation line. --user alone is accepted as the user scope wherever the
// command runs: it prints one deprecation line to stderr and reports forceUser,
// which resolveScope turns into the user scope without reading any repository.
// Releases up to v0.19.0 send it (the post-swap `verify --user` health probe,
// `update --assets-only --user`, the supervisor self-release `init --user`).
func (f removedScopeFlags) checkLegacyUser(cmd string, stderr io.Writer) (forceUser bool, code int, ok bool) {
	if f.stealth != nil && *f.stealth {
		_, _ = fmt.Fprintf(stderr, "%s: --stealth was removed; run %s %s\n", config.Program, config.Program, cmd)
		return false, exitUsage, false
	}
	if f.user != nil && *f.user {
		_, _ = fmt.Fprintf(stderr, "%s: %s --user is deprecated and selects the user scope; it will be removed once no supported release sends it\n", config.Program, cmd)
		return true, 0, true
	}
	return false, 0, true
}

// scopeForLayout maps a resolved Layout onto one of the three scopes.
func scopeForLayout(layout config.Layout) detectedScope {
	switch {
	case config.IsLotanSource(layout):
		return scopeSource
	case layout.GitCommonDir != "":
		return scopeConsumer
	default:
		return scopeUser
	}
}

// resolveScope is resolveDetectedScope for the commands that accept the
// deprecated --user. With forceUser it returns the user scope without calling
// detectRepoRoot: --repo, $LOTAN_REPO and the working directory are ignored,
// so no repository is read.
func resolveScope(opts options, forceUser bool) (resolvedScope, error) {
	if !forceUser {
		return resolveDetectedScope(opts)
	}
	home, err := registryHome()
	if err != nil {
		return resolvedScope{}, err
	}
	layout := config.UserLayout(home)
	target, err := install.ResolveTarget(layout)
	if err != nil {
		return resolvedScope{}, err
	}
	return resolvedScope{scope: scopeUser, layout: layout, target: target}, nil
}

// resolveDetectedScope resolves the invocation's scope, Layout and install.Target
// without writing anything. Outside any Git repository (when --repo is not set
// and cwd is not in a repository), it returns scopeUser with config.UserLayout.
func resolveDetectedScope(opts options) (resolvedScope, error) {
	root, inRepo, err := detectRepoRoot(opts)
	if err != nil {
		return resolvedScope{}, err
	}
	if !inRepo {
		home, err := registryHome()
		if err != nil {
			return resolvedScope{}, err
		}
		layout := config.UserLayout(home)
		target, err := install.ResolveTarget(layout)
		if err != nil {
			return resolvedScope{}, err
		}
		return resolvedScope{scope: scopeUser, layout: layout, target: target}, nil
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return resolvedScope{}, err
	}
	scope := scopeForLayout(layout)
	if scope == scopeUser {
		// --repo or $LOTAN_REPO pointed at a non-Git directory: outside any repository.
		ul := config.UserLayout(layout.HomeDir)
		target, err := install.ResolveTarget(ul)
		if err != nil {
			return resolvedScope{}, err
		}
		return resolvedScope{scope: scopeUser, layout: ul, target: target}, nil
	}
	target, err := install.ResolveTarget(layout)
	if err != nil {
		return resolvedScope{}, err
	}
	return resolvedScope{scope: scope, layout: layout, target: target, inRepo: true}, nil
}

// detectRepoRoot finds the repository root if the invocation is inside a Git
// repository (or --repo / $LOTAN_REPO was given). When neither --repo nor
// $LOTAN_REPO is set and cwd is outside any Git repository, it returns ("", false, nil).
func detectRepoRoot(opts options) (string, bool, error) {
	if opts.repo != "" {
		root, err := resolveRepoTarget(opts.repo, "--repo")
		return root, err == nil, err
	}
	if env := os.Getenv(repoEnv); env != "" {
		root, err := fspath.ResolvePrefix(env)
		return root, err == nil, err
	}
	lastGitFailure = nil
	out, ok := runGit("rev-parse", "--show-toplevel")
	if ok && strings.TrimSpace(out) != "" {
		root, err := fspath.ResolvePrefix(strings.TrimSuffix(out, "\n"))
		return root, err == nil, err
	}
	if !ok && lastGitFailure != nil {
		return "", false, fmt.Errorf("cannot determine the repository root (%w); pass --repo to choose it", lastGitFailure)
	}
	return "", false, nil
}

// resolveUserTarget returns the user-scope install.Target for layout's home,
// even when layout itself is the Lotan source checkout.
func resolveUserTarget(layout config.Layout) (install.Target, error) {
	home := layout.HomeDir
	if home == "" {
		var err error
		if home, err = registryHome(); err != nil {
			return install.Target{}, err
		}
	}
	return install.ResolveTarget(config.UserLayout(home))
}

// hasLiveRun reports whether the repository configured by cfg currently has any
// active run. It fails closed: if StateDir is empty or the runs directory or
// board cannot be read, it returns true so checkout files are never deleted
// underneath an unknown or unreadable state directory.
func hasLiveRun(cfg config.Config) bool {
	if cfg.StateDir == "" {
		return true
	}
	info, err := os.Stat(cfg.RunsDir())
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	if !info.IsDir() {
		return true
	}
	board, err := store.New(cfg, nil).LoadBoard()
	if err != nil {
		return true
	}
	for _, run := range board.Runs {
		if run.Active() {
			return true
		}
	}
	return false
}

// rerenderRegisteredConsumers re-renders every registered consumer repository
// under home whose RenderedRoot already exists. Repositories that are gone,
// moved, or the Lotan source checkout are skipped. It returns every rendered
// settings activation that replaced model bindings (with its backup), even
// beside an error, so the caller can report them.
func rerenderRegisteredConsumers(home string) ([]activation.Replacement, error) {
	if home == "" {
		return nil, nil
	}
	registered, err := repos.List(home)
	if errors.Is(err, fspath.ErrUnsafePrivatePath) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list registered repositories: %w", err)
	}
	var errs []error
	var replaced []activation.Replacement
	for _, reg := range registered {
		if reg.Root == "" {
			continue
		}
		layout, err := config.ResolveLayout(reg.Root)
		if err != nil || layout.RepoKey != reg.Key || config.IsLotanSource(layout) || layout.RepoDir == "" {
			continue
		}
		renderedDir := filepath.Join(layout.RepoDir, config.RenderedDirName)
		if info, err := os.Stat(renderedDir); err != nil || !info.IsDir() {
			continue
		}
		cfg, cfgErr := config.Load(layout.RepoRoot, "")
		if cfgErr != nil {
			cfg = config.DefaultConfig(layout.RepoRoot)
		}
		var harnesses []string
		if h, err := harness.For(cfg.Worker.Harness); err == nil {
			harnesses = []string{string(h.Kind())}
		}
		roots := assetroots.Resolve(cfg, layout)
		rep, err := install.InstallRepoRender(roots, install.RepoRenderOptions{Harnesses: harnesses})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", reg.Root, err))
		}
		if rep.SettingsReplaced.Message() != "" {
			replaced = append(replaced, rep.SettingsReplaced)
		}
	}
	return replaced, errors.Join(errs...)
}
