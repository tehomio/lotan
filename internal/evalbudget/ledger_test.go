package evalbudget_test

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/evalbudget"
)

const epic = "e-1"

// fakeEpic returns a Fake with epic e-1 carrying a $10 budget and children
// b-1 and b-2.
func fakeEpic(t *testing.T) *beads.Fake {
	t.Helper()
	f := beads.NewFake()
	f.Records[epic] = beads.Bead(epic, "Epic", beads.WithField("issue_type", "epic"))
	for _, id := range []string{"b-1", "b-2"} {
		f.Records[id] = beads.Bead(id, "Child", beads.WithField("parent", epic))
	}
	if err := evalbudget.SetBudget(f, epic, 10); err != nil {
		t.Fatal(err)
	}
	return f
}

func status(t *testing.T, f *beads.Fake) evalbudget.ScopeStatus {
	t.Helper()
	st, err := evalbudget.Status(f, epic)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestTwoBeadsHoldAndSettleUnderOneEpic(t *testing.T) {
	f := fakeEpic(t)
	for bead, usd := range map[string]float64{"b-1": 2, "b-2": 3} {
		hold, err := evalbudget.Hold(f, epic, bead, "suite-"+bead, usd+1)
		if err != nil {
			t.Fatal(err)
		}
		if err := evalbudget.Settle(f, epic, hold, bead, "suite-"+bead, usd); err != nil {
			t.Fatal(err)
		}
	}
	st := status(t, f)
	if !st.HasBudget || st.BudgetUSD != 10 || !near(st.SpentUSD, 5) || st.HeldUSD != 0 || !near(st.RemainingUSD, 5) {
		t.Errorf("status = %+v, want budget 10 spent 5 held 0 remaining 5", st)
	}
}

func TestUnsettledHoldCountsAsHeldUntilSettled(t *testing.T) {
	f := fakeEpic(t)
	hold, err := evalbudget.Hold(f, epic, "b-1", "s", 4)
	if err != nil {
		t.Fatal(err)
	}
	if st := status(t, f); !near(st.HeldUSD, 4) || !near(st.RemainingUSD, 6) || st.SpentUSD != 0 {
		t.Errorf("crashed run: %+v, want held 4 remaining 6", st)
	}
	if err := evalbudget.Settle(f, epic, hold, "b-1", "s", 1.5); err != nil {
		t.Fatal(err)
	}
	if st := status(t, f); st.HeldUSD != 0 || !near(st.SpentUSD, 1.5) || !near(st.RemainingUSD, 8.5) {
		t.Errorf("after settle: %+v, want held 0 spent 1.5 remaining 8.5", st)
	}
}

func TestApproveRaisesRemaining(t *testing.T) {
	f := fakeEpic(t)
	if err := evalbudget.Approve(f, epic, "b-1", "s", 7, "q-1"); err != nil {
		t.Fatal(err)
	}
	st := status(t, f)
	if !near(st.ApprovedUSD, 7) || !near(st.RemainingUSD, 17) {
		t.Errorf("status = %+v, want approved 7 remaining 17", st)
	}
	last := st.Entries[len(st.Entries)-1]
	if last.Kind != evalbudget.KindApprove || last.QuestionID != "q-1" || last.Author == "" {
		t.Errorf("last entry = %+v, want approve with question id and the comment author", last)
	}
}

func TestStatusIgnoresNonLedgerComments(t *testing.T) {
	f := fakeEpic(t)
	before := len(status(t, f).Entries)
	for _, text := range []string{
		"please keep eval spend low",
		evalbudget.Prefix + "{not json",
		evalbudget.Prefix + `{"kind":"settle","id":"x","usd":-5}`,
		evalbudget.Prefix + `{"kind":"settle","usd":5}`,
		evalbudget.Prefix + `{"kind":"bogus","id":"x","usd":5}`,
		"lotan.skill.eval.spend/v2 " + `{"kind":"settle","id":"x","usd":5}`,
		"lotan.other/v1 " + `{"kind":"settle","id":"x","usd":5}`,
	} {
		if err := f.Comment(epic, text); err != nil {
			t.Fatal(err)
		}
	}
	st := status(t, f)
	if len(st.Entries) != before || st.SpentUSD != 0 || !near(st.RemainingUSD, 10) {
		t.Errorf("status = %+v, want the ignored comments to change nothing", st)
	}
}

func TestResolveScopes(t *testing.T) {
	f := beads.NewFake()
	typed := func(id, typ, parent string) {
		f.Records[id] = beads.Bead(id, id, beads.WithField("issue_type", typ), beads.WithField("parent", parent))
	}
	typed("e", "epic", "")
	typed("sub", "epic", "e")
	typed("c", "task", "e")
	typed("mid", "feature", "e")
	typed("g", "task", "mid")
	typed("lone", "task", "")
	typed("x", "task", "y")
	typed("y", "task", "x")
	typed("e1", "epic", "e2")
	typed("e2", "epic", "e1")
	typed("e-dangling", "epic", "missing-parent")
	typed("c-dangling", "task", "e-dangling")
	typed("orphan", "task", "missing-parent")
	f.ShowErrors = map[string]error{"missing-parent": errors.New("not found")}
	for _, tc := range []struct {
		bead string
		want []string
	}{
		{"c", []string{"e"}},
		{"g", []string{"e"}},
		{"lone", nil},
		{"x", nil},
		{"e", []string{"e"}},
		{"sub", []string{"sub", "e"}},
		{"e1", []string{"e1", "e2"}},
		{"c-dangling", []string{"e-dangling"}},
	} {
		got, err := evalbudget.ResolveScopes(f, tc.bead)
		if err != nil {
			t.Fatalf("%s: %v", tc.bead, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ResolveScopes(%s) = %v, want %v", tc.bead, got, tc.want)
		}
	}
	if _, err := evalbudget.ResolveScopes(f, "orphan"); err == nil {
		t.Errorf("ResolveScopes(orphan) err = nil, want error for unreadable parent before any epic")
	}
}

func TestBudgetValidationAndEncodings(t *testing.T) {
	f := beads.NewFake()
	f.Records[epic] = beads.Bead(epic, "Epic")
	for _, bad := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if err := evalbudget.SetBudget(f, epic, bad); err == nil {
			t.Errorf("SetBudget(%v) = nil, want an error", bad)
		}
	}
	if st := status(t, f); st.HasBudget || len(f.Comments[epic]) != 0 {
		t.Errorf("a refused budget left state: %+v %v", st, f.Comments[epic])
	}
	if err := evalbudget.SetBudget(f, epic, 40); err != nil {
		t.Fatal(err)
	}
	if st := status(t, f); !st.HasBudget || st.BudgetUSD != 40 || st.Entries[0].Kind != evalbudget.KindSetBudget {
		t.Errorf("status = %+v, want budget 40 and a set-budget entry", st)
	}
	for meta, want := range map[string]float64{`{"eval_budget_usd":12.5}`: 12.5, `{"eval_budget_usd":"7"}`: 7, `{"eval_budget_usd":0}`: 0} {
		f.Records[epic] = beads.Bead(epic, "Epic", beads.WithMetadata(json.RawMessage(meta)))
		if st := status(t, f); !st.HasBudget || st.BudgetUSD != want {
			t.Errorf("metadata %s: status = %+v, want budget %v", meta, st, want)
		}
	}
	for _, absent := range []string{`{"eval_budget_usd":null}`, `{"eval_budget_usd":""}`, `{"eval_budget_usd":"  "}`} {
		f.Records[epic] = beads.Bead(epic, "Epic", beads.WithMetadata(json.RawMessage(absent)))
		if st := status(t, f); st.HasBudget {
			t.Errorf("metadata %s: HasBudget = true, want false", absent)
		}
	}
	for _, bad := range []string{
		`{"eval_budget_usd":"-3"}`,
		`{"eval_budget_usd":-3}`,
		`{"eval_budget_usd":"NaN"}`,
		`{"eval_budget_usd":"Inf"}`,
		`{"eval_budget_usd":"not-a-number"}`,
		`{"eval_budget_usd":true}`,
		`{"eval_budget_usd":{}}`,
		`{"eval_budget_usd":1e400}`,
	} {
		f.Records[epic] = beads.Bead(epic, "Epic", beads.WithMetadata(json.RawMessage(bad)))
		if _, err := evalbudget.Status(f, epic); err == nil {
			t.Errorf("metadata %s: Status err = nil, want an error", bad)
		}
	}
}
