// Zero-commit stealth install: everything `shachar init --stealth` writes, all
// of it under ~/.shachar and nothing in the checkout.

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
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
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
}

// StealthTarget is the core-payload scope of stealth roots: rooted at
// Roots.CoreRoot (~/.shachar/user-assets), with harness entries placed in the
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
//     home-local config, each only when unset (0600).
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
	rep.ConfigWritten, err = writeStealthConfig(filepath.Join(roots.RepoHomeDir, "config.toml"))
	return rep, err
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
var stealthKeys = []struct{ table, key, value string }{
	{"repo", "mode", `"stealth"`},
	{"tracker", "shape", `"local"`},
}

// writeStealthConfig adds each stealthKeys key the private config at file
// does not define, preserving everything else byte for byte, and reports
// whether it wrote. A key whose table exists goes right after the table
// header; otherwise the table is appended.
func writeStealthConfig(file string) (bool, error) {
	var existing []byte
	f, err := fspath.OpenPrivateRegular(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	default:
		existing, err = readAllClose(f)
		if err != nil {
			return false, fmt.Errorf("read %s: %w", file, err)
		}
	}
	var raw map[string]any
	md, err := toml.Decode(string(existing), &raw)
	if err != nil {
		return false, fmt.Errorf("%s: is not valid TOML; fix it by hand (nothing was written): %w", file, err)
	}
	content := string(existing)
	changed := false
	for _, k := range stealthKeys {
		if md.IsDefined(k.table, k.key) {
			continue
		}
		changed = true
		line := k.key + " = " + k.value + "\n"
		header := regexp.MustCompile(`(?m)^[ \t]*\[` + k.table + `\][ \t]*(#.*)?\n`)
		if loc := header.FindStringIndex(content); md.IsDefined(k.table) && loc != nil {
			content = content[:loc[1]] + line + content[loc[1]:]
			continue
		}
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content != "" {
			content += "\n"
		}
		content += "[" + k.table + "]\n" + line
	}
	if !changed {
		return false, nil
	}
	if _, err := toml.Decode(content, &raw); err != nil {
		return false, fmt.Errorf("%s: adding the stealth keys would not give valid TOML; nothing was written", file)
	}
	dir, err := fspath.OpenPrivateDir(filepath.Dir(file), true)
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	if err := fspath.WriteFileAt(int(dir.Fd()), filepath.Base(file), []byte(content), fspath.WriteOptions{Perm: 0o600}); err != nil {
		return false, fmt.Errorf("write %s: %w", file, err)
	}
	return true, nil
}

func readAllClose(f *os.File) ([]byte, error) {
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
