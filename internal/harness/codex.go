package harness

// codexAdapter is the Codex CLI. A resolved model and effort are passed as
// config overrides (-c), Azure and OpenAI-compatible providers through
// OPENAI_* variables, and a consumer launch exposes the rendered .codex
// directory, when it exists, as CODEX_HOME.
type codexAdapter struct{}

func (codexAdapter) Kind() HarnessKind { return KindCodex }

func (codexAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	env, err := providerEnv(KindCodex, lc.ProviderConfig, lc.Model, lc)
	if err != nil {
		return nil, nil, err
	}
	var flags []string
	if lc.Model != "" {
		flags = append(flags, "-c", "model="+lc.Model)
	}
	if lc.Effort != "" {
		flags = append(flags, "-c", "model_reasoning_effort="+lc.Effort)
	}
	if dir := renderedDir(lc, ".codex"); dir != "" {
		if env == nil {
			env = map[string]string{}
		}
		env["CODEX_HOME"] = dir
	}
	return build(tmpl, lc.Fields, flags, env)
}

func (codexAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }
