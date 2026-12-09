package skillaudit

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// maxSiblingDirs bounds how many neighbours of a standalone package are read.
const maxSiblingDirs = 500

// sibling is one advertised skill compared for vocabulary overlap.
type sibling struct {
	name   string
	path   string // where a finding is reported, relative to the root
	tokens map[string]struct{}
	target bool // part of what is being audited
}

// candidate returns the sibling to compare, or false when the description is
// not advertised or says nothing: a skill hidden from the model
// (disable-model-invocation) is never routed to, and the generic adapter
// fallback is reported once as description-generic instead of colliding with
// every other generic description.
func candidate(name, path string, h skillmeta.Header, target bool) (sibling, bool) {
	desc := strings.TrimSpace(h.Description)
	if h.DisableModelInvocation || genericRE.MatchString(desc) {
		return sibling{}, false
	}
	tokens := mdstruct.Tokenize(desc)
	return sibling{name, path, tokens, target}, len(tokens) > 0
}

// collisions reports advertised sibling descriptions whose vocabulary
// overlaps at or above limits.max_sibling_jaccard. For an owned lint the
// siblings are every owned skill of the install; for a standalone package
// they are the sibling directories next to it (the one place an audit reads
// outside its target, and only their SKILL.md frontmatter).
func (a *auditor) collisions() error {
	rule, ok := a.std.Rule("sibling-vocabulary-collision")
	if !ok || rule.Suppressed {
		return nil
	}
	targets := map[string]bool{}
	var all []sibling
	add := func(name, path string, h skillmeta.Header, target bool) {
		if c, ok := candidate(name, path, h, target); ok {
			all = append(all, c)
		}
	}
	if a.lint.Kind == "standalone" {
		for _, s := range a.lint.Skills {
			targets[s.Name] = true
			if s.HasHeader {
				add(s.Name, s.Path, s.Header, true)
			}
		}
		sibs, err := standaloneSiblings(a.lint.Root, a.std.Limits.MaxFileBytes)
		if err != nil {
			return err
		}
		for _, h := range sibs {
			if !targets[h.Name] {
				add(h.Name, h.Path, h.Header, false)
			}
		}
	} else {
		for _, s := range a.lint.Skills {
			targets[s.Name] = true
		}
		advertised, err := skilllint.OwnedAdvertised(a.lint.Root)
		if err != nil {
			return err
		}
		for _, h := range advertised {
			add(h.Name, h.Path, h.Header, targets[h.Name])
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	for i, x := range all {
		for _, y := range all[i+1:] {
			if !x.target && !y.target {
				continue
			}
			if j := mdstruct.Jaccard(x.tokens, y.tokens); j >= a.std.Limits.MaxSiblingJaccard {
				at, other := x, y
				if !x.target {
					at, other = y, x
				}
				a.addRule(a.lintScope(), "sibling-vocabulary-collision", at.path, 1, "sibling-vocabulary-collision",
					"description shares %.0f%% of its vocabulary with %q (limit %.0f%%); make the two triggers distinguishable",
					j*100, other.name, a.std.Limits.MaxSiblingJaccard*100)
			}
		}
	}
	return nil
}

// standaloneSiblings reads the advertised header of every package next to the
// directory dir: <parent>/<name>/SKILL.md, regular files only, bounded.
func standaloneSiblings(dir string, maxBytes int) ([]skilllint.Advertised, error) {
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, nil // an unreadable parent only means no siblings
	}
	var out []skilllint.Advertised
	for _, e := range entries {
		if len(out) >= maxSiblingDirs {
			break
		}
		p := filepath.Join(parent, e.Name())
		if p == dir || !e.IsDir() {
			continue
		}
		file := filepath.Join(p, "SKILL.md")
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() > int64(maxBytes) {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		if h, _, err := skillmeta.Parse(data); err == nil {
			out = append(out, skilllint.Advertised{Name: h.Name, Path: e.Name() + "/SKILL.md", Header: h})
		}
	}
	return out, nil
}
