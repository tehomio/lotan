package skilllint

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// ownedKinds are the canonical neutral source directories under .lotan/
// (or the legacy .shachar/ while a checkout holds only that)
// that render to a .agents/skills/<name>/SKILL.md wrapper.
var ownedKinds = []string{"skills", "workflows"}

// ownedPair is one neutral source and the wrapper linted with it: the repo
// wrapper unless wrapper names another slot (the user-scope private one).
type ownedPair struct{ kind, name, wrapper, core string }

// coreDir is the core asset directory the pair's source lives under: .lotan,
// or the legacy .shachar when the checkout holds only that.
func (p ownedPair) coreDir() string {
	if p.core == "" {
		return fspath.AppDirName
	}
	return p.core
}

func (p ownedPair) canonical() string { return p.coreDir() + "/" + p.kind + "/" + p.name + ".md" }
func wrapperPath(name string) string  { return ".agents/skills/" + name + "/" + skillFile }

// privateWrapperPath is the user-scope private wrapper slot of a skill.
func privateWrapperPath(core, name string) string {
	return core + "/pi-resources/skills/" + name + "/" + skillFile
}

func (p ownedPair) wrapperRel() string {
	if p.wrapper != "" {
		return p.wrapper
	}
	return wrapperPath(p.name)
}

// ownedPairs enumerates the renderer-owned sources the way the adapter
// renderer discovers them: top-level <name>.md files, minus excluded names.
// A missing kind directory is an error unless tolerateMissing is set, which
// treats it as no pairs (a user-scope install may have only some kinds).
func (t *tree) ownedPairs(tolerateMissing bool) ([]ownedPair, error) {
	var pairs []ownedPair
	for _, kind := range ownedKinds {
		dir := t.core + "/" + kind
		entries, err := fs.ReadDir(t.root.FS(), dir)
		if tolerateMissing && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot list %s: %w", dir, trimPathError(err))
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".md")
			if !ok || e.IsDir() || adapters.IsExcluded(name) {
				continue
			}
			pairs = append(pairs, ownedPair{kind: kind, name: name, core: t.core})
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].canonical() < pairs[j].canonical() })
	return pairs, nil
}

// lintOwnedPair checks one neutral source and its generated wrapper. Every
// problem is a finding, so one bad pair never hides another.
func (t *tree) lintOwnedPair(p ownedPair) {
	if p.wrapperless() {
		t.lintUserOnlySource(p)
		return
	}
	wrapper, wrapperOK := t.lintWrapper(p)
	rel := p.canonical()
	data, ok := t.readFinding(rel, "source-missing")
	if !ok {
		return
	}
	body := data
	var source skillmeta.Header
	sourceOK := true
	switch h, b, err := skillmeta.Parse(data); {
	case err == nil:
		source, body = h, b
	case !errors.Is(err, skillmeta.ErrNoFrontmatter):
		sourceOK = false
		t.report.add(SeverityError, rel, 1, "frontmatter-invalid", "%v", err)
	}
	if wrapperOK && sourceOK && wrapper.DisableModelInvocation != source.DisableModelInvocation {
		t.report.add(SeverityError, p.wrapperRel(), 1, "wrapper-disable-model-invocation-mismatch",
			"wrapper declares disable-model-invocation: %t but %s declares %t", wrapper.DisableModelInvocation, rel, source.DisableModelInvocation)
	}
	d := newDoc(rel, data, body)
	pkg := path.Join(p.coreDir(), p.kind, p.name)
	t.report.Skills = append(t.report.Skills, Skill{
		Name: p.name, Owned: true, Path: rel, Wrapper: p.wrapperRel(),
		Header: wrapper, HasHeader: wrapperOK,
		Body: body, BodyOffset: d.offset, Doc: d.md, Size: len(data), Package: pkg,
	})
	t.checkLength(d)
	targets := t.lintMarkdown(d)
	t.checkResources(rel, targets, resourceDirs(pkg))
}

// wrapperless reports whether p is a user-only skill source linted directly: a
// user-only skill has no repo wrapper, so none is required beside its source.
func (p ownedPair) wrapperless() bool {
	return p.kind == "skills" && adapters.IsUserOnlySkill(p.name) && p.wrapper == ""
}

// lintUserOnlySource checks a user-only skill's neutral source, whose own
// frontmatter is the advertised header, without requiring a wrapper.
func (t *tree) lintUserOnlySource(p ownedPair) {
	rel := p.canonical()
	data, ok := t.readFinding(rel, "source-missing")
	if !ok {
		return
	}
	h, body, headerOK := t.checkHeader(rel, p.name, data)
	if body == nil {
		return
	}
	d := newDoc(rel, data, body)
	pkg := path.Join(p.coreDir(), p.kind, p.name)
	t.report.Skills = append(t.report.Skills, Skill{
		Name: p.name, Owned: true, Path: rel,
		Header: h, HasHeader: headerOK,
		Body: body, BodyOffset: d.offset, Doc: d.md, Size: len(data), Package: pkg,
	})
	t.checkLength(d)
	targets := t.lintMarkdown(d)
	t.checkResources(rel, targets, resourceDirs(pkg))
}

// lintWrapper checks the wrapper's frontmatter, name, description cost and
// that its body points at the canonical source. It returns the wrapper's
// header and whether that header was usable.
func (t *tree) lintWrapper(p ownedPair) (skillmeta.Header, bool) {
	rel := p.wrapperRel()
	data, ok := t.readFinding(rel, "wrapper-missing")
	if !ok {
		return skillmeta.Header{}, false
	}
	h, body, ok := t.checkHeader(rel, p.name, data)
	if !ok {
		return skillmeta.Header{}, false
	}
	d := newDoc(rel, data, body)
	t.checkLeaks(d)
	if !strings.Contains(strings.Join(d.md.Text, ""), p.canonical()) {
		t.report.add(SeverityError, rel, 0, "wrapper-pointer", "body does not point at %s", p.canonical())
	}
	return h, true
}

// Advertised is what a harness lists for a skill: its discovery metadata.
type Advertised struct {
	Name   string
	Path   string // the wrapper (or a user-only skill's source), relative to the root
	Header skillmeta.Header
}

// OwnedAdvertised returns the advertised headers of every owned skill below
// the Shachar source root or install root, reading each pair's wrapper (the
// repo one, else the user-scope private one). A pair whose wrapper is missing
// or has no usable header is left out: lint reports that separately, except a
// user-only skill with neither wrapper, which advertises its own source header.
func OwnedAdvertised(root string) ([]Advertised, error) {
	var report Report
	t, err := openTree(root, &report)
	if err != nil {
		return nil, fmt.Errorf("skill audit: %w", err)
	}
	defer t.close()
	pairs, err := t.ownedPairs(true)
	if err != nil {
		return nil, fmt.Errorf("skill audit: %w", err)
	}
	var out []Advertised
	for _, p := range pairs {
		rel := p.wrapperRel()
		if !isRegular(filepath.Join(root, filepath.FromSlash(rel))) {
			if private := privateWrapperPath(p.coreDir(), p.name); isRegular(filepath.Join(root, filepath.FromSlash(private))) {
				rel = private
			}
		}
		if p.kind == "skills" && adapters.IsUserOnlySkill(p.name) && !isRegular(filepath.Join(root, filepath.FromSlash(rel))) {
			rel = p.canonical()
		}
		data, err := t.read(rel)
		if err != nil {
			continue
		}
		if h, _, err := skillmeta.Parse(data); err == nil {
			out = append(out, Advertised{Name: p.name, Path: rel, Header: h})
		}
	}
	return out, nil
}
