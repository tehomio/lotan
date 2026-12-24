package supervisorflows

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/selection"
)

// UnattendedGuardedLabels are the bead labels (matched case-insensitively,
// surrounding whitespace trimmed) that keep a bead from unattended drain
// admission and from a blanket deploy grant, whatever the configured
// guardrails.
var UnattendedGuardedLabels = []string{"needs-spec", "needs-human"}

// NeverUnattendedLabelToken returns the first never_unattended token that one
// of labels carries, or "". It is the one label matcher every surface shares:
// a token matches a label's selection.LabelTokens (the trimmed, lower-cased
// label, or either half of a dimension:value label).
func NeverUnattendedLabelToken(labels, tokens []string) string {
	for _, tok := range tokens {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if tok == "" {
			continue
		}
		for _, l := range labels {
			if _, hit := selection.LabelTokens(l)[tok]; hit {
				return tok
			}
		}
	}
	return ""
}

// UnattendedLabelGuardrail names why a bead carrying labels may not proceed
// without a person (it carries needs-spec or needs-human, or a
// never_unattended token from tokens), or "".
func UnattendedLabelGuardrail(labels, tokens []string) string {
	for _, g := range UnattendedGuardedLabels {
		for _, l := range labels {
			if strings.EqualFold(strings.TrimSpace(l), g) {
				return "carries " + g
			}
		}
	}
	if tok := NeverUnattendedLabelToken(labels, tokens); tok != "" {
		return fmt.Sprintf("matches the never_unattended guardrail %q", tok)
	}
	return ""
}
