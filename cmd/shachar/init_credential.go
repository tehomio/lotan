package main

import (
	"io"
	"os"
	"os/exec"

	"github.com/tehomio/lotan/internal/config"
	"golang.org/x/sys/unix"
)

const (
	telemetryReasonCredentialEnvUnset    = "credential-env-unset"
	telemetryReasonCredentialFileRefused = "credential-file-refused"
)

// readCredential returns a token or a fixed failure reason. Its caller handles
// enabling telemetry and selecting a destination before reading any credential.
func readCredential(src config.Telemetry) (token, reason string) {
	var raw []byte
	switch src.CredentialSource() {
	case "vault":
		bin, err := exec.LookPath(vaultCommand)
		if err != nil {
			return "", telemetryReasonVaultMissing
		}
		var ok bool
		raw, ok = readVaultToken(bin, src)
		if !ok {
			return "", telemetryReasonVaultFailed
		}
	case "env":
		value := os.Getenv(src.CredentialEnv)
		if value == "" {
			return "", telemetryReasonCredentialEnvUnset
		}
		raw = []byte(value)
	case "file":
		if token, ok := readCredentialFile(src.CredentialFile); ok {
			return token, ""
		}
		return "", telemetryReasonCredentialFileRefused
	default:
		return "", ""
	}
	if token, ok := validToken(raw); ok {
		return token, ""
	}
	return "", telemetryReasonTokenInvalid
}

func readCredentialFile(path string) (string, bool) {
	// NOFOLLOW refuses a symlink at the configured file. NONBLOCK avoids
	// hanging on a FIFO before fstat can reject it.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false
	}
	f := os.NewFile(uintptr(fd), path)
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || !credentialFileAllowed(st) {
		return "", false
	}
	// Read at most the token, an optional LF, and one overflow byte. This
	// also bounds the read when the file grows after fstat.
	raw, err := io.ReadAll(io.LimitReader(f, telemetryTokenMax+2))
	if err != nil {
		return "", false
	}
	return validToken(raw)
}

func credentialFileAllowed(st unix.Stat_t) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Uid == uint32(os.Geteuid()) &&
		st.Mode&(0o7777&^0o600) == 0
}
