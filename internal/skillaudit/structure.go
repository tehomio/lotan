package skillaudit

import (
	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
)

const structureRule = "canonical-structure"

// structure validates the body's XML section tags against [structure]
// through mdstruct.ValidateStructure: only a standalone, blank-line isolated
// tag delimits a section, and tags in code are not tags at all.
//
// Findings are errors on an owned skill and structure.standalone_severity on
// a standalone package.
func (a *auditor) structure(s skilllint.Skill, scope string) {
	rule, ok := a.std.Rule(structureRule)
	if !ok || rule.Suppressed || !rule.AppliesToScope(scope) {
		return
	}
	sev := skilllint.Severity(rule.Severity)
	if scope == skillstd.ScopeStandalone {
		sev = skilllint.Severity(a.std.Structure.StandaloneSeverity)
	}
	st := a.std.Structure
	schema := mdstruct.StructureSchema{
		Required:        st.RequiredSections,
		CanonicalOrder:  st.CanonicalOrder,
		AllowUndeclared: st.AllowUndeclaredTopLevelTags,
		RequireNonEmpty: st.RequireNonEmpty,
	}
	for _, f := range mdstruct.ValidateStructure(s.Doc, s.Body, schema) {
		line := f.Line
		if line > 0 {
			line += s.BodyOffset
		}
		a.add(sev, scope, s.Path, line, f.Code, structureRule, "%s", f.Message)
	}
}
