package cli

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
)

// verifyEnv returns an empty repo root R and an empty HOME, both temp dirs.
// XDG_STATE_HOME is cleared, so a reconcile record lands under that HOME.
func verifyEnv(t *testing.T) (repo, home string) {
	t.Helper()
	repo, home = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(config.ConfigPathEnv, "")
	return repo, home
}

func targetFor(t *testing.T, repo string, user bool) install.Target {
	t.Helper()
	tg, _, err := resolveInstallTargets(options{repo: repo}, user)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func runVerifyJSON(t *testing.T, repo string, user bool) (int, verifyPayload) {
	t.Helper()
	argv := []string{"--repo", repo, "--json", "verify"}
	if user {
		argv = append(argv, "--user")
	}
	code, out, errs := runCapture(t, argv...)
	var p verifyPayload
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("decode %q (stderr %q): %v", out, errs, err)
	}
	return code, p
}

// TestVerifyFindsWhatTheSharedResolverPlaces drives the real `init --yes`, which
// installs via resolveInstallTargets. If verify resolved a scope elsewhere, it
// would not find what init placed.
func TestVerifyFindsWhatTheSharedResolverPlaces(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, _ := verifyEnv(t)
			argv := []string{"--repo", repo, "init", "--yes"}
			if user {
				argv = append(argv, "--user")
			}
			if code, _, errs := runCapture(t, argv...); code != exitOK || errs != "" {
				t.Fatalf("init: code=%d stderr=%q", code, errs)
			}
			entries, _ := expectedFor(t, user)
			others, _ := expectedFor(t, !user)
			n := len(entries)
			code, p := runVerifyJSON(t, repo, user)
			if code != exitOK || !p.OK {
				t.Fatalf("matching scope: code=%d ok=%v", code, p.OK)
			}
			wantCounts(t, p.Counts, n, 0, 0, 0)
			code, p = runVerifyJSON(t, repo, !user)
			if code != exitDrift || p.OK {
				t.Fatalf("other scope: code=%d ok=%v", code, p.OK)
			}
			wantCounts(t, p.Counts, 0, 0, len(others), 0)
		})
	}
}

func firstEntry(t *testing.T, prefix string) string {
	t.Helper()
	entries, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, prefix) {
			return e.Path
		}
	}
	t.Fatalf("no payload entry under %s", prefix)
	return ""
}

func TestVerifyStatesEndToEnd(t *testing.T) {
	type tc struct {
		name             string
		mutate           func(t *testing.T, tg install.Target, victim string)
		code             int
		modified, miss   int
		unexpected       int
		wantLine, wantSt string
	}
	stray := ".lotan/skills/stray.md"
	cases := []tc{
		{"clean", func(*testing.T, install.Target, string) {}, exitOK, 0, 0, 0, "", ""},
		{"modified", func(t *testing.T, tg install.Target, v string) {
			b, _ := os.ReadFile(tg.Path(v))
			if err := os.WriteFile(tg.Path(v), append(b, '!'), 0o644); err != nil {
				t.Fatal(err)
			}
		}, exitDrift, 1, 0, 0, "modified", "victim"},
		{"missing", func(t *testing.T, tg install.Target, v string) {
			if err := os.Remove(tg.Path(v)); err != nil {
				t.Fatal(err)
			}
		}, exitDrift, 0, 1, 0, "missing", "victim"},
		{"unexpected", func(t *testing.T, tg install.Target, _ string) {
			writeStray(t, tg, stray)
		}, exitDrift, 0, 0, 1, "unexpected", "stray"},
		{"missing+unexpected", func(t *testing.T, tg install.Target, v string) {
			if err := os.Remove(tg.Path(v)); err != nil {
				t.Fatal(err)
			}
			writeStray(t, tg, stray)
		}, exitDrift, 0, 1, 1, "missing", "victim"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, _ := verifyEnv(t)
			tg := targetFor(t, repo, false)
			n := installPayload(t, tg)
			victim := firstEntry(t, ".lotan/")
			c.mutate(t, tg, victim)
			wantMatches := n - c.modified - c.miss

			code, out, errs := runCapture(t, "--repo", repo, "verify")
			if code != c.code || errs != "" {
				t.Fatalf("code=%d stderr=%q\n%s", code, errs, out)
			}
			summary := fmt.Sprintf("summary: %d matches, %d modified, %d missing, %d unexpected", wantMatches, c.modified, c.miss, c.unexpected)
			if !strings.Contains(out, summary+"\n") {
				t.Errorf("want %q in:\n%s", summary, out)
			}
			for _, st := range []string{"modified", "missing", "unexpected"} {
				want := map[string]int{"modified": c.modified, "missing": c.miss, "unexpected": c.unexpected}[st]
				got := 0
				for _, l := range strings.Split(out, "\n") {
					if strings.HasPrefix(l, fmt.Sprintf("%-10s  ", st)) {
						got++
					}
				}
				if got != want {
					t.Errorf("%s lines = %d, want %d:\n%s", st, got, want, out)
				}
			}
			if c.name == "modified" && !strings.Contains(out, fmt.Sprintf("%-10s  %s", "modified", victim)) {
				t.Errorf("no modified line for %s:\n%s", victim, out)
			}
			if c.name == "unexpected" && !strings.Contains(out, fmt.Sprintf("%-10s  %s", "unexpected", stray)) {
				t.Errorf("no unexpected line for %s:\n%s", stray, out)
			}

			if strings.Contains(out, neverInstalledNote) {
				t.Errorf("never-installed note must be absent for %s:\n%s", c.name, out)
			}

			jc, p := runVerifyJSON(t, repo, false)
			if jc != c.code || p.OK != (c.code == exitOK) || p.Scope != "repo" {
				t.Errorf("json code=%d ok=%v scope=%s", jc, p.OK, p.Scope)
			}
			wantCounts(t, p.Counts, wantMatches, c.modified, c.miss, c.unexpected)
			if p.Shadowed == nil || len(p.Shadowed) != 0 {
				t.Errorf("repo-scope shadowed = %#v, want empty non-nil", p.Shadowed)
			}
		})
	}
}

func writeStray(t *testing.T, tg install.Target, rel string) {
	t.Helper()
	p := tg.Path(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("stray"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyBothScopesPopulated(t *testing.T) {
	repo, _ := verifyEnv(t)
	repoT, userT := targetFor(t, repo, false), targetFor(t, repo, true)
	n := installPayload(t, repoT)
	nUser := installPayload(t, userT)
	entries, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var formulas []string
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".beads/formulas/") {
			formulas = append(formulas, e.Path)
		}
	}
	if len(formulas) == 0 {
		t.Fatal("fixture: payload has no formulas")
	}

	if code, p := runVerifyJSON(t, repo, false); code != exitOK {
		t.Fatalf("repo verify = %d", code)
	} else {
		wantCounts(t, p.Counts, n, 0, 0, 0)
	}
	code, out, _ := runCapture(t, "--repo", repo, "verify", "--user")
	if code != exitOK {
		t.Fatalf("user verify = %d\n%s", code, out)
	}
	for _, f := range formulas {
		if !strings.Contains(out, "note: "+f+" is shadowed by the repo-local copy at "+repoT.Path(f)) {
			t.Errorf("no shadow note for %s", f)
		}
	}
	_, p := runVerifyJSON(t, repo, true)
	if !reflect.DeepEqual(p.Shadowed, formulas) {
		t.Errorf("shadowed = %v, want %v", p.Shadowed, formulas)
	}

	// Edit one repo-local formula: repo drifts, user stays clean (shadowing is not drift).
	if err := os.WriteFile(repoT.Path(formulas[0]), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, p = runVerifyJSON(t, repo, false)
	if code != exitDrift {
		t.Fatalf("repo verify after edit = %d", code)
	}
	wantCounts(t, p.Counts, n-1, 1, 0, 0)
	code, p = runVerifyJSON(t, repo, true)
	if code != exitOK {
		t.Fatalf("user verify after repo edit = %d, want 0", code)
	}
	wantCounts(t, p.Counts, nUser, 0, 0, 0)
	if !reflect.DeepEqual(p.Shadowed, formulas) {
		t.Errorf("shadowed after edit = %v, want %v", p.Shadowed, formulas)
	}
}

const neverInstalledNote = "this scope may never have been installed"

// TestVerifyNeverInstalledNoteNeedsAllMissingAndNoStray pins both guards of the note.
func TestVerifyNeverInstalledNoteNeedsAllMissingAndNoStray(t *testing.T) {
	repo, _ := verifyEnv(t)
	tg := targetFor(t, repo, false)
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	n := installPayload(t, tg)
	for _, e := range entries {
		if err := os.Remove(tg.Path(e.Path)); err != nil {
			t.Fatal(err)
		}
	}
	writeStray(t, tg, ".lotan/skills/stray.md")
	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitDrift || strings.Contains(out, neverInstalledNote) {
		t.Errorf("all-missing+stray: code=%d, note must be absent:\n%s", code, out)
	}
	_, p := runVerifyJSON(t, repo, false)
	wantCounts(t, p.Counts, 0, 0, n, 1)
}

// TestVerifyUserScopeEmptyWithPopulatedRepo: an empty user scope is all missing,
// and the repo-local formulas shadow every user formula.
func TestVerifyUserScopeEmptyWithPopulatedRepo(t *testing.T) {
	repo, _ := verifyEnv(t)
	repoT := targetFor(t, repo, false)
	installPayload(t, repoT)
	entries, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var formulas []string
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".beads/formulas/") {
			formulas = append(formulas, e.Path)
		}
	}
	if len(formulas) == 0 {
		t.Fatal("fixture: payload has no formulas")
	}
	code, out, _ := runCapture(t, "--repo", repo, "verify", "--user")
	if code != exitDrift {
		t.Fatalf("code = %d\n%s", code, out)
	}
	if !strings.Contains(out, neverInstalledNote) {
		t.Errorf("missing never-installed note:\n%s", out)
	}
	for _, f := range formulas {
		if !strings.Contains(out, "note: "+f+" is shadowed by the repo-local copy at "+repoT.Path(f)) {
			t.Errorf("no shadow note for %s", f)
		}
	}
	_, p := runVerifyJSON(t, repo, true)
	// The repo install wrote nothing for the user scope, harness entries
	// included: the user verify finds every expected entry missing.
	wantCounts(t, p.Counts, 0, 0, initPayloadLen(t, true), 0)
	if len(p.Shadowed) == 0 {
		t.Errorf("shadowed empty, want formulas")
	}
}

type snapEntry struct {
	mode    fs.FileMode
	size    int64
	mtime   time.Time
	content string
}

func snapshot(t *testing.T, root string) map[string]snapEntry {
	t.Helper()
	out := map[string]snapEntry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		e := snapEntry{mode: info.Mode(), size: info.Size(), mtime: info.ModTime()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			e.content, err = os.Readlink(p)
		case info.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(p)
			e.content = string(b)
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = e
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerifyIsReadOnlyAgainstADriftedInstall(t *testing.T) {
	repo, home := verifyEnv(t)
	for _, user := range []bool{false, true} {
		tg := targetFor(t, repo, user)
		installPayload(t, tg)
		formulas := firstEntry(t, ".beads/formulas/")
		skill := firstEntry(t, ".lotan/")
		if err := os.WriteFile(tg.Path(formulas), []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(tg.Path(skill)); err != nil {
			t.Fatal(err)
		}
		writeStray(t, tg, ".lotan/skills/stray.md")
		if err := os.Symlink("/nonexistent", tg.Path(".lotan/skills/link.md")); err != nil {
			t.Fatal(err)
		}
	}
	// Fixture honesty: both scopes really drifted (modified, missing, and unexpected strays).
	for _, user := range []bool{false, true} {
		code, p := runVerifyJSON(t, repo, user)
		if code != exitDrift || p.Counts.Modified != 1 || p.Counts.Missing != 1 || p.Counts.Unexpected != 2 {
			t.Fatalf("fixture user=%v: code=%d counts=%+v", user, code, p.Counts)
		}
	}
	beforeRepo, beforeHome := snapshot(t, repo), snapshot(t, home)
	for _, argv := range [][]string{
		{"--repo", repo, "verify"}, {"--repo", repo, "verify", "--user"},
		{"--repo", repo, "--json", "verify"}, {"--repo", repo, "--json", "verify", "--user"},
	} {
		if code, _, _ := runCapture(t, argv...); code != exitDrift {
			t.Fatalf("%v = %d", argv, code)
		}
	}
	if !reflect.DeepEqual(beforeRepo, snapshot(t, repo)) {
		t.Error("repo tree changed by verify")
	}
	if !reflect.DeepEqual(beforeHome, snapshot(t, home)) {
		t.Error("home tree changed by verify")
	}
}

func TestVerifyUsageAndArgv(t *testing.T) {
	repo, _ := verifyEnv(t)
	for _, help := range []string{"-h", "--help", "-hh"} {
		code, out, errs := runCapture(t, "--repo", repo, "verify", help)
		if code != exitOK || !strings.Contains(out, "usage:") || errs != "" {
			t.Errorf("%s: code=%d out=%q err=%q", help, code, out, errs)
		}
	}
	for _, tc := range []struct {
		argv  []string
		named string
	}{
		{[]string{"verify", "extra"}, "unrecognized arguments: extra\n"},
		{[]string{"verify", "--bogus"}, "unrecognized arguments: --bogus\n"},
		{[]string{"verify", "--"}, "unrecognized arguments: --\n"},
		{[]string{"verify", "--user", "extra"}, "unrecognized arguments: extra\n"},
	} {
		code, out, errs := runCapture(t, append([]string{"--repo", repo}, tc.argv...)...)
		if code != exitUsage || out != "" || !strings.Contains(errs, tc.named) || !strings.Contains(errs, "usage:") {
			t.Errorf("%v: code=%d out=%q err=%q, want %q", tc.argv, code, out, errs, tc.named)
		}
	}
	if code, _, _ := runCapture(t, "--repo", repo, "verify", "--user=true"); code != exitDrift {
		t.Errorf("--user=true code = %d, want %d (empty home)", code, exitDrift)
	}
}

// TestVerifyTextScrubsFilesystemNames pins SEC-M1: a stray file whose name
// carries an escape sequence reaches the text output scrubbed (no live ESC),
// while JSON still carries the exact name (the encoder escapes it).
func TestVerifyTextScrubsFilesystemNames(t *testing.T) {
	repo, _ := verifyEnv(t)
	tg := targetFor(t, repo, false)
	installPayload(t, tg)
	stray := ".lotan/skills/\x1b]0;pwned\x07\x1b[2Jstray.md"
	writeStray(t, tg, stray)

	code, out, errs := runCapture(t, "--repo", repo, "verify")
	if code != exitDrift || errs != "" {
		t.Fatalf("code=%d stderr=%q", code, errs)
	}
	if strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("text output carries a raw control character: %q", out)
	}
	if !strings.Contains(out, fmt.Sprintf("%-10s  %s", "unexpected", ".lotan/skills/]0;pwned[2Jstray.md")) {
		t.Errorf("no scrubbed unexpected line for the stray:\n%q", out)
	}

	_, p := runVerifyJSON(t, repo, false)
	found := false
	for _, a := range p.Assets {
		found = found || (a.Path == stray && a.State == "unexpected")
	}
	if !found {
		t.Errorf("json lacks the exact stray name %q: %+v", stray, p.Assets)
	}
}

// TestVerifyIOErrorIsExitError pins that an I/O failure (here EACCES on an
// installed file, and on the repo formulas dir under --user) is exit 2 with
// the cause on stderr and nothing on stdout, in text and JSON mode alike.
func TestVerifyIOErrorIsExitError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: chmod 000 does not deny access, so the EACCES branch is unreachable")
	}
	deny := func(t *testing.T, p string, restore fs.FileMode) {
		t.Helper()
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, restore) })
	}
	check := func(t *testing.T, denied string, argv ...string) {
		t.Helper()
		for _, json := range []bool{false, true} {
			args := argv
			if json {
				args = append([]string{"--json"}, argv...)
			}
			code, out, errs := runCapture(t, args...)
			if code != exitError || out != "" || !strings.Contains(errs, denied) || !strings.Contains(errs, "permission denied") {
				t.Errorf("json=%v: code=%d stdout=%q stderr=%q, want exit %d naming %s", json, code, out, errs, exitError, denied)
			}
		}
	}
	t.Run("unreadable installed file", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		tg := targetFor(t, repo, false)
		installPayload(t, tg)
		victim := tg.Path(firstEntry(t, ".lotan/skills/"))
		deny(t, victim, 0o644)
		check(t, victim, "--repo", repo, "verify")
	})
	t.Run("unsearchable repo formulas under --user", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		installPayload(t, targetFor(t, repo, true))
		rt := targetFor(t, repo, false)
		installPayload(t, rt)
		deny(t, rt.Path(".beads/formulas"), 0o755)
		check(t, rt.Path(".beads/formulas"), "--repo", repo, "verify", "--user")
	})
	// An I/O error names a filesystem-derived path, which is untrusted: an
	// escape sequence in it must reach stderr scrubbed, as the stdout report
	// already is.
	t.Run("escape-named path in the error is scrubbed on stderr", func(t *testing.T) {
		_, _ = verifyEnv(t)
		repo := filepath.Join(t.TempDir(), "d\x1b[31mX")
		if err := os.Mkdir(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		tg := targetFor(t, repo, false)
		installPayload(t, tg)
		deny(t, tg.Path(firstEntry(t, ".lotan/skills/")), 0o644)
		for _, json := range []bool{false, true} {
			args := []string{"--repo", repo, "verify"}
			if json {
				args = append([]string{"--json"}, args...)
			}
			code, out, errs := runCapture(t, args...)
			if code != exitError || out != "" {
				t.Fatalf("json=%v: code=%d stdout=%q, want exit %d and no stdout", json, code, out, exitError)
			}
			if strings.ContainsRune(errs, '\x1b') {
				t.Errorf("json=%v: stderr carries a raw ESC: %q", json, errs)
			}
			if !strings.Contains(errs, "d[31mX") || !strings.Contains(errs, "permission denied") {
				t.Errorf("json=%v: stderr %q does not name the scrubbed path and its cause", json, errs)
			}
		}
	})
}

func TestVerifyTextCannotForgeLinesWithANewlineName(t *testing.T) {
	repo, _ := verifyEnv(t)
	tg := targetFor(t, repo, false)
	installPayload(t, tg)
	writeStray(t, tg, ".lotan/skills/x\nsummary: 0 matches.md")
	_, out, errs := runCapture(t, "--repo", repo, "verify")
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "summary:") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("summary lines = %d in %q (stderr %q)", n, out, errs)
	}
}

// tiersVerifyRepo installs the payload into a fresh repo, then adds the files
// the tier check reads: a synthetic adapter manifest naming statusTiersPersonas,
// a ladder assigning the first persona to the top tier "frontier" and every
// other persona to "balanced" (both on anthropic only), and a scheduler layer
// whose [usage] auth_keys names anthropic. It returns the repo and the persona
// count.
func tiersVerifyRepo(t *testing.T) (repo string, personas int) {
	t.Helper()
	repo, _ = verifyEnv(t)
	installPayload(t, targetFor(t, repo, false))
	var ladder strings.Builder
	ladder.WriteString("default_provider = \"anthropic\"\n[tiers.frontier.anthropic]\nmodel = \"m-top\"\neffort = \"high\"\n[tiers.balanced.anthropic]\nmodel = \"m-low\"\neffort = \"high\"\n")
	for i, name := range statusTiersPersonas {
		tier := "balanced"
		if i == 0 {
			tier = "frontier"
		}
		fmt.Fprintf(&ladder, "[personas.%s]\ntier = %q\n", name, tier)
	}
	writeStatusTiersFile(t, repo, ".lotan/adapters/adapter.toml", syntheticAdapterManifest(statusTiersPersonas...))
	writeStatusTiersFile(t, repo, ".lotan/adapters/tiers.toml", ladder.String())
	writeStatusTiersFile(t, repo, ".agents/lotan.toml", "[usage]\nauth_keys = [\"anthropic\"]\n")
	return repo, len(statusTiersPersonas)
}

// stubPi puts a pi shell script printing stdout on PATH and returns the marker
// file the stub appends a line to each time it runs (see piRuns). The real pi is never reached.
func stubPi(t *testing.T, stdout string) (marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(t.TempDir(), "ran")
	script := fmt.Sprintf("#!/bin/sh\necho ran >> '%s'\ncat <<'CATALOG'\n%sCATALOG\n", marker, stdout)
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

// tiersTwoProviderLadder is tiersVerifyRepo's ladder with every tier bound on
// openai as well as anthropic (a persona's tier must bind every ladder
// provider, so a provider outside [usage] auth_keys is a ladder provider the
// fleet does not use).
func tiersTwoProviderLadder() string {
	var ladder strings.Builder
	ladder.WriteString("default_provider = \"anthropic\"\n[tiers.frontier.anthropic]\nmodel = \"m-top\"\neffort = \"high\"\n[tiers.frontier.openai]\nmodel = \"o-top\"\neffort = \"high\"\n[tiers.balanced.anthropic]\nmodel = \"m-low\"\neffort = \"high\"\n[tiers.balanced.openai]\nmodel = \"o-low\"\neffort = \"high\"\n")
	for i, name := range statusTiersPersonas {
		tier := "balanced"
		if i == 0 {
			tier = "frontier"
		}
		fmt.Fprintf(&ladder, "[personas.%s]\ntier = %q\n", name, tier)
	}
	return ladder.String()
}

const tiersStubHeader = "provider  model  context  max-out  thinking  images\n"

// piRuns is how many times the stub pi behind marker has run.
func piRuns(marker string) int {
	raw, err := os.ReadFile(marker)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify and status print the tier binding table
// @spec-ref: openspec/specs/lotan/cli/spec.md#verify consults the harness catalog only for providers in use
func TestVerifyChecksTheTierBindingsAgainstTheHarnessCatalog(t *testing.T) {
	// assetExit is the exit status the asset report alone yields: tiers never move it.
	assetExit := func(p verifyPayload) int {
		if p.Counts.Modified+p.Counts.Missing+p.Counts.Unexpected == 0 {
			return exitOK
		}
		return exitDrift
	}

	t.Run("verified table", func(t *testing.T) {
		repo, n := tiersVerifyRepo(t)
		marker := stubPi(t, tiersStubHeader+"anthropic  m-top  1M  128K  yes  yes\nanthropic  m-low  1M  128K  yes  yes\n")
		code, out, errs := runCapture(t, "--repo", repo, "verify")
		if errs != "" {
			t.Fatalf("stderr = %q", errs)
		}
		if got := piRuns(marker); got != 1 {
			t.Errorf("pi ran %d times for one verify with a provider in use, want exactly 1", got)
		}
		for _, want := range []string{
			"tiers: top tier frontier",
			"  architect     frontier (top)  anthropic: m-top / high [verified]",
			"  mid-engineer  balanced        anthropic: m-low / high [verified]",
			"  verifier      balanced        anthropic: m-low / high [verified]",
			fmt.Sprintf("tiers: %d verified, 0 unverified, 0 clamped, 0 refused", n),
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		_, p := runVerifyJSON(t, repo, false)
		if code != assetExit(p) {
			t.Errorf("code = %d, want the asset report's %d", code, assetExit(p))
		}
		if p.Tiers == nil || p.Tiers.Checks == nil || p.Tiers.Checks.Verified != n {
			t.Fatalf("tiers = %+v", p.Tiers)
		}
		for _, row := range p.Tiers.Personas {
			if row.Tier == "" {
				t.Errorf("persona %s has an empty tier in verify --json", row.Persona)
			}
		}
		if p.OK != (assetExit(p) == exitOK) {
			t.Errorf("ok = %v with asset exit %d", p.OK, assetExit(p))
		}
	})

	t.Run("a model the catalog lacks is refused", func(t *testing.T) {
		repo, n := tiersVerifyRepo(t)
		stubPi(t, tiersStubHeader+"anthropic  m-top  1M  128K  yes  yes\n")
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if code != exitDrift {
			t.Errorf("code = %d, want %d", code, exitDrift)
		}
		if !strings.Contains(out, "refused: persona ") || !strings.Contains(out, " tier balanced provider anthropic: model m-low is not in the harness catalog") {
			t.Errorf("no refused line:\n%s", out)
		}
		if !strings.Contains(out, fmt.Sprintf("tiers: 1 verified, 0 unverified, 0 clamped, %d refused", n-1)) {
			t.Errorf("no refused summary:\n%s", out)
		}
		code, p := runVerifyJSON(t, repo, false)
		if code != exitDrift || p.OK {
			t.Errorf("json: code = %d ok = %v, want %d false", code, p.OK, exitDrift)
		}
	})

	t.Run("no pi leaves every binding unverified", func(t *testing.T) {
		repo, n := tiersVerifyRepo(t)
		t.Setenv("PATH", t.TempDir())
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if !strings.Contains(out, "unverified: provider anthropic is in use but pi --list-models failed: ") {
			t.Errorf("no unverified reason line:\n%s", out)
		}
		if !strings.Contains(out, fmt.Sprintf("tiers: 0 verified, %d unverified, 0 clamped, 0 refused", n)) {
			t.Errorf("no unverified summary:\n%s", out)
		}
		_, p := runVerifyJSON(t, repo, false)
		if code != assetExit(p) {
			t.Errorf("code = %d, want the asset report's %d", code, assetExit(p))
		}
	})

	t.Run("a ladder provider outside auth_keys is not checked while one in use is", func(t *testing.T) {
		repo, n := tiersVerifyRepo(t)
		// Every tier also binds openai, which auth_keys does not name. The
		// catalog lacks its models: were it consulted for openai those bindings
		// would be refused.
		writeStatusTiersFile(t, repo, ".lotan/adapters/tiers.toml", tiersTwoProviderLadder())
		marker := stubPi(t, tiersStubHeader+"anthropic  m-top  1M  128K  yes  yes\nanthropic  m-low  1M  128K  yes  yes\n")
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if got := piRuns(marker); got != 1 {
			t.Errorf("pi ran %d times, want exactly 1", got)
		}
		if strings.Contains(out, "refused:") || !strings.Contains(out, fmt.Sprintf("tiers: %d verified, 0 unverified, 0 clamped, 0 refused", n)) {
			t.Errorf("a binding outside the providers in use was checked:\n%s", out)
		}
		if !strings.Contains(out, "openai: o-top / high [not-in-use]") {
			t.Errorf("openai bindings are not marked not-in-use:\n%s", out)
		}
		_, p := runVerifyJSON(t, repo, false)
		if code != assetExit(p) {
			t.Errorf("code = %d, want the asset report's %d", code, assetExit(p))
		}
	})

	t.Run("a tier the ladder does not define is an error", func(t *testing.T) {
		repo, _ := tiersVerifyRepo(t)
		marker := stubPi(t, tiersStubHeader)
		bad := filepath.Join(repo, ".lotan", "adapters", "tiers.toml")
		if err := os.WriteFile(bad, []byte("[tiers.frontier.anthropic]\nmodel = \"m\"\neffort = \"high\"\n[personas.architect]\ntier = \"nowhere\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if code != exitDrift || !strings.Contains(out, "tiers: error: ") {
			t.Errorf("code = %d, want %d with a tiers: error: line:\n%s", code, exitDrift, out)
		}
		if fileExists(marker) {
			t.Error("pi ran for an errored ladder")
		}
		code, p := runVerifyJSON(t, repo, false)
		if code != exitDrift || p.OK || p.Tiers == nil || p.Tiers.Error == "" {
			t.Errorf("json: code = %d ok = %v tiers = %+v", code, p.OK, p.Tiers)
		}
	})

	t.Run("the user scope runs and prints nothing new", func(t *testing.T) {
		repo, _ := tiersVerifyRepo(t)
		marker := stubPi(t, tiersStubHeader)
		_, out, _ := runCapture(t, "--repo", repo, "verify", "--user")
		if strings.Contains(out, "tiers:") {
			t.Errorf("--user output carries a tiers: line:\n%s", out)
		}
		_, out, _ = runCapture(t, "--repo", repo, "--json", "verify", "--user")
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["tiers"]; ok {
			t.Error("--user JSON carries a tiers key")
		}
		if fileExists(marker) {
			t.Error("pi ran under --user")
		}
	})

	t.Run("a repo without an adapter manifest has no tiers and runs no probe", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		marker := stubPi(t, tiersStubHeader)
		_, out, _ := runCapture(t, "--repo", repo, "--json", "verify")
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["tiers"]; ok {
			t.Error("JSON carries a tiers key")
		}
		if fileExists(marker) {
			t.Error("pi ran for a repo with no tiered persona")
		}
	})
}

const piSettingsProfile = `{
  "defaultProvider": "anthropic",
  "defaultModel": "m-top",
  "subagents": {"agentOverrides": {"build-orchestrator": {"model": "anthropic/m-top"}}}
}
`

const piSettingsAdapter = `[persona.pi.build-orchestrator]
model = "anthropic/claude-opus-5-5"
effort = "medium"

[persona.pi.release-mechanic]
model = "anthropic/claude-haiku-5-5"
effort = "low"

[persona.pi.workflow-mechanic]
model = "anthropic/claude-haiku-5-5"
effort = "low"

[roles]
build-orchestrator = "author"
release-mechanic = "author"
workflow-mechanic = "author"
`

const piSettingsLadder = `default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "claude-fable-5-2"
effort = "max"

[tiers.capable.anthropic]
model = "claude-opus-5-5"
effort = "high"

[tiers.efficient.anthropic]
model = "claude-haiku-5-5"
effort = "low"

[personas.build-orchestrator]
tier = "capable"
[personas.release-mechanic]
tier = "efficient"
[personas.workflow-mechanic]
tier = "efficient"
`

// piSettingsRepo is tiersVerifyRepo with a Pi adapter manifest, tier ladder and
// persona profile that activation can render.
func piSettingsRepo(t *testing.T) string {
	t.Helper()
	repo, _ := tiersVerifyRepo(t)
	writeStatusTiersFile(t, repo, ".lotan/adapters/adapter.toml", piSettingsAdapter)
	writeStatusTiersFile(t, repo, ".lotan/adapters/tiers.toml", piSettingsLadder)
	writeStatusTiersFile(t, repo, ".pi/persona-profiles/claude.json", piSettingsProfile)
	return repo
}

// piSettingsFindings returns verify's pi-settings findings and exit status.
func piSettingsFindings(t *testing.T, repo string) (int, []verifyFinding) {
	t.Helper()
	code, p := runVerifyJSON(t, repo, false)
	var got []verifyFinding
	for _, f := range p.Findings {
		if f.Check == "pi-settings" {
			got = append(got, f)
		}
	}
	return code, got
}

func TestVerifyChecksPiSettingsActivation(t *testing.T) {
	t.Run("no persona profile is not checked", func(t *testing.T) {
		repo, _ := tiersVerifyRepo(t)
		if _, got := piSettingsFindings(t, repo); len(got) != 0 {
			t.Errorf("findings = %+v, want none", got)
		}
	})

	t.Run("stale settings fail until activated", func(t *testing.T) {
		repo := piSettingsRepo(t)
		writeStatusTiersFile(t, repo, ".pi/settings.json", "{\"defaultProvider\": \"anthropic\"}\n")
		before, err := os.ReadFile(filepath.Join(repo, ".pi", "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		code, got := piSettingsFindings(t, repo)
		if code != exitDrift || len(got) != 1 || !strings.Contains(got[0].Detail, "lotan activate claude") {
			t.Fatalf("code = %d findings = %+v, want %d with one finding naming `lotan activate claude`", code, got, exitDrift)
		}
		_, out, _ := runCapture(t, "--repo", repo, "verify")
		if !strings.Contains(out, "refused [pi-settings]: ") {
			t.Errorf("text output lacks the pi-settings refusal:\n%s", out)
		}
		if after, _ := os.ReadFile(filepath.Join(repo, ".pi", "settings.json")); string(after) != string(before) {
			t.Error("verify rewrote .pi/settings.json")
		}

		if _, err := activation.Activate(repo, "claude"); err != nil {
			t.Fatal(err)
		}
		if _, got := piSettingsFindings(t, repo); len(got) != 0 {
			t.Errorf("findings after activation = %+v, want none", got)
		}
	})

	t.Run("an auth_keys provider the settings cannot route is named", func(t *testing.T) {
		repo := piSettingsRepo(t)
		if _, err := activation.Activate(repo, "claude"); err != nil {
			t.Fatal(err)
		}
		// The ladder gains a provider after the settings were activated.
		ladder := piSettingsLadder
		for _, tier := range []string{"frontier", "capable", "efficient"} {
			ladder = strings.Replace(ladder, "[tiers."+tier+".anthropic]", "[tiers."+tier+".google-ai-ultra]\nmodel = \"gemini-"+tier+"\"\neffort = \"high\"\n\n[tiers."+tier+".anthropic]", 1)
		}
		writeStatusTiersFile(t, repo, ".lotan/adapters/tiers.toml", ladder)
		writeStatusTiersFile(t, repo, ".agents/lotan.toml", "[usage]\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n")
		code, got := piSettingsFindings(t, repo)
		if code != exitDrift || len(got) != 1 || !strings.Contains(got[0].Detail, "no build-orchestrator route for auth_keys provider(s) google-ai-ultra") {
			t.Fatalf("code = %d findings = %+v, want %d with one finding naming the unroutable google-ai-ultra auth_keys provider", code, got, exitDrift)
		}
	})

	t.Run("a non-Pi harness is not checked", func(t *testing.T) {
		repo := piSettingsRepo(t)
		localConfig := filepath.Join(t.TempDir(), "local.toml")
		if err := os.WriteFile(localConfig, []byte("[worker]\nharness = \"claude\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.ConfigPathEnv, localConfig)
		if _, got := piSettingsFindings(t, repo); len(got) != 0 {
			t.Errorf("findings = %+v, want none", got)
		}
	})
}
