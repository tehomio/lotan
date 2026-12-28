package researchstd_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/researchstd"
)

var reviewDay = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

func source(id, status, supersededBy string, domains ...string) researchstd.Source {
	return researchstd.Source{
		ID: id, Org: "Org", Title: "Title " + id, Year: 2025, Ref: "https://example.com/" + id,
		ReviewedAt: reviewDay.Format(time.DateOnly), Status: status, SupersededBy: supersededBy,
		Domains: domains, KeyFindings: []string{"finding"},
	}
}

// fixture: "a" (skill), "b" (skill+persona), "old" superseded by "a".
func fixture() *researchstd.Catalog {
	return &researchstd.Catalog{
		SchemaVersion: researchstd.SchemaVersion, CatalogVersion: "test",
		Sources: []researchstd.Source{
			source("a", researchstd.StatusActive, "", researchstd.DomainSkill),
			source("b", researchstd.StatusActive, "", researchstd.DomainSkill, researchstd.DomainPersona),
			source("old", researchstd.StatusSuperseded, "a", researchstd.DomainSkill),
		},
	}
}

func suite(domain string, rules ...researchstd.RuleCitation) researchstd.DomainSuite {
	return researchstd.DomainSuite{Domain: domain, SchemaVersion: 1, StandardsVersion: "v1", Rules: rules}
}

func cite(rule string, ids ...string) researchstd.RuleCitation {
	return researchstd.RuleCitation{ID: rule, Sources: ids}
}

type key struct{ code, domain, rule, source string }

func keys(fs []researchstd.Finding) []key {
	out := make([]key, len(fs))
	for i, f := range fs {
		out[i] = key{f.Code, f.Domain, f.RuleID, f.SourceID}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan standards` cross-suite integrity and staleness subcommand family
func TestEmbeddedCatalogLoads(t *testing.T) {
	cat, err := researchstd.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantDomains := []string{researchstd.DomainSkill, researchstd.DomainPersona, researchstd.DomainContext, researchstd.DomainSpec}
	if !slices.Equal(researchstd.Domains, wantDomains) {
		t.Fatalf("Domains = %v, want %v", researchstd.Domains, wantDomains)
	}
	for _, id := range []string{"iso:29148", "ietf:rfc8174", "mavin:ears", "adzic:sbe", "evans:ddd", "fowler:sdd", "openspec:spec"} {
		src, ok := cat.Source(id)
		if !ok || src.Status != researchstd.StatusActive || !slices.Contains(src.Domains, researchstd.DomainSpec) {
			t.Errorf("spec source %q = %+v (ok=%v), want active source in spec domain", id, src, ok)
		}
	}
	if src, ok := cat.Source("chroma:context-rot"); !ok || !slices.Contains(src.Domains, researchstd.DomainSpec) {
		t.Errorf("chroma:context-rot = %+v (ok=%v), want spec domain included", src, ok)
	}
}

func TestCheckFlagsUnresolvedAndSupersededCitations(t *testing.T) {
	fs := researchstd.Check(fixture(), []researchstd.DomainSuite{
		suite(researchstd.DomainSkill, cite("r1", "a", "b", "missing"), cite("r2", "old")),
	}, reviewDay)
	want := []key{
		{researchstd.CodeUnknownSource, "skill", "r1", "missing"},
		{researchstd.CodeSupersededCitation, "skill", "r2", "old"},
	}
	if got := keys(fs); !slices.Equal(got, want) {
		t.Fatalf("findings = %+v, want %+v", got, want)
	}
	if !researchstd.HasErrors(fs) {
		t.Fatal("citation findings must be errors")
	}
}

func TestCheckReportsOrphansOnlyWhenEveryDeclaredDomainIsSupplied(t *testing.T) {
	tests := []struct {
		name   string
		suites []researchstd.DomainSuite
		want   []key
	}{
		{
			name:   "declared domain absent is not judged",
			suites: []researchstd.DomainSuite{suite(researchstd.DomainSkill, cite("r1", "a"))},
		},
		{
			name: "uncited in all declared domains",
			suites: []researchstd.DomainSuite{
				suite(researchstd.DomainSkill, cite("r1", "a")),
				suite(researchstd.DomainPersona),
			},
			want: []key{{researchstd.CodeOrphanSource, "", "", "b"}},
		},
		{
			name: "cited in one declared domain",
			suites: []researchstd.DomainSuite{
				suite(researchstd.DomainSkill, cite("r1", "a", "b")),
				suite(researchstd.DomainPersona),
			},
		},
		{
			name: "citation from an undeclared domain does not count",
			suites: []researchstd.DomainSuite{
				suite(researchstd.DomainSkill, cite("r1", "b")),
				suite(researchstd.DomainContext, cite("c1", "a")),
			},
			want: []key{{researchstd.CodeOrphanSource, "", "", "a"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := keys(researchstd.Check(fixture(), tt.suites, reviewDay))
			if !slices.Equal(got, tt.want) {
				t.Fatalf("findings = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCheckFlagsStaleActiveSourcesAsWarnings(t *testing.T) {
	cat := fixture()
	suites := []researchstd.DomainSuite{
		suite(researchstd.DomainSkill, cite("r1", "a")),
		suite(researchstd.DomainPersona, cite("p1", "b")),
	}
	tests := []struct {
		name string
		now  time.Time
		want []key
	}{
		{name: "at threshold", now: reviewDay.AddDate(0, 0, researchstd.DefaultStaleDays).Add(23 * time.Hour)},
		{
			name: "one day past threshold",
			now:  reviewDay.AddDate(0, 0, researchstd.DefaultStaleDays+1),
			// "old" is superseded and is never stale.
			want: []key{
				{researchstd.CodeStaleSource, "", "", "a"},
				{researchstd.CodeStaleSource, "", "", "b"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := researchstd.Check(cat, suites, tt.now)
			if got := keys(fs); !slices.Equal(got, tt.want) {
				t.Fatalf("findings = %+v, want %+v", got, tt.want)
			}
			if researchstd.HasErrors(fs) {
				t.Fatal("staleness must only warn")
			}
		})
	}
}

func TestCheckRejectsInconsistentSuites(t *testing.T) {
	bad := suite(researchstd.DomainPersona)
	bad.SchemaVersion = 2
	empty := suite(researchstd.DomainContext)
	empty.StandardsVersion = " "
	fs := researchstd.Check(fixture(), []researchstd.DomainSuite{
		suite(researchstd.DomainSkill, cite("r1", "a", "b")),
		suite(researchstd.DomainSkill),
		suite("bogus"),
		bad,
		empty,
	}, reviewDay)
	want := []key{
		{researchstd.CodeInvalidSuite, "skill", "", ""},
		{researchstd.CodeInvalidSuite, "bogus", "", ""},
		{researchstd.CodeInvalidSuite, "persona", "", ""},
		{researchstd.CodeInvalidSuite, "context", "", ""},
	}
	if got := keys(fs); !slices.Equal(got, want) {
		t.Fatalf("findings = %+v, want %+v", got, want)
	}
}

func TestCheckReportsInvalidCatalog(t *testing.T) {
	cat := fixture()
	cat.Sources[2].SupersededBy = "nowhere"
	got := keys(researchstd.Check(cat, nil, reviewDay))
	if want := []key{{researchstd.CodeInvalidCatalog, "", "", ""}}; !slices.Equal(got, want) {
		t.Fatalf("findings = %+v, want %+v", got, want)
	}
}

func TestParseRefusesInvalidCatalogs(t *testing.T) {
	const head = "schema_version = 1\ncatalog_version = \"t\"\n"
	const good = `
[[sources]]
id = "a"
org = "O"
title = "T"
year = 2025
ref = "r"
reviewed_at = "2026-12-09"
status = "active"
domains = ["skill"]
key_findings = ["k"]
`
	if _, err := researchstd.Parse([]byte(head+good), "ok.toml"); err != nil {
		t.Fatalf("valid catalog refused: %v", err)
	}
	tests := map[string]string{
		"unknown key":           head + good + "extra = 1\n",
		"schema version":        "schema_version = 2\ncatalog_version = \"t\"\n" + good,
		"duplicate id":          head + good + good,
		"bad date":              head + strings.Replace(good, `"2026-12-09"`, `"Dec 2026"`, 1),
		"bad status":            head + strings.Replace(good, `"active"`, `"retired"`, 1),
		"bad domain":            head + strings.Replace(good, `["skill"]`, `["skills"]`, 1),
		"no key findings":       head + strings.Replace(good, `["k"]`, `[]`, 1),
		"superseded no target":  head + strings.Replace(good, `"active"`, `"superseded"`, 1),
		"superseded to itself":  head + strings.Replace(good, `status = "active"`, "status = \"superseded\"\nsuperseded_by = \"a\"", 1),
		"active with successor": head + strings.Replace(good, `status = "active"`, "status = \"active\"\nsuperseded_by = \"a\"", 1),
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := researchstd.Parse([]byte(data), "bad.toml"); !errors.Is(err, researchstd.ErrInvalid) {
				t.Fatalf("Parse error = %v, want ErrInvalid", err)
			}
		})
	}
}
