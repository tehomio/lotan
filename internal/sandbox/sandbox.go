// Package sandbox wraps a worker's agent argv in an OS sandbox.
//
// Three backends sit behind one Wrapper interface: macOS Seatbelt
// (sandbox-exec), Linux bubblewrap (bwrap), and an operator-supplied command
// prefix. Apple marks sandbox-exec deprecated; keeping every backend behind
// Wrapper confines any future Seatbelt replacement to one adapter file.
//
// THE ONE RULE: a sandbox that was asked for and cannot be provided is an
// error, never a quiet fall-back to an unsandboxed agent. Select fails closed
// (errs.Configf) when the backend's binary is absent, when "auto" has no
// backend for the host, and when a backend cannot honour the requested network
// posture. The only path that returns a nil Wrapper with no error is the
// explicit backend "none" (the default).
//
// The bwrap and sandbox-exec backends share one confinement model:
//
//   - the private app roots (~/.shachar and ~/.lotan) are denied by default
//     and only this run's own directories, the stealth asset roots and the
//     usage snapshot are re-exposed;
//   - credential, history and other harnesses' auth locations are masked,
//     symlinks resolved;
//   - allow_credential_paths re-exposes operator-chosen credentials READ-ONLY,
//     and never server.token;
//   - the Git escape paths (hooks, config, info, modules, config.worktree,
//     commondir and a linked worktree's .git file) are read-only;
//   - network "proxy-only" reaches only an in-process relay to an upstream
//     proxy.
//
// Every host dependency (GOOS, PATH lookup, the temp dir, the executable, the
// environment) is an injectable Host so tests cover profile and argv
// generation on any machine without the sandbox binaries.
package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// Backend names, as they appear in [worker.sandbox] backend and in the
// worker.sandbox journal event.
const (
	BackendSandboxExec = "sandbox-exec"
	BackendBwrap       = "bwrap"
	BackendCommand     = "command"
)

// Network postures, as in [worker.sandbox] network.
const (
	NetworkFull      = "full"
	NetworkIsolated  = "isolated"
	NetworkNone      = "none"
	NetworkProxyOnly = "proxy-only"
)

// ProxyBridgeSubcommand is the hidden shachar subcommand the bwrap backend
// runs inside the sandbox under network "proxy-only":
//
//	<exe> _sandbox-proxy-bridge --uds <socket> -- <agent argv...>
//
// It listens on 127.0.0.1:<ephemeral> inside the network namespace, forwards
// to the relay socket, points the proxy variables at itself and execs the
// agent.
const ProxyBridgeSubcommand = "_sandbox-proxy-bridge"

// Spec is what one sandboxed run may touch. Writes are confined to the run's
// own directories, the temp dir and ExtraRW; reads stay broad except for the
// private app roots and the credential locations under HomeDir.
type Spec struct {
	// WorktreeDir is the run's worktree (the agent's working directory).
	WorktreeDir string
	// GitCommonDir is the Git common dir shared by every linked worktree; a
	// commit from the worktree writes objects and refs there. Empty when the
	// checkout is not a Git repository.
	GitCommonDir string
	// StateRunDir is the run's state directory (journal, usage file).
	StateRunDir string
	// SchedulerRunDir is <StateDir>/runs/_scheduler, written by
	// `shachar molecule`. Read-write.
	SchedulerRunDir string
	// HubStateDir is <StateDir>/hub-state, host-written and mounted READ-ONLY
	// as a directory so atomic renames inside it are immediately visible.
	HubStateDir string
	// RepoDir is the repository root, available to command templates as
	// {repo}. It is not writable by itself.
	RepoDir string
	// AssetsRoot and RenderedRoot are a consumer repository's core and
	// rendered asset locations, re-exposed READ-ONLY inside the private app
	// root when they exist. An agent that must write there lists them in
	// ExtraRW (outside a private app root only).
	AssetsRoot, RenderedRoot string
	// UserLayerDir is the user-global layer (~/.lotan/overlay): only its
	// userLayerAssetDirs are re-exposed READ-ONLY, each when it exists, never
	// its config files or its repos/ tree. RepoLayerDir is this repository's
	// own user layer (~/.lotan/overlay/repos/<key>), whose entries are
	// re-exposed READ-ONLY when it exists, except its config.toml, which stays
	// masked; every other repository's layer stays masked.
	UserLayerDir, RepoLayerDir string
	// TrackerDir and OpenSpecRoot are a consumer repository's tracker and
	// OpenSpec roots when externalized out of the repository. Read-write.
	TrackerDir, OpenSpecRoot string
	// HomeDir is the user's home, whose credential directories are hidden.
	// Required by the sandbox-exec and bwrap backends: without it the
	// credential masking cannot be built, so they refuse rather than run
	// without it.
	HomeDir string
	// XDGConfigHome is the ambient XDG_CONFIG_HOME; when absolute its
	// shachar/lotan otlp.env files are masked too.
	XDGConfigHome string
	// Harness is the active harness ("pi", "claude", "codex", "agy", "generic"
	// or ""). Every OTHER harness's auth files are masked.
	Harness string
	// AgyAppDataDir is the per-run writable app-data-dir for Harness == "agy"
	// (0700, typically inside StateRunDir). Required (must be absolute and
	// isolated from host ~/.gemini) when Harness == "agy".
	AgyAppDataDir string
	// AllowPiFailover, when Harness == "agy", exposes ~/.pi/agent/auth.json
	// strictly read-only (keeping the rest of ~/.pi masked) so in-pane
	// cross-family Claude review failover can invoke `pi -p`.
	AllowPiFailover bool
	// ExtraRO and ExtraRW are the operator's extra paths. A leading "~/" is
	// expanded against HomeDir. Paths inside a private app root are ignored.
	ExtraRO, ExtraRW []string
	// AllowCredentialPaths re-exposes masked credentials READ-ONLY; never
	// writable, and never server.token.
	AllowCredentialPaths []string
	// Network is "full", "isolated", "none" or "proxy-only".
	Network string
	// AllowHostPorts are explicit host-loopback TCP ports bridged into an
	// isolated network namespace. Never allowed to target the local
	// lotan-server port.
	AllowHostPorts []int
	// TrackerHostPort is the auto-forwarded loopback tracker TCP port (for
	// example a local Dolt server). Merged with AllowHostPorts under network
	// "isolated" and never forwarded if it matches the local lotan-server port.
	TrackerHostPort int
	// Proxy is [worker.sandbox] proxy; empty falls back to the host's
	// HTTPS_PROXY/HTTP_PROXY (Host.LookupEnv).
	Proxy string
	// ServerAddress is [server] address (default config.DefaultServerAddress):
	// an upstream proxy aimed at it is refused.
	ServerAddress string
	// ServerTokenFile is [server] token_file (default
	// config.DefaultServerTokenFile): never readable inside the sandbox.
	ServerTokenFile string
	// ServerAdminTokenFiles are the hub admin token files ([server]
	// admin_token_file, $LOTAN_HUB_ADMIN_TOKEN_FILE): never readable inside
	// the sandbox, like ServerTokenFile. Empty entries are ignored.
	ServerAdminTokenFiles []string
	// ServerSupervisorTokenFiles are the supervisor's hub token files
	// ([server] supervisor_token_file, $LOTAN_HUB_SUPERVISOR_TOKEN_FILE):
	// never readable inside the sandbox, like ServerAdminTokenFiles. Empty
	// entries are ignored.
	ServerSupervisorTokenFiles []string
}

// WrapResult is a wrapped agent invocation.
type WrapResult struct {
	// Argv is the sandboxed argv.
	Argv []string
	// EnvOverrides are variables the caller sets on the child's environment.
	EnvOverrides map[string]string
	// EnvUnset are variables the caller removes from the child's environment.
	EnvUnset []string
	// Cleanup releases what Wrap set up (temp profile, proxy relay, temp
	// resolv.conf). The caller MUST run it once the process has exited. Never
	// nil when Wrap returns no error, and safe to call more than once.
	Cleanup func()
	// ProcessGroup is true when the wrapped command runs a supervisor wrapper
	// (such as pasta wrapping bwrap) that must be launched in its own process
	// group (Setpgid: true) and signalled via -pgid to reap without orphans.
	ProcessGroup bool
}

// Wrapper turns an agent argv into the argv that runs it sandboxed.
type Wrapper interface {
	// Name is the backend name journalled in worker.sandbox.
	Name() string
	// Wrap returns the sandboxed invocation.
	Wrap(argv []string, spec Spec) (WrapResult, error)
}

// Host is the injectable view of the machine Select decides against.
type Host struct {
	// GOOS is the operating system "auto" chooses a backend for.
	GOOS string
	// LookPath resolves a binary like exec.LookPath: an error means absent.
	LookPath func(file string) (string, error)
	// TempDir is the host temp dir (TMPDIR): writable inside the sandbox and
	// where the Seatbelt profile and the proxy relay socket live.
	TempDir string
	// Executable returns the running shachar binary (os.Executable): the
	// bwrap proxy bridge re-executes it inside the sandbox.
	Executable func() (string, error)
	// LookupEnv reads the host environment (os.LookupEnv), for the upstream
	// proxy fallback.
	LookupEnv func(key string) (string, bool)
	// ReadFile reads host files (os.ReadFile), used to inspect /etc/resolv.conf
	// for loopback nameserver forwarding under network "isolated".
	ReadFile func(name string) ([]byte, error)
}

// DefaultHost is the production Host.
func DefaultHost() Host {
	return Host{
		GOOS: runtime.GOOS, LookPath: exec.LookPath, TempDir: os.TempDir(),
		Executable: os.Executable, LookupEnv: os.LookupEnv, ReadFile: os.ReadFile,
	}
}

func (h Host) withDefaults() Host {
	d := DefaultHost()
	if h.GOOS == "" {
		h.GOOS = d.GOOS
	}
	if h.LookPath == nil {
		h.LookPath = d.LookPath
	}
	if h.TempDir == "" {
		h.TempDir = d.TempDir
	}
	if h.Executable == nil {
		h.Executable = d.Executable
	}
	if h.LookupEnv == nil {
		h.LookupEnv = d.LookupEnv
	}
	if h.ReadFile == nil {
		h.ReadFile = d.ReadFile
	}
	return h
}

// Select builds the Wrapper cfg asks for. It returns (nil, nil) only for
// backend "none" (or empty); every other backend that cannot be provided is an
// errs.Configf error, so the caller never runs the agent unsandboxed by
// accident.
func Select(cfg config.Sandbox, host Host) (Wrapper, error) {
	host = host.withDefaults()
	backend := cfg.Backend
	if backend == "none" || backend == "" {
		return nil, nil
	}
	if backend == "auto" {
		switch host.GOOS {
		case "darwin":
			backend = BackendSandboxExec
		case "linux":
			backend = BackendBwrap
		default:
			return nil, errs.Configf("[worker.sandbox] backend \"auto\" has no sandbox for %s; "+
				"set backend = \"command\" or \"none\" explicitly", host.GOOS)
		}
	}
	switch backend {
	case BackendSandboxExec:
		bin, err := requireBinary(host, "sandbox-exec", backend)
		if err != nil {
			return nil, err
		}
		if cfg.Network == NetworkIsolated {
			return nil, seatbeltIsolatedErr()
		}
		return seatbelt{bin: bin, host: host}, nil
	case BackendBwrap:
		bin, err := requireBinary(host, "bwrap", backend)
		if err != nil {
			return nil, err
		}
		if cfg.Network == NetworkIsolated {
			if _, err := requireBinary(host, "pasta", backend); err != nil {
				return nil, err
			}
		}
		return bwrap{bin: bin, host: host}, nil
	case BackendCommand:
		return newCommand(cfg.Command, host)
	default:
		return nil, errs.Configf("[worker.sandbox] backend %q is not one of none, auto, "+
			"sandbox-exec, bwrap, command", cfg.Backend)
	}
}

// ValidateHost checks, without running anything, that cfg can be provided on
// host: the backend and its binary (Select), the network posture, an upstream
// proxy for "proxy-only" that is valid and does not target the local
// lotan-server, allow_host_ports invariants, and the allow_credential_paths
// invariants. Backend "none" is always valid.
func ValidateHost(cfg config.Sandbox, serverAddr, serverTokenFile string, adminTokenFiles []string, homeDir string, host Host) error {
	host = host.withDefaults()
	w, err := Select(cfg, host)
	if err != nil || w == nil {
		return err
	}
	if err := requireNetwork(cfg.Network); err != nil {
		return err
	}
	if len(cfg.AllowHostPorts) > 0 {
		if err := validateHostPorts(cfg.AllowHostPorts, serverAddr); err != nil {
			return err
		}
	}
	if cfg.Network == NetworkIsolated {
		switch w.Name() {
		case BackendSandboxExec:
			return seatbeltIsolatedErr()
		case BackendBwrap:
			if _, err := requireBinary(host, "pasta", BackendBwrap); err != nil {
				return err
			}
		}
	}
	// The command backend owns its network posture; there is no relay to feed.
	if cfg.Network == NetworkProxyOnly && w.Name() != BackendCommand {
		if _, err := ResolveUpstreamProxy(cfg.Proxy, serverAddr, host.LookupEnv); err != nil {
			return err
		}
	}
	if len(cfg.AllowCredentialPaths) > 0 {
		if homeDir == "" {
			return errs.Configf("[worker.sandbox] allow_credential_paths needs the home directory, which is unknown")
		}
		if _, err := validateCredentialOptIns(cfg.AllowCredentialPaths, homeDir, serverTokenPaths(homeDir, serverTokenFile, adminTokenFiles)); err != nil {
			return err
		}
	}
	return nil
}

func requireBinary(host Host, name, backend string) (string, error) {
	path, err := host.LookPath(name)
	if err != nil || path == "" {
		return "", errs.Configf("[worker.sandbox] backend %q needs %s, which is not on PATH; "+
			"refusing to run the agent unsandboxed", backend, name)
	}
	return path, nil
}

// privateAppDirNames are the private app roots under HomeDir, denied by
// default: today's ~/.shachar and the post-rebrand ~/.lotan.
var privateAppDirNames = []string{".shachar", ".lotan"}

// sensitiveHome lists the credential locations, relative to HomeDir, that a
// sandboxed agent can neither read nor write.
var sensitiveHome = []string{
	// Cloud and infrastructure credentials.
	".ssh", ".aws", ".gnupg", ".kube", ".vault-token", ".netrc", ".config/gcloud", ".azure",
	// Forge, VCS, package and container credentials.
	".config/gh", ".config/hub", ".git-credentials", ".docker/config.json", ".npmrc", ".pypirc",
	".cargo/credentials.toml", ".cargo/credentials", ".gem/credentials",
	// Telemetry credentials.
	".config/shachar/otlp.env", ".config/lotan/otlp.env",
	// Shell and REPL histories.
	".bash_history", ".zsh_history", ".local/share/fish/fish_history", ".history", ".sh_history",
	".python_history", ".node_repl_history", ".psql_history",
	// Third-party agent auth. (~/.gemini is masked for every non-agy harness
	// in sensitivePaths; Harness == "agy" confines it via agy.go.)
	".config/opencode", ".config/anthropic", ".config/openai", ".cursor", ".codeium",
	".config/github-copilot",
}

// harnessAuth is each supported harness's own auth, relative to HomeDir. A
// worker masks every harness's entries except its own.
var harnessAuth = map[string][]string{
	"pi":     {".pi/agent/auth.json"},
	"claude": {".claude", ".claude.json"},
	"codex":  {".codex"},
}

// sensitivePaths is every absolute location masked for spec.
func sensitivePaths(spec Spec) []string {
	var out []string
	for _, rel := range sensitiveHome {
		out = append(out, filepath.Join(spec.HomeDir, rel))
	}
	if !isAgyHarness(spec.Harness) {
		out = append(out, filepath.Join(spec.HomeDir, geminiRootRel))
	}
	for _, name := range []string{"claude", "codex", "pi"} {
		if name == spec.Harness {
			continue
		}
		if name == "pi" && isAgyHarness(spec.Harness) {
			out = append(out, filepath.Join(spec.HomeDir, piRootRel))
			continue
		}
		for _, rel := range harnessAuth[name] {
			out = append(out, filepath.Join(spec.HomeDir, rel))
		}
	}
	if filepath.IsAbs(spec.XDGConfigHome) {
		for _, app := range []string{"shachar", "lotan"} {
			out = append(out, filepath.Join(spec.XDGConfigHome, app, "otlp.env"))
		}
	}
	return dedupeClean(out)
}

// privateRoots are the lexical private app roots under home.
func privateRoots(home string) []string {
	out := make([]string, 0, len(privateAppDirNames))
	for _, name := range privateAppDirNames {
		out = append(out, filepath.Join(home, name))
	}
	return out
}

// serverTokenPaths are the token files nothing may unmask: both private
// roots' server.token, the configured [server] token_file and the hub admin
// token files, the supervisor token files.
func serverTokenPaths(home, tokenFile string, adminTokenFiles []string) []string {
	out := make([]string, 0, 3+len(adminTokenFiles))
	for _, root := range privateRoots(home) {
		out = append(out, filepath.Join(root, "server.token"))
	}
	if tokenFile == "" {
		tokenFile = config.DefaultServerTokenFile()
	}
	for _, f := range append([]string{tokenFile}, adminTokenFiles...) {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		if p, ok := expandHome(f, home); ok && filepath.IsAbs(p) {
			out = append(out, p)
		}
	}
	return dedupeClean(out)
}

// specTokenPaths are spec's server token paths (see serverTokenPaths).
func specTokenPaths(spec Spec) []string {
	hub := append(slices.Clone(spec.ServerAdminTokenFiles), spec.ServerSupervisorTokenFiles...)
	return serverTokenPaths(spec.HomeDir, spec.ServerTokenFile, hub)
}

// ResolveSafeCargoTargetDir validates and resolves a candidate CARGO_TARGET_DIR
// value for automatic read-write sandbox binding. A path is safe only when
// spec.HomeDir is known, raw is control-free and has no ".." segments, expands
// ("~/...") to a clean absolute path, is neither "/" nor HomeDir (nor an
// ancestor of HomeDir), and neither sits inside nor encloses the private app
// roots (~/.lotan, ~/.shachar), sensitivePaths(spec), or specTokenPaths(spec)
// — lexically or through symlinks.
func ResolveSafeCargoTargetDir(raw string, spec Spec) (string, bool) {
	if raw == "" || hasControl(raw) || strings.TrimSpace(raw) == "" || hasParentSegment(raw) {
		return "", false
	}
	if spec.HomeDir == "" || !filepath.IsAbs(spec.HomeDir) {
		return "", false
	}
	p, ok := expandHome(raw, spec.HomeDir)
	if !ok || !filepath.IsAbs(p) {
		return "", false
	}
	p = filepath.Clean(p)
	candidates := withResolved([]string{p})
	homes := withResolved([]string{spec.HomeDir})
	forbidden := make([]string, 0, len(privateAppDirNames)+len(sensitiveHome)+4)
	forbidden = append(forbidden, withResolved(privateRoots(spec.HomeDir))...)
	forbidden = append(forbidden, withResolved(sensitivePaths(spec))...)
	forbidden = append(forbidden, withResolved([]string{filepath.Join(spec.HomeDir, geminiRootRel)})...)
	forbidden = append(forbidden, withResolved(specTokenPaths(spec))...)

	for _, v := range candidates {
		if v == string(filepath.Separator) {
			return "", false
		}
		for _, h := range homes {
			if within(h, v) {
				return "", false
			}
		}
		for _, f := range forbidden {
			if within(v, f) || within(f, v) {
				return "", false
			}
		}
	}
	return p, true
}

func hasParentSegment(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..")
}

// validateCredentialOptIns expands and checks allow_credential_paths: every
// entry must be absolute or "~/"-relative, control-free, not the home itself,
// and must neither name, enclose nor sit inside a server token file —
// lexically or through a symlink.
func validateCredentialOptIns(raw []string, homeDir string, tokenPaths []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	homes := withResolved([]string{homeDir})
	var tokens []string
	for _, t := range tokenPaths {
		tokens = append(tokens, withResolved([]string{t})...)
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		if strings.TrimSpace(entry) == "" || hasControl(entry) {
			return nil, errs.Configf("[worker.sandbox] allow_credential_paths has an empty or control-character entry")
		}
		if entry == "~" {
			return nil, errs.Configf("[worker.sandbox] allow_credential_paths entry %q exposes the whole home directory", entry)
		}
		p, ok := expandHome(entry, homeDir)
		if !ok || !filepath.IsAbs(p) {
			return nil, errs.Configf("[worker.sandbox] allow_credential_paths entry %q is not absolute or \"~/\"-relative", entry)
		}
		p = filepath.Clean(p)
		for _, v := range withResolved([]string{p}) {
			if slices.Contains(homes, v) {
				return nil, errs.Configf("[worker.sandbox] allow_credential_paths entry %q exposes the whole home directory", entry)
			}
			for _, t := range tokens {
				if within(v, t) || within(t, v) {
					return nil, errs.Configf("[worker.sandbox] allow_credential_paths entry %q would expose the lotan-server token; refusing", entry)
				}
			}
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// pathSet is the classified path set both confining backends build from.
type pathSet struct {
	// rw and ro are the writable and extra read-only paths, outside or inside
	// the private roots alike (the backends filter).
	rw, ro []string
	// privateRW and privateRO are the allowlist candidates for the private
	// app roots; usage and exe are matched as single files.
	privateRW, privateRO []string
	privateFiles         []string
	hubStateDir          string
	creds                []string
	git                  gitProtection
}

// buildPathSet validates and classifies spec's paths for a confining backend.
func buildPathSet(spec Spec, exe string) (pathSet, error) {
	var ps pathSet
	var err error
	if ps.creds, err = validateCredentialOptIns(spec.AllowCredentialPaths, spec.HomeDir, specTokenPaths(spec)); err != nil {
		return ps, err
	}
	extraRW, err := expandAll(spec.ExtraRW, spec.HomeDir)
	if err != nil {
		return ps, err
	}
	own := []string{spec.WorktreeDir, spec.GitCommonDir, spec.StateRunDir, spec.SchedulerRunDir}
	own = append(own, stealthRW(spec)...)
	if ps.rw, err = cleanAbs(append(slices.Clone(own), extraRW...)); err != nil {
		return ps, err
	}
	if ps.privateRW, err = cleanAbs(own); err != nil {
		return ps, err
	}
	if ps.ro, err = readonlyPaths(spec); err != nil {
		return ps, err
	}
	if ps.privateRO, err = cleanAbs(assetRO(spec)); err != nil {
		return ps, err
	}
	if spec.HubStateDir != "" {
		hs, err := cleanAbs([]string{spec.HubStateDir})
		if err != nil {
			return ps, err
		}
		ps.hubStateDir = hs[0]
	}
	ps.privateRO = slices.DeleteFunc(ps.privateRO, func(p string) bool { return !exists(p) })
	for _, root := range privateRoots(spec.HomeDir) {
		ps.privateFiles = append(ps.privateFiles, filepath.Join(root, "usage.json"))
	}
	if exe != "" && insideAny(canonical(exe), canonicalRoots(spec.HomeDir)) {
		ps.privateFiles = append(ps.privateFiles, exe)
	}
	if ps.git, err = resolveGitProtectedPaths(spec.WorktreeDir, spec.GitCommonDir); err != nil {
		return ps, err
	}
	return ps, nil
}

// userLayerAssetDirs are the user-global layer's asset directories a sandbox
// re-exposes read-only (Spec.UserLayerDir).
var userLayerAssetDirs = []string{"skills", "workflows", "personas", "scripts"}

// layerConfigName is a user layer's configuration file. Like every config.toml under the
// private root it is never re-exposed to a pane: it may hold [worker.env] secrets, webhook URLs
// or proxy userinfo, and the pane gets the one value it needs from it, the tracker identity,
// through LOTAN_TRACKER_IDENTITY.
const layerConfigName = "config.toml"

// assetRO is the read-only asset allowlist: the core and rendered roots, the
// entries of the repository's user layer other than its config.toml, and the
// user layer's asset directories. buildPathSet keeps only those that exist; a
// missing one has nothing to expose. The repository layer is listed entry by
// entry, not bound whole, so its config.toml stays inside the masked root: absent
// under bwrap (where a /dev/null mask would make the pane's config loader refuse
// a non-regular layer) and denied under Seatbelt. A symlinked entry is never
// exposed. An entry the host adds after
// the spawn is not exposed until the next one.
func assetRO(spec Spec) []string {
	out := []string{spec.AssetsRoot, spec.RenderedRoot}
	if spec.RepoLayerDir != "" {
		entries, _ := os.ReadDir(spec.RepoLayerDir)
		for _, e := range entries {
			// A symlinked entry would expose its target (the backends bind and
			// allow the resolved path), such as ~/.lotan/config.toml or another
			// repository's layer; user layers forbid symlinks, so it is skipped.
			if e.Name() != layerConfigName && e.Type()&fs.ModeSymlink == 0 {
				out = append(out, filepath.Join(spec.RepoLayerDir, e.Name()))
			}
		}
	}
	if spec.UserLayerDir != "" {
		for _, dir := range userLayerAssetDirs {
			out = append(out, filepath.Join(spec.UserLayerDir, dir))
		}
	}
	return out
}

// layerConfigPaths are the repository user layer's config.toml, denied
// explicitly by Seatbelt on top of assetRO never allowing it.
func layerConfigPaths(spec Spec) []string {
	if spec.RepoLayerDir == "" {
		return nil
	}
	return []string{filepath.Join(spec.RepoLayerDir, layerConfigName)}
}

// stealthRW is the externalized stealth tracker and OpenSpec roots: never
// when they sit inside the repository itself.
func stealthRW(spec Spec) []string {
	var out []string
	for _, p := range []string{spec.TrackerDir, spec.OpenSpecRoot} {
		if p == "" || (spec.RepoDir != "" && within(filepath.Clean(p), filepath.Clean(spec.RepoDir))) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func readonlyPaths(spec Spec) ([]string, error) {
	extra, err := expandAll(spec.ExtraRO, spec.HomeDir)
	if err != nil {
		return nil, err
	}
	return cleanAbs(extra)
}

// resolveExe is the canonical running executable, or "" when unknown.
func resolveExe(host Host) string {
	if host.Executable == nil {
		return ""
	}
	exe, err := host.Executable()
	if err != nil || exe == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return filepath.Clean(exe)
}

func expandHome(p, home string) (string, bool) {
	switch {
	case p == "~":
		return home, home != ""
	case strings.HasPrefix(p, "~/"):
		if home == "" {
			return "", false
		}
		return filepath.Join(home, p[2:]), true
	}
	return p, true
}

func expandAll(paths []string, home string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		e, ok := expandHome(p, home)
		if !ok {
			return nil, errs.Configf("[worker.sandbox] path %q needs a home directory, which is unknown", p)
		}
		out = append(out, e)
	}
	return out, nil
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// cleanAbs drops empty entries, cleans the rest and refuses a relative or
// control-character path (it could not be bound or quoted faithfully).
func cleanAbs(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		if hasControl(p) {
			return nil, errs.Configf("[worker.sandbox] path %q contains control characters", p)
		}
		if !filepath.IsAbs(p) {
			return nil, errs.Configf("[worker.sandbox] path %q is not absolute", p)
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func dedupeClean(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// within reports whether p is root or lies below it (lexically).
func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func insideAny(p string, roots []string) bool {
	for _, r := range roots {
		if within(p, r) {
			return true
		}
	}
	return false
}

// canonical resolves symlinks in p's existing prefix; p cleaned on failure.
func canonical(p string) string {
	if r, err := fspath.ResolvePrefix(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func canonicalRoots(home string) []string {
	roots := privateRoots(home)
	for i, r := range roots {
		roots[i] = canonical(r)
	}
	return roots
}

// withResolved returns each path with its symlink-resolved forms: the cleaned
// path, the resolution of its longest existing prefix (so a path that does not
// exist yet is still matched under a symlinked parent), its full resolution,
// and for a dangling symlink the target it would create. Seatbelt matches the
// real path, and /tmp and /var are symlinks on macOS.
func withResolved(paths []string) []string {
	out := make([]string, 0, len(paths)*2)
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		add(filepath.Clean(p))
		if r, err := fspath.ResolvePrefix(p); err == nil {
			add(r)
		} else if errors.Is(err, fspath.ErrDanglingSymlink) {
			if target, ok := danglingTarget(p); ok {
				add(target)
				if r, err := fspath.ResolvePrefix(target); err == nil {
					add(r)
				}
			}
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			add(r)
		}
	}
	return out
}

// danglingTarget is the absolute path a dangling symlink at p points to.
func danglingTarget(p string) (string, bool) {
	info, err := os.Lstat(p)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	target, err := os.Readlink(p)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(canonical(filepath.Dir(p)), target)
	}
	return filepath.Clean(target), true
}

func requireNetwork(network string) error {
	switch network {
	case "", NetworkFull, NetworkIsolated, NetworkNone, NetworkProxyOnly:
		return nil
	}
	return errs.Configf("[worker.sandbox] network %q is not one of full, isolated, none, proxy-only", network)
}

// once makes f idempotent.
func once(f func()) func() {
	var o sync.Once
	return func() { o.Do(f) }
}

func noop() {}

// failed is the WrapResult that accompanies an error.
func failed(err error) (WrapResult, error) {
	return WrapResult{Cleanup: noop}, err
}
