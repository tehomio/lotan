package sessiontrace

import (
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

func sessionDrainEpic(records []events.Event) (attribute.KeyValue, bool) {
	if len(records) == 0 || (records[0].Event != events.RunClaimed && records[0].Event != events.RunRevived) {
		return attribute.KeyValue{}, false
	}
	return telemetry.DrainEpicAttr(telemetry.DrainEpicFromData(records[0].Data))
}
