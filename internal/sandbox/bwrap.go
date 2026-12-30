package sandbox

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// bwrap is the Linux bubblewrap backend: fresh PID, IPC and UTS namespaces
// and session, the whole filesystem read-only, a fresh /dev, /proc and /tmp,
// read-write binds for the writable set only, the private app roots replaced
// by an empty 0700 tmpfs holding only this run's allowlist, and the
// credential locations hidden.
//
// bwrap applies mounts strictly in argv order — a later mount shadows an
// earlier one — so the order below IS the policy:
//
//  1. namespaces, [--unshare-net], read-only root, /dev, /proc, /tmp
//  2. ExtraRO binds outside the private roots
//  3. writable binds outside the private roots
//  4. --perms 0700 --tmpfs over each private root
//  5. the private allowlist, each behind --perms 0700 --dir ancestors
//  6. credential masks
//  7. allow_credential_paths, read-only
//  8. Git escape paths and HubStateDir, read-only (after every writable bind)
//  9. server token files masked (after every bind that could re-expose one)
//  10. the proxy relay socket directory (proxy-only)
//  11. -- [<exe> _sandbox-proxy-bridge --uds <sock> --] <agent argv>
type bwrap struct {
	bin  string
	host Host
}

func (bwrap) Name() string { return BackendBwrap }

func (b bwrap) Wrap(argv []string, spec Spec) (WrapResult, error) {
	if err := requireNetwork(spec.Network); err != nil {
		return failed(err)
	}
	if err := validateHostPorts(spec.AllowHostPorts, spec.ServerAddress); err != nil {
		return failed(err)
	}
	var (
		pastaBin     string
		forwardPorts []int
	)
	if spec.Network == NetworkIsolated {
		var err error
		if pastaBin, err = requireBinary(b.host, "pasta", BackendBwrap); err != nil {
			return failed(err)
		}
		if forwardPorts, err = pastaForwardPorts(spec.AllowHostPorts, spec.TrackerHostPort, spec.ServerAddress); err != nil {
			return failed(err)
		}
	}
	if spec.HomeDir == "" {
		return failed(errs.Configf("[worker.sandbox] bwrap needs the home directory to hide " +
			"credential directories, and it is unknown"))
	}
	exe := resolveExe(b.host)
	ps, err := buildPathSet(spec, exe)
	if err != nil {
		return failed(err)
	}
	var agy *agyPlan
	if isAgyHarness(spec.Harness) {
		plan, err := buildAgyPlan(spec)
		if err != nil {
			return failed(err)
		}
		agy = &plan
	}
	var (
		pastaDNSArgs   []string
		resolvBindPath string
		dnsCleanup     = noop
	)
	if spec.Network == NetworkIsolated {
		pastaDNSArgs, resolvBindPath, dnsCleanup, err = resolvePastaDNS(b.host)
		if err != nil {
			return failed(err)
		}
	}
	roots := canonicalRoots(spec.HomeDir)
	inPrivate := func(p string) bool { return insideAny(canonical(p), roots) }

	// 1.
	args := []string{b.bin, "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session"}
	if spec.Network == NetworkNone || spec.Network == NetworkProxyOnly {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--ro-bind", "/", "/")
	if resolvBindPath != "" {
		args = append(args, "--ro-bind", resolvBindPath, hostResolvConf)
	}
	args = append(args, "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp")
	// 2, 3. bwrap cannot bind a path that does not exist, and a missing extra
	// path has nothing to expose.
	for _, p := range ps.ro {
		if !inPrivate(p) && exists(p) {
			args = append(args, "--ro-bind", p, p)
		}
	}
	for _, p := range ps.rw {
		if !inPrivate(p) && exists(p) {
			args = append(args, "--bind", p, p)
		}
	}
	// 4.
	for _, root := range roots {
		if exists(root) {
			args = append(args, "--perms", "0700", "--tmpfs", root)
		}
	}
	// 5.
	dirs := privateDirs{roots: roots}
	for _, m := range privateMounts(ps, roots) {
		args = dirs.ancestors(args, m.path)
		if m.rw {
			args = append(args, "--bind", m.path, m.path)
		} else {
			args = append(args, "--ro-bind", m.path, m.path)
		}
		dirs.bound = append(dirs.bound, m.path)
	}
	// 6. After every bind above: an operator path that contains a mask (e.g.
	// "~" or "~/.config") must not re-expose it.
	for _, p := range sensitivePaths(spec) {
		args = appendMask(args, p)
	}
	if agy != nil {
		args = appendBwrapAgy(args, *agy)
	}
	// 7. Read-only, never --bind, even when ExtraRW names it too.
	for _, p := range ps.creds {
		if !exists(p) {
			continue
		}
		if c := canonical(p); insideAny(c, roots) {
			args = dirs.ancestors(args, c)
			p = c
		}
		args = append(args, "--ro-bind", p, p)
	}
	// 8. A read-only bind mount point refuses open-for-write (EROFS) and
	// unlink/rename (EBUSY). A path absent on disk cannot be protected without
	// creating it on the host, which this backend never does.
	for _, p := range ps.git.all() {
		if t, ok := gitBindTarget(p); ok {
			args = append(args, "--ro-bind", t, t)
		}
	}
	// HubStateDir is bound read-only after every writable bind (ExtraRW,
	// WorktreeDir, and private-root mounts) so no RW ancestor can shadow it.
	if p := ps.hubStateDir; p != "" && exists(p) {
		if c := canonical(p); inPrivate(c) {
			args = dirs.ancestors(args, c)
			p = c
			dirs.bound = append(dirs.bound, c)
		}
		args = append(args, "--ro-bind", p, p)
	}
	// 9. A token_file outside the private roots is otherwise readable through
	// the read-only root bind. One inside them is already hidden by their
	// tmpfs unless an allowlisted bind re-exposes it.
	for _, p := range specTokenPaths(spec) {
		if c := canonical(p); inPrivate(c) {
			if !insideAny(c, dirs.bound) {
				continue
			}
			p = c
		}
		args = appendMask(args, p)
	}
	res := WrapResult{Cleanup: noop}
	if spec.Network == NetworkIsolated {
		args = append(args, "--")
		bwrapArgv := append(args, argv...)
		res.Argv = append(pastaPrefix(pastaBin, forwardPorts, pastaDNSArgs), bwrapArgv...)
		res.Cleanup = dnsCleanup
		res.ProcessGroup = true
		return res, nil
	}
	if spec.Network != NetworkProxyOnly {
		args = append(args, "--")
		res.Argv = append(args, argv...)
		return res, nil
	}
	// 10, 11.
	if exe == "" {
		return failed(errs.Configf(`[worker.sandbox] network "proxy-only" needs the lotan executable ` +
			`for the in-sandbox proxy bridge, and it is unknown`))
	}
	up, err := ResolveUpstreamProxy(spec.Proxy, spec.ServerAddress, b.host.LookupEnv)
	if err != nil {
		return failed(err)
	}
	relay, err := StartUDSProxyRelay(up, b.host.TempDir)
	if err != nil {
		return failed(err)
	}
	args = append(args, "--bind", relay.Dir(), relay.Dir(), "--", exe, ProxyBridgeSubcommand,
		"--uds", relay.SocketPath(), "--")
	res.Argv = append(args, argv...)
	res.EnvUnset = relay.EnvUnset()
	if up.User != nil {
		// The bridge folds it into the proxy URLs it builds and deletes it.
		res.EnvOverrides = map[string]string{ProxyUserinfoEnv: up.User.String()}
	}
	res.Cleanup = once(func() { _ = relay.Close() })
	return res, nil
}

// privateMount is one allowlisted path inside a private root.
type privateMount struct {
	path string
	rw   bool
}

// privateMounts is the existing allowlist inside the private roots, in
// canonical form, shallowest first (a deeper mount then lands inside a
// shallower one rather than being hidden by it).
func privateMounts(ps pathSet, roots []string) []privateMount {
	var out []privateMount
	add := func(paths []string, rw bool) {
		for _, p := range paths {
			c := canonical(p)
			if !insideAny(c, roots) || slices.Contains(roots, c) || !exists(c) {
				continue
			}
			if i := slices.IndexFunc(out, func(m privateMount) bool { return m.path == c }); i >= 0 {
				out[i].rw = out[i].rw || rw
				continue
			}
			out = append(out, privateMount{path: c, rw: rw})
		}
	}
	add(ps.privateRW, true)
	add(ps.privateRO, false)
	add(ps.privateFiles, false)
	slices.SortStableFunc(out, func(a, b privateMount) int {
		if d := depth(a.path) - depth(b.path); d != 0 {
			return d
		}
		return strings.Compare(a.path, b.path)
	})
	return out
}

func depth(p string) int { return strings.Count(filepath.Clean(p), string(filepath.Separator)) }

// privateDirs emits the --perms 0700 --dir ancestors a bind into a private
// root's tmpfs needs: bwrap would otherwise create them 0755, which the
// private-path checks (fspath) refuse inside the sandbox.
type privateDirs struct {
	roots   []string
	created []string
	bound   []string
}

func (d *privateDirs) ancestors(args []string, p string) []string {
	var root string
	for _, r := range d.roots {
		if within(p, r) && p != r {
			root = r
			break
		}
	}
	if root == "" {
		return args
	}
	rel, _ := filepath.Rel(root, filepath.Dir(p))
	if rel == "." {
		return args
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		// Below a bound path the directory is the host's own: creating it
		// would create it on the host.
		if slices.Contains(d.created, cur) || insideAny(cur, d.bound) {
			continue
		}
		d.created = append(d.created, cur)
		args = append(args, "--perms", "0700", "--dir", cur)
	}
	return args
}

// appendMask hides p: an empty tmpfs over a directory, /dev/null over a file.
// A symlink masks its target (the mount follows it anyway); a missing path or
// a dangling symlink has nothing on the host to leak.
func appendMask(args []string, p string) []string {
	info, err := os.Lstat(p)
	if err != nil {
		return args
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(p)
		if err != nil {
			return args
		}
		if info, err = os.Stat(target); err != nil {
			return args
		}
		p = target
	}
	if info.IsDir() {
		return append(args, "--tmpfs", p)
	}
	return append(args, "--ro-bind", "/dev/null", p)
}

// gitBindTarget is the existing path to bind read-only for a protected Git
// path: the path itself, or a symlink's canonical target.
func gitBindTarget(p string) (string, bool) {
	info, err := os.Lstat(p)
	if err != nil {
		return "", false
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", false
		}
		return target, true
	}
	return p, true
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
