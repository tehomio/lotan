// Zero-commit stealth install: everything `shachar init --stealth` writes, all
// of it under ~/.lotan and nothing in the checkout.

package install

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/sandbox"
)

// stealthFormulasPrefix is the payload root of the bd formulas.
const stealthFormulasPrefix = ".beads/formulas/"

// StealthOptions is one stealth install.
type StealthOptions struct {
	// Roots must be stealth roots (assetroots.Stealth).
	Roots assetroots.Roots
	// Runner runs bd; nil means process.Default.
	Runner process.Runner
	// Harnesses are the non-Pi harnesses whose adapters (.claude, .codex) are
	// rendered into Roots.RenderedRoot too (adapters.RenderHarnesses); empty
	// renders the Pi adapters only.
	Harnesses []string
	// SandboxHost is the machine the "auto" sandbox probe decides against; the
	// zero value means sandbox.DefaultHost().
	SandboxHost sandbox.Host
}

// StealthReport is what InstallStealth did.
type StealthReport struct {
	// Assets is the core payload install into Roots.CoreRoot.
	Assets ReconcileReport
	// TrackerInitialized is true when bd init ran (no .beads/ was there).
	TrackerInitialized bool
	// Formulas are the formula paths written under Roots.TrackerDir, sorted.
	Formulas []string
	// Rendered are the adapter paths written under Roots.RenderedRoot, sorted.
	Rendered []string
	// Settings is the activated Pi settings file.
	Settings string
	// ConfigWritten is true when the home-local config gained the stealth keys.
	ConfigWritten bool
	// SandboxBackend is the [worker.sandbox] backend the home-local config
	// holds after the install ("auto" when this install set it); empty when
	// none is configured.
	SandboxBackend string
	// SandboxNetwork is the [worker.sandbox] network the home-local config
	// holds after the install ("isolated" when this install set it); empty
	// when none is configured.
	SandboxNetwork string
	// SandboxWarning is set when the stealth install left workers unsandboxed
	// because the host offers no sandbox backend.
	SandboxWarning string
}

// StealthTarget is the core-payload scope of stealth roots: rooted at
// Roots.CoreRoot (~/.lotan/user-assets), with harness entries placed in the
// user's harness directories exactly as the user scope places them.
func StealthTarget(roots assetroots.Roots) (Target, error) {
	if !roots.Stealth || !filepath.IsAbs(roots.CoreRoot) {
		return Target{}, fmt.Errorf("stealth scope needs absolute stealth roots, got core root %q", roots.CoreRoot)
	}
	home, err := resolveHome()
	if err != nil {
		return Target{}, fmt.Errorf("stealth scope: %w", err)
	}
	return Target{Scope: ScopeUser, Root: filepath.Clean(roots.CoreRoot), Harness: resolveHarnessDirs(home)}, nil
}

// InstallStealth installs a repository in zero-commit stealth mode and touches
// no file in Roots.RepoRoot:
//
//  1. installs the core payload into Roots.CoreRoot (StealthTarget);
//  2. creates Roots.TrackerDir (0700), runs `bd init --non-interactive` in it
//     when it holds no .beads/, and writes the core and
//     overlay formulas into its .beads/formulas/;
//  3. renders the adapters (adapters.RenderStealth over the core payload and
//     the home overlays only — nothing committed in the checkout is read, plus the StealthOptions
//     Harnesses' derived .claude/.codex adapters) into Roots.RenderedRoot and
//     activates the Pi settings there (activation.ActivateStealth);
//  4. adds [repo] mode = "stealth" and [tracker] shape = "local" to the
//     home-local config, each only when unset (0600), plus
//     [worker.sandbox] backend = "auto" when the host can provide a sandbox
//     (sandbox.Select) and the backend is unset; when it cannot, the backend
//     stays unset and StealthReport.SandboxWarning says so. On Linux with both
//     bwrap and pasta it also adds network = "isolated" when the network is
//     unset, unless the config explicitly sets backend = "none".
//
// A refused payload asset is reported, not an error; every later step still
// runs only when the core install refused nothing.
func InstallStealth(o StealthOptions) (StealthReport, error) {
	roots := o.Roots
	var rep StealthReport
	target, err := StealthTarget(roots)
	if err != nil {
		return rep, err
	}
	for _, dir := range []string{roots.CoreRoot, roots.RepoHomeDir, roots.TrackerDir, roots.RenderedRoot} {
		if err := fspath.EnsurePrivateDir(dir); err != nil {
			return rep, err
		}
	}
	es, err := payload.Entries()
	if err != nil {
		return rep, err
	}
	expected, err := expectedEntries(target, es)
	if err != nil {
		return rep, err
	}
	if rep.Assets, err = Install(target, expected); err != nil || !rep.Assets.OK() {
		return rep, err
	}
	if rep.TrackerInitialized, err = initTracker(o); err != nil {
		return rep, err
	}
	// Nothing committed in the checkout is read: no .agents/tiers.toml override
	// and no .agents/overlay/ (a blank Root), only the home overlays.
	rendered, err := adapters.RenderStealth(adapters.RepoOptions{
		GlobalDir: roots.GlobalDir, RepoHomeDir: roots.RepoHomeDir, CoreRoot: roots.CoreRoot,
	}, es, nil)
	if err != nil {
		return rep, err
	}
	derived, err := adapters.RenderHarnesses(rendered, o.Harnesses...)
	if err != nil {
		return rep, err
	}
	var formulas, outputs []archive.Entry
	outputs = append(outputs, derived...)
	for _, e := range es {
		if strings.HasPrefix(e.Path, stealthFormulasPrefix) {
			formulas = append(formulas, e)
		}
	}
	for _, e := range rendered {
		if IsOverlayFormula(e) {
			formulas = append(formulas, e)
		} else {
			outputs = append(outputs, e)
		}
	}
	if rep.Formulas, err = writeTree(roots.TrackerDir, formulas); err != nil {
		return rep, err
	}
	if rep.Rendered, err = writeTree(roots.RenderedRoot, outputs); err != nil {
		return rep, err
	}
	act, err := activation.ActivateStealth(roots)
	if err != nil {
		return rep, err
	}
	rep.Settings = act.Settings
	keys := stealthKeys
	w, probeErr := sandbox.Select(config.Sandbox{Backend: "auto"}, o.SandboxHost)
	isolated := false
	if probeErr == nil {
		keys = append(append([]stealthKey{}, stealthKeys...), sandboxAutoKey)
		// Network isolation needs bwrap plus pasta; sandbox-exec on macOS and
		// a bwrap host without pasta stay on the default network.
		isolated = w != nil && w.Name() == sandbox.BackendBwrap &&
			sandbox.ValidateHost(config.Sandbox{Backend: "auto", Network: sandbox.NetworkIsolated}, "", "", nil, "", o.SandboxHost) == nil
		if isolated {
			keys = append(keys, sandboxIsolatedKey)
		}
	}
	var existing, existingNetwork string
	rep.ConfigWritten, existing, existingNetwork, err = writeStealthConfig(filepath.Join(roots.RepoHomeDir, "config.toml"), keys)
	if err != nil {
		return rep, err
	}
	switch {
	case existing != "":
		rep.SandboxBackend = existing
	case probeErr == nil:
		rep.SandboxBackend = "auto"
	default:
		rep.SandboxWarning = "no sandbox is available on this host (" + probeErr.Error() +
			"); [worker.sandbox] backend is left unset, so workers run unconfined until you install one and set backend = \"auto\""
	}
	switch {
	case existingNetwork != "":
		rep.SandboxNetwork = existingNetwork
	case isolated && existing != "none":
		rep.SandboxNetwork = sandbox.NetworkIsolated
	}
	return rep, nil
}

// initTracker runs bd init in the tracker directory unless it already holds a
// .beads/ workspace.
func initTracker(o StealthOptions) (bool, error) {
	dir := o.Roots.TrackerDir
	if info, err := os.Lstat(filepath.Join(dir, ".beads")); err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("%s: .beads is not a directory", dir)
		}
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	runner := o.Runner
	if runner == nil {
		runner = process.Default
	}
	// bd -C refuses a directory without a workspace, so init runs in it.
	argv := []string{"bd", "init", "--non-interactive", "--prefix", trackerPrefix(o.Roots.RepoRoot)}
	if _, err := runner.Run(argv, process.Options{Cwd: dir}); err != nil {
		return false, fmt.Errorf("initialize the stealth tracker in %s: %w", dir, err)
	}
	return true, nil
}

var prefixUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// trackerPrefix is the bead id prefix of a stealth tracker: the checkout's
// directory name, lowercased to letters and digits ("work" when nothing is left).
func trackerPrefix(repoRoot string) string {
	p := strings.Trim(prefixUnsafe.ReplaceAllString(strings.ToLower(filepath.Base(repoRoot)), "-"), "-")
	if p == "" || p == "." {
		return "work"
	}
	return p
}

// writeTree writes every entry below root (created directories 0700, files
// 0644, each replaced atomically without following a symlink at the leaf) and
// returns the written paths. Every entry path must be relative and clean.
func writeTree(root string, entries []archive.Entry) ([]string, error) {
	written := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Path == "" || path.IsAbs(e.Path) || path.Clean(e.Path) != e.Path || strings.HasPrefix(e.Path, "../") {
			return written, fmt.Errorf("refusing to write %q below %s", e.Path, root)
		}
		dir := filepath.Join(root, filepath.FromSlash(path.Dir(e.Path)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return written, err
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return written, fmt.Errorf("open %s: %w", dir, err)
		}
		err = fspath.WriteFileAt(fd, path.Base(e.Path), e.Content, fspath.WriteOptions{
			Perm: 0o644, Temp: fspath.TempName{Infix: ".shachar-tmp-"}, Fsync: entrySync.file, DirFsync: entrySync.dir,
		})
		_ = unix.Close(fd)
		if err != nil {
			return written, fmt.Errorf("write %s: %w", filepath.Join(root, filepath.FromSlash(e.Path)), err)
		}
		written = append(written, e.Path)
	}
	return written, nil
}

// stealthKeys are the home-local keys a stealth install sets when unset.
var stealthKeys = []stealthKey{
	{table: "repo", key: "mode", value: `"stealth"`},
	{table: "tracker", key: "shape", value: `"local"`},
}

type stealthKey struct {
	table, key, value string
	// skipIfBackendNone leaves the key unset when the config explicitly sets
	// [worker.sandbox] backend = "none".
	skipIfBackendNone bool
}

// sandboxAutoKey is added only when the host can provide a sandbox.
var sandboxAutoKey = stealthKey{table: "worker.sandbox", key: "backend", value: `"auto"`}

// sandboxIsolatedKey is added only when the host provides bwrap and pasta, and
// never over an explicit backend = "none".
var sandboxIsolatedKey = stealthKey{table: "worker.sandbox", key: "network", value: `"isolated"`, skipIfBackendNone: true}

// writeStealthConfig adds each of keys the private config at file does not
// define, preserving everything else byte for byte, and reports whether it
// wrote and the [worker.sandbox] backend and network the file already defined
// ("" when none). A key whose table exists, or was appended for an earlier
// key, goes right after the table header; otherwise the table is appended once.
func writeStealthConfig(file string, keys []stealthKey) (bool, string, string, error) {
	var existing []byte
	f, err := fspath.OpenPrivateRegular(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, "", "", err
	default:
		existing, err = readAllClose(f)
		if err != nil {
			return false, "", "", fmt.Errorf("read %s: %w", file, err)
		}
	}
	var raw map[string]any
	md, err := toml.Decode(string(existing), &raw)
	if err != nil {
		return false, "", "", fmt.Errorf("%s: is not valid TOML; fix it by hand (nothing was written): %w", file, err)
	}
	backend, network := definedSandboxStrings(raw)
	content := string(existing)
	changed := false
	appended := map[string]bool{}
	for _, k := range keys {
		table := strings.Split(k.table, ".")
		if md.IsDefined(append(append([]string{}, table...), k.key)...) || (k.skipIfBackendNone && backend == "none") {
			continue
		}
		changed = true
		line := k.key + " = " + k.value + "\n"
		header := regexp.MustCompile(`(?m)^[ \t]*\[` + regexp.QuoteMeta(k.table) + `\][ \t]*(#.*)?(?:\r?\n|$)`)
		if loc := header.FindStringIndex(content); (md.IsDefined(table...) || appended[k.table]) && loc != nil {
			end := loc[1]
			if !strings.HasSuffix(content[:end], "\n") {
				// The header ends the file with no newline: end it before the key.
				content = content[:end] + "\n" + content[end:]
				end++
			}
			content = content[:end] + line + content[end:]
			continue
		}
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content != "" {
			content += "\n"
		}
		content += "[" + k.table + "]\n" + line
		appended[k.table] = true
	}
	if !changed {
		return false, backend, network, nil
	}
	if _, err := toml.Decode(content, &raw); err != nil {
		return false, "", "", fmt.Errorf("%s: adding the stealth keys would not give valid TOML; nothing was written", file)
	}
	dir, err := fspath.OpenPrivateDir(filepath.Dir(file), true)
	if err != nil {
		return false, "", "", err
	}
	defer func() { _ = dir.Close() }()
	if err := fspath.WriteFileAt(int(dir.Fd()), filepath.Base(file), []byte(content), fspath.WriteOptions{Perm: 0o600}); err != nil {
		return false, "", "", fmt.Errorf("write %s: %w", file, err)
	}
	return true, backend, network, nil
}

// definedSandboxStrings are the string [worker.sandbox] backend and network a
// decoded config defines, each "" when unset.
func definedSandboxStrings(raw map[string]any) (backend, network string) {
	worker, _ := raw["worker"].(map[string]any)
	sb, _ := worker["sandbox"].(map[string]any)
	backend, _ = sb["backend"].(string)
	network, _ = sb["network"].(string)
	return backend, network
}

func readAllClose(f *os.File) ([]byte, error) {
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
