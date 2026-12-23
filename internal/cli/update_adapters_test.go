package cli

import (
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
	if c, p := runVerifyJSON(t, repo, false); c != exitOK || !p.OK {
		t.Fatalf("verify after update = %d %+v findings=%v", c, p.Counts, p.Findings)
	}
}
