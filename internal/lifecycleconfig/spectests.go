package lifecycleconfig

import "fmt"

// Spec-to-test coverage modes.
const (
	SpecCoverageDiff = "diff"
	SpecCoverageAll  = "all"

	DefaultSpecGlob = "openspec/specs/**/spec.md"
)

var specCoverageTokens = []string{SpecCoverageDiff, SpecCoverageAll}

// SpecTests is the resolved [spec_tests] bidirectional spec-to-test
// traceability policy. RunCommand and CheckCommand are data only: this package
// never executes them. Each field names the layer that set it.
type SpecTests struct {
	Enabled          Point[bool]     `json:"enabled"`
	SpecGlob         Point[string]   `json:"spec_glob"`
	TestGlobs        Point[[]string] `json:"test_globs"`
	RunCommand       Point[*string]  `json:"run_command,omitempty"`
	CheckCommand     Point[*string]  `json:"check_command,omitempty"`
	CoverageMode     Point[string]   `json:"coverage_mode"`
	RequireEverySpec Point[bool]     `json:"require_every_spec"`
	WaiverFile       Point[*string]  `json:"waiver_file,omitempty"`
}

var specTestsRule = object(map[string]rule{
	"enabled":    boolValue,
	"spec_glob":  specPath,
	"test_globs": list(specPath),
	// An empty string clears a lower layer's value for the optional strings.
	"run_command":        singleLine,
	"check_command":      singleLine,
	"coverage_mode":      oneOf(specCoverageTokens...),
	"require_every_spec": boolValue,
	"waiver_file":        optionalRule(specPath),
})

// specPath is architecturePath that also refuses a blank (whitespace-only)
// string, which would otherwise satisfy a non-empty glob list.
func specPath(value any, where string) error {
	if err := architecturePath(value, where); err != nil {
		return err
	}
	if !nonBlank(text(value)) {
		return fmt.Errorf("%s: must not be blank", where)
	}
	return nil
}

// resolveSpecTests layers the built-in defaults and the present declaration
// layers (Core -> Global -> Repo -> HomeLocal), each field keeping the source
// of the layer that last set it, then checks the effective combination.
func resolveSpecTests(layers []layer) (SpecTests, error) {
	s := SpecTests{
		Enabled:          Point[bool]{false, Core},
		SpecGlob:         Point[string]{DefaultSpecGlob, Core},
		TestGlobs:        Point[[]string]{[]string{}, Core},
		RunCommand:       Point[*string]{nil, Core},
		CheckCommand:     Point[*string]{nil, Core},
		CoverageMode:     Point[string]{SpecCoverageDiff, Core},
		RequireEverySpec: Point[bool]{false, Core},
		WaiverFile:       Point[*string]{nil, Core},
	}
	for _, l := range layers {
		t := l.table.child("spec_tests")
		if v, ok := t["enabled"].(bool); ok {
			s.Enabled = Point[bool]{v, l.source}
		}
		if v, ok := t["spec_glob"]; ok {
			s.SpecGlob = Point[string]{text(v), l.source}
		}
		if v, ok := t["test_globs"]; ok {
			s.TestGlobs = Point[[]string]{texts(v), l.source}
		}
		if v, ok := t["run_command"]; ok {
			s.RunCommand = optional(v, l.source)
		}
		if v, ok := t["check_command"]; ok {
			s.CheckCommand = optional(v, l.source)
		}
		if v, ok := t["coverage_mode"]; ok {
			s.CoverageMode = Point[string]{text(v), l.source}
		}
		if v, ok := t["require_every_spec"].(bool); ok {
			s.RequireEverySpec = Point[bool]{v, l.source}
		}
		if v, ok := t["waiver_file"]; ok {
			s.WaiverFile = optional(v, l.source)
		}
	}
	if s.Enabled.Value && len(s.TestGlobs.Value) == 0 {
		return SpecTests{}, fmt.Errorf("spec_tests.test_globs is required when spec_tests.enabled is true")
	}
	return s, nil
}

// ResolveSpecTestsLayered resolves only the [spec_tests] policy across
// Core -> Global -> Repo -> HomeLocal, with the same core-or-defaults fallback
// as ResolveAcceptanceLayered.
func ResolveSpecTestsLayered(opts ResolveOptions) (SpecTests, error) {
	layers, effective, err := resolveStandalone(opts)
	if err != nil || effective != nil {
		if effective != nil {
			return effective.SpecTests, err
		}
		return SpecTests{}, err
	}
	return resolveSpecTests(layers)
}
