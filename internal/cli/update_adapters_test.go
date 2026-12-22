package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/update"
)

func TestUpdateAssetsOnlyMigratesLegacyPersona(t *testing.T) {
	repo, home := verifyEnv(t)
	writeStatusTiersFile(t, repo, overlayManifest, "[personas.local]\nrole = 'author'\ntier = 'capable'\ndescription = 'Local persona'\n")
	writeStatusTiersFile(t, repo, ".agents/overlay/personas/local.md", "Local persona instructions.\n")
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	for _, rel := range []string{".lotan/adapters/adapter.toml", ".lotan/adapters/tiers.toml", lifecycleCorePath} {
		coreBytes, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		writeStatusTiersFile(t, config.UserAssetsDir(home), rel, string(coreBytes))
	}
	old := []string{".pi/agents/architect.md", ".pi/agents/local.md"}
	dest := []string{".agents/agents/architect.md", ".agents/agents/local.md"}
	for _, p := range dest {
		if err := os.Remove(filepath.Join(repo, p)); err != nil {
			t.Fatal(err)
		}
	}
	preserved := []archive.Entry{
		{Path: ".pi/agents/personal.md", Content: []byte("personal")},
		{Path: ".pi/agents/retired.md", Content: []byte(adapters.GeneratedMarker)},
		{Path: ".pi/agents/nested/architect.md", Content: []byte("unrelated nested file")},
	}
	var legacy []archive.Entry
	for _, p := range old {
		legacy = append(legacy, archive.Entry{Path: p, Content: []byte(adapters.GeneratedMarker + "\nstale binding")})
	}
	writeEntries(t, func(p string) string { return filepath.Join(repo, p) }, append(preserved, legacy...))
	for _, wantWrites := range [][]string{dest, {}} {
		c, out, e := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
		d := updateDecodeAssets(t, out)
		if c != exitOK || !d.OK || len(d.Written) != len(wantWrites) {
			t.Fatalf("update %d %s %+v", c, e, d)
		}
		assertWritten(t, d.Written, wantWrites)
	}
	assertArchitectAdapter(t, repo)
	for _, p := range old {
		if _, err := os.Lstat(filepath.Join(repo, p)); !os.IsNotExist(err) {
			t.Fatalf("%s was not retired: %v", p, err)
		}
	}
	for _, p := range preserved {
		if b, err := os.ReadFile(filepath.Join(repo, p.Path)); err != nil || string(b) != string(p.Content) {
			t.Fatalf("%s: %q, %v", p.Path, b, err)
		}
	}
	if c, p := runVerifyJSON(t, repo, false); c != exitOK || !p.OK {
		t.Fatalf("verify after migration = %d %+v", c, p.Counts)
	}
}

// damageAdapters removes one rendered adapter and overwrites another with
// content, and checks verify sees exactly that.
func damageAdapters(t *testing.T, repo, gone, edited, content string) {
	t.Helper()
	if err := os.Remove(filepath.Join(repo, gone)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, edited), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	code, p := runVerifyJSON(t, repo, false)
	if code != exitDrift || p.Counts.Missing != 1 || p.Counts.Modified != 1 {
		t.Fatalf("verify = %d %+v", code, p.Counts)
	}
	states := map[string]string{}
	for _, a := range p.Assets {
		states[a.Path] = a.State
	}
	if states[gone] != "missing" || states[edited] != "modified" {
		t.Fatalf("states: %q %q", states[gone], states[edited])
	}
}

func TestUpdateAssetsOnlyRestoresRenderedAdapters(t *testing.T) {
	repo, _ := verifyEnv(t)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	gone, edited := ".agents/agents/architect.md", ".agents/skills/lotan-build/SKILL.md"
	damageAdapters(t, repo, gone, edited, adapters.GeneratedMarker+"\njunk\n")
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	written := map[string]bool{}
	for _, w := range d.Written {
		written[w] = true
	}
	if code != exitOK || !d.Installed || len(d.Written) != 2 || !written[gone] || !written[edited] {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if c, p := runVerifyJSON(t, repo, false); c != exitOK || !p.OK {
		t.Fatalf("verify after update = %d %+v", c, p.Counts)
	}
}

// A file without the generated marker at a rendered adapter path is the
// consumer's own (persona names are generic): update refuses it, leaves it
// byte-for-byte in place, exits refused, and still restores the rest.
func TestUpdateAssetsOnlyLeavesUserAuthoredAdapter(t *testing.T) {
	repo, _ := verifyEnv(t)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	gone, mine := ".agents/agents/sdet.md", ".agents/agents/architect.md"
	const content = "my own architect agent\n"
	damageAdapters(t, repo, gone, mine, content)
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != update.ExitRefused || d.OK || len(d.Written) != 1 || d.Written[0] != gone ||
		len(d.Refused) != 1 || d.Refused[0].Path != mine {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	b, err := os.ReadFile(filepath.Join(repo, mine))
	if err != nil || string(b) != content {
		t.Fatalf("%s overwritten: %q %v", mine, b, err)
	}
}
