package selection

import (
	"regexp"
	"strings"
)

// PersonaLabelPrefix is the canonical spelling of a persona label,
// persona:<name> — a DATA label naming the bead's implementer persona.
// It no longer chooses a Build pane's persona, model or effort: those
// come from [worker] orchestrator_persona. It never admits, parks, asks
// consent, matches a domain or trips a guardrail (LabelTokens yields
// nothing for it); only PersonaFromLabels reads it. A control-bearing
// one is still refused (ControlBearingLabels).
const PersonaLabelPrefix = personaDimension + ":"

// personaDimension is PersonaLabelPrefix's dimension.
const personaDimension = "persona"

// personaNameRE is the persona stem pattern a name must match once trimmed.
var personaNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// PersonaStatus is PersonaFromLabels' verdict; the three failure values are
// the fallback_reason vocabulary of run.spawned records written before
// [worker] orchestrator_persona (new spawns write no fallback_reason).
type PersonaStatus string

const (
	// PersonaOK: exactly one persona label, with a valid name.
	PersonaOK PersonaStatus = "ok"
	// PersonaNone: no persona label.
	PersonaNone PersonaStatus = "none"
	// PersonaMultiple: more than one persona label, whatever their names.
	PersonaMultiple PersonaStatus = "multiple"
	// PersonaInvalid: one persona label whose trimmed name fails the stem
	// pattern, or which carries a control character.
	PersonaInvalid PersonaStatus = "invalid"
)

// isPersonaLabel reports whether label is persona:<anything>, split the way
// LabelTokens splits: trimmed, cut at the first ':', dimension trimmed and
// lowered equal to "persona". A bare "persona" is not one, nor is a label
// whose dimension keeps a non-space control rune ("persona\x1c:x"); such a
// label is refused by ControlBearingLabels like any other.
func isPersonaLabel(label string) bool {
	dimension, _, found := strings.Cut(strings.TrimSpace(label), ":")
	return found && strings.ToLower(strings.TrimSpace(dimension)) == personaDimension
}

// PersonaFromLabels returns the bead's persona: exactly one persona label
// whose trimmed name matches ^[a-z0-9][a-z0-9-]*$ yields (name, PersonaOK);
// otherwise ("", PersonaNone | PersonaMultiple | PersonaInvalid). Labels are
// counted before any is validated, so two labels are PersonaMultiple even
// when one is invalid. The name is not case-folded.
func PersonaFromLabels(labels []string) (string, PersonaStatus) {
	var found []string
	for _, label := range labels {
		if isPersonaLabel(label) {
			found = append(found, label)
		}
	}
	if len(found) == 0 {
		return "", PersonaNone
	}
	if len(found) > 1 {
		return "", PersonaMultiple
	}
	trimmed := strings.TrimSpace(found[0])
	if strings.IndexFunc(trimmed, isLabelControl) >= 0 {
		return "", PersonaInvalid
	}
	_, value, _ := strings.Cut(trimmed, ":")
	name := strings.TrimSpace(value)
	if !personaNameRE.MatchString(name) {
		return "", PersonaInvalid
	}
	return name, PersonaOK
}
