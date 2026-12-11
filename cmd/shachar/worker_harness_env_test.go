package main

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
	adapterDir := filepath.Join(repo, ".shachar", "adapters")
	if err := os.MkdirAll(adapterDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ladder := "default_provider = \"bedrock\"\n[tiers.cheap.bedrock]\nmodel = \"m\"\neffort = \"low\"\n[providers.bedrock]\nbackend = \"bedrock\"\nregion = \"eu-west-1\"\n"
	if err := os.WriteFile(filepath.Join(adapterDir, "tiers.toml"), []byte(ladder), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := assetroots.Roots{RepoRoot: repo, CoreRoot: repo, RenderedRoot: repo}
	spawned := []events.Event{{Event: events.RunSpawned, Data: map[string]any{"provider": "bedrock", "model": "claude-x"}}}

	cfg := config.DefaultConfig(repo)
	cfg.Worker.Harness = config.WorkerHarnessClaude
	got := workerHarnessEnv(cfg, roots, spawned)
	if got["AWS_REGION"] != "eu-west-1" || got["CLAUDE_CODE_USE_BEDROCK"] != "1" || got["ANTHROPIC_MODEL"] != "claude-x" {
		t.Errorf("claude env = %v, want the bedrock provider selected with region eu-west-1 and model claude-x", got)
	}
	// Before run.spawned is journalled the ladder's default provider is used.
	if got := workerHarnessEnv(cfg, roots, nil); got["AWS_REGION"] != "eu-west-1" || got["CLAUDE_CODE_USE_BEDROCK"] != "1" {
		t.Errorf("default-provider env = %v", got)
	}
	cfg.Worker.Harness = config.WorkerHarnessGeneric
	if got := workerHarnessEnv(cfg, roots, spawned); len(got) != 0 {
		t.Errorf("generic env = %v, want none", got)
	}
}
