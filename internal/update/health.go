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

// HealthProbeOptions configures post-swap or post-rollback health and soak verification.
type HealthProbeOptions struct {
	Exe              string
	ExpectedVersion  string
	Runner           process.Runner // nil -> process.Default
	VerifyUser       bool           // run user-scope `<exe> verify` outside any repo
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
			out, err := runner.Run([]string{opts.Exe, "verify"},
				process.Options{Cwd: dir, Timeout: defaultVerifyTimeout, NoCheck: true})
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
