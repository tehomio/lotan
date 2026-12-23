//go:build !linux && !darwin

package evalcore

import "runtime"

const (
	sandboxName       = "none"
	defaultSandboxBin = ""
)

// sandboxArgv fails closed: this OS has no supported eval sandbox.
func sandboxArgv(string, sandboxPolicy, []string) ([]string, error) {
	return nil, Refusef("eval sandbox unsupported on %s; pass --unsafe-no-sandbox to opt out", runtime.GOOS)
}

func probeArgv(bin string) []string { return []string{bin} }
