package speclint

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/mdstruct"
)

// DefaultSpecGlob is the default repository-relative glob selecting canonical
// OpenSpec specification files.
const DefaultSpecGlob = "openspec/specs/**/spec.md"

// DefaultMaxFileBytes is the default per-file read cap (1 MiB, matching
// specstd's built-in limits.max_file_bytes).
const DefaultMaxFileBytes = 1 << 20

// Options configures a Lint run.
type Options struct {
	// SpecGlob overrides DefaultSpecGlob in repository mode. Ignored in
	// single-file mode.
	SpecGlob string
	// MaxFileBytes overrides DefaultMaxFileBytes when > 0.
	MaxFileBytes int
}

// rootSkipDirs are skipped only when directly under the repository root so
// valid spec capability names such as openspec/specs/billing/vendor/spec.md
// are never silently ignored.
var rootSkipDirs = map[string]bool{
	".worktrees":   true,
	"node_modules": true,
	"vendor":       true,
}

var (
	errTooLarge   = errors.New("file exceeds max_file_bytes")
	errNotRegular = errors.New("not a regular file")

	purposeHeadingRE  = regexp.MustCompile(`^##\s+Purpose\s*$`)
	reqsHeadingRE     = regexp.MustCompile(`^##\s+Requirements\s*$`)
	reqHeadingRE      = regexp.MustCompile(`^###\s+Requirement:\s*(.*?)\s*$`)
	scenarioHeadingRE = regexp.MustCompile(`^####\s+Scenario:\s*(.*?)\s*$`)
	kebabSegmentRE    = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

	pemPrivateKeyRE = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	// vaultLegacyRE matches the token body; secretLeakLine verifies the
	// preceding byte is not in [A-Za-z0-9._-] (Go RE2 has no lookbehind).
	vaultLegacyRE = regexp.MustCompile(`s\.[A-Za-z0-9]{24}\b`)
	staticTokenRE = regexp.MustCompile(`hvs\.[A-Za-z0-9_-]{20,}|ghp_[A-Za-z0-9]{36}|glpat-[A-Za-z0-9_-]{20,}|AKIA[0-9A-Z]{16}|sk-ant-[A-Za-z0-9_-]{20,}`)
)

// Lint resolves target (either a repository root directory or a single spec.md
// file) and enforces all 7 locked machine rules strictly on canonical spec
// files. Invalid paths, invalid globs, unreadable or symlink-escaping files,
// and oversize files return a non-nil error (exit 2).
func Lint(target string, opts Options) (Report, error) {
	if strings.TrimSpace(target) == "" {
		return Report{}, fmt.Errorf("spec lint: target path is required")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return Report{}, fmt.Errorf("spec lint: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Report{}, fmt.Errorf("spec lint: %w", err)
	}
	maxBytes := opts.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}

	if info.IsDir() {
		specGlob := opts.SpecGlob
		if specGlob == "" {
			specGlob = DefaultSpecGlob
		}
		if err := ValidateGlob(specGlob); err != nil {
			return Report{}, fmt.Errorf("spec lint: %w", err)
		}
		rels, err := discoverSpecs(abs, specGlob)
		if err != nil {
			return Report{}, fmt.Errorf("spec lint: %w", err)
		}
		return lintTree(abs, ReportRepository, specGlob, rels, maxBytes)
	}

	root := RepoRoot(filepath.Dir(abs))
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return Report{}, fmt.Errorf("spec lint: %w", err)
	}
	return lintTree(root, ReportFile, "", []string{filepath.ToSlash(rel)}, maxBytes)
}

// RepoRoot returns the nearest ancestor of dir (dir included) holding a .git
// entry, or dir itself when none exists.
func RepoRoot(dir string) string {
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

// ValidateGlob refuses an empty, absolute, backslashed, `..`-climbing, or
// malformed repo-relative glob pattern.
func ValidateGlob(pattern string) error {
	if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, `\`) {
		return fmt.Errorf("spec_glob %q must be a non-empty repo-relative pattern", pattern)
	}
	for seg := range strings.SplitSeq(pattern, "/") {
		if seg == ".." || seg == "" {
			return fmt.Errorf("spec_glob %q must be a clean repo-relative pattern", pattern)
		}
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("spec_glob %q: %w", pattern, err)
		}
	}
	return nil
}

// MatchGlob matches a slash-separated path against a pattern where a whole
// `**` segment matches zero or more segments and every other segment follows
// path.Match.
func MatchGlob(pattern, name string) (bool, error) {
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

// discoverSpecs walks root for files matching specGlob, skipping .git at any
// depth and rootSkipDirs only directly under root, returning sorted
// repo-relative slash paths. It does not follow symlinked directories;
// symlinked files are returned and later checked through os.Root.
func discoverSpecs(root, specGlob string) ([]string, error) {
	startRel := globRoot(specGlob)
	startAbs := root
	if startRel != "." {
		startAbs = filepath.Join(root, filepath.FromSlash(startRel))
	}
	if _, err := os.Stat(startAbs); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rels []string
	err := filepath.WalkDir(startAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && (d.Name() == ".git" || (filepath.Dir(p) == root && rootSkipDirs[d.Name()])) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if ok, _ := MatchGlob(specGlob, slash); ok {
			rels = append(rels, slash)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(rels)
	return rels, nil
}

func lintTree(root, kind, specGlob string, rels []string, maxBytes int) (Report, error) {
	report := Report{
		Kind:     kind,
		Root:     root,
		SpecGlob: specGlob,
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return Report{}, fmt.Errorf("spec lint: %w", err)
	}
	defer func() { _ = r.Close() }()

	t := &tree{
		root:     r,
		report:   &report,
		maxBytes: maxBytes,
		anchors:  map[string]map[string]struct{}{},
	}
	for _, rel := range rels {
		if err := t.lintFile(rel); err != nil {
			return Report{}, fmt.Errorf("spec lint: %s: %w", rel, err)
		}
	}
	report.sort()
	return report, nil
}

type tree struct {
	root     *os.Root
	report   *Report
	maxBytes int
	anchors  map[string]map[string]struct{}
}

// ReadFile reads a regular file confined to root, bounded by maxBytes.
// Symlinks escaping root, non-regular files, unreadable files, and files
// larger than maxBytes return an error.
func ReadFile(root *os.Root, rel string, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	info, err := root.Stat(rel)
	if err != nil {
		return nil, trimPathError(err)
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("%w (%d > %d bytes)", errTooLarge, info.Size(), maxBytes)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, trimPathError(err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, trimPathError(err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w (> %d bytes)", errTooLarge, maxBytes)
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

// LineCount counts lines, including a final unterminated line.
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
	data, err := ReadFile(t.root, rel, t.maxBytes)
	if err != nil {
		t.anchors[rel] = nil
		return nil, false
	}
	a := mdstruct.Parse(data).Anchors
	t.anchors[rel] = a
	return a, true
}

func (t *tree) lintFile(rel string) error {
	f := File{Path: rel}
	if info, err := t.root.Lstat(rel); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		f.Symlink = true
	}
	data, err := ReadFile(t.root, rel, t.maxBytes)
	if err != nil {
		return err
	}
	f.Data = data
	f.Lines = LineCount(data)
	f.Bytes = len(data)
	f.Doc = mdstruct.Parse(data)

	parseSpecStructure(&f)

	// 1. sections-required
	t.checkSectionsRequired(&f)
	// 2. requirement-title-unique
	t.checkRequirementTitleUnique(&f)
	// 3. scenario-required
	t.checkScenarioRequired(&f)
	// 4. links-valid
	targets, linkFindings := mdstruct.LinkChecker{Root: t.root, Anchors: t.anchorsOf}.Check(rel, f.Doc, 0)
	f.Links = targets
	for _, lf := range linkFindings {
		t.report.add(Severity(lf.Severity), lf.Path, lf.Line, RuleLinksValid, "%s", lf.Message)
	}
	// 5. path-leak
	for _, pf := range mdstruct.CheckPathLeaks(rel, data) {
		t.report.add(Severity(pf.Severity), pf.Path, pf.Line, RulePathLeak, "%s", pf.Message)
	}
	// 6. secret-leak
	t.checkSecretLeaks(rel, data)
	// 7. path-kebab-case
	t.checkPathKebabCase(rel)

	t.report.Files = append(t.report.Files, f)
	return nil
}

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

func normalizeTitle(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func parseSpecStructure(f *File) {
	sc := bufio.NewScanner(bytes.NewReader(f.Data))
	sc.Buffer(make([]byte, 0, 64*1024), max(len(f.Data)+1024, 64*1024))

	var (
		fence       fenceTracker
		lineNum     int
		inPurpose   bool
		purposeText bool
		curReq      *Requirement
		curScen     *Scenario
		stmtLines   []string
	)

	closeScenario := func(endLine int) {
		if curScen != nil && curReq != nil {
			curScen.EndLine = endLine
			curReq.Scenarios = append(curReq.Scenarios, *curScen)
			curScen = nil
		}
	}
	closeReq := func(endLine int) {
		if curReq != nil {
			closeScenario(endLine)
			curReq.EndLine = endLine
			stmt := strings.TrimSpace(strings.Join(stmtLines, "\n"))
			curReq.StatementText = stmt
			curReq.StatementChars = utf8.RuneCountInString(stmt)
			f.Requirements = append(f.Requirements, *curReq)
			curReq = nil
			stmtLines = nil
		}
	}

	for sc.Scan() {
		lineNum++
		text := sc.Text()
		trimmed := strings.TrimSpace(text)

		if fence.update(text) {
			if inPurpose {
				purposeText = true
			}
			continue
		}
		if fence.inFence {
			if inPurpose && trimmed != "" {
				purposeText = true
			}
			continue
		}

		if purposeHeadingRE.MatchString(text) {
			closeReq(lineNum - 1)
			if !f.HasPurpose {
				f.HasPurpose = true
				f.PurposeLine = lineNum
			}
			inPurpose = true
			continue
		}
		if reqsHeadingRE.MatchString(text) {
			closeReq(lineNum - 1)
			inPurpose = false
			if !f.HasReqs {
				f.HasReqs = true
				f.ReqsLine = lineNum
			}
			continue
		}
		if m := reqHeadingRE.FindStringSubmatch(text); m != nil {
			closeReq(lineNum - 1)
			inPurpose = false
			curReq = &Requirement{
				Title: normalizeTitle(m[1]),
				Line:  lineNum,
			}
			stmtLines = nil
			continue
		}
		if m := scenarioHeadingRE.FindStringSubmatch(text); m != nil {
			if curReq != nil {
				closeScenario(lineNum - 1)
				curScen = &Scenario{
					Title: normalizeTitle(m[1]),
					Line:  lineNum,
				}
			}
			continue
		}
		if strings.HasPrefix(text, "# ") || strings.HasPrefix(text, "## ") {
			closeReq(lineNum - 1)
			inPurpose = false
			continue
		}

		if inPurpose && trimmed != "" {
			purposeText = true
		}
		if curReq != nil {
			if curScen != nil {
				curScen.BodyLines = append(curScen.BodyLines, Line{Number: lineNum, Text: text})
			} else {
				stmtLines = append(stmtLines, text)
			}
		}
	}
	closeReq(lineNum)
	if f.HasPurpose && !purposeText {
		f.PurposeEmpty = true
	}
}

func (t *tree) checkSectionsRequired(f *File) {
	if !f.HasPurpose {
		t.report.add(SeverityError, f.Path, 0, RuleSectionsRequired, "missing required ## Purpose section")
	} else if f.PurposeEmpty {
		t.report.add(SeverityError, f.Path, f.PurposeLine, RuleSectionsRequired, "## Purpose section must not be empty")
	}
	if !f.HasReqs {
		t.report.add(SeverityError, f.Path, 0, RuleSectionsRequired, "missing required ## Requirements section")
	}
}

func (t *tree) checkRequirementTitleUnique(f *File) {
	seen := make(map[string]int, len(f.Requirements))
	for _, req := range f.Requirements {
		if prevLine, dup := seen[req.Title]; dup {
			t.report.add(SeverityError, f.Path, req.Line, RuleRequirementTitleUnique,
				"duplicate requirement title %q (first defined on line %d)", req.Title, prevLine)
			continue
		}
		seen[req.Title] = req.Line
	}
}

func (t *tree) checkScenarioRequired(f *File) {
	for _, req := range f.Requirements {
		if len(req.Scenarios) == 0 {
			t.report.add(SeverityError, f.Path, req.Line, RuleScenarioRequired,
				"requirement %q must have at least one #### Scenario: block", req.Title)
		}
	}
}

func (t *tree) checkSecretLeaks(rel string, data []byte) {
	for i, line := range strings.Split(string(data), "\n") {
		if msg := detectSecretLeak(line); msg != "" {
			t.report.add(SeverityError, rel, i+1, RuleSecretLeak, "%s", msg)
		}
	}
}

func detectSecretLeak(line string) string {
	if pemPrivateKeyRE.MatchString(line) {
		return "contains a PEM private-key header"
	}
	if staticTokenRE.MatchString(line) {
		return "contains a token-shaped static credential"
	}
	for _, loc := range vaultLegacyRE.FindAllStringIndex(line, -1) {
		start := loc[0]
		if start == 0 || !isVaultTokenPrefixChar(line[start-1]) {
			return "contains a token-shaped static credential"
		}
	}
	return ""
}

func isVaultTokenPrefixChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-'
}

func (t *tree) checkPathKebabCase(rel string) {
	sub, ok := strings.CutPrefix(rel, "openspec/specs/")
	if !ok {
		return
	}
	dir := path.Dir(sub)
	if dir == "." || dir == "" {
		return
	}
	for seg := range strings.SplitSeq(dir, "/") {
		if !kebabSegmentRE.MatchString(seg) {
			t.report.add(SeverityError, rel, 0, RulePathKebabCase,
				"directory segment %q under openspec/specs/ must be lowercase kebab-case", seg)
		}
	}
}
