package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// lostWatermark is only needed once an incremental batch is submitted while
// lost. A later lost fold keeps its run.lost cutoff, but uses this checkpoint
// to avoid turning a previously closed span into an incomplete version.
type lostWatermark struct {
	TraceID string `json:"trace_id"`
	Seq     int64  `json:"seq"`
}

// The sidecar travels with the run directory on archive. Keep it through
// finishSession in case recording run.revived fails; a new trace ignores it
// and replaces it if that session too exports spans while lost.
func (s *Scheduler) lostWatermarkPath(runID string) string {
	return filepath.Join(filepath.Dir(s.Store.JournalPath(runID)), "lost-span-watermark.json")
}

// readLostWatermark uses the in-memory fallback on I/O or decoding errors.
// A missing file (including runs from older versions) is not an error.
func readLostWatermark(path, runID string, sess telemetry.Session, records []events.Event, report *TickReport) int64 {
	body, err := readLedger(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	var mark lostWatermark
	if err == nil {
		err = json.Unmarshal(body, &mark)
	}
	if err == nil {
		tid, parseErr := trace.TraceIDFromHex(mark.TraceID)
		switch {
		case parseErr != nil:
			err = errors.New("invalid trace id")
		case tid != sess.TraceID:
			return 0
		case mark.Seq < sess.OpenedSeq || mark.Seq > records[len(records)-1].Seq:
			err = errors.New("sequence is outside the current session")
		default:
			return mark.Seq
		}
	}
	report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read lost span watermark: %v", runID, err))
	return 0
}

// Checkpoint before submitting a batch to the SDK: a process exit between
// the two can lose spans, but cannot leave a submitted closed span without a
// checkpoint. This is not a record of OTLP delivery. If the write fails, leave
// the batch and the in-memory watermark untouched so a later tick can retry.
func writeLostWatermark(path, runID string, em sessiontrace.Emission, report *TickReport) bool {
	body, err := json.Marshal(lostWatermark{TraceID: em.TraceID.String(), Seq: em.Watermark})
	if err == nil {
		err = writePrivateAtomic(path, body)
	}
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not checkpoint lost spans: %v", runID, err))
	}
	return err == nil
}
