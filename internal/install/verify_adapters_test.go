package install

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// adapterInstall installs the repo-scope expected set (payload plus rendered
// adapters) into a fresh repo-scope Target.
func adapterInstall(t *testing.T) (Target, []archive.Entry) {
	t.Helper()
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	entries, err := ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	installAll(t, tg, entries)
	return tg, entries
}

func unexpectedPaths(r Report) []string {
	out := []string{}
	for _, a := range r.Assets {
		if a.State == Unexpected {
			out = append(out, a.Path)
		}
	}
	sort.Strings(out)
	return out
}

const marked = adapters.GeneratedMarker + "\nobsolete\n"

func TestNativeAdaptersReconcileAndProtectManifest(t *testing.T) {
	tg, entries := adapterInstall(t)
	const agent = ".agents/agy-agents/agy-mid-engineer.md"
	const manifest = ".agents/agents.json"
	if err := os.Remove(tg.Path(agent)); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(manifest), []byte("{\"user\":true}\n"))
	report := mustReconcile(t, tg, entries)
	if !slices.Contains(report.Written, agent) || report.OK() || readFile(t, tg.Path(manifest)) != "{\"user\":true}\n" {
		t.Fatalf("reconcile did not restore native agent and protect user manifest: %+v", report)
	}
	writeAt(t, tg.Path(manifest), []byte("{\"_shachar\":\""+adapters.GeneratedMarker+"\",\"entries\":[]}\n"))
	report = mustReconcile(t, tg, entries)
	if !report.OK() || !report.After.Clean() || !slices.Contains(report.Written, manifest) {
		t.Fatalf("reconcile did not restore marked manifest: %+v", report)
	}
}

func TestVerifyReportsObsoleteMarkedAdaptersOnly(t *testing.T) {
	tg, entries := adapterInstall(t)
	if !mustVerify(t, tg, entries).Clean() {
		t.Fatal("fresh install with adapters is not clean")
	}
	files := map[string]string{
		".agents/skills/zz-gone/SKILL.md":   marked,               // obsolete skill adapter
		".agents/agents/zz-gone.md":         marked,               // obsolete persona adapter
		".lotan/agy-agents/agy-gone.md":     marked,               // obsolete native persona
		".agents/skills/zz-mine/SKILL.md":   "consumer skill\n",   // no marker: unjudged
		".agents/agents/zz-mine.md":         "consumer persona\n", // no marker: unjudged
		".agents/skills/zz-gone/extra.md":   marked,               // not at an output path
		".agents/skills/zz-loose.md":        marked,               // not at an output path
		".agents/agents/zz-gone.txt":        marked,               // wrong suffix for the persona pattern
		".agents/agents/nested/zz-deep.md":  marked,               // below the persona directory
		".agents/skills/zz-dir/SKILL.md/in": marked,               // SKILL.md is a directory
	}
	for p, c := range files {
		writeAt(t, tg.Path(p), []byte(c))
	}
	r := mustVerify(t, tg, entries)
	got := unexpectedPaths(r)
	want := []string{".agents/agents/zz-gone.md", ".agents/skills/zz-gone/SKILL.md", ".lotan/agy-agents/agy-gone.md"}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected = %v, want %v", got, want)
	}
	for _, p := range want {
		if a := find(t, r, p); a.Detail != "" {
			t.Fatalf("%s detail %q, want none", p, a.Detail)
		}
	}
	// A rendered adapter (which carries the marker) is judged once, as matches.
	n := 0
	for _, a := range r.Assets {
		if a.Path == ".agents/agents/architect.md" {
			n++
			if a.State != Matches {
				t.Fatalf("architect adapter %s, want matches", a.State)
			}
		}
	}
	if n != 1 {
		t.Fatalf("architect adapter judged %d times, want 1", n)
	}
}

// A generated agy agent at the retired .lotan/agy-agents path is flagged, then
// unlinked once its tracked replacement matches; the consumer's own files and
// symlinks there stay, and the emptied directory goes.
// @spec-drift-reviewed: lotan-7xqnj
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Tracked repo-scope `.agents/agy-agents/` and legacy `.lotan/agy-agents/` retirement
func TestReconcileRetiresLegacyAgyAgents(t *testing.T) {
	tg, entries := adapterInstall(t)
	const legacy = ".lotan/agy-agents/agy-mid-engineer.md"
	writeAt(t, tg.Path(legacy), []byte(marked))
	writeAt(t, tg.Path(".lotan/agy-agents/custom.md"), []byte("consumer agent\n"))
	if err := os.Symlink(tg.Path(legacy), tg.Path(".lotan/agy-agents/agy-link.md")); err != nil {
		t.Fatal(err)
	}
	if got := unexpectedPaths(mustVerify(t, tg, entries)); !slices.Equal(got, []string{legacy}) {
		t.Fatalf("unexpected = %v, want only the marked legacy agent", got)
	}
	rep := mustReconcile(t, tg, entries)
	if !slices.Equal(rep.Retired, []string{legacy}) || len(rep.Removed) != 0 || len(rep.Unexpected) != 0 || !rep.OK() {
		t.Fatalf("report %+v, want %s retired and nothing else", rep, legacy)
	}
	if _, err := os.Lstat(tg.Path(legacy)); !os.IsNotExist(err) {
		t.Fatalf("legacy agent still present: %v", err)
	}
	for _, kept := range []string{"custom.md", "agy-link.md"} {
		if _, err := os.Lstat(tg.Path(".lotan/agy-agents/" + kept)); err != nil {
			t.Fatalf("%s not left in place: %v", kept, err)
		}
	}
	for _, p := range []string{".lotan/agy-agents/custom.md", ".lotan/agy-agents/agy-link.md"} {
		if err := os.Remove(tg.Path(p)); err != nil {
			t.Fatal(err)
		}
	}
	writeAt(t, tg.Path(legacy), []byte(marked))
	mustReconcile(t, tg, entries)
	if _, err := os.Lstat(tg.Path(".lotan/agy-agents")); !os.IsNotExist(err) {
		t.Fatalf("emptied legacy directory remains: %v", err)
	}
}

func TestVerifyObsoleteAdaptersFollowNoSymlink(t *testing.T) {
	tg, entries := adapterInstall(t)
	elsewhere := t.TempDir()
	target := filepath.Join(elsewhere, "SKILL.md")
	writeAt(t, target, []byte(marked))
	writeAt(t, filepath.Join(elsewhere, "skills", "zz-far", "SKILL.md"), []byte(marked))
	links := map[string]string{
		".agents/agents/zz-link.md":       target,    // symlinked leaf
		".agents/skills/zz-link":          elsewhere, // symlinked {name} directory
		".agents/skills/zz-leaf/SKILL.md": target,    // symlinked SKILL.md
	}
	for p, to := range links {
		full := tg.Path(p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, full); err != nil {
			t.Fatal(err)
		}
	}
	if got := unexpectedPaths(mustVerify(t, tg, entries)); len(got) != 0 {
		t.Fatalf("unexpected = %v, want none: no symlink is followed", got)
	}

	// The adapter output directory itself swapped for a link is not walked.
	skills := tg.Path(".agents/skills")
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "skills"), skills); err != nil {
		t.Fatal(err)
	}
	for _, a := range mustVerify(t, tg, entries).Assets {
		if a.Path == ".agents/skills/zz-far/SKILL.md" {
			t.Fatalf("verify walked a symlinked adapter directory: %+v", a)
		}
	}
}

func TestVerifyObsoleteAdaptersRepoScopeOnly(t *testing.T) {
	entries := realEntries(t)
	user := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	installAll(t, user, entries)
	writeAt(t, user.Path(".agents/agents/zz-gone.md"), []byte(marked))
	writeAt(t, user.Path(".agents/skills/zz-gone/SKILL.md"), []byte(marked))
	if got := unexpectedPaths(mustVerify(t, user, entries)); len(got) != 0 {
		t.Fatalf("user scope unexpected = %v, want none", got)
	}
}

func TestVerifyUnreadableAdapterIsUnjudged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	tg, entries := adapterInstall(t)
	p := tg.Path(".agents/agents/zz-gone.md")
	writeAt(t, p, []byte(marked))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if got := unexpectedPaths(mustVerify(t, tg, entries)); len(got) != 0 {
		t.Fatalf("unexpected = %v, want none for an unreadable file", got)
	}
}

func TestVerifyReportsObsoleteUserPrivateWrappersOnly(t *testing.T) {
	entries := realEntries(t)
	user := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	installAll(t, user, entries)
	if !mustVerify(t, user, entries).Clean() {
		t.Fatal("fresh user install is not clean")
	}
	const base = ".lotan/pi-resources/skills/"
	writeAt(t, user.Path(base+"zz-gone/SKILL.md"), []byte(marked))   // obsolete private wrapper
	writeAt(t, user.Path(base+"zz-mine/SKILL.md"), []byte("mine\n")) // no marker: unjudged
	writeAt(t, user.Path(base+"zz-gone/extra.md"), []byte(marked))   // not at the output path
	elsewhere := t.TempDir()
	writeAt(t, filepath.Join(elsewhere, "SKILL.md"), []byte(marked))
	if err := os.MkdirAll(user.Path(base+"zz-link"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "SKILL.md"), user.Path(base+"zz-link/SKILL.md")); err != nil {
		t.Fatal(err)
	}
	got := unexpectedPaths(mustVerify(t, user, entries))
	want := []string{base + "zz-gone/SKILL.md"}
	if !slices.Equal(got, want) {
		t.Fatalf("user unexpected = %v, want %v", got, want)
	}
	// A reconcile retires the obsolete marker-bearing wrapper and leaves the rest.
	rep, err := Reconcile(user, entries)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Retired, want) || len(unexpectedPaths(rep.After)) != 0 {
		t.Fatalf("reconcile retired %v, after unexpected %v; want %v retired", rep.Retired, unexpectedPaths(rep.After), want)
	}
	for _, kept := range []string{base + "zz-mine/SKILL.md", base + "zz-gone/extra.md", base + "zz-link/SKILL.md"} {
		if _, err := os.Lstat(user.Path(kept)); err != nil {
			t.Errorf("%s: %v; want it left in place", kept, err)
		}
	}
}

// A Gemini plugin skill wrapper an older release installed for a skill the
// payload dropped is retired by a user reconcile; an unmarked file is not.
// The reconcile publishes and verify accepts the wrappers of the current core
// skills and workflows.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope Gemini plugin publishes all core skills and workflows
func TestReconcileRetiresDroppedGeminiSkillWrapper(t *testing.T) {
	user := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	entries, err := ExpectedEntries(user)
	if err != nil {
		t.Fatal(err)
	}
	// The install predates the expanded plugin: only the payload is on disk.
	installAll(t, user, realEntries(t))
	gone := adapters.UserGeminiSkillWrapperPath("zz-gone")
	mine := adapters.UserGeminiSkillWrapperPath("zz-mine")
	writeAt(t, user.Path(gone), []byte(marked))
	writeAt(t, user.Path(mine), []byte("mine\n"))
	rep, err := Reconcile(user, entries)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Retired, []string{gone}) || !slices.Equal(unexpectedPaths(rep.After), []string{mine}) {
		t.Fatalf("reconcile retired %v, after unexpected %v; want %s retired and %s left", rep.Retired, unexpectedPaths(rep.After), gone, mine)
	}
	for name, want := range map[string]string{
		"lotan-build":       user.Root + "/.lotan/workflows/lotan-build.md",
		"lotan-research":    user.Root + "/.lotan/skills/lotan-research.md",
		"lotan-skill-audit": "disable-model-invocation: true",
	} {
		p := adapters.UserGeminiSkillWrapperPath(name)
		if a := find(t, rep.After, p); a.State != Matches {
			t.Errorf("%s after reconcile: %+v", p, a)
		}
		if body := readFile(t, user.Path(p)); !strings.Contains(body, want) {
			t.Errorf("%s lacks %q:\n%s", p, want, body)
		}
	}
}

func TestClearUserGeneratedAdaptersRemovesOnlyMarkedAgents(t *testing.T) {
	const marked = "<!-- generated by lotan-harness-adapters; do not edit -->\n"
	user := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: testHarnessDirs(t)}

	piMarked := adapters.UserPiAgentsRoot + "/new-agent.md"
	piUser := adapters.UserPiAgentsRoot + "/custom.md"
	gemMarked := adapters.UserGeminiAgentsRoot + "/agy-new-agent.md"
	gemUser := adapters.UserGeminiAgentsRoot + "/custom.md"
	writeAt(t, user.Path(piMarked), []byte(marked))
	writeAt(t, user.Path(piUser), []byte("user-authored\n"))
	writeAt(t, user.Path(gemMarked), []byte(marked))
	writeAt(t, user.Path(gemUser), []byte("user-authored\n"))

	elsewhere := filepath.Join(t.TempDir(), "target.md")
	writeAt(t, elsewhere, []byte(marked))
	piLink := adapters.UserPiAgentsRoot + "/linked.md"
	if err := os.Symlink(elsewhere, user.Path(piLink)); err != nil {
		t.Fatal(err)
	}

	if err := ClearUserGeneratedAdapters(user); err != nil {
		t.Fatalf("ClearUserGeneratedAdapters: %v", err)
	}
	for _, gone := range []string{piMarked, gemMarked} {
		if _, err := os.Lstat(user.Path(gone)); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err=%v); want removed", gone, err)
		}
	}
	for _, kept := range []string{piUser, gemUser, piLink} {
		if _, err := os.Lstat(user.Path(kept)); err != nil {
			t.Errorf("%s: %v; want kept", kept, err)
		}
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Errorf("symlink target %s: %v; want untouched", elsewhere, err)
	}
}
