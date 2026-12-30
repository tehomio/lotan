// Command seamserver is lotan-server with the test seams of hubcmd.Main
// switched on, for the integration suite only (internal/itest, bins.SeamServer).
// It is never released and nothing under cmd/ imports it: the seams exist only
// through this test wiring, never through a lotan-server flag, environment
// variable or configuration file (supervisor-release-control, lotan-cxpa7.16).
//
// It reads its own environment, which only the suite sets:
//
//   - LOTAN_SEAM_VERSION: the build version the hub reports (default
//     "0.0.0-seam"), what the release build stamps into main.version.
//   - LOTAN_SEAM_CLOCK_OFFSET_FILE: a file holding a Go duration (e.g.
//     "25m") the test advances; the release control clock is real time plus
//     that offset (see offsetClock). Unset, release control runs on real time.
//   - LOTAN_SEAM_RELEASE_CONTROL_INTERVAL: the release controller cadence.
//   - LOTAN_SEAM_OIDC_JWKS_URL: a JWKS the release step claim route verifies
//     GitHub Actions OIDC tokens against instead of GitHub's.
//
// Everything else (argv, the LOTAN_SERVER_* variables, the supervisor config)
// is lotan-server's own.
package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubcmd"
	"github.com/tehomio/lotan/internal/hubserver"
)

// The seam server's own environment variables.
const (
	envVersion           = "LOTAN_SEAM_VERSION"
	envClockOffset       = "LOTAN_SEAM_CLOCK_OFFSET_FILE"
	envControlPeriod     = "LOTAN_SEAM_RELEASE_CONTROL_INTERVAL"
	envOIDCJWKS          = "LOTAN_SEAM_OIDC_JWKS_URL"
	envWatcherTick       = "LOTAN_SEAM_WATCHER_TICK"
	envNotifierAllowAddr = "LOTAN_SEAM_NOTIFIER_ALLOW_ADDR"
)

// defaultVersion is the version reported when LOTAN_SEAM_VERSION is unset.
const defaultVersion = "0.0.0-seam"

func main() {
	opts, version, err := seams(os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "seamserver:", err)
		os.Exit(2)
	}
	os.Exit(hubcmd.Main(hubcmd.Program, version, opts...))
}

// seams reads the seam environment through getenv.
func seams(getenv func(string) string) ([]hubcmd.Option, string, error) {
	var opts []hubcmd.Option
	version := strings.TrimSpace(getenv(envVersion))
	if version == "" {
		version = defaultVersion
	}
	if path := getenv(envClockOffset); path != "" {
		c := &offsetClock{path: path}
		if _, err := c.read(); err != nil {
			return nil, "", fmt.Errorf("%s: %w", envClockOffset, err)
		}
		opts = append(opts, hubcmd.WithClock(c.Now))
	}
	if v := getenv(envControlPeriod); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, "", fmt.Errorf("%s: %q is not a positive duration", envControlPeriod, v)
		}
		opts = append(opts, hubcmd.WithReleaseControlInterval(d))
	}
	if url := getenv(envOIDCJWKS); url != "" {
		opts = append(opts, hubcmd.WithReleaseOIDCKeys(&hubserver.JWKSKeySet{URL: url, MinRefresh: time.Millisecond}))
	}
	if v := getenv(envWatcherTick); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, "", fmt.Errorf("%s: %q is not a positive duration", envWatcherTick, v)
		}
		opts = append(opts, hubcmd.WithWatcherTickInterval(d))
	}
	if addr := strings.TrimSpace(getenv(envNotifierAllowAddr)); addr != "" {
		opts = append(opts, hubcmd.WithNotifierAllowAddr(addr))
	}
	return opts, version, nil
}

// offsetClock is real time plus an offset the test steps forward by
// rewriting a file. It is deterministic under -race (the test, not the
// scheduler, decides when time jumps), continuous across a restart (a
// restarted server reads the same file against the same real time, so a
// timestamp persisted before the restart is never in its future) and
// monotonic: a smaller offset, or a file it cannot read, never moves it back.
type offsetClock struct {
	path string

	mu     sync.Mutex
	offset time.Duration
	last   time.Time
}

// read parses the offset file: a missing or empty file is no offset.
func (c *offsetClock) read() (time.Duration, error) {
	b, err := os.ReadFile(c.path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("offset %s is negative", d)
	}
	return d, nil
}

// Now is the clock hubcmd.WithClock is given.
func (c *offsetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, err := c.read(); err == nil && d > c.offset {
		c.offset = d
	}
	now := time.Now().Add(c.offset).Round(0)
	if now.Before(c.last) {
		now = c.last
	}
	c.last = now
	return now
}
