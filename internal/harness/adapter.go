// Package harness is the pluggable agent-harness seam of a worker pane: how
// the scheduler's [worker] command is templated and launched for
// pi, claude, codex or a generic agent, which environment an enterprise
// [providers.<name>] binding needs (Bedrock, Vertex, Azure OpenAI, a proxy),
// and where a consumer repository's rendered directories are mounted.
//
// internal/config owns the leaf command rules ([worker] command validation)
// and imports nothing from this package; this package imports config, tiers
// and assetroots.
package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/tiers"
)

// HarnessKind names a harness: "pi", "claude", "codex", "agy" or "generic".
type HarnessKind string

// The harness kinds, equal to the [worker] harness values.
const (
	KindPi      HarnessKind = config.WorkerHarnessPi
	KindClaude  HarnessKind = config.WorkerHarnessClaude
	KindCodex   HarnessKind = config.WorkerHarnessCodex
	KindAgy     HarnessKind = config.WorkerHarnessAgy
	KindGeneric HarnessKind = config.WorkerHarnessGeneric
)

// UsageFileName is the per-run usage document every adapter reads.
const UsageFileName = "worker-usage.json"

// LaunchContext is everything an Adapter needs to launch one pane.
type LaunchContext struct {
	// Fields are the placeholder values every harness expands in the command
	// template: {bead}, {title}, {worktree}, {run_dir}, {journal}, {repo},
	// {grants}, {base_branch}, and {model}/{effort} on a Build pane.
	Fields map[string]string
	// Model and Effort are the resolved pane model and effort ("" when the
	// command resolves none); Provider and Persona are the route and the
	// orchestrator persona they came from.
	Model, Effort, Provider, Persona string
	// ExternalRef is the bead's external tracker reference ("" when none).
	ExternalRef string
	// Roots locates a consumer repository's core and rendered assets; the zero
	// value, or the source checkout, adds no mount.
	Roots assetroots.Roots
	// ProviderConfig is the merged [providers.<Provider>] binding, nil when
	// the ladder declares none.
	ProviderConfig *tiers.ProviderConfig
	// Getenv reads the launching environment (the values of api_key_env and
	// auth_env names); nil reads nothing.
	Getenv func(string) string
}

// Adapter is one harness.
type Adapter interface {
	Kind() HarnessKind
	// BuildLaunch returns the agent argv for the command template tmpl (the
	// executable first, then templated arguments) and the extra environment
	// the agent needs. Harness flags and stealth mounts follow the executable.
	BuildLaunch(tmpl []string, lc LaunchContext) (argv []string, extraEnv map[string]string, err error)
	// ParseUsage reads the run's usage document; nil, nil when it has none.
	ParseUsage(runDir string) (map[string]any, error)
}

// For returns the Adapter of the [worker] harness kind. "" is pi.
func For(kind string) (Adapter, error) {
	switch kind {
	case "", config.WorkerHarnessPi:
		return piAdapter{}, nil
	case config.WorkerHarnessAgy:
		return agyAdapter{}, nil
	case config.WorkerHarnessClaude:
		return claudeAdapter{}, nil
	case config.WorkerHarnessCodex:
		return codexAdapter{}, nil
	case config.WorkerHarnessGeneric:
		return genericAdapter{}, nil
	}
	return nil, fmt.Errorf("harness: unknown harness %q", kind)
}

// LaunchEnv is the extra environment kind's adapter gives a pane routed to
// lc.ProviderConfig, without building an argv: what `shachar worker` exports
// to the agent. agy's is env-only: it needs no command template.
func LaunchEnv(kind string, lc LaunchContext) (map[string]string, error) {
	a, err := For(kind)
	if err != nil {
		return nil, err
	}
	if a.Kind() == KindAgy {
		return agyEnv(lc), nil
	}
	_, env, err := a.BuildLaunch([]string{string(a.Kind())}, lc)
	return env, err
}

// build is the shared BuildLaunch body: the executable, then flags, then the
// expanded arguments of tmpl; the environment is env.
func build(tmpl []string, fields map[string]string, flags []string, env map[string]string) ([]string, map[string]string, error) {
	if len(tmpl) == 0 {
		return nil, nil, errors.New("harness: empty command template")
	}
	argv := make([]string, 0, len(tmpl)+len(flags))
	argv = append(argv, tmpl[0])
	argv = append(argv, flags...)
	for _, part := range tmpl[1:] {
		rendered, err := ExpandTemplate(part, fields)
		if err != nil {
			return nil, nil, err
		}
		argv = append(argv, rendered)
	}
	return argv, env, nil
}

// renderedDir is the path of rel under the rendered root of a consumer launch
// when it exists; "" for the source checkout or a rendered path that is
// missing (a consumer not yet rendered launches as it would without one).
func renderedDir(lc LaunchContext, rel string) string {
	if lc.Roots.Scope != assetroots.ScopeConsumer || lc.Roots.RenderedRoot == "" {
		return ""
	}
	p := filepath.Join(lc.Roots.RenderedRoot, filepath.FromSlash(rel))
	if info, err := os.Stat(p); err != nil || !info.IsDir() {
		return ""
	}
	return p
}

// renderedSkills is one path per rendered skill of a consumer launch
// (<rendered>/.agents/skills/<name> holding a SKILL.md), sorted by name,
// skipping each name the worktree commits itself
// (<worktree>/.agents/skills/<name>/SKILL.md): Pi keeps the first skill of a
// name, so offering a duplicate would only warn, and the committed copy wins.
func renderedSkills(lc LaunchContext) []string {
	dir := renderedDir(lc, ".agents/skills")
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	worktree := lc.Fields["worktree"]
	var out []string
	for _, e := range entries {
		name := e.Name()
		skill := filepath.Join(dir, name)
		if !isFile(filepath.Join(skill, "SKILL.md")) {
			continue
		}
		if worktree != "" && isFile(filepath.Join(worktree, ".agents", "skills", name, "SKILL.md")) {
			continue
		}
		out = append(out, skill)
	}
	return out
}

func isFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func (lc LaunchContext) getenv(name string) string {
	if lc.Getenv == nil {
		return ""
	}
	return lc.Getenv(name)
}

// readUsage decodes <runDir>/worker-usage.json; a missing file is nil, nil.
func readUsage(runDir string) (map[string]any, error) {
	raw, err := os.ReadFile(filepath.Join(runDir, UsageFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("harness: read usage: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("harness: %s is not a JSON object: %w", UsageFileName, err)
	}
	return doc, nil
}

// providerEnv maps a [providers.<name>] binding onto the environment variables
// the harness named by kind reads for it. A backend the harness cannot reach
// is an error. Values forwarded from the launching environment (api_key_env,
// auth_env) are copied only when set.
func providerEnv(kind HarnessKind, pc *tiers.ProviderConfig, model string, lc LaunchContext) (map[string]string, error) {
	if pc == nil {
		return nil, nil
	}
	env := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			env[k] = v
		}
	}
	key := func(targets ...string) {
		if pc.APIKeyEnv == "" {
			return
		}
		for _, t := range targets {
			set(t, lc.getenv(pc.APIKeyEnv))
		}
	}
	unsupported := func() (map[string]string, error) {
		return nil, fmt.Errorf("harness: %s cannot reach provider backend %q", kind, pc.Backend)
	}
	switch pc.Backend {
	case "anthropic", "anthropic-compat":
		if kind == KindCodex {
			return unsupported()
		}
		set("ANTHROPIC_BASE_URL", pc.BaseURL)
		if kind == KindClaude {
			key("ANTHROPIC_AUTH_TOKEN")
			set("ANTHROPIC_CUSTOM_HEADERS", headerLines(pc.Headers))
		} else {
			key("ANTHROPIC_API_KEY")
		}
	case "openai", "openai-compat":
		if kind == KindClaude {
			return unsupported()
		}
		set("OPENAI_BASE_URL", pc.BaseURL)
		key("OPENAI_API_KEY")
	case "azure-openai":
		if kind == KindClaude {
			return unsupported()
		}
		set("OPENAI_BASE_URL", pc.BaseURL)
		set("OPENAI_API_VERSION", pc.APIVersion)
		set("AZURE_OPENAI_DEPLOYMENT", pc.Deployment)
		key("OPENAI_API_KEY", "AZURE_OPENAI_API_KEY")
	case "google":
		if kind != KindPi {
			return unsupported()
		}
		key("GEMINI_API_KEY")
	case "bedrock":
		if kind == KindCodex {
			return unsupported()
		}
		set("AWS_REGION", pc.Region)
		if kind == KindClaude {
			env["CLAUDE_CODE_USE_BEDROCK"] = "1"
			set("ANTHROPIC_MODEL", model)
		}
	case "vertex":
		if kind == KindCodex {
			return unsupported()
		}
		set("CLOUD_ML_REGION", pc.Region)
		set("ANTHROPIC_VERTEX_PROJECT_ID", pc.Project)
		if kind == KindClaude {
			env["CLAUDE_CODE_USE_VERTEX"] = "1"
			set("ANTHROPIC_MODEL", model)
		} else {
			set("GOOGLE_CLOUD_PROJECT", pc.Project)
		}
	default:
		return unsupported()
	}
	for _, name := range pc.AuthEnv {
		set(name, lc.getenv(name))
	}
	return env, nil
}

// headerLines renders static headers one "Name: value" per line, sorted.
func headerLines(h map[string]string) string {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	lines := make([]string, len(names))
	for i, k := range names {
		lines[i] = k + ": " + h[k]
	}
	return strings.Join(lines, "\n")
}
