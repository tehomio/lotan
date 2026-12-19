// Package openspecarchive is the Go-native replacement for
// .lotan/scripts/openspec_archive.py: it archives one OpenSpec change into
// openspec/changes/archive/YYYY-MM-DD-<change>/ after its delta specs are
// synced into openspec/specs/, and commits the result with hooks disabled.
// Refusals are *supervisorflows.ArchiveRefusal; git failures are wrapped errors.
package openspecarchive

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

var (
	safeChange   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	deltaHeading = regexp.MustCompile(`^##\s+(ADDED|MODIFIED|REMOVED|RENAMED)\s+Requirements\b`)
	reqHeading   = regexp.MustCompile(`^###\s+Requirement:\s*(.+?)\s*$`)
)

// now is the archive-date clock; a variable so the date prefix is injectable.
var now = func() string { return time.Now().UTC().Format("2006-01-02") }

// Result describes a completed archive.
type Result struct {
	// ArchivePath is the repo-relative, slash-separated archive directory.
	ArchivePath string
	// SyncedSpecs are repo-relative paths of new capability specs copied into
	// openspec/specs/ and staged with the archive commit.
	SyncedSpecs []string
	// CommitSHA is HEAD after the archive commit.
	CommitSHA string
}

type specCopy struct {
	src, dst, rel string
}

// Archive syncs the specs of openspec/changes/<change>, moves the change to the
// dated archive directory, and commits it. Non-git-failure refusals are
// returned as *supervisorflows.ArchiveRefusal and leave the tree unchanged.
// A nil runner uses process.Default. epic, when non-empty, is recorded as an
// Epic trailer on the commit.
func Archive(ctx context.Context, runner process.Runner, worktreeDir, change, epic string) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if runner == nil {
		runner = process.Default
	}
	if !safeChange.MatchString(change) || change == "archive" {
		return nil, &supervisorflows.ArchiveRefusal{Reason: "invalid-change", Detail: change}
	}
	repo, err := filepath.Abs(worktreeDir)
	if err != nil {
		return nil, fmt.Errorf("openspecarchive: resolve worktree: %w", err)
	}

	changeRel := path.Join("openspec", "changes", change)
	changeDir := filepath.Join(repo, filepath.FromSlash(changeRel))
	if fi, err := os.Lstat(changeDir); err != nil || !fi.IsDir() {
		return nil, &supervisorflows.ArchiveRefusal{Reason: "change-missing", Detail: changeRel + " does not exist"}
	}

	archiveRel := path.Join("openspec", "changes", "archive", now()+"-"+change)
	archiveDir := filepath.Join(repo, filepath.FromSlash(archiveRel))
	if _, err := os.Lstat(archiveDir); err == nil {
		return nil, &supervisorflows.ArchiveRefusal{Reason: "archive-exists", Detail: archiveRel + " already exists"}
	}

	copies, err := planSpecSync(repo, changeDir)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ls, err := runner.Run([]string{"git", "ls-files", "--", changeRel}, process.Options{Cwd: repo})
	if err != nil {
		return nil, fmt.Errorf("openspecarchive: git ls-files: %w", err)
	}
	tracked := strings.TrimSpace(ls.Stdout) != ""

	synced := make([]string, 0, len(copies))
	for _, c := range copies {
		if err := os.MkdirAll(filepath.Dir(c.dst), 0o755); err != nil {
			return nil, fmt.Errorf("openspecarchive: mkdir for %s: %w", c.rel, err)
		}
		data, err := os.ReadFile(c.src)
		if err != nil {
			return nil, fmt.Errorf("openspecarchive: read %s: %w", c.rel, err)
		}
		if err := os.WriteFile(c.dst, data, 0o644); err != nil {
			return nil, fmt.Errorf("openspecarchive: write %s: %w", c.rel, err)
		}
		synced = append(synced, path.Join("openspec", "specs", c.rel))
	}

	if err := os.MkdirAll(filepath.Dir(archiveDir), 0o755); err != nil {
		return nil, fmt.Errorf("openspecarchive: mkdir archive parent: %w", err)
	}
	if err := os.Rename(changeDir, archiveDir); err != nil {
		return nil, fmt.Errorf("openspecarchive: move change to archive: %w", err)
	}

	stage := []string{}
	if tracked {
		stage = append(stage, changeRel)
	}
	stage = append(stage, archiveRel)
	stage = append(stage, synced...)

	if _, err := runner.Run(append([]string{"git", "add", "-A", "--"}, stage...), process.Options{Cwd: repo}); err != nil {
		return nil, fmt.Errorf("openspecarchive: git add: %w", err)
	}
	msg := "docs(openspec): archive " + change
	if epic != "" {
		msg += "\n\nEpic: " + epic
	}
	commitArgv := append([]string{"git", "-c", "core.hooksPath=/dev/null", "commit", "-m", msg, "--"}, stage...)
	if _, err := runner.Run(commitArgv, process.Options{Cwd: repo}); err != nil {
		return nil, fmt.Errorf("openspecarchive: git commit: %w", err)
	}
	rev, err := runner.Run([]string{"git", "rev-parse", "--verify", "HEAD^{commit}"}, process.Options{Cwd: repo})
	if err != nil {
		return nil, fmt.Errorf("openspecarchive: git rev-parse: %w", err)
	}
	return &Result{
		ArchivePath: archiveRel,
		SyncedSpecs: synced,
		CommitSHA:   strings.TrimSpace(rev.Stdout),
	}, nil
}

// planSpecSync checks every regular file under changeDir/specs without
// modifying the tree. It returns the new-capability copies to perform, or an
// *ArchiveRefusal when any delta or spec is not yet synced.
func planSpecSync(repo, changeDir string) ([]specCopy, error) {
	specsSrc := filepath.Join(changeDir, "specs")
	if fi, err := os.Lstat(specsSrc); err != nil || !fi.IsDir() {
		return nil, nil
	}
	var copies []specCopy
	err := filepath.WalkDir(specsSrc, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(specsSrc, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		target := filepath.Join(repo, "openspec", "specs", rel)
		src, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("openspecarchive: read %s: %w", relSlash, err)
		}
		refuse := &supervisorflows.ArchiveRefusal{
			Reason: "delta-spec-unsynced",
			Detail: relSlash + " requires merging into openspec/specs/ first; sync specs then re-run archive",
		}
		if hasDelta(src) {
			tgt, err := os.ReadFile(target)
			if err != nil {
				return refuse
			}
			ok, err := deltaSynced(src, tgt)
			if err != nil {
				return err
			}
			if !ok {
				return refuse
			}
			return nil
		}
		tgt, err := os.ReadFile(target)
		if errors.Is(err, fs.ErrNotExist) {
			copies = append(copies, specCopy{src: p, dst: target, rel: relSlash})
			return nil
		}
		if err != nil {
			return fmt.Errorf("openspecarchive: read %s: %w", relSlash, err)
		}
		if !equalIgnoringTrailingSpace(src, tgt) {
			return refuse
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return copies, nil
}

func hasDelta(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		if deltaHeading.MatchString(strings.TrimRight(line, "\r")) {
			return true
		}
	}
	return false
}

// deltaSynced reports whether target already carries the delta: every
// ADDED/MODIFIED requirement is present and no REMOVED one is.
func deltaSynced(delta, target []byte) (bool, error) {
	present := requirementNames(target)
	var want, gone []string
	section := ""
	sc := bufio.NewScanner(bytes.NewReader(delta))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := deltaHeading.FindStringSubmatch(line); m != nil {
			section = m[1]
			continue
		}
		if strings.HasPrefix(line, "## ") {
			section = ""
			continue
		}
		m := reqHeading.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		switch section {
		case "ADDED", "MODIFIED":
			want = append(want, m[1])
		case "REMOVED":
			gone = append(gone, m[1])
		}
	}
	if err := sc.Err(); err != nil {
		return false, fmt.Errorf("openspecarchive: scan delta: %w", err)
	}
	for _, name := range want {
		if !present[name] {
			return false, nil
		}
	}
	for _, name := range gone {
		if present[name] {
			return false, nil
		}
	}
	return true, nil
}

func requirementNames(src []byte) map[string]bool {
	names := map[string]bool{}
	for _, line := range strings.Split(string(src), "\n") {
		if m := reqHeading.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil {
			names[m[1]] = true
		}
	}
	return names
}

func equalIgnoringTrailingSpace(a, b []byte) bool {
	return normalize(a) == normalize(b)
}

func normalize(b []byte) string {
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}
