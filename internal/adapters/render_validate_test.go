package adapters

import (
	"bytes"
	"sort"
	"strings"
	"testing"
)

func TestDiscovery(t *testing.T) {
	over := map[string]*string{
		".shachar/skills/beads.md":      s("x"),
		".shachar/skills/openspec-x.md": s("x"),
		".shachar/skills/sub/x.md":      s("x"),
		".shachar/skills/x.txt":         s("x"),
	}
	got := renderMap(t, fixture(over))
	var paths []string
	for p := range got {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	want := []string{".agents/agents/alpha.md", ".agents/skills/s1/SKILL.md", ".agents/skills/w1/SKILL.md"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Errorf("paths = %v, want %v", paths, want)
	}
	// beads / openspec- are skipped for every kind (bundle skip, even without
	// a persona description/binding); bare "openspec" is not excluded.
	got = renderMap(t, fixture(map[string]*string{
		".shachar/workflows/beads.md":      s("x"),
		".shachar/workflows/openspec-y.md": s("x"),
		".shachar/personas/beads.md":       s("x"),
		".shachar/personas/openspec-z.md":  s("x"),
		".shachar/skills/openspec.md":      s("x"),
	}))
	paths = nil
	for p := range got {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	want = []string{".agents/agents/alpha.md", ".agents/skills/openspec/SKILL.md", ".agents/skills/s1/SKILL.md", ".agents/skills/w1/SKILL.md"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Errorf("paths = %v, want %v", paths, want)
	}
	for _, bad := range []string{".shachar/skills/.md", ".shachar/skills/a\\b.md", ".shachar/skills/..md"} {
		if _, err := Render(fixture(map[string]*string{bad: s("x")})); err == nil || !strings.Contains(err.Error(), "invalid adapter source name") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	if _, err := Render(fixture(map[string]*string{".shachar/skills/...md": s("x")})); err == nil {
		t.Error(`name ".." accepted`)
	}
	// Source names are interpolated unescaped into frontmatter, so anything
	// outside the identifier shape is refused, for every kind.
	for _, bad := range []string{
		`.shachar/skills/a"b.md`, ".shachar/skills/a b.md", ".shachar/skills/a:b.md",
		".shachar/skills/-a.md", ".shachar/skills/_a.md", ".shachar/skills/a.b.md",
		".shachar/skills/a\nb.md", ".shachar/skills/caf\u00e9.md",
		`.shachar/workflows/a"b.md`, `.shachar/personas/a"b.md`,
	} {
		_, err := Render(fixture(map[string]*string{bad: s("x")}))
		if err == nil || !strings.Contains(err.Error(), "invalid adapter source name") || !strings.Contains(err.Error(), "must match "+sourceNamePattern) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	for _, good := range []string{"A9", "9a", "a_b", "a-b-", "shachar-x_Y"} {
		if _, err := Render(fixture(map[string]*string{".shachar/skills/" + good + ".md": s("x")})); err != nil {
			t.Errorf("%q rejected: %v", good, err)
		}
	}
}

func patterns(skills, workflows, personas string) string {
	return "[targets.pi]\nskills = \"" + skills + "\"\nworkflows = \"" + workflows + "\"\npersonas = \"" + personas + "\"\n"
}

func withTargets(tbl string) *string {
	i := strings.Index(baseTOML, "[descriptions]")
	return s(tbl + "\n" + baseTOML[i:])
}

func replaceCfg(old, new string) map[string]*string {
	return map[string]*string{ConfigPath: s(strings.Replace(baseTOML, old, new, 1))}
}

func TestValidationErrors(t *testing.T) {
	sk, wf, pe := ".agents/skills/{name}/SKILL.md", ".agents/workflows/{name}/SKILL.md", ".agents/agents/{name}.md"
	cases := map[string]struct {
		over map[string]*string
		want string
	}{
		"missing adapter.toml":   {map[string]*string{ConfigPath: nil}, "adapters: missing .shachar/adapters/adapter.toml"},
		"missing skill tmpl":     {map[string]*string{templateFiles["skills"]: nil}, "missing template .shachar/adapters/templates/skill.md.tmpl"},
		"missing workflow tmpl":  {map[string]*string{templateFiles["workflows"]: nil}, "missing template .shachar/adapters/templates/workflow.md.tmpl"},
		"missing persona tmpl":   {map[string]*string{templateFiles["personas"]: nil}, "missing template .shachar/adapters/templates/persona.md.tmpl"},
		"invalid utf8 template":  {map[string]*string{templateFiles["skills"]: s("\xff")}, "template .shachar/adapters/templates/skill.md.tmpl is not valid UTF-8"},
		"invalid utf8 toml":      {map[string]*string{ConfigPath: s("\xff")}, ".shachar/adapters/adapter.toml is not valid UTF-8"},
		"extra target":           {replaceCfg("[descriptions]", "[targets.other]\nskills = \"a/{name}\"\n\n[descriptions]"), "must declare the Pi target"},
		"pi missing kind":        {map[string]*string{ConfigPath: withTargets("[targets.pi]\nskills = \"" + sk + "\"\nworkflows = \"" + wf + "\"")}, "exactly these kinds"},
		"pi extra kind":          {map[string]*string{ConfigPath: withTargets(patterns(sk, wf, pe) + "extra = \"x/{name}\"")}, "exactly these kinds"},
		"no {name}":              {map[string]*string{ConfigPath: withTargets(patterns("a/SKILL.md", wf, pe))}, `must contain exactly one plain {name}: "a/SKILL.md"`},
		"{name} twice":           {map[string]*string{ConfigPath: withTargets(patterns("{name}/{name}.md", wf, pe))}, `must contain exactly one plain {name}: "{name}/{name}.md"`},
		"{other}":                {map[string]*string{ConfigPath: withTargets(patterns("a/{name}/{other}.md", wf, pe))}, `must contain exactly one plain {name}: "a/{name}/{other}.md"`},
		"escaped braces":         {map[string]*string{ConfigPath: withTargets(patterns("a/{{name}}.md", wf, pe))}, `must contain exactly one plain {name}: "a/{{name}}.md"`},
		"absolute":               {map[string]*string{ConfigPath: withTargets(patterns("/abs/{name}.md", wf, pe))}, "repository-relative"},
		"dotdot":                 {map[string]*string{ConfigPath: withTargets(patterns("../x/{name}.md", wf, pe))}, "repository-relative"},
		"dot component":          {map[string]*string{ConfigPath: withTargets(patterns("a/./{name}.md", wf, pe))}, "escapes"},
		"doubled slash":          {map[string]*string{ConfigPath: withTargets(patterns("a//{name}.md", wf, pe))}, "escapes"},
		"overwrites payload":     {map[string]*string{ConfigPath: withTargets(patterns(sk, wf, ".shachar/personas/{name}.md"))}, "overwrite"},
		"collision":              {map[string]*string{".shachar/skills/x.md": s("x"), ".shachar/workflows/x.md": s("x")}, "skills:x and workflows:x"},
		"missing description":    {replaceCfg(`alpha = "desc"`, ""), "missing description"},
		"unknown description":    {replaceCfg(`alpha = "desc"`, "alpha = \"desc\"\nbeta = \"d\""), "unknown personas: [beta]"},
		"binding target":         {replaceCfg("[persona.pi.alpha]", "[persona.other.alpha]"), "binding targets"},
		"bindings missing":       {map[string]*string{".shachar/personas/beta.md": s("x"), ConfigPath: s(strings.Replace(baseTOML, `alpha = "desc"`, "alpha = \"desc\"\nbeta = \"d\"", 1))}, "missing [beta]"},
		"bindings extra":         {map[string]*string{".shachar/personas/alpha.md": nil, ConfigPath: s(strings.Replace(baseTOML, `alpha = "desc"`, "", 1))}, "extra [alpha]"},
		"non-string metadata":    {replaceCfg(`model = "m/x"`, "rank = 1"), "[rank]"},
		"empty extra key":        {replaceCfg(`model = "m/x"`, "model = \"m/x\"\nthinking = \"\""), "[thinking]"},
		"quoted key":             {replaceCfg(`model = "m/x"`, "model = \"m/x\"\n\"a: b\" = \"v\""), `persona metadata keys for "alpha" on target "pi" must match [A-Za-z][A-Za-z0-9_-]*: ["a: b"]`},
		"newline key":            {replaceCfg(`model = "m/x"`, "model = \"m/x\"\n\"a\\nb\" = \"v\""), `must match [A-Za-z][A-Za-z0-9_-]*: ["a\nb"]`},
		"digit-led key":          {replaceCfg(`model = "m/x"`, "model = \"m/x\"\n9x = \"v\""), `must match [A-Za-z][A-Za-z0-9_-]*: ["9x"]`},
		"bad keys sorted":        {replaceCfg(`model = "m/x"`, "model = \"m/x\"\n\"z z\" = \"v\"\n\"a.b\" = \"v\""), `: ["a.b" "z z"]`},
		"descriptions not table": {map[string]*string{ConfigPath: s("descriptions = 1\n" + strings.Replace(baseTOML, "[descriptions]\nalpha = \"desc\"\n", "", 1))}, "descriptions"},
		"role bad value":         {replaceCfg("[persona.pi.alpha]", "[roles]\nalpha = \"reviewer\"\n\n[persona.pi.alpha]"), `role for persona "alpha" must be author or review, got reviewer`},
		"role not string":        {replaceCfg("[persona.pi.alpha]", "[roles]\nalpha = 3\n\n[persona.pi.alpha]"), "must be author or review, got 3"},
		"role missing":           {replaceCfg("[persona.pi.alpha]", "[roles]\nghost = \"author\"\n\n[persona.pi.alpha]"), `missing role for persona "alpha"`},
		"role unknown persona":   {replaceCfg("[persona.pi.alpha]", "[roles]\nalpha = \"author\"\nghost = \"review\"\n\n[persona.pi.alpha]"), "roles for unknown personas: [ghost]"},
		"roles not table":        {map[string]*string{ConfigPath: s("roles = 1\n" + baseTOML)}, "roles must be a table"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Render(fixture(c.over))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.HasPrefix(err.Error(), "adapters: ") || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %q, want substring %q", err, c.want)
			}
		})
	}
}

func TestDeterministicAndSorted(t *testing.T) {
	// personas (".a/") sort BEFORE skills/workflows, so generation order (skills,
	// workflows, personas) differs from Path order and the sort is load-bearing.
	cfg := withTargets(patterns(".agents/skills/{name}/SKILL.md", ".agents/workflows/{name}/SKILL.md", ".a/{name}.md"))
	es := fixture(map[string]*string{ConfigPath: s(*cfg), ".shachar/skills/a0.md": s("x")})
	a, err := Render(es)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Render(es)
	want := []string{
		".a/alpha.md", // persona, generated last but sorts first
		".agents/skills/a0/SKILL.md",
		".agents/skills/s1/SKILL.md",
		".agents/workflows/w1/SKILL.md",
	}
	var got []string
	for _, e := range a {
		got = append(got, e.Path)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("paths = %v, want %v", got, want)
	}
	if len(a) != len(b) {
		t.Fatalf("len a=%d b=%d", len(a), len(b))
	}
	for i := range a {
		if a[i].Path != b[i].Path || !bytes.Equal(a[i].Content, b[i].Content) {
			t.Errorf("entry %d differs", i)
		}
	}
}

func TestRolesAcceptedAndNotRendered(t *testing.T) {
	without := renderMap(t, fixture(nil))
	with := renderMap(t, fixture(replaceCfg("[persona.pi.alpha]", "[roles]\nalpha = \"review\"\n\n[persona.pi.alpha]")))
	if len(with) != len(without) {
		t.Fatalf("with roles: %d paths, without: %d", len(with), len(without))
	}
	for p, want := range without {
		if got, ok := with[p]; !ok || got != want {
			t.Errorf("%s differs with [roles]", p)
		}
	}
	for p, c := range with {
		if strings.Contains(c, "role") {
			t.Errorf("%s renders roles: %q", p, c)
		}
	}
}
