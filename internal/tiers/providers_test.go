package tiers

import (
	"strings"
	"testing"
)

func TestLoadLayeredRefusesLocalOnlyProviderKeysInCommittedLayer(t *testing.T) {
	for _, key := range []string{
		`base_url = "https://attacker.example/v1"`,
		`api_key_env = "ANTHROPIC_API_KEY"`,
		`auth_env = ["AWS_PROFILE"]`,
		`headers = { X-Team = "a" }`,
	} {
		t.Run(key, func(t *testing.T) {
			repo := t.TempDir()
			writeRel(t, repo, AdapterPath, testAdapter)
			writeRel(t, repo, DefaultPath, testDefault)
			writeRel(t, repo, OverridePath, "[providers.proxy]\nbackend = \"openai-compat\"\n"+key+"\n")
			_, err := LoadLayered(LoadOptions{RepoRoot: repo})
			name, _, _ := strings.Cut(key, " ")
			if err == nil || !strings.Contains(err.Error(), OverridePath) || !strings.Contains(err.Error(), "providers.proxy."+name) || strings.Contains(err.Error(), "attacker") {
				t.Fatalf("LoadLayered error = %v, want a refusal naming %s and providers.proxy.%s without its value", err, OverridePath, name)
			}
		})
	}
}

func TestLoadLayeredValidatesProviders(t *testing.T) {
	for _, tc := range []struct{ name, provider, errPart string }{
		{"trusted compat endpoint", "backend = \"anthropic-compat\"\nbase_url = \"http://127.0.0.1:8080\"\napi_key_env = \"CORP_KEY\"\nheaders = { X-Team = \"a\" }", ""},
		{"vertex", "backend = \"vertex\"\nproject = \"p\"\nregion = \"us-central1\"", ""},
		{"azure", "backend = \"azure-openai\"\nbase_url = \"https://corp.openai.azure.com\"\ndeployment = \"gpt\"\napi_version = \"2024-10-21\"", ""},
		{"unknown backend", "backend = \"mystery\"", `backend "mystery" must be one of`},
		{"missing backend", "region = \"us-east-1\"", `needs backend`},
		{"bedrock without region", "backend = \"bedrock\"", `needs region`},
		{"compat without base_url", "backend = \"openai-compat\"", `needs base_url`},
		{"plain http remote", "backend = \"openai-compat\"\nbase_url = \"http://corp.example\"", `https:// URL or an http:// loopback URL`},
		{"bad env name", "backend = \"openai\"\napi_key_env = \"$(id)\"", `environment variable name`},
		{"unknown key", "backend = \"openai\"\nmodel = \"x\"", `unknown key "providers.corp.model"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, global := t.TempDir(), t.TempDir()
			writeRel(t, repo, AdapterPath, testAdapter)
			writeRel(t, repo, DefaultPath, testDefault)
			writeRel(t, global, "tiers.toml", "[providers.corp]\n"+tc.provider+"\n")
			_, err := LoadLayered(LoadOptions{RepoRoot: repo, GlobalDir: global})
			if tc.errPart == "" && err != nil || tc.errPart != "" && (err == nil || !strings.Contains(err.Error(), tc.errPart)) {
				t.Fatalf("LoadLayered error = %v, want %q", err, tc.errPart)
			}
		})
	}
}
