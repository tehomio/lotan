package harness

// piAdapter is the Pi harness. Its placeholder expansion is the original Pi
// one; a consumer launch also passes Pi one --skill per rendered skill the
// worktree does not commit itself (renderedSkills). Pi has no
// settings-path flag: the pane's model and effort come from the scheduler
// reading <rendered>/.pi/settings.json.
type piAdapter struct{}

func (piAdapter) Kind() HarnessKind { return KindPi }

func (piAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	env, err := providerEnv(KindPi, lc.ProviderConfig, lc.Model, lc)
	if err != nil {
		return nil, nil, err
	}
	var flags []string
	for _, skill := range renderedSkills(lc) {
		flags = append(flags, "--skill", skill)
	}
	return build(tmpl, lc.Fields, flags, env)
}

func (piAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
