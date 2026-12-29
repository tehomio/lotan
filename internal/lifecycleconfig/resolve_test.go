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

// defaultArchitecture is the architecture policy when no layer declares [architecture].
func defaultArchitecture() Architecture {
	return Architecture{
		Path:     Point[string]{"ARCHITECTURE.md", Core},
		Guidance: Point[*string]{nil, Core},
		Miro: Miro{
			Enabled:  Point[bool]{false, Core},
			Mode:     Point[*string]{nil, Core},
			BoardURL: Point[*string]{nil, Core},
			Section:  Point[*string]{nil, Core},
		},
	}
}

// defaultUX is the inactive UX policy when no layer declares [ux].
func defaultUX() UX {
	return UX{
		Surface:        Point[*string]{nil, Core},
		Paths:          Point[[]string]{[]string{}, Core},
		Guidance:       Point[*string]{nil, Core},
		PreviewCommand: Point[*string]{nil, Core},
		PreviewURL:     Point[*string]{nil, Core},
		VerifyCommand:  Point[*string]{nil, Core},
		ScreenshotDir:  Point[*string]{nil, Core},
	}
}

// defaultQA is the inactive QA contract when no layer declares [qa].
func defaultQA() QA {
	return QA{
		Enabled:        Point[bool]{false, Core},
		Paths:          Point[[]string]{[]string{}, Core},
		SetupCommand:   Point[*string]{nil, Core},
		ProbeCommand:   Point[*string]{nil, Core},
		PreviewURL:     Point[*string]{nil, Core},
		MaxProbes:      Point[int]{6, Core},
		TimeoutSeconds: Point[int]{300, Core},
		Guidance:       Point[*string]{nil, Core},
	}
}

func emptyHooks() Hooks { return Hooks{[]Hook{}, []Hook{}, []Hook{}, []Hook{}} }

// defaultRelease is the release policy when no layer declares [release].
func defaultRelease() Release {
	return Release{
		Choice:         Choice{Point[string]{"none", Core}, []string{"none", "release-please", "workflow", "command"}},
		ReleasePRMerge: Point[string]{"auto", Core},
		WorkflowName:   Point[string]{"", Core},
		Workflows:      Point[[]string]{nil, Core},
		Command:        Point[*string]{nil, Core},
		TimeoutMinutes: Point[int]{45, Core},
		Pipeline:       resolveReleasePipeline(nil),
	}
}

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
		Release:      defaultRelease(),
		Architecture: defaultArchitecture(),
		Acceptance:   defaultAcceptance(),
		SpecTests:    defaultSpecTests(),
		UX:           defaultUX(),
		DevOps:       defaultDevOps(),
		QA:           defaultQA(),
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
		// Committed deploy_adapter and .agents/overlay/ are ignored.
		DeployAdapter: Point[*string]{Value: nil, Source: Core},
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
		},
		Release:      defaultRelease(),
		Architecture: defaultArchitecture(),
		Acceptance:   defaultAcceptance(),
		SpecTests:    defaultSpecTests(),
		UX:           defaultUX(),
		DevOps:       defaultDevOps(),
		QA:           defaultQA(),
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
		Release:       defaultRelease(),
		Architecture:  defaultArchitecture(),
		Acceptance:    defaultAcceptance(),
		SpecTests:     defaultSpecTests(),
		UX:            defaultUX(),
		DevOps:        defaultDevOps(),
		QA:            defaultQA(),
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
			file:    ".lotan/adapters/lifecycle.toml",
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
		{name: "missing required core point", file: ".lotan/adapters/lifecycle.toml", refusal: "missing handoff"},
		{name: "effective default must be allowed", file: ".agents/lifecycle.toml", input: "[handoff]\nallowed = ['branch']", refusal: "must contain the effective default"},
		{name: "owners must register via manifest", file: ".agents/lifecycle.toml", input: "package_owners = []", refusal: "must register in"},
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

func TestResolveUserOverlayOwnerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, refusal string
	}{
		{name: "invalid manifest flag", manifest: "[personas.owner]\npackage_owner = 'true'", refusal: "package_owner flag"},
		{name: "owner clashes with core", manifest: "[personas.core-owner]\npackage_owner = true", refusal: "core owner clash"},
		{name: "owner needs a tier", manifest: "[personas.owner]\npackage_owner = true\ntier = '  '", refusal: "requires a tier"},
		{name: "owner needs at least one prefix", manifest: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = []", refusal: "relative owns prefixes"},
		{name: "owner cannot traverse outside repo", manifest: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = ['scope/../']", refusal: "relative owns prefixes"},
		{name: "owner cannot name a drive-relative prefix", manifest: "[personas.owner]\npackage_owner = true\ntier = 'domain'\nowns = ['C:scope']", refusal: "relative owns prefixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := layeredFixture(t, "", "", "")
			writeTestFile(t, filepath.Join(opts.RepoHomeDir, "overlay.toml"), tc.manifest)
			_, err := ResolveLayered(opts)
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("ResolveLayered() error = %v, want refusal containing %q", err, tc.refusal)
			}
		})
	}
}

func releaseFixture(t *testing.T, repo string) string {
	t.Helper()
	return buildFixture(t, "", ".agents/lifecycle.toml", repo)
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle release confirmation table
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Per-epic release label narrowing
func TestResolveReleasePolicy(t *testing.T) {
	const releasePlease = "[release]\nmode = 'release-please'\ntimeout_minutes = 10\n"
	for _, tc := range []struct {
		name, repo string
		labels     []string
		mode       string
		modeSource Source
		merge      string
		mergeSrc   Source
		workflow   string
		timeout    int // 0 skips the timeout assertion
		timeoutSrc Source
	}{
		{name: "repo merge policy keeps the core mode", repo: "[release]\nrelease_pr_merge = 'human'\n", mode: "none", modeSource: Core, merge: "human", mergeSrc: Repo},
		{
			name: "repo release-please defaults the workflow name", repo: releasePlease,
			mode: "release-please", modeSource: Repo, merge: "auto", mergeSrc: Core, workflow: "release-please", timeout: 10, timeoutSrc: Repo,
		},
		{
			name: "merge policy label keeps the repo mode", repo: releasePlease, labels: []string{"release:human"},
			mode: "release-please", modeSource: Repo, merge: "human", mergeSrc: Label, workflow: "release-please", timeout: 10, timeoutSrc: Repo,
		},
		{
			name: "mode and merge labels combine", repo: "[release]\nmode = 'release-please'\n", labels: []string{"release:none", "release:human", "release:none"},
			mode: "none", modeSource: Label, merge: "human", mergeSrc: Label,
		},
		{
			name: "workflow mode with workflows", repo: "[release]\nmode = 'workflow'\nworkflows = ['publish']\n",
			mode: "workflow", modeSource: Repo, merge: "auto", mergeSrc: Core,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := releaseFixture(t, tc.repo)
			for name, resolve := range map[string]func() (Release, error){
				"Resolve":        func() (Release, error) { e, err := Resolve(root, tc.labels); return e.Release, err },
				"ResolveRelease": func() (Release, error) { return ResolveRelease(root, tc.labels) },
			} {
				got, err := resolve()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if got.Value != tc.mode || got.Source != tc.modeSource || got.ReleasePRMerge.Value != tc.merge ||
					got.ReleasePRMerge.Source != tc.mergeSrc || got.WorkflowName.Value != tc.workflow {
					t.Fatalf("%s: release = %+v", name, got)
				}
				if tc.timeout != 0 && (got.TimeoutMinutes.Value != tc.timeout || got.TimeoutMinutes.Source != tc.timeoutSrc) {
					t.Fatalf("%s: timeout = %+v, want %d from %v", name, got.TimeoutMinutes, tc.timeout, tc.timeoutSrc)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle release confirmation table
// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Per-epic release label narrowing
func TestResolveReleaseRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		labels     []string
		refusal    string
	}{
		{name: "invalid mode", repo: "[release]\nmode = 'ship-it'\n", refusal: "release.mode"},
		{name: "invalid merge policy", repo: "[release]\nrelease_pr_merge = 'maybe'\n", refusal: "release.release_pr_merge"},
		{name: "empty allowed", repo: "[release]\nallowed = []\n", refusal: "release.allowed"},
		{name: "allowed omits the effective mode", repo: "[release]\nmode = 'release-please'\nallowed = ['none']\n", refusal: "release.allowed must contain"},
		{name: "workflow mode needs workflows", repo: "[release]\nmode = 'workflow'\n", refusal: "release.workflows"},
		{name: "empty workflows", repo: "[release]\nworkflows = []\n", refusal: "release.workflows"},
		{name: "timeout below range", repo: "[release]\ntimeout_minutes = 0\n", refusal: "release.timeout_minutes"},
		{name: "timeout above range", repo: "[release]\ntimeout_minutes = 241\n", refusal: "release.timeout_minutes"},
		{name: "disallowed mode label", repo: "[release]\nmode = 'release-please'\nallowed = ['release-please']\n", labels: []string{"release:none"}, refusal: `release label "none" is not allowed`},
		{name: "mode label needs its fields", labels: []string{"release:workflow"}, refusal: "release.workflows"},
		{name: "unknown release label", labels: []string{"release:bogus"}, refusal: `release label "bogus"`},
		{name: "conflicting mode labels", labels: []string{"release:none", "release:workflow"}, refusal: "conflicting release labels"},
		{name: "conflicting merge labels", labels: []string{"release:auto", "release:human"}, refusal: "conflicting release labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := releaseFixture(t, tc.repo)
			if _, err := Resolve(root, tc.labels); err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("Resolve() error = %v, want refusal containing %q", err, tc.refusal)
			}
			if _, err := ResolveRelease(root, tc.labels); err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("ResolveRelease() error = %v, want refusal containing %q", err, tc.refusal)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Lifecycle release confirmation table
func TestResolveReleaseWithoutCoreFallsBackToDefaults(t *testing.T) {
	root := t.TempDir()
	got, err := ResolveRelease(root, []string{"release:human"})
	if err != nil || got.Value != "none" || got.ReleasePRMerge.Value != "human" || got.TimeoutMinutes.Value != 45 {
		t.Fatalf("ResolveRelease() = %+v, %v; want safe defaults with the label applied", got, err)
	}
	if _, err := ResolveRelease(root, []string{"release:none", "release:workflow"}); err == nil {
		t.Fatal("labels must still be validated without the core file")
	}
	writeFixture(t, root, ".agents/lifecycle.toml", "[release]\nmode = 'release-please'\n")
	if got, err := ResolveRelease(root, nil); err != nil || got.Value != "release-please" || got.Source != Repo {
		t.Fatalf("ResolveRelease() = %+v, %v; want the repo layer", got, err)
	}
	writeFixture(t, root, ".agents/lifecycle.toml", "[release]\ntimeout_minutes = 0\n")
	if _, err := ResolveRelease(root, nil); err == nil || !strings.Contains(err.Error(), "release.timeout_minutes") {
		t.Fatalf("a malformed repo layer must fail closed, got %v", err)
	}
}

func TestResolveRequiresMaterializedCore(t *testing.T) {
	if _, err := Resolve(t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), ".lotan/adapters/lifecycle.toml") {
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
