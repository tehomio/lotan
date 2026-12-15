// Command shachar is the Expand-phase alias of lotan (cmd/lotan): the same
// CLI, built from internal/cli under its pre-rebrand name so hosts and scripts
// that run `shachar` keep working until the Contract phase removes it.
package main

import (
	"os"

	"github.com/tehomio/lotan/internal/cli"
)

// version is the build version, stamped by
// .config/mise/scripts/shachar-release.sh (run by
// .github/workflows/release.yml) via -ldflags "-X main.version=<version>".
// "dev" means an unstamped local build.
var version = "dev"

func main() {
	os.Exit(cli.Main(version))
}
