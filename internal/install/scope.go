// Package install resolves where the shachar agent-asset suite is installed and
// checks an install against the payload embedded in the binary. verify, update
// and init resolve scope through Resolve. reconcile (reached through Reconcile
// for update and Install for init) is the one writer.
//
// Layout rule: every payload entry path (".lotan/skills/x.md",
// ".beads/formulas/y.formula.toml") is joined verbatim onto one scope root,
// except a path under a harness prefix (".lotan/harness/<harness>/"), which
// is joined, prefix stripped, onto that harness's user-level directory
// (harness.go), and, in a user Target, a .beads/formulas/ path, which is
// joined, prefix stripped, onto FormulasDir (~/.beads/formulas). The
// repo-local root is the discovered repository root; the user root is the
// user core root (~/.lotan/user-assets). Only the user scope places harness
// entries; a repo-scope Target carries no harness directories.
package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/tiers"
)

// Scope names an install scope.
type Scope string

const (
	// ScopeRepo is the repo-local install, rooted at the repository root.
	ScopeRepo Scope = "repo"
	// ScopeUser is the user-level install, rooted at the user core root
	// (~/.lotan/user-assets).
	ScopeUser Scope = "user"
)

// Target is one resolved install scope: every payload entry path is joined
// verbatim onto Root, except a harness path, which Harness places, and, when
// FormulasDir is set, a .beads/formulas/ path, which lands in FormulasDir (see
// Path).
type Target struct {
	Scope   Scope
	Root    string
	Harness HarnessDirs
	// FormulasDir is bd's user formula search path (~/.beads/formulas). A user
	// Target from ResolveTarget or Resolve sets it and every .beads/formulas/
	// entry installs there instead of below Root; "" keeps formulas below Root.
	FormulasDir string
	// UserLayerDir is the user-global overlay layer (~/.lotan/overlay). A user
	// Target from ResolveTarget or Resolve sets it, and the target then also
	// carries the user render (core plus this layer) under Root/rendered/ and
	// the agy overlay agents of every registered repository; "" carries neither.
	UserLayerDir string
}

// RenderedPrefix is the payload-relative prefix of the user render: the
// adapters rendered from the core and ~/.lotan/overlay, installed below
// <Root>/rendered/ (Layout.UserRenderedRoot).
const RenderedPrefix = config.RenderedDirName + "/"

// ExpectedEntries is the entry set an install of this binary should hold in
// t's scope, and the one selector init, verify, update and the release watch
// share, sorted by Path.
//
// The repo scope holds the payload less every harness entry (IsHarnessPath)
// plus the adapters rendered from the payload by adapters.RenderRepo (with
// tiers.OverridePath as the override layer when it exists).
//
// The user scope holds the payload (payload.Entries), harness entries
// included, plus the Gemini plugin wrappers of the supervisor skills
// (adapters.RenderUserGeminiSupervisorSkills), the inlined Gemini plugin and
// Pi persona agents (adapters.RenderUserGeminiAgents,
// adapters.RenderUserPiAgents) and, for a Target with UserLayerDir, the agy
// overlay agents of every registered repository whose rendered root exists
// (adapters.RenderUserAgyOverlay). Every repo-relative core reference in that
// text is rewritten to an absolute path under Root (RewriteCoreRefs), so the
// digests verify and the record compare are those of the rewritten bytes; a
// Root that would need shell quoting is refused before anything is written.
// A Target with UserLayerDir also carries the user render: the core adapters
// plus ~/.lotan/overlay (adapters.RenderStealth with absolute pointers) under
// RenderedPrefix, a global overlay formula landing in FormulasDir. The Gemini
// supervisor wrappers and the user-scope Gemini/Pi persona agents are harness
// entries owned unconditionally; a rendered adapter is owned only while it
// carries the generated marker. A user Target built by hand with an empty Root
// names no core root and carries the payload bytes unrewritten.
func ExpectedEntries(t Target) ([]archive.Entry, error) {
	es, err := payload.Entries()
	if err != nil {
		return nil, err
	}
	return expectedEntries(t, es)
}

// expectedEntries selects from a supplied payload using the same rules as ExpectedEntries.
func expectedEntries(t Target, es []archive.Entry) ([]archive.Entry, error) {
	if t.Scope != ScopeRepo {
		return userEntries(t, es)
	}
	override, err := readTiersOverride(t.Root)
	if err != nil {
		return nil, err
	}
	r, err := adapters.RenderRepo(t.Root, es, override)
	if err != nil {
		return nil, err
	}
	out := make([]archive.Entry, 0, len(es)+len(r))
	for _, e := range es {
		if !IsHarnessPath(e.Path) {
			out = append(out, e)
		}
	}
	out = append(out, r...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// userEntries is the user scope's expected set (see ExpectedEntries).
func userEntries(t Target, es []archive.Entry) ([]archive.Entry, error) {
	coreRoot := filepath.ToSlash(filepath.Clean(t.Root))
	if t.Root == "" {
		coreRoot = ""
	}
	gemini, err := adapters.RenderUserGeminiSupervisorSkills(es, coreRoot)
	if err != nil {
		return nil, err
	}
	geminiAgents, err := adapters.RenderUserGeminiAgents(es)
	if err != nil {
		return nil, err
	}
	piAgents, err := adapters.RenderUserPiAgents(es)
	if err != nil {
		return nil, err
	}
	out := make([]archive.Entry, 0, len(es)+len(gemini)+len(geminiAgents)+len(piAgents))
	out = append(out, es...)
	out = append(out, gemini...)
	out = append(out, geminiAgents...)
	out = append(out, piAgents...)
	if t.UserLayerDir != "" {
		agy, err := registeredAgyOverlay(t, es)
		if err != nil {
			return nil, err
		}
		out = append(out, agy...)
	}
	if coreRoot != "" {
		if out, err = RewriteCoreRefs(out, coreRoot); err != nil {
			return nil, fmt.Errorf("user scope: %w", err)
		}
	}
	if t.UserLayerDir != "" {
		rendered, err := renderUser(t, es)
		if err != nil {
			return nil, err
		}
		out = append(out, rendered...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// renderUser is the user render of t: the core adapters plus the global
// overlay layer, with absolute core pointers, below RenderedPrefix. A global
// overlay formula keeps its .beads/formulas/ path, so it lands in FormulasDir.
func renderUser(t Target, es []archive.Entry) ([]archive.Entry, error) {
	rendered, err := renderConsumer(adapters.RepoOptions{GlobalDir: t.UserLayerDir, CoreRoot: t.Root}, es)
	if err != nil {
		return nil, fmt.Errorf("user render: %w", err)
	}
	out := make([]archive.Entry, 0, len(rendered))
	for _, e := range rendered {
		if strings.HasPrefix(e.Path, formulasPrefix) {
			out = append(out, e)
			continue
		}
		out = append(out, archive.Entry{Path: RenderedPrefix + e.Path, Content: e.Content})
	}
	return out, nil
}

// renderConsumer is adapters.RenderStealth over es with absolute core
// references: the payload is rewritten (RewriteCoreRefs) under opts.CoreRoot
// before rendering, so a composed adapter inlines the rewritten core body
// naming absolute .lotan/ files, and each emitted overlay formula is
// rewritten against the payload's files afterwards.
func renderConsumer(opts adapters.RepoOptions, es []archive.Entry) ([]archive.Entry, error) {
	coreRoot := filepath.ToSlash(filepath.Clean(opts.CoreRoot))
	core, err := RewriteCoreRefs(es, coreRoot)
	if err != nil {
		return nil, err
	}
	rendered, err := adapters.RenderStealth(opts, core, nil)
	if err != nil {
		return nil, err
	}
	var formulas []int
	for i, e := range rendered {
		if strings.HasPrefix(e.Path, formulasPrefix) && overlayFormulaSource(e) != "" {
			formulas = append(formulas, i)
		}
	}
	if len(formulas) == 0 {
		return rendered, nil
	}
	combined := append(make([]archive.Entry, 0, len(es)+len(formulas)), es...)
	for _, i := range formulas {
		combined = append(combined, rendered[i])
	}
	rewritten, err := RewriteCoreRefs(combined, coreRoot)
	if err != nil {
		return nil, err
	}
	for k, i := range formulas {
		rendered[i] = rewritten[len(es)+k]
	}
	return rendered, nil
}

// readTiersOverride returns the bytes of the repository's tier-ladder override
// layer, or nil when the file does not exist. Any other read error is returned
// naming the file.
func readTiersOverride(root string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tiers.OverridePath)))
	switch {
	case absent(err):
		// A non-directory .agents cannot contain an override. RenderRepo
		// validates the overlay path and reports that topology as a refusal.
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", tiers.OverridePath, err)
	}
	if b == nil {
		b = []byte{} // an empty file is a present, empty layer
	}
	return b, nil
}

// Path is where payload entry path p ("/"-separated, as in archive.Entry.Path)
// lives in this scope: its Split root joined with its relative path. It is ""
// for a harness path whose harness directory was never resolved.
func (t Target) Path(p string) string {
	root, rel := t.Split(p)
	if root == "" {
		return ""
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

// homeDir is the user-scope root lookup; a var only so a test can force the failure branch.
var homeDir = func() (string, bool) { return fspath.ExpandUser("~") }

// errHomeUnresolvable is resolveHome's failure when the home directory cannot be looked up.
var errHomeUnresolvable = errors.New("the home directory cannot be resolved")

// resolveHome returns the prefix-resolved home directory, the user scope's
// root. It is the one home lookup Resolve makes.
func resolveHome() (string, error) {
	home, ok := homeDir()
	if !ok {
		return "", errHomeUnresolvable
	}
	return fspath.ResolvePrefix(home)
}

// Resolve maps the --user toggle to an install Target. repoRoot is the
// already-discovered repository root. user=false yields {ScopeRepo, repoRoot}
// with a zero Harness (a repo scope never places a harness entry); user=true
// yields the user Target of the symlink-resolved home directory (see
// ResolveTarget), with Harness filled by resolveHarnessDirs. The home
// directory is resolved once and is Harness.Home.
func Resolve(user bool, repoRoot string) (Target, error) {
	if !user && (repoRoot == "" || !filepath.IsAbs(repoRoot)) {
		return Target{}, fmt.Errorf("repo-local scope needs an absolute repository root, got %q", repoRoot)
	}
	if !user {
		return Target{Scope: ScopeRepo, Root: filepath.Clean(repoRoot)}, nil
	}
	home, err := resolveHome()
	if err != nil {
		return Target{}, fmt.Errorf("user scope: %w", err)
	}
	return newUserTarget(home)
}

// ResolveTarget is the one install Target of a layout's detected scope. The
// Lotan source checkout (config.IsLotanSource) gets the repo Target rooted at
// the checkout (the core-only render, no user overlay). Every other layout,
// including one outside any repository (config.UserLayout), gets the user
// Target: Root is the user core root (Layout.UserCoreRoot of the
// symlink-resolved home), .beads/formulas/ entries land in FormulasDir, the
// user render reads UserLayerDir, and Harness holds the harness user
// directories. A home whose core root would need shell quoting is refused,
// naming the path, before anything is read or written.
func ResolveTarget(layout config.Layout) (Target, error) {
	if config.IsLotanSource(layout) {
		return Resolve(false, layout.RepoRoot)
	}
	var home string
	var err error
	if layout.HomeDir == "" {
		home, err = resolveHome()
	} else {
		home, err = fspath.ResolvePrefix(layout.HomeDir)
	}
	if err != nil {
		return Target{}, fmt.Errorf("user scope: %w", err)
	}
	return newUserTarget(home)
}

// newUserTarget is the user Target of the resolved home directory.
func newUserTarget(home string) (Target, error) {
	ul := config.UserLayout(home)
	if err := CheckCoreRoot(ul.UserCoreRoot); err != nil {
		return Target{}, err
	}
	return Target{
		Scope: ScopeUser, Root: ul.UserCoreRoot, Harness: resolveHarnessDirs(home),
		FormulasDir: ul.FormulasDir, UserLayerDir: ul.UserLayerDir,
	}, nil
}

// CheckCoreRoot refuses a core root that installed text and shell commands
// cannot name unquoted (whitespace or shell metacharacters), naming the path.
func CheckCoreRoot(coreRoot string) error {
	if !coreRootRe.MatchString(coreRoot) {
		return fmt.Errorf("user scope: the core root %q needs shell quoting (only letters, digits and ._/@+- are allowed); move the home directory or set HOME to a plain path, nothing was written", coreRoot)
	}
	return nil
}

// PayloadSourceMarker is the repo-relative path of the payload generator. Its
// presence marks a repository root as the shachar source repository, the one
// whose committed .lotan/ and .beads/formulas/ trees the payload is built
// from, so its repo-local scope is a source tree rather than an install.
const PayloadSourceMarker = "internal/payload/gen/main.go"

// IsPayloadSource reports whether root is the Lotan source repository
// (config.IsLotanSource of its resolved layout: the payload generator at
// PayloadSourceMarker and a tehomio/lotan origin or upstream remote). A layout
// that cannot be resolved reads as false, so an unreadable root is treated as
// an ordinary consumer repository. cli-scope-commands replaces its callers
// with config.IsLotanSource.
func IsPayloadSource(root string) bool {
	layout, err := config.ResolveLayout(root)
	return err == nil && config.IsLotanSource(layout)
}

// registeredAgyOverlay renders, for every repository registered in
// ~/.lotan/repos.json whose rendered root exists, the overlay-derived agy
// agents of its render (adapters.RenderUserAgyOverlay over core plus both user
// layers). A repository whose checkout is gone, now holds another repository,
// is the Lotan source checkout, or whose overlay is refused contributes
// nothing, so its installed agy-ovl-* files read as Unexpected and reconcile
// retires them. Two clones of one owner/repo share their files.
func registeredAgyOverlay(t Target, es []archive.Entry) ([]archive.Entry, error) {
	if t.Harness.Home == "" || t.Root == "" {
		return nil, nil
	}
	// The registry is read only below the process's own private root: a Target
	// built for another home has no registered repositories to render.
	if active, err := fspath.ActivePrivateRoot(); err != nil || filepath.Clean(active) != filepath.Clean(fspath.PrivateRootUnder(t.Harness.Home)) {
		return nil, nil
	}
	registered, err := repos.List(t.Harness.Home)
	if errors.Is(err, fspath.ErrUnsafePrivatePath) {
		return nil, nil // an unsafe private root is refused by the writers that need it
	}
	if err != nil {
		return nil, fmt.Errorf("overlay agy agents: %w", err)
	}
	var out []archive.Entry
	seen := map[string]bool{}
	for _, reg := range registered {
		if reg.Root == "" {
			continue
		}
		layout, err := config.ResolveLayout(reg.Root)
		if err != nil || layout.RepoKey != reg.Key || config.IsLotanSource(layout) || layout.RepoDir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(layout.RepoDir, config.RenderedDirName)); err != nil || !info.IsDir() {
			continue
		}
		rendered, err := adapters.RenderStealth(adapters.RepoOptions{
			GlobalDir: t.UserLayerDir, RepoHomeDir: layout.RepoLayerDir, CoreRoot: t.Root,
		}, es, nil)
		if adapters.IsOverlayRefusal(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("overlay agy agents of %s: %w", reg.Root, err)
		}
		key := layout.OwnerRepoKey
		if key == "" {
			key = layout.RepoKey
		}
		agy, err := adapters.RenderUserAgyOverlay(key, rendered)
		if err != nil {
			return nil, err
		}
		for _, e := range agy {
			if !seen[e.Path] {
				seen[e.Path] = true
				out = append(out, e)
			}
		}
	}
	return out, nil
}
