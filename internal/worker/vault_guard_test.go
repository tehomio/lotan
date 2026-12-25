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
	wantHCL := fmt.Sprintf("token_helper = %s\n", strconv.Quote(guard.helperPath))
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

	// 3. store writes stdin to 0600 per-run file inside guard dir and emits stderr notice.
	_, storeErr := runHelper("store", "hvs.per-run-stored-token")
	if !strings.Contains(storeErr, "per-run guard") {
		t.Errorf("store stderr = %q, want per-run guard notice", storeErr)
	}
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

// TestRunVaultGuardProtectsSentinelWithRealVault is the host-gated proof using
// the real `vault` binary in a temporary HOME containing a sentinel
// ~/.vault-token. It runs `vault server -dev` (WITHOUT -dev-no-store-token)
// and `vault login <root>` under worker.Run's guard both directly as the worker
// child and from a grandchild subshell ("subagent"), proving that:
//   - the dev server starts and serves requests cleanly,
//   - vault login stores and retrieves the dev token through the per-run guard,
//   - the sentinel ~/.vault-token in temp HOME is byte-identical afterwards.
func TestRunVaultGuardProtectsSentinelWithRealVault(t *testing.T) {
	vaultBin, err := exec.LookPath("vault")
	if err != nil {
		t.Skipf("vault binary not on PATH: %v", err)
	}
	t.Logf("using real vault binary: %s", vaultBin)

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

			// Inner script: start `vault server -dev` WITHOUT -dev-no-store-token,
			// poll readiness via `vault status` up to a bounded iteration budget,
			// run `vault login`, read back the stored token with `vault print token`,
			// and stop the dev server cleanly.
			innerScript := `
set -eu
vault server -dev -dev-root-token-id="$DEV_ROOT" -dev-listen-address="$LISTEN_ADDR" >"$SERVER_LOG" 2>&1 &
pid=$!
printf '%s\n' "$pid" > "$PID_FILE"
cleanup() {
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}
trap cleanup EXIT

ready=0
i=0
while [ "$i" -lt 200 ]; do
  if vault status >/dev/null 2>&1; then
    ready=1
    break
  fi
  if ! kill -0 "$pid" 2>/dev/null; then
    echo "vault dev server exited early" >&2
    cat "$SERVER_LOG" >&2
    exit 1
  fi
  i=$((i + 1))
done
if [ "$ready" -ne 1 ]; then
  echo "vault dev server did not become ready" >&2
  cat "$SERVER_LOG" >&2
  exit 1
fi

vault login -no-print "$DEV_ROOT" >/dev/null
got_token=$(vault print token)
printf 'VAULT_CONFIG_PATH=%s\nSTORED_TOKEN=%s\n' "$VAULT_CONFIG_PATH" "$got_token"
`
			var argv []string
			if tc.grandchild {
				// Spawn a grandchild sh ("subagent") inheriting the worker environment.
				argv = []string{"sh", "-c", `sh -c "$INNER_SCRIPT"`}
			} else {
				argv = []string{"sh", "-c", innerScript}
			}

			extra := map[string]string{
				EnvVaultAddr:  vaultAddr,
				"LISTEN_ADDR": listenAddr,
				"DEV_ROOT":    devRootToken,
				"PID_FILE":    pidFile,
				"SERVER_LOG":  serverLog,
			}
			if tc.grandchild {
				extra["INNER_SCRIPT"] = innerScript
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
