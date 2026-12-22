package personalint

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	overlayManifest = overlay.RootPath + "/overlay.toml"
	// defaultPiPattern is where the Pi adapters render when adapter.toml does
	// not say otherwise.
	defaultPiPattern = ".agents/agents/{name}.md"
	// researchName is the non-persona entry the Agy renderer also emits; it is
	// rendered from a skill, so a persona lint never judges it.
	researchName       = "lotan-research"
	legacyResearchName = "shachar-research"
	// orchestratorName is the one persona that may spawn subagents.
	orchestratorName = "build-orchestrator"
)

type table = map[string]any

// repo is what a Shachar repository declares about its personas.
type repo struct {
	descs, roles, bindings table
	reviewShell            map[string]bool
	piPattern, agyPattern  string
	assets                 []overlay.Asset
	ladder                 *tiers.Ladder
}

func str(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func sub(m table, keys ...string) table {
	for _, k := range keys {
		next, _ := m[k].(table)
		if next == nil {
			return table{}
		}
		m = next
	}
	return m
}

// lintOwned lints the personas of the Shachar repository at root: every core
// and overlay persona, or only the one named only. The rest of the roster is
// still read, so a single persona is judged against its siblings.
func lintOwned(root, only string) (Report, error) {
	report := Report{Kind: "owned corpus", Root: root}
	if only != "" {
		report.Kind = "owned persona"
	}
	t, err := openTree(root, &report)
	if err != nil {
		return Report{}, fmt.Errorf("persona lint: %w", err)
	}
	defer t.close()
	core, err := t.corePersonaNames()
	if err != nil {
		return Report{}, fmt.Errorf("persona lint: %w", err)
	}
	r := t.loadRepo()
	target := func(name string) bool { return only == "" || only == name }

	roster := map[string]bool{}
	for _, name := range core {
		roster[name] = true
	}
	for _, a := range r.assets {
		roster[a.Name] = true
	}
	if only != "" && !roster[only] {
		return Report{}, fmt.Errorf("persona lint: %q is not a core or overlay persona of %s", only, root)
	}
	for _, name := range core {
		t.lintCore(r, name, target(name))
	}
	for _, a := range r.assets {
		t.lintOverlay(r, a, target(a.Name))
	}
	if only == "" {
		t.checkOrphans(r, roster)
	}
	report.sort()
	return report, nil
}

// corePersonaNames lists the renderer-owned core sources: top-level
// <name>.md files of .lotan/personas (or the legacy .shachar/personas), as the adapter renderer discovers them.
func (t *tree) corePersonaNames() ([]string, error) {
	entries, err := fs.ReadDir(t.root.FS(), t.personasDir())
	if err != nil {
		return nil, fmt.Errorf("cannot list %s: %w", t.personasDir(), trimPathError(err))
	}
	var names []string
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".md")
		if !ok || e.IsDir() || adapters.IsExcluded(name) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// loadRepo reads the adapter manifest, the repository overlay and the tier
// ladders, reporting each that is unusable as a finding.
func (t *tree) loadRepo() *repo {
	r := &repo{descs: table{}, roles: table{}, bindings: table{}, reviewShell: map[string]bool{}, piPattern: defaultPiPattern}
	if data, ok := t.readFinding(t.adapterPath(), "manifest-missing"); ok {
		var cfg table
		if _, err := toml.Decode(string(data), &cfg); err != nil {
			t.report.add(SeverityError, t.adapterPath(), 0, "manifest-invalid", "%v", err)
		} else {
			r.descs, r.roles = sub(cfg, "descriptions"), sub(cfg, "roles")
			r.bindings = sub(cfg, "persona", "pi")
			if raw, ok := cfg["review_shell"].([]any); ok {
				for _, item := range raw {
					if name, ok := str(item); ok && name != "" {
						r.reviewShell[name] = true
					}
				}
			}
			if p, ok := str(sub(cfg, "targets", "pi")["personas"]); ok && p != "" {
				r.piPattern = p
			}
			r.agyPattern, _ = str(sub(cfg, "targets", "agy")["personas"])
		}
	}
	assets, err := overlay.Load(t.root.Name(), overlay.CoreIndex{})
	if err != nil {
		path, rule := overlayManifest, "overlay-invalid"
		var le *overlay.LoadError
		if errors.As(err, &le) {
			path, rule = le.Path, "overlay-"+string(le.Code)
			t.report.add(SeverityError, path, 0, rule, "%s", le.Detail)
		} else {
			t.report.add(SeverityError, path, 0, rule, "%v", err)
		}
		return r
	}
	for _, a := range assets.Assets {
		// An append or override entry composes a core persona, linted as core.
		if a.Kind == overlay.Persona && a.Mode() == overlay.ModeAdd {
			r.assets = append(r.assets, a)
		}
	}
	if r.ladder, err = tiers.Load(t.root.Name()); err != nil {
		t.report.add(SeverityError, tiers.DefaultPath, 0, "tier-ladder-invalid", "%s", trimTiers(err))
		return r
	}
	if err := r.ladder.ValidateAgy(); err != nil {
		t.report.add(SeverityError, tiers.AgyDefaultPath, 0, "agy-tiers-invalid", "%s", trimTiers(err))
	}
	if err := adapters.ValidatePersonaFloors(r.ladder); err != nil {
		t.report.add(SeverityError, tiers.DefaultPath, 0, "persona-tier-floor", "%s", strings.TrimPrefix(err.Error(), "adapters: persona tier floor: "))
	}
	if _, core := r.bindings[orchestratorName]; core {
		if err := orchestratorFloor(r.ladder); err != nil {
			t.report.add(SeverityError, tiers.DefaultPath, 0, "orchestrator-floor", "%s", strings.TrimPrefix(err.Error(), "adapters: orchestrator floor: "))
		}
	}
	return r
}

func trimTiers(err error) string { return strings.TrimPrefix(err.Error(), "tiers: ") }

// orchestratorFloor applies the adapter renderer's orchestrator floor to the
// ladder's default-provider routes: build-orchestrator must not share a model
// with a mechanical persona.
func orchestratorFloor(l *tiers.Ladder) error {
	provider := l.DefaultProvider()
	overrides := table{}
	for _, name := range []string{orchestratorName, "workflow-mechanic", "release-mechanic"} {
		if p, ok := l.Persona(name); ok {
			if b, ok := p.Bindings[provider]; ok {
				overrides[name] = table{"model": provider + "/" + b.Model}
			}
		}
	}
	settings, err := json.Marshal(table{"subagents": table{"agentOverrides": overrides}})
	if err != nil {
		return err
	}
	return adapters.OrchestratorFloor(settings, provider, orchestratorName)
}

func (r *repo) tier(name string) string {
	if r.ladder == nil {
		return ""
	}
	p, _ := r.ladder.Persona(name)
	return p.Tier
}

// lintCore lints one core persona against adapter.toml, the ladder and its
// generated adapters. A roster-only persona (target false) is only recorded.
func (t *tree) lintCore(r *repo, name string, target bool) {
	rel := t.personasDir() + "/" + name + ".md"
	p := Persona{Name: name, Owned: true, Origin: OriginCore, Target: target, Path: rel, DescriptionPath: t.adapterPath(),
		Companion: t.personasDir() + "/" + name, Tier: r.tier(name)}
	p.Description, p.HasDescription = str(r.descs[name])
	p.HasDescription = p.HasDescription && strings.TrimSpace(p.Description) != ""
	p.Role, _ = str(r.roles[name])
	p.ReviewShell = r.reviewShell[name]
	binding, declared := r.bindings[name].(table)
	p.ExcludeTools, p.HasExcludeTools = str(binding["excludeTools"])
	p.Tools, p.HasTools = str(binding["tools"])
	if !target {
		t.report.Personas = append(t.report.Personas, p)
		return
	}
	checkName(t.report, rel, name)
	if !p.HasDescription {
		t.report.add(SeverityError, t.adapterPath(), 0, "manifest-description-missing", "no [descriptions] entry for persona %q", name)
	} else {
		t.checkDescription(name, t.adapterPath(), p.Description)
	}
	if p.Role != "author" && p.Role != "review" {
		t.report.add(SeverityError, t.adapterPath(), 0, "manifest-role-invalid", "persona %q needs a [roles] entry of author or review", name)
	}
	if !declared {
		t.report.add(SeverityError, t.adapterPath(), 0, "manifest-binding-missing", "no [persona.pi.%s] table for persona %q", name, name)
	}
	t.checkTier(r, name, t.adapterPath())
	t.readSource(&p)
	t.lintRenderedPair(r, &p, strings.ReplaceAll(r.piPattern, "{name}", name))
	t.report.Personas = append(t.report.Personas, p)
}

// lintOverlay lints one repository overlay persona against overlay.toml, the
// ladder and its generated adapters.
func (t *tree) lintOverlay(r *repo, a overlay.Asset, target bool) {
	m := a.Metadata
	p := Persona{Name: a.Name, Owned: true, Origin: OriginOverlay, Target: target, Path: a.Source, DescriptionPath: overlayManifest,
		Description: m.Description, HasDescription: strings.TrimSpace(m.Description) != "", Role: m.Role, Tier: r.tier(a.Name),
		ExcludeTools: m.ExcludeTools, HasExcludeTools: m.ExcludeTools != "", Companion: strings.TrimSuffix(a.Source, ".md")}
	if p.Tier == "" {
		p.Tier = m.Tier
	}
	if !target {
		t.report.Personas = append(t.report.Personas, p)
		return
	}
	if !p.HasDescription {
		t.report.add(SeverityError, overlayManifest, 0, "manifest-description-missing", "no description for overlay persona %q", a.Name)
	} else {
		t.checkDescription(a.Name, overlayManifest, p.Description)
	}
	t.checkTier(r, a.Name, overlayManifest)
	t.readSource(&p)
	t.lintRenderedPair(r, &p, a.Destination)
	t.report.Personas = append(t.report.Personas, p)
}

// checkTier reports a persona the tier ladder does not resolve. A ladder that
// failed to load was already reported.
func (t *tree) checkTier(r *repo, name, manifest string) {
	if r.ladder == nil {
		return
	}
	if _, ok := r.ladder.Persona(name); !ok {
		t.report.add(SeverityError, manifest, 0, "tier-missing", "persona %q has no tier in the ladder", name)
	}
}

// readSource reads a persona's canonical source: a whole-file body, since an
// owned persona has no frontmatter (its description lives in the manifest).
func (t *tree) readSource(p *Persona) {
	data, ok := t.readFinding(p.Path, "source-missing")
	if !ok {
		return
	}
	d := newDoc(p.Path, data, data)
	p.Body, p.BodyOffset, p.Doc, p.Size = data, 0, d.md, len(data)
	t.lintDoc(d)
}

// lintRenderedPair checks the generated Pi adapter at piPath and, when the
// repository renders Agy adapters, the Agy one.
func (t *tree) lintRenderedPair(r *repo, p *Persona, piPath string) {
	p.Pi = t.lintRendered(piPath, p.Path)
	if r.agyPattern != "" {
		p.Agy = t.lintRendered(strings.ReplaceAll(r.agyPattern, "{name}", p.Name), p.Path)
	}
}

// lintRendered checks one generated adapter: it exists, carries the generated
// marker and points at its canonical source, or inlines a composed body. It
// returns what its frontmatter declares, nil when the adapter is missing or unreadable.
func (t *tree) lintRendered(rel, source string) *Rendered {
	data, ok := t.readFinding(rel, "adapter-missing")
	if !ok {
		return nil
	}
	if !adapters.HasGeneratedMarker(data) {
		t.report.add(SeverityError, rel, 0, "adapter-not-generated", "does not carry the generated-adapter marker")
	}
	if !bytes.Contains(data, []byte("`"+source+"`")) && !overlay.HasCompositionMarker(data) {
		t.report.add(SeverityError, rel, 0, "adapter-pointer", "does not point at %s", source)
	}
	fm, _, err := parseFrontmatter(data)
	if err != nil {
		t.report.add(SeverityError, rel, 1, "adapter-frontmatter-invalid", "%v", err)
		return nil
	}
	return &Rendered{Path: rel, ExcludeTools: fm.ExcludeTools, HasExcludeTools: fm.HasExcludeTools, Tools: fm.Tools, HasTools: fm.HasTools}
}

// checkOrphans reports a generated Agy adapter whose persona no longer
// exists. The research entry is rendered from a skill, not a persona, and is
// never judged.
func (t *tree) checkOrphans(r *repo, roster map[string]bool) {
	if r.agyPattern == "" {
		return
	}
	dir, file := path.Split(r.agyPattern)
	prefix, suffix, ok := strings.Cut(file, "{name}")
	if !ok || strings.Contains(dir, "{name}") {
		return
	}
	entries, err := fs.ReadDir(t.root.FS(), strings.TrimSuffix(dir, "/"))
	if err != nil {
		return // a missing adapter directory is reported per persona
	}
	for _, e := range entries {
		name, ok := strings.CutPrefix(e.Name(), prefix)
		if name, cut := strings.CutSuffix(name, suffix); ok && cut && !e.IsDir() && !roster[name] && name != researchName && name != legacyResearchName {
			t.report.add(SeverityError, dir+e.Name(), 0, "adapter-orphan", "no persona %q exists for this generated adapter", name)
		}
	}
}
