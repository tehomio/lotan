package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
)

const supervisorTestToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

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

func TestSupervisorHeartbeatAndOffline(t *testing.T) {
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev", AuthToken: supervisorTestToken})
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	writeHubConfig(t, addr, true)
	t.Setenv("HC_TERMINAL_ID", "term-42")

	// Heartbeat registers the supervisor with default machine "local" and HC_TERMINAL_ID.
	code, out, errOut := runCapture(t, "--json", "supervisor", "heartbeat", "--id", "sup-test", "--status", "watching 2 repos", "--client-id", "cid-1")
	if code != exitOK || errOut != "" {
		t.Fatalf("heartbeat = %d stdout=%q stderr=%q", code, out, errOut)
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		t.Fatalf("json output %q: %v", out, err)
	}
	if info["supervisorId"] != "sup-test" || info["terminalMachine"] != "local" || info["terminalId"] != "term-42" || info["terminalClientId"] != "cid-1" {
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

func TestSupervisorHeartbeatDoesNothingWhenTheHubIsDisabled(t *testing.T) {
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
