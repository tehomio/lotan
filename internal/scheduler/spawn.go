// Phase 11 — fill the slots the earlier phases freed: selection, every
// guardrail gating a spawn, and claim -> worktree -> pane for each admitted
// candidate.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/worktrees"
)

// spawn fills as many of free's slots as selection, guardrails and this
// tick's spawn budget allow.
//
// full is the WHOLE board, unnarrowed, and that is load-bearing in exactly
// one place below: the exclude set selection reads has to see every
// fleet's active runs, so a bead another domain is already running is
// rejected as "already has a run" instead of being double-claimed.
//
// resume is the throttle's resume-first beads (nil when it is off): they are
// admitted ahead of the rest and their resume is journaled.
//
// Ahead of all of it, the claim retry (retryUnresolvedClaims) re-attempts the
// claims a tracker transport error left unresolved, then the research pass
// (dispatchResearch, research.go) admits this fleet's pending research
// requests; selection then runs with the free slots and per-tick spawns they
// left. Beads still awaiting that retry are withheld from selection. A tracker
// transport error anywhere in the claim phase (a claim, a re-read, a research
// read, the unfinished listing) is reported once and stops every further claim
// this tick (claimsHalted).
//
// listing: the tick's shared unfinished listing (already fetched by the
// epic-close pass, so reading it costs no tracker call); nil, or a listing
// whose Get failed, resolves prose prerequisites against the ready batch
// alone. A failure of any other class is already reported by the
// epic-close/drain passes, so nothing new is reported here; a transport-class
// failure is reported once here as well, because it stops further claims.
//
// closed: the epics this tick's epic-close passes closed
// (epicCloseOutcome.closed); they are removed from the listing first, because
// the shared listing was read before those closes (the same rule as drain
// resolution). nil removes nothing.
//
// A ready bead whose description names an unfinished prerequisite it has no
// blocking dependency on is refused by selection, not claimed.
func (s *Scheduler) spawn(
	full model.Board, p *placer, free int, fleet Fleet, scopes []selection.FocusScope,
	resume []string, listing *beads.Listing, closed map[string]struct{}, report *TickReport,
) error {
	if p == nil {
		return nil
	}

	// Fail before claiming anything: an invalid worker binding would
	// otherwise claim a bead and immediately hand it back every tick.
	if _, err := s.Config.RequireWorkerCommand(); err != nil {
		report.Errors = append(report.Errors, err.Error())
		report.WorkableUnevaluated = workableWorkerCommandUnavailable
		return nil
	}

	if s.Config.Guardrails.RequireWorktree && !s.Config.Worktree.Enabled {
		// Panes run with permission prompts bypassed. Pointing one at the
		// primary checkout would let it edit the tree a human is using.
		report.Errors = append(report.Errors,
			"guardrail: worktrees are disabled but guardrails.require_worktree is on — "+
				"refusing to launch an unattended agent in the primary checkout")
		report.WorkableUnevaluated = workableGuardrailRefused
		return nil
	}

	active := full.Active()
	known := make([]string, 0, len(active))
	for _, run := range active {
		known = append(known, run.RunID)
	}

	// The research pass comes first: a pending research request is a person's
	// explicit ask, admitted ahead of the backlog and of every drain, and it
	// shares this tick's free slots and max_spawns_per_tick with selection.
	gate := &memoryGate{s: s}
	started, free, skip, err := s.retryUnresolvedClaims(full, p, free, fleet, scopes, gate, report)
	if err != nil {
		return err
	}
	started, free, err = s.dispatchResearch(full, p, free, started, skip, fleet, gate, report)
	if err != nil {
		return err
	}
	started, free, err = s.dispatchAcceptance(full, p, free, started, fleet, gate, report)
	if err != nil {
		return err
	}

	readyBeads, err := s.Beads.Ready()
	if err != nil {
		return err
	}
	// A bead whose claim outcome is still unknown is not offered to
	// selection: this tick's board is stale for it, and selection would
	// report it as already having a run.
	readyBeads = slices.DeleteFunc(slices.Clone(readyBeads), func(r beads.Record) bool {
		_, pending := skip[r.ID]
		return pending
	})
	resume, err = s.pruneResume(full, readyBeads, resume, report)
	if err != nil {
		return err
	}
	var unfinished []beads.Record
	if listing != nil {
		if records, lerr := listing.Get(); lerr == nil {
			unfinished = withoutIDs(records, closed)
		} else {
			s.noteTracker("the unfinished listing", lerr, report)
		}
	}
	sel, tiers, err := s.selectBatch(readyBeads, full, report, selection.Options{
		ExcludeIDs:    known,
		IgnoreIDs:     full.IgnoredBeads,
		Domain:        fleet.Selects,
		Focuses:       scopes,
		MaxPriority:   fleet.MaxPriority,
		ProseBlockers: beads.ProseBlockers(readyBeads, unfinished),
	})
	if err != nil {
		return err
	}
	// A bead the fleet retired for a usage handoff is its most-owed work, but
	// only within its own drain-priority tier (tiers is nil in legacy mode).
	sel.Candidates = resumeFirstWithin(sel.Candidates, resume, tiers)

	// Before every admission gate below — pressure, guardrails, the
	// per-tick ramp — because this is the QUEUE's depth, not this tick's
	// appetite.
	report.ReadyCandidates = len(sel.Candidates)
	fillFocusReport(report.Focuses, sel, s.Config.DrainsMode())
	report.WorkableUnevaluated = ""
	// The research pass's rows (a held request) come first, in the order it
	// reported them; selection's follow.
	rows := make([]map[string]string, 0, len(report.Rejections)+len(sel.Rejections))
	report.Rejections = append(rows, report.Rejections...)
	for _, rejection := range sel.Rejections {
		report.Rejections = append(report.Rejections,
			map[string]string{"bead": rejection.BeadID, "reason": rejection.Reason})
	}

	// One read of the machine per tick, not per candidate: memory pressure
	// does not change between one candidate and the next. The gate is shared
	// with the research pass above, so a tick that already read it there
	// reuses that reading.
	pressureHold := gate.reason(sel.Candidates)
	s.Live.SetCandidates(fleet.Selects, len(sel.Candidates))

	if pressureHold != "" {
		reason := holdReasonClass(pressureHold)
		s.recordThrottleAdmission("", "", "deny", reason)
		s.auditFleet(audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "throttle.admit",
			Outcome:  audit.OutcomeDenied,
			Reason:   reason,
			Detail:   pressureHold,
			Fields:   map[string]any{"candidates": len(sel.Candidates)},
		})
		s.holdEveryCandidate(sel.Candidates, free, pressureHold, report)
		return nil
	}

	for _, candidate := range sel.Candidates {
		if s.claimsHalted {
			break
		}
		if free <= 0 || started >= s.Config.Guardrails.MaxSpawnsPerTick {
			break
		}
		if hold := s.guardrailBlock(candidate); hold != "" {
			s.recordThrottleAdmission("", "", "deny", "guardrail")
			s.auditFleet(audit.Event{
				Category: audit.CategoryThrottle,
				Action:   "throttle.admit",
				Outcome:  audit.OutcomeDenied,
				BeadID:   candidate.BeadID,
				Reason:   "guardrail",
				Detail:   hold,
			})
			report.Rejections = append(report.Rejections, map[string]string{"bead": candidate.BeadID, "reason": hold})
			continue
		}
		ok, err := s.startIn(candidate, full.Focuses, p, fleet.Owns, report)
		if err != nil {
			return err
		}
		if ok {
			free--
			started++
			if err := s.markResumed(candidate, resume, report); err != nil {
				return err
			}
		}
	}
	return nil
}

// markResumed journals that a bead retired for a usage handoff was admitted
// again, and says so on the spawned action start just reported. Nothing
// happens when the throttle is off or the bead was not owed a resume.
func (s *Scheduler) markResumed(candidate selection.Candidate, resume []string, report *TickReport) error {
	if s.Handoffs == nil || !slices.Contains(resume, candidate.BeadID) {
		return nil
	}
	if err := s.Handoffs.Resumed(candidate.BeadID, runIDFor(candidate)); err != nil {
		return err
	}
	if n := len(report.Actions); n > 0 && report.Actions[n-1].Kind == SpawnedKind {
		report.Actions[n-1].Detail += " (resumed after a usage-throttle handoff)"
	}
	return nil
}

// holdEveryCandidate reports the hold against the beads this tick would
// have tried to start — bounded by the same min(free, max_spawns_per_tick)
// budget the ordinary spawn loop below is, and consumed the same way: a
// guardrail-blocked candidate costs the budget nothing, so the walk moves
// on to the next one. Mirroring that — wouldStart advancing only on the
// admissible path — is the difference between reporting the beads this
// tick would have REACHED and merely the first N in the list.
func (s *Scheduler) holdEveryCandidate(candidates []selection.Candidate, free int, pressureHold string, report *TickReport) {
	budget := min(free, s.Config.Guardrails.MaxSpawnsPerTick)
	wouldStart := 0
	for _, candidate := range candidates {
		if wouldStart >= budget {
			break
		}
		reason := s.guardrailBlock(candidate)
		if reason == "" {
			// The admissible path — the one start would have consumed a
			// pane slot on, and the only one that advances the budget.
			reason = pressureHold
			wouldStart++
		}
		report.Rejections = append(report.Rejections, map[string]string{"bead": candidate.BeadID, "reason": reason})
	}
}

// guardrailBlock is why candidate needs a person at the keyboard, whatever
// else it carries, or "" if it needs nobody.
//
// Entries are folded with strings.ToLower; the candidate side of the
// comparison folds the same way, so the membership this decides is
// consistent, and it decides whether a bead may run unattended.
//
// A label still carrying a control character after trimming matches no
// entry (its tokens keep the control rune) and blocks on its own: whether
// it was meant to name a guarded label cannot be judged, so it fails closed
// (see selection.ControlBearingLabels).
func (s *Scheduler) guardrailBlock(candidate selection.Candidate) string {
	if bad := selection.ControlBearingLabels(candidate.Labels); len(bad) > 0 {
		return fmt.Sprintf("guardrail: label(s) %q carry a control character and may not run unattended — work it by hand", bad)
	}
	forbidden := make(map[string]struct{}, len(s.Config.Guardrails.NeverUnattended))
	for _, item := range s.Config.Guardrails.NeverUnattended {
		forbidden[strings.ToLower(item)] = struct{}{}
	}
	tokens := make(map[string]struct{})
	for _, label := range candidate.Labels {
		for token := range selection.LabelTokens(label) {
			tokens[token] = struct{}{}
		}
	}
	var hits []string
	for token := range tokens {
		if _, ok := forbidden[token]; ok {
			hits = append(hits, token)
		}
	}
	if len(hits) == 0 {
		return ""
	}
	slices.Sort(hits)
	return fmt.Sprintf("guardrail: %q may not run unattended — work it by hand", hits)
}

// memorySnapshot is the machine's memory, read once per tick and only when
// it matters.
//
// Skipped outright when both thresholds are 0 — the documented off switch
// on each — and when there is nothing to admit: a probe nobody will
// consult is a read with no purpose.
//
// THIS TAKES NO report PARAMETER AND CATCHES NOTHING, DELIBERATELY. Go's
// MemoryProbe seam (func() *pressure.Snapshot) has no error return at all, so
// there is nothing for this function to catch — the "unmeasurable" outcome is
// what a probe returning nil means (pressure.Probe does exactly this when
// /proc/meminfo cannot be read), and HoldReason already treats a nil snapshot
// as never-hold. A memory guard must never turn into a reconcile outage: a
// failure that escaped here would kill the very first tick of a fresh
// conductor. A seam that PANICS instead is a crashed program, not a raised
// exception — the standing convention (internal/limits/apply.go's own doc
// comment) is that nothing here recovers from that either.
func (s *Scheduler) memorySnapshot(candidates []selection.Candidate) *pressure.Snapshot {
	rails := s.Config.Guardrails
	if rails.MinMemoryAvailableMB <= 0 && rails.MaxMemoryPressure <= 0 {
		return nil
	}
	if len(candidates) == 0 {
		return nil
	}
	return s.MemoryProbe()
}

// memoryGate is the tick's memory-pressure verdict, read lazily and at most
// once: the first caller with a candidate to admit reads the machine, and
// every later caller in the same tick gets that verdict. A caller with no
// candidates reads nothing and latches nothing, so a probe nobody needs is
// never taken.
type memoryGate struct {
	s    *Scheduler
	read bool
	why  string
}

// reason is why admission is held this tick, or "": the API budget, a
// provider hold, the disk hold phase 10.6 decided, or memory pressure.
func (g *memoryGate) reason(candidates []selection.Candidate) string {
	if g.read {
		return g.why
	}
	if len(candidates) == 0 {
		return ""
	}
	g.read = true
	// The API budget first: a spend cap or a rate-limited provider is a
	// stronger hold than a tight machine, and costs no memory probe.
	if g.why = g.s.budgetAdmissionHold(); g.why != "" {
		return g.why
	}
	if g.why = g.s.providerAdmissionHold(); g.why != "" {
		return g.why
	}
	// A disk below the hard floor after reclaim: already decided this tick
	// (disk.go), so it costs no probe either.
	if g.why = g.s.diskHold; g.why != "" {
		return g.why
	}
	rails := g.s.Config.Guardrails
	g.why = pressure.HoldReason(g.s.memorySnapshot(candidates), rails.MinMemoryAvailableMB, rails.MaxMemoryPressure)
	return g.why
}

// runIDFor is the id of the run start opens for candidate: a run is named
// after its bead. The bead id comes from bd, not from the state directory,
// so start gates it with config.ValidRunID before it becomes a path.
func runIDFor(candidate selection.Candidate) string { return candidate.BeadID }

// settleClaim reports a failed claim and decides whether start goes on: only
// an adopted claim (it landed for this actor) on a bead that was not already
// in_progress when selected does. A transport-errored claim that was not
// adopted is remembered for retry; any other failure forgets the entry.
func (s *Scheduler) settleClaim(candidate selection.Candidate, err error, report *TickReport) (proceed bool) {
	runID := runIDFor(candidate)
	adopted := errors.Is(err, beads.ErrClaimAdopted)
	heldBefore := strings.EqualFold(candidate.Status, beads.StatusInProgress)
	switch {
	case adopted && heldBefore:
		report.Errors = append(report.Errors, fmt.Sprintf("%s: claim failed: %v (the bead was already in_progress when selected; left as bd has it)", runID, err))
	case adopted:
		report.Errors = append(report.Errors, fmt.Sprintf("%s: claim adopted after a tracker transport error: %v", runID, err))
	default:
		report.Errors = append(report.Errors, fmt.Sprintf("%s: claim failed: %v", runID, err))
	}
	s.noteTracker(runID, err, report)
	if errors.Is(err, beads.ErrTransport) && !adopted {
		s.rememberUnresolved(candidate, report.Domain)
	} else {
		s.forgetUnresolved(runID)
	}
	return adopted && !heldBefore
}

// start is claim -> worktree -> pane, in that order. A claim error is
// settled by settleClaim, which never releases: an unknown-outcome claim is
// remembered for retry, an adopted claim on a bead already in_progress when
// selected is left as bd has it, and only an adopted claim otherwise goes on.
// Past the claim, any failure hands the bead
// back rather than leaving it half-claimed: an errs-family failure is
// reported and absorbed; any other is released the same way and then
// returned, failing the tick.
//
// A bead id that is not a single path component (config.ValidRunID) is
// rejected before the claim: config.RunDir is a bare filepath.Join, so a ".."
// id would put the run's journal outside runs/. bd's id format makes this
// unreachable in practice; nothing is claimed, journalled, or created for it.
func (s *Scheduler) start(candidate selection.Candidate, p *placer, owns string, report *TickReport) (bool, error) {
	return s.startIn(candidate, nil, p, owns, report)
}

// epicDrainFor is the epic whose integration branch candidate's run targets:
// candidate.FocusEpic when it names an epic drain (not a single-bead drain)
// in focuses, else "" (the run branches from and targets [worktree]
// base_ref, as an unfocused run does).
func epicDrainFor(focuses []model.Focus, candidate selection.Candidate) string {
	if candidate.FocusEpic == "" {
		return ""
	}
	for _, focus := range focuses {
		if focus.Epic == candidate.FocusEpic && !focus.Bead {
			return focus.Epic
		}
	}
	return ""
}

// startIn is start for a candidate selected under focuses (the tick's
// full.Focuses; nil for none): a child admitted by an epic drain gets its
// worktree off the epic's integration branch (worktrees.EnsureEpicBranch)
// and its pane targets that branch. Everything else, including a drain child
// selected once its epic's integration landed (candidate.TargetDefaultBranch:
// post-merge and post-integration work), branches from and targets
// [worktree] base_ref without touching epic/<id>.
func (s *Scheduler) startIn(
	candidate selection.Candidate, focuses []model.Focus, p *placer, owns string, report *TickReport,
) (bool, error) {
	runID := runIDFor(candidate)
	if !config.ValidRunID(runID) {
		report.Rejections = append(report.Rejections, map[string]string{
			"bead":   runID,
			"reason": "bead id is not a single path component, so it cannot name a run directory",
		})
		return false, nil
	}
	if s.claimsHalted {
		return false, nil
	}
	// A Build run's terminal gate is resolved BEFORE the claim: a declaration
	// that does not resolve refuses the claim, so nothing is claimed,
	// journalled or granted under a guessed gate.
	gate := ""
	if candidate.Workflow != events.WorkflowResearch && candidate.Workflow != events.WorkflowAcceptance {
		var gateErr error
		if gate, gateErr = s.claimGate(candidate.Labels); gateErr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: claim refused: %v", runID, gateErr))
			return false, nil
		}
	}
	if err := s.Beads.Claim(runID); err != nil && !s.settleClaim(candidate, err, report) {
		return false, nil
	}
	s.forgetUnresolved(runID)
	return s.launchClaimed(candidate, gate, nil, func() (string, string, error) {
		if candidate.TargetDefaultBranch {
			return "", "", nil
		}
		if epic := epicDrainFor(focuses, candidate); epic != "" && s.Config.Worktree.Enabled {
			return worktrees.EnsureEpicBranch(&s.Config, epic, s.Runner)
		}
		return "", "", nil
	}, p, owns, nil, report)
}

// launchClaimed is start past the claim: journal run.claimed (with extra
// merged into its data; nil for none), create the worktree off the ref
// branchFor names ("" for [worktree] base_ref) and spawn the pane. Any failure
// hands the bead back (Beads.Release) rather than leaving it claimed with no
// pane. A hub-worker run (hub_worker.go) enters here directly, its bead
// already claimed by lotan-server.
//
// vault, when non-nil, is the hub lease's Vault access (hub_worker.go): the
// pane's wrapper is told the token file's path and exports it to its agent.
// It is never journalled.
func (s *Scheduler) launchClaimed(
	candidate selection.Candidate, gate string, extra map[string]any,
	branchFor func() (baseRef, targetBranch string, err error), p *placer, owns string, vault *paneVault,
	report *TickReport,
) (bool, error) {
	runID := runIDFor(candidate)
	claimed := map[string]any{"bead": runID, "title": candidate.Title, "domain": owns}
	if candidate.Workflow != "" {
		claimed[events.RunClaimedWorkflowKey] = candidate.Workflow
	}
	if gate != "" {
		claimed[events.RunClaimedTerminalGateKey] = gate
	}
	if candidate.ExternalRef != "" {
		claimed[events.RunClaimedExternalRefKey] = candidate.ExternalRef
	}
	maps.Copy(claimed, s.claimTelemetry(candidate.BeadID, runID, candidate.FocusEpic))
	telemetry.StampDrainEpic(claimed, candidate.FocusEpic)
	// Who is starting it: another process's phase 1.6 leaves the claim
	// alone while this one may still be spawning its pane (claimer.go).
	maps.Copy(claimed, claimerStamp())
	maps.Copy(claimed, extra)
	if _, err := s.Store.Record(runID, events.RunClaimed, claimed, events.ActorScheduler); err != nil {
		// No run was journalled, so nothing on the board will ever revive
		// or release this claim: hand the bead back directly, then fail.
		if releaseErr := s.Beads.Release(runID, "scheduler released this bead: could not journal its claim"); releaseErr != nil {
			return false, errors.Join(err, fmt.Errorf("%s: could not release bead: %w", runID, releaseErr))
		}
		return false, err
	}

	// A hub lease the hub aborted since it was taken (its ack timeout, an
	// operator abort) gets no worktree and no pane: the hub has the bead back.
	if aborted, err := s.endAbortedLeaseStart(runID, "", report); aborted {
		return false, err
	}
	baseRef, targetBranch, err := branchFor()
	var (
		cwd, branch, acceptanceHeadSHA string
		created                        bool
	)
	if err == nil {
		if candidate.Workflow == events.WorkflowAcceptance {
			// makeAcceptanceWorktree always adds a fresh detached tree when
			// worktrees are on, so an abort since the lease removes it too.
			cwd, acceptanceHeadSHA, err = s.makeAcceptanceWorktree(runID, baseRef, targetBranch)
			created = err == nil && s.Config.Worktree.Enabled
		} else {
			cwd, branch, created, err = s.makeWorktreeCreated(runID, baseRef, targetBranch, candidate.ExternalRef, report)
		}
	}
	if err != nil {
		// Mirrors the spawnPane gate below: only a scheduler-family error is
		// absorbed here. A plain error out of worktree creation is a fault in
		// this process rather than a refusal, so the run is released and the
		// error propagates out of the tick uncaught.
		//
		// A bad [worktree] name_template is elevated by the internal/worktrees
		// package to an errs.Configf error, which is errs-family and so IS
		// caught, as is a worktree.root / name_template path through a dangling
		// symlink (Paths wraps fspath.ErrDanglingSymlink as KindConfig via the
		// same danglingSymlinkRefusal helper resolveFailure uses; any other
		// Paths resolve failure stays plain).
		//
		// copyIn can produce EITHER kind, and which one matters here. Its own
		// REFUSALS are errs.Configf (KindConfig) BY CONSTRUCTION,
		// unconditionally: copyEntry's filepath.IsLocal refusal,
		// checkContainment's escape refusal (both the "names the worktree
		// itself" and the general "escapes the worktree" branches), its
		// dangling-symlink resolve failure (resolveFailure wraps
		// fspath.ErrDanglingSymlink as KindConfig), and copyFile2's
		// pre-existing-target refusal all return errs.Configf directly. Those
		// are exactly the security-relevant refusals tevel-13jdt exists for,
		// and they are errs-family regardless of this gate. Ensure's ignore
		// guard after the copy (requireIgnored in worktrees.go) adds one more
		// KindConfig refusal — a copied target `git check-ignore` reports NOT
		// ignored (exit 1) — and one more plain failure: an ignore check git
		// could not answer (any other exit, or a runner error), which follows
		// the plain-fmt.Errorf path described next.
		//
		// What is NOT errs-wrapped is copyIn's OWN I/O FAILURES — the
		// worktree-root resolve in copyIn, the parent/target resolves inside
		// checkContainment other than a dangling symlink (a symlink loop,
		// EACCES), copyEntry's os.MkdirAll, and copyFile2's
		// OpenFile/ReadFile/Write/Chmod/Chtimes — which all return plain
		// `fmt.Errorf`, same as store.Record's. THIS gate is what keeps
		// makeWorktree's catch from swallowing that plain class.
		//
		// The one place a fmt.Errorf failure is deliberately promoted past the
		// gate: when copyIn's I/O failure (or an ignore check git could not
		// answer) fires AND Ensure's own teardown of the tree it just created
		// also fails (the surviving-tree double fault), Ensure normalises THAT
		// combination to errs.Configf. So the gate lets through copyIn's
		// refusals, the ignore guard's not-ignored refusal (KindConfig by
		// construction) and a double-faulted failure (normalised to
		// KindConfig); an ordinary copyIn I/O failure (or unanswered ignore
		// check) whose teardown SUCCEEDS stays plain fmt.Errorf and propagates
		// uncaught here, after releasing the run, so the propagated failure
		// does not leave the bead claimed with no pane.
		if !errors.Is(err, errs.ErrScheduler) {
			return false, s.releaseThenFail(runID, fmt.Sprintf("worktree creation failed: %v", err), err, report)
		}
		if abandonErr := s.abandon(runID, fmt.Sprintf("worktree creation failed: %v", err), report); abandonErr != nil {
			return false, abandonErr
		}
		return false, nil
	}

	// Likewise a lease aborted while its worktree was being created: a pane
	// spawned now would only be culled, and the tree this start created goes.
	createdTree := ""
	if created {
		createdTree = cwd
	}
	if aborted, err := s.endAbortedLeaseStart(runID, createdTree, report); aborted {
		return false, err
	}

	// The chain: buildPaneModel decides the provider, model, effort and
	// cross_family; spawnPane launches the worker; run.spawned journals the
	// route below (provider and cross_family, for Build and Research).
	// A resumed bead takes the same path, so its provider and
	// cross_family are re-decided from this tick's orders.
	spawnToken := worker.NewSpawnToken()
	pm, err := s.buildPaneModel(candidate.Workflow, runID)
	var (
		paneID string
		tabID  multiplexer.TabID
		budget paneBudget
	)
	var deferral *paneDeferral
	if errors.As(err, &deferral) {
		// Every routable provider is at its throttle cap while an unroutable
		// sibling has spare cap: hand the bead back (not parked) for a later
		// tick rather than push a provider past its cap.
		s.noteProviderDrift(runID, &deferral.drift, report)
		s.recordThrottleAdmission("", "", "defer", "deferred")
		s.auditFleet(audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "throttle.admit",
			Outcome:  audit.OutcomeDenied,
			RunID:    runID,
			BeadID:   candidate.BeadID,
			Reason:   "deferred",
			Detail:   err.Error(),
		})
		report.Add(SpawnDeferredKind, runID, err.Error())
		return false, s.releaseWithReason(runID, releaseReasonDeferred, err.Error(), report)
	}
	if err == nil {
		s.noteProviderDrift(runID, pm.drift, report)
		budget = s.resolvePaneBudget(runID, candidate.Workflow, pm.Persona, report)
		// The same subject spawnPane would synthesize, carrying the branch the
		// pane's pull request targets and the gate its claim recorded.
		subject := &model.RunState{
			RunID: runID, BeadID: runID, Title: candidate.Title, TargetBranch: targetBranch, BaseRef: baseRef,
			TerminalGate: gate, ExternalRef: candidate.ExternalRef, Workflow: candidate.Workflow,
		}
		if acceptanceHeadSHA != "" {
			paneID, tabID, err = s.spawnPaneWithAcceptance(runID, candidate.Title, cwd, p, subject, spawnToken, candidate.Workflow, pm, budget.Seconds, vault, acceptanceHeadSHA, report)
		} else {
			paneID, tabID, err = s.spawnPaneWith(runID, candidate.Title, cwd, p, subject, spawnToken, candidate.Workflow, pm, budget.Seconds, vault, report)
		}
	}
	if err != nil {
		harnessName := s.effectiveHarness("")
		s.recordFleetOp("spawn", harnessName, pm.Provider, "failed", "spawn_failed")
		s.auditFleet(audit.Event{
			Category: audit.CategoryFleet,
			Action:   "fleet.spawn",
			Outcome:  audit.OutcomeFailed,
			RunID:    runID,
			BeadID:   candidate.BeadID,
			Harness:  harnessName,
			Provider: pm.Provider,
			Reason:   "spawn_failed",
			Detail:   err.Error(),
		})
		// See spawnPane/WorkerArgv's own doc comments: a plain (non-
		// errs-family) error here — an argv-template failure, or a
		// placement failure such as ensureGroup's unrecordable
		// workspace note — fails the tick rather than being absorbed
		// into an abandon. The run is still released first, so the bead
		// is not left claimed with no pane (tevel-mmt3jw.67).
		if !errors.Is(err, errs.ErrScheduler) {
			return false, s.releaseThenFail(runID, fmt.Sprintf("pane spawn failed: %v", err), err, report)
		}
		if abandonErr := s.abandon(runID, fmt.Sprintf("pane spawn failed: %v", err), report); abandonErr != nil {
			return false, abandonErr
		}
		return false, nil
	}

	spawned := map[string]any{
		"pane_id":            paneID,
		"tab_id":             multiplexer.TabIDJournalValue(tabID),
		"cwd":                cwd,
		"source_fingerprint": s.SourceFingerprint,
		// What this pane was actually told, so a later edit to it is
		// detectable against the pane rather than against the fleet.
		"prompt_fingerprint": s.Prompts.Worker,
		"spawn":              spawnToken,
		// spawn_env: the wrapper exports this token to the agent as
		// worker.EnvSpawn, so the own-run guard may require it; journals
		// and panes from before this marker keep the env-only rule. A
		// guardrail, not authentication.
		"spawn_env": spawnToken != "",
	}
	pm.journalAttachmentInto(spawned, true)
	pm.journalHarnessInto(spawned, s.Config.Worker)
	budget.journalInto(spawned)
	budget.journalTierInto(spawned)
	journalProvenanceInto(spawned, cwd)
	if _, err := s.Store.Record(runID, events.RunSpawned, spawned, events.ActorScheduler); err != nil {
		return false, err
	}
	branchNote := branch
	if branchNote == "" {
		branchNote = "the main checkout"
	}
	report.Add(SpawnedKind, runID, fmt.Sprintf("pane %s on branch %s", paneID, branchNote))
	harnessName := s.effectiveHarness("")
	if h, ok := spawned[events.WorkerHarnessKey].(string); ok && h != "" {
		harnessName = h
	}
	s.recordFleetOp("spawn", harnessName, pm.Provider, "ok", "")
	s.auditFleet(audit.Event{
		Category: audit.CategoryFleet,
		Action:   "fleet.spawn",
		Outcome:  audit.OutcomeOK,
		RunID:    runID,
		BeadID:   candidate.BeadID,
		Harness:  harnessName,
		Provider: pm.Provider,
		Fields: map[string]any{
			"pane_id":  paneID,
			"workflow": candidate.Workflow,
		},
	})
	return true, nil
}

// makeWorktree creates the run's worktree and records it; returns
// (cwd, branch).
//
// With worktree.enabled = false every pane shares the primary checkout.
// That is only sane for a single-pane setup, but it is the configured
// choice, so honour it rather than silently branching.
//
// report may be nil — worktreeFor's own call site passes none, so setup-failure
// reporting is omitted on the revive path.
func (s *Scheduler) makeWorktree(runID string, report *TickReport) (string, string, error) {
	return s.makeWorktreeAt(runID, "", "", "", report)
}

// makeWorktreeAt is makeWorktree branching off baseRef ("" means [worktree]
// base_ref); a non-empty targetBranch journals base_ref and target_branch on
// run.worktree_ready, so a revive keeps targeting it. externalRef ("" for
// none) is the run's external tracker reference, which the worktree and
// branch templates' {external_ref} and {external_slug} expand.
func (s *Scheduler) makeWorktreeAt(runID, baseRef, targetBranch, externalRef string, report *TickReport) (string, string, error) {
	cwd, branch, _, err := s.makeWorktreeCreated(runID, baseRef, targetBranch, externalRef, report)
	return cwd, branch, err
}

// makeWorktreeCreated is makeWorktreeAt also reporting whether this call
// created the worktree (false for one it adopted, or worktrees off).
func (s *Scheduler) makeWorktreeCreated(
	runID, baseRef, targetBranch, externalRef string, report *TickReport,
) (cwd, branch string, created bool, err error) {
	if !s.Config.Worktree.Enabled {
		return s.Config.RepoRoot, "", false, nil
	}
	wt, err := worktrees.EnsureForExternalRef(&s.Config, runID, 1, baseRef, externalRef, s.Runner)
	if err != nil {
		return "", "", false, err
	}
	ready := map[string]any{"path": wt.Path, "branch": wt.Branch}
	if targetBranch != "" {
		ready[events.RunWorktreeReadyBaseRefKey] = baseRef
		ready[events.RunWorktreeReadyTargetBranchKey] = targetBranch
	}
	if _, err := s.Store.Record(runID, events.RunWorktreeReady, ready, events.ActorScheduler); err != nil {
		return "", "", wt.Created, err
	}
	if report != nil {
		for _, failure := range wt.SetupFailures {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: worktree setup: %s", runID, failure))
		}
	}
	return wt.Path, wt.Branch, wt.Created, nil
}

// abandon reports why a bead did not get a pane and hands it back —
// releasing the claim so the next tick may retry it.
func (s *Scheduler) abandon(runID, reason string, report *TickReport) error {
	report.Errors = append(report.Errors, fmt.Sprintf("%s: %s", runID, reason))
	return s.release(runID, reason, report)
}

// releaseThenFail hands back a run whose start failed with an error the
// tick must still return: the failure is the tick's error, not a report
// line, but the claim is released all the same so a later tick may place
// the bead again. A release that itself fails is joined onto cause.
func (s *Scheduler) releaseThenFail(runID, reason string, cause error, report *TickReport) error {
	if err := s.release(runID, reason, report); err != nil {
		return errors.Join(cause, fmt.Errorf("%s: could not release the run: %w", runID, err))
	}
	return cause
}

// release journals the run's release, finishes its session and releases
// its bead.
func (s *Scheduler) release(runID, reason string, report *TickReport) error {
	return s.releaseWithReason(runID, releaseReasonSpawnFailed, reason, report)
}

func (s *Scheduler) releaseWithReason(runID, reasonClass, reason string, report *TickReport) error {
	if _, err := s.Store.Record(runID, events.RunReleased,
		map[string]any{"reason": reason}, events.ActorScheduler,
	); err != nil {
		return err
	}
	s.recordFleetRelease(runID, runID, "", "", reasonClass, reason)
	s.finishSession(runID, sessiontrace.OutcomeReleased, telemetry.ReleaseSpawnFailed, report)
	// Defensive: a release failure here must not stop the tick, so it is
	// reported rather than propagated.
	if err := s.Beads.Release(runID, "scheduler released this bead: "+reason); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not release bead: %v", runID, err))
	}
	return nil
}

// worktreeFor is the run's worktree, creating one if it never got as far
// as having it.
//
// A run adopted from a pane a human opened has no recorded worktree. Left
// empty, the respawn would run the agent in the primary checkout — every
// pane must have its own, so make one rather than fall back to the repo.
func (s *Scheduler) worktreeFor(run model.RunState) (string, error) {
	if run.Worktree != "" {
		return run.Worktree, nil
	}
	if isAcceptanceRun(run) {
		cwd, _, err := s.makeAcceptanceWorktree(run.BeadID, run.BaseRef, run.TargetBranch)
		return cwd, err
	}
	cwd, _, err := s.makeWorktreeAt(run.BeadID, run.BaseRef, run.TargetBranch, run.ExternalRef, nil)
	return cwd, err
}

// fillFocusReport completes each drain's report entry once selection has run:
// "ready" is how many candidates that drain's epic contributed, and
// "awaiting_consent" lists the beads under it that need an explicit allow:
// each item's clear_with is `drain allow <bead>` in drains mode and
// `focus --allow <bead>` in legacy mode.
// An entry whose "epic" is not a string is left untouched, rather than
// being counted under the empty epic a failed type assertion would yield.
func fillFocusReport(focuses []map[string]any, sel selection.Selection, drains bool) {
	allow := " focus --allow "
	if drains {
		allow = " drain allow "
	}
	for _, entry := range focuses {
		epic, ok := entry["epic"].(string)
		if !ok {
			continue
		}
		ready := 0
		for _, c := range sel.Candidates {
			if c.FocusEpic == epic {
				ready++
			}
		}
		consent := make([]map[string]string, 0)
		for _, item := range sel.NeedsConsent {
			if item.FocusEpic != epic {
				continue
			}
			consent = append(consent, map[string]string{
				"bead":       item.BeadID,
				"title":      item.Title,
				"clear_with": config.Program + allow + item.BeadID,
			})
		}
		entry["ready"] = ready
		entry["awaiting_consent"] = consent
	}
}
