package tiers

import (
	"strings"
	"testing"
)

const (
	adapterFile  = "tiers: " + AdapterPath + ": "
	defaultFile  = "tiers: " + DefaultPath + ": "
	overrideFile = "tiers: " + OverridePath + ": "
)

type refusal struct {
	name    string
	adapter string
	def     string
	over    string
	want    string // exact error text, or a prefix when prefix is set
	prefix  bool
}

func runRefusals(t *testing.T, cases []refusal) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			adapter := c.adapter
			if adapter == "" {
				adapter = testAdapter
			}
			l, err := Parse(layer(adapter), layer(c.def), layer(c.over))
			if err == nil {
				t.Fatalf("Parse succeeded, want error %q", c.want)
			}
			if l != nil {
				t.Fatalf("Parse returned a ladder alongside error %v", err)
			}
			got := err.Error()
			if c.prefix {
				if !strings.HasPrefix(got, c.want) {
					t.Fatalf("error = %q, want prefix %q", got, c.want)
				}
				return
			}
			if got != c.want {
				t.Fatalf("error = %q\nwant      %q", got, c.want)
			}
		})
	}
}

func TestAdapterRefusals(t *testing.T) {
	runRefusals(t, []refusal{
		{name: "adapter does not decode", adapter: "[persona.pi\n", want: adapterFile, prefix: true},
		{name: "persona entry is not a table", adapter: "[persona.pi]\narchitect = 1\n",
			want: adapterFile + `persona.pi.architect must be a table`},
	})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier and persona names and an open provider set
// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every ladder reader refuses a structurally invalid ladder
func TestLayerSchemaRefusals(t *testing.T) {
	runRefusals(t, []refusal{
		{name: "default does not decode", def: "default_provider = \n", want: defaultFile, prefix: true},
		{name: "override does not decode", def: testDefault, over: "[tiers\n", want: overrideFile, prefix: true},
		{name: "unknown top-level key", def: "colour = \"x\"\n", want: defaultFile + `unknown key "colour"`},
		{name: "unknown persona key", def: testDefault, over: "[personas.architect]\nmodle = \"x\"\n",
			want: overrideFile + `unknown key "personas.architect.modle"`},
		{name: "unknown tier-binding key", def: "[tiers.t.anthropic]\nmodel = \"m\"\neffort = \"low\"\nspeed = \"s\"\n",
			want: defaultFile + `unknown key "tiers.t.anthropic.speed"`},
		{name: "unknown hatch key", def: testDefault, over: "[personas.architect.providers.anthropic]\nmodel = \"m\"\ntemp = \"1\"\n",
			want: overrideFile + `unknown key "personas.architect.providers.anthropic.temp"`},
		{name: "default_provider not a string", def: "default_provider = 1\n",
			want: defaultFile + `default_provider must be a string`},
		{name: "tiers not a table", def: "tiers = \"x\"\n", want: defaultFile + `tiers must be a table`},
		{name: "personas not a table", def: "personas = 1\n", want: defaultFile + `personas must be a table`},
		{name: "tier not a table", def: "[tiers]\nfrontier = 1\n", want: defaultFile + `tiers.frontier must be a table`},
		{name: "provider not a table", def: "[tiers.frontier]\nanthropic = \"x\"\n",
			want: defaultFile + `tiers.frontier.anthropic must be a table`},
		{name: "model not a string", def: "[tiers.frontier.anthropic]\nmodel = 1\n",
			want: defaultFile + `tiers.frontier.anthropic.model must be a string`},
		{name: "effort not a string", def: "[tiers.frontier.anthropic]\neffort = 1\n",
			want: defaultFile + `tiers.frontier.anthropic.effort must be a string`},
		{name: "persona not a table", def: "[personas]\narchitect = \"x\"\n", want: defaultFile + `personas.architect must be a table`},
		{name: "persona tier not a string", def: "[personas.architect]\ntier = 1\n", want: defaultFile + `personas.architect.tier must be a string`},
		{name: "persona effort not a string", def: "[personas.architect]\neffort = 1\n", want: defaultFile + `personas.architect.effort must be a string`},
		{name: "providers not a table", def: "[personas.architect]\nproviders = \"x\"\n",
			want: defaultFile + `personas.architect.providers must be a table`},
		{name: "hatch provider not a table", def: "[personas.architect.providers]\nanthropic = 1\n",
			want: defaultFile + `personas.architect.providers.anthropic must be a table`},
		{name: "hatch model not a string", def: "[personas.architect.providers.anthropic]\nmodel = 1\n",
			want: defaultFile + `personas.architect.providers.anthropic.model must be a string`},
		{name: "tier name shape", def: "[tiers.Bad.anthropic]\nmodel = \"m\"\n",
			want: defaultFile + `tier name "Bad" must match ^[a-z0-9][a-z0-9-]*$`},
		{name: "tier name leading dash", def: "[tiers.\"-x\".anthropic]\nmodel = \"m\"\n",
			want: defaultFile + `tier name "-x" must match ^[a-z0-9][a-z0-9-]*$`},
		{name: "persona name shape", def: "[personas.Architect]\ntier = \"t\"\n",
			want: defaultFile + `persona name "Architect" must match ^[a-z0-9][a-z0-9-]*$`},
		{name: "persona outside the set", def: "[personas.stranger]\ntier = \"t\"\n",
			want: defaultFile + `persona "stranger" is not in the persona set`},
		{name: "persona outside the set, no adapter", adapter: "# no personas\n", def: "[personas.architect]\ntier = \"t\"\n",
			want: defaultFile + `persona "architect" is not in the persona set`},
		{name: "empty provider name", def: "[tiers.t.\"\"]\nmodel = \"m\"\n", want: defaultFile, prefix: true},
		// Each layer is checked before merging, so a later layer cannot mask an earlier fault.
		{name: "default fault is not masked by override", def: "default_provider = 1\n", over: "default_provider = \"anthropic\"\n",
			want: defaultFile + `default_provider must be a string`},
	})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every ladder reader refuses a structurally invalid ladder
// @spec-ref: openspec/specs/lotan/tiers/spec.md#Ladder refusals name the file, the persona or tier, and the provider
func TestMergedCheckRefusals(t *testing.T) {
	withoutMechanic := strings.TrimSuffix(testDefault, "\n[personas.mechanic]\ntier = \"efficient\"\n")
	runRefusals(t, []refusal{
		// a: both model and effort, on tier bindings and escape hatches.
		{name: "a: tier binding lacks effort", def: "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"m\"\n",
			want: defaultFile + `tier "t" provider "p" needs model and effort`},
		{name: "a: tier binding lacks model", def: "default_provider = \"p\"\n[tiers.t.p]\neffort = \"low\"\n",
			want: defaultFile + `tier "t" provider "p" needs model and effort`},
		{name: "a: empty provider table", def: "default_provider = \"p\"\n[tiers.t.p]\n",
			want: defaultFile + `tier "t" provider "p" needs model and effort`},
		{name: "a: empty model", def: "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"\"\neffort = \"low\"\n",
			want: defaultFile + `tier "t" provider "p" needs model and effort`},
		{name: "a: hatch lacks effort", def: testDefault, over: "[personas.architect.providers.anthropic]\nmodel = \"m\"\n",
			want: overrideFile + `persona "architect" provider "anthropic" needs model and effort`},
		{name: "a: hatch empty model", def: testDefault, over: "[personas.architect.providers.anthropic]\nmodel = \"\"\neffort = \"low\"\n",
			want: overrideFile + `persona "architect" provider "anthropic" needs model and effort`},
		{name: "a: file is the layer that set the binding, not the one that completed it",
			def:  "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n",
			over: "[tiers.t.q]\nmodel = \"m\"\n",
			want: overrideFile + `tier "t" provider "q" needs model and effort`},
		// b: effort vocabulary on tiers, persona effort and hatches.
		{name: "b: tier effort", def: "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"m\"\neffort = \"ultra\"\n",
			want: defaultFile + `effort "ultra" outside off|minimal|low|medium|high|xhigh|max (tier "t", provider "p")`},
		{name: "b: empty tier effort", def: "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"m\"\neffort = \"\"\n",
			want: defaultFile + `effort "" outside off|minimal|low|medium|high|xhigh|max (tier "t", provider "p")`},
		{name: "b: persona effort", def: testDefault, over: "[personas.architect]\neffort = \"huge\"\n",
			want: overrideFile + `effort "huge" outside off|minimal|low|medium|high|xhigh|max (persona "architect")`},
		{name: "b: hatch effort", def: testDefault, over: "[personas.architect.providers.anthropic]\nmodel = \"m\"\neffort = \"Max\"\n",
			want: overrideFile + `effort "Max" outside off|minimal|low|medium|high|xhigh|max (persona "architect", provider "anthropic")`},
		// c: tier assignment.
		{name: "c: persona without tier", def: withoutMechanic, over: "[personas.mechanic]\neffort = \"low\"\n",
			want: overrideFile + `persona "mechanic" has no tier`},
		{name: "c: persona with an empty entry", def: withoutMechanic, over: "[personas.mechanic]\n",
			want: overrideFile + `persona "mechanic" has no tier`},
		{name: "c: unknown tier", def: testDefault, over: "[personas.mechanic]\ntier = \"ghost\"\n",
			want: overrideFile + `persona "mechanic" names tier "ghost", which no layer defines`},
		{name: "c: unknown tier with no tiers at all", def: "[personas.mechanic]\ntier = \"ghost\"\n",
			want: defaultFile + `persona "mechanic" names tier "ghost", which no layer defines`},
		// d: default_provider.
		{name: "d: default_provider unset", def: strings.Replace(testDefault, "default_provider = \"anthropic\"", "", 1),
			want: defaultFile + `default_provider "" is bound by no tier`},
		{name: "d: default_provider bound by no tier", def: testDefault, over: "default_provider = \"ghost\"\n",
			want: overrideFile + `default_provider "ghost" is bound by no tier`},
		{name: "d: default_provider from the default layer", def: strings.Replace(testDefault, "\"anthropic\"\n", "\"ghost\"\n", 1),
			want: defaultFile + `default_provider "ghost" is bound by no tier`},
		// e: a tier some persona uses lacks a provider some tier binds.
		{name: "e: missing binding, file is where the persona is set",
			def:  "default_provider = \"a\"\n[tiers.t.a]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n",
			over: "[tiers.u.b]\nmodel = \"m\"\neffort = \"low\"\n",
			want: defaultFile + `persona "architect" (tier "t") has no binding for provider "b"`},
		{name: "e: override touching the persona moves the file",
			def:  "default_provider = \"a\"\n[tiers.t.a]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n",
			over: "[tiers.u.b]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\neffort = \"high\"\n",
			want: overrideFile + `persona "architect" (tier "t") has no binding for provider "b"`},
		{name: "e: hatch for a different provider does not cover",
			def: "default_provider = \"a\"\n[tiers.t.a]\nmodel = \"m\"\neffort = \"low\"\n[tiers.u.b]\nmodel = \"m\"\neffort = \"low\"\n" +
				"[tiers.u.c]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n[personas.architect.providers.b]\nmodel = \"m\"\neffort = \"low\"\n",
			want: defaultFile + `persona "architect" (tier "t") has no binding for provider "c"`},
	})
}

func TestMergedChecksRunInOrderAndSorted(t *testing.T) {
	// Every fault at once: a (missing effort) must win over b, c, d and e.
	const base = "[tiers.t.p]\nmodel = \"m\"\neffort = \"low\"\n"
	runRefusals(t, []refusal{
		{name: "a before b", def: "default_provider = \"p\"\n[tiers.z.p]\nmodel = \"m\"\n[tiers.a.p]\nmodel = \"m\"\neffort = \"bad\"\n",
			want: defaultFile + `tier "z" provider "p" needs model and effort`},
		{name: "a tiers before a personas",
			def:  "default_provider = \"p\"\n" + base + "[personas.architect]\ntier = \"t\"\n[personas.architect.providers.p]\nmodel = \"m\"\n[tiers.u.p]\nmodel = \"m\"\n",
			want: defaultFile + `tier "u" provider "p" needs model and effort`},
		{name: "b before c", def: "default_provider = \"p\"\n[tiers.t.p]\nmodel = \"m\"\neffort = \"bad\"\n[personas.architect]\ntier = \"ghost\"\n",
			want: defaultFile + `effort "bad" outside off|minimal|low|medium|high|xhigh|max (tier "t", provider "p")`},
		{name: "b tier binding before persona effort",
			def:  "default_provider = \"p\"\n" + base + "[personas.architect]\ntier = \"t\"\neffort = \"bad\"\n",
			over: "[tiers.t.p]\neffort = \"worse\"\n",
			want: overrideFile + `effort "worse" outside off|minimal|low|medium|high|xhigh|max (tier "t", provider "p")`},
		{name: "c before d", def: "default_provider = \"ghost\"\n" + base + "[personas.architect]\ntier = \"nope\"\n",
			want: defaultFile + `persona "architect" names tier "nope", which no layer defines`},
		{name: "d before e", def: "default_provider = \"ghost\"\n" + base + "[tiers.u.q]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n",
			want: defaultFile + `default_provider "ghost" is bound by no tier`},
		{name: "sorted personas for c", def: testDefault,
			over: "[personas.mechanic]\ntier = \"ghost\"\n[personas.builder]\ntier = \"ghost2\"\n",
			want: overrideFile + `persona "builder" names tier "ghost2", which no layer defines`},
		{name: "sorted providers for e",
			def:  "default_provider = \"a\"\n[tiers.t.a]\nmodel = \"m\"\neffort = \"low\"\n[tiers.u.z]\nmodel = \"m\"\neffort = \"low\"\n[tiers.u.b]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n",
			want: defaultFile + `persona "architect" (tier "t") has no binding for provider "b"`},
	})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every persona of the persona set has a tier
func TestPersonaWithoutTierAssignmentIsRefused(t *testing.T) {
	const def = "default_provider = \"anthropic\"\n[tiers.t.anthropic]\nmodel = \"m\"\neffort = \"low\"\n[personas.architect]\ntier = \"t\"\n"
	_, err := Parse(layer(testAdapter), layer(def), nil)
	if err == nil || !strings.Contains(err.Error(), AdapterPath) || !strings.Contains(err.Error(), `"builder"`) {
		t.Fatalf("Parse: %v, want untiered persona refusal naming %s and builder", err, AdapterPath)
	}
}
