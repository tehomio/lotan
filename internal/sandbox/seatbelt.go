package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// seatbelt is the macOS sandbox-exec backend. Seatbelt is last-match-wins, so
// the profile order IS the policy:
//
//  1. deny every write
//  2. re-allow the writable set
//  3. deny reads and writes of the private app roots
//     4a. allow metadata (lstat only) on the allowlist's ancestors inside them
//     4b. re-allow reads of the read-only allowlist
//     4c. re-allow reads and writes of the read-write allowlist
//  5. deny reads and writes of the credential locations
//  6. re-allow reads (never writes) of allow_credential_paths
//  7. deny writes to the Git escape paths and HubStateDir
//  8. deny reads and writes of server.token and the repository user layer's
//     config.toml — last, so nothing unmasks them
//  9. the network posture
//
// Every path is emitted in its lexical and symlink-resolved forms
// (withResolved): Seatbelt matches the real path.
type seatbelt struct {
	bin  string
	host Host
}

func (seatbelt) Name() string { return BackendSandboxExec }

func seatbeltIsolatedErr() error {
	return errs.Configf("[worker.sandbox] sandbox-exec on macOS cannot provide network = \"isolated\" " +
		"(Darwin has no per-process network namespaces); use network = \"full\", \"proxy-only\", \"none\", or a VM-backed backend = \"command\"")
}

func (s seatbelt) Wrap(argv []string, spec Spec) (WrapResult, error) {
	if err := requireNetwork(spec.Network); err != nil {
		return failed(err)
	}
	if spec.Network == NetworkIsolated {
		return failed(seatbeltIsolatedErr())
	}
	if err := validateHostPorts(spec.AllowHostPorts, spec.ServerAddress); err != nil {
		return failed(err)
	}
	if spec.HomeDir == "" {
		return failed(errs.Configf("[worker.sandbox] sandbox-exec needs the home directory to hide " +
			"credential directories, and it is unknown"))
	}
	ps, err := buildPathSet(spec, resolveExe(s.host))
	if err != nil {
		return failed(err)
	}
	var (
		agy           *agyPlan
		agyGeminiDir  string
		agyAppDataDir string
		agyCleanup    = noop
	)
	if isAgyHarness(spec.Harness) {
		plan, err := buildAgyPlan(spec)
		if err != nil {
			return failed(err)
		}
		agy = &plan
	}
	ps.rw = append(ps.rw, s.host.TempDir, "/tmp", "/private/tmp")
	var relay *ProxyRelay
	if spec.Network == NetworkProxyOnly {
		up, err := ResolveUpstreamProxy(spec.Proxy, spec.ServerAddress, s.host.LookupEnv)
		if err != nil {
			return failed(err)
		}
		if relay, err = StartTCPProxyRelay(up); err != nil {
			return failed(err)
		}
	}
	closeRelay := func() {
		if relay != nil {
			_ = relay.Close()
		}
	}
	if agy != nil {
		agyGeminiDir, agyAppDataDir, agyCleanup, err = stageSeatbeltAgy(spec, s.host, *agy)
		if err != nil {
			closeRelay()
			return failed(err)
		}
	}
	port := 0
	if relay != nil {
		port = relay.Port()
	}
	profile, err := seatbeltProfile(spec, ps, agy, port)
	if err != nil {
		agyCleanup()
		closeRelay()
		return failed(err)
	}
	// os.CreateTemp creates the file 0600; the chmod keeps that true even if
	// the creation mode ever changes.
	f, err := os.CreateTemp(s.host.TempDir, "lotan-sandbox-*.sb")
	if err != nil {
		agyCleanup()
		closeRelay()
		return failed(errs.Configf("[worker.sandbox] cannot create the sandbox-exec profile: %v", err))
	}
	cleanup := once(func() {
		_ = os.Remove(f.Name())
		agyCleanup()
		closeRelay()
	})
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.WriteString(profile)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return failed(errs.Configf("[worker.sandbox] cannot write the sandbox-exec profile: %v", err))
	}
	res := WrapResult{Argv: append([]string{s.bin, "-f", f.Name()}, argv...), Cleanup: cleanup}
	if relay != nil {
		res.EnvOverrides = relay.EnvOverrides()
		res.EnvUnset = relay.EnvUnset()
	}
	if agy != nil {
		if res.EnvOverrides == nil {
			res.EnvOverrides = map[string]string{}
		}
		res.EnvOverrides[AgyGeminiDirEnv] = agyGeminiDir
		res.EnvOverrides[AgyAppDataDirEnv] = agyAppDataDir
	}
	return res, nil
}

// sbRule is one Seatbelt path filter.
type sbRule struct {
	kind string // "subpath", "literal" or "regex"
	arg  string
}

func subpaths(paths []string) []sbRule { return rules("subpath", withResolved(paths)) }
func literals(paths []string) []sbRule { return rules("literal", withResolved(paths)) }

func rules(kind string, paths []string) []sbRule {
	out := make([]sbRule, 0, len(paths))
	for _, p := range paths {
		out = append(out, sbRule{kind: kind, arg: p})
	}
	return out
}

// writeGroup emits (<action> <filters...>) — and nothing at all for an empty
// filter list, because an action with no filter applies to EVERY path.
func writeGroup(b *strings.Builder, action string, filters []sbRule) {
	if len(filters) == 0 {
		return
	}
	fmt.Fprintf(b, "(%s\n", action)
	for _, r := range filters {
		if r.kind == "regex" {
			fmt.Fprintf(b, "  (regex #\"%s\")\n", r.arg)
			continue
		}
		fmt.Fprintf(b, "  (%s %s)\n", r.kind, sbString(r.arg))
	}
	b.WriteString(")\n")
}

// seatbeltProfile renders the .sb profile; proxyPort is the relay port under
// network "proxy-only".
func seatbeltProfile(spec Spec, ps pathSet, agy *agyPlan, proxyPort int) (string, error) {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	// [1], [2]
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write*\n")
	rwPaths := withResolved(ps.rw)
	for _, p := range rwPaths {
		fmt.Fprintf(&b, "  (subpath %s)\n", sbString(p))
	}
	// Grant Spec.AgyAppDataDir using the canonical path already validated by
	// buildAgyPlan rather than re-resolving an agent-writable path.
	if agy != nil && agy.appDataCanonical != "" && !slices.Contains(rwPaths, agy.appDataCanonical) {
		fmt.Fprintf(&b, "  (subpath %s)\n", sbString(agy.appDataCanonical))
	}
	// The device nodes every process writes to; denying them breaks the shell.
	b.WriteString("  (literal \"/dev/null\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\")\n")
	b.WriteString("  (regex #\"^/dev/(tty|pty)[a-z0-9]*$\"))\n")
	// [3]
	roots := withResolved(privateRoots(spec.HomeDir))
	writeGroup(&b, "deny file-read* file-write*", rules("subpath", roots))
	// [4a] lstat on every ancestor between a root and an allowlisted leaf:
	// path resolution (fspath.ResolvePrefix, realpath) needs it, a directory
	// listing does not get it.
	privateRO := ps.privateRO
	if ps.hubStateDir != "" {
		privateRO = append(slices.Clone(privateRO), ps.hubStateDir)
	}
	leaves := withResolved(slices.Concat(ps.privateRW, privateRO, ps.privateFiles, ps.creds))
	writeGroup(&b, "allow file-read-metadata", rules("literal", privateAncestors(leaves, roots)))
	// [4b], [4c]
	inRoots := func(paths []string) []string {
		var out []string
		for _, p := range paths {
			if insideAny(p, roots) {
				out = append(out, p)
			}
		}
		return out
	}
	writeGroup(&b, "allow file-read*", slices.Concat(
		rules("subpath", inRoots(withResolved(privateRO))),
		rules("literal", inRoots(withResolved(ps.privateFiles)))))
	writeGroup(&b, "allow file-read* file-write*", rules("subpath", inRoots(withResolved(ps.privateRW))))
	// [5], [6]
	writeGroup(&b, "deny file-read* file-write*", subpaths(sensitivePaths(spec)))
	if agy != nil {
		writeSeatbeltAgyRules(&b, spec, *agy)
	}
	writeGroup(&b, "allow file-read*", subpaths(ps.creds))
	// [7]
	gitRules, err := seatbeltGitRules(ps.git)
	if err != nil {
		return "", err
	}
	writeGroup(&b, "deny file-write*", gitRules)
	if ps.hubStateDir != "" {
		writeGroup(&b, "deny file-write*", subpaths([]string{ps.hubStateDir}))
	}
	// [8]
	writeGroup(&b, "deny file-read* file-write*", literals(slices.Concat(specTokenPaths(spec), layerConfigPaths(spec))))
	// [9]
	switch spec.Network {
	case NetworkNone:
		b.WriteString("(deny network*)\n")
	case NetworkProxyOnly:
		fmt.Fprintf(&b, "(deny network*)\n(allow network-outbound (remote ip \"localhost:%d\"))\n", proxyPort)
	}
	return b.String(), nil
}

// privateAncestors is every directory from a root down to (excluding) each
// leaf inside it, the root included.
func privateAncestors(leaves, roots []string) []string {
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

// seatbeltGitRules denies writes to the Git escape paths whether or not they
// exist yet, plus the lock files git writes them through.
func seatbeltGitRules(g gitProtection) ([]sbRule, error) {
	if g.CommonDir == "" {
		return nil, nil
	}
	out := subpaths(g.Dirs)
	for _, f := range slices.Concat(g.Files, g.WorktreeFiles) {
		out = append(out, literals([]string{f, f + ".lock"})...)
	}
	if g.GitFile != "" {
		out = append(out, literals([]string{g.GitFile})...)
	}
	for _, c := range withResolved([]string{g.CommonDir}) {
		if strings.Contains(c, `"`) {
			return nil, errs.Configf("[worker.sandbox] the Git common dir %q cannot be expressed in a sandbox-exec profile", c)
		}
		out = append(out, sbRule{kind: "regex",
			arg: "^" + sbRegexQuote(c) + `/worktrees/[^/]+/config\.worktree(\.lock)?$`})
	}
	return out, nil
}

// sbRegexQuote escapes the regex metacharacters of a literal path.
func sbRegexQuote(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\.+*?()|[]{}^$`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sbString quotes s as a Seatbelt string literal.
func sbString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
