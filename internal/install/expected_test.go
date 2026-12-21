package install

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/testutil"
)

func TestExpectedEntriesIsScopeAware(t *testing.T) {
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	gemini, err := adapters.RenderUserGeminiSupervisorSkills(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(gemini) == 0 {
		t.Fatal("fixture: payload carries no supervisor skills")
	}
	userTarget := Target{
		Scope:   ScopeUser,
		Root:    "/home",
		Harness: HarnessDirs{Home: "/home", Gemini: "/home/.gemini/config"},
	}
	user, err := ExpectedEntries(userTarget)
	if err != nil {
		t.Fatal(err)
	}
	// The user scope is the whole payload plus one private Pi wrapper per
	// lifecycle skill and one Gemini plugin wrapper per supervisor skill.
	got := map[string][]byte{}
	for _, e := range user {
		got[e.Path] = e.Content
	}
	wantCount := len(base) + len(adapters.UserScopeSkills) + len(gemini)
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
