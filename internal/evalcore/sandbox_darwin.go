package evalcore

const (
	sandboxName       = "sandbox-exec"
	defaultSandboxBin = "/usr/bin/sandbox-exec"
)

// sandboxArgv is argv run under sandbox-exec with p's Seatbelt profile. The
// profile is passed inline, never as a file in the agent-writable scratch.
func sandboxArgv(bin string, p sandboxPolicy, argv []string) ([]string, error) {
	return append([]string{bin, "-p", seatbeltProfile(p)}, argv...), nil
}

// probeArgv applies a trivial profile to /usr/bin/true.
func probeArgv(bin string) []string {
	return []string{bin, "-p", "(version 1)(allow default)", "/usr/bin/true"}
}
