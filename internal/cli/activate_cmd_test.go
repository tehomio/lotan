package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// activateCheckout copies the synthetic checkout under testdata/activate into
// a fresh temporary directory, so the committed tree is never written.
func activateCheckout(t *testing.T) string {
	t.Helper()
	src := filepath.Join("testdata", "activate")
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// activatedSettings is the part of a written settings file the tests read.
type activatedSettings struct {
	DefaultProvider string `json:"defaultProvider"`
	Subagents       struct {
		AgentOverrides           map[string]map[string]string            `json:"agentOverrides"`
		AgentOverridesByProvider map[string]map[string]map[string]string `json:"agentOverridesByProvider"`
	} `json:"subagents"`
}

func readActivatedSettings(t *testing.T, path string) activatedSettings {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s activatedSettings
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("%s is not JSON: %v", path, err)
	}
	return s
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`activate` writes the Pi persona settings from the tier ladder
func TestActivateWritesSettingsFile(t *testing.T) {
	isolateEnvironment(t)
	root := activateCheckout(t)
	code, out, errs := runCapture(t, "--repo", root, "activate", "claude")
	if code != exitOK || errs != "" {
		t.Fatalf("activate claude = %d, stderr %q", code, errs)
	}
	settings := filepath.Join(root, ".pi", "settings.json")
	sameFamily := filepath.Join(root, ".pi", "settings.same-family.json")
	for _, want := range []string{"claude", settings} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout %q does not name %q", out, want)
		}
	}
	if strings.Contains(out, "settings.same-family.json") {
		t.Errorf("stdout %q unexpectedly names settings.same-family.json", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Errorf("stdout = %q, want one line", out)
	}
	if _, err := os.Stat(sameFamily); !os.IsNotExist(err) {
		t.Errorf(".pi/settings.same-family.json exists unexpectedly (stat err %v)", err)
	}
	s := readActivatedSettings(t, settings)
	if s.DefaultProvider != "anthropic" {
		t.Errorf("%s defaultProvider = %q, want anthropic", settings, s.DefaultProvider)
	}
	if got := s.Subagents.AgentOverrides["principal-architect"]["model"]; got != "anthropic/claude-fable-5-2" {
		t.Errorf("%s principal-architect model = %q", settings, got)
	}
	if got := s.Subagents.AgentOverridesByProvider["anthropic"]["release-mechanic"]["model"]; got != "anthropic/claude-haiku-5-5" {
		t.Errorf("%s anthropic release-mechanic route = %q", settings, got)
	}
	if got := s.Subagents.AgentOverridesByProvider["anthropic"]["review-sdet"]["model"]; got != "anthropic/claude-sonnet-5-5" {
		t.Errorf("%s anthropic review-sdet route = %q", settings, got)
	}
	if got := s.Subagents.AgentOverridesByProvider["anthropic-account-7"]["review-sdet"]["model"]; got != "anthropic-account-7/claude-sonnet-5-5" {
		t.Errorf("%s anthropic-account-7 review-sdet route = %q", settings, got)
	}
	if _, hasCodex := s.Subagents.AgentOverridesByProvider["openai-codex"]; hasCodex {
		t.Errorf("%s agentOverridesByProvider unexpectedly contains openai-codex", settings)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`activate` writes the Pi persona settings from the tier ladder
func TestActivateRefusalWritesNothing(t *testing.T) {
	isolateEnvironment(t)
	root := activateCheckout(t)
	code, out, errs := runCapture(t, "--repo", root, "activate", "nope")
	if code != exitError {
		t.Fatalf("activate nope = %d, want %d", code, exitError)
	}
	if out != "" || !strings.Contains(errs, `unknown profile "nope"`) {
		t.Errorf("stdout %q, stderr %q", out, errs)
	}
	for _, name := range []string{"settings.json", "settings.same-family.json"} {
		if _, err := os.Stat(filepath.Join(root, ".pi", name)); !os.IsNotExist(err) {
			t.Errorf(".pi/%s exists after a refusal (stat err %v)", name, err)
		}
	}
}

func TestActivateArgvErrors(t *testing.T) {
	isolateEnvironment(t)
	root := activateCheckout(t)
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"unknown flag", []string{"--bogus", "claude"}},
		{"no positional", nil},
		{"two positionals", []string{"claude", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := runCapture(t, append([]string{"--repo", root, "activate"}, tc.argv...)...)
			if code != exitUsage {
				t.Fatalf("code = %d, want %d", code, exitUsage)
			}
			if out != "" || !strings.Contains(errs, "usage:") {
				t.Errorf("stdout %q, stderr %q", out, errs)
			}
			if _, err := os.Stat(filepath.Join(root, ".pi", "settings.json")); !os.IsNotExist(err) {
				t.Errorf("settings.json written on an argv error (stat err %v)", err)
			}
		})
	}
}

// userActivateHome makes a fresh user-scope home carrying the synthetic core
// assets and points HOME at it; the agent directory defaults to <home>/.pi/agent.
func userActivateHome(t *testing.T) (home, settings string) {
	t.Helper()
	isolateEnvironment(t)
	home = activateCheckout(t)
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	return home, filepath.Join(home, ".pi", "agent", "settings.json")
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan activate --user` merges user-scope Pi subagent bindings
func TestActivateUserWritesThenReportsCurrent(t *testing.T) {
	_, settings := userActivateHome(t)
	code, out, errs := runCapture(t, "activate", "--user")
	if code != exitOK || errs != "" {
		t.Fatalf("activate --user = %d, stderr %q", code, errs)
	}
	if want := "activated user settings: wrote " + settings + "\n"; out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	s := readActivatedSettings(t, settings)
	if got := s.Subagents.AgentOverrides["principal-architect"]["model"]; got != "anthropic/claude-fable-5-2" {
		t.Errorf("principal-architect model = %q", got)
	}
	if s.DefaultProvider != "" {
		t.Errorf("defaultProvider = %q, want it left unset", s.DefaultProvider)
	}

	code, out, errs = runCapture(t, "activate", "--user")
	if code != exitOK || errs != "" {
		t.Fatalf("second activate --user = %d, stderr %q", code, errs)
	}
	if want := "user settings already current: " + settings + "\n"; out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
}

func TestActivateUserJSONBeforeOrAfterActivate(t *testing.T) {
	for _, argv := range [][]string{
		{"--json", "activate", "--user"},
		{"activate", "--user", "--json"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			_, settings := userActivateHome(t)
			code, out, errs := runCapture(t, argv...)
			if code != exitOK || errs != "" {
				t.Fatalf("%v = %d, stderr %q", argv, code, errs)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("stdout %q is not JSON: %v", out, err)
			}
			if doc["schema"] != "lotan.activate.user/v1" || doc["settings"] != settings || doc["changed"] != true {
				t.Errorf("document = %v", doc)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan activate --user` merges user-scope Pi subagent bindings
func TestActivateUserRefusesProfileAndRepoScopeRefusesJSON(t *testing.T) {
	_, settings := userActivateHome(t)
	root := activateCheckout(t)
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"user with profile", []string{"activate", "--user", "claude"}, "--user takes no profile"},
		{"repo scope with json after", []string{"--repo", root, "activate", "--json", "claude"}, "--json applies to `activate --user` only"},
		{"repo scope with global json", []string{"--json", "--repo", root, "activate", "claude"}, "--json applies to `activate --user` only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := runCapture(t, tc.argv...)
			if code != exitUsage {
				t.Fatalf("code = %d, want %d", code, exitUsage)
			}
			if out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("stdout %q, stderr %q, want %q", out, errs, tc.want)
			}
			for _, p := range []string{settings, filepath.Join(root, ".pi", "settings.json")} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("%s written on a usage error (stat err %v)", p, err)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan activate --user` merges user-scope Pi subagent bindings
func TestActivateUserRefusalExitsError(t *testing.T) {
	_, settings := userActivateHome(t)
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "activate", "--user")
	if code != exitError || out != "" || !strings.Contains(errs, "settings.json") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	if data, _ := os.ReadFile(settings); string(data) != "{broken" {
		t.Errorf("corrupt settings were modified: %q", data)
	}
}
