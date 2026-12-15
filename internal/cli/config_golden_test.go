// Goldens for `shachar --json config`: the configuration each fixture
// repository resolves to, pinned as the bytes this binary prints.
package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/testutil"
)

// TestConfigGolden pins `shachar --json config` for fixture repositories. The
// repository path is replaced by <REPO>, $HOME by <HOME> and the repository
// key the home layout derives for the fixture by <REPO_KEY>. The committed layer of the real
// repository is covered by internal/config's tests that read .agents/scheduler.toml
// (for example TestRepositoryConfigCarriesNoRetiredUsageKeys and
// TestTelemetryTheCommittedLayerCarriesNoSource), not here: a golden of it
// would change whenever that layer is edited.
func TestConfigGolden(t *testing.T) {
	isolateEnvironment(t)
	// Paths derived from $HOME (the auth file) must not depend on the host.
	home := fitHome(t)
	t.Setenv("HOME", home)

	// The committed .agents/scheduler.toml leaves [[fleets]], [fleet] and
	// [compact] alone, so a layer that sets them is what exercises the three
	// sections whose shapes are hand-built rather than generic.
	t.Run("a synthesised layer exercising the hand-built sections", func(t *testing.T) {
		target := writeFleetRepo(t, "")
		requireConfigGolden(t, target, home, "synthesised-layer")
	})

	// The worker command is the one setting a harness binds through the
	// environment rather than a file, and it is split shell-like by the
	// subset in internal/config. A realistic command with a quoted argument
	// pins where the word boundaries fall.
	t.Run("a worker command bound through the environment", func(t *testing.T) {
		t.Setenv(workerCmdEnvForGolden, `claude --dangerously-skip-permissions "run {bead}"`)
		target := writeFleetRepo(t, "")
		requireConfigGolden(t, target, home, "worker-command-from-environment")
	})

	// [telemetry] is local-only, so a fixture cannot carry it in the
	// committed layer; the environment-named layer is one the operator chose,
	// and accepts it. This pins how a configured source is rendered.
	t.Run("a telemetry source in the environment-named layer", func(t *testing.T) {
		layer := filepath.Join(t.TempDir(), "telemetry.toml")
		if err := os.WriteFile(layer, []byte(telemetrySchedulerTOML), 0o600); err != nil {
			t.Fatalf("write %s: %v", layer, err)
		}
		t.Setenv(configPathEnvForGolden, layer)
		target := writeFleetRepo(t, "")
		requireConfigGolden(t, target, home, "telemetry-from-environment-layer")
	})

	// The new routing, disabled state and credential source kind, with a
	// header value, credential_prefix and attribute values that must not
	// appear in the golden.
	t.Run("a telemetry table with routing, headers and attributes", func(t *testing.T) {
		layer := filepath.Join(t.TempDir(), "telemetry.toml")
		if err := os.WriteFile(layer, []byte(telemetryFullTOML), 0o600); err != nil {
			t.Fatalf("write %s: %v", layer, err)
		}
		t.Setenv(configPathEnvForGolden, layer)
		target := writeFleetRepo(t, "")
		requireConfigGolden(t, target, home, "telemetry-routing-and-disabled")
	})
}

// configPathEnvForGolden is config.LegacyConfigPathEnv, spelled out for the same
// reason as workerCmdEnvForGolden.
const configPathEnvForGolden = "TEVEL_SCHEDULER_CONFIG"

// telemetrySchedulerTOML is a complete [telemetry] source.
const telemetrySchedulerTOML = `
[telemetry]
otlp_endpoint = "https://otlp.example.test/otlp"
vault_address = "https://vault.example.test:8200"
vault_secret = "kv/otlp-gateway"
vault_field = "ingest_token"
`

// workerCmdEnvForGolden is config.LegacyWorkerCmdEnv, spelled out here so this file
// reads as the black-box test it is: it sets an environment variable by its
// literal name rather than through the Go constant.
const workerCmdEnvForGolden = "TEVEL_SCHEDULER_WORKER_CMD"

// fleetSchedulerTOML exercises the sections the committed layer leaves
// commented out. The [[fleets]] tables and the [selection] domain keys are
// retired: they load, are ignored and never reach the printed document, which
// lists only the one registration the state directory holds.
//
// compact.skill_command carries "<", ">" and "&" (see htmlSkillCommand), so
// the golden of the raw output also pins how such a value is rendered.
// TestRunConfigDoesNotEscapeHTMLCharacters in main_part2_test.go asserts on the raw
// bytes too and states that property on its own.
const fleetSchedulerTOML = `
[[fleets]]
domain = "rust"

[[fleets]]
domain = "infra"
tab = "Infra"

[selection]
domain = ""
require_domain = true

[fleet]
slice = "tevel-slice"
memory_high = "24G"
memory_swap_max = "0"
`

// fleetLocalTOML is the local-only half of the fixture: [compact] may only be
// set in a local layer, so writeFleetRepo puts it in the home-local one.
const fleetLocalTOML = `
[compact]
enabled = true
tokens_command = ["claude", "--print", "/context"]
skill_command = "` + htmlSkillCommand + `"
`

// writeFleetRepo is the fixture repository: fleetSchedulerTOML committed and
// fleetLocalTOML (plus extraLocal) in its home-local layer.
func writeFleetRepo(t *testing.T, extraLocal string) string {
	t.Helper()
	return writeTempRepoLocal(t, fleetSchedulerTOML, fleetLocalTOML+extraLocal)
}

// requireConfigGolden runs `--json config` against targetRepo through run(),
// and pins stdout (with home replaced by <HOME>) in the golden named slug.
//
// THE GO SIDE GOES THROUGH run(), NOT runConfig(): the criterion is
// `shachar --json config`, so the test enters at the same altitude — argv
// parsing, the --json flag, the subcommand dispatch and the stdout wiring
// included. Calling runConfig directly once let a stray non-JSON line on the
// success path of runConfigSubcommand through with every package green.
func requireConfigGolden(t *testing.T, targetRepo, home, slug string) {
	t.Helper()
	registerGoldenFleet(t, targetRepo)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", targetRepo, "--json", "config"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("`config` exited %d for %s\nstderr:\n%s", code, targetRepo, stderr.String())
	}
	// Nothing may reach stderr on the success path: a warning on the side is
	// a problem a stdout-only comparison would never see.
	if stderr.Len() != 0 {
		t.Errorf("`config` wrote to stderr on success:\n%s", stderr.String())
	}
	// Normalise only what depends on the temp directories: the repository root, $HOME and the
	// repository key resolved for this fixture. The home-layout shape around them
	// (<HOME>/.shachar/dirs/<REPO_KEY>/state) stays in the golden, so a change to where state
	// lives shows up here.
	layout, err := config.ResolveLayout(targetRepo)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", targetRepo, err)
	}
	got := stdout.String()
	for _, pair := range [][2]string{
		{layout.RepoRoot, "<REPO>"}, {targetRepo, "<REPO>"},
		{layout.HomeDir, "<HOME>"}, {home, "<HOME>"},
		{layout.RepoKey, "<REPO_KEY>"},
	} {
		got = strings.ReplaceAll(got, pair[0], pair[1])
	}
	testutil.Golden(t, "testdata/golden/TestConfigGolden/"+slug+".golden", []byte(got))
}

// registerGoldenFleet stores the one fleet registration the golden documents
// list: the repository's single fleet, attached from a pane, with no cutoff.
func registerGoldenFleet(t *testing.T, targetRepo string) {
	t.Helper()
	cfg, err := buildConfig(options{repo: targetRepo})
	if err != nil {
		t.Fatalf("buildConfig(%s): %v", targetRepo, err)
	}
	pane := "pane-1"
	ts := "2026-01-02T03:04:05+00:00"
	reg := fleets.Registration{Domain: singleFleetRegistryName, TabBase: "Shachar", HomePaneID: &pane,
		Source: fleets.SourceLoop, RegisteredAt: ts, UpdatedAt: ts}
	if _, err := fleets.Register(cfg.StateDir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

// TestConfigPrintsResearchCommandAndIgnoresRetiredWeb is the round trip the
// goldens above cannot show: [worker] research_command set in the local layer
// comes back out of `shachar --json config` as written, while a [web] table
// left over from the retired `shachar web` console still loads and is ignored.
func TestConfigPrintsResearchCommandAndIgnoresRetiredWeb(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	target := writeFleetRepo(t, "")
	// The local layer is the home-local file the layout resolves for this repository.
	layout, err := config.ResolveLayout(target)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", target, err)
	}
	local := layout.LocalConfigPath
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(local), err)
	}
	const body = `
[worker]
research_command = ["agent", "/shachar-research {bead}", "{grants}"]

[web]
listen = "192.168.2.10:8080"
refresh_seconds = 15
closed_window_days = 14
hosts = ["fleet.lan"]
`
	if err := os.WriteFile(local, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", local, err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", target, "--json", "config"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("`config` exited %d\nstderr:\n%s", code, stderr.String())
	}
	var doc struct {
		Worker struct {
			Command         []string `json:"command"`
			ResearchCommand []string `json:"research_command"`
		} `json:"worker"`
		Web map[string]any `json:"web"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decode `config` output: %v\n%s", err, stdout.String())
	}
	if want := []string{"agent", "/shachar-research {bead}", "{grants}"}; !reflect.DeepEqual(doc.Worker.ResearchCommand, want) {
		t.Errorf("worker.research_command = %#v, want %#v", doc.Worker.ResearchCommand, want)
	}
	if len(doc.Worker.Command) != 0 {
		t.Errorf("worker.command = %#v, want it untouched (empty)", doc.Worker.Command)
	}
	if doc.Web != nil {
		t.Errorf("web = %#v, want no [web] table in the document", doc.Web)
	}
}
