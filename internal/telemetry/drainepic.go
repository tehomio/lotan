package telemetry

import (
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
)

// AttrDrainEpic is the id of the drain entry a run was admitted under: the
// drain epic, or the bead itself for a one-bead drain.
const AttrDrainEpic attribute.Key = "tevel.drain.epic"

// DrainEpicField is the run.claimed and run.revived data field carrying the drain entry id.
const DrainEpicField = "drain_epic"

// DrainEpicAttr builds a validated drain entry attribute.
func DrainEpicAttr(id string) (attribute.KeyValue, bool) {
	return TokenAttr(AttrDrainEpic, id)
}

// StampDrainEpic adds a validated drain entry id to journal data.
func StampDrainEpic(data map[string]any, id string) {
	if token, ok := SafeToken(id); data != nil && ok {
		data[DrainEpicField] = token
	}
}

// StampWorkerDrainEpic replaces the drain entry resource attribute in env,
// spelled under ActiveNamespace (an entry under either spelling is replaced).
func StampWorkerDrainEpic(env map[string]string, id string) {
	token, ok := SafeToken(id)
	if env == nil || !ok {
		return
	}
	const resourceAttrs = "OTEL_RESOURCE_ATTRIBUTES"
	var parts []string
	for _, entry := range strings.Split(env[resourceAttrs], ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, _, _ := strings.Cut(entry, "=")
		if k := strings.TrimSpace(key); k != string(AttrDrainEpic) && k != string(lotanSchema.Key(AttrDrainEpic)) {
			parts = append(parts, entry)
		}
	}
	parts = append(parts, string(NewSchema(ActiveNamespace()).Key(AttrDrainEpic))+"="+url.PathEscape(token))
	env[resourceAttrs] = strings.Join(parts, ",")
}

// DrainEpicFromData reads a validated drain entry id from journal data.
func DrainEpicFromData(data map[string]any) string {
	id, _ := data[DrainEpicField].(string)
	token, _ := SafeToken(id)
	return token
}
