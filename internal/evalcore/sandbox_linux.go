package evalcore

const (
	sandboxName       = "bwrap"
	defaultSandboxBin = "bwrap"
)

// sandboxArgv is argv run under bwrap with policy p.
func sandboxArgv(bin string, p sandboxPolicy, argv []string) ([]string, error) {
	return append([]string{bin}, bwrapArgs(p, argv)...), nil
}

// probeArgv runs /bin/true in fresh namespaces with /proc mounted, which
// fails where unprivileged user namespaces are disabled.
func probeArgv(bin string) []string {
	args := []string{bin, "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts"}
	for _, d := range defaultLayout.system {
		args = append(args, "--ro-bind-try", d, d)
	}
	return append(args, "--dev", "/dev", "--proc", "/proc", "--", "true")
}
