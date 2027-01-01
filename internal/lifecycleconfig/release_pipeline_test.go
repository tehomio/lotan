package lifecycleconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveReleasePipelineLayering(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	coreRoot := t.TempDir()
	globalDir := filepath.Join(home, ".lotan")
	repoRoot := t.TempDir()
	homeLocalDir := filepath.Join(home, ".lotan/repos/test")

	writeTestFile(t, filepath.Join(coreRoot, ".lotan/adapters/lifecycle.toml"), `
[quality_gates]
test = "go test ./..."
lint = "go vet ./..."
format = "gofmt -w ."

[terminal_gate]
default = "ready-pr"
allowed = ["ready-pr"]

[handoff]
default = "branch"
allowed = ["branch"]

[security_trigger]
tokens = []

[[package_owners]]
persona = "junior-engineer"
engineer_tier = "junior"
paths = []

[release]
mode = "none"
allowed = ["none"]

[release.pipeline]
archetype = "versioned-artifact"
deterministic_timeout_minutes = 20
agentic_timeout_minutes = 15
max_rc_cycles = 2
staging_required_for = []
golden_dataset_dir = ".agents/benchmarks/release-regression"
tier_a_timeout_minutes = 5
tier_b_max_tasks = 8
tier_b_max_cost_usd = 5.0
`)

	writeTestFile(t, filepath.Join(globalDir, "lifecycle.toml"), `
[release.pipeline]
tier_b_max_cost_usd = 10.0
`)

	writeTestFile(t, filepath.Join(repoRoot, ".agents/lifecycle.toml"), `
[release.pipeline]
archetype = "staged-monorepo"
staging_required_for = ["solo", "migration"]

[release.pipeline.risk_paths]
solo_prefixes = ["proto/"]
solo_tokens = ["vault"]
migration_files = ["db/migrations.go"]
proto_files = ["proto/hub.proto"]
`)

	writeTestFile(t, filepath.Join(homeLocalDir, "lifecycle.toml"), `
[release.pipeline]
max_rc_cycles = 1
`)

	eff, err := ResolveLayered(ResolveOptions{
		CoreRoot:    coreRoot,
		GlobalDir:   globalDir,
		RepoRoot:    repoRoot,
		RepoHomeDir: homeLocalDir,
	})
	if err != nil {
		t.Fatalf("ResolveLayered: %v", err)
	}

	p := eff.Release.Pipeline
	if p.Archetype.Value != "staged-monorepo" || p.Archetype.Source != Repo {
		t.Fatalf("Archetype = %+v, want staged-monorepo from repo", p.Archetype)
	}
	if p.TierBMaxCostUSD.Value != 10.0 || p.TierBMaxCostUSD.Source != Global {
		t.Fatalf("TierBMaxCostUSD = %+v, want 10.0 from global", p.TierBMaxCostUSD)
	}
	if p.MaxRCCycles.Value != 1 || p.MaxRCCycles.Source != HomeLocal {
		t.Fatalf("MaxRCCycles = %+v, want 1 from home-local", p.MaxRCCycles)
	}
	if p.DeterministicTimeoutMinutes.Value != 20 || p.DeterministicTimeoutMinutes.Source != Core {
		t.Fatalf("DeterministicTimeoutMinutes = %+v, want 20 from core", p.DeterministicTimeoutMinutes)
	}
	if got := p.StagingRequired(); len(got) != 2 || got[0] != "solo" || got[1] != "migration" {
		t.Fatalf("StagingRequired = %v, want [solo migration] from repo", got)
	}
	if len(p.RiskPaths.SoloPrefixes.Value) != 1 || p.RiskPaths.SoloPrefixes.Value[0] != "proto/" || p.RiskPaths.SoloPrefixes.Source != Repo {
		t.Fatalf("SoloPrefixes = %+v, want [proto/] from repo", p.RiskPaths.SoloPrefixes)
	}
}

func TestReleasePipelineValidation(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{"deterministic_timeout_minutes > 20", "[release.pipeline]\ndeterministic_timeout_minutes = 21\n", "release.pipeline.deterministic_timeout_minutes: must be between 1 and 20"},
		{"agentic_timeout_minutes > 15", "[release.pipeline]\nagentic_timeout_minutes = 16\n", "release.pipeline.agentic_timeout_minutes: must be between 1 and 15"},
		{"max_rc_cycles > 2", "[release.pipeline]\nmax_rc_cycles = 3\n", "release.pipeline.max_rc_cycles: must be between 1 and 2"},
		{"tier_a_timeout_minutes > 5", "[release.pipeline]\ntier_a_timeout_minutes = 6\n", "release.pipeline.tier_a_timeout_minutes: must be between 1 and 5"},
		{"tier_b_max_tasks > 8", "[release.pipeline]\ntier_b_max_tasks = 9\n", "release.pipeline.tier_b_max_tasks: must be between 1 and 8"},
		{"tier_b_max_cost_usd <= 0", "[release.pipeline]\ntier_b_max_cost_usd = 0\n", "release.pipeline.tier_b_max_cost_usd: must be finite, > 0, and <= 25"},
		{"tier_b_max_cost_usd > 25", "[release.pipeline]\ntier_b_max_cost_usd = 25.1\n", "release.pipeline.tier_b_max_cost_usd: must be finite, > 0, and <= 25"},
		{"invalid archetype", "[release.pipeline]\narchetype = \"unknown\"\n", "release.pipeline.archetype: not an allowed value"},
		{"absolute golden_dataset_dir", "[release.pipeline]\ngolden_dataset_dir = \"/etc/passwd\"\n", "release.pipeline.golden_dataset_dir: must be a non-empty relative path"},
		{"traversal solo_prefixes", "[release.pipeline.risk_paths]\nsolo_prefixes = [\"../secret\"]\n", "release.pipeline.risk_paths.solo_prefixes[0]: must be a non-empty relative path"},
		{"backslash migration_files", "[release.pipeline.risk_paths]\nmigration_files = [\"db\\\\mig.go\"]\n", "release.pipeline.risk_paths.migration_files[0]: must be a non-empty relative path"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coreRoot := t.TempDir()
			repoRoot := t.TempDir()
			writeTestFile(t, filepath.Join(coreRoot, ".lotan/adapters/lifecycle.toml"), `
[quality_gates]
test = "go test ./..."
lint = "go vet ./..."
format = "gofmt -w ."

[terminal_gate]
default = "ready-pr"
allowed = ["ready-pr"]

[handoff]
default = "branch"
allowed = ["branch"]

[security_trigger]
tokens = []

[[package_owners]]
persona = "junior-engineer"
engineer_tier = "junior"
paths = []
`)
			writeTestFile(t, filepath.Join(repoRoot, ".agents/lifecycle.toml"), tc.toml)
			_, err := ResolveLayered(ResolveOptions{CoreRoot: coreRoot, RepoRoot: repoRoot})
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error for %s = %q, want substring %q", tc.name, err.Error(), tc.want)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReleasePipelineStagingRequiredOmittedVersusEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	core := t.TempDir()
	writeTestFile(t, filepath.Join(core, ".lotan/adapters/lifecycle.toml"), `
[quality_gates]
test = "go test ./..."
lint = "go vet ./..."
format = "gofmt -w ."

[terminal_gate]
default = "ready-pr"
allowed = ["ready-pr"]

[handoff]
default = "branch"
allowed = ["branch"]

[security_trigger]
tokens = []

[[package_owners]]
persona = "junior-engineer"
engineer_tier = "junior"
paths = []

[release]
mode = "none"
allowed = ["none"]

[release.pipeline]
staging_required_for = []
`)
	for _, tc := range []struct {
		name string
		repo string
		want []string // nil: omitted
	}{
		{"omitted everywhere above core", "", nil},
		{"explicit empty in the repo layer", "[release.pipeline]\nstaging_required_for = []\n", []string{}},
		{"explicit list in the repo layer", "[release.pipeline]\nstaging_required_for = [\"ui\"]\n", []string{"ui"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if tc.repo != "" {
				writeTestFile(t, filepath.Join(repo, ".agents/lifecycle.toml"), tc.repo)
			}
			p, err := ResolveReleasePipelineLayered(ResolveOptions{CoreRoot: core, RepoRoot: repo})
			if err != nil {
				t.Fatalf("ResolveReleasePipelineLayered: %v", err)
			}
			got := p.StagingRequired()
			if (got == nil) != (tc.want == nil) || len(got) != len(tc.want) || (len(got) > 0 && got[0] != tc.want[0]) {
				t.Fatalf("StagingRequired = %#v, want %#v", got, tc.want)
			}
		})
	}
}
