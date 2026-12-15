// Package refresh keeps live checkouts on the instructions that are current.
//
// A run's worktree is branched off the base ref at spawn and then never
// moves again, while the base ref keeps advancing under it. An hour in, the
// pane is still reading the skills, workflows, formulas and CLI reference
// that existed when it started — and telling it to "re-read the workflow
// files" points it at files that are, in its checkout, exactly as old as
// they were at spawn. The brief is only true if something moves the
// checkout. This package is that something: the caller fetches on an
// interval and this rebases the branches that have fallen behind onto the
// base ref.
//
// AGENT-FACING PATHS DECIDE WHETHER A WORKER MOVES, NOT HOW FAR IT MOVES.
// The configured refresh paths name ".lotan/", the
// formulas and AGENTS.md; a base ref carrying no commit that touches any of
// them leaves every worker run where it is. The primary checkout instead
// considers every commit behind the base ref. The worker rebase replays the
// branch onto the WHOLE base ref, not onto a filtered subset of it — git has
// no such operation — so a branch moved for one skill edit also picks up
// everything else that landed. The pathspec is a rate limiter on how often a
// run is disturbed, and nothing more; it is not a bound on what the run can
// conflict with.
//
// SIX REFUSALS, each one a way this could otherwise eat a run's work:
//
//   - a detached HEAD is left alone: a rebase there produces commits
//     reachable from nothing, which is a worse gift to the agent than stale
//     skills;
//
//   - a dirty worktree is left alone. A rebase there fails halfway, on
//     changes no journal holds and no pull request has yet seen;
//
//   - a worktree with a rebase, merge, cherry-pick or revert already in
//     progress is left alone, for the same reason and more loudly — the
//     agent is in the middle of that operation right now;
//
//   - a published branch is left alone. Once <remote>/<branch> exists the
//     pane has pushed, and rewriting history under it turns its next push
//     into a rejection the agent has to reason its way out of — a worse
//     problem than the stale skills this fixes;
//
//   - the primary checkout is left alone unless it is sitting on the base
//     ref's own branch with nothing of its own on top.
//
//   - a held run is left untouched while evidence is being gathered.
//
// And a recovery rather than a refusal: a rebase that
// does not apply cleanly is ABORTED rather than left conflicted, and that
// run is not offered again (see Conflicted). A half-rebased worktree is a
// far worse place for an agent to wake up in than a stale one — and
// retrying the same doomed rebase every interval would check the base ref
// out over a working agent's tree once per interval for the rest of the
// run. The one case where a worktree really can be left mid-rebase is an
// abort that fails too; that is not silently hoped away, it is reported in
// as many words (see unwind).
//
// THE PUBLISHED CHECK IS NOT ATOMIC, AND CANNOT BE. It reads a remote ref
// this tick's fetch updated, while the agent in that pane may push at any
// moment; a push landing inside the few milliseconds between the check and
// the rebase is not detected. The window is small and the consequence is a
// rejected push the agent is told about rather than silent damage, which is
// why this is documented rather than locked — the only true fix is a lock
// the agent does not participate in.
//
// The PRIMARY CHECKOUT — the repo the scheduler itself runs from — is a
// target too, and the reason is the same fact seen from the other end: the
// fingerprints and the source watch both read files there, so a repository
// nobody ever pulls is a fleet whose instructions can never change. It is
// refreshed under a stricter rule (see Target.Primary): fast-forward only,
// and only while it sits on the base ref's own branch with no local
// commits. A commit there belongs to a human, and this must never move one.
//
// The tick wiring — fetching once per interval, journalling the fetch clock and
// a rebase against the run it moved, briefing the pane whose checkout moved,
// retiring a conflicted run — is NOT this package: it lives with the
// reconciler this package's caller has not landed yet.
package refresh

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// GitBin is the git binary name every argv this package builds starts with.
const GitBin = "git"

// RepoLabel is the label a repo-root target is reported under. Not a run
// id — no run owns the primary checkout — so it is spelled to read as a
// PLACE rather than as something with a journal to go and look at.
const RepoLabel = "(repo root)"

// Rebased means the branch moved onto the base ref.
const Rebased = "rebased"

// Current means the checkout already carries everything the base ref has
// for the watched paths.
const Current = "current"

// Skipped means the checkout is behind, but deliberately not touched — see
// one of the package doc comment's refusals.
const Skipped = "skipped"

// HoldRefusal identifies a run protected from refresh.
const HoldRefusal = "refresh hold"

// Conflicted means the rebase would not apply and was aborted.
//
// DELIBERATELY DISTINCT FROM Failed, and DELIBERATELY TERMINAL AND UNPAIRED:
// it is the one outcome that is REMEMBERED, because it says the branch and
// the base ref genuinely disagree, which will still be true next interval —
// so the run is retired from this phase rather than rebased again every
// time. There is no "unconflicted" outcome and no pairing record, and none
// should be added to make the state machine look symmetric: nothing else
// this package produces is worth remembering in the same way, and inventing
// a counterpart would imply a guarantee ("this run's conflict was cleared")
// that nothing here can make true.
const Conflicted = "conflicted"

// Failed means something went wrong that says nothing about whether the
// branch could move — git would not answer, a checkout is unreadable.
// Reported and retried, never remembered: the next interval may well get an
// answer.
const Failed = "failed"

// InProgressMarkers are the files git leaves in a checkout's git dir while
// an operation is half-done. Checked as a SET rather than trusting
// `status --porcelain` alone: a rebase stopped between two clean patches has
// nothing to report as modified, and starting a second rebase on top of it
// is how a run loses commits.
var InProgressMarkers = []string{
	"rebase-merge",
	"rebase-apply",
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
}

// Target is one checkout to consider, and how far it may be moved.
type Target struct {
	// Label is how this target is reported: a run id, or RepoLabel.
	Label string
	Path  string
	// Primary marks the primary checkout, held to the stricter rule:
	// fast-forward only, only while it is on the base ref's branch with
	// nothing of its own on top, and never skipped merely for being
	// published (it always is — it IS the branch everything tracks).
	Primary bool
	// Held is the run's folded RefreshHeld, read under refreshhold.Lock by
	// the caller; it is never set for the primary checkout.
	Held bool
	// RunID is the run this checkout belongs to, for the journal. Empty for
	// the repo root. Deliberately the ONLY identity carried: which branch is
	// checked out is asked of git at the moment it matters rather than
	// taken from the run's journal, because an agent may have checked out
	// something else in its own worktree, and the branch that gets
	// rewritten must be the branch that got checked.
	RunID string
	// BaseRef is the ref this checkout is rebased onto: the base its run's
	// worktree was branched off (an epic integration branch, say). Empty means
	// cfg.Worktree.BaseRef, and it is always empty for the primary checkout.
	BaseRef string
}

// withBase returns cfg with Worktree.BaseRef replaced by the target's own base
// ref, when it has one, so every comparison and move below uses the ref this
// checkout was actually branched from.
func withBase(cfg config.Config, t Target) config.Config {
	if t.BaseRef != "" {
		cfg.Worktree.BaseRef = t.BaseRef
	}
	return cfg
}

// Outcome is what became of one target.
type Outcome struct {
	Target Target
	// Action is one of this package's outcome constants — Rebased, Current,
	// Skipped, Conflicted, Failed — and never anything else. A string
	// rather than a named type because it is journalled verbatim.
	Action string
	// Detail is the human-facing reason behind Action, as the tick report
	// renders it (a conflict journals JournalReason instead): which refusal
	// Skipped took, what git said for Failed, what moved onto what for
	// Rebased. Empty only for Current, which has nothing to add.
	Detail string
	// JournalDetail is Detail with every embedded process.CommandResult
	// rendered by JournalText rather than Describe: unquoted, because the
	// journal's encoder escapes control and format characters itself
	// (tevel-cbv5w). Set only where Detail carries a failed command's line —
	// a Failed or Conflicted outcome from unwind, or move's Failed for a write
	// that left HEAD unmoved — and empty everywhere
	// else; read it through JournalReason, never directly.
	JournalDetail string
	// Commits is how many commits on the base ref the checkout lacks: all
	// commits for the primary checkout, watched-path commits for workers.
	// Zero for Current or a comparison that could not be made at all.
	Commits int
	// Head is where the branch ended up. Only read for a rebase that
	// happened — every other Action leaves it empty, which is what lets a
	// caller tell a real move from a refusal or a failure without also
	// checking Action.
	Head string
}

// JournalReason is the text to journal for this outcome: JournalDetail
// where Detail embeds a failed command's line, otherwise Detail itself.
// Detail stays the form for the tick report and every other rendered
// stream, where the quoting is what keeps a control sequence inert.
func (o Outcome) JournalReason() string {
	if o.JournalDetail != "" {
		return o.JournalDetail
	}
	return o.Detail
}

// RemoteOf turns "origin/main" into "origin"; a bare ref falls back to
// "origin". Derived rather than configured so the remote can never disagree
// with the ref the worktrees are actually branched off.
//
// Delegates to worktrees.RemoteOf, which already implements this exact
// semantics (and says, in its own doc comment, that this package should
// import it rather than re-derive it) because worktrees.Ensure needed the
// same computation before this package existed.
func RemoteOf(baseRef string) string {
	return worktrees.RemoteOf(baseRef)
}

// BranchOf turns "origin/main" into "main": the local branch the base ref
// stands for. A bare ref stands for itself.
//
// Both RemoteOf and BranchOf split at the FIRST "/" only. BranchOf returns the tail, or the whole baseRef when the
// tail is empty (no separator, or a separator with nothing after it).
func BranchOf(baseRef string) string {
	_, rest, _ := strings.Cut(baseRef, "/")
	if rest != "" {
		return rest
	}
	return baseRef
}

// Due reports whether the fetch interval has elapsed. A never-fetched fleet
// is always due.
//
// intervalSeconds <= 0 is off, matching the package's other numeric
// switches — and it is the interval rather than an "enabled" flag that a
// fleet reaches for when it wants this phase to stop without losing the
// setting. last is a *time.Time rather than a time.Time because "never
// fetched" and "fetched at the zero time" are different facts. The caller owns storing and journalling whatever it
// passes in here — this function holds no clock of its own.
func Due(last *time.Time, now time.Time, intervalSeconds float64) bool {
	if intervalSeconds <= 0 {
		return false
	}
	if last == nil {
		return true
	}
	return now.Sub(*last).Seconds() >= intervalSeconds
}

// Targets returns every checkout this fleet may move, primary checkout
// last.
//
// Runs come first because they are the ones with an agent waiting on them;
// the repo root goes last because fast-forwarding it can change this
// process's own source, and a reload re-execs on the far side of the tick.
func Targets(cfg config.Config, board model.Board) []Target {
	runs := board.Unfinished()
	sorted := make([]model.RunState, len(runs))
	copy(sorted, runs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RunID < sorted[j].RunID })

	found := make([]Target, 0, len(sorted)+1)
	for _, run := range sorted {
		if hasCheckout(run) && !run.RebaseConflicted {
			found = append(found, Target{Label: run.RunID, Path: run.Worktree, RunID: run.RunID, Held: run.RefreshHeld, BaseRef: run.BaseRef})
		}
	}
	if cfg.Refresh.IncludeRepoRoot {
		found = append(found, Target{Label: RepoLabel, Path: cfg.RepoRoot, Primary: true})
	}
	return found
}

// hasCheckout reports whether run's worktree is a real checkout right now.
//
// BOTH halves matter: a run may be unfinished before it ever had a
// worktree, and a reaped-but-not-yet-archived one may have had its removed
// already.
//
// Existence is os.Stat, which FOLLOWS symlinks, so a dangling ".git" symlink
// is NOT a checkout. That is the only case in which the choice of primitive is observable at all: a
// worktree's ".git" is a regular FILE pointing at the real git dir, and Stat
// and Lstat answer identically for a file, for a directory, and for a live
// symlink to either. os.Lstat would answer "present" for the dangling one,
// and hand this package a path git cannot open, which then spends an
// interval producing a Failed outcome per tick instead of quietly not being
// a target. Pinned by TestTargetsDanglingGitSymlinkIsNotACheckout.
func hasCheckout(run model.RunState) bool {
	if run.Worktree == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(run.Worktree, ".git"))
	return err == nil
}

// Fetch updates the remote refs, once, for every worktree at the same time.
//
// One fetch in the primary checkout is the whole job: worktrees share their
// repository's object store and its refs/remotes, so what this writes is
// what every one of them then compares itself against. Fetching per
// worktree would be the same work N times over a network.
//
// A nil r means process.Default, the convention process.Default itself
// documents.
func Fetch(cfg config.Config, r process.Runner) process.CommandResult {
	if r == nil {
		r = process.Default
	}
	remote := RemoteOf(cfg.Worktree.BaseRef)
	argv := []string{GitBin, "-C", cfg.RepoRoot, "fetch", remote, "--quiet"}
	// The DERIVED remote, not the whole ref — this site's reach deliberately
	// differs from Refresh's. See dashLedRefusal.
	if dashLed(remote) {
		return process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: dashLedRefusal(cfg.Worktree.BaseRef)}
	}
	return runGit(argv, r)
}

// dashLed reports whether a word would reach git as an OPTION rather than as
// the ref or remote the call site meant it to be.
//
// WHY THIS EXISTS AT ALL, given that [worktree] base_ref comes from the
// operator's own config file and is therefore already inside the trust
// boundary: git's ref and remote arguments are not merely parsed, they carry
// EXECUTION. `--upload-pack=<cmd>` on fetch and `--exec=<cmd>` on rebase both
// name a program git runs, and the whole of a base_ref reaches git as a bare
// argv word — RemoteOf splits at the first "/" and hands the head to fetch,
// move hands the ref itself to rebase. No config validation stands between
// them: config.Load has no Require* call for base_ref. This is defence in
// depth against an ACCIDENT — a template that rendered wrong, a value pasted
// with a stray leading dash — not against an attacker, who by construction
// already owns the file. It refuses rather than escaping because there is no
// legitimate ref or remote that begins with "-": git's own check-ref-format
// rejects one.
//
// A LEADING DASH IS THE WHOLE TEST, deliberately. Everything else git will
// take as a ref name it will also refuse or fail to resolve on its own, and
// a broader syntactic filter here would be a second, drifting copy of
// check-ref-format. What git CANNOT recover from is a word it never treats
// as a ref in the first place.
func dashLed(word string) bool {
	return strings.HasPrefix(word, "-")
}

// dashLedRefusal is the one wording both refusal sites use, so an operator
// reading a tick report and one reading a fetch failure are told the same
// thing about the same setting.
//
// THE TWO SITES DELIBERATELY DIFFER IN REACH, and this wording is written to
// stay true across both. Fetch guards RemoteOf(baseRef) — the head of the
// split at the first "/", which is the word `git fetch` is actually handed —
// while Refresh guards the whole cfg.Worktree.BaseRef, because move hands
// that whole ref to `git rebase`. Each guards the word that reaches git on
// its own path, so neither is a tidy-up of the other; do not "harmonize"
// them by widening Fetch's.
//
// The observable consequence is a base_ref with no non-empty tail after the
// first "/". For "--foo", RemoteOf falls back to "origin", so Fetch proceeds
// as an ordinary `fetch origin` and nothing dash-led reaches git at all —
// while Refresh still refuses every target. So the message NAMES THE SETTING
// AND STATES THE RULE rather than asserting what git would do with this ref:
// on that path git is never handed the ref as a word, and the older wording
// ("git would read it as an option, not a ref") was simply false there
// (tevel-m9zu6.99). What stays true of every refused value is the rule
// itself — no legitimate ref or remote begins with "-", git's own
// check-ref-format rejects one — and the general reason for it.
func dashLedRefusal(baseRef string) string {
	return fmt.Sprintf(
		"refusing [worktree] base_ref %q: a ref or remote must not begin with a dash — git can read such a word as an option",
		baseRef,
	)
}

// Refresh considers one checkout, and moves it if that is safe. NEVER
// RETURNS AN ERROR AND NEVER PANICS.
//
// Staleness is decided FIRST, before any of the refusals, and that ordering
// is what keeps the tick report quiet: a worktree an agent is busy editing
// is dirty for hours at a time, and reporting "skipped, uncommitted
// changes" every interval for a checkout that needed nothing would bury the
// one that did.
//
// A nil r means process.Default, the convention process.Default itself
// documents.
func Refresh(cfg config.Config, t Target, r process.Runner) Outcome {
	if r == nil {
		r = process.Default
	}
	cfg = withBase(cfg, t)
	// REFUSED BEFORE ANY git RUNS, not left to behindCount. A dash-led base
	// ref happens to make behindCount's "HEAD.."+baseRef an unparseable rev
	// range today, so Refresh already returned Failed before move could hand
	// the ref to `git rebase` — but that is an accident of string
	// concatenation, one refactor away from not being true, and move's ref
	// reaches rebase as a bare word where `--exec=<cmd>` is a program git
	// runs. See dashLed — and dashLedRefusal for why this site guards the
	// WHOLE ref where Fetch guards only the derived remote.
	if dashLed(cfg.Worktree.BaseRef) {
		return Outcome{Target: t, Action: Failed, Detail: dashLedRefusal(cfg.Worktree.BaseRef)}
	}
	behind := behindCount(cfg, t, r)
	if behind == nil {
		return Outcome{Target: t, Action: Failed, Detail: "could not compare against " + cfg.Worktree.BaseRef}
	}
	if *behind == 0 {
		return Outcome{Target: t, Action: Current}
	}
	if reason := refusal(cfg, t, r); reason != "" {
		return Outcome{Target: t, Action: Skipped, Detail: reason, Commits: *behind}
	}
	return move(cfg, t, *behind, r)
}

// HeldOutcome considers a held run without restoring settings or writing its index.
// Callers must hold the run's refresh-hold lock while using this result.
func HeldOutcome(cfg config.Config, t Target, r process.Runner) Outcome {
	if t.Primary {
		return Outcome{Target: t, Action: Failed, Detail: "refresh hold cannot apply to the primary checkout"}
	}
	// The ordinary refusal stops before status or move for a held run.
	t.Held = true
	return Refresh(cfg, t, r)
}

// runGit calls r.Run with NoCheck set and folds a non-nil error into a
// non-OK CommandResult, following the same defensive pattern
// internal/limits/slice.go's NoCheck call uses: with NoCheck set,
// process.execRunner and process.RecordingRunner's shared finalize gate
// never returns a non-nil error, but Runner is an interface a caller could
// implement any other way, and every caller in this package reads OK()
// rather than an error — so a hypothetical non-nil error must still become
// a non-OK result rather than being silently discarded.
func runGit(argv []string, r process.Runner) process.CommandResult {
	result, err := r.Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: err.Error()}
	}
	return result
}

// gitCmd is every git call this module makes against the checkout being
// considered — every git call in this package routes through ONE helper.
//
// check=False throughout and never negotiable: this phase runs inside a
// tick, and the one thing it must never be is the reason a fleet stops
// reconciling. Each caller reads the result and decides what it means.
func gitCmd(t Target, r process.Runner, args ...string) process.CommandResult {
	argv := append([]string{GitBin, "-C", t.Path}, args...)
	return runGit(argv, r)
}

// behindCount counts all missing base commits for the primary checkout and
// only watched-path commits for workers.
//
// nil when git could not answer — an unfetchable base ref, a checkout that
// has gone. Deliberately distinct from 0: "nothing to do" and "I do not
// know" must not lead to the same silence.
func behindCount(cfg config.Config, t Target, r process.Runner) *int {
	args := []string{"rev-list", "--count", "HEAD.." + cfg.Worktree.BaseRef, "--"}
	if !t.Primary {
		args = append(args, cfg.Refresh.Paths...)
	}
	// Following the core suite also follows its repository extension points.
	// Keep deliberately narrower custom path filters as written.
	if !t.Primary && (slices.ContainsFunc(cfg.Refresh.Paths, func(p string) bool {
		return p == ".lotan" || p == ".lotan/" || p == ".shachar" || p == ".shachar/"
	})) {
		for _, p := range []string{overlay.RootPath, ".agents/lifecycle.toml"} {
			if !slices.Contains(cfg.Refresh.Paths, p) {
				args = append(args, p)
			}
		}
	}
	result := gitCmd(t, r, args...)
	if !result.OK() {
		return nil
	}
	text := strings.TrimSpace(result.Stdout)
	if text == "" {
		text = "0"
	}
	// strconv.ParseInt: strict base-10 integers only (no underscores or
	// non-ASCII digits).
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return nil
	}
	behind := int(n)
	return &behind
}

// refusal reports why this checkout must be left alone, or "" when it may
// be moved.
func refusal(cfg config.Config, t Target, r process.Runner) string {
	// Asked of git rather than taken from the run's journal: the branch the
	// scheduler cut at spawn is not necessarily the one checked out now,
	// and the branch tested for publication must be the branch that gets
	// rewritten.
	head := currentBranch(t, r)
	if head == "" {
		return "a detached HEAD"
	}
	if t.Primary {
		if reason := primaryRefusal(cfg, t, head, r); reason != "" {
			return reason
		}
		return sharedRefusal(t, r)
	}
	if isPublished(cfg, t, head, r) {
		return "already pushed; rewriting it would break the pane's next push"
	}
	if t.Held {
		return HoldRefusal
	}
	return sharedRefusal(t, r)
}

// sharedRefusal is the two refusals that hold whatever kind of checkout
// this is.
func sharedRefusal(t Target, r process.Runner) string {
	if marker := inProgress(t, r); marker != "" {
		return "a " + marker + " is in progress"
	}
	if isDirty(t, r) {
		return "uncommitted changes"
	}
	return ""
}

// primaryRefusal is the extra two the human's own checkout gets, or "".
//
// A branch that is not the base ref's is somebody working, and a commit of
// their own on top of it is somebody's work that a fast-forward cannot
// carry. Asking merge-base --is-ancestor FIRST, rather than letting merge
// --ff-only fail, is what keeps that ordinary situation out of the errors:
// a checkout with local commits is a CHOICE, not a fault, and reporting it
// as one every interval would teach whoever reads the tick to ignore them.
func primaryRefusal(cfg config.Config, t Target, head string, r process.Runner) string {
	expected := BranchOf(cfg.Worktree.BaseRef)
	if head != expected {
		return "on " + head + ", not " + expected
	}
	if !gitCmd(t, r, "merge-base", "--is-ancestor", "HEAD", cfg.Worktree.BaseRef).OK() {
		return "has local commits " + cfg.Worktree.BaseRef + " does not carry"
	}
	return ""
}

// currentBranch returns the branch actually checked out there, or "" for a
// detached HEAD.
func currentBranch(t Target, r process.Runner) string {
	result := gitCmd(t, r, "symbolic-ref", "--short", "-q", "HEAD")
	if !result.OK() {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

// isPublished reports whether branch exists on the remote — then the pane
// has pushed it.
//
// Purely LOCAL — the fetch this tick already ran is what makes the answer
// current — and broader than asking whether a pull request is open: a pane
// that pushed without opening one has the same problem with a rewrite. This
// check is NOT ATOMIC AND CANNOT BE: it reads a remote ref this tick's
// fetch updated while the agent in that pane may push at any moment, so a
// push landing inside the few milliseconds between this check and the
// rebase is not detected. The window is small and the consequence is a
// rejected push the agent is told about rather than silent damage, which is
// why this is documented rather than locked — the only true fix is a lock
// the agent does not participate in.
func isPublished(cfg config.Config, t Target, branch string, r process.Runner) bool {
	ref := "refs/remotes/" + RemoteOf(cfg.Worktree.BaseRef) + "/" + branch
	return gitCmd(t, r, "rev-parse", "--verify", "--quiet", ref).OK()
}

// inProgress returns the half-finished git operation in this checkout, or
// "".
//
// KNOWN HAZARD: if `rev-parse --absolute-git-dir` itself fails
// (the checkout vanished, the runner's timeout killed it) in the instant
// right after a rebase has actually started, this returns "" as if nothing
// were in progress, so unwind reads it as a rebase that never began and
// answers Failed with no abort — leaving the tree genuinely mid-rebase and
// unreported. It is a known limitation, not yet fixed.
func inProgress(t Target, r process.Runner) string {
	result := gitCmd(t, r, "rev-parse", "--absolute-git-dir")
	if !result.OK() {
		return ""
	}
	gitDir := strings.TrimSpace(result.Stdout)
	for _, marker := range InProgressMarkers {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return marker
		}
	}
	return ""
}

// isDirty reports anything `git status` would report — modified, staged, or
// untracked.
//
// Untracked files count deliberately: a rebase that checks out the base
// ref over them fails on the ones it would overwrite, and an agent's
// scratch file is exactly as unrecoverable as an edit. Gitignored files do
// NOT count, and that exemption is LOAD-BEARING rather than incidental:
// worktrees.Ensure copies gitignored credentials into every worktree it
// creates, so a check that counted them would refuse every run this exists
// to serve.
func isDirty(t Target, r process.Runner) bool {
	result := gitCmd(t, r, "status", "--porcelain")
	if !result.OK() {
		// An unreadable checkout is not a safe one to rewrite.
		return true
	}
	if strings.TrimSpace(result.Stdout) == "" {
		return false
	}
	return !onlyCurrentOverlayFormulas(t, r)
}

// A byte-identical generated formula is not an agent edit. Anything tracked,
// stale, malformed, unreadable or unregistered preserves the dirty refusal.
func onlyCurrentOverlayFormulas(t Target, r process.Runner) bool {
	if _, err := os.Lstat(filepath.Join(t.Path, overlay.RootPath)); err != nil {
		return false
	}
	status := gitCmd(t, r, "status", "--porcelain", "-z", "--untracked-files=all")
	if !status.OK() {
		return false
	}
	paths := make(map[string]bool)
	for row := range strings.SplitSeq(strings.TrimSuffix(status.Stdout, "\x00"), "\x00") {
		p, untracked := strings.CutPrefix(row, "?? .beads/formulas/")
		if !untracked || p == "" || strings.Contains(p, "/") {
			return false
		}
		paths[".beads/formulas/"+p] = true
	}
	target := install.Target{Scope: install.ScopeRepo, Root: t.Path}
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		return false
	}
	report, err := install.Verify(target, entries)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if paths[e.Path] && !install.IsOverlayFormula(e) {
			return false
		}
	}
	for _, asset := range report.Assets {
		if asset.State == install.Matches {
			delete(paths, asset.Path)
		}
	}
	return len(paths) == 0
}

// move actually advances the branch, and puts it back if that goes wrong.
//
// The Detail string is pinned character for character, including the
// singular/plural switch on "commit"/"commits" — a test asserts on it.
//
// A ZERO EXIT IS NOT TAKEN AS PROOF THE BRANCH MOVED (tevel-lb017). With a
// dangling <git_dir>/rebase-merge symlink whose target's parent does not
// exist, inProgress reads the marker as absent (os.Stat follows the link),
// and `git rebase` then prints "could not create temporary .git/rebase-merge:
// File exists" to stderr, does nothing, and — on some git versions — exits
// 0. Trusting the exit code reported Rebased for a checkout that never
// moved, every tick, for as long as the link stayed. So HEAD is read before and after: behind > 0 means the
// base ref carries commits HEAD lacks, so a write that really applied them
// MUST have changed HEAD, and an unchanged HEAD is Failed — no abort, since
// nothing started. Comparing HEAD rather than re-counting behind is
// deliberate: a base ref that advanced between the write and a re-count
// would make an honest move look like a no-op, while HEAD has no such race.
// When git cannot report HEAD on either side, nothing can be judged and the
// exit code stands, as before. Non-empty stderr is NOT the signal: git
// writes progress there on success routinely.
func move(cfg config.Config, t Target, behind int, r process.Runner) Outcome {
	base := cfg.Worktree.BaseRef
	verb, argv := "rebased", []string{"rebase", base}
	if t.Primary {
		verb, argv = "fast-forwarded", []string{"merge", "--ff-only", base}
	}
	before := head(t, r)
	result := gitCmd(t, r, argv...)
	if !result.OK() {
		return unwind(t, behind, result, r)
	}
	after := head(t, r)
	if before != "" && after == before {
		unmoved := " — but HEAD did not move, so nothing was " + verb
		return Outcome{
			Target:        t,
			Action:        Failed,
			Detail:        result.Describe() + unmoved,
			JournalDetail: result.JournalText() + unmoved,
			Commits:       behind,
		}
	}

	noun := "commits"
	if behind == 1 {
		noun = "commit"
	}
	scope := " of agent files"
	if t.Primary {
		scope = ""
	}
	return Outcome{
		Target:  t,
		Action:  Rebased,
		Detail:  fmt.Sprintf("%s onto %s (%d %s%s)", verb, base, behind, noun, scope),
		Commits: behind,
		Head:    after,
	}
}

// unwind puts a checkout back after a move that would not apply.
//
// THE DISTINCTION THIS EXISTS TO MAKE is between a rebase that STARTED and
// could not finish, and one that NEVER STARTED — because only the first
// says anything about the branch, and only the first is worth remembering.
//
// git rebase exits non-zero for both. It refuses outright when the agent in
// that worktree happened to be holding index.lock, when a file changed
// between the dirty check and the rebase, or when the process was killed on
// the runner's timeout; none of those touched anything, none will still be
// true next interval, and retiring a run over one would cost it every
// refresh for the rest of its life. Whether a rebase is IN PROGRESS
// afterwards is the only honest signal available: a rebase git declined to
// begin leaves no state behind.
//
// So the abort runs only when there is something to abort — which is also
// what makes its failure meaningful: `rebase --abort` with no rebase in
// progress exits 128 BY DESIGN, and reporting that as "your worktree may be
// half-rebased" would fire the module's loudest alarm on a no-op.
//
// A failed `merge --ff-only` never moved anything either, so the primary
// checkout takes the same transient reading with no abort at all.
func unwind(t Target, behind int, failure process.CommandResult, r process.Runner) Outcome {
	if t.Primary || inProgress(t, r) == "" {
		return Outcome{Target: t, Action: Failed, Detail: failure.Describe(), JournalDetail: failure.JournalText(), Commits: behind}
	}

	abort := gitCmd(t, r, "rebase", "--abort")
	if !abort.OK() {
		const left = "), so this worktree is left mid-rebase: go and look at it"
		return Outcome{
			Target:        t,
			Action:        Conflicted,
			Detail:        failure.Describe() + " — AND the abort failed (" + abort.Describe() + left,
			JournalDetail: failure.JournalText() + " — AND the abort failed (" + abort.JournalText() + left,
			Commits:       behind,
		}
	}
	return Outcome{Target: t, Action: Conflicted, Detail: failure.Describe(), JournalDetail: failure.JournalText(), Commits: behind}
}

// head returns rev-parse HEAD, or "" when git could not answer.
func head(t Target, r process.Runner) string {
	result := gitCmd(t, r, "rev-parse", "HEAD")
	if !result.OK() {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}
