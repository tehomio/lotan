package lifecycleconfig

// Epic acceptance modes.
const (
	AcceptanceModeRequired = "required"
	AcceptanceModeOff      = "off"

	DefaultAcceptanceMaxRemediationRounds = 2
	maxAcceptanceRemediationRounds        = 5
)

var acceptanceModeTokens = []string{AcceptanceModeRequired, AcceptanceModeOff}

// Acceptance is the resolved [acceptance] epic acceptance gate policy. It is
// pure data; each field names the layer that set it.
type Acceptance struct {
	Mode                 Point[string] `json:"mode"`
	MaxRemediationRounds Point[int]    `json:"max_remediation_rounds"`
}

var acceptanceRule = object(map[string]rule{
	"mode":                   oneOf(acceptanceModeTokens...),
	"max_remediation_rounds": intRange(0, maxAcceptanceRemediationRounds),
})

// resolveAcceptance layers the built-in defaults and the present declaration
// layers (Core -> Global -> Repo -> HomeLocal), each field keeping the source
// of the layer that last set it.
func resolveAcceptance(layers []layer) Acceptance {
	a := Acceptance{
		Mode:                 Point[string]{AcceptanceModeRequired, Core},
		MaxRemediationRounds: Point[int]{DefaultAcceptanceMaxRemediationRounds, Core},
	}
	for _, l := range layers {
		t := l.table.child("acceptance")
		if v, ok := t["mode"]; ok {
			a.Mode = Point[string]{text(v), l.source}
		}
		if v, ok := t["max_remediation_rounds"]; ok {
			a.MaxRemediationRounds = Point[int]{integer(v), l.source}
		}
	}
	return a
}

// ResolveAcceptanceLayered resolves only the [acceptance] policy across
// Core -> Global -> Repo -> HomeLocal. When CoreRoot holds the materialized
// core declaration it delegates to ResolveLayered; otherwise it falls back to
// built-in defaults while still honoring the remaining present layers (failing
// closed on any unreadable or invalid layer).
func ResolveAcceptanceLayered(opts ResolveOptions) (Acceptance, error) {
	layers, effective, err := resolveStandalone(opts)
	if err != nil || effective != nil {
		if effective != nil {
			return effective.Acceptance, err
		}
		return Acceptance{}, err
	}
	return resolveAcceptance(layers), nil
}

// resolveStandalone returns the full Effective when the core declaration
// exists. Otherwise it returns the present optional layers for a policy
// resolver to apply over its built-in defaults.
func resolveStandalone(opts ResolveOptions) ([]layer, *Effective, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	core, _, err := readTable(opts.CoreRoot, coreFile)
	if err != nil {
		return nil, nil, err
	}
	if core != nil {
		effective, err := ResolveLayered(opts)
		return nil, &effective, err
	}
	layers, err := readOptionalLayers(opts)
	return layers, nil, err
}
