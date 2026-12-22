package bench

import (
	"testing"

	"github.com/tehomio/lotan/internal/evalcore"
)

func TestGradeTrialWithSkillsSkipsSkillReadForArmsWithoutSkills(t *testing.T) {
	want := true
	e := evalcore.Expect{Process: &evalcore.Process{SkillRead: &want}}
	out := &evalcore.TrialOutput{}
	if f := gradeTrialWithSkills(e, out, nil, false); len(f) != 0 {
		t.Errorf("an arm without skills cannot read one, got failures %+v", f)
	}
	if f := gradeTrialWithSkills(e, out, nil, true); len(f) != 1 || f[0].Check != "skill_read" {
		t.Errorf("an arm with skills must fail a missing skill read, got %+v", f)
	}
	if f := gradeTrial(e, out, nil); len(f) != 1 {
		t.Errorf("gradeTrial must keep checking skill reads, got %+v", f)
	}
}
