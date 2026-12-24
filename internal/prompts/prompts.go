// Package prompts fingerprints what the agents were told, and notices when
// it changes.
//
// [internal/reload] watches the files that decide how the
// LOOP behaves and restarts into them. This package watches the files that
// decide how the AGENTS behave — and neither audience can be restarted into
// a new version of its instructions. A worker pane holds a live agent that
// must not be killed mid-run; the supervisor is a session whose context is
// the thing that would go stale. So a change here is TOLD, never applied:
// the supervisor is reset and comes back reading the new text, and every
// tracked pane gets one notice.
//
// TWO FINGERPRINTS, because there are two audiences and each wrong action is
// expensive. Resetting the supervisor's context because a worker's workflow
// document changed throws away everything it holds over a document it does
// not act on; briefing every pane because the supervisor's runbook changed
// is a line of noise typed into work in progress.
//
// A PANE'S PROMPT HAS TWO AUTHORS, and this is the part that is easy to get
// wrong. The operator writes [worker] command; the scheduler expands
// {grants} into it from its own source (config.InjectedPrompts). Editing
// that sentence changes what every pane spawned afterwards is told while
// every already-running pane keeps the old wording — staleness arriving
// through a channel no path glob can see. So the worker fingerprint covers
// the command template, the Research command template
// ([worker] research_command) and config.InjectedPrompts() as well as the
// listed files, and "the prompt changed" means the whole prompt.
//
// RESOLVED EVERY TICK, unlike a reload fingerprint, which would be fixed for
// the life of a process because a source change re-execs it. Nothing
// re-execs for a prose edit, so the loop that is running is the loop that
// has to notice — which it can only do by looking again.
//
// DEGENERATE PATTERNS ARE DECLINED. config.RequireUsablePatterns accepts
// a pattern like "." or "./" at load time (neither contains "**", so the
// loader's only static check passes it clean), yet a glob over either has no
// usable answer. Expand declines the pattern — exactly as it declines a
// pattern that matches nothing — rather than letting one config line kill
// every tick from then on.
//
// A FAILED READ IS FOLDED INTO THE HASH. Digest hashes the text
// "<unreadable: ...>" for a file it cannot read, and that text is Go's own
// error wording, which is not pinned. A mode-0000 REGULAR file passes the
// regular-file test: stat needs SEARCH permission on the parent, not READ
// permission on the file. So it enters the path list on every tick (pinned by
// TestExpandKeepsAnUnreadableRegularFile), the read then fails, and the
// marker is part of the digest for as long as the file stays unreadable. That
// is invisible under uid 0, which can read a 0000 file. The marker's wording
// is deliberately not reproduced from any other runtime's error text: it
// would mean hand-rolling a libc strerror table and a string repr, and it
// could only ever be partial, because the hardening below deliberately
// changes WHICH errors occur.
//
// AN UNUSABLE ABSOLUTE PATH IS DECLINED. An absolute prompt path under a
// search-denied directory (EACCES) or past PATH_MAX (ENAMETOOLONG) is
// reachable straight from a config file. Expand declines the path — it is
// simply not a file that can be watched — for the same reason the
// degenerate-dot case is declined. The GLOB branch treats the identical
// failure differently: Expand drops the whole pattern. See Expand.
//
// A FILENAME THAT IS NOT VALID UTF-8 HASHES FINE. Go strings are byte
// sequences, so a file named a\xffb.md is hashed like any other name. There
// is nothing to defend against here; it is recorded so nobody adds a
// UTF-8 check.
//
// HARDENING AGAINST HANGS AND UNBOUNDED READS: Digest reads through
// readRegularFile, which opens O_NONBLOCK, refuses anything the OPEN
// DESCRIPTOR reports as not a regular file, and reads at most
// maxDigestBytes.
//
// Expand already keeps only regular files, so this is the second line of
// defence and not the first, and the gap it covers is real in two ways. The
// narrow one is a race: a path that passed the regular-file test can be
// REPLACED with a FIFO before the read, and reading a FIFO blocks in open(2)
// until a writer appears — not slowly, but FOREVER, with no timeout to
// expire and no partial answer. The broad one is that Digest is EXPORTED and
// its doc comment states plainly that its contract does not depend on
// Expand's; it re-sorts its argument for exactly that reason. A caller that
// hands it an arbitrary path list would otherwise get an unbounded hang out
// of a hashing function.
//
// The size cap is the same argument in its second form. The regular-file
// test says nothing about SIZE, and this read happens for every matched file
// on every tick over paths a pattern like ".agents/**/*.md" matches — which
// is repo content an agent can land, not an exotic device node. It refuses
// rather than truncating, because a truncated read would hash a prefix and
// make two schedulers with different caps agree on a digest for files whose
// tails differ. readRegularFile argues the 16 MiB figure.
//
// The blast radius is small: on a regular file under the cap O_NONBLOCK is a
// no-op and the bytes are identical, so no fingerprint any fleet actually
// computes moves. It is observable only where the read would otherwise hang,
// and there the digest picks up an "<unreadable: ...>" marker. Weighed
// against a scheduler whose every tick stops forever, silently, that is the
// correct trade.
//
// THE REGULAR-FILE TEST IS SHARED, NOT LOCAL. Both filters call
// fspath.IsRegularFile rather than statting here: follow symlinks, test
// S_ISREG, answer false for ENOENT/ENOTDIR/ELOOP/EBADF and for a NUL byte,
// and return every other errno. A private copy could drift, and a plain
// `!IsDir()` is what once turned a socket named s.md into a digest split and
// a FIFO named p.md into an infinite hang.
//
// Paths are sorted byte-wise. The journalled digest is read back,
// so this ordering is part of the fingerprint contract: changing it moves
// every prompt digest.
package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/overlay"
)

// Prompts is one tick's answer to "what are the two audiences being told?".
type Prompts struct {
	// Supervisor is a content hash over the supervisor's instructions, or ""
	// when nothing is configured as its instructions. Empty never counts as
	// differing from anything — see SupervisorChangedFrom.
	Supervisor string
	// Worker is a content hash over a worker pane's instructions. Never
	// empty in practice: the command template and the injected sentences
	// are always part of it.
	Worker string
	// SupervisorPaths and WorkerPaths are the files each hash actually
	// covered, resolved from the configured globs. Reported rather than
	// inferred, so "the check found nothing to watch" is visible instead of
	// looking like "nothing changed".
	SupervisorPaths []string
	WorkerPaths     []string
	// SupervisorSkill is a content hash over the supervisor SKILL surface
	// (every lotan-supervisor*.md, the references of every
	// lotan-supervisor*/ directory, their overlays and the skill files of
	// enabled custom plugins), or "" when none of those files exist. It is wholly
	// independent of Supervisor: an edit here is a notice for a live
	// supervisor to re-read, never a context reset. See
	// SupervisorSkillChangedFrom.
	SupervisorSkill string
	// SupervisorSkillPaths is the actual files SupervisorSkill covered,
	// sorted byte-wise.
	SupervisorSkillPaths []string
}

// SupervisorChangedFrom reports whether the supervisor's prompt has moved
// away from recorded.
//
// False whenever EITHER side is empty, and that is the whole point of this
// method existing rather than a bare !=:
//
//   - an empty recorded is a fleet that has never had one taken — there is
//     nothing to have changed FROM, so the first sighting is a baseline to
//     ADOPT rather than a change to act on. Without this, the tick after
//     this feature ships would reset a supervisor that had just started the
//     loop, for an edit nobody made.
//   - an empty p.Supervisor is a fleet that lists no supervisor prompt,
//     which is the configured OFF position. Reading "no files" as a change
//     would make the off switch the loudest setting there is.
func (p Prompts) SupervisorChangedFrom(recorded string) bool {
	return p.Supervisor != "" && recorded != "" && p.Supervisor != recorded
}

// SupervisorSkillChangedFrom reports whether the supervisor skill surface has
// moved away from recorded. It has SupervisorChangedFrom's baseline-first
// shape: false whenever either side is empty, so a first sighting is adopted
// as a baseline and a repository with no supervisor skill files never reads
// as changed.
func (p Prompts) SupervisorSkillChangedFrom(recorded string) bool {
	return p.SupervisorSkill != "" && recorded != "" && p.SupervisorSkill != recorded
}

// Resolve fingerprints both audiences' instructions as they stand right
// now. It is called every tick — see the package doc comment for why.
//
// The core suite (".lotan/" patterns) is read from CoreRoot(cfg) (the source
// checkout when config.IsLotanSource, else ~/.lotan/user-assets), and
// ".beads/formulas/" patterns are read from the resolved formulas directory
// (the source checkout's .beads/formulas, else ~/.beads/formulas).
func Resolve(cfg config.Config) Prompts {
	return ResolveAt(cfg, CoreRoot(cfg))
}

// CoreRoot is where cfg's repository keeps its core suite: the checkout when
// config.IsLotanSource(layout), else Layout.UserCoreRoot (~/.lotan/user-assets).
// A home that cannot be resolved keeps the checkout.
func CoreRoot(cfg config.Config) string {
	if cfg.RepoRoot != "" {
		if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
			if config.IsLotanSource(layout) {
				return layout.RepoRoot
			}
			return layout.UserCoreRoot
		}
	}
	if home, ok := fspath.ExpandUser("~"); ok {
		return config.UserLayout(home).UserCoreRoot
	}
	return cfg.RepoRoot
}

// formulasDirFor returns the directory under which ".beads/formulas/" patterns
// resolve for cfg and coreRoot: <coreRoot>/.beads/formulas when coreRoot is the
// checkout itself (source scope or explicit checkout coreRoot), else the user
// formulas directory (~/.beads/formulas).
func formulasDirFor(cfg config.Config, coreRoot string) string {
	if coreRoot != "" && cfg.RepoRoot != "" {
		if filepath.Clean(coreRoot) == filepath.Clean(cfg.RepoRoot) {
			return filepath.Join(coreRoot, ".beads", "formulas")
		}
		if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
			if config.IsLotanSource(layout) && filepath.Clean(coreRoot) == filepath.Clean(layout.RepoRoot) {
				return filepath.Join(coreRoot, ".beads", "formulas")
			}
			return layout.FormulasDir
		}
	}
	if home, ok := fspath.ExpandUser("~"); ok {
		return config.UserLayout(home).FormulasDir
	}
	if coreRoot != "" {
		return filepath.Join(coreRoot, ".beads", "formulas")
	}
	return ""
}

// ResolveAt is Resolve with the core suite read from coreRoot; every other
// pattern is still matched in cfg.RepoRoot. With coreRoot == cfg.RepoRoot it
// is exactly the committed fingerprint.
func ResolveAt(cfg config.Config, coreRoot string) Prompts {
	formulasDir := formulasDirFor(cfg, coreRoot)
	supervisorPaths, supervisorReads := resolvePaths(cfg.RepoRoot, coreRoot, formulasDir, cfg.Prompts.Supervisor, cfg.Prompts.SupervisorDefault())
	workerPaths, workerReads := resolvePaths(cfg.RepoRoot, coreRoot, formulasDir, cfg.Prompts.Worker, cfg.Prompts.WorkerDefault())
	supervisorPaths, supervisorLeaves := withCoreReferences(coreRoot, supervisorPaths, supervisorReads)
	workerPaths, workerLeaves := withCoreReferences(coreRoot, workerPaths, workerReads)

	// The two-armed condition is load-bearing, not a style choice: a
	// configured-but-currently-matching-nothing supervisor list must still
	// produce a hash (so a later addition of the first matching file reads
	// as a change from "no files matched" rather than from "off"), while an
	// UNCONFIGURED list — supervisorPaths empty AND the pattern list itself
	// empty — must produce "", the off position SupervisorChangedFrom
	// relies on.
	supervisor := ""
	if len(supervisorPaths) > 0 || len(cfg.Prompts.Supervisor) > 0 {
		// SkillCommand is folded in because it is how the supervisor is
		// told to LOAD its runbook: pointing the brief at a different
		// command is as much a change of instructions as editing the
		// runbook it names.
		supervisor = digest(supervisorPaths, []string{cfg.Compact.SkillCommand}, supervisorReads, coreRoot, supervisorLeaves)
	}

	// UNCONDITIONAL, never "": a pane's prompt has two authors — the
	// operator's [worker] command template and the sentences the scheduler
	// injects from its own source — and both are part of the fingerprint
	// whatever files are or are not listed. Order is command first, then the
	// Research pane's command template, then injected; it feeds a hash, so
	// the order is the value. research_command is part of the
	// worker prompt for the same reason command is: it is the template a
	// Research pane's instructions are expanded from.
	injected := config.InjectedPrompts()
	workerExtras := make([]string, 0, len(cfg.Worker.Command)+len(cfg.Worker.ResearchCommand)+len(cfg.Worker.AcceptanceCommand)+len(injected))
	workerExtras = append(workerExtras, cfg.Worker.Command...)
	workerExtras = append(workerExtras, cfg.Worker.ResearchCommand...)
	workerExtras = append(workerExtras, cfg.Worker.AcceptanceCommand...)
	workerExtras = append(workerExtras, injected...)

	skill, skillPaths := resolveSupervisorSkill(cfg, coreRoot)

	return Prompts{
		Supervisor:           supervisor,
		Worker:               digest(workerPaths, workerExtras, workerReads, coreRoot, workerLeaves),
		SupervisorPaths:      actualPaths(supervisorPaths, supervisorReads),
		WorkerPaths:          actualPaths(workerPaths, workerReads),
		SupervisorSkill:      skill,
		SupervisorSkillPaths: skillPaths,
	}
}

// supervisorSkillFile is one file of the supervisor skill surface: path is its
// digest identity, rel the name under root it is read through. Every read goes
// through readCoreReference, which refuses links.
type supervisorSkillFile struct {
	path, root, rel string
}

// supervisorSkillStem is the name prefix every supervisor skill body
// (lotan-supervisor.md, lotan-supervisor-<plugin>.md) and companion directory
// (lotan-supervisor-<plugin>/) shares; discovery is by it, so a new plugin
// skill is fingerprinted without a code change.
const supervisorSkillStem = "lotan-supervisor"

// resolveSupervisorSkill fingerprints the supervisor skill surface,
// independently of cfg.Prompts: every regular lotan-supervisor*.md body and
// the immediate .md leaves of every lotan-supervisor*/references directory
// under coreRoot's .lotan/skills, then the same names under each user overlay
// layer (~/.lotan/overlay, ~/.lotan/overlay/repos/<key>), plus a layer's
// overlay.toml when that layer holds any of them, then the skill file of every
// enabled custom plugin in cfg.Supervisor.Plugins. It returns "" and no paths
// when no such file exists.
func resolveSupervisorSkill(cfg config.Config, coreRoot string) (string, []string) {
	skills := filepath.Join(fspath.AppDirName, "skills")

	var files []supervisorSkillFile
	// collect adds one root's bodies and reference leaves. followBodies reads
	// bodies through links, as every other core prompt body is; leaves never
	// follow them.
	collect := func(root, skills string, followBodies bool) bool {
		found := false
		entries, err := os.ReadDir(filepath.Join(root, skills))
		if err != nil {
			return false
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, supervisorSkillStem) {
				continue
			}
			rel := filepath.Join(skills, name)
			switch {
			case strings.HasSuffix(name, ".md"):
				path := filepath.Join(root, rel)
				if followBodies {
					if ok, _ := fspath.IsRegularFile(path); ok {
						files = append(files, supervisorSkillFile{path: path, root: root})
						found = true
					}
				} else if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
					files = append(files, supervisorSkillFile{path, root, rel})
					found = true
				}
			case entry.IsDir():
				leaves := make(map[string]string)
				for _, path := range appendCoreReferenceLeaves(root, filepath.Join(rel, "references"), nil, leaves) {
					files = append(files, supervisorSkillFile{path, root, leaves[path]})
					found = true
				}
			}
		}
		return found
	}

	if coreRoot != "" {
		collect(coreRoot, skills, true)
	}

	userLayerDir, repoLayerDir := supervisorOverlayDirs(cfg)
	for _, layer := range overlay.UserLayers(userLayerDir, repoLayerDir) {
		if collect(layer.Root, "skills", false) {
			if info, err := os.Lstat(filepath.Join(layer.Root, "overlay.toml")); err == nil && info.Mode().IsRegular() {
				files = append(files, supervisorSkillFile{filepath.Join(layer.Root, "overlay.toml"), layer.Root, "overlay.toml"})
			}
		}
	}

	// A disabled plugin is not part of the surface a supervisor reads, so its
	// edits are not a notice.
	for _, plugin := range cfg.Supervisor.Plugins {
		if !plugin.Enabled || strings.TrimSpace(plugin.Skill) == "" {
			continue
		}
		path, ok := fspath.ExpandUser(plugin.Skill)
		if !ok {
			continue
		}
		if !filepath.IsAbs(path) {
			// A relative skill path has no meaning outside a repository;
			// resolving it against the CWD would fingerprint the wrong file.
			if cfg.RepoRoot == "" {
				continue
			}
			path = filepath.Join(cfg.RepoRoot, path)
		}
		path = filepath.Clean(path)
		if isFile, _ := fspath.IsRegularFile(path); !isFile {
			continue
		}
		if !slices.ContainsFunc(files, func(f supervisorSkillFile) bool { return f.path == path }) {
			files = append(files, supervisorSkillFile{path: path})
		}
	}
	if len(files) == 0 {
		return "", nil
	}
	slices.SortFunc(files, func(a, b supervisorSkillFile) int { return strings.Compare(a.path, b.path) })

	sha := sha256.New()
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.path)
		var data []byte
		var err error
		if f.rel == "" {
			data, err = readRegularFile(f.path)
		} else {
			data, err = readCoreReference(f.root, f.rel)
		}
		if err != nil {
			data = []byte(fmt.Sprintf("<unreadable: %v>", err))
		}
		sha.Write([]byte(f.path))
		sha.Write(data)
		sha.Write([]byte{0})
	}
	return hex.EncodeToString(sha.Sum(nil)), paths
}

// supervisorOverlayDirs names the two user overlay layers for
// overlay.UserLayers; blank skips a layer. A home that cannot be resolved
// drops the user layers rather than the tick.
func supervisorOverlayDirs(cfg config.Config) (userLayerDir, repoLayerDir string) {
	if cfg.RepoRoot == "" {
		if home, ok := fspath.ExpandUser("~"); ok {
			return config.UserLayout(home).UserLayerDir, ""
		}
		return "", ""
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		if home, ok := fspath.ExpandUser("~"); ok {
			return config.UserLayout(home).UserLayerDir, ""
		}
		return "", ""
	}
	return layout.UserLayerDir, layout.RepoLayerDir
}

func actualPaths(paths []string, reads map[string]string) []string {
	actual := slices.Clone(paths)
	for i, path := range actual {
		if replacement, ok := reads[path]; ok {
			actual[i] = replacement
		}
	}
	slices.Sort(actual)
	return actual
}

// resolvePaths expands ".lotan/" patterns under coreRoot, ".beads/formulas/"
// patterns under formulasDir, and all other patterns under root.
func resolvePaths(root, coreRoot, formulasDir string, patterns []string, _ bool) ([]string, map[string]string) {
	var core, formulas, repo []string
	for _, pattern := range patterns {
		switch {
		case isLotanCorePattern(pattern):
			core = append(core, pattern)
		case isFormulaPattern(pattern):
			if rel, ok := formulaPatternRel(pattern); ok {
				formulas = append(formulas, rel)
			}
		default:
			repo = append(repo, pattern)
		}
	}
	paths := Expand(root, repo)
	for _, group := range []struct {
		dir      string
		patterns []string
	}{
		{coreRoot, core},
		{formulasDir, formulas},
	} {
		if group.dir == "" || len(group.patterns) == 0 {
			continue
		}
		for _, p := range Expand(group.dir, group.patterns) {
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	slices.Sort(paths)
	return paths, make(map[string]string)
}

// isLotanCorePattern reports whether a prompt pattern names the .lotan/ core
// suite under coreRoot.
func isLotanCorePattern(pattern string) bool {
	p := strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	return strings.HasPrefix(p, ".lotan/") || p == ".lotan"
}

// isFormulaPattern reports whether a prompt pattern names .beads/formulas/.
func isFormulaPattern(pattern string) bool {
	p := strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	return strings.HasPrefix(p, ".beads/formulas/") || p == ".beads/formulas"
}

// formulaPatternRel strips the ".beads/formulas/" prefix for matching under
// formulasDir.
func formulaPatternRel(pattern string) (string, bool) {
	p := strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	rel, ok := strings.CutPrefix(p, ".beads/formulas/")
	return rel, ok && rel != ""
}

// withCoreReferences adds immediate leaves owned by a selected core body
// (lotan-scheduler and lotan-research references) and follows absolute
// references below coreRoot (<coreRoot>/.lotan/<rel>) found in watched files.
func withCoreReferences(root string, paths []string, reads map[string]string) ([]string, map[string]string) {
	leaves := make(map[string]string)
	if root == "" {
		slices.Sort(paths)
		return paths, leaves
	}
	cleanRoot := filepath.Clean(root)
	for _, stem := range []string{"lotan-scheduler", "lotan-research"} {
		body := filepath.Join(cleanRoot, fspath.AppDirName, "skills", stem+".md")
		if !slices.Contains(paths, body) {
			continue
		}
		if _, replaced := reads[body]; replaced {
			continue
		}
		dir := filepath.Join(fspath.AppDirName, "skills", stem, "references")
		paths = appendCoreReferenceLeaves(cleanRoot, dir, paths, leaves)
	}
	paths = appendAbsoluteCoreReferences(cleanRoot, paths, reads, leaves)
	slices.Sort(paths)
	return paths, leaves
}

// appendAbsoluteCoreReferences scans each watched file for absolute references
// below coreRoot (<coreRoot>/.lotan/<rel>) and adds each existing regular
// non-symlink file to paths and leaves.
func appendAbsoluteCoreReferences(coreRoot string, paths []string, reads, leaves map[string]string) []string {
	prefix := strings.TrimRight(filepath.ToSlash(coreRoot), "/") + "/" + fspath.AppDirName + "/"
	corePrefix := fspath.AppDirName + string(filepath.Separator)
	initial := slices.Clone(paths)
	for _, p := range initial {
		readPath := p
		if actual, ok := reads[p]; ok {
			readPath = actual
		}
		data, err := readRegularFile(readPath)
		if err != nil {
			continue
		}
		text := string(data)
		for offset := 0; offset < len(text); {
			idx := strings.Index(text[offset:], prefix)
			if idx < 0 {
				break
			}
			start := offset + idx
			offset = start + len(prefix)
			if start > 0 && isCoreRefPrefixByte(text[start-1]) {
				continue
			}
			end := offset
			for end < len(text) && isCoreRefTokenByte(text[end]) {
				end++
			}
			tail := strings.TrimRight(text[offset:end], ".,:;)")
			if tail == "" {
				continue
			}
			rel := filepath.Clean(filepath.Join(fspath.AppDirName, filepath.FromSlash(tail)))
			if !strings.HasPrefix(rel, corePrefix) {
				continue
			}
			if !checkCoreReferenceFile(coreRoot, rel) {
				continue
			}
			absPath := filepath.Join(coreRoot, rel)
			if !slices.Contains(paths, absPath) {
				paths = append(paths, absPath)
				leaves[absPath] = rel
			}
		}
	}
	return paths
}

func isCoreRefPrefixByte(b byte) bool {
	return b == '/' || b == '.' || b == '_' || b == '-' || b == '~' || b == '$' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isCoreRefTokenByte(b byte) bool {
	return b == '/' || b == '.' || b == '_' || b == '-' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func checkCoreReferenceFile(root, rel string) bool {
	dir, err := openCoreReferenceDir(root, filepath.Dir(rel))
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	var stat unix.Stat_t
	err = unix.Fstatat(int(dir.Fd()), filepath.Base(rel), &stat, unix.AT_SYMLINK_NOFOLLOW)
	return err == nil && stat.Mode&unix.S_IFMT == unix.S_IFREG
}

// appendCoreReferenceLeaves enumerates one selected companion directory.
func appendCoreReferenceLeaves(root, dir string, paths []string, leaves map[string]string) []string {
	f, err := openCoreReferenceDir(root, dir)
	if err != nil {
		return paths
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return paths
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") || !entry.Type().IsRegular() {
			continue
		}
		var stat unix.Stat_t
		err := unix.Fstatat(int(f.Fd()), entry.Name(), &stat, unix.AT_SYMLINK_NOFOLLOW)
		if err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		rel := filepath.Join(dir, entry.Name())
		path := filepath.Join(root, rel)
		if slices.Contains(paths, path) {
			continue
		}
		paths = append(paths, path)
		leaves[path] = rel
	}
	return paths
}

// openCoreReferenceDir walks the fixed companion path without following links.
func openCoreReferenceDir(root, rel string) (*os.File, error) {
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		next, e := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), rel), nil
}

func readCoreReference(root, rel string) (_ []byte, err error) {
	dir, err := openCoreReferenceDir(root, filepath.Dir(rel))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(rel), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), rel)
	defer func() { err = errors.Join(err, file.Close()) }()
	return readOpenRegularFile(file, rel)
}

// Expand resolves a list of repo-relative paths or globs to the files they
// name, sorted.
//
// A pattern that matches nothing contributes nothing and is NOT an error: a
// prompt file being DELETED is a change to the prompt like any other, and it
// reaches the digest through the set shrinking; refusing to resolve would
// turn a real, notifiable change into a broken tick instead.
//
// An UNUSABLE pattern is skipped rather than raised, as defence in depth
// rather than as the first line: config.RequireUsablePatterns refuses one at
// load, so it cannot arrive from a config FILE — but a config.Config built in
// code never passes the loader, and this runs inside every tick. A typo that
// reached here would otherwise stop the fleet reconciling entirely, which is
// a far worse failure than watching one file fewer. This is also where the
// degenerate-pattern case described in the package doc comment is declined:
// fspath.Glob refuses "." and "./" as empty patterns, and it is skipped here
// exactly like any other unusable pattern.
func Expand(repoRoot string, patterns []string) []string {
	found := make(map[string]struct{}, len(patterns))
	for _, pattern := range patterns {
		// fspath.Glob (this package's one dependency for matching)
		// deliberately does NOT trim its own pattern argument — see its doc
		// comment — so the caller is the one place the trim has to happen.
		// Skipping it here would silently miss a real file whose pattern
		// arrived padded with whitespace.
		text := strings.TrimSpace(pattern)
		if text == "" {
			continue
		}
		if filepath.IsAbs(text) {
			// Deliberately allowed: an instruction file kept outside the
			// repo is unusual but not wrong, and silently ignoring it would
			// be worse than watching it. Kept iff it is an existing regular
			// file; either way the pattern is fully handled here and never
			// reaches fspath.Glob, which refuses an absolute pattern.
			//
			// The path is cleaned first so a "brief.md/" spelling still reads
			// as a file. The error is deliberately discarded here (an
			// unstattable absolute path is simply not a file we can watch),
			// and deliberately NOT discarded in the glob branch below.
			clean := filepath.Clean(text)
			if isFile, _ := fspath.IsRegularFile(clean); isFile {
				found[clean] = struct{}{}
			}
			continue
		}
		matches, err := fspath.Glob(repoRoot, text)
		if err != nil {
			// Every error fspath.Glob can return (absolute, empty or malformed
			// pattern) is skipped, never propagated: an unusable pattern costs
			// one watched file, never the tick.
			continue
		}
		// ONE PATTERN'S MATCHES ARE STAGED, NOT ADDED AS THEY RESOLVE:
		// nothing this pattern matched is kept until every one of its
		// matches has been tested.
		staged := make([]string, 0, len(matches))
		for _, match := range matches {
			// The same primitive the absolute branch above uses. A directory,
			// a FIFO, a socket, a device node, or a match that vanished
			// between the list and the stat is not a prompt. A glob CAN match
			// every one of those: "*.md" names a unix socket called s.md as
			// readily as a document.
			isFile, statErr := fspath.IsRegularFile(match)
			if statErr != nil {
				// THE WHOLE PATTERN GOES, not just this match: dropping only
				// the offender would make the watched set depend on which
				// match happened to be unstattable (e.g. a.md beside
				// locked/b.md with locked at mode 0444 yields nothing).
				staged = nil
				break
			}
			if !isFile {
				continue
			}
			staged = append(staged, match)
		}
		for _, match := range staged {
			found[match] = struct{}{}
		}
	}

	paths := make([]string, 0, len(found))
	for path := range found {
		paths = append(paths, path)
	}
	// Sorted byte-wise: the order is deterministic, and a repo holding both
	// "a-1.md" and "a/b.md" lists "a-1.md" first ('-' is 0x2D, '/' is 0x2F).
	slices.Sort(paths)
	return paths
}

// Digest is a content hash over a set of files plus a list of literal
// strings, in that order.
//
// CONTENT, NOT MTIME: a formatter that rewrites a file byte-for-byte, or a
// checkout that restores one, must not read as a change. Paths are hashed
// alongside their bytes so that a file appearing or disappearing moves the
// hash even when the remaining bytes are identical — including an appearing
// EMPTY file, which contributes its path but no content bytes and still
// moves the hash because the path was hashed at all.
//
// paths is re-sorted here (byte-wise) regardless of whether the caller already
// sorted it, so Digest's contract does not depend on Expand's. The sort runs
// on a clone, so a caller's own slice is never reordered underneath it.
func Digest(paths []string, extras []string) string {
	return digest(paths, extras, nil, "", nil)
}

func digest(paths []string, extras []string, reads map[string]string, root string, leaves map[string]string) string {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)

	sha := sha256.New()
	for _, path := range sorted {
		sha.Write([]byte(path))
		readPath := path
		if actual, ok := reads[path]; ok {
			readPath = actual
		}
		var data []byte
		var err error
		if rel, ok := leaves[path]; ok {
			data, err = readCoreReference(root, rel)
		} else {
			data, err = readRegularFile(readPath)
		}
		if err != nil {
			// Vanished mid-scan: treated as a change, not swallowed. The
			// exact wording is not pinned — see the package doc comment's
			// "A FAILED READ IS FOLDED INTO THE HASH".
			data = []byte(fmt.Sprintf("<unreadable: %v>", err))
		}
		sha.Write(data)
		sha.Write([]byte{0})
	}
	for _, extra := range extras {
		sha.Write([]byte(extra))
		sha.Write([]byte{0})
	}
	return hex.EncodeToString(sha.Sum(nil))
}

// maxDigestBytes is the most readRegularFile will read from any one watched
// file. See its doc comment for why there is a cap at all and why it sits
// here rather than somewhere plausible-looking.
const maxDigestBytes = 16 << 20 // 16 MiB

// readRegularFile is os.ReadFile with the two guarantees os.ReadFile does not
// give: it never blocks, and it never reads without end.
//
// See the package doc comment's "HARDENING AGAINST HANGS AND UNBOUNDED READS"
// for the argument; the mechanism is here.
//
// O_NONBLOCK is what makes the open itself safe. Opening a FIFO for reading
// BLOCKS in open(2) until a writer appears — there is nothing to time out,
// no partial result, and no way to notice from the caller: Resolve simply
// never returns and the tick never completes. O_NONBLOCK makes that open
// succeed immediately, and the fstat that follows then refuses the thing on
// the grounds it is not a regular file. On a regular file O_NONBLOCK has no
// effect whatsoever, which is why this costs nothing in the case that
// actually happens.
//
// The check is on the OPEN DESCRIPTOR (File.Stat, i.e. fstat) rather than on
// the path, because a check on the path would be the very race this exists to
// close: Expand already established that the path was a regular file, and the
// only way it can be something else by now is that it was REPLACED in
// between.
//
// maxDigestBytes is the SECOND half of "never without end", and the half the
// regular-file test does not cover: a regular file can be any size at all,
// and this runs over every matched file on EVERY tick. A pattern like
// ".agents/**/*.md" matches whatever an agent lands in the repo, so the file
// that trips it is repo content, not an exotic device node.
//
// IT REFUSES, IT DOES NOT TRUNCATE. A truncating read would silently hash a
// prefix, so two schedulers with different caps — or the same scheduler
// before and after this line changed — would agree on a digest for files
// whose tails differ. Refusing folds the "<unreadable: ...>" marker in
// instead, which is a value that changes when the file changes.
//
// THE CAP IS ON BYTES READ, NOT ON THE fstat SIZE, and that is deliberate
// rather than a shortcut. st_size is a claim about a regular file, not a
// measurement of it: every readable file under /proc reports 0 and yields
// content (pinned by
// TestReadRegularFileReadsASizeZeroRegularFileThatHasContent). A cap on
// st_size would therefore bound the ALLOCATION only for files that report
// their length honestly, which is the set that was never the worry. This
// spelling bounds it unconditionally. It is a design argument rather than a
// tested one — no portable fixture reports a small size and yields more than
// 16 MiB — and that test says so in as many words.
//
// 16 MiB is chosen to make the cap unreachable in practice rather than merely
// unlikely — it is three orders of magnitude above the largest prompt document
// in this repo, and nothing that big is a document anybody wrote for an agent
// to read. A cap tight enough to trip on real content would be the wrong
// trade; this one buys a bounded allocation.
func readRegularFile(path string) (_ []byte, err error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	return readOpenRegularFile(file, path)
}

func readOpenRegularFile(file *os.File, path string) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file (mode %s)", path, info.Mode())
	}

	// One byte past the cap, so a file exactly AT it is read whole and the
	// one byte over is distinguishable from it.
	data, err := io.ReadAll(io.LimitReader(file, maxDigestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDigestBytes {
		return nil, fmt.Errorf("%s: larger than the %d-byte read cap", path, maxDigestBytes)
	}
	return data, nil
}
