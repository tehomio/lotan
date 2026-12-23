package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReleasePipelineLocalOnlyAndRefusal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	globalCfg := filepath.Join(home, ".lotan", "config.toml")
	if err := os.MkdirAll(filepath.Dir(globalCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalCfg, []byte(`
[release_pipeline]
golden_model = "sonnet"
golden_tier = "A"
golden_max_cost_usd = 5.0
rc_sandbox_image = "lotan-rc:latest"
hub_repo_id = "repo-123"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load(local): %v", err)
	}
	if cfg.ReleasePipeline.GoldenModel != "sonnet" ||
		cfg.ReleasePipeline.GoldenTier != "A" ||
		cfg.ReleasePipeline.GoldenMaxCostUSD != 5.0 ||
		cfg.ReleasePipeline.RCSandboxImage != "lotan-rc:latest" ||
		cfg.ReleasePipeline.HubRepoID != "repo-123" {
		t.Fatalf("unexpected ReleasePipeline: %+v", cfg.ReleasePipeline)
	}

	committed := filepath.Join(repo, ".agents", "lotan.toml")
	if err := os.MkdirAll(filepath.Dir(committed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(committed, []byte(`
[release_pipeline]
golden_tier = "A"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(repo, ""); err == nil {
		t.Fatalf("expected committed .agents/lotan.toml [release_pipeline] to be refused")
	}
}
