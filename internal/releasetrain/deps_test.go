package releasetrain

import "testing"

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Configurable pending dependency-update pull request view
func TestDepMatcher(t *testing.T) {
	def := DefaultDepMatcher()
	tests := []struct {
		name   string
		m      DepMatcher
		author string
		labels []string
		want   bool
	}{
		{"renovate bot", def, "renovate[bot]", nil, true},
		{"dependabot bot", def, "dependabot[bot]", nil, true},
		{"app prefix and case fold", def, "app/Renovate", nil, true},
		{"author whitespace trimmed", def, " renovate[bot] ", nil, true},
		{"human author", def, "octocat", nil, false},
		{"default ignores labels", def, "octocat", []string{"dependencies"}, false},
		{"label match case-insensitive", DepMatcher{Labels: []string{"Dependencies"}}, "octocat", []string{" dependencies "}, true},
		{"author or label", DepMatcher{Authors: []string{"bot"}, Labels: []string{"deps"}}, "octocat", []string{"deps"}, true},
		{"empty matcher matches nothing", DepMatcher{}, "renovate[bot]", []string{"dependencies"}, false},
		{"empty author never matches", DepMatcher{Authors: []string{"[bot]"}}, "", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.m.Matches(tc.author, tc.labels); got != tc.want {
				t.Fatalf("Matches(%q, %v) = %v, want %v", tc.author, tc.labels, got, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Configurable pending dependency-update pull request view
func TestDepMatcherValidate(t *testing.T) {
	valid := []DepMatcher{
		{},
		DefaultDepMatcher(),
		{Authors: []string{"renovate[bot]"}, Labels: []string{"dependencies", "type: deps"}},
	}
	for _, m := range valid {
		if err := m.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", m, err)
		}
	}
	invalid := []DepMatcher{
		{Authors: []string{""}},
		{Authors: []string{"a b"}},
		{Authors: []string{"bot\n"}},
		{Labels: []string{""}},
		{Labels: []string{" deps"}},
		{Labels: []string{"de\x00ps"}},
		{Labels: []string{"de\tps"}},
	}
	for _, m := range invalid {
		if err := m.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", m)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Configurable pending dependency-update pull request view
func TestClassifyDependencyBump(t *testing.T) {
	renovateTable := "| Package | Type | Update | Change |\n|---|---|---|---|\n" +
		"| [foo](https://x) | require | minor | `v1.2.3` -> `v1.3.0` |\n" +
		"| [bar](https://y) | require | major | `v1.0.0` -> `v2.0.0` |\n"
	tests := []struct {
		name   string
		title  string
		body   string
		labels []string
		want   DepBumpKind
	}{
		{"nothing", "Update stuff", "", nil, DepBumpUnknown},
		{"conventional breaking marker", "chore(deps)!: update foo", "", nil, DepBumpMajor},
		{"parenthesized major", "Update dependency foo to v2 (major)", "", nil, DepBumpMajor},
		{"update minor title", "Update minor dependencies", "", nil, DepBumpMinor},
		{"dependabot group", "Bump the go-patch group with 3 updates", "", nil, DepBumpPatch},
		{"major label", "Update foo", "", []string{"dependencies", "type/major"}, DepBumpMajor},
		{"minor label", "Update foo", "", []string{"minor"}, DepBumpMinor},
		{"dependabot metadata", "Bump foo", "update-type: version-update:semver-minor", nil, DepBumpMinor},
		{"dependabot from to", "Bump foo from 1.2.3 to 1.2.4", "", nil, DepBumpPatch},
		{"dependabot major from to", "Bump foo from 1.9.0 to 2.0.0", "", nil, DepBumpMajor},
		{"minor from to", "Bump foo from v1.2.3 to v1.3.0", "", nil, DepBumpMinor},
		{"arrow in title", "Update foo `1.2.3` -> `1.2.4`", "", nil, DepBumpPatch},
		{"unicode arrow", "Update foo 1.2.3 → 3.0.0", "", nil, DepBumpMajor},
		{"digest title", "Update docker digest to abc1234", "", nil, DepBumpDigest},
		{"lockfile maintenance", "chore(deps): lock file maintenance", "", nil, DepBumpDigest},
		{"pin", "Pin dependency foo to abc", "", nil, DepBumpDigest},
		{"table highest wins", "Update dependencies", renovateTable, nil, DepBumpMajor},
		{"digest table cell", "Update foo", "| foo | docker | digest | `sha256:a` -> `sha256:b` |", nil, DepBumpDigest},
		{"same version is unknown", "Bump foo from 1.2.3 to v1.2.3", "", nil, DepBumpUnknown},
		{"prose without dots is ignored", "Update foo", "waits from 1 to 2 hours", nil, DepBumpUnknown},
		{"highest of mixed", "Bump foo from 1.2.3 to 1.2.4", "Bumps bar from 1.0.0 to 1.1.0", nil, DepBumpMinor},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyDependencyBump(tc.title, tc.body, tc.labels); got != tc.want {
				t.Fatalf("ClassifyDependencyBump(%q) = %q, want %q", tc.title, got, tc.want)
			}
		})
	}
}
