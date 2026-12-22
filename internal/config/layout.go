// Per-repository home layout: where a repository's local config, default state
// and the user-wide usage files live under ~/.lotan, keyed by the repository's
// Git identity rather than by checkout path.
//
// Everything here is read-only: ResolveLayout and the path helpers run git and
// stat, never create a directory or read a config. Creating the private tree
// is fspath.EnsurePrivateDir's job, called by the runtime command path only when
// the default state directory is the one in use.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// Names of the entries under ~/.lotan.
const (
	reposDirName      = "repos"
	dirsDirName       = "dirs"
	homeConfigName    = "config.toml"
	homeStateName     = "state"
	usageSnapshotName = "usage.json"
	usageLockName     = "usage.lock"
	usageWriterName   = "usage-writer"
	agyFallbackName   = "agy-fallback.json"
	reposIndexName    = "repos.json"
	migrationsDirName = "migrations"
	overlayDirName    = "overlay"
	userAssetsDirName = "user-assets"
	renderedDirName   = "rendered"
)

// lotanSourceMarker is the generated file, relative to the repository root, that only the Lotan
// source checkout carries. It is half of source detection; the other half is the remote.
const lotanSourceMarker = "internal/payload/gen/main.go"

// ReposIndexPath is the user-wide repository registry, <home>/.lotan/repos.json. It is a pure path
// helper: nothing is read, created or checked. home is the canonical user's home (Layout.HomeDir).
func ReposIndexPath(home string) string {
	return filepath.Join(fspath.PrivateRootUnder(home), reposIndexName)
}

// layoutGitTimeout bounds every git call the layout makes. A package variable so a test can
// provoke the timeout path without waiting a minute.
var layoutGitTimeout = 30 * time.Second

// Layout is where one repository's home-scoped files live. See ResolveLayout.
type Layout struct {
	// HomeDir is the canonical user's home.
	HomeDir string
	// PrivateRoot is the private root under HomeDir: ~/.lotan
	// (fspath.PrivateRootUnder). Every path below lives under it.
	PrivateRoot string
	// RepoRoot is the canonical policy root the layout was resolved for.
	RepoRoot string
	// GitCommonDir is the canonical Git common directory shared by every linked worktree;
	// empty for the non-Git directory fallback.
	GitCommonDir string
	// RepoKey is the lowercase hex SHA-256 of the canonical common-dir path (of RepoRoot for
	// the non-Git fallback).
	RepoKey string
	// RepoDir is ~/.lotan/repos/<RepoKey> (~/.lotan/dirs/<RepoKey> for non-Git).
	RepoDir string
	// UserConfigPath is ~/.lotan/config.toml, the user-global layer every repository loads
	// first after the built-in defaults.
	UserConfigPath string
	// LocalConfigPath is RepoDir/config.toml, the automatic home layer.
	LocalConfigPath string
	// DefaultStateDir is RepoDir/state.
	DefaultStateDir string
	// UsageSnapshotPath, UsageLockPath and UsageWriterPath are the user-wide usage files: the
	// published snapshot, the writer lease, and the diagnostic record of the last lease holder's
	// RepoKey (written by the holder, never read to choose a role). No state directory, cwd or
	// telemetry variable moves them.
	UsageSnapshotPath string
	UsageLockPath     string
	UsageWriterPath   string
	// AgyFallbackPath is ~/.lotan/agy-fallback.json, the user-wide latch for the google-ai-ultra
	// -> agy fallback shared by every repository, the scheduler, the CLI and the Pi extension.
	AgyFallbackPath string
	// MigrationDir holds the per-repository migration journal and lock.
	MigrationDir string
	// OwnerRepoKey is the lowercase owner/repo key from the origin remote: "<owner>/<repo>" on
	// github.com, "<host>/<owner>/<repo>" elsewhere. "" means origin is missing, local or not a
	// safe owner/repo, and RepoKey stands in for it (see RepoLayerDir).
	OwnerRepoKey string
	// LotanSource reports that RepoRoot is a Lotan source checkout: the generated payload marker
	// is a regular file there AND the origin or upstream remote is github.com tehomio/lotan. Read
	// it through IsLotanSource.
	LotanSource bool
	// UserLayerDir is ~/.lotan/overlay, the user-global overlay layer.
	UserLayerDir string
	// RepoLayerDir is ~/.lotan/overlay/repos/<OwnerRepoKey, else RepoKey>, the per-repository
	// overlay layer.
	RepoLayerDir string
	// UserCoreRoot is ~/.lotan/user-assets, the user-scope install of the core payload.
	UserCoreRoot string
	// UserRenderedRoot is UserCoreRoot/rendered.
	UserRenderedRoot string
	// FormulasDir is <home>/.beads/formulas, bd's user formula search path.
	FormulasDir string
}

// IsLotanSource reports whether the layout's repository is the Lotan source checkout (see
// Layout.LotanSource). It is false for a layout ResolveLayout did not produce.
func IsLotanSource(l Layout) bool {
	return l.LotanSource
}

// UserLayout is the repository-independent part of the layout under home, for callers outside any
// repository: HomeDir, PrivateRoot, UserConfigPath, UserLayerDir, UserCoreRoot, UserRenderedRoot
// and FormulasDir. Every repository field is empty. It is a pure path helper: home is used as
// given and nothing is read, created or checked.
func UserLayout(home string) Layout {
	l := Layout{HomeDir: home}
	l.setUserFields()
	return l
}

// setUserFields fills the user-wide paths derived from HomeDir.
func (l *Layout) setUserFields() {
	appRoot := fspath.PrivateRootUnder(l.HomeDir)
	l.PrivateRoot = appRoot
	l.UserConfigPath = filepath.Join(appRoot, homeConfigName)
	l.UserLayerDir = filepath.Join(appRoot, overlayDirName)
	l.UserCoreRoot = filepath.Join(appRoot, userAssetsDirName)
	l.UserRenderedRoot = filepath.Join(l.UserCoreRoot, renderedDirName)
	l.FormulasDir = filepath.Join(l.HomeDir, ".beads", "formulas")
}

// ResolveLayout derives the home layout for repoRoot, the caller's policy root (it is never
// replaced by the primary worktree). It is read-only.
//
// The identity is the canonical Git common directory, from `git -C <root> rev-parse
// --path-format=absolute --git-common-dir`, so every linked worktree, a symlinked route and a
// subdirectory share one RepoKey while an independent clone with the same name or remote gets
// another. Inherited repository-selection variables (GIT_DIR and friends) are ignored.
//
// Only a definitive "not a git repository" answer permits the separate non-Git namespace under
// ~/.lotan/dirs, keyed by the canonical directory, with no GitCommonDir and no usage-writer
// eligibility. Missing git, an unsafe or bare repository, malformed output, a timeout or any other
// ambiguous git failure is an error, never a fallback. A layout whose private paths would overlap
// the checkout, the common Git metadata or another registered worktree is refused.
func ResolveLayout(repoRoot string) (Layout, error) {
	layout, _, err := resolveLayout(repoRoot)
	return layout, err
}

// resolveLayout is ResolveLayout plus the canonical registered worktrees it listed, so a caller
// that also needs them (the legacy guard) does not run git twice.
func resolveLayout(repoRoot string) (Layout, []string, error) {
	if repoRoot == "" {
		return Layout{}, nil, errs.Configf("cannot resolve the home layout: the repository root is empty")
	}
	root, err := fspath.ResolvePrefix(repoRoot)
	if err != nil {
		return Layout{}, nil, errs.Configf("%s: cannot resolve the repository root: %v", repoRoot, err)
	}
	home, err := canonicalHome()
	if err != nil {
		return Layout{}, nil, err
	}
	layout := Layout{HomeDir: home, RepoRoot: root}

	commonDir, isRepo, err := gitCommonDir(root)
	if err != nil {
		return Layout{}, nil, err
	}
	worktrees := []string{root}
	layout.setUserFields()
	appRoot := layout.PrivateRoot
	var remotes map[string]string
	if isRepo {
		layout.GitCommonDir = commonDir
		layout.RepoKey = hashPath(commonDir)
		layout.RepoDir = filepath.Join(appRoot, reposDirName, layout.RepoKey)
		worktrees, err = listWorktrees(root)
		if err != nil {
			return Layout{}, nil, err
		}
		remotes, err = remoteURLs(root)
		if err != nil {
			return Layout{}, nil, err
		}
	} else {
		layout.RepoKey = hashPath(root)
		layout.RepoDir = filepath.Join(appRoot, dirsDirName, layout.RepoKey)
	}
	layout.LocalConfigPath = filepath.Join(layout.RepoDir, homeConfigName)
	layout.DefaultStateDir = filepath.Join(layout.RepoDir, homeStateName)
	layout.UsageSnapshotPath = filepath.Join(appRoot, usageSnapshotName)
	layout.UsageLockPath = filepath.Join(appRoot, usageLockName)
	layout.UsageWriterPath = filepath.Join(appRoot, usageWriterName)
	layout.AgyFallbackPath = filepath.Join(appRoot, agyFallbackName)
	layout.MigrationDir = filepath.Join(appRoot, migrationsDirName)
	layout.OwnerRepoKey = ownerRepoKey(remotes["origin"])
	layerKey := layout.OwnerRepoKey
	if layerKey == "" {
		layerKey = layout.RepoKey
	}
	layout.RepoLayerDir = filepath.Join(layout.UserLayerDir, reposDirName, filepath.FromSlash(layerKey))
	layout.LotanSource = hasLotanSourceMarker(root) &&
		(isLotanRemote(remotes["origin"]) || isLotanRemote(remotes["upstream"]))

	if isRepo {
		// A checkout (this one, another registered linked worktree) or the shared Git metadata
		// that contains ~/.lotan, or sits inside it, would put private files into a tree
		// git controls — including a checkout at the user's home. A plain non-Git directory
		// is not a checkout and has no such tree.
		for _, path := range append([]string{root, commonDir}, worktrees...) {
			if pathsOverlap(appRoot, path) {
				return Layout{}, nil, errs.Configf(
					"%s: refusing the home layout: %s overlaps the repository or its Git metadata (%s), "+
						"so private shachar files would land inside a checkout", root, appRoot, path)
			}
		}
	}
	return layout, worktrees, nil
}

// remoteURLs reads the origin and upstream remote URLs of root's repository with one `git config
// --get-regexp`, which reads the shared common-directory config from a linked worktree too. The
// map is keyed by remote name; a remote set more than once keeps its first URL, as `git remote
// get-url` does. git exits 1 when no key matches: that is "no remotes", not a failure.
func remoteURLs(root string) (map[string]string, error) {
	stdout, _, exit, err := runLayoutGit(root, "config", "--get-regexp", `^remote\.(origin|upstream)\.url$`)
	if err != nil {
		return nil, errs.Configf("%s: cannot read the origin and upstream remotes: %v", root, err)
	}
	switch exit {
	case 0:
	case 1:
		return nil, nil
	default:
		return nil, errs.Configf("%s: cannot read the origin and upstream remotes (git config exited %d)", root, exit)
	}
	urls := map[string]string{}
	for _, line := range strings.Split(stdout, "\n") {
		key, value, _ := strings.Cut(line, " ")
		name, ok := strings.CutPrefix(key, "remote.")
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, ".url")
		if !ok || (name != "origin" && name != "upstream") {
			continue
		}
		if _, seen := urls[name]; !seen {
			urls[name] = value
		}
	}
	return urls, nil
}

// hasLotanSourceMarker reports whether the generated payload marker is a regular file at root.
func hasLotanSourceMarker(root string) bool {
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(lotanSourceMarker)))
	return err == nil && info.Mode().IsRegular()
}

// canonicalHome is the user's home with symlinks in its existing prefix resolved; it must be
// absolute and an existing directory.
func canonicalHome() (string, error) {
	home, ok := fspath.ExpandUser("~")
	if !ok || !filepath.IsAbs(home) {
		return "", errs.Configf("cannot resolve the home layout: the user's home directory is unavailable or not absolute")
	}
	canonical, err := fspath.ResolvePrefix(home)
	if err != nil {
		return "", errs.Configf("%s: cannot resolve the home directory: %v", home, err)
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return "", errs.Configf("%s: the home directory is not an existing directory", canonical)
	}
	return canonical, nil
}

// hashPath is the lowercase hex SHA-256 of the path's bytes.
func hashPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// pathsOverlap reports whether a and b are the same path or one contains the other.
func pathsOverlap(a, b string) bool {
	return pathWithin(a, b) || pathWithin(b, a)
}

// pathWithin reports whether path equals dir or is below it.
func pathWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// gitEnvPassthrough are the only inherited variables a layout git probe sees. It is an allowlist,
// not a blocklist of GIT_* names: repository selection (GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR,
// GIT_INDEX_FILE, GIT_OBJECT_DIRECTORY, ...) and injected configuration (GIT_CONFIG_COUNT/KEY_n/
// VALUE_n, GIT_CONFIG_PARAMETERS) must not decide which repository, index or worktree set a probe
// answers about. What stays is what git needs to run and to read the operator's own configuration.
var gitEnvPassthrough = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "XDG_CONFIG_HOME",
	"GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
}

// GitEnv is the scrubbed environment (as a map, the shape process.Options.Env takes) every
// identity, enumeration and tracked-file probe runs git under. A stable English diagnostic is what
// tells "not a repository" from every other failure, and no prompt may block a bounded probe.
func GitEnv() map[string]string {
	env := map[string]string{
		"LC_ALL": "C", "LANGUAGE": "C", "GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0",
	}
	for _, name := range gitEnvPassthrough {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}

func layoutGitEnv() []string {
	env := GitEnv()
	out := make([]string, 0, len(env))
	for name, value := range env {
		out = append(out, name+"="+value)
	}
	return out
}

// startupGit is the git executable found on PATH when the process started. A caller that later
// narrows PATH (to prove it runs no helper tools) does not change which git this binary resolves
// identity with; a git that was never found at start, or whose file has since vanished, still
// fails closed. A package variable so a test can stand in "git is missing".
var startupGit, _ = exec.LookPath("git")

// layoutGitExecutable is the git to run: the one PATH finds now (so a stand-in earlier on PATH is
// honoured), else the one found at startup, else "git" (which then fails to start).
func layoutGitExecutable() string {
	if path, err := exec.LookPath("git"); err == nil {
		return path
	}
	if startupGit != "" {
		return startupGit
	}
	return "git"
}

// runLayoutGit runs git -C root args with a bounded lifetime and a scrubbed environment.
func runLayoutGit(root string, args ...string) (stdout, stderr string, exit int, err error) {
	return RunGit(layoutGitTimeout, root, args...)
}

// RunGit runs git under the scrubbed GitEnv for at most timeout, in dir (the process's own
// directory when dir is empty), and reports its streams and exit code. err is non-nil only when
// git could not be run to completion (not found, could not start, timed out); a non-zero exit is
// not an error here. The cmd package's repository discovery uses it too, so the first probe that
// selects the checkout is as insulated from inherited Git overrides as the identity probes.
func RunGit(timeout time.Duration, dir string, args ...string) (stdout, stderr string, exit int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	argv := args
	if dir != "" {
		argv = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, layoutGitExecutable(), argv...)
	cmd.Env = layoutGitEnv()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	// A killed git's children may hold the pipes open; do not wait on them forever.
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", "", 0, fmt.Errorf("git %s timed out after %s", args[0], timeout)
	}
	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		return out.String(), errOut.String(), 0, nil
	case errors.As(runErr, &exitErr):
		return out.String(), errOut.String(), exitErr.ExitCode(), nil
	}
	return "", "", 0, runErr
}

// git reports a discovery that walked up from the directory and found no repository at all in
// exactly two forms (setup.c, GIT_DIR_HIT_CEILING and GIT_DIR_HIT_MOUNT_POINT):
//
//   - the walk reached the filesystem root: one line, the marker then the name it looked for;
//   - the walk stopped at a filesystem boundary first (a directory on its own mount: a tmpfs
//     /tmp, a separate /home): the marker naming the mount point, then a fixed second line.
//
// The same "fatal: not a git repository" prefix also reports a repository that IS there but broken
// (a gitfile pointing at a missing or invalid directory: "fatal: not a git repository: /path"), so
// only these two exact forms count as a miss.
const (
	notARepositoryDiscoveryMiss = "fatal: not a git repository (or any of the parent directories): "
	notARepositoryMountMiss     = "fatal: not a git repository (or any parent up to mount point "
	notARepositoryMountStop     = ")\nStopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set)."
)

// isDiscoveryMiss reports whether stderr is, in full, one of git's two discovery-miss diagnostics.
func isDiscoveryMiss(stderr string) bool {
	text := strings.TrimSuffix(stderr, "\n")
	if name, ok := strings.CutPrefix(text, notARepositoryDiscoveryMiss); ok {
		return name != "" && !strings.ContainsRune(name, '\n')
	}
	if rest, ok := strings.CutPrefix(text, notARepositoryMountMiss); ok {
		mount, ok := strings.CutSuffix(rest, notARepositoryMountStop)
		return ok && filepath.IsAbs(mount) && !strings.ContainsRune(mount, '\n')
	}
	return false
}

// NotAGitRepository reports whether a failed git probe run from dir is a DEFINITIVE discovery miss:
// exit 128 with one of git's two discovery-miss diagnostics and nothing else, and no Git marker
// (.git file, directory or link, whatever it holds) at dir or any ancestor. The ancestor walk goes
// to the root whatever git stopped at, so a marker above a filesystem boundary git did not cross
// still defeats the miss. Everything else — an unreadable or broken marker, a dubious-ownership
// refusal, a bare repository, a timeout, an unrecognised diagnostic — is ambiguous, and an
// ambiguous result must fail closed rather than change namespaces. dir "" means the process's
// working directory.
func NotAGitRepository(dir string, exit int, stderr string) bool {
	if exit != 128 || !isDiscoveryMiss(stderr) {
		return false
	}
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return false
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for cur := abs; ; {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); !errors.Is(err, fs.ErrNotExist) {
			// A marker exists, or could not be examined: not a definitive miss.
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return true
		}
		cur = parent
	}
}

// gitCommonDir asks git for root's canonical common directory. isRepo=false only on git's
// definitive "not a git repository" answer; every other outcome that is not a usable work tree is
// an error.
func gitCommonDir(root string) (dir string, isRepo bool, err error) {
	stdout, stderr, exit, err := runLayoutGit(root, "rev-parse",
		"--is-bare-repository", "--is-inside-work-tree", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", false, errs.Configf("%s: cannot determine the Git identity (%v); refusing to fall back to a non-Git namespace", root, err)
	}
	if NotAGitRepository(root, exit, stderr) {
		return "", false, nil
	}
	if exit != 0 {
		return "", false, errs.Configf("%s: cannot determine the Git identity (git rev-parse exited %d); refusing to fall back to a non-Git namespace", root, exit)
	}
	bare, rest, _ := strings.Cut(stdout, "\n")
	inside, rest, _ := strings.Cut(rest, "\n")
	switch {
	case bare == "true":
		return "", false, errs.Configf("%s: a bare Git repository has no checkout to configure", root)
	case bare != "false" || (inside != "true" && inside != "false"):
		return "", false, errs.Configf("%s: git rev-parse printed an unrecognised answer", root)
	case inside != "true":
		return "", false, errs.Configf("%s: the repository root is inside a Git directory, not a work tree", root)
	}
	if !strings.HasSuffix(rest, "\n") {
		return "", false, errs.Configf("%s: git rev-parse printed an unterminated common directory", root)
	}
	// Only the terminator is trimmed: a path may legitimately end in whitespace.
	raw := strings.TrimSuffix(rest, "\n")
	if raw == "" || !filepath.IsAbs(raw) {
		return "", false, errs.Configf("%s: git rev-parse printed a common directory that is not an absolute path", root)
	}
	canonical, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", false, errs.Configf("%s: cannot resolve the Git common directory: %v", raw, err)
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return "", false, errs.Configf("%s: the Git common directory does not exist", canonical)
	}
	return canonical, true, nil
}

// listWorktrees returns the canonical paths of every worktree git registers for root's
// repository, in git's order, from `git worktree list --porcelain -z`. A registered path that is
// gone (a prunable worktree) keeps its lexical form.
func listWorktrees(root string) ([]string, error) {
	stdout, _, exit, err := runLayoutGit(root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, errs.Configf("%s: cannot list the registered worktrees: %v", root, err)
	}
	if exit != 0 {
		return nil, errs.Configf("%s: cannot list the registered worktrees (git worktree list exited %d)", root, exit)
	}
	var out []string
	seen := map[string]bool{}
	for _, field := range strings.Split(stdout, "\x00") {
		path, ok := strings.CutPrefix(field, "worktree ")
		if !ok {
			continue
		}
		if !filepath.IsAbs(path) {
			return nil, errs.Configf("%s: git listed a worktree that is not an absolute path", root)
		}
		canonical, rerr := fspath.ResolvePrefix(path)
		if rerr != nil {
			return nil, errs.Configf("%s: cannot resolve the registered worktree: %v", path, rerr)
		}
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	if len(out) == 0 {
		return nil, errs.Configf("%s: git listed no worktrees", root)
	}
	return out, nil
}

// LayerPaths returns the config files to layer, lowest precedence first, existing or not: the
// user-global config.toml under the private root, the root's committed policy (NeutralConfigRelPath), this layout's home-local layer,
// $LOTAN_CONFIG when set and
// non-empty, then explicit when non-empty. An unexpandable ~name in the environment value is an
// error.
func (l Layout) LayerPaths(explicit string) ([]string, error) {
	if err := requireExpandableConfigEnv(); err != nil {
		return nil, err
	}
	paths := []string{
		l.UserConfigPath,
		filepath.Join(l.RepoRoot, NeutralConfigRelPath),
		l.LocalConfigPath,
	}
	if env := os.Getenv(ConfigPathEnv); env != "" {
		expanded, _ := fspath.ExpandUser(env)
		paths = append(paths, filepath.Clean(expanded))
	}
	if explicit != "" {
		paths = append(paths, explicit)
	}
	return paths, nil
}

// ResolvedLayerPaths names the files Load layers for repoRoot and reports the same layout,
// legacy-state and home-layer trust failures Load does, without reading any layer's contents.
func ResolvedLayerPaths(repoRoot, explicit string) ([]string, error) {
	if err := requireExpandableConfigEnv(); err != nil {
		return nil, err
	}
	layout, worktrees, err := resolveLayout(repoRoot)
	if err != nil {
		return nil, err
	}
	if err := checkLegacyWith(layout, worktrees); err != nil {
		return nil, err
	}
	for _, open := range []func(Layout, bool) (*os.File, error){openUserGlobalLayer, openHomeLayer} {
		f, err := open(layout, false)
		if err != nil {
			return nil, err
		}
		if f != nil {
			_ = f.Close()
		}
	}
	return layout.LayerPaths(explicit)
}

// LayerPaths returns the config files to layer for repoRoot, lowest precedence first, or nil when
// they cannot be resolved. It is the read-only compatibility form of ResolvedLayerPaths; a caller
// that must tell a failure from "no layers" uses that.
func LayerPaths(repoRoot, explicit string) []string {
	paths, err := ResolvedLayerPaths(repoRoot, explicit)
	if err != nil {
		return nil
	}
	return paths
}

// openHomeLayer opens the automatic home-local layer through the private-path validator: it must
// be a regular, single-link, owner-owned 0600 file reached without a symlink, inside a private
// ~/.lotan tree outside the repository. A missing file or parent is the normal case and returns
// (nil, nil); everything else unsafe or unreadable is a config error naming the path and reason.
func openHomeLayer(l Layout, tolerateUnreadable bool) (*os.File, error) {
	f, err := fspath.OpenPrivateRegular(l.LocalConfigPath)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) || (tolerateUnreadable && errors.Is(err, fs.ErrPermission)) {
		return nil, nil
	}
	return nil, errs.Configf("%s: refusing the home-local config layer: %v", l.LocalConfigPath, err)
}

// openUserGlobalLayer opens the user-global ~/.lotan/config.toml under the same private-file
// rule as the home-local layer: a regular, single-link, owner-owned 0600 file reached without a
// symlink. A missing file is the normal case and returns (nil, nil); anything unsafe is a config
// error naming the path and reason, raised before a byte of it is decoded.
func openUserGlobalLayer(l Layout, tolerateUnreadable bool) (*os.File, error) {
	return openUserGlobalPath(l.UserConfigPath, tolerateUnreadable)
}

func openUserGlobalPath(path string, tolerateUnreadable bool) (*os.File, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) || (tolerateUnreadable && errors.Is(err, fs.ErrPermission)) {
		return nil, nil
	}
	return nil, errs.Configf("%s: refusing the user-global config layer: %v", path, err)
}

// readUserGlobalLayer reads the user-global layer at path; ok is false when it is absent.
func readUserGlobalLayer(path string) (data []byte, ok bool, err error) {
	f, err := openUserGlobalPath(path, false)
	if err != nil || f == nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	data, err = io.ReadAll(f)
	if err != nil {
		return nil, false, errs.Configf("%s: %v", path, err)
	}
	return data, true, nil
}

// GlobalDir is the layout's private root (PrivateRoot), or, for a Layout built without one, the
// root fspath.PrivateRootUnder gives under HomeDir; "" when HomeDir is empty too.
func (l Layout) GlobalDir() string {
	if l.PrivateRoot != "" {
		return l.PrivateRoot
	}
	if l.HomeDir == "" {
		return ""
	}
	return fspath.PrivateRootUnder(l.HomeDir)
}

// CommittedPolicyPath is the absolute path of repoRoot's committed policy for a message.
func CommittedPolicyPath(repoRoot string) string {
	return filepath.Join(repoRoot, NeutralConfigRelPath)
}
