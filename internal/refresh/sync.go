// Worker targeted skill sync: an append-only commit on the worker branch that
// carries the base ref's version of exactly the watched paths that changed
// there and that the worker has not touched.
//
// The blank line below keeps this header out of package-doc position:
// refresh.go owns this package's doc comment.

package refresh

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/process"
)

// SyncTrailer is the trailer every targeted sync commit carries. Commits
// bearing it are not counted as the worker's own edits, so a watched file
// synced once is synced again when the base ref changes it a second time.
const SyncTrailer = "Lotan-Sync: targeted-refresh"

const (
	syncTrailerKey   = "Lotan-Sync"
	syncTrailerValue = "targeted-refresh"
)

// EffectivePaths is the pathspec a worker sync is scoped to: the configured
// [refresh] paths, plus the repository extension points .agents/overlay and
// .agents/lifecycle.toml whenever the core suite (.lotan, or its legacy
// .shachar spelling) is watched. Deliberately narrower custom path lists are
// kept as written.
func EffectivePaths(paths []string) []string {
	out := slices.Clone(paths)
	if slices.ContainsFunc(paths, func(p string) bool {
		return p == ".lotan" || p == ".lotan/" || p == ".shachar" || p == ".shachar/"
	}) {
		for _, p := range []string{overlay.RootPath, ".agents/lifecycle.toml"} {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// syncPlan is what a worker sync would do, before any refusal is applied.
type syncPlan struct {
	oldHead, baseSHA, mergeBase string
	// status is the base ref's side of every watched path that differs
	// between HEAD and the base ref: A, M, T, or D (deleted on the base ref).
	status  map[string]string
	pending []string
	commits int
}

// syncWorker brings a worker checkout's watched paths up to the base ref by
// an append-only sync commit. See the package doc comment for the contract.
func syncWorker(cfg config.Config, t Target, r process.Runner) Outcome {
	base := cfg.Worktree.BaseRef
	paths := EffectivePaths(cfg.Refresh.Paths)
	if len(paths) == 0 {
		// A bare "--" would diff the whole repository.
		return Outcome{Target: t, Action: Current}
	}

	plan, fail := planSync(t, r, base, paths)
	if fail != "" {
		return Outcome{Target: t, Action: Failed, Detail: fail}
	}
	if len(plan.pending) == 0 {
		return Outcome{Target: t, Action: Current}
	}

	// The refusals run only once there is something to do, and before any
	// read of the working tree, so a held run is never even inspected.
	branch := currentBranch(t, r)
	switch {
	case branch == "":
		return Outcome{Target: t, Action: Skipped, Detail: "a detached HEAD", Commits: plan.commits}
	case t.Held:
		return Outcome{Target: t, Action: Skipped, Detail: HoldRefusal, Commits: plan.commits}
	}
	if marker := inProgress(t, r); marker != "" {
		return Outcome{Target: t, Action: Skipped, Detail: "a " + marker + " is in progress", Commits: plan.commits}
	}

	workerChanged, ok := workerChangedPaths(t, r, plan.mergeBase, paths)
	if !ok {
		return Outcome{Target: t, Action: Failed, Detail: "could not read the branch's own history since " + base, Commits: plan.commits}
	}
	dirty, ok := dirtyPaths(t, r, paths)
	if !ok {
		return Outcome{Target: t, Action: Failed, Detail: "could not read the working tree's status", Commits: plan.commits}
	}

	committed := make([]string, 0, len(workerChanged))
	for p := range workerChanged {
		committed = append(committed, p)
	}
	var updated, skipped []string
	for _, p := range plan.pending {
		// Both checks are by collision, not exact path: syncing a base-side
		// file/directory swap over a path the worker committed or left dirty
		// would overwrite that change.
		if collidesWithAny(p, committed) || collidesWithAny(p, dirty) {
			skipped = append(skipped, p)
		} else {
			updated = append(updated, p)
		}
	}
	if len(updated) == 0 {
		return Outcome{
			Target:       t,
			Action:       Skipped,
			Detail:       "watched paths modified on the branch or dirty: " + strings.Join(skipped, ", "),
			Commits:      plan.commits,
			HeadSHA:      plan.oldHead,
			BaseSHA:      plan.baseSHA,
			SkippedPaths: skipped,
		}
	}
	return commitSync(t, r, base, branch, plan, updated, skipped)
}

// planSync resolves the refs and finds the pending watched paths: changed on
// the base ref since the merge base, and still different between HEAD and the
// base ref. A non-empty second result is the reason git could not answer.
func planSync(t Target, r process.Runner, base string, paths []string) (syncPlan, string) {
	plan := syncPlan{
		oldHead: revParse(t, r, "HEAD"),
		baseSHA: revParse(t, r, base+"^{commit}"),
	}
	mb := gitCmd(t, r, "merge-base", "HEAD", base)
	plan.mergeBase = strings.TrimSpace(mb.Stdout)
	if plan.oldHead == "" || plan.baseSHA == "" || !mb.OK() || plan.mergeBase == "" {
		return plan, "could not compare against " + base
	}

	changed := gitCmd(t, r, append([]string{"diff", "--name-only", "--no-renames", "-z", plan.mergeBase, plan.baseSHA, "--"}, paths...)...)
	if !changed.OK() {
		return plan, "could not compare against " + base
	}
	baseChanged := splitZ(changed.Stdout)
	if len(baseChanged) == 0 {
		return plan, ""
	}

	differs := gitCmd(t, r, append([]string{"diff", "--name-status", "--no-renames", "-z", "HEAD", plan.baseSHA, "--"}, paths...)...)
	if !differs.OK() {
		return plan, "could not compare against " + base
	}
	fields := splitZ(differs.Stdout)
	plan.status = make(map[string]string, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] != "" {
			plan.status[fields[i+1]] = fields[i][:1]
		}
	}
	for _, p := range baseChanged {
		if _, ok := plan.status[p]; ok {
			plan.pending = append(plan.pending, p)
		}
	}
	sort.Strings(plan.pending)
	plan.pending = slices.Compact(plan.pending)
	if len(plan.pending) > 0 {
		plan.commits, _ = countRevs(t, r, append([]string{plan.mergeBase + ".." + plan.baseSHA, "--"}, paths...)...)
	}
	return plan, ""
}

// workerChangedPaths is every watched path a commit on the branch since the
// merge base changed, EXCLUDING the scheduler's own sync commits — so a file
// synced once is not mistaken for the worker's edit the next time.
//
// Merge commits count only the paths the merge result changed against EVERY
// parent (a combined diff): a worker that merged the base ref into its branch
// has not edited the files that merge merely carried over.
func workerChangedPaths(t Target, r process.Runner, mergeBase string, paths []string) (map[string]bool, bool) {
	revs := gitCmd(t, r, append([]string{"rev-list", "--first-parent", mergeBase + "..HEAD", "--"}, paths...)...)
	if !revs.OK() {
		return nil, false
	}
	changed := map[string]bool{}
	for _, sha := range strings.Fields(revs.Stdout) {
		trailers := gitCmd(t, r, "log", "-1", "--format=%(trailers:key="+syncTrailerKey+",valueonly)", sha)
		if !trailers.OK() {
			return nil, false
		}
		if slices.Contains(strings.Fields(trailers.Stdout), syncTrailerValue) {
			continue
		}
		touched := gitCmd(t, r, append([]string{"diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-c", "-z", sha, "--"}, paths...)...)
		if !touched.OK() {
			return nil, false
		}
		for _, p := range splitZ(touched.Stdout) {
			changed[p] = true
		}
	}
	return changed, true
}

// dirtyPaths is every watched path with a staged, unstaged or untracked
// change, including both sides of a rename. Gitignored files do not count.
func dirtyPaths(t Target, r process.Runner, paths []string) ([]string, bool) {
	status := gitCmd(t, r, append([]string{"status", "--porcelain", "-z", "--untracked-files=all", "--"}, paths...)...)
	if !status.OK() {
		return nil, false
	}
	var dirty []string
	fields := splitZ(status.Stdout)
	for i := 0; i < len(fields); i++ {
		row := fields[i]
		if len(row) < 4 {
			continue
		}
		dirty = append(dirty, row[3:])
		if row[0] == 'R' || row[0] == 'C' {
			// The original path follows as its own NUL-terminated field.
			if i+1 < len(fields) {
				i++
				dirty = append(dirty, fields[i])
			}
		}
	}
	return dirty, true
}

// collidesWithAny reports whether p is one of dirty, or an ancestor or
// descendant of one — a file/directory swap over such a path would clobber it.
func collidesWithAny(p string, dirty []string) bool {
	for _, d := range dirty {
		d = strings.TrimSuffix(d, "/")
		if d == p || strings.HasPrefix(p, d+"/") || strings.HasPrefix(d, p+"/") {
			return true
		}
	}
	return false
}

// commitSync builds the sync commit in an isolated index, advances the branch
// by compare-and-swap, and then writes only the updated paths into the
// worktree's own index and working tree.
func commitSync(t Target, r process.Runner, base, branch string, plan syncPlan, updated, skipped []string) Outcome {
	fail := func(detail, journal string) Outcome {
		return Outcome{Target: t, Action: Failed, Detail: detail, JournalDetail: journal, Commits: plan.commits}
	}
	var removed, written []string
	for _, p := range updated {
		if plan.status[p] == "D" {
			removed = append(removed, p)
		} else {
			written = append(written, p)
		}
	}

	tree, failure := buildSyncTree(t, r, plan, removed, written)
	if failure != nil {
		return fail("could not build the sync tree: "+failure.Describe(), "could not build the sync tree: "+failure.JournalText())
	}
	if oldTree := revParse(t, r, plan.oldHead+"^{tree}"); tree == oldTree {
		return Outcome{Target: t, Action: Current}
	}

	var msg strings.Builder
	fmt.Fprintf(&msg, "chore(lotan): sync agent files from %s (%s)\n\nSynced paths:\n", base, shortSHA(plan.baseSHA))
	for _, p := range updated {
		msg.WriteString("- " + p + "\n")
	}
	msg.WriteString("\n" + SyncTrailer + "\n")
	argv := append(identityArgs(t, r), "commit-tree", tree, "-p", plan.oldHead, "-m", msg.String())
	made := gitCmd(t, r, argv...)
	commit := strings.TrimSpace(made.Stdout)
	if !made.OK() || commit == "" {
		return fail("could not create the sync commit: "+made.Describe(), "could not create the sync commit: "+made.JournalText())
	}

	ref := "refs/heads/" + branch
	cas := gitCmd(t, r, "update-ref", "-m", "lotan refresh: sync agent files from "+base, ref, commit, plan.oldHead)
	if !cas.OK() {
		// Almost always the agent committing in the same instant: nothing in
		// the worktree has been touched, and the next interval retries.
		return fail("the branch moved while syncing; retrying next interval: "+cas.Describe(),
			"the branch moved while syncing; retrying next interval: "+cas.JournalText())
	}

	if failure := checkoutSynced(t, r, commit, removed, written); failure != nil {
		return rollbackSync(t, r, plan, ref, commit, removed, failure)
	}

	detail := fmt.Sprintf("synced %d agent %s from %s (%s)", len(updated), plural(len(updated), "file", "files"), base, shortSHA(plan.baseSHA))
	if len(skipped) > 0 {
		detail += "; skipped " + strings.Join(skipped, ", ")
	}
	return Outcome{
		Target:       t,
		Action:       Synced,
		Detail:       detail,
		Commits:      plan.commits,
		Head:         commit,
		HeadSHA:      plan.oldHead,
		BaseSHA:      plan.baseSHA,
		UpdatedPaths: updated,
		SkippedPaths: skipped,
	}
}

// buildSyncTree seeds a fresh temporary index from HEAD, applies the base
// ref's version of each updated path, and writes the tree. The worktree's own
// index is never opened, so nothing the agent staged can be swept in.
func buildSyncTree(t Target, r process.Runner, plan syncPlan, removed, written []string) (string, *process.CommandResult) {
	dir, err := os.MkdirTemp("", "lotan-sync-index-*")
	if err != nil {
		return "", &process.CommandResult{ReturnCode: 1, Stderr: err.Error()}
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// The path must not exist yet, so git starts from an empty index.
	env := isolatedIndexEnv(filepath.Join(dir, "index"))

	if res := gitEnv(t, r, env, "read-tree", plan.oldHead); !res.OK() {
		return "", &res
	}
	if len(removed) > 0 {
		if res := gitEnv(t, r, env, append([]string{"update-index", "--force-remove", "--"}, removed...)...); !res.OK() {
			return "", &res
		}
	}
	if len(written) > 0 {
		listed := gitCmd(t, r, append([]string{"--literal-pathspecs", "ls-tree", "-z", plan.baseSHA, "--"}, written...)...)
		if !listed.OK() {
			return "", &listed
		}
		// No --replace: removals already ran, so a legitimate file/directory
		// swap has no collision left, and an unexpected one fails closed
		// instead of silently dropping an index entry.
		args := []string{"update-index", "--add"}
		for _, entry := range splitZ(listed.Stdout) {
			meta, path, ok := strings.Cut(entry, "\t")
			parts := strings.Fields(meta)
			if !ok || len(parts) != 3 {
				return "", &process.CommandResult{Argv: listed.Argv, ReturnCode: 1, Stderr: "unreadable ls-tree entry " + entry}
			}
			args = append(args, "--cacheinfo", parts[0]+","+parts[2]+","+path)
		}
		if res := gitEnv(t, r, env, args...); !res.OK() {
			return "", &res
		}
	}
	res := gitEnv(t, r, env, "write-tree")
	tree := strings.TrimSpace(res.Stdout)
	if !res.OK() || tree == "" {
		return "", &res
	}
	return tree, nil
}

// isolatedIndexEnv is the explicit, minimal environment the temporary-index
// plumbing runs under. process.Options.Env REPLACES the child environment,
// and the whole parent environment must never be copied into one (see
// internal/process/options_env_guard_test.go), so only what git needs to find
// itself and its configuration is carried over by name.
func isolatedIndexEnv(index string) map[string]string {
	env := map[string]string{"GIT_INDEX_FILE": index}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		if v := os.Getenv(key); v != "" {
			env[key] = v
		}
	}
	return env
}

// gitEnv is gitCmd with an explicit environment.
func gitEnv(t Target, r process.Runner, env map[string]string, args ...string) process.CommandResult {
	argv := append([]string{GitBin, "-C", t.Path}, args...)
	result, err := r.Run(argv, process.Options{NoCheck: true, Env: env})
	if err != nil {
		return process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: err.Error()}
	}
	return result
}

// checkoutSynced writes only the synced paths into the worktree's index and
// working tree, deletions first so a file replaced by a directory (or the
// reverse) does not collide. Unrelated staged, modified and untracked files
// are untouched.
func checkoutSynced(t Target, r process.Runner, commit string, removed, written []string) *process.CommandResult {
	if len(removed) > 0 {
		if res := gitCmd(t, r, append([]string{"--literal-pathspecs", "rm", "--ignore-unmatch", "-f", "--quiet", "--"}, removed...)...); !res.OK() {
			return &res
		}
	}
	if len(written) > 0 {
		if res := gitCmd(t, r, append([]string{"--literal-pathspecs", "checkout", commit, "--"}, written...)...); !res.OK() {
			return &res
		}
	}
	return nil
}

// rollbackSync puts the branch back after the worktree could not be updated
// (typically the agent holding index.lock), so the agent does not see the
// sync commit's changes as staged reversals. Reported Failed and retried.
func rollbackSync(t Target, r process.Runner, plan syncPlan, ref, commit string, removed []string, failure *process.CommandResult) Outcome {
	const what = "could not write the synced files into the worktree: "
	back := gitCmd(t, r, "update-ref", "-m", "lotan refresh: roll back sync", ref, plan.oldHead, commit)
	if back.OK() && len(removed) > 0 {
		// A deletion that already landed is restored from the old HEAD.
		_ = gitCmd(t, r, append([]string{"--literal-pathspecs", "checkout", plan.oldHead, "--"}, removed...)...)
	}
	detail, journal := what+failure.Describe(), what+failure.JournalText()
	if back.OK() {
		detail += "; the sync commit was rolled back"
		journal += "; the sync commit was rolled back"
	} else {
		left := "; AND the roll back failed (" + back.Describe() + "), so the branch carries sync commit " + commit + " the worktree does not: go and look at it"
		detail += left
		journal += "; AND the roll back failed (" + back.JournalText() + "), so the branch carries sync commit " + commit + " the worktree does not: go and look at it"
	}
	return Outcome{Target: t, Action: Failed, Detail: detail, JournalDetail: journal, Commits: plan.commits}
}
