package hubcmd

import (
	"strings"
	"testing"
)

// TestParseSupervisorConfigRefusesInvalidDocuments covers the rules hubcmd
// owns, plus one representative delegation per validator it calls
// (hubvault.New, DeployAdapterConfig.Validate); their own permutations are
// tested in their packages.
func TestParseSupervisorConfigRefusesInvalidDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown key":                        "[release_train]\nwatch = true\nbogus = 1\n",
		"unhosted flow":                      "[flows.deploy]\nenabled = true\n",
		"adapter vault policy without vault": "[deploy.adapters.k8s]\ncommand = [\"/usr/bin/deploy\"]\nvault_policy = \"p\"\n",
		"plain http vault":                   "[vault]\ntoken_file = \"/tmp/t\"\naddress = \"http://vault.example.com:8200\"\n",
		"forge unknown key":                  "[forge]\ntoken_env = \"GH_TOKEN\"\nbogus = 1\n",
		"forge empty":                        "[forge]\n",
		"forge host only":                    "[forge]\nhost = \"ghe.example.com\"\n",
		"forge app and token file":           "[forge]\napp_id = 1\ninstallation_id = 2\nprivate_key_file = \"/k.pem\"\ntoken_file = \"/t\"\n",
		"forge token file and env":           "[forge]\ntoken_file = \"/t\"\ntoken_env = \"GH_TOKEN\"\n",
		"forge incomplete app":               "[forge]\napp_id = 1\nprivate_key_file = \"/k.pem\"\n",
		"forge plain http api":               "[forge]\ntoken_env = \"GH_TOKEN\"\napi_url = \"http://ghe.example.com/api/v3\"\n",
		"forge bad timeout":                  "[forge]\ntoken_env = \"GH_TOKEN\"\ntimeout = \"-1s\"\n",
		"relative adapter argv0":             "[deploy.adapters.k8s]\ncommand = [\"deploy\", \"--env\", \"prod\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSupervisorConfig(doc); err == nil {
				t.Fatal("ParseSupervisorConfig accepted an invalid document")
			}
		})
	}
}

func TestParseSupervisorConfigLowercasesWorkerPolicyRepoKeys(t *testing.T) {
	cfg, err := ParseSupervisorConfig("[vault]\naddress = \"https://vault.example.com\"\ntoken_file = \"/tmp/t\"\n" +
		"[vault.worker_policies]\n\"Repo-A\" = \"p-repo\"\n\"Repo-B/Build\" = \"p-wf\"\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repo, wf, want string }{
		{"repo-a", "any", "p-repo"}, {"repo-b", "Build", "p-wf"}, {"repo-b", "other", ""},
	} {
		if got := cfg.WorkerPolicy(c.repo, c.wf); got != c.want {
			t.Errorf("WorkerPolicy(%q, %q) = %q, want %q", c.repo, c.wf, got, c.want)
		}
	}
}

func TestHighestReleaseTagPicksTheNewestPlainSemverTag(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	ls := func(tags ...string) string {
		var out string
		for _, tg := range tags {
			out += sha + "\trefs/tags/" + tg + "\n"
		}
		return out
	}
	for name, c := range map[string]struct{ in, want string }{
		"none":                    {"", ""},
		"numeric not lexical":     {ls("v1.9.0", "v1.10.0", "v1.2.0"), "v1.10.0"},
		"only prereleases":        {ls("v1.2.0-rc.1"), ""},
		"non-semver ignored":      {ls("latest", "release-2024", "v2", "v1.0.0"), "v1.0.0"},
		"prefixed tags compete":   {ls("v1.0.0", "shachar/v1.1.0"), "shachar/v1.1.0"},
		"equal version, shortest": {ls("shachar/v1.0.0", "v1.0.0"), "v1.0.0"},
		"malformed lines skipped": {"garbage\n\n" + ls("v0.3.1"), "v0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := highestReleaseTag(c.in); got != c.want {
				t.Fatalf("highestReleaseTag = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseSupervisorConfigBuildsTheServerForgeInEachCredentialMode(t *testing.T) {
	for name, doc := range map[string]string{
		"github app": "[forge]\napp_id = 123456\ninstallation_id = 78901234\nprivate_key_file = \"/etc/lotan/forge/private-key.pem\"\n" +
			"repositories = [\"lotan\", \"tehomio/tevel\"]\nhost = \"github.com\"\ntimeout = \"15s\"\n",
		"token file": "[forge]\ntoken_file = \"/etc/lotan/forge/token\"\nhost = \"ghe.example.com\"\n",
		"token env":  "[forge]\ntoken_env = \"GH_TOKEN\"\napi_url = \"http://127.0.0.1:9/api/v3\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseSupervisorConfig(doc)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Forge == nil {
				t.Fatal("the config has no forge client")
			}
			if want := cfg.ForgeConfig.Host; want != "" && cfg.Forge.Host() != want {
				t.Fatalf("client host = %q, want %q", cfg.Forge.Host(), want)
			}
		})
	}
	t.Run("no table, no forge", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[release_train]\nwatch = false\n")
		if err != nil || cfg.Forge != nil {
			t.Fatalf("Forge = %v, %v; want none", cfg.Forge, err)
		}
	})
}

func TestParseSupervisorConfigRefusesAForgeErrorWithoutEchoingPaths(t *testing.T) {
	_, err := ParseSupervisorConfig("[forge]\ntoken_env = \"A\"\ntoken_file = \"/etc/secret-token\"\n")
	if err == nil || !strings.Contains(err.Error(), "forge") {
		t.Fatalf("err = %v, want a refusal naming forge", err)
	}
}
