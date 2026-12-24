// Board — every run the scheduler currently knows about — and the twenty
// derived views read off it.
//
// Board is the ONE map-bearing type in this package: RunState's collections are
// all slices, while four of Board's eight fields are
// maps. Runs is read in ascending map-key order (run ids in production) via
// AllRuns (production inserts in journal.DiscoverRunIDs' sorted order, so this
// is the same order the board always reported), and every list-returning view
// below goes through AllRuns.
// The other three maps (Healths, BeadAttempts, Fetches) are read BY KEY ONLY and
// never ranged.
//
// The blank line below is deliberate: it keeps this block out of PACKAGE-DOC
// position. go/doc concatenates every file's package-doc block in FILENAME
// order, and board.go sorts first, so attached to the clause this block would
// put a description of Board ahead of model.go's "Package model is run state,
// folded out of a journal." model.go owns this package's doc comment; see
// "Package doc comments" in docs/scheduler-go-internals.md (tevel-m9zu6.12).

package model

import (
	"maps"
	"slices"

	"github.com/tehomio/lotan/internal/config"
)

// Board is all runs the scheduler currently knows about, plus scheduler
// questions.
//
// Unlike everything else in this package Board is a MUTABLE
// struct, but it is still used with value semantics here: ForDomain returns
// a narrowed COPY rather than editing the receiver. The map fields are
// references, so a copy shares them with the receiver: treat them as read-only
// once a Board is built.
//
// THE ZERO BOARD IS USABLE FOR READS, nil maps read as empty, so
// `Board{}.HealthFor("x")` answers healthy, and every slice view returns an
// empty non-nil slice.
type Board struct {
	DeployAuth         *DeployAuth
	RetiredMolecules   []RetiredMolecule
	Runs               map[string]RunState
	SchedulerQuestions []Question
	// IgnoredBeads holds beads agents have reported as molecule members. Folded
	// out of the scheduler's own journal rather than the pouring run's, because
	// that journal is never archived: a molecule outlives the run that poured
	// it, and its steps must stay unclaimable for as long as they stay open.
	IgnoredBeads []string
	// SchedulerHealth is whether the loop's own ticks are getting through,
	// folded out of the shared `_scheduler` journal exactly as
	// SchedulerQuestions and IgnoredBeads are. Carried through ForDomain
	// UNNARROWED (see there): a supervisor that is not ticking is not a fact
	// about any one fleet's runs.
	SchedulerHealth SchedulerHealth
	// Healths maps domain -> that domain's OWN failing-tick episode, folded out
	// of the shared `_scheduler` journal's Health entries exactly as
	// SchedulerHealth is (see Health for why one board-level aggregate is not
	// enough once a conductor serves several domains). Carried through ForDomain
	// UNNARROWED, like every field above: a domain's own episode must stay
	// answerable from any fleet's board, not just the one narrowed to that
	// domain. Read through HealthFor, never directly — a domain must not answer
	// this question with another domain's episode. A domain absent here has
	// never had one open.
	//
	// Read BY KEY ONLY and never ranged: store's aggregateHealth takes its
	// minimum over the journalled slice order, not over this map.
	Healths map[string]SchedulerHealth
	// BeadAttempts holds per-bead death tallies, folded out of the shared
	// `_scheduler` journal exactly as IgnoredBeads and SchedulerHealth are.
	// Carried through ForDomain UNNARROWED (see there): a bead that keeps
	// killing its runs is not a fact about one fleet's runs, and the run that
	// would have carried it has been archived.
	BeadAttempts map[string]BeadAttempts
	// Focuses is every epic drain this session is working, in journal order,
	// folded out of the shared `_scheduler` journal exactly as the three fields
	// above are, and carried through ForDomain UNNARROWED for the same reason:
	// it is a decision about the SESSION, not about one fleet's runs. Every
	// scheduler sharing this state directory therefore drains the same epics,
	// which is the point — focus waives the domain gate precisely so every pane
	// available can be pointed at the work. Nil is the ordinary backlog.
	Focuses []Focus
	// Pauses is every operator pause on admission, in journal order, folded out
	// of the shared `_scheduler` journal exactly as Focuses is, and carried
	// through ForDomain UNNARROWED for the same reason: a pause on every fleet
	// is a decision about the SESSION, and a fleet's own pause is one row of a
	// table read by key. Whether a fleet is paused is answered through
	// PausesFor, never by testing this list — a fleet must not answer "am I
	// paused" with another fleet's pause. Nil is admission open.
	Pauses []Pause
	// ResearchRequests is every pending research request, in journal order,
	// folded out of the shared `_scheduler` journal exactly as Focuses is, and
	// carried through ForDomain UNNARROWED for the same reason: a request is
	// intent about the SESSION, addressed to a fleet by its Domain field, and
	// the console reads the whole set whichever fleet's board it holds. The
	// store builds it non-nil, so a board with nothing pending reads as empty.
	ResearchRequests []ResearchRequest
	// EpicCloseouts maps epic id -> its closeout in flight, folded out of the
	// shared `_scheduler` journal exactly as Focuses is and carried through
	// ForDomain UNNARROWED for the same reason: a closeout is a fact about the
	// SESSION's epic, not about one fleet's runs. Read by key; nil when no epic
	// is mid-closeout.
	EpicCloseouts map[string]EpicCloseout
	// Fetches maps fleet -> when it last fetched, folded out of the shared
	// `_scheduler` journal exactly as the fields above are, and carried through
	// ForDomain UNNARROWED for the same reason they are: every fleet's entry
	// lives in the one journal. Read through FetchedAtFor, never directly — a
	// fleet must not answer this question with another fleet's clock (see
	// Fetch).
	Fetches map[string]string
	// MainSync is the primary checkout's LLM `main-sync` pane lifecycle, folded
	// out of the shared `_scheduler` journal and carried through ForDomain
	// UNNARROWED like Fetches and Focuses: the primary checkout is one per
	// session, not one per fleet. Nil until a main_sync.* event is journalled.
	MainSync *MainSyncState
	// moleculeDeclarations is the scheduler journal's molecule declaration
	// history (RunState.MoleculeDeclarations of the `_scheduler` run), set by
	// the store through WithMoleculeDeclarations and carried through ForDomain
	// UNNARROWED like every field above: a declaration is a fact about the run
	// that poured it, and that run may belong to any fleet.
	//
	// UNEXPORTED ON PURPOSE: the only questions anything may ask of it are
	// MoleculeDeclaredBy's and MoleculeRootsDeclaredBy's, both answered
	// through adherence.DeclaresMolecule's rule, so no caller can read the raw
	// history and answer with a second copy of it.
	moleculeDeclarations []MoleculeDeclaration
}

// WithMoleculeDeclarations returns a copy of b carrying declarations as its
// molecule declaration history ("Off-workflow detection reads the whole run",
// contract scheduler-package-split): store.LoadBoard sets it from the
// scheduler run's journal. The slice is shared, not copied, and must be
// treated as read-only, like the board's other collections.
func (b Board) WithMoleculeDeclarations(declarations []MoleculeDeclaration) Board {
	b.moleculeDeclarations = declarations
	return b
}

// WithRetiredMolecules returns a board carrying the retirement history.
func (b Board) WithRetiredMolecules(retired []RetiredMolecule) Board {
	b.RetiredMolecules = retired
	return b
}

// IsMoleculeRetired reports whether root is retired.
func (b Board) IsMoleculeRetired(root string) bool {
	return root != "" && slices.ContainsFunc(b.RetiredMolecules, func(m RetiredMolecule) bool { return m.Root == root })
}

// RetiredMoleculesOf returns retirements for a bead in journal order.
func (b Board) RetiredMoleculesOf(beadID string) []RetiredMolecule {
	var out []RetiredMolecule
	if beadID != "" {
		for _, m := range b.RetiredMolecules {
			if m.Bead == beadID {
				out = append(out, m)
			}
		}
	}
	return out
}

// MoleculeDeclaredBy reports whether the scheduler's journal declares a
// molecule poured by runID — the second off-workflow sign ("Off-workflow
// detection reads the whole run", contracts off-workflow-park and
// scheduler-package-split). It answers through adherence.DeclaresMolecule's
// rule over the declaration history alone, so a molecule since forgotten
// still counts, and an empty runID is declared by nothing.
func (b Board) MoleculeDeclaredBy(runID string) bool {
	return slices.ContainsFunc(b.moleculeDeclarations, func(m MoleculeDeclaration) bool {
		return m.declares(runID) && !b.IsMoleculeRetired(m.Root)
	})
}

// MoleculeRootsDeclaredBy returns the distinct, non-empty roots of every
// molecule the scheduler's journal declares runID poured, in first-declaration
// order (a molecule since forgotten still counts, as in MoleculeDeclaredBy), or
// nil for an empty runID or none. It applies the same
// adherence.DeclaresMolecule rule, through MoleculeDeclaration.declares.
func (b Board) MoleculeRootsDeclaredBy(runID string) []string {
	var roots []string
	seen := map[string]struct{}{}
	for _, m := range b.moleculeDeclarations {
		if !m.declares(runID) || m.Root == "" || b.IsMoleculeRetired(m.Root) {
			continue
		}
		if _, dup := seen[m.Root]; dup {
			continue
		}
		seen[m.Root] = struct{}{}
		roots = append(roots, m.Root)
	}
	return roots
}

// PendingQuestion is one unanswered question and the run it belongs to.
//
// Go has no tuple, so the pair gets a name. RunID is the run's own RunState.RunID (or
// config.SchedulerRunID for the scheduler's own questions) rather than the key
// it happens to sit under in Runs.
type PendingQuestion struct {
	RunID    string
	Question Question
}

// FetchedAtFor reports when the fleet serving domain last fetched; "" if it
// never has.
func (b Board) FetchedAtFor(domain string) string {
	return b.Fetches[domain]
}

// HealthFor reports this domain's own failing-tick episode; healthy if it has
// none open.
//
// The default is the zero SchedulerHealth, which spells
// "no episode open", so a domain that has never failed needs no
// second flag beside it.
func (b Board) HealthFor(domain string) SchedulerHealth {
	return b.Healths[domain]
}

// AttemptsFor reports how many runs recorded against this bead have died — 0
// when it has none.
func (b Board) AttemptsFor(bead string) int {
	entry, ok := b.BeadAttempts[bead]
	if !ok {
		return 0
	}
	return entry.Count
}

// ArchivesFor reports where every failed run of this bead was archived to,
// oldest first.
//
// Empty and NON-NIL when the bead has no entry — and also when its entry has no
// archives — so a caller may range over the result without a nil check.
func (b Board) ArchivesFor(bead string) []string {
	if entry, ok := b.BeadAttempts[bead]; ok && entry.Archives != nil {
		return entry.Archives
	}
	return []string{}
}

// AllRuns returns every run, in ascending map-key (run id) order, as a non-nil slice.
func (b Board) AllRuns() []RunState {
	out := make([]RunState, 0, len(b.Runs))
	for _, id := range slices.Sorted(maps.Keys(b.Runs)) {
		out = append(out, b.Runs[id])
	}
	return out
}

// runsWhere returns the runs matching keep, in ascending map-key (run id) order, as a
// non-nil slice.
//
// Every list view below is one of these; the shared part is the
// iteration order, which is the property those views exist to preserve. The
// predicates themselves are RunState's own methods; nothing here re-derives
// one.
func (b Board) runsWhere(keep func(RunState) bool) []RunState {
	matched := make([]RunState, 0, len(b.Runs))
	for _, run := range b.AllRuns() {
		if keep(run) {
			matched = append(matched, run)
		}
	}
	return matched
}

// Active returns the runs that still occupy a pane slot (or are owed one, if
// lost).
func (b Board) Active() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() })
}

// SlotHolders returns the runs that count against the fleet's pane slots — Active minus the
// parked runs (RunState.HoldsSlot).
func (b Board) SlotHolders() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.HoldsSlot() })
}

// Reapable returns the runs that are finished and still holding a pane — the
// trigger to cull and archive.
func (b Board) Reapable() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Reapable() })
}

// Lost returns the live runs whose pane is gone.
func (b Board) Lost() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && r.Lost })
}

// ForDomain returns the runs the scheduler serving domain owns.
//
// SchedulerQuestions, IgnoredBeads, SchedulerHealth, Healths, BeadAttempts,
// Focuses, EpicCloseouts, Pauses, ResearchRequests, Fetches, MainSync and the molecule declaration
// history (MoleculeDeclaredBy) are carried through UNNARROWED on purpose: every
// one of them is folded out of the single shared `_scheduler` journal. A question must stay
// answerable from any tab, a molecule another fleet poured must stay
// unclaimable by this one, whether the supervising loop is ticking at all is
// not a fact about one fleet's runs, a bead that keeps killing its runs is not
// a fact about one fleet's runs either — the run that would have carried it has
// been archived — a focus is a decision about the whole session, aimed at every
// pane it can reach, the pauses are one table with a row per scope read by key
// (PausesFor), the pending research requests are one queue addressed to
// fleets by domain, and the fetch clocks are one table with a row per fleet,
// read by key (FetchedAtFor) rather than by narrowing. Healths is the same "one
// table, read by key" shape as Fetches: a domain's own episode (HealthFor) must
// answer the same way whichever fleet's board it is read off, or a fleet
// narrowed to a domain that is not failing would report the whole session
// healthy.
//
// SPELLED AS A ONE-FIELD REPLACE — a struct copy with Runs reassigned —
// so the default is CARRY and
// narrowing is the thing that has to be opted into. A field added later and
// forgotten here then rides through harmlessly instead of silently defaulting
// away, which for BeadAttempts is invisible rather than loud: a dropped tally
// reads as zero and every death is attempt 1 forever, so the circuit breaker
// never fires. DO NOT rewrite this as a field-by-field reconstruction.
//
// Copying the Board shares the other maps with the receiver (Go maps are
// references), so they must be treated as read-only. Runs is built fresh.
func (b Board) ForDomain(domain string) Board {
	narrowed := b
	runs := make(map[string]RunState)
	for id, run := range b.Runs {
		if run.OwnedBy(domain) {
			runs[id] = run
		}
	}
	narrowed.Runs = runs
	return narrowed
}

// PausesFor returns the pauses in effect for the fleet serving domain: every
// pause on every fleet (empty Domain) and the fleet's own (Domain equal to the
// normalized domain), in journal order; nil when admission is open. It is the
// only reader that decides whether a fleet is paused.
func (b Board) PausesFor(domain string) []Pause {
	key := normalizeDomain(domain)
	var pauses []Pause
	for _, pause := range b.Pauses {
		if pause.Domain == "" || pause.Domain == key {
			pauses = append(pauses, pause)
		}
	}
	return pauses
}

// PendingResearch reports whether a research request for bead is pending.
func (b Board) PendingResearch(bead string) bool {
	return slices.ContainsFunc(b.ResearchRequests, func(r ResearchRequest) bool { return r.Bead == bead })
}

// Unattributed returns the active runs no scheduler has claimed ownership of.
func (b Board) Unattributed() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && !r.Attributed() })
}

// Unfinished returns every run that has not been reaped, archived, or released.
//
// WIDER THAN Active ON PURPOSE: a run can be asked a question before it is ever
// spawned, and that question still needs an answer. A queued run is neither
// active nor finished, and PendingQuestions reads this view rather than Active
// for exactly that reason.
func (b Board) Unfinished() []RunState {
	return b.runsWhere(func(r RunState) bool { return !r.Finished() })
}

// PendingQuestions returns every unanswered question, run-scoped and
// scheduler-scoped alike.
//
// THE ORDER IS PART OF THE BEHAVIOUR, and it is: every unfinished run's pending questions first — in ascending
// map-key (run id) order, and within a run in the order the questions were asked —
// then the scheduler's own pending questions, under config.SchedulerRunID.
func (b Board) PendingQuestions() []PendingQuestion {
	pairs := make([]PendingQuestion, 0, len(b.SchedulerQuestions))
	for _, run := range b.Unfinished() {
		for _, question := range run.PendingQuestions() {
			pairs = append(pairs, PendingQuestion{RunID: run.RunID, Question: question})
		}
	}
	for _, question := range b.SchedulerQuestions {
		if question.Pending() {
			pairs = append(pairs, PendingQuestion{RunID: config.SchedulerRunID, Question: question})
		}
	}
	return pairs
}

// NeedsInput reports whether anything on the board is waiting for a human.
func (b Board) NeedsInput() bool { return len(b.PendingQuestions()) > 0 }

// BlockedRuns returns the live runs that cannot proceed — what the scheduler's
// agent must look at.
func (b Board) BlockedRuns() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && r.Blocked })
}

// Blocked reports whether any live run is blocked.
func (b Board) Blocked() bool { return len(b.BlockedRuns()) > 0 }

// ExhaustedRuns returns the live runs that gave up — the other thing the
// fleet's driver must act on.
func (b Board) ExhaustedRuns() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && r.Exhausted })
}

// Exhausted reports whether any live run gave up.
func (b Board) Exhausted() bool { return len(b.ExhaustedRuns()) > 0 }

// StalledRuns returns the live runs whose panes have stopped moving — nobody
// reported these.
func (b Board) StalledRuns() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && r.Stalled })
}

// Stalled reports whether any live run's pane has stopped moving.
func (b Board) Stalled() bool { return len(b.StalledRuns()) > 0 }

// HandoffStuckRuns returns the live runs whose forced usage-throttle handoff is stuck
// on a pane the scheduler never closes — a person must act.
func (b Board) HandoffStuckRuns() []RunState {
	return b.runsWhere(func(r RunState) bool { return r.Active() && r.HandoffStuck })
}
