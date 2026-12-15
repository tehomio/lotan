package skilllint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
)

// IsShacharRoot reports whether dir is a Lotan source root: it carries both
// the owned skill sources (under .lotan/, or the legacy .shachar/) and the Go
// module's command (cmd/lotan, or the legacy cmd/shachar).
func IsShacharRoot(dir string) bool {
	isDir := func(rel string) bool {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil && info.IsDir()
	}
	return (isDir(fspath.AppDirName+"/skills") || isDir(fspath.LegacyAppDirName+"/skills")) &&
		(isDir("cmd/lotan") || isDir("cmd/shachar"))
}

// Lint resolves target (a path, relative to the working directory or
// absolute) and lints it:
//
//   - a Shachar source root: every owned skill and workflow pair;
//   - <root>/.agents/skills/<name>/SKILL.md,
//     <root>/.lotan/pi-resources/skills/<name>/SKILL.md, or
//     <root>/.lotan/skills/<name>.md or <root>/.lotan/workflows/<name>.md
//     (each also under the legacy .shachar/):
//     that one owned pair (see ownedTarget);
//   - any other directory holding SKILL.md, or SKILL.md itself: the
//     standalone package.
//
// A target it cannot resolve is an error, not a finding.
func Lint(target string) (Report, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return Report{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Report{}, fmt.Errorf("skill lint: %w", err)
	}
	if info.IsDir() {
		if IsShacharRoot(abs) {
			return lintOwned(abs, nil)
		}
		if _, err := os.Stat(filepath.Join(abs, skillFile)); err == nil {
			return lintStandalone(abs)
		}
		return Report{}, fmt.Errorf("skill lint: %s is neither a Shachar source root nor a directory holding %s", target, skillFile)
	}
	if pair, root, ok := ownedTarget(abs); ok {
		return lintOwned(root, &pair)
	}
	if filepath.Base(abs) == skillFile {
		return lintStandalone(filepath.Dir(abs))
	}
	return Report{}, fmt.Errorf("skill lint: %s is not a %s, an owned skill source or a Shachar source root", target, skillFile)
}

// ownedTarget recognises a file that names one owned pair below the root
// holding its .lotan (or legacy .shachar) directory: a repo install or source checkout, or the
// user scope (the home directory). A wrapper is .agents/skills/<name>/SKILL.md
// or the private .lotan/pi-resources/skills/<name>/SKILL.md; a wrapper
// whose canonical source does not exist is not owned. A source target is
// linted with the repo wrapper, or with the private one when only that exists.
func ownedTarget(abs string) (ownedPair, string, bool) {
	dir, base := filepath.Split(abs)
	dir = filepath.Clean(dir)
	name := filepath.Base(dir)
	cores := []string{fspath.AppDirName, fspath.LegacyAppDirName}
	if base == skillFile {
		for _, core := range cores {
			for _, w := range []string{wrapperPath(name), privateWrapperPath(core, name)} {
				root, ok := rootOf(abs, w)
				if !ok {
					continue
				}
				for _, kind := range ownedKinds {
					p := ownedPair{kind: kind, name: name, wrapper: w, core: core}
					if isRegular(filepath.Join(root, filepath.FromSlash(p.canonical()))) {
						return p, root, true
					}
				}
			}
		}
		return ownedPair{}, "", false
	}
	name, ok := strings.CutSuffix(base, ".md")
	kind := filepath.Base(dir)
	root := filepath.Dir(filepath.Dir(dir))
	core := filepath.Base(filepath.Dir(dir))
	if !ok || (kind != "skills" && kind != "workflows") || (core != fspath.AppDirName && core != fspath.LegacyAppDirName) {
		return ownedPair{}, "", false
	}
	p := ownedPair{kind: kind, name: name, core: core}
	if private := privateWrapperPath(core, name); !isRegular(filepath.Join(root, filepath.FromSlash(wrapperPath(name)))) &&
		isRegular(filepath.Join(root, filepath.FromSlash(private))) {
		p.wrapper = private
	}
	return p, root, true
}

// rootOf returns the directory that abs sits below as rel, if it does.
func rootOf(abs, rel string) (string, bool) {
	root, ok := strings.CutSuffix(filepath.ToSlash(abs), "/"+rel)
	return filepath.FromSlash(root), ok && root != ""
}

func isRegular(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

func lintStandalone(dir string) (Report, error) {
	report := Report{Kind: "standalone", Root: dir}
	t, err := openTree(dir, &report)
	if err != nil {
		return Report{}, fmt.Errorf("skill lint: %w", err)
	}
	defer t.close()
	t.lintStandalone(filepath.Base(dir))
	report.sort()
	return report, nil
}

// lintOwned lints one pair, or every owned pair when only is nil.
func lintOwned(root string, only *ownedPair) (Report, error) {
	report := Report{Kind: "owned corpus", Root: root}
	t, err := openTree(root, &report)
	if err != nil {
		return Report{}, fmt.Errorf("skill lint: %w", err)
	}
	defer t.close()
	pairs := []ownedPair{}
	if only != nil {
		report.Kind = "owned pair"
		pairs = append(pairs, *only)
	} else if pairs, err = t.ownedPairs(false); err != nil {
		return Report{}, fmt.Errorf("skill lint: %w", err)
	}
	for _, p := range pairs {
		t.lintOwnedPair(p)
	}
	report.sort()
	return report, nil
}
