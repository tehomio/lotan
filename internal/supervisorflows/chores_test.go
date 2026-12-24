package supervisorflows

import (
	"context"
	"testing"
	"time"
)

func TestChoresFlowWakesOncePerOverdueChore(t *testing.T) {
	beads := &FakeChoreBeads{Chores: map[string][]ChoreBead{"/repos/app": {
		{ID: "app-1", Title: "Reboot greenboi", DueAt: testNow.Add(-time.Hour).Format(time.RFC3339)},
		{ID: "app-2", Title: "Renew the domain", DueAt: testNow.Add(48 * time.Hour).Format(time.RFC3339)},
		{ID: "app-3", Title: "No due date"},
		{ID: "app-4", Title: "Bad due date", DueAt: "soon"},
	}}}
	f := &ChoresFlow{Beads: beads}
	reg, err := NewRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	counters := &FakeCounters{}
	env := Env{Now: testNow, RepoRoot: "/repos/app", Counters: counters}

	wakes, err := reg.Run(context.Background(), ChoresFlowName, env)
	if err != nil || len(wakes) != 1 {
		t.Fatalf("first tick = %+v, %v, want one wake", wakes, err)
	}
	w := wakes[0]
	if w.Kind != WakeChoreOverdue || w.Target != "app-1" || w.Repo != "/repos/app" {
		t.Fatalf("wake = %+v, want chore-overdue for app-1", w)
	}
	if sev, _, _ := Classify(w.Flow, w.Kind, w.Severity, w.Facts); sev != Sev2 {
		t.Errorf("severity = %s, want sev2 (digest)", sev)
	}
	if got := Cause(w.Flow, w.Kind, w.Repo, w.Target, w.Facts); got != "bead:app-1" {
		t.Errorf("cause = %q, want bead:app-1", got)
	}

	// The next ticks, on a registry that forgot its dedup state (a restart,
	// and again a second flow instance), add nothing: the counter is spent.
	for i := 0; i < 3; i++ {
		fresh, err := NewRegistry(&ChoresFlow{Beads: beads})
		if err != nil {
			t.Fatal(err)
		}
		env.Now = env.Now.Add(time.Hour)
		if wakes, err := fresh.Run(context.Background(), ChoresFlowName, env); err != nil || len(wakes) != 0 {
			t.Fatalf("tick %d after the wake = %+v, %v, want none", i+2, wakes, err)
		}
	}
	if counters.Get("chore-overdue:/repos/app:app-1") != 1 {
		t.Errorf("counters = %v, want chore-overdue:/repos/app:app-1 = 1", counters.M)
	}

	// The not-yet-due chore wakes once it falls due.
	env.Now = testNow.Add(72 * time.Hour)
	wakes, err = reg.Run(context.Background(), ChoresFlowName, env)
	if err != nil || len(wakes) != 1 || wakes[0].Target != "app-2" {
		t.Fatalf("after app-2 fell due = %+v, %v, want one wake for app-2", wakes, err)
	}
}

func TestChoresFlowDateOnlyDueIsEndOfDay(t *testing.T) {
	today := testNow.UTC().Format(time.DateOnly)
	yesterday := testNow.UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	f := &ChoresFlow{Beads: &FakeChoreBeads{Chores: map[string][]ChoreBead{"/r": {
		{ID: "r-1", DueAt: today}, {ID: "r-2", DueAt: yesterday},
	}}}}
	wakes, err := f.Tick(context.Background(), Env{Now: testNow, RepoRoot: "/r"})
	if err != nil || len(wakes) != 1 || wakes[0].Target != "r-2" {
		t.Fatalf("Tick() = %+v, %v, want only r-2 (due today is not yet overdue)", wakes, err)
	}
}
