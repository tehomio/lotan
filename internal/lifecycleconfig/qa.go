package lifecycleconfig

import (
	"fmt"
)

// Defaults for the [qa] probe budget. Probes run only inside worker sandboxes.
const (
	qaDefaultMaxProbes      = 6
	qaDefaultTimeoutSeconds = 300
)

// QA is the resolved [qa] data-only lifecycle contract for adversarial QA
// probes. Every command field is data only: this package never executes it.
type QA struct {
	Enabled        Point[bool]     `json:"enabled"`
	Paths          Point[[]string] `json:"paths"`
	SetupCommand   Point[*string]  `json:"setup_command,omitempty"`
	ProbeCommand   Point[*string]  `json:"probe_command,omitempty"`
	PreviewURL     Point[*string]  `json:"preview_url,omitempty"`
	MaxProbes      Point[int]      `json:"max_probes"`
	TimeoutSeconds Point[int]      `json:"timeout_seconds"`
	Guidance       Point[*string]  `json:"guidance,omitempty"`
}

var qaRule = object(map[string]rule{
	// An empty string clears a lower layer's value for every optional string.
	"enabled":         boolValue,
	"paths":           list(uxPath),
	"setup_command":   optionalRule(singleLine),
	"probe_command":   optionalRule(singleLine),
	"preview_url":     optionalRule(previewURL),
	"max_probes":      intRange(1, 20),
	"timeout_seconds": intRange(30, 1800),
	"guidance":        guidanceText,
})

// resolveQA layers the present declaration layers (Core -> Global -> Repo ->
// HomeLocal), each field keeping the source of the layer that last set it, then
// checks that an enabled policy names at least one valid path.
func resolveQA(layers []layer) (QA, error) {
	q := QA{
		Enabled:        Point[bool]{false, Core},
		Paths:          Point[[]string]{[]string{}, Core},
		SetupCommand:   Point[*string]{nil, Core},
		ProbeCommand:   Point[*string]{nil, Core},
		PreviewURL:     Point[*string]{nil, Core},
		MaxProbes:      Point[int]{qaDefaultMaxProbes, Core},
		TimeoutSeconds: Point[int]{qaDefaultTimeoutSeconds, Core},
		Guidance:       Point[*string]{nil, Core},
	}
	for _, l := range layers {
		t := l.table.child("qa")
		if v, ok := t["enabled"]; ok {
			q.Enabled = Point[bool]{v.(bool), l.source}
		}
		if v, ok := t["paths"]; ok {
			q.Paths = Point[[]string]{texts(v), l.source}
		}
		if v, ok := t["setup_command"]; ok {
			q.SetupCommand = optional(v, l.source)
		}
		if v, ok := t["probe_command"]; ok {
			q.ProbeCommand = optional(v, l.source)
		}
		if v, ok := t["preview_url"]; ok {
			q.PreviewURL = optional(v, l.source)
		}
		if v, ok := t["max_probes"]; ok {
			q.MaxProbes = Point[int]{integer(v), l.source}
		}
		if v, ok := t["timeout_seconds"]; ok {
			q.TimeoutSeconds = Point[int]{integer(v), l.source}
		}
		if v, ok := t["guidance"]; ok {
			q.Guidance = optional(v, l.source)
		}
	}
	if q.Enabled.Value && len(q.Paths.Value) == 0 {
		return QA{}, fmt.Errorf("qa.paths is required when qa.enabled is true")
	}
	return q, nil
}

// ResolveQALayered resolves only the [qa] contract across Core -> Global ->
// Repo -> HomeLocal. It never executes a configured command.
func ResolveQALayered(opts ResolveOptions) (QA, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	layers, err := readLayers(opts)
	if err != nil {
		return QA{}, err
	}
	return resolveQA(layers)
}
