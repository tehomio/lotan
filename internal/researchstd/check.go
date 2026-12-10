package researchstd

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Check validates the domain suites against the catalog at now and returns
// every finding, in a deterministic order: catalog and suite shape, then each
// suite's citations in rule order, then orphaned and stale sources in catalog
// order. An invalid catalog yields a single invalid-catalog finding.
//
// Errors are integrity failures:
//   - invalid-suite: an unknown or repeated domain, a schema_version that is
//     not positive or differs between suites, or an empty standards_version;
//   - unknown-source: a rule cites an ID the catalog does not define;
//   - superseded-citation: a rule cites a superseded source instead of its
//     replacement;
//   - orphan-source: an active source is cited by no rule in any of its
//     declared domains. It is reported only when every declared domain has a
//     suite in suites, so a partial check never guesses about absent domains.
//
// Warnings are advisory:
//   - stale-source: an active source was last reviewed more than
//     DefaultStaleDays days before now.
func Check(cat *Catalog, suites []DomainSuite, now time.Time) []Finding {
	if cat == nil {
		return []Finding{{Code: CodeInvalidCatalog, Severity: SeverityError, Message: "no research catalog"}}
	}
	if err := cat.Validate(); err != nil {
		return []Finding{{Code: CodeInvalidCatalog, Severity: SeverityError, Message: err.Error()}}
	}
	out := checkSuites(suites)
	// cited[domain][sourceID] is true when a rule of that domain cites it.
	cited := map[string]map[string]bool{}
	for _, s := range suites {
		if cited[s.Domain] == nil {
			cited[s.Domain] = map[string]bool{}
		}
		for _, r := range s.Rules {
			for _, id := range r.Sources {
				cited[s.Domain][id] = true
				out = append(out, checkCitation(cat, s.Domain, r.ID, id)...)
			}
		}
	}
	for _, src := range cat.Sources {
		if src.Status != StatusActive {
			continue
		}
		if orphaned(src, cited) {
			out = append(out, Finding{
				Code: CodeOrphanSource, Severity: SeverityError, SourceID: src.ID,
				Message: fmt.Sprintf("active source %q is cited by no rule in its domains (%s)", src.ID, strings.Join(src.Domains, ", ")),
			})
		}
		if src.Stale(now, DefaultStaleDays) {
			age, _ := src.AgeDays(now)
			out = append(out, Finding{
				Code: CodeStaleSource, Severity: SeverityWarning, SourceID: src.ID,
				Message: fmt.Sprintf("source %q was last reviewed %d days ago (%s); threshold is %d days", src.ID, age, src.ReviewedAt, DefaultStaleDays),
			})
		}
	}
	return out
}

func checkSuites(suites []DomainSuite) []Finding {
	var out []Finding
	bad := func(domain, format string, args ...any) {
		out = append(out, Finding{Code: CodeInvalidSuite, Severity: SeverityError, Domain: domain, Message: fmt.Sprintf(format, args...)})
	}
	seen := map[string]bool{}
	schema := 0
	for _, s := range suites {
		switch {
		case !slices.Contains(Domains, s.Domain):
			bad(s.Domain, "domain %q must be one of %s", s.Domain, strings.Join(Domains, ", "))
		case seen[s.Domain]:
			bad(s.Domain, "domain %q is supplied twice", s.Domain)
		}
		seen[s.Domain] = true
		switch {
		case s.SchemaVersion <= 0:
			bad(s.Domain, "domain %q: schema_version %d is not valid", s.Domain, s.SchemaVersion)
		case schema == 0:
			schema = s.SchemaVersion
		case s.SchemaVersion != schema:
			bad(s.Domain, "domain %q: schema_version %d differs from %d", s.Domain, s.SchemaVersion, schema)
		}
		if strings.TrimSpace(s.StandardsVersion) == "" {
			bad(s.Domain, "domain %q: standards_version is empty", s.Domain)
		}
	}
	return out
}

func checkCitation(cat *Catalog, domain, ruleID, id string) []Finding {
	src, ok := cat.Source(id)
	switch {
	case !ok:
		return []Finding{{
			Code: CodeUnknownSource, Severity: SeverityError, Domain: domain, RuleID: ruleID, SourceID: id,
			Message: fmt.Sprintf("%s rule %q cites unknown source %q", domain, ruleID, id),
		}}
	case src.Status == StatusSuperseded:
		return []Finding{{
			Code: CodeSupersededCitation, Severity: SeverityError, Domain: domain, RuleID: ruleID, SourceID: id,
			Message: fmt.Sprintf("%s rule %q cites superseded source %q; cite %q instead", domain, ruleID, id, src.SupersededBy),
		}}
	}
	return nil
}

// orphaned reports whether every declared domain of src has a suite and none
// of them cites src.
func orphaned(src Source, cited map[string]map[string]bool) bool {
	for _, d := range src.Domains {
		ids, supplied := cited[d]
		if !supplied || ids[src.ID] {
			return false
		}
	}
	return true
}
