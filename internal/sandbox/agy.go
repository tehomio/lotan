package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

const (
	// AgyGeminiDirEnv and AgyAppDataDirEnv are exported via WrapResult.EnvOverrides
	// by the macOS sandbox-exec backend when Spec.Harness == "agy" so callers
	// (such as acp_runner and the subagent broker) can pass --gemini-dir and
	// --app-data-dir without mutating non-agy probe argvs.
	AgyGeminiDirEnv  = "LOTAN_AGY_GEMINI_DIR"
	AgyAppDataDirEnv = "LOTAN_AGY_APP_DATA_DIR"

	geminiRootRel             = ".gemini"
	agyAppDataRel             = "antigravity-cli"
	agyConfigRel              = "config"
	agySeatbeltStageDirPrefix = "agy-gemini-*"
	piRootRel                 = ".pi"
	piAuthRel                 = "agent/auth.json"
)

// agyAppDataROEntries are the read-only host entries staged under
// <HomeDir>/.gemini/antigravity-cli. Everything else under host
// ~/.gemini/antigravity-cli (conversations/, brain/, conversation_summaries.db*,
// history.jsonl, mcp_oauth_tokens.json*, daemon/, persistent_terminals/, log/,
// annotations/) stays hidden.
var agyAppDataROEntries = []string{
	"antigravity-oauth-token-unified",
	"installation_id",
	"bin",
	"builtin",
}

// agyConfigROEntries are the read-only host entries staged under
// <HomeDir>/.gemini/config. Everything else (notably mcp_config.json) stays hidden.
var agyConfigROEntries = []string{
	"plugins/lotan",
	"config.json",
	"skills.json",
}

// agyEntry is one validated read-only host entry staged for an agy sandbox.
type agyEntry struct {
	rel      string // relative to <HomeDir>/.gemini
	hostPath string // canonical host path (verified inside ~/.gemini and outside private roots)
	destPath string // destination path under canonical(<HomeDir>/.gemini)
	isDir    bool
}

// agyPlan is the validated confinement plan for a Spec with Harness == "agy".
type agyPlan struct {
	geminiRoot       string
	appDataDir       string
	appDataCanonical string
	entries          []agyEntry
	piRoot           string
	piAuth           string
}

func isAgyHarness(harness string) bool {
	return harness == config.WorkerHarnessAgy
}

// buildAgyPlan validates AgyAppDataDir and resolves the read-only allowlist
// under <HomeDir>/.gemini (and optionally ~/.pi/agent/auth.json when
// AllowPiFailover is true). Missing allowlist entries are skipped; symlinks
// escaping ~/.gemini (or ~/.pi), pointing into private roots (~/.lotan,
// ~/.shachar), targeting server token files, or dangling are refused.
func buildAgyPlan(spec Spec) (agyPlan, error) {
	rawGemini := filepath.Join(spec.HomeDir, geminiRootRel)
	privRoots := canonicalRoots(spec.HomeDir)
	tokens := withResolved(specTokenPaths(spec))

	geminiRoot, err := validateAgyGeminiRoot(rawGemini, privRoots, tokens)
	if err != nil {
		return agyPlan{}, err
	}
	appDataDir, appDataCanonical, err := validateAgyAppDataDir(spec, geminiRoot, tokens)
	if err != nil {
		return agyPlan{}, err
	}

	plan := agyPlan{
		geminiRoot:       geminiRoot,
		appDataDir:       appDataDir,
		appDataCanonical: appDataCanonical,
	}

	rels := make([]string, 0, len(agyAppDataROEntries)+len(agyConfigROEntries))
	for _, name := range agyAppDataROEntries {
		rels = append(rels, filepath.Join(agyAppDataRel, name))
	}
	for _, name := range agyConfigROEntries {
		rels = append(rels, filepath.Join(agyConfigRel, name))
	}
	for _, rel := range rels {
		rawPath := filepath.Join(rawGemini, rel)
		entry, ok, err := validateAgyStagedEntry(rawPath, rel, geminiRoot, privRoots, tokens)
		if err != nil {
			return agyPlan{}, err
		}
		if ok {
			plan.entries = append(plan.entries, entry)
		}
	}

	if spec.AllowPiFailover {
		piRoot, piAuth, err := validateAgyPiAuth(spec.HomeDir, privRoots, tokens)
		if err != nil {
			return agyPlan{}, err
		}
		plan.piRoot = piRoot
		plan.piAuth = piAuth
	}

	return plan, nil
}

func validateAgyGeminiRoot(rawGemini string, privRoots, tokens []string) (string, error) {
	info, err := os.Lstat(rawGemini)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errs.Configf("[worker.sandbox] agy harness requires host %s to exist; refusing to run", rawGemini)
		}
		return "", errs.Configf("[worker.sandbox] cannot inspect %s: %v", rawGemini, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(rawGemini)
		if err != nil {
			return "", errs.Configf("[worker.sandbox] %s is a broken symlink; refusing", rawGemini)
		}
		if insideAny(resolved, privRoots) {
			return "", errs.Configf("[worker.sandbox] %s points into a private app root; refusing", rawGemini)
		}
		for _, t := range tokens {
			if within(resolved, t) || within(t, resolved) {
				return "", errs.Configf("[worker.sandbox] %s would expose a server token; refusing", rawGemini)
			}
		}
		return resolved, nil
	}
	return canonical(rawGemini), nil
}

func validateAgyAppDataDir(spec Spec, geminiRoot string, tokens []string) (string, string, error) {
	raw := spec.AgyAppDataDir
	if strings.TrimSpace(raw) == "" {
		return "", "", errs.Configf("[worker.sandbox] agy harness requires an absolute AgyAppDataDir; refusing to run unconfined")
	}
	if hasControl(raw) {
		return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q contains control characters", raw)
	}
	if !filepath.IsAbs(raw) {
		return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q must be absolute", raw)
	}
	appDataDir := filepath.Clean(raw)

	homes := withResolved([]string{spec.HomeDir})
	geminiForms := withResolved([]string{filepath.Join(spec.HomeDir, geminiRootRel), geminiRoot})
	sensPaths := withResolved(sensitivePaths(spec))
	privRoots := withResolved(privateRoots(spec.HomeDir))
	stateRuns := withResolved([]string{spec.StateRunDir})
	for _, v := range withResolved([]string{appDataDir}) {
		if v == string(filepath.Separator) {
			return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q cannot be the filesystem root", raw)
		}
		for _, h := range homes {
			if within(h, v) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q cannot be or enclose HomeDir", raw)
			}
		}
		for _, g := range geminiForms {
			if within(v, g) || within(g, v) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q must be isolated from host ~/.gemini", raw)
			}
		}
		for _, s := range sensPaths {
			if within(v, s) || within(s, v) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q overlaps sensitive path %s; refusing", raw, s)
			}
		}
		for _, pr := range privRoots {
			if within(pr, v) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q cannot be or enclose private app root %s", raw, pr)
			}
			if within(v, pr) && (len(stateRuns) == 0 || !insideAny(v, stateRuns)) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q inside private app root %s must stay within StateRunDir", raw, pr)
			}
		}
		for _, t := range tokens {
			if within(v, t) || within(t, v) {
				return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q would expose a server token; refusing", raw)
			}
		}
	}

	info, err := os.Lstat(appDataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.MkdirAll(appDataDir, 0o700); mkErr != nil {
				return "", "", errs.Configf("[worker.sandbox] cannot create AgyAppDataDir %q: %v", appDataDir, mkErr)
			}
		} else {
			return "", "", errs.Configf("[worker.sandbox] cannot inspect AgyAppDataDir %q: %v", appDataDir, err)
		}
	} else {
		if info.Mode()&fs.ModeSymlink != 0 {
			return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q must not be a symlink", appDataDir)
		}
		if !info.IsDir() {
			return "", "", errs.Configf("[worker.sandbox] AgyAppDataDir %q is not a directory", appDataDir)
		}
	}
	resolved, err := filepath.EvalSymlinks(appDataDir)
	if err != nil {
		return "", "", errs.Configf("[worker.sandbox] cannot resolve AgyAppDataDir %q: %v", appDataDir, err)
	}
	return appDataDir, resolved, nil
}

func validateAgyStagedEntry(rawPath, rel, geminiRoot string, privRoots, tokens []string) (agyEntry, bool, error) {
	if _, err := os.Lstat(rawPath); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return agyEntry{}, false, nil
		}
		// An intermediate component may be missing or a non-directory; skip
		// missing subtrees but fail on unexpected permission/symlink errors.
		if _, statErr := os.Stat(rawPath); errors.Is(statErr, os.ErrNotExist) {
			return agyEntry{}, false, nil
		}
		return agyEntry{}, false, errs.Configf("[worker.sandbox] cannot inspect agy staged entry %q: %v", rawPath, err)
	}
	resolved, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return agyEntry{}, false, errs.Configf("[worker.sandbox] agy staged entry %q cannot be resolved: %v", rawPath, err)
	}
	if insideAny(resolved, privRoots) {
		return agyEntry{}, false, errs.Configf("[worker.sandbox] agy staged entry %q points into a private app root; refusing", rawPath)
	}
	if !within(resolved, geminiRoot) {
		return agyEntry{}, false, errs.Configf("[worker.sandbox] agy staged entry %q escapes %s; refusing", rawPath, geminiRoot)
	}
	for _, t := range tokens {
		if within(resolved, t) || within(t, resolved) {
			return agyEntry{}, false, errs.Configf("[worker.sandbox] agy staged entry %q would expose a server token; refusing", rawPath)
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return agyEntry{}, false, errs.Configf("[worker.sandbox] cannot stat agy staged entry %q: %v", rawPath, err)
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return agyEntry{}, false, errs.Configf("[worker.sandbox] agy staged entry %q is neither a regular file nor a directory", rawPath)
	}
	return agyEntry{
		rel:      rel,
		hostPath: resolved,
		destPath: filepath.Join(geminiRoot, rel),
		isDir:    info.IsDir(),
	}, true, nil
}

func validateAgyPiAuth(homeDir string, privRoots, tokens []string) (piRoot, piAuth string, err error) {
	rawPiRoot := filepath.Join(homeDir, piRootRel)
	rawPiAuth := filepath.Join(rawPiRoot, piAuthRel)
	if _, err := os.Lstat(rawPiAuth); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return "", "", nil
		}
		if _, statErr := os.Stat(rawPiAuth); errors.Is(statErr, os.ErrNotExist) {
			return "", "", nil
		}
		return "", "", errs.Configf("[worker.sandbox] cannot inspect pi failover auth %q: %v", rawPiAuth, err)
	}
	piRoot = canonical(rawPiRoot)
	resolved, err := filepath.EvalSymlinks(rawPiAuth)
	if err != nil {
		return "", "", errs.Configf("[worker.sandbox] pi failover auth %q cannot be resolved: %v", rawPiAuth, err)
	}
	if insideAny(resolved, privRoots) {
		return "", "", errs.Configf("[worker.sandbox] pi failover auth %q points into a private app root; refusing", rawPiAuth)
	}
	if !within(resolved, piRoot) {
		return "", "", errs.Configf("[worker.sandbox] pi failover auth %q escapes %s; refusing", rawPiAuth, piRoot)
	}
	for _, t := range tokens {
		if within(resolved, t) || within(t, resolved) {
			return "", "", errs.Configf("[worker.sandbox] pi failover auth %q would expose a server token; refusing", rawPiAuth)
		}
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", errs.Configf("[worker.sandbox] pi failover auth %q must be a regular file", rawPiAuth)
	}
	return piRoot, resolved, nil
}

// appendBwrapAgy mounts an isolated 0700 tmpfs over ~/.gemini, binds the
// writable AgyAppDataDir at ~/.gemini/antigravity-cli, overlays the validated
// read-only host allowlist behind 0700 ancestors, and (when AllowPiFailover is
// set and ~/.pi/agent/auth.json exists) re-exposes ~/.pi/agent/auth.json
// strictly read-only inside the masked ~/.pi tmpfs.
func appendBwrapAgy(args []string, plan agyPlan) []string {
	args = append(args, "--perms", "0700", "--tmpfs", plan.geminiRoot)
	appDataDest := filepath.Join(plan.geminiRoot, agyAppDataRel)
	args = append(args, "--bind", plan.appDataDir, appDataDest)

	dirs := privateDirs{
		roots: []string{plan.geminiRoot},
		bound: []string{appDataDest},
	}
	for _, e := range plan.entries {
		args = dirs.ancestors(args, e.destPath)
		args = append(args, "--ro-bind", e.hostPath, e.destPath)
		dirs.bound = append(dirs.bound, e.destPath)
	}
	if plan.piAuth != "" {
		piDirs := privateDirs{roots: []string{plan.piRoot}}
		piDest := filepath.Join(plan.piRoot, piAuthRel)
		args = piDirs.ancestors(args, piDest)
		args = append(args, "--ro-bind", plan.piAuth, piDest)
	}
	return args
}

// stageSeatbeltAgy creates a fresh per-Wrap 0700 Seatbelt symlink staging root
// under StateRunDir (already rw+privateRW) or host.TempDir (already rw),
// pointing only at the validated read-only host allowlist entries with zero
// secret bytes copied. The staging root is never reused across spawns and is
// torn down only via os.RemoveAll, which unlinks without following symlinks.
// If neither parent is available, it fails closed rather than adding an
// explicit Seatbelt grant for an agent-writable path.
func stageSeatbeltAgy(spec Spec, host Host, plan agyPlan) (geminiDir, appDataDir string, cleanup func(), err error) {
	var parent string
	switch {
	case spec.StateRunDir != "":
		parent = filepath.Clean(spec.StateRunDir)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", "", noop, errs.Configf("[worker.sandbox] cannot create agy staging parent %q: %v", parent, err)
		}
	case host.TempDir != "":
		parent = filepath.Clean(host.TempDir)
	default:
		return "", "", noop, errs.Configf("[worker.sandbox] cannot stage agy sandbox-exec directory: neither StateRunDir nor host TempDir is available")
	}
	geminiDir, err = os.MkdirTemp(parent, agySeatbeltStageDirPrefix)
	if err != nil {
		return "", "", noop, errs.Configf("[worker.sandbox] cannot create agy staging directory: %v", err)
	}
	removeAll := func() {
		_ = os.RemoveAll(geminiDir)
	}

	appDataDir = filepath.Join(geminiDir, agyAppDataRel)
	configDir := filepath.Join(geminiDir, agyConfigRel)
	for _, dir := range []string{appDataDir, configDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			removeAll()
			return "", "", noop, errs.Configf("[worker.sandbox] cannot create agy staging directory %q: %v", dir, err)
		}
	}

	for _, e := range plan.entries {
		linkPath := filepath.Join(geminiDir, e.rel)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
			removeAll()
			return "", "", noop, errs.Configf("[worker.sandbox] cannot create agy staging parent %q: %v", filepath.Dir(linkPath), err)
		}
		if err := os.Symlink(e.hostPath, linkPath); err != nil {
			removeAll()
			return "", "", noop, errs.Configf("[worker.sandbox] cannot symlink agy staged entry %q: %v", linkPath, err)
		}
	}

	return geminiDir, appDataDir, once(removeAll), nil
}

// seatbeltAgyRules appends the Seatbelt rules for an agy sandbox:
// deny ~/.gemini by default, allow file-read-metadata on the ancestors,
// allow file-read* (never write) on exact staged entries, and optionally
// allow file-read* on ~/.pi/agent/auth.json while keeping the rest of ~/.pi
// denied.
func writeSeatbeltAgyRules(b *strings.Builder, spec Spec, plan agyPlan) {
	rawGemini := filepath.Join(spec.HomeDir, geminiRootRel)
	geminiRoots := withResolved([]string{rawGemini, plan.geminiRoot})
	writeGroup(b, "deny file-read* file-write*", rules("subpath", geminiRoots))

	ancestors := withResolved([]string{
		rawGemini,
		filepath.Join(rawGemini, agyAppDataRel),
		filepath.Join(rawGemini, agyConfigRel),
		filepath.Join(rawGemini, agyConfigRel, "plugins"),
	})
	var stagedHostPaths []string
	var stagedRules []sbRule
	for _, e := range plan.entries {
		stagedHostPaths = append(stagedHostPaths, e.hostPath)
		if e.isDir {
			stagedRules = append(stagedRules, subpaths([]string{e.hostPath})...)
		} else {
			stagedRules = append(stagedRules, literals([]string{e.hostPath})...)
		}
	}
	for _, a := range privateAncestors(withResolved(stagedHostPaths), geminiRoots) {
		if !slices.Contains(ancestors, a) {
			ancestors = append(ancestors, a)
		}
	}
	slices.Sort(ancestors)
	writeGroup(b, "allow file-read-metadata", rules("literal", ancestors))
	writeGroup(b, "allow file-read*", stagedRules)

	if plan.piAuth != "" {
		rawPi := filepath.Join(spec.HomeDir, piRootRel)
		piAncestors := withResolved([]string{
			rawPi,
			filepath.Join(rawPi, "agent"),
			plan.piRoot,
			filepath.Dir(plan.piAuth),
		})
		slices.Sort(piAncestors)
		writeGroup(b, "allow file-read-metadata", rules("literal", piAncestors))
		writeGroup(b, "allow file-read*", literals([]string{plan.piAuth}))
	}
}
