package lifecycleconfig

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// maxDevOpsBytes caps the raw lifecycle.toml that ParseDevOpsFromTOML decodes.
const maxDevOpsBytes = 64 << 10

// maxDevOpsNamed caps the workflows and suites tables.
const maxDevOpsNamed = 32

var (
	devopsName    = regexp.MustCompile(`^[A-Za-z0-9._:/ -]{1,128}$`)
	devopsRefName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

// DevOps is the resolved committable [devops] SLO table. It is numeric data
// only: nothing in this package measures CI or contacts a forge. Integer
// fields use 0 for "no limit"; the workflow and suite entries are keyed by
// name and each entry names the layer that declared it.
type DevOps struct {
	Enabled                     Point[bool]                      `json:"enabled"`
	DefaultBranch               Point[string]                    `json:"default_branch"`
	CIWallP50Seconds            Point[int]                       `json:"ci_wall_p50_seconds"`
	CIWallP90Seconds            Point[int]                       `json:"ci_wall_p90_seconds"`
	CIQueueP90Seconds           Point[int]                       `json:"ci_queue_p90_seconds"`
	MinCacheHitRatio            Point[float64]                   `json:"min_cache_hit_ratio"`
	MaxFlakeRate                Point[float64]                   `json:"max_flake_rate"`
	MaxFlakeWasteMinutesPerWeek Point[int]                       `json:"max_flake_waste_minutes_per_week"`
	MaxCIMergeWaitP90Seconds    Point[int]                       `json:"max_ci_merge_wait_p90_seconds"`
	MaxBuildWallP90Seconds      Point[int]                       `json:"max_build_wall_p90_seconds"`
	MinSLOComplianceRatio       Point[float64]                   `json:"min_slo_compliance_ratio"`
	Workflows                   map[string]Point[DevOpsWorkflow] `json:"workflows"`
	Suites                      map[string]Point[DevOpsSuite]    `json:"suites"`
}

// DevOpsWorkflow holds per-workflow CI limits. A nil field is unset.
type DevOpsWorkflow struct {
	WallP50Seconds   *int     `json:"wall_p50_seconds,omitempty"`
	WallP90Seconds   *int     `json:"wall_p90_seconds,omitempty"`
	QueueP90Seconds  *int     `json:"queue_p90_seconds,omitempty"`
	MinCacheHitRatio *float64 `json:"min_cache_hit_ratio,omitempty"`
	MaxFlakeRate     *float64 `json:"max_flake_rate,omitempty"`
}

// DevOpsSuite holds per-test-suite limits. A nil field is unset.
type DevOpsSuite struct {
	MaxDurationSeconds *int     `json:"max_duration_seconds,omitempty"`
	P90Seconds         *int     `json:"p90_seconds,omitempty"`
	MaxTestSeconds     *int     `json:"max_test_seconds,omitempty"`
	MaxFlakeRate       *float64 `json:"max_flake_rate,omitempty"`
}

// defaultDevOps is the inactive policy when no layer declares [devops].
func defaultDevOps() DevOps {
	return DevOps{
		Enabled:                     Point[bool]{false, Core},
		DefaultBranch:               Point[string]{"", Core},
		CIWallP50Seconds:            Point[int]{0, Core},
		CIWallP90Seconds:            Point[int]{0, Core},
		CIQueueP90Seconds:           Point[int]{0, Core},
		MinCacheHitRatio:            Point[float64]{0, Core},
		MaxFlakeRate:                Point[float64]{0, Core},
		MaxFlakeWasteMinutesPerWeek: Point[int]{0, Core},
		MaxCIMergeWaitP90Seconds:    Point[int]{0, Core},
		MaxBuildWallP90Seconds:      Point[int]{0, Core},
		MinSLOComplianceRatio:       Point[float64]{0.95, Core},
		Workflows:                   map[string]Point[DevOpsWorkflow]{},
		Suites:                      map[string]Point[DevOpsSuite]{},
	}
}

var (
	workflowFields = map[string]rule{
		"wall_p50_seconds":    intRange(1, 14400),
		"wall_p90_seconds":    intRange(1, 14400),
		"queue_p90_seconds":   intRange(1, 3600),
		"min_cache_hit_ratio": floatRange(0.05, 1.0),
		"max_flake_rate":      floatRange(0.001, 0.5),
	}
	suiteFields = map[string]rule{
		"max_duration_seconds": intRange(1, 86400),
		"p90_seconds":          intRange(1, 86400),
		"max_test_seconds":     intRange(1, 86400),
		"max_flake_rate":       floatRange(0.001, 0.5),
	}
	devopsRule = object(map[string]rule{
		"enabled":                          boolValue,
		"default_branch":                   optionalRule(gitRefName),
		"ci_wall_p50_seconds":              zeroOr(intRange(1, 14400)),
		"ci_wall_p90_seconds":              zeroOr(intRange(1, 14400)),
		"ci_queue_p90_seconds":             zeroOr(intRange(1, 3600)),
		"min_cache_hit_ratio":              zeroOr(floatRange(0.05, 1.0)),
		"max_flake_rate":                   zeroOr(floatRange(0.001, 0.5)),
		"max_flake_waste_minutes_per_week": zeroOr(intRange(1, 10000)),
		"max_ci_merge_wait_p90_seconds":    zeroOr(intRange(1, 86400)),
		"max_build_wall_p90_seconds":       zeroOr(intRange(1, 86400)),
		"min_slo_compliance_ratio":         floatRange(0.5, 1.0),
		"workflows":                        namedTable(workflowFields),
		"suites":                           namedTable(suiteFields),
	})
)

// gitRefName accepts a bounded git branch name: no whitespace, control
// characters, scheme, leading slash, empty or dot-prefixed segments, ".." or
// a trailing ".lock" or slash.
func gitRefName(value any, where string) error {
	if err := nonEmptyString(value, where); err != nil {
		return err
	}
	s := text(value)
	switch {
	case !devopsRefName.MatchString(s),
		strings.Contains(s, ".."), strings.Contains(s, "//"),
		strings.Contains(s, "/."), strings.HasSuffix(s, "/"),
		strings.HasSuffix(s, ".lock"):
		return fmt.Errorf("%s: must be a bounded git branch name", where)
	}
	return nil
}

// namedTable validates a workflows or suites table: at most 32 entries, each
// keyed by a bounded name and holding only the given numeric fields.
func namedTable(fields map[string]rule) rule {
	entry := object(fields)
	return func(value any, where string) error {
		t, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object", where)
		}
		if len(t) > maxDevOpsNamed {
			return fmt.Errorf("%s: at most %d entries", where, maxDevOpsNamed)
		}
		for _, name := range slices.Sorted(maps.Keys(t)) {
			if !devopsName.MatchString(name) {
				return fmt.Errorf("%s: invalid name %q", where, name)
			}
			if err := entry(t[name], where+"."+name); err != nil {
				return err
			}
		}
		return nil
	}
}

// zeroOr accepts the number 0, which means no limit, and otherwise defers to check.
func zeroOr(check rule) rule {
	return func(value any, where string) error {
		if n, ok := devopsNumber(value); ok && n == 0 {
			return nil
		}
		return check(value, where)
	}
}

// floatRange accepts a TOML integer or float within [low, high].
func floatRange(low, high float64) rule {
	return func(value any, where string) error {
		n, ok := devopsNumber(value)
		if !ok {
			return fmt.Errorf("%s: expected number", where)
		}
		if n < low || n > high {
			return fmt.Errorf("%s: must be between %g and %g", where, low, high)
		}
		return nil
	}
}

func boolish(value any) bool {
	b, _ := value.(bool)
	return b
}

// devopsNumber reads a finite TOML integer or float.
func devopsNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

func asTable(value any) table {
	t, _ := value.(map[string]any)
	return t
}

// resolveDevOps layers the built-in defaults and the present declaration
// layers (Core -> Global -> Repo -> HomeLocal). Scalar fields keep the layer
// that last set them; each workflow or suite entry merges per key across
// layers and keeps the layer that last declared its name. The effective
// combination is checked after layering.
func resolveDevOps(layers []layer) (DevOps, error) {
	d := defaultDevOps()
	for _, l := range layers {
		t := l.table.child("devops")
		if t == nil {
			continue
		}
		src := l.source
		if v, ok := t["enabled"]; ok {
			d.Enabled = Point[bool]{boolish(v), src}
		}
		if v, ok := t["default_branch"]; ok {
			d.DefaultBranch = Point[string]{text(v), src}
		}
		setInt(&d.CIWallP50Seconds, t, "ci_wall_p50_seconds", src)
		setInt(&d.CIWallP90Seconds, t, "ci_wall_p90_seconds", src)
		setInt(&d.CIQueueP90Seconds, t, "ci_queue_p90_seconds", src)
		setFloat(&d.MinCacheHitRatio, t, "min_cache_hit_ratio", src)
		setFloat(&d.MaxFlakeRate, t, "max_flake_rate", src)
		setInt(&d.MaxFlakeWasteMinutesPerWeek, t, "max_flake_waste_minutes_per_week", src)
		setInt(&d.MaxCIMergeWaitP90Seconds, t, "max_ci_merge_wait_p90_seconds", src)
		setInt(&d.MaxBuildWallP90Seconds, t, "max_build_wall_p90_seconds", src)
		setFloat(&d.MinSLOComplianceRatio, t, "min_slo_compliance_ratio", src)

		for name, raw := range t.child("workflows") {
			w := d.Workflows[name].Value
			applyWorkflow(&w, asTable(raw))
			d.Workflows[name] = Point[DevOpsWorkflow]{w, src}
		}
		for name, raw := range t.child("suites") {
			s := d.Suites[name].Value
			applySuite(&s, asTable(raw))
			d.Suites[name] = Point[DevOpsSuite]{s, src}
		}
	}
	if err := checkDevOps(d); err != nil {
		return DevOps{}, err
	}
	return d, nil
}

func setInt(p *Point[int], t table, key string, src Source) {
	if v, ok := t[key]; ok {
		*p = Point[int]{integer(v), src}
	}
}

func setFloat(p *Point[float64], t table, key string, src Source) {
	if v, ok := t[key]; ok {
		n, _ := devopsNumber(v)
		*p = Point[float64]{n, src}
	}
}

func applyWorkflow(w *DevOpsWorkflow, t table) {
	if v, ok := t["wall_p50_seconds"]; ok {
		n := integer(v)
		w.WallP50Seconds = &n
	}
	if v, ok := t["wall_p90_seconds"]; ok {
		n := integer(v)
		w.WallP90Seconds = &n
	}
	if v, ok := t["queue_p90_seconds"]; ok {
		n := integer(v)
		w.QueueP90Seconds = &n
	}
	if v, ok := t["min_cache_hit_ratio"]; ok {
		f, _ := devopsNumber(v)
		w.MinCacheHitRatio = &f
	}
	if v, ok := t["max_flake_rate"]; ok {
		f, _ := devopsNumber(v)
		w.MaxFlakeRate = &f
	}
}

func applySuite(s *DevOpsSuite, t table) {
	if v, ok := t["max_duration_seconds"]; ok {
		n := integer(v)
		s.MaxDurationSeconds = &n
	}
	if v, ok := t["p90_seconds"]; ok {
		n := integer(v)
		s.P90Seconds = &n
	}
	if v, ok := t["max_test_seconds"]; ok {
		n := integer(v)
		s.MaxTestSeconds = &n
	}
	if v, ok := t["max_flake_rate"]; ok {
		f, _ := devopsNumber(v)
		s.MaxFlakeRate = &f
	}
}

// checkDevOps enforces the cross-field and count bounds on the effective table.
func checkDevOps(d DevOps) error {
	if p50, p90 := d.CIWallP50Seconds.Value, d.CIWallP90Seconds.Value; p50 > 0 && p90 > 0 && p90 < p50 {
		return fmt.Errorf("devops.ci_wall_p90_seconds must be >= devops.ci_wall_p50_seconds")
	}
	if len(d.Workflows) > maxDevOpsNamed {
		return fmt.Errorf("devops.workflows: at most %d entries", maxDevOpsNamed)
	}
	if len(d.Suites) > maxDevOpsNamed {
		return fmt.Errorf("devops.suites: at most %d entries", maxDevOpsNamed)
	}
	for _, name := range slices.Sorted(maps.Keys(d.Workflows)) {
		v := d.Workflows[name].Value
		if v.WallP50Seconds != nil && v.WallP90Seconds != nil && *v.WallP90Seconds < *v.WallP50Seconds {
			return fmt.Errorf("devops.workflows.%s.wall_p90_seconds must be >= wall_p50_seconds", name)
		}
	}
	return nil
}

// ResolveDevOpsLayered resolves only the [devops] table across Core -> Global
// -> Repo -> HomeLocal. It never executes anything.
func ResolveDevOpsLayered(opts ResolveOptions) (DevOps, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	layers, err := readLayers(opts)
	if err != nil {
		return DevOps{}, err
	}
	return resolveDevOps(layers)
}

// ParseDevOpsFromTOML decodes and validates the [devops] table of one raw
// lifecycle.toml document, for bare-mirror server reads. Other tables are
// ignored, the input is capped at 64 KiB, and nothing is executed or read
// from disk.
func ParseDevOpsFromTOML(data []byte) (DevOps, error) {
	if len(data) > maxDevOpsBytes {
		return DevOps{}, fmt.Errorf("lifecycle.toml: larger than %d bytes", maxDevOpsBytes)
	}
	if !utf8.Valid(data) || bytes.HasPrefix(data, []byte("\uFEFF")) {
		return DevOps{}, fmt.Errorf("lifecycle.toml: invalid TOML encoding")
	}
	raw := make(map[string]any)
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return DevOps{}, fmt.Errorf("lifecycle.toml: invalid TOML: %w", err)
	}
	if v, ok := raw["devops"]; ok {
		if err := devopsRule(v, "devops"); err != nil {
			return DevOps{}, err
		}
	}
	return resolveDevOps([]layer{{Repo, repoFile, table(raw)}})
}
