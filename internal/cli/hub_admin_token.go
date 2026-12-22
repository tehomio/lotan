package cli

import (
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/config"
)

// hubAdminTokenEnv names the file holding lotan-server's admin token.
const hubAdminTokenEnv = "LOTAN_HUB_ADMIN_TOKEN_FILE"

// hubAdminTokenFile is the file holding lotan-server's admin token for a
// supervisor or admin command: flag when non-empty, else
// $LOTAN_HUB_ADMIN_TOKEN_FILE, else [server] admin_token_file, else [server]
// token_file. Under strict worker auth token_file holds a per-worker token the
// hub's admin APIs refuse with 403, so these commands must not read it first;
// worker loops keep reading server.TokenFile directly.
func hubAdminTokenFile(server config.Server, flag string) string {
	for _, path := range []string{flag, os.Getenv(hubAdminTokenEnv), server.AdminTokenFile} {
		if path = strings.TrimSpace(path); path != "" {
			return path
		}
	}
	return server.TokenFile
}

// hubAdminTokenFiles are every configured hub admin token file — [server]
// admin_token_file and $LOTAN_HUB_ADMIN_TOKEN_FILE, when set — which a worker
// sandbox must keep unreadable alongside [server] token_file.
func hubAdminTokenFiles(server config.Server) []string {
	var out []string
	for _, path := range []string{os.Getenv(hubAdminTokenEnv), server.AdminTokenFile} {
		if path = strings.TrimSpace(path); path != "" {
			out = append(out, path)
		}
	}
	return out
}

// supervisorTokenFiles are every configured supervisor hub token file —
// [server] supervisor_token_file and $LOTAN_HUB_SUPERVISOR_TOKEN_FILE, when
// set — which a worker sandbox must keep unreadable.
func supervisorTokenFiles(server config.Server) []string {
	var out []string
	for _, path := range []string{os.Getenv(config.SupervisorTokenFileEnv), server.SupervisorTokenFile} {
		if path = strings.TrimSpace(path); path != "" {
			out = append(out, path)
		}
	}
	return out
}
