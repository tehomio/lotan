// Token rows: the run's worker.usage (or, on backfill, its archived folded
// usage file) joined by spawn token to the spawn that ran it, split into own
// per-step rows and subagent rows, grouped by the token-row key; plus the
// subagent spawn count and the observed persona rows of the fingerprint.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"cmp"
	"slices"

	"github.com/tehomio/lotan/internal/events"
)

// workerUsageEvent is telemetry.WorkerUsageEvent, spelled here so this pure
// package does not import the telemetry exporter (as internal/adherence does).
const workerUsageEvent = "worker.usage"

// The usage file and worker.usage data keys the fold reads (contract
// worker-usage-fields).
const (
	usageStepsKey     = "steps"
	usageSubagentsKey = "subagents"
	usageCompleteKey  = "complete"
	usageCountKey     = "count"
	usageHarnessKey   = "harness"
	usageWorkflowKey  = "workflow"
	usageStepKey      = "step"
	// usageOtherStep is the step (and subagent persona) of the row a harness
	// folds its rows beyond the row bound into; it is never complete.
	usageOtherStep = "other"
)

// The run.spawned and run.revived identity keys: the pane-model keys of
// scheduler/panemodel.go journalInto, the provider of journalRouteInto and the
// tier of spawnpane.go journalTierInto; a manual run.spawned carries the same.
const (
	spawnPersonaKey  = "persona"
	spawnProviderKey = events.RunSpawnedProviderKey
	spawnModelKey    = "model"
	spawnEffortKey   = "effort"
	spawnTierKey     = events.RunSpawnedTierKey
)

// tokenFields are the five usage token keys in TokenRow field order. The
// total_* keys are never read: they would count own usage twice.
var tokenFields = [5]string{
	"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens",
}

// tokenVals holds the five token fields of a row; nil is not reported.
type tokenVals [5]*int64

// readTokens reads the five token fields of m. all reports that every field
// was a non-negative integer; none that no field key was present at all. A
// present field of another type or sign is left nil, as not reported.
func readTokens(m map[string]any) (vals tokenVals, all, none bool) {
	all, none = true, true
	for i, k := range tokenFields {
		raw, present := m[k]
		if present {
			none = false
		}
		if n, ok := nonNegative(raw); ok {
			vals[i] = &n
		} else {
			all = false
		}
	}
	return vals, all, none
}

// nonNegative reads a non-negative journal integer (events.IntValue).
func nonNegative(v any) (int64, bool) {
	n, ok := events.IntValue(v)
	return n, ok && n >= 0
}

// identity is the persona binding a token row is keyed by.
type identity struct{ persona, provider, model, effort, tier string }

// spawnIdentity reads the identity a run.spawned or run.revived carries; a
// missing or non-string key stays empty, never configuration.
func spawnIdentity(data map[string]any) identity {
	return identity{
		persona:  str(data, spawnPersonaKey),
		provider: str(data, spawnProviderKey),
		model:    str(data, spawnModelKey),
		effort:   str(data, spawnEffortKey),
		tier:     str(data, spawnTierKey),
	}
}

// personaRow is id as a fingerprint persona row.
func (id identity) personaRow() PersonaRow {
	return PersonaRow{Persona: id.persona, Provider: id.provider, Model: id.model, Effort: id.effort, Tier: id.tier}
}

// str is data[key] when it is a string, else "".
func str(data map[string]any, key string) string {
	s, _ := data[key].(string)
	return s
}

// tokenKey keys a token row.
type tokenKey struct {
	id             identity
	workflow, step string
	subagent       bool
}

// tokenAcc accumulates one token row.
type tokenAcc struct {
	vals     tokenVals
	complete bool
}

// tokenResult is what the token stage gives the record.
type tokenResult struct {
	rows           []TokenRow
	subagentSpawns *int64
	personas       []PersonaRow
	harness        *Harness
	gaps           []string
}

// tokenFold accumulates the token stage over its usage sources.
type tokenFold struct {
	workflow    string
	rows        map[tokenKey]*tokenAcc
	personas    []PersonaRow
	harness     *Harness
	subagents   int64
	countMissed bool
	gaps        []string
}

// foldTokens folds the usage of the run's spawns (run.spawned and run.revived
// in seq order) into token rows. workflow is the record's workflow, given to
// the own row of a legacy usage event without steps. folded is the archived
// worker-usage.folded.json, read only when the journal has no worker.usage.
func foldTokens(evs []events.Event, spawns []events.Event, workflow string, folded map[string]any) tokenResult {
	f := &tokenFold{workflow: workflow, rows: map[tokenKey]*tokenAcc{}}
	byToken := f.indexSpawns(spawns)
	covered, sources := f.addJournalUsage(evs, byToken)
	coversAll := false
	if sources == 0 && folded != nil {
		sources++
		coversAll = f.addFolded(folded, spawns)
	}
	if sources == 0 {
		f.gaps = addGap(f.gaps, GapTokens)
	}
	res := tokenResult{rows: f.tokenRows(), personas: f.personas, harness: f.harness, gaps: f.gaps}
	res.subagentSpawns, res.gaps = f.subagentSpawns(res.gaps, spawns, covered, sources > 0, coversAll)
	return res
}

// indexSpawns records each spawn's persona row and maps every spawn token to
// the identity of the first spawn carrying it.
func (f *tokenFold) indexSpawns(spawns []events.Event) map[string]identity {
	byToken := map[string]identity{}
	for _, s := range spawns {
		id := spawnIdentity(s.Data)
		f.personas = append(f.personas, id.personaRow())
		if tok := spawnToken(s); tok != "" {
			if _, seen := byToken[tok]; !seen {
				byToken[tok] = id
			}
		}
	}
	return byToken
}

// addJournalUsage folds every journal worker.usage event, returning the spawn
// tokens it covered and the number of usage sources read.
func (f *tokenFold) addJournalUsage(evs []events.Event, byToken map[string]identity) (map[string]bool, int) {
	covered := map[string]bool{}
	sources := 0
	for _, e := range evs {
		if e.Event != workerUsageEvent {
			continue
		}
		sources++
		tok := spawnToken(e)
		id, ok := byToken[tok]
		if tok == "" || !ok {
			f.gaps = addGap(f.gaps, GapTokensSpawn)
		} else {
			covered[tok] = true
		}
		f.add(e.Data, id)
	}
	return covered, sources
}

// addFolded folds the archived folded usage as the backfill source, run by
// the sole spawn when there is exactly one. It reports whether that usage
// covers every spawn.
func (f *tokenFold) addFolded(folded map[string]any, spawns []events.Event) bool {
	var id identity
	coversAll := false
	if len(spawns) == 1 {
		id, coversAll = spawnIdentity(spawns[0].Data), true
	} else {
		f.gaps = addGap(f.gaps, GapTokensSpawn)
		coversAll = len(spawns) == 0
	}
	f.add(folded, id)
	return coversAll
}

// subagentSpawns is the subagent_spawns count, or nil with its gap added to
// gaps when no usage was read, a count was missed, or a spawn's usage is
// uncovered.
func (f *tokenFold) subagentSpawns(gaps []string, spawns []events.Event, covered map[string]bool, read, coversAll bool) (*int64, []string) {
	uncovered := slices.ContainsFunc(spawns, func(s events.Event) bool { return !covered[spawnToken(s)] })
	if !read || f.countMissed || (uncovered && !coversAll) {
		return nil, addGap(gaps, GapCountSubagentSpawns)
	}
	n := f.subagents
	return &n, gaps
}

// add folds one usage object, run by the spawn identity id.
func (f *tokenFold) add(data map[string]any, id identity) {
	if f.harness == nil {
		f.harness = usageHarness(data)
	}
	if steps, ok := data[usageStepsKey].([]any); ok {
		for _, raw := range steps {
			entry, ok := raw.(map[string]any)
			if !ok {
				f.gaps = addGap(f.gaps, GapTokensSteps)
				continue
			}
			vals, all, _ := readTokens(entry)
			step := str(entry, usageStepKey)
			complete := entry[usageCompleteKey] == true && all && step != usageOtherStep
			f.put(tokenKey{id: id, workflow: str(entry, usageWorkflowKey), step: step}, vals, complete)
		}
	} else {
		vals, all, _ := readTokens(data)
		f.gaps = addGap(f.gaps, GapTokensSteps)
		f.put(tokenKey{id: id, workflow: f.workflow}, vals, all)
	}
	f.addSubagents(data[usageSubagentsKey])
}

// addSubagents folds the subagents list of a usage object, when present.
func (f *tokenFold) addSubagents(raw any) {
	if raw == nil {
		return
	}
	entries, ok := raw.([]any)
	if !ok {
		f.gaps = addGap(f.gaps, GapTokensSubagents)
		f.countMissed = true
		return
	}
	for _, r := range entries {
		entry, ok := r.(map[string]any)
		if !ok {
			f.gaps = addGap(f.gaps, GapTokensSubagents)
			f.countMissed = true
			continue
		}
		if n, ok := nonNegative(entry[usageCountKey]); ok {
			f.subagents += n
		} else {
			f.countMissed = true
		}
		vals, all, none := readTokens(entry)
		if none {
			f.gaps = addGap(f.gaps, GapTokensSubagents)
		}
		id := identity{
			persona:  str(entry, spawnPersonaKey),
			provider: str(entry, spawnProviderKey),
			model:    str(entry, spawnModelKey),
			effort:   str(entry, spawnEffortKey),
		}
		f.personas = append(f.personas, id.personaRow())
		step := str(entry, usageStepKey)
		complete := entry[usageCompleteKey] == true && all && step != usageOtherStep
		f.put(tokenKey{id: id, workflow: str(entry, usageWorkflowKey), step: step, subagent: true}, vals, complete)
	}
}

// put groups one usage row into its token row: fields sum, a field stays nil
// only when no member reported it, and the row is complete only when every
// member was.
func (f *tokenFold) put(k tokenKey, vals tokenVals, complete bool) {
	acc, ok := f.rows[k]
	if !ok {
		f.rows[k] = &tokenAcc{vals: vals, complete: complete}
		return
	}
	acc.complete = acc.complete && complete
	for i, v := range vals {
		switch {
		case v == nil:
		case acc.vals[i] == nil:
			n := *v
			acc.vals[i] = &n
		default:
			*acc.vals[i] += *v
		}
	}
}

// tokenRows renders the grouped rows sorted by key.
func (f *tokenFold) tokenRows() []TokenRow {
	rows := make([]TokenRow, 0, len(f.rows))
	for k, acc := range f.rows {
		rows = append(rows, TokenRow{
			Persona: k.id.persona, Provider: k.id.provider, Model: k.id.model, Effort: k.id.effort, Tier: k.id.tier,
			Workflow: k.workflow, Step: k.step, Subagent: k.subagent,
			Input: acc.vals[0], Output: acc.vals[1], CacheRead: acc.vals[2], CacheWrite: acc.vals[3], Reasoning: acc.vals[4],
			Complete: acc.complete,
		})
	}
	slices.SortFunc(rows, func(a, b TokenRow) int {
		return cmp.Or(
			cmp.Compare(a.Persona, b.Persona), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model),
			cmp.Compare(a.Effort, b.Effort), cmp.Compare(a.Tier, b.Tier), cmp.Compare(a.Workflow, b.Workflow),
			cmp.Compare(a.Step, b.Step), boolCompare(a.Subagent, b.Subagent),
		)
	})
	return rows
}

// boolCompare orders false before true.
func boolCompare(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// usageHarness reads a usage object's harness {name, version}, or nil when
// absent or not two strings.
func usageHarness(data map[string]any) *Harness {
	h, ok := data[usageHarnessKey].(map[string]any)
	if !ok {
		return nil
	}
	name, nameOK := h["name"].(string)
	version, versionOK := h["version"].(string)
	if !nameOK || !versionOK {
		return nil
	}
	return &Harness{Name: name, Version: version}
}
