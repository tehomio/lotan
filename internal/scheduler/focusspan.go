package scheduler

import (
	"context"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
)

// EmitFocusClosed emits every focus span and focus duration point closed by the
// scheduler-journal record seq; a bare focus.cleared closes every drain in one
// record, so one call may emit several. Call it ONLY from the process that just
// appended that record, immediately after a successful append: FocusState
// remembers every closure, so asking for an older seq would re-emit exported
// spans. Returns whether anything was emitted. Never fatal.
func EmitFocusClosed(p *telemetry.Providers, st *store.Store, seq int64, now time.Time) bool {
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		return false
	}
	ems := sessiontrace.FoldFocus(records, now).ClosedAt(seq)
	for _, em := range ems {
		sessiontrace.Emit(context.Background(), p, em)
	}
	return len(ems) > 0
}
