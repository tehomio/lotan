// The consumer repository render: everything plain `lotan init` writes for a
// repository other than the Lotan source checkout, all of it under ~/.lotan
// and nothing in the checkout. The user core itself is the user Target's
// install (ResolveTarget); this file renders the repository on top of it.

package install

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/sandbox"
)

// RepoRenderOptions is one consumer repository render.
type RepoRenderOptions struct {
	// Runner runs bd; nil means process.Default.
	Runner process.Runner
	// Harnesses are the non-Pi harnesses whose adapters (.claude, .codex) are
	// rendered into the rendered root too (adapters.RenderHarnesses); empty
	// renders the Pi adapters only.
	Harnesses []string
	// SandboxHost is the machine the "auto" sandbox probe decides against; the
	// zero value means sandbox.DefaultHost().
	SandboxHost sandbox.Host
}

// RepoRenderReport is what InstallRepoRender did.
type RepoRenderReport struct {
	// TrackerDir is the repository's tracker: the checkout when it holds
	// .beads/, else <RepoHomeDir>/tracker.
	TrackerDir string
	// TrackerInitialized is true when bd init ran in TrackerDir.
	TrackerInitialized bool
	// Rendered are the adapter paths written under Roots.RenderedRoot, sorted.
	Rendered []string
	// Pruned are the generated files a previous render left under
	// Roots.RenderedRoot that this render no longer writes, removed, sorted.
	Pruned []string
	// Settings is the activated Pi settings file (<RenderedRoot>/.pi/settings.json).
	Settings string
	// SettingsReplaced reports the model bindings the activation overwrote in
	// Settings and the backup it kept; zero when none.
	SettingsReplaced activation.Replacement
	// ConfigWritten is true when <RepoHomeDir>/config.toml gained a sandbox key.
	ConfigWritten bool
	// SandboxBackend is the [worker.sandbox] backend the home-local config
	// holds after the render ("auto" when this render set it); empty when
	// none is configured.
	SandboxBackend string
	// SandboxNetwork is the [worker.sandbox] network the home-local config
	// holds after the render ("isolated" when this render set it); empty when
	// none is configured.
	SandboxNetwork string
	// SandboxWarning is set when workers stay unsandboxed because the host
	// offers no sandbox backend.
	SandboxWarning string
}

// InstallRepoRender renders a consumer repository and touches no file in
// Roots.RepoRoot. roots must be consumer roots (assetroots.Resolve of a
// repository other than the Lotan source checkout) whose user core is already
// installed under Roots.CoreRoot (the user Target):
//
//  1. renders the core plus both user overlay layers (Roots.UserLayerDir,
//     Roots.RepoLayerDir; renderConsumer, so nothing committed in the
//     checkout is read) and the Harnesses' derived .claude/.codex adapters
//     into Roots.RenderedRoot, pruning generated files a previous render left
//     there. A per-repository overlay formula is refused: bd has no
//     per-repository formula path outside the checkout. A global overlay
//     formula is the user Target's (it lands in Roots.FormulasDir).
//  2. activates <RenderedRoot>/.pi/settings.json (activation.ActivateRendered).
//  3. uses the checkout's tracker when it holds .beads/; otherwise creates
//     <RepoHomeDir>/tracker (0700) and runs `bd init --non-interactive` there
//     when it holds no .beads/. bd init runs only below the private root.
//  4. adds [worker.sandbox] backend = "auto" to <RepoHomeDir>/config.toml when
//     the host can provide a sandbox and the backend is unset (0600), and
//     network = "isolated" on Linux with bwrap and pasta when unset and the
//     backend is not "none". It never writes [repo] mode or [tracker] shape.
//
// A core root that would need shell quoting is refused before anything is
// written.
func InstallRepoRender(roots assetroots.Roots, o RepoRenderOptions) (RepoRenderReport, error) {
	var rep RepoRenderReport
	if roots.Scope != assetroots.ScopeConsumer || roots.RepoHomeDir == "" || !filepath.IsAbs(roots.RenderedRoot) {
		return rep, fmt.Errorf("repository render needs consumer roots with a rendered root under the private root, got %q", roots.RenderedRoot)
	}
	if err := CheckCoreRoot(roots.CoreRoot); err != nil {
		return rep, err
	}
	es, err := payload.Entries()
	if err != nil {
		return rep, err
	}
	rendered, err := renderConsumer(adapters.RepoOptions{
		GlobalDir: roots.UserLayerDir, RepoHomeDir: roots.RepoLayerDir, CoreRoot: roots.CoreRoot,
	}, es)
	if err != nil {
		return rep, err
	}
	var outputs []archive.Entry
	for _, e := range rendered {
		if !strings.HasPrefix(e.Path, formulasPrefix) {
			outputs = append(outputs, e)
			continue
		}
		if src := overlayFormulaSource(e); roots.RepoLayerDir != "" && underDir(src, roots.RepoLayerDir) {
			return rep, fmt.Errorf("overlay: %q: a per-repository overlay formula is not supported (bd has no per-repository formula path outside the checkout); move it to %s", src, filepath.Join(roots.UserLayerDir, "formulas"))
		}
	}
	derived, err := adapters.RenderHarnesses(rendered, o.Harnesses...)
	if err != nil {
		return rep, err
	}
	outputs = append(outputs, derived...)
	for _, dir := range []string{roots.RepoHomeDir, roots.RenderedRoot} {
		if err := fspath.EnsurePrivateDir(dir); err != nil {
			return rep, err
		}
	}
	if rep.Rendered, err = writeTree(roots.RenderedRoot, outputs); err != nil {
		return rep, err
	}
	sort.Strings(rep.Rendered)
	if rep.Pruned, err = pruneRendered(roots.RenderedRoot, rep.Rendered); err != nil {
		return rep, err
	}
	act, err := activation.ActivateRendered(roots)
	if err != nil {
		return rep, err
	}
	rep.Settings = act.Settings
	rep.SettingsReplaced = act.Replaced
	rep.TrackerDir = repoTrackerDir(roots)
	if underDir(rep.TrackerDir, roots.GlobalDir) {
		if err := fspath.EnsurePrivateDir(rep.TrackerDir); err != nil {
			return rep, err
		}
		tracked := roots
		tracked.TrackerDir = rep.TrackerDir
		if rep.TrackerInitialized, err = initTracker(tracked, o.Runner); err != nil {
			return rep, err
		}
	}
	keys, probeErr, isolated := sandboxKeys(nil, o.SandboxHost)
	var existing, existingNetwork string
	rep.ConfigWritten, existing, existingNetwork, err = writeStealthConfig(filepath.Join(roots.RepoHomeDir, "config.toml"), keys)
	if err != nil {
		return rep, err
	}
	rep.SandboxBackend, rep.SandboxNetwork, rep.SandboxWarning = sandboxOutcome(existing, existingNetwork, probeErr, isolated)
	return rep, nil
}

// repoTrackerDir is the tracker of a consumer repository: the checkout when
// it holds .beads/ (whatever Roots.TrackerDir says), else the externalized
// <RepoHomeDir>/tracker.
func repoTrackerDir(roots assetroots.Roots) string {
	if info, err := os.Lstat(filepath.Join(roots.RepoRoot, ".beads")); err == nil && info.IsDir() {
		return roots.RepoRoot
	}
	return filepath.Join(roots.RepoHomeDir, config.TrackerDirName)
}

// overlayFormulaSource is the overlay source a rendered formula names on its
// first line, "" when it carries none.
func overlayFormulaSource(e archive.Entry) string {
	first, _, _ := strings.Cut(string(e.Content), "\n")
	src, ok := strings.CutPrefix(first, overlay.OverlaySourceMarker)
	if !ok {
		return ""
	}
	return strings.TrimSpace(src)
}

// underDir reports whether p is dir or lies below it (both cleaned; "" never matches).
func underDir(p, dir string) bool {
	if p == "" || dir == "" {
		return false
	}
	p, dir = filepath.Clean(p), filepath.Clean(dir)
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// pruneRendered removes every regular file below the rendered root that is
// not in keep (sorted, "/"-separated), carries the generated marker and is
// not the activated settings, then the directories that emptied. A render
// root is Lotan's, but an unmarked file is still never removed.
func pruneRendered(root string, keep []string) ([]string, error) {
	var pruned []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if i := sort.SearchStrings(keep, rel); (i < len(keep) && keep[i] == rel) || rel == activation.SettingsPath {
			return nil
		}
		owned, err := carriesMarker(p)
		if err != nil || !owned {
			return err
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		pruned = append(pruned, rel)
		return nil
	})
	if err != nil {
		return pruned, err
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return pruned, err
	}
	for _, d := range ents {
		if d.IsDir() {
			pruneEmptyDirs(filepath.Join(root, d.Name()))
		}
	}
	return pruned, nil
}

// initTracker runs bd init in the tracker directory unless it already holds a
// .beads/ workspace.
func initTracker(roots assetroots.Roots, runner process.Runner) (bool, error) {
	dir := roots.TrackerDir
	if info, err := os.Lstat(filepath.Join(dir, ".beads")); err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("%s: .beads is not a directory", dir)
		}
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if runner == nil {
		runner = process.Default
	}
	// bd -C refuses a directory without a workspace, so init runs in it.
	argv := []string{"bd", "init", "--non-interactive", "--prefix", trackerPrefix(roots.RepoRoot)}
	if _, err := runner.Run(argv, process.Options{Cwd: dir}); err != nil {
		return false, fmt.Errorf("initialize the stealth tracker in %s: %w", dir, err)
	}
	return true, nil
}

var prefixUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// trackerPrefix is the bead id prefix of an externalized (stealth) tracker:
// the checkout's directory name, lowercased to letters and digits ("work" when
// nothing is left).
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
	dirtyDirs := make(map[string]struct{})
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
		base := path.Base(e.Path)
		if !fileAtMatches(fd, base, e.Content, 0o644) {
			err = fspath.WriteFileAt(fd, base, e.Content, fspath.WriteOptions{
				Perm: 0o644, Temp: fspath.TempName{Infix: ".shachar-tmp-"}, Fsync: entrySync.file, DirFsync: noopDirFsync,
			})
			if err == nil {
				dirtyDirs[dir] = struct{}{}
			}
		}
		_ = unix.Close(fd)
		if err != nil {
			return written, fmt.Errorf("write %s: %w", filepath.Join(root, filepath.FromSlash(e.Path)), err)
		}
		written = append(written, e.Path)
	}
	if err := syncDirtyDirs(dirtyDirs); err != nil {
		return written, err
	}
	return written, nil
}

// fileAtMatches reports whether name in dirFd is an unshared non-symlink
// regular file whose mode (including special bits) matches perm and whose
// bytes equal want. Any error returns false so the caller falls through to the
// atomic rewrite.
func fileAtMatches(dirFd int, name string, want []byte, perm uint32) bool {
	lfd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(lfd), name)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(lfd, &st); err != nil {
		return false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || uint32(st.Mode)&0o7777 != perm || st.Nlink != 1 || st.Size != int64(len(want)) {
		return false
	}
	got, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	return bytes.Equal(got, want)
}

// stealthKey is one key a render sets in a private config when it is unset.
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

// sandboxKeys is base plus the sandbox keys the host supports: backend =
// "auto" when sandbox.Select finds a backend (probeErr says why not), and
// network = "isolated" too when it is bwrap with pasta (isolated). Network
// isolation needs bwrap plus pasta; sandbox-exec on macOS and a bwrap host
// without pasta stay on the default network.
func sandboxKeys(base []stealthKey, host sandbox.Host) (keys []stealthKey, probeErr error, isolated bool) {
	keys = append([]stealthKey{}, base...)
	w, probeErr := sandbox.Select(config.Sandbox{Backend: "auto"}, host)
	if probeErr != nil {
		return keys, probeErr, false
	}
	keys = append(keys, sandboxAutoKey)
	isolated = w != nil && w.Name() == sandbox.BackendBwrap &&
		sandbox.ValidateHost(config.Sandbox{Backend: "auto", Network: sandbox.NetworkIsolated}, "", "", nil, "", host) == nil
	if isolated {
		keys = append(keys, sandboxIsolatedKey)
	}
	return keys, nil, isolated
}

// sandboxOutcome is the backend, network and warning a render reports from
// what the config already held (existing, existingNetwork) and the probe.
func sandboxOutcome(existing, existingNetwork string, probeErr error, isolated bool) (backend, network, warning string) {
	switch {
	case existing != "":
		backend = existing
	case probeErr == nil:
		backend = "auto"
	default:
		warning = "no sandbox is available on this host (" + probeErr.Error() +
			"); [worker.sandbox] backend is left unset, so workers run unconfined until you install one and set backend = \"auto\""
	}
	switch {
	case existingNetwork != "":
		network = existingNetwork
	case isolated && existing != "none":
		network = sandbox.NetworkIsolated
	}
	return backend, network, warning
}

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
