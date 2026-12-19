package hubcmd

import "testing"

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
		"none":                         {"", ""},
		"numeric not lexical":          {ls("v1.9.0", "v1.10.0", "v1.2.0"), "v1.10.0"},
		"prerelease never beats final": {ls("v1.2.0-rc.1", "v1.2.0", "v1.1.9"), "v1.2.0"},
		"only prereleases":             {ls("v1.2.0-rc.1"), ""},
		"non-semver ignored":           {ls("latest", "release-2024", "v2", "v1.0.0"), "v1.0.0"},
		"prefixed tags compete":        {ls("v1.0.0", "shachar/v1.1.0"), "shachar/v1.1.0"},
		"equal version, shortest":      {ls("shachar/v1.0.0", "v1.0.0"), "v1.0.0"},
		"malformed lines skipped":      {"garbage\n\n" + ls("v0.3.1"), "v0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := highestReleaseTag(c.in); got != c.want {
				t.Fatalf("highestReleaseTag = %q, want %q", got, c.want)
			}
		})
	}
}
