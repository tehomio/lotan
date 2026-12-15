package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	dir := filepath.Join(home, ".shachar")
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
	t.Setenv(legacyHubURLEnv, "")
	return home
}

// TestSupervisorHeartbeatHubURLEnvDualRead pins the Expand dual-read of the
// hub URL override: LOTAN_HUB wins over SHACHAR_HUB, and SHACHAR_HUB alone is
// still honoured; either replaces the [server] address.
func TestSupervisorHeartbeatHubURLEnvDualRead(t *testing.T) {
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev", AuthToken: supervisorTestToken})
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	for _, tc := range []struct{ name, lotan, legacy string }{
		{"canonical wins", ts.URL, "http://127.0.0.1:1"},
		{"legacy alone", "", ts.URL + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeHubConfig(t, "127.0.0.1:1", true) // unreachable unless overridden
			t.Setenv(hubURLEnv, tc.lotan)
			t.Setenv(legacyHubURLEnv, tc.legacy)
			id := "sup-" + strings.ReplaceAll(tc.name, " ", "-")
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
		})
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
