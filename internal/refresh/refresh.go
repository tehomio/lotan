// Package refresh keeps live checkouts on the instructions that are current.
//
// A run's worktree is branched off the base ref at spawn, while the base ref
// keeps advancing under it. An hour in, the pane is still reading the skills,
// formulas and AGENTS.md that existed when it started. The caller fetches on
// an interval; this package then brings each checkout's agent-facing files up
// to date WITHOUT REWRITING ANY HISTORY.
//
// WORKER CHECKOUTS GET A TARGETED SYNC COMMIT, NEVER A REBASE (see sync.go).
// Only the watched paths — [refresh] paths, plus .agents/overlay and
// .agents/lifecycle.toml whenever .lotan is watched — that changed on the
// base ref since the merge base are considered. A watched path the worker
// changed itself (in any commit not carrying the Lotan-Sync: targeted-refresh
// trailer) or left dirty in its working tree is SKIPPED, never overwritten.
// Every other one is written into an ordinary commit appended on the worker's
// branch, built in an isolated temporary index so nothing the agent staged
// or edited is swept in, advanced by compare-and-swap so a concurrent agent
// commit wins, and then checked out path by path into the worktree. Because
// the commit is append-only, a pushed branch and a dirty worktree are both
// eligible: the pane's next push is a fast-forward.
//
// THREE REFUSALS remain for workers, each a way this could otherwise surprise
// a run: a detached HEAD (a commit there would be reachable from nothing), a
// rebase, merge, cherry-pick or revert already in progress, and a run held by
// `lotan refresh-hold` while its evidence is being gathered.
//
// THE PRIMARY CHECKOUT — the repo the scheduler itself runs from — is a
// target too, because the fingerprints and the source watch read files there
// (see primary.go). Untracked runtime noise under .beads/ and .pi/ is
// ignored. On another branch, the base ref's local branch is fast-forwarded
// ref-only, never touching the working tree. On the base ref's own branch,
// a --ff-only merge is tried, then a clean 3-way merge --no-edit; a conflict
// is aborted, and it — or tracked dirty files blocking the merge — is
// reported as NeedsMainSync for the caller to hand to a bounded main-sync
// pane rather than resolved here.
//
// The tick wiring — fetching once per interval, journalling the fetch clock
// and each sync, briefing the pane whose checkout moved, the main-sync pane's
// lifecycle — is NOT this package: it lives in internal/scheduler.
package refresh

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// GitBin is the git binary name every argv this package builds starts with.
const GitBin = "git"

// RepoLabel is the label a repo-root target is reported under. Not a run
// id — no run owns the primary checkout — so it is spelled to read as a
// PLACE rather than as something with a journal to go and look at.
const RepoLabel = "(repo root)"

// Synced means the checkout moved: a worker branch received a targeted sync
// commit, or the primary checkout's base branch was fast-forwarded or
// cleanly merged.
const Synced = "synced"

// NeedsMainSync means the primary checkout is on the base branch and behind,
// but a deterministic merge could not apply — a conflict (aborted) or tracked
// dirty files in the way. Only the primary checkout produces it; the caller
// decides whether to hand it to a main-sync pane.
const NeedsMainSync = "needs-main-sync"

// Current means the checkout already carries everything the base ref has
// for the watched paths.
const Current = "current"

// Skipped means the checkout is behind, but deliberately not touched — see
// one of the package doc comment's refusals, or every pending watched path
// was modified on the branch or dirty.
const Skipped = "skipped"

// HoldRefusal identifies a run protected from refresh.
const HoldRefusal = "refresh hold"

// Rebased and Conflicted are the outcomes of the retired worker rebase. This
// package NO LONGER PRODUCES EITHER; they remain only so the scheduler's
// legacy dispatch keeps compiling until it is rewired onto Synced and
// NeedsMainSync. Journalled run.rebased / run.rebase_conflicted history is
// unaffected.
const (
	Rebased    = "rebased"
	Conflicted = "conflicted"
)

// Failed means something went wrong that says nothing about whether the
// checkout could move — git would not answer, a ref moved under us, a
// checkout is unreadable. Reported and retried, never remembered: the next
// interval may well get an answer.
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
	// Primary marks the primary checkout, refreshed by merge or ref-only
	// fast-forward rather than by a targeted sync commit (see primary.go).
	Primary bool
	// Held is the run's folded RefreshHeld, read under refreshhold.Lock by
	// the caller; it is never set for the primary checkout.
	Held bool
	// RunID is the run this checkout belongs to, for the journal. Empty for
	// the repo root. Deliberately the ONLY identity carried: which branch is
	// checked out is asked of git at the moment it matters rather than
	// taken from the run's journal, because an agent may have checked out
	// something else in its own worktree.
	RunID string
	// BaseRef is the ref this checkout syncs from: the base its run's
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
	// Action is one of Synced, Current, Skipped, NeedsMainSync or Failed.
	// A string rather than a named type because it is journalled verbatim.
	Action string
	// Detail is the human-facing reason behind Action, as the tick report
	// renders it: which refusal Skipped took, what git said for Failed, what
	// moved onto what for Synced. Empty only for Current.
	Detail string
	// JournalDetail is Detail with every embedded process.CommandResult
	// rendered by JournalText rather than Describe: unquoted, because the
	// journal's encoder escapes control and format characters itself
	// (tevel-cbv5w). Set only where Detail carries a failed command's line;
	// read it through JournalReason, never directly.
	JournalDetail string
	// Commits is how many commits on the base ref the checkout lacks: all
	// commits for the primary checkout, watched-path commits since the merge
	// base for workers. Zero for Current.
	Commits int
	// Head is where the branch ended up. Set only for Synced, which is what
	// lets a caller tell a real move from a refusal or a failure.
	Head string
	// BaseSHA is the resolved commit of the base ref compared against, and
	// HeadSHA the checkout's HEAD before any move. Set for Synced and
	// NeedsMainSync; together they key the main-sync backoff.
	BaseSHA string
	HeadSHA string
	// UpdatedPaths are the repo-relative paths a worker sync commit wrote or
	// deleted, sorted. SkippedPaths are the pending watched paths left alone
	// because the branch modified them or they are dirty, sorted. Both are
	// empty for the primary checkout.
	UpdatedPaths []string
	SkippedPaths []string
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
// last. A run whose journal carries a legacy rebase conflict is offered like
// any other: a targeted sync never rebases, so there is nothing to retire it
// over.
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
		if hasCheckout(run) {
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
// EXECUTION. `--upload-pack=<cmd>` on fetch names a program git runs, and the
// whole of a base_ref reaches git as a bare argv word — RemoteOf splits at the
// first "/" and hands the head to fetch, and Refresh hands the ref itself to
// diff, merge and rev-parse. No config validation stands between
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
// while Refresh guards the whole cfg.Worktree.BaseRef, because the sync and
// the primary merge hand that whole ref to git. Each guards the word that reaches git on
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
// Worker checkouts get a targeted sync commit (see syncWorker); the primary
// checkout is merged or fast-forwarded (see refreshPrimary). For workers,
// staleness is decided FIRST, before any of the refusals, which is what keeps
// the tick report quiet: a worktree an agent is busy in reports nothing for
// an interval where nothing it watches changed.
//
// A nil r means process.Default, the convention process.Default itself
// documents.
func Refresh(cfg config.Config, t Target, r process.Runner) Outcome {
	if r == nil {
		r = process.Default
	}
	cfg = withBase(cfg, t)
	// REFUSED BEFORE ANY git RUNS. The base ref reaches git as a bare word in
	// diff, merge-base and merge argv; a dash-led one would be read as an
	// option. See dashLed — and dashLedRefusal for why this site guards the
	// WHOLE ref where Fetch guards only the derived remote.
	if dashLed(cfg.Worktree.BaseRef) {
		return Outcome{Target: t, Action: Failed, Detail: dashLedRefusal(cfg.Worktree.BaseRef)}
	}
	if t.Primary {
		return refreshPrimary(cfg, t, r)
	}
	return syncWorker(cfg, t, r)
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

// currentBranch returns the branch actually checked out there, or "" for a
// detached HEAD.
func currentBranch(t Target, r process.Runner) string {
	result := gitCmd(t, r, "symbolic-ref", "--short", "-q", "HEAD")
	if !result.OK() {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

// inProgress returns the half-finished git operation in this checkout, or
// "".
//
// KNOWN HAZARD: if `rev-parse --absolute-git-dir` itself fails (the
// checkout vanished, the runner's timeout killed it), this returns "" as if
// nothing were in progress. After a failed primary merge that means the
// abort is not attempted; the merge is still reported as NeedsMainSync.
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

// head returns rev-parse HEAD, or "" when git could not answer.
func head(t Target, r process.Runner) string {
	result := gitCmd(t, r, "rev-parse", "HEAD")
	if !result.OK() {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

// revParse resolves rev to a full object name, or "" when git could not.
func revParse(t Target, r process.Runner, rev string) string {
	result := gitCmd(t, r, "rev-parse", "--verify", "--quiet", rev)
	if !result.OK() {
		return ""
	}
	return strings.TrimSpace(result.Stdout)
}

// countRevs runs `rev-list --count <args>`, returning ok=false when git could
// not answer or answered something that is not a strict base-10 count.
func countRevs(t Target, r process.Runner, args ...string) (int, bool) {
	result := gitCmd(t, r, append([]string{"rev-list", "--count"}, args...)...)
	if !result.OK() {
		return 0, false
	}
	text := strings.TrimSpace(result.Stdout)
	if text == "" {
		text = "0"
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return int(n), true
}

// shortSHA abbreviates a full object name for reports and commit subjects.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// plural picks the singular or plural noun for n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// identityArgs returns `-c user.name=lotan -c user.email=lotan@local` for
// whichever identity key the checkout's git config lacks, so a commit or
// merge the scheduler makes on a machine with no git identity does not fail.
func identityArgs(t Target, r process.Runner) []string {
	var args []string
	if !gitCmd(t, r, "config", "user.name").OK() {
		args = append(args, "-c", "user.name=lotan")
	}
	if !gitCmd(t, r, "config", "user.email").OK() {
		args = append(args, "-c", "user.email=lotan@local")
	}
	return args
}

// splitZ splits NUL-terminated git output into its fields.
func splitZ(out string) []string {
	out = strings.TrimSuffix(out, "\x00")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\x00")
}
