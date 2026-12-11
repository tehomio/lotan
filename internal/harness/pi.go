package harness

import "github.com/tehomio/lotan/internal/config"

// piAdapter is the Pi harness. Its placeholder expansion is the original Pi
// one; a stealth launch also points Pi at the rendered settings and skills.
type piAdapter struct{}

func (piAdapter) Kind() HarnessKind { return KindPi }

func (piAdapter) ValidateCommand(argv []string, binding string) error {
	return config.ValidateHarnessCommand(config.WorkerHarnessPi, argv, binding)
}

func (piAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	env, err := providerEnv(KindPi, lc.ProviderConfig, lc.Model, lc)
	if err != nil {
		return nil, nil, err
	}
	var flags []string
	if settings := stealthDir(lc, ".pi/settings.json"); settings != "" {
		flags = append(flags, "--settings", settings, "--skill", stealthDir(lc, ".agents/skills"))
	}
	return build(tmpl, lc.Fields, flags, env)
}

func (piAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
