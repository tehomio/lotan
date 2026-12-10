package personastd

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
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
// its usage/operational exit status.
var ErrInvalid = errors.New("invalid persona standards")

var (
	tagNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	idRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)
	nameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

	categories = []string{"structural", "discovery", "context", "reliability", "evaluation", "portability", "authority"}
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Builtin returns the embedded manifest.
func Builtin() (*Standards, error) {
	var s Standards
	if err := decodeStrict(builtinTOML, &s, "built-in standards.toml"); err != nil {
		return nil, err
	}
	if err := hydrateSources(&s); err != nil {
		return nil, err
	}
	if err := validate(&s); err != nil {
		return nil, err
	}
	return &s, nil
}

// hydrateSources fills s.Sources from the researchstd catalog with the
// sources the built-in rules cite, in catalog order, so the manifest keeps
// listing its citations without declaring them itself.
func hydrateSources(s *Standards) error {
	cat, err := researchstd.Load()
	if err != nil {
		return invalidf("%v", err)
	}
	cited := map[string]bool{}
	for _, r := range s.Rules {
		for _, id := range r.Sources {
			if _, ok := cat.Source(id); !ok {
				return invalidf("rule %q: unknown source %q", r.ID, id)
			}
			cited[id] = true
		}
	}
	s.Sources = nil
	for _, rs := range cat.Sources {
		if cited[rs.ID] {
			s.Sources = append(s.Sources, Source{ID: rs.ID, Org: rs.Org, Title: rs.Title, Year: rs.Year, Ref: rs.Ref})
		}
	}
	return nil
}

// Load returns the built-in manifest with the overlay file at path merged in.
func Load(path string) (*Standards, error) {
	base, err := Builtin()
	if err != nil {
		return nil, err
	}
	data, err := readOverlay(path)
	if err != nil {
		return nil, err
	}
	merged, err := Merge(base, data, path)
	if err != nil {
		return nil, err
	}
	return merged, nil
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

func readOverlay(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, invalidf("cannot read overlay: %v", trimPathError(err))
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalidf("overlay %s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOverlayBytes+1))
	if err != nil {
		return nil, invalidf("cannot read overlay: %v", trimPathError(err))
	}
	if len(data) > maxOverlayBytes {
		return nil, invalidf("overlay %s is larger than %d bytes", path, maxOverlayBytes)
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

// overlay is the file an overlay carries. Limits and structure fields are
// pointers so an absent key keeps the built-in value.
type overlay struct {
	SchemaVersion int `toml:"schema_version"`
	Limits        struct {
		MaxDescriptionChars       *int     `toml:"max_description_chars"`
		TargetDescriptionCharsMax *int     `toml:"target_description_chars_max"`
		MaxBodyLines              *int     `toml:"max_body_lines"`
		TargetBodyLinesMax        *int     `toml:"target_body_lines_max"`
		MaxPersonaFiles           *int     `toml:"max_persona_files"`
		MaxSiblingJaccard         *float64 `toml:"max_sibling_jaccard"`
		MaxFileBytes              *int     `toml:"max_file_bytes"`
	} `toml:"limits"`
	Structure struct {
		// RequiredSections and OptionalSections are ADDITIONS to the
		// built-in lists; new tags are appended to the canonical order.
		RequiredSections            []string `toml:"required_sections"`
		OptionalSections            []string `toml:"optional_sections"`
		AllowUndeclaredTopLevelTags *bool    `toml:"allow_undeclared_top_level_tags"`
		RequireNonEmpty             *bool    `toml:"require_non_empty"`
		StandaloneSeverity          string   `toml:"standalone_severity"`
	} `toml:"structure"`
	Escalation struct {
		// NonPersonaTargets are ADDITIONS to the built-in list.
		NonPersonaTargets []string `toml:"non_persona_targets"`
	} `toml:"escalation"`
	Sources   []Source   `toml:"sources"`
	Rules     []Rule     `toml:"rules"`
	Overrides []Override `toml:"overrides"`
}

// Merge applies an overlay to base (which it does not modify) and validates
// the result. An overlay can only tighten: it may lower the hard limits and
// adjust advisory targets, append section tags, raise the severity of
// standalone structure findings, add rubric rules and parameterised
// regex-forbid/regex-require machine rules, raise an unlocked warning to an
// error, and suppress an unlocked warning with a stated reason. Anything else
// is refused naming the offending key or rule. name labels errors and is
// recorded as the overlay path.
func Merge(base *Standards, data []byte, name string) (*Standards, error) {
	var o overlay
	if err := decodeStrict(data, &o, name); err != nil {
		return nil, err
	}
	if o.SchemaVersion != SchemaVersion {
		return nil, invalidf("%s: schema_version %d is not supported (want %d)", name, o.SchemaVersion, SchemaVersion)
	}
	s := base.clone()
	s.Overlay = name
	for _, step := range []func(*Standards, *overlay) error{
		mergeLimits, mergeStructure, mergeEscalation, mergeSources, mergeRules, mergeOverrides,
	} {
		if err := step(s, &o); err != nil {
			return nil, invalidf("%s: %v", name, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
		}
	}
	if err := validate(s); err != nil {
		return nil, invalidf("%s: %v", name, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	return s, nil
}

func (s *Standards) clone() *Standards {
	c := *s
	c.Structure.RequiredSections = slices.Clone(s.Structure.RequiredSections)
	c.Structure.OptionalSections = slices.Clone(s.Structure.OptionalSections)
	c.Structure.CanonicalOrder = slices.Clone(s.Structure.CanonicalOrder)
	c.Escalation.NonPersonaTargets = slices.Clone(s.Escalation.NonPersonaTargets)
	c.Sources = slices.Clone(s.Sources)
	c.Overrides = slices.Clone(s.Overrides)
	c.Rules = make([]Rule, len(s.Rules))
	for i, r := range s.Rules {
		r.AppliesTo = slices.Clone(r.AppliesTo)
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

// tightenCap merges the roster cap, where zero means unlimited: an overlay may
// introduce a cap or lower one, but never lift it.
func tightenCap(dst *int, v *int) error {
	if v == nil {
		return nil
	}
	switch {
	case *v < 0:
		return fmt.Errorf("limits.max_persona_files = %d must not be negative", *v)
	case *dst > 0 && (*v == 0 || *v > *dst):
		return fmt.Errorf("limits.max_persona_files = %d must be between 1 and the current %d (an overlay can only tighten)", *v, *dst)
	}
	*dst = *v
	return nil
}

func mergeLimits(s *Standards, o *overlay) error {
	l, ol := &s.Limits, &o.Limits
	for _, step := range []error{
		tightenInt("max_description_chars", &l.MaxDescriptionChars, ol.MaxDescriptionChars),
		tightenInt("max_body_lines", &l.MaxBodyLines, ol.MaxBodyLines),
		tightenCap(&l.MaxPersonaFiles, ol.MaxPersonaFiles),
		tightenInt("max_file_bytes", &l.MaxFileBytes, ol.MaxFileBytes),
	} {
		if step != nil {
			return step
		}
	}
	// Advisory targets may move freely, but never past their hard maximum
	// (checked by validate); a target the overlay did not set follows a
	// tightened maximum down.
	if ol.TargetDescriptionCharsMax != nil {
		l.TargetDescriptionCharsMax = *ol.TargetDescriptionCharsMax
	} else {
		l.TargetDescriptionCharsMax = min(l.TargetDescriptionCharsMax, l.MaxDescriptionChars)
	}
	if ol.TargetBodyLinesMax != nil {
		l.TargetBodyLinesMax = *ol.TargetBodyLinesMax
	} else {
		l.TargetBodyLinesMax = min(l.TargetBodyLinesMax, l.MaxBodyLines)
	}
	if v := ol.MaxSiblingJaccard; v != nil {
		if !(*v > 0 && *v <= l.MaxSiblingJaccard) {
			return fmt.Errorf("limits.max_sibling_jaccard = %v must be in (0, %v] (an overlay can only tighten)", *v, l.MaxSiblingJaccard)
		}
		l.MaxSiblingJaccard = *v
	}
	return nil
}

func mergeStructure(s *Standards, o *overlay) error {
	st, ov := &s.Structure, &o.Structure
	add := func(kind string, names []string, dst *[]string) error {
		for _, n := range names {
			if !tagNameRE.MatchString(n) {
				return fmt.Errorf("structure.%s: %q is not a valid tag name", kind, n)
			}
			if st.Declared(n) {
				return fmt.Errorf("structure.%s: %q is already declared", kind, n)
			}
			*dst = append(*dst, n)
			st.CanonicalOrder = append(st.CanonicalOrder, n)
		}
		return nil
	}
	if err := add("required_sections", ov.RequiredSections, &st.RequiredSections); err != nil {
		return err
	}
	if err := add("optional_sections", ov.OptionalSections, &st.OptionalSections); err != nil {
		return err
	}
	if v := ov.AllowUndeclaredTopLevelTags; v != nil {
		if *v && !st.AllowUndeclaredTopLevelTags {
			return errors.New("structure.allow_undeclared_top_level_tags = true relaxes the standard")
		}
		st.AllowUndeclaredTopLevelTags = *v
	}
	if v := ov.RequireNonEmpty; v != nil {
		if !*v && st.RequireNonEmpty {
			return errors.New("structure.require_non_empty = false relaxes the standard")
		}
		st.RequireNonEmpty = *v
	}
	switch ov.StandaloneSeverity {
	case "":
	case SeverityError:
		st.StandaloneSeverity = SeverityError
	case SeverityWarning:
		if st.StandaloneSeverity == SeverityError {
			return errors.New("structure.standalone_severity = \"warning\" downgrades the standard")
		}
	default:
		return fmt.Errorf("structure.standalone_severity = %q must be \"warning\" or \"error\"", ov.StandaloneSeverity)
	}
	return nil
}

func mergeEscalation(s *Standards, o *overlay) error {
	for _, n := range o.Escalation.NonPersonaTargets {
		if !nameRE.MatchString(n) {
			return fmt.Errorf("escalation.non_persona_targets: %q is not a valid target name", n)
		}
		if s.Escalation.NonPersona(n) {
			return fmt.Errorf("escalation.non_persona_targets: %q is already listed", n)
		}
		s.Escalation.NonPersonaTargets = append(s.Escalation.NonPersonaTargets, n)
	}
	return nil
}

func mergeSources(s *Standards, o *overlay) error {
	for _, src := range o.Sources {
		if slices.ContainsFunc(s.Sources, func(e Source) bool { return e.ID == src.ID }) {
			return fmt.Errorf("sources: %q already exists", src.ID)
		}
		s.Sources = append(s.Sources, src)
	}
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
		if len(r.AppliesTo) == 0 {
			r.AppliesTo = []string{ScopeOwned, ScopeStandalone}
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
		r := &s.Rules[i]
		if err := applyOverride(r, ov); err != nil {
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

// validate checks the invariants of a complete manifest.
func validate(s *Standards) error {
	if s.SchemaVersion != SchemaVersion {
		return invalidf("schema_version %d is not supported (want %d)", s.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(s.StandardsVersion) == "" {
		return invalidf("standards_version is empty")
	}
	if err := validateLimits(s.Limits); err != nil {
		return err
	}
	if err := validateStructure(s.Structure); err != nil {
		return err
	}
	for _, n := range s.Escalation.NonPersonaTargets {
		if !nameRE.MatchString(n) {
			return invalidf("escalation.non_persona_targets: %q is not a valid target name", n)
		}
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

func validateLimits(l Limits) error {
	switch {
	case l.MaxDescriptionChars <= 0 || l.MaxDescriptionChars > HardMaxDescriptionChars:
		return invalidf("limits.max_description_chars = %d must be between 1 and %d", l.MaxDescriptionChars, HardMaxDescriptionChars)
	case l.MaxBodyLines <= 0 || l.MaxBodyLines > HardMaxBodyLines:
		return invalidf("limits.max_body_lines = %d must be between 1 and %d", l.MaxBodyLines, HardMaxBodyLines)
	case l.TargetDescriptionCharsMax <= 0 || l.TargetDescriptionCharsMax > l.MaxDescriptionChars:
		return invalidf("limits.target_description_chars_max = %d must be between 1 and max_description_chars", l.TargetDescriptionCharsMax)
	case l.TargetBodyLinesMax <= 0 || l.TargetBodyLinesMax > l.MaxBodyLines:
		return invalidf("limits.target_body_lines_max = %d must be between 1 and max_body_lines", l.TargetBodyLinesMax)
	case l.MaxPersonaFiles < 0:
		return invalidf("limits.max_persona_files = %d must not be negative", l.MaxPersonaFiles)
	case !(l.MaxSiblingJaccard > 0 && l.MaxSiblingJaccard <= 1):
		return invalidf("limits.max_sibling_jaccard = %v must be in (0, 1]", l.MaxSiblingJaccard)
	case l.MaxFileBytes <= 0:
		return invalidf("limits.max_file_bytes must be positive")
	}
	return nil
}

func validateStructure(st Structure) error {
	if len(st.RequiredSections) == 0 {
		return invalidf("structure.required_sections must not be empty")
	}
	if st.StandaloneSeverity != SeverityWarning && st.StandaloneSeverity != SeverityError {
		return invalidf("structure.standalone_severity = %q must be \"warning\" or \"error\"", st.StandaloneSeverity)
	}
	declared := map[string]bool{}
	for _, n := range slices.Concat(st.RequiredSections, st.OptionalSections) {
		if !tagNameRE.MatchString(n) {
			return invalidf("structure: %q is not a valid tag name", n)
		}
		if declared[n] {
			return invalidf("structure: %q is declared twice", n)
		}
		declared[n] = true
	}
	order := map[string]bool{}
	for _, n := range st.CanonicalOrder {
		if !declared[n] || order[n] {
			return invalidf("structure.canonical_order: %q is undeclared or repeated", n)
		}
		order[n] = true
	}
	if len(order) != len(declared) {
		return invalidf("structure.canonical_order must list every declared section exactly once")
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
	if len(r.AppliesTo) == 0 {
		return invalidf("rule %q: applies_to is empty", r.ID)
	}
	for _, a := range r.AppliesTo {
		if a != ScopeOwned && a != ScopeStandalone {
			return invalidf("rule %q: applies_to %q must be owned or standalone", r.ID, a)
		}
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
	switch r.Params["scope"] {
	case "", "body", "description":
	default:
		return invalidf("rule %q: params.scope must be body or description", r.ID)
	}
	for k := range r.Params {
		if k != "pattern" && k != "scope" && k != "message" {
			return invalidf("rule %q: unknown param %q", r.ID, k)
		}
	}
	return nil
}
