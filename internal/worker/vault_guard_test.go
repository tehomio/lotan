package worker

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

func TestVaultGuardHelperStoreGetErase(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)

	sentinelPath := filepath.Join(tempHome, ".vault-token")
	sentinelBytes := []byte("hvs.sentinel-operator-token-unchanged\n")
	if err := os.WriteFile(sentinelPath, sentinelBytes, 0o600); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// Put a space and a single quote in the run dir name to prove both HCL
	// string quoting and POSIX sh single-quote escaping handle them cleanly.
	runDir := filepath.Join(t.TempDir(), "run dir 'quoted'")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	guard, err := setupVaultGuard(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("setupVaultGuard: %v", err)
	}
	t.Cleanup(guard.Cleanup)

	// Verify directory and file permissions.
	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s mode = %04o, want %04o", path, got, want)
		}
	}
	assertMode(guard.dir, 0o700)
	assertMode(guard.configPath, 0o600)
	assertMode(guard.helperPath, 0o700)

	hclBytes, err := os.ReadFile(guard.configPath)
	if err != nil {
		t.Fatalf("read vault.hcl: %v", err)
	}
	wantHCL := "token_helper = \"" + guard.helperPath + "\"\n"
	if string(hclBytes) != wantHCL {
		t.Errorf("vault.hcl = %q, want %q", string(hclBytes), wantHCL)
	}

	runHelper := func(arg, stdin string, extraEnv ...string) (stdout, stderr string) {
		t.Helper()
		cmd := exec.Command(guard.helperPath, arg)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + tempHome}, extraEnv...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("helper %s failed: %v (stderr: %q)", arg, err, errBuf.String())
		}
		return outBuf.String(), errBuf.String()
	}

	// 1. Fresh unleased worker: get prints nothing (never reads ~/.vault-token).
	if got, _ := runHelper("get", ""); got != "" {
		t.Fatalf("fresh get = %q, want empty", got)
	}

	// 2. Leased worker: get falls back to $VAULT_TOKEN_FILE when set and readable.
	leaseFile := filepath.Join(t.TempDir(), "leased-token")
	if err := os.WriteFile(leaseFile, []byte("hvs.leased-worker-token"), 0o600); err != nil {
		t.Fatalf("write leaseFile: %v", err)
	}
	if got, _ := runHelper("get", "", EnvVaultTokenFile+"="+leaseFile); got != "hvs.leased-worker-token" {
		t.Fatalf("leased get = %q, want %q", got, "hvs.leased-worker-token")
	}

	// 3. store writes stdin to 0600 per-run file inside guard dir.
	runHelper("store", "hvs.per-run-stored-token")
	assertMode(guard.tokenPath, 0o600)

	// 4. get prefers the per-run stored token over $VAULT_TOKEN_FILE.
	if got, _ := runHelper("get", "", EnvVaultTokenFile+"="+leaseFile); got != "hvs.per-run-stored-token" {
		t.Fatalf("get after store = %q, want %q", got, "hvs.per-run-stored-token")
	}

	// 5. erase removes only the per-run file; get falls back to $VAULT_TOKEN_FILE or empty.
	runHelper("erase", "")
	if _, err := os.Stat(guard.tokenPath); !os.IsNotExist(err) {
		t.Errorf("tokenPath still exists after erase (stat err: %v)", err)
	}
	if got, _ := runHelper("get", ""); got != "" {
		t.Fatalf("get after erase (unleased) = %q, want empty", got)
	}
	if got, _ := runHelper("get", "", EnvVaultTokenFile+"="+leaseFile); got != "hvs.leased-worker-token" {
		t.Fatalf("get after erase (leased) = %q, want %q", got, "hvs.leased-worker-token")
	}

	// 6. Sentinel ~/.vault-token was never modified.
	gotSentinel, err := os.ReadFile(sentinelPath)
	if err != nil {
		t.Fatalf("read sentinel: %v", err)
	}
	if !bytes.Equal(gotSentinel, sentinelBytes) {
		t.Fatalf("sentinel ~/.vault-token changed: got %q, want %q", gotSentinel, sentinelBytes)
	}
}

func TestRunExportsVaultGuardToChildAndGrandchildAndCleansUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	jPath := journalPath(t)
	runDir := filepath.Dir(jPath)

	var outBuf, errBuf bytes.Buffer
	code := Run(Options{
		RunID:       "vault-guard-run",
		JournalFile: jPath,
		// Deny VAULT_* in env_policy to verify VAULT_CONFIG_PATH is injected after deny.
		EnvPolicy: config.EnvPolicy{
			Mode: config.EnvPolicyInherit,
			Deny: []string{"VAULT_*"},
		},
		Argv: []string{
			"sh", "-c",
			`child="$VAULT_CONFIG_PATH"; grand=$(sh -c 'printf "%s" "$VAULT_CONFIG_PATH"'); test -f "$child"; printf '%s|%s' "$child" "$grand"`,
		},
		Clock:  frozen,
		stdout: &outBuf,
		stderr: &errBuf,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0 (stderr: %q)", code, errBuf.String())
	}

	parts := strings.Split(outBuf.String(), "|")
	if len(parts) != 2 || parts[0] == "" || parts[0] != parts[1] {
		t.Fatalf("child|grandchild VAULT_CONFIG_PATH = %q, want matching non-empty paths", outBuf.String())
	}
	cfgPath := parts[0]
	guardDir := filepath.Dir(cfgPath)
	if !withinDir(guardDir, runDir) {
		t.Errorf("guardDir = %q, want under runDir %q", guardDir, runDir)
	}
	if _, err := os.Stat(guardDir); !os.IsNotExist(err) {
		t.Errorf("guardDir %q still exists after Run returned (stat err: %v)", guardDir, err)
	}
}

func TestRunVaultGuardOptOutViaExtraEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	jPath := journalPath(t)
	runDir := filepath.Dir(jPath)
	customConfig := filepath.Join(t.TempDir(), "custom-vault.hcl")

	var outBuf, errBuf bytes.Buffer
	code := Run(Options{
		RunID:       "vault-guard-optout",
		JournalFile: jPath,
		ExtraEnv: map[string]string{
			EnvVaultConfigPath: customConfig,
		},
		Argv:   []string{"sh", "-c", `printf '%s' "$VAULT_CONFIG_PATH"`},
		Clock:  frozen,
		stdout: &outBuf,
		stderr: &errBuf,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0 (stderr: %q)", code, errBuf.String())
	}
	if got := outBuf.String(); got != customConfig {
		t.Fatalf("child VAULT_CONFIG_PATH = %q, want %q", got, customConfig)
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", runDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "vault-guard-") {
			t.Errorf("unexpected guard dir %q created despite ExtraEnv opt-out", entry.Name())
		}
	}
}

func TestRunVaultGuardFailOpenOnWriteError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Point both runDir and TMPDIR at a non-writable file path so MkdirTemp fails.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	t.Setenv("TMPDIR", blocker)

	var outBuf, errBuf bytes.Buffer
	code := Run(Options{
		RunID:       "vault-guard-failopen",
		JournalFile: filepath.Join(blocker, "journal.jsonl"),
		Argv:        []string{"sh", "-c", `printf 'ok'`},
		Clock:       frozen,
		stdout:      &outBuf,
		stderr:      &errBuf,
	})
	if code != 0 {
		t.Fatalf("Run returned %d, want 0 on fail-open (stderr: %q)", code, errBuf.String())
	}
	if outBuf.String() != "ok" {
		t.Fatalf("stdout = %q, want %q", outBuf.String(), "ok")
	}
	if !strings.Contains(errBuf.String(), "could not set up vault guard") {
		t.Errorf("stderr = %q, want diagnostic line for vault guard setup failure", errBuf.String())
	}
}

// pickFreeLoopbackAddr binds an ephemeral port on 127.0.0.1 and releases it so
// the caller can pass it to an isolated local test server.
func pickFreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

// TestVaultGuardRealVaultHelper is invoked as a subprocess by
// TestRunVaultGuardProtectsSentinelWithRealVault so the child (or grandchild)
// drives a real `vault server -dev` (without -dev-no-store-token) and polls
// readiness with a deadline + ticker instead of a busy shell loop.
func TestVaultGuardRealVaultHelper(t *testing.T) {
	if os.Getenv("LOTAN_VAULT_GUARD_REAL_VAULT_HELPER") != "1" {
		return
	}

	listenAddr := os.Getenv("LISTEN_ADDR")
	devRoot := os.Getenv("DEV_ROOT")
	pidFile := os.Getenv("PID_FILE")
	serverLogPath := os.Getenv("SERVER_LOG")

	logFile, err := os.Create(serverLogPath)
	if err != nil {
		t.Fatalf("create server log: %v", err)
	}
	defer func() { _ = logFile.Close() }()

	srv := exec.Command("vault", "server", "-dev", "-dev-root-token-id="+devRoot, "-dev-listen-address="+listenAddr)
	srv.Stdout = logFile
	srv.Stderr = logFile
	if err := srv.Start(); err != nil {
		t.Fatalf("start vault server -dev: %v", err)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(srv.Process.Pid)+"\n"), 0o600); err != nil {
		_ = srv.Process.Kill()
		t.Fatalf("write pid file: %v", err)
	}

	var srvErr error
	srvDone := make(chan struct{})
	go func() {
		srvErr = srv.Wait()
		close(srvDone)
	}()

	stopped := false
	defer func() {
		if stopped {
			return
		}
		_ = srv.Process.Signal(syscall.SIGTERM)
		select {
		case <-srvDone:
		case <-time.After(5 * time.Second):
			_ = srv.Process.Kill()
			<-srvDone
		}
	}()

	deadline := time.After(15 * time.Second)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if err := exec.Command("vault", "status").Run(); err == nil {
			break
		}
		select {
		case <-srvDone:
			stopped = true
			logBytes, _ := os.ReadFile(serverLogPath)
			t.Fatalf("vault dev server exited early (%v):\n%s", srvErr, logBytes)
		case <-deadline:
			logBytes, _ := os.ReadFile(serverLogPath)
			t.Fatalf("vault dev server did not become ready before deadline:\n%s", logBytes)
		case <-ticker.C:
		}
	}

	if out, err := exec.Command("vault", "login", "-no-print", devRoot).CombinedOutput(); err != nil {
		t.Fatalf("vault login failed: %v\n%s", err, out)
	}

	printOut, err := exec.Command("vault", "print", "token").CombinedOutput()
	if err != nil {
		t.Fatalf("vault print token failed: %v\n%s", err, printOut)
	}
	fmt.Printf("VAULT_CONFIG_PATH=%s\nSTORED_TOKEN=%s\n", os.Getenv(EnvVaultConfigPath), strings.TrimSpace(string(printOut)))
}

// TestRunVaultGuardProtectsSentinelWithRealVault is the host-gated proof using
// the real `vault` binary in a temporary HOME containing a sentinel
// ~/.vault-token. Per bead lotan-q81xw.8 owner requirement, this proves a real
// `vault server -dev` (WITHOUT -dev-no-store-token) and `vault login <root>`
// under worker.Run's guard for both a direct worker child and a grandchild
// subagent, verifying that:
//   - the dev server starts and serves requests cleanly,
//   - vault login stores and retrieves the dev token through the per-run guard,
//   - the sentinel ~/.vault-token in temp HOME is byte-identical afterwards.
func TestRunVaultGuardProtectsSentinelWithRealVault(t *testing.T) {
	vaultBin, err := exec.LookPath("vault")
	if err != nil {
		t.Skipf("vault binary not on PATH: %v", err)
	}
	t.Logf("using real vault binary: %s", vaultBin)

	selfBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cases := []struct {
		name       string
		grandchild bool
	}{
		{name: "direct_child", grandchild: false},
		{name: "grandchild_subagent", grandchild: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tempHome := t.TempDir()
			t.Setenv("HOME", tempHome)

			sentinelPath := filepath.Join(tempHome, ".vault-token")
			sentinelBytes := []byte("hvs.sentinel-prod-login-must-not-change-0123456789\n")
			if err := os.WriteFile(sentinelPath, sentinelBytes, 0o600); err != nil {
				t.Fatalf("write sentinel ~/.vault-token: %v", err)
			}

			listenAddr := pickFreeLoopbackAddr(t)
			vaultAddr := "http://" + listenAddr
			devRootToken := "root"
			pidFile := filepath.Join(t.TempDir(), "vault-dev.pid")
			serverLog := filepath.Join(t.TempDir(), "vault-dev.log")

			// Guarantee the dev server is terminated even if the child aborts early.
			t.Cleanup(func() {
				raw, err := os.ReadFile(pidFile)
				if err != nil {
					return
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
				if err != nil || pid <= 0 {
					return
				}
				_ = syscall.Kill(pid, syscall.SIGTERM)
			})

			var argv []string
			if tc.grandchild {
				// Spawn a grandchild process ("subagent") inheriting the worker environment.
				argv = []string{"sh", "-c", `"$HELPER_BIN" -test.run=^TestVaultGuardRealVaultHelper$`}
			} else {
				argv = []string{selfBin, "-test.run=^TestVaultGuardRealVaultHelper$"}
			}

			extra := map[string]string{
				"LOTAN_VAULT_GUARD_REAL_VAULT_HELPER": "1",
				EnvVaultAddr:                          vaultAddr,
				"LISTEN_ADDR":                         listenAddr,
				"DEV_ROOT":                            devRootToken,
				"PID_FILE":                            pidFile,
				"SERVER_LOG":                          serverLog,
			}
			if tc.grandchild {
				extra["HELPER_BIN"] = selfBin
			}

			jPath := journalPath(t)
			var outBuf, errBuf bytes.Buffer
			code := Run(Options{
				RunID:       "real-vault-" + tc.name,
				JournalFile: jPath,
				ExtraEnv:    extra,
				Argv:        argv,
				Clock:       frozen,
				stdout:      &outBuf,
				stderr:      &errBuf,
			})
			if code != 0 {
				t.Fatalf("Run returned %d, want 0\nstdout:\n%s\nstderr:\n%s", code, outBuf.String(), errBuf.String())
			}

			if !strings.Contains(outBuf.String(), "STORED_TOKEN="+devRootToken) {
				t.Fatalf("expected stored dev root token in stdout, got:\n%s\nstderr:\n%s", outBuf.String(), errBuf.String())
			}

			var cfgPath string
			for _, line := range strings.Split(outBuf.String(), "\n") {
				if v, ok := strings.CutPrefix(line, "VAULT_CONFIG_PATH="); ok {
					cfgPath = strings.TrimSpace(v)
				}
			}
			if cfgPath == "" {
				t.Fatalf("missing VAULT_CONFIG_PATH in stdout:\n%s", outBuf.String())
			}
			if _, err := os.Stat(filepath.Dir(cfgPath)); !os.IsNotExist(err) {
				t.Errorf("guard dir %q still exists after Run returned (stat err: %v)", filepath.Dir(cfgPath), err)
			}

			gotSentinel, err := os.ReadFile(sentinelPath)
			if err != nil {
				t.Fatalf("read sentinel ~/.vault-token after run: %v", err)
			}
			if !bytes.Equal(gotSentinel, sentinelBytes) {
				t.Fatalf("sentinel ~/.vault-token was modified!\ngot:  %q\nwant: %q", gotSentinel, sentinelBytes)
			}

			t.Logf("%s: dev server started at %s, vault login succeeded via guard, sentinel ~/.vault-token byte-identical (%d bytes)",
				tc.name, vaultAddr, len(gotSentinel))
		})
	}
}
