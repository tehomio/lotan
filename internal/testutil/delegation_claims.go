// Package testutil: delegation_claims.go is the single normative home of the
// delegation-guard claim-line grammar. A delegation guard's doc comment on
// its named test function makes machine-checkable claims about a mutation
// ladder: which rungs exist, what each rung's mutant is claimed to kill (or
// survive, or be rejected by the build gate), and roll-up KILLS/EXCLUSIVE/
// TOTALS lines. This file parses that doc comment into a DelegationClaims
// value; nothing here executes a mutant or judges a claim against reality —
// that is the harness's job elsewhere. This file only turns prose into data.
//
// GRAMMAR (normative — implement/read exactly this, nothing looser):
//
//   - Rung definition line: a line matching `^\s*` + rungPrefix + `[0-9]+[a-z]?\s{2,}`
//     (the rung id is the first field, followed by two or more spaces). A
//     second definition line for the same id is a parse error. An entry spans
//     from its definition line until the next definition line or the end of
//     the doc comment.
//
//   - Within an entry, the FIRST occurrence of "->" (on any line of the
//     entry) starts the verdict. Tokens are read from the remainder of that
//     line, one recognized token per comma-separated segment (segments are
//     split honoring parentheses, so a name containing a comma cannot split
//     a DECL/BEHAVIOUR token in two). Each segment need only begin with a
//     recognized token — trailing prose on the same segment (an inline
//     annotation such as "OPT alone. Nothing else in the package sees it")
//     is not itself a further token and is not an error. Any following line
//     that, split the same way, consists ONLY of segments that are each
//     ENTIRELY a recognized token (no trailing prose) extends the list; the
//     first line that does not stops the extension. Recognized tokens:
//     "DELEG", "OPT",
//     "DECL(<name>)"       (name = any characters up to the FIRST ")"),
//     "BEHAVIOUR(<name>)"  (name = any characters up to the FIRST ")"),
//     "*** SURVIVES ***"   (must be the entry's only token; sets Survives),
//     "GATE-REJECTED(vet)" (must be the entry's only token; sets GateRejected).
//     The name is matched with `[^)]*`, so it stops at the FIRST closing
//     paren rather than a balanced one: a name containing ")" cannot be
//     expressed. (Segment splitting IS paren-aware, so a name containing a
//     comma is fine; only ")" is off limits.)
//     An entry with no "->" anywhere in it is a parse error. A segment that
//     begins with none of the recognized tokens is a parse error naming the
//     rung and the offending SEGMENT (not the whole line it came from).
//
//   - KILLS line: `^\s*KILLS (<token>): {([^}]*)}` — ids inside the braces
//     are comma-separated and may be empty. A duplicate KILLS line for the
//     same token is a parse error.
//
//   - EXCLUSIVE line: the same shape as KILLS, with EXCLUSIVE in place of
//     KILLS.
//
//   - TOTALS line: `^\s*LADDER TOTALS: defined=(\d+) scored=(\d+) gate-rejected=(\d+) survivors=(\d+)`.
//     At most one is permitted; a second, or a line beginning "LADDER
//     TOTALS:" that does not match this exact shape, is a parse error. Its
//     presence sets HasTotals.
//
//   - Cited ids: every match of `\b` + rungPrefix + `[0-9]+[a-z]?\b` anywhere
//     in the doc text, including inside rung definitions, deduped and sorted.
//
//   - Every id listed inside a KILLS or EXCLUSIVE brace set must itself match
//     the rung-id pattern, or it is a parse error.
//
// All returned id slices are sorted with sort.Strings; Rungs is returned in
// header order (the order rungs were defined in the doc comment). Every
// error is produced with fmt.Errorf, and MOST of them quote some offending
// text: the line-oriented ones (duplicate rung definition, missing "->",
// duplicate/malformed KILLS, EXCLUSIVE and LADDER TOTALS lines, invalid rung
// id) quote the line, and the token-oriented ones quote just the offending
// segment or token. That is a tendency, not a guarantee — do not rely on it
// to locate a failure. The exceptions: the three structural failures (source
// does not parse, guardTest not found, guardTest has no doc comment) name no
// location at all, because none applies; the "must be the entry's only
// token" error names the rung and the two constants it is about rather than
// the text that violated it; and the unbalanced-parentheses error quotes the
// WHOLE string being split, not the segment within it. Rung-scoped errors do
// all carry the rung id.
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package testutil

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strings"
)

// DelegationClaims is the parsed content of one delegation guard's claim
// doc comment.
type DelegationClaims struct {
	Rungs     []ClaimRung         // in header order
	Kills     map[string][]string // token -> sorted rung ids, one entry per KILLS line
	Exclusive map[string][]string // token -> sorted rung ids, one entry per EXCLUSIVE line
	Totals    ClaimTotals
	HasTotals bool
	Cited     []string // every rung-id token cited anywhere, sorted, deduped
}

// ClaimRung is one rung's claimed verdict.
type ClaimRung struct {
	ID           string
	Kill         []string // row tokens, empty for survivors/gate-rejected
	Survives     bool
	GateRejected bool
}

// ClaimTotals is the parsed LADDER TOTALS line.
type ClaimTotals struct {
	Defined      int
	Scored       int
	GateRejected int
	Survivors    int
}

const (
	claimSurvivesToken = "*** SURVIVES ***"
	claimGateRejToken  = "GATE-REJECTED(vet)"
)

var (
	claimSurvivesRe = regexp.MustCompile(`^\*\*\* SURVIVES \*\*\*`)
	claimGateRejRe  = regexp.MustCompile(`^GATE-REJECTED\(vet\)`)
	claimDeclRe     = regexp.MustCompile(`^DECL\(([^)]*)\)`)
	claimBehRe      = regexp.MustCompile(`^BEHAVIOUR\(([^)]*)\)`)
	claimDelegRe    = regexp.MustCompile(`^DELEG\b`)
	claimOptRe      = regexp.MustCompile(`^OPT\b`)

	claimTotalsPrefixRe = regexp.MustCompile(`^\s*LADDER TOTALS:`)
	claimTotalsRe       = regexp.MustCompile(`^\s*LADDER TOTALS: defined=(\d+) scored=(\d+) gate-rejected=(\d+) survivors=(\d+)\s*$`)
	claimKillsRe        = regexp.MustCompile(`^\s*KILLS ([^:]+): \{([^}]*)\}`)
	claimExclusiveRe    = regexp.MustCompile(`^\s*EXCLUSIVE ([^:]+): \{([^}]*)\}`)
)

// ParseDelegationClaims parses the doc comment of the *ast.FuncDecl named
// guardTest inside src, using rungPrefix (e.g. "G", "P") as the rung-id
// prefix, and returns the claims it makes.
func ParseDelegationClaims(src []byte, guardTest, rungPrefix string) (DelegationClaims, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "guard.go", src, parser.ParseComments)
	if err != nil {
		return DelegationClaims{}, fmt.Errorf("testutil: parse source: %w", err)
	}

	fn := findClaimFuncDecl(file, guardTest)
	if fn == nil {
		return DelegationClaims{}, fmt.Errorf("testutil: no func %s found in source", guardTest)
	}
	if fn.Doc == nil {
		return DelegationClaims{}, fmt.Errorf("testutil: func %s has no doc comment", guardTest)
	}

	doc := fn.Doc.Text()
	lines := strings.Split(doc, "\n")

	rungDefRe := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(rungPrefix) + `[0-9]+[a-z]?\s{2,}`)
	rungIDRe := regexp.MustCompile(`^` + regexp.QuoteMeta(rungPrefix) + `[0-9]+[a-z]?$`)
	citedRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(rungPrefix) + `[0-9]+[a-z]?\b`)

	claims := DelegationClaims{
		Kills:     map[string][]string{},
		Exclusive: map[string][]string{},
	}

	entries, err := splitClaimEntries(lines, rungDefRe)
	if err != nil {
		return DelegationClaims{}, err
	}
	for _, e := range entries {
		rung, err := parseClaimEntry(e.id, e.lines)
		if err != nil {
			return DelegationClaims{}, err
		}
		claims.Rungs = append(claims.Rungs, rung)
	}

	if err := parseClaimRollups(lines, rungIDRe, &claims); err != nil {
		return DelegationClaims{}, err
	}

	citedSet := map[string]bool{}
	for _, m := range citedRe.FindAllString(doc, -1) {
		citedSet[m] = true
	}
	for id := range citedSet {
		claims.Cited = append(claims.Cited, id)
	}
	sort.Strings(claims.Cited)

	return claims, nil
}

func findClaimFuncDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if ok && fd.Name != nil && fd.Name.Name == name {
			return fd
		}
	}
	return nil
}

type claimRawEntry struct {
	id    string
	lines []string
}

// splitClaimEntries locates every rung-definition line and slices the doc
// into per-rung line ranges, each running from its definition line to the
// next definition line (or end of doc).
func splitClaimEntries(lines []string, rungDefRe *regexp.Regexp) ([]claimRawEntry, error) {
	seen := map[string]bool{}
	var defIdx []int
	var defID []string
	for i, line := range lines {
		if !rungDefRe.MatchString(line) {
			continue
		}
		id := strings.Fields(strings.TrimSpace(line))[0]
		if seen[id] {
			return nil, fmt.Errorf("testutil: duplicate rung definition %q: %q", id, line)
		}
		seen[id] = true
		defIdx = append(defIdx, i)
		defID = append(defID, id)
	}
	entries := make([]claimRawEntry, 0, len(defIdx))
	for i, start := range defIdx {
		end := len(lines)
		if i+1 < len(defIdx) {
			end = defIdx[i+1]
		}
		entries = append(entries, claimRawEntry{id: defID[i], lines: lines[start:end]})
	}
	return entries, nil
}

// parseClaimEntry parses one rung's entry lines (starting with its
// definition line) into a ClaimRung.
func parseClaimEntry(id string, lines []string) (ClaimRung, error) {
	rung := ClaimRung{ID: id}

	arrowLineIdx := -1
	arrowRest := ""
	for i, line := range lines {
		if idx := strings.Index(line, "->"); idx >= 0 {
			arrowLineIdx = i
			arrowRest = line[idx+len("->"):]
			break
		}
	}
	if arrowLineIdx < 0 {
		return ClaimRung{}, fmt.Errorf("testutil: rung %s has no -> arrow: %q", id, strings.TrimSpace(lines[0]))
	}

	tokens, err := claimTokensFromArrowLine(arrowRest)
	if err != nil {
		return ClaimRung{}, fmt.Errorf("testutil: rung %s: %w", id, err)
	}

	for i := arrowLineIdx + 1; i < len(lines); i++ {
		more, ok := claimTokensFromStrictLine(lines[i])
		if !ok {
			break
		}
		tokens = append(tokens, more...)
	}

	for _, tok := range tokens {
		switch {
		case tok == "DELEG" || tok == "OPT":
			rung.Kill = append(rung.Kill, tok)
		case strings.HasPrefix(tok, "DECL(") || strings.HasPrefix(tok, "BEHAVIOUR("):
			rung.Kill = append(rung.Kill, tok)
		case tok == claimSurvivesToken:
			rung.Survives = true
		case tok == claimGateRejToken:
			rung.GateRejected = true
		default:
			return ClaimRung{}, fmt.Errorf("testutil: rung %s: unrecognized token %q", id, tok)
		}
	}

	if (rung.Survives || rung.GateRejected) && len(tokens) != 1 {
		return ClaimRung{}, fmt.Errorf("testutil: rung %s: %q/%q must be the entry's only token", id, claimSurvivesToken, claimGateRejToken)
	}

	return rung, nil
}

// claimTokensFromArrowLine extracts one leading recognized token per
// comma-separated segment of the arrow line's remainder, ignoring any
// trailing prose within a segment. A segment with no recognized leading
// token is a parse error.
func claimTokensFromArrowLine(rest string) ([]string, error) {
	segments, err := splitClaimSegments(rest)
	if err != nil {
		return nil, err
	}
	tokens := make([]string, 0, len(segments))
	for _, seg := range segments {
		tok, matched, _ := claimLeadingToken(seg)
		if !matched {
			return nil, fmt.Errorf("unrecognized token %q", strings.TrimSpace(seg))
		}
		tokens = append(tokens, tok)
	}
	return tokens, nil
}

// claimTokensFromStrictLine extracts tokens from a continuation line only
// when EVERY comma-separated segment of that line is, in its entirety
// (after trimming), a single recognized token. Returns ok=false (no error)
// when the line does not qualify, signalling the caller to stop extending.
func claimTokensFromStrictLine(line string) ([]string, bool) {
	if strings.TrimSpace(line) == "" {
		return nil, false
	}
	segments, err := splitClaimSegments(line)
	if err != nil || len(segments) == 0 {
		return nil, false
	}
	tokens := make([]string, 0, len(segments))
	for _, seg := range segments {
		tok, matched, matchedLen := claimLeadingToken(seg)
		if !matched || matchedLen != len(strings.TrimSpace(seg)) {
			return nil, false
		}
		tokens = append(tokens, tok)
	}
	return tokens, true
}

// claimLeadingToken reports the recognized token, if any, at the start of
// the trimmed segment, plus how many bytes of the trimmed segment it
// consumed.
func claimLeadingToken(seg string) (token string, ok bool, consumed int) {
	s := strings.TrimSpace(seg)
	switch {
	case claimSurvivesRe.MatchString(s):
		return claimSurvivesToken, true, len(claimSurvivesToken)
	case claimGateRejRe.MatchString(s):
		return claimGateRejToken, true, len(claimGateRejToken)
	case claimDeclRe.MatchString(s):
		m := claimDeclRe.FindStringSubmatchIndex(s)
		name := claimDeclRe.FindStringSubmatch(s)[1]
		return "DECL(" + name + ")", true, m[1]
	case claimBehRe.MatchString(s):
		m := claimBehRe.FindStringSubmatchIndex(s)
		name := claimBehRe.FindStringSubmatch(s)[1]
		return "BEHAVIOUR(" + name + ")", true, m[1]
	case claimDelegRe.MatchString(s):
		return "DELEG", true, len("DELEG")
	case claimOptRe.MatchString(s):
		return "OPT", true, len("OPT")
	default:
		return "", false, 0
	}
}

// splitClaimSegments splits s on top-level commas, honoring parentheses (a
// comma inside "(...)" does not split), trims each segment and drops empty
// segments (e.g. a trailing comma).
func splitClaimSegments(s string) ([]string, error) {
	var segments []string
	depth := 0
	start := 0
	flush := func(end int) {
		seg := strings.TrimSpace(s[start:end])
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced parentheses in %q", s)
			}
		case ',':
			if depth == 0 {
				flush(i)
				start = i + 1
			}
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("unbalanced parentheses in %q", s)
	}
	flush(len(s))
	return segments, nil
}

// parseClaimRollups scans every line of the doc for KILLS, EXCLUSIVE and
// LADDER TOTALS lines and fills them into claims.
func parseClaimRollups(lines []string, rungIDRe *regexp.Regexp, claims *DelegationClaims) error {
	seenKills := map[string]bool{}
	seenExclusive := map[string]bool{}
	haveTotals := false

	for _, line := range lines {
		if m := claimKillsRe.FindStringSubmatch(line); m != nil {
			tok := strings.TrimSpace(m[1])
			if seenKills[tok] {
				return fmt.Errorf("testutil: duplicate KILLS line for %q: %q", tok, line)
			}
			seenKills[tok] = true
			ids, err := parseClaimIDSet(m[2], rungIDRe, line)
			if err != nil {
				return err
			}
			claims.Kills[tok] = ids
			continue
		}
		if m := claimExclusiveRe.FindStringSubmatch(line); m != nil {
			tok := strings.TrimSpace(m[1])
			if seenExclusive[tok] {
				return fmt.Errorf("testutil: duplicate EXCLUSIVE line for %q: %q", tok, line)
			}
			seenExclusive[tok] = true
			ids, err := parseClaimIDSet(m[2], rungIDRe, line)
			if err != nil {
				return err
			}
			claims.Exclusive[tok] = ids
			continue
		}
		if claimTotalsPrefixRe.MatchString(line) {
			m := claimTotalsRe.FindStringSubmatch(line)
			if m == nil {
				return fmt.Errorf("testutil: malformed LADDER TOTALS line: %q", line)
			}
			if haveTotals {
				return fmt.Errorf("testutil: duplicate LADDER TOTALS line: %q", line)
			}
			haveTotals = true
			claims.Totals = ClaimTotals{
				Defined:      atoiMust(m[1]),
				Scored:       atoiMust(m[2]),
				GateRejected: atoiMust(m[3]),
				Survivors:    atoiMust(m[4]),
			}
		}
	}
	claims.HasTotals = haveTotals
	return nil
}

// parseClaimIDSet parses a comma-separated (possibly empty) id set from
// inside a KILLS/EXCLUSIVE brace, validating every id against idRe.
func parseClaimIDSet(raw string, idRe *regexp.Regexp, line string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}, nil
	}
	parts := strings.Split(raw, ",")
	ids := make([]string, 0, len(parts))
	for _, p := range parts {
		id := strings.TrimSpace(p)
		if id == "" {
			continue
		}
		if !idRe.MatchString(id) {
			return nil, fmt.Errorf("testutil: invalid rung id %q in line: %q", id, line)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func atoiMust(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}
