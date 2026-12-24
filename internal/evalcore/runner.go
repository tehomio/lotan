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

// HarnessRunner is a Runner that names the agent harness it drives, so
// callers can record which backend (pi, and later others) ran a trial.
type HarnessRunner interface {
	Runner
	Name() string
}

// VersionedHarnessRunner is a HarnessRunner that reports the version of the
// harness it drives (for pi, the first line of pi --version), so a run can
// record which build produced its trials. It is empty until known.
type VersionedHarnessRunner interface {
	HarnessRunner
	HarnessVersion() string
}

// DefaultModelHarnessRunner is a HarnessRunner that resolves the effective
// default model ("<provider>/<model>") its harness will run when
// TrialSpec.Model is empty. It returns "" when unresolved.
type DefaultModelHarnessRunner interface {
	HarnessRunner
	DefaultModel(ctx context.Context) string
}

// PreflightRunner checks, before any model call is spent, that every trial
// of a run can execute: the harness resolves, the OS sandbox works and every
// code grader tool is present. A failure is an ErrRefused.
type PreflightRunner interface {
	Preflight(ctx context.Context, graderTools []string) error
}

// WorktreeFixture materializes a pinned git commit as the trial's work
// directory: a standalone single-commit checkout of RepoRoot's tree at Ref,
// with StripPaths removed and then Overlays copied in (before the
// TrialSpec's Fixtures). The host repository's objects, refs and remotes are
// never part of it.
type WorktreeFixture struct {
	// RepoRoot is the host git repository root.
	RepoRoot string
	// Ref is the commit to check out, normally a full 40-char SHA.
	Ref string
	// StripPaths are slash-separated repo-relative paths removed inside the
	// trial worktree; each must stay strictly inside it.
	StripPaths []string
	// Overlays are files copied into the trial worktree after stripping.
	Overlays []Fixture
}

// MountSpec controls which agentic surfaces the harness may discover.
type MountSpec struct {
	// AllowContextDiscovery lets the harness load workspace context files
	// (AGENTS.md and friends): the runner drops --no-context-files and keeps
	// every other isolation flag.
	AllowContextDiscovery bool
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
	// relative script paths resolve under GraderRoot. An empty GraderRoot
	// runs every grader argv verbatim in the work directory.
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
	// Secrets are additional secret values masked out of stdout, stderr, final
	// text, trajectory, and grader output before truncation or return.
	Secrets []string
	// Thinking is the agent's thinking level; empty keeps the default.
	Thinking string
	// Worktree, when set, seeds the work directory from a pinned git commit
	// instead of an empty directory. Nil keeps the legacy fixture copy.
	Worktree *WorktreeFixture
	// Mount, when set, relaxes surface isolation. Nil keeps the stock flags.
	Mount *MountSpec
	// BlockedReadPaths are host paths (normally the host repository) the
	// sandboxed agent and graders must never read, whatever the tier.
	// Worktree.RepoRoot is always blocked too.
	BlockedReadPaths []string
}
