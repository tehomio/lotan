package contextstd

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/researchstd"
)

//go:embed standards.toml
var builtinTOML []byte

// maxOverlayBytes bounds an overlay or instruction-budget file read.
const maxOverlayBytes = 256 << 10

// ErrInvalid wraps every refusal of a manifest, overlay or instruction
// budget; the CLI maps it to its usage/refusal exit status.
var ErrInvalid = errors.New("invalid context standards")

// ErrNoBudget is returned by LoadBudget when the repository has no
// .agents/instruction-budget.toml.
var ErrNoBudget = errors.New("no " + BudgetRel)

var (
	idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)

	categories = []string{"budget", "discovery", "context", "placement", "reliability", "portability"}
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

// Load returns the built-in manifest with the overlay file at path merged in.
func Load(path string) (*Standards, error) {
	base, err := Builtin()
	if err != nil {
		return nil, err
	}
	data, err := readBounded(path, "overlay")
	if err != nil {
		return nil, err
	}
	return Merge(base, data, path)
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
	SchemaVersion int `toml:"schema_version"`
	Limits        struct {
		MaxEntrypointLines       *int     `toml:"max_entrypoint_lines"`
		TargetEntrypointLinesMax *int     `toml:"target_entrypoint_lines_max"`
		MaxEntrypointBytes       *int     `toml:"max_entrypoint_bytes"`
		MaxAgentDocLines         *int     `toml:"max_agent_doc_lines"`
		MaxAlwaysLoadedBytes     *int     `toml:"max_always_loaded_bytes"`
		MaxReferenceHops         *int     `toml:"max_reference_hops"`
		MaxDocJaccard            *float64 `toml:"max_doc_jaccard"`
		MaxFileBytes             *int     `toml:"max_file_bytes"`
	} `toml:"limits"`
	Sources   []Source   `toml:"sources"`
	Rules     []Rule     `toml:"rules"`
	Overrides []Override `toml:"overrides"`
}

// Merge applies an overlay to base (which it does not modify) and validates
// the result. An overlay can only tighten: it may lower the hard limits and
// adjust the advisory target, add sources, add rubric rules and parameterised
// regex-forbid/regex-require machine rules, raise an unlocked warning to an
// error, and suppress an unlocked warning or a rubric criterion with a stated
// reason. Relaxing a limit, adding a locked rule, or suppressing or
// downgrading a locked or error rule is refused naming the offending key or
// rule. name labels errors and is recorded as the overlay path.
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
	for _, step := range []func(*Standards, *overlay) error{mergeLimits, mergeRules, mergeOverrides} {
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

func mergeLimits(s *Standards, o *overlay) error {
	l, ol := &s.Limits, &o.Limits
	for _, err := range []error{
		tightenInt("max_entrypoint_lines", &l.MaxEntrypointLines, ol.MaxEntrypointLines),
		tightenInt("max_entrypoint_bytes", &l.MaxEntrypointBytes, ol.MaxEntrypointBytes),
		tightenInt("max_agent_doc_lines", &l.MaxAgentDocLines, ol.MaxAgentDocLines),
		tightenInt("max_always_loaded_bytes", &l.MaxAlwaysLoadedBytes, ol.MaxAlwaysLoadedBytes),
		tightenInt("max_reference_hops", &l.MaxReferenceHops, ol.MaxReferenceHops),
		tightenInt("max_file_bytes", &l.MaxFileBytes, ol.MaxFileBytes),
	} {
		if err != nil {
			return err
		}
	}
	// The advisory target may move freely, but never past its hard maximum
	// (checked by validate); a target the overlay did not set follows a
	// tightened maximum down.
	if ol.TargetEntrypointLinesMax != nil {
		l.TargetEntrypointLinesMax = *ol.TargetEntrypointLinesMax
	} else {
		l.TargetEntrypointLinesMax = min(l.TargetEntrypointLinesMax, l.MaxEntrypointLines)
	}
	if v := ol.MaxDocJaccard; v != nil {
		if !(*v > 0 && *v <= l.MaxDocJaccard) {
			return fmt.Errorf("limits.max_doc_jaccard = %v must be in (0, %v] (an overlay can only tighten)", *v, l.MaxDocJaccard)
		}
		l.MaxDocJaccard = *v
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

func validateLimits(l Limits) error {
	switch {
	case l.MaxEntrypointLines <= 0 || l.MaxEntrypointLines > HardMaxEntrypointLines:
		return invalidf("limits.max_entrypoint_lines = %d must be between 1 and %d", l.MaxEntrypointLines, HardMaxEntrypointLines)
	case l.MaxEntrypointBytes <= 0 || l.MaxEntrypointBytes > HardMaxEntrypointBytes:
		return invalidf("limits.max_entrypoint_bytes = %d must be between 1 and %d", l.MaxEntrypointBytes, HardMaxEntrypointBytes)
	case l.TargetEntrypointLinesMax <= 0 || l.TargetEntrypointLinesMax > l.MaxEntrypointLines:
		return invalidf("limits.target_entrypoint_lines_max = %d must be between 1 and max_entrypoint_lines", l.TargetEntrypointLinesMax)
	case l.MaxAgentDocLines <= 0:
		return invalidf("limits.max_agent_doc_lines must be positive")
	case l.MaxAlwaysLoadedBytes <= 0:
		return invalidf("limits.max_always_loaded_bytes must be positive")
	case l.MaxReferenceHops <= 0:
		return invalidf("limits.max_reference_hops must be positive")
	case !(l.MaxDocJaccard > 0 && l.MaxDocJaccard <= 1):
		return invalidf("limits.max_doc_jaccard = %v must be in (0, 1]", l.MaxDocJaccard)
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
	for k := range r.Params {
		if k != "pattern" && k != "message" {
			return invalidf("rule %q: unknown param %q", r.ID, k)
		}
	}
	return nil
}

// ParseBudget decodes and validates the content of an instruction-budget
// file; name labels errors. Only a [files] table is accepted, mapping
// repo-relative slash paths to positive byte ceilings.
func ParseBudget(data []byte, name string) (*InstructionBudget, error) {
	var b InstructionBudget
	if err := decodeStrict(data, &b, name); err != nil {
		return nil, err
	}
	for _, rel := range slices.Sorted(maps.Keys(b.Files)) {
		if err := repoRelPath(rel); err != nil {
			return nil, invalidf("%s: files: %q %v", name, rel, err)
		}
		if b.Files[rel] <= 0 {
			return nil, invalidf("%s: files: %q ceiling %d must be positive", name, rel, b.Files[rel])
		}
	}
	if b.Files == nil {
		b.Files = map[string]int{}
	}
	return &b, nil
}

// LoadBudget reads BudgetRel inside the repository rooted at repo. The read
// resolves through repo, so a symlink cannot reach outside it. It returns
// ErrNoBudget when the file is absent and an ErrInvalid error when it is
// unreadable or malformed.
func LoadBudget(repo *os.Root) (*InstructionBudget, error) {
	f, err := repo.Open(BudgetRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoBudget
	}
	if err != nil {
		return nil, invalidf("cannot read %s: %v", BudgetRel, trimPathError(err))
	}
	defer func() { _ = f.Close() }()
	data, err := readFile(f, BudgetRel, "instruction budget")
	if err != nil {
		return nil, err
	}
	return ParseBudget(data, BudgetRel)
}

// repoRelPath checks the shape of a repo-relative path: non-empty, relative,
// "/" separated, already clean and not climbing out through "..".
func repoRelPath(p string) error {
	switch {
	case p == "":
		return errors.New("is empty")
	case strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.ContainsRune(p, 0):
		return errors.New("must be a relative slash-separated path")
	case path.Clean(p) != p:
		return errors.New("must be a clean path")
	case p == ".." || strings.HasPrefix(p, "../"):
		return errors.New("leaves the repository")
	}
	return nil
}
