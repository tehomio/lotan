package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"golang.org/x/sys/unix"
)

const testCredentialEnv = "SHACHAR_TEST_INIT_CREDENTIAL"

func writeCredentialFixture(t *testing.T, value string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertCredential(t *testing.T, src config.Telemetry, wantToken, wantReason string) {
	t.Helper()
	token, reason := readCredential(src)
	if token != wantToken || reason != wantReason {
		// Do not echo an unexpected reason: a regression might put the token in it.
		t.Errorf("credential token matched=%t, reason matched=%t (want reason %q)", token == wantToken, reason == wantReason, wantReason)
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init reads the token through the operator's Vault session
func TestCredentialSources(t *testing.T) {
	t.Run("vault", func(t *testing.T) {
		log := fakeVault(t, "ok", telSentinel)
		t.Setenv("VAULT_AGENT_ADDR", "https://unused.example.invalid")
		src := config.Telemetry{
			VaultAddress: "https://vault.example.invalid",
			VaultSecret:  "kv/otlp-gateway",
			VaultField:   "ingest_token",
		}
		assertCredential(t, src, telSentinel, "")
		if calls := vaultCalls(t, log); len(calls) != 1 || calls[0] != telCall {
			t.Fatal("expected exactly one unchanged vault invocation")
		}
		agentAddr, err := os.ReadFile(os.Getenv("FAKE_VAULT_AGENT_ADDR"))
		if err != nil || string(agentAddr) != "<unset>" {
			t.Fatal("vault child must not inherit VAULT_AGENT_ADDR")
		}
	})
	t.Run("non-vault", func(t *testing.T) {
		log := fakeVault(t, "fail", "")
		t.Setenv(testCredentialEnv, telSentinel)
		assertCredential(t, config.Telemetry{CredentialEnv: testCredentialEnv}, telSentinel, "")
		for _, mode := range []os.FileMode{0o600, 0o400} {
			path := writeCredentialFixture(t, telSentinel+"\n", mode)
			assertCredential(t, config.Telemetry{CredentialFile: path}, telSentinel, "")
		}
		assertCredential(t, config.Telemetry{}, "", "")
		if len(vaultCalls(t, log)) != 0 {
			t.Fatal("vault ran for an env, file, or absent credential source")
		}
	})
}

func TestCredentialVaultFailureReasons(t *testing.T) {
	for _, tc := range []struct{ mode, reason string }{
		{"absent", "vault-cli-missing"},
		{"fail", "vault-read-failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			fakeVault(t, tc.mode, telSentinel)
			assertCredential(t, config.Telemetry{
				VaultAddress: "https://vault.example.invalid",
				VaultSecret:  "kv/otlp-gateway",
				VaultField:   "ingest_token",
			}, "", tc.reason)
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init reads the token through the operator's Vault session
func TestCredentialEnvUnset(t *testing.T) {
	src := config.Telemetry{CredentialEnv: testCredentialEnv}
	t.Setenv(testCredentialEnv, "")
	t.Run("empty", func(t *testing.T) {
		assertCredential(t, src, "", "credential-env-unset")
	})
	t.Run("missing", func(t *testing.T) {
		if err := os.Unsetenv(testCredentialEnv); err != nil {
			t.Fatal(err)
		}
		assertCredential(t, src, "", "credential-env-unset")
	})
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init reads the token through the operator's Vault session
func TestCredentialFileRefusals(t *testing.T) {
	target := writeCredentialFixture(t, telSentinel, 0o600)
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path string }{
		{"symlink", link},
		{"fifo", fifo},
		{"directory", dir},
		{"missing", filepath.Join(dir, "missing")},
		{"group-readable", writeCredentialFixture(t, telSentinel, 0o640)},
		{"world-readable", writeCredentialFixture(t, telSentinel, 0o604)},
		{"owner-executable", writeCredentialFixture(t, telSentinel, 0o700)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertCredential(t, config.Telemetry{CredentialFile: tc.path}, "", "credential-file-refused")
		})
	}
}

func TestCredentialFileOwner(t *testing.T) {
	// Exercise the descriptor-metadata check without requiring chown privileges.
	st := unix.Stat_t{Mode: unix.S_IFREG | 0o600, Uid: uint32(os.Geteuid())}
	if !credentialFileAllowed(st) {
		t.Fatal("regular mode-0600 file owned by the effective user was refused")
	}
	st.Uid ^= 1
	if credentialFileAllowed(st) {
		t.Fatal("regular mode-0600 file with a foreign owner was accepted")
	}
}

func TestCredentialFileRefusesReadableForeignOwner(t *testing.T) {
	path := writeCredentialFixture(t, telSentinel, 0o600)
	uid := 1
	if uid == os.Geteuid() {
		uid = 2
	}
	if err := os.Chown(path, uid, -1); err != nil {
		// Chown can be denied without privilege or rejected for an unmapped UID.
		if errors.Is(err, os.ErrPermission) || errors.Is(err, unix.EINVAL) {
			t.Skipf("need permission and a mapped foreign UID to chown the fixture: %v", err)
		}
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != uint32(uid) || st.Mode&(unix.S_IFMT|0o7777) != unix.S_IFREG|0o600 {
		t.Fatal("expected a foreign-owned regular mode-0600 fixture")
	}
	// Prove a fresh open and read work; otherwise an OS permission denial
	// could produce the expected reason even without the ownership check.
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("need permission to read the foreign-owned fixture: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != telSentinel {
		t.Fatal("fixture did not contain the expected synthetic token")
	}
	assertCredential(t, config.Telemetry{CredentialFile: path}, "", "credential-file-refused")
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init reads the token through the operator's Vault session
func TestCredentialTokenRule(t *testing.T) {
	max := strings.Repeat("a", 4096)
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"exact-limit", max, true},
		{"printable-with-spaces", " " + telSentinel + " ", true},
		{"over-limit", max + "a", false},
		{"multiline", telSentinel + "\nsecond", false},
		{"extra-newlines", telSentinel + "\n\n", false},
		{"carriage-return", telSentinel + "\r", false},
		{"control", telSentinel + "\t", false},
		{"del", telSentinel + "\x7f", false},
		{"non-ascii", telSentinel + "é", false},
		{"blank-line", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantToken, envVaultReason, fileReason := "", "token-invalid", "credential-file-refused"
			if tc.valid {
				wantToken, envVaultReason, fileReason = tc.value, "", ""
			}
			t.Run("env", func(t *testing.T) {
				t.Setenv(testCredentialEnv, tc.value+"\n")
				assertCredential(t, config.Telemetry{CredentialEnv: testCredentialEnv}, wantToken, envVaultReason)
			})
			t.Run("file", func(t *testing.T) {
				path := writeCredentialFixture(t, tc.value+"\n", 0o600)
				assertCredential(t, config.Telemetry{CredentialFile: path}, wantToken, fileReason)
			})
			t.Run("vault", func(t *testing.T) {
				fakeVault(t, "ok", tc.value)
				assertCredential(t, config.Telemetry{
					VaultAddress: "https://vault.example.invalid",
					VaultSecret:  "kv/otlp-gateway",
					VaultField:   "ingest_token",
				}, wantToken, envVaultReason)
			})
		})
	}
}
