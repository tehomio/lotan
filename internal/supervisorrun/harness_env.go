package supervisorrun

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/agyacp"
	"github.com/tehomio/lotan/internal/config"
)

// Environment every supervisor harness subprocess receives; read by the Lotan
// Pi extension (.lotan/harness/lotan/src/supervisor-context.ts) and available
// to agy's tools.
const (
	EnvSupervisorRuntime    = "LOTAN_SUPERVISOR_RUNTIME"
	EnvSupervisorStateFile  = "LOTAN_SUPERVISOR_STATE_FILE"
	EnvSupervisorTrimHigh   = "LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS"
	EnvSupervisorTrimTarget = "LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS"
)

// Process limits shared by the harness drivers.
const (
	harnessStderrRingBytes     = 64 << 10
	harnessExitStderrTailBytes = 1 << 10
	harnessWaitDelay           = 2 * time.Second
	minRedactedSecretValueSz   = 8
)

// harnessEnv is base (or the current environment) without Hub/Vault
// credentials and without caller values for the runtime variables, plus those
// variables (the state file and trim watermarks only when set). It also
// returns the removed credential values, for stderr redaction.
func harnessEnv(base []string, stateFile string, trimHigh, trimTarget int) (env, secrets []string) {
	if base == nil {
		base = os.Environ()
	}
	for _, kv := range base {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case isCredentialEnv(name):
			if len(value) >= minRedactedSecretValueSz {
				secrets = append(secrets, value)
			}
			continue
		case name == EnvSupervisorRuntime, name == EnvSupervisorStateFile,
			name == EnvSupervisorTrimHigh, name == EnvSupervisorTrimTarget:
			continue
		}
		env = append(env, kv)
	}
	env = append(env, EnvSupervisorRuntime+"=1")
	if stateFile != "" {
		env = append(env, EnvSupervisorStateFile+"="+stateFile)
	}
	if trimHigh > 0 {
		env = append(env, EnvSupervisorTrimHigh+"="+strconv.Itoa(trimHigh))
	}
	if trimTarget > 0 {
		env = append(env, EnvSupervisorTrimTarget+"="+strconv.Itoa(trimTarget))
	}
	return env, secrets
}

// isCredentialEnv reports a Vault or Lotan (Hub) credential variable: a
// VAULT_* or LOTAN_* name mentioning TOKEN or SECRET (VAULT_TOKEN,
// LOTAN_SERVER_TOKEN_FILE, LOTAN_HUB_ADMIN_TOKEN_FILE, a hub bearer token, ...).
// LOTAN_HUB_SUPERVISOR_TOKEN_FILE is kept: it holds a path rather than a secret,
// so supervisor verbs invoked by the harness keep using the supervisor token
// instead of falling back to the admin token. Model-provider and forge
// credentials stay: the harness needs them to work.
func isCredentialEnv(name string) bool {
	u := strings.ToUpper(name)
	if u == config.SupervisorTokenFileEnv {
		return false
	}
	if !strings.HasPrefix(u, "VAULT_") && !strings.HasPrefix(u, "LOTAN_") {
		return false
	}
	return strings.Contains(u, "TOKEN") || strings.Contains(u, "SECRET")
}

// stderrRing keeps the last max bytes written; tail scrubs secrets via
// agyacp.StderrRing.
type stderrRing struct {
	max     int
	secrets []string
	once    sync.Once
	ring    *agyacp.StderrRing
}

func (r *stderrRing) init() *agyacp.StderrRing {
	r.once.Do(func() {
		r.ring = agyacp.NewStderrRing(r.max, r.secrets)
	})
	return r.ring
}

func (r *stderrRing) Write(b []byte) (int, error) {
	return r.init().Write(b)
}

// tail is the scrubbed last n bytes, trimmed of surrounding whitespace.
func (r *stderrRing) tail(n int) string {
	return r.init().Tail(n)
}
