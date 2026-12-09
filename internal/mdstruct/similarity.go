package mdstruct

import (
	"strings"
	"unicode"
)

// stopwords carry no routing information in a description.
var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true, "use": true, "this": true,
	"that": true, "from": true, "into": true, "not": true, "any": true, "are": true, "you": true,
	"your": true, "can": true, "will": true, "its": true, "has": true, "have": true, "also": true,
	"but": true, "all": true, "one": true, "run": true, "such": true, "than": true, "then": true,
}

// Tokenize returns the set of lower-case letter-or-digit words of s that are
// at least three characters long and not stopwords.
func Tokenize(s string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(w) >= 3 && !stopwords[w] {
			set[w] = struct{}{}
		}
	}
	return set
}

// Jaccard is |a ∩ b| / |a ∪ b|, zero when either set is empty.
func Jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for w := range a {
		if _, ok := b[w]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}
