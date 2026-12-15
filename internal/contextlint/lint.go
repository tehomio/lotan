// Package contextlint statically checks repository context files: the root
// and nested AGENTS.md, the harness entrypoints (CLAUDE.md, GEMINI.md,
// .cursorrules) and the curated agent docs under .agents/docs/. A target is a
// repository root, whose context files are discovered, or one context file,
// linted in isolation. It reads files only (bounded, confined to the
// repository root through os.Root, so a symlink cannot lead a read outside
// it), never executes anything and never touches the network. The result is
// a Report of error and warning findings at the built-in hard limits plus the
// parsed files; the standards audit (contextaudit) builds on them.
package contextlint

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/mdstruct"
)

// maxFileBytes caps every single read.
const maxFileBytes = 1 << 20

// File kinds.
const (
	// KindEntrypoint is an AGENTS.md, at the root or nested.
	KindEntrypoint = "entrypoint"
	// KindHarness is a harness-specific entrypoint: CLAUDE.md, GEMINI.md or
	// .cursorrules.
	KindHarness = "harness"
	// KindAgentDoc is a Markdown file under .agents/docs/.
	KindAgentDoc = "agent-doc"
	// KindOther is a single-file target that is none of the above.
	KindOther = "other"
)

// Report kinds.
const (
	ReportRepository = "repository"
	ReportFile       = "file"
)

// AgentDocsDir is the repo-relative directory of the curated agent docs.
const AgentDocsDir = ".agents/docs"

// EntrypointName is the cross-harness entrypoint every harness file is
// compared with.
const EntrypointName = "AGENTS.md"

// harnessNames are the harness-specific entrypoints.
var harnessNames = map[string]bool{"CLAUDE.md": true, "GEMINI.md": true, ".cursorrules": true}

// skipDirs are never descended into during discovery: VCS metadata,
// dependency trees, worktrees and build outputs.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, ".worktrees": true, "vendor": true,
	"dist": true, "build": true, "target": true, ".venv": true, "__pycache__": true,
}

var (
	errTooLarge   = fmt.Errorf("larger than %d bytes", maxFileBytes)
	errNotRegular = errors.New("not a regular file")
)

// KindOf classifies a repo-relative slash path; ok is false for a path that
// is not a context file.
func KindOf(rel string) (kind string, ok bool) {
	base := path.Base(rel)
	switch {
	case base == EntrypointName:
		return KindEntrypoint, true
	case harnessNames[base]:
		return KindHarness, true
	case strings.HasPrefix(rel, AgentDocsDir+"/") && strings.HasSuffix(rel, ".md"):
		return KindAgentDoc, true
	}
	return "", false
}

// IsAlwaysLoaded reports whether kind is loaded into every session of its
// harness (an entrypoint or a harness entrypoint).
func IsAlwaysLoaded(kind string) bool { return kind == KindEntrypoint || kind == KindHarness }

// ScopeOf returns contextstd.ScopeOwned when dir is a Shachar-owned
// repository (it holds .lotan/, the legacy .shachar/ or .agents/docs/) and
// contextstd.ScopeStandalone otherwise.
func ScopeOf(dir string) string {
	for _, rel := range []string{".lotan", ".shachar", AgentDocsDir} {
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil && info.IsDir() {
			return contextstd.ScopeOwned
		}
	}
	return contextstd.ScopeStandalone
}

// Lint resolves target (a path, relative to the working directory or
// absolute) and lints it:
//
//   - a directory: the repository rooted there, with every AGENTS.md,
//     harness entrypoint and .agents/docs/ file below it;
//   - a file: that one file, with links resolved inside the repository that
//     holds it (the nearest ancestor with a .git entry, else its directory).
//
// A target it cannot resolve, or a directory without any context file, is an
// error, not a finding.
func Lint(target string) (Report, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return Report{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Report{}, fmt.Errorf("context lint: %w", err)
	}
	if info.IsDir() {
		rels, err := discover(abs)
		if err != nil {
			return Report{}, fmt.Errorf("context lint: %w", err)
		}
		if len(rels) == 0 {
			return Report{}, fmt.Errorf("context lint: %s holds no %s, harness entrypoint or %s/ file", target, EntrypointName, AgentDocsDir)
		}
		return lint(abs, ReportRepository, rels)
	}
	root := repoRoot(filepath.Dir(abs))
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return Report{}, fmt.Errorf("context lint: %w", err)
	}
	return lint(root, ReportFile, []string{filepath.ToSlash(rel)})
}

// repoRoot returns the nearest ancestor of dir (dir included) holding a .git
// entry, or dir itself when there is none.
func repoRoot(dir string) string {
	cur := dir
	for range 64 {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return dir
}

// discover lists the context files below root, as sorted slash paths. It
// does not follow symlinked directories; symlinked files are listed and read
// through the root, which refuses those pointing outside it.
func discover(root string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil // an unreadable subtree holds nothing we can lint
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if _, ok := KindOf(filepath.ToSlash(rel)); ok {
			rels = append(rels, filepath.ToSlash(rel))
		}
		return nil
	})
	return rels, err
}

func lint(root, kind string, rels []string) (Report, error) {
	report := Report{Kind: kind, Root: root, Scope: ScopeOf(root)}
	r, err := os.OpenRoot(root)
	if err != nil {
		return Report{}, fmt.Errorf("context lint: %w", err)
	}
	defer func() { _ = r.Close() }()
	t := &tree{root: r, report: &report, anchors: map[string]map[string]struct{}{}}
	for _, rel := range rels {
		t.lintFile(rel)
	}
	report.sort()
	return report, nil
}

// tree is a lint target root. Every read goes through os.Root.
type tree struct {
	root    *os.Root
	report  *Report
	anchors map[string]map[string]struct{}
}

// ReadFile returns a regular file's content inside root, bounded by the
// lint's per-file cap.
func ReadFile(root *os.Root, rel string) ([]byte, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	if info.Size() > maxFileBytes {
		return nil, errTooLarge
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, errTooLarge
	}
	return data, nil
}

func trimPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// LineCount counts lines, a final unterminated line included.
func LineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func (t *tree) anchorsOf(rel string) (map[string]struct{}, bool) {
	if a, ok := t.anchors[rel]; ok {
		return a, a != nil
	}
	data, err := ReadFile(t.root, rel)
	if err != nil {
		t.anchors[rel] = nil
		return nil, false
	}
	a := mdstruct.Parse(data).Anchors
	t.anchors[rel] = a
	return a, true
}

func (t *tree) addFindings(findings []mdstruct.Finding) {
	for _, f := range findings {
		t.report.add(Severity(f.Severity), f.Path, f.Line, f.Code, "%s", f.Message)
	}
}

// lintFile runs the checks every context file shares: readability, the hard
// entrypoint size, machine-local paths and relative links.
func (t *tree) lintFile(rel string) {
	kind, ok := KindOf(rel)
	if !ok {
		kind = KindOther
	}
	f := File{Path: rel, Kind: kind}
	if info, err := t.root.Lstat(rel); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		f.Symlink = true
	}
	data, err := ReadFile(t.root, rel)
	switch {
	case errors.Is(err, errTooLarge):
		t.report.add(SeverityError, rel, 0, "file-too-large", "file is larger than %d bytes", maxFileBytes)
		return
	case err != nil:
		t.report.add(SeverityError, rel, 0, "unreadable", "cannot read inside the repository: %v", trimPathError(err))
		return
	}
	f.Data, f.Lines, f.Bytes = data, LineCount(data), len(data)
	if IsAlwaysLoaded(kind) {
		if f.Lines > contextstd.HardMaxEntrypointLines {
			t.report.add(SeverityError, rel, 0, CodeEntrypointTooLong, "always-loaded file is %d lines; the limit is %d", f.Lines, contextstd.HardMaxEntrypointLines)
		}
		if f.Bytes > contextstd.HardMaxEntrypointBytes {
			t.report.add(SeverityError, rel, 0, CodeEntrypointTooLarge, "always-loaded file is %d bytes; the limit is %d", f.Bytes, contextstd.HardMaxEntrypointBytes)
		}
	}
	t.addFindings(mdstruct.CheckPathLeaks(rel, data))
	if strings.HasSuffix(rel, ".md") {
		f.Doc = mdstruct.Parse(data)
		targets, findings := mdstruct.LinkChecker{Root: t.root, Anchors: t.anchorsOf}.Check(rel, f.Doc, 0)
		f.Links = targets
		t.addFindings(findings)
	}
	t.report.Files = append(t.report.Files, f)
}
