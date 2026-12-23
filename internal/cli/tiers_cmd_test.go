package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// tiersAgyCore is the shipped-style Antigravity companion of the test core.
const tiersAgyCore = `default_family = "gemini"

[tiers.frontier.gemini]
model = "core-gemini-frontier"
effort = "high"
[tiers.frontier.claude]
model = "core-claude-frontier"
effort = "high"
[tiers.capable.gemini]
model = "core-gemini-capable"
effort = "high"
[tiers.capable.claude]
model = "core-claude-capable"
effort = "high"
[tiers.balanced.gemini]
model = "core-gemini-balanced"
effort = "medium"
[tiers.balanced.claude]
model = "core-claude-balanced"
effort = "medium"
[tiers.efficient.gemini]
model = "core-gemini-efficient"
effort = "low"
[tiers.efficient.claude]
model = "core-claude-efficient"
effort = "low"
`

// tiersWorktreeOverride is a branch-local override of one agy binding.
const tiersWorktreeOverride = "[personas.review-sdet.gemini]\nmodel = \"worktree-gemini-sdet\"\neffort = \"high\"\n"

// tiersHome gives the test a private HOME and clears every variable that
// steers repository or asset discovery.
func tiersHome(t *testing.T) string {
	t.Helper()
	isolateEnvironment(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("LOTAN_STEALTH", "")
	t.Setenv("LOTAN_ASSETS_ROOT", "")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.test")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	return home
}

func tiersWrite(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// tiersCore is a core asset tree (adapter manifest, ladder and agy companion).
func tiersCore(t *testing.T) string {
	t.Helper()
	core := activateCheckout(t)
	tiersWrite(t, core, ".lotan/adapters/agy-tiers.toml", tiersAgyCore, 0o644)
	return core
}

// tiersPrimary is a git primary checkout carrying the core tree untracked, so a
// linked worktree of it has no .lotan/.
func tiersPrimary(t *testing.T) string {
	t.Helper()
	primary := tiersCore(t)
	tiersGit(t, primary, "init", "-q", "-b", "main")
	tiersGit(t, primary, "commit", "-q", "--allow-empty", "-m", "init")
	return primary
}

func tiersGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// tiersWorktree adds a linked worktree of primary with a branch-local agy
// override and returns it.
func tiersWorktree(t *testing.T, primary string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	tiersGit(t, primary, "worktree", "add", "-q", "-b", "feature", wt)
	tiersWrite(t, wt, ".agents/agy-tiers.toml", tiersWorktreeOverride, 0o644)
	return wt
}

func tiersResolve(t *testing.T, argv ...string) (int, tiersResolvePayload, string, string) {
	t.Helper()
	code, out, errs := runCapture(t, argv...)
	var p tiersResolvePayload
	if code == exitOK && strings.Contains(strings.Join(argv, " "), "--json") {
		if err := json.Unmarshal([]byte(out), &p); err != nil {
			t.Fatalf("stdout is not the JSON document: %v\n%s", err, out)
		}
	}
	return code, p, out, errs
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Offline `lotan tiers resolve` CLI resolver
func TestTiersResolvePiBindingTextAndJSON(t *testing.T) {
	tiersHome(t)
	core := tiersCore(t)

	code, out, errs := runCapture(t, "--repo", core, "tiers", "resolve", "review-sdet")
	if code != exitOK || errs != "" {
		t.Fatalf("tiers resolve = %d, stderr %q", code, errs)
	}
	if want := "review-sdet (balanced): anthropic claude-sonnet-5-5 / medium\n"; out != want {
		t.Errorf("text = %q, want %q", out, want)
	}

	// --json is accepted before tiers and after resolve alike.
	for _, argv := range [][]string{
		{"--repo", core, "--json", "tiers", "resolve", "review-sdet"},
		{"--repo", core, "tiers", "resolve", "review-sdet", "--json"},
	} {
		code, p, out, errs := tiersResolve(t, argv...)
		if code != exitOK || errs != "" {
			t.Fatalf("%v = %d, stderr %q", argv, code, errs)
		}
		want := tiersResolvePayload{
			Schema: "lotan.tiers.resolve/v1", Persona: "review-sdet", Tier: "balanced", Target: "pi",
			Provider: "anthropic", Model: "claude-sonnet-5-5", Effort: "medium",
		}
		if p != want {
			t.Errorf("%v = %+v, want %+v", argv, p, want)
		}
		if strings.Contains(out, `"family"`) {
			t.Errorf("pi document names a family: %s", out)
		}
	}

	code, _, _, errs = tiersResolve(t, "--repo", core, "tiers", "resolve", "--provider", "openai", "review-sdet")
	if code != exitTiersUnresolved || !strings.Contains(errs, `no binding for provider "openai"`) {
		t.Errorf("unbound provider = %d, stderr %q; want exit 1", code, errs)
	}
}

func TestTiersResolveAgyFamilies(t *testing.T) {
	tiersHome(t)
	core := tiersCore(t)

	code, p, _, errs := tiersResolve(t, "--repo", core, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if code != exitOK || errs != "" {
		t.Fatalf("agy default = %d, stderr %q", code, errs)
	}
	want := tiersResolvePayload{
		Schema: "lotan.tiers.resolve/v1", Persona: "review-sdet", Tier: "balanced", Target: "agy",
		Family: "gemini", Model: "core-gemini-balanced", Effort: "medium",
	}
	if p != want {
		t.Errorf("agy default = %+v, want %+v", p, want)
	}

	_, p, _, _ = tiersResolve(t, "--repo", core, "tiers", "resolve", "--agy", "--family", "claude", "--json", "release-mechanic")
	if p.Family != "claude" || p.Model != "core-claude-efficient" || p.Effort != "low" || p.Provider != "" {
		t.Errorf("agy claude = %+v", p)
	}

	code, out, _ := runCapture(t, "--repo", core, "tiers", "resolve", "--agy", "review-sdet")
	if code != exitOK || out != "review-sdet (balanced): gemini core-gemini-balanced / medium\n" {
		t.Errorf("agy text = %d %q", code, out)
	}

	code, _, _, errs = tiersResolve(t, "--repo", core, "tiers", "resolve", "--agy", "--family", "mistral", "review-sdet")
	if code != exitTiersUnresolved || !strings.Contains(errs, `family "mistral"`) {
		t.Errorf("unknown family = %d, stderr %q; want exit 1", code, errs)
	}
}

func TestTiersResolveRefusesWhatTheLadderCannotSatisfy(t *testing.T) {
	tiersHome(t)
	core := tiersCore(t)
	code, _, _, errs := tiersResolve(t, "--repo", core, "tiers", "resolve", "no-such-persona")
	if code != exitTiersUnresolved || !strings.Contains(errs, `unknown persona "no-such-persona"`) {
		t.Errorf("unknown persona = %d, stderr %q; want exit 1", code, errs)
	}

	// A malformed agy companion refuses --agy but leaves the Pi binding alone.
	tiersWrite(t, core, ".agents/agy-tiers.toml", "[tiers.balanced.gemini]\nmodel = \"has space\"\neffort = \"low\"\n", 0o644)
	code, _, _, errs = tiersResolve(t, "--repo", core, "tiers", "resolve", "--agy", "review-sdet")
	if code != exitTiersUnresolved || errs == "" {
		t.Errorf("invalid agy layer = %d, stderr %q; want exit 1", code, errs)
	}
	if code, _, _, _ = tiersResolve(t, "--repo", core, "tiers", "resolve", "review-sdet"); code != exitOK {
		t.Errorf("pi resolve with invalid agy layer = %d, want 0", code)
	}
}

func TestTiersResolveHoldsFlooredPersonasToTheirTier(t *testing.T) {
	tiersHome(t)
	core := tiersCore(t)
	tiersWrite(t, core, ".lotan/adapters/adapter.toml", mustRead(t, core, ".lotan/adapters/adapter.toml")+
		"\n[persona.pi.video-producer]\nmodel = \"anthropic/claude-haiku-5-5\"\neffort = \"low\"\n", 0o644)
	tiersWrite(t, core, ".lotan/adapters/tiers.toml", mustRead(t, core, ".lotan/adapters/tiers.toml")+
		"\n[personas.video-producer]\ntier = \"efficient\"\n", 0o644)
	code, _, _, errs := tiersResolve(t, "--repo", core, "tiers", "resolve", "video-producer")
	if code != exitTiersUnresolved || !strings.Contains(errs, "below minimum tier") {
		t.Errorf("floored persona = %d, stderr %q; want exit 1 naming the floor", code, errs)
	}
}

func mustRead(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Offline `lotan tiers resolve` CLI resolver
func TestTiersResolveLinkedWorktreeWithoutLotan(t *testing.T) {
	tiersHome(t)
	primary := tiersPrimary(t)
	wt := tiersWorktree(t, primary)
	t.Chdir(wt)

	// Core defaults come from the primary checkout; the worktree's own
	// .agents/agy-tiers.toml layers over them.
	_, p, _, errs := tiersResolve(t, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if p.Model != "worktree-gemini-sdet" || p.Effort != "high" || errs != "" {
		t.Errorf("worktree override = %+v, stderr %q", p, errs)
	}
	_, p, _, _ = tiersResolve(t, "tiers", "resolve", "--agy", "--json", "release-mechanic")
	if p.Model != "core-gemini-efficient" {
		t.Errorf("primary core default = %+v", p)
	}

	// $LOTAN_REPO names the primary as the core, but the git toplevel of the
	// cwd still decides the repo layers.
	t.Setenv("LOTAN_REPO", primary)
	_, p, _, _ = tiersResolve(t, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if p.Model != "worktree-gemini-sdet" {
		t.Errorf("with LOTAN_REPO = %+v", p)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Offline `lotan tiers resolve` CLI resolver
func TestTiersResolveStealthIgnoresCheckoutAgents(t *testing.T) {
	home := tiersHome(t)
	primary := tiersPrimary(t)
	wt := tiersWorktree(t, primary)
	tiersWrite(t, wt, ".agents/tiers.toml", "[personas.review-sdet]\ntier = \"frontier\"\n", 0o644)
	t.Chdir(wt)
	t.Setenv("LOTAN_STEALTH", "1")
	t.Setenv("LOTAN_ASSETS_ROOT", primary)
	// A trusted home layer still applies.
	tiersWrite(t, home, ".lotan/agy-tiers.toml", "[tiers.efficient.gemini]\nmodel = \"home-gemini-efficient\"\neffort = \"low\"\n", 0o600)

	_, p, _, errs := tiersResolve(t, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if p.Model != "core-gemini-balanced" || p.Tier != "balanced" || errs != "" {
		t.Errorf("stealth read the checkout: %+v, stderr %q", p, errs)
	}
	_, p, _, _ = tiersResolve(t, "tiers", "resolve", "--agy", "--json", "release-mechanic")
	if p.Model != "home-gemini-efficient" {
		t.Errorf("stealth skipped the home layer: %+v", p)
	}
}

func TestTiersResolveLocalStealthModeIgnoresCheckoutAgents(t *testing.T) {
	home := tiersHome(t)
	primary := tiersPrimary(t)
	wt := tiersWorktree(t, primary)
	layout, err := config.ResolveLayout(wt)
	if err != nil {
		t.Fatal(err)
	}
	tiersWrite(t, layout.RepoDir, "config.toml", "[repo]\nmode = \"stealth\"\n", 0o600)
	// Stealth's core is ~/.lotan/user-assets, not the checkout.
	userCore := config.UserAssetsDir(home)
	for _, rel := range []string{".lotan/adapters/adapter.toml", ".lotan/adapters/tiers.toml", ".lotan/adapters/agy-tiers.toml"} {
		tiersWrite(t, userCore, rel, mustRead(t, primary, rel), 0o644)
	}
	t.Chdir(wt)

	_, p, _, errs := tiersResolve(t, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if p.Model != "core-gemini-balanced" || errs != "" {
		t.Errorf("[repo] mode = stealth read the checkout: %+v, stderr %q", p, errs)
	}
}

func TestTiersResolveOutsideRepoFallsBackToUserScope(t *testing.T) {
	home := tiersHome(t)
	userCore := config.UserAssetsDir(home)
	core, repo := tiersCore(t), tiersPrimary(t)
	for _, rel := range []string{".lotan/adapters/adapter.toml", ".lotan/adapters/tiers.toml", ".lotan/adapters/agy-tiers.toml"} {
		tiersWrite(t, userCore, rel, mustRead(t, core, rel), 0o644)
	}
	t.Chdir(t.TempDir())

	_, p, _, errs := tiersResolve(t, "tiers", "resolve", "--agy", "--json", "review-sdet")
	if p.Model != "core-gemini-balanced" || errs != "" {
		t.Errorf("outside a repo = %+v, stderr %q", p, errs)
	}

	// --user resolves the same ladder from inside a repository whose own
	// checkout assets and .agents/* are ignored.
	tiersWrite(t, repo, ".agents/agy-tiers.toml", tiersWorktreeOverride, 0o644)
	t.Chdir(repo)
	_, p, _, _ = tiersResolve(t, "tiers", "resolve", "--user", "--agy", "--json", "review-sdet")
	if p.Model != "core-gemini-balanced" {
		t.Errorf("--user read the checkout: %+v", p)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Offline `lotan tiers resolve` CLI resolver
func TestTiersResolveUsageErrors(t *testing.T) {
	tiersHome(t)
	core := tiersCore(t)
	for name, argv := range map[string][]string{
		"no verb":                  {"tiers"},
		"unknown verb":             {"tiers", "list"},
		"missing persona":          {"tiers", "resolve"},
		"extra positional":         {"tiers", "resolve", "review-sdet", "extra"},
		"invalid persona":          {"tiers", "resolve", "Review_SDET"},
		"family without agy":       {"tiers", "resolve", "--family", "gemini", "review-sdet"},
		"provider with agy":        {"tiers", "resolve", "--agy", "--provider", "anthropic", "review-sdet"},
		"user with explicit repo":  {"--repo", core, "tiers", "resolve", "--user", "review-sdet"},
		"unknown flag":             {"tiers", "resolve", "--bogus", "review-sdet"},
		"persona with path escape": {"tiers", "resolve", "../review-sdet"},
	} {
		code, out, errs := runCapture(t, argv...)
		if code != exitUsage || out != "" || !strings.Contains(errs, "usage:") {
			t.Errorf("%s: %v = %d, stdout %q, stderr %q; want exit 2 with usage", name, argv, code, out, errs)
		}
	}
	if code, out, _ := runCapture(t, "tiers", "-h"); code != exitOK || !strings.Contains(out, "tiers resolve") {
		t.Errorf("tiers -h = %d, stdout %q", code, out)
	}
}
