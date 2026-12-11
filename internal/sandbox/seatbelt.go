package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// seatbelt is the macOS sandbox-exec backend. Seatbelt is last-match-wins, so
// the profile is ordered: allow everything, deny every write, re-allow the
// writable paths, then deny reads of the credential locations (those denies
// come last so no allow above can undo them).
type seatbelt struct {
	bin     string
	tempDir string
}

func (seatbelt) Name() string { return BackendSandboxExec }

func (s seatbelt) Wrap(argv []string, spec Spec) ([]string, func(), error) {
	if err := requireNetwork(spec.Network); err != nil {
		return nil, noop, err
	}
	if spec.HomeDir == "" {
		return nil, noop, errs.Configf("[worker.sandbox] sandbox-exec needs the home directory to hide " +
			"credential directories, and it is unknown")
	}
	rw, err := writablePaths(spec)
	if err != nil {
		return nil, noop, err
	}
	rw = append(rw, s.tempDir, "/tmp", "/private/tmp")
	profile := seatbeltProfile(rw, spec)
	// os.CreateTemp creates the file 0600; the chmod keeps that true even if
	// the creation mode ever changes.
	f, err := os.CreateTemp(s.tempDir, "shachar-sandbox-*.sb")
	if err != nil {
		return nil, noop, errs.Configf("[worker.sandbox] cannot create the sandbox-exec profile: %v", err)
	}
	cleanup := func() { _ = os.Remove(f.Name()) }
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.WriteString(profile)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return nil, noop, errs.Configf("[worker.sandbox] cannot write the sandbox-exec profile: %v", err)
	}
	wrapped := append([]string{s.bin, "-f", f.Name()}, argv...)
	return wrapped, cleanup, nil
}

// seatbeltProfile renders the .sb profile text for the writable set rw.
func seatbeltProfile(rw []string, spec Spec) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write*\n")
	for _, p := range withResolved(rw) {
		fmt.Fprintf(&b, "  (subpath %s)\n", sbString(p))
	}
	// The device nodes every process writes to; denying them breaks the shell.
	b.WriteString("  (literal \"/dev/null\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\")\n")
	b.WriteString("  (regex #\"^/dev/(tty|pty)[a-z0-9]*$\"))\n")
	for _, rel := range sensitiveHome {
		fmt.Fprintf(&b, "(deny file-read* (subpath %s))\n", sbString(filepath.Join(spec.HomeDir, rel)))
	}
	switch spec.Network {
	case NetworkNone:
		b.WriteString("(deny network*)\n")
	case NetworkProxyOnly:
		b.WriteString("(deny network*)\n(allow network-outbound (remote ip \"localhost:*\"))\n")
	}
	return b.String()
}

// withResolved adds the symlink-resolved form of each path that exists:
// Seatbelt matches the real path, and /tmp and /var are symlinks on macOS.
func withResolved(paths []string) []string {
	out := make([]string, 0, len(paths)*2)
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range paths {
		add(p)
		if real, err := filepath.EvalSymlinks(p); err == nil {
			add(real)
		}
	}
	return out
}

// sbString quotes s as a Seatbelt string literal.
func sbString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
