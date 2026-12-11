package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
)

func writeHubAddressConfig(t *testing.T, addr string) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".shachar")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "[server]\naddress = \"" + addr + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

func TestSupervisorHeartbeatAndOffline(t *testing.T) {
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev"})
	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	writeHubAddressConfig(t, addr)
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
	ts := httptest.NewServer(hubserver.New(hubserver.Options{}).Handler())
	addr := strings.TrimPrefix(ts.URL, "http://")
	ts.Close()
	writeHubAddressConfig(t, addr)

	code, _, errOut := runCapture(t, "supervisor", "heartbeat", "--id", "sup-1", "--status", "ok")
	if code != exitError || !strings.Contains(errOut, "supervisor heartbeat:") {
		t.Fatalf("unreachable hub = %d stderr=%q, want exitError", code, errOut)
	}

	if code, _, errOut := runCapture(t, "supervisor"); code != exitUsage || !strings.Contains(errOut, "needs a verb") {
		t.Fatalf("missing verb = %d stderr=%q, want exitUsage", code, errOut)
	}
}
