// Command shachar-server is the Expand-phase alias of lotan-server
// (cmd/lotan-server): the same hub, built from internal/hubcmd under its
// pre-rebrand name so hosts and images that run `shachar-server` keep working
// until the Contract phase removes it.
package main

import (
	"os"

	"github.com/tehomio/lotan/internal/hubcmd"
)

// version is stamped by the release build (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	os.Exit(hubcmd.Main(hubcmd.LegacyProgram, version))
}
