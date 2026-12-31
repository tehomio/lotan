package cli

import (
	"encoding/json"
	"github.com/tehomio/lotan/internal/config"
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

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces resolved lifecycle UX policy and `ux-designer` ownership
func TestStatusPrintsEffectiveLifecycleAndSources(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, config.UserLayout(os.Getenv("HOME")).UserCoreRoot, ".lotan/adapters/lifecycle.toml", testLifecycleCore)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", `prepare = "prepare repo"
[quality_gates]
test = "check repo"
[handoff]
default = "branch"
[acceptance]
max_remediation_rounds = 3
[spec_tests]
enabled = true
test_globs = ["internal/**/*_test.go"]
[ux]
surface = "web"
paths = ["internal/hubui/"]
verify_command = "mise run hubui:verify"
[qa]
enabled = true
paths = ["internal/cli/"]
probe_command = "mise run test:affected"
`)
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	ensurePrivateOverlayDir(t, layout.HomeDir, layout.RepoLayerDir)
	writeStatusTiersFile(t, layout.RepoLayerDir, "overlay.toml", `[personas.local]
role = "author"
tier = "frontier"
package_owner = true
owns = ["tools/"]
`)
	writeStatusTiersFile(t, layout.RepoLayerDir, "personas/local.md", "local owner")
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
	if e.Handoff.Value != "branch" || e.Handoff.Source != "repo" || len(e.PackageOwners) != 3 || e.PackageOwners[1].Persona != "local" || e.PackageOwners[1].Source != "home-local" {
		t.Fatalf("unexpected effective lifecycle: %+v", e)
	}
	if qa := e.QA; !qa.Enabled.Value || qa.Enabled.Source != "repo" || len(qa.Paths.Value) != 1 ||
		qa.Paths.Value[0] != "internal/cli/" || qa.ProbeCommand.Value == nil || *qa.ProbeCommand.Value != "mise run test:affected" {
		t.Fatalf("unexpected lifecycle qa %+v", qa)
	}
	if ux := e.UX; ux.Surface.Value == nil || *ux.Surface.Value != "web" || ux.Surface.Source != "repo" ||
		len(ux.Paths.Value) != 1 || ux.Paths.Value[0] != "internal/hubui/" ||
		ux.VerifyCommand.Value == nil || *ux.VerifyCommand.Value != "mise run hubui:verify" ||
		e.PackageOwners[2].Persona != "ux-designer" || e.PackageOwners[2].Paths[0] != "internal/hubui/" {
		t.Fatalf("unexpected lifecycle ux %+v and owners %+v", ux, e.PackageOwners)
	}
	if a, st := e.Acceptance, e.SpecTests; a.Mode.Value != "required" || a.Mode.Source != "core" ||
		a.MaxRemediationRounds.Value != 3 || a.MaxRemediationRounds.Source != "repo" ||
		!st.Enabled.Value || st.Enabled.Source != "repo" || st.CoverageMode.Value != "diff" || st.CoverageMode.Source != "core" {
		t.Fatalf("unexpected lifecycle acceptance %+v and spec_tests %+v", a, st)
	}
	var raw struct {
		Lifecycle struct {
			UX struct {
				Paths         struct{ Value []string } `json:"paths"`
				VerifyCommand struct {
					Value  string
					Source string
				} `json:"verify_command"`
			} `json:"ux"`
		} `json:"lifecycle"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil || raw.Lifecycle.UX.VerifyCommand.Value != "mise run hubui:verify" ||
		raw.Lifecycle.UX.VerifyCommand.Source != "repo" || len(raw.Lifecycle.UX.Paths.Value) != 1 {
		t.Fatalf("status --json lifecycle.ux = %+v, %v", raw.Lifecycle.UX, err)
	}
}

func TestVerifyRejectsInvalidLifecycleAndOwnerRegistration(t *testing.T) {
	for _, tc := range []struct{ name, repo, core, manifest, want string }{
		{
			name: "invalid repository declaration", repo: "[handoff]\ndefault = 'bogus'\n",
			want: lifecycleRepoPath,
		},
		{
			name:     "registration clashes with core resolver owner",
			core:     strings.Replace(testLifecycleCore, `"junior-engineer"`, `"local"`, 1),
			manifest: "[personas.local]\nrole = 'author'\ntier = 'capable'\npackage_owner = true\nowns = ['tools/']\n",
			want:     `persona "local": invalid owner name or core owner clash`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			makeSourceRepo(t, repo)
			if tc.core == "" {
				// Keep the installed asset set clean so the lifecycle finding is
				// the only cause of drift.
				if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
					t.Fatalf("init %d: %s", code, errs)
				}
				coreBytes, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(lifecycleCorePath)))
				if err != nil {
					t.Fatal(err)
				}
				writeStatusTiersFile(t, config.UserLayout(home).UserCoreRoot, lifecycleCorePath, string(coreBytes))
			} else {
				writeStatusTiersFile(t, repo, lifecycleCorePath, tc.core)
				writeStatusTiersFile(t, config.UserLayout(home).UserCoreRoot, lifecycleCorePath, tc.core)
			}
			if tc.repo != "" {
				writeStatusTiersFile(t, repo, lifecycleRepoPath, tc.repo)
			}
			if tc.manifest != "" {
				layout, err := config.ResolveLayout(repo)
				if err != nil {
					t.Fatal(err)
				}
				ensurePrivateOverlayDir(t, layout.HomeDir, layout.RepoLayerDir)
				writeStatusTiersFile(t, layout.RepoLayerDir, "overlay.toml", tc.manifest)
				writeStatusTiersFile(t, layout.RepoLayerDir, "personas/local.md", "local")
			}
			doc := assertVerifyFindings(t, repo, verifyFinding{Check: "lifecycle", Detail: tc.want})
			if tc.core == "" && (doc.Counts.Matches == 0 || doc.Counts.Modified+doc.Counts.Missing+doc.Counts.Unexpected != 0) {
				t.Fatalf("lifecycle refusal should leave a clean asset report, got %+v", doc.Counts)
			}
		})
	}
}

func TestVerifyReportsIndependentOverlayAndLifecycleRefusals(t *testing.T) {
	repo, home := verifyEnv(t)
	updateGit(t, repo, "init", "-q")
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(layout.RepoDir, config.RenderedDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	ensurePrivateOverlayDir(t, layout.HomeDir, layout.RepoLayerDir)
	writeStatusTiersFile(t, config.UserLayout(home).UserCoreRoot, lifecycleCorePath, testLifecycleCore)
	writeStatusTiersFile(t, repo, lifecycleRepoPath, "[handoff]\ndefault = 'bogus'\n")
	writeStatusTiersFile(t, layout.RepoLayerDir, "overlay.toml", "[personas.local]\nrole = 'review'\ntier = 'never-defined'\n")
	writeStatusTiersFile(t, layout.RepoLayerDir, "personas/local.md", "local")
	code, out, errs := runCapture(t, "--repo", repo, "--json", "verify")
	var doc verifyPayload
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != exitDrift || errs != "" || doc.OK {
		t.Fatalf("verify --json = %d stderr=%q decode=%v ok=%v findings=%+v", code, errs, err, doc.OK, doc.Findings)
	}
	var gotOverlay, gotLifecycle bool
	for _, f := range doc.Findings {
		if f.Check == "overlay" && strings.Contains(f.Detail, `persona "local" names unknown tier "never-defined"`) {
			gotOverlay = true
		}
		if f.Check == "lifecycle" && strings.Contains(f.Detail, lifecycleRepoPath) {
			gotLifecycle = true
		}
	}
	if !gotOverlay || !gotLifecycle {
		t.Fatalf("findings = %+v, want both overlay and lifecycle refusals", doc.Findings)
	}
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
			repo, home := verifyEnv(t)
			makeSourceRepo(t, repo)
			writeStatusTiersFile(t, repo, lifecycleCorePath, testLifecycleCore)
			writeStatusTiersFile(t, config.UserLayout(home).UserCoreRoot, lifecycleCorePath, testLifecycleCore)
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

func TestStatusLifecycleLayersReviewAndHooks(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", `[review]
stance = "enterprise"
[[hooks.pre_pr]]
kind = "command"
command = "never-run-by-status"
`)
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	writeStatusTiersFile(t, layout.UserCoreRoot, ".lotan/adapters/lifecycle.toml", testLifecycleCore)
	// The home tree is private: the config loader refuses a broader mode.
	if err := os.MkdirAll(layout.RepoLayerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for dir := layout.RepoLayerDir; dir != home; dir = filepath.Dir(dir) {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The user's own lifecycle files are private (0600): the resolver refuses a broader mode.
	writePrivateStatusFile(t, filepath.Join(layout.UserLayerDir, "lifecycle.toml"), `[terminal_gate]
default = "ready-pr"
[[hooks.pre_intake]]
kind = "ask"
prompt = "ticket?"
`)
	writePrivateStatusFile(t, filepath.Join(layout.RepoLayerDir, "lifecycle.toml"), "[review]\nrounds = 2\nextra_personas = ['sdet']\n")

	code, out, errs := runCapture(t, "--repo", root, "--state-dir", filepath.Join(t.TempDir(), "state"), "--json", "status")
	var doc statusPayload
	if err := json.Unmarshal([]byte(out), &doc); code != exitOK || errs != "" || err != nil || doc.Lifecycle == nil {
		t.Fatalf("status --json = %d (%s), %v: %s", code, errs, err, out)
	}
	e := doc.Lifecycle
	if e.TerminalGate.Value != "ready-pr" || e.TerminalGate.Source != "global" {
		t.Errorf("terminal_gate = %+v, want ready-pr from global", e.TerminalGate.Point)
	}
	if e.Review.Stance.Value != "enterprise" || e.Review.Stance.Source != "repo" ||
		e.Review.Rounds.Value != 2 || e.Review.Rounds.Source != "home-local" ||
		len(e.Review.ExtraPersonas.Value) != 1 {
		t.Errorf("review = %+v", e.Review)
	}
	if len(e.Hooks.PreIntake) != 1 || e.Hooks.PreIntake[0].Source != "global" ||
		len(e.Hooks.PrePR) != 1 || e.Hooks.PrePR[0].Source != "repo" || e.Hooks.PreMerge == nil {
		t.Errorf("hooks = %+v", e.Hooks)
	}

	code, out, errs = runCapture(t, "--repo", root, "--state-dir", filepath.Join(t.TempDir(), "state"), "status")
	if code != exitOK || errs != "" || !strings.Contains(out, "\n  hooks [repo]: ") || !strings.Contains(out, "\n  review [repo]: ") {
		t.Fatalf("status text lacks the review and hooks lines (%d, %s):\n%s", code, errs, out)
	}
}

func ensurePrivateOverlayDir(t *testing.T, home, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for cur := dir; cur != home && cur != filepath.Dir(cur); cur = filepath.Dir(cur) {
		if err := os.Chmod(cur, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writePrivateStatusFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
