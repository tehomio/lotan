package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

const supervisorTestToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// isolateSupervisorMux clears every multiplexer pane marker the heartbeat
// detects and routes herdr-core to a fake hc, so no test types into a real
// pane or inherits the developer's; the prompt-pane launcher is stubbed out
// so `supervisor run` never opens a real one.
func isolateSupervisorMux(t *testing.T) *herdrcore.FakeHC {
	t.Helper()
	for _, k := range []string{
		"HC_TERMINAL_ID", "HERDR_PANE_ID", "ZELLIJ_PANE_ID", "ZELLIJ_SESSION_NAME", "TMUX_PANE",
		multiplexer.EnvHerdrInside, multiplexer.EnvZellijInside, multiplexer.EnvTmuxInside,
	} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	fake := herdrcore.NewFakeHC()
	herdrCoreRunner = fake
	prevPrompts := supervisorPromptLauncher
	supervisorPromptLauncher = func(config.Config, string, string, func(string, ...any)) supervisorrun.PromptLauncher { return nil }
	t.Cleanup(func() { herdrCoreRunner, supervisorPromptLauncher = nil, prevPrompts })
	return fake
}

// writeHubConfig points a private HOME's [server] at addr, with enabled as
// given, and writes the hub token to the default token file.
func writeHubConfig(t *testing.T, addr string, enabled bool) string {
	t.Helper()
	home := fitHome(t)
	dir := filepath.Join(home, ".lotan")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[server]\nenabled = %t\naddress = %q\n", enabled, addr)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.token"), []byte(supervisorTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(hubURLEnv, "")
	return home
}

// TestSupervisorHeartbeatHubURLEnv pins the hub URL override: LOTAN_HUB replaces
// the [server] address, and the pre-Lotan SHACHAR_HUB is ignored.
func TestSupervisorHeartbeatHubURLEnv(t *testing.T) {
	isolateSupervisorMux(t)
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev", AuthToken: supervisorTestToken})
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	writeHubConfig(t, "127.0.0.1:1", true) // unreachable unless overridden
	t.Setenv(hubURLEnv, ts.URL)
	t.Setenv("SHACHAR_HUB", "http://127.0.0.1:1")
	const id = "sup-env"
	if code, out, errOut := runCapture(t, "supervisor", "heartbeat", "--id", id); code != exitOK || errOut != "" {
		t.Fatalf("heartbeat = %d stdout=%q stderr=%q", code, out, errOut)
	}
	found := false
	for _, s := range hub.Registry().Supervisors().GetSupervisors() {
		found = found || s.GetSupervisorId() == id
	}
	if !found {
		t.Fatalf("hub did not receive supervisor %s", id)
	}
	writeHubConfig(t, "127.0.0.1:1", true)
	t.Setenv(hubURLEnv, "ftp://host")
	if code, _, errOut := runCapture(t, "supervisor", "heartbeat"); code != exitError || !strings.Contains(errOut, hubURLEnv) {
		t.Fatalf("bad LOTAN_HUB = %d stderr=%q, want exit %d naming %s", code, errOut, exitError, hubURLEnv)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor heartbeat` maintains the local same-host supervisor registry
func TestSupervisorHeartbeatAndOffline(t *testing.T) {
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev", AuthToken: supervisorTestToken})
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	writeHubConfig(t, addr, true)
	fake := isolateSupervisorMux(t)
	term := fake.AddTerminal("", nil)
	t.Setenv("HC_TERMINAL_ID", term)

	// Heartbeat registers the supervisor with default machine "local" and HC_TERMINAL_ID.
	code, out, errOut := runCapture(t, "--json", "supervisor", "heartbeat", "--id", "sup-test", "--status", "watching 2 repos", "--client-id", "cid-1")
	if code != exitOK || errOut != "" {
		t.Fatalf("heartbeat = %d stdout=%q stderr=%q", code, out, errOut)
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		t.Fatalf("json output %q: %v", out, err)
	}
	if info["supervisorId"] != "sup-test" || info["terminalMachine"] != "local" || info["terminalId"] != term || info["terminalClientId"] != "cid-1" {
		t.Fatalf("unexpected supervisor info: %v", info)
	}
	if got := hub.Registry().Supervisors().GetSupervisors(); len(got) != 1 || got[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE {
		t.Fatalf("registry supervisors = %v, want 1 live", got)
	}

	// --offline removes the supervisor from the hub.
	code, _, errOut = runCapture(t, "supervisor", "heartbeat", "--id", "sup-test", "--offline")
	if code != exitOK || errOut != "" {
		t.Fatalf("offline = %d stderr=%q", code, errOut)
	}
	if got := hub.Registry().Supervisors().GetSupervisors(); len(got) != 0 {
		t.Fatalf("registry supervisors after offline = %v, want empty", got)
	}

	// Second --offline is idempotent (hub 404 is treated as already offline).
	if code, _, errOut := runCapture(t, "supervisor", "heartbeat", "--id", "sup-test", "--offline"); code != exitOK || errOut != "" {
		t.Fatalf("second offline = %d stderr=%q", code, errOut)
	}
}

func TestSupervisorHeartbeatUnreachableHubAndUsage(t *testing.T) {
	isolateSupervisorMux(t)
	// Point to a closed local port so the request fails immediately.
	ts := httptest.NewServer(hubserver.New(hubserver.Options{AllowUnauthenticated: true}).Handler())
	addr := strings.TrimPrefix(ts.URL, "http://")
	ts.Close()
	writeHubConfig(t, addr, true)

	code, _, errOut := runCapture(t, "supervisor", "heartbeat", "--id", "sup-1", "--status", "ok")
	if code != exitError || !strings.Contains(errOut, "supervisor heartbeat:") {
		t.Fatalf("unreachable hub = %d stderr=%q, want exitError", code, errOut)
	}

	if code, _, errOut := runCapture(t, "supervisor"); code != exitUsage || !strings.Contains(errOut, "needs a verb") {
		t.Fatalf("missing verb = %d stderr=%q, want exitUsage", code, errOut)
	}
}

func TestSupervisorHeartbeatSkipsTheHubWhenDisabled(t *testing.T) {
	isolateSupervisorMux(t)
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer ts.Close()
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), false)

	for _, args := range [][]string{{"supervisor", "heartbeat", "--id", "s"}, {"supervisor", "heartbeat", "--id", "s", "--offline"}} {
		if code, out, errOut := runCapture(t, args...); code != exitOK || out != "" || errOut != "" {
			t.Fatalf("%q with [server] disabled = %d stdout=%q stderr=%q, want a silent 0", args, code, out, errOut)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the disabled hub received %d requests", n)
	}
}

func registryEntries(t *testing.T, home string) []supervisor.Entry {
	t.Helper()
	entries, err := supervisor.LoadLiveLocal(home, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// TestSupervisorHeartbeatKeepsTheLocalRegistryWithoutAHub pins that the
// same-host registry follows heartbeat and --offline whatever [server] says,
// and that a herdr-core pane is labelled as a supervisor while registered.
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor heartbeat` maintains the local same-host supervisor registry
func TestSupervisorHeartbeatKeepsTheLocalRegistryWithoutAHub(t *testing.T) {
	fake := isolateSupervisorMux(t)
	pane := fake.AddTerminal("", nil)
	home := writeHubConfig(t, "127.0.0.1:1", false)
	t.Setenv("HC_TERMINAL_ID", pane)

	if code, out, errOut := runCapture(t, "supervisor", "heartbeat", "--id", "sup-local"); code != exitOK || out != "" || errOut != "" {
		t.Fatalf("heartbeat = %d stdout=%q stderr=%q", code, out, errOut)
	}
	entries := registryEntries(t, home)
	if len(entries) != 1 || entries[0].SupervisorID != "sup-local" || entries[0].TerminalID != pane || entries[0].MuxBackend != "herdr-core" {
		t.Fatalf("registry = %+v, want sup-local on %s via herdr-core", entries, pane)
	}
	if got := fake.Terminals()[0].Labels[herdrcore.LabelSupervisor]; got != "sup-local" {
		t.Fatalf("pane label %s = %q, want sup-local", herdrcore.LabelSupervisor, got)
	}

	if code, _, errOut := runCapture(t, "supervisor", "heartbeat", "--id", "sup-local", "--offline"); code != exitOK || errOut != "" {
		t.Fatalf("offline = %d stderr=%q", code, errOut)
	}
	if entries := registryEntries(t, home); len(entries) != 0 {
		t.Fatalf("registry after offline = %+v, want empty", entries)
	}
	if got := fake.Terminals()[0].Labels[herdrcore.LabelSupervisor]; got != "" {
		t.Fatalf("pane label after offline = %q, want cleared", got)
	}
}

func TestSupervisorHeartbeatDetectsTheMultiplexerPane(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantID  string
		backend string
		session string
	}{
		{"herdr", map[string]string{"HERDR_PANE_ID": "p_1"}, "p_1", "herdr", ""},
		{"zellij", map[string]string{"ZELLIJ_PANE_ID": "7", "ZELLIJ_SESSION_NAME": "work"}, "terminal_7", "zellij", "work"},
		{"tmux", map[string]string{"TMUX_PANE": "%3"}, "%3", "tmux", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateSupervisorMux(t)
			home := writeHubConfig(t, "127.0.0.1:1", false)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if code, _, errOut := runCapture(t, "supervisor", "heartbeat"); code != exitOK || errOut != "" {
				t.Fatalf("heartbeat = %d stderr=%q", code, errOut)
			}
			entries := registryEntries(t, home)
			if len(entries) != 1 || entries[0].TerminalID != tc.wantID || entries[0].MuxBackend != tc.backend || entries[0].Session != tc.session {
				t.Fatalf("registry = %+v, want terminal %s on %s session %q", entries, tc.wantID, tc.backend, tc.session)
			}
		})
	}
}

// alertsHome is a private HOME whose user-global config holds body.
func alertsHome(t *testing.T, body string) string {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	dir := filepath.Join(home, ".lotan")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

const alertsConfig = `[supervisor.alerts]
enabled = true
max_drain_priority = 2

[supervisor.alerts.sources.homelab]
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts", "alerts-*"]

[supervisor.alerts.sources.infra]
provider = "slack"
transport = "mcp"
server = "slackd"
channel_patterns = ["infra"]
target_repo = "~/infra"
drain_mode = "bead-only"
max_drain_priority = 0
enabled = false
`

func decodeAlerts(t *testing.T, out string) supervisorAlertsDocument {
	t.Helper()
	var doc supervisorAlertsDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("alerts json %q: %v", out, err)
	}
	return doc
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor alerts` inspects resolved alert-watch configuration
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor alerts --json` emits `lotan.supervisor.alerts/v1`
func TestSupervisorAlertsUserScopeOutsideGit(t *testing.T) {
	home := alertsHome(t, alertsConfig)
	stubGit(t, "", false)

	// Both the global and the subcommand --json spell the same document.
	code, out, errOut := runCapture(t, "--json", "supervisor", "alerts")
	if code != exitOK || errOut != "" {
		t.Fatalf("alerts = %d stderr=%q", code, errOut)
	}
	code, again, _ := runCapture(t, "supervisor", "alerts", "--json")
	if code != exitOK || again != out {
		t.Fatalf("subcommand --json = %d %q, want %q", code, again, out)
	}
	doc := decodeAlerts(t, out)
	if doc.Schema != "lotan.supervisor.alerts/v1" || doc.Scope != "user" || doc.RepoRoot != "" || !doc.Enabled || !doc.Active {
		t.Fatalf("document = %+v", doc)
	}
	if doc.StateFile != config.SupervisorAlertsStatePath(home) {
		t.Fatalf("state_file = %q", doc.StateFile)
	}
	if len(doc.Sources) != 2 || doc.Sources[0].Name != "homelab" || doc.Sources[1].Name != "infra" {
		t.Fatalf("sources = %+v", doc.Sources)
	}
	homelab, infra := doc.Sources[0], doc.Sources[1]
	if homelab.TargetRepo != "" || homelab.DrainMode != "auto" || homelab.MaxDrainPriority == nil || *homelab.MaxDrainPriority != 2 {
		t.Fatalf("homelab effective values = %+v", homelab)
	}
	if infra.Enabled || infra.TargetRepo != filepath.Join(home, "infra") || infra.DrainMode != "bead-only" || *infra.MaxDrainPriority != 0 {
		t.Fatalf("infra effective values = %+v", infra)
	}
	if _, err := os.Stat(filepath.Join(home, ".lotan", "supervisor")); !os.IsNotExist(err) {
		t.Fatalf("alerts created the supervisor directory: %v", err)
	}

	code, text, errOut := runCapture(t, "supervisor", "alerts")
	if code != exitOK || errOut != "" || !strings.Contains(text, "alerts: enabled (1 active source(s)") || !strings.Contains(text, "- homelab [discord/mcp]: enabled") || !strings.Contains(text, "state: "+doc.StateFile) {
		t.Fatalf("text = %d %q stderr=%q", code, text, errOut)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor alerts` inspects resolved alert-watch configuration
func TestSupervisorAlertsDisabledIsEmptyNotNull(t *testing.T) {
	alertsHome(t, "")
	stubGit(t, "", false)
	code, out, errOut := runCapture(t, "supervisor", "alerts", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("alerts = %d stderr=%q", code, errOut)
	}
	if doc := decodeAlerts(t, out); doc.Enabled || doc.Active || !strings.Contains(out, `"sources": []`) {
		t.Fatalf("disabled document = %s", out)
	}
	if code, text, _ := runCapture(t, "supervisor", "alerts"); code != exitOK || !strings.HasPrefix(text, "alerts: disabled\nstate: ") {
		t.Fatalf("disabled text = %d %q", code, text)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor alerts` inspects resolved alert-watch configuration
func TestSupervisorAlertsRepoScopeInheritsTheRepo(t *testing.T) {
	repo, home := homeGitRepo(t)
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".lotan", "config.toml"), []byte(alertsConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	// A per-repo layer disables a user-global source by name alone.
	override := filepath.Join(t.TempDir(), "override.toml")
	if err := os.WriteFile(override, []byte("[supervisor.alerts.sources.homelab]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "alerts", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("alerts = %d stderr=%q", code, errOut)
	}
	doc := decodeAlerts(t, out)
	if doc.Scope != "repo" || doc.RepoRoot == "" || !doc.Active || doc.Sources[0].TargetRepo != doc.RepoRoot {
		t.Fatalf("repo document = %+v, want the empty target_repo to inherit %q", doc, doc.RepoRoot)
	}

	code, out, errOut = runCapture(t, "--repo", repo, "--config", override, "supervisor", "alerts", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("override alerts = %d stderr=%q", code, errOut)
	}
	if doc := decodeAlerts(t, out); doc.Active || doc.Sources[0].Enabled || doc.Sources[0].Provider != "discord" {
		t.Fatalf("override document = %+v, want homelab disabled with its other fields kept and no active source", doc)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan supervisor alerts` inspects resolved alert-watch configuration
func TestSupervisorAlertsRefusesInvalidAndCommittedConfig(t *testing.T) {
	alertsHome(t, "[supervisor.alerts]\nenabled = true\npoll_interval_seconds = 1\n")
	stubGit(t, "", false)
	if code, out, errOut := runCapture(t, "supervisor", "alerts", "--json"); code != exitError || out != "" || !strings.Contains(errOut, "poll_interval_seconds") {
		t.Fatalf("invalid user config = %d stdout=%q stderr=%q, want exit 2 naming the key", code, out, errOut)
	}

	repo, _ := homeGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte("[supervisor.alerts]\nenabled = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "alerts", "--json"); code != exitError || out != "" || !strings.Contains(errOut, "supervisor.alerts.enabled may only be set in a local layer") {
		t.Fatalf("committed layer = %d stdout=%q stderr=%q, want exit 2 refusing supervisor.alerts.enabled outside a local layer", code, out, errOut)
	}
}

// writeUserGlobalConfig writes body as home's private user-global config.
func writeUserGlobalConfig(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".lotan")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodeRenovateDocument(t *testing.T, out string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	return doc
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Read-only `lotan supervisor renovate [--json]` command
func TestSupervisorRenovateRepoScopeReflectsPerRepoOverride(t *testing.T) {
	repo, home := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	writeUserGlobalConfig(t, home, "[supervisor.renovate]\nenabled = true\npoll_interval_minutes = 30\n")
	writeHomeLocal(t, layout, "[supervisor.renovate]\nauto_merge_majors = true\nlabels = [\"deps\"]\n")

	for _, argv := range [][]string{
		{"--repo", repo, "--json", "supervisor", "renovate"},
		{"--repo", repo, "supervisor", "renovate", "--json"},
	} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK || errOut != "" {
			t.Fatalf("%v: code %d stderr %q", argv, code, errOut)
		}
		doc := decodeRenovateDocument(t, out)
		want := map[string]any{
			"schema": "lotan.supervisor.renovate/v1", "scope": "repo", "enabled": true, "active": true,
			"poll_interval_minutes": float64(30), "auto_merge_majors": true, "merge_method": "squash",
			"max_fix_attempts": float64(2), "authors": []any{"renovate[bot]"}, "labels": []any{"deps"},
			"state_file": filepath.Join(home, ".lotan", "supervisor", "renovate-state.json"),
		}
		for k, v := range want {
			if !reflect.DeepEqual(doc[k], v) {
				t.Errorf("%v: %s = %#v, want %#v", argv, k, doc[k], v)
			}
		}
		requireSamePath(t, doc["repo_root"].(string), repo)
	}
	// Read-only: nothing was created for the supervisor or the repository's state.
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))
	requireAbsent(t, layout.DefaultStateDir)
}

func TestSupervisorRenovateRepoScopeCanDisableTheGlobalWatch(t *testing.T) {
	repo, home := homeGitRepo(t)
	writeUserGlobalConfig(t, home, "[supervisor.renovate]\nenabled = true\n")
	writeHomeLocal(t, homeLayoutOf(t, repo), "[supervisor.renovate]\nenabled = false\n")

	code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "renovate")
	if code != exitOK || errOut != "" {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	if !strings.HasPrefix(out, "renovate: disabled\nstate: ") {
		t.Fatalf("text output = %q, want a disabled summary", out)
	}
	_, out, _ = runCapture(t, "--repo", repo, "--json", "supervisor", "renovate")
	if doc := decodeRenovateDocument(t, out); doc["enabled"] != false || doc["active"] != false {
		t.Fatalf("enabled/active = %v/%v, want false/false", doc["enabled"], doc["active"])
	}
}

func TestSupervisorRenovateInsideGitCheckoutWithoutFlagsIsRepoScoped(t *testing.T) {
	repo, _ := homeGitRepo(t)
	t.Chdir(repo)
	code, out, errOut := runCapture(t, "supervisor", "renovate", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	doc := decodeRenovateDocument(t, out)
	if doc["scope"] != "repo" {
		t.Fatalf("scope = %v, want repo", doc["scope"])
	}
	requireSamePath(t, doc["repo_root"].(string), repo)
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Read-only `lotan supervisor renovate [--json]` command
func TestSupervisorRenovateOutsideGitFallsBackToUserGlobal(t *testing.T) {
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	stubGit(t, "", false)

	code, out, errOut := runCapture(t, "supervisor", "renovate", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("defaults: code %d stderr %q", code, errOut)
	}
	doc := decodeRenovateDocument(t, out)
	if doc["scope"] != "user" || doc["repo_root"] != "" || doc["enabled"] != false || doc["active"] != false ||
		!reflect.DeepEqual(doc["labels"], []any{}) {
		t.Fatalf("defaults document = %v", doc)
	}

	writeUserGlobalConfig(t, home, "[supervisor.renovate]\nenabled = true\nmerge_method = \"rebase\"\nauthors = [\"bot-a\", \"bot-b\"]\n")
	code, out, errOut = runCapture(t, "supervisor", "renovate")
	if code != exitOK || errOut != "" {
		t.Fatalf("enabled: code %d stderr %q", code, errOut)
	}
	want := "renovate: enabled (poll 15m, merge rebase, auto_merge_majors=false, max_fix_attempts=2, authors=bot-a,bot-b)\n" +
		"state: " + filepath.Join(home, ".lotan", "supervisor", "renovate-state.json") + "\n"
	if out != want {
		t.Fatalf("text output = %q, want %q", out, want)
	}
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Read-only `lotan supervisor renovate [--json]` command
func TestSupervisorRenovateRefusesInvalidAndCommittedConfig(t *testing.T) {
	t.Run("invalid local value", func(t *testing.T) {
		repo, home := homeGitRepo(t)
		writeUserGlobalConfig(t, home, "[supervisor.renovate]\nmerge_method = \"fast-forward\"\n")
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "renovate", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.renovate.merge_method") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
	t.Run("committed layer", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte("[supervisor.renovate]\nenabled = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "renovate", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.renovate") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
	t.Run("invalid user-global value outside git", func(t *testing.T) {
		isolateEnvironment(t)
		home := fitHome(t)
		t.Setenv("HOME", home)
		t.Chdir(t.TempDir())
		stubGit(t, "", false)
		writeUserGlobalConfig(t, home, "[supervisor.renovate]\npoll_interval_minutes = 0\n")
		code, out, errOut := runCapture(t, "supervisor", "renovate", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.renovate.poll_interval_minutes") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
	t.Run("unexpected positional", func(t *testing.T) {
		if code, _, _ := runCapture(t, "supervisor", "renovate", "extra"); code != exitUsage {
			t.Fatalf("code %d, want %d", code, exitUsage)
		}
	})
}

// supervisorLaunchHome is a private HOME, outside any repository, whose
// user-global [supervisor] command is set (unless command is empty), with
// herdr-core routed to a fake hc.
func supervisorLaunchHome(t *testing.T, command string) (*herdrcore.FakeHC, string) {
	t.Helper()
	fake := isolateSupervisorMux(t)
	home := daemonHome(t)
	body := "[supervisor]\nid = \"sup-box\"\n"
	if command != "" {
		body += "command = " + command + "\n"
	}
	writeUserGlobalConfig(t, home, body)
	return fake, home
}

func TestSupervisorStartIsSingletonAndStopClearsIt(t *testing.T) {
	_, home := supervisorLaunchHome(t, `["pi", "/skill:lotan-supervisor"]`)

	first := decodeJSON[supervisorStartDocument](t, mustRun(t, "--multiplexer", "herdr-core", "supervisor", "start", "--json"))
	if first.Schema != supervisorControlSchema || first.Action != "started" || first.SupervisorID != "sup-box" || first.TerminalID == "" {
		t.Fatalf("first start = %+v", first)
	}

	status := decodeJSON[supervisorStatusDocument](t, mustRun(t, "--multiplexer", "herdr-core", "supervisor", "status", "--json"))
	if status.Schema != supervisorStatusSchema || len(status.Supervisors) != 1 || !status.Supervisors[0].PaneAlive {
		t.Fatalf("status = %+v", status)
	}

	attachOut := mustRun(t, "--multiplexer", "herdr-core", "supervisor", "attach", "--id", "sup-box")
	if !strings.Contains(attachOut, "supervisor sup-box is live in herdr-core") {
		t.Fatalf("attach fallback = %q", attachOut)
	}

	stop := decodeJSON[supervisorStopDocument](t, mustRun(t, "--multiplexer", "herdr-core", "supervisor", "stop", "--json"))
	if stop.Action != "stopped" || len(stop.Stopped) != 1 || len(registryEntries(t, home)) != 0 {
		t.Fatalf("stop = %+v, registry %+v", stop, registryEntries(t, home))
	}
	stop = decodeJSON[supervisorStopDocument](t, mustRun(t, "--multiplexer", "herdr-core", "supervisor", "stop", "--json"))
	if stop.Action != "already_stopped" || stop.Stopped == nil {
		t.Fatalf("second stop = %+v", stop)
	}
}

func TestSupervisorStartRefusesHeadless(t *testing.T) {
	supervisorLaunchHome(t, `["pi"]`)
	if code, _, errOut := runCapture(t, "--multiplexer", "headless", "supervisor", "start"); code != exitError || !strings.Contains(errOut, "headless") {
		t.Fatalf("headless start = %d (stderr %q), want 2", code, errOut)
	}
}

func TestSupervisorHeartbeatDefaultsToTheManagedPaneID(t *testing.T) {
	isolateSupervisorMux(t)
	home := writeHubConfig(t, "127.0.0.1:1", false)
	t.Setenv("TMUX_PANE", "%3")
	t.Setenv(supervisor.EnvSupervisorID, "sup-managed")
	if code, _, errOut := runCapture(t, "supervisor", "heartbeat"); code != exitOK || errOut != "" {
		t.Fatalf("heartbeat = %d stderr=%q", code, errOut)
	}
	if entries := registryEntries(t, home); len(entries) != 1 || entries[0].SupervisorID != "sup-managed" {
		t.Fatalf("registry = %+v, want sup-managed", entries)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Unified read-only `lotan supervisor plugins [--json]` command
func TestSupervisorPluginsRepoScopeListsBuiltinsThenCustom(t *testing.T) {
	repo, home := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	writeUserGlobalConfig(t, home, "[supervisor.plugins.zeta]\nenabled = false\nskill = \"skills/zeta.md\"\n\n"+
		"[supervisor.plugins.backups]\nenabled = true\nskill = \"~/skills/backups.md\"\nwhen = \"each cycle\"\ncommand = [\"/usr/bin/backup\", \"--quick\"]\ninterval_seconds = 900\nconfig = { bucket = \"prod\" }\n")
	writeHomeLocal(t, layout, "[supervisor.closeout]\nenabled = true\n")

	var first string
	for _, argv := range [][]string{
		{"--repo", repo, "--json", "supervisor", "plugins"},
		{"--repo", repo, "supervisor", "plugins", "--json"},
	} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK || errOut != "" {
			t.Fatalf("%v: code %d stderr %q", argv, code, errOut)
		}
		if first == "" {
			first = out
		} else if out != first {
			t.Fatalf("%v: output differs between --json spellings", argv)
		}
	}
	var doc struct {
		Schema, Scope string
		RepoRoot      string           `json:"repo_root"`
		Plugins       []map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal([]byte(first), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, first)
	}
	if doc.Schema != "lotan.supervisor.plugins/v1" || doc.Scope != "repo" {
		t.Fatalf("document = %+v", doc)
	}
	requireSamePath(t, doc.RepoRoot, repo)
	var names []string
	for _, p := range doc.Plugins {
		names = append(names, p["name"].(string))
	}
	want := []string{"alerts", "closeout", "defects", "deploy", "devops", "host_hygiene", "renovate", "security", "self_release", "unblock", "vault", "backups", "zeta"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("order = %v, want %v", names, want)
	}
	closeout := doc.Plugins[1]
	if closeout["kind"] != "builtin" || closeout["cli_verb"] != "closeout" || closeout["enabled"] != true || closeout["active"] != true {
		t.Fatalf("closeout = %v", closeout)
	}
	if doc.Plugins[3]["enabled"] != false || doc.Plugins[3]["active"] != false {
		t.Fatalf("deploy = %v, want disabled and inactive", doc.Plugins[3])
	}
	backups := doc.Plugins[11]
	if backups["kind"] != "custom" || backups["active"] != true || backups["skill"] != filepath.Join(home, "skills", "backups.md") ||
		!reflect.DeepEqual(backups["command"], []any{"/usr/bin/backup", "--quick"}) || backups["interval_seconds"] != float64(900) ||
		!reflect.DeepEqual(backups["config"], map[string]any{"bucket": "prod"}) {
		t.Fatalf("backups = %v", backups)
	}
	if zeta := doc.Plugins[12]; zeta["active"] != false || zeta["skill"] != filepath.Join(doc.RepoRoot, "skills", "zeta.md") {
		t.Fatalf("zeta = %v, want inactive with its skill resolved against the repo", zeta)
	}
	if _, ok := doc.Plugins[12]["command"]; ok {
		t.Fatalf("zeta = %v, want command and interval_seconds omitted when unset", doc.Plugins[12])
	}

	code, out, _ := runCapture(t, "--repo", repo, "supervisor", "plugins")
	if code != exitOK || !strings.Contains(out, "closeout [builtin]: enabled (active) skill=.lotan/skills/lotan-supervisor-closeout.md\n") ||
		!strings.Contains(out, "zeta [custom]: disabled (inactive)") {
		t.Fatalf("text output = %d %q", code, out)
	}
	// Read-only: nothing was created for the supervisor or the repository's state.
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))
	requireAbsent(t, layout.DefaultStateDir)
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Unified read-only `lotan supervisor plugins [--json]` command
func TestSupervisorPluginsUserScopeOutsideGit(t *testing.T) {
	home := alertsHome(t, "[supervisor.vault]\nenabled = true\n")
	t.Chdir(t.TempDir())
	stubGit(t, "", false)

	code, out, errOut := runCapture(t, "supervisor", "plugins", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	var doc struct {
		Scope    string
		RepoRoot string `json:"repo_root"`
		Plugins  []struct {
			Name   string
			Active bool
		}
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if doc.Scope != "user" || doc.RepoRoot != "" || len(doc.Plugins) != 11 {
		t.Fatalf("document = %+v", doc)
	}
	for _, p := range doc.Plugins {
		if p.Active != (p.Name == "vault") {
			t.Errorf("%s active = %t", p.Name, p.Active)
		}
	}
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin
func TestSupervisorNewPluginVerbsEmitTheirSchema(t *testing.T) {
	repo, home := homeGitRepo(t)
	writeUserGlobalConfig(t, home, "[supervisor.self_release]\nenabled = true\nsource_repo = \"~/src/lotan\"\n\n"+
		"[supervisor.host_hygiene]\nenabled = true\ntmp_dir = \"~/tmp\"\n\n"+
		"[supervisor.closeout]\nmax_rebase_rounds = 5\nauto_close_research_epics = false\n\n"+
		"[supervisor.deploy]\npersona = \"other\"\nrequire_approval = false\n\n"+
		"[supervisor.devops]\nenabled = true\npoll_interval_minutes = 15\nretention_days = 60\ningest_url = \"https://hub.example/api/v1/repos/r1/devops/ingest\"\ningest_token_file = \"~/.devops-token\"\n\n"+
		"[supervisor.vault]\nenabled = true\naddress = \"https://vault.example:8200\"\ntoken_file = \"~/.vault-token-ops\"\nrenew_interval_minutes = 20\n\n"+
		"[supervisor.unblock]\nenabled = true\nstall_minutes = 30\ntransient_patterns = []\n\n"+
		"[supervisor.defects]\nenabled = true\nstorm_threshold = 20\nmax_drain_priority = 1\n\n"+
		"[supervisor.security]\nenabled = true\npoll_interval_minutes = 30\nmin_severity = \"critical\"\naudit_enabled = true\n")
	for verb, want := range map[string]map[string]any{
		"defects": {"enabled": true, "active": true, "poll_interval": "1m", "drain_mode": "auto", "storm_threshold": float64(20),
			"max_drain_priority": float64(1), "max_open_defects_per_repo": float64(5), "inbound_revert_poll": true,
			"store": filepath.Join(homeLayoutOf(t, repo).RepoDir, "defects.sqlite")},
		"closeout": {"enabled": false, "active": false, "max_rebase_rounds": float64(5), "auto_close_research_epics": false},
		"deploy":   {"enabled": false, "require_approval": false, "persona": "other"},
		"devops": {
			"enabled": true, "active": true, "poll_interval_minutes": float64(15), "retention_days": float64(60),
			"state_file": config.SupervisorDevOpsStatePath(home),
			"ingest_url": "https://hub.example/api/v1/repos/r1/devops/ingest", "ingest_token_file": filepath.Join(home, ".devops-token"),
		},
		"self-release": {"enabled": true, "active": true, "source_repo": filepath.Join(home, "src", "lotan"), "tag_prefix": "v"},
		"unblock":      {"enabled": true, "active": true, "stall_minutes": float64(30), "transient_patterns": []any{}},
		"vault": {"enabled": true, "active": true, "renew_interval_minutes": float64(20), "escalate_interactive_auth": true,
			"address": "https://vault.example:8200", "token_file": filepath.Join(home, ".vault-token-ops")},
		"host-hygiene": {"enabled": true, "tmp_dir": filepath.Join(home, "tmp"), "prune_percent": float64(70), "alert_percent": float64(80)},
		"security": {"enabled": true, "active": true, "poll_interval_minutes": float64(30), "poll_github": true,
			"min_severity": "critical", "max_open_beads": float64(3), "merge_method": "squash", "auto_rotate": false,
			"audit_enabled": true, "audit_interval_days": float64(7)},
	} {
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", verb, "--json")
		if code != exitOK || errOut != "" {
			t.Fatalf("%s: code %d stderr %q", verb, code, errOut)
		}
		doc := decodeRenovateDocument(t, out)
		want["schema"] = "lotan.supervisor." + verb + "/v1"
		want["scope"] = "repo"
		want["skill"] = ".lotan/skills/lotan-supervisor-" + verb + ".md"
		for k, v := range want {
			if !reflect.DeepEqual(doc[k], v) {
				t.Errorf("%s: %s = %#v, want %#v", verb, k, doc[k], v)
			}
		}
		requireSamePath(t, doc["repo_root"].(string), repo)
	}

	// An unset self_release.source_repo falls back to the repository.
	writeUserGlobalConfig(t, home, "")
	_, out, _ := runCapture(t, "--repo", repo, "--json", "supervisor", "self-release")
	requireSamePath(t, decodeRenovateDocument(t, out)["source_repo"].(string), repo)
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Unified read-only `lotan supervisor plugins [--json]` command
func TestSupervisorPluginsRefuseInvalidAndCommittedConfig(t *testing.T) {
	t.Run("invalid local value", func(t *testing.T) {
		repo, home := homeGitRepo(t)
		writeUserGlobalConfig(t, home, "[supervisor.closeout]\nmax_rebase_rounds = 0\n")
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "plugins", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.closeout.max_rebase_rounds") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
	t.Run("committed layer", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte("[supervisor.vault]\nenabled = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "plugins", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.vault") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
}

// TestAlertSourceOIDCProjectsNamesNeverValues checks that an OIDC source
// projects its env var NAMES (values set to sentinels that must not appear),
// an unset scopes list as [], and that a non-OIDC source omits `oidc`, in
// both `supervisor alerts --json` and `config --json`.
func TestAlertSourceOIDCProjectsNamesNeverValues(t *testing.T) {
	const sentinel = "OIDC-SECRET-SENTINEL-VALUE"
	t.Setenv("ZAPHON_OIDC_CLIENT_ID", sentinel)
	t.Setenv("ZAPHON_OIDC_CLIENT_SECRET", sentinel)
	// Run from a throwaway repo: layout probes that bypass the stubGit seam
	// must not shell out to git in an unowned checkout (exit 128 in containers).
	repo, _ := homeGitRepo(t)
	t.Chdir(repo)
	alertsHome(t, "[supervisor.alerts]\nenabled = true\n\n"+
		"[supervisor.alerts.sources.zaphon]\nprovider = \"discord\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\nchannel_patterns = [\"alerts\"]\n"+
		"[supervisor.alerts.sources.zaphon.oidc]\ntoken_url = \"https://auth.example.com/token\"\n"+
		"client_id_env = \"ZAPHON_OIDC_CLIENT_ID\"\nclient_secret_env = \"ZAPHON_OIDC_CLIENT_SECRET\"\n\n"+
		"[supervisor.alerts.sources.homelab]\nprovider = \"discord\"\ntransport = \"mcp\"\nserver = \"zaphon\"\nchannel_patterns = [\"alerts\"]\n")
	stubGit(t, "", false)

	for _, argv := range [][]string{{"supervisor", "alerts", "--json"}, {"--json", "config"}, {"supervisor", "plugins", "--json"}} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK || errOut != "" {
			t.Fatalf("%v = %d stderr=%q", argv, code, errOut)
		}
		if strings.Contains(out, sentinel) {
			t.Fatalf("%v leaked an env value: %s", argv, out)
		}
		for _, want := range []string{`"client_id_env": "ZAPHON_OIDC_CLIENT_ID"`, `"client_secret_env": "ZAPHON_OIDC_CLIENT_SECRET"`, `"scopes": []`} {
			if !strings.Contains(out, want) {
				t.Fatalf("%v missing %s in %s", argv, want, out)
			}
		}
		if strings.Count(out, `"oidc":`) != 1 {
			t.Fatalf("%v: oidc must appear once (zaphon only): %s", argv, out)
		}
	}
}

// `lotan config --json` prints the vault address/token_file and a custom
// plugin's command/interval_seconds as configured (token_file is not expanded).
func TestConfigJSONProjectsSupervisorVaultAndCustomPluginHook(t *testing.T) {
	repo, home := homeGitRepo(t)
	writeUserGlobalConfig(t, home, "[supervisor.vault]\nenabled = true\naddress = \"https://vault.example:8200\"\ntoken_file = \"~/.vault-token-ops\"\n\n"+
		"[supervisor.plugins.hook]\nenabled = true\nskill = \"hook.md\"\ncommand = [\"/usr/bin/check\", \"--fast\"]\ninterval_seconds = 120\n\n"+
		"[supervisor.plugins.plain]\nskill = \"plain.md\"\n")
	code, out, errOut := runCapture(t, "--repo", repo, "--json", "config")
	if code != exitOK {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	var doc struct {
		Supervisor struct {
			Vault   map[string]any            `json:"vault"`
			Plugins map[string]map[string]any `json:"plugins"`
		} `json:"supervisor"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	v := doc.Supervisor.Vault
	if v["enabled"] != true || v["address"] != "https://vault.example:8200" || v["token_file"] != "~/.vault-token-ops" {
		t.Errorf("vault = %v", v)
	}
	hook := doc.Supervisor.Plugins["hook"]
	if !reflect.DeepEqual(hook["command"], []any{"/usr/bin/check", "--fast"}) || hook["interval_seconds"] != float64(120) {
		t.Errorf("hook = %v", hook)
	}
	if plain := doc.Supervisor.Plugins["plain"]; !reflect.DeepEqual(plain["command"], []any{}) || plain["interval_seconds"] != float64(0) {
		t.Errorf("plain = %v, want command [] and interval_seconds 0", plain)
	}
}

func TestDefectBeadsAdapterFilesCausedByAndMetadata(t *testing.T) {
	spec := supervisorflows.DefectBeadSpec{
		Title: "defect: NPE in checkout", Description: "evidence", Type: "bug", Priority: 1,
		Labels: []string{"defect", "defect:repro-required"}, CausedBy: []string{"lotan-epic1"},
		Metadata: json.RawMessage(`{"defect_id":"def-1"}`),
	}
	r := &process.RecordingRunner{}
	r.Register([]string{"bd", "create"}, `{"id":"lotan-fix.1"}`, 0)
	target := supervisorflows.DefectsTarget{RepoRoot: "/repo"}
	id, err := (&bdDefectBeads{beadsOver(r)}).FileDefectBead(context.Background(), target, spec)
	if err != nil || id != "lotan-fix.1" {
		t.Fatalf("FileDefectBead = %q, %v", id, err)
	}
	want := []string{"bd", "create", "--json", "--title=defect: NPE in checkout", "--priority=1", "--description=evidence",
		"--type=bug", "--labels=defect,defect:repro-required", "--deps=caused-by:lotan-epic1", `--metadata={"defect_id":"def-1"}`}
	if len(r.Calls) != 1 || !slices.Equal(r.Calls[0], want) {
		t.Fatalf("argv = %q, want %q", r.Calls, want)
	}
	if r.CallOptions[0].Cwd != "/trackers/repo" {
		t.Errorf("ran in %q, want the repo's tracker dir", r.CallOptions[0].Cwd)
	}
	spec.CausedBy = []string{"--force"}
	if _, err := (&bdDefectBeads{beadsOver(r)}).FileDefectBead(context.Background(), target, spec); err == nil {
		t.Error("an option-shaped caused-by target was filed")
	}
}

func TestGitDefectRevertsReadsOnlyNewInboundReverts(t *testing.T) {
	repo, _ := homeGitRepo(t)
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		t.Setenv(k, v)
	}
	commit := func(msg string) {
		t.Helper()
		if out, err := exec.Command("git", "-C", repo, "commit", "-q", "--allow-empty", "-m", msg).CombinedOutput(); err != nil {
			t.Fatalf("git commit: %v\n%s", err, out)
		}
	}
	commit("Revert \"old\"\n\nThis reverts commit 1111111222222.")
	src := gitDefectReverts{run: process.Default}
	target := supervisorflows.DefectsTarget{RepoRoot: repo}
	evs, head, err := src.RevertEvents(context.Background(), target, "")
	if err != nil || len(evs) != 0 || head == "" {
		t.Fatalf("first poll = %d events, %q, %v; want only the resume point", len(evs), head, err)
	}
	commit("feat: unrelated")
	commit("Revert \"pay: retry\"\n\nThis reverts commit abcdef1234567.")
	evs, next, err := src.RevertEvents(context.Background(), target, head)
	if err != nil || len(evs) != 1 || next == head {
		t.Fatalf("second poll = %+v, %q, %v; want the one new revert", evs, next, err)
	}
	if evs[0].DeploySHA != "abcdef1234567" || evs[0].Validate() != nil {
		t.Errorf("event = %+v, want a valid git-revert event naming the reverted commit", evs[0])
	}
	if _, reset, err := src.RevertEvents(context.Background(), target, "0123456789abcdef0123456789abcdef01234567"); err == nil || reset != next {
		t.Errorf("unknown ref = %q, %v; want an error that still reports HEAD", reset, err)
	}
}
