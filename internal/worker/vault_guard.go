package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	vaultGuardDirPattern = "vault-guard-*"
	vaultGuardConfigName = "vault.hcl"
	vaultGuardHelperName = "token-helper.sh"
	vaultGuardTokenName  = "token"
)

// vaultGuard holds the per-run Vault CLI configuration and token helper script
// that isolate a worker (and any child inheriting its environment) from
// $HOME/.vault-token.
type vaultGuard struct {
	dir        string
	configPath string
	helperPath string
	tokenPath  string
}

// setupVaultGuard creates a 0700 per-run guard directory containing a 0700
// POSIX sh token helper and a 0600 vault.hcl pointing token_helper at it.
//
// When journalFile is non-empty, the guard directory is created beside the
// journal (inside the run directory, which is also bound read-write inside the
// worker sandbox); if journalFile is empty or its parent directory is not
// usable, it falls back to os.TempDir().
func setupVaultGuard(journalFile string) (*vaultGuard, error) {
	dir, err := createVaultGuardDir(journalFile)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod vault guard dir: %w", err)
	}

	helperPath := filepath.Join(dir, vaultGuardHelperName)
	configPath := filepath.Join(dir, vaultGuardConfigName)
	tokenPath := filepath.Join(dir, vaultGuardTokenName)

	script := renderVaultTokenHelper(tokenPath)
	if err := os.WriteFile(helperPath, []byte(script), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("write vault token helper: %w", err)
	}
	if err := os.Chmod(helperPath, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod vault token helper: %w", err)
	}

	hcl := renderVaultGuardHCL(helperPath)
	if err := os.WriteFile(configPath, []byte(hcl), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("write vault guard config: %w", err)
	}
	if err := os.Chmod(configPath, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod vault guard config: %w", err)
	}

	return &vaultGuard{
		dir:        dir,
		configPath: configPath,
		helperPath: helperPath,
		tokenPath:  tokenPath,
	}, nil
}

// Cleanup removes the per-run guard directory and everything in it. It is
// idempotent and safe to call on a nil receiver.
func (g *vaultGuard) Cleanup() {
	if g == nil || g.dir == "" {
		return
	}
	_ = os.RemoveAll(g.dir)
}

func createVaultGuardDir(journalFile string) (string, error) {
	if journalFile != "" {
		runDir := filepath.Dir(filepath.Clean(journalFile))
		if abs, err := filepath.Abs(runDir); err == nil {
			runDir = abs
		}
		if dir, err := os.MkdirTemp(runDir, vaultGuardDirPattern); err == nil {
			return dir, nil
		}
	}
	tmpBase := os.TempDir()
	if abs, err := filepath.Abs(tmpBase); err == nil {
		tmpBase = abs
	}
	dir, err := os.MkdirTemp(tmpBase, vaultGuardDirPattern)
	if err != nil {
		return "", fmt.Errorf("create vault guard dir: %w", err)
	}
	return dir, nil
}

// renderVaultGuardHCL formats the Vault CLI configuration pointing token_helper
// at helperPath using HCL double-quoted string escaping.
func renderVaultGuardHCL(helperPath string) string {
	return fmt.Sprintf("token_helper = %s\n", strconv.Quote(helperPath))
}

// shellSingleQuote returns s wrapped in POSIX sh single quotes, escaping any
// embedded single quotes.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// renderVaultTokenHelper renders the per-run Vault token helper script.
//
// Semantics:
//   - store: reads token from stdin and writes it (mode 0600) to tokenPath
//     inside the per-run guard dir, printing a short notice to stderr; never
//     touches $HOME/.vault-token.
//   - get: prints tokenPath if present and readable, else prints $VAULT_TOKEN_FILE
//     if set and readable, else prints nothing; never reads $HOME/.vault-token.
//   - erase: removes tokenPath; never touches $HOME/.vault-token.
func renderVaultTokenHelper(tokenPath string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
TOKEN_FILE=%s
case "${1:-}" in
  store)
    umask 077
    tmp="${TOKEN_FILE}.tmp.$$"
    cat > "$tmp"
    chmod 600 "$tmp"
    mv -f "$tmp" "$TOKEN_FILE"
    printf 'lotan: vault token stored in per-run guard (not ~/.vault-token)\n' >&2
    ;;
  get)
    if [ -f "$TOKEN_FILE" ] && [ -r "$TOKEN_FILE" ]; then
      cat "$TOKEN_FILE"
    elif [ -n "${VAULT_TOKEN_FILE:-}" ] && [ -f "$VAULT_TOKEN_FILE" ] && [ -r "$VAULT_TOKEN_FILE" ]; then
      cat "$VAULT_TOKEN_FILE"
    fi
    ;;
  erase)
    rm -f "$TOKEN_FILE"
    ;;
  *)
    printf 'lotan vault token helper: unknown command: %%s\n' "${1:-}" >&2
    exit 1
    ;;
esac
`, shellSingleQuote(tokenPath))
}
