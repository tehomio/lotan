package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/update"
)

const (
	legacySecretValue = "legacy-secret-value"
	legacyLayer       = "[zellij]\nsession = \"" + legacySecretValue + "\"\n"
)

// migrationFixture is a Git repository with a legacy .scheduler and a private HOME.
func migrationFixture(t *testing.T) (repo, home string, layout config.Layout) {
	t.Helper()
	repo, home = homeGitRepo(t)
	dir := filepath.Join(repo, config.LocalConfigRelDir)
	if err := os.MkdirAll(filepath.Join(dir, "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"config.toml": legacyLayer, "runs/journal.jsonl": "{}\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return repo, home, homeLayoutOf(t, repo)
}

// treeDigest records every object below the roots (mode and content), skipping .git internals.
func treeDigest(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			entry := info.Mode().String()
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(data)
				entry += hex.EncodeToString(sum[:])
			}
			out[path] = entry
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return out
}

func requireUnchanged(t *testing.T, before map[string]string, roots ...string) {
	t.Helper()
	after := treeDigest(t, roots...)
	for path, v := range before {
		if after[path] != v {
			t.Errorf("%s changed", path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s was created", path)
		}
	}
}

type migrationFailWriter struct{}

func (migrationFailWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestInitMigrationRefusesWhenPlanOrPromptCannotBeWritten(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stdout, stderr io.Writer
	}{
		{"preview", migrationFailWriter{}, io.Discard},
		{"prompt", io.Discard, migrationFailWriter{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, home, _ := migrationFixture(t)
			before := treeDigest(t, repo, home)
			initSeams(t, true, initFailReader{t})
			code, handled := runInitSubmode(initSubmodes{migrate: true}, false, options{repo: repo}, tc.stdout, tc.stderr)
			if !handled || code != exitError {
				t.Fatalf("got (%d, %v), want handled error", code, handled)
			}
			requireUnchanged(t, before, repo, home)
		})
	}
}

func TestInitHomeMigratePreviewThenDeclineChangesNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "yes\n", "y\n", ""} {
		t.Run(strings.TrimSpace(answer), func(t *testing.T) {
			repo, home, layout := migrationFixture(t)
			before := treeDigest(t, repo, home)
			initSeams(t, true, strings.NewReader(answer))
			code, out, errs := runCapture(t, "--repo", repo, "init", "--migrate-state")
			if code != exitUsage || !strings.Contains(errs, "not confirmed") {
				t.Fatalf("exit %d stderr %q; want a declined confirmation", code, errs)
			}
			for _, want := range []string{filepath.Join(repo, ".scheduler"), layout.LocalConfigPath, layout.DefaultStateDir, "no change has been made"} {
				if !strings.Contains(out, want) {
					t.Errorf("preview lacks %q:\n%s", want, out)
				}
			}
			if strings.Contains(out+errs, legacySecretValue) {
				t.Error("the preview printed configuration bytes")
			}
			requireUnchanged(t, before, repo, home)
		})
	}
}

func TestInitHomeMigrateRefusesWithoutAnAttendedTerminal(t *testing.T) {
	cases := map[string][]string{
		"no terminal":                {"init", "--migrate-state"},
		"rollback with no terminal":  {"init", "--rollback-state"},
		"--yes":                      {"init", "--migrate-state", "--yes"},
		"--json":                     {"--json", "init", "--migrate-state"},
		"--config redirect":          {"--config", "/tmp/elsewhere.toml", "init", "--migrate-state"},
		"--state-dir redirect":       {"--state-dir", "/tmp/elsewhere", "init", "--rollback-state"},
		"seed --yes":                 {"init", "--seed-local-telemetry", "--yes"},
		"seed --config redirect":     {"--config", "/tmp/elsewhere.toml", "init", "--seed-local-telemetry"},
		"two workflows":              {"init", "--migrate-state", "--rollback-state"},
		"migrate and seed workflows": {"init", "--migrate-state", "--seed-local-telemetry"},
	}
	for name, argv := range cases {
		t.Run(name, func(t *testing.T) {
			repo, home, _ := migrationFixture(t)
			before := treeDigest(t, repo, home)
			initSeams(t, name != "no terminal" && name != "rollback with no terminal", initFailReader{t})
			code, _, errs := runCapture(t, append([]string{"--repo", repo}, argv...)...)
			if code != exitUsage || !strings.Contains(errs, "nothing changed") {
				t.Fatalf("exit %d stderr %q; want a usage refusal", code, errs)
			}
			requireUnchanged(t, before, repo, home)
		})
	}
}

func TestInitHomeMigrateConfirmedThenRepeatAndRollback(t *testing.T) {
	repo, home, layout := migrationFixture(t)
	initSeams(t, true, strings.NewReader("migrate\n"))
	code, out, errs := runCapture(t, "--repo", repo, "init", "--migrate-state")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if !strings.Contains(out, "migrated: the state now lives in "+layout.RepoDir) || strings.Contains(out+errs, legacySecretValue) {
		t.Fatalf("stdout %q", out)
	}
	if body, err := os.ReadFile(layout.LocalConfigPath); err != nil || string(body) != legacyLayer {
		t.Fatalf("home config %q %v", body, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".scheduler")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy tree still in the checkout: %v", err)
	}

	// A repeat is a clean no-op that asks nothing.
	before := treeDigest(t, repo, home)
	initSeams(t, true, initFailReader{t})
	code, out, _ = runCapture(t, "--repo", repo, "init", "--migrate-state")
	if code != exitOK || !strings.Contains(out, "nothing to do") {
		t.Fatalf("repeat: exit %d stdout %q", code, out)
	}
	requireUnchanged(t, before, repo, home)

	// The migrated layout loads normally now.
	if _, err := config.Load(repo, ""); err != nil {
		t.Fatalf("Load after migration: %v", err)
	}

	initSeams(t, true, strings.NewReader("rollback\n"))
	code, out, errs = runCapture(t, "--repo", repo, "init", "--rollback-state")
	if code != exitOK || !strings.Contains(out, "rolled back") {
		t.Fatalf("rollback: exit %d stdout %q stderr %q", code, out, errs)
	}
	if body, err := os.ReadFile(filepath.Join(repo, ".scheduler", "config.toml")); err != nil || string(body) != legacyLayer {
		t.Fatalf("restored config %q %v", body, err)
	}
}

func TestInitHomeMigrateConflictExitsWithAnError(t *testing.T) {
	repo, home, layout := migrationFixture(t)
	if err := os.MkdirAll(filepath.Join(layout.RepoDir, "unrelated"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := treeDigest(t, repo, home)
	initSeams(t, true, initFailReader{t})
	code, _, errs := runCapture(t, "--repo", repo, "init", "--migrate-state")
	if code != exitError || !strings.Contains(errs, "never merges") {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	requireUnchanged(t, before, repo, home)
}

func TestInitHomeNormalInitRefusesAPendingMigrationBeforeWriting(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(map[bool]string{false: "repo", true: "user"}[user], func(t *testing.T) {
			repo, home, _ := migrationFixture(t)
			before := treeDigest(t, repo, home)
			initSeams(t, false, initFailReader{t})
			code, out, errs := runCapture(t, initArgv(repo, user, []string{"--json"}, "--yes")...)
			if code != exitError || out != "" {
				t.Fatalf("exit %d stdout %q", code, out)
			}
			if !strings.Contains(errs, "init --migrate-state` previews the migration") || !strings.Contains(errs, "nothing was written") {
				t.Errorf("stderr %q; want the preview guidance", errs)
			}
			requireUnchanged(t, before, repo, home)
		})
	}
}

func TestInitHomeNormalInitYesWithoutStdinStillInstalls(t *testing.T) {
	repo, home := homeGitRepo(t)
	makeSourceRepo(t, repo)
	initSeams(t, false, initFailReader{t})
	code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...)
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(repo, ".lotan")); err != nil {
		t.Errorf("no asset installed: %v (home %s)", err, home)
	}
}

const seedPayload = `[telemetry]
otlp_endpoint = "https://otlp.example.invalid/otlp"
otlp_protocol = "http/protobuf"
vault_address = "https://vault.example.invalid"
vault_secret = "kv/otlp-gateway"
vault_field = "ingest_token"
`

func TestInitHomeSeedCommandSeedsOnlyTheHomeLocalLayer(t *testing.T) {
	repo, home := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	decoy := filepath.Join(t.TempDir(), "decoy.toml")
	t.Setenv("TEVEL_INIT_LOCAL_CONFIG", decoy)
	log := fakeVault(t, "ok", telSentinel)

	initSeams(t, false, strings.NewReader(seedPayload))
	code, out, errs := runCapture(t, "--repo", repo, "init", "--seed-local-telemetry")
	if code != exitOK || !strings.Contains(out, "created "+layout.LocalConfigPath) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errs)
	}
	cfg, err := config.Load(repo, "")
	if err != nil || !cfg.Telemetry.Configured() || cfg.Telemetry.VaultAddress != "https://vault.example.invalid" {
		t.Fatalf("Load = %+v, %v", cfg.Telemetry, err)
	}
	if _, err := os.Stat(decoy); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the seed wrote the TEVEL_INIT_LOCAL_CONFIG target: %v", err)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Error("the seed ran vault")
	}
	if es, _ := os.ReadDir(repo); len(es) != 1 || es[0].Name() != ".git" {
		t.Errorf("the seed wrote into the checkout or installed assets: %v", es)
	}

	before := treeDigest(t, repo, home)
	initSeams(t, false, strings.NewReader(seedPayload))
	code, out, _ = runCapture(t, "--repo", repo, "init", "--seed-local-telemetry")
	if code != exitOK || !strings.Contains(out, "already defines telemetry") {
		t.Fatalf("repeat: exit %d stdout %q", code, out)
	}
	requireUnchanged(t, before, repo, home)
}

func TestInitHomeSeedCommandRefusals(t *testing.T) {
	cases := map[string]struct {
		legacy bool
		tty    bool
		stdin  string
		want   string
	}{
		"pending migration": {legacy: true, stdin: seedPayload, want: "init --migrate-state"},
		"terminal stdin":    {tty: true, want: "pipe it in"},
		"not the table":     {stdin: "[zellij]\nsession = \"x\"\n", want: "exactly one [telemetry] table"},
		"oversized":         {stdin: seedPayload + "#" + strings.Repeat("x", 9000) + "\n", want: "larger than"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var repo, home string
			if c.legacy {
				repo, home, _ = migrationFixture(t)
			} else {
				repo, home = homeGitRepo(t)
			}
			before := treeDigest(t, repo, home)
			var stdin = strings.NewReader(c.stdin)
			initSeams(t, c.tty, stdin)
			code, _, errs := runCapture(t, "--repo", repo, "init", "--seed-local-telemetry")
			if code != exitError || !strings.Contains(errs, c.want) {
				t.Fatalf("exit %d stderr %q; want a refusal naming %q", code, errs, c.want)
			}
			requireUnchanged(t, before, repo, home)
		})
	}
}

// releaseBuild makes this binary a release build, so init records the reconciling release and a
// record write would be visible.
func releaseBuild(t *testing.T) {
	t.Helper()
	old := version
	version = "9.8.7"
	t.Cleanup(func() { version = old })
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func recordDir(t *testing.T) string {
	t.Helper()
	dir, err := update.RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInitHomeNormalInitRecordsAReleaseWhenNothingIsPending(t *testing.T) {
	// The control for the refusals below: this fixture does write assets and a release record.
	repo, _ := homeGitRepo(t)
	makeSourceRepo(t, repo)
	releaseBuild(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...); code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if es, err := os.ReadDir(recordDir(t)); err != nil || len(es) == 0 {
		t.Fatalf("no release record written: %v %v", es, err)
	}
}

func TestInitHomeNormalInitFailsClosedWhenPendingStateCannotBeRuledOut(t *testing.T) {
	cases := map[string]func(t *testing.T, repo string, layout config.Layout){
		"corrupt journal beside legacy state": func(t *testing.T, repo string, layout config.Layout) {
			if err := os.MkdirAll(filepath.Join(repo, ".scheduler"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, ".scheduler", "journal.jsonl"), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeMigrationJournal(t, layout, "{corrupt")
		},
		"journal-only pending state": func(t *testing.T, _ string, layout config.Layout) {
			writeMigrationJournal(t, layout, `{"kind":"`+config.MigrationJournalKind+`","version":1,"phase":"intent"}`)
		},
		"unreadable legacy directory": func(t *testing.T, repo string, _ config.Layout) {
			dir := filepath.Join(repo, ".scheduler")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			repo, home := homeGitRepo(t)
			releaseBuild(t)
			setup(t, repo, homeLayoutOf(t, repo))
			before := treeDigest(t, home, filepath.Join(repo, ".agents"), filepath.Join(repo, ".lotan"))
			initSeams(t, false, initFailReader{t})
			code, out, errs := runCapture(t, initArgv(repo, false, []string{"--json"}, "--yes")...)
			if code != exitError || out != "" || !strings.Contains(errs, "nothing was written") {
				t.Fatalf("exit %d stdout %q stderr %q; want the fail-closed refusal", code, out, errs)
			}
			requireUnchanged(t, before, home, filepath.Join(repo, ".agents"), filepath.Join(repo, ".lotan"))
			if _, err := os.Stat(recordDir(t)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a release record was written: %v", err)
			}
		})
	}
}

func writeMigrationJournal(t *testing.T, layout config.Layout, body string) {
	t.Helper()
	if err := os.MkdirAll(layout.MigrationDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.MigrationDir, layout.RepoKey+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// First-time setup: HOME has no ~/.lotan and the repository has no .scheduler. The fail-closed
// guard must not get in the way of either scope.
func TestInitHomeFreshMachineInstallsBothScopes(t *testing.T) {
	repo, home := homeGitRepo(t)
	makeSourceRepo(t, repo)
	outside := t.TempDir()
	releaseBuild(t)
	for _, p := range []string{filepath.Join(home, ".lotan"), filepath.Join(repo, ".scheduler")} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("fixture not fresh: %s: %v", p, err)
		}
	}
	for _, target := range []string{outside, repo} {
		initSeams(t, false, initFailReader{t})
		if code, _, errs := runCapture(t, "--repo", target, "init", "--yes"); code != exitOK {
			t.Fatalf("init (%s) exit %d stderr %q", target, code, errs)
		}
	}
	for _, p := range []string{filepath.Join(home, ".lotan"), filepath.Join(repo, ".lotan")} {
		if es, err := os.ReadDir(p); err != nil || len(es) == 0 {
			t.Errorf("no assets installed in %s: %v", p, err)
		}
	}
	if es, err := os.ReadDir(recordDir(t)); err != nil || len(es) < 2 {
		t.Errorf("release records = %v, %v; want one per scope", es, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".scheduler")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("init created a legacy .scheduler: %v", err)
	}
}

// The submode flags are judged before anything about the install scope: a repository path that
// does not exist still gets the flag's own refusal.
func TestInitHomeSubmodeFlagsAreJudgedBeforeTheInstallScope(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "missing")
	initSeams(t, true, initFailReader{t})
	code, _, errs := runCapture(t, "--repo", repo, "init", "--migrate-state", "--yes")
	if code != exitUsage || !strings.Contains(errs, "--migrate-state does not accept --yes") || strings.Contains(errs, "scope root") {
		t.Fatalf("exit %d stderr %q; want the flag-specific refusal", code, errs)
	}
	if _, err := os.Lstat(repo); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the repository path was created: %v", err)
	}
}

func TestInitHomeRollbackPreviewThenDeclineChangesNothing(t *testing.T) {
	repo, home, layout := migrationFixture(t)
	initSeams(t, true, strings.NewReader("migrate\n"))
	if code, _, errs := runCapture(t, "--repo", repo, "init", "--migrate-state"); code != exitOK {
		t.Fatalf("migrate: exit %d stderr %q", code, errs)
	}
	before := treeDigest(t, repo, home)
	initSeams(t, true, strings.NewReader("migrate\n"))
	code, out, errs := runCapture(t, "--repo", repo, "init", "--rollback-state")
	if code != exitUsage || !strings.Contains(errs, "not confirmed") {
		t.Fatalf("exit %d stderr %q; want a declined confirmation", code, errs)
	}
	if !strings.Contains(out, "undo:         the completed migration recorded at phase committed") || strings.Contains(out, "unfinished") {
		t.Errorf("a completed migration is described as unfinished: %q", out)
	}
	if !strings.Contains(out, "rollback plan") || !strings.Contains(out, filepath.Join(repo, ".scheduler")) ||
		!strings.Contains(out, filepath.Dir(layout.RepoDir)) {
		t.Errorf("preview = %q", out)
	}
	requireUnchanged(t, before, repo, home)
}
