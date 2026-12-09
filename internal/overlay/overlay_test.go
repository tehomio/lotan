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
		{Kind: overlay.Script, Name: "guide", Source: "scripts/guide.py", Destination: ".shachar/scripts/guide.py", Metadata: overlay.Metadata{Description: "Guide helper"}},
		{Kind: overlay.Skill, Name: "guide", Source: "skills/guide.md", Destination: ".agents/skills/guide/SKILL.md", Metadata: overlay.Metadata{Description: "Guide"}},
		{Kind: overlay.Workflow, Name: "review", Source: "workflows/review.md", Destination: ".agents/skills/review/SKILL.md", Metadata: overlay.Metadata{Description: "Review"}},
	}
	for i, asset := range want {
		assetFile(t, repo, asset.Source, "opaque asset content")
		want[i].Source = overlay.RootPath + "/" + asset.Source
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
		{"core script", "scripts", "scripts/extra.py", ".shachar/scripts/extra.py"},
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

func TestHasOverlaySourceMarker(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"# shachar-overlay-source: .agents/overlay/formulas/extra.formula.toml\nformula = 'extra'", true},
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
