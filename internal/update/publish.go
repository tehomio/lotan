package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
)

// Repo-scoped asset publishing: a reconcile of the repo scope inside a git
// checkout never writes the primary checkout's tracked files. It reconciles in
// a temporary detached worktree at the base ref, commits the change there (on
// the detached HEAD: `checkout -B` would fail while the branch is checked out
// in another worktree), pushes it to lotan/update-assets-<ver>, opens (or
// reuses) a pull request against the base branch and asks for auto-squash-
// merge. Local copies are never committed (staging skips every ignored path)
// and are refreshed in the primary checkout in place (install.ReconcileLocal):
// the materialized overlay formulas (untracked by contract, retired copies
// removed) and every payload path the checkout gitignores and does not track.
// A base ref whose payload roots (.lotan/, the core formulas) are all
// gitignored while it tracks other payload paths (the rendered adapters) holds
// a split install: its tracked half is reconciled and published as above
// (install.ReconcileInstalled), its ignored half in place, written even when
// the checkout holds none of it yet (a fresh clone, `git clean -fdx`:
// install.ReconcileLocalInstalled). Offline, with no
// remote, without an authenticated gh, or when the push or PR creation fails,
// the commit is kept as the local branch instead (the primary checkout stays
// clean) and the release is NOT recorded, so a later run publishes it. A root
// that is not a git checkout is reconciled in place as before, as is one whose
// base ref carries no install (or does not resolve) provided the checkout
// tracks none of the payload's files; when it does track them, the primary
// checkout is left alone and nothing is recorded (an explicit base ref that
// does not resolve is an error).

// Publish fallbacks (PublishResult.Fallback).
const (
	// FallbackInPlaceNonGit: the root is not a git checkout; reconciled in place.
	FallbackInPlaceNonGit = "in-place-non-git"
	// FallbackInPlaceUntracked: the checkout has no base commit (an unborn
	// HEAD) or its base ref carries no install of these assets (they are
	// untracked in the checkout); reconciled in place.
	FallbackInPlaceUntracked = "in-place-untracked"
	// FallbackLocalBranch: the commit is kept on the local branch only; it was
	// not published as a pull request and the release was not recorded.
	FallbackLocalBranch = "local-branch"
	// FallbackNotPublished: the base ref carries no install (or the checkout
	// has no base commit) while the checkout tracks payload files, so neither
	// a pull request nor an in-place reconcile is safe; nothing was modified
	// and the release was not recorded (PublishResult.Warning says why).
	FallbackNotPublished = "not-published"
)

// updateAssetsBranchPrefix prefixes the publish branch.
const updateAssetsBranchPrefix = "lotan/update-assets-"

// PublishRequest is one repo-scoped asset publish.
type PublishRequest struct {
	Target  install.Target // must have Scope == install.ScopeRepo
	Version string         // the running binary's version (e.g. "0.42.0")
	BaseRef string         // e.g. "origin/main"; "" resolves the remote's default branch
	Runner  process.Runner // nil = process.Default
}

// PublishResult is what PublishRepoAssets did.
type PublishResult struct {
	Reconcile install.ReconcileReport
	Branch    string // the publish branch, "" when nothing was committed
	PRURL     string // the opened or reused pull request
	AutoMerge bool   // `gh pr merge --auto --squash` succeeded
	Fallback  string // "" or one of the Fallback* constants
	Warning   string // a non-fatal problem, with what to do about it
}

// Published reports whether the release may be recorded as reconciled: every
// outcome except a commit left on a local branch or a publish that was not
// attempted (FallbackNotPublished).
func (r PublishResult) Published() bool {
	return r.Fallback != FallbackLocalBranch && r.Fallback != FallbackNotPublished
}

// UpdateAssetsBranch is the publish branch for version.
func UpdateAssetsBranch(version string) string {
	var b strings.Builder
	for _, c := range version {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), ".-")
	if s == "" {
		s = "unknown"
	}
	return updateAssetsBranchPrefix + s
}

// gitCheckout reports root's checkout top level and root's path inside it
// (git's --show-prefix, slash-separated, "" at the top). ok is false when
// root is not inside a git work tree (or git cannot run).
func gitCheckout(r process.Runner, root string) (prefix string, ok bool) {
	res, err := r.Run([]string{"git", "-C", root, "rev-parse", "--is-inside-work-tree", "--show-prefix"}, process.Options{NoCheck: true})
	if err != nil || !res.OK() {
		return "", false
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "true" {
		return "", false
	}
	if len(lines) > 1 {
		prefix = lines[1]
	}
	return prefix, true
}

// PublishRepoAssets reconciles req.Target (repo scope) from this binary's
// payload without touching the primary checkout and publishes the change as a
// pull request; see the package notes above. The release is recorded for the
// target whenever PublishResult.Published (a release build only).
func PublishRepoAssets(req PublishRequest) (PublishResult, error) {
	t := req.Target
	if t.Scope != install.ScopeRepo {
		return PublishResult{}, fmt.Errorf("publish assets: %s scope is reconciled in place, not published", t.Scope)
	}
	r := req.Runner
	if r == nil {
		r = process.Default
	}
	prefix, ok := gitCheckout(r, t.Root)
	if !ok {
		return inPlace(t, req.Version, FallbackInPlaceNonGit)
	}
	p := &publisher{r: r, root: t.Root, version: req.Version}
	p.resolveBase(req.BaseRef)
	if _, ok := p.gitOK(t.Root, "rev-parse", "--verify", "--quiet", p.baseRef+"^{commit}"); !ok {
		return p.untracked(t, req.BaseRef != "")
	}

	tmp, err := os.MkdirTemp("", "lotan-update-assets-*")
	if err != nil {
		return PublishResult{}, fmt.Errorf("publish assets: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if _, err := p.git(t.Root, "worktree", "add", "--quiet", "--detach", tmp, p.baseRef); err != nil {
		return PublishResult{}, fmt.Errorf("publish assets: temporary worktree at %s: %w", p.baseRef, err)
	}
	defer func() {
		_, _ = p.r.Run([]string{"git", "-C", t.Root, "worktree", "remove", "--force", tmp}, process.Options{NoCheck: true})
	}()

	scope := install.Target{Scope: install.ScopeRepo, Root: filepath.Join(tmp, filepath.FromSlash(prefix)), Harness: t.Harness}
	if fi, err := os.Stat(scope.Root); err != nil || !fi.IsDir() {
		return p.untracked(t, false)
	}
	entries, err := install.ExpectedEntries(scope)
	if err != nil {
		return PublishResult{}, err
	}
	committable := slices.DeleteFunc(entries, install.IsOverlayFormula)
	rep, err := install.Reconcile(scope, committable)
	if err != nil {
		return PublishResult{}, err
	}
	localInstalled := false
	if !rep.Installed {
		split, err := p.splitInstall(scope, committable)
		if err != nil {
			return PublishResult{}, err
		}
		if !split {
			return p.untracked(t, false)
		}
		if rep, err = install.ReconcileInstalled(scope, committable); err != nil {
			return PublishResult{}, err
		}
		// A fresh clone (or `git clean -fdx`) of a split install has its
		// tracked adapters but no ignored payload root: its local half must
		// still be written in place, so it is reconciled as installed.
		if localInstalled, err = p.tracksPayload(t); err != nil {
			return PublishResult{}, err
		}
	}
	res := PublishResult{}
	var uncommitted map[string]bool
	if len(rep.Written) > 0 || len(rep.Removed) > 0 || len(rep.Retired) > 0 {
		var staged bool
		staged, uncommitted, err = p.stage(scope.Root, rep)
		if err != nil {
			return PublishResult{}, err
		}
		if staged {
			res.Branch = UpdateAssetsBranch(req.Version)
			if err := p.commit(scope.Root); err != nil {
				return PublishResult{}, err
			}
			p.publish(tmp, &res)
		}
	}
	local, err := p.reconcileLocal(t, localInstalled)
	if err != nil {
		return PublishResult{}, err
	}
	res.Reconcile = mergeReports(t, rep, local, uncommitted)
	if !res.Published() {
		return res, nil
	}
	return res, recordReconciled(t, req.Version, res.Reconcile)
}

// splitInstall reports whether the base worktree at scope holds an install
// whose payload roots are local by gitignore: it tracks at least one of the
// payload's paths (the rendered adapters, say) while every payload-root entry
// (.lotan/..., the core formulas) is ignored there. Such a checkout carries
// the install's committable half only; the other half lives, untracked, in
// the primary checkout.
func (p *publisher) splitInstall(scope install.Target, committable []archive.Entry) (bool, error) {
	var rooted []string
	for _, e := range committable {
		if archive.UnderRoot(payload.Roots(), e.Path) {
			rooted = append(rooted, e.Path)
		}
	}
	if len(rooted) == 0 {
		return false, nil
	}
	ignored, err := p.ignored(scope.Root, rooted)
	if err != nil {
		return false, err
	}
	for _, path := range rooted {
		if !ignored[path] {
			return false, nil
		}
	}
	return p.tracksPayload(scope)
}

// reconcileLocal brings t's never-committed asset copies up to date in place
// in the primary checkout: its materialized overlay formulas, and every
// payload path the checkout ignores and does not track (a gitignored .lotan/,
// say). installed reconciles them even when no payload root is on disk (a
// fresh clone of a split install).
func (p *publisher) reconcileLocal(t install.Target, installed bool) (install.ReconcileReport, error) {
	entries, err := install.ExpectedEntries(t)
	if err != nil {
		return install.ReconcileReport{}, err
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		if !install.IsOverlayFormula(e) {
			paths = append(paths, e.Path)
			// A retired legacy agy agent is retired in place only while ignored.
			if legacy := install.LegacyAgyPath(e.Path); legacy != "" {
				paths = append(paths, legacy)
			}
		}
	}
	ignored, err := p.ignored(t.Root, paths)
	if err != nil {
		return install.ReconcileReport{}, err
	}
	reconcile := install.ReconcileLocal
	if installed {
		reconcile = install.ReconcileLocalInstalled
	}
	return reconcile(t, entries, func(path string) bool { return ignored[path] })
}

// ignored is the subset of paths (relative to dir) that dir's repository
// ignores and does not track (git check-ignore never reports a tracked path).
// A path beyond a symbolic link below dir counts as ignored without asking
// git: git can never track it, and git neither answers for it (it refuses a
// path beyond a symlink outright) nor matches a directory-only rule (.lotan/)
// against the symlink itself. Such a path is thus always local, and an
// in-place reconcile refuses to write through the link.
func (p *publisher) ignored(dir string, paths []string) (map[string]bool, error) {
	out := map[string]bool{}
	links := map[string]bool{} // leading component -> is a symlink
	var query []string
	for _, path := range paths {
		if symlinkedPrefix(dir, path, links) != "" {
			out[path] = true
			continue
		}
		query = append(query, path)
	}
	if len(query) == 0 {
		return out, nil
	}
	// -z only applies with --stdin (which the runner cannot feed); payload
	// paths carry no newline, and core.quotePath=false keeps non-ASCII ones
	// verbatim.
	res, err := p.r.Run(append([]string{"git", "-C", dir, "-c", "core.quotePath=false", "check-ignore", "--"}, query...), process.Options{NoCheck: true})
	if err != nil {
		return nil, fmt.Errorf("publish assets: %w", err)
	}
	if res.ReturnCode != 0 && res.ReturnCode != 1 {
		return nil, fmt.Errorf("publish assets: git check-ignore in %s failed: %s", dir, strings.TrimSpace(res.Stderr))
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line != "" {
			out[line] = true
		}
	}
	return out, nil
}

// symlinkedPrefix is path's first leading directory component below dir
// that is a symbolic link ("" when none is), caching each component's
// verdict in links.
func symlinkedPrefix(dir, path string, links map[string]bool) string {
	for i := 0; i < len(path); i++ {
		if path[i] != '/' {
			continue
		}
		prefix := path[:i]
		link, ok := links[prefix]
		if !ok {
			fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(prefix)))
			if err != nil {
				return "" // absent: nothing deeper exists either
			}
			link = fi.Mode()&os.ModeSymlink != 0
			links[prefix] = link
		}
		if link {
			return prefix
		}
	}
	return ""
}

// mergeReports is the published reconcile (made in the temporary worktree,
// less the ignored paths it wrote there but never committed) with the
// in-place reconcile of the local copies folded in, reported against t.
func mergeReports(t install.Target, published, local install.ReconcileReport, uncommitted map[string]bool) install.ReconcileReport {
	out := published
	out.Target = t
	out.Written = slices.DeleteFunc(slices.Clone(published.Written), func(path string) bool { return uncommitted[path] })
	out.Written = append(out.Written, local.Written...)
	sort.Strings(out.Written)
	out.Removed = append(slices.Clone(published.Removed), local.Removed...)
	out.Retired = append(slices.Clone(published.Retired), local.Retired...)
	sort.Strings(out.Retired)
	out.Refused = append(slices.Clone(published.Refused), local.Refused...)
	sort.Slice(out.Refused, func(i, j int) bool { return out.Refused[i].Path < out.Refused[j].Path })
	return out
}

// untracked handles a base ref that does not resolve or carries no install.
// The in-place reconcile is safe only while the primary checkout tracks none
// of the payload's files; otherwise it would modify tracked files there, so
// nothing is touched or recorded: an explicit base ref that failed to resolve
// is an error, anything else a warning.
func (p *publisher) untracked(t install.Target, explicitBase bool) (PublishResult, error) {
	tracked, err := p.tracksPayload(t)
	if err != nil {
		return PublishResult{}, err
	}
	if !tracked {
		return inPlace(t, p.version, FallbackInPlaceUntracked)
	}
	if explicitBase {
		return PublishResult{}, fmt.Errorf("publish assets: base ref %s does not resolve to a commit in %s, which tracks lotan's agent assets", p.baseRef, t.Root)
	}
	return PublishResult{
		Reconcile: install.ReconcileReport{Target: t, Installed: true},
		Fallback:  FallbackNotPublished,
		Warning: fmt.Sprintf("the base ref %s carries no lotan asset install while this checkout tracks one, so the update was neither published nor applied (the checkout is untouched); merge the install into %s, then rerun `lotan update --assets-only`",
			p.baseRef, p.baseBranch),
	}, nil
}

// tracksPayload reports whether the primary checkout's index tracks any of
// t's committable payload paths (materialized overlay formulas are local
// copies by contract and never count).
func (p *publisher) tracksPayload(t install.Target) (bool, error) {
	entries, err := install.ExpectedEntries(t)
	if err != nil {
		return false, err
	}
	argv := []string{"git", "--literal-pathspecs", "-C", t.Root, "ls-files", "-z", "--"}
	n := len(argv)
	for _, e := range entries {
		if !install.IsOverlayFormula(e) {
			argv = append(argv, e.Path)
		}
	}
	if len(argv) == n {
		return false, nil
	}
	res, err := p.r.Run(argv, process.Options{})
	if err != nil {
		return false, fmt.Errorf("publish assets: listing tracked assets in %s: %w", t.Root, err)
	}
	return strings.Trim(res.Stdout, "\x00\n") != "", nil
}

// inPlace is the in-place fallback: the CLI's recorded reconcile.
func inPlace(t install.Target, version, fallback string) (PublishResult, error) {
	entries, err := install.ExpectedEntries(t)
	if err != nil {
		return PublishResult{}, err
	}
	rep, err := ReconcileRecorded(t, version, entries)
	if err != nil {
		return PublishResult{}, err
	}
	return PublishResult{Reconcile: rep, Fallback: fallback}, nil
}

// publisher carries one publish's git state.
type publisher struct {
	r          process.Runner
	root       string
	version    string
	remote     string // "" when the checkout has no remote
	baseRef    string // what the temporary worktree checks out
	baseBranch string // the pull request's base branch
	offline    string // why the remote cannot be reached, "" when it can
}

// git runs git -C dir args, returning trimmed stdout.
func (p *publisher) git(dir string, args ...string) (string, error) {
	res, err := p.r.Run(append([]string{"git", "-C", dir}, args...), process.Options{})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

// gitOK runs git -C dir args unchecked and reports trimmed stdout and success.
func (p *publisher) gitOK(dir string, args ...string) (string, bool) {
	res, err := p.r.Run(append([]string{"git", "-C", dir}, args...), process.Options{NoCheck: true})
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(res.Stdout), res.OK()
}

// resolveBase picks the remote, fetches it (best-effort) and resolves the
// base ref and branch. A failed fetch or a missing remote marks the publish
// offline; the base then falls back to whatever is local.
func (p *publisher) resolveBase(baseRef string) {
	remotes := map[string]bool{}
	var first string
	if out, ok := p.gitOK(p.root, "remote"); ok {
		for _, name := range strings.Fields(out) {
			remotes[name] = true
			if first == "" {
				first = name
			}
		}
	}
	if name, branch, found := strings.Cut(baseRef, "/"); found && remotes[name] {
		p.remote, p.baseBranch = name, branch
	} else if remotes["origin"] {
		p.remote = "origin"
	} else {
		p.remote = first
	}
	if p.remote == "" {
		p.offline = "the checkout has no git remote"
	} else if _, ok := p.gitOK(p.root, "fetch", "--quiet", p.remote); !ok {
		p.offline = "fetching " + p.remote + " failed"
	}
	if baseRef != "" {
		p.baseRef = baseRef
		if p.baseBranch == "" {
			p.baseBranch = baseRef
		}
		return
	}
	if p.remote != "" {
		if head, ok := p.gitOK(p.root, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+p.remote+"/HEAD"); ok && head != "" {
			p.baseRef = head
			p.baseBranch = strings.TrimPrefix(head, p.remote+"/")
			return
		}
		for _, b := range []string{"main", "master"} {
			if _, ok := p.gitOK(p.root, "rev-parse", "--verify", "--quiet", "refs/remotes/"+p.remote+"/"+b); ok {
				p.baseRef, p.baseBranch = p.remote+"/"+b, b
				return
			}
		}
	}
	p.baseRef = "HEAD"
	p.baseBranch = "main"
	if b, ok := p.gitOK(p.root, "symbolic-ref", "--quiet", "--short", "HEAD"); ok && b != "" {
		p.baseBranch = b
	}
}

// stage stages the reconcile's written, removed and retired paths (never a
// path the repository ignores and does not track; a removal only unstages a
// tracked path) and reports whether the index now differs from HEAD, and
// the written paths it skipped as ignored.
func (p *publisher) stage(dir string, rep install.ReconcileReport) (bool, map[string]bool, error) {
	written := rep.Written
	ignored := map[string]bool{}
	if len(written) > 0 {
		var err error
		if ignored, err = p.ignored(dir, written); err != nil {
			return false, nil, err
		}
		var add []string
		for _, path := range written {
			if !ignored[path] {
				add = append(add, path)
			}
		}
		if len(add) > 0 {
			if _, err := p.git(dir, append([]string{"add", "--"}, add...)...); err != nil {
				return false, nil, fmt.Errorf("publish assets: staging: %w", err)
			}
		}
	}
	if gone := append(slices.Clone(rep.Removed), rep.Retired...); len(gone) > 0 {
		if _, err := p.git(dir, append([]string{"rm", "--cached", "--quiet", "--ignore-unmatch", "--"}, gone...)...); err != nil {
			return false, nil, fmt.Errorf("publish assets: staging removals: %w", err)
		}
	}
	_, same := p.gitOK(dir, "diff", "--cached", "--quiet")
	return !same, ignored, nil
}

// commit commits the index on the temporary worktree's detached HEAD,
// supplying an identity the checkout's config lacks.
func (p *publisher) commit(dir string) error {
	argv := []string{"git", "-C", dir}
	if _, ok := p.gitOK(dir, "config", "user.name"); !ok {
		argv = append(argv, "-c", "user.name=lotan")
	}
	if _, ok := p.gitOK(dir, "config", "user.email"); !ok {
		argv = append(argv, "-c", "user.email=lotan@local")
	}
	argv = append(argv, "commit", "--quiet", "--no-verify", "-m", p.title())
	if _, err := p.r.Run(argv, process.Options{}); err != nil {
		return fmt.Errorf("publish assets: commit: %w", err)
	}
	return nil
}

func (p *publisher) title() string {
	return "chore(lotan): update repo assets to v" + strings.TrimPrefix(p.version, "v")
}

// publish pushes the temporary worktree's HEAD to res.Branch and opens or
// reuses its pull request, requesting auto-squash-merge. Anything that keeps
// the change from reaching a pull request leaves it on the local branch.
func (p *publisher) publish(dir string, res *PublishResult) {
	if p.offline != "" {
		p.keepLocal(dir, res, p.offline)
		return
	}
	if _, ok := p.ghOK("auth", "status"); !ok {
		p.keepLocal(dir, res, "the gh CLI is unavailable or not authenticated")
		return
	}
	if !p.remoteHasTree(dir, res.Branch) {
		// The branch is lotan's own: a stale copy (its base moved on) is replaced.
		if _, ok := p.gitOK(dir, "push", "--quiet", p.remote, "+HEAD:refs/heads/"+res.Branch); !ok {
			p.keepLocal(dir, res, "pushing to "+p.remote+" failed")
			return
		}
	}
	number, url, err := p.openPR(res.Branch)
	if err != nil {
		p.keepLocal(dir, res, err.Error())
		return
	}
	res.PRURL = url
	if _, ok := p.ghOK("pr", "merge", number, "--auto", "--squash"); ok {
		res.AutoMerge = true
		return
	}
	res.Warning = fmt.Sprintf("auto-merge could not be enabled for %s (the repository may not allow it); the pull request stays open for review", url)
}

// remoteHasTree reports whether the remote's branch already carries the
// temporary worktree's tree: the remote-tracking ref matches it AND the
// remote still has the branch at that commit (a remote-tracking ref outlives
// a deleted remote branch until the next prune).
func (p *publisher) remoteHasTree(dir, branch string) bool {
	remoteRef := "refs/remotes/" + p.remote + "/" + branch
	tree, ok := p.gitOK(dir, "rev-parse", "HEAD^{tree}")
	if !ok {
		return false
	}
	if have, ok := p.gitOK(dir, "rev-parse", "--verify", "--quiet", remoteRef+"^{tree}"); !ok || have != tree {
		return false
	}
	commit, ok := p.gitOK(dir, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}")
	if !ok {
		return false
	}
	out, ok := p.gitOK(dir, "ls-remote", "--heads", p.remote, "refs/heads/"+branch)
	fields := strings.Fields(out)
	return ok && len(fields) > 0 && fields[0] == commit
}

// openPR returns the open pull request for branch, creating one if none is open.
func (p *publisher) openPR(branch string) (number, url string, err error) {
	out, ok := p.ghOK("pr", "list", "--head", branch, "--state", "open", "--json", "number,url")
	if !ok {
		return "", "", errors.New("listing pull requests with gh failed")
	}
	var prs []struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return "", "", fmt.Errorf("reading gh pr list output: %w", err)
	}
	if len(prs) > 0 {
		return fmt.Sprint(prs[0].Number), prs[0].URL, nil
	}
	out, ok = p.ghOK("pr", "create", "--base", p.baseBranch, "--head", branch, "--title", p.title(), "--body", p.body())
	if !ok {
		return "", "", errors.New("creating the pull request with gh failed")
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return "", "", errors.New("gh pr create printed no pull request URL")
	}
	url = lines[len(lines)-1]
	number = url[strings.LastIndex(url, "/")+1:]
	return number, url, nil
}

func (p *publisher) body() string {
	return "Reconciles the repository's installed lotan agent assets with the payload of lotan " + p.version +
		".\n\nOpened by `lotan update`; the primary checkout was not modified."
}

// ghOK runs gh unchecked from the primary checkout.
func (p *publisher) ghOK(args ...string) (string, bool) {
	res, err := p.r.Run(append([]string{"gh"}, args...), process.Options{Cwd: p.root, NoCheck: true})
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(res.Stdout), res.OK()
}

// keepLocal points the local branch at the temporary worktree's commit and
// says how to publish it by hand. A branch checked out in some worktree (or
// worktrees that cannot be listed) is left alone (moving it would dirty that
// worktree); res.Branch is then cleared, since nothing was kept.
func (p *publisher) keepLocal(dir string, res *PublishResult, why string) {
	res.Fallback = FallbackLocalBranch
	remote := p.remote
	if remote == "" {
		remote = "origin"
	}
	branch := res.Branch
	manual := fmt.Sprintf("git -C %s push %s %s && gh pr create --base %s --head %s --title %q",
		shellQuote(p.root), remote, branch, p.baseBranch, branch, p.title())
	ref := "refs/heads/" + branch
	wt, ok := p.gitOK(p.root, "worktree", "list", "--porcelain")
	switch {
	case !ok:
		res.Branch = ""
		res.Warning = fmt.Sprintf("%s; listing worktrees failed, so branch %s was not recorded and the asset update was not kept; rerun `lotan update --assets-only` when online", why, branch)
		return
	case strings.Contains(wt+"\n", "branch "+ref+"\n"):
		res.Branch = ""
		res.Warning = fmt.Sprintf("%s; branch %s is checked out in a worktree, so the asset update was not kept; rerun `lotan update --assets-only` when online", why, branch)
		return
	}
	if _, ok := p.gitOK(dir, "update-ref", ref, "HEAD"); !ok {
		res.Branch = ""
		res.Warning = fmt.Sprintf("%s; recording branch %s failed, so the asset update was not kept; rerun `lotan update --assets-only` when online", why, branch)
		return
	}
	res.Warning = fmt.Sprintf("%s; the asset update is committed to local branch %s (the checkout is untouched); publish it with: %s", why, res.Branch, manual)
}

// shellQuote single-quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
