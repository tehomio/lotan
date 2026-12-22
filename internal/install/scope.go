// Package install resolves where the shachar agent-asset suite is installed and
// checks an install against the payload embedded in the binary. verify, update
// and init resolve scope through Resolve. reconcile (reached through Reconcile
// for update and Install for init) is the one writer.
//
// Layout rule: every payload entry path (".lotan/skills/x.md",
// ".beads/formulas/y.formula.toml") is joined verbatim onto one scope root,
// except a path under a harness prefix (".lotan/harness/<harness>/"), which
// is joined, prefix stripped, onto that harness's user-level directory
// (harness.go). The repo-local root is the discovered repository root; the
// user root is the home directory. Only the user scope places harness
// entries; a repo-scope Target carries no harness directories.
package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/tiers"
)

// Scope names an install scope.
type Scope string

const (
	// ScopeRepo is the repo-local install, rooted at the repository root.
	ScopeRepo Scope = "repo"
	// ScopeUser is the user-level install, rooted at the home directory.
	ScopeUser Scope = "user"
)

// Target is one resolved install scope: every payload entry path is joined
// verbatim onto Root, except a harness path, which Harness places (see Path).
type Target struct {
	Scope   Scope
	Root    string
	Harness HarnessDirs
}

// ExpectedEntries is the entry set an install of this binary should hold in
// t's scope, and the one selector init, verify, update and the release watch
// share. The repo scope holds the payload less every harness entry
// (IsHarnessPath) and every user-only skill source (adapters.IsUserOnlySkillPath)
// plus the adapters rendered from the payload by
// adapters.RenderRepo (with the repository overlay and tiers.OverridePath as the
// override layer when it exists), sorted by Path; the user scope holds the payload
// (payload.Entries), harness entries and user-only skill sources
// (adapters.IsUserOnlySkillPath) included, plus the private Pi wrapper of
// the skill lifecycle skills (adapters.RenderUserSkills), the Gemini plugin
// wrappers of the supervisor and user-only skills (adapters.RenderUserGeminiSkills),
// and the inlined Gemini plugin and Pi persona agents
// (adapters.RenderUserGeminiAgents, adapters.RenderUserPiAgents) when the
// payload carries their sources. Like a repo adapter, a private Pi
// wrapper is owned only while it carries a generated-adapter marker
// (adapters.HasGeneratedMarker); by contrast, the Gemini supervisor wrappers
// and user-scope Gemini/Pi persona agents are harness entries owned
// unconditionally (no marker check). Harness entries
// are owned by the user scope, and the adapters' repo-relative output paths and
// ".lotan/..." bodies only work against a repository root. The user scope reads
// no override.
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
		private, err := adapters.RenderUserSkills(es)
		if err != nil {
			return nil, err
		}
		gemini, err := adapters.RenderUserGeminiSkills(es)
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
		if len(private) == 0 && len(gemini) == 0 && len(geminiAgents) == 0 && len(piAgents) == 0 {
			return es, nil
		}
		out := make([]archive.Entry, 0, len(es)+len(private)+len(gemini)+len(geminiAgents)+len(piAgents))
		out = append(out, es...)
		out = append(out, private...)
		out = append(out, gemini...)
		out = append(out, geminiAgents...)
		out = append(out, piAgents...)
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
		return out, nil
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
		if !IsHarnessPath(e.Path) && !adapters.IsUserOnlySkillPath(e.Path) {
			out = append(out, e)
		}
	}
	out = append(out, r...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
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
// yields {ScopeUser, home} with the home directory symlink-resolved and
// Harness filled by resolveHarnessDirs, here and only here. The home directory
// is resolved once and is both the user Root and Harness.Home.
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
	return Target{Scope: ScopeUser, Root: home, Harness: resolveHarnessDirs(home)}, nil
}

// PayloadSourceMarker is the repo-relative path of the payload generator. Its
// presence marks a repository root as the shachar source repository, the one
// whose committed .lotan/ and .beads/formulas/ trees the payload is built
// from, so its repo-local scope is a source tree rather than an install.
const PayloadSourceMarker = "internal/payload/gen/main.go"

// IsPayloadSource reports whether root is the shachar source repository: a
// regular file at PayloadSourceMarker below it. Any stat failure reads as
// false, so an unreadable root is treated as an ordinary consumer repository.
func IsPayloadSource(root string) bool {
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(PayloadSourceMarker)))
	return err == nil && info.Mode().IsRegular()
}
