package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/tiers"
)

const tierTestAdapter = `
[targets.pi]
skills = "x"

[persona.pi.architect]
model = "anthropic/claude-opus-5-5"
effort = "high"

[persona.pi.builder]
model = "anthropic/claude-sonnet-5-5"
effort = "medium"

[persona.pi.mechanic]
model = "openrouter/vendor/model-x"
effort = "low"
`

const tierTestLadder = `
default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "f-claude"
effort = "high"
[tiers.frontier.openai-codex]
model = "f-gpt"
effort = "xhigh"

[tiers.efficient.anthropic]
model = "e-claude"
effort = "low"
[tiers.efficient.openai-codex]
model = "e-gpt"
effort = "low"

[personas.architect]
tier = "frontier"

[personas.builder]
tier = "efficient"

[personas.mechanic]
tier = "efficient"
`

// tierRepo is a checkout root holding the adapter manifest, a tier ladder (the
// product default layer) and the committed scheduler policy. An empty ladder
// or policy writes no file.
func tierRepo(t *testing.T, ladder, policy string) string {
	t.Helper()
	repo := newRepo(t)
	write(t, repo, tiers.AdapterPath, tierTestAdapter)
	if ladder != "" {
		write(t, repo, tiers.DefaultPath, ladder)
	}
	if policy != "" {
		write(t, repo, NeutralConfigRelPath, policy)
	}
	return repo
}

func mustLadder(t *testing.T, ladder string) *tiers.Ladder {
	t.Helper()
	l, err := tiers.Parse([]byte(tierTestAdapter), []byte(ladder), nil)
	if err != nil {
		t.Fatalf("tiers.Parse: %v", err)
	}
	return l
}

func TestLoadTierKeys(t *testing.T) {
	t.Run("defaults with a ladder", func(t *testing.T) {
		cfg, err := Load(tierRepo(t, tierTestLadder, ""), "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TopTier.Tier != "frontier" || cfg.TopTier.TierSet {
			t.Fatalf("TopTier = %#v", cfg.TopTier)
		}
	})
	t.Run("set flags follow the layers", func(t *testing.T) {
		repo := tierRepo(t, tierTestLadder, "[top_tier]\nfrontier_persona = \"architect\"\n")
		write(t, repo, LocalConfigRelPath, "[top_tier]\ntier = \"efficient\"\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatal(err)
		}
		want := TopTier{Tier: "efficient", TierSet: true}
		if cfg.TopTier != want {
			t.Fatalf("TopTier = %#v, want %#v", cfg.TopTier, want)
		}
	})
	t.Run("tiers merge key by key across layers", func(t *testing.T) {
		repo := tierRepo(t, tierTestLadder, "[spawn_budget.tiers]\nfrontier = 10\nefficient = 20\n")
		write(t, repo, LocalConfigRelPath, "[spawn_budget.tiers]\nefficient = 30\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]float64{"frontier": 10, "efficient": 30}
		if !reflect.DeepEqual(cfg.SpawnBudget.Tiers, want) {
			t.Fatalf("Tiers = %v, want %v", cfg.SpawnBudget.Tiers, want)
		}
	})
	t.Run("no ladder checks nothing", func(t *testing.T) {
		body := "[top_tier]\ntier = \"nonexistent\"\n[spawn_budget.tiers]\nnope = 5\n[usage]\nauth_keys = [\"whatever\"]\n"
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, body)
		if _, err := Load(repo, ""); err != nil {
			t.Fatalf("Load without a ladder: %v", err)
		}
	})
	t.Run("accepted with a ladder", func(t *testing.T) {
		for name, body := range map[string]string{
			"top tier set":        "[top_tier]\ntier = \"efficient\"\n",
			"budget for a tier":   "[spawn_budget.tiers]\nfrontier = 1\nefficient = 2\n",
			"providers in ladder": "[usage]\nauth_keys = [\"anthropic\", \"openai-codex\"]\n",
		} {
			t.Run(name, func(t *testing.T) {
				if _, err := Load(tierRepo(t, tierTestLadder, body), ""); err != nil {
					t.Fatalf("Load: %v", err)
				}
			})
		}
	})
	t.Run("home tier layers bind enterprise providers", func(t *testing.T) {
		repo := tierRepo(t, tierTestLadder, "[usage]\nauth_keys = [\"corp-bedrock\"]\n[spawn_budget.tiers]\ncorp = 5\n")
		writePrivate := func(path, body string) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writePrivate(filepath.Join(os.Getenv("HOME"), ".shachar", "tiers.toml"), "default_provider = \"corp-bedrock\"\n[providers.corp-bedrock]\nbackend = \"bedrock\"\nregion = \"us-east-1\"\nauth_env = [\"AWS_PROFILE\"]\n"+
			"[tiers.frontier.corp-bedrock]\nmodel = \"f\"\neffort = \"high\"\n[tiers.efficient.corp-bedrock]\nmodel = \"e\"\neffort = \"low\"\n")
		writePrivate(filepath.Join(filepath.Dir(homeLayerPath(t, repo)), "tiers.toml"), "[tiers.corp.anthropic]\nmodel = \"c\"\neffort = \"low\"\n[tiers.corp.openai-codex]\nmodel = \"c\"\neffort = \"low\"\n[tiers.corp.corp-bedrock]\nmodel = \"c\"\neffort = \"low\"\n")
		if _, err := Load(repo, ""); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		const efficientOnly = `
default_provider = "anthropic"
[tiers.efficient.anthropic]
model = "e-claude"
effort = "low"
[personas.architect]
tier = "efficient"
[personas.builder]
tier = "efficient"
[personas.mechanic]
tier = "efficient"
`
		for name, c := range map[string]struct {
			ladder, body string
			wants        []string
			notWants     []string
		}{
			"unknown top tier": {tierTestLadder, "[top_tier]\ntier = \"nonexistent\"\n",
				[]string{"top_tier.tier", `"nonexistent"`, "tier ladder"}, nil},
			"default top tier absent from the ladder": {efficientOnly, "",
				[]string{"top_tier.tier", `"frontier"`}, nil},
			"bad top tier shape": {tierTestLadder, "[top_tier]\ntier = \"Bad_Name\"\n",
				[]string{"top_tier.tier must match"}, nil},
			"empty top tier": {tierTestLadder, "[top_tier]\ntier = \"\"\n",
				[]string{"top_tier.tier must match"}, nil},
			"budget key outside the ladder": {tierTestLadder, "[spawn_budget.tiers]\nnope = 98765\n",
				[]string{"spawn_budget.tiers.nope", `"nope"`}, []string{"98765"}},
			"budget key bad shape": {tierTestLadder, "[spawn_budget.tiers]\n\"Bad_Name\" = 1\n",
				[]string{"spawn_budget.tiers key", `"Bad_Name"`}, nil},
			"budget value zero": {tierTestLadder, "[spawn_budget.tiers]\nfrontier = 0\n",
				[]string{"spawn_budget.tiers.frontier must be a finite number above 0"}, nil},
			"budget value nan": {tierTestLadder, "[spawn_budget.tiers]\nfrontier = nan\n",
				[]string{"spawn_budget.tiers.frontier must be a finite number above 0"}, nil},
			"retired antigravity-gemini is refused, not rewritten": {tierTestLadder, "[usage]\nauth_keys = [\"anthropic\", \"antigravity-gemini\"]\n",
				[]string{"usage.auth_keys", `"antigravity-gemini"`, `"google-ai-ultra"`, NeutralConfigRelPath}, nil},
			"native google-ai-ultra needs a ladder binding": {tierTestLadder, "[usage]\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n",
				[]string{"usage.auth_keys", `"google-ai-ultra"`, "tier ladder"}, nil},
			"auth key outside the ladder": {tierTestLadder, "[usage]\nauth_keys = [\"anthropic\", \"bogus\"]\n",
				[]string{NeutralConfigRelPath, "usage.auth_keys", `"bogus"`, "tier ladder"}, nil},
			"built-in auth key outside the ladder": {`
default_provider = "openai-codex"
[tiers.frontier.openai-codex]
model = "f-gpt"
effort = "high"
[personas.architect]
tier = "frontier"
[personas.builder]
tier = "frontier"
[personas.mechanic]
tier = "frontier"
`, "", []string{"built-in default", "usage.auth_keys", `"anthropic"`}, nil},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := Load(tierRepo(t, c.ladder, c.body), "")
				if err == nil {
					t.Fatal("Load accepted it")
				}
				if !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("not a config error: %v", err)
				}
				for _, want := range c.wants {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q lacks %q", err, want)
					}
				}
				for _, not := range c.notWants {
					if strings.Contains(err.Error(), not) {
						t.Errorf("error %q must not contain %q", err, not)
					}
				}
			})
		}
	})
	t.Run("a broken ladder is a config error", func(t *testing.T) {
		_, err := Load(tierRepo(t, "[tiers.x]\nbogus = 1\n", ""), "")
		if err == nil || !errors.Is(err, errs.ErrConfig) {
			t.Fatalf("err = %v, want a config error", err)
		}
	})
}

func TestResolveTopTier(t *testing.T) {
	ladder := mustLadder(t, tierTestLadder)
	noTiers := &tiers.Ladder{}
	for name, c := range map[string]struct {
		top     TopTier
		ladder  *tiers.Ladder
		want    string
		wantErr []string
	}{
		"nil ladder":           {TopTier{Tier: "frontier"}, nil, "", nil},
		"ladder with no tiers": {TopTier{Tier: "whatever", TierSet: true}, noTiers, "", nil},
		"default tier":         {TopTier{Tier: "frontier"}, ladder, "frontier", nil},
		"explicit tier":        {TopTier{Tier: "efficient", TierSet: true}, ladder, "efficient", nil},
		"unknown tier":         {TopTier{Tier: "nope", TierSet: true}, ladder, "", []string{"top_tier.tier", `"nope"`, ".agents/tiers.toml"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveTopTier(c.top, c.ladder)
			if len(c.wantErr) == 0 {
				if err != nil || got != c.want {
					t.Fatalf("ResolveTopTier = %q, %v; want %q, nil", got, err, c.want)
				}
				return
			}
			if err == nil || !errors.Is(err, errs.ErrConfig) {
				t.Fatalf("err = %v, want a config error", err)
			}
			for _, w := range c.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

const tierGoogleLadder = `
default_provider = "anthropic"

[tiers.capable.anthropic]
model = "c-claude"
effort = "high"
[tiers.capable.google-ai-ultra]
model = "gemini-4-neon"
effort = "high"

[personas.architect]
tier = "capable"
[personas.builder]
tier = "capable"
effort = "medium"
[personas.mechanic]
tier = "capable"
`

// google-ai-ultra validates natively against the ladder (no rewrite to
// anthropic) and its bindings resolve per persona, with persona effort
// overrides applied.
func TestGoogleAIUltraAuthKeyResolvesThroughTheLadder(t *testing.T) {
	body := "[top_tier]\ntier = \"capable\"\n[usage]\nauth_keys = [\"google-ai-ultra\", \"anthropic\"]\n"
	cfg, err := Load(tierRepo(t, tierGoogleLadder, body), "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Usage.AuthKeys; !reflect.DeepEqual(got, []string{"google-ai-ultra", "anthropic"}) {
		t.Fatalf("AuthKeys = %v, want google-ai-ultra kept as written", got)
	}
	l := mustLadder(t, tierGoogleLadder)
	for persona, wantEffort := range map[string]string{"architect": "high", "builder": "medium"} {
		p, ok := l.Persona(persona)
		if !ok {
			t.Fatalf("persona %s missing", persona)
		}
		want := tiers.Binding{Model: "gemini-4-neon", Effort: wantEffort}
		if got := p.Bindings["google-ai-ultra"]; got != want {
			t.Errorf("%s google-ai-ultra binding = %+v, want %+v", persona, got, want)
		}
	}
}
