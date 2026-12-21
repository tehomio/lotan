package hubcmd

import (
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/releasetrain"
)

// TestParseSupervisorConfigRefusesInvalidDocuments covers the rules hubcmd
// owns, plus one representative delegation per validator it calls
// (hubvault.New, hubforge.New, DeployAdapterConfig.Validate); their own permutations are
// tested in their packages.
func TestParseSupervisorConfigRefusesInvalidDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"unknown key":                           "[release_train]\nwatch = true\nbogus = 1\n",
		"unhosted flow":                         "[flows.deploy]\nenabled = true\n",
		"adapter vault policy without vault":    "[deploy.adapters.k8s]\ncommand = [\"/usr/bin/deploy\"]\nvault_policy = \"p\"\n",
		"plain http vault":                      "[vault]\ntoken_file = \"/tmp/t\"\naddress = \"http://vault.example.com:8200\"\n",
		"forge empty":                           "[forge]\n",
		"forge token file and env":              "[forge]\ntoken_file = \"/t\"\ntoken_env = \"GH_TOKEN\"\n",
		"forge bad timeout":                     "[forge]\ntoken_env = \"GH_TOKEN\"\ntimeout = \"-1s\"\n",
		"relative adapter argv0":                "[deploy.adapters.k8s]\ncommand = [\"deploy\", \"--env\", \"prod\"]\n",
		"release_train non-positive sync":       "[release_train]\nsync_interval = \"0s\"\n",
		"release_train bad sync duration":       "[release_train]\nsync_interval = \"not-a-duration\"\n",
		"dependencies empty author":             "[dependencies]\nauthors = [\"\"]\n",
		"dependencies author with whitespace":   "[dependencies]\nauthors = [\"bad bot\"]\n",
		"dependencies label leading whitespace": "[dependencies]\nlabels = [\" deps\"]\n",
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
	for name, c := range map[string]struct{ doc, host string }{
		"github app": {doc: "[forge]\napp_id = 123456\ninstallation_id = 78901234\nprivate_key_file = \"/etc/lotan/forge/private-key.pem\"\n" +
			"repositories = [\"lotan\", \"tehomio/tevel\"]\nhost = \"github.com\"\ntimeout = \"15s\"\n", host: "github.com"},
		"token file": {doc: "[forge]\ntoken_file = \"/etc/lotan/forge/token\"\nhost = \"ghe.example.com\"\n", host: "ghe.example.com"},
		"token env":  {doc: "[forge]\ntoken_env = \"GH_TOKEN\"\napi_url = \"http://127.0.0.1:9/api/v3\"\n", host: "github.com"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseSupervisorConfig(c.doc)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Forge == nil {
				t.Fatal("the config has no forge client")
			}
			if got := cfg.Forge.Host(); got != c.host {
				t.Fatalf("client host = %q, want %q", got, c.host)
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

func TestParseSupervisorConfigReleaseTrainSyncAndDependencies(t *testing.T) {
	defAuthors := releasetrain.DefaultDepMatcher().Authors

	t.Run("defaults match DefaultSupervisorConfig", func(t *testing.T) {
		def := DefaultSupervisorConfig()
		cfg, err := ParseSupervisorConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !def.SyncHeldPRs || !cfg.SyncHeldPRs {
			t.Fatalf("SyncHeldPRs = default %v, parsed %v; want both true", def.SyncHeldPRs, cfg.SyncHeldPRs)
		}
		if def.SyncInterval != DefaultBranchSyncInterval || cfg.SyncInterval != DefaultBranchSyncInterval {
			t.Fatalf("SyncInterval = default %v, parsed %v; want %v", def.SyncInterval, cfg.SyncInterval, DefaultBranchSyncInterval)
		}
		if !slices.Equal(def.Dependencies.Authors, defAuthors) || !slices.Equal(cfg.Dependencies.Authors, defAuthors) {
			t.Fatalf("Dependencies.Authors = default %v, parsed %v; want %v", def.Dependencies.Authors, cfg.Dependencies.Authors, defAuthors)
		}
		if len(def.Dependencies.Labels) != 0 || len(cfg.Dependencies.Labels) != 0 {
			t.Fatalf("Dependencies.Labels = default %v, parsed %v; want empty", def.Dependencies.Labels, cfg.Dependencies.Labels)
		}
	})

	t.Run("explicit sync settings", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[release_train]\nsync_held_prs = false\nsync_interval = \"2m\"\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SyncHeldPRs {
			t.Fatal("SyncHeldPRs = true, want false")
		}
		if cfg.SyncInterval != 2*time.Minute {
			t.Fatalf("SyncInterval = %v, want 2m", cfg.SyncInterval)
		}
	})

	t.Run("labels only keeps default authors", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[dependencies]\nlabels = [\"dependencies\"]\n")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cfg.Dependencies.Authors, defAuthors) {
			t.Fatalf("Authors = %v, want defaults %v", cfg.Dependencies.Authors, defAuthors)
		}
		if !slices.Equal(cfg.Dependencies.Labels, []string{"dependencies"}) {
			t.Fatalf("Labels = %v, want [dependencies]", cfg.Dependencies.Labels)
		}
	})

	t.Run("empty authors disables default author matching", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[dependencies]\nauthors = []\nlabels = [\"deps\"]\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Dependencies.Authors) != 0 {
			t.Fatalf("Authors = %v, want empty", cfg.Dependencies.Authors)
		}
		if cfg.Dependencies.Matches("renovate[bot]", nil) {
			t.Fatal("Matches(renovate[bot]) = true with authors = []")
		}
		if !cfg.Dependencies.Matches("someone", []string{"Deps"}) {
			t.Fatal("Matches(label Deps) = false, want true")
		}
	})
}
