// Package worktreesweep finds the git worktrees and run directories lotan
// left behind and, before removing any tree whose work is not on main, saves
// that work under a hidden ref in refs/lotan/reaped/ so nothing is lost.
// It works only on local git state: it never pushes, fetches or deletes a
// remote branch.
//
// A Sweeper classifies every candidate into a Report. Plan returns that
// classification and changes nothing.
package worktreesweep

import (
	"errors"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// Verdict is what the sweep decides for one entry.
type Verdict string

// Verdicts.
const (
	// VerdictReap: the entry may be removed (a tree, dir or scratch path) or
	// deleted (a hidden ref).
	VerdictReap Verdict = "reap"
	// VerdictKeep: the entry stays, for now.
	VerdictKeep Verdict = "keep"
	// VerdictReport: the entry stays and needs a human; the sweep never acts
	// on it.
	VerdictReport Verdict = "report"
)

// Outcome is what acting on an entry did. Plan leaves it empty.
type Outcome string

// Outcomes.
const (
	OutcomeRemoved Outcome = "removed"
	OutcomeKept    Outcome = "kept"
	OutcomeFailed  Outcome = "failed"
)

// Entry kinds.
const (
	KindSchedulerTree = "scheduler-tree"
	KindWorkflowTree  = "workflow-tree"
	KindGoalDir       = "goal-dir"
	KindScratch       = "scratch"
	KindUnmappedDir   = "unmapped-dir"
	KindHiddenRef     = "hidden-ref"
)

// Reasons with VerdictReap.
const (
	ReasonMerged          = "merged"
	ReasonSavedAfterGrace = "saved-after-grace"
	// ReasonSavedClean: a clean, unmerged tree of a closed bead. Its HEAD is
	// saved under a hidden ref and the tree goes at once, without waiting
	// sweep_grace_days.
	ReasonSavedClean  = "saved-clean"
	ReasonGoalClosed  = "goal-closed"
	ReasonEmptyDir    = "empty-dir"
	ReasonScratchAged = "scratch-aged"
	ReasonRefExpired  = "ref-expired"
)

// Reasons with VerdictKeep.
const (
	ReasonRetiredRetained = "retired-retained"
	// ReasonRetiredGracePending: a retired molecule root inside
	// sweep_grace_days of its retirement.
	ReasonRetiredGracePending = "retired-grace-pending"
	// ReasonRetiredAtUnknown: a retired molecule root whose retirement time
	// cannot be read; it is kept.
	ReasonRetiredAtUnknown = "retired-at-unknown"
	ReasonLiveRun          = "live-run"
	ReasonBeadOpen         = "bead-open"
	ReasonBeadUnreadable   = "bead-unreadable"
	ReasonInUse            = "in-use"
	ReasonGracePending     = "grace-pending"
	ReasonMergeUnknown     = "merge-unknown"
	ReasonClosedAtUnknown  = "closed-at-unknown"
	ReasonScratchFresh     = "scratch-fresh"
	ReasonRefRetained      = "ref-retained"
	ReasonRefInUse         = "ref-in-use"
	ReasonHasTrees         = "has-trees"
	ReasonContainsCheckout = "contains-checkout"
)

// Reasons with VerdictReport.
const (
	ReasonUnmapped     = "unmapped"
	ReasonBeadNotFound = "bead-not-found"
)

// Entry is one tree, directory, scratch path or hidden ref and the sweep's
// verdict on it. Kind is one of the Kind constants and Reason one of the
// Reason constants; Detail is one human sentence. Path is a hidden ref's
// full ref name. SavedRef, SavedHash and Err are set only by acting on the
// entry.
type Entry struct {
	Kind, Path, BeadID, RunID, Branch, Head string
	Verdict                                 Verdict
	Reason, Detail                          string
	Outcome                                 Outcome
	SavedRef, SavedHash, Err                string
	// retired marks an entry classified under a retired molecule root, so
	// Apply re-checks its retirement grace instead of its bead and live run.
	retired bool
}

// Report is one sweep pass: every entry, sorted by Path.
type Report struct {
	Entries []Entry
}

// Deps is what a Sweeper reads and acts through. Config, Store and Beads are
// required. A nil Runner means process.Default; a nil Clock means time.Now.
type Deps struct {
	Config *config.Config
	Store  *store.Store
	Beads  beads.Client
	Runner process.Runner
	Clock  func() time.Time
	// ProcRoot overrides /proc for a controlled process directory.
	ProcRoot string
}

// Sweeper classifies, and acts on, the worktrees and dirs lotan left
// behind in one repository.
type Sweeper struct {
	cfg      *config.Config
	store    *store.Store
	beads    beads.Client
	runner   process.Runner
	clock    func() time.Time
	procRoot string
}

// New builds a Sweeper over d.
func New(d Deps) *Sweeper {
	runner := d.Runner
	if runner == nil {
		runner = process.Default
	}
	clock := d.Clock
	if clock == nil {
		clock = time.Now
	}
	root := d.ProcRoot
	if root == "" {
		root = procRoot
	}
	return &Sweeper{cfg: d.Config, store: d.Store, beads: d.Beads, runner: runner, clock: clock, procRoot: root}
}

// Plan classifies every candidate and changes nothing: it runs only git
// read commands, bd show, the gh merged-PR read and the /proc probe — no git
// write, no removal and no bead comment. Every git command runs with
// GIT_OPTIONAL_LOCKS=0, so a status probe never refreshes an index. The
// error is non-nil only when the candidates themselves could not be listed.
func (s *Sweeper) Plan() (Report, error) {
	return s.classify()
}

// errIncomplete is returned when a Sweeper is missing a required dependency.
var errIncomplete = errors.New("worktreesweep: a Sweeper needs a Config, a Store and a Beads client")
