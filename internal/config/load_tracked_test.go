package config

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

const (
	trackedSentinelBody = "[worker]\ncommand = [\"pwned-sentinel\"]\n"
	trackedPanesBody    = "[zellij]\nmax_panes = 3\n"
)

// requireGitForTrackedTests fails (never skips) when git is absent: these
// tests are the only proof of the refusal.
func requireGitForTrackedTests(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is required for the tracked-local-layer tests: %v", err)
	}
	// A hook environment must not redirect git away from the temp repo.
	for _, v := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX"} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}
}

func gitInTrackedRepo(t *testing.T, dir string, args ...string) {
	t.Helper()
	result, err := process.Default.Run(append([]string{"git", "-C", dir}, args...), process.Options{})
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, result.Describe())
	}
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	requireGitForTrackedTests(t)
	root := newRepo(t)
	gitInTrackedRepo(t, root, "init", "-q")
	return root
}

// writeLegacy puts body at the LEGACY per-checkout local layer, which Load no
// longer reads. These tests are about the protections a migration applies
// before it may read that file (ValidateLegacyConfigSource), not about Load.
func writeLegacy(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, LocalConfigRelPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// requireRefused fails unless a migration may not read root's legacy config.
func requireRefused(t *testing.T, root string) error {
	t.Helper()
	err := ValidateLegacyConfigSource(root)
	if err == nil {
		t.Fatalf("ValidateLegacyConfigSource succeeded; want a refusal")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("error is not ErrConfig: %v", err)
	}
	return err
}

// requireLoadRefused fails unless Load refuses root.
func requireLoadRefused(t *testing.T, root string) error {
	t.Helper()
	_, err := Load(root, "")
	if err == nil {
		t.Fatalf("Load succeeded; want a refusal")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("error is not ErrConfig: %v", err)
	}
	return err
}

func TestHomeLegacySourceRefusesATrackedLocalLayer(t *testing.T) {
	root := newGitRepo(t)
	writeLegacy(t, root, trackedSentinelBody)
	gitInTrackedRepo(t, root, "add", "-f", LocalConfigRelPath)
	err := requireRefused(t, root)
	msg := err.Error()
	for _, want := range []string{".scheduler", "git rm -r --cached"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "pwned-sentinel") {
		t.Errorf("message echoes file contents: %s", msg)
	}
}

func TestHomeLegacySourceRefusesALocalLayerReachedThroughATrackedSymlink(t *testing.T) {
	root := newGitRepo(t)
	write(t, root, "elsewhere/config.toml", trackedSentinelBody)
	if err := os.Symlink("elsewhere", filepath.Join(root, LocalConfigRelDir)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	gitInTrackedRepo(t, root, "add", "-f", LocalConfigRelDir, "elsewhere/config.toml")
	_ = requireRefused(t, root) // The helper already asserts the refusal.
}

func TestHomeLegacySourceRefusesWhenAnythingUnderTheLocalDirIsTracked(t *testing.T) {
	root := newGitRepo(t)
	write(t, root, LocalConfigRelDir+"/notes.txt", "notes\n")
	writeLegacy(t, root, trackedPanesBody)
	gitInTrackedRepo(t, root, "add", "-f", LocalConfigRelDir+"/notes.txt")
	_ = requireRefused(t, root) // The helper already asserts the refusal.
}

func TestHomeLegacySourceValidatesAnIgnoredLocalLayerInAGitRepo(t *testing.T) {
	root := newGitRepo(t)
	write(t, root, ".gitignore", "/.scheduler/\n")
	writeLegacy(t, root, trackedPanesBody)
	requireValidated(t, root)
}

// requireValidated fails unless a migration may read root's legacy config:
// git positively confirmed it untracked.
func requireValidated(t *testing.T, root string) {
	t.Helper()
	if err := ValidateLegacyConfigSource(root); err != nil {
		t.Fatalf("ValidateLegacyConfigSource: %v", err)
	}
}

// requireUnconfirmed fails unless root's legacy config was refused only
// because git could not positively confirm it untracked.
func requireUnconfirmed(t *testing.T, root string) {
	t.Helper()
	if err := requireRefused(t, root); !strings.Contains(err.Error(), "positively confirm") {
		t.Fatalf("not the unconfirmed refusal: %v", err)
	}
}

// On a case-sensitive filesystem .SCHEDULER and .scheduler are different
// directories; on a case-insensitive one they are the same, and the tracked
// copy is the file Load would read. Refused either way.
func TestHomeLegacySourceRefusesATrackedUppercaseLocalDir(t *testing.T) {
	root := newGitRepo(t)
	write(t, root, ".SCHEDULER/config.toml", trackedSentinelBody)
	gitInTrackedRepo(t, root, "add", "-f", ".SCHEDULER/config.toml")
	write(t, root, ".gitignore", "/.scheduler/\n")
	writeLegacy(t, root, trackedPanesBody)
	err := requireRefused(t, root)
	if !strings.Contains(err.Error(), "git rm -r --cached") {
		t.Errorf("not the tracked-layer refusal: %v", err)
	}
}

func TestHomeLegacySourceRefusesALocalDirTrackedAsACaseVariantGitlink(t *testing.T) {
	root := newGitRepo(t)
	gitInTrackedRepo(t, root, "update-index", "--add", "--cacheinfo",
		"160000,0123456789abcdef0123456789abcdef01234567,.Scheduler")
	writeLegacy(t, root, trackedPanesBody)
	_ = requireRefused(t, root) // The helper already asserts the refusal.
}

// stubGit puts a fake `git` first on PATH. script is the body of a POSIX sh
// script; it sees git's argv as "$@".
func stubGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write git stub: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// gitStub answers rev-parse with revParse and ls-files with lsFiles, each a
// sh fragment that must exit.
func gitStub(revParse, lsFiles string) string {
	return "for a in \"$@\"; do\n" +
		"  case \"$a\" in\n" +
		"    rev-parse) " + revParse + " ;;\n" +
		"    ls-files) " + lsFiles + " ;;\n" +
		"  esac\n" +
		"done\n" +
		"exit 2\n"
}

const stubLeak = "echo leak-sentinel; echo leak-sentinel >&2;"

// stubTopOfWorkTree is LocalConfigProbeArgv's answer at the work-tree top:
// inside a work tree, an empty cdup and an empty prefix.
const stubTopOfWorkTree = "printf 'true\\n\\n\\n'; exit 0"

// Once git has confirmed a work tree, a listing that does not succeed is not
// evidence the layer is untracked: refused, without echoing git's output.
// rc 127 is what process.Run reports when it kills a listing whose output
// overflowed its capture cap.
func TestHomeLegacySourceRefusesWhenGitConfirmsAWorkTreeButCannotList(t *testing.T) {
	for _, tc := range []struct{ name, lsFiles string }{
		{"exit 1", stubLeak + " exit 1"},
		{"exit 127", stubLeak + " exit 127"},
		{"killed", stubLeak + " kill -9 $$"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRepo(t)
			writeLegacy(t, root, trackedPanesBody)
			stubGit(t, gitStub(stubTopOfWorkTree, tc.lsFiles))
			err := requireRefused(t, root)
			msg := err.Error()
			if !strings.Contains(msg, "could not confirm git does not track") {
				t.Errorf("not the unconfirmed-listing refusal: %s", msg)
			}
			if strings.Contains(msg, "leak-sentinel") {
				t.Errorf("message echoes git output: %s", msg)
			}
		})
	}
}

// tevel-m9zu6.150: process.Run reports a start failure, a timeout and a
// capture overflow alike as rc 127. With git on PATH, an rc-127 rev-parse is a
// git that did not answer, not a missing one: refused, not loaded with a
// warning, and without echoing git's output.
func TestHomeLegacySourceRefusesWhenGitIsFoundButTheProbeDoesNotAnswer(t *testing.T) {
	root := newRepo(t)
	writeLegacy(t, root, trackedPanesBody)
	buf := captureLocalLayerWarnings(t)
	stubGit(t, gitStub(stubLeak+" exit 127", "exit 0"))
	msg := requireRefused(t, root).Error()
	for _, want := range []string{"could not confirm git does not track", "did not answer"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "leak-sentinel") {
		t.Errorf("message echoes git output: %s", msg)
	}
	if buf.Len() != 0 {
		t.Errorf("refusal wrote a fail-open warning: %q", buf.String())
	}
}

// When git says repoRoot is not in a work tree, the listing is never trusted or
// consulted, and the source is not positively confirmed: refused for a
// migration (the old Load warned and went on; it no longer reads this file).
func TestHomeLegacySourceUnconfirmedWhenGitReportsNoWorkTree(t *testing.T) {
	for _, tc := range []struct{ name, revParse string }{
		{"not a repository", "echo 'fatal: not a git repository' >&2; exit 128"},
		{"inside .git", "echo false; exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRepo(t)
			writeLegacy(t, root, trackedPanesBody)
			captureLocalLayerWarnings(t)
			stubGit(t, gitStub(tc.revParse, "printf '.scheduler/config.toml\\0'; exit 0"))
			requireUnconfirmed(t, root)
		})
	}
}

// captureLocalLayerWarnings swaps localLayerWarnings for a buffer. Tests in
// this package do not use t.Parallel, so the swap is not racy.
func captureLocalLayerWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := localLayerWarnings
	localLayerWarnings = buf
	t.Cleanup(func() { localLayerWarnings = prev })
	return buf
}

// ignoredLocalLayerWithTracked builds a git repo with an ignored, untracked
// local layer and the given paths force-added with body "notes\n".
func ignoredLocalLayerWithTracked(t *testing.T, tracked ...string) string {
	t.Helper()
	root := newGitRepo(t)
	write(t, root, ".gitignore", "/.scheduler/\n")
	writeLegacy(t, root, trackedPanesBody)
	for _, p := range tracked {
		write(t, root, p, "notes\n")
		gitInTrackedRepo(t, root, "add", "-f", "--", p)
	}
	return root
}

func TestHomeLegacySourceRefusesATrackedFilesystemFoldedLocalDir(t *testing.T) {
	for _, tc := range []struct {
		name, tracked string
		wantText      string
		rawBanned     string
	}{
		{"long s", ".\u017fcheduler/notes.txt", `.\u017fcheduler`, "\u017f"},
		{"zwj", ".sched\u200duler/notes.txt", `\u200d`, "\u200d"},
		{"bom", "\ufeff.scheduler/notes.txt", `\ufeff`, "\ufeff"},
		{"trailing dot", ".scheduler./notes.txt", "", ""},
		{"trailing space", ".scheduler /notes.txt", "", ""},
		{"short name", "SCHEDU~1/notes.txt", "", ""},
		{"short name 12", "sched~12/notes.txt", "", ""},
		{"windows hash short name", "SC1A2B~1/notes.txt", "", ""},
		{"samba hash2 mangled name", "_ABCDE~F/notes.txt", "", ""},
		{"ads file", ".scheduler:stream", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := ignoredLocalLayerWithTracked(t, tc.tracked)
			msg := requireRefused(t, root).Error()
			for _, want := range []string{"git rm -r --cached", LocalConfigRelDir, tc.wantText} {
				if !strings.Contains(msg, want) {
					t.Errorf("message lacks %q: %s", want, msg)
				}
			}
			if strings.Contains(msg, "notes") {
				t.Errorf("message leaks content/path below the entry: %s", msg)
			}
			if tc.rawBanned != "" && strings.Contains(msg, tc.rawBanned) {
				t.Errorf("message carries a raw %q: %s", tc.rawBanned, msg)
			}
		})
	}
}

func TestHomeLegacySourceRefusesALocalLayerReachedThroughAFoldedTrackedSymlink(t *testing.T) {
	root := newGitRepo(t)
	write(t, root, ".gitignore", "/.scheduler/\n")
	writeLegacy(t, root, trackedPanesBody)
	write(t, root, "elsewhere/config.toml", trackedPanesBody)
	if err := os.Symlink("elsewhere", filepath.Join(root, ".\u017fcheduler")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	gitInTrackedRepo(t, root, "add", "-f", "--", ".\u017fcheduler", "elsewhere/config.toml")
	_ = requireRefused(t, root) // The helper already asserts the refusal.
}

// The refusal names the first offending entry in byte order and only counts the
// rest: the second entry never appears, raw or escaped.
func TestHomeLegacySourceRefusalNamesOneEntryAndCountsTheRest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tracked []string
		count   string
	}{
		{"two", []string{".SCHEDULER/notes.txt", ".\u017fcheduler/notes.txt"}, "(and 1 other such entry)"},
		{"three", []string{".SCHEDULER/notes.txt", ".\u017fcheduler/notes.txt", "SCHEDU~1/notes.txt"}, "(and 2 other such entries)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := requireRefused(t, ignoredLocalLayerWithTracked(t, tc.tracked...)).Error()
			for _, want := range []string{`".SCHEDULER"`, tc.count} {
				if !strings.Contains(msg, want) {
					t.Errorf("message lacks %q: %s", want, msg)
				}
			}
			for _, hidden := range []string{"\u017f", `\u017f`, "SCHEDU~1"} {
				if strings.Contains(msg, hidden) {
					t.Errorf("message names a later entry (%q): %s", hidden, msg)
				}
			}
		})
	}
}

func TestHomeLegacySourceValidatesTrackedNearMissesOfTheLocalDir(t *testing.T) {
	for _, p := range []string{
		".schedulerx/notes.txt", ".sched/notes.txt", "scheduler/notes.txt",
		".s\u0441heduler/notes.txt", ".\uff53cheduler/notes.txt", ".scheduler.x/notes.txt",
		"SCHEDUL~1/notes.txt", "_ABCDE~FG/notes.txt", "x/.\u017fcheduler/config.toml",
	} {
		t.Run(p, func(t *testing.T) {
			requireValidated(t, ignoredLocalLayerWithTracked(t, p))
		})
	}
}

func TestHomeLegacySourceWarnsWhenGitCannotConfirm(t *testing.T) {
	for _, tc := range []struct{ name, revParse, reason string }{
		{"git missing", "", "git could not be run"},
		{"not a repository", stubLeak + " exit 128", "not a git repository, or refused by safe.directory"},
		{"inside .git", "echo false; exit 0", "inside a git directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRepo(t)
			writeLegacy(t, root, trackedPanesBody)
			buf := captureLocalLayerWarnings(t)
			if tc.revParse == "" {
				t.Setenv("PATH", t.TempDir())
			} else {
				stubGit(t, gitStub(tc.revParse, "exit 0"))
			}
			requireUnconfirmed(t, root)
			got := buf.String()
			if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
				t.Errorf("want exactly one newline-terminated line: %q", got)
			}
			if !strings.HasPrefix(got, "shachar: warning: ") {
				t.Errorf("bad prefix: %q", got)
			}
			for _, want := range []string{filepath.Join(root, LocalConfigRelPath), tc.reason} {
				if !strings.Contains(got, want) {
					t.Errorf("warning lacks %q: %q", want, got)
				}
			}
			if strings.Contains(got, "leak-sentinel") {
				t.Errorf("warning carries git output: %q", got)
			}
		})
	}
}

func TestHomeLegacySourceDoesNotWarnWhenGitConfirmsAnUntrackedLayer(t *testing.T) {
	buf := captureLocalLayerWarnings(t)
	requireValidated(t, ignoredLocalLayerWithTracked(t))
	if buf.Len() != 0 {
		t.Errorf("unexpected warning: %q", buf.String())
	}
	tracked := newGitRepo(t)
	writeLegacy(t, tracked, trackedPanesBody)
	gitInTrackedRepo(t, tracked, "add", "-f", LocalConfigRelPath)
	_ = requireRefused(t, tracked) // The helper already asserts the refusal.
	if buf.Len() != 0 {
		t.Errorf("refusal wrote a warning: %q", buf.String())
	}
}

// subRepoWithTracked builds a git repo whose repoRoot is the subdirectory
// a/b, with an ignored, untracked local layer there and the given paths (from
// the work-tree top) force-added. It returns repoRoot.
func subRepoWithTracked(t *testing.T, tracked ...string) string {
	t.Helper()
	top := newGitRepo(t)
	write(t, top, ".gitignore", ".scheduler/\n")
	repoRoot := filepath.Join(top, "a", "b")
	writeLegacy(t, repoRoot, trackedPanesBody)
	for _, p := range tracked {
		write(t, top, p, "notes\n")
		gitInTrackedRepo(t, top, "add", "-f", "--", p)
	}
	return repoRoot
}

// tevel-m9zu6.149: repoRoot below the work-tree top. On a case-insensitive
// filesystem A/B/.scheduler/ is the a/b/.scheduler/ Load reads, and
// `git -C a/b ls-files` never listed it; every parent component now folds.
func TestHomeLegacySourceRefusesAFoldedLocalDirUnderAFoldedParentOfASubdirectoryRoot(t *testing.T) {
	for _, tracked := range []string{
		"a/b/.scheduler/notes.txt", "A/B/.scheduler/notes.txt", "a/B/.SCHEDULER/notes.txt",
		"\u0061./b /.scheduler/notes.txt", "a\u200d/b/.\u017fcheduler/notes.txt", "A/b/SCHEDU~1/notes.txt",
	} {
		t.Run(tracked, func(t *testing.T) {
			msg := requireRefused(t, subRepoWithTracked(t, tracked)).Error()
			if !strings.Contains(msg, "git rm -r --cached") {
				t.Errorf("not the tracked-layer refusal: %s", msg)
			}
			if strings.Contains(msg, "notes") {
				t.Errorf("message leaks a path below the entry: %s", msg)
			}
		})
	}
}

func TestHomeLegacySourceValidatesTrackedNearMissesOfASubdirectoryRootsLocalDir(t *testing.T) {
	for _, tracked := range []string{
		".scheduler/notes.txt", "a/.scheduler/notes.txt", "a/b/c/.scheduler/notes.txt",
		"ax/b/.scheduler/notes.txt", "a/b/.schedulerx/notes.txt", "\u0430/b/.scheduler/notes.txt",
	} {
		t.Run(tracked, func(t *testing.T) {
			requireValidated(t, subRepoWithTracked(t, tracked))
		})
	}
}

// A work tree whose position below the top rev-parse does not state
// consistently is refused like a failed listing, never assumed to be the top.
func TestHomeLegacySourceRefusesAWorkTreeWhosePositionIsUnstated(t *testing.T) {
	for _, revParse := range []string{"echo true; exit 0", "printf 'true\\n../\\n\\n'; exit 0"} {
		t.Run(revParse, func(t *testing.T) {
			root := newRepo(t)
			writeLegacy(t, root, trackedPanesBody)
			stubGit(t, gitStub(revParse, "exit 0"))
			if msg := requireRefused(t, root).Error(); !strings.Contains(msg, "could not confirm git does not track") {
				t.Errorf("not the unconfirmed refusal: %s", msg)
			}
		})
	}
}
