package lifecycleconfig

import (
	"reflect"
	"strings"
	"testing"
)

// defaultAcceptance and defaultSpecTests are the policies when no layer
// declares [acceptance] or [spec_tests].
func defaultAcceptance() Acceptance {
	return Acceptance{Point[string]{"required", Core}, Point[int]{2, Core}}
}

func defaultSpecTests() SpecTests {
	return SpecTests{
		Enabled:          Point[bool]{false, Core},
		SpecGlob:         Point[string]{"openspec/specs/**/spec.md", Core},
		TestGlobs:        Point[[]string]{[]string{}, Core},
		RunCommand:       Point[*string]{nil, Core},
		CheckCommand:     Point[*string]{nil, Core},
		CoverageMode:     Point[string]{"diff", Core},
		RequireEverySpec: Point[bool]{false, Core},
		WaiverFile:       Point[*string]{nil, Core},
	}
}

func TestResolveAcceptanceAndSpecTestsLayerPrecedence(t *testing.T) {
	opts := layeredFixture(t,
		"[acceptance]\nmax_remediation_rounds = 4\n[spec_tests]\nrun_command = \"mise run spec\"\ncoverage_mode = \"all\"\n",
		"[acceptance]\nmode = \"off\"\n[spec_tests]\nenabled = true\ntest_globs = [\"**/*_test.go\"]\nwaiver_file = \".agents/spec-waivers.toml\"\n",
		"[acceptance]\nmax_remediation_rounds = 0\n[spec_tests]\nrun_command = \"\"\nrequire_every_spec = true\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Acceptance{Point[string]{"off", Repo}, Point[int]{0, HomeLocal}}); got.Acceptance != want {
		t.Fatalf("acceptance = %+v, want %+v", got.Acceptance, want)
	}
	want := SpecTests{
		Enabled:          Point[bool]{true, Repo},
		SpecGlob:         Point[string]{DefaultSpecGlob, Core},
		TestGlobs:        Point[[]string]{[]string{"**/*_test.go"}, Repo},
		RunCommand:       Point[*string]{nil, HomeLocal},
		CheckCommand:     Point[*string]{nil, Core},
		CoverageMode:     Point[string]{"all", Global},
		RequireEverySpec: Point[bool]{true, HomeLocal},
		WaiverFile:       Point[*string]{strPtr(".agents/spec-waivers.toml"), Repo},
	}
	if !reflect.DeepEqual(got.SpecTests, want) {
		t.Fatalf("spec_tests = %+v, want %+v", got.SpecTests, want)
	}

	acceptance, err := ResolveAcceptanceLayered(opts)
	if err != nil || acceptance != got.Acceptance {
		t.Fatalf("ResolveAcceptanceLayered() = %+v, %v; want %+v", acceptance, err, got.Acceptance)
	}
	specTests, err := ResolveSpecTestsLayered(opts)
	if err != nil || !reflect.DeepEqual(specTests, got.SpecTests) {
		t.Fatalf("ResolveSpecTestsLayered() = %+v, %v; want %+v", specTests, err, got.SpecTests)
	}
}

func TestResolveAcceptanceAndSpecTestsWithoutCoreUseDefaultsAndRepoLayer(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, ".agents/lifecycle.toml", "[acceptance]\nmode = \"off\"\n")
	opts := ResolveOptions{CoreRoot: root, RepoRoot: root}

	acceptance, err := ResolveAcceptanceLayered(opts)
	if want := (Acceptance{Point[string]{"off", Repo}, Point[int]{2, Core}}); err != nil || acceptance != want {
		t.Fatalf("ResolveAcceptanceLayered() = %+v, %v; want %+v", acceptance, err, want)
	}
	specTests, err := ResolveSpecTestsLayered(opts)
	if err != nil || specTests.Enabled.Value || specTests.CoverageMode.Value != "diff" {
		t.Fatalf("ResolveSpecTestsLayered() = %+v, %v; want disabled defaults", specTests, err)
	}
}

func TestResolveAcceptanceAndSpecTestsRefusals(t *testing.T) {
	for _, tc := range []struct{ name, repo, want string }{
		{"bad acceptance mode", "[acceptance]\nmode = \"optional\"\n", "acceptance.mode"},
		{"rounds above range", "[acceptance]\nmax_remediation_rounds = 6\n", "acceptance.max_remediation_rounds"},
		{"rounds below range", "[acceptance]\nmax_remediation_rounds = -1\n", "acceptance.max_remediation_rounds"},
		{"unknown acceptance key", "[acceptance]\nbogus = 1\n", "bogus"},
		{"enabled without test_globs", "[spec_tests]\nenabled = true\n", "spec_tests.test_globs"},
		{"enabled with empty test_globs", "[spec_tests]\nenabled = true\ntest_globs = []\n", "spec_tests.test_globs"},
		{"blank test glob", "[spec_tests]\nenabled = true\ntest_globs = [\"   \"]\n", "spec_tests.test_globs[0]"},
		{"absolute test glob", "[spec_tests]\ntest_globs = [\"/tests/**\"]\n", "spec_tests.test_globs[0]"},
		{"traversal test glob", "[spec_tests]\ntest_globs = [\"../tests/**\"]\n", "spec_tests.test_globs[0]"},
		{"blank spec glob", "[spec_tests]\nspec_glob = \" \"\n", "spec_tests.spec_glob"},
		{"absolute spec glob", "[spec_tests]\nspec_glob = \"/specs/**\"\n", "spec_tests.spec_glob"},
		{"bad coverage mode", "[spec_tests]\ncoverage_mode = \"some\"\n", "spec_tests.coverage_mode"},
		{"multi-line run command", "[spec_tests]\nrun_command = \"a\\nb\"\n", "spec_tests.run_command"},
		{"multi-line check command", "[spec_tests]\ncheck_command = \"a\\nb\"\n", "spec_tests.check_command"},
		{"absolute waiver file", "[spec_tests]\nwaiver_file = \"/etc/waivers.toml\"\n", "spec_tests.waiver_file"},
		{"traversal waiver file", "[spec_tests]\nwaiver_file = \"../waivers.toml\"\n", "spec_tests.waiver_file"},
		{"unknown spec_tests key", "[spec_tests]\nbogus = 1\n", "bogus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildFixture(t, "", ".agents/lifecycle.toml", tc.repo)
			if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve() error = %v, want refusal naming %q", err, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Lifecycle `[spec_tests]` table fields, validation, and layering
func TestResolveSpecTestsCheckCommandLayeringAndClear(t *testing.T) {
	t.Run("home-local overrides lower layers without executing", func(t *testing.T) {
		opts := layeredFixture(t,
			"[spec_tests]\ncheck_command = \"global-check\"\n",
			"[spec_tests]\ncheck_command = \"repo-check\"\n",
			"[spec_tests]\ncheck_command = \"python3 scripts/spec_check.py\"\n")
		got, err := ResolveSpecTestsLayered(opts)
		if err != nil {
			t.Fatal(err)
		}
		want := Point[*string]{strPtr("python3 scripts/spec_check.py"), HomeLocal}
		if !reflect.DeepEqual(got.CheckCommand, want) {
			t.Fatalf("CheckCommand = %+v, want %+v", got.CheckCommand, want)
		}
	})

	t.Run("repo overrides global", func(t *testing.T) {
		opts := layeredFixture(t,
			"[spec_tests]\ncheck_command = \"global-check\"\n",
			"[spec_tests]\ncheck_command = \"repo-check\"\n",
			"")
		got, err := ResolveSpecTestsLayered(opts)
		if err != nil {
			t.Fatal(err)
		}
		want := Point[*string]{strPtr("repo-check"), Repo}
		if !reflect.DeepEqual(got.CheckCommand, want) {
			t.Fatalf("CheckCommand = %+v, want %+v", got.CheckCommand, want)
		}
	})

	t.Run("empty string clears lower layer", func(t *testing.T) {
		opts := layeredFixture(t,
			"[spec_tests]\ncheck_command = \"global-check\"\n",
			"[spec_tests]\ncheck_command = \"repo-check\"\n",
			"[spec_tests]\ncheck_command = \"\"\n")
		got, err := ResolveSpecTestsLayered(opts)
		if err != nil {
			t.Fatal(err)
		}
		want := Point[*string]{nil, HomeLocal}
		if !reflect.DeepEqual(got.CheckCommand, want) {
			t.Fatalf("CheckCommand = %+v, want %+v", got.CheckCommand, want)
		}
	})

	t.Run("multiline check_command is refused", func(t *testing.T) {
		opts := layeredFixture(t, "", "", "[spec_tests]\ncheck_command = \"python3 a.py\\npython3 b.py\"\n")
		if _, err := ResolveSpecTestsLayered(opts); err == nil || !strings.Contains(err.Error(), "spec_tests.check_command") {
			t.Fatalf("ResolveSpecTestsLayered() error = %v, want refusal naming spec_tests.check_command", err)
		}
	})
}
