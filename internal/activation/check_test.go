package activation

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/assetroots"
)

func readSettings(t *testing.T, root string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, SettingsPath))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The profile that activates a checkout is the one the existing settings
// already follow, else the sole profile, else the one on the ladder's default
// provider; several equally good candidates are an explicit ambiguity.
func TestResolveProfile(t *testing.T) {
	const settingsOnCodex = `{"defaultProvider": "openai-codex"}`
	// A second profile on anthropic, so two profiles claim the ladder default.
	anthropicTwin := strings.Replace(fixtureClaudeProfile, "claude-opus-5-5\",\n  \"subagents", "claude-sonnet-5-5\",\n  \"subagents", 1)

	cases := []struct {
		name    string
		mutate  func(t *testing.T, root string)
		want    string
		found   bool
		wantErr []string // substrings of the expected ambiguity error
	}{
		{name: "ladder default wins without settings", mutate: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
				t.Fatal(err)
			}
		}, want: "claude", found: true},
		{name: "existing settings defaultProvider wins", mutate: func(t *testing.T, root string) {
			writeFile(t, root, SettingsPath, settingsOnCodex)
		}, want: "codex", found: true},
		{name: "sole profile wins over the ladder default", mutate: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, ProfileDir, "claude.json")); err != nil {
				t.Fatal(err)
			}
		}, want: "codex", found: true},
		{name: "settings naming no profile fall back to the ladder default", mutate: func(t *testing.T, root string) {
			writeFile(t, root, SettingsPath, `{"defaultProvider": "elsewhere"}`)
		}, want: "claude", found: true},
		{name: "no profiles", mutate: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, ProfileDir)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "profile directory without json files", mutate: func(t *testing.T, root string) {
			for _, p := range []string{"claude", "codex"} {
				if err := os.Remove(filepath.Join(root, ProfileDir, p+".json")); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, root, ProfileDir+"/README.md", "notes")
		}},
		{name: "several profiles on the ladder default are ambiguous", mutate: func(t *testing.T, root string) {
			writeFile(t, root, ProfileDir+"/claude-sonnet.json", anthropicTwin)
			if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
				t.Fatal(err)
			}
		}, wantErr: []string{"claude", "claude-sonnet", "lotan activate"}},
		{name: "several profiles on the settings provider are ambiguous", mutate: func(t *testing.T, root string) {
			writeFile(t, root, ProfileDir+"/claude-sonnet.json", anthropicTwin)
			writeFile(t, root, SettingsPath, `{"defaultProvider": "anthropic"}`)
		}, wantErr: []string{"claude", "claude-sonnet", "lotan activate"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := fixtureRoot(t)
			tc.mutate(t, root)
			name, data, ok, err := ResolveProfile(root)
			if tc.wantErr != nil {
				if !errors.Is(err, ErrAmbiguousProfile) {
					t.Fatalf("err = %v, want ErrAmbiguousProfile", err)
				}
				for _, s := range tc.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("err %q lacks %q", err, s)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveProfile: %v", err)
			}
			if ok != tc.found || name != tc.want {
				t.Fatalf("got (%q, ok=%v), want (%q, ok=%v)", name, ok, tc.want, tc.found)
			}
			if ok {
				want, _ := os.ReadFile(filepath.Join(root, ProfileDir, name+".json"))
				if !bytes.Equal(data, want) {
					t.Errorf("profile bytes are not %s.json's", name)
				}
			}
		})
	}
}

// Check stays quiet over freshly activated settings and names each way they
// can go stale; it never writes.
func TestCheck(t *testing.T) {
	multi := []string{"anthropic", "openai-codex"}

	t.Run("activated settings are clean", func(t *testing.T) {
		root := fixtureRoot(t)
		if _, err := Activate(root, "claude"); err != nil {
			t.Fatal(err)
		}
		rep, err := Check(root, multi)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !rep.Clean() || rep.Skipped || rep.Profile != "claude" || rep.Remediation != "" {
			t.Fatalf("report = %+v, want clean claude", rep)
		}
	})

	t.Run("hand-edited settings drift", func(t *testing.T) {
		root := fixtureRoot(t)
		if _, err := Activate(root, "claude"); err != nil {
			t.Fatal(err)
		}
		edited := bytes.Replace(readSettings(t, root), []byte(`"theme": "dark"`), []byte(`"theme": "light"`), 1)
		writeFile(t, root, SettingsPath, string(edited))
		// Owned keys stay in place, so the unowned edit alone is not drift:
		// Render preserves it.
		if rep, err := Check(root, multi); err != nil || !rep.Clean() {
			t.Fatalf("unowned edit: report %+v, err %v; want clean", rep, err)
		}
		stale := bytes.Replace(edited, []byte(`"defaultModel": "claude-opus-5-5"`), []byte(`"defaultModel": "stale"`), 1)
		writeFile(t, root, SettingsPath, string(stale))
		rep, err := Check(root, multi)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !rep.Drifted || rep.Remediation != "lotan activate claude" {
			t.Fatalf("report = %+v, want drifted with activate remediation", rep)
		}
	})

	t.Run("provider without a route and no reviewerBindings", func(t *testing.T) {
		root := fixtureRoot(t)
		if _, err := Activate(root, "claude"); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(readSettings(t, root), &doc); err != nil {
			t.Fatal(err)
		}
		sub := doc["subagents"].(map[string]any)
		delete(sub, "reviewerBindings")
		delete(sub["agentOverridesByProvider"].(map[string]any), "openai-codex")
		stale, _ := json.MarshalIndent(doc, "", "  ")
		writeFile(t, root, SettingsPath, string(stale))

		rep, err := Check(root, []string{"anthropic", "openai-codex", "google-ai-ultra"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !rep.Drifted || !rep.MissingReviewerBindings || rep.Remediation != "lotan activate claude" ||
			!reflect.DeepEqual(rep.MissingProviders, []string{"openai-codex", "google-ai-ultra"}) {
			t.Fatalf("report = %+v", rep)
		}
	})

	t.Run("an auth key the ladder does not bind is missing even in fresh settings", func(t *testing.T) {
		root := fixtureRoot(t)
		if _, err := Activate(root, "claude"); err != nil {
			t.Fatal(err)
		}
		rep, err := Check(root, []string{"anthropic", "google-ai-ultra"})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Drifted || !reflect.DeepEqual(rep.MissingProviders, []string{"google-ai-ultra"}) || rep.Clean() {
			t.Fatalf("report = %+v", rep)
		}
	})

	t.Run("absent settings drift and stay absent", func(t *testing.T) {
		root := fixtureRoot(t)
		if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
			t.Fatal(err)
		}
		rep, err := Check(root, multi)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !rep.Drifted || !reflect.DeepEqual(rep.MissingProviders, multi) {
			t.Fatalf("report = %+v", rep)
		}
		if _, err := os.Stat(filepath.Join(root, SettingsPath)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Check wrote settings: %v", err)
		}
	})

	t.Run("no profile is skipped", func(t *testing.T) {
		root := fixtureRoot(t)
		if err := os.RemoveAll(filepath.Join(root, ProfileDir)); err != nil {
			t.Fatal(err)
		}
		rep, err := Check(root, multi)
		if err != nil || !rep.Skipped || !rep.Clean() {
			t.Fatalf("report = %+v, err %v; want skipped", rep, err)
		}
	})

	t.Run("ambiguous profile is an error", func(t *testing.T) {
		root := fixtureRoot(t)
		writeFile(t, root, ProfileDir+"/twin.json", fixtureClaudeProfile)
		if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
			t.Fatal(err)
		}
		if _, err := Check(root, multi); !errors.Is(err, ErrAmbiguousProfile) {
			t.Fatalf("err = %v, want ErrAmbiguousProfile", err)
		}
	})
}

// Sync writes only what changed, keeps unowned keys, leaves profile-less
// checkouts alone and refuses an ambiguous choice without writing.
func TestSync(t *testing.T) {
	t.Run("stale settings are rewritten once", func(t *testing.T) {
		root := fixtureRoot(t)
		res, err := Sync(root)
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if !res.Changed || res.Skipped || res.Profile != "claude" || res.Settings != filepath.Join(root, SettingsPath) {
			t.Fatalf("result = %+v", res)
		}
		want, err := os.ReadFile(filepath.Join("testdata", "claude.settings.golden"))
		if err != nil {
			t.Fatal(err)
		}
		first := readSettings(t, root)
		if !bytes.Equal(first, want) {
			t.Fatalf("synced settings differ from golden (unowned keys must be preserved):\n%s", first)
		}
		if rep, err := Check(root, []string{"anthropic", "openai-codex"}); err != nil || !rep.Clean() {
			t.Fatalf("Check after Sync: %+v, %v", rep, err)
		}
		again, err := Sync(root)
		if err != nil || again.Changed || again.Profile != "claude" {
			t.Fatalf("second Sync = %+v, %v; want unchanged", again, err)
		}
		if !bytes.Equal(readSettings(t, root), first) {
			t.Fatal("second Sync altered the file")
		}
	})

	t.Run("unchanged settings are not rewritten", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		root := fixtureRoot(t)
		if _, err := Sync(root); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, SettingsPath)
		// A read-only directory refuses any staging file, so a rewrite would fail.
		if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o755) })
		if res, err := Sync(root); err != nil || res.Changed {
			t.Fatalf("Sync = %+v, %v; want unchanged without writing", res, err)
		}
	})

	t.Run("a hand-edited binding is reported and backed up", func(t *testing.T) {
		root := fixtureRoot(t)
		if _, err := Sync(root); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, SettingsPath)
		edited := bytes.Replace(readSettings(t, root), []byte(`"model": "anthropic/`), []byte(`"model": "anthropic/hand-picked-`), 1)
		if err := os.WriteFile(path, edited, 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Sync(root)
		if err != nil || !res.Changed || len(res.Replaced.Bindings) != 1 || !strings.Contains(res.Replaced.Bindings[0], "anthropic/hand-picked-") {
			t.Fatalf("Sync = %+v, %v; want one replaced binding", res, err)
		}
		if backup, err := os.ReadFile(res.Replaced.Backup); err != nil || !bytes.Equal(backup, edited) {
			t.Fatalf("backup %s = %q, %v; want the hand-edited file", res.Replaced.Backup, backup, err)
		}
		if err := os.WriteFile(path, edited, 0o644); err != nil {
			t.Fatal(err)
		}
		act, err := Activate(root, "claude")
		if err != nil || len(act.Replaced.Bindings) != 1 || act.Replaced.Backup == res.Replaced.Backup {
			t.Fatalf("Activate = %+v, %v; want one replaced binding in a fresh backup", act, err)
		}
	})

	t.Run("absent settings are created", func(t *testing.T) {
		root := fixtureRoot(t)
		if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
			t.Fatal(err)
		}
		res, err := Sync(root)
		if err != nil || !res.Changed {
			t.Fatalf("Sync = %+v, %v", res, err)
		}
		if _, err := os.Stat(res.Settings); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("no profile is skipped", func(t *testing.T) {
		root := fixtureRoot(t)
		if err := os.RemoveAll(filepath.Join(root, ProfileDir)); err != nil {
			t.Fatal(err)
		}
		before := readSettings(t, root)
		res, err := Sync(root)
		if err != nil || !res.Skipped || res.Changed {
			t.Fatalf("Sync = %+v, %v; want skipped", res, err)
		}
		if !bytes.Equal(readSettings(t, root), before) {
			t.Fatal("skipped Sync touched settings")
		}
	})

	t.Run("ambiguous profile writes nothing", func(t *testing.T) {
		root := fixtureRoot(t)
		writeFile(t, root, ProfileDir+"/twin.json", fixtureClaudeProfile)
		if err := os.Remove(filepath.Join(root, SettingsPath)); err != nil {
			t.Fatal(err)
		}
		if _, err := Sync(root); !errors.Is(err, ErrAmbiguousProfile) {
			t.Fatalf("err = %v, want ErrAmbiguousProfile", err)
		}
		if _, err := os.Stat(filepath.Join(root, SettingsPath)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("settings written despite ambiguity: %v", err)
		}
	})
}

// CheckRendered compares the rendered root's settings with the synthesized
// profile's rendering.
func TestCheckRendered(t *testing.T) {
	core := fixtureRoot(t)
	if err := os.Remove(filepath.Join(core, SettingsPath)); err != nil {
		t.Fatal(err)
	}
	roots := assetroots.Roots{
		Scope: assetroots.ScopeConsumer, RepoRoot: t.TempDir(), CoreRoot: core,
		RenderedRoot: filepath.Join(t.TempDir(), "rendered"),
	}
	multi := []string{"anthropic", "openai-codex"}

	rep, err := CheckRendered(roots, multi)
	if err != nil {
		t.Fatalf("CheckRendered: %v", err)
	}
	if !rep.Drifted || rep.Skipped || rep.Remediation == "" {
		t.Fatalf("absent rendered settings: report = %+v, want drifted", rep)
	}
	if _, err := os.Stat(filepath.Join(roots.RenderedRoot, SettingsPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CheckRendered wrote settings: %v", err)
	}

	if _, err := ActivateRendered(roots); err != nil {
		t.Fatal(err)
	}
	if rep, err := CheckRendered(roots, multi); err != nil || !rep.Clean() {
		t.Fatalf("after ActivateRendered: %+v, %v; want clean", rep, err)
	}
	rep, err = CheckRendered(roots, []string{"anthropic", "google-ai-ultra"})
	if err != nil || !reflect.DeepEqual(rep.MissingProviders, []string{"google-ai-ultra"}) {
		t.Fatalf("unbound auth key: %+v, %v", rep, err)
	}
}
