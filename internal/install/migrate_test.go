package install_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
)

func readString(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func migrate(t *testing.T, layout config.Layout) install.MigrationReport {
	t.Helper()
	rep, err := install.MigrateUserLayout(layout)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func layoutOf(t *testing.T, repo string) config.Layout {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

// commitAgents writes the committed .agents/ settings every seed reads.
func commitAgents(t *testing.T, repo string) {
	t.Helper()
	for rel, content := range map[string]string{
		".agents/lotan.toml":                    "[tracker]\nshape = \"server\"\nserver_host = \"db.local\"\nserver_port = 3307\n",
		".agents/lifecycle.toml":                "deploy_adapter = \".agents/overlay/deploy\"\n",
		".agents/blast-radius.toml":             "patterns = [\"infra/\"]\n",
		".agents/overlay/overlay.toml":          "[personas.committed]\nrole = \"author\"\ntier = \"balanced\"\n",
		".agents/overlay/personas/committed.md": "# Committed\n",
		".agents/overlay/deploy/run.sh":         "#!/bin/sh\n",
	} {
		writeFile(t, filepath.Join(repo, filepath.FromSlash(rel)), content, 0o644)
	}
}

// The migration copies the old user files forward without overwriting,
// snapshots the overlay once, is idempotent, never deletes a source, and seeds
// a committed setting only when no user layer sets it.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#One-time user-layout migration
func TestMigrateUserLayoutCopiesForwardOnce(t *testing.T) {
	home := consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	commitAgents(t, repo)
	layout := layoutOf(t, repo)
	lotan := filepath.Join(home, ".lotan")
	writeFile(t, filepath.Join(lotan, "overlay", "personas", "mine.md"), "# Mine\n", 0o600)
	writeFile(t, filepath.Join(lotan, "overlay", "lifecycle.toml"), "# user lifecycle\n", 0o600)
	writeFile(t, filepath.Join(lotan, "overlay", "config.toml"), "[tracker]\nserver_port = 4000\n", 0o600)
	writeFile(t, filepath.Join(lotan, "lifecycle.toml"), "# old lifecycle\n", 0o600)
	writeFile(t, filepath.Join(lotan, "tiers.toml"), "# old tiers\n", 0o600)
	writeFile(t, filepath.Join(layout.RepoDir, "agy-tiers.toml"), "# old repo agy tiers\n", 0o600)
	writeFile(t, filepath.Join(layout.RepoDir, "overlay", "overlay.toml"), "[personas.legacy]\nrole = \"author\"\ntier = \"balanced\"\n", 0o600)
	writeFile(t, filepath.Join(layout.RepoDir, "overlay", "personas", "legacy.md"), "# Legacy\n", 0o600)
	if err := os.Chmod(layout.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}

	rep := migrate(t, layout)
	snapshot := filepath.Join(lotan, "migrations", "user-scope-default-install", "overlay.orig")
	if rep.Snapshot != snapshot || readString(t, filepath.Join(snapshot, "personas", "mine.md")) != "# Mine\n" {
		t.Fatalf("snapshot = %q, want %s holding the overlay", rep.Snapshot, snapshot)
	}
	for p, want := range map[string]string{
		filepath.Join(lotan, "overlay", "lifecycle.toml"):           "# user lifecycle\n", // never overwritten
		filepath.Join(lotan, "overlay", "tiers.toml"):               "# old tiers\n",
		filepath.Join(layout.RepoLayerDir, "agy-tiers.toml"):        "# old repo agy tiers\n",
		filepath.Join(layout.RepoLayerDir, "personas", "legacy.md"): "# Legacy\n",
		filepath.Join(layout.RepoLayerDir, "blast-radius.toml"):     "patterns = [\"infra/\"]\n",
		filepath.Join(layout.RepoDir, "agy-tiers.toml"):             "# old repo agy tiers\n", // sources stay
		filepath.Join(lotan, "lifecycle.toml"):                      "# old lifecycle\n",
	} {
		if got := readString(t, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// The repository layer already had an overlay (copied from the old
	// per-repository overlay), so the committed one is not seeded.
	if _, err := os.Stat(filepath.Join(layout.RepoLayerDir, "personas", "committed.md")); !os.IsNotExist(err) {
		t.Errorf("committed overlay seeded over a user overlay: %v", err)
	}
	// The deploy adapter is seeded on its own, so the deploy_adapter seed
	// resolves to a directory.
	if got := readString(t, filepath.Join(layout.RepoLayerDir, "deploy", "run.sh")); got != "#!/bin/sh\n" {
		t.Errorf("seeded deploy/run.sh = %q, want the committed adapter", got)
	}
	if got := readString(t, filepath.Join(layout.RepoLayerDir, "lifecycle.toml")); got != "deploy_adapter = \"deploy\"\n" {
		t.Errorf("repo lifecycle = %q, want the deploy seed", got)
	}
	var cfg struct {
		Tracker map[string]any `toml:"tracker"`
	}
	if _, err := toml.Decode(readString(t, filepath.Join(layout.RepoDir, "config.toml")), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Tracker["shape"] != "server" || cfg.Tracker["server_host"] != "db.local" || cfg.Tracker["server_port"] != nil {
		t.Errorf("seeded tracker = %v, want shape and host only (the user layer sets the port)", cfg.Tracker)
	}

	if err := os.WriteFile(filepath.Join(lotan, "overlay", "personas", "mine.md"), []byte("# Changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(layout.RepoLayerDir, "blast-radius.toml")); err != nil {
		t.Fatal(err)
	}
	again := migrate(t, layout)
	if !again.GlobalDone || !again.RepoDone || len(again.Copied) != 0 || again.Snapshot != "" {
		t.Fatalf("second run = %+v, want both parts done and nothing copied", again)
	}
	if readString(t, filepath.Join(snapshot, "personas", "mine.md")) != "# Mine\n" {
		t.Error("the snapshot was retaken")
	}
	if _, err := os.Stat(filepath.Join(layout.RepoLayerDir, "blast-radius.toml")); !os.IsNotExist(err) {
		t.Error("a finished migration seeded again")
	}
}

// With empty user layers a consumer's committed overlay (deploy included) is
// seeded into the repository layer.
func TestMigrateUserLayoutSeedsTheCommittedOverlayWhenEmpty(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	commitAgents(t, repo)
	layout := layoutOf(t, repo)
	rep := migrate(t, layout)
	for _, rel := range []string{"overlay.toml", "personas/committed.md", "deploy/run.sh"} {
		p := filepath.Join(layout.RepoLayerDir, filepath.FromSlash(rel))
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v; want a private seeded copy", rel, info, err)
		}
	}
	seeds := 0
	for _, c := range rep.Copied {
		if c.Seed {
			seeds++
		}
	}
	if seeds != 8 { // 3 overlay files, deploy_adapter, blast radius, 3 tracker keys
		t.Errorf("report = %+v, want every seed reported", rep.Copied)
	}
}

// A committed deploy_adapter without a committed deploy adapter directory is
// not seeded: deploy_adapter = "deploy" would name a missing directory.
func TestMigrateUserLayoutSkipsDeployAdapterWithoutADeployDir(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	commitAgents(t, repo)
	if err := os.RemoveAll(filepath.Join(repo, ".agents", "overlay", "deploy")); err != nil {
		t.Fatal(err)
	}
	layout := layoutOf(t, repo)
	migrate(t, layout)
	if _, err := os.Stat(filepath.Join(layout.RepoLayerDir, "lifecycle.toml")); !os.IsNotExist(err) {
		t.Errorf("deploy_adapter seeded without %s/deploy: %v", layout.RepoLayerDir, err)
	}
}

// The source repository seeds its committed [tracker] shape, host and port,
// and nothing else.
func TestMigrateUserLayoutSourceSeedsOnlyTheTracker(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/tehomio/lotan.git")
	writeFile(t, filepath.Join(repo, "internal", "payload", "gen", "main.go"), "package main\n", 0o644)
	commitAgents(t, repo)
	layout := layoutOf(t, repo)
	if !config.IsLotanSource(layout) {
		t.Fatal("fixture: not the source repository")
	}
	rep := migrate(t, layout)
	for _, c := range rep.Copied {
		if !strings.Contains(c.From, "#tracker.") {
			t.Errorf("the source repository copied %s -> %s", c.From, c.To)
		}
	}
	if len(rep.Copied) != 3 {
		t.Fatalf("copies = %+v, want the three tracker keys", rep.Copied)
	}
	if _, err := os.Stat(layout.RepoLayerDir); !os.IsNotExist(err) {
		t.Errorf("the source repository's user layer was written: %v", err)
	}
}

// A home whose core root would need shell quoting is refused with nothing
// written.
func TestMigrateUserLayoutRefusesAnUnsafeHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a b")
	writeFile(t, filepath.Join(home, ".lotan", "tiers.toml"), "# old\n", 0o600)
	if _, err := install.MigrateUserLayout(config.UserLayout(home)); err == nil || !strings.Contains(err.Error(), home) {
		t.Fatalf("migration = %v, want a refusal naming %s", err, home)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".lotan"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("~/.lotan holds %v (%v), want only the old file", entries, err)
	}
}
