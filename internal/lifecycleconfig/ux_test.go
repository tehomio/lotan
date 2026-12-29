package lifecycleconfig

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX table fields and layering
func TestResolveUXLayerPrecedenceAndClearing(t *testing.T) {
	opts := layeredFixture(t,
		"[ux]\nverify_command = \"global verify\"\npreview_command = \"global preview\"\n",
		"[ux]\nsurface = \"web\"\npaths = [\"internal/hubui/\"]\npreview_url = \"http://127.0.0.1:4173\"\nguidance = \"repo\"\nscreenshot_dir = \"shots\"\n",
		"[ux]\npreview_url = \"http://127.0.0.1:5173\"\nguidance = \"\"\nverify_command = \"\"\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}

	want := UX{
		Surface:        Point[*string]{strPtr("web"), Repo},
		Paths:          Point[[]string]{[]string{"internal/hubui/"}, Repo},
		Guidance:       Point[*string]{nil, HomeLocal},
		PreviewCommand: Point[*string]{strPtr("global preview"), Global},
		PreviewURL:     Point[*string]{strPtr("http://127.0.0.1:5173"), HomeLocal},
		VerifyCommand:  Point[*string]{nil, HomeLocal},
		ScreenshotDir:  Point[*string]{strPtr("shots"), Repo},
	}
	if !reflect.DeepEqual(got.UX, want) {
		t.Fatalf("ux = %+v, want %+v", got.UX, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX table fields and layering
func TestResolveUXEmptyPathsClearLowerLayersAndUnbindOwner(t *testing.T) {
	opts := layeredFixture(t, "", "[ux]\nsurface = \"web\"\npaths = [\"web/\"]\n", "[ux]\npaths = []\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Point[[]string]{[]string{}, HomeLocal}); !reflect.DeepEqual(got.UX.Paths, want) {
		t.Fatalf("ux.paths = %+v, want %+v", got.UX.Paths, want)
	}
	for _, owner := range got.PackageOwners {
		if owner.Persona == "ux-designer" {
			t.Fatalf("package_owners = %+v, want no ux-designer once paths are cleared", got.PackageOwners)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX `package_owners` binding and clash refusal
// @spec-drift-reviewed: lotan-3yyzy.21
func TestResolveUXBindsUXDesignerOwner(t *testing.T) {
	root := buildFixture(t, "overlay", ".agents/lifecycle.toml", "[ux]\nsurface = \"web\"\npaths = [\"internal/hubui/\"]\n")

	got, err := Resolve(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	owners := got.PackageOwners
	want := Owner{Persona: "ux-designer", EngineerTier: "none", Paths: []string{"internal/hubui/"}, Source: Repo}
	// The ux owner follows core and overlay owners.
	if len(owners) < 2 || !reflect.DeepEqual(owners[len(owners)-1], want) || owners[0].Persona != "core-owner" {
		t.Fatalf("package_owners = %+v, want core and overlay owners followed by %+v", owners, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX `package_owners` binding and clash refusal
func TestResolveUXRefusesDuplicateUXDesignerOverlayOwner(t *testing.T) {
	opts := layeredFixture(t, "", "[ux]\nsurface = \"web\"\npaths = [\"web/\"]\n", "")
	writeTestFile(t, filepath.Join(opts.RepoHomeDir, "overlay.toml"),
		"[personas.ux-designer]\npackage_owner = true\ntier = \"domain\"\nowns = [\"other/\"]\n")

	if _, err := ResolveLayered(opts); err == nil || !strings.Contains(err.Error(), "duplicate ux-designer package owner") {
		t.Fatalf("ResolveLayered() error = %v, want duplicate ux-designer owner refusal", err)
	}
}

func TestResolveUXStealthSkipsOnlyTheOverlay(t *testing.T) {
	opts := layeredFixture(t, "[ux]\nsurface = \"web\"\npaths = [\"app/\"]\n", "[handoff", "")
	writeFixture(t, opts.CoreRoot, ".agents/overlay/overlay.toml", "[personas")
	opts.RepoRoot = ""

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatalf("ResolveLayered() with no repo root: %v", err)
	}
	want := Owner{Persona: "ux-designer", EngineerTier: "none", Paths: []string{"app/"}, Source: Global}
	if len(got.PackageOwners) != 2 || !reflect.DeepEqual(got.PackageOwners[1], want) {
		t.Fatalf("package_owners = %+v, want core owner then %+v", got.PackageOwners, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX table validation
func TestResolveUXRefusals(t *testing.T) {
	for _, tc := range []struct{ name, repo, want string }{
		{"paths without surface", "[ux]\npaths = [\"web/\"]\n", "ux.surface"},
		{"native without verify command", "[ux]\nsurface = \"native\"\npaths = [\"crates/ui/\"]\n", "ux.verify_command"},
		{"tui without verify command", "[ux]\nsurface = \"tui\"\npaths = [\"ui/\"]\n", "ux.verify_command"},
		{"hybrid without verify command", "[ux]\nsurface = \"hybrid\"\npaths = [\"ui/\"]\n", "ux.verify_command"},
		{"unknown surface", "[ux]\nsurface = \"mobile\"\n", "ux.surface"},
		{"traversal path", "[ux]\nsurface = \"web\"\npaths = [\"../web/\"]\n", "ux.paths"},
		{"absolute path", "[ux]\nsurface = \"web\"\npaths = [\"/web/\"]\n", "ux.paths"},
		{"blank path", "[ux]\nsurface = \"web\"\npaths = [\" \"]\n", "ux.paths"},
		{"ftp preview url", "[ux]\npreview_url = \"ftp://localhost:3000\"\n", "ux.preview_url"},
		{"hostless preview url", "[ux]\npreview_url = \"http:///x\"\n", "ux.preview_url"},
		{"userinfo preview url", "[ux]\npreview_url = \"http://user:pw@localhost:3000\"\n", "ux.preview_url"},
		{"absolute screenshot dir", "[ux]\nscreenshot_dir = \"/tmp/shots\"\n", "ux.screenshot_dir"},
		{"traversal screenshot dir", "[ux]\nscreenshot_dir = \"a/../../shots\"\n", "ux.screenshot_dir"},
		{"multiline verify command", "[ux]\nverify_command = \"a\\nb\"\n", "ux.verify_command"},
		{"control character in guidance", "[ux]\nguidance = \"a\\u0007b\"\n", "ux.guidance"},
		{"unknown key", "[ux]\nbogus = 1\n", "bogus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildFixture(t, "", ".agents/lifecycle.toml", tc.repo)
			if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve() error = %v, want refusal naming %q", err, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle UX table validation
func TestResolveUXAcceptsNonWebSurfaceWithVerifyCommandAndWebWithout(t *testing.T) {
	for _, repo := range []string{
		"[ux]\nsurface = \"native\"\npaths = [\"crates/ui/\"]\nverify_command = \"cargo test\"\nscreenshot_dir = \"target/shots\"\n",
		"[ux]\nsurface = \"web\"\npaths = [\"web/\"]\npreview_url = \"https://localhost:3000/app\"\n",
		"[ux]\nsurface = \"native\"\n", // inactive without paths
	} {
		root := buildFixture(t, "", ".agents/lifecycle.toml", repo)
		if _, err := Resolve(root, nil); err != nil {
			t.Fatalf("Resolve(%q) = %v, want accepted", repo, err)
		}
	}
}
