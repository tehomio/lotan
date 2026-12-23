package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// hubAdminTokenEnv names the file holding lotan-server's admin token.
const hubAdminTokenEnv = "LOTAN_HUB_ADMIN_TOKEN_FILE"

// Values reported in `lotan supervisor status --json` hub_credential.
const (
	hubCredentialSupervisor    = "supervisor"
	hubCredentialAdminFallback = "admin-fallback"

	supervisorAdminFallbackWarning = "warning: supervisor is using the hub admin token; configure [server] supervisor_token_file or $" + config.SupervisorTokenFileEnv
)

var (
	adminFallbackWarnMu sync.Mutex
	adminFallbackWarned bool

	invalidDeclaredActorWarnMu sync.Mutex
	invalidDeclaredActorWarned bool
)

// isSupervisorRuntime reports whether this process is running inside the
// managed supervisor harness (LOTAN_SUPERVISOR_RUNTIME=1).
func isSupervisorRuntime() bool {
	return os.Getenv(supervisorrun.EnvSupervisorRuntime) == "1"
}

// supervisorHubCredential reports which hub credential the supervisor runtime
// will use based on local configuration: "supervisor" when a supervisor token
// file is configured, else "admin-fallback".
func supervisorHubCredential(server config.Server) string {
	if server.ResolvedSupervisorTokenFile() != "" {
		return hubCredentialSupervisor
	}
	return hubCredentialAdminFallback
}

// supervisorDeclaredActor returns the X-Lotan-Actor hint value for the
// supervisor runtime ("supervisor/<id>"), or "" outside the runtime. The id is
// never truncated: when the resulting hint is not a valid declared actor (for
// example a default hostname id longer than 64 characters) the hub drops it, so
// a one-line warning is written to w (or os.Stderr when nil) once per process.
func supervisorDeclaredActor(w io.Writer, inRuntime bool, id string) string {
	if !inRuntime {
		return ""
	}
	id = strings.TrimSpace(id)
	if id == "" {
		id = strings.TrimSpace(os.Getenv(supervisor.EnvSupervisorID))
	}
	if id == "" {
		id = defaultSupervisorID()
	}
	actor := "supervisor/" + id
	if !hubserver.ValidDeclaredActor(actor) {
		warnInvalidDeclaredActor(w, id)
	}
	return actor
}

// warnInvalidDeclaredActor writes the once-per-process warning that the
// supervisor id cannot be recorded as declaredActor.
func warnInvalidDeclaredActor(w io.Writer, id string) {
	invalidDeclaredActorWarnMu.Lock()
	if invalidDeclaredActorWarned {
		invalidDeclaredActorWarnMu.Unlock()
		return
	}
	invalidDeclaredActorWarned = true
	invalidDeclaredActorWarnMu.Unlock()
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, "%s: supervisor id %q is not a valid declared actor (1-64 characters of A-Z a-z 0-9 . _ -); the hub will not record declaredActor for it; set %s to a shorter id\n",
		config.Program, id, supervisor.EnvSupervisorID)
}

// warnSupervisorAdminFallback writes a one-line-per-process warning to w (or
// os.Stderr when w is nil) when the supervisor runtime falls back to an admin
// token.
func warnSupervisorAdminFallback(w io.Writer) {
	adminFallbackWarnMu.Lock()
	if adminFallbackWarned {
		adminFallbackWarnMu.Unlock()
		return
	}
	adminFallbackWarned = true
	adminFallbackWarnMu.Unlock()
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, "%s: %s\n", config.Program, supervisorAdminFallbackWarning)
}

// supervisorHubTokenFile returns the token file path for a supervisor path:
// when inRuntime is true and a supervisor token file is configured, that path
// wins; otherwise the admin order applies.
func supervisorHubTokenFile(server config.Server, inRuntime bool) string {
	if inRuntime {
		if sup := server.ResolvedSupervisorTokenFile(); sup != "" {
			return sup
		}
	}
	return hubAdminTokenFile(server, "")
}

// resolveSupervisorHubToken reads the bearer token for a supervisor command.
// Inside the supervisor runtime (lotan supervisor run, or any supervisor verb
// with LOTAN_SUPERVISOR_RUNTIME=1), a configured supervisor token file is read
// strictly with no fallback so an unreadable or unsafe file never quietly
// restores admin power; when none is configured it falls back to the admin
// order and warns once per process. Outside the runtime it uses the admin
// order unchanged.
func resolveSupervisorHubToken(server config.Server, inRuntime bool, stderr io.Writer) (string, error) {
	if inRuntime {
		if sup := server.ResolvedSupervisorTokenFile(); sup != "" {
			return hubserver.ReadToken(sup)
		}
		warnSupervisorAdminFallback(stderr)
	}
	return readHubToken(hubAdminTokenFile(server, ""))
}

// resolveSupervisorLazyHubToken returns a lazy bearer-token provider for
// long-lived supervisor hub clients. When inRuntime is true and a supervisor
// token file is configured, the file is validated eagerly so an unreadable or
// unsafe file fails the command immediately with no fallback and no request
// sent. When none is configured in runtime mode, it warns once per process
// (straight to stderr even when logf is nil) and falls back to the admin order.
func resolveSupervisorLazyHubToken(server config.Server, inRuntime bool, logf func(string, ...any), stderr io.Writer) (func() string, error) {
	if inRuntime {
		if sup := server.ResolvedSupervisorTokenFile(); sup != "" {
			tok, err := hubserver.ReadToken(sup)
			if err != nil {
				return nil, err
			}
			return func() string { return tok }, nil
		}
		warnSupervisorAdminFallback(stderr)
	}
	return lazyHubToken(hubAdminTokenFile(server, ""), warnWith(logf)), nil
}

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
