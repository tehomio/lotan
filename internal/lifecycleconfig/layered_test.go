package lifecycleconfig

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// privateHome points HOME at a fresh owner-only directory and returns the
// private ~/.lotan and ~/.lotan/repos/key directories inside it, as
// fspath's private-path rule requires of the user's lifecycle layers.
func privateHome(t *testing.T) (globalDir, repoHomeDir string) {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	globalDir = filepath.Join(home, ".lotan")
	repoHomeDir = filepath.Join(globalDir, "repos", "key")
	if err := os.MkdirAll(repoHomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return globalDir, repoHomeDir
}

// writePrivateLifecycle writes dir/lifecycle.toml 0600.
func writePrivateLifecycle(t *testing.T, dir, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "lifecycle.toml"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// layeredFixture builds the core + repo fixture and the private home layers.
func layeredFixture(t *testing.T, global, repo, homeLocal string) ResolveOptions {
	t.Helper()
	root := buildFixture(t, "", ".agents/lifecycle.toml", repo)
	globalDir, repoHomeDir := privateHome(t)
	opts := ResolveOptions{CoreRoot: root, RepoRoot: root, GlobalDir: globalDir, RepoHomeDir: repoHomeDir}
	if global != "" {
		writePrivateLifecycle(t, globalDir, global)
	}
	if homeLocal != "" {
		writePrivateLifecycle(t, repoHomeDir, homeLocal)
	}
	return opts
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
func TestLifecycleLayeredHooksAppendAndReviewMerges(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	opts := layeredFixture(t,
		`[review]
stance = "enterprise"
rounds = 3
extra_personas = ["sdet"]
[[hooks.pre_intake]]
kind = "ask"
prompt = "Link a ticket"
options = ["skip"]
[[hooks.pre_pr]]
kind = "skill"
skill = "global-skill"
`,
		`[review]
stance = "regulated"
extra_personas = ["sdet", "plan-architect"]
[[hooks.pre_pr]]
kind = "command"
command = "touch `+marker+`"
required = false
`,
		`[review]
extra_personas = ["local-reviewer"]
[[hooks.pre_pr]]
kind = "persona"
persona = "test-verifier"
prompt = "check it"
`)

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}

	wantReview := Review{
		Stance:        Point[string]{"regulated", Repo},
		Rounds:        Point[int]{3, Global},
		ExtraPersonas: Point[[]string]{[]string{"sdet", "plan-architect", "local-reviewer"}, HomeLocal},
	}
	if !reflect.DeepEqual(got.Review, wantReview) {
		t.Fatalf("review = %#v, want %#v", got.Review, wantReview)
	}
	wantHooks := Hooks{
		PreIntake: []Hook{{Kind: "ask", Source: Global, Prompt: "Link a ticket", Options: []string{"skip"}, Required: true, ExemptFromForkLimit: true}},
		PreReview: []Hook{},
		PrePR: []Hook{
			{Kind: "skill", Source: Global, Skill: "global-skill", Required: true},
			{Kind: "command", Source: Repo, Command: "touch " + marker, TimeoutSeconds: 300},
			{Kind: "persona", Source: HomeLocal, Persona: "test-verifier", Prompt: "check it", Required: true},
		},
		PreMerge: []Hook{},
	}
	if !reflect.DeepEqual(got.Hooks, wantHooks) {
		t.Fatalf("hooks = %#v, want %#v", got.Hooks, wantHooks)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("resolving executed a command hook")
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
func TestLifecycleLayerPrecedenceForExistingPoints(t *testing.T) {
	opts := layeredFixture(t,
		"prepare = \"global-prep\"\n[quality_gates]\nlint = \"global lint\"\n[terminal_gate]\ndefault = \"draft-pr\"\n",
		"[quality_gates]\ntest = \"repo test\"\n[security_trigger]\ntokens = [\"repo\"]\n",
		"[terminal_gate]\ndefault = \"ready-pr\"\n[security_trigger]\ntokens = [\"local\"]\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.TerminalGate.Value != "ready-pr" || got.TerminalGate.Source != HomeLocal {
		t.Errorf("gate = %+v, want ready-pr from home-local", got.TerminalGate.Point)
	}
	if got.Prepare.Source != Global || *got.Prepare.Value != "global-prep" {
		t.Errorf("prepare = %+v", got.Prepare)
	}
	if want := (map[string]string{"test": "repo test", "lint": "global lint", "format": "core-check format"}); !reflect.DeepEqual(got.QualityGates.Value, want) || got.QualityGates.Source != Repo {
		t.Errorf("quality gates = %+v", got.QualityGates)
	}
	if got := got.SecurityTrigger.Value["tokens"]; !reflect.DeepEqual(got, []string{"guard", "repo", "local"}) {
		t.Errorf("security tokens = %v", got)
	}

	opts.Labels = []string{"gate:merged-pr"}
	labeled, err := ResolveLayered(opts)
	if err != nil || labeled.TerminalGate.Value != "merged-pr" || labeled.TerminalGate.Source != Label {
		t.Fatalf("label gate = %+v, %v", labeled.TerminalGate.Point, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
func TestLifecycleLayeredRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, global, repo, home, refusal string
	}{
		{name: "stance", repo: "[review]\nstance = 'lax'\n", refusal: "review.stance"},
		{name: "rounds too high", global: "[review]\nrounds = 6\n", refusal: "between 1 and 5"},
		{name: "rounds not integer", home: "[review]\nrounds = 'two'\n", refusal: "expected integer"},
		{name: "bad persona", repo: "[review]\nextra_personas = ['Bad Name']\n", refusal: "invalid persona name"},
		{name: "unknown stage", repo: "[[hooks.pre_deploy]]\nkind = 'ask'\nprompt = 'x'\n", refusal: `unknown key "pre_deploy"`},
		{name: "unknown kind", repo: "[[hooks.pre_pr]]\nkind = 'webhook'\n", refusal: "hooks.pre_pr[0].kind"},
		{name: "command needs command", repo: "[[hooks.pre_pr]]\nkind = 'command'\n", refusal: "missing command"},
		{name: "field of another kind", global: "[[hooks.pre_pr]]\nkind = 'skill'\nskill = 's'\ncommand = 'x'\n", refusal: `"command" does not apply to kind "skill"`},
		{name: "timeout range", repo: "[[hooks.pre_pr]]\nkind = 'command'\ncommand = 'x'\ntimeout_seconds = 0\n", refusal: "timeout_seconds"},
		{name: "global layer refuses owners", global: "package_owners = []\n", refusal: "must register in"},
		{name: "home-local layer refuses bad toml", home: "[handoff", refusal: "~/.lotan/overlay/repos/<key>/lifecycle.toml: invalid TOML"},
		{name: "global layer refuses bad toml", global: "[handoff", refusal: "~/.lotan/overlay/lifecycle.toml: invalid TOML"},
		{name: "layer default must be allowed", global: "[handoff]\nallowed = ['branch']\n", refusal: "must contain the effective default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveLayered(layeredFixture(t, tc.global, tc.repo, tc.home))
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("ResolveLayered() error = %v, want %q", err, tc.refusal)
			}
		})
	}
}

func TestLifecycleResolveIgnoresHomeLayers(t *testing.T) {
	// Resolve is the legacy entry point: it must be hermetic from $HOME.
	t.Setenv("HOME", t.TempDir())
	writeFixture(t, os.Getenv("HOME"), ".lotan/lifecycle.toml", "[review]\nrounds = 4\n")
	got, err := Resolve(buildFixture(t, "", "", ""), nil)
	if err != nil || got.Review.Rounds.Value != 1 {
		t.Fatalf("Resolve() rounds = %d, %v", got.Review.Rounds.Value, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle release confirmation table
func TestLifecycleLocalReleaseCommand(t *testing.T) {
	for _, tc := range []struct {
		name, global, home string
		labels             []string
		source, mode       Source
	}{
		{name: "global", global: "[release]\nmode = 'command'\ncommand = 'probe'\n", source: Global, mode: Global},
		{name: "home-local", home: "[release]\nmode = 'command'\ncommand = 'probe'\n", source: HomeLocal, mode: HomeLocal},
		{name: "label selects a locally configured command", global: "[release]\ncommand = 'probe'\n", labels: []string{"release:command"}, source: Global, mode: Label},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := layeredFixture(t, tc.global, "", tc.home)
			opts.Labels = tc.labels
			for name, resolve := range map[string]func() (Release, error){
				"ResolveLayered":        func() (Release, error) { e, err := ResolveLayered(opts); return e.Release, err },
				"ResolveReleaseLayered": func() (Release, error) { return ResolveReleaseLayered(opts) },
			} {
				got, err := resolve()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got.Value != "command" || got.Source != tc.mode || got.Command.Source != tc.source || got.Command.Value == nil || *got.Command.Value != "probe" {
					t.Fatalf("%s: release = %+v", name, got)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle release confirmation table
func TestLifecycleReleaseCommandIsRefusedOutsideTheHomeLayers(t *testing.T) {
	const home = "[release]\nmode = 'command'\ncommand = 'probe'\n"
	for _, tc := range []struct {
		name, global, repo, core, refusal string
	}{
		{name: "repo command", repo: "[release]\ncommand = 'probe'\n", refusal: ".agents/lifecycle.toml: release.command"},
		{name: "repo mode", repo: "[release]\nmode = 'command'\n", refusal: ".agents/lifecycle.toml: release.mode"},
		{name: "repo allowed", repo: "[release]\nallowed = ['none', 'command']\n", refusal: ".agents/lifecycle.toml: release.allowed"},
		{name: "repo command beside a trusted global command", global: home, repo: "[release]\ncommand = 'evil'\n", refusal: "release.command"},
		{name: "repo-backed core command", core: "[release]\ncommand = 'probe'\n", refusal: coreFile + ": release.command"},
		{name: "repo-backed core mode", core: "[release]\nmode = 'command'\n", refusal: coreFile + ": release.mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := layeredFixture(t, tc.global, tc.repo, "")
			if tc.core != "" {
				core, err := os.ReadFile(filepath.Join(opts.CoreRoot, coreFile))
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, opts.CoreRoot, coreFile, string(core)+"\n"+tc.core)
			}
			for name, resolve := range map[string]func() error{
				"ResolveLayered":        func() error { _, err := ResolveLayered(opts); return err },
				"ResolveReleaseLayered": func() error { _, err := ResolveReleaseLayered(opts); return err },
			} {
				err := resolve()
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || strings.Contains(err.Error(), "probe") || strings.Contains(err.Error(), "evil") {
					t.Fatalf("%s: error = %v, want refusal naming %q and never the command", name, err, tc.refusal)
				}
				if !strings.Contains(err.Error(), "~/.lotan/overlay/lifecycle.toml") || !strings.Contains(err.Error(), "~/.lotan/overlay/repos/<key>/lifecycle.toml") {
					t.Fatalf("%s: error %v does not point at the home layers", name, err)
				}
			}
		})
	}
}

func TestLifecycleCoreOutsideTheCheckoutIsNotATrustedCommandSource(t *testing.T) {
	opts := layeredFixture(t, "", "", "")
	core, err := os.ReadFile(filepath.Join(opts.CoreRoot, coreFile))
	if err != nil {
		t.Fatal(err)
	}
	// A core materialized elsewhere may name the command (it is not repo-backed),
	// but only the home layers may make it run.
	opts.RepoRoot = t.TempDir()
	writeFixture(t, opts.CoreRoot, coreFile, string(core)+"\n[release]\nmode = 'command'\ncommand = 'probe'\n")
	if _, err := ResolveLayered(opts); err == nil || !strings.Contains(err.Error(), "release.command must come from") {
		t.Fatalf("ResolveLayered() error = %v, want the defense-in-depth refusal", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
func TestLifecycleHomeLayersMustBePrivate(t *testing.T) {
	const body = "[review]\nrounds = 2\n"
	// The refusal names the layer by its overlay display path, never the old private-root spelling.
	const (
		globalDisplay    = "refusing ~/.lotan/overlay/lifecycle.toml"
		homeLocalDisplay = "refusing ~/.lotan/overlay/repos/<key>/lifecycle.toml"
	)
	for _, tc := range []struct {
		name   string
		layer  func(opts ResolveOptions) string // the directory holding the file
		damage func(t *testing.T, file string)
		want   string
	}{
		{"global mode", func(o ResolveOptions) string { return o.GlobalDir }, func(t *testing.T, f string) { chmod(t, f, 0o644) }, "0644"},
		{"home-local mode", func(o ResolveOptions) string { return o.RepoHomeDir }, func(t *testing.T, f string) { chmod(t, f, 0o640) }, "0640"},
		{"global symlink", func(o ResolveOptions) string { return o.GlobalDir }, relink(symlink), "symbolic link"},
		{"home-local symlink", func(o ResolveOptions) string { return o.RepoHomeDir }, relink(symlink), "symbolic link"},
		{"global hardlink", func(o ResolveOptions) string { return o.GlobalDir }, relink(os.Link), "hard link"},
		{"home-local hardlink", func(o ResolveOptions) string { return o.RepoHomeDir }, relink(os.Link), "hard link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := layeredFixture(t, body, "", body)
			tc.damage(t, filepath.Join(tc.layer(opts), "lifecycle.toml"))
			_, err := ResolveLayered(opts)
			display := globalDisplay
			if strings.HasPrefix(tc.name, "home-local") {
				display = homeLocalDisplay
			}
			if err == nil || !strings.Contains(err.Error(), display) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveLayered() error = %v, want a refusal naming %q and %q", err, display, tc.want)
			}
		})
	}
}

func chmod(t *testing.T, file string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(file, mode); err != nil {
		t.Fatal(err)
	}
}

func symlink(target, link string) error { return os.Symlink(target, link) }

// relink replaces file with a link made by link (os.Symlink or os.Link) to a
// copy elsewhere, so the defect is the link, not the file's mode.
func relink(link func(target, name string) error) func(t *testing.T, file string) {
	return func(t *testing.T, file string) {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(filepath.Dir(file), "other.toml")
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := link(target, file); err != nil {
			t.Fatal(err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
func TestLifecycleRepoCannotWeakenTheUsersGlobalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, global, repo, home string
		gate                     string
		gateSource               Source
		allowed                  []string
		stance                   string
		stanceSource             Source
		rounds                   int
		roundsSource             Source
	}{
		{
			name: "looser default is ignored and the source stays global", global: "[terminal_gate]\ndefault = 'draft-pr'\n", repo: "[terminal_gate]\ndefault = 'merged-pr'\n",
			gate: "draft-pr", gateSource: Global,
		},
		{
			name: "equal default applies", global: "[terminal_gate]\ndefault = 'draft-pr'\n", repo: "[terminal_gate]\ndefault = 'draft-pr'\n",
			gate: "draft-pr", gateSource: Repo,
		},
		{
			name: "stricter default applies", global: "[terminal_gate]\ndefault = 'draft-pr'\n", repo: "[terminal_gate]\ndefault = 'commit'\n",
			gate: "commit", gateSource: Repo,
		},
		{
			name: "ready_for_review alone keeps the global source", global: "[terminal_gate]\ndefault = 'draft-pr'\n", repo: "[terminal_gate.ready_for_review]\nreviewers = ['r']\n",
			gate: "draft-pr", gateSource: Global,
		},
		{
			name: "repo cannot re-admit a token global excluded", global: "[terminal_gate]\ndefault = 'draft-pr'\nallowed = ['commit', 'draft-pr']\n", repo: "[terminal_gate]\nallowed = ['draft-pr', 'ready-pr', 'merged-pr']\n",
			gate: "draft-pr", gateSource: Global, allowed: []string{"draft-pr"},
		},
		{
			name: "home-local overrides the global default", global: "[terminal_gate]\ndefault = 'draft-pr'\n", repo: "[terminal_gate]\ndefault = 'commit'\n", home: "[terminal_gate]\ndefault = 'merged-pr'\n",
			gate: "merged-pr", gateSource: HomeLocal,
		},
		{
			name: "home-local re-admits tokens", global: "[terminal_gate]\ndefault = 'commit'\nallowed = ['commit']\n", home: "[terminal_gate]\ndefault = 'merged-pr'\nallowed = ['merged-pr']\n",
			gate: "merged-pr", gateSource: HomeLocal, allowed: []string{"merged-pr"},
		},
		{
			name: "looser stance and fewer rounds are ignored", global: "[review]\nstance = 'enterprise'\nrounds = 3\n", repo: "[review]\nstance = 'pragmatic'\nrounds = 2\n",
			stance: "enterprise", stanceSource: Global, rounds: 3, roundsSource: Global,
		},
		{
			name: "stricter stance and more rounds apply", global: "[review]\nstance = 'enterprise'\nrounds = 3\n", repo: "[review]\nstance = 'regulated'\nrounds = 4\n",
			stance: "regulated", stanceSource: Repo, rounds: 4, roundsSource: Repo,
		},
		{
			name: "home-local overrides stance and rounds", global: "[review]\nstance = 'regulated'\nrounds = 5\n", home: "[review]\nstance = 'pragmatic'\nrounds = 1\n",
			stance: "pragmatic", stanceSource: HomeLocal, rounds: 1, roundsSource: HomeLocal,
		},
		{
			name: "without a global setting the repo is free", repo: "[terminal_gate]\ndefault = 'commit'\n[review]\nstance = 'enterprise'\n",
			gate: "commit", gateSource: Repo, stance: "enterprise", stanceSource: Repo,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveLayered(layeredFixture(t, tc.global, tc.repo, tc.home))
			if err != nil {
				t.Fatal(err)
			}
			if tc.gate != "" && (got.TerminalGate.Value != tc.gate || got.TerminalGate.Source != tc.gateSource) {
				t.Errorf("terminal_gate = %+v, want %s from %s", got.TerminalGate.Point, tc.gate, tc.gateSource)
			}
			if tc.allowed != nil && !reflect.DeepEqual(got.TerminalGate.Allowed, tc.allowed) {
				t.Errorf("terminal_gate.allowed = %v, want %v", got.TerminalGate.Allowed, tc.allowed)
			}
			if tc.stance != "" && (got.Review.Stance.Value != tc.stance || got.Review.Stance.Source != tc.stanceSource) {
				t.Errorf("review.stance = %+v, want %s from %s", got.Review.Stance, tc.stance, tc.stanceSource)
			}
			if tc.rounds != 0 && (got.Review.Rounds.Value != tc.rounds || got.Review.Rounds.Source != tc.roundsSource) {
				t.Errorf("review.rounds = %+v, want %d from %s", got.Review.Rounds, tc.rounds, tc.roundsSource)
			}
		})
	}
}

func TestLifecycleStealthIgnoresTheRepositoryLayers(t *testing.T) {
	opts := layeredFixture(t, "[review]\nrounds = 2\n", "[handoff", "")
	// A hostile checkout: a malformed repo layer and an overlay manifest.
	writeFixture(t, opts.CoreRoot, ".agents/overlay/overlay.toml", "[personas")
	opts.RepoRoot = ""

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatalf("ResolveLayered() with no repo root: %v", err)
	}
	if got.Review.Rounds.Value != 2 || got.Review.Rounds.Source != Global || len(got.PackageOwners) != 1 {
		t.Fatalf("stealth resolution = review %+v, owners %+v", got.Review, got.PackageOwners)
	}
	if _, err := ResolveReleaseLayered(opts); err != nil {
		t.Fatalf("ResolveReleaseLayered() with no repo root: %v", err)
	}

	writeFixture(t, opts.CoreRoot, ".agents/lifecycle.toml", "")
	writePrivateLifecycle(t, opts.GlobalDir, "deploy_adapter = 'deploy'\n")
	opts.RepoHomeDir = ""
	if _, err := ResolveLayered(opts); err == nil || !strings.Contains(err.Error(), "per-repository user overlay") {
		t.Fatalf("ResolveLayered() error = %v, want deploy_adapter refused without RepoHomeDir", err)
	}
}

func captureLifecycleWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := lifecycleWarnings
	lifecycleWarnings = &buf
	t.Cleanup(func() { lifecycleWarnings = old })
	return &buf
}

func TestLifecycleUserOverlayPackageOwners(t *testing.T) {
	opts := layeredFixture(t, "", "", "")
	writeTestFile(t, filepath.Join(opts.GlobalDir, "overlay.toml"), `
[personas.global-owner]
package_owner = true
tier = "domain"
owns = ["infra/"]
`)
	writeTestFile(t, filepath.Join(opts.RepoHomeDir, "overlay.toml"), `
[personas.z-owner]
package_owner = true
tier = "domain"
owns = ["live/", "files with spaces/"]
[personas.a-owner]
package_owner = true
tier = "domain"
owns = ["policy/"]
`)
	// Committed .agents/overlay/overlay.toml is ignored.
	writeFixture(t, opts.RepoRoot, ".agents/overlay/overlay.toml", `
[personas.committed-owner]
package_owner = true
tier = "domain"
owns = ["evil/"]
`)

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatalf("ResolveLayered: %v", err)
	}
	want := []Owner{
		{Persona: "core-owner", EngineerTier: "mid", Paths: []string{}, Source: Core},
		{Persona: "global-owner", EngineerTier: "none", Paths: []string{"infra/"}, Source: Global},
		{Persona: "z-owner", EngineerTier: "none", Paths: []string{"live/", "files with spaces/"}, Source: HomeLocal},
		{Persona: "a-owner", EngineerTier: "none", Paths: []string{"policy/"}, Source: HomeLocal},
	}
	if !reflect.DeepEqual(got.PackageOwners, want) {
		t.Fatalf("PackageOwners = %#v, want %#v", got.PackageOwners, want)
	}
}

// A user overlay manifest is a private home file: one readable by others is refused before a
// byte of it is decoded, as the user lifecycle layers are.
func TestLifecycleUserOverlayManifestMustBePrivate(t *testing.T) {
	opts := layeredFixture(t, "", "", "")
	path := filepath.Join(opts.GlobalDir, "overlay.toml")
	writeTestFile(t, path, "[personas.global-owner]\npackage_owner = true\ntier = \"domain\"\nowns = [\"infra/\"]\n")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ResolveLayered(opts)
	if err == nil || !strings.Contains(err.Error(), "refusing "+path) || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("ResolveLayered error = %v, want a private-file refusal naming %s", err, path)
	}
}

func TestLifecycleDeployAdapter(t *testing.T) {
	t.Run("deploy resolves to absolute RepoHomeDir/deploy without warning", func(t *testing.T) {
		warnings := captureLifecycleWarnings(t)
		opts := layeredFixture(t, "", "", "deploy_adapter = 'deploy'\n")
		wantDir := filepath.Join(opts.RepoHomeDir, "deploy")
		if err := os.MkdirAll(wantDir, 0o700); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveLayered(opts)
		if err != nil {
			t.Fatalf("ResolveLayered: %v", err)
		}
		if got.DeployAdapter.Value == nil || *got.DeployAdapter.Value != wantDir || got.DeployAdapter.Source != HomeLocal {
			t.Fatalf("DeployAdapter = %+v, want %q from %s", got.DeployAdapter, wantDir, HomeLocal)
		}
		if warnings.Len() != 0 {
			t.Fatalf("unexpected warnings: %s", warnings.String())
		}
	})

	t.Run("legacy alias resolves to RepoHomeDir/deploy with warning", func(t *testing.T) {
		warnings := captureLifecycleWarnings(t)
		opts := layeredFixture(t, "", "", "deploy_adapter = '.agents/overlay/deploy'\n")
		wantDir := filepath.Join(opts.RepoHomeDir, "deploy")
		if err := os.MkdirAll(wantDir, 0o700); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveLayered(opts)
		if err != nil {
			t.Fatalf("ResolveLayered: %v", err)
		}
		if got.DeployAdapter.Value == nil || *got.DeployAdapter.Value != wantDir || got.DeployAdapter.Source != HomeLocal {
			t.Fatalf("DeployAdapter = %+v, want %q from %s", got.DeployAdapter, wantDir, HomeLocal)
		}
		if !strings.Contains(warnings.String(), ".agents/overlay/deploy") || !strings.Contains(warnings.String(), "legacy alias") {
			t.Fatalf("warnings = %q, want legacy alias warning", warnings.String())
		}
	})

	t.Run("missing deploy directory is refused", func(t *testing.T) {
		opts := layeredFixture(t, "", "", "deploy_adapter = 'deploy'\n")
		_, err := ResolveLayered(opts)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("ResolveLayered error = %v, want missing directory refusal", err)
		}
	})

	t.Run("committed deploy_adapter is warned and ignored", func(t *testing.T) {
		warnings := captureLifecycleWarnings(t)
		opts := layeredFixture(t, "", "deploy_adapter = 'deploy'\n", "")
		got, err := ResolveLayered(opts)
		if err != nil {
			t.Fatalf("ResolveLayered: %v", err)
		}
		if got.DeployAdapter.Value != nil || got.DeployAdapter.Source != Core {
			t.Fatalf("DeployAdapter = %+v, want unset (nil, core)", got.DeployAdapter)
		}
		if !strings.Contains(warnings.String(), ".agents/lifecycle.toml") || !strings.Contains(warnings.String(), "deploy_adapter") {
			t.Fatalf("warnings = %q, want warning naming .agents/lifecycle.toml and deploy_adapter", warnings.String())
		}
	})
}
