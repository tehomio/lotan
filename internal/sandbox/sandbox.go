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
// Every host dependency (GOOS, PATH lookup, the temp dir) is an injectable
// Host so tests cover profile and argv generation on any machine without the
// sandbox binaries.
package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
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
	NetworkNone      = "none"
	NetworkProxyOnly = "proxy-only"
)

// Spec is what one sandboxed run may touch. Writes are confined to
// WorktreeDir, GitCommonDir, StateRunDir, the temp dir and ExtraRW; reads stay
// broad except for the credential locations under HomeDir.
type Spec struct {
	// WorktreeDir is the run's worktree (the agent's working directory).
	WorktreeDir string
	// GitCommonDir is the Git common dir shared by every linked worktree; a
	// commit from the worktree writes objects and refs there. Empty when the
	// checkout is not a Git repository.
	GitCommonDir string
	// StateRunDir is the run's state directory (journal, usage file).
	StateRunDir string
	// RepoDir is the repository root, available to command templates as
	// {repo}. It is not writable by itself.
	RepoDir string
	// AssetsRoot and RenderedRoot are the stealth-mode asset locations. They
	// are readable like the rest of the filesystem and NOT writable; an agent
	// that must write there lists them in ExtraRW.
	AssetsRoot, RenderedRoot string
	// HomeDir is the user's home, whose credential directories are hidden.
	// Required by the sandbox-exec and bwrap backends: without it the
	// credential masking cannot be built, so they refuse rather than run
	// without it.
	HomeDir string
	// ExtraRO and ExtraRW are the operator's extra paths. A leading "~/" is
	// expanded against HomeDir.
	ExtraRO, ExtraRW []string
	// Network is "full", "none" or "proxy-only".
	Network string
}

// Wrapper turns an agent argv into the argv that runs it sandboxed.
type Wrapper interface {
	// Name is the backend name journalled in worker.sandbox.
	Name() string
	// Wrap returns the sandboxed argv and a cleanup the caller MUST run once
	// the process has exited (it removes any temp profile). cleanup is never
	// nil when err is nil.
	Wrap(argv []string, spec Spec) (wrapped []string, cleanup func(), err error)
}

// Host is the injectable view of the machine Select decides against.
type Host struct {
	// GOOS is the operating system "auto" chooses a backend for.
	GOOS string
	// LookPath resolves a binary like exec.LookPath: an error means absent.
	LookPath func(file string) (string, error)
	// TempDir is the host temp dir (TMPDIR): writable inside the sandbox and
	// where the Seatbelt profile is written.
	TempDir string
}

// DefaultHost is the production Host.
func DefaultHost() Host {
	return Host{GOOS: runtime.GOOS, LookPath: exec.LookPath, TempDir: os.TempDir()}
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
		return seatbelt{bin: bin, tempDir: host.TempDir}, nil
	case BackendBwrap:
		bin, err := requireBinary(host, "bwrap", backend)
		if err != nil {
			return nil, err
		}
		return bwrap{bin: bin}, nil
	case BackendCommand:
		return newCommand(cfg.Command, host)
	default:
		return nil, errs.Configf("[worker.sandbox] backend %q is not one of none, auto, "+
			"sandbox-exec, bwrap, command", cfg.Backend)
	}
}

func requireBinary(host Host, name, backend string) (string, error) {
	path, err := host.LookPath(name)
	if err != nil || path == "" {
		return "", errs.Configf("[worker.sandbox] backend %q needs %s, which is not on PATH; "+
			"refusing to run the agent unsandboxed", backend, name)
	}
	return path, nil
}

// sensitiveHome lists the credential locations, relative to HomeDir, that a
// sandboxed agent cannot read.
var sensitiveHome = []string{
	".ssh", ".aws", ".gnupg", ".kube", ".vault-token", ".netrc", ".config/gcloud",
}

// writablePaths is every directory the agent may write: the spec's own three
// plus ExtraRW, with empties dropped and "~/" expanded. The temp dir is the
// backend's business.
func writablePaths(spec Spec) ([]string, error) {
	paths := []string{spec.WorktreeDir, spec.GitCommonDir, spec.StateRunDir}
	extra, err := expandAll(spec.ExtraRW, spec.HomeDir)
	if err != nil {
		return nil, err
	}
	return cleanAbs(append(paths, extra...))
}

func readonlyPaths(spec Spec) ([]string, error) {
	extra, err := expandAll(spec.ExtraRO, spec.HomeDir)
	if err != nil {
		return nil, err
	}
	return cleanAbs(extra)
}

func expandAll(paths []string, home string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		switch {
		case p == "~":
			p = home
		case strings.HasPrefix(p, "~/"):
			if home == "" {
				return nil, errs.Configf("[worker.sandbox] path %q needs a home directory, which is unknown", p)
			}
			p = filepath.Join(home, p[2:])
		}
		out = append(out, p)
	}
	return out, nil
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
		if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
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

func requireNetwork(network string) error {
	switch network {
	case "", NetworkFull, NetworkNone, NetworkProxyOnly:
		return nil
	}
	return errs.Configf("[worker.sandbox] network %q is not one of full, none, proxy-only", network)
}

func noop() {}
