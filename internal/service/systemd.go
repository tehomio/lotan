package service

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
)

const systemdTemplateName = "lotan-drain@.service"

func (m Manager) systemdTemplatePath() string {
	return filepath.Join(m.Home, ".config", "systemd", "user", systemdTemplateName)
}

func (m Manager) systemdInstance(key string) string { return "lotan-drain@" + key + ".service" }

// renderSystemdTemplate is the template unit shared by every repository; %i is the repo key, which
// `lotan --repo` resolves as an exact key.
func renderSystemdTemplate(executable string) string {
	return `[Unit]
Description=Lotan drain conductor (%i)
After=network-online.target

[Service]
Type=simple
EnvironmentFile=-%h/.lotan/repos/%i/service.env
ExecStart=` + systemdQuote(executable) + ` --repo %i serve
Restart=on-failure
RestartSec=5
KillMode=process
StandardOutput=append:%h/.lotan/repos/%i/state/drain.log
StandardError=append:%h/.lotan/repos/%i/state/drain.log

[Install]
WantedBy=default.target
`
}

// systemdQuote makes path one ExecStart word: systemd expands % specifiers and $ variables and splits on spaces.
func systemdQuote(path string) string {
	path = strings.ReplaceAll(path, "%", "%%")
	path = strings.ReplaceAll(path, "$", "$$")
	if !strings.ContainsAny(path, " \t\"'\\") {
		return path
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}

func (m Manager) installSystemd(u Unit, opts InstallOptions) error {
	if err := m.ensureStateDir(u.Key); err != nil {
		return err
	}
	if err := m.writeEnvFile(u.Key, u.Env); err != nil {
		return err
	}
	if err := writeFile(m.systemdTemplatePath(), []byte(renderSystemdTemplate(u.Executable)), 0o644); err != nil {
		return err
	}
	if err := m.runChecked("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	enable := []string{"systemctl", "--user", "enable"}
	if !opts.NoStart {
		enable = append(enable, "--now")
	}
	return m.runChecked(append(enable, m.systemdInstance(u.Key))...)
}

// refreshSystemd rewrites service.env and, when the executable the shared template runs changed,
// the template; the enable state and the running instance are never touched.
func (m Manager) refreshSystemd(u Unit) error {
	if err := m.writeEnvFile(u.Key, u.Env); err != nil {
		return err
	}
	want := []byte(renderSystemdTemplate(u.Executable))
	if cur, err := os.ReadFile(m.systemdTemplatePath()); err == nil && bytes.Equal(cur, want) {
		return nil
	}
	if err := writeFile(m.systemdTemplatePath(), want, 0o644); err != nil {
		return err
	}
	return m.runChecked("systemctl", "--user", "daemon-reload")
}

func (m Manager) uninstallSystemd(key string) error {
	// A manager that is down or a unit that was never enabled must not block cleanup.
	_, _ = m.run("systemctl", "--user", "disable", "--now", m.systemdInstance(key))
	if err := removeIfPresent(m.envPath(key)); err != nil {
		return err
	}
	remaining, err := filepath.Glob(filepath.Join(fspath.PrivateRootUnder(m.Home), repoDirName, "*", serviceEnvName))
	if err != nil {
		return fmt.Errorf("service: list installed instances: %w", err)
	}
	if len(remaining) > 0 {
		return nil
	}
	if err := removeIfPresent(m.systemdTemplatePath()); err != nil {
		return err
	}
	_, _ = m.run("systemctl", "--user", "daemon-reload")
	return nil
}

// systemdState reads is-enabled and is-active for key's instance.
func (m Manager) systemdState(key string) (enabled, active bool) {
	unit := m.systemdInstance(key)
	if res, err := m.run("systemctl", "--user", "is-enabled", unit); err == nil && res.ReturnCode == 0 {
		enabled = true
	}
	if res, err := m.run("systemctl", "--user", "is-active", unit); err == nil && res.ReturnCode == 0 &&
		strings.TrimSpace(res.Stdout) == "active" {
		active = true
	}
	return enabled, active
}
