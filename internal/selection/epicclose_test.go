package selection

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

// epicBead is an open epic under parent ("" for none).
func epicBead(id, parent string, opts ...beadOpt) beads.Record {
	return bead(id, append([]beadOpt{withIssueType("epic"), withParent(parent)}, opts...)...)
}

// taskBead is an open task under parent.
func taskBead(id, parent string, opts ...beadOpt) beads.Record {
	return bead(id, append([]beadOpt{withIssueType("task"), withParent(parent)}, opts...)...)
}

// assertPlan compares every field of got against want, treating nil and
// empty slices alike.
func assertPlan(t *testing.T, got, want EpicClosePlan) {
	t.Helper()
	if !sameIDs(got.Close, want.Close) {
		t.Errorf("Close = %v, want %v", got.Close, want.Close)
	}
	if !sameIDs(got.Held, want.Held) {
		t.Errorf("Held = %v, want %v", got.Held, want.Held)
	}
	if len(got.Holds) != len(want.Holds) || (len(want.Holds) > 0 && !reflect.DeepEqual(got.Holds, want.Holds)) {
		t.Errorf("Holds = %v, want %v", got.Holds, want.Holds)
	}
	if got.RootFinished != want.RootFinished {
		t.Errorf("RootFinished = %v, want %v", got.RootFinished, want.RootFinished)
	}
}

func sameIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Finished epics are classified bottom-up
// @spec-ref: openspec/specs/lotan/admission/spec.md#A molecule epic is never closed
// @spec-ref: openspec/specs/lotan/admission/spec.md#An epic labelled no-auto is never closed by the scheduler
func TestFinishedEpicsClassifier(t *testing.T) {
	cases := []struct {
		name       string
		root       string
		unfinished []beads.Record
		records    map[string]beads.Record
		want       EpicClosePlan
	}{
		{
			name:       "a childless root epic is finished",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", "")},
			want:       EpicClosePlan{Close: []string{"R"}, RootFinished: true},
		},
		{
			name:       "b an open task keeps root unfinished",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), taskBead("T", "R")},
			want:       EpicClosePlan{},
		},
		{
			name:       "c a childless sub-epic closes while root cannot",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S", "R"), taskBead("T", "R")},
			want:       EpicClosePlan{Close: []string{"S"}},
		},
		{
			name:       "d nested epics close bottom-up",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S1", "R"), epicBead("S2", "S1")},
			want:       EpicClosePlan{Close: []string{"S2", "S1", "R"}, RootFinished: true},
		},
		{
			name:       "e siblings close in listing order",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S1", "R"), epicBead("S2", "R")},
			want:       EpicClosePlan{Close: []string{"S1", "S2", "R"}, RootFinished: true},
		},
		{
			name:       "f a no-auto sub-epic holds itself and root",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S", "R", withLabels("auto", "no-auto"))},
			want: EpicClosePlan{
				Held:  []string{"S", "R"},
				Holds: []Hold{{Epic: "S", Cause: "labelled no-auto"}},
			},
		},
		{
			name: "g a no-auto sub-epic beside a finished one",
			root: "R",
			unfinished: []beads.Record{
				epicBead("R", ""), epicBead("S", "R", withLabels("no-auto")), epicBead("S2", "R"),
			},
			want: EpicClosePlan{
				Close: []string{"S2"},
				Held:  []string{"S", "R"},
				Holds: []Hold{{Epic: "S", Cause: "labelled no-auto"}},
			},
		},
		{
			name: "h a no-auto sub-epic beside open work leaves root merely unfinished",
			root: "R",
			unfinished: []beads.Record{
				epicBead("R", ""), epicBead("S", "R", withLabels("no-auto")), taskBead("T", "R"),
			},
			want: EpicClosePlan{
				Held:  []string{"S"},
				Holds: []Hold{{Epic: "S", Cause: "labelled no-auto"}},
			},
		},
		{
			name:       "i no-auto as a dimension:value label is recognised",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S", "R", withLabels("consent:no-auto"))},
			want: EpicClosePlan{
				Held:  []string{"S", "R"},
				Holds: []Hold{{Epic: "S", Cause: "labelled no-auto"}},
			},
		},
		{
			name:       "j a no-auto root that is otherwise finished is held",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", "", withLabels("no-auto"))},
			want: EpicClosePlan{
				Held:  []string{"R"},
				Holds: []Hold{{Epic: "R", Cause: "labelled no-auto"}},
			},
		},
		{
			name:       "k a closed record in the listing is ignored",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), taskBead("T", "R", withStatus("Closed "))},
			want:       EpicClosePlan{Close: []string{"R"}, RootFinished: true},
		},
		{
			name:       "l a finished epic beneath a task still closes",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), taskBead("T", "R"), epicBead("E", "T")},
			want:       EpicClosePlan{Close: []string{"E"}},
		},
		{
			name:       "m a molecule-shaped id keeps root open and is never closed",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("tevel-mol-abc", "R")},
			want:       EpicClosePlan{},
		},
		{
			name:       "m a molecule issue type keeps root open and is never closed",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), bead("M", withIssueType("molecule"), withParent("R"))},
			want:       EpicClosePlan{},
		},
		{
			name: "n a parent cycle terminates and closes nothing",
			root: "R",
			unfinished: []beads.Record{
				epicBead("R", ""), epicBead("A", "R"), epicBead("B", "A"), epicBead("A", "B"),
			},
			want: EpicClosePlan{},
		},
		{
			name:       "o a root found nowhere yields the zero plan",
			root:       "R",
			unfinished: []beads.Record{epicBead("S", "R")},
			want:       EpicClosePlan{},
		},
		{
			name:       "o a root that is a task yields the zero plan",
			root:       "R",
			unfinished: []beads.Record{taskBead("R", ""), epicBead("S", "R")},
			want:       EpicClosePlan{},
		},
		{
			name:       "p a root found only in records is classified normally",
			root:       "R",
			unfinished: []beads.Record{epicBead("S", "R")},
			records:    map[string]beads.Record{"R": epicBead("R", "")},
			want:       EpicClosePlan{Close: []string{"S", "R"}, RootFinished: true},
		},
		{
			name:       "r a needs-human sub-epic is held",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", ""), epicBead("S", "R", withLabels("needs-human"))},
			want: EpicClosePlan{
				Held:  []string{"S", "R"},
				Holds: []Hold{{Epic: "S", Cause: "labelled needs-human"}},
			},
		},
		{
			name: "r a needs-human epic with open work stays unfinished",
			root: "R",
			unfinished: []beads.Record{
				epicBead("R", ""), epicBead("S", "R", withLabels("needs-human")), taskBead("T", "S"),
			},
			want: EpicClosePlan{},
		},
		{
			name:       "null labels are tolerated",
			root:       "R",
			unfinished: []beads.Record{epicBead("R", "", withNullLabels())},
			want:       EpicClosePlan{Close: []string{"R"}, RootFinished: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPlan(t, FinishedEpics(tc.root, tc.unfinished, tc.records, nil), tc.want)
		})
	}
}

// TestFinishedEpicsIsPure is case q: the inputs are unchanged after the call.
func TestFinishedEpicsIsPure(t *testing.T) {
	unfinished := []beads.Record{
		epicBead("R", ""), epicBead("S", "R", withLabels("no-auto")),
		taskBead("T", "R", withStatus("closed")), epicBead("E", "R"),
	}
	records := map[string]beads.Record{"R": epicBead("R", ""), "X": taskBead("X", "")}
	wantUnfinished := deepCopyRecords(unfinished)
	wantRecords := map[string]beads.Record{}
	for id, rec := range records {
		wantRecords[id] = deepCopyRecords([]beads.Record{rec})[0]
	}

	FinishedEpics("R", unfinished, records, func(beads.Record) (string, bool) { return "x", true })

	if !reflect.DeepEqual(unfinished, wantUnfinished) {
		t.Errorf("unfinished mutated: %v", unfinished)
	}
	if !reflect.DeepEqual(records, wantRecords) {
		t.Errorf("records mutated: %v", records)
	}
}

func deepCopyRecords(in []beads.Record) []beads.Record {
	out := make([]beads.Record, len(in))
	for i, rec := range in {
		cp := rec
		if rec.Labels != nil {
			cp.Labels = append([]string{}, rec.Labels...)
		}
		if rec.Priority != nil {
			p := *rec.Priority
			cp.Priority = &p
		}
		out[i] = cp
	}
	return out
}

// holdIDs is a HoldFunc holding exactly the ids it is given, with cause.
func holdIDs(cause string, ids ...string) HoldFunc {
	held := set(ids...)
	return func(rec beads.Record) (string, bool) {
		_, ok := held[rec.ID]
		return cause, ok
	}
}

// TestFinishedEpicsHoldHoldsSubEpic is case s.
func TestFinishedEpicsHoldHoldsSubEpic(t *testing.T) {
	unfinished := []beads.Record{epicBead("R", ""), epicBead("C", "R")}
	got := FinishedEpics("R", unfinished, nil, holdIDs("x", "C"))
	assertPlan(t, got, EpicClosePlan{
		Held:  []string{"C", "R"},
		Holds: []Hold{{Epic: "C", Cause: "x"}},
	})
}

// TestFinishedEpicsHoldCalledOnlyForWouldBeFinished is case t (and w: an epic
// with an open task child is never passed to hold and is unfinished).
func TestFinishedEpicsHoldCalledOnlyForWouldBeFinished(t *testing.T) {
	unfinished := []beads.Record{
		epicBead("R", ""),
		epicBead("U", "R"), taskBead("UT", "U"),
		taskBead("T", "R"),
		epicBead("tevel-mol-abc", "R"),
		epicBead("NH", "R", withLabels("needs-human")),
		epicBead("NA", "R", withLabels("no-auto")),
		epicBead("F", "R"),
	}
	var called []string
	hold := func(rec beads.Record) (string, bool) {
		called = append(called, rec.ID)
		return "", false
	}
	got := FinishedEpics("R", unfinished, nil, hold)
	if !sameIDs(called, []string{"F"}) {
		t.Errorf("hold called with %v, want [F]", called)
	}
	assertPlan(t, got, EpicClosePlan{
		Close: []string{"F"},
		Held:  []string{"NH", "NA"},
		Holds: []Hold{
			{Epic: "NH", Cause: "labelled needs-human"},
			{Epic: "NA", Cause: "labelled no-auto"},
		},
	})
}

// TestFinishedEpicsHoldHoldsRoot is case u.
func TestFinishedEpicsHoldHoldsRoot(t *testing.T) {
	got := FinishedEpics("R", []beads.Record{epicBead("R", "")}, nil, holdIDs("guarded", "R"))
	assertPlan(t, got, EpicClosePlan{
		Held:  []string{"R"},
		Holds: []Hold{{Epic: "R", Cause: "guarded"}},
	})
}

// TestFinishedEpicsHoldsInListingOrder is case v.
func TestFinishedEpicsHoldsInListingOrder(t *testing.T) {
	unfinished := []beads.Record{
		epicBead("R", ""), epicBead("N", "R", withLabels("no-auto")), epicBead("C", "R"),
	}
	got := FinishedEpics("R", unfinished, nil, holdIDs("cause", "C"))
	assertPlan(t, got, EpicClosePlan{
		Held: []string{"N", "C", "R"},
		Holds: []Hold{
			{Epic: "N", Cause: "labelled no-auto"},
			{Epic: "C", Cause: "cause"},
		},
	})
}

// TestFinishedEpicsHoldNeverSeesUnfinishedEpic is case w.
func TestFinishedEpicsHoldNeverSeesUnfinishedEpic(t *testing.T) {
	unfinished := []beads.Record{epicBead("R", ""), epicBead("E", "R"), taskBead("T", "E")}
	calls := 0
	hold := func(beads.Record) (string, bool) {
		calls++
		return "x", true
	}
	got := FinishedEpics("R", unfinished, nil, hold)
	if calls != 0 {
		t.Errorf("hold called %d times, want 0", calls)
	}
	assertPlan(t, got, EpicClosePlan{})
}

func TestPreMergeFinishedEpics(t *testing.T) {
	cases := []struct {
		name         string
		unfinished   []beads.Record
		wantPreMerge EpicClosePlan
		wantFinished EpicClosePlan
	}{
		{
			name: "post-merge and transitive dependent allow root integration while FinishedEpics stays open",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.pm", "R", withLabels("post-merge")),
				withListDeps(taskBead("R.dep", "R", withNullLabels()), "R.pm"),
			},
			wantPreMerge: EpicClosePlan{Close: []string{"R"}, RootFinished: true},
			wantFinished: EpicClosePlan{},
		},
		{
			name: "open pre-merge task keeps root unfinished in both plans",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.pre", "R", withNullLabels()),
				taskBead("R.pm", "R", withLabels("post-merge")),
			},
			wantPreMerge: EpicClosePlan{},
			wantFinished: EpicClosePlan{},
		},
		{
			name: "unlabelled sub-epic with only post-merge descendants does not block root integration",
			unfinished: []beads.Record{
				epicBead("R", ""),
				epicBead("S", "R"),
				taskBead("S.pm", "S", withLabels("phase:post-merge")),
				withShowDeps(taskBead("S.dep", "S", withNullLabels()), "S.pm"),
			},
			wantPreMerge: EpicClosePlan{Close: []string{"S", "R"}, RootFinished: true},
			wantFinished: EpicClosePlan{},
		},
		{
			name: "unlabelled sub-epic with mixed pre-merge and post-merge children keeps root unfinished",
			unfinished: []beads.Record{
				epicBead("R", ""),
				epicBead("S", "R"),
				taskBead("S.pre", "S", withNullLabels()),
				taskBead("S.pm", "S", withLabels("post-merge")),
			},
			wantPreMerge: EpicClosePlan{},
			wantFinished: EpicClosePlan{},
		},
		{
			name: "post-merge sub-epic descendants do not block root integration",
			unfinished: []beads.Record{
				epicBead("R", ""),
				epicBead("S", "R", withLabels("post-merge")),
				taskBead("S.child", "S", withNullLabels()),
			},
			wantPreMerge: EpicClosePlan{Close: []string{"S", "R"}, RootFinished: true},
			wantFinished: EpicClosePlan{},
		},
		{
			name: "no-auto on root still holds pre-merge integration",
			unfinished: []beads.Record{
				epicBead("R", "", withLabels("no-auto")),
				taskBead("R.pm", "R", withLabels("post-merge")),
			},
			wantPreMerge: EpicClosePlan{
				Held:  []string{"R"},
				Holds: []Hold{{Epic: "R", Cause: "labelled no-auto"}},
			},
			wantFinished: EpicClosePlan{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPlan(t, PreMergeFinishedEpics("R", tc.unfinished, nil, nil), tc.wantPreMerge)
			assertPlan(t, FinishedEpics("R", tc.unfinished, nil, nil), tc.wantFinished)
		})
	}
}

func TestPostMergeFinishedEpicsChoreOnlyRemainderClosesRoot(t *testing.T) {
	cases := []struct {
		name       string
		unfinished []beads.Record
		want       EpicClosePlan
	}{
		{
			name: "chore-only remainder lets the root close while FinishedEpics keeps it open",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.chore", "R", withLabels("post-merge-chore")),
				withListDeps(taskBead("R.dep", "R", withNullLabels()), "R.chore"),
			},
			want: EpicClosePlan{Close: []string{"R"}, RootFinished: true},
		},
		{
			name: "blocking post-merge deploy still holds the root in stage post-merge",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.deploy", "R", withLabels("post-merge")),
				taskBead("R.chore", "R", withLabels("post-merge-chore")),
			},
			want: EpicClosePlan{},
		},
		{
			name: "bead labelled both post-merge and post-merge-chore is blocking",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.both", "R", withLabels("post-merge", "post-merge-chore")),
			},
			want: EpicClosePlan{},
		},
		{
			name: "unlabelled pre-merge work still holds the root",
			unfinished: []beads.Record{
				epicBead("R", ""),
				taskBead("R.pre", "R", withNullLabels()),
				taskBead("R.chore", "R", withLabels("phase:post-merge-chore")),
			},
			want: EpicClosePlan{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPlan(t, PostMergeFinishedEpics("R", tc.unfinished, nil, nil), tc.want)
			if plain := FinishedEpics("R", tc.unfinished, nil, nil); plain.RootFinished {
				t.Errorf("FinishedEpics = %+v, want root unfinished while chores/post-merge remain", plain)
			}
		})
	}
}
