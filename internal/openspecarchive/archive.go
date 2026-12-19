// Package openspecarchive is the Go-native replacement for
// .lotan/scripts/openspec_archive.py: it archives one OpenSpec change into
// openspec/changes/archive/YYYY-MM-DD-<change>/ after its delta specs are
// synced into openspec/specs/, and commits the result with hooks disabled.
// Refusals are *supervisorflows.ArchiveRefusal; git failures are wrapped errors.
package openspecarchive

import (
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
	renameLine   = regexp.MustCompile("^\\s*-\\s*(FROM|TO):\\s*`?###\\s+Requirement:\\s*(.+?)\\s*`?\\s*$")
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
	if err := guardPath(repo, changeRel); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(changeDir); err != nil || !fi.IsDir() {
		return nil, &supervisorflows.ArchiveRefusal{Reason: "change-missing", Detail: changeRel + " does not exist"}
	}

	archiveRel := path.Join("openspec", "changes", "archive", now()+"-"+change)
	archiveDir := filepath.Join(repo, filepath.FromSlash(archiveRel))
	if err := guardPath(repo, archiveRel); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(archiveDir); err == nil {
		return nil, &supervisorflows.ArchiveRefusal{Reason: "archive-exists", Detail: archiveRel + " already exists"}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("openspecarchive: stat archive dir: %w", err)
	}

	copies, err := planSpecSync(repo, changeRel)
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

// guardPath Lstats every segment of the repo-relative slash path rel, from the
// worktree root down, and refuses with symlink-not-allowed if any segment is a
// symlink. A missing segment ends the walk (nothing below it exists to escape
// through); other Lstat errors are returned.
func guardPath(repo, rel string) error {
	parts := strings.Split(rel, "/")
	cur := repo
	for i, seg := range parts {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("openspecarchive: lstat %s: %w", strings.Join(parts[:i+1], "/"), err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return &supervisorflows.ArchiveRefusal{
				Reason: "symlink-not-allowed",
				Detail: strings.Join(parts[:i+1], "/"),
			}
		}
	}
	return nil
}

// planSpecSync checks every regular file under changeRel/specs without
// modifying the tree. It returns the new-capability copies to perform, or an
// *ArchiveRefusal when any delta or spec is not yet synced or a symlink is met.
func planSpecSync(repo, changeRel string) ([]specCopy, error) {
	specsRel := path.Join(changeRel, "specs")
	if err := guardPath(repo, specsRel); err != nil {
		return nil, err
	}
	specsSrc := filepath.Join(repo, filepath.FromSlash(specsRel))
	fi, err := os.Lstat(specsSrc)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("openspecarchive: lstat %s: %w", specsRel, err)
	}
	if !fi.IsDir() {
		return nil, nil
	}
	var copies []specCopy
	err = filepath.WalkDir(specsSrc, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(specsSrc, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			return &supervisorflows.ArchiveRefusal{
				Reason: "symlink-not-allowed",
				Detail: path.Join(specsRel, relSlash),
			}
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		targetRel := path.Join("openspec", "specs", relSlash)
		if err := guardPath(repo, targetRel); err != nil {
			return err
		}
		target := filepath.Join(repo, filepath.FromSlash(targetRel))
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
			if !deltaSynced(src, tgt) {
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
	for _, line := range splitLines(src) {
		if deltaHeading.MatchString(line) {
			return true
		}
	}
	return false
}

// splitLines splits on "\n" and strips a trailing "\r" from each line.
func splitLines(b []byte) []string {
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\r")
	}
	return lines
}

// reqBlock is one "### Requirement: <name>" section with its normalized body
// (lines up to the next "## " or "### " heading).
type reqBlock struct {
	name, section, body string
}

func scanRequirements(lines []string) []reqBlock {
	var out []reqBlock
	section := ""
	for i := 0; i < len(lines); i++ {
		line := lines[i]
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
		j := i + 1
		for ; j < len(lines) && !strings.HasPrefix(lines[j], "## ") && !strings.HasPrefix(lines[j], "### "); j++ {
		}
		out = append(out, reqBlock{name: m[1], section: section, body: normalizeLines(lines[i+1 : j])})
		i = j - 1
	}
	return out
}

// scanRenames returns the FROM and TO requirement names listed under
// "## RENAMED Requirements", in order.
func scanRenames(lines []string) (froms, tos []string) {
	section := ""
	for _, line := range lines {
		if m := deltaHeading.FindStringSubmatch(line); m != nil {
			section = m[1]
			continue
		}
		if strings.HasPrefix(line, "## ") {
			section = ""
			continue
		}
		if section != "RENAMED" {
			continue
		}
		m := renameLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if m[1] == "FROM" {
			froms = append(froms, m[2])
		} else {
			tos = append(tos, m[2])
		}
	}
	return froms, tos
}

// deltaSynced reports whether target already carries the delta. ADDED needs the
// name present; MODIFIED needs it present with an equal normalized body; REMOVED
// needs it absent; RENAMED needs old absent and new present. An incomplete
// RENAMED pair or a delta with zero verifiable checks is unsynced (fail closed).
func deltaSynced(delta, target []byte) bool {
	tlines := splitLines(target)
	tb := map[string]string{}
	for _, b := range scanRequirements(tlines) {
		if _, ok := tb[b.name]; !ok {
			tb[b.name] = b.body
		}
	}
	checks := 0
	for _, b := range scanRequirements(splitLines(delta)) {
		switch b.section {
		case "ADDED":
			checks++
			if _, ok := tb[b.name]; !ok {
				return false
			}
		case "MODIFIED":
			checks++
			if body, ok := tb[b.name]; !ok || body != b.body {
				return false
			}
		case "REMOVED":
			checks++
			if _, ok := tb[b.name]; ok {
				return false
			}
		}
	}
	froms, tos := scanRenames(splitLines(delta))
	if len(froms) != len(tos) {
		return false
	}
	for i := range froms {
		checks++
		if _, ok := tb[froms[i]]; ok {
			return false
		}
		if _, ok := tb[tos[i]]; !ok {
			return false
		}
	}
	return checks > 0
}

func equalIgnoringTrailingSpace(a, b []byte) bool {
	return normalize(a) == normalize(b)
}

func normalize(b []byte) string {
	lines := splitLines(b)
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// normalizeLines trims trailing whitespace per line and leading/trailing blank
// lines of a requirement body, then joins with "\n".
func normalizeLines(in []string) string {
	lines := make([]string, len(in))
	for i, l := range in {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}
