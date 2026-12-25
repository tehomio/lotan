package hubvault

import (
	"errors"
	"slices"
	"testing"
)

func TestParseACLPolicyHCLAndJSON(t *testing.T) {
	hcl := `
# Line comment
// Slash comment
/* Block
   comment */
path "/kv/data/jellyfin/*" {
  capabilities = ["read", "list",]
  allowed_parameters = {
    "env" = ["prod", "staging"]
  }
  denied_parameters {
    "secret" = []
  }
  min_wrapping_ttl = "1m"
}

path "kv/data/legacy-read" {
  policy = "read"
}

path "kv/data/legacy-write" {
  policy = "write"
}

path "kv/data/legacy-sudo" {
  policy = "sudo"
}

path "kv/data/legacy-deny" {
  policy = "deny"
}
`
	pol, err := ParseACLPolicy(hcl)
	if err != nil {
		t.Fatalf("ParseACLPolicy(HCL): %v", err)
	}
	if len(pol.Rules) != 5 {
		t.Fatalf("got %d rules, want 5", len(pol.Rules))
	}

	if caps, ok := EvaluatePolicies([]*ACLPolicy{pol}, "kv/data/jellyfin/rffmpeg-ssh"); !ok || !slices.Equal(caps, []string{"list", "read"}) {
		t.Fatalf("jellyfin/* = (%v, %v), want ([list read], true)", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pol}, "kv/data/legacy-read"); !ok || !slices.Equal(caps, []string{"list", "read"}) {
		t.Fatalf("legacy-read = (%v, %v), want ([list read], true)", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pol}, "kv/data/legacy-write"); !ok || !slices.Contains(caps, "update") {
		t.Fatalf("legacy-write = (%v, %v), want read+update", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pol}, "kv/data/legacy-sudo"); !ok || !slices.Contains(caps, "sudo") {
		t.Fatalf("legacy-sudo = (%v, %v), want read+sudo", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pol}, "kv/data/legacy-deny"); ok || !slices.Equal(caps, []string{"deny"}) {
		t.Fatalf("legacy-deny = (%v, %v), want ([deny], false)", caps, ok)
	}

	jsonPol := `{
		"path": {
			"kv/data/app/+": {"capabilities": ["read"]},
			"kv/data/blocked/*": {"policy": "deny"}
		}
	}`
	jp, err := ParseACLPolicy(jsonPol)
	if err != nil {
		t.Fatalf("ParseACLPolicy(JSON): %v", err)
	}
	if _, ok := EvaluatePolicies([]*ACLPolicy{jp}, "kv/data/app/db"); !ok {
		t.Fatal("JSON + rule did not allow kv/data/app/db")
	}
	if _, ok := EvaluatePolicies([]*ACLPolicy{jp}, "kv/data/app/db/nested"); ok {
		t.Fatal("JSON + rule matched nested path")
	}
	if _, ok := EvaluatePolicies([]*ACLPolicy{jp}, "kv/data/blocked/x"); ok {
		t.Fatal("JSON deny rule allowed read")
	}
}

func TestParseACLPolicyRejectsInvalidSyntax(t *testing.T) {
	badInputs := map[string]string{
		"unclosed brace":       `path "kv/data/a" { capabilities = ["read"]`,
		"unclosed bracket":     `path "kv/data/a" { capabilities = ["read"`,
		"unclosed string":      `path "kv/data/a { capabilities = ["read"] }`,
		"unclosed comment":     `/* never ends`,
		"unknown top keyword":  `rule "kv/data/a" { capabilities = ["read"] }`,
		"unknown capability":   `path "kv/data/a" { capabilities = ["bogus"] }`,
		"unknown legacy":       `path "kv/data/a" { policy = "admin" }`,
		"bad json":             `{"path": {`,
		"unknown top json key": `{"paths": {"kv/data/a": {"capabilities": ["read"]}}}`,
		"bad json cap type":    `{"path": {"kv/data/a": {"capabilities": 42}}}`,
	}
	for name, raw := range badInputs {
		if _, err := ParseACLPolicy(raw); !errors.Is(err, ErrPolicyParse) {
			t.Errorf("%s: err = %v, want ErrPolicyParse", name, err)
		}
	}
}

func TestEvaluatePoliciesPrecedenceAndMultiPolicySemantics(t *testing.T) {
	// Vault precedence: exact > later first-wildcard > non-glob > fewer '+' > longer path > lex greater.
	hcl := `
path "kv/data/*" {
  capabilities = ["read"]
}
path "kv/data/jellyfin/*" {
  capabilities = ["deny"]
}
path "kv/data/jellyfin/rffmpeg-ssh" {
  capabilities = ["read"]
}
path "kv/data/+/special" {
  capabilities = ["read"]
}
path "kv/data/+/*" {
  capabilities = ["deny"]
}
path "kv/data/sudo-only" {
  capabilities = ["sudo"]
}
path "kv/data/root-cap" {
  capabilities = ["root"]
}
path "other/lit*star/item" {
  capabilities = ["read"]
}
`
	pol, err := ParseACLPolicy(hcl)
	if err != nil {
		t.Fatalf("ParseACLPolicy: %v", err)
	}

	cases := []struct {
		target string
		wantOK bool
	}{
		// Exact beats jellyfin/* deny.
		{"/kv/data/jellyfin/rffmpeg-ssh", true},
		// jellyfin/* (first wildcard at 17) beats kv/data/* (first wildcard at 8).
		{"kv/data/jellyfin/other", false},
		// Finite '+' rule (kv/data/+/special) beats trailing glob at same first-wildcard pos (kv/data/+/*).
		{"kv/data/team/special", true},
		// kv/data/* [read] beats kv/data/+/* [deny] (same first wildcard pos 8, both trailing '*', fewer '+' segments: 0 < 1).
		{"kv/data/team/other", true},
		// sudo alone does not imply read.
		{"kv/data/sudo-only", false},
		// root allows read.
		{"kv/data/root-cap", true},
		// Non-trailing '*' is literal.
		{"other/lit*star/item", true},
		{"other/litXstar/item", false},
	}
	for _, tc := range cases {
		_, ok := EvaluatePolicies([]*ACLPolicy{pol}, tc.target)
		if ok != tc.wantOK {
			t.Errorf("target %q: allowedRead = %v, want %v", tc.target, ok, tc.wantOK)
		}
	}

	// Multi-policy Vault NewACL semantics: merge by exact rule path, then pick one winning rule.
	pExactRead, _ := ParseACLPolicy(`path "kv/data/app/db" { capabilities = ["read"] }`)
	pExactList, _ := ParseACLPolicy(`path "kv/data/app/db" { capabilities = ["list"] }`)
	pExactXList, _ := ParseACLPolicy(`path "kv/data/app/x" { capabilities = ["list"] }`)
	pGlobList, _ := ParseACLPolicy(`path "kv/data/app/*" { capabilities = ["list"] }`)
	pGlobRead, _ := ParseACLPolicy(`path "kv/data/app/*" { capabilities = ["read"] }`)
	pGlobDeny, _ := ParseACLPolicy(`path "kv/data/app/*" { capabilities = ["deny"] }`)
	pBroadRead, _ := ParseACLPolicy(`path "kv/data/*" { capabilities = ["read"] }`)

	// Exact [read] in A + glob [list] in B -> exact wins with only [read] (no union across distinct patterns).
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pExactRead, pGlobList}, "kv/data/app/db"); !ok || !slices.Equal(caps, []string{"read"}) {
		t.Fatalf("exact read + glob list = (%v, %v), want ([read], true)", caps, ok)
	}
	// Exact [read] in A + glob [deny] in B -> exact wins and allows read.
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pExactRead, pGlobDeny}, "kv/data/app/db"); !ok || !slices.Equal(caps, []string{"read"}) {
		t.Fatalf("exact read + glob deny = (%v, %v), want ([read], true)", caps, ok)
	}
	// Same pattern in two policies: capabilities merge, and deny wins on that pattern.
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pGlobRead, pGlobList}, "kv/data/app/db"); !ok || !slices.Equal(caps, []string{"list", "read"}) {
		t.Fatalf("same pattern merge = (%v, %v), want ([list read], true)", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pGlobRead, pGlobDeny}, "kv/data/app/db"); ok || !slices.Equal(caps, []string{"deny"}) {
		t.Fatalf("same pattern deny = (%v, %v), want ([deny], false)", caps, ok)
	}
	// Fail-open guards: more-specific [list] must NOT inherit [read] from a broader glob in another policy.
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pExactList, pGlobRead}, "kv/data/app/db"); ok || !slices.Equal(caps, []string{"list"}) {
		t.Fatalf("exact list + app/* read = (%v, %v), want ([list], false)", caps, ok)
	}
	if caps, ok := EvaluatePolicies([]*ACLPolicy{pBroadRead, pExactXList}, "kv/data/app/x"); ok || !slices.Equal(caps, []string{"list"}) {
		t.Fatalf("kv/data/* read + exact x list = (%v, %v), want ([list], false)", caps, ok)
	}
}
