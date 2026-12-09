package throttle

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

func fixedClock() func() time.Time { return func() time.Time { return t0 } }

// ledgerPath is the production ledger path for a state dir.
func ledgerPath(stateDir string) string { return config.Config{StateDir: stateDir}.UsageJournalPath() }

func TestLedgerMissingFileIsZeroState(t *testing.T) {
	l := NewLedger(ledgerPath(t.TempDir()), fixedClock())
	st, err := l.Load()
	if err != nil || !reflect.DeepEqual(st, State{}) {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestLedgerPathAndRunTag(t *testing.T) {
	dir := t.TempDir()
	p := ledgerPath(dir)
	if p != filepath.Join(dir, "usage", "journal.jsonl") {
		t.Fatalf("path %s", p)
	}
	l := NewLedger(p, fixedClock())
	if err := l.Append(Record{Event: EvLevel, Data: map[string]any{"level": "80%", "pct": 82.5, "force_cap": 4}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	raw, err := journal.Read(p)
	if err != nil || len(raw) != 1 {
		t.Fatalf("%v %v", raw, err)
	}
	if raw[0].Run != "_usage" || raw[0].Actor != events.ActorScheduler || raw[0].Event != EvLevel {
		t.Fatalf("%+v", raw[0])
	}
	// off-disk numbers (json.Number) fold correctly
	st, err := l.Load()
	if err != nil || st.Level != Level80 || st.Pct != 82.5 || !st.Hardening {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestLedgerHandoffSequence(t *testing.T) {
	l := NewLedger(ledgerPath(t.TempDir()), fixedClock())
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reqAt := t0.Add(-2 * time.Hour) // differs from the ledger clock (t0) so a lost "at" is visible
	must(l.Requested(HandoffRequest{RunID: "r1", BeadID: "b1", Domain: "dom", At: reqAt, Pct: 82, Level: "80%"}))
	must(l.Requested(HandoffRequest{RunID: "r2", BeadID: "b2", Domain: "dom", At: t0, Pct: 82, Level: "80%"}))
	st, _ := l.Load()
	if len(st.Pending) != 2 || st.Pending[0].Domain != "dom" || !st.Pending[0].RequestedAt.Equal(reqAt) {
		t.Fatalf("pending %+v", st.Pending)
	}
	must(l.Forced("r1", "b1", t0, true, "pane closed"))
	must(l.Dropped("r2", "b2", "run gone"))
	st, _ = l.Load()
	if len(st.Pending) != 0 || !reflect.DeepEqual(st.ResumeFirst, []string{"b1"}) {
		t.Fatalf("%+v", st)
	}
	must(l.Resumed("b1", "r9"))
	st, _ = l.Load()
	if len(st.ResumeFirst) != 0 {
		t.Fatalf("%+v", st)
	}
	// a non-resumable forced handoff must not enter ResumeFirst
	must(l.Requested(HandoffRequest{RunID: "r3", BeadID: "b3", Domain: "dom", At: t0, Pct: 82, Level: "80%"}))
	must(l.Forced("r3", "b3", t0, false, "no resume"))
	st, _ = l.Load()
	if len(st.Pending) != 0 || len(st.ResumeFirst) != 0 {
		t.Fatalf("non-resumable forced: %+v", st)
	}
	must(l.Append(Record{Event: EvLevel, Data: map[string]any{"level": "80%", "force_cap": 4}}))
	must(l.Hardened(4))
	st, _ = l.Load()
	if st.Hardening || st.Level != Level80 {
		t.Fatalf("%+v", st)
	}
}
