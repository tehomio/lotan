package harness

// claudeAdapter is Claude Code. Bedrock and Vertex providers select the
// matching CLAUDE_CODE_USE_* mode; a consumer launch adds the rendered
// .claude directory (subagents and skills), when it exists, to the session.
type claudeAdapter struct{}

func (claudeAdapter) Kind() HarnessKind { return KindClaude }

func (claudeAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	env, err := providerEnv(KindClaude, lc.ProviderConfig, lc.Model, lc)
	if err != nil {
		return nil, nil, err
	}
	var flags []string
	if dir := renderedDir(lc, ".claude"); dir != "" {
		flags = append(flags, "--add-dir", dir)
	}
	return build(tmpl, lc.Fields, flags, env)
}

func (claudeAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
