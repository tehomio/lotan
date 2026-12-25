package service

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

const launchdLabelPrefix = "io.tehom.lotan.drain."

func launchdLabel(key string) string { return launchdLabelPrefix + key }

func (m Manager) plistPath(key string) string {
	return filepath.Join(m.Home, "Library", "LaunchAgents", launchdLabel(key)+".plist")
}

func (m Manager) launchdTarget(key string) string { return m.domain() + "/" + launchdLabel(key) }

// renderPlist is the per-repo LaunchAgent. AbandonProcessGroup is the macOS counterpart of
// KillMode=process: stopping the agent must not kill the worker panes the conductor spawned.
func renderPlist(u Unit, logPath string) string {
	var b bytes.Buffer
	str := func(indent, s string) {
		b.WriteString(indent + "<string>")
		_ = xml.EscapeText(&b, []byte(s))
		b.WriteString("</string>\n")
	}
	key := func(indent, s string) {
		b.WriteString(indent + "<key>")
		_ = xml.EscapeText(&b, []byte(s))
		b.WriteString("</key>\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key("\t", "Label")
	str("\t", launchdLabel(u.Key))
	key("\t", "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, a := range []string{u.Executable, "--repo", u.Root, "serve"} {
		str("\t\t", a)
	}
	b.WriteString("\t</array>\n")
	key("\t", "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	names := make([]string, 0, len(u.Env))
	for k := range u.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		key("\t\t", k)
		str("\t\t", u.Env[k])
	}
	b.WriteString("\t</dict>\n")
	key("\t", "KeepAlive")
	b.WriteString("\t<dict>\n")
	key("\t\t", "SuccessfulExit")
	b.WriteString("\t\t<false/>\n\t</dict>\n")
	key("\t", "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("\t", "AbandonProcessGroup")
	b.WriteString("\t<true/>\n")
	key("\t", "StandardOutPath")
	str("\t", logPath)
	key("\t", "StandardErrorPath")
	str("\t", logPath)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func (m Manager) installLaunchd(u Unit, opts InstallOptions) error {
	if err := m.ensureStateDir(u.Key); err != nil {
		return err
	}
	if err := writeFile(m.plistPath(u.Key), []byte(renderPlist(u, m.logPath(u.Key))), 0o644); err != nil {
		return err
	}
	if opts.NoStart {
		return nil
	}
	// A loaded agent would make bootstrap fail; reload it so a changed plist takes effect.
	_, _ = m.run("launchctl", "bootout", m.launchdTarget(u.Key))
	return m.runChecked("launchctl", "bootstrap", m.domain(), m.plistPath(u.Key))
}

// refreshLaunchd rewrites the plist only; the loaded agent is neither booted out nor kicked, so the
// worker panes survive and the new environment applies at the next bootstrap.
func (m Manager) refreshLaunchd(u Unit) error {
	if err := m.ensureStateDir(u.Key); err != nil {
		return err
	}
	return writeFile(m.plistPath(u.Key), []byte(renderPlist(u, m.logPath(u.Key))), 0o644)
}

func (m Manager) uninstallLaunchd(key string) error {
	_, _ = m.run("launchctl", "bootout", m.launchdTarget(key)) // not-loaded is fine
	return removeIfPresent(m.plistPath(key))
}

func (m Manager) controlLaunchd(verb, key string) error {
	target := m.launchdTarget(key)
	switch verb {
	case "stop":
		res, err := m.run("launchctl", "bootout", target)
		if err != nil {
			return err
		}
		if res.ReturnCode != 0 && m.launchdLoaded(key) {
			return fmt.Errorf("service: launchctl bootout %s failed: %s", target, res.Describe())
		}
		return nil
	case "restart":
		if m.launchdLoaded(key) {
			return m.runChecked("launchctl", "kickstart", "-k", target)
		}
	case "start":
		if m.launchdLoaded(key) {
			return m.runChecked("launchctl", "kickstart", target)
		}
	}
	return m.runChecked("launchctl", "bootstrap", m.domain(), m.plistPath(key))
}

func (m Manager) launchdLoaded(key string) bool {
	res, err := m.run("launchctl", "print", m.launchdTarget(key))
	return err == nil && res.ReturnCode == 0
}

func (m Manager) launchdRunning(key string) bool {
	res, err := m.run("launchctl", "print", m.launchdTarget(key))
	return err == nil && res.ReturnCode == 0 && strings.Contains(res.Stdout, "state = running")
}
