// Command lotan is the canonical Lotan CLI: the zellij dispatch scheduler that
// keeps a pool of agent panes working the bead backlog (docs/scheduler.md).
// The whole command lives in internal/cli, shared with the Expand-phase
// shachar alias (cmd/shachar, removed by Task 3.5); this package only carries
// the stamped version.
package main

import (
	"os"

	"github.com/tehomio/lotan/internal/cli"
)

// version is the build version, stamped by
// .config/mise/scripts/lotan-release.sh (run by
// .github/workflows/release.yml) via -ldflags "-X main.version=<version>".
// "dev" means an unstamped local build.
var version = "dev"

func main() {
	os.Exit(cli.Main(version))
}
