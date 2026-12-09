package evalcore

import (
	"context"
	"time"
)

// DefaultTimeout is the per-trial deadline when TrialSpec.Timeout is zero.
const DefaultTimeout = 300 * time.Second

// Runner executes one isolated trial. An error means the trial could not be
// run at all; the caller records it as invalid and never retries it.
type Runner interface {
	Run(ctx context.Context, spec TrialSpec) (TrialOutput, error)
}

// SkillDir is a skill snapshot a runner loads, by name.
type SkillDir struct {
	Name string
	Dir  string
}

// Fixture is a case input seeded into the trial's work directory at Rel.
type Fixture struct {
	Rel string
	Src string
}

// TrialSpec is everything a runner needs for one trial. It carries no arm
// name: Skill is nil for a no-skill arm and for a judge.
type TrialSpec struct {
	ID       string
	Prompt   string
	Skill    *SkillDir
	Catalog  []SkillDir
	Fixtures []Fixture
	// Graders run in the work directory after the agent; their package
	// relative script paths resolve under GraderRoot.
	Graders    []CodeGrader
	GraderRoot string
	Model      string
	Timeout    time.Duration
	// AppendSystemPromptFile, when set, is appended to the agent's system
	// prompt. It must name an existing regular file; it is resolved to an
	// absolute path, and anything else refuses the trial, so a missing path
	// is never taken as literal prompt text.
	AppendSystemPromptFile string
	// ExcludeTools are tool names withheld from the agent.
	ExcludeTools []string
	// Thinking is the agent's thinking level; empty keeps the default.
	Thinking string
}
