package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	agyCommand = `["agy", "acp", "--dangerously-skip-permissions", "--model", "{model}", "{grants}"]`
	piCommand  = `["pi", "--model", "{model}", "{grants}"]`

	agyPiWorker = "[worker]\nharnesses = ['agy', 'pi']\n" +
		"[worker.profiles.agy]\ncommand = " + agyCommand + "\n" +
		"[worker.profiles.pi]\ncommand = " + piCommand + "\n"

	// agyTierLadder binds the tiers of tierTestLadder for both agy families.
	agyTierLadder = `default_family = 'gemini'
[tiers.frontier.gemini]
model = 'gemini-4-neon-high'
effort = 'high'
[tiers.frontier.claude]
model = 'claude-opus-5-5'
effort = 'high'
[tiers.efficient.gemini]
model = 'gemini-4-hydrogen-low'
effort = 'low'
[tiers.efficient.claude]
model = 'claude-sonnet-5-5'
effort = 'low'
[research.gemini]
model = 'gemini-4-neon-high'
effort = 'high'
[research.claude]
model = 'claude-opus-5-5'
effort = 'high'
`
)

func wantConfigError(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("err = %v, want a config error", err)
	}
	for _, w := range wants {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerHarnessesListLoads(t *testing.T) {
	buf := captureRetiredKeyWarnings(t)
	cfg, err := loadLocal(t, agyPiWorker)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := []string{"agy", "pi"}; !reflect.DeepEqual(cfg.Worker.Harnesses, want) || cfg.Worker.Harness != "agy" {
		t.Errorf("Harnesses = %v, Harness = %q; want %v and agy", cfg.Worker.Harnesses, cfg.Worker.Harness, want)
	}
	if buf.Len() != 0 {
		t.Errorf("warnings = %q, want none", buf.String())
	}
	if !cfg.Worker.HasHarness("agy") || cfg.Worker.HasHarness("claude") {
		t.Errorf("HasHarness wrong for %v", cfg.Worker.Harnesses)
	}
	if got := cfg.Worker.CommandsFor("pi").Command; !reflect.DeepEqual([]string(got), []string{"pi", "--model", "{model}", "{grants}"}) {
		t.Errorf("CommandsFor(pi) = %v", got)
	}
	if got, err := cfg.RequireWorkerCommand(); err != nil || got[0] != "agy" {
		t.Errorf("RequireWorkerCommand = %v, %v; want the agy profile command", got, err)
	}
	if !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"agy-gemini", "anthropic"}) {
		t.Errorf("AuthKeys = %v, want [agy-gemini anthropic]", cfg.Usage.AuthKeys)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerHarnessScalarIsOneElementAlias(t *testing.T) {
	for name, tc := range map[string]struct {
		local         string
		harness       string
		harnesses     []string
		wantCommandOf string
	}{
		"scalar only": {"[worker]\nharness = 'claude'\ncommand = ['claude', '-p']\n", "claude", []string{"claude"}, "claude"},
		"list only":   {"[worker]\nharnesses = ['claude', 'pi']\ncommand = ['claude']\n[worker.profiles.pi]\ncommand = ['pi']\n", "claude", []string{"claude", "pi"}, "claude"},
		"both agree":  {"[worker]\nharness = 'pi'\nharnesses = ['pi']\n", "pi", []string{"pi"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadLocal(t, tc.local)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Worker.Harness != tc.harness || !reflect.DeepEqual(cfg.Worker.Harnesses, tc.harnesses) {
				t.Errorf("Harness = %q Harnesses = %v; want %q %v", cfg.Worker.Harness, cfg.Worker.Harnesses, tc.harness, tc.harnesses)
			}
			if got := cfg.Worker.CommandsFor(tc.harness).Command; tc.wantCommandOf == "" && len(got) != 0 || tc.wantCommandOf != "" && got[0] != tc.wantCommandOf {
				t.Errorf("CommandsFor(%s) = %v, want the top-level command", tc.harness, got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerHarnessesRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		local string
		wants []string
	}{
		"scalar and list disagree": {"[worker]\nharness = 'claude'\nharnesses = ['pi']\n", []string{"[worker]", "harnesses"}},
		"empty list":               {"[worker]\nharnesses = []\n", []string{"[worker] harnesses"}},
		"duplicate":                {"[worker]\nharnesses = ['pi', 'pi']\n[worker.profiles.pi]\ncommand = ['pi']\n", []string{"[worker] harnesses", `"pi"`}},
		"unknown":                  {"[worker]\nharnesses = ['pi', 'bogus']\n", []string{"[worker] harnesses", `"bogus"`}},
		"later harness has no profile": {"[worker]\nharnesses = ['agy', 'pi']\n[worker.profiles.agy]\ncommand = " + agyCommand + "\n",
			[]string{"[worker.profiles.pi] command"}},
		"profile for an unlisted harness": {"[worker]\nharnesses = ['pi']\n[worker.profiles.claude]\ncommand = ['claude']\n", []string{"[worker.profiles.claude]", "harnesses"}},
		"agy --server":                    {"[worker]\nharnesses = ['agy']\n[worker.profiles.agy]\ncommand = ['agy', 'acp', '--server']\n", []string{"[worker]", "--server"}},
		"agy --server=<value>":            {"[worker]\nharness = 'agy'\ncommand = ['agy', 'acp', '--server=http://127.0.0.1:9999', '{grants}']\n", []string{"[worker]", "--server"}},
		"agy without acp":                 {"[worker]\nharness = 'agy'\ncommand = ['agy', '--model', '{model}']\n", []string{"[worker]", "acp"}},
		"agy executable":                  {"[worker]\nharness = 'agy'\ncommand = ['pi', 'acp']\n", []string{"[worker]", "agy"}},
		"profile argv is checked for its harness": {"[worker]\nharnesses = ['agy', 'pi']\n[worker.profiles.agy]\ncommand = " + agyCommand + "\n[worker.profiles.pi]\ncommand = ['claude']\n",
			[]string{"[worker]", "pi"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadLocal(t, tc.local)
			wantConfigError(t, err, tc.wants...)
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerHarnessKeysAreRefusedInTheCommittedLayer(t *testing.T) {
	for name, tc := range map[string]struct{ body, key string }{
		"harnesses":                      {"[worker]\nharnesses = ['pi']\n", "worker.harnesses"},
		"profiles":                       {"[worker.profiles.agy]\ncommand = " + agyCommand + "\n", "worker.profiles"},
		"claude_review_order":            {"[antigravity]\nclaude_review_order = ['pi', 'agy']\n", "antigravity.claude_review_order"},
		"claude_review_order wrong type": {"[antigravity]\nclaude_review_order = 123\n", "antigravity.claude_review_order"},
		"default_family stays ok":        {"[antigravity]\ndefault_family = 'claude'\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			root, explicit := writeLayers(t, tc.body, "", "")
			_, err := Load(root, explicit)
			if tc.key == "" {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			wantConfigError(t, err, tc.key, "local layer")
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestAntigravityClaudeReviewOrder(t *testing.T) {
	cfg, err := loadLocal(t, "")
	if err != nil || !reflect.DeepEqual(cfg.Antigravity.ClaudeReviewOrder, []string{"agy", "pi"}) || !cfg.Antigravity.AllowsPiReviewFailover() {
		t.Fatalf("default order = %v, %v", cfg.Antigravity.ClaudeReviewOrder, err)
	}
	if !cfg.Antigravity.Equal(DefaultAntigravity()) {
		t.Errorf("a default Antigravity differs from itself")
	}
	for name, tc := range map[string]struct {
		order string
		want  []string
		pi    bool
	}{
		"pi first": {"['pi', 'agy']", []string{"pi", "agy"}, true},
		"agy only": {"['agy']", []string{"agy"}, false},
		"pi only":  {"['pi']", []string{"pi"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadLocal(t, "[antigravity]\nclaude_review_order = "+tc.order+"\n")
			if err != nil || !reflect.DeepEqual(cfg.Antigravity.ClaudeReviewOrder, tc.want) || cfg.Antigravity.AllowsPiReviewFailover() != tc.pi {
				t.Fatalf("order = %v pi=%v err=%v; want %v pi=%v", cfg.Antigravity.ClaudeReviewOrder, cfg.Antigravity.AllowsPiReviewFailover(), err, tc.want, tc.pi)
			}
			if cfg.Antigravity.Equal(DefaultAntigravity()) == !reflect.DeepEqual(tc.want, []string{"agy", "pi"}) {
				t.Errorf("Equal does not see the order differ")
			}
		})
	}
	for name, order := range map[string]string{
		"empty":     "[]",
		"unknown":   "['agy', 'claude']",
		"duplicate": "['agy', 'agy']",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadLocal(t, "[antigravity]\nclaude_review_order = "+order+"\n")
			wantConfigError(t, err, "antigravity.claude_review_order")
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestAPIBudgetFailsClosedWithAgyListed(t *testing.T) {
	for name, tc := range map[string]struct {
		worker, budget string
		refused        bool
	}{
		"usd per day with agy listed": {"harnesses = ['agy', 'pi']\n[worker.profiles.pi]\ncommand = ['pi']\n", "max_usd_per_day = 25.0\n", true},
		"usd per run, scalar agy":     {"harness = 'agy'\n", "max_usd_per_run = 1.5\n", true},
		"tokens per day, scalar agy":  {"harness = 'agy'\n", "max_tokens_per_day = 1000\n", true},
		"tokens per run, agy listed":  {"harnesses = ['pi', 'agy']\n[worker.profiles.agy]\ncommand = " + agyCommand + "\n", "max_tokens_per_run = 1000\n", true},
		"no caps with agy":            {"harness = 'agy'\n", "warn_ratio = 0.5\n", false},
		"cap without agy":             {"harness = 'pi'\n", "max_usd_per_day = 25.0\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadLocal(t, "[worker]\n"+tc.worker+"[usage.api_budget]\n"+tc.budget)
			if tc.refused {
				wantConfigError(t, err, "usage.api_budget", "worker.harnesses")
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Usage.APIBudget.HasCaps() != (tc.budget != "warn_ratio = 0.5\n") {
				t.Errorf("HasCaps = %v for %q", cfg.Usage.APIBudget.HasCaps(), tc.budget)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Fleet providers are bound by the tier ladder
// @spec-drift-reviewed: lotan-3ou1
func TestAuthKeysDefaultAndCompatibleWithHarnesses(t *testing.T) {
	for name, tc := range map[string]struct {
		worker string
		want   []string
	}{
		"pi first (unchanged)":   {"harnesses = ['pi', 'agy']\n[worker.profiles.agy]\ncommand = " + agyCommand + "\n", []string{"anthropic"}},
		"agy alone":              {"harness = 'agy'\n", []string{"agy-gemini", "agy-claude"}},
		"agy first with another": {"harnesses = ['agy', 'claude']\n[worker.profiles.claude]\ncommand = ['claude']\n", []string{"agy-gemini", "anthropic"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadLocal(t, "[worker]\n"+tc.worker)
			if err != nil || !reflect.DeepEqual(cfg.Usage.AuthKeys, tc.want) {
				t.Fatalf("AuthKeys = %v, %v; want %v", cfg.Usage.AuthKeys, err, tc.want)
			}
		})
	}
	for name, tc := range map[string]struct{ worker, keys string }{
		"custom provider on a non-agy harness": {"harnesses = ['claude']\n[worker.profiles.claude]\ncommand = ['claude']\n", "['corp-bedrock']"},
		"agy provider with agy listed":         {"harnesses = ['pi', 'agy']\n[worker.profiles.agy]\ncommand = " + agyCommand + "\n", "['agy-claude', 'anthropic']"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadLocal(t, "[worker]\n"+tc.worker+"[usage]\nauth_keys = "+tc.keys+"\n"); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
	for name, tc := range map[string]struct{ worker, keys string }{
		"agy provider without agy":           {"harnesses = ['pi']\n", "['agy-gemini']"},
		"anthropic with agy as the only one": {"harnesses = ['agy']\n", "['anthropic']"},
		"custom provider with agy only":      {"harnesses = ['agy']\n", "['corp-bedrock']"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadLocal(t, "[worker]\n"+tc.worker+"[usage]\nauth_keys = "+tc.keys+"\n")
			wantConfigError(t, err, "worker.harnesses", "usage.auth_keys")
		})
	}
	if !ProviderHarnessCompatible("google-ai-ultra", "claude") || ProviderHarnessCompatible("agy-claude", "pi") || ProviderHarnessCompatible("anthropic", "agy") {
		t.Error("ProviderHarnessCompatible disagrees with the provider/harness table")
	}
}

func agyLadderRepo(t *testing.T, local string) string {
	t.Helper()
	repo := tierRepo(t, tierTestLadder, "")
	write(t, mustLayout(t, repo).UserCoreRoot, tiers.AgyDefaultPath, agyTierLadder)
	write(t, repo, LocalConfigRelPath, local)
	return repo
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Fleet providers are bound by the tier ladder
func TestAgyProvidersValidateAgainstTheAgyTierLadder(t *testing.T) {
	t.Run("agy defaults validate both families", func(t *testing.T) {
		isolateEnv(t)
		cfg, err := Load(agyLadderRepo(t, "[worker]\nharness = 'agy'\n"), "")
		if err != nil || !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"agy-gemini", "agy-claude"}) {
			t.Fatalf("AuthKeys = %v, %v", cfg.Usage.AuthKeys, err)
		}
	})
	t.Run("a missing agy-tiers.toml is refused", func(t *testing.T) {
		isolateEnv(t)
		repo := tierRepo(t, tierTestLadder, "")
		write(t, repo, LocalConfigRelPath, "[worker]\nharness = 'agy'\n")
		_, err := Load(repo, "")
		wantConfigError(t, err, "agy-tiers.toml")
	})
	t.Run("a family the agy ladder lacks is refused", func(t *testing.T) {
		isolateEnv(t)
		repo := tierRepo(t, tierTestLadder, "")
		geminiOnly := "default_family = 'gemini'\n[tiers.frontier.gemini]\nmodel = 'gemini-4-neon-high'\neffort = 'high'\n[tiers.efficient.gemini]\nmodel = 'gemini-4-hydrogen-low'\neffort = 'low'\n"
		write(t, mustLayout(t, repo).UserCoreRoot, tiers.AgyDefaultPath, geminiOnly)
		write(t, repo, LocalConfigRelPath, "[worker]\nharness = 'agy'\n")
		_, err := Load(repo, "")
		wantConfigError(t, err, "usage.auth_keys", `"agy-claude"`, `"claude"`)
	})
	t.Run("google-ai-ultra loads once the ladder binds it", func(t *testing.T) {
		isolateEnv(t)
		ladder := tierTestLadder + "[tiers.frontier.google-ai-ultra]\nmodel = 'f-gemini'\neffort = 'high'\n[tiers.efficient.google-ai-ultra]\nmodel = 'e-gemini'\neffort = 'low'\n"
		repo := tierRepo(t, ladder, "")
		write(t, repo, LocalConfigRelPath, "[usage]\nauth_keys = ['anthropic', 'google-ai-ultra']\n")
		cfg, err := Load(repo, "")
		if err != nil || !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"anthropic", "google-ai-ultra"}) {
			t.Fatalf("AuthKeys = %v, %v", cfg.Usage.AuthKeys, err)
		}
	})
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerProfilesMergeFieldByFieldAcrossLayers(t *testing.T) {
	root, explicit := writeLayers(t, "", agyPiWorker, "[worker.profiles.pi]\nresearch_command = ['pi', '--research']\n")
	cfg, err := Load(root, explicit)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	pi := cfg.Worker.Profiles["pi"]
	if want := (StringList{"pi", "--model", "{model}", "{grants}"}); !reflect.DeepEqual(pi.Command, want) {
		t.Errorf("pi command = %q, want the first layer's %q", pi.Command, want)
	}
	if want := (StringList{"pi", "--research"}); !reflect.DeepEqual(pi.ResearchCommand, want) {
		t.Errorf("pi research_command = %q, want %q", pi.ResearchCommand, want)
	}
	if len(cfg.Worker.Profiles["agy"].Command) == 0 {
		t.Error("agy profile lost by the later layer")
	}
}
