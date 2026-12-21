package sandbox

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

const (
	// Synthetic non-loopback DNS forward targets used by pasta --dns-forward
	// when host /etc/resolv.conf names a loopback resolver (e.g. systemd-resolved
	// 127.0.0.53). pasta automatically forwards queries sent to these addresses
	// to the first matching-family nameserver in host /etc/resolv.conf without
	// requiring --dns-host (preserving Ubuntu 24.04 / Debian 12 passt portability).
	pastaDNSForwardV4 = "169.254.0.53"
	pastaDNSForwardV6 = "fd00::53"
	hostResolvConf    = "/etc/resolv.conf"
)

// localServerPort parses serverAddr (defaulting to config.DefaultServerAddress)
// and returns its TCP port and true when the host is loopback or wildcard.
// Unparseable addresses fail closed.
func localServerPort(serverAddr string) (int, bool, error) {
	raw := strings.TrimSpace(serverAddr)
	if raw == "" {
		raw = config.DefaultServerAddress
	}
	sHost, sPort, err := net.SplitHostPort(raw)
	if err != nil {
		return 0, false, errs.Configf("[worker.sandbox] invalid [server] address %q: %v", raw, err)
	}
	port, err := strconv.Atoi(sPort)
	if err != nil || port < 1 || port > 65535 {
		return 0, false, errs.Configf("[worker.sandbox] invalid [server] port in %q", raw)
	}
	if !isLocalHost(sHost) {
		return 0, false, nil
	}
	return port, true, nil
}

// validateHostPorts refuses any allow_host_ports entry outside 1..65535 or
// matching the local/wildcard lotan-server port.
func validateHostPorts(ports []int, serverAddr string) error {
	if len(ports) == 0 {
		return nil
	}
	hubPort, isLocal, err := localServerPort(serverAddr)
	if err != nil {
		return err
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return errs.Configf("[worker.sandbox] allow_host_ports entry %d must be between 1 and 65535", p)
		}
		if isLocal && p == hubPort {
			return errs.Configf("[worker.sandbox] allow_host_ports entry %d targets the local lotan-server port; refusing so the agent cannot reach the hub", p)
		}
	}
	return nil
}

// pastaForwardPorts validates allow, merges trackerPort (skipping it if it
// equals the local lotan-server port), and returns the sorted unique port list.
func pastaForwardPorts(allow []int, trackerPort int, serverAddr string) ([]int, error) {
	if err := validateHostPorts(allow, serverAddr); err != nil {
		return nil, err
	}
	out := make([]int, 0, len(allow)+1)
	out = append(out, allow...)
	if trackerPort >= 1 && trackerPort <= 65535 {
		hubPort, isLocal, err := localServerPort(serverAddr)
		if err != nil {
			return nil, err
		}
		if !isLocal || trackerPort != hubPort {
			out = append(out, trackerPort)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// formatPastaPorts renders ports for pasta's -T flag: "none" when empty, or a
// comma-separated list of port numbers.
func formatPastaPorts(ports []int) string {
	if len(ports) == 0 {
		return "none"
	}
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ",")
}

// pastaPrefix builds the pasta wrapper argv prefix up to and including "--".
// Portable baseline flags only (no --no-pidns or --dns-host).
func pastaPrefix(pastaBin string, ports []int, dnsArgs []string) []string {
	args := make([]string, 0, 12+len(dnsArgs))
	args = append(args,
		pastaBin,
		"--quiet",
		"--config-net",
		"-t", "none",
		"-u", "none",
		"-T", formatPastaPorts(ports),
		"-U", "none",
		"--no-map-gw",
	)
	args = append(args, dnsArgs...)
	args = append(args, "--")
	return args
}

// resolvePastaDNS inspects host /etc/resolv.conf via host.ReadFile. When one or
// more loopback nameservers (e.g. 127.0.0.53, 127.0.0.1, ::1) are present, it
// returns pasta --dns-forward flags and writes a temporary resolv.conf that
// preserves non-nameserver directives and non-loopback nameservers while
// rewriting loopback nameservers to the synthetic forwarding target(s).
// Non-loopback or unreadable /etc/resolv.conf returns empty args and creates no
// temp file.
func resolvePastaDNS(host Host) (pastaArgs []string, resolvBindPath string, cleanup func(), err error) {
	readFile := host.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	raw, readErr := readFile(hostResolvConf)
	if readErr != nil {
		return nil, "", noop, nil
	}

	var (
		hasV4Loop, hasV6Loop         bool
		emittedV4Synth, emittedV6Syn bool
		rendered                     strings.Builder
	)
	lines := strings.Split(string(raw), "\n")
	// Avoid adding a trailing blank line when the file ended with '\n'.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			rendered.WriteString(line)
			rendered.WriteByte('\n')
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if addr, parseErr := netip.ParseAddr(fields[1]); parseErr == nil && addr.IsLoopback() {
				if addr.Is4() || addr.Is4In6() {
					hasV4Loop = true
					if !emittedV4Synth {
						rendered.WriteString("nameserver " + pastaDNSForwardV4 + "\n")
						emittedV4Synth = true
					}
				} else {
					hasV6Loop = true
					if !emittedV6Syn {
						rendered.WriteString("nameserver " + pastaDNSForwardV6 + "\n")
						emittedV6Syn = true
					}
				}
				continue
			}
		}
		rendered.WriteString(line)
		rendered.WriteByte('\n')
	}

	if !hasV4Loop && !hasV6Loop {
		return nil, "", noop, nil
	}
	if hasV4Loop {
		pastaArgs = append(pastaArgs, "--dns-forward", pastaDNSForwardV4)
	}
	if hasV6Loop {
		pastaArgs = append(pastaArgs, "--dns-forward", pastaDNSForwardV6)
	}

	f, err := os.CreateTemp(host.TempDir, "lotan-resolv-*.conf")
	if err != nil {
		return nil, "", noop, errs.Configf("[worker.sandbox] cannot create temporary resolv.conf for network \"isolated\": %v", err)
	}
	tmpPath := f.Name()
	clean := once(func() { _ = os.Remove(tmpPath) })
	if err = f.Chmod(0o644); err == nil {
		_, err = f.WriteString(rendered.String())
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		clean()
		return nil, "", noop, errs.Configf("[worker.sandbox] cannot write temporary resolv.conf for network \"isolated\": %v", err)
	}
	return pastaArgs, tmpPath, clean, nil
}
