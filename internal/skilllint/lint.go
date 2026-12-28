package skilllint

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
)

// IsShacharRoot reports whether dir is a Lotan source root: it carries both
// the owned skill sources (under .lotan/) and the Go module's command
// (cmd/lotan).
func IsShacharRoot(dir string) bool {
	isDir := func(rel string) bool {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil && info.IsDir()
	}
	return isDir(fspath.AppDirName+"/skills") && isDir("cmd/lotan")
}

// Lint resolves target (a path, relative to the working directory or
// absolute) and lints it:
//
//   - a Shachar source root: every owned skill and workflow pair;
//   - <root>/.agents/skills/<name>/SKILL.md, a rendered wrapper
//     <dir>/rendered/.agents/skills/<name>/SKILL.md (the user render below
//     ~/.lotan/user-assets or a repository render below ~/.lotan/repos/<hash>),
//     a user-scope Gemini plugin wrapper
//     ~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md,
//     or <root>/.lotan/skills/<name>.md or <root>/.lotan/workflows/<name>.md:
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
// holding its .lotan directory: a repo install or source checkout, or a user
// core root. A wrapper is .agents/skills/<name>/SKILL.md below that root, or a
// rendered wrapper (renderedTarget); a wrapper whose canonical source does not
// exist is not owned. A source target is linted with the repo wrapper, or with
// the user render's wrapper (rendered/.agents/skills/<name>/SKILL.md below the
// same root) when only that exists.
func ownedTarget(abs string) (ownedPair, string, bool) {
	dir, base := filepath.Split(abs)
	dir = filepath.Clean(dir)
	name := filepath.Base(dir)
	core := fspath.AppDirName
	if base == skillFile {
		if root, ok := rootOf(abs, wrapperPath(name)); ok {
			for _, kind := range ownedKinds {
				p := ownedPair{kind: kind, name: name, wrapper: wrapperPath(name), core: core}
				if isRegular(filepath.Join(root, filepath.FromSlash(p.canonical()))) {
					return p, root, true
				}
			}
		}
		return renderedTarget(abs, name)
	}
	name, ok := strings.CutSuffix(base, ".md")
	kind := filepath.Base(dir)
	root := filepath.Dir(filepath.Dir(dir))
	if !ok || (kind != "skills" && kind != "workflows") || filepath.Base(filepath.Dir(dir)) != core {
		return ownedPair{}, "", false
	}
	p := ownedPair{kind: kind, name: name, core: core}
	if rendered := renderedWrapperPath(name); !isRegular(filepath.Join(root, filepath.FromSlash(wrapperPath(name)))) &&
		isRegular(filepath.Join(root, filepath.FromSlash(rendered))) {
		p.wrapper = rendered
		p.anchor = root
	}
	return p, root, true
}

// renderedTarget recognises a rendered wrapper,
// <dir>/rendered/.agents/skills/<name>/SKILL.md, or a user-scope Gemini plugin
// wrapper, <gemini config>/plugins/lotan/skills/<name>/SKILL.md: it pairs with
// the canonical source its absolute pointer names,
// <core root>/.lotan/{skills,workflows}/<name>.md.
// The pair is linted below the deepest directory holding both, with the core
// root's own path treated as the install's, not a leaked machine path.
func renderedTarget(abs, name string) (ownedPair, string, bool) {
	_, rendered := rootOf(abs, renderedWrapperPath(name))
	if _, gemini := rootOf(abs, geminiWrapperPath(name)); !rendered && !gemini {
		return ownedPair{}, "", false
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return ownedPair{}, "", false
	}
	for _, m := range absolutePointer.FindAllStringSubmatch(string(data), -1) {
		coreRoot, kind := filepath.FromSlash(m[1]), m[2]
		if m[3] != name || !isRegular(filepath.Join(coreRoot, fspath.AppDirName, kind, name+".md")) {
			continue
		}
		root := commonDir(filepath.Dir(abs), coreRoot)
		wrapper, err1 := filepath.Rel(root, abs)
		coreRel, err2 := filepath.Rel(root, coreRoot)
		if err1 != nil || err2 != nil {
			continue
		}
		core := path.Join(filepath.ToSlash(coreRel), fspath.AppDirName)
		return ownedPair{kind: kind, name: name, wrapper: filepath.ToSlash(wrapper), core: core, anchor: coreRoot}, root, true
	}
	return ownedPair{}, "", false
}

// absolutePointer matches an absolute pointer to a canonical skill or
// workflow source: <core root>/.lotan/<kind>/<name>.md.
var absolutePointer = regexp.MustCompile("(/[A-Za-z0-9._/@+-]+?)/" + regexp.QuoteMeta(fspath.AppDirName) + "/(skills|workflows)/([a-z0-9][a-z0-9._-]*)\\.md")

// commonDir is the deepest directory both a and b (absolute, clean) lie in.
func commonDir(a, b string) string {
	as := strings.Split(filepath.Clean(a), string(filepath.Separator))
	bs := strings.Split(filepath.Clean(b), string(filepath.Separator))
	i := 0
	for i < len(as) && i < len(bs) && as[i] == bs[i] {
		i++
	}
	if i <= 1 {
		return string(filepath.Separator)
	}
	return strings.Join(as[:i], string(filepath.Separator))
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
		t.anchor = only.anchor
	} else if pairs, err = t.ownedPairs(false); err != nil {
		return Report{}, fmt.Errorf("skill lint: %w", err)
	}
	for _, p := range pairs {
		t.lintOwnedPair(p)
	}
	report.sort()
	return report, nil
}
