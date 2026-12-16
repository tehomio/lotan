package journalotel_test

import (
	"strings"
	"testing"
)

func TestFreeFormBeadAndActorAreNotExported(t *testing.T) {
	rec := setup(t)
	p := jpath(t)
	const sentinel = "SENTINEL Free Form\x1b[31m secret"
	long := strings.Repeat("a", 129)
	for _, bead := range []string{sentinel, long} {
		app(t, p, sentinel, "note", map[string]any{"bead": bead})
	}
	app(t, p, "worker-1", "note", map[string]any{"bead": "tevel-ok.1"})
	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("records = %d", len(recs))
	}
	for _, r := range recs[:2] {
		m := attrMap(r)
		for _, k := range []string{"lotan.bead.id", "lotan.journal.actor"} {
			if v := m[k].AsString(); strings.Contains(v, "SENTINEL") || strings.Contains(v, long) {
				t.Fatalf("%s leaked a free-form value: %q", k, v)
			}
		}
		if got := m["lotan.bead.id"].AsString(); got != "tevel-x1" {
			t.Fatalf("bead.id = %q, want the run id", got)
		}
		if got := m["lotan.journal.actor"].AsString(); got != "unknown" {
			t.Fatalf("actor = %q, want placeholder", got)
		}
	}
	m := attrMap(recs[2])
	if m["lotan.bead.id"].AsString() != "tevel-ok.1" || m["lotan.journal.actor"].AsString() != "worker-1" {
		t.Fatalf("safe values not passed through: %q", allText(recs[2]))
	}
}
