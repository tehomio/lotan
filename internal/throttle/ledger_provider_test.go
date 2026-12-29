package throttle

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/journal"
)

func newScoped(t *testing.T) (*Ledger, *Ledger, *Ledger) {
	t.Helper()
	u := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return time.Unix(1700000000, 0) })
	return u, u.For("anthropic", "anthropic"), u.For("openai-codex", "anthropic")
}

func lvl(level string, pct float64) Record {
	return Record{Event: EvLevel, Data: map[string]any{"level": level, "pct": pct, "reason": "sampled"}}
}

func TestScopedViewsKeepIndependentLevels(t *testing.T) {
	_, a, c := newScoped(t)
	if err := c.Append(lvl("90%", 91)); err != nil {
		t.Fatal(err)
	}
	if err := a.Append(lvl("full", 10)); err != nil {
		t.Fatal(err)
	}
	sa, _ := a.Load()
	sc, _ := c.Load()
	if sa.Level != LevelFull || sc.Level == LevelFull {
		t.Fatalf("anthropic=%v codex=%v", sa.Level, sc.Level)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Throttle ledger records may name their provider
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Hardening and the forced handoff act per provider
func TestLegacyRecordFoldsIntoPrimaryOnly(t *testing.T) {
	u, a, c := newScoped(t)
	if err := u.Append(lvl("90%", 91)); err != nil {
		t.Fatal(err)
	}
	sa, _ := a.Load()
	sc, _ := c.Load()
	if sa.Level == LevelFull || sc.Level != LevelFull {
		t.Fatalf("anthropic=%v codex=%v", sa.Level, sc.Level)
	}
}

func TestHandoffIsFleetWide(t *testing.T) {
	u, a, c := newScoped(t)
	if err := u.Requested(HandoffRequest{RunID: "r1", BeadID: "b", At: time.Unix(1, 0), Provider: "openai-codex"}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []*Ledger{a, c} {
		st, _ := v.Load()
		if len(st.Pending) != 1 || st.Pending[0].Provider != "openai-codex" {
			t.Fatalf("pending %+v", st.Pending)
		}
	}
	if err := u.Forced("r1", "b", time.Unix(2, 0), false, ""); err != nil {
		t.Fatal(err)
	}
	for _, v := range []*Ledger{a, c} {
		if st, _ := v.Load(); len(st.Pending) != 0 {
			t.Fatalf("pending %+v", st.Pending)
		}
	}
}

func TestUnscopedLoadEqualsFold(t *testing.T) {
	u, a, c := newScoped(t)
	_ = a.Append(lvl("full", 1))
	_ = c.Append(lvl("80%", 82))
	_ = u.Append(lvl("75%", 76))
	recs, _ := journal.Read(u.path)
	got, _ := u.Load()
	if !reflect.DeepEqual(got, Fold(recs)) {
		t.Fatal("unscoped Load differs from Fold")
	}
}

func TestScopedAppendDoesNotMutateCaller(t *testing.T) {
	_, a, _ := newScoped(t)
	d := map[string]any{"level": "full"}
	if err := a.Append(Record{Event: EvLevel, Data: d}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d["provider"]; ok || len(d) != 1 {
		t.Fatalf("mutated %v", d)
	}
}
