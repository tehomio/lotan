package evalcore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// The trial sandbox is an allowlist: the agent (and, network denied, every
// code grader) sees the OS directories, the resolved toolchain install
// roots, the read-only Go module cache and its own scratch directory, the
// only writable tree. The real $HOME, the host repository and every
// TrialSpec.BlockedReadPaths entry stay unreadable. Linux confines with
// bwrap, macOS with a sandbox-exec Seatbelt profile; anything else refuses
// unless PiRunner.UnsafeNoSandbox is set. Both builders are portable so
// either platform's policy is testable anywhere; sandbox_<os>.go picks one.

const sandboxProbeTimeout = 10 * time.Second

// sandboxPolicy is what one confined process may see.
type sandboxPolicy struct {
	// Scratch is the only writable tree; Work, inside it, is the cwd.
	Scratch, Work string
	// ReadOnly are host trees or files exposed read-only: tool install
	// roots, GOMODCACHE, a grader's package root.
	ReadOnly []string
	// Home is the real home directory; Blocked are the other host paths
	// (BlockedReadPaths, Worktree.RepoRoot). Neither is ever readable, and
	// a read-only entry equal to or enclosing one of them is dropped.
	Home    string
	Blocked []string
	// Network keeps the host network (the agent's model calls); graders
	// run without it.
	Network bool
	// layout is the host's OS directory layout; zero is the real one.
	layout *hostLayout
}

// hostLayout is the host's OS directories: the system trees bound
// read-only when present, and /etc, whose name-service and CA entries may
// symlink out of it.
type hostLayout struct {
	system []string
	etc    string
}

var defaultLayout = hostLayout{
	system: []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32"},
	etc:    "/etc",
}

// etcLinks are the /etc entries a sandboxed process needs whose symlinks
// commonly lead out of /etc: systemd-resolved's stub resolv.conf under /run,
// and CA bundles under /var/lib or /etc/pki.
var etcLinks = []string{"resolv.conf", "hosts", "nsswitch.conf", "localtime",
	"ssl/certs", "ssl/cert.pem", "ssl/ca-bundle.pem", "ssl/ca-bundle.crt", "pki/tls/certs", "pki/tls/cert.pem",
	"ca-certificates"}

func (p sandboxPolicy) hostLayout() hostLayout {
	if p.layout != nil {
		return *p.layout
	}
	return defaultLayout
}

// denied is the real home plus the blocked paths, each in its lexical and
// symlink-resolved form.
func (p sandboxPolicy) denied() []string {
	var raw []string
	if p.Home != "" {
		raw = append(raw, p.Home)
	}
	return withResolved(append(raw, p.Blocked...))
}

// readOnly is the deduplicated read-only set in lexical and resolved forms,
// less "/", anything equal to or enclosing a denied path, and anything the
// OS mounts or the scratch already cover.
func (p sandboxPolicy) readOnly() []string {
	denied := p.denied()
	lay := p.hostLayout()
	covered := append(slices.Clone(lay.system), lay.etc)
	var out []string
	for _, ro := range withResolved(p.ReadOnly) {
		if ro == "/" || !filepath.IsAbs(ro) || slices.Contains(out, ro) ||
			slices.ContainsFunc(denied, func(d string) bool { return within(d, ro) }) ||
			slices.ContainsFunc(covered, func(c string) bool { return within(ro, c) }) ||
			within(ro, p.Scratch) {
			continue
		}
		if _, err := os.Stat(ro); err != nil { // a dangling link cannot be bound
			continue
		}
		out = append(out, ro)
	}
	slices.Sort(out)
	return out
}

// withResolved is paths plus the symlink-resolved form of each that has one.
func withResolved(paths []string) []string {
	var out []string
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range paths {
		p = filepath.Clean(p)
		add(p)
		if r, err := filepath.EvalSymlinks(p); err == nil {
			add(r)
		}
	}
	return out
}

// bwrapArgs is the bwrap argv (without the binary) running argv under p. No
// host root is bound: only the listed trees exist inside, so the real home
// and the host repository are simply absent.
func bwrapArgs(p sandboxPolicy, argv []string) []string {
	args := []string{"--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session"}
	if !p.Network {
		args = append(args, "--unshare-net")
	}
	lay := p.hostLayout()
	for _, d := range lay.system {
		if _, err := os.Stat(d); err == nil {
			args = append(args, "--ro-bind", d, d)
		}
	}
	if _, err := os.Stat(lay.etc); err == nil {
		args = append(args, "--ro-bind", lay.etc, "/etc")
		// bwrap cannot mount onto a symlink, and an /etc entry linking out of
		// /etc dangles inside: bind each such target at its own path instead.
		denied := p.denied()
		var targets []string
		for _, e := range etcLinks {
			t, err := filepath.EvalSymlinks(filepath.Join(lay.etc, e))
			if err != nil || within(t, lay.etc) || slices.Contains(targets, t) ||
				slices.ContainsFunc(lay.system, func(s string) bool { return within(t, s) }) ||
				slices.ContainsFunc(denied, func(d string) bool { return within(t, d) || within(d, t) }) {
				continue
			}
			targets = append(targets, t)
			args = append(args, "--ro-bind", t, t)
		}
	}
	args = append(args, "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp")
	for _, ro := range p.readOnly() {
		args = append(args, "--ro-bind", ro, ro)
	}
	args = append(args, "--bind", p.Scratch, p.Scratch, "--chdir", p.Work, "--")
	return append(args, argv...)
}

// seatbeltProfile is the sandbox-exec profile for p. Seatbelt is
// last-match-wins, so the order is the policy: writes are denied except to
// the scratch and terminal devices; the real home and the blocked paths are
// denied outright; lstat is re-allowed on the ancestors of what is exposed
// inside them, then reads of the read-only set, then the scratch last (it
// may sit under $TMPDIR inside $HOME); graders lose the network.
func seatbeltProfile(p sandboxPolicy) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n")
	scratch := withResolved([]string{p.Scratch})
	b.WriteString("(allow file-write*\n")
	for _, s := range scratch {
		fmt.Fprintf(&b, "  (subpath %s)\n", sbString(s))
	}
	b.WriteString("  (literal \"/dev/null\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\")\n")
	b.WriteString("  (regex #\"^/dev/(tty|pty)[a-z0-9]*$\"))\n")
	denied := p.denied()
	sbGroup(&b, "deny file-read* file-write*", "subpath", denied)
	ro := withResolved(p.ReadOnly)
	ro = slices.DeleteFunc(ro, func(r string) bool {
		return r == "/" || slices.ContainsFunc(denied, func(d string) bool { return within(d, r) })
	})
	sbGroup(&b, "allow file-read-metadata", "literal", ancestorsWithin(append(slices.Clone(ro), scratch...), denied))
	sbGroup(&b, "allow file-read*", "subpath", ro)
	sbGroup(&b, "allow file-read* file-write*", "subpath", scratch)
	if !p.Network {
		b.WriteString("(deny network*)\n")
	}
	return b.String()
}

// sbGroup emits (<action> (<kind> "p")...), and nothing for no paths: an
// action without a filter applies to every path.
func sbGroup(b *strings.Builder, action, kind string, paths []string) {
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(b, "(%s\n", action)
	for _, p := range paths {
		fmt.Fprintf(b, "  (%s %s)\n", kind, sbString(p))
	}
	b.WriteString(")\n")
}

// ancestorsWithin is every directory from a root down to (excluding) each
// leaf inside it, the root included, so realpath can walk to the leaf.
func ancestorsWithin(leaves, roots []string) []string {
	var out []string
	for _, leaf := range leaves {
		for _, root := range roots {
			if leaf == root || !within(leaf, root) {
				continue
			}
			for d := filepath.Dir(leaf); within(d, root); d = filepath.Dir(d) {
				if !slices.Contains(out, d) {
					out = append(out, d)
				}
				if d == root {
					break
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// sbString quotes s as a Seatbelt string literal.
func sbString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// confiner wraps a trial's processes in the OS sandbox. A nil confiner
// (UnsafeNoSandbox) runs them directly.
type confiner struct {
	bin  string
	base sandboxPolicy
}

// wrap is argv confined by the base policy, with the network kept or
// denied and extra read-only paths (a grader's package root) exposed.
func (c *confiner) wrap(argv []string, network bool, extraRO ...string) ([]string, error) {
	if c == nil {
		return argv, nil
	}
	p := c.base
	p.Network = network
	p.ReadOnly = append(slices.Clone(p.ReadOnly), extraRO...)
	return sandboxArgv(c.bin, p, argv)
}

// sandboxBin is the configured sandbox binary, resolved on PATH.
func sandboxBin(configured string) (string, error) {
	if configured != "" {
		return exec.LookPath(configured)
	}
	return exec.LookPath(defaultSandboxBin)
}

// probeSandbox proves the sandbox binary can confine a no-op here: it is
// present and, for bwrap, unprivileged user namespaces work.
func probeSandbox(ctx context.Context, configured string) (string, error) {
	if defaultSandboxBin == "" {
		return "", Refusef("eval sandbox unsupported on %s; pass --unsafe-no-sandbox to opt out", runtime.GOOS)
	}
	bin, err := sandboxBin(configured)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxProbeTimeout)
	defer cancel()
	argv := probeArgv(bin)
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg != "" {
			return "", fmt.Errorf("%s probe: %w: %s", filepath.Base(bin), err, msg)
		}
		return "", fmt.Errorf("%s probe: %w", filepath.Base(bin), err)
	}
	return bin, nil
}

// errSandboxUnavailable is the refusal for a sandbox that cannot run.
func errSandboxUnavailable(err error) error {
	if errors.Is(err, ErrRefused) {
		return err
	}
	return Refusef("eval sandbox unavailable (%s/%s): %v; install bubblewrap (Linux) or use sandbox-exec (macOS), or pass --unsafe-no-sandbox",
		runtime.GOOS, sandboxName, err)
}
