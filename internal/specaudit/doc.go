// Package specaudit audits OpenSpec behavioral specification files, domain
// READMEs, and spec waivers against the versioned standards manifest in
// specstd. It runs all 7 locked machine rules from speclint plus the 8
// advisory machine rules (rfc2119-keyword, scenario-markers-bold,
// requirement-length, spec-monolith-size, taxonomy-depth, taxonomy-leaf-only,
// readme-bloat, and waiver-category) and any overlay regex rules, honoring
// overlay limit tightenings, severity promotions, and unlocked warning
// suppressions. When requested, it attaches the active rubric criteria and
// their hydrated researchstd citations. It reads files only and never runs a
// model, executes commands, or touches the network.
package specaudit
