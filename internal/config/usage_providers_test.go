package config

import (
	"reflect"
	"strings"
	"testing"
)

func loadUsageLayers(t *testing.T, committed, local string) (Config, error) {
	t.Helper()
	root, _ := writeLayers(t, committed, local, "")
	return Load(root, "")
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageProvidersSingleLayerErrors(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"empty entry":  {`auth_keys = ["a", " "]`, "usage.auth_keys entries must not be empty"},
		"pool":         {`auth_keys = ["pool"]`, `usage.auth_keys must not list "pool"`},
		"duplicate":    {`auth_keys = ["a", "a"]`, `usage.auth_keys lists "a" twice`},
		"account slot": {`auth_keys = ["a", "a-account-2"]`, `usage.auth_keys lists "a-account-2", which is an account slot of "a"`},
		"bad weight":   {"auth_keys = [\"a\"]\nprovider_weights = { a = 0 }", "usage.provider_weights.a must be a positive integer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadUsage(t, "[usage]\n"+tc.body+"\n")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestUsageLegacyAuthKeyFoldsAndDefault(t *testing.T) {
	cfg, err := loadUsage(t, "[usage]\nauth_key = \"k\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"k"}) || cfg.Usage.AuthKey != "k" {
		t.Fatalf("usage = %+v", cfg.Usage)
	}
	cfg, err = loadUsage(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"anthropic"}) || cfg.Usage.AuthKey != "anthropic" {
		t.Fatalf("usage = %+v", cfg.Usage)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageProviderWeightsFillAndCommittedLayer(t *testing.T) {
	cfg, err := loadUsageLayers(t, "[usage]\nauth_keys = [\"anthropic\", \"openai-codex\"]\nprovider_weights = { anthropic = 2 }\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"anthropic": 2, "openai-codex": 1}; !reflect.DeepEqual(cfg.Usage.ProviderWeights, want) {
		t.Fatalf("weights = %v", cfg.Usage.ProviderWeights)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageCommittedLegacyKeysStillRefused(t *testing.T) {
	for _, k := range []string{"auth_key = \"x\"", "auth_file = \"/x\""} {
		if _, err := loadUsageLayers(t, "[usage]\n"+k+"\n", ""); err == nil || !strings.Contains(err.Error(), "may only be set in the local layer") {
			t.Fatalf("%s: err = %v", k, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageCommittedAuthKeysWithLocalAuthKeyRefused(t *testing.T) {
	root, _ := writeLayers(t, "[usage]\nauth_keys = [\"a\"]\n", "[usage]\nauth_key = \"b\"\n", "")
	_, err := Load(root, "")
	if err == nil {
		t.Fatal("want refusal")
	}
	for _, w := range []string{"usage.auth_key", "usage.auth_keys", NeutralConfigRelPath, homeLayerPath(t, root)} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("err %q lacks %q", err, w)
		}
	}
}

func TestUsageLocalAuthKeysReplaceAndWeightsMerge(t *testing.T) {
	cfg, err := loadUsageLayers(t,
		"[usage]\nauth_keys = [\"anthropic\", \"openai-codex\"]\nprovider_weights = { anthropic = 2, openai-codex = 4 }\n",
		"[usage]\nauth_keys = [\"anthropic\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Usage.AuthKeys, []string{"anthropic"}) || !reflect.DeepEqual(cfg.Usage.ProviderWeights, map[string]int{"anthropic": 2}) {
		t.Fatalf("usage = %+v", cfg.Usage)
	}
	cfg, err = loadUsageLayers(t,
		"[usage]\nauth_keys = [\"anthropic\", \"openai-codex\"]\nprovider_weights = { anthropic = 2 }\n",
		"[usage]\nprovider_weights = { openai-codex = 3 }\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"anthropic": 2, "openai-codex": 3}; !reflect.DeepEqual(cfg.Usage.ProviderWeights, want) {
		t.Fatalf("weights = %v", cfg.Usage.ProviderWeights)
	}
}
