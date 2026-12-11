package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testLifecycleCore = `
[quality_gates]
test = "check core"
lint = "lint core"
format = "format core"
[terminal_gate]
default = "merged-pr"
[handoff]
default = "planning-pr"
[security_trigger]
[[package_owners]]
persona = "junior-engineer"
engineer_tier = "junior"
paths = []
`

func TestStatusPrintsEffectiveLifecycleAndSources(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, root, ".shachar/adapters/lifecycle.toml", testLifecycleCore)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", `prepare = "prepare repo"
[quality_gates]
test = "check repo"
[handoff]
default = "branch"
`)
	writeStatusTiersFile(t, root, overlayManifest, `[personas.local]
role = "author"
tier = "frontier"
package_owner = true
owns = ["tools/"]
`)
	writeStatusTiersFile(t, root, ".agents/overlay/personas/local.md", "local owner")
	code, out, errs := statusTiersRun(t, root, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status = %d (%s): %s", code, errs, out)
	}
	_, section, ok := strings.Cut(out, "\nlifecycle:\n")
	want, err := os.ReadFile("testdata/status-lifecycle.golden")
	if !ok || err != nil || "lifecycle:\n"+section != string(want) {
		t.Fatalf("lifecycle golden (%v) differs:\n%s", err, out)
	}
	code, out, errs = statusTiersRun(t, root, true)
	var doc statusPayload
	if err := json.Unmarshal([]byte(out), &doc); code != exitOK || errs != "" || err != nil || doc.Lifecycle == nil {
		t.Fatalf("status --json = %d (%s), %v: %s", code, errs, err, out)
	}
	e := doc.Lifecycle
	if e.Handoff.Value != "branch" || e.Handoff.Source != "repo" || len(e.PackageOwners) != 2 || e.PackageOwners[1].Persona != "local" || e.PackageOwners[1].Source != "repo" {
		t.Fatalf("unexpected effective lifecycle: %+v", e)
	}
}

func TestStatusJSONExposesRepoReleasePolicy(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, root, ".shachar/adapters/lifecycle.toml", testLifecycleCore)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", "[release]\nmode = 'release-please'\nrelease_pr_merge = 'human'\n")
	code, out, errs := statusTiersRun(t, root, true)
	var doc statusPayload
	if err := json.Unmarshal([]byte(out), &doc); code != exitOK || errs != "" || err != nil || doc.Lifecycle == nil {
		t.Fatalf("status --json = %d (%s), %v: %s", code, errs, err, out)
	}
	r := doc.Lifecycle.Release
	if r.Value != "release-please" || r.Source != "repo" || r.ReleasePRMerge.Value != "human" || r.WorkflowName.Value != "release-please" || r.TimeoutMinutes.Value != 45 {
		t.Fatalf("unexpected release policy: %+v", r)
	}
}

func TestVerifyRejectsInvalidLifecycleAndOwnerRegistration(t *testing.T) {
	for _, tc := range []struct{ name, repo, core, manifest, want string }{
		{
			name: "invalid repository declaration", repo: "[handoff]\ndefault = 'bogus'\n",
			want: lifecycleRepoPath,
		},
		{
			name: "release workflow mode without workflows", repo: "[release]\nmode = 'workflow'\n",
			want: "release.workflows",
		},
		{
			name:     "registration clashes with core resolver owner",
			core:     strings.Replace(testLifecycleCore, `"junior-engineer"`, `"local"`, 1),
			manifest: "[personas.local]\nrole = 'author'\ntier = 'capable'\npackage_owner = true\nowns = ['tools/']\n",
			want:     `persona "local": invalid owner name or core owner clash`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := verifyEnv(t)
			if tc.core == "" {
				// Keep the installed asset set clean so the lifecycle finding is
				// the only cause of drift.
				if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
					t.Fatalf("init %d: %s", code, errs)
				}
			} else {
				writeStatusTiersFile(t, repo, lifecycleCorePath, tc.core)
			}
			if tc.repo != "" {
				writeStatusTiersFile(t, repo, lifecycleRepoPath, tc.repo)
			}
			if tc.manifest != "" {
				writeStatusTiersFile(t, repo, overlayManifest, tc.manifest)
				writeStatusTiersFile(t, repo, ".agents/overlay/personas/local.md", "local")
			}
			doc := assertVerifyFindings(t, repo, verifyFinding{Check: "lifecycle", Detail: tc.want})
			if tc.core == "" && (doc.Counts.Matches == 0 || doc.Counts.Modified+doc.Counts.Missing+doc.Counts.Unexpected != 0) {
				t.Fatalf("lifecycle refusal should leave a clean asset report, got %+v", doc.Counts)
			}
		})
	}
}

func TestVerifyReportsIndependentOverlayAndLifecycleRefusals(t *testing.T) {
	repo, _ := verifyEnv(t)
	writeStatusTiersFile(t, repo, lifecycleCorePath, testLifecycleCore)
	writeStatusTiersFile(t, repo, lifecycleRepoPath, "[handoff]\ndefault = 'bogus'\n")
	writeStatusTiersFile(t, repo, overlayManifest, "[personas.local]\nrole = 'review'\ntier = 'never-defined'\n")
	writeStatusTiersFile(t, repo, ".agents/overlay/personas/local.md", "local")
	assertVerifyFindings(t, repo,
		verifyFinding{Check: "overlay", Detail: `persona "local" names unknown tier "never-defined"`},
		verifyFinding{Check: "lifecycle", Detail: lifecycleRepoPath},
	)
}

func TestVerifyOperationalErrorsAreNotFindings(t *testing.T) {
	for _, tc := range []struct {
		name, directory string
		args            []string
		want            string
	}{
		{name: "argument", args: []string{"unexpected-argument"}, want: "unexpected-argument"},
		{name: "tier override read", directory: ".agents/tiers.toml", want: "read .agents/tiers.toml"},
		{name: "lifecycle read", directory: lifecycleRepoPath, want: "read " + lifecycleRepoPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := verifyEnv(t)
			writeStatusTiersFile(t, repo, lifecycleCorePath, testLifecycleCore)
			if tc.directory != "" {
				if err := os.MkdirAll(filepath.Join(repo, tc.directory), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			code, out, errs := runCapture(t, append([]string{"--repo", repo, "--json", "verify"}, tc.args...)...)
			if code != exitError || out != "" || !strings.Contains(errs, tc.want) {
				t.Fatalf("verify = %d stdout=%q stderr=%q; want usage/I/O failure containing %q", code, out, errs, tc.want)
			}
		})
	}
}
