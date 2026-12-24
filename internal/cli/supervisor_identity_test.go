package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func resetAdminFallbackWarnForTest(t *testing.T) {
	t.Helper()
	adminFallbackWarnMu.Lock()
	prevWarned := adminFallbackWarned
	adminFallbackWarned = false
	adminFallbackWarnMu.Unlock()
	t.Cleanup(func() {
		adminFallbackWarnMu.Lock()
		adminFallbackWarned = prevWarned
		adminFallbackWarnMu.Unlock()
	})
}

func writeTestTokenFile(t *testing.T, dir, name, token string, perm os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(token+"\n"), perm); err != nil {
		t.Fatalf("write token file %s: %v", p, err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}
	return p
}

func writeUserServerConfig(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".lotan")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorTokenSelectionByCaller(t *testing.T) {
	const (
		adminTok = "admin-token-0123456789abcdef0123456789"
		supTok   = "super-token-0123456789abcdef0123456789"
		envTok   = "envsp-token-0123456789abcdef0123456789"
	)

	var (
		mu        sync.Mutex
		gotAuth   string
		gotActor  string
		hitCounts int
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotActor = r.Header.Get(hubserver.HeaderLotanActor)
		hitCounts++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"repos":[]}`))
	}))
	t.Cleanup(ts.Close)
	addr := strings.TrimPrefix(ts.URL, "http://")

	t.Run("shell uses admin token even when supervisor token is configured", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "")
		t.Setenv(config.SupervisorTokenFileEnv, "")
		t.Setenv(hubAdminTokenEnv, "")

		adminFile := writeTestTokenFile(t, home, "admin.token", adminTok, 0o600)
		supFile := writeTestTokenFile(t, home, "sup.token", supTok, 0o600)
		writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n", addr, adminFile, supFile))

		resetAdminFallbackWarnForTest(t)

		var stdout, stderr bytes.Buffer
		code := run([]string{"supervisor", "repos"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		mu.Lock()
		auth, actor := gotAuth, gotActor
		mu.Unlock()
		if auth != "Bearer "+adminTok {
			t.Fatalf("got Authorization %q, want admin token", auth)
		}
		if actor != "" {
			t.Fatalf("shell invocation must not send X-Lotan-Actor, got %q", actor)
		}
		if strings.Contains(stderr.String(), "warning:") {
			t.Fatalf("shell invocation must not emit admin-fallback warning; stderr=%q", stderr.String())
		}
	})

	t.Run("runtime prefers env supervisor token over config and sends X-Lotan-Actor", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(supervisor.EnvSupervisorID, "sup-box")
		t.Setenv(hubAdminTokenEnv, "")

		adminFile := writeTestTokenFile(t, home, "admin.token", adminTok, 0o600)
		supFile := writeTestTokenFile(t, home, "sup.token", supTok, 0o600)
		envSupFile := writeTestTokenFile(t, home, "env-sup.token", envTok, 0o600)
		t.Setenv(config.SupervisorTokenFileEnv, envSupFile)
		writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n", addr, adminFile, supFile))

		resetAdminFallbackWarnForTest(t)

		var stdout, stderr bytes.Buffer
		code := run([]string{"supervisor", "repos"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		mu.Lock()
		auth, actor := gotAuth, gotActor
		mu.Unlock()
		if auth != "Bearer "+envTok {
			t.Fatalf("got Authorization %q, want env supervisor token", auth)
		}
		if actor != "supervisor/sup-box" {
			t.Fatalf("got X-Lotan-Actor %q, want supervisor/sup-box", actor)
		}
		if strings.Contains(stderr.String(), "warning:") {
			t.Fatalf("unexpected fallback warning: %q", stderr.String())
		}
	})

	t.Run("runtime without supervisor token falls back to admin and warns once per process", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(supervisor.EnvSupervisorID, "sup-fallback")
		t.Setenv(config.SupervisorTokenFileEnv, "")
		t.Setenv(hubAdminTokenEnv, "")

		adminFile := writeTestTokenFile(t, home, "admin.token", adminTok, 0o600)
		writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\n", addr, adminFile))

		resetAdminFallbackWarnForTest(t)

		var stderr1, stderr2 bytes.Buffer
		var stdout1, stdout2 bytes.Buffer
		if code := run([]string{"supervisor", "repos"}, &stdout1, &stderr1); code != exitOK {
			t.Fatalf("first exit=%d stderr=%s", code, stderr1.String())
		}
		if code := run([]string{"supervisor", "repos"}, &stdout2, &stderr2); code != exitOK {
			t.Fatalf("second exit=%d stderr=%s", code, stderr2.String())
		}
		mu.Lock()
		auth, actor := gotAuth, gotActor
		mu.Unlock()
		if auth != "Bearer "+adminTok {
			t.Fatalf("got Authorization %q, want admin fallback token", auth)
		}
		if actor != "supervisor/sup-fallback" {
			t.Fatalf("got X-Lotan-Actor %q, want supervisor/sup-fallback", actor)
		}
		lines := strings.Split(strings.TrimSpace(stderr1.String()), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], "admin token") {
			t.Fatalf("want exactly 1 fallback warning line on first stderr, got %q", stderr1.String())
		}
		if stderr2.Len() != 0 {
			t.Fatalf("want no fallback warning on second stderr (once per process), got %q", stderr2.String())
		}
	})

	t.Run("unreadable 0644 supervisor token fails naming file with no fallback and zero requests", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(config.SupervisorTokenFileEnv, "")
		t.Setenv(hubAdminTokenEnv, "")

		adminFile := writeTestTokenFile(t, home, "admin.token", adminTok, 0o600)
		badSupFile := writeTestTokenFile(t, home, "bad-sup.token", supTok, 0o644)
		writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n", addr, adminFile, badSupFile))

		mu.Lock()
		before := hitCounts
		mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := run([]string{"supervisor", "repos"}, &stdout, &stderr)
		if code == exitOK {
			t.Fatalf("expected failure for 0644 supervisor token, got exit 0")
		}
		if !strings.Contains(stderr.String(), "bad-sup.token") {
			t.Fatalf("stderr must name the unreadable token file, got %q", stderr.String())
		}
		mu.Lock()
		after := hitCounts
		mu.Unlock()
		if after != before {
			t.Fatalf("hub received %d request(s) despite unreadable supervisor token", after-before)
		}

		// supervisor run also fails closed before starting.
		server := config.Server{Enabled: true, Address: addr, AdminTokenFile: adminFile, SupervisorTokenFile: badSupFile}
		if _, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{Home: home, ID: "sup-1", Server: server}); err == nil || !strings.Contains(err.Error(), "bad-sup.token") {
			t.Fatalf("buildSupervisorRunnerConfig want error naming bad-sup.token, got %v", err)
		}
	})
}

func TestSupervisorStatusReportsHubCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.SupervisorTokenFileEnv, "")

	writeUserServerConfig(t, home, "[server]\nenabled = true\naddress = \"127.0.0.1:1\"\n")
	doc := decodeJSON[supervisorStatusDocument](t, mustRun(t, "supervisor", "status", "--json"))
	if doc.HubCredential != hubCredentialAdminFallback {
		t.Fatalf("hub_credential = %q, want %q", doc.HubCredential, hubCredentialAdminFallback)
	}
	if len(doc.Warnings) == 0 || !strings.Contains(strings.Join(doc.Warnings, "\n"), "admin token") {
		t.Fatalf("expected admin-fallback warning in status warnings, got %v", doc.Warnings)
	}

	supFile := writeTestTokenFile(t, home, "sup.token", "super-token-0123456789abcdef0123456789", 0o600)
	t.Setenv(config.SupervisorTokenFileEnv, supFile)
	doc = decodeJSON[supervisorStatusDocument](t, mustRun(t, "supervisor", "status", "--json"))
	if doc.HubCredential != hubCredentialSupervisor {
		t.Fatalf("hub_credential = %q, want %q", doc.HubCredential, hubCredentialSupervisor)
	}
	if strings.Contains(strings.Join(doc.Warnings, "\n"), "admin token") {
		t.Fatalf("unexpected admin-fallback warning when supervisor token is configured: %v", doc.Warnings)
	}
}

func TestSupervisorServerActionPrintsOwnerWarningsAndRefusalHint(t *testing.T) {
	t.Run("2xx reply warnings print to stderr without corrupting json stdout", func(t *testing.T) {
		startActionHub(t, http.StatusOK, `{"merged":true,"number":12,"method":"squash","warnings":["release-owned-by:aaron"]}`)
		var stdout, stderr bytes.Buffer
		code := run([]string{"supervisor", "pr", "merge", "--hub-repo", "tehomio/lotan", "--head-sha", "abc", "--json", "12"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "warning: release-owned-by:aaron") {
			t.Fatalf("stderr missing owner warning: %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), `"release-owned-by:aaron"`) {
			t.Fatalf("stdout json missing warnings: %q", stdout.String())
		}
	})

	t.Run("409 release-owned-by-other prints refusal hint", func(t *testing.T) {
		startActionHub(t, http.StatusConflict, `{"error":"release-owned-by-other","message":"release is owned by aaron"}`)
		var stdout, stderr bytes.Buffer
		code := run([]string{"supervisor", "pr", "merge", "--hub-repo", "tehomio/lotan", "--head-sha", "abc", "12"}, &stdout, &stderr)
		if code != exitHubRefused {
			t.Fatalf("exit=%d, want %d", code, exitHubRefused)
		}
		if !strings.Contains(stderr.String(), "hint:") || !strings.Contains(stderr.String(), "do not retry") {
			t.Fatalf("stderr missing release-owned-by-other hint: %q", stderr.String())
		}
	})
}

func TestSupervisorDeclaredActorWarnsOnceForOverlongID(t *testing.T) {
	invalidDeclaredActorWarnMu.Lock()
	prev := invalidDeclaredActorWarned
	invalidDeclaredActorWarned = false
	invalidDeclaredActorWarnMu.Unlock()
	t.Cleanup(func() {
		invalidDeclaredActorWarnMu.Lock()
		invalidDeclaredActorWarned = prev
		invalidDeclaredActorWarnMu.Unlock()
	})

	// A valid id must not warn; checked first, while the once-flag is still unset.
	var ok bytes.Buffer
	_ = supervisorDeclaredActor(&ok, true, "good-id")
	if ok.Len() != 0 {
		t.Fatalf("valid id warned: %q", ok.String())
	}

	id := strings.Repeat("h", 70)
	var buf bytes.Buffer
	for range 2 {
		if got := supervisorDeclaredActor(&buf, true, id); got != "supervisor/"+id {
			t.Fatalf("supervisorDeclaredActor = %q, want the untruncated id", got)
		}
	}
	if n := strings.Count(buf.String(), "not a valid declared actor"); n != 1 {
		t.Fatalf("warning count = %d, want 1; output %q", n, buf.String())
	}
}
