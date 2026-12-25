// Package service installs and drives the native per-repository OS service that keeps a drain
// conductor (`lotan --repo <key> serve`) running: a `systemd --user` template unit on Linux and a
// LaunchAgent on macOS.
//
// Every process invocation goes through an injectable process.Runner and the host is described by
// injectable GOOS, Home and UID values, so both back ends are exercised on any host without
// touching the real service manager.
//
// KillMode=process (systemd) and AbandonProcessGroup=true (launchd) are load-bearing: stopping or
// restarting the unit signals only the conductor and never the worker panes it spawned.
package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/process"
)

// Runtime names reported in the JSON contract (`runtime`) for the service back ends.
const (
	RuntimeSystemdUser = "systemd-user"
	RuntimeLaunchd     = "launchd"
)

const (
	repoDirName    = "repos"
	stateDirName   = "state"
	serviceEnvName = "service.env"
	logName        = "drain.log"
)

var (
	// ErrUnsupported reports a GOOS with no native service back end.
	ErrUnsupported = errors.New("service: no native service manager on this OS")
	// ErrUnavailable reports a supported OS whose per-user service manager does not answer.
	ErrUnavailable = errors.New("service: the per-user service manager is not available")
	// ErrInvalidUnit reports a Unit that cannot be rendered safely.
	ErrInvalidUnit = errors.New("service: invalid unit")
	// ErrNotInstalled reports a refresh of a repository whose unit was never installed.
	ErrNotInstalled = errors.New("service: no unit installed for the repository")
)

var (
	keyPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Manager drives the OS service manager of one host. The zero value is not usable; build one with
// NewManager or fill every field.
type Manager struct {
	// Runner executes systemctl and launchctl.
	Runner process.Runner
	// GOOS selects the back end ("linux" or "darwin").
	GOOS string
	// Home is the canonical user home; unit files and the private repo directories live under it.
	Home string
	// UID is the numeric user id for the launchd gui/<uid> domain.
	UID int
}

// NewManager returns a Manager for the running host and user.
func NewManager(home string) Manager {
	return Manager{Runner: process.Default, GOOS: runtime.GOOS, Home: home, UID: os.Getuid()}
}

// Unit describes one repository's service.
type Unit struct {
	// Key is the 64-hex repo key; it names the instance (lotan-drain@<key>.service) and the label.
	Key string
	// Root is the canonical repository root (launchd embeds it; systemd resolves the key itself).
	Root string
	// Executable is the absolute path of the lotan binary the service runs.
	Executable string
	// Env is the environment captured for the service (PATH, optional multiplexer variables).
	Env map[string]string
}

// InstallOptions tunes Install.
type InstallOptions struct {
	// NoStart writes and registers the unit without starting it now.
	NoStart bool
}

// Status is the state of one repository's unit.
type Status struct {
	// Runtime is RuntimeSystemdUser or RuntimeLaunchd.
	Runtime string
	// Available reports that the per-user service manager answers.
	Available bool
	// Installed reports that the repository's unit files exist.
	Installed bool
	// Enabled reports that the manager will start the unit on its own (systemd enabled; launchd
	// plist present).
	Enabled bool
	// Active reports that the unit is currently running.
	Active bool
	// UnitPath is the unit file (template unit for systemd, the plist for launchd).
	UnitPath string
}

// CaptureEnv returns the environment an installed service needs from getenv: PATH, plus the
// multiplexer variables when set. Control characters are scrubbed from every value.
func CaptureEnv(getenv func(string) string) map[string]string {
	env := map[string]string{}
	for _, name := range []string{"PATH", "HC_TERMINAL_SOCKET", herdrcore.EnvSpace, "TMUX", "ZELLIJ_SESSION_NAME"} {
		if v := scrub(getenv(name)); v != "" {
			env[name] = v
		}
	}
	return env
}

// Runtime is the back end name for m.GOOS, "" when the OS has none.
func (m Manager) Runtime() string {
	switch m.GOOS {
	case "linux":
		return RuntimeSystemdUser
	case "darwin":
		return RuntimeLaunchd
	}
	return ""
}

// IsAvailable reports whether the per-user service manager answers: `systemctl --user
// show-environment` on Linux, `launchctl print gui/<uid>` on macOS.
func (m Manager) IsAvailable() bool {
	var argv []string
	switch m.GOOS {
	case "linux":
		argv = []string{"systemctl", "--user", "show-environment"}
	case "darwin":
		argv = []string{"launchctl", "print", m.domain()}
	default:
		return false
	}
	res, err := m.run(argv...)
	return err == nil && res.ReturnCode == 0
}

// IsInstalled reports whether key's unit files exist. It needs no running manager.
func (m Manager) IsInstalled(key string) bool {
	if !keyPattern.MatchString(key) {
		return false
	}
	switch m.GOOS {
	case "linux":
		return fileExists(m.systemdTemplatePath()) && fileExists(m.envPath(key))
	case "darwin":
		return fileExists(m.plistPath(key))
	}
	return false
}

// Install writes key's unit files and registers them with the manager, starting the service unless
// opts.NoStart.
func (m Manager) Install(u Unit, opts InstallOptions) error {
	if err := m.validate(u); err != nil {
		return err
	}
	switch m.GOOS {
	case "linux":
		return m.installSystemd(u, opts)
	case "darwin":
		return m.installLaunchd(u, opts)
	}
	return fmt.Errorf("%w: %q", ErrUnsupported, m.GOOS)
}

// Refresh re-renders key's installed unit from u without altering its enablement and without
// stopping, restarting or signalling the running service or the worker panes it spawned: on Linux
// it atomically rewrites service.env (0600) and, only when the executable changed, the shared
// template unit followed by a daemon-reload; on macOS it atomically rewrites the LaunchAgent
// plist (EnvironmentVariables and ProgramArguments, AbandonProcessGroup kept). A running service
// picks the new environment up at its next start. It returns ErrNotInstalled when no unit exists.
func (m Manager) Refresh(u Unit) error {
	if err := m.validate(u); err != nil {
		return err
	}
	if m.GOOS != "linux" && m.GOOS != "darwin" {
		return fmt.Errorf("%w: %q", ErrUnsupported, m.GOOS)
	}
	if !m.IsInstalled(u.Key) {
		return fmt.Errorf("%w: %s", ErrNotInstalled, u.Key)
	}
	switch m.GOOS {
	case "linux":
		return m.refreshSystemd(u)
	case "darwin":
		return m.refreshLaunchd(u)
	}
	return fmt.Errorf("%w: %q", ErrUnsupported, m.GOOS)
}

// Uninstall stops and unregisters key's service and removes its unit files. It succeeds when the
// service was never installed or the manager is not running.
func (m Manager) Uninstall(key string) error {
	if !keyPattern.MatchString(key) {
		return fmt.Errorf("%w: repo key %q is not 64 lowercase hex digits", ErrInvalidUnit, key)
	}
	switch m.GOOS {
	case "linux":
		return m.uninstallSystemd(key)
	case "darwin":
		return m.uninstallLaunchd(key)
	}
	return fmt.Errorf("%w: %q", ErrUnsupported, m.GOOS)
}

// Start starts key's installed service.
func (m Manager) Start(key string) error { return m.control("start", key) }

// Stop stops key's installed service without touching the workers it spawned.
func (m Manager) Stop(key string) error { return m.control("stop", key) }

// Restart restarts key's installed service.
func (m Manager) Restart(key string) error { return m.control("restart", key) }

// Status reports key's unit state. It never errors on a missing unit or an unreachable manager:
// those are Installed/Available false.
func (m Manager) Status(key string) Status {
	st := Status{Runtime: m.Runtime()}
	if !keyPattern.MatchString(key) {
		return st
	}
	st.Available = m.IsAvailable()
	st.Installed = m.IsInstalled(key)
	switch m.GOOS {
	case "linux":
		st.UnitPath = m.systemdTemplatePath()
		if st.Available {
			st.Enabled, st.Active = m.systemdState(key)
		}
	case "darwin":
		st.UnitPath = m.plistPath(key)
		st.Enabled = st.Installed
		if st.Available {
			st.Active = m.launchdRunning(key)
		}
	}
	return st
}

func (m Manager) control(verb, key string) error {
	if !keyPattern.MatchString(key) {
		return fmt.Errorf("%w: repo key %q is not 64 lowercase hex digits", ErrInvalidUnit, key)
	}
	if !m.IsInstalled(key) {
		return fmt.Errorf("service: no unit installed for repository %s", key)
	}
	switch m.GOOS {
	case "linux":
		_, err := m.run("systemctl", "--user", verb, m.systemdInstance(key))
		return err
	case "darwin":
		return m.controlLaunchd(verb, key)
	}
	return fmt.Errorf("%w: %q", ErrUnsupported, m.GOOS)
}

func (m Manager) validate(u Unit) error {
	if !keyPattern.MatchString(u.Key) {
		return fmt.Errorf("%w: repo key %q is not 64 lowercase hex digits", ErrInvalidUnit, u.Key)
	}
	if !filepath.IsAbs(u.Executable) || hasControl(u.Executable) {
		return fmt.Errorf("%w: executable %q must be an absolute path without control characters", ErrInvalidUnit, u.Executable)
	}
	if m.GOOS == "darwin" && (!filepath.IsAbs(u.Root) || hasControl(u.Root)) {
		return fmt.Errorf("%w: repository root %q must be an absolute path without control characters", ErrInvalidUnit, u.Root)
	}
	if m.Home == "" || !filepath.IsAbs(m.Home) {
		return fmt.Errorf("%w: home %q must be absolute", ErrInvalidUnit, m.Home)
	}
	for k, v := range u.Env {
		if !envKeyPattern.MatchString(k) || hasControl(v) {
			return fmt.Errorf("%w: environment entry %q is not a plain NAME=value without control characters", ErrInvalidUnit, k)
		}
	}
	return nil
}

func (m Manager) run(argv ...string) (process.CommandResult, error) {
	return m.Runner.Run(argv, process.Options{NoCheck: true})
}

// runChecked is run, but a non-zero exit is an error carrying the command's output.
func (m Manager) runChecked(argv ...string) error {
	_, err := m.Runner.Run(argv, process.Options{})
	return err
}

func (m Manager) domain() string { return fmt.Sprintf("gui/%d", m.UID) }

func (m Manager) repoDir(key string) string {
	return filepath.Join(fspath.PrivateRootUnder(m.Home), repoDirName, key)
}

func (m Manager) envPath(key string) string { return filepath.Join(m.repoDir(key), serviceEnvName) }

func (m Manager) stateDir(key string) string { return filepath.Join(m.repoDir(key), stateDirName) }

func (m Manager) logPath(key string) string { return filepath.Join(m.stateDir(key), logName) }

// writeEnvFile writes key's service.env (0600) with the captured environment, sorted by name.
func (m Manager) writeEnvFile(key string, env map[string]string) error {
	dir, err := fspath.OpenPrivateDir(m.repoDir(key), true)
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	defer func() { _ = dir.Close() }()
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, k := range names {
		v := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(env[k])
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, v)
	}
	opts := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), serviceEnvName, []byte(b.String()), opts); err != nil {
		return fmt.Errorf("service: write %s: %w", m.envPath(key), err)
	}
	return nil
}

// ensureStateDir creates the private state directory the unit's log is appended in; neither
// systemd nor launchd creates missing parents of a log path.
func (m Manager) ensureStateDir(key string) error {
	if err := fspath.EnsurePrivateDir(m.stateDir(key)); err != nil {
		return fmt.Errorf("service: %w", err)
	}
	return nil
}

// writeFile atomically replaces path (creating its directory 0755) with data at perm.
func writeFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("service: create %s: %w", filepath.Dir(path), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return fmt.Errorf("service: write %s: %w", path, err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(name, perm)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("service: write %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("service: write %s: %w", path, err)
	}
	return nil
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("service: remove %s: %w", path, err)
	}
	return nil
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func scrub(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
