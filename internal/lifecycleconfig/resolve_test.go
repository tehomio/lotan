package lifecycleconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

func defaultReview() Review {
	return Review{
		Stance:        Point[string]{"pragmatic", Core},
		Rounds:        Point[int]{1, Core},
		ExtraPersonas: Point[[]string]{[]string{}, Core},
	}
}

func emptyHooks() Hooks { return Hooks{[]Hook{}, []Hook{}, []Hook{}, []Hook{}} }

func TestResolveValidConfigurations(t *testing.T) {
	coreExpected := Effective{
		QualityGates: Point[map[string]string]{
			Value:  map[string]string{"test": "core-check test", "lint": "core-check lint", "format": "core-check format"},
			Source: Core,
		},
		Prepare: Point[*string]{Value: nil, Source: Core},
		TerminalGate: TerminalGate{
			Choice: Choice{
				Point:   Point[string]{Value: "merged-pr", Source: Core},
				Allowed: []string{"commit", "draft-pr", "ready-pr", "merged-pr"},
			},
			ReadyForReview: map[string]any{
				"required_checks": "all",
				"reviewers":       []string{"reviewer"},
			},
		},
		Handoff: Choice{
			Point:   Point[string]{Value: "planning-pr", Source: Core},
			Allowed: []string{"planning-pr", "branch", "local-copy"},
		},
		DeployAdapter: Point[*string]{Value: nil, Source: Core},
		SecurityTrigger: Point[map[string][]string]{
			Value: map[string][]string{
				"tokens":           {"guard"},
				"prefixes":         {"private/"},
				"suffixes":         {".policy"},
				"basenames":        {},
				"live_apply_roots": {},
			},
			Source: Core,
		},
		Review: defaultReview(),
		Hooks:  emptyHooks(),
		PackageOwners: []Owner{
			{Persona: "core-owner", EngineerTier: "mid", Paths: []string{}, Source: Core},
		},
	}

	overlayExpected := Effective{
		QualityGates: Point[map[string]string]{
			Value:  map[string]string{"test": "repo-check test", "lint": "core-check lint", "format": "core-check format"},
			Source: Repo,
		},
		Prepare: Point[*string]{Value: strPtr("generate-local-assets"), Source: Repo},
		TerminalGate: TerminalGate{
			Choice: Choice{
				Point:   Point[string]{Value: "merged-pr", Source: Repo},
				Allowed: []string{"ready-pr", "merged-pr"},
			},
			ReadyForReview: map[string]any{
				"required_checks": []string{"verify"},
				"reviewers":       []string{"reviewer"},
				"teams":           []string{},
				"predicate":       "check-ready",
			},
		},
		Handoff: Choice{
			Point:   Point[string]{Value: "branch", Source: Repo},
			Allowed: []string{"branch", "local-copy"},
		},
		DeployAdapter: Point[*string]{Value: strPtr(".agents/overlay/deploy"), Source: Repo},
		SecurityTrigger: Point[map[string][]string]{
			Value: map[string][]string{
				"tokens":           {"guard", "repo-guard"},
				"prefixes":         {"private/"},
				"suffixes":         {".policy"},
				"basenames":        {"policy"},
				"live_apply_roots": {"live/"},
			},
			Source: Repo,
		},
		Review: defaultReview(),
		Hooks:  emptyHooks(),
		PackageOwners: []Owner{
			{Persona: "core-owner", EngineerTier: "mid", Paths: []string{}, Source: Core},
			{Persona: "z-owner", EngineerTier: "none", Paths: []string{"live/", "files with spaces/"}, Source: Repo},
			{Persona: "a-owner", EngineerTier: "none", Paths: []string{"policy/"}, Source: Repo},
		},
	}

	labeledExpected := overlayExpected
	labeledExpected.TerminalGate.Point = Point[string]{Value: "ready-pr", Source: Label}
	labeledExpected.Handoff.Point = Point[string]{Value: "local-copy", Source: Label}

	clearPrepareExpected := Effective{
		QualityGates: Point[map[string]string]{
			Value:  map[string]string{"test": "test-fixture", "lint": "lint-fixture", "format": "format-fixture"},
			Source: Core,
		},
		Prepare: Point[*string]{Value: nil, Source: Repo},
		TerminalGate: TerminalGate{
			Choice: Choice{
				Point:   Point[string]{Value: "commit", Source: Core},
				Allowed: []string{"commit", "draft-pr", "ready-pr", "merged-pr"},
			},
			ReadyForReview: map[string]any{},
		},
		Handoff: Choice{
			Point:   Point[string]{Value: "branch", Source: Core},
			Allowed: []string{"planning-pr", "branch", "local-copy"},
		},
		DeployAdapter: Point[*string]{Value: nil, Source: Core},
		SecurityTrigger: Point[map[string][]string]{
			Value: map[string][]string{
				"tokens":           {},
				"prefixes":         {},
				"suffixes":         {},
				"basenames":        {},
				"live_apply_roots": {},
			},
			Source: Core,
		},
		Review:        defaultReview(),
		Hooks:         emptyHooks(),
		PackageOwners: []Owner{},
	}

	emptyTablesExpected := coreExpected
	emptyTablesExpected.SecurityTrigger = Point[map[string][]string]{
		Value:  coreExpected.SecurityTrigger.Value,
		Source: Repo,
	}

	for _, tc := range []struct {
		name, fixture string
		labels        []string
		file, input   string
		want          Effective
	}{
		{name: "materialized core with optional points unset", want: coreExpected},
		{name: "repo overrides and additions", fixture: "overlay", want: overlayExpected},
		{
			name:    "labels narrow repo choices",
			fixture: "overlay",
			labels:  []string{"other:ignored", "gate:ready-pr", "gate:ready-pr", "handoff:local-copy"},
			want:    labeledExpected,
		},
		{
			name:    "empty prepare clears core",
			fixture: "clear-prepare",
			file:    ".shachar/adapters/lifecycle.toml",
			input: `
prepare = "core-generate"
package_owners = []
[quality_gates]
test = "test-fixture"
lint = "lint-fixture"
format = "format-fixture"
[terminal_gate]
default = "commit"
[handoff]
default = "branch"
[security_trigger]
`,
			want: clearPrepareExpected,
		},
		{
			name:  "empty tables",
			file:  ".agents/lifecycle.toml",
			input: "[quality_gates]\n[terminal_gate]\n[security_trigger]\n",
			want:  emptyTablesExpected,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildFixture(t, tc.fixture, tc.file, tc.input)
			got, err := Resolve(root, tc.labels)
			if err != nil {
				t.Fatalf("Resolve() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Resolve() mismatch:\ngot:  %#v\nwant: %#v", got, tc.want)
			}
		})
	}
}

func TestResolveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, fixture string
		labels        []string
		file, input   string
		refusal       string
	}{
		{name: "gate label excluded by repo", fixture: "overlay", labels: []string{"gate:commit"}, refusal: "terminal_gate label"},
		{name: "conflicting labels", labels: []string{"handoff:branch", "handoff:local-copy"}, refusal: "conflicting handoff labels"},
		{name: "unknown case variant", file: ".agents/lifecycle.toml", input: "[quality_gates]\nTest = 'check'", refusal: "unknown key"},
		{name: "wrong value shape", file: ".agents/lifecycle.toml", input: "[terminal_gate.ready_for_review]\nrequired_checks = true", refusal: "required_checks"},
		{name: "malformed TOML", file: ".agents/lifecycle.toml", input: "[handoff", refusal: "invalid TOML"},
		{name: "missing required core point", file: ".shachar/adapters/lifecycle.toml", refusal: "missing handoff"},
		{name: "effective default must be allowed", file: ".agents/lifecycle.toml", input: "[handoff]\nallowed = ['branch']", refusal: "must contain the effective default"},
		{name: "deploy adapter must be present", file: ".agents/lifecycle.toml", input: "deploy_adapter = '.agents/overlay/deploy'", refusal: "is not a directory"},
		{name: "owners must register via manifest", file: ".agents/lifecycle.toml", input: "package_owners = []", refusal: "must register in"},
		{name: "invalid manifest flag", file: ".agents/overlay/overlay.toml", input: "[personas.owner]\npackage_owner = 'true'", refusal: "package_owner flag"},
		{name: "owner clashes with core", file: ".agents/overlay/overlay.toml", input: "[personas.core-owner]\npackage_owner = true", refusal: "core owner clash"},
		{name: "owner needs a tier", file: ".agents/overlay/overlay.toml", input: "[personas.owner]\npackage_owner = true\ntier = '  '", refusal: "requires a tier"},
		{name: "owner needs at least one prefix", file: ".agents/overlay/overlay.toml", input: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = []", refusal: "relative owns prefixes"},
		{name: "owner cannot traverse outside repo", file: ".agents/overlay/overlay.toml", input: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = ['scope/../']", refusal: "relative owns prefixes"},
		{name: "owner cannot name a drive-relative prefix", file: ".agents/overlay/overlay.toml", input: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = ['C:scope']", refusal: "relative owns prefixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildFixture(t, tc.fixture, tc.file, tc.input)
			_, err := Resolve(root, tc.labels)
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("Resolve() error = %v, want refusal containing %q", err, tc.refusal)
			}
		})
	}
}

func TestResolveRequiresMaterializedCore(t *testing.T) {
	if _, err := Resolve(t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), ".shachar/adapters/lifecycle.toml") {
		t.Fatalf("expected refusal naming the missing materialized declaration, got %v", err)
	}
}

func buildFixture(t *testing.T, fixture, file, input string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS("testdata/core")); err != nil {
		t.Fatal(err)
	}
	if fixture != "" {
		if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", fixture))); err != nil {
			t.Fatal(err)
		}
	}
	if file != "" {
		writeFixture(t, root, file, input)
	}
	return root
}

func writeFixture(t *testing.T, root, path, data string) {
	t.Helper()
	file := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}
