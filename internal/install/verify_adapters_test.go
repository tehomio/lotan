package install

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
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
	const agent = ".shachar/agy-agents/agy-mid-engineer.md"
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
		".shachar/agy-agents/agy-gone.md":   marked,               // obsolete native persona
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
	want := []string{".agents/agents/zz-gone.md", ".agents/skills/zz-gone/SKILL.md", ".shachar/agy-agents/agy-gone.md"}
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
	const base = ".shachar/pi-resources/skills/"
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
}
