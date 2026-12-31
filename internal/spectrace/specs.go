// specs.go matches repo-relative globs and indexes requirement sections of
// canonical specs and active change deltas. doc.go owns this package's doc
// comment; the blank line below keeps this header out of package-doc
// position.

package spectrace

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Delta layout: openspec/changes/<change>/specs/<rest> syncs into
// openspec/specs/<rest>.
const (
	changesDir   = "openspec/changes"
	canonicalDir = "openspec/specs"
	archiveName  = "archive"
)

// Requirement operations a delta section (or a diff) assigns.
const (
	opAdded    = "ADDED"
	opModified = "MODIFIED"
	opRemoved  = "REMOVED"
)

var (
	reqHeading   = regexp.MustCompile(`^###\s+Requirement:\s*(.*?)\s*$`)
	deltaSection = regexp.MustCompile(`^##\s+(ADDED|MODIFIED|REMOVED|RENAMED)\s+Requirements\s*$`)
)

// normalizeTitle collapses a requirement title's whitespace.
func normalizeTitle(s string) string { return strings.Join(strings.Fields(s), " ") }

// refKey is the normalized "<file>#<title>" a reference resolves to.
func refKey(file, title string) string { return file + "#" + normalizeTitle(title) }

// parseRef splits "<file>#<title>"; ok is false when either part is empty.
func parseRef(ref string) (key string, ok bool) {
	file, title, found := strings.Cut(strings.TrimSpace(ref), "#")
	file, title = strings.TrimSpace(file), normalizeTitle(title)
	if !found || file == "" || title == "" {
		return "", false
	}
	return refKey(file, title), true
}

// span is one requirement section: its heading line through its last
// non-blank line, and the delta operation of the section it sits in.
type span struct {
	Title      string
	Op         string // delta section operation; "" outside one
	Start, End int    // 1-based, inclusive
}

// fenceTracker tracks CommonMark fenced code blocks (backtick or tilde,
// length >= 3, rejecting backtick fences whose info string contains another
// backtick, and closing only on matching char + length >= opening +
// whitespace-only trailing text). Mirrors internal/speclint fenceTracker.
type fenceTracker struct {
	inFence bool
	char    byte
	length  int
}

func (ft *fenceTracker) update(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return false
	}
	if !ft.inFence {
		if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
			return false
		}
		ft.inFence = true
		ft.char = ch
		ft.length = n
		return true
	}
	if ch == ft.char && n >= ft.length && strings.TrimSpace(trimmed[n:]) == "" {
		ft.inFence = false
		ft.char = 0
		ft.length = 0
		return true
	}
	return false
}

// requirementSpans splits a spec into its `### Requirement:` sections. A
// section ends at its last non-blank line before the next requirement, any
// level-1/2 heading, or EOF; fenced code is never a heading.
func requirementSpans(src []byte) ([]span, error) {
	var spans []span
	lastNonBlank := 0
	closeOpen := func() {
		if n := len(spans); n > 0 && spans[n-1].End == 0 {
			spans[n-1].End = lastNonBlank
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var fence fenceTracker
	line, op := 0, ""
	for sc.Scan() {
		line++
		text := sc.Text()
		trimmed := strings.TrimSpace(text)
		if fence.update(text) {
			lastNonBlank = line
			continue
		}
		if fence.inFence {
			if trimmed != "" {
				lastNonBlank = line
			}
			continue
		}
		if m := reqHeading.FindStringSubmatch(text); m != nil {
			closeOpen()
			lastNonBlank = line
			spans = append(spans, span{Title: normalizeTitle(m[1]), Op: op, Start: line})
			continue
		}
		if strings.HasPrefix(text, "# ") || strings.HasPrefix(text, "## ") {
			closeOpen()
			op = ""
			if m := deltaSection.FindStringSubmatch(text); m != nil {
				op = m[1]
			}
			continue
		}
		if trimmed != "" {
			lastNonBlank = line
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	closeOpen()
	return spans, nil
}

// Requirement is one indexed `### Requirement:` section.
type Requirement struct {
	// Key is "<canonical spec file>#<Title>".
	Key string
	// SpecFile is the canonical spec file the requirement lives (or, for a
	// delta, will live) in.
	SpecFile string
	Title    string
	// Source and Line locate the heading: the canonical file, or the delta
	// file when only an active change declares it.
	Source string
	Line   int
}

// index is every requirement a reference may resolve to.
type index struct {
	// reqs maps a key to its requirement.
	reqs map[string]*Requirement
	// specFiles are the canonical spec files matched by the spec glob, plus
	// delta targets that match it, each with its keys in heading order.
	specFiles map[string][]string
	// canonical are the spec files matched by the spec glob, as opposed to
	// capabilities only an active delta adds.
	canonical map[string]bool
	// problems holds structural defects discovered while indexing canonical
	// specs (such as duplicate requirement headings in one file).
	problems []problem
}

// deltaTarget maps openspec/changes/<change>/specs/<rest>/spec.md to
// openspec/specs/<rest>/spec.md; ok is false for anything else, including
// archived changes.
func deltaTarget(p string) (string, bool) {
	rest, ok := strings.CutPrefix(p, changesDir+"/")
	if !ok {
		return "", false
	}
	change, rest, ok := strings.Cut(rest, "/")
	if !ok || change == archiveName {
		return "", false
	}
	rest, ok = strings.CutPrefix(rest, "specs/")
	if !ok || path.Base(rest) != "spec.md" {
		return "", false
	}
	return canonicalDir + "/" + rest, true
}

// buildIndex reads the canonical spec files and the active change deltas
// whose canonical target matches specGlob.
func buildIndex(fsys fs.FS, specGlob string) (*index, error) {
	idx := &index{reqs: map[string]*Requirement{}, specFiles: map[string][]string{}, canonical: map[string]bool{}}
	canonical, err := globFiles(fsys, specGlob)
	if err != nil {
		return nil, fmt.Errorf("spec_glob: %w", err)
	}
	for _, f := range canonical {
		src, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		idx.specFiles[f] = []string{}
		idx.canonical[f] = true
		spans, err := requirementSpans(src)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", f, err)
		}
		for _, s := range spans {
			key := refKey(f, s.Title)
			if prev, dup := idx.reqs[key]; dup {
				idx.problems = append(idx.problems, problem{
					Rule:    RuleDuplicateRequirement,
					File:    f,
					Line:    s.Start,
					Ref:     key,
					Message: fmt.Sprintf("duplicate requirement %q (first defined on line %d)", s.Title, prev.Line),
				})
				continue
			}
			idx.reqs[key] = &Requirement{Key: key, SpecFile: f, Title: s.Title, Source: f, Line: s.Start}
			idx.specFiles[f] = append(idx.specFiles[f], key)
		}
	}
	deltas, err := globFiles(fsys, changesDir+"/*/specs/**/spec.md")
	if err != nil {
		return nil, err
	}
	for _, d := range deltas {
		target, ok := deltaTarget(d)
		if !ok {
			continue
		}
		if match, _ := matchGlob(specGlob, target); !match {
			continue
		}
		src, err := fs.ReadFile(fsys, d)
		if err != nil {
			return nil, err
		}
		spans, err := requirementSpans(src)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", d, err)
		}
		for _, s := range spans {
			// A REMOVED section stays unindexed: until the delta syncs, the
			// canonical requirement it names is still in force.
			if s.Op != opAdded && s.Op != opModified {
				continue
			}
			key := refKey(target, s.Title)
			if _, ok := idx.reqs[key]; ok {
				continue
			}
			idx.reqs[key] = &Requirement{Key: key, SpecFile: target, Title: s.Title, Source: d, Line: s.Start}
			idx.specFiles[target] = append(idx.specFiles[target], key)
		}
	}
	return idx, nil
}

// globFiles lists the regular files under fsys matching the repo-relative
// pattern, sorted. A pattern whose literal prefix does not exist matches
// nothing; .git directories are never walked.
func globFiles(fsys fs.FS, pattern string) ([]string, error) {
	if err := validateGlob(pattern); err != nil {
		return nil, err
	}
	root := globRoot(pattern)
	if _, err := fs.Stat(fsys, root); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if ok, _ := matchGlob(pattern, p); ok {
			out = append(out, p)
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// validateGlob refuses an empty, absolute, backslashed, `..`-climbing or
// malformed pattern.
func validateGlob(pattern string) error {
	if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, `\`) {
		return fmt.Errorf("glob %q must be a non-empty repo-relative pattern", pattern)
	}
	for seg := range strings.SplitSeq(pattern, "/") {
		if seg == ".." || seg == "" {
			return fmt.Errorf("glob %q must be a clean repo-relative pattern", pattern)
		}
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("glob %q: %w", pattern, err)
		}
	}
	return nil
}

// globRoot is the pattern's leading literal directory ("." when none).
func globRoot(pattern string) string {
	segs := strings.Split(pattern, "/")
	var lit []string
	for _, s := range segs[:len(segs)-1] {
		if strings.ContainsAny(s, `*?[`) {
			break
		}
		lit = append(lit, s)
	}
	if len(lit) == 0 {
		return "."
	}
	return strings.Join(lit, "/")
}

// matchGlob matches a slash-separated path against a pattern in which a
// whole `**` segment matches zero or more segments and every other segment
// follows path.Match.
func matchGlob(pattern, name string) (bool, error) {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegs(pat, name []string) (bool, error) {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(name); i++ {
				if ok, err := matchSegs(pat[1:], name[i:]); ok || err != nil {
					return ok, err
				}
			}
			return false, nil
		}
		if len(name) == 0 {
			return false, nil
		}
		ok, err := path.Match(pat[0], name[0])
		if !ok || err != nil {
			return false, err
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0, nil
}
