package telemetry

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"

	"go.opentelemetry.io/otel/attribute"

	"github.com/tehomio/lotan/internal/events"
)

var journalDataAllowlist = map[string]bool{
	"trace_id": true, "prev_trace_id": true, "prev_span_id": true,
	"spawn": true, "pid": true, "exit_code": true, "signal": true,
	"state": true, "ci": true, "number": true, "is_draft": true,
	"phase": true, "bead": true, "domain": true, "pane": true, "round": true,
	events.RunSpawnedProviderKey: true, events.RunSpawnedCrossFamilyKey: true,
	events.RunSpawnedTierKey: true, events.RunSpawnedAgyFallbackKey: true,
	events.WorkerHarnessKey: true, events.WorkerExecutableKey: true, events.WorkerVersionKey: true,
	events.WorkerReviewFamilyKey: true,
}

var journalDataPositionPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`)

const journalDataMaxString = 128

// journalDataOtherKey is the size attribute for every non-allowlisted key that
// SafeToken rejects. SafeToken never accepts a leading underscore, so no real
// key can collide with it.
const journalDataOtherKey = JournalDataPrefix + "_other.bytes"

// JournalDataAttrs is the only path by which journal data is mirrored
// verbatim into log records and span events. Allowlisted scalar keys (and a
// well-formed "at" position) are exported as JournalDataPrefix+key; every
// other value is exported as size only, under JournalDataPrefix+key+".bytes".
// A non-allowlisted key only names its attribute when SafeToken accepts it;
// the sizes of all rejected keys are summed into one trailing
// JournalDataPrefix+"_other.bytes" attribute, so the attribute name stays
// bounded. Keys are visited in sorted order; an empty or nil map yields nil.
func JournalDataAttrs(data map[string]any) []attribute.KeyValue {
	if len(data) == 0 {
		return nil
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]attribute.KeyValue, 0, len(keys))
	var otherSize int64
	other := false
	for _, k := range keys {
		v := data[k]
		if kv, ok := journalDataVerbatim(k, v); ok {
			out = append(out, kv)
			continue
		}
		size := journalDataSize(v)
		if _, ok := SafeToken(k); !ok {
			other = true
			otherSize += size
			continue
		}
		out = append(out, attribute.Int64(JournalDataPrefix+k+".bytes", size))
	}
	if other {
		out = append(out, attribute.Int64(journalDataOtherKey, otherSize))
	}
	return out
}

func journalDataSize(v any) int64 {
	if b, err := json.Marshal(v); err == nil {
		return int64(len(b))
	}
	return int64(len(fmt.Sprint(v)))
}

func journalDataVerbatim(key string, v any) (attribute.KeyValue, bool) {
	name := attribute.Key(JournalDataPrefix + key)
	if key == "at" {
		if s, ok := v.(string); ok && len(s) <= journalDataMaxString &&
			journalDataPositionPattern.MatchString(s) {
			return name.String(s), true
		}
		return attribute.KeyValue{}, false
	}
	if !journalDataAllowlist[key] {
		return attribute.KeyValue{}, false
	}
	switch x := v.(type) {
	case bool:
		return name.Bool(x), true
	case string:
		if len(x) <= journalDataMaxString {
			return name.String(x), true
		}
	default:
		if kv, ok := journalDataNumber(name, v); ok {
			return kv, true
		}
	}
	return attribute.KeyValue{}, false
}

func journalDataNumber(name attribute.Key, v any) (attribute.KeyValue, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return name.Int64(n), true
		}
		if f, err := x.Float64(); err == nil {
			return name.Float64(f), true
		}
	case int:
		return name.Int64(int64(x)), true
	case int8:
		return name.Int64(int64(x)), true
	case int16:
		return name.Int64(int64(x)), true
	case int32:
		return name.Int64(int64(x)), true
	case int64:
		return name.Int64(x), true
	case uint8:
		return name.Int64(int64(x)), true
	case uint16:
		return name.Int64(int64(x)), true
	case uint32:
		return name.Int64(int64(x)), true
	case uint64:
		if x <= math.MaxInt64 {
			return name.Int64(int64(x)), true
		}
		return name.Float64(float64(x)), true
	case float32:
		return name.Float64(float64(x)), true
	case float64:
		return name.Float64(x), true
	}
	return attribute.KeyValue{}, false
}

// RunSummaryMaxSteps bounds the per-step attributes of an exported
// run.summary: one lotan.journal.data.step_durations.<step> attribute per
// step, in sorted order, at most this many.
const RunSummaryMaxSteps = 32

// runSummaryScalars are the run.summary data keys exported verbatim.
var runSummaryScalars = []string{
	"formula", "outcome", "lane", "packages", "wall_clock_seconds", "stalls", "lost", "respawns",
}

// RunSummaryAttrs is JournalDataAttrs for a run.summary record: the scalar
// fields are exported verbatim and step_durations (a map of step -> seconds)
// is flattened to one JournalDataPrefix+"step_durations."+step attribute per
// step whose name SafeToken accepts, at most RunSummaryMaxSteps of them.
// Anything else in data falls through to JournalDataAttrs.
func RunSummaryAttrs(data map[string]any) []attribute.KeyValue {
	rest := make(map[string]any, len(data))
	for k, v := range data {
		rest[k] = v
	}
	var out []attribute.KeyValue
	for _, k := range runSummaryScalars {
		v, ok := rest[k]
		if !ok {
			continue
		}
		delete(rest, k)
		name := attribute.Key(JournalDataPrefix + k)
		if s, isStr := v.(string); isStr {
			if len(s) <= journalDataMaxString {
				out = append(out, name.String(s))
			}
			continue
		}
		if kv, ok := journalDataNumber(name, v); ok {
			out = append(out, kv)
		}
	}
	if steps, ok := rest["step_durations"]; ok {
		delete(rest, "step_durations")
		out = append(out, flattenStepDurations(steps)...)
	}
	return append(out, JournalDataAttrs(rest)...)
}

func flattenStepDurations(v any) []attribute.KeyValue {
	var steps map[string]any
	switch m := v.(type) {
	case map[string]any:
		steps = m
	case map[string]float64:
		steps = make(map[string]any, len(m))
		for k, x := range m {
			steps[k] = x
		}
	default:
		return nil
	}
	names := make([]string, 0, len(steps))
	for k := range steps {
		if _, ok := SafeToken(k); ok {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	if len(names) > RunSummaryMaxSteps {
		names = names[:RunSummaryMaxSteps]
	}
	var out []attribute.KeyValue
	for _, k := range names {
		if kv, ok := journalDataNumber(attribute.Key(JournalDataPrefix+"step_durations."+k), steps[k]); ok {
			out = append(out, kv)
		}
	}
	return out
}
