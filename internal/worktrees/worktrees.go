// Package worktrees creates and tears down per-run git worktrees.
//
// The scheduler — not the agent in the pane — owns the worktree. It creates
// one before spawning and hands the path over, so the agent starts already
// inside an isolated checkout branched off the base ref and does not create
// a second one.
//
// Two things a fresh worktree does not inherit and the work usually needs:
// gitignored credential files (copied in by CopyPaths) and any per-directory
// tool trust (SetupCommands). Both are configured, not hardcoded, because
// what a worktree needs is a property of the repo, not of the scheduler.
//
// THERE IS NO INTERFACE HERE, DELIBERATELY. Every other external-process
// adapter (beads, github, zellij) exposes a Client interface plus a real and
// a fake implementation; this package does not, and that is not an oversight.
// It is module-level functions taking an injected Runner, and the Runner IS
// the seam — its fake is process.RecordingRunner. A worktrees.Manager interface with
// one implementation would be the single-implementor abstraction a reviewer
// should flag, not add.
package worktrees

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
)

// GitBin is the git binary name every argv this package builds starts with.
const GitBin = "git"

// Worktree is where a run's worktree landed. Value semantics throughout.
type Worktree struct {
	Path          string
	Branch        string
	Created       bool
	SetupFailures []string
}

// slugNonAlnum is the run of non-alphanumeric characters slugify collapses
// to a single hyphen.
var slugNonAlnum = regexp.MustCompile(`[^A-Za-z0-9]+`)

// Slugify turns a bead id into a filesystem- and branch-safe slug:
// "tevel-kj73.1" becomes "kj73-1".
//
// The semantics are easy to get subtly wrong:
//
//	stem = everything after the FIRST hyphen of the bead id (or the whole id
//	       when it has none)
//	slug = stem with each run of non-alphanumerics collapsed to "-", trimmed
//	       of hyphens at both ends, lowercased
//	       (falling back to the same treatment of the whole bead id when that
//	       comes out empty)
//
// The stem is everything AFTER the FIRST hyphen, not the last:
// "tevel-kj73.1" gives "kj73.1" and "a-b-c" gives "b-c".
//
// The trim removes only the literal hyphen character from both ends, never
// whitespace, so it is strings.Trim(s, "-") and deliberately NOT
// strings.TrimSpace.
//
// The lowercasing is applied to a string the regex has already reduced to ASCII
// alphanumerics and hyphens, so strings.ToLower is exact on it.
func Slugify(beadID string) string {
	stem := beadID
	if i := strings.Index(beadID, "-"); i != -1 {
		stem = beadID[i+1:]
	}
	if slug := slugifyPattern(stem); slug != "" {
		return slug
	}
	return slugifyPattern(beadID)
}

func slugifyPattern(s string) string {
	collapsed := slugNonAlnum.ReplaceAllString(s, "-")
	trimmed := strings.Trim(collapsed, "-")
	return strings.ToLower(trimmed)
}

// RemoteOf extracts the remote a base ref names: "origin/main" gives
// "origin"; a bare ref (no "/", or nothing after it) falls back to
// "origin".
//
// It lives here because worktrees.Ensure cannot work without it; other
// packages that need the remote should IMPORT this rather than re-derive it,
// since duplicating four lines is exactly the drift mode a single shared copy
// avoids.
//
// It is derived rather than configured so the remote can never disagree
// with the ref the worktrees are actually branched off — a fleet cutting
// from `upstream/trunk` would otherwise branch off a ref nothing updated.
//
// strings.Cut's found flag alone is NOT the right test: found is true for
// "origin/" too (the separator is present), but the fallback to "origin"
// applies there because the REMAINDER after the "/" is empty. So the fallback condition is "found AND rest is non-empty", not
// just "found".
func RemoteOf(baseRef string) string {
	remote, rest, found := strings.Cut(baseRef, "/")
	if found && rest != "" {
		return remote
	}
	return "origin"
}

// formatTemplate renders the mini grammar this package's two templates
// actually use: a doubled "{{" or "}}"
// is a literal brace, and "{name}" substitutes fields[name].
//
// AN UNKNOWN {name} IS AN ERROR, never a literal. Leaving "{beed}" as a literal in the
// rendered string would put a typo silently into the worktree's DIRECTORY
// NAME and BRANCH. An unbalanced brace is likewise an error.
//
// This is a recorded assumption: the full format mini-language
// (conversions, format specs, attribute/index access) is deliberately NOT
// implemented, because no template in this repo uses it and the only two
// placeholders worktree templates ever carry ({slug}, {bead}) are fixed by
// the config schema.
func formatTemplate(tmpl string, fields map[string]string) (string, error) {
	var b strings.Builder
	i := 0
	for i < len(tmpl) {
		switch tmpl[i] {
		case '{':
			if i+1 < len(tmpl) && tmpl[i+1] == '{' {
				b.WriteByte('{')
				i += 2
				continue
			}
			end := strings.IndexByte(tmpl[i+1:], '}')
			if end == -1 {
				return "", errs.Configf("worktree template %q: unbalanced '{'", tmpl)
			}
			name := tmpl[i+1 : i+1+end]
			val, ok := fields[name]
			if !ok {
				return "", errs.Configf(
					"worktree template %q: unknown placeholder %q (known: %s)",
					tmpl, name, knownFieldNames(fields),
				)
			}
			b.WriteString(val)
			i += 1 + end + 1
		case '}':
			if i+1 < len(tmpl) && tmpl[i+1] == '}' {
				b.WriteByte('}')
				i += 2
				continue
			}
			return "", errs.Configf("worktree template %q: unbalanced '}'", tmpl)
		default:
			b.WriteByte(tmpl[i])
			i++
		}
	}
	return b.String(), nil
}

// knownFieldNames renders fields' keys, sorted, for an error message that
// only ever feeds human-facing text.
func knownFieldNames(fields map[string]string) string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// Paths computes where a bead's worktree and branch would land, without
// creating anything. A relative Worktree.Root lands under the repo root, an
// absolute name_template wins over the root, and the result is resolved with
// fspath.ResolvePrefix (so a symlinked parent is followed and the not-yet-
// created worktree directory itself is re-appended).
//
// A worktree path that passes through a DANGLING symlink (worktree.root
// symlinked onto an unmounted disk, say) is a configuration refusal: it is
// classified by danglingSymlinkRefusal exactly like a copy_paths entry, so
// the scheduler's spawn gate abandons/releases the bead instead of letting a
// plain error escape every tick after the claim. Any other resolve failure
// (a symlink loop, EACCES) is returned unchanged.
func Paths(cfg *config.Config, beadID string) (string, string, error) {
	return PathsForGeneration(cfg, beadID, 1)
}

// GenerationSlug returns the isolated slug for a build generation.
func GenerationSlug(beadID string, generation int) string {
	slug := Slugify(beadID)
	if generation >= 2 {
		return fmt.Sprintf("%s-g%d", slug, generation)
	}
	return slug
}

// templateUsesField reports whether tmpl names any of the placeholders.
func templateUsesField(tmpl string, names ...string) bool {
	for i := 0; i < len(tmpl); {
		if i+1 < len(tmpl) && (tmpl[i:i+2] == "{{" || tmpl[i:i+2] == "}}") {
			i += 2
			continue
		}
		if tmpl[i] == '{' {
			end := strings.IndexByte(tmpl[i+1:], '}')
			if end < 0 {
				return false
			}
			if slices.Contains(names, tmpl[i+1:i+1+end]) {
				return true
			}
			i += end + 2
			continue
		}
		i++
	}
	return false
}

// templateCarriesGeneration reports whether tmpl already renders the
// generation-suffixed slug: it names {slug}, or names an external placeholder
// whose value fell back to the slug (a bead with no usable external reference).
func templateCarriesGeneration(tmpl string, fields map[string]string) bool {
	if templateUsesField(tmpl, "slug") {
		return true
	}
	slug := fields["slug"]
	return (fields["external_ref"] == slug && templateUsesField(tmpl, "external_ref")) ||
		(fields["external_slug"] == slug && templateUsesField(tmpl, "external_slug"))
}

func renderGenerationTemplate(tmpl string, fields map[string]string, generation int) (string, error) {
	value, err := formatTemplate(tmpl, fields)
	if err != nil {
		return "", err
	}
	if generation >= 2 && !templateCarriesGeneration(tmpl, fields) {
		value += fmt.Sprintf("-g%d", generation)
	}
	return value, nil
}

// PathsForGeneration computes isolated worktree and branch names.
func PathsForGeneration(cfg *config.Config, beadID string, generation int) (string, string, error) {
	return PathsForExternalRef(cfg, beadID, generation, "")
}

// externalFields are the {external_ref} and {external_slug} placeholder
// values of a worktree or branch template. A bead without an external
// reference falls both back to slug, so a template naming them still renders
// a unique name. {external_slug} is the reference slugified; {external_ref} is
// the reference itself when it is a safe path and ref component (so it can
// never climb out of the worktree root or read as a git option), else its slug.
func externalFields(slug, externalRef string) (ref, externalSlug string) {
	externalRef = strings.TrimSpace(externalRef)
	externalSlug = slugifyPattern(externalRef)
	if externalRef == "" || externalSlug == "" {
		return slug, slug
	}
	if safeRefComponent(externalRef) {
		return externalRef, externalSlug
	}
	return externalSlug, externalSlug
}

// PathsForExternalRef is PathsForGeneration for a bead carrying externalRef
// ("" for none), which the {external_ref} and {external_slug} placeholders of
// [worktree] name_template and branch_template expand.
func PathsForExternalRef(cfg *config.Config, beadID string, generation int, externalRef string) (string, string, error) {
	slug := GenerationSlug(beadID, generation)
	root := cfg.Worktree.Root
	base := root
	if !filepath.IsAbs(root) {
		base = filepath.Join(cfg.RepoRoot, root)
	}
	extRef, extSlug := externalFields(slug, externalRef)
	fields := map[string]string{"slug": slug, "bead": beadID, "external_ref": extRef, "external_slug": extSlug}

	name, err := renderGenerationTemplate(cfg.Worktree.NameTemplate, fields, generation)
	if err != nil {
		return "", "", err
	}
	joined := name
	if !filepath.IsAbs(name) {
		joined = filepath.Join(base, name)
	}
	path, err := fspath.ResolvePrefix(joined)
	if err != nil {
		if refusal := danglingSymlinkRefusal(err,
			"worktree path %q passes through a dangling symlink; worktree.root and name_template must resolve to a reachable directory",
			joined,
		); refusal != nil {
			return "", "", refusal
		}
		return "", "", err
	}
	branch, err := renderGenerationTemplate(cfg.Worktree.BranchTemplate, fields, generation)
	if err != nil {
		return "", "", err
	}
	return path, branch, nil
}

// Ensure creates (or adopts) the run's worktree and returns where it
// landed. A nil runner means process.Default.
//
// See the per-step comments below for the branch structure, including the
// post-copy ignore guard.
func Ensure(cfg *config.Config, beadID string, runner process.Runner) (Worktree, error) {
	return EnsureForGenerationWithBase(cfg, beadID, 1, "", runner)
}

// EnsureWithBase is Ensure branching off baseRef instead of
// cfg.Worktree.BaseRef; an empty baseRef means cfg.Worktree.BaseRef.
func EnsureWithBase(cfg *config.Config, beadID, baseRef string, runner process.Runner) (Worktree, error) {
	return EnsureForGenerationWithBase(cfg, beadID, 1, baseRef, runner)
}

// EnsureForGeneration creates or adopts the generation's worktree.
func EnsureForGeneration(cfg *config.Config, beadID string, generation int, runner process.Runner) (Worktree, error) {
	return EnsureForGenerationWithBase(cfg, beadID, generation, "", runner)
}

// EnsureForGenerationWithBase creates or adopts the generation's worktree,
// branching a fresh one off baseRef (and fetching the remote baseRef names).
// An empty baseRef means cfg.Worktree.BaseRef.
func EnsureForGenerationWithBase(cfg *config.Config, beadID string, generation int, baseRef string, runner process.Runner) (Worktree, error) {
	return EnsureForExternalRef(cfg, beadID, generation, baseRef, "", runner)
}

// EnsureForExternalRef is EnsureForGenerationWithBase for a bead carrying
// externalRef ("" for none); see PathsForExternalRef.
func EnsureForExternalRef(cfg *config.Config, beadID string, generation int, baseRef, externalRef string, runner process.Runner) (Worktree, error) {
	if baseRef == "" {
		baseRef = cfg.Worktree.BaseRef
	}
	if strings.HasPrefix(baseRef, "-") {
		return Worktree{}, errs.Configf("refusing base ref %q: a ref must not begin with a dash", baseRef)
	}
	if runner == nil {
		runner = process.Default
	}
	path, branch, err := PathsForExternalRef(cfg, beadID, generation, externalRef)
	if err != nil {
		return Worktree{}, err
	}
	repo := cfg.RepoRoot

	// An existing worktree is adopted as-is: no runner call at all, checked
	// or otherwise.
	if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
		return Worktree{Path: path, Branch: branch, Created: false}, nil
	}

	// Fetch the remote the base ref names before fresh creation; a failed
	// fetch must not create a worktree from stale refs. See RemoteOf for why
	// the remote is configurable rather than a hardcoded "origin".
	remote := RemoteOf(baseRef)
	if err := checkRemoteAndBranch(baseRef, remote, branch); err != nil {
		return Worktree{}, err
	}
	result, fetchErr := runner.Run([]string{GitBin, "-C", repo, "fetch", remote, "--quiet"}, process.Options{})
	if fetchErr != nil {
		return Worktree{}, fetchErr
	}
	if !result.OK() {
		return Worktree{}, &process.CommandFailed{Result: result}
	}

	if err := addWorktree(repo, path, branch, baseRef, runner); err != nil {
		return Worktree{}, err
	}

	// THE COPY IS ALL-OR-NOTHING AT THE WORKTREE'S GRANULARITY: if any entry
	// fails, the tree this call just created goes away again before the failure
	// leaves Ensure. The two harms this closes, restated only
	// as far as a reader here needs them:
	//
	//  (1) THE REFUSAL WAS ONE-SHOT. copyFile2's pre-existing-target refusal
	//      fires on tick 1 and the caller (internal/scheduler's makeWorktree ->
	//      abandon) hands the bead back — but nothing removed the tree, which
	//      by then has a `.git`. On tick 2 the `.git` check above returns
	//      Created: false WITHOUT calling copyIn at all: no refusal, no error,
	//      and a pane spawned into a worktree whose credential never arrived.
	//      One loud error, then an indefinite run of silent credential-less
	//      worktrees. Removing the tree makes every tick refuse again.
	//  (2) A MID-LOOP FAILURE ORPHANED THE ENTRIES THAT ALREADY LANDED. copyIn
	//      is a loop with no rollback, and the duplicated-entry shape
	//      GUARANTEES a copy precedes the refusal. This function returns before
	//      its caller records RunWorktreeReady, so the run's worktree field
	//      stays empty and the reaper gated on it never touches the tree: the
	//      vault password left at 0600 in an untracked worktree.
	//
	// THE IGNORE GUARD SHARES THIS TEARDOWN. copy_paths exists for gitignored
	// files, and the repo's .gitignore is its own (tracked) source keeping the
	// copy out of commits — any other ignore source is machine-local;
	// requireIgnored asks git to confirm it for every landed copy, and a copy git
	// would stage is refused here exactly like a copy refusal — every tick, never
	// adopted. path is Paths output (already resolved), so it is the same root
	// copyIn resolved, and filepath.Join(path, rel) is the landed file.
	//
	// Every copy error (copyIn or the ignore guard), not just the config
	// refusal, because (2) is a property of the LOOP — an MkdirAll EACCES on the second
	// entry orphans the first entry's credential identically.
	//
	// THE BRANCH SURVIVES THE TEARDOWN, deliberately: Remove runs `git worktree
	// remove --force` and `prune`, neither of which deletes the branch `add -b`
	// created, so the next tick's `add … -b` fails and lands in the
	// branch-already-exists fallback above — the path that fallback was written
	// for. Pinned by
	// TestASecondEnsureAfterACopyRefusalRefusesAgainRatherThanAdopting.
	//
	// A FAILED TEARDOWN MUST NOT MASK THE FAILURE IT WAS CLEANING UP AFTER.
	// teardown REPORTS (removed, reason) rather than erroring, so the original
	// is returned either way; only when the tree could NOT be removed does the
	// message gain that fact, because that is the one case where the next tick
	// really will adopt the tree and an operator has to intervene by hand. The
	// cause is interpolated rather than wrapped so the sentence reads with the
	// refusal first — errs.Wrap would render the teardown ahead of it — and the kind stays KindConfig either way, which is all
	// errors.Is callers test.
	//
	// ADOPTION IS UNTOUCHED: the `.git` early return never reaches this, so a
	// worktree an operator made by hand is never removed here — only the tree
	// THIS call created, with the same runner its `add` used.
	if err := copyInAndGuard(cfg, path, runner); err != nil {
		removed, reason := teardown(cfg, path, runner)
		if !removed {
			detail := ""
			if reason != "" {
				detail = " (" + reason + ")"
			}
			return Worktree{}, errs.Configf(
				"%s; and the worktree %q could NOT be removed afterwards%s, so it is still on disk and the next tick will ADOPT it — spawning a pane into a tree whose copy_paths never landed. Remove it by hand (`git worktree remove --force --force` if the tree is locked, or `rm -rf %s && git worktree prune`) before that tick runs",
				err, path, detail, path,
			)
		}
		return Worktree{}, err
	}
	failures := runSetup(cfg, path, runner)

	return Worktree{Path: path, Branch: branch, Created: true, SetupFailures: failures}, nil
}

// epicIDPattern is the safe subset of an id (a bead id, or an external
// reference) embedded in a path or ref name: it must start alphanumeric, so no
// value can read as a git option.
var epicIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// safeRefComponent reports whether s may be embedded verbatim in a worktree
// path and a git ref name.
func safeRefComponent(s string) bool {
	return epicIDPattern.MatchString(s) && !strings.Contains(s, "..") && !strings.HasSuffix(s, ".lock") && !strings.HasSuffix(s, ".")
}

// refForbidden are the characters git refuses in a ref name, besides
// whitespace and control characters (see git-check-ref-format).
const refForbidden = "~^:?*[\\"

// EpicBranchName renders [worktree] epic_branch_template (default
// "epic/{id}") for epicID: {id} is the epic's bead id and {slug} its slug.
// The result must be a safe git branch name — non-empty, not beginning with
// a dash or ending in ".lock" or "/" or ".", with no "..", "//", "@{",
// whitespace, control or git-forbidden character, and no path component
// beginning with "." or ending ".lock" — and epicID itself must be a safe
// component; either failing is an errs.Configf refusal.
func EpicBranchName(cfg *config.Config, epicID string) (string, error) {
	if !safeRefComponent(epicID) {
		return "", errs.Configf("epic id %q is not a safe branch name component", epicID)
	}
	template := cfg.Worktree.EpicBranchTemplate
	if template == "" {
		template = config.DefaultWorktree().EpicBranchTemplate
	}
	name, err := formatTemplate(template, map[string]string{"id": epicID, "slug": Slugify(epicID)})
	if err != nil {
		return "", err
	}
	if reason := badBranchName(name); reason != "" {
		return "", errs.Configf("[worktree] epic_branch_template %q renders %q for %s, which %s", template, name, epicID, reason)
	}
	return name, nil
}

// remoteNamePattern is a bare git remote name. git also accepts a URL or an
// SCP-style "user@host:path" wherever a remote is named, and "ext::<cmd>" runs a
// command, so the remote RemoteOf derives from a base ref is only ever passed to
// git as a name: no ":", "@" or "/", and checkRemoteAndBranch rejects a leading
// dash or dot (so "." and ".." cannot name a local path to fetch from).
var remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// checkRemoteAndBranch refuses, before git runs, a remote that is not a bare
// remote name (SCP syntax, a URL, "ext::", a leading dash) and a rendered
// branch that is not a safe branch name. baseRef is only quoted in the message.
func checkRemoteAndBranch(baseRef, remote, branch string) error {
	if !remoteNamePattern.MatchString(remote) || strings.HasPrefix(remote, "-") || strings.HasPrefix(remote, ".") {
		return errs.Configf("refusing base ref %q: the remote %q it names must be a bare remote name (letters, digits, \".\", \"_\", \"-\"; not starting with \".\" or \"-\"), not a URL, a local path or an SCP-style address", baseRef, remote)
	}
	if reason := badBranchName(branch); reason != "" {
		return errs.Configf("refusing branch %q: %s", branch, reason)
	}
	return nil
}

// badBranchName is why name is not a safe git branch name, or "" when it is.
func badBranchName(name string) string {
	switch {
	case name == "":
		return "is empty"
	case strings.HasPrefix(name, "-"):
		return "begins with a dash"
	case strings.Contains(name, ".."), strings.Contains(name, "@{"), strings.Contains(name, "//"):
		return `contains ".." or "@{" or "//"`
	case strings.HasPrefix(name, "/"), strings.HasSuffix(name, "/"), strings.HasSuffix(name, "."), name == "@":
		return "is not a valid ref name"
	case strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(refForbidden, r)
	}):
		return "contains whitespace, a control character or one of ~^:?*[\\"
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return `has a path component beginning with "." or ending ".lock"`
		}
	}
	return ""
}

// EnsureEpicBranch makes sure the epic integration branch EpicBranchName names
// (epic/<epicID> by default) exists on the remote cfg.Worktree.BaseRef names,
// creating it from that base ref when absent, and returns the ref worktrees
// should branch off (<remote>/<branch>) and the branch name.
//
// Creation is idempotent under races: a push that fails because another
// process created the branch first counts as success once a re-fetch shows the
// remote branch exists; any other push failure is returned.
func EnsureEpicBranch(cfg *config.Config, epicID string, runner process.Runner) (baseRef, targetBranch string, err error) {
	targetBranch, err = EpicBranchName(cfg, epicID)
	if err != nil {
		return "", "", err
	}
	base := cfg.Worktree.BaseRef
	remote := RemoteOf(base)
	if strings.HasPrefix(base, "-") {
		return "", "", errs.Configf("refusing [worktree] base_ref %q: a ref must not begin with a dash", base)
	}
	if err := checkRemoteAndBranch(base, remote, targetBranch); err != nil {
		return "", "", err
	}
	if runner == nil {
		runner = process.Default
	}
	repo := cfg.RepoRoot
	baseRef = remote + "/" + targetBranch

	fetch := func() error {
		result, runErr := runner.Run([]string{GitBin, "-C", repo, "fetch", remote, "--quiet"}, process.Options{})
		if runErr != nil {
			return runErr
		}
		if !result.OK() {
			return &process.CommandFailed{Result: result}
		}
		return nil
	}
	// The remote is the source of truth: a local remote-tracking ref can
	// outlive a remote branch deleted after its merge (fetch does not prune).
	exists := func() bool {
		argv := []string{GitBin, "-C", repo, "ls-remote", "--exit-code", "--heads", remote, targetBranch}
		result, runErr := runner.Run(argv, process.Options{NoCheck: true})
		return runErr == nil && result.OK()
	}

	if exists() {
		// Update the tracking ref callers branch from.
		if err := fetch(); err != nil {
			return "", "", err
		}
		return baseRef, targetBranch, nil
	}
	// Fetch before creating so the base ref the push reads is fresh.
	if err := fetch(); err != nil {
		return "", "", err
	}
	push := []string{GitBin, "-C", repo, "push", remote, base + ":refs/heads/" + targetBranch}
	if _, pushErr := runner.Run(push, process.Options{}); pushErr != nil {
		// Another process may have created the branch between our check and
		// our push; the branch existing now is the outcome we wanted.
		if exists() && fetch() == nil {
			return baseRef, targetBranch, nil
		}
		return "", "", pushErr
	}
	// A successful push does not update our remote-tracking ref when the
	// remote has no default refspec for it; fetch so the ref is verifiable.
	if err := fetch(); err != nil {
		return "", "", err
	}
	return baseRef, targetBranch, nil
}

// addWorktree falls back to checking out the existing branch after a git failure.
func addWorktree(repo, path, branch, baseRef string, runner process.Runner) error {
	add := []string{GitBin, "-C", repo, "worktree", "add", path, "-b", branch, baseRef}
	if _, err := runner.Run(add, process.Options{}); err != nil {
		var cf *process.CommandFailed
		if !errors.As(err, &cf) {
			return err
		}
		// The branch may already exist from a previous run of this bead.
		fallback := []string{GitBin, "-C", repo, "worktree", "add", path, branch}
		if _, fallbackErr := runner.Run(fallback, process.Options{}); fallbackErr != nil {
			return fallbackErr
		}
	}
	return nil
}

// copyInAndGuard is the copy step of Ensure: copyIn, then requireIgnored over
// every copy it landed. Any error from either is returned (a copy that could
// not be removed is joined to it; the kind is unchanged). When copyIn fails
// mid-loop, the copies that already landed are removed here, because the
// teardown that follows may itself fail and the next tick would adopt the tree
// with them in it, unchecked.
func copyInAndGuard(cfg *config.Config, path string, runner process.Runner) error {
	landed, err := copyIn(cfg, path)
	if err != nil {
		return alsoFailed(err, removeLanded(path, landed))
	}
	return requireIgnored(path, landed, runner)
}

// requireIgnored asks git, through runner, whether each copy copyIn landed is
// gitignored in the worktree, and refuses the first one that is not.
//
// WHY: the copy's tracked protection from `git add -A` is the repo's
// .gitignore (in this repo the unanchored `.vault_pass` entry) — a user-level
// core.excludesFile or the common info/exclude is machine-local, and git
// honours all of them — and nothing else checks that it survives a PR.
// WHY A GUARD RATHER THAN WRITING .git/info/exclude: a linked worktree reads
// info/exclude from the COMMON git dir, so the write would be persistent state
// in the primary checkout and every other worktree, and would hide a broken
// .gitignore instead of surfacing it. WHY THE RESOLVED PATH: check-ignore on a
// path through a symlinked component exits 128 ("beyond a symbolic link"), and
// the resolved path is the one git status lists.
//
// On any failure every landed copy is removed BEFORE returning (and so is every
// copy that landed before a copyIn failure, in copyInAndGuard), so a failed
// teardown does not leave a copy in a tree the next tick adopts. That holds for
// every copy this package wrote and listed; a copy that cannot be removed is
// reported in the returned error rather than silently kept.
func requireIgnored(worktree string, landed []landedCopy, runner process.Runner) error {
	for _, l := range landed {
		if err := checkIgnored(worktree, l, runner); err != nil {
			return alsoFailed(err, removeLanded(worktree, landed))
		}
	}
	return nil
}

// checkIgnored runs `git -C <worktree> check-ignore -q -- ./<rel>`, whose exit
// code is the verdict: 0 ignored, 1 NOT ignored (a refusal: errs.Configf, so
// the spawn gate abandons and releases the bead), anything else — 128
// fatal, 127 git missing — means git could not answer, which is not the
// same verdict as an illegal entry and stays a plain error (fail closed:
// Ensure still tears the tree down).
//
// The path is passed as "./"+rel: after `--` git still reads a leading ':' as
// pathspec magic (`:(top)keep` would be checked as `keep`), and the "./"
// prefix makes it a literal path. --literal-pathspecs is not an option;
// check-ignore rejects it.
func checkIgnored(worktree string, l landedCopy, runner process.Runner) error {
	argv := []string{GitBin, "-C", worktree, "check-ignore", "-q", "--", "./" + filepath.ToSlash(l.rel)}
	result, err := runner.Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return fmt.Errorf("worktrees: check-ignore %s in worktree: %w", l.rel, err)
	}
	switch result.ReturnCode {
	case 0:
		return nil
	case 1:
		return errs.Configf(
			"copy_paths entry %q landed at %q, which git does not ignore in the worktree %q, so `git add -A` would stage the copied file; a copy_paths entry must name a path the repository gitignores",
			l.entry, l.rel, worktree,
		)
	default:
		return fmt.Errorf("worktrees: check-ignore %s in worktree: %s", l.rel, result.Describe())
	}
}

// alsoFailed joins a removal failure to the error being returned, or returns
// err itself when nothing failed to be removed. errors.Join keeps err's kind
// reachable to errors.Is, so a KindConfig refusal stays one.
func alsoFailed(err, removalErr error) error {
	if removalErr == nil {
		return err
	}
	return errors.Join(err, removalErr)
}

// removeLanded deletes every copy copyIn landed: the teardown that follows
// removes the whole tree anyway; this is what still holds when that teardown
// fails. A copy that is already gone is fine; any other failure is joined into
// the returned error (nil otherwise) so the operator learns a copy survives.
func removeLanded(worktree string, landed []landedCopy) error {
	var errList []error
	for _, l := range landed {
		target := filepath.Join(worktree, l.rel)
		if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errList = append(errList, fmt.Errorf("worktrees: the copy at %s could not be removed and survives: %w", target, err))
		}
	}
	return errors.Join(errList...)
}

// copyDirMode is the mode copyIn creates a copy target's PARENT DIRECTORIES
// with, and it is 0o777 ON PURPOSE — deliberately umask-delegated, unlike the
// FILE mode copyFile2 goes out of its way to pin.
//
// The asymmetry is the point, and it is not an oversight sitting next to
// copyFile2's careful mode discipline. It is the plain MkdirAll default
// (0o777), so a worktree's directory permissions come out
// of the operator's umask — the same
// umask that already decided the mode of every directory `git worktree add`
// created a moment earlier in the very same tree. Narrowing this to 0o700
// would make shachar's worktrees differ from git's for no gain: the
// directory names a path the repo already tracks, and the SECRET is the file
// inside it, not the fact that the directory exists.
//
// The file mode is pinned rather than delegated for the opposite reason —
// there the umask can only WIDEN what the source chose (0600 becoming 0644 is
// a credential handed to the group), so copyFile2 chmods it back. A umask
// applied to a directory only ever narrows 0o777, so there is nothing to
// claw back.
const copyDirMode = 0o777

// landedCopy is one copy_paths entry copyIn actually wrote: entry is the
// configured spelling, rel is where the bytes LANDED — the kernel-resolved
// target, relative to the resolved worktree root. They differ exactly when
// a directory component on the path is an inside-pointing symlink
// (<wt>/infra/ansible -> <wt>/docs lands "infra/ansible/.vault_pass" at
// "docs/.vault_pass"), and rel is what Ensure's ignore guard asks git
// about, because it is the path `git add -A` would see.
type landedCopy struct {
	entry string
	rel   string
}

// copyIn copies every configured CopyPaths entry into the fresh worktree.
// This is how a worktree gets credentials it would not otherwise inherit —
// in this repo, infra/ansible/.vault_pass — so it MUST preserve the
// source's file MODE (never widen it, e.g. via umask) and must never log
// the copied content. A missing or non-regular source is silently skipped;
// any other failure propagates.
//
// It returns every entry it wrote (skipped entries are not listed), so Ensure
// can confirm each landed file is gitignored; copyIn itself never runs git. On
// a mid-loop error it returns the entries that landed before it, alongside the
// error, so the caller can remove them.
// Every file it lands must be gitignored; Ensure's requireIgnored enforces
// that after the copy (see there).
//
// An entry that does not stay inside the worktree is REFUSED rather than
// copied; copyEntry and checkContainment state how.
//
// The per-entry work lives in copyEntry: this function owns the once-per-call
// resolve of the worktree root and the loop, and nothing else.
func copyIn(cfg *config.Config, worktree string) ([]landedCopy, error) {
	// The worktree root is resolved ONCE, here, because both sides of every
	// containment comparison have to be kernel-resolved for it to mean
	// anything — and because a worktree reached through a symlinked parent
	// (a symlinked TMPDIR, most often) would otherwise make every legitimate
	// entry look like an escape. Ensure already hands over a resolved path
	// (Paths resolves it), so this is a no-op on that route; it is what makes
	// direct copyIn callers safe.
	root, rootErr := fspath.ResolvePrefix(worktree)
	if rootErr != nil {
		return nil, fmt.Errorf("worktrees: resolve worktree %s: %w", worktree, rootErr)
	}
	// The repo root is resolved ONCE too, and opened as an os.Root: every
	// source read goes through that kernel-confined descriptor, so a source
	// symlink (leaf or intermediate) pointing outside the repository cannot be
	// followed. With no copy_paths there is nothing to read, so the repo root
	// is not touched at all.
	if len(cfg.Worktree.CopyPaths) == 0 {
		return nil, nil
	}
	repoResolved, repoErr := fspath.ResolvePrefix(cfg.RepoRoot)
	if repoErr != nil {
		return nil, fmt.Errorf("worktrees: resolve repo root %s: %w", cfg.RepoRoot, repoErr)
	}
	repoRootHandle, openErr := os.OpenRoot(repoResolved)
	if openErr != nil {
		return nil, fmt.Errorf("worktrees: open repo root %s: %w", repoResolved, openErr)
	}
	defer func() { _ = repoRootHandle.Close() }()
	var landed []landedCopy
	for _, relative := range cfg.Worktree.CopyPaths {
		rel, ok, err := copyEntry(root, worktree, repoResolved, repoRootHandle, relative)
		if err != nil {
			return landed, err
		}
		if ok {
			landed = append(landed, landedCopy{entry: relative, rel: rel})
		}
	}
	return landed, nil
}

// copyEntry copies ONE CopyPaths entry into worktree, whose already-resolved
// path is root, from the repo at repoRoot.
//
// The order is the design: (1) filepath.IsLocal refuses an absolute or
// escaping entry LEXICALLY — config.Worktree.CopyPaths is an unvalidated
// []string straight off TOML, so "../victim/.vault_pass" and "/etc/x" are
// config-reachable; (2) checkContainment refuses an entry that escapes through
// a symlink once the kernel resolves it; (3) a missing or non-regular source is
// skipped; (4) the parent is created; (5) copyFile2 writes. Both refusals
// precede the source Stat, so an escaping entry cannot hide behind a missing
// source, and precede the MkdirAll, so a refused entry creates nothing at all
// (fail-closed); (6) the landed path is resolved and returned as rel.
//
// rel is the kernel-resolved landing path relative to root, and ok reports that
// a file was written; (_, false, nil) is a skip, and ok is false whenever err is
// set. Once the write has happened, any later failure removes the file before
// returning, since an entry that is not returned is never listed, and so never
// checked or removed by Ensure's guard.
//
// target and parent are filepath.Join/Dir output, i.e. CLEANED, so the
// directory MkdirAll creates and the directory the write opens through are the
// same string — the one value checkContainment judged.
//
// !info.Mode().IsRegular() IS THE SKIP TEST, AND THE NEGATION MATTERS: the
// skip is "not regular", never "is a directory". Weakening it to info.IsDir()
// lets a FIFO or socket source reach os.ReadFile in copyFile2, which BLOCKS
// FOREVER on one — a scheduler tick that never finishes rather than one that
// fails — and os.Stat follows symlinks, so a symlink to a FIFO reaches it too.
func copyEntry(root, worktree, repoResolved string, repoRootHandle *os.Root, relative string) (string, bool, error) {
	if !filepath.IsLocal(relative) {
		return "", false, errs.Configf("copy_paths entry %q must be a relative path inside the worktree (no absolute path, no \"..\" escaping it)", relative)
	}
	target := filepath.Join(worktree, relative)
	parent := filepath.Dir(target)
	if err := checkContainment(root, worktree, target, parent, relative); err != nil {
		return "", false, err
	}
	// The source is opened through repoRootHandle, which the kernel confines to
	// repoResolved: a leaf or intermediate symlink resolving outside it cannot
	// be followed. O_NONBLOCK keeps open(2) from hanging on an in-repo symlink
	// to a FIFO before the Stat below can skip it.
	cleanRel := filepath.Clean(relative)
	srcFile, openErr := repoRootHandle.OpenFile(cleanRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if openErr != nil {
		var classifyErr error
		srcFile, classifyErr = classifySourceOpen(repoResolved, repoRootHandle, cleanRel, relative, openErr)
		if classifyErr != nil || srcFile == nil {
			return "", false, classifyErr
		}
	}
	defer func() { _ = srcFile.Close() }()
	info, statErr := srcFile.Stat()
	if statErr != nil {
		return "", false, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, statErr)
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	if err := os.MkdirAll(parent, copyDirMode); err != nil {
		return "", false, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, err)
	}
	// copyFile2's pre-existing-target refusal runs after the MkdirAll; a
	// contained entry's parent is a directory the copy needed anyway, and if
	// a LATER entry is refused, Ensure removes the whole tree. Because the
	// source skip above also precedes it, a tracked target whose source is
	// absent is SKIPPED rather than refused.
	if err := copyFile2(srcFile, target, info); err != nil {
		return "", false, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, err)
	}
	// The resolve happens AFTER the write, on the file that now exists, so rel
	// names the real landing place. Containment has already proven it is inside
	// root, so rel never starts with "..". A failure here cannot list the file,
	// so it is removed here (by target: the removal needs no resolved path).
	resolved, err := fspath.ResolvePrefix(target)
	if err != nil {
		_ = os.Remove(target)
		return "", false, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		_ = os.Remove(target)
		return "", false, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, err)
	}
	return rel, true, nil
}

// classifySourceOpen decides what a failed source open means. It returns a nil
// file and nil error for an absent source (ENOENT, or ENOTDIR when a path
// component is a regular file), which copyEntry skips; a KindConfig error for a
// source that escapes the repository root or passes through a dangling symlink;
// and a plain wrapped error for anything else (EACCES, a symlink loop).
//
// os.Root does not export its escape error, so an escape is recognised
// semantically: the kernel-resolved source (fspath.ResolvePrefix) is not within
// repoResolved. The same resolve names a dangling symlink at any depth, leaf or
// intermediate, which os.Root reports as plain ENOENT.
//
// os.Root also refuses an ABSOLUTE symlink target even when it points back
// inside the root (alias -> <repo>/real), and a relative one that leaves and
// re-enters (updir -> ../repo/d). Such a source resolves inside the repo, so it
// is reopened through the same confined handle by its resolved, repo-relative
// spelling: no symlink is left on that path for a racing swap to exploit, and
// the kernel still confines the open. The reopened file is returned.
func classifySourceOpen(repoResolved string, repoRootHandle *os.Root, cleanRel, relative string, openErr error) (*os.File, error) {
	if errors.Is(openErr, syscall.ENOTDIR) {
		return nil, nil
	}
	resolved, resolveErr := fspath.ResolvePrefix(filepath.Join(repoResolved, cleanRel))
	if resolveErr != nil {
		if refusal := danglingSymlinkRefusal(resolveErr,
			"copy_paths source %q passes through a dangling symlink; a copy_paths source must be a file inside the repository root",
			relative,
		); refusal != nil {
			return nil, refusal
		}
		return nil, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, openErr)
	}
	if !withinRoot(repoResolved, resolved) {
		return nil, errs.Configf("copy_paths source %q escapes the repository root", relative)
	}
	if errors.Is(openErr, fs.ErrNotExist) {
		return nil, nil
	}
	resolvedRel, relErr := filepath.Rel(repoResolved, resolved)
	if relErr != nil || resolvedRel == "." {
		return nil, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, openErr)
	}
	srcFile, retryErr := repoRootHandle.OpenFile(resolvedRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if retryErr != nil {
		if errors.Is(retryErr, fs.ErrNotExist) || errors.Is(retryErr, syscall.ENOTDIR) {
			return nil, nil
		}
		return nil, fmt.Errorf("worktrees: copy %s into worktree: %w", relative, retryErr)
	}
	return srcFile, nil
}

// checkContainment refuses a copy_paths entry whose target does not stay
// inside the worktree once the kernel has resolved it. It runs before
// copyEntry creates or writes anything. root is the worktree's resolved path;
// target and parent are the cleaned, not-yet-resolved spellings copyEntry
// computed. The entry has already passed filepath.IsLocal, so the spelling
// cannot escape; what this catches is a SYMLINK on the path pointing out —
// <wt>/infra -> /evil, or a leaf <wt>/infra/ansible/.vault_pass ->
// <outside>/exfil (a tracked mode-120000 leaf survives a clone).
//
// TWO RESOLVES, BOTH via fspath.ResolvePrefix and both compared with
// withinRoot. The parent is where os.MkdirAll writes and where the final open
// resolves THROUGH; the target is where the bytes land, which differs from the
// parent's directory exactly when the leaf is a symlink. A target that resolves
// back inside through a leaf link whose own directory resolves outside (entry
// "out/link" with <wt>/out -> <outside> and <outside>/link -> <wt>/inside) is
// refused by the parent conjunct. The target resolve is gated on the parent, so
// an entry whose parent already escapes gets the containment refusal rather than
// whatever I/O error resolving its target would raise.
//
// An inside-pointing DIRECTORY-COMPONENT symlink (<wt>/infra/ansible ->
// <wt>/docs) passes this check — the copy lands inside the worktree at
// docs/.vault_pass — and is bounded by Ensure's ignore guard, which checks that
// resolved landing path, not by this check or copyFile2's pre-existing-target
// rule (that rule is about the LEAF).
//
// A path through a DANGLING symlink is refused (fail-closed): ResolvePrefix
// returns fspath.ErrDanglingSymlink, which resolveFailure turns into a
// KindConfig refusal. Any other resolve failure (a symlink loop, EACCES)
// propagates as a plain wrapped error — see resolveFailure for why the two
// differ.
//
// THREAT ACCEPTED: TOCTOU. A symlink swapped into an INTERMEDIATE directory
// component after these resolves and before copyFile2's write is not caught
// here (a link at the LEAF is: copyFile2 creates the target with
// O_EXCL|O_NOFOLLOW, which refuses any entry already there); it needs local
// write access to the worktree in the window between `git worktree add` and
// this copy, and whoever holds that window can read .vault_pass more easily.
// A hard link at the leaf is not a resolve question at all: copyFile2 refuses
// any pre-existing target.
func checkContainment(root, worktree, target, parent, relative string) error {
	resolvedParent, parentErr := fspath.ResolvePrefix(parent)
	if parentErr != nil {
		return resolveFailure(relative, parentErr)
	}
	if withinRoot(root, resolvedParent) {
		resolvedTarget, targetErr := fspath.ResolvePrefix(target)
		if targetErr != nil {
			return resolveFailure(relative, targetErr)
		}
		if withinRoot(root, resolvedTarget) {
			return nil
		}
	}
	// An entry that cleans to the worktree root itself ("." or "a/..") has a
	// parent outside the worktree, and the general message below would print
	// target and root as the same path — a contradiction an operator cannot
	// act on. Same refusal, different words.
	if target == filepath.Clean(worktree) {
		return errs.Configf(
			"copy_paths entry %q names the worktree %q itself; a copy_paths entry must name a path inside it",
			relative, root,
		)
	}
	return errs.Configf(
		"copy target %q escapes the worktree %q; a copy_paths entry must name a path inside it",
		target, root,
	)
}

// resolveFailure classifies a ResolvePrefix error for copy_paths entry
// relative.
//
// A DANGLING symlink is a refusal of the entry, so it is an errs.ErrConfig
// (errs.Wrap, keeping fspath.ErrDanglingSymlink in the chain): the scheduler's
// spawn path treats containment refusals as KindConfig BY CONSTRUCTION and
// abandons/releases the bead on them, and the production threat — a tracked
// leaf <wt>/infra/ansible/.vault_pass -> <outside>/exfil whose far end does
// not exist — reaches this branch, not the "escapes the worktree" one.
//
// Anything else (a symlink loop, EACCES) means the filesystem could not answer
// the containment question at all, which is not the same verdict as an illegal
// entry; it stays a plain wrapped error.
func resolveFailure(relative string, err error) error {
	if refusal := danglingSymlinkRefusal(err,
		"copy_paths entry %q passes through a dangling symlink; a copy_paths entry must resolve to a path inside the worktree",
		relative,
	); refusal != nil {
		return refusal
	}
	return fmt.Errorf("worktrees: copy %s into worktree: %w", relative, err)
}

// danglingSymlinkRefusal is the one classification both fspath.ResolvePrefix
// call sites that can refuse (Paths and resolveFailure) share: when err is
// fspath.ErrDanglingSymlink it returns an errs.KindConfig error built from
// format/args that keeps err in the chain (errs.Wrap); for any other error it
// returns nil and the caller keeps its own plain-error handling.
func danglingSymlinkRefusal(err error, format string, args ...any) error {
	if !errors.Is(err, fspath.ErrDanglingSymlink) {
		return nil
	}
	return errs.Wrap(errs.KindConfig, err, format, args...)
}

// withinRoot reports whether candidate is root itself or lies beneath it.
// BOTH arguments must already be kernel-resolved: this is a plain string
// comparison, and it is only sound on realpath output, which carries no ".."
// and no unfollowed symlink.
//
// The TrimSuffix is for a root of "/", which would otherwise have a second
// separator appended to it and match nothing.
//
// It is deliberately not also about "//": both arguments are
// fspath.ResolvePrefix output, which is cleaned, so a root of "//" cannot
// reach here. Do not add handling for it: the fix for an unreachable case is
// to stop claiming it, not to write code no caller can run.
//
// TestWithinRoot is the direct table for this predicate. The prefix test is a
// security boundary, and mutating the comparison — the separator, the
// TrimSuffix, strings.HasPrefix itself — is not reliably visible from the
// end-to-end copy tests, so it is exercised here directly instead.
func withinRoot(root, candidate string) bool {
	if candidate == root {
		return true
	}
	return strings.HasPrefix(candidate, strings.TrimSuffix(root, "/")+"/")
}

// copyFile2 copies file content, then make target's mode and
// modification time match source's exactly. The open's perm argument is
// still subject to umask, so an explicit Chmod after writing is what
// actually guarantees the source's mode survives un-widened; a pre-existing
// target is refused by the exclusive open below rather than reached by the
// Chmod at all.
//
// WHY ONE RULE. copyIn runs only from Ensure, which returns at
// Ensure's `.git` check before ever reaching copyIn, so copyFile2 only
// ever writes into a tree `git worktree add` just created. Anything already
// at the target is therefore what the repo tracks there — never a state the
// config intends, because a copy_paths entry exists precisely for a
// gitignored file a worktree does not inherit. AND THAT TREE DOES NOT SURVIVE
// THIS REFUSAL: Ensure removes it before returning the error, precisely so
// its own `.git` shortcut cannot turn the refusal into a one-shot — the next
// tick re-creates the tree, re-runs the copy and refuses again rather than
// adopting a worktree whose credential never landed. The reasoning is at that
// teardown, not restated here.
//
// THE SHAPES THIS REFUSES, in the measured severity order of the harm each
// one caused before this rule existed: a TRACKED REGULAR FILE (tevel-13jdt —
// a PR can `git add -f` one; the overwrite showed as a modified tracked file
// and `git add -A` swept it to the remote); an inside-pointing LEAF SYMLINK
// (a plain os.WriteFile opens the destination and writes THROUGH it onto
// whatever tracked page the link points at); a HARD LINK (closed here — was
// tevel-2bly8 — a regular file sharing an inode with another file, INSIDE OR
// OUTSIDE the worktree and this rule does not care which: an outside victim,
// a tracked page inside, or the copy's own source are all the same shape to
// it, and neither Resolve nor a mode check sees any of them either way, so
// this rule catches it with no st_nlink check of its own); a DIRECTORY (a
// plain copy would land INSIDE it at …/.vault_pass/.vault_pass, which the UNANCHORED
// `.vault_pass` .gitignore entry kept out of any commit — the MILDEST
// shape, never reaching the remote; now refused by the existence rule before
// anything lands, so the ignore check never sees it — Ensure's requireIgnored
// covers copies that do land, e.g. the component-symlink redirect); a
// FIFO/socket/device (a write-through would block or poke a device rather than
// copy anything).
//
// A DUPLICATED copy_paths entry is refused at its second occurrence by this
// same rule — the first occurrence's copy is what the second one finds —
// deliberately not deduplicated: a duplicate has never been meaningful
// config, and deduplicating it would be new tolerance behaviour this bug fix
// is not the place to add.
//
// THIS REFUSES RATHER THAN DEGRADING: the degraded
// value — a worktree reported as set up while a tracked page silently now
// carries the vault password — is exactly a plausible-but-wrong domain
// value, not an obviously-broken one an operator would notice unprompted.
//
// THE DEVICE-AND-INODE GATE THIS FUNCTION USED TO CARRY IS REMOVED. Every
// existing target is now refused before it: the absolute-entry shape that used
// to reach it is refused by copyEntry's filepath.IsLocal check first
// (TestCopyInRefusesAnAbsoluteCopyPathRatherThanRewritingTheSource pins that),
// and the hard-link-to-source shape is refused by the rule
// above (a hard link is a pre-existing regular file). An unreachable gate is
// not kept as a backstop — withinRoot's own comment states the rule this
// follows: "the fix for an unreachable case is to stop claiming it, not to
// write code no caller can run."
//
// THE REFUSAL IS THE OPEN ITSELF: the target is created with
// O_CREAT|O_EXCL|O_NOFOLLOW, so "is anything there?" and "write it" are one
// atomic kernel operation rather than an Lstat followed by an os.WriteFile
// (O_CREAT|O_TRUNC, which FOLLOWS a leaf symlink). With the separate Lstat, a
// leaf link planted between it and the write — a dangling one most of all,
// since a following O_CREAT CREATES the credential at the link's far end —
// redirected the copy. O_EXCL fails with EEXIST on ANY existing entry,
// symlinks included and never followed, and never opens what is there, so a
// FIFO target cannot block the open either; O_NOFOLLOW is belt and braces for
// the leaf. Only EEXIST becomes the refusal; the Lstat after it exists solely
// to name the mode in the message ("unknown" if the entry vanished again).
// checkContainment still refuses a dangling leaf (fspath.ErrDanglingSymlink)
// before this runs; the exclusive open is the second line, for a link planted
// after that check. A swapped INTERMEDIATE directory component is not closed
// by this — see checkContainment's THREAT ACCEPTED.
//
// The mode is pinned through the open descriptor (File.Chmod), not by path,
// so it cannot be redirected after the create. The source is read after the
// open so the refusal keeps its precedence over any source error; a read,
// write, chmod or close failure after the create removes the partial target
// this call made, and so does a Chtimes failure (the file is complete but
// would otherwise be unlisted).
func copyFile2(source *os.File, target string, info os.FileInfo) error {
	perm := info.Mode().Perm()
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			mode := "unknown"
			if targetInfo, statErr := os.Lstat(target); statErr == nil {
				mode = targetInfo.Mode().String()
			}
			return errs.Configf(
				"copy target %q already exists (mode %s); a fresh worktree holds only what the repo tracks, so a copy_paths entry must name a path the repo does not track, and must not be listed twice",
				target, mode,
			)
		}
		return err
	}
	if err := writeCreated(file, source, perm); err != nil {
		_ = os.Remove(target)
		return err
	}
	modTime := info.ModTime()
	if err := os.Chtimes(target, modTime, modTime); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

// writeCreated fills the file copyFile2 just created exclusively with source's
// content, pins its mode to perm through the descriptor (umask may have
// narrowed the open's perm), and closes it, reporting the first failure.
func writeCreated(file, source *os.File, perm os.FileMode) error {
	data, err := io.ReadAll(source)
	if err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Chmod(perm)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// runSetup runs every configured SetupCommand in the fresh worktree and
// REPORTS failures rather than raising: a failed setup step must not strand
// a worktree that is otherwise fine — the tick reports it and the pane's
// agent sees the consequences directly.
//
// A setup_command that BACKGROUNDS something (a daemon, a `&`, anything that
// outlives the shell while holding the inherited pipes) is reported with the
// child's real exit code promptly, and the descendant it left behind survives.
//
// The timeout path is different. The Run below passes no Timeout, so every
// setup_command runs under DefaultTimeout (60s), and on that deadline Run
// SIGKILLs the command's whole process group: a setup_command that HANGS past
// 60s takes its backgrounded helper down with it.
func runSetup(cfg *config.Config, worktree string, runner process.Runner) []string {
	var failures []string
	for _, command := range cfg.Worktree.SetupCommands {
		argv := append([]string(nil), command...)
		result, _ := runner.Run(argv, process.Options{Cwd: worktree, NoCheck: true})
		if !result.OK() {
			failures = append(failures, result.Describe())
		}
	}
	return failures
}

// teardown runs `git worktree remove --force` (then `prune`, unconditionally
// — in that order) and reports the outcome.
// Both Remove and Ensure's own cleanup call this, so the "removed" verdict —
// including the liveness probe's fail-closed reading below — can never
// disagree between them; only Remove's public bool contract, kept for its
// other caller (the reaper), differs from what Ensure needs, which is the
// reason this is split out rather than inlined into Remove.
//
// reason is git's own explanation (the CommandResult's stderr/stdout tail)
// when the `remove` invocation itself failed, and empty when it succeeded —
// a successful remove needs no further explanation regardless of what the
// liveness probe would have found.
func teardown(cfg *config.Config, path string, runner process.Runner) (removed bool, reason string) {
	if runner == nil {
		runner = process.Default
	}
	repo := cfg.RepoRoot

	result, _ := runner.Run([]string{GitBin, "-C", repo, "worktree", "remove", "--force", path}, process.Options{NoCheck: true})
	_, _ = runner.Run([]string{GitBin, "-C", repo, "worktree", "prune"}, process.Options{NoCheck: true})

	if result.OK() {
		return true, ""
	}
	return gone(path), result.Describe()
}

// gone is a liveness probe for path that cannot lie two different ways.
//
// First, it cannot lie the way a bare `os.Stat(path); return statErr != nil`
// does. ANY stat error — not just "not found" — makes that expression return
// true, so a permission-denied parent directory (EACCES) reports the tree as
// GONE when it is still sitting there. `os.IsNotExist` is the one verdict
// that means gone. Every other stat error means the probe could not answer,
// and a probe that cannot answer must not be read as "removed" — fail
// closed.
//
// Second, os.Lstat, NOT os.Stat. This asks only whether something answers AT
// path itself, not what a leaf symlink there might point at. os.Stat
// resolves a symlink and asks about whatever it points AT instead. So a
// DANGLING symlink left at path — pointing at a location that does not
// exist — is misreported as GONE by os.Stat, even though the symlink itself
// is still a filesystem entry sitting right there.
//
// os.Lstat reports failure as an error value, which the check inspects with
// os.IsNotExist. Pinned by
// TestGoneDoesNotFollowADanglingSymlinkLeftAtThePathItself.
func gone(path string) bool {
	_, statErr := os.Lstat(path)
	if statErr == nil {
		return false
	}
	return os.IsNotExist(statErr)
}

// Remove drops a merged run's worktree and returns whether it is gone
// afterwards.
func Remove(cfg *config.Config, path string, runner process.Runner) bool {
	removed, _ := teardown(cfg, path, runner)
	return removed
}

// PackageDirForGeneration returns the package worktrees' generation directory.
func PackageDirForGeneration(repoRoot, beadID string, generation int) string {
	path := filepath.Join(repoRoot, ".worktrees", beadID)
	if generation >= 2 {
		return filepath.Join(path, fmt.Sprintf("g%d", generation))
	}
	return path
}
