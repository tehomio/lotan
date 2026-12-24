package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

const floorLadder = `default_provider = "anthropic"
[tiers.frontier.anthropic]
model = "opus-max"
effort = "max"
[tiers.frontier.ultra]
model = "neon"
effort = "xhigh"
[tiers.capable.anthropic]
model = "opus"
effort = "high"
[tiers.capable.ultra]
model = "neon"
effort = "high"
[tiers.balanced.anthropic]
model = "sonnet"
effort = "high"
[tiers.balanced.ultra]
model = "neon"
effort = "medium"
[tiers.efficient.anthropic]
model = "haiku"
effort = "low"
[tiers.efficient.ultra]
model = "hydrogen"
effort = "low"
`

const floorAgy = `default_family = "gemini"
[tiers.frontier.gemini]
model = "neon-xhigh"
effort = "xhigh"
[tiers.capable.gemini]
model = "neon-high"
effort = "high"
[tiers.balanced.gemini]
model = "neon-medium"
effort = "medium"
[tiers.efficient.gemini]
model = "hydrogen-low"
effort = "low"
`

func floorRoot(t *testing.T, target, persona, agyOverride string) *tiers.Ladder {
	t.Helper()
	if target == "" {
		target = "video-producer"
	}
	root := t.TempDir()
	files := map[string]string{
		ConfigPath:                          "[persona.pi." + target + "]\nmodel = \"x\"\n[persona.pi.other]\nmodel = \"x\"\n",
		tiers.DefaultPath:                   floorLadder + "[personas.other]\ntier = \"efficient\"\n" + persona,
		tiers.AgyDefaultPath:                floorAgy,
		".agents/agy-tiers.toml":            agyOverride,
		".lotan/personas/other.md":          "x",
		".lotan/personas/" + target + ".md": "x",
	}
	for rel, c := range files {
		if c == "" {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := tiers.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Video-producer persona enforces a minimum capable tier floor
// @spec-ref: openspec/specs/lotan/tiers/spec.md#review-appsec capable tier binding and minimum tier floor
func TestValidatePersonaFloors(t *testing.T) {
	for _, tc := range []struct {
		name, target, persona, agy string
		want                       []string // substrings of the refusal; none means accepted
	}{
		{name: "capable", persona: "[personas.video-producer]\ntier = \"capable\"\n"},
		{name: "frontier", persona: "[personas.video-producer]\ntier = \"frontier\"\n"},
		{name: "balanced", persona: "[personas.video-producer]\ntier = \"balanced\"\n",
			want: []string{"video-producer", `"balanced"`, `minimum tier "capable"`}},
		{name: "efficient", persona: "[personas.video-producer]\ntier = \"efficient\"\n",
			want: []string{"video-producer", `"efficient"`}},
		{name: "distinct lower model at any effort",
			persona: "[personas.video-producer]\ntier = \"capable\"\n[personas.video-producer.providers.anthropic]\nmodel = \"sonnet\"\neffort = \"max\"\n",
			want:    []string{"video-producer", `"anthropic"`, `"balanced"`}},
		{name: "shared model collapses onto balanced",
			persona: "[personas.video-producer]\ntier = \"capable\"\neffort = \"medium\"\n",
			want:    []string{"video-producer", `"ultra"`, `"balanced"`}},
		{name: "shared model at a distinct effort",
			persona: "[personas.video-producer]\ntier = \"capable\"\neffort = \"high\"\n"},
		{name: "agy family collapse",
			persona: "[personas.video-producer]\ntier = \"capable\"\n",
			agy:     "[personas.video-producer.gemini]\nmodel = \"neon-medium\"\neffort = \"medium\"\n",
			want:    []string{"video-producer", `agy family "gemini"`, `"balanced"`}},
		{name: "agy capable binding", persona: "[personas.video-producer]\ntier = \"capable\"\n",
			agy: "[personas.video-producer.gemini]\nmodel = \"neon-high\"\neffort = \"high\"\n"},
		{name: "review-appsec capable", target: "review-appsec", persona: "[personas.review-appsec]\ntier = \"capable\"\n"},
		{name: "review-appsec balanced refused", target: "review-appsec", persona: "[personas.review-appsec]\ntier = \"balanced\"\n",
			want: []string{"review-appsec", `"balanced"`, `minimum tier "capable"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePersonaFloors(floorRoot(t, tc.target, tc.persona, tc.agy))
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("ValidatePersonaFloors = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ValidatePersonaFloors = nil; want a refusal")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Video-producer persona enforces a minimum capable tier floor
func TestValidatePersonaFloorsIgnoresAbsentPersona(t *testing.T) {
	l, err := tiers.Parse([]byte("[persona.pi.other]\nmodel = \"x\"\n"),
		[]byte(floorLadder+"[personas.other]\ntier = \"efficient\"\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePersonaFloors(l); err != nil {
		t.Fatalf("ValidatePersonaFloors = %v; want nil without video-producer", err)
	}
}

func TestValidatePersonaFloorsQABreaker(t *testing.T) {
	root := t.TempDir()
	for rel, c := range map[string]string{
		ConfigPath:                      "[persona.pi.qa-breaker]\nmodel = \"x\"\n",
		tiers.DefaultPath:               floorLadder + "[personas.qa-breaker]\ntier = \"balanced\"\n",
		tiers.AgyDefaultPath:            floorAgy,
		".lotan/personas/qa-breaker.md": "x",
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := tiers.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePersonaFloors(l); err == nil || !strings.Contains(err.Error(), "qa-breaker") || !strings.Contains(err.Error(), `minimum tier "capable"`) {
		t.Fatalf("ValidatePersonaFloors = %v; want qa-breaker capable floor refusal", err)
	}
}
