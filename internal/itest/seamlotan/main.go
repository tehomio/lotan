// Command seamlotan is the lotan CLI with the test seams of cli.MainWith
// switched on, for the integration suite only (internal/itest,
// bins.SeamLotan). It is never released and nothing under cmd/ imports it:
// the seams exist only through this test wiring, never through a lotan flag,
// environment variable or configuration file (supervisor-release-control,
// lotan-cxpa7.16).
//
// The suite builds it as the release builds cmd/lotan, stamping main.version
// with -ldflags "-X main.version=<version>", once per version a scenario's
// host moves between. It reads its own environment, which only the suite
// sets:
//
//   - LOTAN_SEAM_FOLLOW_INTERVAL: how often a hub-following loop or
//     supervisor ([update] follow = "hub") runs a follow step, instead of
//     update.FollowInterval.
//   - LOTAN_SEAM_HUB_BACKOFF: base reconnect backoff duration for the hub
//     client (max backoff is 2x this value), instead of hubclient's defaults.
//   - LOTAN_SEAM_SKIP_ASSET_RECONCILE: when "1" or "true", skips user-asset
//     reconciliation during hub-follow binary swaps and rollbacks.
//
// Everything else (argv, the LOTAN_* variables, the configuration layers) is
// lotan's own.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/tehomio/lotan/internal/cli"
)

// Seam environment variables read only by seamlotan.
const (
	envFollowInterval     = "LOTAN_SEAM_FOLLOW_INTERVAL"
	envHubBackoff         = "LOTAN_SEAM_HUB_BACKOFF"
	envSkipAssetReconcile = "LOTAN_SEAM_SKIP_ASSET_RECONCILE"
)

// version is the build version, stamped by the suite as the release stamps
// cmd/lotan's.
var version = "dev"

func main() {
	opts, err := seams(os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "seamlotan:", err)
		os.Exit(2)
	}
	os.Exit(cli.MainWith(version, opts...))
}

// seams reads the seam environment through getenv.
func seams(getenv func(string) string) ([]cli.Option, error) {
	var opts []cli.Option
	if v := getenv(envFollowInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%s: %q is not a positive duration", envFollowInterval, v)
		}
		opts = append(opts, cli.WithFollowInterval(d))
	}
	if v := getenv(envHubBackoff); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%s: %q is not a positive duration", envHubBackoff, v)
		}
		opts = append(opts, cli.WithHubBackoff(d, 2*d))
	}
	switch v := getenv(envSkipAssetReconcile); v {
	case "":
	case "1", "true":
		opts = append(opts, cli.WithSkipAssetReconcile())
	default:
		return nil, fmt.Errorf("%s: %q is not \"1\" or \"true\"", envSkipAssetReconcile, v)
	}
	return opts, nil
}
