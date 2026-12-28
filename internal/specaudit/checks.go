package specaudit

import (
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

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/specstd"
)

const (
	lifecycleRel      = ".agents/lifecycle.toml"
	defaultWaiversRel = ".agents/spec-waivers.toml"
	specsRootRel      = "openspec/specs"
	maxRegexHits      = 20
)

var (
	rfc2119RE          = regexp.MustCompile(`\b(?:SHALL|MUST|SHOULD|MAY)\b`)
	unboldedScenarioRE = regexp.MustCompile(`(?i)^\s*[-*]\s+\*?(GIVEN|WHEN|THEN|AND)\b`)
	laterDeltaRE       = regexp.MustCompile(`(?i)\blater delta:`)

	skipDirs = map[string]bool{
		".git":         true,
		".worktrees":   true,
		"node_modules": true,
		"vendor":       true,
	}
)

type auditor struct {
	std      *specstd.Standards
	lint     speclint.Report
	root     *os.Root
	report   Report
	upgraded map[string]bool
}

func newAuditor(std *specstd.Standards, lint speclint.Report) (*auditor, error) {
	root, err := os.OpenRoot(lint.Root)
	if err != nil {
		return nil, err
	}
	a := &auditor{
		std:      std,
		lint:     lint,
		root:     root,
		upgraded: map[string]bool{},
	}
	for _, o := range std.Overrides {
		if o.Action == specstd.ActionError {
			a.upgraded[o.ID] = true
		}
	}
	return a, nil
}

func (a *auditor) close() { _ = a.root.Close() }

func (a *auditor) auditFile(f speclint.File) {
	a.checkRFC2119(f)
	a.checkScenarioMarkersBold(f)
	a.checkRequirementLength(f)
	a.checkSpecMonolithSize(f)
	a.regexRules(f)
}

func (a *auditor) checkRFC2119(f speclint.File) {
	for _, req := range f.Requirements {
		if !rfc2119RE.MatchString(req.StatementText) {
			a.addRule(RuleRFC2119Keyword, f.Path, req.Line,
				"requirement %q does not include an uppercase RFC 2119 keyword (SHALL, MUST, SHOULD, or MAY)", req.Title)
		}
	}
}

func (a *auditor) checkScenarioMarkersBold(f speclint.File) {
	for _, req := range f.Requirements {
		for _, sc := range req.Scenarios {
			for _, ln := range sc.BodyLines {
				if m := unboldedScenarioRE.FindStringSubmatch(ln.Text); m != nil {
					a.addRule(RuleScenarioMarkersBold, f.Path, ln.Number,
						"scenario step marker %q should be bolded (use **%s**)", m[1], strings.ToUpper(m[1]))
				}
			}
		}
	}
}

func (a *auditor) checkRequirementLength(f speclint.File) {
	limit := a.std.Limits.MaxRequirementChars
	for _, req := range f.Requirements {
		if req.StatementChars > limit {
			a.addRule(RuleRequirementLength, f.Path, req.Line,
				"requirement %q statement is %d chars; limit is %d", req.Title, req.StatementChars, limit)
		}
	}
}

func (a *auditor) checkSpecMonolithSize(f speclint.File) {
	if f.Lines > a.std.Limits.MaxSpecLines {
		a.addRule(RuleSpecMonolithSize, f.Path, 0,
			"spec file is %d lines; limit is %d", f.Lines, a.std.Limits.MaxSpecLines)
	}
	if len(f.Requirements) > a.std.Limits.MaxRequirementsPerSpec {
		a.addRule(RuleSpecMonolithSize, f.Path, 0,
			"spec file has %d requirements; limit is %d", len(f.Requirements), a.std.Limits.MaxRequirementsPerSpec)
	}
}

func (a *auditor) checkTaxonomyDepth() {
	minDepth := a.std.Limits.MinPathDepth
	maxDepth := a.std.Limits.MaxPathDepth
	for _, f := range a.lint.Files {
		sub, ok := strings.CutPrefix(f.Path, specsRootRel+"/")
		if !ok {
			continue
		}
		dir := path.Dir(sub)
		depth := 0
		if dir != "." && dir != "" {
			depth = len(strings.Split(dir, "/"))
		}
		if depth < minDepth || depth > maxDepth {
			a.addRule(RuleTaxonomyDepth, f.Path, 0,
				"spec path depth under %s/ is %d; must be in [%d, %d]", specsRootRel, depth, minDepth, maxDepth)
		}
	}
}

func (a *auditor) checkTaxonomyLeafOnly() {
	dirs := make([]string, len(a.lint.Files))
	for i, f := range a.lint.Files {
		dirs[i] = path.Dir(f.Path)
	}
	for i, f := range a.lint.Files {
		d := dirs[i]
		prefix := d + "/"
		var descendants []string
		for j, other := range a.lint.Files {
			if i == j {
				continue
			}
			if strings.HasPrefix(dirs[j], prefix) {
				descendants = append(descendants, other.Path)
			}
		}
		if len(descendants) > 0 {
			slices.Sort(descendants)
			a.addRule(RuleTaxonomyLeafOnly, f.Path, 0,
				"non-leaf spec directory %q also contains descendant spec %s", d, descendants[0])
		}
	}
}

func (a *auditor) checkReadmeBloat() error {
	specsAbs := filepath.Join(a.lint.Root, filepath.FromSlash(specsRootRel))
	if _, err := os.Stat(specsAbs); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var readmes []string
	err := filepath.WalkDir(specsAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "README.md" {
			return nil
		}
		rel, err := filepath.Rel(a.lint.Root, p)
		if err != nil {
			return err
		}
		readmes = append(readmes, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(readmes)

	for _, rel := range readmes {
		data, err := speclint.ReadFile(a.root, rel, a.std.Limits.MaxFileBytes)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if len(data) > a.std.Limits.MaxReadmeBytes {
			a.addRule(RuleReadmeBloat, rel, 0,
				"domain README is %d bytes; limit is %d", len(data), a.std.Limits.MaxReadmeBytes)
		}
		firstLine, count := countLaterDeltas(data)
		if count > 0 {
			a.addRule(RuleReadmeBloat, rel, firstLine,
				"domain README contains %d append-only \"Later delta:\" log entries; move delta history to openspec/changes/archive/", count)
		}
	}
	return nil
}

func countLaterDeltas(data []byte) (firstLine, count int) {
	for i, line := range strings.Split(string(data), "\n") {
		if n := len(laterDeltaRE.FindAllStringIndex(line, -1)); n > 0 {
			if firstLine == 0 {
				firstLine = i + 1
			}
			count += n
		}
	}
	return firstLine, count
}

type lifecycleSpecTestsDoc struct {
	SpecTests struct {
		WaiverFile string `toml:"waiver_file"`
	} `toml:"spec_tests"`
}

type waiverFileDoc struct {
	Waiver []struct {
		SpecRef string `toml:"spec_ref"`
		Reason  string `toml:"reason"`
	} `toml:"waiver"`
}

func (a *auditor) checkWaivers(explicit string) error {
	waiverPath, data, err := a.resolveWaiverFile(explicit)
	if err != nil {
		return err
	}
	if waiverPath == "" {
		return nil
	}
	a.report.WaiverFile = waiverPath

	var doc waiverFileDoc
	md, err := toml.Decode(string(data), &doc)
	if err != nil {
		return fmt.Errorf("waiver_file %s: %w", waiverPath, err)
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		keys := make([]string, len(extra))
		for i, k := range extra {
			keys[i] = k.String()
		}
		return fmt.Errorf("waiver_file %s: unknown keys %s", waiverPath, strings.Join(keys, ", "))
	}

	allowed := strings.Join(a.std.WaiverCategories, ", ")
	for i, w := range doc.Waiver {
		reason := strings.TrimSpace(w.Reason)
		if hasAllowedCategory(reason, a.std.WaiverCategories) {
			continue
		}
		target := strings.TrimSpace(w.SpecRef)
		if target == "" {
			target = fmt.Sprintf("[[waiver]] #%d", i+1)
		}
		a.addRule(RuleWaiverCategory, waiverPath, 0,
			"waiver for %q does not start with an allowed category (%s)", target, allowed)
	}
	return nil
}

func (a *auditor) resolveWaiverFile(explicit string) (label string, data []byte, err error) {
	if explicit != "" {
		if filepath.IsAbs(explicit) {
			data, err = readBoundedOS(explicit, a.std.Limits.MaxFileBytes)
			if err != nil {
				return "", nil, fmt.Errorf("waiver_file %s: %w", explicit, err)
			}
			return overlayLabel(a.lint.Root, explicit), data, nil
		}
		clean := path.Clean(filepath.ToSlash(explicit))
		data, err = speclint.ReadFile(a.root, clean, a.std.Limits.MaxFileBytes)
		if err != nil {
			return "", nil, fmt.Errorf("waiver_file %s: %w", clean, err)
		}
		return clean, data, nil
	}
	if a.lint.Kind != speclint.ReportRepository {
		return "", nil, nil
	}

	// Auto-discover from .agents/lifecycle.toml [spec_tests].waiver_file.
	if lcData, err := speclint.ReadFile(a.root, lifecycleRel, a.std.Limits.MaxFileBytes); err == nil {
		var lc lifecycleSpecTestsDoc
		if _, decErr := toml.Decode(string(lcData), &lc); decErr == nil {
			if wf := strings.TrimSpace(lc.SpecTests.WaiverFile); wf != "" {
				clean := path.Clean(filepath.ToSlash(wf))
				data, err := speclint.ReadFile(a.root, clean, a.std.Limits.MaxFileBytes)
				if err != nil {
					return "", nil, fmt.Errorf("waiver_file %s (from %s): %w", clean, lifecycleRel, err)
				}
				return clean, data, nil
			}
		}
	}

	// Fall back to .agents/spec-waivers.toml if present.
	data, err = speclint.ReadFile(a.root, defaultWaiversRel, a.std.Limits.MaxFileBytes)
	if err == nil {
		return defaultWaiversRel, data, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("waiver_file %s: %w", defaultWaiversRel, err)
	}
	return "", nil, nil
}

func readBoundedOS(p string, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = speclint.DefaultMaxFileBytes
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("file exceeds max_file_bytes (%d > %d bytes)", info.Size(), maxBytes)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("file exceeds max_file_bytes (> %d bytes)", maxBytes)
	}
	return data, nil
}

func hasAllowedCategory(reason string, categories []string) bool {
	for _, cat := range categories {
		if strings.HasPrefix(reason, cat) {
			return true
		}
	}
	return false
}

func (a *auditor) regexRules(f speclint.File) {
	for _, r := range a.std.Rules {
		if r.Mode != specstd.ModeMachine || r.Suppressed ||
			(r.Check != specstd.CheckRegexForbid && r.Check != specstd.CheckRegexRequire) {
			continue
		}
		re := regexp.MustCompile(r.Params["pattern"])
		if r.Check == specstd.CheckRegexRequire {
			if !re.Match(f.Data) {
				a.addRule(r.ID, f.Path, 0, "%s", ruleMessage(r, fmt.Sprintf("does not match the required pattern %q", re)))
			}
			continue
		}
		hits := 0
		for i, line := range strings.Split(string(f.Data), "\n") {
			if re.MatchString(line) {
				if hits++; hits > maxRegexHits {
					break
				}
				a.addRule(r.ID, f.Path, i+1, "%s", ruleMessage(r, fmt.Sprintf("matches the forbidden pattern %q", re)))
			}
		}
	}
}

func ruleMessage(r specstd.Rule, fallback string) string {
	if m := r.Params["message"]; m != "" {
		return m
	}
	return r.ID + ": " + fallback
}
