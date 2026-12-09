// The exported fold: one run's journal events plus the caller inputs the
// journal does not carry, to one run record.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"cmp"
	"slices"

	"github.com/tehomio/lotan/internal/events"
)

// The archived summary.json keys a backfill fold reads: the run id (run, or
// run_id as archive.WriteSummary writes it) and an outcome.
const (
	summaryRunKey     = "run"
	summaryRunIDKey   = "run_id"
	summaryOutcomeKey = "outcome"
)

// spawnBeadKey is the manual journal's run.spawned goal-bead key (contract
// manual-run-archive); empty for a run without a goal bead.
const spawnBeadKey = "bead"

// ReviewSource is the review-finding counts and review rounds of a review
// source the journal does not carry: a Research run's disposition rounds.
// Counts is keyed like ReviewFindingKeys; only research: keys are kept.
type ReviewSource struct {
	Counts map[string]int64
	Rounds int64
}

// Inputs are the caller-supplied values Fold reads beside the journal. The
// fingerprint components and the run's clock are never inputs: Fold reads
// them from the journal, so the scheduler at run end, a backfill and a manual
// import fold the same journal to the same record.
type Inputs struct {
	// Phases maps position tokens to phases, with the formula file path and
	// sha256 that declared each. The zero value leaves every step phase
	// unknown with the gap steps.phase.
	Phases PhaseMap
	// Origin is OriginScheduler or OriginManual; any other value folds as
	// OriginScheduler. A manual run has no claim, no scheduler-only counts
	// (respawns, stalls, lost and revives are null with gaps) and no files
	// (fingerprint.files is a gap).
	Origin string
	// Derived marks a backfill: the record is folded after the fact, and a
	// step's phase is kept only when the run's spawn-time asset_hashes show
	// the formula file the phase map was loaded from; otherwise it is
	// unknown with the gap steps.phase.unverified.
	Derived bool
	// Controlled is copied to the record; only a replay harness sets it.
	Controlled bool
	// Review is the review source of a Research run (nil: not observed, so
	// review_findings and review_rounds are null with gaps). A Build run's
	// review comes from its journal and ignores Review.
	Review *ReviewSource
	// Summary is the archived summary.json object (backfill only; nil when
	// absent). Fold reads its run id when no event names the run and its
	// outcome when the top-level invocation has no closed-set end outcome.
	Summary map[string]any
	// FoldedUsage is the archived worker-usage.folded.json object (backfill
	// only; nil when absent), read like worker.usage data when the journal
	// holds no worker.usage. Numbers must be decoded as json.Number, as the
	// journal reader decodes them.
	FoldedUsage map[string]any
}

// Fold folds one run's journal events into its record. It is pure and
// deterministic: it reads no file, network, clock, tracker or scheduler
// state, the same events and inputs give a byte-identical Marshal, and the
// caller's slice is not reordered. Events are taken in seq order. Malformed
// event data never panics: a value of an unexpected type is skipped and its
// field is a gap. Every field it cannot derive is null (or absent from a
// list) and named in the record's sorted, unique gaps, notably:
//
//   - outcome: the top-level invocation's end-report outcome, else the
//     Summary outcome, else abandoned with the gap outcome;
//   - tokens: per-step own rows and subagent rows joined to their spawn by
//     token (tokens.spawn when a usage has no matching spawn, tokens.steps
//     and tokens.subagents for legacy usage, tokens when there is none);
//   - counts.subagent_spawns when a spawn reported no usage, and
//     counts.review_rounds when the workflow's review source was not
//     observed;
//   - quality.* and pr.merge_sha when the run's pr_state polls do not carry
//     the signal;
//   - fingerprint.shachar_version, fingerprint.files, fingerprint.harness
//     when the run's spawns and usage do not carry them,
//     fingerprint.files.drift when a later spawn differs from the first, and
//     fingerprint.files.skills on every record.
//
// The record passes Record.Validate.
func Fold(evs []events.Event, in Inputs) Record {
	sorted := slices.Clone(evs)
	slices.SortStableFunc(sorted, func(a, b events.Event) int { return cmp.Compare(a.Seq, b.Seq) })
	origin := OriginScheduler
	if in.Origin == OriginManual {
		origin = OriginManual
	}

	r := Record{
		SchemaVersion: SchemaVersion,
		Run:           runID(sorted, in.Summary),
		Origin:        origin,
		Derived:       in.Derived,
		Controlled:    in.Controlled,
	}
	var gaps []string
	gap := func(g ...string) {
		for _, p := range g {
			if p != "" {
				gaps = addGap(gaps, p)
			}
		}
	}

	workflows, top, invGaps := invocations(sorted, origin)
	gap(invGaps...)
	counts, countGaps := countEvents(sorted, origin)
	gap(countGaps...)
	workflow, workflowGap := deriveWorkflow(sorted, top)
	gap(workflowGap)
	lane, laneGap := deriveLane(sorted, workflow, top)
	gap(laneGap)
	r.Workflow, r.Lane, r.MoleculeRoot, r.Workflows = workflow, lane, top, workflows
	r.GoalBead = goalBead(sorted, origin, r.Run)

	spawns := spawnEvents(sorted)
	tin := timelineInput{Phases: in.Phases, Origin: origin, Derived: in.Derived}
	if in.Derived {
		tin.Asset = assetLookup(spawns)
	}
	tl := timeline(sorted, tin)
	gap(tl.Gaps...)
	r.StartedAt, r.EndedAt, r.WallSeconds = tl.StartedAt, tl.EndedAt, tl.WallSeconds
	r.Time, r.TimeDetail, r.Steps, r.Phases = tl.Time, tl.TimeDetail, tl.Steps, tl.Phases

	tok := foldTokens(sorted, spawns, workflow, in.FoldedUsage)
	gap(tok.gaps...)
	r.Tokens = tok.rows
	counts.SubagentSpawns = tok.subagentSpawns

	topOutcome := topEndOutcome(workflows, top)
	q := foldQuality(sorted, workflow, topOutcome, in.Review)
	gap(q.gaps...)
	r.Quality, r.PR = q.quality, q.pr
	counts.ReviewRounds = q.reviewRounds
	r.Counts = counts

	fp, fpGaps := fingerprint(spawns, origin, tok.harness, tok.personas)
	gap(fpGaps...)
	r.Fingerprint = fp

	var outcomeGap string
	r.Outcome, outcomeGap = outcomeOf(topOutcome, in.Summary)
	gap(outcomeGap)

	slices.Sort(gaps)
	r.Gaps = slices.Compact(gaps)
	return r
}

// runID is the run the events name, else the Summary's run id, else "".
func runID(evs []events.Event, summary map[string]any) string {
	for _, e := range evs {
		if e.Run != "" {
			return e.Run
		}
	}
	if id := str(summary, summaryRunKey); id != "" {
		return id
	}
	return str(summary, summaryRunIDKey)
}

// goalBead is a scheduler run's id (the goal bead it claimed), or the bead a
// manual run's first run.spawned names, "" when it names none.
func goalBead(evs []events.Event, origin, run string) string {
	if origin != OriginManual {
		return run
	}
	for _, e := range evs {
		if e.Event == events.RunSpawned {
			return str(e.Data, spawnBeadKey)
		}
	}
	return ""
}

// topEndOutcome is the end-report outcome of the top-level invocation, or "".
func topEndOutcome(workflows []WorkflowRow, top string) string {
	if top == "" {
		return ""
	}
	for _, w := range workflows {
		if w.Molecule == top {
			return w.Outcome
		}
	}
	return ""
}

// outcomeOf resolves the record outcome: the top-level end outcome when it is
// in the closed set, else the Summary outcome when it is, else abandoned with
// the gap outcome.
func outcomeOf(topOutcome string, summary map[string]any) (string, string) {
	if slices.Contains(Outcomes, topOutcome) {
		return topOutcome, ""
	}
	if o := str(summary, summaryOutcomeKey); slices.Contains(Outcomes, o) {
		return o, ""
	}
	return OutcomeAbandoned, GapOutcome
}
