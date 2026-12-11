package sandbox

import (
	"os"
	"path/filepath"

	"github.com/tehomio/lotan/internal/errs"
)

// bwrap is the Linux bubblewrap backend: the whole filesystem read-only, a
// fresh /dev, /proc and /tmp, read-write binds for the writable set only, and
// the credential locations hidden.
type bwrap struct {
	bin string
}

func (bwrap) Name() string { return BackendBwrap }

func (b bwrap) Wrap(argv []string, spec Spec) ([]string, func(), error) {
	if err := requireNetwork(spec.Network); err != nil {
		return nil, noop, err
	}
	// Linux has no loopback-only network namespace short of running a proxy
	// inside it; refuse rather than quietly grant full network.
	if spec.Network == NetworkProxyOnly {
		return nil, noop, errs.Configf("[worker.sandbox] network \"proxy-only\" is not supported by " +
			"bwrap; use \"none\" or \"full\"")
	}
	if spec.HomeDir == "" {
		return nil, noop, errs.Configf("[worker.sandbox] bwrap needs the home directory to hide " +
			"credential directories, and it is unknown")
	}
	rw, err := writablePaths(spec)
	if err != nil {
		return nil, noop, err
	}
	ro, err := readonlyPaths(spec)
	if err != nil {
		return nil, noop, err
	}
	args := []string{b.bin, "--die-with-parent",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp"}
	if spec.Network == NetworkNone {
		args = append(args, "--unshare-net")
	}
	// bwrap cannot bind a path that does not exist, and a missing extra path
	// has nothing to expose.
	for _, p := range ro {
		if exists(p) {
			args = append(args, "--ro-bind", p, p)
		}
	}
	for _, p := range rw {
		if exists(p) {
			args = append(args, "--bind", p, p)
		}
	}
	// Credential masks go last: bwrap applies mounts in argv order, so an
	// operator path that contains one (e.g. "~" or "~/.config") must not
	// re-expose it.
	for _, rel := range sensitiveHome {
		p := filepath.Join(spec.HomeDir, rel)
		info, err := os.Stat(p)
		switch {
		case err != nil:
			// Nothing there to hide.
		case info.IsDir():
			args = append(args, "--tmpfs", p)
		default:
			args = append(args, "--ro-bind", "/dev/null", p)
		}
	}
	args = append(args, "--")
	return append(args, argv...), noop, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
