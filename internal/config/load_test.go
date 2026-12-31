package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/testutil"
)

// isolateEnv clears the two environment overrides for the duration of a
// test. Without it a developer who exports LOTAN_WORKER_CMD in
// their shell gets a different suite from CI — and the tests that DO exercise
// those variables set them explicitly.
func isolateEnv(t *testing.T) {
	t.Helper()
	t.Setenv(ConfigPathEnv, "")
	t.Setenv(WorkerCmdEnv, "")
	t.Setenv(EnvTrackerIdentity, "")
}

// privateTempHome is a fresh directory fit to be a HOME: t.TempDir is 0777 before the umask, and
// the private-path walk refuses a home that group or others can write.
func privateTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

// newRepo makes a temp directory standing in for a repository root.
//
// It also gives the test a private temporary HOME, so the layout's home-local
// paths never touch the real ~/.lotan. A test that already chose its own
// HOME keeps it; only the suite-wide default (see TestMain) is replaced.
func newRepo(t *testing.T) string {
	t.Helper()
	isolateEnv(t)
	if os.Getenv("HOME") == suiteHome {
		t.Setenv("HOME", privateTempHome(t))
	}
	return t.TempDir()
}

// write puts body at root/relative, creating parents. The legacy local-layer
// path (LocalConfigRelPath) is the one exception: Load no longer reads it, so
// a body written "there" lands in the layout's home-local layer instead, with
// the private modes the loader requires. That keeps the many layering cases
// below about layering rather than about where the layer lives.
func write(t *testing.T, root, relative, body string) {
	t.Helper()
	if relative == LocalConfigRelPath {
		writeHomeLayer(t, root, body)
		return
	}
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// homeLayerPath is where root's home-local config layer lives under the
// current (test) HOME.
func homeLayerPath(t *testing.T, root string) string {
	t.Helper()
	layout, err := ResolveLayout(root)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", root, err)
	}
	return layout.LocalConfigPath
}

// writeHomeLayer writes body as root's home-local layer: private directories
// (0700) and a 0600 file, as the loader's trust check demands.
func writeHomeLayer(t *testing.T, root, body string) {
	t.Helper()
	path := homeLayerPath(t, root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// loadNeutral is the shorthand nearly every case below wants: one committed
// layer holding the TOML under test.
func loadNeutral(t *testing.T, body string) (Config, error) {
	t.Helper()
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, body)
	return Load(repo, "")
}

// loadLocal is loadNeutral for a local-only key: one home-local layer holding
// the TOML under test.
func loadLocal(t *testing.T, body string) (Config, error) {
	t.Helper()
	repo := newRepo(t)
	write(t, repo, LocalConfigRelPath, body)
	return Load(repo, "")
}

// mustLoadLocal is mustLoad over the home-local layer.
func mustLoadLocal(t *testing.T, body string) Config {
	t.Helper()
	cfg, err := loadLocal(t, body)
	if err != nil {
		t.Fatalf("Load(local %q): %v", body, err)
	}
	return cfg
}

// mustRefuseLocal is mustRefuse over the home-local layer.
func mustRefuseLocal(t *testing.T, body, want string) string {
	t.Helper()
	_, err := loadLocal(t, body)
	if err == nil {
		t.Fatalf("Load(local %q) was accepted, want a refusal naming %q", body, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Load(local %q) error = %q, want it to name %q", body, err, want)
	}
	if !errors.Is(err, errs.ErrConfig) || !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("refusal is not a config error: %v", err)
	}
	return err.Error()
}

// mustLoad fails the test if the TOML is refused.
func mustLoad(t *testing.T, body string) Config {
	t.Helper()
	cfg, err := loadNeutral(t, body)
	if err != nil {
		t.Fatalf("Load(%q): %v", body, err)
	}
	return cfg
}

// mustRefuse fails the test unless the TOML is refused with a message
// containing want, and unless that refusal is a config error.
func mustRefuse(t *testing.T, body, want string) string {
	t.Helper()
	_, err := loadNeutral(t, body)
	if err == nil {
		t.Fatalf("Load(%q) was accepted, want a refusal naming %q", body, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Load(%q) error = %q, want it to name %q", body, err, want)
	}
	if !errors.Is(err, errs.ErrConfig) || !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("refusal is not a config error: %v", err)
	}
	return err.Error()
}

// ── layering ───────────────────────────────────────────────────────────

func TestDefaultsApplyWithNoConfigAtAll(t *testing.T) {
	repo := newRepo(t)
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// Compared against the whole default-constructed Config rather than a
	// list of field assertions, so a default drift in ANY field fails here.
	// The one deliberate difference: Load resolves [usage] auth_file's "~"
	// (tevel-m9zu6.126), DefaultConfig keeps the literal default spelling.
	want := DefaultConfig(repo)
	// Load replaces the fixture state dir with the home layout's default.
	want.StateDir = mustLayout(t, repo).DefaultStateDir
	want.Usage.AuthFile = home + "/.pi/agent/auth.json"
	// validateUsage resolves the default auth key (tevel-9w03x5.5).
	want.Usage.AuthKey = "anthropic"
	want.Usage.AuthKeys = []string{"anthropic"}
	want.Usage.ProviderWeights = map[string]int{"anthropic": 1}
	// Load resolves an unset mode to drains and clears the retired keys.
	want.Selection.Mode = SelectionModeDrains
	want.Selection.IncludeLabels = nil
	want.Selection.RequireDomain = false
	want.Fleets = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Load with no config = %+v, want %+v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Configuration environment variables and runtime defaults
func TestTheWorkerCommandEnvVarWinsOverEveryFile(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, LocalConfigRelPath, "[worker]\ncommand = [\"from-file\"]\n")
	t.Setenv(WorkerCmdEnv, "agent --flag '/build x'")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"agent", "--flag", "/build x"}
	if !reflect.DeepEqual([]string(cfg.Worker.Command), want) {
		t.Fatalf("worker.command = %q, want %q", cfg.Worker.Command, want)
	}
}

func TestAnUnterminatedQuoteInTheWorkerCommandEnvVarNamesTheVariable(t *testing.T) {
	repo := newRepo(t)
	t.Setenv(WorkerCmdEnv, `agent "unterminated`)
	_, err := Load(repo, "")
	if err == nil {
		t.Fatal("Load accepted an unterminated quote")
	}
	if !strings.Contains(err.Error(), WorkerCmdEnv) {
		t.Fatalf("error = %q, want it to name %s", err, WorkerCmdEnv)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("error is not a config error: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Configuration environment variables and runtime defaults
func TestTheConfigPathEnvVarLayersAboveTheFilesAndBelowAnExplicitOne(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[zellij]\ntitle_max_length = 1\n")
	write(t, repo, LocalConfigRelPath, "[zellij]\ntitle_max_length = 2\n")

	envPath := filepath.Join(t.TempDir(), "env.toml")
	if err := os.WriteFile(envPath, []byte("[zellij]\ntitle_max_length = 3\n"), 0o644); err != nil {
		t.Fatalf("write env layer: %v", err)
	}
	t.Setenv(ConfigPathEnv, envPath)

	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Zellij.TitleMaxLength != 3 {
		t.Fatalf("title_max_length = %d, want the %s layer's 3", cfg.Zellij.TitleMaxLength, ConfigPathEnv)
	}

	explicitPath := filepath.Join(t.TempDir(), "explicit.toml")
	if err := os.WriteFile(explicitPath, []byte("[zellij]\ntitle_max_length = 4\n"), 0o644); err != nil {
		t.Fatalf("write explicit layer: %v", err)
	}
	cfg, err = Load(repo, explicitPath)
	if err != nil {
		t.Fatalf("Load with explicit: %v", err)
	}
	if cfg.Zellij.TitleMaxLength != 4 {
		t.Fatalf("title_max_length = %d, want the explicit layer's 4", cfg.Zellij.TitleMaxLength)
	}
}

// TestAnUnresolvableTildeInTheConfigEnvVarIsRefused pins
// requireExpandableConfigEnv, which had no test of its own.
//
// The failure it guards is SILENT without it: expandUser
// cannot resolve "~nosuchuser", LayerPaths has no way to report that, so the
// path goes through unexpanded, os.Stat finds nothing, and the layer is
// skipped — no error, and configuration that never loaded, while the
// interpreter raises. LayerPaths returns []string (a signature later
// packages are built against), so the check lives in Load instead.
func TestAnUnresolvableTildeInTheConfigEnvVarIsRefused(t *testing.T) {
	repo := newRepo(t)
	for _, value := range []string{"~nosuchuser_zz/c.toml", "~nosuchuser_zz", "~~/c.toml"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(ConfigPathEnv, value)
			_, err := Load(repo, "")
			if err == nil {
				t.Fatalf("Load accepted %s=%q; the layer would be silently skipped",
					ConfigPathEnv, value)
			}
			if !strings.Contains(err.Error(), `only "~" and "~/..." are expanded`) {
				t.Errorf("error = %q, want the expansion-scope message", err)
			}
			if !strings.Contains(err.Error(), ConfigPathEnv) {
				t.Errorf("error = %q, want it to name %s", err, ConfigPathEnv)
			}
			if !errors.Is(err, errs.ErrConfig) || !errors.Is(err, errs.ErrScheduler) {
				t.Errorf("error is not a config error: %v", err)
			}
		})
	}

	// The complement: a resolvable tilde is expanded and layered normally, so
	// the guard cannot be satisfied by refusing every "~".
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "env.toml"),
		[]byte("[zellij]\nmax_panes = 7\n"), 0o644); err != nil {
		t.Fatalf("write env layer: %v", err)
	}
	// The double slash is deliberate: it is the shape that used to discard
	// the home directory outright and stat "/env.toml" instead.
	t.Setenv(ConfigPathEnv, "~//env.toml")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load with a resolvable ~ layer: %v", err)
	}
	if cfg.Zellij.MaxPanes != 7 {
		t.Fatalf("max_panes = %d, want the ~ layer's 7 — the layer was skipped, "+
			"which is the silent failure this guard exists to prevent", cfg.Zellij.MaxPanes)
	}
}

func TestAnExplicitConfigFileThatIsMissingIsFatalButAStandardLayerIsNot(t *testing.T) {
	repo := newRepo(t)
	// Neither standard layer exists, and that is fine.
	if _, err := Load(repo, ""); err != nil {
		t.Fatalf("Load with no layers at all: %v", err)
	}
	missing := filepath.Join(repo, "nope.toml")
	_, err := Load(repo, missing)
	if err == nil {
		t.Fatal("Load accepted an explicit config file that does not exist")
	}
	if !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), missing) {
		t.Fatalf("error = %q, want it to say not found and name the path", err)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("error is not a config error: %v", err)
	}
}

func TestADirectoryWhereAConfigFileBelongsIsSkippedNotRead(t *testing.T) {
	repo := newRepo(t)
	// is_file() is false for a directory; a stray `.agents/lotan.toml/`
	// must not become an unreadable-file error.
	if err := os.MkdirAll(filepath.Join(repo, NeutralConfigRelPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := Load(repo, ""); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

// TestInvalidTOMLDoesNotLeakTheValue pins that a parse failure reports
// POSITION ONLY.
//
// BurntSushi's ParseError stringifies to the offending key path and the first
// bare token of its VALUE. [worker.env] is where credentials go, and an
// unquoted value is precisely the mistake that produces a parse error, so
// `%v` put the first token of a secret into terminal scrollback and CI logs
// on the one path guaranteed to run for a malformed config.
//
// This asserts GO'S OWN output (see tomlFailure). The property under test is
// that the value is gone and a usable position survives.
func TestInvalidTOMLDoesNotLeakTheValue(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[worker.env]\nGITHUB_TOKEN = ghp_S3cretValue123 trailing\n")
	_, err := Load(repo, "")
	if err == nil {
		t.Fatal("Load accepted invalid TOML")
	}
	for _, secret := range []string{"ghp", "S3cret", "ghp_S3cretValue123"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal leaks value content %q:\n%s", secret, err)
		}
	}
	// It must still be actionable: the file and the position stay.
	for _, want := range []string{filepath.Base(NeutralConfigRelPath), "line 2", "column 16"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal = %q, want it to contain %q", err, want)
		}
	}
}

func TestStateDirDefaultsBesideTheRepoAndCanBeMoved(t *testing.T) {
	repo := newRepo(t)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := mustLayout(t, repo).DefaultStateDir; cfg.StateDir != want {
		t.Fatalf("state_dir = %q, want the home layout's default %q", cfg.StateDir, want)
	}

	if got := mustLoadLocal(t, "state_dir = \"var/sched\"\n").StateDir; !strings.HasSuffix(got, "/var/sched") {
		t.Errorf("relative state_dir = %q, want it joined onto the repo root", got)
	}
	if got := mustLoadLocal(t, "state_dir = \"/srv/sched\"\n").StateDir; got != "/srv/sched" {
		t.Errorf("absolute state_dir = %q", got)
	}
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	if got := mustLoadLocal(t, "state_dir = \"~/sched\"\n").StateDir; got != filepath.Join(home, "sched") {
		t.Errorf("~ state_dir = %q", got)
	}
	mustRefuseLocal(t, "state_dir = 3\n", "state_dir must be a string")
}

// ── strictness ─────────────────────────────────────────────────────────

// ── every named refusal ────────────────────────────────────────────────

func TestPollIntervalRefusals(t *testing.T) {
	for _, literal := range []string{"-1", "nan", "inf", "-inf"} {
		mustRefuse(t, "poll_interval_seconds = "+literal+"\n",
			"poll_interval_seconds must be a finite")
	}
	mustRefuse(t, "poll_interval_seconds = 3e10\n", "poll_interval_seconds must be at most")
	mustRefuse(t, "poll_interval_seconds = 86401\n", "poll_interval_seconds must be at most")

	// The boundary is INCLUSIVE, and 0 is a policy ("tick as fast as you
	// can"), not a mistake.
	if got := mustLoad(t, "poll_interval_seconds = 0\n").PollIntervalSeconds; got != 0 {
		t.Errorf("poll_interval_seconds = %v, want 0 accepted", got)
	}
	if got := mustLoad(t, "poll_interval_seconds = 86400\n").PollIntervalSeconds; got != MaxSleepSeconds {
		t.Errorf("poll_interval_seconds = %v, want the inclusive bound accepted", got)
	}
	if got := mustLoad(t, "poll_interval_seconds = 60\n").PollIntervalSeconds; got != 60 {
		t.Errorf("poll_interval_seconds = %v", got)
	}
}

func TestStallRefusals(t *testing.T) {
	// settle_seconds is SLEPT ON, so sign and magnitude both matter.
	for _, literal := range []string{"-1", "nan", "inf", "-inf"} {
		mustRefuse(t, "[stall]\nsettle_seconds = "+literal+"\n", "stall.settle_seconds must be a finite")
	}
	mustRefuse(t, "[stall]\nsettle_seconds = 86401\n", "stall.settle_seconds must be at most")
	if got := mustLoad(t, "[stall]\nsettle_seconds = 0\n").Stall.SettleSeconds; got != 0 {
		t.Errorf("settle_seconds = %v, want 0 accepted", got)
	}

	// grace_seconds is only COMPARED, so only non-finiteness is refused.
	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuse(t, "[stall]\ngrace_seconds = "+literal+"\n", "stall.grace_seconds must be a finite")
	}
	for _, literal := range []string{"0", "-1", "1e9"} {
		if _, err := loadNeutral(t, "[stall]\ngrace_seconds = "+literal+"\n"); err != nil {
			t.Errorf("grace_seconds = %s was refused: %v", literal, err)
		}
	}
}

func TestFirstReportGraceSeconds(t *testing.T) {
	if got := DefaultStall().FirstReportGraceSeconds; got != 180 {
		t.Errorf("default = %v, want 180", got)
	}
	// Only compared, never slept on: 0 and a negative both load as written
	// and read as the off switch (stallGrace's `first > 0` guard).
	for literal, want := range map[string]float64{"60": 60, "0": 0, "-1": -1} {
		if got := mustLoad(t, "[stall]\nfirst_report_grace_seconds = "+literal+"\n").Stall.FirstReportGraceSeconds; got != want {
			t.Errorf("first_report_grace_seconds = %s loaded %v, want %v", literal, got, want)
		}
	}
	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuse(t, "[stall]\nfirst_report_grace_seconds = "+literal+"\n", "stall.first_report_grace_seconds must be a finite")
	}
	mustRefuse(t, "[stall]\nfirst_report_grace_secondz = 5\n", "first_report_grace_secondz")
}

func TestCompactRefusals(t *testing.T) {
	mustRefuseLocal(t, "[compact]\ntoken_threshold = -1\n", "compact.token_threshold must not be negative")
	if got := mustLoadLocal(t, "[compact]\ntoken_threshold = 0\n").Compact.TokenThreshold; got != 0 {
		t.Errorf("token_threshold = %d, want 0 accepted", got)
	}
	for _, key := range []string{"settle_poll_seconds", "settle_timeout_seconds"} {
		for _, literal := range []string{"-1", "nan", "inf"} {
			mustRefuseLocal(t, "[compact]\n"+key+" = "+literal+"\n", "compact."+key+" must be a finite")
		}
		mustRefuseLocal(t, "[compact]\n"+key+" = 86401\n", "compact."+key+" must be at most")
	}
	// cooldown_seconds is compared, never slept on: only non-finite fails.
	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuseLocal(t, "[compact]\ncooldown_seconds = "+literal+"\n", "compact.cooldown_seconds must be a finite")
	}
	for _, literal := range []string{"0", "-1", "1e9"} {
		if _, err := loadLocal(t, "[compact]\ncooldown_seconds = "+literal+"\n"); err != nil {
			t.Errorf("cooldown_seconds = %s was refused: %v", literal, err)
		}
	}
}

func TestGuardrailsRefusals(t *testing.T) {
	for _, literal := range []string{"0", "-1"} {
		mustRefuseLocal(t, "[guardrails]\ndead_worker_attempts = "+literal+"\n",
			"guardrails.dead_worker_attempts must be at least 1")
	}
	if got := mustLoadLocal(t, "[guardrails]\ndead_worker_attempts = 1\n").Guardrails.DeadWorkerAttempts; got != 1 {
		t.Errorf("dead_worker_attempts = %d, want 1 accepted", got)
	}
	mustRefuseLocal(t, "[guardrails]\ndead_worker_attempts = 1.5\n",
		`"guardrails.dead_worker_attempts"): incompatible types`)

	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuseLocal(t, "[guardrails]\ndead_worker_grace_seconds = "+literal+"\n",
			"guardrails.dead_worker_grace_seconds must be a finite")
	}
	for _, literal := range []string{"0", "-1"} {
		cfg := mustLoadLocal(t, "[guardrails]\ndead_worker_grace_seconds = "+literal+"\n")
		if cfg.Guardrails.DeadWorkerGraceSeconds > 0 {
			t.Errorf("dead_worker_grace_seconds = %v", cfg.Guardrails.DeadWorkerGraceSeconds)
		}
	}

	// These two are STRICTER on sign than their duration neighbours: there
	// is no such thing as -512 MiB available.
	for _, literal := range []string{"-1", "nan", "inf"} {
		mustRefuseLocal(t, "[guardrails]\nmin_memory_available_mb = "+literal+"\n",
			"guardrails.min_memory_available_mb must be a finite, non-negative")
		mustRefuseLocal(t, "[guardrails]\nmax_memory_pressure = "+literal+"\n",
			"guardrails.max_memory_pressure must be a finite, non-negative")
	}
	mustRefuseLocal(t, "[guardrails]\nmax_memory_pressure = 101\n",
		"guardrails.max_memory_pressure must be at most 100")
	for _, literal := range []string{"0", "100"} {
		if _, err := loadLocal(t, "[guardrails]\nmax_memory_pressure = "+literal+"\n"); err != nil {
			t.Errorf("max_memory_pressure = %s was refused: %v", literal, err)
		}
	}
	if _, err := loadLocal(t, "[guardrails]\nmin_memory_available_mb = 0\n"); err != nil {
		t.Errorf("min_memory_available_mb = 0 was refused: %v", err)
	}
}

func TestWorkerLimitsRefusals(t *testing.T) {
	mustRefuseLocal(t, "[worker.limits]\nreserve_cores = -1\n", "worker.limits.reserve_cores must not be negative")
	if got := mustLoadLocal(t, "[worker.limits]\nreserve_cores = 0\n").Worker.Limits.ReserveCores; got != 0 {
		t.Errorf("reserve_cores = %d, want 0 accepted", got)
	}

	// The range is the INCREMENT's, so the floor is 0 and not -20.
	for _, nice := range []string{"-21", "-20", "-1", "20", "25"} {
		mustRefuseLocal(t, "[worker.limits]\nnice = "+nice+"\n", "worker.limits.nice must be between 0 and 19")
	}
	for _, nice := range []string{"0", "19"} {
		if _, err := loadLocal(t, "[worker.limits]\nnice = "+nice+"\n"); err != nil {
			t.Errorf("nice = %s was refused: %v", nice, err)
		}
	}
	// The message and the bound have to agree about what the field IS.
	message := mustRefuseLocal(t, "[worker.limits]\nnice = -5\n", "worker.limits.nice")
	for _, want := range []string{"INCREMENT", "os.nice()", "between 0 and 19"} {
		if !strings.Contains(message, want) {
			t.Errorf("nice refusal does not say %q: %s", want, message)
		}
	}
}

// validMemorySizes is every shape the shared size pattern accepts.
var validMemorySizes = []string{"8G", "512M", "1048576", "max", "", "1.5G", "8g"}

// zeroMemorySizes is the shape only ONE key may carry, spelled four ways —
// the refusal is on the VALUE, not the spelling, so "0G" must not step
// around a check written as value == "0".
var zeroMemorySizes = []string{"0", "0.0", "0G", "00"}

func TestWorkerLimitsMemorySizes(t *testing.T) {
	badValues := []string{
		"8 gigs",
		"80%", // systemd accepts a percentage; this repo's pattern does not
		"１G",  // fullwidth digit — a Unicode-aware \d would accept it, [0-9] is not
		"٨G",  // Arabic-Indic digit — the same hole, another script
		"8Ｇ",  // fullwidth suffix — the same hole on the SUFFIX side
		"8P",  // an un-listed ASCII suffix: the suffix class is a closed set
	}
	for _, key := range []string{"memory_high", "memory_max", "memory_swap_max"} {
		for _, bad := range badValues {
			mustRefuseLocal(t, "[worker.limits]\n"+key+" = \""+bad+"\"\n", "worker.limits."+key)
		}
		for _, good := range validMemorySizes {
			if _, err := loadLocal(t, "[worker.limits]\n"+key+" = \""+good+"\"\n"); err != nil {
				t.Errorf("worker.limits.%s = %q was refused: %v", key, good, err)
			}
		}
	}
	// Zero: refused on the two caps, accepted on memory_swap_max.
	for _, key := range []string{"memory_high", "memory_max"} {
		for _, zero := range zeroMemorySizes {
			message := mustRefuseLocal(t, "[worker.limits]\n"+key+" = \""+zero+"\"\n",
				"worker.limits."+key+" must not be zero")
			if !strings.Contains(message, "'max'") {
				t.Errorf("the zero refusal does not name 'max' as the way to mean no limit: %s", message)
			}
		}
	}
	for _, zero := range zeroMemorySizes {
		cfg := mustLoadLocal(t, "[worker.limits]\nmemory_swap_max = \""+zero+"\"\n")
		if cfg.Worker.Limits.MemorySwapMax != zero {
			t.Errorf("memory_swap_max = %q, want %q accepted", cfg.Worker.Limits.MemorySwapMax, zero)
		}
	}
}

// loadRetired loads body with the retired-key warnings captured and returns
// the Config with the lines written.
func loadRetired(t *testing.T, body string) (Config, string) {
	t.Helper()
	warnings := captureRetiredWarnings(t)
	cfg := mustLoad(t, body)
	return cfg, warnings.String()
}

// TestFleetSliceIsRetiredWhateverItHolds: every value that used to be refused
// (and every one that was accepted) loads, warns once for the table and
// resolves to the defaults: a retired key is never a load error.
func TestFleetSliceIsRetiredWhateverItHolds(t *testing.T) {
	for _, body := range []string{
		// A value that used to be refused, one that was accepted, and a key
		// that was never there (nothing under a retired table is unknown).
		"[fleet]\nslice = \"-Hevil.example.com\"\n",
		"[fleet]\nmemory_high = \"16G\"\n",
		"[fleet]\nbogus = 1\n",
	} {
		t.Run(body, func(t *testing.T) {
			cfg, warned := loadRetired(t, body)
			if !reflect.DeepEqual(cfg.Fleet, DefaultFleetSlice()) {
				t.Errorf("[fleet] = %+v, want the defaults", cfg.Fleet)
			}
			if n := strings.Count(warned, "fleet is retired"); n != 1 || strings.Count(warned, "\n") != 1 {
				t.Errorf("warnings = %q, want exactly the one [fleet] line", warned)
			}
		})
	}
}

func TestZellijSessionRefusals(t *testing.T) {
	for _, bad := range []string{"-Ssomething", "--help", "a session", ".hidden"} {
		mustRefuseLocal(t, "[zellij]\nsession = \""+bad+"\"\n", "[zellij] session")
	}
	for _, good := range []string{"", "my-session", "fleet_2.dev-a", "tevel-fleet"} {
		cfg := mustLoadLocal(t, "[zellij]\nsession = \""+good+"\"\n")
		if cfg.Zellij.Session != good {
			t.Errorf("session = %q, want %q", cfg.Zellij.Session, good)
		}
	}
}

func TestRefreshPathsRefusal(t *testing.T) {
	// Empty paths is refused only while the phase is RUNNING...
	message := mustRefuse(t, "[refresh]\npaths = []\n", "refresh.paths is empty")
	for _, want := range []string{"refresh.enabled = false", "refresh.interval_seconds = 0"} {
		if !strings.Contains(message, want) {
			t.Errorf("the refusal does not name the off switch %q: %s", want, message)
		}
	}
	mustRefuse(t, "[refresh]\npaths = [\"  \", \"\"]\n", "refresh.paths is empty")

	// ...and both real off switches are honoured before refusing.
	for _, off := range []string{"enabled = false", "interval_seconds = 0"} {
		if _, err := loadNeutral(t, "[refresh]\npaths = []\n"+off+"\n"); err != nil {
			t.Errorf("empty paths with %q was refused: %v", off, err)
		}
	}

	// Blank entries are dropped from a non-empty list.
	cfg := mustLoad(t, "[refresh]\npaths = [\"  \", \"AGENTS.md\", \"\", \" .agents \"]\n")
	if !reflect.DeepEqual([]string(cfg.Refresh.Paths), []string{"AGENTS.md", ".agents"}) {
		t.Errorf("paths = %q", cfg.Refresh.Paths)
	}

	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuse(t, "[refresh]\ninterval_seconds = "+literal+"\n", "refresh.interval_seconds must be a finite")
	}
	// interval_seconds is compared, not slept on, so a huge value loads.
	if _, err := loadNeutral(t, "[refresh]\ninterval_seconds = 1e9\n"); err != nil {
		t.Errorf("a large interval was refused: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#`[refresh] main_sync_timeout_seconds` configures the LLM `main-sync` pane timeout
func TestRefreshMainSyncTimeoutSeconds(t *testing.T) {
	if got := mustLoad(t, "").Refresh.MainSyncTimeoutSeconds; got != 600 {
		t.Errorf("default main_sync_timeout_seconds = %v, want 600", got)
	}
	// 0 disables the LLM pane; it is a valid value, not a refusal.
	if got := mustLoad(t, "[refresh]\nmain_sync_timeout_seconds = 0\n").Refresh.MainSyncTimeoutSeconds; got != 0 {
		t.Errorf("main_sync_timeout_seconds = %v, want 0", got)
	}
	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuse(t, "[refresh]\nmain_sync_timeout_seconds = "+literal+"\n", "refresh.main_sync_timeout_seconds must be a finite")
	}
}

func TestWorktreeSetupCommandsShape(t *testing.T) {
	cfg := mustLoadLocal(t, "[worktree]\nsetup_commands = [[\"mise\", \"trust\"], [\"echo\", \"hi\"]]\n")
	want := [][]string{{"mise", "trust"}, {"echo", "hi"}}
	if !reflect.DeepEqual([][]string(cfg.Worktree.SetupCommands), want) {
		t.Errorf("setup_commands = %q, want %q", cfg.Worktree.SetupCommands, want)
	}
	if got := mustLoadLocal(t, "[worktree]\nsetup_commands = []\n").Worktree.SetupCommands; len(got) != 0 {
		t.Errorf("setup_commands = %q, want empty", got)
	}
	// A flat array of strings is the mistake this shape check exists for.
	mustRefuseLocal(t, "[worktree]\nsetup_commands = [\"mise trust\"]\n", "argv arrays")
	mustRefuseLocal(t, "[worktree]\nsetup_commands = \"mise trust\"\n", "argv arrays")
	mustRefuseLocal(t, "[worktree]\nsetup_commands = 3\n", "argv arrays")
}

func TestWorktreeRefAndBranchTemplateRefusals(t *testing.T) {
	for _, bad := range []string{"git@attacker.example:repo/main", "https://attacker.example/r/main",
		"ext::sh -c x/main", "-upload-pack=x", "origin/a..b", ""} {
		mustRefuse(t, "[worktree]\nbase_ref = '"+bad+"'\n", "worktree.base_ref")
	}
	for _, bad := range []string{"-{slug}", "sched/{nope}", "sched/{slug", "sched/{slug}.lock", "a b/{slug}", "x:{slug}"} {
		mustRefuse(t, "[worktree]\nbranch_template = '"+bad+"'\n", "worktree.branch_template")
	}
	cfg := mustLoad(t, "[worktree]\nbase_ref = \"upstream/release-1.2\"\nbranch_template = \"agent/{external_slug}-{bead}\"\n")
	if cfg.Worktree.BaseRef != "upstream/release-1.2" || cfg.Worktree.BranchTemplate != "agent/{external_slug}-{bead}" {
		t.Errorf("worktree = %+v", cfg.Worktree)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Local `[worker] env` keys must not contradict `[worker.env_policy] deny`
func TestWorkerEnvDeniedByEnvPolicyIsRefused(t *testing.T) {
	message := mustRefuseLocal(t, "[worker.env_policy]\ndeny = [\"AWS_*\"]\n[worker.env]\nAWS_SECRET_ACCESS_KEY = \"supersecret\"\n",
		"worker.env.AWS_SECRET_ACCESS_KEY")
	if strings.Contains(message, "supersecret") {
		t.Errorf("refusal echoes the value: %s", message)
	}
	mustRefuseLocal(t, "[worker.env_policy]\ndeny = [\"NODE_OPTIONS\"]\n[worker.env]\nNODE_OPTIONS = \"x\"\n", "worker.env.NODE_OPTIONS")
	mustLoadLocal(t, "[worker.env_policy]\ndeny = [\"AWS_*\"]\n[worker.env]\nGOFLAGS = \"-mod=mod\"\n")
}

func TestWorkerEnvShape(t *testing.T) {
	cfg := mustLoadLocal(t, "[worker]\nenv = { FOO = \"bar\", N = 3 }\n")
	want := map[string]string{"FOO": "bar", "N": "3"}
	if !reflect.DeepEqual(map[string]string(cfg.Worker.Env), want) {
		t.Errorf("worker.env = %v, want %v", cfg.Worker.Env, want)
	}
	mustRefuseLocal(t, "[worker]\nenv = 3\n", `"worker.env" must be a table of string values`)
	mustRefuseLocal(t, "[worker]\nenv = [\"FOO\"]\n", `"worker.env" must be a table of string values`)
}

func TestPromptPatterns(t *testing.T) {
	cfg := mustLoad(t, "[prompts]\nsupervisor = [\"docs/runbook.md\"]\nworker = [\"docs/*.md\"]\n")
	if !reflect.DeepEqual([]string(cfg.Prompts.Supervisor), []string{"docs/runbook.md"}) ||
		!reflect.DeepEqual([]string(cfg.Prompts.Worker), []string{"docs/*.md"}) {
		t.Errorf("prompts = %+v", cfg.Prompts)
	}
	for _, label := range []string{"supervisor", "worker"} {
		message := mustRefuse(t, "[prompts]\n"+label+" = [\"bad**glob.md\"]\n", "prompts."+label)
		if !strings.Contains(message, "bad**glob.md") {
			t.Errorf("the refusal does not quote the pattern: %s", message)
		}
	}
	// An instruction file kept outside the repo is unusual, not wrong; a
	// pattern matching nothing is a deleted file to notice, not a config
	// error; and "." is an ordinary relative path.
	for _, pattern := range []string{"nothing/matches/this-*.md", ".", "./", " . "} {
		if _, err := loadNeutral(t, "[prompts]\nworker = [\""+pattern+"\"]\n"); err != nil {
			t.Errorf("prompts.worker = %q was refused: %v", pattern, err)
		}
	}
	if _, err := loadLocal(t, "[prompts]\nworker = [\"/etc/agent-runbook.md\"]\n"); err != nil {
		t.Errorf("a local absolute prompts.worker was refused: %v", err)
	}
	// The committed layer may only name files inside the repository.
	for _, label := range []string{"supervisor", "worker"} {
		for _, pattern := range []string{"/etc/passwd", "../outside.md", "docs/../../x.md", "C:/x.md", `docs\..\..\x.md`} {
			mustRefuse(t, "[prompts]\n"+label+" = ['"+pattern+"']\n", "prompts."+label)
		}
	}
	// An empty list is the documented off position for its half.
	if got := mustLoad(t, "[prompts]\nsupervisor = []\n").Prompts.Supervisor; len(got) != 0 {
		t.Errorf("supervisor = %q, want empty accepted", got)
	}
}

// ── [[fleets]] ─────────────────────────────────────────────────────────

// TestFleetsAreRetiredWhateverTheyHold: every [[fleets]] input, including the
// ones that used to be refused, loads, warns once for the table and leaves
// Fleets nil.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired selection and fleet keys are warned about and ignored
func TestFleetsAreRetiredWhateverTheyHold(t *testing.T) {
	for _, body := range []string{
		"[[fleets]]\ndomain = \"rust\"\ntab = \"Rust\"\n\n[[fleets]]\ndomain = \"infra\"\ntab = \"Infra\"\n",
		// A row that used to be refused (a duplicate domain).
		"[[fleets]]\ndomain = \"rust\"\n\n[[fleets]]\ndomain = \"Rust\"\n",
		// A row with a key no [[fleets]] row ever had still loads, with the
		// same single warning.
		"[[fleets]]\ndomain = \"rust\"\nbogus = 1\n",
		"fleets = [{domain = \"rust\", bogus = 1}]\n",
	} {
		t.Run(body, func(t *testing.T) {
			cfg, warned := loadRetired(t, body)
			if cfg.Fleets != nil {
				t.Errorf("fleets = %+v, want nil", cfg.Fleets)
			}
			if n := strings.Count(warned, "fleets is retired"); n != 1 || strings.Count(warned, "\n") != 1 {
				t.Errorf("warnings = %q, want exactly the one [[fleets]] line", warned)
			}
		})
	}
	if cfg, warned := loadRetired(t, ""); cfg.Fleets != nil || warned != "" {
		t.Errorf("no declaration: fleets = %+v, warnings = %q, want nil and none", cfg.Fleets, warned)
	}
}

// TestRetiredKeysOfTheWrongTypeNeverFailTheLoad: a retired key is accepted
// whatever TOML type it holds, warned once and cleared; the type refusal of a
// key that is not retired stands beside it.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired selection and fleet keys are warned about and ignored
func TestRetiredKeysOfTheWrongTypeNeverFailTheLoad(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"fleets = \"rust\"\n", "fleets"},
		{"fleets = [\"rust\"]\n", "fleets"},
		{"fleets = 3\n", "fleets"},
		{"[[fleets]]\ndomain = 3\n", "fleets"},
		{"[[fleets]]\ndomain = \"rust\"\ntab = 3\n", "fleets"},
		{"fleet = 3\n", "fleet"},
		{"[fleet]\nbogus = [1]\n", "fleet"},
		{"[selection]\ninclude_labels = \"auto\"\n", "selection.include_labels"},
		{"[selection]\ndomain = 3\n", "selection.domain"},
		{"[selection]\ndomain_dimension = [\"x\"]\n", "selection.domain_dimension"},
		{"[selection]\nrequire_domain = \"no\"\n", "selection.require_domain"},
	} {
		t.Run(tc.body, func(t *testing.T) {
			cfg, warned := loadRetired(t, tc.body)
			if cfg.Fleets != nil || cfg.Selection.IncludeLabels != nil || cfg.Selection.Domain != "" || cfg.Selection.RequireDomain {
				t.Errorf("retired values survived: fleets %+v, selection %+v", cfg.Fleets, cfg.Selection)
			}
			if n := strings.Count(warned, tc.key+" is retired"); n != 1 || strings.Count(warned, "\n") != 1 {
				t.Errorf("warnings = %q, want exactly the one %s line", warned, tc.key)
			}
		})
	}
	mustRefuse(t, "[selection]\ninclude_labels = \"auto\"\nmax_priority = \"high\"\n", `last key "selection.max_priority"`)
	mustRefuse(t, "selection = 3\n", `last key "selection"`)
}

// TestSelectionDomainIsRetiredWhateverItHolds: a selection.domain no fleet
// could be registered under used to be refused; it now loads, warns and is
// cleared.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired selection and fleet keys are warned about and ignored
func TestSelectionDomainIsRetiredWhateverItHolds(t *testing.T) {
	for _, body := range []string{
		"[selection]\ndomain = \"infra\\u001c\"\n",
	} {
		t.Run(body, func(t *testing.T) {
			cfg, warned := loadRetired(t, body)
			if cfg.Selection.Domain != "" {
				t.Errorf("selection.domain = %q, want it cleared", cfg.Selection.Domain)
			}
			if n := strings.Count(warned, "selection.domain is retired"); n != 1 || strings.Count(warned, "\n") != 1 {
				t.Errorf("warnings = %q, want exactly the one selection.domain line", warned)
			}
		})
	}
}

// TestFleetsBesideSelectionDomainLoad: several [[fleets]] rows beside a shared
// selection.domain or require_domain = false collapsed every fleet onto one
// ownership domain and were refused; they now load, warning once per key.
func TestFleetsBesideSelectionDomainLoad(t *testing.T) {
	const twoFleets = "[[fleets]]\ndomain = \"rust\"\n\n[[fleets]]\ndomain = \"infra\"\n\n"
	for _, tc := range []struct {
		name, body string
		keys       []string
	}{
		{"a shared selection.domain", twoFleets + "[selection]\ndomain = \"agentic\"\n", []string{"fleets", "selection.domain"}},
		{"require_domain = false", twoFleets + "[selection]\nrequire_domain = false\n", []string{"fleets", "selection.require_domain"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, warned := loadRetired(t, tc.body)
			if cfg.Fleets != nil || cfg.Selection.Domain != "" || cfg.Selection.RequireDomain {
				t.Errorf("not cleared: fleets %+v selection %+v", cfg.Fleets, cfg.Selection)
			}
			for _, key := range tc.keys {
				if n := strings.Count(warned, ": warning: "+key+" is retired"); n != 1 {
					t.Errorf("%s warned %d times: %s", key, n, warned)
				}
			}
			if n := strings.Count(warned, "\n"); n != len(tc.keys) {
				t.Errorf("warnings = %q, want one line per key %v", warned, tc.keys)
			}
		})
	}
}

// ── the committed layer ────────────────────────────────────────────────

// ── shlex ──────────────────────────────────────────────────────────────

// shlexCases covers the grammar this package implements plus the edges where
// a hand-rolled splitter usually goes wrong: an empty quoted token, a
// backslash inside double quotes that is NOT an escape, and the two
// unterminated forms.
var shlexCases = []string{
	`claude --flag "a b"`,
	`a 'b c' d`,
	`agent --flag '/build x'`,
	``,
	`   `,
	`one`,
	`a  b`,
	"a\tb\nc\rd",
	`a "" b`,
	`a '' b`,
	`""`,
	`a\ b`,
	`a\\b`,
	`a\"b`,
	`"a\"b"`,
	`"a\\b"`,
	`"a\nb"`,
	`"a\$b"`,
	"\"a\\`b\"",
	`'a\b'`,
	`'a"b'`,
	`"a'b"`,
	`a"b"c`,
	`a'b'c`,
	`--flag=value`,
	`"multi word" 'another one' plain`,
	`unterminated "quote`,
	`unterminated 'quote`,
	`trailing backslash \`,
	`"$HOME"`,
	`$HOME`,
	`a#b`,
	`ünïcode wörd`,
	"non\u00a0break",
}

// TestShlexSplitTokenisesAsRecorded pins the splitter's current output —
// including that `$` and a backtick are NOT escapable inside double quotes,
// because shlex is not a shell. Rows are shlexCases in order; a refusal is
// recorded as "error".
func TestShlexSplitTokenisesAsRecorded(t *testing.T) {
	var out strings.Builder
	for _, text := range shlexCases {
		words, err := shlexSplit(text)
		if err != nil {
			fmt.Fprintf(&out, "%q -> error: %v\n", text, err)
			continue
		}
		fmt.Fprintf(&out, "%q -> %q\n", text, words)
	}
	testutil.Golden(t, "testdata/golden/TestShlexSplitTokenisesAsRecorded.golden", []byte(out.String()))
}

func TestTrackerCommitInterval(t *testing.T) {
	if got := mustLoad(t, "").Tracker.CommitIntervalSeconds; got != 300 {
		t.Errorf("default = %v, want 300", got)
	}
	if got := mustLoad(t, "[tracker]\ncommit_interval_seconds = 42.5\n").Tracker.CommitIntervalSeconds; got != 42.5 {
		t.Errorf("decoded = %v, want 42.5", got)
	}
	for _, literal := range []string{"nan", "inf", "-inf"} {
		mustRefuse(t, "[tracker]\ncommit_interval_seconds = "+literal+"\n", "tracker.commit_interval_seconds must be a finite")
	}
	for _, literal := range []string{"0", "-5"} {
		if _, err := loadNeutral(t, "[tracker]\ncommit_interval_seconds = "+literal+"\n"); err != nil {
			t.Errorf("%s was refused: %v", literal, err)
		}
	}
	mustRefuse(t, "[tracker]\nbogus = 1\n", "bogus")
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestUserGlobalLayerSitsBelowTheCommittedAndHomeLayers(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "poll_interval_seconds = 11\n[worker.env_policy]\nallow = [\"CORP_*\"]\n"+
		"[worktree]\nsweep_grace_days = 14\nsweep_ref_retention_days = 9\n")
	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 22\n")
	write(t, repo, LocalConfigRelPath, "[worktree]\nsweep_grace_days = 3\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollIntervalSeconds != 22 || cfg.Worktree.SweepGraceDays != 3 || cfg.Worktree.SweepRefRetentionDays != 9 ||
		len(cfg.Worker.EnvPolicy.Allow) != 1 || cfg.Worker.EnvPolicy.Mode != EnvPolicyScrub {
		t.Fatalf("layering: poll %v grace %d retention %d env_policy %+v",
			cfg.PollIntervalSeconds, cfg.Worktree.SweepGraceDays, cfg.Worktree.SweepRefRetentionDays, cfg.Worker.EnvPolicy)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestUnsafeUserGlobalLayerIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, path string)
	}{
		{"group-readable", func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink", func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "real.toml")
			if err := os.WriteFile(target, []byte("poll_interval_seconds = 5\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			path := writeUserGlobal(t, "poll_interval_seconds = 5\n")
			tc.plant(t, path)
			_, err := Load(repo, "")
			requireRefusalNaming(t, tc.name, err, path, "user-global")
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source is local-only
func TestCommittedTelemetryCannotLiftAUserGlobalOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, home string
		want       bool
	}{
		{"committed true stays off", "", false},
		{"home layer re-enables", "[telemetry]\nenabled = true\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			writeUserGlobal(t, "[telemetry]\nenabled = false\n")
			write(t, repo, NeutralConfigRelPath, "[telemetry]\nenabled = true\n")
			if tc.home != "" {
				write(t, repo, LocalConfigRelPath, tc.home)
			}
			cfg, err := Load(repo, "")
			if err != nil {
				t.Fatal(err)
			}
			policy, err := ResolveTelemetryPolicy(repo, "")
			if err != nil {
				t.Fatal(err)
			}
			enabled := policy.Enabled
			if cfg.Telemetry.Enabled != tc.want || enabled != tc.want {
				t.Fatalf("Load enabled = %v, ResolveTelemetryPolicy enabled = %v, want %v", cfg.Telemetry.Enabled, enabled, tc.want)
			}
		})
	}
}

func TestResolveTelemetryPolicyNamesOnlyAPrivateRepoOTLPFile(t *testing.T) {
	repo := newRepo(t)
	layout, err := ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if policy, err := ResolveTelemetryPolicy(repo, ""); err != nil || policy.RepoOTLPPath != "" {
		t.Fatalf("without otlp.env: path %q, err %v", policy.RepoOTLPPath, err)
	}
	write(t, repo, LocalConfigRelPath, "")
	otlp := filepath.Join(layout.RepoDir, "otlp.env")
	if err := os.WriteFile(otlp, []byte("OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, err := ResolveTelemetryPolicy(repo, "")
	if err != nil || !policy.Enabled || policy.RepoOTLPPath != otlp {
		t.Fatalf("private otlp.env: enabled %v path %q err %v, want true %q", policy.Enabled, policy.RepoOTLPPath, err, otlp)
	}
	if err := os.Chmod(otlp, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveTelemetryPolicy(repo, ""); err == nil {
		t.Fatal("a group-readable otlp.env was accepted")
	}
}

// The LOTAN_* config-path and worker-command variables apply; the pre-Lotan TEVEL_SCHEDULER_*
// spellings are ignored.
//
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Configuration environment variables and runtime defaults
func TestLotanEnvVarsApplyAndLegacySpellingsAreIgnored(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 1\n")
	layer := func(n int) string {
		p := filepath.Join(t.TempDir(), "env.toml")
		if err := os.WriteFile(p, []byte(fmt.Sprintf("poll_interval_seconds = %d\n", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	load := func() Config {
		t.Helper()
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg
	}

	t.Setenv("TEVEL_SCHEDULER_CONFIG", layer(2))
	t.Setenv("TEVEL_SCHEDULER_WORKER_CMD", "legacy-agent")
	if cfg := load(); cfg.PollIntervalSeconds != 1 || reflect.DeepEqual([]string(cfg.Worker.Command), []string{"legacy-agent"}) {
		t.Fatalf("legacy only: poll_interval_seconds %v, worker %q; the legacy variables must be ignored", cfg.PollIntervalSeconds, cfg.Worker.Command)
	}
	t.Setenv(ConfigPathEnv, layer(3))
	t.Setenv(WorkerCmdEnv, "lotan-agent")
	if cfg := load(); cfg.PollIntervalSeconds != 3 || !reflect.DeepEqual([]string(cfg.Worker.Command), []string{"lotan-agent"}) {
		t.Fatalf("LOTAN_* set: poll_interval_seconds %v, worker %q, want the LOTAN_* values", cfg.PollIntervalSeconds, cfg.Worker.Command)
	}
}

// The committed policy is .agents/lotan.toml; a legacy .agents/scheduler.toml is never read.
//
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Committed policy file is `.agents/lotan.toml`
func TestCommittedPolicyIsLotanTomlOnly(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, ".agents/scheduler.toml", "poll_interval_seconds = 6\n")
	cfg, err := Load(repo, "")
	if err != nil || cfg.PollIntervalSeconds == 6 {
		t.Fatalf("legacy only: Load poll_interval_seconds %v, err %v; the legacy file must be ignored", cfg.PollIntervalSeconds, err)
	}

	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 5\n")
	if cfg, err := Load(repo, ""); err != nil || cfg.PollIntervalSeconds != 5 {
		t.Fatalf("both files: Load poll_interval_seconds %v, err %v; want 5 from %s", cfg.PollIntervalSeconds, err, NeutralConfigRelPath)
	}
}

func writePrivateConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestUserAndRepoConfigLayerPrecedence(t *testing.T) {
	repo := newRepo(t)
	layout := mustLayout(t, repo)
	envFile := filepath.Join(t.TempDir(), "env.toml")
	explicitFile := filepath.Join(t.TempDir(), "explicit.toml")

	check := func(step string, explicit string, want float64) {
		t.Helper()
		cfg, err := Load(repo, explicit)
		if err != nil {
			t.Fatalf("%s: Load: %v", step, err)
		}
		if cfg.PollIntervalSeconds != want {
			t.Fatalf("%s: poll_interval_seconds = %v, want %v", step, cfg.PollIntervalSeconds, want)
		}
	}

	// 1. <UserLayerDir>/config.toml (user-global)
	writePrivateConfig(t, filepath.Join(layout.UserLayerDir, homeConfigName),
		"poll_interval_seconds = 11\n[worker.env_policy]\nmode = \"inherit\"\n")
	check("user layer", "", 11)

	// 2. ~/.lotan/config.toml (user-global)
	writePrivateConfig(t, layout.UserConfigPath, "poll_interval_seconds = 22\n")
	check("user config", "", 22)

	// 3. committed .agents/lotan.toml overrides both user layers for allowlisted keys
	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 33\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("committed layer: Load: %v", err)
	}
	if cfg.PollIntervalSeconds != 33 || cfg.Worker.EnvPolicy.Mode != EnvPolicyInherit {
		t.Fatalf("committed layer: poll_interval_seconds=%v env_policy.mode=%q, want 33 and inherit",
			cfg.PollIntervalSeconds, cfg.Worker.EnvPolicy.Mode)
	}

	// 4. <RepoLayerDir>/config.toml (home)
	writePrivateConfig(t, filepath.Join(layout.RepoLayerDir, homeConfigName), "poll_interval_seconds = 44\n")
	check("repo layer", "", 44)

	// 5. <RepoDir>/config.toml (home)
	writePrivateConfig(t, layout.LocalConfigPath, "poll_interval_seconds = 55\n")
	check("repo local", "", 55)

	// 6. $LOTAN_CONFIG
	if err := os.WriteFile(envFile, []byte("poll_interval_seconds = 66\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConfigPathEnv, envFile)
	check("LOTAN_CONFIG", "", 66)

	// 7. --config
	if err := os.WriteFile(explicitFile, []byte("poll_interval_seconds = 77\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("--config", explicitFile, 77)
}

func TestRepoLayerConfigRefusesSymlinkAndNonPrivateMode(t *testing.T) {
	t.Run("symlinked", func(t *testing.T) {
		repo := newRepo(t)
		layout := mustLayout(t, repo)
		target := filepath.Join(t.TempDir(), "target.toml")
		if err := os.WriteFile(target, []byte("poll_interval_seconds = 10\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(layout.RepoLayerDir, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(layout.RepoLayerDir, homeConfigName)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, err := Load(repo, "")
		if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), link) {
			t.Fatalf("Load(symlinked RepoLayerDir/config.toml) = %v, want config error naming %s", err, link)
		}
	})

	t.Run("not private", func(t *testing.T) {
		repo := newRepo(t)
		layout := mustLayout(t, repo)
		path := filepath.Join(layout.RepoLayerDir, homeConfigName)
		writePrivateConfig(t, path, "poll_interval_seconds = 10\n")
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(repo, "")
		if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), path) {
			t.Fatalf("Load(0644 RepoLayerDir/config.toml) = %v, want config error naming %s", err, path)
		}
	})
}

func TestMisplacedLifecycleTablesWarnOncePerLayerAndLoad(t *testing.T) {
	var buf bytes.Buffer
	old := retiredKeyWarnings
	retiredKeyWarnings = &buf
	t.Cleanup(func() { retiredKeyWarnings = old })

	t.Run("ux in committed policy warns once and loads", func(t *testing.T) {
		buf.Reset()
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 9\n[ux]\nsurface = \"web\"\npaths = [\"internal/hubui/\"]\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.PollIntervalSeconds != 9 {
			t.Fatalf("poll_interval_seconds = %v, want 9", cfg.PollIntervalSeconds)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("warnings = %q (%d lines), want 1 line", buf.String(), len(lines))
		}
		if !strings.Contains(lines[0], "ux") || !strings.Contains(lines[0], ".agents/lifecycle.toml") {
			t.Fatalf("warning = %q, want ux and .agents/lifecycle.toml", lines[0])
		}
	})

	t.Run("multiple lifecycle tables in one user layer warn once", func(t *testing.T) {
		buf.Reset()
		repo := newRepo(t)
		layout := mustLayout(t, repo)
		writePrivateConfig(t, filepath.Join(layout.UserLayerDir, homeConfigName),
			"poll_interval_seconds = 12\n[review]\nrounds = 2\n[hooks]\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.PollIntervalSeconds != 12 {
			t.Fatalf("poll_interval_seconds = %v, want 12", cfg.PollIntervalSeconds)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 1 {
			t.Fatalf("warnings = %q (%d lines), want 1 line", buf.String(), len(lines))
		}
		for _, want := range []string{"review", "hooks", "lifecycle.toml"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("warning = %q, want %q", lines[0], want)
			}
		}
	})
}

// A committed .agents/lotan.toml carrying the retired [repo] mode is warned once and ignored, never
// refused like a local-only key: the rest of the committed layer still loads.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Local-only security trust boundary
func TestRetiredRepoTableInTheCommittedLayerWarnsOnceAndIsNotRefused(t *testing.T) {
	var buf bytes.Buffer
	old := retiredKeyWarnings
	retiredKeyWarnings = &buf
	t.Cleanup(func() { retiredKeyWarnings = old })

	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 17\n\n[repo]\nmode = \"stealth\"\n")

	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load refused a committed retired [repo] table: %v", err)
	}
	if cfg.PollIntervalSeconds != 17 {
		t.Fatalf("poll_interval_seconds = %v, want 17 from the committed layer", cfg.PollIntervalSeconds)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("warnings = %q (%d lines), want 1 line", buf.String(), len(lines))
	}
	if !strings.Contains(lines[0], NeutralConfigRelPath) || !strings.Contains(lines[0], "[repo]") || !strings.Contains(lines[0], "retired") {
		t.Fatalf("warning = %q, want the committed layer, [repo] and retired", lines[0])
	}
}

func TestRetiredRepoTableWarnsOnceAndReadsCommittedLayer(t *testing.T) {
	var buf bytes.Buffer
	old := retiredKeyWarnings
	retiredKeyWarnings = &buf
	t.Cleanup(func() { retiredKeyWarnings = old })

	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "poll_interval_seconds = 17\n")
	write(t, repo, LocalConfigRelPath, "[repo]\nmode = \"stealth\"\n")

	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PollIntervalSeconds != 17 {
		t.Fatalf("poll_interval_seconds = %v, want 17 from the committed layer", cfg.PollIntervalSeconds)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("warnings = %q (%d lines), want 1 line", buf.String(), len(lines))
	}
	if !strings.Contains(lines[0], "[repo]") || !strings.Contains(lines[0], "retired") {
		t.Fatalf("warning = %q, want [repo] and retired", lines[0])
	}
}
