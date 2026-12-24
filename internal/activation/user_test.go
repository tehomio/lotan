package activation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/tiers"
)

// userSettingsExisting is an operator's own Pi settings: defaults, packages and
// an unrelated subagents key that activation must keep in place, around a stale
// agentOverrides it must replace in position.
const userSettingsExisting = `{
  "defaultProvider": "openai-codex",
  "theme": "dark",
  "defaultModel": "my-model",
  "packages": ["npm:pi-subagents"],
  "extensions": ["~/ext.ts"],
  "enabledModels": ["a/b"],
  "subagents": {
    "maxDepth": 2,
    "agentOverrides": {"gone": {"model": "x/y"}},
    "modelScope": {"mine": true}
  },
  "lastKey": 1
}
`

// userHome lays out a user-scope home: the core adapter manifest and tier
// ladder under the user core root, <home>/.lotan/user-assets, as `lotan init`
// installs them.
func userHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	useHome(t, home)
	assets := filepath.Join(home, ".lotan", "user-assets")
	writeFile(t, assets, tiers.AdapterPath, fixtureAdapter)
	writeFile(t, assets, tiers.DefaultPath, fixtureTiers)
	return home
}

// useHome makes home the process home: the trusted ~/.lotan/tiers.toml layer is
// only readable under the user's own home.
func useHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("%s is not JSON: %v", path, err)
	}
	return doc
}

func piSettings(home string) string { return filepath.Join(home, ".pi", "agent", "settings.json") }

// A first activation creates the agent directory 0700 and the file 0600 with
// only the three subagents keys, no defaults and no modelScope.
func TestActivateUserCreatesSettings(t *testing.T) {
	home := userHome(t)
	res, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if res.Settings != piSettings(home) || !res.Changed {
		t.Fatalf("result = %+v, want changed %s", res, piSettings(home))
	}
	doc := readJSON(t, res.Settings)
	if len(doc) != 1 {
		t.Errorf("keys = %v, want only subagents", doc)
	}
	sub := doc["subagents"].(map[string]any)
	for _, k := range []string{"agentOverrides", "agentOverridesByProvider", "reviewerBindings"} {
		if _, ok := sub[k]; !ok {
			t.Errorf("subagents.%s missing", k)
		}
	}
	if _, ok := sub["modelScope"]; ok || len(sub) != 3 {
		t.Errorf("subagents = %v, want exactly the three binding keys", sub)
	}
	// The default provider's route is the ladder's, build-orchestrator on anthropic.
	got := sub["agentOverrides"].(map[string]any)["build-orchestrator"].(map[string]any)["model"]
	if got != "anthropic/claude-opus-5-5" {
		t.Errorf("build-orchestrator model = %v", got)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Dir(res.Settings): 0o700,
		res.Settings:               0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

// Existing user keys keep value and position; only the three binding keys are
// merged; a second run reports Changed false and leaves the bytes alone.
func TestActivateUserMergesPreservingUserKeys(t *testing.T) {
	home := userHome(t)
	file := piSettings(home)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(userSettingsExisting), 0o640); err != nil {
		t.Fatal(err)
	}
	res, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil || !res.Changed {
		t.Fatalf("ActivateUser = %+v, %v", res, err)
	}
	got, _ := os.ReadFile(file)
	text := string(got)
	// Top-level key order is untouched.
	last := -1
	for _, k := range []string{`"defaultProvider"`, `"theme"`, `"defaultModel"`, `"packages"`, `"extensions"`, `"enabledModels"`, `"subagents"`, `"lastKey"`} {
		i := strings.Index(text, k)
		if i <= last {
			t.Fatalf("key %s out of order in:\n%s", k, text)
		}
		last = i
	}
	doc := readJSON(t, file)
	if doc["defaultProvider"] != "openai-codex" || doc["defaultModel"] != "my-model" {
		t.Errorf("operator defaults overwritten: %v %v", doc["defaultProvider"], doc["defaultModel"])
	}
	sub := doc["subagents"].(map[string]any)
	if sub["maxDepth"] != float64(2) {
		t.Errorf("unrelated subagents key lost: %v", sub)
	}
	if scope, _ := sub["modelScope"].(map[string]any); scope["mine"] != true {
		t.Errorf("existing modelScope was touched: %v", sub["modelScope"])
	}
	if _, ok := sub["agentOverrides"].(map[string]any)["gone"]; ok {
		t.Error("stale agentOverrides entry survived the merge")
	}
	if strings.Index(text, `"maxDepth"`) > strings.Index(text, `"agentOverrides"`) {
		t.Error("subagents key order changed")
	}
	// The default provider for subagents is the ladder's, not the user's defaultProvider.
	if m := sub["agentOverrides"].(map[string]any)["principal-architect"].(map[string]any)["model"]; m != "anthropic/claude-fable-5-2" {
		t.Errorf("principal-architect model = %v", m)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want the existing 0640 preserved", info.Mode().Perm())
	}

	again, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil || again.Changed {
		t.Fatalf("second ActivateUser = %+v, %v; want Changed false", again, err)
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(after, got) {
		t.Error("idempotent run rewrote the file")
	}
}

// $PI_CODING_AGENT_DIR (absolute) selects the agent directory.
func TestActivateUserHonoursEnv(t *testing.T) {
	home := userHome(t)
	piDir := filepath.Join(t.TempDir(), "custom", "agent")
	t.Setenv("PI_CODING_AGENT_DIR", piDir)

	res, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if want := filepath.Join(piDir, "settings.json"); res.Settings != want || !res.Changed {
		t.Fatalf("result = %+v, want %s", res, want)
	}
	if _, err := os.Stat(piSettings(home)); !os.IsNotExist(err) {
		t.Errorf("default settings location written despite PI_CODING_AGENT_DIR (%v)", err)
	}
}

// The user layer's ~/.lotan/overlay/tiers.toml reaches the user ladder, and
// its floor violations are refused with the file untouched.
func TestActivateUserLayersAndFloors(t *testing.T) {
	home := userHome(t)
	global := "[personas.build-orchestrator.providers.openai-codex]\nmodel = \"gpt-6-luna\"\neffort = \"low\"\n"
	if err := os.MkdirAll(filepath.Join(home, ".lotan", "overlay"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".lotan", "overlay", "tiers.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ActivateUser(UserOptions{HomeDir: home})
	if err == nil || !strings.Contains(err.Error(), `persona "build-orchestrator" shares model "openai-codex/gpt-6-luna" with mechanical persona "workflow-mechanic"`) {
		t.Fatalf("ActivateUser = %v, want the floor refusal", err)
	}
	if _, err := os.Stat(piSettings(home)); !os.IsNotExist(err) {
		t.Errorf("settings written on a floor refusal (%v)", err)
	}
}

func TestActivateUserRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, home, file string)
		want  string
	}{
		{"symlinked settings", func(t *testing.T, home, file string) {
			target := filepath.Join(home, "elsewhere.json")
			if err := os.WriteFile(target, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, file); err != nil {
				t.Fatal(err)
			}
		}, "symlink"},
		{"non-regular settings", func(t *testing.T, home, file string) {
			if err := os.Mkdir(file, 0o700); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"corrupt settings", func(t *testing.T, home, file string) {
			if err := os.WriteFile(file, []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "user settings.json:"},
		{"non-object settings", func(t *testing.T, home, file string) {
			if err := os.WriteFile(file, []byte("[]"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "must contain a JSON object"},
		{"subagents not an object", func(t *testing.T, home, file string) {
			if err := os.WriteFile(file, []byte(`{"subagents": 3}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "subagents must be an object"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := userHome(t)
			file := piSettings(home)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			c.setup(t, home, file)
			before, _ := os.Lstat(file)
			var beforeData []byte
			if before.Mode().IsRegular() {
				beforeData, _ = os.ReadFile(file)
			}
			res, err := ActivateUser(UserOptions{HomeDir: home})
			if err == nil || !strings.Contains(err.Error(), c.want) || res.Changed {
				t.Fatalf("ActivateUser = %+v, %v; want a refusal containing %q", res, err, c.want)
			}
			after, aerr := os.Lstat(file)
			if aerr != nil || after.Mode() != before.Mode() {
				t.Fatalf("settings changed on refusal: %v %v", aerr, after)
			}
			if before.Mode().IsRegular() {
				if data, _ := os.ReadFile(file); !bytes.Equal(data, beforeData) {
					t.Error("settings bytes changed on refusal")
				}
			}
		})
	}
}

// Only the user core root is read: a legacy home-root manifest is not a
// user core.
func TestActivateUserNeedsInstalledAssets(t *testing.T) {
	home := t.TempDir()
	useHome(t, home)
	writeFile(t, home, tiers.AdapterPath, fixtureAdapter)
	writeFile(t, home, tiers.DefaultPath, fixtureTiers)
	_, err := ActivateUser(UserOptions{HomeDir: home})
	if err == nil || !strings.Contains(err.Error(), "run `lotan init` first") || !strings.Contains(err.Error(), filepath.Join(home, ".lotan", "user-assets")) {
		t.Fatalf("ActivateUser = %v, want guidance to run lotan init naming the user core root", err)
	}
}

// A symlinked ~/.pi is followed: settings are written into the link's target.
func TestActivateUserFollowsSymlinkedPiDir(t *testing.T) {
	home := userHome(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".pi")); err != nil {
		t.Fatal(err)
	}
	// ResolvePrefix resolves the link, so the settings land in <target>/agent.
	res, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(filepath.Dir(res.Settings)); want != filepath.Join(outside, "agent") {
		t.Errorf("settings dir = %s, want %s", want, filepath.Join(outside, "agent"))
	}
}

// RenderUser ignores in.Profile: the default provider is the ladder's, so a
// profile naming another defaultProvider/defaultModel changes nothing.
func TestRenderUserIgnoresProfile(t *testing.T) {
	root := fixtureRoot(t)
	ladder, err := tiers.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	in := Inputs{Ladder: ladder, AdapterTOML: []byte(fixtureAdapter), Settings: []byte(userSettingsExisting)}
	without, err := RenderUser(in)
	if err != nil {
		t.Fatalf("RenderUser without profile: %v", err)
	}
	in.Profile = []byte(fixtureCodexProfile)
	with, err := RenderUser(in)
	if err != nil {
		t.Fatalf("RenderUser with profile: %v", err)
	}
	if !bytes.Equal(without, with) {
		t.Errorf("RenderUser output depends on Profile:\n%s\nvs\n%s", without, with)
	}
}

// A model binding a person changed by hand is replaced by the ladder's, the
// activation says so and keeps the previous file; an unchanged re-run neither
// reports nor backs up anything.
func TestActivateUserReportsAndBacksUpReplacedBindings(t *testing.T) {
	home := userHome(t)
	first, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if len(first.Replaced.Bindings) != 0 || first.Replaced.Message() != "" {
		t.Fatalf("first activation replaced = %+v, want none", first.Replaced)
	}
	doc := readJSON(t, first.Settings)
	table := doc["subagents"].(map[string]any)["agentOverridesByProvider"].(map[string]any)["anthropic"].(map[string]any)
	ladder := table["review-sdet"].(map[string]any)["model"].(string)
	table["review-sdet"] = map[string]any{"model": "anthropic/hand-picked"}
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first.Settings, edited, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if len(res.Replaced.Bindings) != 1 || !strings.HasPrefix(res.Replaced.Bindings[0], "agentOverridesByProvider.anthropic.review-sdet: anthropic/hand-picked -> "+ladder) {
		t.Fatalf("replaced = %q, want the hand-edited review-sdet binding", res.Replaced.Bindings)
	}
	msg := res.Replaced.Message()
	if !strings.Contains(msg, "replaced 1 model binding(s) in "+res.Settings) || !strings.Contains(msg, res.Replaced.Backup) {
		t.Errorf("message = %q", msg)
	}
	backup, err := os.ReadFile(res.Replaced.Backup)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if !bytes.Equal(backup, edited) || !strings.HasPrefix(res.Replaced.Backup, res.Settings+".bak-") {
		t.Errorf("backup %s does not hold the hand-edited file", res.Replaced.Backup)
	}
	if info, err := os.Stat(res.Replaced.Backup); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v, want 0600", info.Mode().Perm())
	}
	if got := readJSON(t, res.Settings)["subagents"].(map[string]any)["agentOverridesByProvider"].(map[string]any)["anthropic"].(map[string]any)["review-sdet"].(map[string]any)["model"]; got != ladder {
		t.Errorf("review-sdet model = %v, want the ladder's %s", got, ladder)
	}

	again, err := ActivateUser(UserOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("ActivateUser: %v", err)
	}
	if again.Changed || len(again.Replaced.Bindings) != 0 {
		t.Errorf("re-run = %+v, want unchanged with nothing replaced", again)
	}
}

// A binding value carrying a line break or a bidi override cannot forge a
// second stderr line or reorder the notice.
func TestReplacementMessageStaysOneLine(t *testing.T) {
	msg := Replacement{
		Settings: "/s.json",
		Bindings: []string{"agentOverrides.x: anthropic/m\nlotan: forged\u202e -> anthropic/n"},
		Backup:   "/s.json.bak-1",
	}.Message()
	if strings.ContainsAny(msg, "\n\r\u202e") || !strings.Contains(msg, "lotan: forged") {
		t.Errorf("message = %q, want one line with the forged text inert", msg)
	}
}
