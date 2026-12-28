package cli

import (
	"os/exec"
	"slices"

	"github.com/tehomio/lotan/internal/sandbox"
)

func fakeSandboxHost(goos string, binaries ...string) sandbox.Host {
	return sandbox.Host{
		GOOS: goos,
		LookPath: func(file string) (string, error) {
			if slices.Contains(binaries, file) {
				return "/usr/bin/" + file, nil
			}
			return "", exec.ErrNotFound
		},
		LookupEnv: func(string) (string, bool) { return "", false },
	}
}
