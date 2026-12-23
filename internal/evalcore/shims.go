package evalcore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ResolvedTool is a host tool resolved to its concrete executable: never a
// mise shim, which breaks under a trial's private HOME.
type ResolvedTool struct {
	// Name is the name (or path) asked for.
	Name string
	// Path is the concrete executable, symlinks resolved.
	Path string
	// BinDir is the directory a PATH entry needs to find Name: the directory
	// of the concrete (pre-symlink) executable.
	BinDir string
	// InstallRoot is the tree (or, for a lone binary, the file) a sandbox
	// exposes read-only so the tool runs: a versioned install prefix such as
	// .../installs/<tool>/<version>, else the executable itself.
	InstallRoot string
	// Interpreter is the resolved shebang interpreter of a script tool
	// (node for pi), nil for a binary.
	Interpreter *ResolvedTool

	lexRoot string // installRoot of the pre-symlink executable
}

// mounts are the host paths a sandbox exposes so the tool and its
// interpreter run: each install root, plus the install root of the lexical
// executable when a symlinked prefix (mise's "latest") leads to it.
func (t ResolvedTool) mounts() []string {
	var out []string
	for c := &t; c != nil; c = c.Interpreter {
		out = append(out, c.InstallRoot)
		if c.lexRoot != "" && c.lexRoot != c.InstallRoot {
			out = append(out, c.lexRoot)
		}
	}
	return out
}

// binDirs are the PATH entries the tool and its interpreter need.
func (t ResolvedTool) binDirs() []string {
	var out []string
	for c := &t; c != nil; c = c.Interpreter {
		out = append(out, c.BinDir)
	}
	return out
}

type toolResult struct {
	tool ResolvedTool
	err  error
}

// toolCache holds every resolution (success or failure) for the process
// lifetime, keyed by name and host PATH, so mise runs once per tool.
var toolCache sync.Map

const miseWhichTimeout = 10 * time.Second

// ResolveTool finds name on the host PATH (or takes it as a path when it
// holds a separator), resolves a mise shim through `mise which` and every
// symlink to the concrete executable, and resolves a script's shebang
// interpreter the same way. Results are cached per name and host PATH.
func ResolveTool(name string) (ResolvedTool, error) {
	return resolveTool(name, 0)
}

func resolveTool(name string, depth int) (ResolvedTool, error) {
	key := name + "\x00" + os.Getenv("PATH")
	if v, ok := toolCache.Load(key); ok {
		r := v.(toolResult)
		return r.tool, r.err
	}
	t, err := lookupTool(name, depth)
	toolCache.Store(key, toolResult{t, err})
	return t, err
}

func lookupTool(name string, depth int) (ResolvedTool, error) {
	if name == "" {
		return ResolvedTool{}, errors.New("empty tool name")
	}
	found, err := exec.LookPath(name)
	if err != nil {
		return ResolvedTool{}, err
	}
	if found, err = filepath.Abs(found); err != nil {
		return ResolvedTool{}, err
	}
	if isMiseShim(found) {
		if found, err = miseWhich(filepath.Base(found)); err != nil {
			return ResolvedTool{}, fmt.Errorf("resolve mise shim %s: %w", name, err)
		}
	}
	real, err := filepath.EvalSymlinks(found)
	if err != nil {
		return ResolvedTool{}, err
	}
	t := ResolvedTool{Name: name, Path: real, BinDir: filepath.Dir(found), InstallRoot: installRoot(real)}
	if found != real {
		// A lone symlinked binary exposes the link itself.
		t.lexRoot = installRoot(found)
	}
	if interp := shebangInterpreter(real); interp != "" && depth < 2 {
		it, err := resolveTool(interp, depth+1)
		if err != nil {
			return ResolvedTool{}, fmt.Errorf("interpreter %s of %s: %w", interp, name, err)
		}
		t.Interpreter = &it
	}
	return t, nil
}

// isMiseShim reports whether p sits in a mise shims directory.
func isMiseShim(p string) bool {
	dir := filepath.Dir(p)
	if d := os.Getenv("MISE_SHIMS_DIR"); d != "" && filepath.Clean(d) == dir {
		return true
	}
	if strings.Contains(filepath.ToSlash(p), "/mise/shims/") {
		return true
	}
	if filepath.Base(dir) == "shims" {
		_, err := exec.LookPath("mise")
		return err == nil
	}
	return false
}

// miseWhich asks mise, under the host environment, for the concrete
// executable behind a shim.
func miseWhich(tool string) (string, error) {
	mise, err := exec.LookPath("mise")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), miseWhichTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, mise, "which", tool).Output()
	if err != nil {
		return "", fmt.Errorf("mise which %s: %w", tool, err)
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) || isMiseShim(p) {
		return "", fmt.Errorf("mise which %s: unusable path %q", tool, p)
	}
	return p, nil
}

// shebangInterpreter is the interpreter a script's #! line runs: the program
// /usr/bin/env is asked to find, or the absolute interpreter path. A binary
// has none.
func shebangInterpreter(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	rest, ok := strings.CutPrefix(line, "#!")
	if !ok {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	if filepath.Base(fields[0]) != "env" {
		return fields[0]
	}
	for _, f := range fields[1:] {
		if !strings.HasPrefix(f, "-") && !strings.Contains(f, "=") {
			return f
		}
	}
	return ""
}

// installRoot is the tree a sandbox exposes for the executable at p: the
// <tool>/<version> prefix of a mise/asdf "installs" or Homebrew "Cellar"
// layout, a Nix store entry, the parent of bin under /opt or /usr/local,
// else p itself. It is never "/" or the real home directory.
func installRoot(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i, seg := range parts {
		switch {
		case (seg == "installs" || seg == "Cellar") && i+3 < len(parts):
			return filepath.FromSlash(strings.Join(parts[:i+3], "/"))
		case seg == "store" && i > 0 && parts[i-1] == "nix" && i+2 < len(parts):
			return filepath.FromSlash(strings.Join(parts[:i+2], "/"))
		}
	}
	dir := filepath.Dir(p)
	if filepath.Base(dir) == "bin" {
		parent := filepath.Dir(dir)
		for _, base := range []string{"/opt", "/usr/local"} {
			if parent != base && within(parent, base) {
				return parent
			}
		}
	}
	return p
}

// helperTools are resolved best-effort for every trial: a trial's agent
// and graders commonly need them, and a mise shim of any of them is broken
// under the scratch HOME.
var helperTools = []string{"sh", "go", "git", "lotan", "buf", "node"}

// toolset is a trial's resolved tools.
type toolset struct {
	tools []ResolvedTool
}

// resolveTools resolves names best-effort, skipping what is absent.
func resolveTools(names ...string) toolset {
	var ts toolset
	for _, n := range names {
		if t, err := ResolveTool(n); err == nil {
			ts.tools = append(ts.tools, t)
		}
	}
	return ts
}

func (ts toolset) mounts() []string {
	var out []string
	for _, t := range ts.tools {
		for _, m := range t.mounts() {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// resolvedPATH is the tools' bin directories ahead of the host PATH, with
// every mise shims directory dropped.
func (ts toolset) resolvedPATH(host string) string {
	var out []string
	add := func(d string) {
		if d != "" && !slices.Contains(out, d) && !isMiseShimDir(d) {
			out = append(out, d)
		}
	}
	for _, t := range ts.tools {
		for _, d := range t.binDirs() {
			add(d)
		}
	}
	for _, d := range filepath.SplitList(host) {
		add(d)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func isMiseShimDir(d string) bool {
	if m := os.Getenv("MISE_SHIMS_DIR"); m != "" && filepath.Clean(m) == filepath.Clean(d) {
		return true
	}
	return strings.HasSuffix(filepath.ToSlash(filepath.Clean(d)), "/mise/shims")
}

// within reports whether p is base or inside it.
func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// lookPathEnv is name found on the PATH of env (not this process's PATH,
// which exec.Command would search and which may hold mise shims); a name
// with a separator, or one not found, is returned as is.
func lookPathEnv(name string, env []string) string {
	if strings.ContainsRune(name, filepath.Separator) {
		return name
	}
	var path string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			continue
		}
		p := filepath.Join(d, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	return name
}
