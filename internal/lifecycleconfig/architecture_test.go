package lifecycleconfig

import (
	"reflect"
	"strings"
	"testing"
)

const sharedMiro = `[architecture.miro]
enabled = true
mode = "shared-board"
board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"
section = "lotan"
`

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle architecture documentation table
func TestResolveArchitectureLayerPrecedence(t *testing.T) {
	opts := layeredFixture(t,
		"[architecture]\nguidance = \"global guidance\"\n",
		"[architecture]\npath = \"docs/ARCH.md\"\nguidance = \"repo guidance\"\n"+sharedMiro,
		"[architecture]\nguidance = \"\"\n[architecture.miro]\nenabled = false\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}

	url := "https://miro.com/app/board/uXjVEDAiQ5U=/"
	want := Architecture{
		Path:     Point[string]{"docs/ARCH.md", Repo},
		Guidance: Point[*string]{nil, HomeLocal},
		Miro: Miro{
			Enabled:  Point[bool]{false, HomeLocal},
			Mode:     Point[*string]{strPtr("shared-board"), Repo},
			BoardURL: Point[*string]{&url, Repo},
			Section:  Point[*string]{strPtr("lotan"), Repo},
		},
	}
	if !reflect.DeepEqual(got.Architecture, want) {
		t.Fatalf("architecture = %+v, want %+v", got.Architecture, want)
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle architecture documentation table
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle architecture Miro board table
func TestResolveArchitectureRefusals(t *testing.T) {
	const board = "board_url = \"https://miro.com/app/board/x/\"\n"
	for _, tc := range []struct{ name, repo, want string }{
		{"absolute path", "[architecture]\npath = \"/ARCHITECTURE.md\"\n", "architecture.path"},
		{"backslash path", "[architecture]\npath = 'docs\\ARCH.md'\n", "architecture.path"},
		{"traversal path", "[architecture]\npath = \"docs/../../ARCH.md\"\n", "architecture.path"},
		{"control character in path", "[architecture]\npath = \"A\\u0000.md\"\n", "architecture.path"},
		{"control character in guidance", "[architecture]\nguidance = \"a\\u0007b\"\n", "architecture.guidance"},
		{"unknown key", "[architecture]\nbogus = 1\n", "bogus"},
		{"unknown miro key", "[architecture.miro]\nbogus = 1\n", "bogus"},
		{"bad mode", "[architecture.miro]\nmode = \"solo\"\n", "architecture.miro.mode"},
		{"http board", "[architecture.miro]\nboard_url = \"http://miro.com/app/board/x/\"\n", "architecture.miro.board_url"},
		{"hostless board", "[architecture.miro]\nboard_url = \"https:///x\"\n", "architecture.miro.board_url"},
		{"userinfo board", "[architecture.miro]\nboard_url = \"https://user:pw@miro.com/x\"\n", "architecture.miro.board_url"},
		{"enabled without mode", "[architecture.miro]\nenabled = true\n" + board, "architecture.miro.mode"},
		{"enabled without board", "[architecture.miro]\nenabled = true\nmode = \"per-repo\"\n", "architecture.miro.board_url"},
		{"shared without section", "[architecture.miro]\nenabled = true\nmode = \"shared-board\"\n" + board, "architecture.miro.section"},
		{"per-repo with section", "[architecture.miro]\nenabled = true\nmode = \"per-repo\"\nsection = \"lotan\"\n" + board, "architecture.miro.section"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildFixture(t, "", ".agents/lifecycle.toml", tc.repo)
			if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve() error = %v, want refusal naming %q", err, tc.want)
			}
		})
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle architecture Miro board table
func TestResolveArchitecturePerRepoModeAccepted(t *testing.T) {
	root := buildFixture(t, "", ".agents/lifecycle.toml",
		"[architecture.miro]\nenabled = true\nmode = \"per-repo\"\nboard_url = \"https://miro.com/app/board/x/\"\n")
	got, err := Resolve(root, nil)
	if err != nil || !got.Architecture.Miro.Enabled.Value || got.Architecture.Miro.Section.Value != nil {
		t.Fatalf("Resolve() = %+v, %v; want enabled per-repo without a section", got.Architecture, err)
	}
}
