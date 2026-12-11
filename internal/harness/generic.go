package harness

import (
	"maps"

	"github.com/tehomio/lotan/internal/config"
)

// genericAdapter runs any literal executable. It maps no provider
// environment and adds no flag; it expands the full placeholder set, so a
// custom agent learns the route, persona and asset roots from its argv.
type genericAdapter struct{}

func (genericAdapter) Kind() HarnessKind { return KindGeneric }

func (genericAdapter) ValidateCommand(argv []string, binding string) error {
	return config.ValidateHarnessCommand(config.WorkerHarnessGeneric, argv, binding)
}

func (genericAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	fields := maps.Clone(lc.Fields)
	if fields == nil {
		fields = map[string]string{}
	}
	fields["provider"] = lc.Provider
	fields["persona"] = lc.Persona
	fields["external_ref"] = lc.ExternalRef
	fields["assets_root"] = lc.Roots.CoreRoot
	fields["rendered_root"] = lc.Roots.RenderedRoot
	return build(tmpl, fields, nil, nil)
}

func (genericAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
