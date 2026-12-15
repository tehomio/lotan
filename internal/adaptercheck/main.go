// Package main checks and reaps generated harness adapters in a working tree.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/tiers"
)

// coreRel maps rel, a path under the .lotan/ (or legacy .shachar/) core directory, onto the
// core directory of the checkout at root: the legacy .shachar/ only while that is all it holds, else the
// .lotan/ one. A checkout holding both is refused.
func coreRel(root, rel string) (string, error) { return fspath.CoreAssetPath(root, rel) }

// inputRoots are precisely the roots consumed by adapters' loadInputs and
// discover, under the checkout's core directory.
func inputRoots(root string) ([]string, error) {
	var out []string
	for _, rel := range []string{tiers.AdapterPath, tiers.DefaultPath, tiers.AgyDefaultPath, ".lotan/adapters/templates", ".lotan/personas", ".lotan/skills", ".lotan/workflows"} {
		mapped, err := coreRel(root, rel)
		if err != nil {
			return nil, err
		}
		out = append(out, mapped)
	}
	return out, nil
}

// inspect rejects symlinks in every existing component, including the leaf.
func inspect(root, rel string) (os.FileInfo, error) {
	cur := root
	parts := strings.Split(filepath.FromSlash(rel), string(filepath.Separator))
	var info os.FileInfo
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		var err error
		info, err = os.Lstat(cur)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: symlink refused", cur)
		}
	}
	return info, nil
}
func collect(root string) ([]archive.Entry, error) {
	var entries []archive.Entry
	agyDefault, err := coreRel(root, tiers.AgyDefaultPath)
	if err != nil {
		return nil, err
	}
	roots, err := inputRoots(root)
	if err != nil {
		return nil, err
	}
	for _, rel := range roots {
		if _, err := inspect(root, rel); err != nil {
			if rel == agyDefault && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(rel)), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			if d.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s: symlink refused", p)
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			r, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			entries = append(entries, archive.Entry{Path: filepath.ToSlash(r), Content: b})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// reserveCoreScripts supplies the non-rendered core paths that an overlay
// could shadow, without reading script bodies or requiring a full payload.
func reserveCoreScripts(root string, entries []archive.Entry) ([]archive.Entry, error) {
	if _, err := inspect(root, overlay.RootPath); errors.Is(err, fs.ErrNotExist) {
		return entries, nil
	} else if err != nil {
		return nil, err
	}
	scriptDir, err := coreRel(root, ".lotan/scripts")
	if err != nil {
		return nil, err
	}
	if _, err := inspect(root, scriptDir); errors.Is(err, fs.ErrNotExist) {
		return entries, nil
	} else if err != nil {
		return nil, err
	}
	scripts, err := os.ReadDir(filepath.Join(root, scriptDir))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", scriptDir, err)
	}
	for _, s := range scripts {
		entries = append(entries, archive.Entry{Path: path.Join(scriptDir, s.Name())})
	}
	return entries, nil
}

// refuseTrackedFormulas guards even missing working-tree copies of tracked
// formulas. No formula outputs means no dependency on a Git worktree.
func refuseTrackedFormulas(root string, expected []archive.Entry) error {
	var formulas []string
	for _, e := range expected {
		if path.Dir(e.Path) == archive.FormulasRoot && overlay.HasOverlaySourceMarker(e.Content) {
			formulas = append(formulas, e.Path)
		}
	}
	if len(formulas) == 0 {
		return nil
	}
	cmd := exec.Command("git", append([]string{"ls-files", "-z", "--"}, formulas...)...)
	cmd.Dir = root
	// An inherited index or Git directory must not change which checkout is
	// examined for tracked files.
	cmd.Env = []string{"LC_ALL=C", "GIT_OPTIONAL_LOCKS=0"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_ALL=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s: cannot determine tracked formulas: %w", archive.FormulasRoot, err)
	}
	if tracked, _, _ := strings.Cut(string(out), "\x00"); tracked != "" {
		return fmt.Errorf("%q: tracked path conflicts with a declared overlay formula", tracked)
	}
	return nil
}

func readOverride(root string) ([]byte, error) {
	var override []byte
	_, err := inspect(root, tiers.OverridePath)
	if err == nil {
		override, err = os.ReadFile(filepath.Join(root, tiers.OverridePath))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tiers.OverridePath, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return override, nil
}
func managedVisitor(root, outputRoot string, managed map[string][]byte) fs.WalkDirFunc {
	return func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if excludedOutput(rel, outputRoot) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || d.IsDir() || d.Name() == ".openspec-target" {
			return nil
		}
		return recordManaged(p, rel, d, managed)
	}
}

func excludedOutput(rel, outputRoot string) bool {
	sub := strings.TrimPrefix(rel, outputRoot+"/")
	return rel != outputRoot && !strings.Contains(sub, "/") && (sub == "beads" || strings.HasPrefix(sub, "openspec-"))
}

func recordManaged(p, rel string, d fs.DirEntry, managed map[string][]byte) error {
	info, err := d.Info()
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	if adapters.HasGeneratedMarker(b) {
		managed[rel] = b
	}
	return nil
}

func collectManaged(root string, patterns []string) (map[string][]byte, error) {
	managed := map[string][]byte{}
	// These generated slots remain ours after the optional target is removed.
	// Scanning them independently lets check report, and render reap, old
	// marked output without claiming a consumer's unmarked files.
	for _, nativePattern := range []string{".shachar/agy-agents/agy-{name}.md", ".lotan/agy-agents/agy-{name}.md"} {
		if !slices.Contains(patterns, nativePattern) {
			patterns = append(slices.Clone(patterns), nativePattern)
		}
	}
	for _, pattern := range patterns {
		prefix := strings.Split(pattern, "{name}")[0]
		r := path.Dir(strings.TrimSuffix(prefix, "/"))
		if strings.HasSuffix(prefix, "/") {
			r = strings.TrimSuffix(prefix, "/")
		}
		_, err := inspect(root, r)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(filepath.Join(root, filepath.FromSlash(r)), managedVisitor(root, r, managed))
		if err != nil {
			return nil, err
		}
	}
	const manifest = ".agents/agents.json"
	if _, err := inspect(root, ".agents"); errors.Is(err, fs.ErrNotExist) {
		return managed, nil
	} else if err != nil {
		return nil, err
	}
	filename := filepath.Join(root, manifest)
	info, err := os.Lstat(filename)
	if errors.Is(err, fs.ErrNotExist) {
		return managed, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filename, err)
	}
	if info.Mode().IsRegular() {
		content, err := os.ReadFile(filename)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filename, err)
		}
		if adapters.IsGeneratedManifest(content) {
			managed[manifest] = content
		}
	}
	return managed, nil
}
func findDrift(root string, expected []archive.Entry, managed map[string][]byte) (map[string][]byte, []string, error) {
	want := map[string][]byte{}
	var drift []string
	for _, e := range expected {
		if old := adapters.LegacyPiPersonaPath(e); old != "" {
			if _, err := inspect(root, old); err == nil {
				return nil, nil, fmt.Errorf("%s shadows %s; move the old persona out of .pi/agents before rendering", old, e.Path)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, err
			}
		}
		want[e.Path] = e.Content
		info, err := inspect(root, e.Path)
		if errors.Is(err, fs.ErrNotExist) {
			drift = append(drift, "missing: "+e.Path)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("%s: not a regular file", e.Path)
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(e.Path)))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Path, err)
		}
		if !isManagedOutput(e, b) {
			return nil, nil, fmt.Errorf("%s: unmarked output refused", e.Path)
		}
		if !bytes.Equal(b, e.Content) {
			drift = append(drift, "stale: "+e.Path)
		}
	}
	for p := range managed {
		if _, ok := want[p]; !ok {
			drift = append(drift, "obsolete: "+p)
		}
	}
	sort.Slice(drift, func(i, j int) bool {
		_, a, _ := strings.Cut(drift[i], ": ")
		_, b, _ := strings.Cut(drift[j], ": ")
		return a < b
	})
	return want, drift, nil
}
func isManagedOutput(expected archive.Entry, current []byte) bool {
	if path.Dir(expected.Path) == archive.FormulasRoot && overlay.HasOverlaySourceMarker(expected.Content) {
		// Only the marker for this very source can manage the destination.
		want, _, _ := bytes.Cut(expected.Content, []byte("\n"))
		got, _, hasLine := bytes.Cut(current, []byte("\n"))
		return hasLine && bytes.Equal(got, want)
	}
	return adapters.HasGeneratedMarker(current)
}

func execute(root string, render bool, out io.Writer) error {
	entries, err := collect(root)
	if err != nil {
		return err
	}
	override, err := readOverride(root)
	if err != nil {
		return err
	}
	repoEntries, err := reserveCoreScripts(root, entries)
	if err != nil {
		return err
	}
	expected, err := adapters.RenderRepo(root, repoEntries, override)
	if err != nil {
		return err
	}
	if err := refuseTrackedFormulas(root, expected); err != nil {
		return err
	}
	patterns, err := adapters.OutputPatternsWithOverride(entries, override)
	if err != nil {
		return err
	}
	managed, err := collectManaged(root, patterns)
	if err != nil {
		return err
	}
	want, drift, err := findDrift(root, expected, managed)
	if err != nil {
		return err
	}
	if !render {
		return reportDrift(out, drift)
	}
	return applyDrift(root, want, drift)
}

func reportDrift(out io.Writer, drift []string) error {
	for _, s := range drift {
		if _, err := fmt.Fprintln(out, s); err != nil {
			return err
		}
	}
	if len(drift) > 0 {
		return errDrift
	}
	return nil
}

func applyDrift(root string, want map[string][]byte, drift []string) error {
	var err error
	for _, s := range drift {
		kind, p, _ := strings.Cut(s, ": ")
		full := filepath.Join(root, filepath.FromSlash(p))
		if kind == "obsolete" {
			err = os.Remove(full)
		} else {
			err = os.MkdirAll(filepath.Dir(full), 0755)
			if err == nil {
				err = os.WriteFile(full, want[p], 0644)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

var errDrift = errors.New("drift")

func run(args []string, out io.Writer) int {
	f := flag.NewFlagSet("adaptercheck", flag.ContinueOnError)
	f.SetOutput(out)
	root := f.String("repo-root", "", "repository root")
	check := f.Bool("check", false, "check generated adapters")
	render := f.Bool("render", false, "render generated adapters")
	if err := f.Parse(args); err != nil {
		return 2
	}
	if *root == "" || *check == *render || f.NArg() != 0 {
		// Usage output is best-effort; the exit code still reports the error.
		_, _ = fmt.Fprintln(out, "usage: adaptercheck -repo-root DIR (-check|-render)")
		return 2
	}
	if err := execute(*root, *render, out); err != nil {
		if !errors.Is(err, errDrift) {
			// The exit code still reports the failure if diagnostics cannot be written.
			_, _ = fmt.Fprintln(out, err)
		}
		return 1
	}
	return 0
}
func main() { os.Exit(run(os.Args[1:], os.Stderr)) }
