package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainctl"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/service"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/zellij"
)

// `lotan service`: the native per-repository OS service (internal/service)
// that keeps a drain daemon running across logins and reboots: a systemd
// --user template instance on Linux, a LaunchAgent on macOS. Once a unit is
// installed, `drain start|stop|restart` delegate to it.

const (
	serviceSubcommand = "service"

	// serviceStatusSchema versions every `service --json` document.
	serviceStatusSchema = "lotan.service.status/v1"
)

// serviceExecutable resolves the lotan binary an installed unit runs. A
// package variable so tests pin a stable path.
var serviceExecutable = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// serviceStatusDocument is lotan.service.status/v1.
type serviceStatusDocument struct {
	Schema    string                `json:"schema"`
	Runtime   string                `json:"runtime"`
	Available bool                  `json:"available"`
	Units     []serviceUnitDocument `json:"units"`
	Warnings  []string              `json:"warnings"`
}

// serviceUnitDocument is one repository's unit state.
type serviceUnitDocument struct {
	RepoKey   string `json:"repo_key"`
	RepoRoot  string `json:"repo_root"`
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	Active    bool   `json:"active"`
	UnitPath  string `json:"unit_path"`
	Error     string `json:"error,omitempty"`
}

func newServiceUnitDocument(mgr service.Manager, key, root string) serviceUnitDocument {
	st := mgr.Status(key)
	return serviceUnitDocument{
		RepoKey: key, RepoRoot: root, Installed: st.Installed, Enabled: st.Enabled, Active: st.Active, UnitPath: st.UnitPath,
	}
}

// runServiceSubcommand dispatches `lotan service <verb>`.
func runServiceSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		serviceUsage(stderr)
		return exitUsage
	}
	verb, rest := argv[0], argv[1:]
	switch verb {
	case "-h", "--help":
		serviceUsage(stdout)
		return exitOK
	case "install", "uninstall":
		return runServiceChange(verb, rest, opts, stdout, stderr)
	case "status":
		return runServiceStatus(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: unknown service verb %q\n", config.Program, verb)
	serviceUsage(stderr)
	return exitUsage
}

// runServiceChange is `service install|uninstall [<targets...> | --all]`.
func runServiceChange(verb string, argv []string, opts options, stdout, stderr io.Writer) int {
	var all, noStart bool
	asJSON := opts.json
	fs := newSubcommandFlags(serviceSubcommand + " " + verb)
	fs.BoolVar(&all, "all", false, "every registered repository the verb applies to")
	if verb == "install" {
		fs.BoolVar(&noStart, "no-start", false, "install and enable without starting now")
	}
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, serviceUsage, stdout, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), all); msg != "" {
		return refuseUsage(stderr, msg, serviceUsage)
	}
	if verb == "install" {
		if msg := daemonForwardConflict(opts); msg != "" {
			return refuseUsage(stderr, strings.Replace(msg, "drain daemon", "service", 1), serviceUsage)
		}
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	mgr := newServiceManager(home)
	if mgr.Runtime() == "" {
		return admissionError(stderr, fmt.Errorf("%w (GOOS %s)", service.ErrUnsupported, mgr.GOOS))
	}
	sel := allBoot
	if verb == "uninstall" {
		sel = allInstalled
	}
	targets, warnings, err := selectDaemonTargets(opts, fs.Args(), all, sel, mgr, verb == "install")
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := serviceStatusDocument{Schema: serviceStatusSchema, Runtime: mgr.Runtime(), Units: []serviceUnitDocument{}}
	failed := false
	if verb == "install" && len(targets) > 0 && !mgr.IsAvailable() {
		return admissionError(stderr, fmt.Errorf("%w: %s", service.ErrUnavailable, mgr.Runtime()))
	}
	for _, t := range targets {
		var err error
		if verb == "install" {
			err = installService(mgr, t, noStart)
		} else {
			err = mgr.Uninstall(t.Key)
		}
		unit := newServiceUnitDocument(mgr, t.Key, t.Root)
		if err != nil {
			unit.Error, failed = err.Error(), true
		}
		doc.Units = append(doc.Units, unit)
	}
	doc.Available = mgr.IsAvailable()
	doc.Warnings = nonNilStrings(warnings)
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(serviceStatusText(doc)), asJSON)
	if failed {
		return exitDaemonFailed
	}
	return exitOK
}

// installService registers t (the unit resolves the repository by its key)
// and installs its unit running this binary with the captured environment.
func installService(mgr service.Manager, t drainctl.Target, noStart bool) error {
	layout, err := config.ResolveLayout(t.Root)
	if err != nil {
		return err
	}
	if layout.GitCommonDir == "" {
		return fmt.Errorf("%s is not a Git repository: only a registered Git repository can run as a service", t.Root)
	}
	if _, err := repos.Touch(layout, time.Now()); err != nil {
		return err
	}
	exe, err := serviceExecutable()
	if err != nil {
		return fmt.Errorf("resolve the lotan executable: %w", err)
	}
	env := service.CaptureEnv(os.Getenv)
	if env[herdrcore.EnvSpace] == "" {
		if space := herdrcore.CurrentSpace(herdrCoreRunner, zellij.EnvironMap()); space != "" {
			env[herdrcore.EnvSpace] = space
		}
	}
	return mgr.Install(service.Unit{Key: t.Key, Root: t.Root, Executable: exe, Env: env}, service.InstallOptions{NoStart: noStart})
}

// runServiceStatus is `service status [--json]`: every registered
// repository's unit. It never writes.
func runServiceStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(serviceSubcommand + " status")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, serviceUsage, stdout, stderr); !ok {
		return code
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	mgr := newServiceManager(home)
	entries, err := repos.List(home)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := serviceStatusDocument{
		Schema: serviceStatusSchema, Runtime: mgr.Runtime(), Available: mgr.IsAvailable(),
		Units: []serviceUnitDocument{}, Warnings: []string{},
	}
	for _, e := range entries {
		doc.Units = append(doc.Units, newServiceUnitDocument(mgr, e.Key, e.Root))
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(serviceStatusText(doc)), asJSON)
	return exitOK
}

func serviceStatusText(doc serviceStatusDocument) string {
	var b strings.Builder
	runtime := doc.Runtime
	if runtime == "" {
		runtime = "none"
	}
	availability := "available"
	if !doc.Available {
		availability = "not available"
	}
	fmt.Fprintf(&b, "service manager: %s (%s)\n", runtime, availability)
	for _, w := range doc.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for _, u := range doc.Units {
		state := "not installed"
		if u.Installed {
			state = "installed"
			if u.Enabled {
				state += ", enabled"
			}
			if u.Active {
				state += ", active"
			}
		}
		fmt.Fprintf(&b, "%s: %s", u.RepoRoot, state)
		if u.Error != "" {
			fmt.Fprintf(&b, "; error: %s", u.Error)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func serviceUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` service [-h] {install,uninstall,status} ...

Native per-repository OS services keeping the drain daemon running (systemd
--user on Linux, a LaunchAgent on macOS). Stopping or restarting a unit never
kills the worker panes it spawned. Once installed, drain start|stop|restart
delegate to the service manager.

commands:
  install [TARGET ...| --all] [--no-start] [--json]
                install, enable and (unless --no-start) start the unit;
                --all covers repositories with an active drain or autostart
  uninstall [TARGET ...| --all] [--json]
                stop, disable and remove the unit
  status [--json]
                the service manager and every registered repository's unit
`); err != nil {
		return
	}
}
