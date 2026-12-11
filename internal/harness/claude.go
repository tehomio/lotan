package harness

import "github.com/tehomio/lotan/internal/config"

// claudeAdapter is Claude Code. Bedrock and Vertex providers select the
// matching CLAUDE_CODE_USE_* mode; a stealth launch adds the rendered
// .claude directory (subagents and skills) to the session.
type claudeAdapter struct{}

func (claudeAdapter) Kind() HarnessKind { return KindClaude }

func (claudeAdapter) ValidateCommand(argv []string, binding string) error {
	return config.ValidateHarnessCommand(config.WorkerHarnessClaude, argv, binding)
}

func (claudeAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	env, err := providerEnv(KindClaude, lc.ProviderConfig, lc.Model, lc)
	if err != nil {
		return nil, nil, err
	}
	var flags []string
	if dir := stealthDir(lc, ".claude"); dir != "" {
		flags = append(flags, "--add-dir", dir)
	}
	return build(tmpl, lc.Fields, flags, env)
}

func (claudeAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
