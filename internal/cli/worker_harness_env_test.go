package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// TestWorkerHarnessEnvMapsTheSpawnedProvider: a Claude pane journalled onto a
// Bedrock provider gets the Bedrock variables of that provider's binding, and
// a pane with no provider binding (Pi on the default ladder) gets none.
func TestWorkerHarnessEnvMapsTheSpawnedProvider(t *testing.T) {
	repo := t.TempDir()
	// The provider binding is local-only: it lives in the private home tiers.toml.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	// The core ladder is the user core's; the provider binding is local-only:
	// it lives in the private user layer (~/.lotan/overlay/tiers.toml).
	userLayer := filepath.Join(home, ".lotan", "overlay")
	adapterDir := filepath.Join(home, ".lotan", "user-assets", ".lotan", "adapters")
	for _, dir := range []string{userLayer, adapterDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	shipped := "default_provider = \"bedrock\"\n[tiers.cheap.bedrock]\nmodel = \"m\"\neffort = \"low\"\n"
	if err := os.WriteFile(filepath.Join(adapterDir, "tiers.toml"), []byte(shipped), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := "[providers.bedrock]\nbackend = \"bedrock\"\nregion = \"eu-west-1\"\n"
	if err := os.WriteFile(filepath.Join(userLayer, "tiers.toml"), []byte(providers), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig(repo)
	roots, err := assetroots.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spawned := []events.Event{{Event: events.RunSpawned, Data: map[string]any{"provider": "bedrock", "model": "claude-x"}}}

	cfg.Worker.Harness = config.WorkerHarnessClaude
	got := workerHarnessEnv(cfg, cfg.Worker.Harness, roots, spawned)
	if got["AWS_REGION"] != "eu-west-1" || got["CLAUDE_CODE_USE_BEDROCK"] != "1" || got["ANTHROPIC_MODEL"] != "claude-x" {
		t.Errorf("claude env = %v, want the bedrock provider selected with region eu-west-1 and model claude-x", got)
	}
	// Before run.spawned is journalled the ladder's default provider is used.
	if got := workerHarnessEnv(cfg, cfg.Worker.Harness, roots, nil); got["AWS_REGION"] != "eu-west-1" || got["CLAUDE_CODE_USE_BEDROCK"] != "1" {
		t.Errorf("default-provider env = %v", got)
	}
	// A colliding local [worker] env key never clobbers the provider binding;
	// a key of its own still reaches the worker.
	cfg.Worker.Env = config.EnvVars{"AWS_REGION": "us-west-2", "OPERATOR_VAR": "kept"}
	if got := workerExtraEnv(cfg, cfg.Worker.Harness, spawned); got["AWS_REGION"] != "eu-west-1" || got["OPERATOR_VAR"] != "kept" {
		t.Errorf("worker extra env = %v, want the provider's AWS_REGION over [worker] env and OPERATOR_VAR kept", got)
	}
	cfg.Worker.Env = nil
	cfg.Worker.Harness = config.WorkerHarnessGeneric
	if got := workerHarnessEnv(cfg, cfg.Worker.Harness, roots, spawned); len(got) != 0 {
		t.Errorf("generic env = %v, want none", got)
	}
}

// TestWorkerHarnessEnvFollowsARevivedProvider: a revive that re-decides the
// provider (agy-gemini -> agy-claude) exports the revived provider's agy
// family, not the original spawn's.
func TestWorkerHarnessEnvFollowsARevivedProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.DefaultConfig(t.TempDir())
	records := []events.Event{
		{Event: events.RunSpawned, Data: map[string]any{"provider": events.ProviderAgyGemini}},
		{Event: events.RunRevived, Data: map[string]any{"provider": events.ProviderAgyClaude}},
	}
	got := workerHarnessEnv(cfg, config.WorkerHarnessAgy, assetroots.Roots{}, records)
	if got["LOTAN_AGY_FAMILY"] != "claude" {
		t.Errorf("agy env after revive = %v, want LOTAN_AGY_FAMILY=claude", got)
	}
}

// TestWorkerHarnessEnvAgyDefaultsToTheLadderFamily: an agy pane with no agy
// provider journalled (a oneshot, or before run.spawned lands) exports the
// agy ladder's default family.
func TestWorkerHarnessEnvAgyDefaultsToTheLadderFamily(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	adapterDir := filepath.Join(home, ".lotan", "user-assets", ".lotan", "adapters")
	if err := os.MkdirAll(adapterDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"tiers.toml":     "default_provider = \"anthropic\"\n[tiers.cheap.anthropic]\nmodel = \"m\"\neffort = \"low\"\n",
		"agy-tiers.toml": "default_family = \"claude\"\n[tiers.cheap.claude]\nmodel = \"cl\"\neffort = \"low\"\n",
	} {
		if err := os.WriteFile(filepath.Join(adapterDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.DefaultConfig(t.TempDir())
	roots, err := assetroots.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := workerHarnessEnv(cfg, config.WorkerHarnessAgy, roots, nil); got["LOTAN_AGY_FAMILY"] != "claude" {
		t.Errorf("agy env with no provider = %v, want LOTAN_AGY_FAMILY=claude", got)
	}
}
