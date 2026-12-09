package runrecord

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Phases is the closed phase vocabulary.
var Phases = []string{"intake", "plan", "implement", "review", "ship", "deploy", "close"}

// PhaseUnknown denotes an undeclared token.
const PhaseUnknown = "unknown"

var (
	ErrMissingPhase  = errors.New("missing phase")
	ErrUnknownPhase  = errors.New("unknown phase")
	ErrPhaseConflict = errors.New("phase conflict")
	// The token grammar copies PHASE_GRAMMAR in .shachar/harness/lotan/src/contract.ts
	// and journalDataPositionPattern in internal/telemetry/journaldata.go.
	phaseReport = regexp.MustCompile(`report_position\.py ([a-z][a-z0-9-]*\.[a-z][a-z0-9-]*) `)
)

// Declaration identifies the phase and content that declared a token.
type Declaration struct{ Phase, Path, SHA256 string }

// PhaseMap maps position tokens to their declarations.
type PhaseMap struct{ declarations map[string]Declaration }

type phaseStep struct {
	ID          string  `toml:"id"`
	Description string  `toml:"description"`
	Phase       *string `toml:"phase"`
}

// LoadPhases decodes formula contents in sorted path and step order.
func LoadPhases(files map[string][]byte) (PhaseMap, error) {
	m := PhaseMap{declarations: make(map[string]Declaration)}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		var doc struct {
			Steps []phaseStep `toml:"steps"`
		}
		if _, err := toml.Decode(string(files[p]), &doc); err != nil {
			return PhaseMap{}, fmt.Errorf("%s: decode: %w", p, err)
		}
		sum := sha256.Sum256(files[p])
		digest := hex.EncodeToString(sum[:])
		for _, step := range doc.Steps {
			if err := m.addPhaseStep(p, digest, step); err != nil {
				return PhaseMap{}, err
			}
		}
	}
	return m, nil
}

func (m PhaseMap) addPhaseStep(p, digest string, step phaseStep) error {
	matches := phaseReport.FindAllStringSubmatch(step.Description, -1)
	token := ""
	for _, match := range matches {
		if !strings.HasSuffix(match[1], ".end") {
			token = match[1]
			break
		}
	}
	if step.Phase == nil {
		return fmt.Errorf("%s: step %q token %q: %w", p, step.ID, token, ErrMissingPhase)
	}
	valid := false
	for _, phase := range Phases {
		if *step.Phase == phase {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("%s: step %q token %q phase %q: %w", p, step.ID, token, *step.Phase, ErrUnknownPhase)
	}
	for _, match := range matches {
		token = match[1]
		if strings.HasSuffix(token, ".end") {
			continue
		}
		if previous, ok := m.declarations[token]; ok {
			if previous.Phase != *step.Phase {
				return fmt.Errorf("%s: step %q token %q: %w", p, step.ID, token, ErrPhaseConflict)
			}
			continue
		}
		m.declarations[token] = Declaration{Phase: *step.Phase, Path: p, SHA256: digest}
	}
	return nil
}

// Resolve looks up a raw position token.
func (m PhaseMap) Resolve(report string) (Declaration, bool) {
	d, ok := m.declarations[report]
	if !ok {
		return Declaration{Phase: PhaseUnknown}, false
	}
	return d, true
}

// Tokens returns an independent token-to-phase map.
func (m PhaseMap) Tokens() map[string]string {
	result := make(map[string]string, len(m.declarations))
	for token, d := range m.declarations {
		result[token] = d.Phase
	}
	return result
}
