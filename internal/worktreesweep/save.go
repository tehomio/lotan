package worktreesweep

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// hiddenRefPrefix is the namespace saved work lives under. It is outside
// refs/heads, refs/tags and refs/remotes, so no branch listing shows it and
// no default push or fetch refspec carries it. legacyHiddenRefPrefix is where
// a pre-Lotan sweep saved work: never written, but listed, kept while in use
// and expired exactly like the current namespace.
const (
	hiddenRefPrefix       = "refs/lotan/reaped/"
	legacyHiddenRefPrefix = "refs/shachar/reaped/"
)

// sweepIdentity is the git author and committer of a save commit.
const sweepIdentity = "lotan-sweep"

// saveCommitMessage is the message of the commit saveWork makes from a
// tree's uncommitted work.
const saveCommitMessage = "lotan sweep: save uncommitted work"

// savedAgainMessage is the reflog message of a save that found the hidden
// ref already holding the tree's work.
const savedAgainMessage = "lotan sweep: saved again"

// hiddenRefFor names the hidden ref a tree's work is saved under: the
// branch's own name below hiddenRefPrefix, or, for a detached tree (empty
// branch), "detached/" plus the base name of the tree's directory.
func hiddenRefFor(branch, treeDir string) string {
	if branch == "" {
		return hiddenRefPrefix + "detached/" + filepath.Base(treeDir)
	}
	return hiddenRefPrefix + branch
}

// saveWork commits tree's uncommitted work (tracked changes and untracked
// files; gitignored files stay out because `git add` honors .gitignore) and
// points ref, in repo, at the tree's resulting HEAD. It returns that commit.
//
// The steps run in an order that makes a conflict change nothing:
//
//  1. Read ref. When it exists and its commit is neither the tree's HEAD nor
//     an ancestor of it, the ref holds other work: fail before anything is
//     staged.
//  2. `git add -A` in tree and, when that staged anything, commit it on the
//     tree's branch (or detached HEAD) under the lotan-sweep identity,
//     with hooks and commit signing skipped.
//  3. Publish with a compare-and-swap against the value read in step 1 (the
//     zero id when the ref did not exist), creating the ref's reflog.
//
// A failure in step 1 changes nothing. A failure after step 2's commit
// leaves that commit on the tree's branch, which is still recoverable from
// there; the tree and branch are otherwise untouched.
//
// Re-saving work the ref already holds makes no commit but still restarts
// the ref's age, which retention reads from its newest reflog entry. git
// writes no reflog entry for an update whose old and new values are equal
// (`update-ref <ref> <hash> <hash>` succeeds silently and logs nothing), so
// the ref is deleted guarded on hash and created again from the zero id
// with the message "lotan sweep: saved again". Between those two writes
// the ref is briefly absent, which loses nothing: the work is on the tree's
// HEAD, which this function has just read and the sweep removes only after
// saveWork returns. A concurrent writer that creates the ref in that window
// makes the create fail, and the error is returned.
//
// Every command runs through runner against the local repository; nothing
// here pushes, fetches or touches a remote.
func saveWork(runner process.Runner, repo, tree, ref string) (string, error) {
	old, exists, err := readSaveTarget(runner, repo, tree, ref)
	if err != nil {
		return "", err
	}

	hash, err := commitWork(runner, tree)
	if err != nil {
		return "", err
	}

	if exists && old == hash {
		return hash, restartRefAge(runner, repo, ref, hash)
	}

	if !exists {
		old = zeroID(hash)
	}
	if err := gitCheck(runner, "git", "-C", repo, "update-ref", "--create-reflog", ref, hash, old); err != nil {
		return "", fmt.Errorf("worktreesweep: publishing %s: %w", ref, err)
	}
	return hash, nil
}

// readSaveTarget reads ref in repo and confirms it may take tree's work: a
// ref that does not exist, or whose commit is tree's HEAD or an ancestor of
// it, is returned as (commit, exists, nil); a ref holding other work is an
// error.
func readSaveTarget(runner process.Runner, repo, tree, ref string) (string, bool, error) {
	old, exists, err := readRef(runner, repo, ref)
	if err != nil || !exists {
		return "", false, err
	}
	ancestor, err := isAncestor(runner, tree, old)
	if err != nil {
		return "", false, err
	}
	if !ancestor {
		return "", false, fmt.Errorf("worktreesweep: hidden ref %s already holds other work (%s is not an ancestor of %s's HEAD)", ref, old, tree)
	}
	return old, true, nil
}

// restartRefAge rewrites ref, which already points at hash, so its newest
// reflog entry is now: it deletes the ref guarded on hash and creates it
// again from the zero id with savedAgainMessage (see saveWork for why).
func restartRefAge(runner process.Runner, repo, ref, hash string) error {
	if err := gitCheck(runner, "git", "-C", repo, "update-ref", "-d", ref, hash); err != nil {
		return fmt.Errorf("worktreesweep: restarting the age of %s: %w", ref, err)
	}
	if err := gitCheck(runner, "git", "-C", repo, "update-ref", "--create-reflog", "-m", savedAgainMessage, ref, hash, zeroID(hash)); err != nil {
		return fmt.Errorf("worktreesweep: restarting the age of %s: %w", ref, err)
	}
	return nil
}

// readRef resolves ref in repo. A ref that does not exist is (_, false, nil);
// any other failure is an error.
func readRef(runner process.Runner, repo, ref string) (string, bool, error) {
	result, err := runner.Run([]string{"git", "-C", repo, "rev-parse", "--verify", "-q", ref}, process.Options{NoCheck: true})
	if err != nil {
		return "", false, fmt.Errorf("worktreesweep: reading %s: %w", ref, err)
	}
	hash := strings.TrimSpace(result.Stdout)
	switch {
	case result.OK() && hash != "":
		return hash, true, nil
	case result.ReturnCode == 1 && hash == "":
		return "", false, nil
	default:
		return "", false, fmt.Errorf("worktreesweep: reading %s: %s", ref, result.Describe())
	}
}

// isAncestor reports whether commit is tree's HEAD or one of its ancestors.
func isAncestor(runner process.Runner, tree, commit string) (bool, error) {
	result, err := runner.Run([]string{"git", "-C", tree, "merge-base", "--is-ancestor", commit, "HEAD"}, process.Options{NoCheck: true})
	if err != nil {
		return false, fmt.Errorf("worktreesweep: comparing %s with %s's HEAD: %w", commit, tree, err)
	}
	switch result.ReturnCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, fmt.Errorf("worktreesweep: comparing %s with %s's HEAD: %s", commit, tree, result.Describe())
	}
}

// commitWork stages everything in tree and commits it when anything was
// staged, then returns tree's HEAD.
func commitWork(runner process.Runner, tree string) (string, error) {
	if err := gitCheck(runner, "git", "-C", tree, "add", "-A"); err != nil {
		return "", fmt.Errorf("worktreesweep: staging %s: %w", tree, err)
	}
	result, err := runner.Run([]string{"git", "-C", tree, "diff", "--cached", "--quiet"}, process.Options{NoCheck: true})
	if err != nil {
		return "", fmt.Errorf("worktreesweep: reading %s's staged changes: %w", tree, err)
	}
	switch result.ReturnCode {
	case 0:
		// Nothing staged: the tree's work is already its HEAD.
	case 1:
		if err := gitCheck(runner,
			"git", "-C", tree,
			"-c", "user.name="+sweepIdentity,
			"-c", "user.email="+sweepIdentity+"@localhost",
			"-c", "commit.gpgsign=false",
			"commit", "--no-verify", "-m", saveCommitMessage,
		); err != nil {
			return "", fmt.Errorf("worktreesweep: committing %s's work: %w", tree, err)
		}
	default:
		return "", fmt.Errorf("worktreesweep: reading %s's staged changes: %s", tree, result.Describe())
	}
	head, err := runner.Run([]string{"git", "-C", tree, "rev-parse", "HEAD"}, process.Options{})
	if err != nil {
		return "", fmt.Errorf("worktreesweep: reading %s's HEAD: %w", tree, err)
	}
	hash := strings.TrimSpace(head.Stdout)
	if hash == "" {
		return "", fmt.Errorf("worktreesweep: reading %s's HEAD: git printed no commit", tree)
	}
	return hash, nil
}

// hiddenRef is one ref under hiddenRefPrefix or legacyHiddenRefPrefix. Created is when its work was
// last saved: the time of its newest reflog entry, or its tip's committer
// date when it has no reflog.
type hiddenRef struct {
	Name, Hash string
	Created    time.Time
}

// listHiddenRefs lists every ref under hiddenRefPrefix and
// legacyHiddenRefPrefix in repo, in refname order. Any git failure, or output it cannot parse, is an error: a caller
// deleting refs by age must not act on a partial or misread list.
func listHiddenRefs(runner process.Runner, repo string) ([]hiddenRef, error) {
	result, err := runner.Run([]string{
		"git", "-C", repo, "for-each-ref",
		"--format=%(refname) %(objectname) %(committerdate:unix)",
		hiddenRefPrefix, legacyHiddenRefPrefix,
	}, process.Options{})
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: listing %s: %w", hiddenRefPrefix, err)
	}
	var refs []hiddenRef
	for line := range strings.Lines(result.Stdout) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("worktreesweep: listing %s: unexpected line %q", hiddenRefPrefix, line)
		}
		committed, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("worktreesweep: listing %s: committer date of %s: %w", hiddenRefPrefix, fields[0], err)
		}
		created, ok, err := newestReflogTime(runner, repo, fields[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			created = time.Unix(committed, 0)
		}
		refs = append(refs, hiddenRef{Name: fields[0], Hash: fields[1], Created: created})
	}
	return refs, nil
}

// newestReflogTime reads the time of ref's newest reflog entry. A ref with
// no reflog is (_, false, nil).
func newestReflogTime(runner process.Runner, repo, ref string) (time.Time, bool, error) {
	result, err := runner.Run([]string{"git", "-C", repo, "reflog", "show", "--date=unix", "-n", "1", "--format=%gd", ref, "--"}, process.Options{})
	if err != nil {
		return time.Time{}, false, fmt.Errorf("worktreesweep: reading the reflog of %s: %w", ref, err)
	}
	selector := strings.TrimSpace(result.Stdout)
	if selector == "" {
		return time.Time{}, false, nil
	}
	// With --date=unix, %gd renders the entry as "<ref>@{<unix seconds>}".
	open := strings.LastIndex(selector, "@{")
	if open < 0 || !strings.HasSuffix(selector, "}") {
		return time.Time{}, false, fmt.Errorf("worktreesweep: reading the reflog of %s: unexpected entry %q", ref, selector)
	}
	secs, err := strconv.ParseInt(selector[open+2:len(selector)-1], 10, 64)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("worktreesweep: reading the reflog of %s: unexpected entry %q: %w", ref, selector, err)
	}
	return time.Unix(secs, 0), true, nil
}

// deleteHiddenRef deletes name from repo only while it still points at hash,
// so work saved again after the caller read the ref is never dropped. A ref
// that is already gone counts as deleted.
func deleteHiddenRef(runner process.Runner, repo, name, hash string) error {
	result, err := runner.Run([]string{"git", "-C", repo, "update-ref", "-d", name, hash}, process.Options{NoCheck: true})
	if err != nil {
		return fmt.Errorf("worktreesweep: deleting %s: %w", name, err)
	}
	if result.OK() {
		return nil
	}
	if _, exists, readErr := readRef(runner, repo, name); readErr == nil && !exists {
		return nil
	}
	return fmt.Errorf("worktreesweep: deleting %s: %s", name, result.Describe())
}

// gitCheck runs argv and returns an error unless it exits zero.
func gitCheck(runner process.Runner, argv ...string) error {
	_, err := runner.Run(argv, process.Options{})
	return err
}

// zeroID is git's all-zero object id in the same hash format as hash (40
// hex digits for SHA-1, 64 for SHA-256): the "must not exist yet" old value
// of a compare-and-swap update-ref.
func zeroID(hash string) string {
	return strings.Repeat("0", len(hash))
}
