package install

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/testutil"
)

func TestExpectedEntriesIsScopeAware(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	gemini, err := adapters.RenderUserGeminiSkills(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(gemini) == 0 {
		t.Fatal("fixture: payload carries no supervisor skills")
	}
	geminiAgents, err := adapters.RenderUserGeminiAgents(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(geminiAgents) == 0 {
		t.Fatal("fixture: payload carries no Gemini user persona agents")
	}
	piAgents, err := adapters.RenderUserPiAgents(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(piAgents) == 0 {
		t.Fatal("fixture: payload carries no Pi user persona agents")
	}
	userTarget := Target{
		Scope:   ScopeUser,
		Root:    "/home",
		Harness: HarnessDirs{Home: "/home", Pi: "/home/.pi/agent", Gemini: "/home/.gemini/config"},
	}
	user, err := ExpectedEntries(userTarget)
	if err != nil {
		t.Fatal(err)
	}
	// The user scope is the whole payload plus one private Pi wrapper per
	// lifecycle skill, one Gemini plugin wrapper per supervisor skill, and
	// inlined Gemini plugin + Pi persona agents.
	got := map[string][]byte{}
	for _, e := range user {
		got[e.Path] = e.Content
	}
	wantCount := len(base) + len(adapters.UserScopeSkills) + len(gemini) + len(geminiAgents) + len(piAgents)
	if len(user) != wantCount {
		t.Fatalf("user scope: %d entries, want %d", len(user), wantCount)
	}
	harness := 0
	for _, e := range base {
		if c, ok := got[e.Path]; !ok || !bytes.Equal(c, e.Content) {
			t.Fatalf("user scope lacks payload entry %s", e.Path)
		}
		if IsHarnessPath(e.Path) {
			harness++
		}
	}
	if harness == 0 {
		t.Fatal("fixture: the payload holds no harness entry")
	}
	for _, name := range adapters.UserScopeSkills {
		wrapper := got[adapters.UserSkillWrapperPath(name)]
		if !bytes.Contains(wrapper, []byte(adapters.GeneratedMarker)) {
			t.Fatalf("user scope lacks the private wrapper %s", adapters.UserSkillWrapperPath(name))
		}
	}
	for _, g := range gemini {
		wrapper, ok := got[g.Path]
		if !ok || !bytes.Contains(wrapper, []byte(adapters.GeneratedMarker)) {
			t.Fatalf("user scope lacks the Gemini supervisor wrapper %s", g.Path)
		}
		if !bytes.Contains(wrapper, []byte("`~/.lotan/skills/")) || bytes.Contains(wrapper, []byte("`.lotan/skills/")) {
			t.Fatalf("Gemini supervisor wrapper %s lacks user-scope pointer:\n%s", g.Path, wrapper)
		}
		wantDir := filepath.Join("/home", ".gemini", "config", "plugins", "lotan", "skills") + string(filepath.Separator)
		if dst := userTarget.Path(g.Path); !strings.HasPrefix(dst, wantDir) {
			t.Fatalf("Gemini supervisor wrapper %s placed at %s, want under %s", g.Path, dst, wantDir)
		}
	}
	for _, g := range geminiAgents {
		agent, ok := got[g.Path]
		if !ok || !bytes.Contains(agent, []byte(adapters.GeneratedMarker)) {
			t.Fatalf("user scope lacks the Gemini persona agent %s", g.Path)
		}
		wantDir := filepath.Join("/home", ".gemini", "config", "plugins", "lotan", "agents") + string(filepath.Separator)
		if dst := userTarget.Path(g.Path); !strings.HasPrefix(dst, wantDir) {
			t.Fatalf("Gemini persona agent %s placed at %s, want under %s", g.Path, dst, wantDir)
		}
	}
	for _, p := range piAgents {
		agent, ok := got[p.Path]
		if !ok || !bytes.Contains(agent, []byte(adapters.GeneratedMarker)) {
			t.Fatalf("user scope lacks the Pi persona agent %s", p.Path)
		}
		wantDir := filepath.Join("/home", ".pi", "agent", "agents", "lotan") + string(filepath.Separator)
		if dst := userTarget.Path(p.Path); !strings.HasPrefix(dst, wantDir) {
			t.Fatalf("Pi persona agent %s placed at %s, want under %s", p.Path, dst, wantDir)
		}
	}
	repo, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range repo {
		if strings.HasPrefix(e.Path, ".lotan/pi-resources/") {
			t.Fatal("repo scope carries the user-scope private wrapper")
		}
		if strings.HasPrefix(e.Path, ".lotan/harness/gemini/") {
			t.Fatalf("repo scope carries the user-scope Gemini wrapper %s", e.Path)
		}
		if strings.HasPrefix(e.Path, ".lotan/harness/pi/") {
			t.Fatalf("repo scope carries the user-scope Pi harness entry %s", e.Path)
		}
	}
}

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
		if adapters.IsUserOnlySkillPath(e.Path) {
			if _, ok := got[e.Path]; ok {
				t.Errorf("repo scope holds user-only skill entry %s", e.Path)
			}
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
		if !IsHarnessPath(e.Path) && !adapters.IsUserOnlySkillPath(e.Path) && !seen[e.Path] {
			t.Errorf("archive entry %s missing from expected set", e.Path)
		}
	}
}

// A user-only skill's source is payload the user scope installs, with its
// Gemini plugin wrapper, and the repo scope carries none of it.
func TestExpectedEntriesUserOnlySkillIsUserScopeOnly(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	const name = adapters.SessionHandoffSkill
	src := ".lotan/skills/" + name + ".md"
	ref := ".lotan/skills/" + name + "/references/template.md"
	// Drop any real user-only skill entries so the synthetic ones do not duplicate them.
	es := slices.DeleteFunc(slices.Clone(base), func(e archive.Entry) bool { return adapters.IsUserOnlySkillPath(e.Path) })
	es = append(es,
		archive.Entry{Path: src, Content: []byte("---\nname: " + name + "\ndescription: Hands off sessions.\n---\n\n# Handoff\n")},
		archive.Entry{Path: ref, Content: []byte("# Template\n")},
	)
	paths := func(scope Scope) map[string]bool {
		out, err := expectedEntries(Target{Scope: scope, Root: "/repo"}, es)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, e := range out {
			m[e.Path] = true
		}
		return m
	}
	user := paths(ScopeUser)
	for _, p := range []string{src, ref, adapters.UserGeminiSkillWrapperPath(name)} {
		if !user[p] {
			t.Errorf("user scope lacks %s", p)
		}
	}
	for p := range paths(ScopeRepo) {
		if strings.Contains(p, name) {
			t.Errorf("repo scope holds %s for a user-only skill", p)
		}
	}
}

// The committed rendered adapters equal the Go rendering of this repo's own
// payload: the committed-file half.
func TestExpectedEntriesRenderedAdaptersMatchRepo(t *testing.T) {
	repoRoot := testutil.RepoRoot(t)
	base, _ := payload.Entries()
	all, err := ExpectedEntries(Target{Scope: ScopeRepo, Root: "/repo"})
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
