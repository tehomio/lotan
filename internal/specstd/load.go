package specstd

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/researchstd"
)

//go:embed standards.toml
var builtinTOML []byte

// maxOverlayBytes bounds an overlay file read.
const maxOverlayBytes = 256 << 10

// ErrInvalid wraps every refusal of a manifest or overlay; the CLI maps it to
// its usage/refusal exit status (exit 2).
var ErrInvalid = errors.New("invalid spec standards")

var (
	idRE             = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)
	waiverCategoryRE = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*:$`)

	categories = []string{"structure", "hygiene", "taxonomy", "clarity", "traceability"}
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// stripInvalid drops the ErrInvalid prefix so a wrapped message names it once.
func stripInvalid(err error) string {
	return strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
}

// Builtin returns the embedded manifest with its cited sources hydrated from
// the researchstd catalog.
func Builtin() (*Standards, error) {
	var s Standards
	if err := decodeStrict(builtinTOML, &s, "built-in standards.toml"); err != nil {
		return nil, err
	}
	cat, err := researchstd.Load()
	if err != nil {
		return nil, invalidf("research catalog: %v", err)
	}
	if err := hydrate(&s, cat, nil); err != nil {
		return nil, invalidf("built-in standards.toml: %s", stripInvalid(err))
	}
	if err := validate(&s); err != nil {
		return nil, invalidf("built-in standards.toml: %s", stripInvalid(err))
	}
	return &s, nil
}

// Load returns the built-in manifest with the overlay file at overlayPath
// merged in. When overlayPath is empty, Load returns Builtin.
func Load(overlayPath string) (*Standards, error) {
	if overlayPath == "" {
		return Builtin()
	}
	base, err := Builtin()
	if err != nil {
		return nil, err
	}
	data, err := readBounded(overlayPath, "overlay")
	if err != nil {
		return nil, err
	}
	return Merge(base, data, overlayPath)
}

// FindOverlay looks for OverlayRel in dir and each parent up to and including
// the first directory that holds a .git entry. It reports the path of the
// overlay and whether one exists.
func FindOverlay(dir string) (string, bool) {
	cur, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	for range 64 {
		p := filepath.Join(cur, filepath.FromSlash(OverlayRel))
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, true
		}
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return "", false
		}
		next := filepath.Dir(cur)
		if next == cur {
			return "", false
		}
		cur = next
	}
	return "", false
}

// Resolve returns the standards that apply to a target rooted at dir: the
// explicit overlay when one is named, else the discovered repository overlay,
// else the built-in manifest.
func Resolve(dir, explicit string) (*Standards, error) {
	if explicit != "" {
		return Load(explicit)
	}
	if p, ok := FindOverlay(dir); ok {
		return Load(p)
	}
	return Builtin()
}

func readBounded(path, what string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, invalidf("cannot read %s: %v", what, trimPathError(err))
	}
	defer func() { _ = f.Close() }()
	return readFile(f, path, what)
}

func readFile(f fs.File, path, what string) ([]byte, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalidf("%s %s is not a regular file", what, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOverlayBytes+1))
	if err != nil {
		return nil, invalidf("cannot read %s: %v", what, trimPathError(err))
	}
	if len(data) > maxOverlayBytes {
		return nil, invalidf("%s %s is larger than %d bytes", what, path, maxOverlayBytes)
	}
	return data, nil
}

func trimPathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func decodeStrict(data []byte, v any, name string) error {
	md, err := toml.Decode(string(data), v)
	if err != nil {
		return invalidf("%s: %v", name, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return invalidf("%s: unknown keys %s", name, strings.Join(keys, ", "))
	}
	return nil
}

// hydrate sets s.Sources to the catalog sources the rules cite, in catalog
// order, followed by extra (overlay-added) sources. A citation must resolve
// to the catalog or to extra, and extra must not shadow a catalog ID.
func hydrate(s *Standards, cat *researchstd.Catalog, extra []Source) error {
	for _, src := range extra {
		if _, ok := cat.Source(src.ID); ok {
			return invalidf("sources: %q is already in the research catalog; cite it instead", src.ID)
		}
	}
	cited := map[string]bool{}
	for _, r := range s.Rules {
		for _, id := range r.Sources {
			_, inCat := cat.Source(id)
			if !inCat && !slices.ContainsFunc(extra, func(e Source) bool { return e.ID == id }) {
				return invalidf("rule %q: unknown source %q", r.ID, id)
			}
			cited[id] = true
		}
	}
	s.Sources = nil
	for _, src := range cat.Sources {
		if cited[src.ID] {
			s.Sources = append(s.Sources, Source{
				ID: src.ID, Org: src.Org, Title: src.Title, Year: src.Year, Ref: src.Ref,
				ReviewedAt: src.ReviewedAt, Status: src.Status,
			})
		}
	}
	s.Sources = append(s.Sources, extra...)
	return nil
}

// overlay is the file an overlay carries. Limits are pointers so an absent
// key keeps the built-in value.
type overlay struct {
	SchemaVersion    int       `toml:"schema_version"`
	WaiverCategories *[]string `toml:"waiver_categories"`
	Limits           struct {
		MinPathDepth           *int `toml:"min_path_depth"`
		MaxPathDepth           *int `toml:"max_path_depth"`
		MaxSpecLines           *int `toml:"max_spec_lines"`
		MaxRequirementsPerSpec *int `toml:"max_requirements_per_spec"`
		MaxRequirementChars    *int `toml:"max_requirement_chars"`
		MaxReadmeBytes         *int `toml:"max_readme_bytes"`
		MaxFileBytes           *int `toml:"max_file_bytes"`
	} `toml:"limits"`
	Sources   []Source   `toml:"sources"`
	Rules     []Rule     `toml:"rules"`
	Overrides []Override `toml:"overrides"`
}

// Merge applies an overlay to base (which it does not modify) and validates
// the result. An overlay can only tighten: it may tighten numeric limits,
// customize waiver_categories with valid <kebab>: tokens, add sources, add
// rubric rules and parameterised regex-forbid/regex-require machine rules,
// raise an unlocked warning to an error, and suppress an unlocked warning or a
// rubric criterion with a stated reason. Relaxing a limit, setting negative
// limits, invalid category tokens, unknown keys, adding a locked rule, or
// suppressing or downgrading a locked or error rule is refused naming the
// offending key or rule. name labels errors and is recorded as the overlay path.
func Merge(base *Standards, data []byte, name string) (*Standards, error) {
	var o overlay
	if err := decodeStrict(data, &o, name); err != nil {
		return nil, err
	}
	if o.SchemaVersion != SchemaVersion {
		return nil, invalidf("%s: schema_version %d is not supported (want %d)", name, o.SchemaVersion, SchemaVersion)
	}
	cat, err := researchstd.Load()
	if err != nil {
		return nil, invalidf("research catalog: %v", err)
	}
	s := base.clone()
	s.Overlay = name
	fail := func(err error) (*Standards, error) {
		return nil, invalidf("%s: %s", name, stripInvalid(err))
	}
	for _, step := range []func(*Standards, *overlay) error{mergeLimits, mergeWaiverCategories, mergeRules, mergeOverrides} {
		if err := step(s, &o); err != nil {
			return fail(err)
		}
	}
	// Re-hydrate over the merged rules, keeping sources earlier overlays added.
	extra := slices.DeleteFunc(slices.Clone(s.Sources), func(src Source) bool {
		_, ok := cat.Source(src.ID)
		return ok
	})
	for _, src := range o.Sources {
		if slices.ContainsFunc(extra, func(e Source) bool { return e.ID == src.ID }) {
			return fail(fmt.Errorf("sources: %q already exists", src.ID))
		}
		extra = append(extra, src)
	}
	if err := hydrate(s, cat, extra); err != nil {
		return fail(err)
	}
	if err := validate(s); err != nil {
		return fail(err)
	}
	return s, nil
}

func (s *Standards) clone() *Standards {
	c := *s
	c.WaiverCategories = slices.Clone(s.WaiverCategories)
	c.Sources = slices.Clone(s.Sources)
	c.Overrides = slices.Clone(s.Overrides)
	c.Rules = make([]Rule, len(s.Rules))
	for i, r := range s.Rules {
		r.Sources = slices.Clone(r.Sources)
		r.Params = maps.Clone(r.Params)
		c.Rules[i] = r
	}
	return &c
}

func tightenInt(key string, dst *int, v *int) error {
	if v == nil {
		return nil
	}
	if *v <= 0 || *v > *dst {
		return fmt.Errorf("limits.%s = %d must be between 1 and the current %d (an overlay can only tighten)", key, *v, *dst)
	}
	*dst = *v
	return nil
}

func tightenMinInt(key string, dst *int, v *int) error {
	if v == nil {
		return nil
	}
	if *v <= 0 || *v < *dst {
		return fmt.Errorf("limits.%s = %d must be at least the current %d (an overlay can only tighten)", key, *v, *dst)
	}
	*dst = *v
	return nil
}

func mergeLimits(s *Standards, o *overlay) error {
	l, ol := &s.Limits, &o.Limits
	for _, err := range []error{
		tightenMinInt("min_path_depth", &l.MinPathDepth, ol.MinPathDepth),
		tightenInt("max_path_depth", &l.MaxPathDepth, ol.MaxPathDepth),
		tightenInt("max_spec_lines", &l.MaxSpecLines, ol.MaxSpecLines),
		tightenInt("max_requirements_per_spec", &l.MaxRequirementsPerSpec, ol.MaxRequirementsPerSpec),
		tightenInt("max_requirement_chars", &l.MaxRequirementChars, ol.MaxRequirementChars),
		tightenInt("max_readme_bytes", &l.MaxReadmeBytes, ol.MaxReadmeBytes),
		tightenInt("max_file_bytes", &l.MaxFileBytes, ol.MaxFileBytes),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

func mergeWaiverCategories(s *Standards, o *overlay) error {
	if o.WaiverCategories == nil {
		return nil
	}
	if err := validateWaiverCategories(*o.WaiverCategories); err != nil {
		return err
	}
	s.WaiverCategories = slices.Clone(*o.WaiverCategories)
	return nil
}

func mergeRules(s *Standards, o *overlay) error {
	for _, r := range o.Rules {
		if _, dup := s.Rule(r.ID); dup {
			return fmt.Errorf("rule %q already exists; change a built-in rule with [[overrides]]", r.ID)
		}
		if r.Locked {
			return fmt.Errorf("rule %q: an overlay cannot add a locked rule", r.ID)
		}
		if r.Mode == ModeMachine && r.Check != CheckRegexForbid && r.Check != CheckRegexRequire {
			return fmt.Errorf("rule %q: an overlay machine rule must use check %q or %q", r.ID, CheckRegexForbid, CheckRegexRequire)
		}
		s.Rules = append(s.Rules, r)
	}
	return nil
}

func mergeOverrides(s *Standards, o *overlay) error {
	seen := map[string]bool{}
	for _, ov := range o.Overrides {
		if seen[ov.ID] {
			return fmt.Errorf("overrides: %q listed twice", ov.ID)
		}
		seen[ov.ID] = true
		i := slices.IndexFunc(s.Rules, func(r Rule) bool { return r.ID == ov.ID })
		if i < 0 {
			return fmt.Errorf("overrides: unknown rule %q", ov.ID)
		}
		if strings.TrimSpace(ov.Reason) == "" {
			return fmt.Errorf("overrides: rule %q needs a non-empty reason", ov.ID)
		}
		if err := applyOverride(&s.Rules[i], ov); err != nil {
			return err
		}
		s.Overrides = append(s.Overrides, ov)
	}
	return nil
}

func applyOverride(r *Rule, ov Override) error {
	switch ov.Action {
	case ActionSuppress, ActionWarn, ActionError:
	default:
		return fmt.Errorf("overrides: rule %q: action %q must be suppress, warn or error", ov.ID, ov.Action)
	}
	if r.Mode == ModeRubric {
		if ov.Action != ActionSuppress {
			return fmt.Errorf("overrides: rule %q is a rubric criterion; only suppress applies", ov.ID)
		}
		r.Suppressed = true
		return nil
	}
	if r.Locked && ov.Action != ActionError {
		return fmt.Errorf("overrides: rule %q is locked and cannot be suppressed or downgraded", ov.ID)
	}
	if r.Severity == SeverityError && ov.Action != ActionError {
		return fmt.Errorf("overrides: rule %q is an error rule and cannot be suppressed or downgraded", ov.ID)
	}
	switch ov.Action {
	case ActionSuppress:
		r.Suppressed = true
	case ActionError:
		r.Severity = SeverityError
	}
	return nil
}

// validate checks the invariants of a complete, hydrated manifest.
func validate(s *Standards) error {
	if s.SchemaVersion != SchemaVersion {
		return invalidf("schema_version %d is not supported (want %d)", s.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(s.StandardsVersion) == "" {
		return invalidf("standards_version is empty")
	}
	if err := validateWaiverCategories(s.WaiverCategories); err != nil {
		return err
	}
	if err := validateLimits(s.Limits); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, src := range s.Sources {
		if !idRE.MatchString(src.ID) || strings.TrimSpace(src.Title) == "" || src.Year <= 0 || strings.TrimSpace(src.Ref) == "" {
			return invalidf("source %q needs an id, title, year and ref", src.ID)
		}
		if ids[src.ID] {
			return invalidf("source %q is listed twice", src.ID)
		}
		ids[src.ID] = true
	}
	rules := map[string]bool{}
	for _, r := range s.Rules {
		if err := validateRule(r, ids); err != nil {
			return err
		}
		if rules[r.ID] {
			return invalidf("rule %q is listed twice", r.ID)
		}
		rules[r.ID] = true
	}
	return nil
}

func validateWaiverCategories(cats []string) error {
	if len(cats) == 0 {
		return invalidf("waiver_categories must not be empty")
	}
	seen := map[string]bool{}
	for _, c := range cats {
		if !waiverCategoryRE.MatchString(c) {
			return invalidf("waiver_categories: %q must match <kebab>:", c)
		}
		if seen[c] {
			return invalidf("waiver_categories: %q is listed twice", c)
		}
		seen[c] = true
	}
	return nil
}

func validateLimits(l Limits) error {
	switch {
	case l.MinPathDepth <= 0:
		return invalidf("limits.min_path_depth must be positive")
	case l.MaxPathDepth <= 0:
		return invalidf("limits.max_path_depth must be positive")
	case l.MinPathDepth > l.MaxPathDepth:
		return invalidf("limits.min_path_depth = %d must not exceed max_path_depth = %d", l.MinPathDepth, l.MaxPathDepth)
	case l.MaxSpecLines <= 0:
		return invalidf("limits.max_spec_lines must be positive")
	case l.MaxRequirementsPerSpec <= 0:
		return invalidf("limits.max_requirements_per_spec must be positive")
	case l.MaxRequirementChars <= 0:
		return invalidf("limits.max_requirement_chars must be positive")
	case l.MaxReadmeBytes <= 0:
		return invalidf("limits.max_readme_bytes must be positive")
	case l.MaxFileBytes <= 0:
		return invalidf("limits.max_file_bytes must be positive")
	}
	return nil
}

func validateRule(r Rule, sources map[string]bool) error {
	if !idRE.MatchString(r.ID) {
		return invalidf("rule id %q is not valid", r.ID)
	}
	if !slices.Contains(categories, r.Category) {
		return invalidf("rule %q: category %q is unknown", r.ID, r.Category)
	}
	if r.Severity != SeverityError && r.Severity != SeverityWarning {
		return invalidf("rule %q: severity %q must be error or warning", r.ID, r.Severity)
	}
	if r.Mode != ModeMachine && r.Mode != ModeRubric {
		return invalidf("rule %q: mode %q must be machine or rubric", r.ID, r.Mode)
	}
	if strings.TrimSpace(r.Summary) == "" {
		return invalidf("rule %q: summary is empty", r.ID)
	}
	for _, src := range r.Sources {
		if !sources[src] {
			return invalidf("rule %q: unknown source %q", r.ID, src)
		}
	}
	if r.Locked && (r.Mode != ModeMachine || r.Severity != SeverityError) {
		return invalidf("rule %q: a locked rule must be a machine error rule", r.ID)
	}
	if r.Mode == ModeRubric {
		if r.Check != "" || len(r.Params) > 0 {
			return invalidf("rule %q: a rubric criterion has no check or params", r.ID)
		}
		return nil
	}
	if r.Check == "" {
		return invalidf("rule %q: a machine rule needs a check", r.ID)
	}
	if r.Check == CheckRegexForbid || r.Check == CheckRegexRequire {
		return validateRegexRule(r)
	}
	return nil
}

func validateRegexRule(r Rule) error {
	if _, err := regexp.Compile(r.Params["pattern"]); err != nil || r.Params["pattern"] == "" {
		return invalidf("rule %q: params.pattern must be a non-empty RE2 expression", r.ID)
	}
	for k := range r.Params {
		if k != "pattern" && k != "message" {
			return invalidf("rule %q: unknown param %q", r.ID, k)
		}
	}
	return nil
}
