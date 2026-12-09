package adapters

import "testing"

const providerFixture = `{
  "subagents": {
    "agentOverrides": {
      "mid": {"model": "anthropic/base-x", "thinking": "low"},
      "onlybase": {"model": "anthropic/base-only", "thinking": "medium"},
      "badbase": {"model": "anthropic/base-x", "thinking": "high"},
      "nonobject": "anthropic/base-x"
    },
    "agentOverridesByProvider": {
      "openai": {
        "mid": {"model": "openai/gpt-y", "thinking": "max"},
        "onlybase": {"thinking": "xhigh"},
        "badbase": {"model": "not route shaped!", "thinking": "bogus"},
        "nonobject": {"model": "openai/gpt-z"},
        "viaprov": {"model": "openai/gpt-prov"}
      },
      "anthropic": {
        "mid": {"thinking": "off"}
      },
      "scalar": "openai/nope"
    }
  }
}`

func TestPersonaModelForProviderWins(t *testing.T) {
	got, ok, err := PersonaModelFor([]byte(providerFixture), "openai", "mid")
	if err != nil || !ok || got != "openai/gpt-y" {
		t.Errorf("PersonaModelFor(openai, mid) = %q, %v, %v; want openai/gpt-y", got, ok, err)
	}
	got, ok, err = PersonaModelFor([]byte(providerFixture), "openai", "viaprov")
	if err != nil || !ok || got != "openai/gpt-prov" {
		t.Errorf("PersonaModelFor(openai, viaprov) = %q, %v, %v; want openai/gpt-prov", got, ok, err)
	}
}

func TestPersonaModelForInheritsBaseKey(t *testing.T) {
	// The provider entry for onlybase carries no model, so the base model
	// survives the key-by-key overlay.
	got, ok, err := PersonaModelFor([]byte(providerFixture), "openai", "onlybase")
	if err != nil || !ok || got != "anthropic/base-only" {
		t.Errorf("PersonaModelFor(openai, onlybase) = %q, %v, %v; want anthropic/base-only", got, ok, err)
	}
}

func TestPersonaModelForNoFallbackOnBadProviderModel(t *testing.T) {
	got, ok, err := PersonaModelFor([]byte(providerFixture), "openai", "badbase")
	if err != nil || ok || got != "" {
		t.Errorf("PersonaModelFor(openai, badbase) = %q, %v, %v; want unresolved, nil error", got, ok, err)
	}
}

func TestPersonaModelForIgnoresNonObjectParts(t *testing.T) {
	// A non-object base entry contributes nothing, so nonobject resolves only
	// through its object provider entry. A scalar provider table is skipped,
	// leaving the base model; an unknown provider leaves the base model; an
	// absent persona resolves nothing.
	for _, c := range []struct{ provider, persona, want string }{
		{"openai", "nonobject", "openai/gpt-z"},
		{"scalar", "mid", "anthropic/base-x"},
		{"unknownprovider", "mid", "anthropic/base-x"},
	} {
		if got, ok, err := PersonaModelFor([]byte(providerFixture), c.provider, c.persona); err != nil || !ok || got != c.want {
			t.Errorf("PersonaModelFor(%s, %s) = %q, %v, %v; want %q", c.provider, c.persona, got, ok, err, c.want)
		}
	}
	if got, ok, err := PersonaModelFor([]byte(providerFixture), "openai", "absent"); err != nil || ok || got != "" {
		t.Errorf("PersonaModelFor(openai, absent) = %q, %v, %v; want unresolved", got, ok, err)
	}
}

func TestPersonaModelForEmptyProviderMatchesPersonaModel(t *testing.T) {
	for _, persona := range []string{"mid", "onlybase", "badbase", "nonobject", "viaprov", "absent"} {
		wantM, wantOK, wantErr := PersonaModel([]byte(providerFixture), persona)
		gotM, gotOK, gotErr := PersonaModelFor([]byte(providerFixture), "", persona)
		if gotM != wantM || gotOK != wantOK || (gotErr == nil) != (wantErr == nil) {
			t.Errorf("PersonaModelFor(\"\", %s) = %q, %v, %v; PersonaModel = %q, %v, %v",
				persona, gotM, gotOK, gotErr, wantM, wantOK, wantErr)
		}
	}
}

func TestPersonaModelForMalformedJSON(t *testing.T) {
	for _, doc := range []string{``, `{`, `not json`} {
		if got, ok, err := PersonaModelFor([]byte(doc), "openai", "mid"); err == nil || ok || got != "" {
			t.Errorf("PersonaModelFor(%q) = %q, %v, %v; want an error", doc, got, ok, err)
		}
	}
}

func TestPersonaEffortForProviderWins(t *testing.T) {
	got, ok, err := PersonaEffortFor([]byte(providerFixture), "openai", "mid")
	if err != nil || !ok || got != "max" {
		t.Errorf("PersonaEffortFor(openai, mid) = %q, %v, %v; want max", got, ok, err)
	}
	// anthropic's mid entry overrides only thinking; the base model is not
	// a thinking value and nothing else is read, so the effort is off.
	got, ok, err = PersonaEffortFor([]byte(providerFixture), "anthropic", "mid")
	if err != nil || !ok || got != "off" {
		t.Errorf("PersonaEffortFor(anthropic, mid) = %q, %v, %v; want off", got, ok, err)
	}
}

func TestPersonaEffortForInheritsBaseKey(t *testing.T) {
	got, ok, err := PersonaEffortFor([]byte(providerFixture), "openai", "onlybase")
	if err != nil || !ok || got != "xhigh" {
		t.Errorf("PersonaEffortFor(openai, onlybase) = %q, %v, %v; want xhigh", got, ok, err)
	}
	// viaprov has no base entry and no thinking anywhere: unresolved.
	if got, ok, err := PersonaEffortFor([]byte(providerFixture), "openai", "viaprov"); err != nil || ok || got != "" {
		t.Errorf("PersonaEffortFor(openai, viaprov) = %q, %v, %v; want unresolved", got, ok, err)
	}
}

func TestPersonaEffortForNoFallbackOnBadProviderThinking(t *testing.T) {
	got, ok, err := PersonaEffortFor([]byte(providerFixture), "openai", "badbase")
	if err != nil || ok || got != "" {
		t.Errorf("PersonaEffortFor(openai, badbase) = %q, %v, %v; want unresolved, nil error", got, ok, err)
	}
}

func TestPersonaEffortForEmptyProviderMatchesPersonaEffort(t *testing.T) {
	for _, persona := range []string{"mid", "onlybase", "badbase", "nonobject", "viaprov", "absent"} {
		wantE, wantOK, wantErr := PersonaEffort([]byte(providerFixture), persona)
		gotE, gotOK, gotErr := PersonaEffortFor([]byte(providerFixture), "", persona)
		if gotE != wantE || gotOK != wantOK || (gotErr == nil) != (wantErr == nil) {
			t.Errorf("PersonaEffortFor(\"\", %s) = %q, %v, %v; PersonaEffort = %q, %v, %v",
				persona, gotE, gotOK, gotErr, wantE, wantOK, wantErr)
		}
	}
}

func TestPersonaEffortForMalformedJSON(t *testing.T) {
	for _, doc := range []string{``, `{`, `not json`} {
		if got, ok, err := PersonaEffortFor([]byte(doc), "openai", "mid"); err == nil || ok || got != "" {
			t.Errorf("PersonaEffortFor(%q) = %q, %v, %v; want an error", doc, got, ok, err)
		}
	}
}
