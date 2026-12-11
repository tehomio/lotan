package adapters

import "github.com/tehomio/lotan/internal/payload/archive"

// renderCodex re-homes the generated Pi skills as Codex skills
// (.codex/skills/<name>/SKILL.md). Codex has no persona file: personas stay
// Pi and Claude subagents, and a Codex pane starts from the orchestrator
// persona's resolved {model} and {effort}.
func renderCodex(rendered []archive.Entry) []archive.Entry {
	return copySkills(rendered, ".codex/skills/")
}
