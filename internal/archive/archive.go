// Package archive archives a finished run.
//
// Archiving happens *after* the journal's final run.archived event is written,
// and the directory is then moved wholesale, so the archived copy contains its
// own completion record. The live runs/ directory is left with nothing for that
// bead, which is exactly what makes the bead eligible to be picked up again if
// it ever reopens.
package archive

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ArchiveResult records where a run was archived and whether the directory was
// actually there to move.
//
// Moved is FALSE, with no error, when the run directory is already gone. That
// is not a failure: the archive step is re-runnable, and a run whose directory
// vanished (a manual cleanup, an earlier archive that got interrupted after the
// rename) has nothing left to move. Path is still filled in, because the caller
// wants the name it *would* have used — see Plan.
type ArchiveResult struct {
	RunID string
	Path  string
	Moved bool
}

// ArchiveName is the archive directory name for a run archived at when:
// "<runID>-<YYYYMMDDTHHMMSSZ>".
//
// THE TRAILING "Z" IS A LITERAL, AND when IS FORMATTED AS GIVEN. Go's zone
// verbs are "Z0700" and "Z07:00", so a bare "Z" with no digits after it matches
// no verb and passes through as a literal; Format renders when's own fields.
//
// CONSEQUENCE, AND THE REASON THIS COMMENT IS LONG: do NOT "tidy this up" by
// calling when.UTC() first. A time at 12:30 in UTC-05:00 formats as
// "20260728T123000Z" as given, while when.UTC().Format(...) yields
// "20260728T173000Z". The conversion would rename every archive produced by a
// caller holding a non-UTC clock, and because ArchiveName is what Plan predicts
// and Move uses, both halves would move together and no round-trip test would
// notice. No test pins this, which is why this comment has to.
//
// runID IS NOT NORMALIZED — no strip, no lower, no slug. It is interpolated
// verbatim, so anything the journal calls a run is spelled into the directory
// name exactly as given. Nothing here decides a whitespace predicate, which is
// deliberate: this is one fewer site where a trim could make the archive name
// differ from the run's own id.
func ArchiveName(runID string, when time.Time) string {
	return runID + "-" + when.Format(archiveStampLayout)
}

// archiveStampLayout is ArchiveName's timestamp, the trailing Z a literal.
const archiveStampLayout = "20060102T150405Z"

// IsArchiveOf reports whether name is a directory name ArchiveName or Plan
// would produce for runID: runID, "-", the timestamp, and optionally Plan's
// "-<n>" collision suffix. A longer run id that merely starts with runID
// ("a-b" against "a") does not match, because what follows the dash must be
// the timestamp.
func IsArchiveOf(name, runID string) bool {
	rest, ok := strings.CutPrefix(name, runID+"-")
	if !ok || len(rest) < len(archiveStampLayout) {
		return false
	}
	if _, err := time.Parse(archiveStampLayout, rest[:len(archiveStampLayout)]); err != nil {
		return false
	}
	suffix := rest[len(archiveStampLayout):]
	if suffix == "" {
		return true
	}
	digits, ok := strings.CutPrefix(suffix, "-")
	_, err := strconv.ParseUint(digits, 10, 64)
	return ok && err == nil
}

// ListArchives lists matching archive names in ascending order.
func ListArchives(archiveRoot, runID string) ([]string, error) {
	entries, err := os.ReadDir(archiveRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if IsArchiveOf(e.Name(), runID) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// Plan reports where a run archived at when would land — never over a prior
// one.
//
// Split out of Move because a caller can need the name *before* the directory
// is gone: the dead-worker release writes the path into a `bd` note, and that
// note has to reach the bead before the journal it points at stops being
// reachable any other way. The collision suffix is resolved here
// for the same reason — a caller that predicted the unsuffixed name would print
// a path the move never used.
//
// THE FIRST COLLISION SUFFIX IS "-2", NOT "-1". The unsuffixed name is
// conceptually number 1 and the first alternative is 2. A loop that started
// numbering at 1 would also never clobber anything, which is why the tests
// assert the "-2" literally rather than merely counting directories.
//
// PLAN RETURNS AN ERROR because a stat failure other than "does not exist"
// (permission denied, say) is reported rather than silently read as "absent",
// which would hand the caller a target it never checked. See pathExists.
func Plan(archiveRoot, runID string, when time.Time) (string, error) {
	name := ArchiveName(runID, when)
	target := joinPath(archiveRoot, name)
	suffix := 1
	for {
		present, err := pathExists(target)
		if err != nil {
			return "", fmt.Errorf("archive plan %s: %w", target, err)
		}
		if !present {
			return target, nil
		}
		suffix++
		target = joinPath(archiveRoot, fmt.Sprintf("%s-%d", name, suffix))
	}
}

// Move moves a run directory into the archive, never overwriting a prior one.
//
// The order of the steps is load-bearing: the archive root is created FIRST,
// because Plan stats paths inside it, and a Plan run against a missing root
// would answer from a directory that does not exist yet.
func Move(runDir, archiveRoot, runID string, when time.Time) (ArchiveResult, error) {
	// Clean both once: joinPath cleans, so an uncleaned ".." across a symlink
	// would otherwise make the kernel-resolved MkdirAll and the lexically
	// joined target name different directories.
	runDir = filepath.Clean(runDir)
	archiveRoot = filepath.Clean(archiveRoot)
	// 0o755 matches journal.Append's own MkdirAll: it is the mode used for
	// every scheduler-owned directory.
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		return ArchiveResult{}, fmt.Errorf("archive move %s: create archive root: %w", runID, err)
	}

	target, err := Plan(archiveRoot, runID, when)
	if err != nil {
		return ArchiveResult{}, err
	}

	// The SAME existence semantics as Plan, so a non-ignored stat failure is
	// reported rather than read as absent. A broken symlink at runDir does
	// read as absent (os.Stat follows symlinks) and is therefore left where it
	// is, untouched.
	present, err := pathExists(runDir)
	if err != nil {
		return ArchiveResult{}, fmt.Errorf("archive move %s: %w", runID, err)
	}
	if !present {
		return ArchiveResult{RunID: runID, Path: target, Moved: false}, nil
	}

	if err := movePath(runDir, target); err != nil {
		return ArchiveResult{}, fmt.Errorf("archive move %s: %w", runID, err)
	}
	return ArchiveResult{RunID: runID, Path: target, Moved: true}, nil
}

// rename is os.Rename, indirected for the same reason cmd/shachar indirects its
// git invocation behind runGit: movePath's EXDEV branch is otherwise reachable
// only across a real mount boundary, so the only test that could reach it is one
// that skips when the host has no second filesystem to offer — and the source
// removal that branch ends with is this package's headline guarantee.
//
// TestMovePathCopiesAndRemovesTheSourceOnACrossDeviceRename drives the fallback
// through this variable and therefore runs everywhere, CI included. No test
// renames across a real mount boundary: that a real os.Rename reports a failed
// syscall in the same *os.LinkError-around-a-raw-Errno shape the substitute
// uses is checked by assertRenameErrorShape, with ENOENT rather than EXDEV.
// Nothing outside a test ever reassigns it.
var rename = os.Rename

// movePath renames src to dst, for the one shape this package produces: a
// target that Plan has just established does not exist.
//
// If another process creates the target between the Plan and the rename,
// os.Rename refuses with EEXIST when newname is an existing directory, where
// POSIX rename(2) would silently replace an EMPTY one. Losing the loser of
// that race is better than losing its contents.
//
// THE FALLBACK TRIGGER IS EXDEV ONLY, deliberately: it is the one error a
// copy genuinely fixes. For EACCES or EIO the copy fails too, and the caller
// would get an error from deep inside the copy rather than the rename error
// that actually described the problem.
//
// Any other rename error is returned as is. ENOENT in particular — a missing
// intermediate directory under the archive root — is refused rather than
// papered over by creating the missing directories: refusing is better than
// silently materialising an archive tree at a path nobody asked for. Reaching
// it at all takes a run id carrying a path separator, since Move has already
// MkdirAll'd the archive directory itself — and whether such a run id should
// be accepted is cmd/shachar's validateRunID's call, not a question this
// function answers.
func movePath(src, dst string) error {
	err := rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// Cross-device: rename cannot span mount points, so copy and delete.
	// Reachable only if state_dir straddles a mount,
	// which it does not in any deployment today — the branch exists because
	// the alternative (letting the rename fail) would lose a run's journal
	// outright on a machine where it does, and a journal is the only record
	// that the run happened at all.
	if err := copyTree(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

// copyTree copies a tree, reduced to what movePath's fallback needs: mode bits
// are preserved — all twelve of them, see modeBits — and a symlink is
// recreated AS a symlink rather than followed.
//
// It does NOT preserve timestamps. An archived run's mtimes are not read by
// anything — the journal carries every timestamp that matters, as its own TS
// field — and recovering an atime to pass to os.Chtimes needs a syscall-level
// stat that would be the only such reach in the package. Stated here rather
// than left as a silent gap.
func copyTree(src, dst string) error {
	// Clean first so the kernel-resolved ReadDir/MkdirAll and the lexically
	// joined child paths in copyDir name the same directories.
	src, dst = filepath.Clean(src), filepath.Clean(dst)
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("copy %s: %w", src, err)
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return copySymlink(src, dst)
	case info.IsDir():
		return copyDir(src, dst, modeBits(info.Mode()))
	case !info.Mode().IsRegular():
		// A fifo, socket or device node. Copying one would open and read it —
		// on a fifo that blocks forever. Nothing under a run directory is one,
		// so refusing beats hanging.
		return fmt.Errorf("copy %s: not a regular file, directory or symlink (mode %v)", src, info.Mode())
	}
	return copyFile(src, dst, modeBits(info.Mode()))
}

// copySymlink recreates src AS a symlink at dst rather than following it. The
// link's TEXT is what gets copied, since that is all Readlink reports.
func copySymlink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return fmt.Errorf("copy %s: read link: %w", src, err)
	}
	if err := os.Symlink(target, dst); err != nil {
		return fmt.Errorf("copy %s: create link: %w", src, err)
	}
	return nil
}

// copyDir copies a directory and its children: it reads src's entries BEFORE it
// creates dst, and applies mode to dst LAST.
//
// THE ENTRIES ARE READ BEFORE dst IS CREATED. What hangs on it is the archive
// retry suffix: creating dst first would leave archive/<name> standing when the
// copy ROOT could not be read, so the next Plan for that run would answer
// <name>-2. In this order an unreadable root leaves nothing, and the next Plan
// answers the unsuffixed name again. Plan's answer is written into a `bd` note
// BEFORE the move happens, so a suffix that changed between plan and move would
// leave two notes naming different directories for one run.
// TestCopyDirCreatesNoDestinationUntilItHasReadTheSource pins that suffix at
// any uid, provoking the unreadable root with an over-long path component
// (ENAMETOOLONG) rather than a 0o000 mode, which root reads regardless. It
// reads the leftovers rather than the order, so a body that created dst and
// cleaned it up again would satisfy it; no test tells those two orders apart.
//
// ERRORS ARE NOT ACCUMULATED: the loop below returns on the first failure.
// Collecting one error per failed entry, copying the survivors and returning
// the list at the end was considered and deliberately not done, because it
// buys no observable difference: what reads archive/ afterwards is the next
// Plan, which asks only whether the top-level name exists. It would also have
// to return before the trailing chmod below, because reaching it would close
// the uid-0 window onto the creation mode that the paragraphs below protect.
//
// THE MODE IS APPLIED AFTER THE CHILDREN, NOT AT CREATION. Creating dst at the
// SOURCE's mode instead fails outright on a source directory lacking the
// owner-write bit — a 0o500 source subdirectory would make this function FAIL.
// THE ERROR TEXT DEPENDS ON WHAT THAT DIRECTORY HOLDS, so do not match on one
// spelling. Measured at uid 1000 with dst created at the source's mode: a 0o500
// run/sub holding a FILE returns "create …/archived/sub/journal.jsonl: open …:
// permission denied", and one holding a SUBDIRECTORY returns "mkdir
// …/archived/sub/inner: permission denied". Neither names sub itself: its
// parent was created writable, so creating archived/sub at 0o500 succeeds and
// the failure lands on sub's first child. That is a run whose journal the
// fallback exists to save being lost instead.
//
// dst is created at 0o755, the same mode Move's own MkdirAll uses. ON THE
// SUCCESS PATH the trailing chmod makes that choice invisible — dst ends at the
// source's bits either way, which is the tempting one-line version of this
// paragraph. THAT ONE-LINER IS FALSE ON THE CHILD-ERROR PATH, so do not write
// it: the loop returns on the first failed entry, BEFORE the chmod, leaving dst
// at this 0o755. A 0o750 source holding an unreadable 0o000 child ends at 0755.
//
// LEFT AS IT STANDS, deliberately, because chmod-ing on the error path too would
// close the only window onto this creation mode that survives uid 0.
// TestCopyTreeCreatesADestinationItCanWriteIntoRegardlessOfTheSourceMode reads
// dst's mode after a child fails — that is what its "the failure freezes the
// destination at its creation mode" means — and CAP_DAC_OVERRIDE makes every
// other observation of that mode succeed under both orderings, so the ordering
// the paragraph above exists to protect would be unguarded in CI, which runs as
// uid 0. Measured: with an error-path chmod added, that test fails at uid 1000
// AND at uid 0.
//
// What leaving it costs is a 0o755 abandoned partial copy on a path where Move
// returns an error and leaves the source intact, and nothing reads the mode of
// one. An entry sorted after the failed one is not copied at all; that is the
// no-accumulation decision recorded above, not an oversight. No test pins that
// shape; it follows from the loop below returning on the first failure.
//
// copyFile needs no equivalent care: an O_CREATE mode never blocks the
// descriptor that created the file.
func copyDir(src, dst string, mode os.FileMode) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("copy %s: read directory: %w", src, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("copy %s: create directory: %w", src, err)
	}
	for _, entry := range entries {
		if err := copyTree(joinPath(src, entry.Name()), joinPath(dst, entry.Name())); err != nil {
			return err
		}
	}
	// After the children. This chmod is the ONLY thing that reproduces the
	// source's bits: the MkdirAll above deliberately does not, and its mode is
	// umask-masked besides.
	if err := os.Chmod(dst, mode); err != nil {
		return fmt.Errorf("copy %s: set directory mode: %w", src, err)
	}
	return nil
}

// modeBits is the TWELVE mode bits a copy preserves, 0o7777 and not 0o777.
//
// os.FileMode.Perm() is the obvious-looking call and is wrong here: it masks to
// 0o777 and drops setuid, setgid and the sticky bit silently. Measured, with
// Perm(): a 0o2770 source subdirectory arrived at 0o770 and a 0o1770 one at
// 0o770. With this mask a tree whose root is 0o1750, whose subdirectory is
// 0o2770 and whose file is 0o4750 comes out the other side at exactly those
// three modes.
//
// os.Chmod honours all three bits, which is what makes this mask enough on its
// own: it maps ModeSetuid/ModeSetgid/ModeSticky onto S_ISUID/S_ISGID/S_ISVTX,
// and measured on both a directory and a file the raw st_mode afterwards is the
// source's 0o7777 exactly. WHICH bits nothing else here can produce is per-kind
// rather than general — measured, Linux's mkdir(2) IGNORES a setgid bit in its
// mode argument (os.MkdirAll(d, 0o755|os.ModeSetgid) lands on 0755), so for a
// directory the chmod is the only route to all three, while for a file the write
// between O_CREATE and the chmod takes SETUID back off unconditionally (setgid
// too when the file is group-executable; sticky survives O_CREATE untouched —
// see copyFile).
func modeBits(mode os.FileMode) os.FileMode {
	return mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

// copyFile copies a file's content and then its mode bits.
func copyFile(src, dst string, perm os.FileMode) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("copy %s: open: %w", src, err)
	}
	defer func() { err = errors.Join(err, in.Close()) }()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("copy %s: create %s: %w", src, dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("copy %s: write %s: %w", src, dst, errors.Join(err, out.Close()))
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("copy %s: close %s: %w", src, dst, err)
	}
	// The chmod is what reproduces the source's bits, and it is needed for both
	// halves of the mode for DIFFERENT reasons: O_CREATE's perm is masked by the
	// umask, and the high bits it does carry through do not survive the write
	// above — measured, io.Copy's write clears setuid unconditionally and clears
	// setgid on a group-executable file, so a 0o4750 source lands at 0o750 until
	// this line runs.
	if err := os.Chmod(dst, perm); err != nil {
		return fmt.Errorf("copy %s: set mode on %s: %w", src, dst, err)
	}
	return nil
}

// joinPath is filepath.Join: it cleans, so ".." and "//" collapse lexically.
func joinPath(base, name string) string {
	return filepath.Join(base, name)
}

// pathExists reports whether path exists, which is NOT "any stat error means
// no".
//
// Two behaviours make it worth its own function:
//
//   - It FOLLOWS symlinks, so a BROKEN symlink reads as ABSENT. Hence os.Stat,
//     never os.Lstat — with os.Lstat, a broken symlink left at an archive
//     target would push the next archive to a "-2" suffix.
//   - It swallows exactly the errnos isIgnoredStatError lists and REPORTS
//     everything else. With the parent directory at chmod 000 the stat fails
//     with EACCES, and that error goes to the caller, which is the whole
//     reason Plan has an error in its signature.
func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case isIgnoredStatError(err):
		return false, nil
	default:
		return false, err
	}
}

// isIgnoredStatError reports whether err means "the path does not exist":
// ENOENT, ENOTDIR, EBADF or ELOOP. Everything else (EACCES, EIO, ...) is
// reported to the caller.
//
// This is the same four-errno predicate as the journal package's, duplicated
// because that one is unexported in another package.
func isIgnoredStatError(err error) bool {
	return errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.ELOOP)
}
