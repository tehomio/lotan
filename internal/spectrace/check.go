// check.go is the bidirectional engine: it resolves test bindings against the
// requirement index, maps a diff base onto added, modified and removed
// requirements, and assembles the deterministic Report. doc.go owns this
// package's doc comment; the blank line below keeps this header out of
// package-doc position.

package spectrace

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Schema names the Report document.
const Schema = "lotan.spec.check/v1"

// Coverage modes and the default spec glob.
const (
	CoverageDiff    = "diff"
	CoverageAll     = "all"
	DefaultSpecGlob = "openspec/specs/**/spec.md"
)

// Exit codes.
const (
	ExitClean    = 0 // no findings
	ExitFindings = 1 // coverage, dangling, drift or malformed-annotation findings
	ExitError    = 2 // invalid options, unreadable repository, or git error
)

// SeverityError is the only severity; every finding fails the check.
const SeverityError = "error"

// Finding rules.
const (
	// RuleDanglingRef: a reference or waiver names no indexed requirement.
	RuleDanglingRef = "dangling-ref"
	// RuleSpecDrift: a test still binds a REMOVED requirement, or binds a
	// MODIFIED one from an unchanged, un-reviewed file.
	RuleSpecDrift = "spec-drift"
	// RuleUncoveredRequirement: a requirement in scope has no linked test
	// and no waiver.
	RuleUncoveredRequirement = "uncovered-requirement"
	// RuleUncoveredSpecFile: under RequireEverySpec, a spec file has no
	// linked test and not every requirement in it is waived.
	RuleUncoveredSpecFile = "uncovered-spec-file"
	// RuleInvalidWaiver: a waiver without a reason, without a reference, or
	// listed twice in the waiver file.
	RuleInvalidWaiver = "invalid-waiver"
	// RuleInvalidAnnotation: an empty drift-review id or a SpecRefs value
	// that is not a string literal.
	RuleInvalidAnnotation = "invalid-annotation"
	// RuleDuplicateRequirement: a canonical spec file defines more than one
	// `### Requirement:` heading with the same normalized title.
	RuleDuplicateRequirement = "duplicate-requirement"
	// RuleParse: a Go test file that does not parse.
	RuleParse = "parse"
)

// GitFunc runs git in the checked repository and returns its stdout.
type GitFunc func(args ...string) ([]byte, error)

// Options is one check's inputs.
type Options struct {
	// FS is the repository tree, rooted at the repository root.
	FS fs.FS
	// Git runs git in the repository; needed only with DiffBase.
	Git GitFunc
	// SpecGlob selects the canonical spec files; empty means
	// DefaultSpecGlob.
	SpecGlob string
	// TestGlobs select the test files scanned for bindings.
	TestGlobs []string
	// WaiverFile is the optional repo-relative TOML waiver file.
	WaiverFile string
	// DiffBase, when set, scopes drift and diff coverage to
	// <DiffBase>...HEAD; empty disables diff-scoped checks.
	DiffBase string
	// CoverageMode is CoverageDiff (the default) or CoverageAll.
	CoverageMode string
	// RequireEverySpec demands a linked test (or a fully waived file) for
	// every spec file.
	RequireEverySpec bool
}

// Finding is one check result.
type Finding struct {
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	SpecRef  string `json:"spec_ref,omitempty"`
	Message  string `json:"message"`
}

// Report is the "lotan.spec.check/v1" document.
type Report struct {
	Schema              string    `json:"schema"`
	Enabled             bool      `json:"enabled"`
	Skipped             bool      `json:"skipped"`
	CoverageMode        string    `json:"coverage_mode"`
	RequireEverySpec    bool      `json:"require_every_spec"`
	DiffBase            string    `json:"diff_base"`
	SpecsTotal          int       `json:"specs_total"`
	SpecsCovered        int       `json:"specs_covered"`
	SpecsWaived         int       `json:"specs_waived"`
	RequirementsTotal   int       `json:"requirements_total"`
	RequirementsCovered int       `json:"requirements_covered"`
	RequirementsWaived  int       `json:"requirements_waived"`
	Findings            []Finding `json:"findings"`
	ExitCode            int       `json:"exit_code"`
}

// SkippedReport is the document for a check that did not run because spec
// tests are disabled.
func SkippedReport() Report {
	return Report{Schema: Schema, Skipped: true, Findings: []Finding{}, ExitCode: ExitClean}
}

// Check runs every check. An error means the repository could not be
// checked at all; the returned Report then carries ExitError.
func Check(o Options) (Report, error) {
	if o.CoverageMode == "" {
		o.CoverageMode = CoverageDiff
	}
	if o.SpecGlob == "" {
		o.SpecGlob = DefaultSpecGlob
	}
	r := Report{Schema: Schema, Enabled: true, CoverageMode: o.CoverageMode, RequireEverySpec: o.RequireEverySpec,
		DiffBase: o.DiffBase, Findings: []Finding{}}
	if err := run(o, &r); err != nil {
		r.ExitCode = ExitError
		return r, err
	}
	return r, nil
}

// checker is one run's resolved state.
type checker struct {
	o       Options
	idx     *index
	diff    *diffScope
	linked  map[string][]binding // key -> test references
	waived  map[string]bool
	review  map[string]bool // test file -> drift reviewed
	report  *Report
	drifted map[string]bool // "<key>\x00<file>" already reported
}

func run(o Options, r *Report) error {
	if o.FS == nil {
		return errors.New("no repository filesystem")
	}
	if o.CoverageMode != CoverageDiff && o.CoverageMode != CoverageAll {
		return fmt.Errorf("coverage_mode %q must be %q or %q", o.CoverageMode, CoverageDiff, CoverageAll)
	}
	for _, g := range append([]string{o.SpecGlob}, o.TestGlobs...) {
		if err := validateGlob(g); err != nil {
			return err
		}
	}
	idx, err := buildIndex(o.FS, o.SpecGlob)
	if err != nil {
		return err
	}
	c := &checker{o: o, idx: idx, linked: map[string][]binding{}, waived: map[string]bool{}, review: map[string]bool{},
		report: r, drifted: map[string]bool{}}
	c.problems(idx.problems)

	bindings, err := c.scanTests()
	if err != nil {
		return err
	}
	if o.WaiverFile != "" {
		ws, problems, err := loadWaivers(o.FS, o.WaiverFile)
		if err != nil {
			return err
		}
		c.problems(problems)
		bindings = append(bindings, ws...)
	}
	if o.DiffBase != "" {
		if c.diff, err = loadDiff(o.Git, o.DiffBase, o.SpecGlob); err != nil {
			return err
		}
	}
	for _, b := range bindings {
		c.resolve(b)
	}
	c.coverage()
	finish(r)
	return nil
}

// scanTests reads every file matched by the test globs once.
func (c *checker) scanTests() ([]binding, error) {
	files := map[string]bool{}
	for _, g := range c.o.TestGlobs {
		matched, err := globFiles(c.o.FS, g)
		if err != nil {
			return nil, fmt.Errorf("test_globs: %w", err)
		}
		for _, f := range matched {
			files[f] = true
		}
	}
	var out []binding
	for _, f := range slices.Sorted(maps.Keys(files)) {
		src, err := fs.ReadFile(c.o.FS, f)
		if err != nil {
			return nil, err
		}
		s, err := scanTestFile(f, src)
		if err != nil {
			return nil, err
		}
		c.problems(s.Problems)
		c.review[f] = s.DriftReviewed
		out = append(out, s.Bindings...)
	}
	return out, nil
}

func (c *checker) problems(ps []problem) {
	for _, p := range ps {
		c.add(Finding{Rule: p.Rule, File: p.File, Line: p.Line, SpecRef: p.Ref, Message: p.Message})
	}
}

func (c *checker) add(f Finding) {
	f.Severity = SeverityError
	c.report.Findings = append(c.report.Findings, f)
}

// resolve applies Test -> Spec to one binding and records what it covers.
func (c *checker) resolve(b binding) {
	what := "@spec-ref"
	if b.Kind == kindWaiver {
		what = "waiver"
	}
	key, ok := parseRef(b.Raw)
	if !ok {
		c.add(Finding{Rule: RuleDanglingRef, File: b.File, Line: b.Line, SpecRef: b.Raw,
			Message: fmt.Sprintf("%s %q must be <spec-file>#<Requirement Title>", what, b.Raw)})
		return
	}
	op := c.diffOp(key)
	if b.Kind == kindRef && op == opRemoved {
		c.drift(key, b, "is REMOVED but still referenced; retire or rebind the test")
		return
	}
	req := c.idx.reqs[key]
	if req == nil {
		file, title, _ := strings.Cut(key, "#")
		msg := fmt.Sprintf("%s %s: %s has no `### Requirement: %s` heading", what, key, file, title)
		if _, known := c.idx.specFiles[file]; !known {
			msg = fmt.Sprintf("%s %s: no spec file %s matched by spec_glob %s", what, key, file, c.o.SpecGlob)
		}
		c.add(Finding{Rule: RuleDanglingRef, File: b.File, Line: b.Line, SpecRef: key, Message: msg})
		return
	}
	if b.Kind == kindWaiver {
		c.waived[key] = true
		return
	}
	c.linked[key] = append(c.linked[key], b)
	if op == opModified && !c.diff.changed[b.File] && !c.review[b.File] {
		c.drift(key, b, "is MODIFIED but the referencing test file is unchanged; update the test or add `@spec-drift-reviewed: <change-or-pr>`")
	}
}

// drift reports one spec-drift finding per (requirement, test file).
func (c *checker) drift(key string, b binding, what string) {
	id := key + "\x00" + b.File
	if c.drifted[id] {
		return
	}
	c.drifted[id] = true
	c.add(Finding{Rule: RuleSpecDrift, File: b.File, Line: b.Line, SpecRef: key,
		Message: fmt.Sprintf("requirement %s %s", key, what)})
}

// diffOp is the diff's operation on key, "" without a diff base.
func (c *checker) diffOp(key string) string {
	if c.diff == nil {
		return ""
	}
	return c.diff.ops[key]
}

// coverage applies Spec -> Test and fills the report's counters.
func (c *checker) coverage() {
	r := c.report
	// Only canonical requirements are in play, in either coverage mode and
	// with or without a diff base: an unarchived planning delta describes work
	// not built yet, so it neither adds to nor (via REMOVED) subtracts from
	// them until it is synced into the canonical specs. universe is a presence
	// set: excluded requirements are absent, not false.
	universe := map[string]bool{}
	for key, req := range c.idx.reqs {
		if req.Source == req.SpecFile {
			universe[key] = true
		}
	}
	covered := func(key string) bool { return len(c.linked[key]) > 0 }
	for key := range universe {
		r.RequirementsTotal++
		switch {
		case covered(key):
			r.RequirementsCovered++
		case c.waived[key]:
			r.RequirementsWaived++
		}
	}

	inScope := map[string]bool{}
	switch {
	case c.o.CoverageMode == CoverageAll:
		inScope = universe
	case c.diff != nil:
		for key, op := range c.diff.ops {
			if (op == opAdded || op == opModified) && universe[key] {
				inScope[key] = true
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(inScope)) {
		if covered(key) || c.waived[key] {
			continue
		}
		req := c.idx.reqs[key]
		c.add(Finding{Rule: RuleUncoveredRequirement, File: req.Source, Line: req.Line, SpecRef: key,
			Message: fmt.Sprintf("requirement %s has no linked test (@spec-ref or Scenario SpecRefs) and no waiver", key)})
	}

	for _, file := range slices.Sorted(maps.Keys(c.idx.specFiles)) {
		if !c.idx.canonical[file] {
			continue // a delta-only capability is not a spec file until synced
		}
		var keys []string
		for _, k := range c.idx.specFiles[file] {
			if universe[k] {
				keys = append(keys, k)
			}
		}
		r.SpecsTotal++
		linked := slices.ContainsFunc(keys, covered)
		allWaived := len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool { return !c.waived[k] })
		switch {
		case linked:
			r.SpecsCovered++
		case allWaived:
			r.SpecsWaived++
		case c.o.RequireEverySpec && len(keys) > 0:
			c.add(Finding{Rule: RuleUncoveredSpecFile, File: file,
				Message: fmt.Sprintf("spec file %s has no linked test and %d of its %d requirements are unwaived", file, countUnwaived(keys, c.waived), len(keys))})
		}
	}
}

func countUnwaived(keys []string, waived map[string]bool) int {
	n := 0
	for _, k := range keys {
		if !waived[k] {
			n++
		}
	}
	return n
}

// finish sorts the findings and sets the exit code.
func finish(r *Report) {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		if a.SpecRef != b.SpecRef {
			return a.SpecRef < b.SpecRef
		}
		return a.Message < b.Message
	})
	r.ExitCode = ExitClean
	if len(r.Findings) > 0 {
		r.ExitCode = ExitFindings
	}
}

// diffScope is what <base>...HEAD changed.
type diffScope struct {
	// changed are the paths the branch changed.
	changed map[string]bool
	// ops maps a requirement key to ADDED, MODIFIED or REMOVED.
	ops map[string]string
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// loadDiff classifies the requirements <base>...HEAD touched in canonical spec
// files (those matching specGlob) by comparing the merge base's and HEAD's
// sections. Unarchived planning deltas under openspec/changes/ are ignored
// until they are synced into the canonical specs (as internal/itaudit does):
// they stay indexed by buildIndex so @spec-ref bindings to them resolve, but a
// planning-only diff has no ADDED, MODIFIED or REMOVED requirement to cover.
func loadDiff(git GitFunc, base, specGlob string) (*diffScope, error) {
	if git == nil {
		return nil, errors.New("a diff base needs git")
	}
	mbOut, err := git("merge-base", base, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("diff base %s: %w", base, err)
	}
	mb := strings.TrimSpace(string(mbOut))
	namesOut, err := git("diff", "--name-only", "--no-renames", mb, "HEAD")
	if err != nil {
		return nil, err
	}
	d := &diffScope{changed: map[string]bool{}, ops: map[string]string{}}
	for n := range strings.SplitSeq(strings.TrimSpace(string(namesOut)), "\n") {
		if n != "" {
			d.changed[n] = true
		}
	}
	args := []string{"diff", "-U0", "--no-renames", "--no-color", mb, "HEAD", "--"}
	if root := globRoot(specGlob); root != "." {
		args = append(args, root)
	}
	hunksOut, err := git(args...)
	if err != nil {
		return nil, err
	}
	hunks, err := parseUnifiedZero(hunksOut)
	if err != nil {
		return nil, err
	}
	for _, file := range slices.Sorted(maps.Keys(hunks)) {
		h := hunks[file]
		if ok, _ := matchGlob(specGlob, file); ok {
			if err := d.canonical(git, mb, file, h); err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}

// canonical classifies one canonical spec file's touched requirements.
func (d *diffScope) canonical(git GitFunc, mb, file string, h *changedLines) error {
	baseSpans, err := requirementSpans(gitShow(git, mb, file))
	if err != nil {
		return fmt.Errorf("scan %s at %s: %w", file, mb, err)
	}
	headSpans, err := requirementSpans(gitShow(git, "HEAD", file))
	if err != nil {
		return fmt.Errorf("scan %s at HEAD: %w", file, err)
	}
	inBase, inHead := map[string]bool{}, map[string]bool{}
	for _, s := range baseSpans {
		inBase[s.Title] = true
	}
	for _, s := range headSpans {
		inHead[s.Title] = true
	}
	touched := titlesAt(baseSpans, h.Old)
	touched = append(touched, titlesAt(headSpans, h.New)...)
	for _, s := range touched {
		op := opModified
		switch {
		case !inBase[s.Title]:
			op = opAdded
		case !inHead[s.Title]:
			op = opRemoved
		}
		d.set(refKey(file, s.Title), op)
	}
	return nil
}

// set records op for key, keeping the strongest of REMOVED, MODIFIED and
// ADDED when one requirement is touched more than once.
func (d *diffScope) set(key, op string) {
	rank := map[string]int{opAdded: 1, opModified: 2, opRemoved: 3}
	if rank[op] > rank[d.ops[key]] {
		d.ops[key] = op
	}
}

// changedLines is one file's -U0 hunks: the changed line numbers on each side.
type changedLines struct{ Old, New []int }

// parseUnifiedZero reads `git diff -U0` output into per-file changed lines,
// keyed by the new path (the old path for a deletion).
func parseUnifiedZero(diff []byte) (map[string]*changedLines, error) {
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
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan diff: %w", err)
	}
	return out, nil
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

// titlesAt is the spans containing any of lines, each once.
func titlesAt(spans []span, lines []int) []span {
	var out []span
	for _, s := range spans {
		for _, l := range lines {
			if l >= s.Start && l <= s.End {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// gitShow is a path's content at rev; a path missing there is empty.
func gitShow(git GitFunc, rev, p string) []byte {
	out, err := git("show", rev+":"+p)
	if err != nil {
		return nil
	}
	return out
}

// RepoGit runs git -C root, ignoring any GIT_DIR / GIT_WORK_TREE /
// GIT_INDEX_FILE inherited from a hook, which would point it elsewhere.
func RepoGit(root string) GitFunc {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
			}
			return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return out, nil
	}
}
