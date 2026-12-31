package overlay_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/overlay"
)

func assetFile(t *testing.T, repo, name, content string) {
	t.Helper()
	file := filepath.Join(repo, overlay.RootPath, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadWithoutOverlay(t *testing.T) {
	got, err := overlay.Load(t.TempDir(), overlay.CoreIndex{})
	if err != nil || len(got.Assets) != 0 || got.HasDeploy {
		t.Fatalf("Load without overlay = %+v, %v", got, err)
	}
}

func TestLoadDiscoversOverlayAndMetadata(t *testing.T) {
	repo := t.TempDir()
	assetFile(t, repo, "overlay.toml", `
[skills.guide]
description = "Guide"
[workflows.review]
description = "Review"
[personas.specialist]
description = "Specialist"
role = "review"
tier = "repo-defined"
model = "provider/model"
effort = "high"
package_owner = true
owns = ["infra/", "shared docs/été"]
[formulas.guide]
description = "Run the guide"
[scripts.guide]
description = "Guide helper"
`)
	want := []overlay.Asset{
		{Kind: overlay.Formula, Name: "guide", Source: "formulas/guide.formula.toml", Destination: ".beads/formulas/guide.formula.toml", Metadata: overlay.Metadata{Description: "Run the guide"}},
		{Kind: overlay.Persona, Name: "specialist", Source: "personas/specialist.md", Destination: ".agents/agents/specialist.md", Metadata: overlay.Metadata{
			Description: "Specialist", Role: "review", Tier: "repo-defined", Model: "provider/model", Effort: "high", PackageOwner: true, Owns: []string{"infra/", "shared docs/été"},
		}},
		{Kind: overlay.Script, Name: "guide", Source: "scripts/guide.py", Destination: ".lotan/scripts/guide.py", Metadata: overlay.Metadata{Description: "Guide helper"}},
		{Kind: overlay.Skill, Name: "guide", Source: "skills/guide.md", Destination: ".agents/skills/guide/SKILL.md", Metadata: overlay.Metadata{Description: "Guide"}},
		{Kind: overlay.Workflow, Name: "review", Source: "workflows/review.md", Destination: ".agents/skills/review/SKILL.md", Metadata: overlay.Metadata{Description: "Review"}},
	}
	layer := overlay.LayerSpec{Name: overlay.LayerRepo, Root: filepath.Join(repo, filepath.FromSlash(overlay.RootPath))}
	for i, asset := range want {
		assetFile(t, repo, asset.Source, "opaque asset content")
		want[i].Source = overlay.RootPath + "/" + asset.Source
		want[i].Layer, want[i].Rel = layer, asset.Source
	}
	assetFile(t, repo, "deploy/data/not-interpreted.toml", "not TOML")

	got, err := overlay.Load(repo, overlay.CoreIndex{Destinations: []string{".agents/skills/other/SKILL.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasDeploy || !reflect.DeepEqual(got.Assets, want) {
		t.Fatalf("Load = %+v, want assets %+v with deploy present", got, want)
	}
}

func requireRefusal(t *testing.T, repo string, core overlay.CoreIndex, code overlay.ErrorCode, path, detail string) {
	t.Helper()
	got, err := overlay.Load(repo, core)
	var refusal *overlay.LoadError
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Path != path || !strings.Contains(err.Error(), detail) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("Load error = %v, want a one-line %s for %q mentioning %q", err, code, path, detail)
	}
	if len(got.Assets) != 0 || got.HasDeploy {
		t.Fatalf("refusal returned a partial overlay: %+v", got)
	}
}

func TestLoadRefusesShadowingAtResolvedDestination(t *testing.T) {
	for _, tt := range []struct {
		name, kind, file, destination string
	}{
		{"core skill or workflow", "workflows", "workflows/extra.md", ".agents/skills/other/../extra/SKILL.md"},
		{"core persona", "personas", "personas/extra.md", ".agents/agents/extra.md"},
		{"core formula", "formulas", "formulas/extra.formula.toml", ".beads/formulas/extra.formula.toml"},
		{"core script", "scripts", "scripts/extra.py", ".lotan/scripts/extra.py"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			manifest := "[" + tt.kind + ".extra]\n"
			if tt.kind == "personas" {
				manifest += "role = 'author'\ntier = 'capable'\n"
			}
			assetFile(t, repo, "overlay.toml", manifest)
			assetFile(t, repo, tt.file, "")
			requireRefusal(t, repo, overlay.CoreIndex{Destinations: []string{tt.destination}}, overlay.Shadowing,
				overlay.RootPath+"/"+tt.file, "core")
		})
	}
	t.Run("overlay skill and workflow", func(t *testing.T) {
		repo := t.TempDir()
		assetFile(t, repo, "skills/extra.md", "")
		assetFile(t, repo, "workflows/extra.md", "")
		assetFile(t, repo, "overlay.toml", "[skills.extra]\n[workflows.extra]\n")
		requireRefusal(t, repo, overlay.CoreIndex{}, overlay.Shadowing, overlay.RootPath+"/workflows/extra.md", ".agents/skills/extra/SKILL.md")
	})
}

func TestLoadRefusesInvalidManifestAndAssetPairs(t *testing.T) {
	for _, tt := range []struct {
		name, manifest, file, location string
		code                           overlay.ErrorCode
	}{
		{"orphan file", "", "skills/extra.md", "skills/extra.md", overlay.MissingEntry},
		{"orphan entry", "[skills.extra]", "", "skills/extra.md", overlay.MissingFile},
		{"invalid filename", "", "skills/Extra.md", "skills/Extra.md", overlay.InvalidName},
		{"invalid manifest name", `[skills."../extra"]`, "", "overlay.toml", overlay.InvalidName},
		{"invalid TOML", "[skills.extra", "", "overlay.toml", overlay.InvalidManifest},
		{"case variant key", "[skills.extra]\nDescription = 'extra'", "skills/extra.md", "overlay.toml", overlay.InvalidManifest},
		{"invalid persona role", "[personas.extra]\ntier='capable'\nrole='both'", "personas/extra.md", "overlay.toml", overlay.InvalidManifest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			if tt.manifest != "" {
				assetFile(t, repo, "overlay.toml", tt.manifest)
			}
			if tt.file != "" {
				assetFile(t, repo, tt.file, "")
			}
			requireRefusal(t, repo, overlay.CoreIndex{}, tt.code, overlay.RootPath+"/"+tt.location, "")
		})
	}
}

func TestLoadRefusesInvalidPersonaRegistrations(t *testing.T) {
	for _, tt := range []struct {
		name, persona, fields string
		code                  overlay.ErrorCode
	}{
		{"missing tier", "extra", "", overlay.MissingTier},
		{"missing owns", "extra", "tier='capable'\npackage_owner=true", overlay.InvalidOwner},
		{"non-string prefix", "extra", "tier='capable'\npackage_owner=true\nowns=[7]", overlay.InvalidOwner},
		{"blank prefix", "extra", "tier='capable'\npackage_owner=true\nowns=['  ']", overlay.InvalidOwner},
		{"nonprintable prefix", "extra", "tier='capable'\npackage_owner=true\nowns=[\"docs/\\u00a0\"]", overlay.InvalidOwner},
		{"backslash prefix", "extra", "tier='capable'\npackage_owner=true\nowns=['docs\\shared']", overlay.InvalidOwner},
		{"absolute prefix", "extra", "tier='capable'\npackage_owner=true\nowns=['/docs']", overlay.InvalidOwner},
		{"drive prefix", "extra", "tier='capable'\npackage_owner=true\nowns=['C:/docs']", overlay.InvalidOwner},
		{"parent path component", "extra", "tier='capable'\npackage_owner=true\nowns=['docs/../other']", overlay.InvalidOwner},
		{"double dot within component", "extra", "tier='capable'\npackage_owner=true\nowns=['docs/a..b']", overlay.InvalidOwner},
		{"reserved core owner", "senior-engineer", "tier='capable'\npackage_owner=true\nowns=['docs']", overlay.InvalidOwner},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			assetFile(t, repo, "personas/"+tt.persona+".md", "")
			assetFile(t, repo, "overlay.toml", "[personas."+tt.persona+"]\nrole='author'\n"+tt.fields)
			requireRefusal(t, repo, overlay.CoreIndex{}, tt.code, overlay.RootPath+"/overlay.toml", tt.persona)
		})
	}
}

func TestLoadIgnoresOwnsForUnregisteredPersonas(t *testing.T) {
	for _, tt := range []struct{ name, fields string }{
		{"owner flag absent", "owns=['/outside']"},
		{"owner flag false", "package_owner=false\nowns={ignored=42}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			assetFile(t, repo, "personas/extra.md", "")
			assetFile(t, repo, "overlay.toml", "[personas.extra]\nrole='author'\ntier='capable'\n"+tt.fields)
			got, err := overlay.Load(repo, overlay.CoreIndex{})
			if err != nil || len(got.Assets) != 1 || got.Assets[0].Metadata.PackageOwner || len(got.Assets[0].Metadata.Owns) != 0 {
				t.Fatalf("Load = %+v, %v; want a persona with no owner registration", got, err)
			}
		})
	}
}

func TestLoadRefusesSymlinks(t *testing.T) {
	for _, rel := range []string{
		".agents",
		overlay.RootPath,
		overlay.RootPath + "/overlay.toml",
		overlay.RootPath + "/skills",
		overlay.RootPath + "/skills/extra.md",
		overlay.RootPath + "/deploy/sub/linked",
	} {
		t.Run(rel, func(t *testing.T) {
			repo, outside := t.TempDir(), t.TempDir()
			link := filepath.Join(repo, rel)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			target := outside
			switch filepath.Base(link) {
			case "extra.md":
				// Even a link to a regular file inside the overlay is refused.
				assetFile(t, repo, "skills/target.md", "")
				target = filepath.Join(filepath.Dir(link), "target.md")
			case "overlay.toml":
				target = filepath.Join(outside, "absent.toml")
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			requireRefusal(t, repo, overlay.CoreIndex{}, overlay.InvalidPath, rel, "symlink")
		})
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Adapter and overlay markers use the `lotan` name
func TestHasOverlaySourceMarker(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"# shachar-overlay-source: .agents/overlay/formulas/extra.formula.toml\nformula = 'extra'", false},
		{"# lotan-overlay-source: .agents/overlay/formulas/extra.formula.toml\nformula = 'extra'", true},
		{"formula = 'extra'\n# shachar-overlay-source: .agents/overlay/formulas/extra.formula.toml", false},
		{"# shachar-overlay-source:\nformula = 'extra'", false},
	} {
		if got := overlay.HasOverlaySourceMarker([]byte(tt.text)); got != tt.want {
			t.Errorf("HasOverlaySourceMarker(%q) = %t, want %t", tt.text, got, tt.want)
		}
	}
}

func TestLoadAllowsPersonaEvalsCompanionsWithoutAssets(t *testing.T) {
	repo := t.TempDir()
	assetFile(t, repo, "overlay.toml", "[personas.specialist]\ndescription = \"Specialist\"\nrole = \"review\"\ntier = \"cheap\"\nexclude_tools = \"edit\"\n")
	assetFile(t, repo, "personas/specialist.md", "persona body")
	assetFile(t, repo, "personas/specialist/evals/cases/one.json", "{}")
	got, err := overlay.Load(repo, overlay.CoreIndex{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Assets) != 1 || got.Assets[0].Source != overlay.RootPath+"/personas/specialist.md" || got.Assets[0].Metadata.ExcludeTools != "edit" {
		t.Fatalf("Load = %+v, want only the persona asset carrying exclude_tools", got.Assets)
	}
}

func TestLoadRefusesSymlinkInsideEvals(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	assetFile(t, repo, "personas/specialist/evals/keep.json", "{}")
	link := filepath.Join(repo, overlay.RootPath, "personas/specialist/evals/linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, repo, overlay.CoreIndex{}, overlay.InvalidPath, overlay.RootPath+"/personas/specialist/evals/linked", "symlink")
}

func TestLoadRefusesEmptyExcludeTools(t *testing.T) {
	repo := t.TempDir()
	assetFile(t, repo, "overlay.toml", "[personas.specialist]\nrole = \"review\"\ntier = \"cheap\"\nexclude_tools = \"  \"\n")
	assetFile(t, repo, "personas/specialist.md", "persona body")
	requireRefusal(t, repo, overlay.CoreIndex{}, overlay.InvalidManifest, overlay.RootPath+"/overlay.toml", "exclude_tools")
}

func layerFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-level overlays with opt-in `append` and `override` modes
func TestLoadLayeredComposesLayersInOrder(t *testing.T) {
	global, repoUser := t.TempDir(), t.TempDir()
	layerFile(t, global, "overlay.toml", "[skills.corp]\ndescription = 'Corp'\n[personas.reviewer]\nmode = 'append'\nexclude_tools = 'edit, write'\n")
	layerFile(t, global, "skills/corp.md", "corp")
	layerFile(t, global, "personas/reviewer.md", "global addendum")
	layerFile(t, repoUser, "overlay.toml", "[skills.corp]\nmode = 'override'\n[personas.reviewer]\nmode = 'append'\n")
	layerFile(t, repoUser, "skills/corp.md", "repo-user replacement")
	layerFile(t, repoUser, "personas/reviewer.md", "repo-user addendum")

	core := overlay.CoreIndex{Destinations: []string{".agents/agents/reviewer.md"}}
	got, err := overlay.LoadLayered(overlay.UserLayers(global, repoUser), core)
	if err != nil {
		t.Fatal(err)
	}
	var trail []string
	for _, a := range got.Assets {
		body, err := overlay.ReadAsset(a)
		if err != nil {
			t.Fatal(err)
		}
		trail = append(trail, a.Layer.Name+":"+a.Name+":"+a.Mode()+":"+string(body))
	}
	want := []string{
		"global:reviewer:append:global addendum", "global:corp:add:corp",
		"repo-user:reviewer:append:repo-user addendum", "repo-user:corp:override:repo-user replacement",
	}
	if !reflect.DeepEqual(trail, want) {
		t.Fatalf("layered assets = %q, want %q", trail, want)
	}
	if got.Assets[0].Source != filepath.ToSlash(filepath.Join(global, "personas/reviewer.md")) {
		t.Fatalf("layer provenance = %+v", got.Assets)
	}
}

func TestLoadLayeredRefusesInvalidComposition(t *testing.T) {
	core := overlay.CoreIndex{Destinations: []string{".agents/agents/reviewer.md", ".lotan/scripts/tool.py"}}
	for _, tt := range []struct {
		name, global, repoUser string
		code                   overlay.ErrorCode
	}{
		{"add shadows an earlier layer", "[skills.corp]\n", "[skills.corp]\n", overlay.Shadowing},
		{"append without target", "", "[skills.corp]\nmode = 'append'\n", overlay.MissingTarget},
		{"override without target", "", "[formulas.corp]\nmode = 'override'\n", overlay.MissingTarget},
		{"script override", "", "[scripts.tool]\nmode = 'override'\n", overlay.InvalidManifest},
		{"formula append", "", "[formulas.corp]\nmode = 'append'\n", overlay.InvalidManifest},
		{"unknown mode", "", "[skills.corp]\nmode = 'replace'\n", overlay.InvalidManifest},
		{"append re-registers persona", "", "[personas.reviewer]\nmode = 'append'\ntier = 'capable'\n", overlay.InvalidManifest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			global, repoUser := t.TempDir(), t.TempDir()
			for root, manifest := range map[string]string{global: tt.global, repoUser: tt.repoUser} {
				if manifest == "" {
					continue
				}
				layerFile(t, root, "overlay.toml", manifest)
				for _, file := range []string{"skills/corp.md", "formulas/corp.formula.toml", "scripts/tool.py", "personas/reviewer.md"} {
					kind, _, _ := strings.Cut(file, "/")
					if strings.Contains(manifest, "["+kind+".") {
						layerFile(t, root, file, "")
					}
				}
			}
			_, err := overlay.LoadLayered(overlay.UserLayers(global, repoUser), core)
			var refusal *overlay.LoadError
			if !errors.As(err, &refusal) || refusal.Code != tt.code {
				t.Fatalf("LoadLayered error = %v, want %s", err, tt.code)
			}
		})
	}
}

func TestLoadLayeredUserLayersComposesAndIgnoresReserved(t *testing.T) {
	userDir := t.TempDir()
	repoDir := filepath.Join(userDir, "repos", "acme", "app")

	for _, dir := range []string{userDir, repoDir} {
		for _, reserved := range []string{
			"config.toml",
			"lifecycle.toml",
			"tiers.toml",
			"agy-tiers.toml",
			"blast-radius.toml",
		} {
			layerFile(t, dir, reserved, "# reserved user-layer config\n")
		}
	}
	layerFile(t, userDir, "repos/other/repo/unrelated.txt", "ignored sibling repo")
	layerFile(t, repoDir, "repos/nested.txt", "ignored nested repos dir")

	layerFile(t, userDir, "overlay.toml", "[skills.corp]\ndescription = 'Corp'\n[personas.reviewer]\nmode = 'append'\nexclude_tools = 'edit, write'\n")
	layerFile(t, userDir, "skills/corp.md", "global corp")
	layerFile(t, userDir, "personas/reviewer.md", "global addendum")

	layerFile(t, repoDir, "overlay.toml", "[skills.corp]\nmode = 'override'\n[personas.reviewer]\nmode = 'append'\n")
	layerFile(t, repoDir, "skills/corp.md", "repo-user replacement")
	layerFile(t, repoDir, "personas/reviewer.md", "repo-user addendum")
	layerFile(t, repoDir, "deploy/adapter.toml", "not interpreted")

	core := overlay.CoreIndex{Destinations: []string{".agents/agents/reviewer.md"}}
	got, err := overlay.LoadLayered(overlay.UserLayers(userDir, repoDir), core)
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasDeploy {
		t.Fatal("HasDeploy = false, want true when repo-user has deploy/")
	}
	var trail []string
	for _, a := range got.Assets {
		body, err := overlay.ReadAsset(a)
		if err != nil {
			t.Fatal(err)
		}
		trail = append(trail, a.Layer.Name+":"+a.Name+":"+a.Mode()+":"+string(body))
	}
	want := []string{
		"global:reviewer:append:global addendum",
		"global:corp:add:global corp",
		"repo-user:reviewer:append:repo-user addendum",
		"repo-user:corp:override:repo-user replacement",
	}
	if !reflect.DeepEqual(trail, want) {
		t.Fatalf("user-layered assets = %q, want %q", trail, want)
	}
	if got.Assets[0].Source != filepath.ToSlash(filepath.Join(userDir, "personas/reviewer.md")) ||
		got.Assets[2].Source != filepath.ToSlash(filepath.Join(repoDir, "personas/reviewer.md")) {
		t.Fatalf("unexpected source paths: %+v", got.Assets)
	}
}

// A user layer's manifest is a private home file: one readable by others, or hard-linked, is
// refused before it is decoded. The committed repository manifest is not held to it.
func TestLoadLayeredUserLayersRefusesANonPrivateManifest(t *testing.T) {
	body := "[skills.corp]\ndescription = 'Corp'\n"
	for name, arrange := range map[string]func(t *testing.T, manifest string){
		"readable by others": func(t *testing.T, manifest string) {
			if err := os.Chmod(manifest, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"hard-linked": func(t *testing.T, manifest string) {
			if err := os.Link(manifest, filepath.Join(t.TempDir(), "alias.toml")); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			userDir := t.TempDir()
			layerFile(t, userDir, "overlay.toml", body)
			layerFile(t, userDir, "skills/corp.md", "corp")
			arrange(t, filepath.Join(userDir, "overlay.toml"))

			_, err := overlay.LoadLayered(overlay.UserLayers(userDir, ""), overlay.CoreIndex{})
			var refusal *overlay.LoadError
			wantPath := filepath.ToSlash(filepath.Join(userDir, "overlay.toml"))
			if !errors.As(err, &refusal) || refusal.Code != overlay.InvalidPath || refusal.Path != wantPath {
				t.Fatalf("LoadLayered error = %v, want %s for %q", err, overlay.InvalidPath, wantPath)
			}
		})
	}

	repo := t.TempDir()
	layerFile(t, repo, ".agents/overlay/overlay.toml", body)
	layerFile(t, repo, ".agents/overlay/skills/corp.md", "corp")
	if err := os.Chmod(filepath.Join(repo, ".agents/overlay/overlay.toml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := overlay.Load(repo, overlay.CoreIndex{}); err != nil {
		t.Fatalf("committed manifest refused: %v", err)
	}
}

func TestLoadLayeredUserLayersRefusesGlobalDeploy(t *testing.T) {
	userDir := t.TempDir()
	layerFile(t, userDir, "deploy/adapter.toml", "forbidden in global")

	got, err := overlay.LoadLayered(overlay.UserLayers(userDir, ""), overlay.CoreIndex{})
	var refusal *overlay.LoadError
	wantPath := filepath.ToSlash(filepath.Join(userDir, "deploy"))
	if !errors.As(err, &refusal) || refusal.Code != overlay.InvalidPath || refusal.Path != wantPath {
		t.Fatalf("LoadLayered error = %v, want %s for %q", err, overlay.InvalidPath, wantPath)
	}
	if got.HasDeploy || len(got.Assets) != 0 {
		t.Fatalf("refusal returned partial overlay: %+v", got)
	}
}

func TestLoadLayeredUserLayersRefusesSymlinkedRoot(t *testing.T) {
	for _, tt := range []struct {
		name  string
		build func(link string) []overlay.LayerSpec
	}{
		{"global", func(link string) []overlay.LayerSpec { return overlay.UserLayers(link, "") }},
		{"repo-user", func(link string) []overlay.LayerSpec { return overlay.UserLayers("", link) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent, target := t.TempDir(), t.TempDir()
			link := filepath.Join(parent, "overlay-link")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			_, err := overlay.LoadLayered(tt.build(link), overlay.CoreIndex{})
			var refusal *overlay.LoadError
			wantPath := filepath.ToSlash(link)
			if !errors.As(err, &refusal) || refusal.Code != overlay.InvalidPath || refusal.Path != wantPath || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("LoadLayered error = %v, want %s for %q mentioning symlink", err, overlay.InvalidPath, wantPath)
			}
		})
	}
}
