package tiers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/BurntSushi/toml"
)

// AgyDefaultPath is the shipped Antigravity tier companion, relative to the
// core root.
const AgyDefaultPath = ".lotan/adapters/agy-tiers.toml"

// AgyOverridePath is the repository-tracked Antigravity override, relative to
// the repo root.
const AgyOverridePath = ".agents/agy-tiers.toml"

// homeAgyName is the Antigravity companion under GlobalDir and RepoHomeDir.
const homeAgyName = "agy-tiers.toml"

// agyState carries the four layer directories of the lazily loaded native
// companion. A blank repoRoot (stealth, user scope) skips the checkout layer; a
// blank globalDir or repoHomeDir skips that home layer.
type agyState struct {
	coreRoot    string
	globalDir   string
	repoRoot    string
	repoHomeDir string
	once        sync.Once
	ladder      *Ladder
	err         error
}

// ValidateAgy lazily validates the native companion without affecting Pi.
func (l *Ladder) ValidateAgy() error {
	if l == nil || l.agy == nil {
		return nil
	}
	s := l.agy
	s.once.Do(func() {
		n := &Ladder{tiers: l.tiers, personas: l.personas}
		s.err = n.loadAgy(s)
		if s.err == nil {
			s.ladder = n
		}
	})
	return s.err
}

// readAgyLayer returns the bytes of dir/rel, nil when dir is blank or the file
// is absent. A home layer opens through readPrivate and fails closed.
func readAgyLayer(dir, rel, display string, home bool) ([]byte, error) {
	if dir == "" {
		return nil, nil
	}
	path := filepath.Join(dir, filepath.FromSlash(rel))
	var data []byte
	var err error
	if home {
		data, err = readPrivate(path)
	} else {
		data, err = os.ReadFile(path)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil && home:
		return nil, fmt.Errorf("tiers: refusing %s: %w", display, err)
	case err != nil:
		return nil, layerErr(display, "agy read: %v", err)
	case data == nil:
		data = []byte{} // present but empty, not absent
	}
	return data, nil
}

func (l *Ladder) loadAgy(s *agyState) error {
	m := newMerged()
	fallback := AgyDefaultPath
	foundDefault := false
	for _, in := range []struct {
		dir, rel string
		home     bool
	}{
		{s.coreRoot, AgyDefaultPath, false},
		{s.globalDir, homeAgyName, true},
		{s.repoRoot, AgyOverridePath, false},
		{s.repoHomeDir, homeAgyName, true},
	} {
		file := in.rel
		if in.home && in.dir != "" {
			file = filepath.Join(in.dir, in.rel)
		}
		data, err := readAgyLayer(in.dir, in.rel, file, in.home)
		if err != nil {
			return err
		}
		if data == nil {
			continue
		}
		isDefault := in.rel == AgyDefaultPath
		if isDefault {
			foundDefault = true
		}
		if !foundDefault {
			fallback = file
		}
		var raw map[string]any
		if _, err = toml.Decode(string(data), &raw); err != nil {
			return layerErr(file, "agy: %v", err)
		}
		if isDefault {
			delete(raw, "named_agents") // consumed by the adapter renderer, not the CLI binding
		}
		if err = l.checkAgyLayer(file, raw); err != nil {
			return err
		}
		m.merge(file, raw)
	}
	return l.materializeAgy(m, fallback)
}

func (l *Ladder) checkAgyLayer(file string, raw map[string]any) error {
	for _, section := range sortedKeys(raw) {
		if section == "default_family" {
			s, ok := raw[section].(string)
			if !ok {
				return layerErr(file, "agy default_family must be a string")
			}
			if !nameRe.MatchString(s) {
				return layerErr(file, "agy default_family invalid name")
			}
			continue
		}
		if section != "tiers" && section != "personas" && section != "research" {
			return layerErr(file, "agy unknown key %q", section)
		}
		entries, ok := raw[section].(map[string]any)
		if !ok {
			return layerErr(file, "agy %s must be a table", section)
		}
		if section == "research" {
			if err := checkAgyFamilies(file, section, entries); err != nil {
				return err
			}
			continue
		}
		if err := l.checkAgyEntries(file, section, entries); err != nil {
			return err
		}
	}
	return nil
}

func (l *Ladder) checkAgyEntries(file, section string, entries map[string]any) error {
	for _, name := range sortedKeys(entries) {
		if !nameRe.MatchString(name) {
			return layerErr(file, "agy %s.%q invalid name", section, name)
		}
		if section == "tiers" {
			if _, ok := l.tiers[name]; !ok {
				return layerErr(file, "agy %s.%s unknown tier", section, name)
			}
		} else if _, ok := l.personas[name]; !ok {
			return layerErr(file, "agy %s.%s unknown persona", section, name)
		}
		path := section + "." + name
		families, ok := entries[name].(map[string]any)
		if !ok {
			return layerErr(file, "agy %s must be a table", path)
		}
		if err := checkAgyFamilies(file, path, families); err != nil {
			return err
		}
	}
	return nil
}
func checkAgyFamilies(file, path string, families map[string]any) error {
	for _, family := range sortedKeys(families) {
		if !nameRe.MatchString(family) {
			return layerErr(file, "agy %s.%q invalid name", path, family)
		}
		p := path + "." + family
		pair, ok := families[family].(map[string]any)
		if !ok {
			return layerErr(file, "agy %s must be a table", p)
		}
		if err := checkAgyPair(file, p, pair); err != nil {
			return err
		}
	}
	return nil
}
func checkAgyPair(file, path string, pair map[string]any) error {
	for _, key := range sortedKeys(pair) {
		if key != "model" && key != "effort" {
			return layerErr(file, "agy %s unknown key %q", path, key)
		}
		if _, ok := pair[key].(string); !ok {
			return layerErr(file, "agy %s.%s must be a string", path, key)
		}
	}
	return nil
}
func agyFile(m *merged, fallback string, path ...string) string {
	if f, ok := m.prov[provKey(path)]; ok {
		return f
	}
	return fallback
}
func (l *Ladder) materializeAgy(m *merged, fallback string) error {
	l.agyDefaultFamily, _ = m.tree["default_family"].(string)
	l.agyTiers = map[string]map[string]Binding{}
	l.agyPersonas = map[string]map[string]Binding{}
	l.agyResearch = map[string]Binding{}
	for _, section := range []string{"tiers", "personas"} {
		target := l.agyTiers
		if section == "personas" {
			target = l.agyPersonas
		}
		entries := tableOf(m.tree[section])
		for _, name := range sortedKeys(entries) {
			target[name] = map[string]Binding{}
			families := tableOf(entries[name])
			for _, family := range sortedKeys(families) {
				b, err := mergedAgyPair(m, fallback, []string{section, name, family}, tableOf(families[family]))
				if err != nil {
					return err
				}
				target[name][family] = b
			}
		}
	}
	research := tableOf(m.tree["research"])
	for _, family := range sortedKeys(research) {
		b, err := mergedAgyPair(m, fallback, []string{"research", family}, tableOf(research[family]))
		if err != nil {
			return err
		}
		l.agyResearch[family] = b
	}
	return l.validateAgyCoverage(m, fallback)
}

func (l *Ladder) validateAgyCoverage(m *merged, fallback string) error {
	seen := map[string]bool{}
	for _, families := range l.agyTiers {
		for family := range families {
			seen[family] = true
		}
	}
	if len(l.agyTiers) == 0 {
		for family := range l.agyResearch {
			seen[family] = true
		}
	}
	l.agyFamilies = sortedKeys(seen)
	if len(l.agyTiers)+len(l.agyPersonas)+len(l.agyResearch) == 0 {
		return nil
	}
	if !seen[l.agyDefaultFamily] {
		return layerErr(agyFile(m, fallback, "default_family"), "agy default_family %q is bound by no tier", l.agyDefaultFamily)
	}
	if err := l.checkAgyTierCoverage(m, fallback); err != nil {
		return err
	}
	if len(l.agyTiers) > 0 {
		if err := l.checkAgyKnownFamilies(m, fallback, seen); err != nil {
			return err
		}
	}
	if len(l.agyResearch) > 0 {
		for _, family := range l.agyFamilies {
			if _, ok := l.agyResearch[family]; !ok {
				return layerErr(agyFile(m, fallback, "research"), "agy research missing family %q", family)
			}
		}
	}
	return nil
}

func (l *Ladder) checkAgyTierCoverage(m *merged, fallback string) error {
	for _, tier := range sortedKeys(l.agyTiers) {
		for _, family := range l.agyFamilies {
			if _, ok := l.agyTiers[tier][family]; !ok {
				return layerErr(agyFile(m, fallback, "tiers", tier), "agy tiers.%s missing family %q", tier, family)
			}
		}
	}
	return nil
}

func (l *Ladder) checkAgyKnownFamilies(m *merged, fallback string, seen map[string]bool) error {
	for _, name := range sortedKeys(l.agyPersonas) {
		for _, family := range sortedKeys(l.agyPersonas[name]) {
			if !seen[family] {
				return layerErr(agyFile(m, fallback, "personas", name, family), "agy personas.%s unknown family %q", name, family)
			}
		}
	}
	for _, family := range sortedKeys(l.agyResearch) {
		if !seen[family] {
			return layerErr(agyFile(m, fallback, "research", family), "agy research unknown family %q", family)
		}
	}
	return nil
}
func validAgyModel(model string) bool {
	return model != "" && !strings.EqualFold(model, "auto") && strings.IndexFunc(model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}
func agySlugEffort(model string) (string, bool) {
	for _, s := range []string{"low", "medium", "high", "xhigh"} {
		if strings.HasSuffix(model, "-"+s) {
			return s, true
		}
	}
	return "", false
}
func mergedAgyPair(m *merged, fallback string, path []string, pair map[string]any) (Binding, error) {
	b := bindingOf(pair)
	for _, key := range []string{"model", "effort"} {
		file := agyFile(m, fallback, with(path, key)...)
		if _, ok := pair[key]; !ok {
			file = agyFile(m, fallback, path...)
		}
		if key == "model" && (!b.hasModel || !validAgyModel(b.model)) {
			return Binding{}, layerErr(file, "agy %s invalid model", dotted(path))
		}
		if key == "effort" && (!b.hasEffort || !efforts[b.effort]) {
			return Binding{}, layerErr(file, "agy %s invalid effort", dotted(path))
		}
	}
	if s, ok := agySlugEffort(b.model); ok && b.effort != s {
		return Binding{}, layerErr(agyFile(m, fallback, with(path, "effort")...), "agy %s effort %q conflicts with model suffix %q", dotted(path), b.effort, s)
	}
	return Binding{Model: b.model, Effort: b.effort}, nil
}
func (l *Ladder) nativeAgy() *Ladder {
	if l == nil || l.ValidateAgy() != nil {
		return nil
	}
	if l.agy == nil {
		return l
	}
	return l.agy.ladder
}

// AgyDefaultFamily returns the configured native default, or empty on failure.
func (l *Ladder) AgyDefaultFamily() string {
	if n := l.nativeAgy(); n != nil {
		return n.agyDefaultFamily
	}
	return ""
}

// AgyFamilies returns a sorted copy of the available native families.
func (l *Ladder) AgyFamilies() []string {
	if n := l.nativeAgy(); n != nil {
		return append([]string(nil), n.agyFamilies...)
	}
	return nil
}
func (l *Ladder) hasAgyFamily(family string) bool {
	i := sort.SearchStrings(l.agyFamilies, family)
	return family != "" && i < len(l.agyFamilies) && l.agyFamilies[i] == family
}

// AgyCrossFamily selects a deterministic alternative to a known family.
func (l *Ladder) AgyCrossFamily(family string) (string, bool) {
	n := l.nativeAgy()
	if n == nil || len(n.agyFamilies) < 2 || !n.hasAgyFamily(family) {
		return "", false
	}
	if family != n.agyDefaultFamily {
		return n.agyDefaultFamily, true
	}
	for _, f := range n.agyFamilies {
		if f != family {
			return f, true
		}
	}
	return "", false
}

// AgyBinding resolves a native persona binding without changing Pi bindings.
func (l *Ladder) AgyBinding(name, family string) (Binding, bool) {
	n := l.nativeAgy()
	if n == nil {
		return Binding{}, false
	}
	return n.agyBinding(name, family)
}

func (l *Ladder) agyBinding(name, family string) (Binding, bool) {
	if !l.hasAgyFamily(family) {
		return Binding{}, false
	}
	p, ok := l.personas[name]
	if !ok {
		return Binding{}, false
	}
	if b, ok := l.agyPersonas[name][family]; ok {
		return b, true
	}
	b, ok := l.agyTiers[p.tier][family]
	if !ok {
		return Binding{}, false
	}
	if s, ok := agySlugEffort(b.Model); ok {
		b.Effort = s
	} else if p.hasEffort {
		b.Effort = p.effort
	}
	return b, true
}

// AgyResearchBinding resolves the native Research entry.
func (l *Ladder) AgyResearchBinding(family string) (Binding, bool) {
	n := l.nativeAgy()
	if n == nil || !n.hasAgyFamily(family) {
		return Binding{}, false
	}
	b, ok := n.agyResearch[family]
	return b, ok
}

// AgyTier resolves a native tier's binding for an Antigravity family. The
// second result is false for an unknown tier or family, or when the native
// companion is invalid.
func (l *Ladder) AgyTier(tier, family string) (Binding, bool) {
	n := l.nativeAgy()
	if n == nil || !n.hasAgyFamily(family) {
		return Binding{}, false
	}
	b, ok := n.agyTiers[tier][family]
	return b, ok
}
