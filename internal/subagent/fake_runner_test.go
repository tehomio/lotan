package subagent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/tiers"
)

type recordedCall struct {
	Argv    []string
	Stdin   string
	Cwd     string
	Timeout time.Duration
}

type fakeRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	results []CommandResult
	handler func(argv []string, stdin string, cwd string, timeout time.Duration) CommandResult
}

func (f *fakeRunner) Run(_ context.Context, argv []string, stdin string, cwd string, timeout time.Duration) CommandResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]string(nil), argv...)
	f.calls = append(f.calls, recordedCall{Argv: cp, Stdin: stdin, Cwd: cwd, Timeout: timeout})
	if f.handler != nil {
		return f.handler(cp, stdin, cwd, timeout)
	}
	if len(f.results) == 0 {
		return CommandResult{ReturnCode: 0, Stdout: `{"output":"ok"}`}
	}
	r := f.results[0]
	f.results = f.results[1:]
	return r
}

func (f *fakeRunner) Calls() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

const testAdapterTOML = `
review_shell = ["qa-breaker"]

[roles]
senior-engineer = "author"
review-senior-engineer = "review"
qa-breaker = "review"

[persona.pi.senior-engineer]

[persona.pi.review-senior-engineer]
excludeTools = "edit, write, bg_run_pi_attested"

[persona.pi.qa-breaker]
excludeTools = "edit, write, bg_run_pi_attested"
`

const testTiersTOML = `
default_provider = "anthropic"

[tiers.capable.anthropic]
model = "claude-opus-5-5"
effort = "high"

[tiers.capable.google-ai-ultra]
model = "gemini-4-neon"
effort = "high"

[personas.senior-engineer]
tier = "capable"
effort = "medium"

[personas.review-senior-engineer]
tier = "capable"
effort = "medium"

[personas.qa-breaker]
tier = "capable"
`

const testAgyTiersTOML = `
default_family = "gemini"

[tiers.capable.gemini]
model = "gemini-4-neon-high"
effort = "high"

[tiers.capable.claude]
model = "claude-opus-5-5-high"
effort = "high"

[personas.senior-engineer.gemini]
model = "gemini-4-neon-medium"
effort = "medium"

[personas.senior-engineer.claude]
model = "claude-opus-5-5-medium"
effort = "medium"

[personas.review-senior-engineer.gemini]
model = "gemini-4-neon-high"
effort = "high"

[personas.review-senior-engineer.claude]
model = "claude-opus-5-5-high"
effort = "high"

[personas.qa-breaker.gemini]
model = "gemini-4-neon-high"
effort = "high"

[personas.qa-breaker.claude]
model = "claude-opus-5-5-high"
effort = "high"
`

func setupBrokerFixture(t *testing.T) (repoRoot, homeDir, lotanHome string, loadOpts tiers.LoadOptions) {
	t.Helper()
	repoRoot = t.TempDir()
	homeDir = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(homeDir); err == nil {
		homeDir = resolved
	}
	if err := os.Chmod(homeDir, 0o700); err != nil {
		t.Fatalf("chmod homeDir: %v", err)
	}
	t.Setenv("HOME", homeDir)
	lotanHome = filepath.Join(homeDir, ".lotan")
	if err := os.MkdirAll(lotanHome, 0o700); err != nil {
		t.Fatalf("mkdir lotanHome: %v", err)
	}
	if err := os.Chmod(lotanHome, 0o700); err != nil {
		t.Fatalf("chmod lotanHome: %v", err)
	}
	adaptersDir := filepath.Join(repoRoot, ".lotan", "adapters")
	if err := os.MkdirAll(adaptersDir, 0o755); err != nil {
		t.Fatalf("mkdir adapters: %v", err)
	}
	for name, body := range map[string]string{
		"adapter.toml":   testAdapterTOML,
		"tiers.toml":     testTiersTOML,
		"agy-tiers.toml": testAgyTiersTOML,
	} {
		if err := os.WriteFile(filepath.Join(adaptersDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	loadOpts = tiers.LoadOptions{
		CoreRoot: repoRoot,
		RepoRoot: repoRoot,
	}
	return repoRoot, homeDir, lotanHome, loadOpts
}
