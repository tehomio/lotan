package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
)

// TestUpdateAssetsOnlyRestoresUserRenderedAdaptersAndConsumerRenders verifies
// that `update --assets-only` restores damaged user-scope rendered adapters and
// re-renders registered consumer repositories without touching the checkout.
func TestUpdateAssetsOnlyRestoresUserRenderedAdaptersAndConsumerRenders(t *testing.T) {
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	repo, home := verifyEnv(t)
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	writeStatusTiersFile(t, repo, "README.md", "hello\n")
	updateGit(t, repo, "add", "-A")
	updateGit(t, repo, "commit", "--quiet", "-m", "init")
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	userCore := config.UserLayout(home).UserCoreRoot
	userAdapter := filepath.Join(userCore, "rendered", ".agents", "skills", "lotan-build", "SKILL.md")
	if err := os.WriteFile(userAdapter, []byte(adapters.GeneratedMarker+"\nstale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	consumerAdapter := filepath.Join(layout.RepoDir, config.RenderedDirName, ".agents", "skills", "lotan-build", "SKILL.md")
	if err := os.Remove(consumerAdapter); err != nil {
		t.Fatal(err)
	}
	renderedSettings := filepath.Join(layout.RepoDir, config.RenderedDirName, ".pi", "settings.json")
	handEditFirstBinding(t, renderedSettings)

	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || !d.Installed || !d.OK {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if b, err := os.ReadFile(userAdapter); err != nil || strings.Contains(string(b), "stale") {
		t.Fatalf("user rendered adapter not restored: err=%v body=%q", err, b)
	}
	if _, err := os.Stat(consumerAdapter); err != nil {
		t.Fatalf("consumer rendered adapter not re-rendered: %v", err)
	}
	if !strings.Contains(errs, "activation: replaced 1 model binding(s) in "+renderedSettings) || !strings.Contains(errs, "anthropic/hand-picked") {
		t.Errorf("stderr %q does not report the replaced consumer binding", errs)
	}
	if backups, _ := filepath.Glob(renderedSettings + ".bak-*"); len(backups) != 1 {
		t.Errorf("backups = %v, want one beside %s", backups, renderedSettings)
	}
	if c, p := runVerifyJSON(t, repo, false); c != exitOK || !p.OK {
		t.Fatalf("verify after update = %d %+v findings=%v", c, p.Counts, p.Findings)
	}
}

// handEditFirstBinding rewrites the model of the alphabetically first
// subagents.agentOverrides entry in the settings file at path to
// "anthropic/hand-picked", as a person editing the file by hand would.
func handEditFirstBinding(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	table := doc["subagents"].(map[string]any)["agentOverrides"].(map[string]any)
	first := ""
	for k := range table {
		if first == "" || k < first {
			first = k
		}
	}
	table[first].(map[string]any)["model"] = "anthropic/hand-picked"
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
}
