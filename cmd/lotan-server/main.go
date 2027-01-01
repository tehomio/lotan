// Command lotan-server is the Lotan hub: the server lotan loops register with
// over gRPC and the web dashboard reads. The whole command lives in
// internal/hubcmd; this package only carries the stamped version.
package main

import (
	"os"
	_ "time/tzdata"

	"github.com/tehomio/lotan/internal/hubcmd"
)

// version is stamped by the release build (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	os.Exit(hubcmd.Main(hubcmd.Program, version))
}
