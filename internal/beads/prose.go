// Prose-only prerequisite detection: a bead whose description names another
// unfinished bead as a prerequisite without a "blocks" edge to it.

package beads

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	proseHeadingRE = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*)$`)
	proseTriggerRE = regexp.MustCompile(`(?i)\b(?:depends on|blocked by|blocked on|requires)\b`)
	// proseIssueRE matches a "#N" GitHub issue reference; group 1 is N. The
	// character before "#" may not be "&" (an HTML entity such as &#39;), "/"
	// (a cross-repository org/repo#N, which names another repo's issue) or a
	// letter, digit or "_" (PR#12, C#, a#1 are not bare issue references).
	proseIssueRE = regexp.MustCompile(`(?:^|[^A-Za-z0-9_&/])#([0-9]+)\b`)
	// proseBlocksRE matches the opposite-direction words "blocks", "blocking"
	// and "unblocks" (never "blocked") outside a bead id; group 1 is the word.
	proseBlocksRE = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.\-])(blocks|blocking|unblocks)(?:$|[^A-Za-z0-9_\-])`)
)

var directionalPrefixes = []string{"depends on", "blocked by", "blocked on", "prerequisite", "requires"}

const (
	clausePrefix         = "dependencies"
	githubExternalPrefix = "gh-"
	// maxProseBytes caps the description bytes parsed per bead. ProseBlockers
	// runs over the whole ready batch on every fleet tick and console render,
	// so a description's cost must be bounded: only the first 64 KiB (cut back
	// to a rune boundary) is read, and a reference past it is not reported.
	maxProseBytes = 64 << 10
)

// ProseBlockers maps the id of each record in ready to the sorted,
// de-duplicated ids of the unfinished beads its description names as
// prerequisites but that it has no "blocks" dependency on.
//
// Direction matters: only prerequisite wording counts, never the reverse. The
// measured shape is "Blocked by #335. Blocks #338." — #335 is a prerequisite
// and #338 is a dependent, so only #335 is reported. A reference that does not
// resolve to a non-closed record in ready or unfinished is closed or unknown
// and therefore SATISFIED, the same rule BlockingEdges applies. Every ancestor
// of the record is ignored: a blocks edge from a descendant to its ancestor
// epic can never be satisfied, because the epic closes only after its
// children. Ancestors are found by walking Parent through the non-closed
// records only, so the walk stops at a closed parent: an unfinished
// grandparent above a closed parent is not known to be an ancestor and IS
// reported. "#N" resolves through the External field (gh-N).
//
// Work is linear in the description, which is capped at maxProseBytes.
//
// The return is never nil; a record with nothing to report has no key.
func ProseBlockers(ready, unfinished []Record) map[string][]string {
	out := map[string][]string{}
	u := indexUniverse(ready, unfinished)
	idREs := map[string]*regexp.Regexp{}
	for _, r := range ready {
		if r.ID == "" {
			continue
		}
		ancestors := ancestorsOf(r, u.byID)
		found := map[string]struct{}{}
		for _, tok := range prosePrerequisites(r.Description, beadIDRE(idREs, idPrefix(r.ID))) {
			id := u.resolveRef(tok)
			if _, ok := u.byID[id]; !ok {
				continue
			}
			if _, anc := ancestors[id]; anc || id == r.ID || alreadyBlockedOn(r, id) {
				continue
			}
			found[id] = struct{}{}
		}
		if len(found) > 0 {
			out[r.ID] = slices.Sorted(maps.Keys(found))
		}
	}
	return out
}

// proseUniverse indexes the non-closed records a prose reference may name.
// byID holds the first record per id; ext maps a lower-cased external ref to
// the id of the first record carrying it.
type proseUniverse struct {
	byID map[string]Record
	ext  map[string]string
}

func indexUniverse(lists ...[]Record) proseUniverse {
	u := proseUniverse{byID: map[string]Record{}, ext: map[string]string{}}
	for _, list := range lists {
		for _, rec := range list {
			if rec.ID == "" || strings.ToLower(strings.TrimSpace(rec.Status)) == StatusClosed {
				continue
			}
			if _, ok := u.byID[rec.ID]; !ok {
				u.byID[rec.ID] = rec
			}
			ref := strings.ToLower(strings.TrimSpace(rec.ExternalRef))
			if _, ok := u.ext[ref]; ref != "" && !ok {
				u.ext[ref] = rec.ID
			}
		}
	}
	return u
}

// resolveRef returns the bead id tok names: tok itself, or for "#N" the id
// whose external ref is gh-N ("" when none is).
func (u proseUniverse) resolveRef(tok string) string {
	if n, ok := strings.CutPrefix(tok, "#"); ok {
		return u.ext[githubExternalPrefix+n]
	}
	return tok
}

// ancestorsOf returns the ids on r's parent chain through byID, stopping at a
// cycle or at a parent absent from byID (closed or unknown); that absent
// parent is itself included, its own parents are not.
func ancestorsOf(r Record, byID map[string]Record) map[string]struct{} {
	ancestors := map[string]struct{}{}
	for p := r.Parent; p != ""; p = byID[p].Parent {
		if _, seen := ancestors[p]; seen {
			break
		}
		ancestors[p] = struct{}{}
	}
	return ancestors
}

// beadIDRE returns the cached regexp matching bead ids with prefix; nil when
// prefix is "".
func beadIDRE(cache map[string]*regexp.Regexp, prefix string) *regexp.Regexp {
	if prefix == "" {
		return nil
	}
	re, ok := cache[prefix]
	if !ok {
		re = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.\-])(` + regexp.QuoteMeta(prefix) +
			`-[A-Za-z0-9]+(?:[.\-][A-Za-z0-9]+)*)`)
		cache[prefix] = re
	}
	return re
}

func alreadyBlockedOn(r Record, id string) bool {
	for _, d := range r.Dependencies {
		if strings.ToLower(d.Type) == BlockingDependency && d.DependsOnID == id {
			return true
		}
		if strings.ToLower(d.DependencyType) == BlockingDependency && d.ID == id {
			return true
		}
	}
	return false
}

// idPrefix is the text before the first "-" of id; "" when there is none.
func idPrefix(id string) string {
	prefix, _, ok := strings.Cut(id, "-")
	if !ok {
		return ""
	}
	return prefix
}

// Section kinds a heading opens.
const (
	sectionNone = iota
	sectionDirectional
	sectionClause
)

// prosePrerequisites returns, in order of appearance (duplicates allowed), the
// references a description makes in prerequisite position: everything under a
// directional heading ("Depends on", "Blocked by", ...), and the clauses
// introduced by a trigger phrase under a "Dependencies" heading. Text outside
// such sections, inside code fences (delimiters included; an unclosed fence
// runs to the end of the description), or from the word "blocks" to the end of
// its line ("Blocks #338") is not a prerequisite. idRE matches bead ids and is
// nil when only "#N" references apply. Only the first maxProseBytes of
// description are read.
func prosePrerequisites(description string, idRE *regexp.Regexp) []string {
	description = capProse(description)
	var tokens []string
	kind := sectionNone
	var text []string
	flush := func() {
		tokens = append(tokens, sectionRefs(kind, strings.Join(text, "\n"), idRE)...)
		text = nil
	}
	inFence := false
	for _, line := range strings.Split(strings.ReplaceAll(description, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			text = append(text, "")
			continue
		}
		if inFence {
			text = append(text, "")
			continue
		}
		m := proseHeadingRE.FindStringSubmatch(line)
		if m == nil {
			text = append(text, line)
			continue
		}
		flush()
		heading := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(m[1]), "# \t"))
		kind = headingKind(strings.ToLower(heading))
		text = []string{heading}
	}
	flush()
	return tokens
}

// capProse returns the first maxProseBytes of s, cut back to a rune boundary.
func capProse(s string) string {
	if len(s) <= maxProseBytes {
		return s
	}
	n := maxProseBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// headingKind classifies a lower-cased heading.
func headingKind(lower string) int {
	if slices.ContainsFunc(directionalPrefixes, func(p string) bool { return strings.HasPrefix(lower, p) }) {
		return sectionDirectional
	}
	if strings.HasPrefix(lower, clausePrefix) {
		return sectionClause
	}
	return sectionNone
}

// sectionRefs returns the prerequisite references in the body of a section of
// the given kind.
func sectionRefs(kind int, body string, idRE *regexp.Regexp) []string {
	var tokens []string
	body = cutBlocks(body)
	switch kind {
	case sectionDirectional:
		tokens = proseRefs(body, idRE)
	case sectionClause:
		tokens = clauseRefs(body, idRE)
	}
	return tokens
}

// cutBlocks drops, on every line of text, everything from the word "blocks"
// onward (blocks, blocking, unblocks): what follows it names dependents, not prerequisites.
func cutBlocks(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if m := proseBlocksRE.FindStringSubmatchIndex(l); m != nil {
			lines[i] = l[:m[2]]
		}
	}
	return strings.Join(lines, "\n")
}

// clauseRefs returns the references in the clauses that trigger phrases
// introduce in body. A clause is the list beneath a trigger with nothing
// after it on its line (blank lines before the first item are skipped; the
// first non-item line, blank or not, ends it), else the text up to the first
// ";", newline, or sentence-ending ".". A trigger inside the previous clause
// introduces a clause ending where that one ends, so it adds no reference and
// is skipped: each byte of body is scanned for references at most once.
func clauseRefs(body string, idRE *regexp.Regexp) []string {
	var tokens []string
	end := 0
	for _, loc := range proseTriggerRE.FindAllStringIndex(body, -1) {
		start, stop := clauseSpan(body, loc[1], end)
		if stop > start {
			tokens = append(tokens, proseRefs(body[start:stop], idRE)...)
			end = stop
		}
	}
	return tokens
}

// clauseSpan returns the bounds of the clause introduced by the trigger phrase
// ending at body[at]; an empty span when there is none or it starts before
// covered, the end of the previous clause.
func clauseSpan(body string, at, covered int) (int, int) {
	if at < covered {
		// Content before the covered end makes this an inline clause; it
		// cannot add references. A bare trigger may still open a new list.
		prefix := strings.TrimLeft(body[at:covered], " \t:")
		if strings.TrimLeftFunc(prefix, unicode.IsSpace) != "" {
			return 0, 0
		}
	}
	line, next := lineAt(body, at)
	if strings.TrimSpace(strings.TrimLeft(line, " \t:")) != "" {
		if at < covered {
			return 0, 0
		}
		return at, at + inlineClauseLen(line)
	}
	if next < covered || next == at+len(line) {
		return 0, 0
	}
	return listSpan(body, next)
}

// listSpan returns the bounds of the consecutive list-item lines starting at
// body[at], after any blank lines.
func listSpan(body string, at int) (int, int) {
	for at < len(body) {
		line, next := lineAt(body, at)
		if strings.TrimSpace(line) != "" {
			break
		}
		at = next
	}
	stop := at
	for stop < len(body) {
		line, next := lineAt(body, stop)
		if !isListItem(line) {
			break
		}
		stop = next
	}
	return at, stop
}

// lineAt returns the rest of the line holding body[at] (without its newline)
// and the offset where the next line starts (len(body) when there is none).
func lineAt(body string, at int) (string, int) {
	i := strings.IndexByte(body[at:], '\n')
	if i < 0 {
		return body[at:], len(body)
	}
	return body[at : at+i], at + i + 1
}

// isListItem reports whether line is a bullet ("-", "*", "+") or ordered
// ("1.", "1)") list item, at any indentation.
func isListItem(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	return strings.IndexByte("-*+", t[0]) >= 0 || isOrderedItem(t)
}

// isOrderedItem reports whether t starts with an ordered-list marker: one to
// nine digits, then "." or ")", then whitespace or the end of t.
func isOrderedItem(t string) bool {
	digits := len(t) - len(strings.TrimLeft(t, "0123456789"))
	if digits == 0 || digits > 9 || digits == len(t) || (t[digits] != '.' && t[digits] != ')') {
		return false
	}
	return digits+1 == len(t) || t[digits+1] == ' ' || t[digits+1] == '\t'
}

// inlineClauseLen returns the length of line up to the first ";" or sentence
// end.
func inlineClauseLen(line string) int {
	for i := 0; i < len(line); i++ {
		if line[i] == ';' || isSentenceEnd(line, i) {
			return i
		}
	}
	return len(line)
}

// isSentenceEnd reports whether rest[i] is a "." followed by whitespace or the
// end of rest; a "." inside an id such as tevel-x.1 is not.
func isSentenceEnd(rest string, i int) bool {
	if rest[i] != '.' {
		return false
	}
	return i+1 == len(rest) || strings.IndexByte(" \t\n\r", rest[i+1]) >= 0
}

// proseRefs returns the "#N" and bead-id references in text, by start offset.
func proseRefs(text string, idRE *regexp.Regexp) []string {
	type ref struct {
		at  int
		tok string
	}
	var refs []ref
	for _, m := range proseIssueRE.FindAllStringSubmatchIndex(text, -1) {
		refs = append(refs, ref{m[2], "#" + text[m[2]:m[3]]})
	}
	if idRE != nil {
		for _, m := range idRE.FindAllStringSubmatchIndex(text, -1) {
			refs = append(refs, ref{m[2], text[m[2]:m[3]]})
		}
	}
	slices.SortStableFunc(refs, func(a, b ref) int { return a.at - b.at })
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.tok
	}
	return out
}
