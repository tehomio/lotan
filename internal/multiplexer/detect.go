package multiplexer

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// Backend names a multiplexer implementation.
type Backend string

// The selectable backends.
const (
	BackendAuto   Backend = "auto"
	BackendZellij Backend = "zellij"
	BackendHerdr  Backend = "herdr"
	// BackendHerdrCore is the hc (herdr-core) CLI backend.
	BackendHerdrCore Backend = "herdr-core"
)

// Source names what decided a resolved backend.
type Source string

const (
	SourceFlag      Source = "flag"       // a non-blank flag naming a concrete backend
	SourceConfig    Source = "config"     // flag blank; [multiplexer] backend names a concrete backend
	SourceEnvHerdr  Source = "env-herdr"  // auto; EnvHerdrInside present
	SourceEnvZellij Source = "env-zellij" // auto; EnvZellijInside present (no herdr marker)
	SourceDefault   Source = "default"    // auto; neither marker present
	// SourceEnvHerdrCore: auto; EnvHerdrCoreInside present (outranks the herdr and zellij markers).
	SourceEnvHerdrCore Source = "env-herdr-core"
)

// backends is the one ordered list of selectable backends: Parse accepts
// exactly these and BackendNames renders them, so adding a backend is a
// change to this package alone.
var backends = []Backend{BackendAuto, BackendZellij, BackendHerdr, BackendHerdrCore}

// BackendNames renders the selectable backends for an error message, in
// order and comma-separated ("auto, zellij, herdr, herdr-core").
func BackendNames() string {
	names := make([]string, len(backends))
	for i, b := range backends {
		names[i] = string(b)
	}
	return strings.Join(names, ", ")
}

const (
	// EnvHerdrInside is set by herdr inside any pane; PRESENCE, not value,
	// counts.
	EnvHerdrInside = "HERDR_ENV"
	// EnvZellijInside is set by zellij inside any pane; PRESENCE counts.
	EnvZellijInside = "ZELLIJ"
	// EnvHerdrCoreInside is set by hc inside any terminal; PRESENCE counts.
	EnvHerdrCoreInside = "HC_TERMINAL_ID"
	// EnvHerdrCoreSocket is the hc terminal socket path.
	EnvHerdrCoreSocket = "HC_TERMINAL_SOCKET"
	// EnvHerdrCoreScope is the hc scope hc terminals run in.
	EnvHerdrCoreScope = "HC_SCOPE"
)

// Parse reads a backend name, case- and space-insensitively; "" is auto.
func Parse(s string) (Backend, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" {
		return BackendAuto, nil
	}
	if slices.Contains(backends, Backend(v)) {
		return Backend(v), nil
	}
	return "", errs.Configf("multiplexer backend must be one of %s, not %q", BackendNames(), s)
}

// Detect resolves the backend: a non-blank flag beats the configured value;
// auto then falls back to which multiplexer's marker is in env (herdr-core first, then herdr),
// else zellij. It never returns BackendAuto and never reads the process
// environment: env is passed in. DetectWithSource also reports the deciding input.
func Detect(flag, configured string, env map[string]string) (Backend, error) {
	b, _, err := DetectWithSource(flag, configured, env)
	return b, err
}

// DetectWithSource resolves the backend: a non-blank flag beats the configured value;
// auto then falls back to which multiplexer's marker is in env (herdr-core first, then herdr),
// else zellij. It never returns BackendAuto and never reads the process
// environment: env is passed in. It also reports which input decided it; a flag
// or config of `auto` is never SourceFlag/SourceConfig, because the environment
// or the default decided.
func DetectWithSource(flag, configured string, env map[string]string) (Backend, Source, error) {
	src, from := configured, SourceConfig
	if strings.TrimSpace(flag) != "" {
		src, from = flag, SourceFlag
	}
	b, err := Parse(src)
	if err != nil {
		return "", "", err
	}
	if b != BackendAuto {
		return b, from, nil
	}
	if _, ok := env[EnvHerdrCoreInside]; ok {
		return BackendHerdrCore, SourceEnvHerdrCore, nil
	}
	if _, ok := env[EnvHerdrInside]; ok {
		return BackendHerdr, SourceEnvHerdr, nil
	}
	if _, ok := env[EnvZellijInside]; ok {
		return BackendZellij, SourceEnvZellij, nil
	}
	return BackendZellij, SourceDefault, nil
}
