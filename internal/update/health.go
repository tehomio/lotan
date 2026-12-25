package update

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

const (
	defaultSoakPollInterval   = 5 * time.Second
	defaultServerProbeTimeout = 5 * time.Second
	defaultVerifyTimeout      = 2 * time.Minute
)

// userScopeEnvPassthrough is the explicit allowlist of inherited environment
// variables forwarded to user-scope child commands (`init --yes`, `verify`,
// and rollback `update --assets-only`). Using an allowlist rather than copying
// os.Environ keeps repository/config selectors (LOTAN_REPO, LOTAN_CONFIG,
// LOTAN_STATE_DIR, GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE, ...)
// and operator secrets out of process.Options.Env (see
// internal/process/options_env_guard_test.go).
var userScopeEnvPassthrough = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE",
	"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
	"PI_CODING_AGENT_DIR",
	"GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
}

// UserScopeEnv returns a scrubbed child environment containing only the
// allowlisted host and user variables so user-scope child commands cannot
// inherit repository selectors (LOTAN_REPO, LOTAN_CONFIG, GIT_DIR, ...).
func UserScopeEnv() map[string]string {
	env := make(map[string]string, len(userScopeEnvPassthrough))
	for _, name := range userScopeEnvPassthrough {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	return env
}

// ChildEnvVar marks the environment of the `update --assets-only` child that Apply and Rollback
// run under UserScopeEnv. That child has stripped the session variables a service unit captures
// (XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS, TMUX, ...), so it must not refresh installed
// services: the caller's own process does, with the real environment.
const ChildEnvVar = "LOTAN_UPDATE_INTERNAL_CHILD"

// childScopeEnv is UserScopeEnv marked as the internal update child (see ChildEnvVar).
func childScopeEnv() map[string]string {
	env := UserScopeEnv()
	env[ChildEnvVar] = "1"
	return env
}

// HealthProbeOptions configures post-swap or post-rollback health and soak verification.
type HealthProbeOptions struct {
	Exe              string
	ExpectedVersion  string
	Runner           process.Runner // nil -> process.Default
	VerifyUser       bool           // run user-scope `<exe> verify` outside any repo
	LegacyUserFlag   bool           // pass `--user` to `<exe> verify` for pre-scope-unification binaries
	ServerHealthURL  string         // optional http(s)://.../healthz; probed when non-empty
	HTTPClient       *http.Client   // nil -> default 5s timeout client
	SoakDuration     time.Duration  // 0 -> single immediate probe
	SoakPollInterval time.Duration  // <= 0 -> 5s
	Sleep            func(context.Context, time.Duration) error
	Now              func() time.Time
}

// HealthResult summarizes one ProbeHealth run.
type HealthResult struct {
	Healthy        bool          `json:"healthy"`
	VersionOK      bool          `json:"version_ok"`
	VerifyUserOK   bool          `json:"verify_user_ok"`
	ServerHealthOK bool          `json:"server_health_ok"`
	Checks         int           `json:"checks"`
	SoakElapsed    time.Duration `json:"soak_elapsed"`
	FailureReason  string        `json:"failure_reason,omitempty"`
}

// ProbeHealth verifies that opts.Exe reports opts.ExpectedVersion, optionally
// passes user-scope `<exe> verify` (run outside any repo) and a server `/healthz` HTTP probe, and repeats
// across opts.SoakDuration when positive. Any failed probe returns immediately
// with Healthy=false and a non-nil error.
func ProbeHealth(ctx context.Context, opts HealthProbeOptions) (HealthResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := opts.Runner
	if runner == nil {
		runner = process.Default
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultServerProbeTimeout}
	}
	pollInterval := opts.SoakPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSoakPollInterval
	}

	var res HealthResult
	runOnce := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := probeVersion(runner, opts.Exe, Binary, opts.ExpectedVersion); err != nil {
			return fmt.Errorf("version probe: %w", err)
		}
		res.VersionOK = true

		if opts.VerifyUser {
			dir, err := os.MkdirTemp("", "lotan-health-verify-*")
			if err != nil {
				return fmt.Errorf("verify (user scope): temp dir: %w", err)
			}
			defer func() { _ = os.RemoveAll(dir) }()
			verifyArgv := []string{opts.Exe, "verify"}
			if opts.LegacyUserFlag {
				verifyArgv = append(verifyArgv, "--user")
			}
			out, err := runner.Run(verifyArgv,
				process.Options{Cwd: dir, Env: UserScopeEnv(), Timeout: defaultVerifyTimeout, NoCheck: true})
			if err != nil {
				return fmt.Errorf("verify (user scope): %w", err)
			}
			if out.ReturnCode != 0 {
				detail := strings.TrimSpace(out.Stderr)
				if detail == "" {
					detail = strings.TrimSpace(out.Stdout)
				}
				detail = redact.SecretsAndPII(term.ScrubTerminalText(detail))
				return fmt.Errorf("verify (user scope) exited %d: %s", out.ReturnCode, detail)
			}
			res.VerifyUserOK = true
		}

		if opts.ServerHealthURL != "" {
			if err := probeServerHealth(ctx, httpClient, opts.ServerHealthURL); err != nil {
				return fmt.Errorf("server healthz: %w", err)
			}
			res.ServerHealthOK = true
		}

		res.Checks++
		return nil
	}

	start := nowFn()
	if err := runOnce(); err != nil {
		res.Healthy = false
		res.FailureReason = redact.SecretsAndPII(term.ScrubTerminalText(err.Error()))
		return res, err
	}

	if opts.SoakDuration > 0 {
		deadline := start.Add(opts.SoakDuration)
		for now := nowFn(); now.Before(deadline); now = nowFn() {
			step := pollInterval
			if remaining := deadline.Sub(now); step > remaining {
				step = remaining
			}
			if err := sleepFn(ctx, step); err != nil {
				res.Healthy = false
				res.SoakElapsed = nowFn().Sub(start)
				res.FailureReason = redact.SecretsAndPII(term.ScrubTerminalText(err.Error()))
				return res, err
			}
			if err := runOnce(); err != nil {
				res.Healthy = false
				res.SoakElapsed = nowFn().Sub(start)
				res.FailureReason = redact.SecretsAndPII(term.ScrubTerminalText(err.Error()))
				return res, err
			}
		}
		res.SoakElapsed = nowFn().Sub(start)
	}

	res.Healthy = true
	return res, nil
}

func probeServerHealth(ctx context.Context, client *http.Client, healthURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s returned HTTP %d", healthURL, resp.StatusCode)
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
