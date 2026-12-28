// The offline `standards` command family: status and check over the shared
// research registry and the four embedded domain manifests.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/personastd"
	"github.com/tehomio/lotan/internal/researchstd"
	"github.com/tehomio/lotan/internal/skillstd"
	"github.com/tehomio/lotan/internal/specstd"
)

const (
	standardsSubcommand = "standards"

	standardsStatusAction = "status"
	standardsCheckAction  = "check"

	standardsStatusSchema = "lotan.standards.status/v1"
	standardsCheckSchema  = "lotan.standards.check/v1"
)

// standardsNow is the clock staleness is judged against; a test pins it.
var standardsNow = time.Now

// runStandardsSubcommand dispatches `standards <action>`. Both actions are
// offline: they read only the catalog and manifests compiled into the binary,
// install no telemetry (see run) and exit 0 (valid), 1 (integrity failure) or
// 2 (usage or operational failure).
func runStandardsSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: standards: an action is required\n", config.Program)
		standardsUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		standardsUsage(stdout)
		return exitOK
	case standardsStatusAction:
		return runStandardsStatus(rest, opts, stdout, stderr)
	case standardsCheckAction:
		return runStandardsCheck(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: standards: unknown action %q\n", config.Program, action)
	standardsUsage(stderr)
	return exitUsage
}

// builtinSuites describes the four embedded domain manifests to
// researchstd.Check.
func builtinSuites() ([]researchstd.DomainSuite, error) {
	sk, err := skillstd.Builtin()
	if err != nil {
		return nil, err
	}
	pe, err := personastd.Builtin()
	if err != nil {
		return nil, err
	}
	cx, err := contextstd.Builtin()
	if err != nil {
		return nil, err
	}
	sp, err := specstd.Builtin()
	if err != nil {
		return nil, err
	}
	suite := func(domain string, schema int, version string, n int, rule func(int) (string, []string, bool)) researchstd.DomainSuite {
		s := researchstd.DomainSuite{Domain: domain, SchemaVersion: schema, StandardsVersion: version}
		for i := range n {
			if id, sources, active := rule(i); active {
				s.Rules = append(s.Rules, researchstd.RuleCitation{ID: id, Sources: sources})
			}
		}
		return s
	}
	return []researchstd.DomainSuite{
		suite(researchstd.DomainSkill, sk.SchemaVersion, sk.StandardsVersion, len(sk.Rules), func(i int) (string, []string, bool) {
			r := sk.Rules[i]
			return r.ID, r.Sources, !r.Suppressed
		}),
		suite(researchstd.DomainPersona, pe.SchemaVersion, pe.StandardsVersion, len(pe.Rules), func(i int) (string, []string, bool) {
			r := pe.Rules[i]
			return r.ID, r.Sources, !r.Suppressed
		}),
		cx.Suite(),
		sp.Suite(),
	}, nil
}

type standardsSourceStatus struct {
	ID           string         `json:"id"`
	ReviewedAt   string         `json:"reviewed_at"`
	Status       string         `json:"status"`
	SupersededBy string         `json:"superseded_by,omitempty"`
	Domains      []string       `json:"domains"`
	CitingRules  map[string]int `json:"citing_rules"`
	AgeDays      int            `json:"age_days"`
	Stale        bool           `json:"stale"`
}

type standardsStatusDoc struct {
	Schema         string                  `json:"schema"`
	CatalogVersion string                  `json:"catalog_version"`
	AsOf           string                  `json:"as_of"`
	StaleDays      int                     `json:"stale_days"`
	Stale          int                     `json:"stale"`
	Sources        []standardsSourceStatus `json:"sources"`
}

func runStandardsStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(standardsStatusAction)
	staleDays := f.fs.Int("stale-days", researchstd.DefaultStaleDays, "review age in days past which an active source is stale")
	if code, ok := parseSubcommand(f.fs, argv, standardsUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(f.fs, 0, standardsUsage, stderr); !ok {
		return code
	}
	if *staleDays < 0 {
		scrubbedPrintf(stderr, "%s: standards status: --stale-days must not be negative\n", config.Program)
		return exitUsage
	}
	cat, err := researchstd.Load()
	if err != nil {
		return admissionError(stderr, err)
	}
	suites, err := builtinSuites()
	if err != nil {
		return admissionError(stderr, err)
	}
	now := standardsNow()
	doc := standardsStatusDoc{
		Schema: standardsStatusSchema, CatalogVersion: cat.CatalogVersion,
		AsOf: now.UTC().Format(researchstd.ReviewedAtLayout), StaleDays: *staleDays,
		Sources: []standardsSourceStatus{},
	}
	for _, src := range cat.Sources {
		age, err := src.AgeDays(now.UTC())
		if err != nil {
			return admissionError(stderr, err)
		}
		st := standardsSourceStatus{
			ID: src.ID, ReviewedAt: src.ReviewedAt, Status: src.Status, SupersededBy: src.SupersededBy,
			Domains: src.Domains, CitingRules: map[string]int{}, AgeDays: age, Stale: src.Stale(now.UTC(), *staleDays),
		}
		for _, domain := range researchstd.Domains {
			st.CitingRules[domain] = 0
		}
		for _, s := range suites {
			for _, r := range s.Rules {
				for _, id := range r.Sources {
					if id == src.ID {
						st.CitingRules[s.Domain]++
					}
				}
			}
		}
		if st.Stale {
			doc.Stale++
		}
		doc.Sources = append(doc.Sources, st)
	}
	if f.json(opts) {
		out, err := encodeJSONDocument(doc)
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", out)
		return exitOK
	}
	scrubbedPrintf(stdout, "%s", standardsStatusText(doc))
	return exitOK
}

func standardsStatusText(d standardsStatusDoc) string {
	var b strings.Builder
	fmt.Fprintf(&b, "catalog %s as of %s: %d sources, %d stale (> %d days)\n", d.CatalogVersion, d.AsOf, len(d.Sources), d.Stale, d.StaleDays)
	for _, s := range d.Sources {
		flag := ""
		if s.Stale {
			flag = " STALE"
		}
		fmt.Fprintf(&b, "  %-26s %-10s reviewed %s (%d days)  skill=%d persona=%d context=%d spec=%d%s\n",
			s.ID, s.Status, s.ReviewedAt, s.AgeDays,
			s.CitingRules[researchstd.DomainSkill], s.CitingRules[researchstd.DomainPersona], s.CitingRules[researchstd.DomainContext], s.CitingRules[researchstd.DomainSpec], flag)
	}
	return b.String()
}

type standardsDomainSummary struct {
	Domain           string `json:"domain"`
	SchemaVersion    int    `json:"schema_version"`
	StandardsVersion string `json:"standards_version"`
	Rules            int    `json:"rules"`
}

type standardsCheckDoc struct {
	Schema         string                   `json:"schema"`
	CatalogVersion string                   `json:"catalog_version"`
	Valid          bool                     `json:"valid"`
	Errors         int                      `json:"errors"`
	Warnings       int                      `json:"warnings"`
	Domains        []standardsDomainSummary `json:"domains"`
	Findings       []researchstd.Finding    `json:"findings"`
}

func runStandardsCheck(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(standardsCheckAction)
	if code, ok := parseSubcommand(f.fs, argv, standardsUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(f.fs, 0, standardsUsage, stderr); !ok {
		return code
	}
	cat, err := researchstd.Load()
	if err != nil {
		return admissionError(stderr, err)
	}
	suites, err := builtinSuites()
	if err != nil {
		return admissionError(stderr, err)
	}
	findings := researchstd.Check(cat, suites, standardsNow())
	doc := standardsCheckDoc{
		Schema: standardsCheckSchema, CatalogVersion: cat.CatalogVersion,
		Valid: !researchstd.HasErrors(findings), Domains: []standardsDomainSummary{}, Findings: []researchstd.Finding{},
	}
	if findings != nil {
		doc.Findings = findings
	}
	for _, fd := range findings {
		if fd.Severity == researchstd.SeverityError {
			doc.Errors++
		} else {
			doc.Warnings++
		}
	}
	for _, s := range suites {
		doc.Domains = append(doc.Domains, standardsDomainSummary{s.Domain, s.SchemaVersion, s.StandardsVersion, len(s.Rules)})
	}
	text := standardsCheckText(doc)
	return finish(f.json(opts), text, func() ([]byte, error) { return encodeJSONDocument(doc) }, !doc.Valid, stdout, stderr)
}

func standardsCheckText(d standardsCheckDoc) string {
	var b strings.Builder
	for _, s := range d.Domains {
		fmt.Fprintf(&b, "%-8s standards %s (schema %d): %d rules\n", s.Domain, s.StandardsVersion, s.SchemaVersion, s.Rules)
	}
	for _, f := range d.Findings {
		fmt.Fprintf(&b, "%s: %s: %s\n", f.Severity, f.Code, f.Message)
	}
	fmt.Fprintf(&b, "%d errors, %d warnings\n", d.Errors, d.Warnings)
	return b.String()
}

func standardsUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s standards status [--stale-days N] [--json]
       %[1]s standards check [--json]

Report the review freshness and per-domain citation counts of the research
sources behind the skill, persona, context and spec standards (status), and verify
that every rule cites an active source and no active source is orphaned (check).
Both read only the catalog and manifests compiled into the binary.
--json is accepted before the subcommand (%[1]s --json standards ...) and after
the action. Exit 0: valid (stale sources only warn); 1: integrity failure;
2: usage or operational failure.
`, config.Program)
	_, _ = io.WriteString(w, text)
}
