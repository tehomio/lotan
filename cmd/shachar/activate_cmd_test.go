package main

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
