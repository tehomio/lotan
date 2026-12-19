// Primary checkout refresh: keep the base ref's local branch up to date in
// the repository the scheduler itself runs from, by ref-only fast-forward,
// --ff-only, or a clean 3-way merge — and hand anything else to the caller as
// NeedsMainSync.
//
// The blank line below keeps this header out of package-doc position:
// refresh.go owns this package's doc comment.

package refresh

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// runtimeNoise is the untracked runtime state a primary checkout always
// carries (the beads database, Pi's session state). It never blocks a merge.
var runtimeNoise = []string{".beads", ".pi"}

// refreshPrimary moves the primary checkout's base branch toward the base ref.
func refreshPrimary(cfg config.Config, t Target, r process.Runner) Outcome {
	base := cfg.Worktree.BaseRef
	if marker := inProgress(t, r); marker != "" {
		return Outcome{Target: t, Action: Skipped, Detail: "a " + marker + " is in progress"}
	}
	branch := currentBranch(t, r)
	expected := BranchOf(base)
	switch branch {
	case "":
		return Outcome{Target: t, Action: Skipped, Detail: "a detached HEAD"}
	case expected:
		return mergePrimary(t, r, base, expected)
	default:
		return fastForwardRef(t, r, base, branch, expected)
	}
}

// fastForwardRef advances refs/heads/<expected> to the base ref without
// touching the working tree or the branch that is checked out.
func fastForwardRef(t Target, r process.Runner, base, branch, expected string) Outcome {
	ref := "refs/heads/" + expected
	local := revParse(t, r, ref)
	if local == "" {
		return Outcome{Target: t, Action: Skipped, Detail: "on " + branch + ", and no local " + expected + " to fast-forward"}
	}
	if elsewhere, ok := checkedOutElsewhere(t, r, ref); !ok || elsewhere != "" {
		return Outcome{Target: t, Action: Skipped, Detail: "on " + branch + ", and " + expected + " is checked out in another worktree"}
	}
	baseSHA := revParse(t, r, base+"^{commit}")
	if baseSHA == "" {
		return Outcome{Target: t, Action: Failed, Detail: "could not compare against " + base}
	}
	if local == baseSHA {
		return Outcome{Target: t, Action: Current}
	}
	if !gitCmd(t, r, "merge-base", "--is-ancestor", local, baseSHA).OK() {
		// Local commits on a branch with no working tree to merge in: a
		// human's standing choice, not a fault.
		return Outcome{Target: t, Action: Skipped, Detail: "on " + branch + ", and " + expected + " has local commits " + base + " does not carry"}
	}
	n, ok := countRevs(t, r, local+".."+baseSHA)
	if !ok {
		return Outcome{Target: t, Action: Failed, Detail: "could not compare against " + base}
	}
	res := gitCmd(t, r, "update-ref", "-m", "lotan refresh: fast-forward "+expected+" to "+base, ref, baseSHA, local)
	if !res.OK() {
		return Outcome{Target: t, Action: Failed, Detail: res.Describe(), JournalDetail: res.JournalText(), Commits: n}
	}
	return Outcome{
		Target:  t,
		Action:  Synced,
		Detail:  fmt.Sprintf("fast-forwarded %s ref onto %s (%d %s)", expected, base, n, plural(n, "commit", "commits")),
		Commits: n,
		Head:    baseSHA,
		HeadSHA: local,
		BaseSHA: baseSHA,
	}
}

// checkedOutElsewhere names the linked worktree that has ref checked out, or
// "" when none does. ok is false when git could not list worktrees.
func checkedOutElsewhere(t Target, r process.Runner, ref string) (string, bool) {
	res := gitCmd(t, r, "worktree", "list", "--porcelain")
	if !res.OK() {
		return "", false
	}
	path := ""
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			path = p
		}
		if b, ok := strings.CutPrefix(line, "branch "); ok && b == ref {
			return path, true
		}
	}
	return "", true
}

// mergePrimary brings the checked-out base branch up to the base ref:
// --ff-only when it can, a clean 3-way merge when it has diverged, and
// NeedsMainSync when tracked dirty files or a conflict stand in the way.
func mergePrimary(t Target, r process.Runner, base, expected string) Outcome {
	headSHA := revParse(t, r, "HEAD")
	baseSHA := revParse(t, r, base+"^{commit}")
	if headSHA == "" || baseSHA == "" {
		return Outcome{Target: t, Action: Failed, Detail: "could not compare against " + base}
	}
	behind, ok := countRevs(t, r, "HEAD.."+baseSHA)
	if !ok {
		return Outcome{Target: t, Action: Failed, Detail: "could not compare against " + base}
	}
	if behind == 0 {
		return Outcome{Target: t, Action: Current}
	}
	needs := func(detail string) Outcome {
		return Outcome{Target: t, Action: NeedsMainSync, Detail: detail, Commits: behind, HeadSHA: headSHA, BaseSHA: baseSHA}
	}
	dirty, ok := blockingDirty(t, r)
	if !ok {
		return Outcome{Target: t, Action: Failed, Detail: "could not read the working tree's status", Commits: behind}
	}
	if dirty {
		return needs("tracked dirty files blocking merge")
	}

	noun := plural(behind, "commit", "commits")
	if gitCmd(t, r, "merge-base", "--is-ancestor", "HEAD", baseSHA).OK() {
		res := gitCmd(t, r, "merge", "--ff-only", "--quiet", baseSHA)
		if !res.OK() {
			return needs("fast-forward blocked by working tree")
		}
		return moved(t, r, headSHA, baseSHA, behind, res,
			fmt.Sprintf("fast-forwarded onto %s (%d %s)", base, behind, noun))
	}

	argv := append(identityArgs(t, r), "merge", "--no-edit", "--quiet", "-m", "Merge "+base+" into "+expected, baseSHA)
	res := gitCmd(t, r, argv...)
	if !res.OK() {
		if inProgress(t, r) == "MERGE_HEAD" {
			if abort := gitCmd(t, r, "merge", "--abort"); !abort.OK() {
				const left = "), so the primary checkout is left mid-merge: go and look at it"
				return Outcome{
					Target:        t,
					Action:        Failed,
					Detail:        res.Describe() + " — AND the abort failed (" + abort.Describe() + left,
					JournalDetail: res.JournalText() + " — AND the abort failed (" + abort.JournalText() + left,
					Commits:       behind,
					HeadSHA:       headSHA,
					BaseSHA:       baseSHA,
				}
			}
		}
		return needs("merge conflicts with " + base)
	}
	return moved(t, r, headSHA, baseSHA, behind, res,
		fmt.Sprintf("merged %s into %s (%d %s)", base, expected, behind, noun))
}

// moved is the Synced outcome for a merge that exited 0 — but only once HEAD
// is seen to have moved. A zero exit is not proof (tevel-lb017): a write git
// declined to make leaves HEAD where it was, and claiming a move then would
// repeat every interval.
func moved(t Target, r process.Runner, before, baseSHA string, behind int, res process.CommandResult, detail string) Outcome {
	after := head(t, r)
	if after == "" || after == before {
		const unmoved = " — but HEAD did not move, so nothing was merged"
		return Outcome{
			Target:        t,
			Action:        Failed,
			Detail:        res.Describe() + unmoved,
			JournalDetail: res.JournalText() + unmoved,
			Commits:       behind,
		}
	}
	return Outcome{Target: t, Action: Synced, Detail: detail, Commits: behind, Head: after, HeadSHA: before, BaseSHA: baseSHA}
}

// blockingDirty reports whether the primary checkout has any tracked change,
// staged or not, or any untracked file outside the runtime noise under .beads/
// and .pi/. The second result is false when git could not read the status,
// which the caller reports as Failed rather than as a main-sync need.
func blockingDirty(t Target, r process.Runner) (dirty, ok bool) {
	status := gitCmd(t, r, "status", "--porcelain", "-z", "--untracked-files=all")
	if !status.OK() {
		return false, false
	}
	fields := splitZ(status.Stdout)
	for i := 0; i < len(fields); i++ {
		row := fields[i]
		if len(row) < 4 {
			continue
		}
		if row[0] == 'R' || row[0] == 'C' {
			return true, true
		}
		if row[:2] == "??" && isRuntimeNoise(row[3:]) {
			continue
		}
		return true, true
	}
	return false, true
}

// isRuntimeNoise reports whether path lies under one of runtimeNoise.
func isRuntimeNoise(path string) bool {
	path = strings.TrimSuffix(path, "/")
	for _, dir := range runtimeNoise {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}
