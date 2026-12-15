package worker

import (
	"strings"

	"github.com/tehomio/lotan/internal/config"
)

// baselineEnv is the ambient environment a scrubbed worker keeps: shell,
// toolchain, proxy and CA variables an agent needs to run at all. A name
// ending in "*" is a prefix pattern. Credentials (AWS_*, VAULT_*,
// SSH_AUTH_SOCK, KUBECONFIG, ...) are deliberately absent: they reach a worker
// only by being named in [worker.env_policy] allow, or by [worker.env].
var baselineEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "COLORTERM", "TMPDIR",
	"LANG", "LC_*", "TZ", "XDG_*", "EDITOR", "VISUAL",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE", "LOTAN_CA_BUNDLE", "SHACHAR_CA_BUNDLE",
	"GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT", "CARGO_HOME", "RUSTUP_HOME",
	"MISE_*", "NVM_DIR", "PYENV_ROOT", "VIRTUAL_ENV", "PI_CODING_AGENT_DIR",
	"GIT_CONFIG_GLOBAL", "GIT_AUTHOR_*", "GIT_COMMITTER_*",
}

// envMatches reports whether name matches any pattern: an exact variable name,
// or a NAME_PREFIX* prefix.
func envMatches(patterns []string, name string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
			continue
		}
		if p == name {
			return true
		}
	}
	return false
}

// ScrubEnv returns the ambient environment (KEY=VALUE entries, as
// os.Environ renders it) a worker child may inherit under policy.
//
// Mode "inherit" keeps everything except policy.Deny. Any other mode,
// including the empty one, is "scrub": only the safe baseline plus
// policy.Allow survive, and policy.Deny removes from both — deny always wins.
// Entries without "=" are skipped; a later duplicate name wins.
func ScrubEnv(environ []string, policy config.EnvPolicy) map[string]string {
	inherit := policy.Mode == config.EnvPolicyInherit
	out := make(map[string]string, len(environ))
	for _, entry := range environ {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		if envMatches(policy.Deny, name) {
			continue
		}
		if !inherit && !envMatches(baselineEnv, name) && !envMatches(policy.Allow, name) {
			continue
		}
		out[name] = value
	}
	return out
}
