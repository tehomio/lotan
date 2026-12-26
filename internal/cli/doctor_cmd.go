package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/term"
)

const (
	doctorSubcommand        = "doctor"
	vaultTokenCheckName     = "vault-token"
	sandboxCheckName        = "sandbox"
	maxVaultTokenCheckBytes = 4096
)

// doctorSandboxHost is the host view the sandbox advisory validates against.
// A test seam; the zero value means the real host.
var doctorSandboxHost sandbox.Host

// vaultTokenPattern matches standard Vault / OpenBao token formats:
// prefixed tokens (hvs., hvb., hvr., s., b., r. followed by at least 16
// characters of [A-Za-z0-9._-]) or legacy UUID tokens.
var vaultTokenPattern = regexp.MustCompile(
	`^(?:(?:hvs|hvb|hvr|s|b|r)\.[A-Za-z0-9._-]{16,}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`,
)

type doctorCheck struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type doctorWarning struct {
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

type doctorPayload struct {
	OK       bool            `json:"ok"`
	Checks   []doctorCheck   `json:"checks"`
	Warnings []doctorWarning `json:"warnings"`
}

// runDoctorSubcommand runs offline, read-only local environment checks
// (Vault token file shape and worker sandbox posture). It exits 0 on ok or
// warnings, and 2 on usage or I/O errors.
func runDoctorSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(doctorSubcommand)
	var subJSON bool
	fs.BoolVar(&subJSON, "json", false, "machine-readable output")
	if code, ok := parseNoPositional(fs, argv, doctorUsage, stdout, stderr); !ok {
		return code
	}
	asJSON := opts.json || subJSON

	fail := func(err error) int {
		if _, werr := fmt.Fprintf(stderr, "%s: %s\n", config.Program, term.ScrubTerminalText(err.Error())); werr != nil {
			return exitUsage
		}
		return exitError
	}

	home, err := registryHome()
	if err != nil {
		return fail(err)
	}

	cfg, cfgLoaded := loadDoctorConfig(opts)

	tokenChecks, tokenWarnings, err := checkVaultTokenFiles(home, cfg, cfgLoaded)
	if err != nil {
		return fail(err)
	}
	sbCheck, sbWarning := checkDoctorSandbox(home, cfg, cfgLoaded)

	checks := make([]doctorCheck, 0, len(tokenChecks)+1)
	checks = append(checks, tokenChecks...)
	checks = append(checks, sbCheck)

	warnings := make([]doctorWarning, 0, len(tokenWarnings)+1)
	warnings = append(warnings, tokenWarnings...)
	if sbWarning != nil {
		warnings = append(warnings, *sbWarning)
	}

	doc := doctorPayload{
		OK:       len(warnings) == 0,
		Checks:   checks,
		Warnings: warnings,
	}

	lines := make([]string, 0, len(checks))
	for _, c := range checks {
		lines = append(lines, fmt.Sprintf("%s [%s]: %s", c.Status, c.Check, term.ScrubName(c.Detail)))
	}
	text := term.ScrubTerminalText(strings.Join(lines, "\n"))

	out := newCommandWriter(stdout)
	emitTo(out, stderr, doc, text, asJSON)
	if out.failed() {
		return exitError
	}
	return exitOK
}

// loadDoctorConfig loads configuration read-only for doctor: repository-scoped
// first when a repository is resolvable, else user-scoped. It creates nothing.
func loadDoctorConfig(opts options) (config.Config, bool) {
	if cfg, err := resolveConfig(opts); err == nil {
		return cfg, true
	}
	if cfg, err := resolveUserConfig(opts); err == nil {
		return cfg, true
	}
	return config.Config{}, false
}

// vaultTokenPaths returns ~/.vault-token plus a distinct [supervisor.vault]
// token_file when configuration loaded and sets one.
func vaultTokenPaths(home string, cfg config.Config, cfgLoaded bool) []string {
	var paths []string
	defaultPath := ""
	if home != "" {
		defaultPath = filepath.Clean(filepath.Join(home, ".vault-token"))
		paths = append(paths, defaultPath)
	}
	if !cfgLoaded {
		return paths
	}
	raw := strings.TrimSpace(cfg.Supervisor.Vault.TokenFile)
	if raw == "" {
		return paths
	}
	extra, ok := expandTokenPath(raw, home)
	if !ok || extra == "" {
		return paths
	}
	if isSameTokenPath(extra, defaultPath) {
		return paths
	}
	return append(paths, extra)
}

func expandTokenPath(raw, home string) (string, bool) {
	switch {
	case raw == "~":
		return filepath.Clean(home), home != ""
	case strings.HasPrefix(raw, "~/"):
		if home == "" {
			return "", false
		}
		return filepath.Clean(filepath.Join(home, raw[2:])), true
	default:
		return filepath.Clean(raw), true
	}
}

func isSameTokenPath(candidate, defaultPath string) bool {
	if defaultPath == "" {
		return false
	}
	if candidate == defaultPath {
		return true
	}
	if rawHome, ok := expandUser("~"); ok && rawHome != "" {
		if candidate == filepath.Clean(filepath.Join(rawHome, ".vault-token")) {
			return true
		}
	}
	return false
}

func vaultTokenWarningDetail(path string, length int64) string {
	return fmt.Sprintf("%s does not look like a Vault token (length %d; possible dev-server overwrite — run vault login to restore)", path, length)
}

func checkVaultTokenFiles(home string, cfg config.Config, cfgLoaded bool) ([]doctorCheck, []doctorWarning, error) {
	paths := vaultTokenPaths(home, cfg, cfgLoaded)
	checks := make([]doctorCheck, 0, len(paths))
	var warnings []doctorWarning
	for _, p := range paths {
		chk, warn, err := checkOneVaultTokenFile(p)
		if err != nil {
			return nil, nil, err
		}
		checks = append(checks, chk)
		if warn != nil {
			warnings = append(warnings, *warn)
		}
	}
	return checks, warnings, nil
}

// verifyVaultTokenWarnings returns vault-token warnings for `lotan verify`.
// Non-warning states and I/O errors are ignored so verify's exit status and
// asset checks are never disrupted.
func verifyVaultTokenWarnings(home string, cfg config.Config, cfgLoaded bool) []verifyFinding {
	if home == "" {
		if h, err := registryHome(); err == nil {
			home = h
		}
	}
	var out []verifyFinding
	for _, p := range vaultTokenPaths(home, cfg, cfgLoaded) {
		_, warn, err := checkOneVaultTokenFile(p)
		if err == nil && warn != nil {
			out = append(out, verifyFinding{Check: warn.Check, Detail: warn.Detail})
		}
	}
	return out
}

// checkOneVaultTokenFile inspects a single token file without following
// symlinks (O_NOFOLLOW) and with a bounded read (<= 4 KiB). It never echoes
// any byte of the file's content.
func checkOneVaultTokenFile(path string) (doctorCheck, *doctorWarning, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: not checked (absent)", path)}, nil, nil
		case errors.Is(err, unix.ELOOP):
			return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: not checked (symlink)", path)}, nil, nil
		case errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO):
			return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: not checked (non-regular)", path)}, nil, nil
		default:
			return doctorCheck{}, nil, fmt.Errorf("inspecting %s: %w", path, err)
		}
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return doctorCheck{}, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: not checked (non-regular)", path)}, nil, nil
	}
	if info.Size() > maxVaultTokenCheckBytes {
		detail := vaultTokenWarningDetail(path, info.Size())
		return doctorCheck{Check: vaultTokenCheckName, Status: "warning", Detail: detail},
			&doctorWarning{Check: vaultTokenCheckName, Detail: detail}, nil
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxVaultTokenCheckBytes+1))
	if err != nil {
		return doctorCheck{}, nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(raw) > maxVaultTokenCheckBytes {
		detail := vaultTokenWarningDetail(path, int64(len(raw)))
		return doctorCheck{Check: vaultTokenCheckName, Status: "warning", Detail: detail},
			&doctorWarning{Check: vaultTokenCheckName, Detail: detail}, nil
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: not checked (empty)", path)}, nil, nil
	}
	if !vaultTokenPattern.MatchString(trimmed) {
		detail := vaultTokenWarningDetail(path, int64(len(trimmed)))
		return doctorCheck{Check: vaultTokenCheckName, Status: "warning", Detail: detail},
			&doctorWarning{Check: vaultTokenCheckName, Detail: detail}, nil
	}
	return doctorCheck{Check: vaultTokenCheckName, Status: "ok", Detail: fmt.Sprintf("%s: valid token shape", path)}, nil, nil
}

// checkDoctorSandbox advises setting [worker.sandbox] backend = "auto" (which
// masks credential files) when backend is "none", and validates non-none
// backends against the host using sandbox.Select / sandbox.ValidateHost.
func checkDoctorSandbox(home string, cfg config.Config, cfgLoaded bool) (doctorCheck, *doctorWarning) {
	if !cfgLoaded {
		return doctorCheck{
			Check:  sandboxCheckName,
			Status: "ok",
			Detail: "not checked (configuration did not load)",
		}, nil
	}
	sb := cfg.Worker.Sandbox
	if sb.Backend == "" || sb.Backend == "none" {
		detail := `[worker.sandbox] backend is "none"; recommend setting backend = "auto" (masks credential files such as ~/.vault-token)`
		if w, err := sandbox.Select(config.Sandbox{Backend: "auto"}, doctorSandboxHost); err == nil && w != nil {
			detail = fmt.Sprintf(`[worker.sandbox] backend is "none"; recommend setting backend = "auto" (uses %s on this host; masks credential files such as ~/.vault-token)`, w.Name())
		}
		return doctorCheck{Check: sandboxCheckName, Status: "warning", Detail: detail},
			&doctorWarning{Check: sandboxCheckName, Detail: detail}
	}
	if err := sandbox.ValidateHost(sb, cfg.Server.Address, cfg.Server.TokenFile, append(hubAdminTokenFiles(cfg.Server), supervisorTokenFiles(cfg.Server)...), home, doctorSandboxHost); err != nil {
		detail := err.Error()
		return doctorCheck{Check: sandboxCheckName, Status: "warning", Detail: detail},
			&doctorWarning{Check: sandboxCheckName, Detail: detail}
	}
	name := sb.Backend
	if w, err := sandbox.Select(sb, doctorSandboxHost); err == nil && w != nil {
		name = w.Name()
	}
	return doctorCheck{
		Check:  sandboxCheckName,
		Status: "ok",
		Detail: fmt.Sprintf("[worker.sandbox] backend %q is ready (%s)", sb.Backend, name),
	}, nil
}

func doctorUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] doctor [--json]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, "Run offline, read-only local environment checks (Vault token file shape and worker sandbox posture). Nothing on disk is changed and no token bytes are echoed.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  --json      machine-readable output"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "\nExit status: 0 on ok or warnings, 2 on a usage or I/O error."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --json doctor`.\n", config.Program); err != nil {
		return
	}
}
