package install

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/testutil"
)

// The user scope carries the payload, the agy supervisor wrappers, the
// inlined persona agents and the user render, every core reference absolute
// under the user core root, and its formulas land in FormulasDir.
// @spec-ref: openspec/specs/lotan/payload/spec.md#The payload and user renders carry the `context-*` suite and `frontier-research-update`
// @spec-ref: openspec/specs/lotan/payload/spec.md#The payload carries the default tier ladder
// @spec-ref: openspec/specs/lotan/cli/spec.md#User-scope installs publish inlined `agy` and Pi persona agents with absolute references
func TestExpectedEntriesUserScopeIsAbsoluteAndRendered(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	const core = "/home/.lotan/user-assets"
	userTarget := Target{
		Scope:        ScopeUser,
		Root:         core,
		Harness:      HarnessDirs{Home: "/home", Pi: "/home/.pi/agent", Gemini: "/home/.gemini/config"},
		FormulasDir:  "/home/.beads/formulas",
		UserLayerDir: filepath.Join(t.TempDir(), "overlay"),
	}
	user, err := ExpectedEntries(userTarget)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, e := range user {
		got[e.Path] = e.Content
	}
	for _, e := range base {
		if _, ok := got[e.Path]; !ok {
			t.Fatalf("user scope lacks payload entry %s", e.Path)
		}
	}
	for path, want := range map[string]string{
		".lotan/workflows/lotan-build.md":                                      core + "/.lotan/",
		".beads/formulas/lotan-build.formula.toml":                             core + "/.lotan/scripts/report_position.py",
		".lotan/harness/pi/agents/lotan/build-orchestrator.md":                 core + "/.lotan/",
		".lotan/harness/gemini/plugins/lotan/skills/lotan-supervisor/SKILL.md": "`" + core + "/.lotan/skills/lotan-supervisor.md`",
		RenderedPrefix + ".agents/skills/lotan-build/SKILL.md":                 core + "/.lotan/workflows/lotan-build.md",
	} {
		if !bytes.Contains(got[path], []byte(want)) {
			t.Errorf("%s does not name %q:\n%.400s", path, want, got[path])
		}
	}
	for _, name := range adapters.UserScopeSkills {
		w := got[RenderedPrefix+".agents/skills/"+name+"/SKILL.md"]
		if !bytes.Contains(w, []byte(adapters.GeneratedMarker)) || !bytes.Contains(w, []byte(core+"/.lotan/skills/"+name+".md")) {
			t.Errorf("user render lacks the absolute %s wrapper:\n%s", name, w)
		}
	}
	for path := range got {
		if strings.HasPrefix(path, ".lotan/pi-resources/") {
			t.Errorf("user scope still carries the private wrapper %s", path)
		}
	}
	if dst := userTarget.Path(".beads/formulas/lotan-build.formula.toml"); dst != "/home/.beads/formulas/lotan-build.formula.toml" {
		t.Errorf("formula placed at %s, want FormulasDir", dst)
	}
	if dst := userTarget.Path(RenderedPrefix + ".agents/skills/lotan-build/SKILL.md"); dst != core+"/rendered/.agents/skills/lotan-build/SKILL.md" {
		t.Errorf("rendered wrapper placed at %s, want the user rendered root", dst)
	}
	repo, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range repo {
		if strings.HasPrefix(e.Path, ".lotan/harness/") || strings.HasPrefix(e.Path, RenderedPrefix) {
			t.Fatalf("repo scope carries the user-scope entry %s", e.Path)
		}
	}
}

// The session handoff skill renders like every core skill: a passively
// advertised wrapper without the lint-first preamble in the source checkout
// and the user render, plus the user-scope agy plugin wrapper.
// @spec-ref: openspec/specs/lotan/payload/spec.md#Core `lotan-session-handoff` skill in the payload and every render
func TestExpectedEntriesRenderSessionHandoffInEveryScope(t *testing.T) {
	const core = "/home/.lotan/user-assets"
	user, err := ExpectedEntries(Target{
		Scope:        ScopeUser,
		Root:         core,
		Harness:      HarnessDirs{Home: "/home", Pi: "/home/.pi/agent", Gemini: "/home/.gemini/config"},
		FormulasDir:  "/home/.beads/formulas",
		UserLayerDir: filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	byPath := func(es []archive.Entry) map[string][]byte {
		m := map[string][]byte{}
		for _, e := range es {
			m[e.Path] = e.Content
		}
		return m
	}
	u, r := byPath(user), byPath(repo)
	const wrapper = ".agents/skills/" + adapters.SessionHandoffSkill + "/SKILL.md"
	for name, w := range map[string][]byte{
		"user render":     u[RenderedPrefix+wrapper],
		"source checkout": r[wrapper],
		"agy plugin":      u[adapters.UserGeminiSkillWrapperPath(adapters.SessionHandoffSkill)],
	} {
		body := string(w)
		if !strings.Contains(body, adapters.GeneratedMarker) || !strings.Contains(body, "lotan-session-handoff.md") {
			t.Errorf("%s lacks the generated handoff wrapper:\n%s", name, body)
		}
		if strings.Contains(body, "disable-model-invocation") || strings.Contains(body, "lotan skill lint") {
			t.Errorf("%s handoff wrapper is hidden or asks for a lint:\n%s", name, body)
		}
	}
	if !bytes.Contains(u[RenderedPrefix+wrapper], []byte(core+"/.lotan/skills/lotan-session-handoff.md")) {
		t.Errorf("user render handoff wrapper does not name its source absolutely:\n%s", u[RenderedPrefix+wrapper])
	}
	for _, p := range []string{".lotan/skills/lotan-session-handoff.md", ".lotan/skills/lotan-session-handoff/references/template.md"} {
		if _, ok := u[p]; !ok {
			t.Errorf("user scope lacks %s", p)
		}
		if _, ok := r[p]; !ok {
			t.Errorf("source checkout scope lacks %s", p)
		}
	}
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#Harness asset roots belong to the user scope
func TestExpectedEntriesRepoScopeExcludesHarnessPathsKeepsEverythingElse(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := adapters.Render(base)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	harness := 0
	got := map[string][]byte{}
	for i, e := range repo {
		if IsHarnessPath(e.Path) {
			t.Errorf("repo scope holds harness entry %s", e.Path)
		}
		if i > 0 && repo[i-1].Path >= e.Path {
			t.Errorf("not strictly sorted at %s", e.Path)
		}
		got[e.Path] = e.Content
	}
	nonHarness := 0
	for _, e := range base {
		if IsHarnessPath(e.Path) {
			harness++
			continue
		}
		nonHarness++
		if c, ok := got[e.Path]; !ok || !bytes.Equal(c, e.Content) {
			t.Errorf("payload entry %s missing or changed in repo scope", e.Path)
		}
	}
	if harness == 0 {
		t.Fatal("fixture: the payload holds no harness entry")
	}
	for _, e := range rendered {
		if c, ok := got[e.Path]; !ok || !bytes.Equal(c, e.Content) {
			t.Errorf("rendered %s missing or changed in repo scope", e.Path)
		}
	}
	if len(repo) != nonHarness+len(rendered) {
		t.Errorf("repo scope has %d entries, want %d + %d", len(repo), nonHarness, len(rendered))
	}
}

func TestExpectedEntriesSupersetOfNonHarnessPayloadSortedNoDuplicates(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	all, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) <= len(base) {
		t.Fatalf("expected %d entries, archive has %d", len(all), len(base))
	}
	seen := map[string]bool{}
	for i, e := range all {
		if seen[e.Path] {
			t.Errorf("duplicate %s", e.Path)
		}
		seen[e.Path] = true
		if i > 0 && all[i-1].Path >= e.Path {
			t.Errorf("not sorted at %s", e.Path)
		}
	}
	for _, e := range base {
		if !IsHarnessPath(e.Path) && !seen[e.Path] {
			t.Errorf("archive entry %s missing from expected set", e.Path)
		}
	}
}

// The committed rendered adapters equal the Go rendering of this repo's own
// payload: the committed-file half.
func TestExpectedEntriesRenderedAdaptersMatchRepo(t *testing.T) {
	repoRoot := testutil.RepoRoot(t)
	base, _ := payload.Entries()
	all, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: repoRoot})
	if err != nil {
		t.Fatal(err)
	}
	inArchive := map[string]bool{}
	for _, e := range base {
		inArchive[e.Path] = true
	}
	for _, e := range all {
		if inArchive[e.Path] {
			continue
		}
		got, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(e.Path)))
		if err != nil || !bytes.Equal(got, e.Content) {
			t.Errorf("rendered %s differs from the committed file (%v)", e.Path, err)
		}
	}
}
