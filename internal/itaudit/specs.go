// specs.go indexes OpenSpec requirements, resolves scenario bindings, and
// maps a branch's spec diff onto the scenarios bound to it. doc.go owns this
// package's doc comment; the blank line below keeps this header out of
// package-doc position.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Spec layout and the binding vocabulary.
const (
	specsDir = "openspec/specs/lotan"
)

var (
	idPattern       = regexp.MustCompile(`^IT-[A-Z][A-Z0-9]*-[0-9]{2,}$`)
	beadPattern     = regexp.MustCompile(`^lotan-[a-z0-9.]+$`)
	specFilePattern = regexp.MustCompile(`^openspec/specs/lotan/[a-z0-9-]+(?:/[a-z0-9-]+)*/spec\.md$`)
	reqHeading      = regexp.MustCompile(`^###\s+Requirement:\s*(.*?)\s*$`)
	hunkHeader      = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

	// boundaries are the Scenario.Boundary values; "harness" is the suite's
	// own self-verification.
	boundaries = []string{"conductor", "hub", "supervisor", "isolation", "trust", "throttle", "live", "harness"}
	// invariantClasses prefix an Invariant: "<class>:<name>".
	invariantClasses = []string{"wiring", "concurrency", "isolation", "resilience", "compat"}
)

// normalizeTitle collapses a requirement title's whitespace.
func normalizeTitle(s string) string { return strings.Join(strings.Fields(s), " ") }

// refKey is the normalized "<file>#<title>" a SpecRef resolves to.
func refKey(file, title string) string { return file + "#" + normalizeTitle(title) }

// span is one requirement section: its heading line through its last line.
type span struct {
	Title      string
	Start, End int // 1-based, inclusive
}

// requirementSpans splits a spec into its `### Requirement:` sections. A
// section ends at its last non-blank line before the next requirement, any
// level-1/2 heading, or EOF, so blank separator lines belong to no section
// (a -U0 hunk adding/removing a neighbour with its separator must not touch
// this one); fenced code is never a heading.
func requirementSpans(src []byte) []span {
	var spans []span
	lastNonBlank := 0
	closeOpen := func() {
		if n := len(spans); n > 0 && spans[n-1].End == 0 {
			spans[n-1].End = lastNonBlank
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line, fenced := 0, false
	for sc.Scan() {
		line++
		text := sc.Text()
		trimmed := strings.TrimSpace(text)
		if trimmed != "" && !isSectionBoundary(text, fenced) {
			lastNonBlank = line
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if m := reqHeading.FindStringSubmatch(text); m != nil {
			closeOpen()
			lastNonBlank = line
			spans = append(spans, span{Title: normalizeTitle(m[1]), Start: line})
			continue
		}
		if strings.HasPrefix(text, "# ") || strings.HasPrefix(text, "## ") {
			closeOpen()
		}
	}
	closeOpen()
	return spans
}

// isSectionBoundary reports whether an unfenced line closes the open section.
func isSectionBoundary(text string, fenced bool) bool {
	if fenced {
		return false
	}
	return reqHeading.MatchString(text) || strings.HasPrefix(text, "# ") || strings.HasPrefix(text, "## ")
}

// specIndex maps each canonical spec file to its requirement titles.
type specIndex map[string]map[string]bool

// indexSpecs reads every openspec/specs/lotan/<path>/spec.md and active change
// deltas under openspec/changes/<change>/specs/lotan/<path>/spec.md (excluding
// archive/ and ## REMOVED Requirements sections) so SpecRefs to in-flight
// change requirements resolve before archive, matching internal/spectrace.
func indexSpecs(fsys fs.FS) (specIndex, error) {
	var files []string
	err := fs.WalkDir(fsys, specsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == specsDir {
				return fs.SkipAll
			}
			return err
		}
		if d.Type().IsRegular() && specFilePattern.MatchString(path) {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	index := specIndex{}
	for _, f := range files {
		src, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		titles := map[string]bool{}
		for _, s := range requirementSpans(src) {
			titles[s.Title] = true
		}
		index[f] = titles
	}
	const changesDir = "openspec/changes"
	var deltas []string
	err = fs.WalkDir(fsys, changesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == changesDir {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() && path == changesDir+"/archive" {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rest, ok := strings.CutPrefix(path, changesDir+"/")
		if !ok {
			return nil
		}
		change, tail, ok := strings.Cut(rest, "/")
		if !ok || change == "" || change == "archive" {
			return nil
		}
		capSpec, ok := strings.CutPrefix(tail, "specs/")
		if !ok {
			return nil
		}
		if specFilePattern.MatchString("openspec/specs/" + capSpec) {
			deltas = append(deltas, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(deltas)
	for _, d := range deltas {
		rest, ok := strings.CutPrefix(d, changesDir+"/")
		if !ok {
			continue
		}
		change, tail, ok := strings.Cut(rest, "/")
		if !ok || change == "" || change == "archive" {
			continue
		}
		capSpec, ok := strings.CutPrefix(tail, "specs/")
		if !ok {
			continue
		}
		target := "openspec/specs/" + capSpec
		src, err := fs.ReadFile(fsys, d)
		if err != nil {
			return nil, err
		}
		titles := index[target]
		if titles == nil {
			titles = map[string]bool{}
			index[target] = titles
		}
		for _, title := range activeDeltaTitles(src) {
			titles[title] = true
		}
	}
	return index, nil
}

// activeDeltaTitles returns normalized requirement titles from ADDED/MODIFIED
// (non-REMOVED) sections of a change delta spec.
func activeDeltaTitles(src []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	fenced, removed := false, false
	for sc.Scan() {
		text := sc.Text()
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if strings.HasPrefix(text, "## ") {
			h := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(text, "## ")))
			removed = strings.HasPrefix(h, "removed ")
			continue
		}
		if removed {
			continue
		}
		if m := reqHeading.FindStringSubmatch(text); m != nil {
			out = append(out, normalizeTitle(m[1]))
		}
	}
	return out
}

// parseRef splits a SpecRef into its file and normalized title.
func parseRef(ref string) (file, title string, ok bool) {
	file, title, ok = strings.Cut(ref, "#")
	return file, normalizeTitle(title), ok && specFilePattern.MatchString(file) && normalizeTitle(title) != ""
}

// checkScenarios validates each scenario's metadata and binding.
func checkScenarios(scenarios []scenario, index specIndex) []Finding {
	var out []Finding
	seen := map[string]scenario{}
	for _, s := range scenarios {
		bad := func(rule, format string, args ...any) {
			f := Finding{Severity: SeverityError, Rule: rule, File: s.File, Line: s.Line, Message: fmt.Sprintf(format, args...)}
			if s.ID != "" {
				f.Scenarios = []string{s.ID}
			}
			out = append(out, f)
		}
		for _, p := range s.problems {
			bad(RuleMetadata, "%s", p)
		}
		if s.ID == "" && len(s.problems) > 0 {
			continue
		}
		if !idPattern.MatchString(s.ID) {
			bad(RuleMetadata, "ID %q must match %s", s.ID, idPattern)
		} else if prev, dup := seen[s.ID]; dup {
			bad(RuleMetadata, "duplicate scenario ID %s, first registered at %s:%d", s.ID, prev.File, prev.Line)
		} else {
			seen[s.ID] = s
		}
		if !slices.Contains(boundaries, s.Boundary) {
			bad(RuleMetadata, "Boundary %q must be one of %s", s.Boundary, strings.Join(boundaries, ", "))
		}
		if s.Bead != "" && !beadPattern.MatchString(s.Bead) {
			bad(RuleMetadata, "RegressionBead %q must match %s", s.Bead, beadPattern)
		}
		if len(s.SpecRefs) == 0 && s.Invariant == "" {
			bad(RuleSpecRef, "scenario binds neither SpecRefs nor an Invariant")
		}
		if s.Invariant != "" {
			class, name, ok := strings.Cut(s.Invariant, ":")
			if !ok || strings.TrimSpace(name) == "" || !slices.Contains(invariantClasses, class) {
				bad(RuleSpecRef, "Invariant %q must be <class>:<name> with class one of %s", s.Invariant, strings.Join(invariantClasses, ", "))
			}
		}
		for _, ref := range s.SpecRefs {
			file, title, ok := parseRef(ref)
			switch {
			case !ok:
				bad(RuleSpecRef, "SpecRef %q must be %s/<path>/spec.md#<Requirement Title>", ref, specsDir)
			case index[file] == nil:
				bad(RuleSpecRef, "SpecRef %q: no spec file %s", ref, file)
			case !index[file][title]:
				bad(RuleSpecRef, "SpecRef %q: %s has no `### Requirement: %s` heading", ref, file, title)
			}
		}
		for _, ack := range s.Acks {
			if ack == "" {
				bad(RuleMetadata, "itaudit:drift-reviewed= needs a change or PR id")
			}
		}
	}
	return out
}

// changedLines is one file's -U0 hunks: the changed line numbers on each side.
type changedLines struct{ Old, New []int }

// parseUnifiedZero reads `git diff -U0` output into per-file changed lines,
// keyed by the new path (the old path for a deletion).
func parseUnifiedZero(diff []byte) map[string]*changedLines {
	out := map[string]*changedLines{}
	var cur *changedLines
	var oldPath string
	sc := bufio.NewScanner(bytes.NewReader(diff))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			cur, oldPath = nil, ""
		case strings.HasPrefix(line, "--- "):
			oldPath = strings.TrimPrefix(strings.TrimPrefix(line, "--- "), "a/")
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/")
			if p == "/dev/null" {
				p = oldPath
			}
			cur = &changedLines{}
			out[p] = cur
		default:
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil || cur == nil {
				continue
			}
			cur.Old = append(cur.Old, lineRange(m[1], m[2])...)
			cur.New = append(cur.New, lineRange(m[3], m[4])...)
		}
	}
	return out
}

// lineRange expands a hunk's "start,count" (count defaults to 1).
func lineRange(start, count string) []int {
	s, _ := strconv.Atoi(start)
	n := 1
	if count != "" {
		n, _ = strconv.Atoi(count)
	}
	out := make([]int, 0, n)
	for i := range n {
		out = append(out, s+i)
	}
	return out
}

// titlesAt is the set of requirement titles whose spans contain any line.
func titlesAt(spans []span, lines []int) map[string]bool {
	out := map[string]bool{}
	for _, l := range lines {
		for _, s := range spans {
			if l >= s.Start && l <= s.End {
				out[s.Title] = true
			}
		}
	}
	return out
}

// gitShow is a path's content at rev; a path missing there is empty.
func gitShow(git gitFunc, rev, p string) []byte {
	out, err := git("show", rev+":"+p)
	if err != nil {
		return nil
	}
	return out
}

// checkDrift maps <base>...HEAD's canonical spec changes onto bound scenarios:
// a REMOVED requirement a scenario still binds is an error, and so is a
// MODIFIED one whose bound scenario file the branch did not change. Unarchived
// planning deltas under openspec/changes/ are ignored until they are synced
// into openspec/specs/lotan/. The `// itaudit:drift-reviewed=<id>`
// acknowledgement on a Register call is the minimal such change when an
// existing scenario already covers the new text.
func checkDrift(git gitFunc, base string, scenarios []scenario) ([]Finding, error) {
	if git == nil {
		return nil, fmt.Errorf("-diff-base needs git")
	}
	mbOut, err := git("merge-base", base, "HEAD")
	if err != nil {
		return nil, err
	}
	mb := strings.TrimSpace(string(mbOut))
	namesOut, err := git("diff", "--name-only", "--no-renames", mb, "HEAD")
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for n := range strings.SplitSeq(strings.TrimSpace(string(namesOut)), "\n") {
		if n != "" {
			changed[n] = true
		}
	}
	hunksOut, err := git("diff", "-U0", "--no-renames", "--no-color", mb, "HEAD", "--", specsDir)
	if err != nil {
		return nil, err
	}

	modified, removed := map[string]string{}, map[string]string{} // ref -> where
	hunks := parseUnifiedZero(hunksOut)
	for _, file := range slices.Sorted(maps.Keys(hunks)) {
		if !specFilePattern.MatchString(file) {
			continue
		}
		baseSpans := requirementSpans(gitShow(git, mb, file))
		headSpans := requirementSpans(gitShow(git, "HEAD", file))
		touched := titlesAt(baseSpans, hunks[file].Old)
		for t := range titlesAt(headSpans, hunks[file].New) {
			touched[t] = true
		}
		inHead := map[string]bool{}
		for _, s := range headSpans {
			inHead[s.Title] = true
		}
		for _, s := range baseSpans {
			if !touched[s.Title] {
				continue
			}
			if inHead[s.Title] {
				modified[refKey(file, s.Title)] = file
			} else {
				removed[refKey(file, s.Title)] = file
			}
		}
	}

	type hit struct {
		ids   []string
		files []string
	}
	modHits, remHits := map[string]*hit{}, map[string]*hit{}
	add := func(hits map[string]*hit, ref string, s scenario) {
		h := hits[ref]
		if h == nil {
			h = &hit{}
			hits[ref] = h
		}
		h.ids = append(h.ids, s.ID)
		if !slices.Contains(h.files, s.File) {
			h.files = append(h.files, s.File)
		}
	}
	for _, s := range scenarios {
		for _, ref := range s.SpecRefs {
			file, title, ok := parseRef(ref)
			if !ok {
				continue
			}
			key := refKey(file, title)
			if _, ok := removed[key]; ok {
				add(remHits, key, s)
			} else if _, ok := modified[key]; ok && !changed[s.File] {
				add(modHits, key, s)
			}
		}
	}
	var out []Finding
	for _, ref := range slices.Sorted(maps.Keys(remHits)) {
		h := remHits[ref]
		sort.Strings(h.ids)
		out = append(out, Finding{Severity: SeverityError, Rule: RuleSpecDrift, File: removed[ref], Scenarios: h.ids,
			Message: fmt.Sprintf("requirement %s is REMOVED but still bound by %s; retire or rebind the scenario in this branch", ref, strings.Join(h.files, ", "))})
	}
	for _, ref := range slices.Sorted(maps.Keys(modHits)) {
		h := modHits[ref]
		sort.Strings(h.ids)
		out = append(out, Finding{Severity: SeverityError, Rule: RuleSpecDrift, File: modified[ref], Scenarios: h.ids,
			Message: fmt.Sprintf("requirement %s is MODIFIED but bound scenario file(s) %s are unchanged; update the scenario or add `// itaudit:drift-reviewed=<change-or-pr>` to its Register call", ref, strings.Join(h.files, ", "))})
	}
	return out, nil
}
