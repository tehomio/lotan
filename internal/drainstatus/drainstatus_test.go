package drainstatus

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// tracker builds a beads.Fake: drain beads are registered with Records, tree
// members with ChildrenByParent, and every status other than open with Statuses
// (the Fake reads status from there, not from the record).
type tracker struct{ f *beads.Fake }

func newTracker() *tracker {
	f := beads.NewFake()
	f.ShowErrors = map[string]error{}
	return &tracker{f: f}
}

func (tr *tracker) root(id, title string, opts ...beads.BeadOption) {
	tr.f.Records[id] = beads.Bead(id, title, append([]beads.BeadOption{beads.WithField("issue_type", "epic")}, opts...)...)
	tr.setStatus(id, tr.f.Records[id].Status)
}

func (tr *tracker) child(parent, id string, opts ...beads.BeadOption) {
	rec := beads.Bead(id, "title "+id, opts...)
	tr.f.ChildrenByParent[parent] = append(tr.f.ChildrenByParent[parent], rec)
	tr.setStatus(id, rec.Status)
}

func (tr *tracker) outside(id, status string, priority int, opts ...beads.BeadOption) {
	rec := beads.Bead(id, "outside "+id, append([]beads.BeadOption{beads.WithStatus(status), beads.WithPriority(priority)}, opts...)...)
	tr.f.Records[id] = rec
	tr.setStatus(id, status)
}

func (tr *tracker) setStatus(id, status string) {
	if status != beads.StatusOpen {
		tr.f.Statuses[id] = status
	}
}

func epic(id string, ceiling *int) drains.Entry {
	return drains.Entry{ID: id, Kind: drains.KindEpic, MaxPriority: ceiling}
}

func ptr(n int) *int { return &n }

func ids(s ...string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func epicIsEpic() beads.BeadOption { return beads.WithField("issue_type", "epic") }

// want fills the never-null slices of a hand-written Entry.
func want(e Entry) Entry {
	e.Blocked = ids(e.Blocked...)
	e.NeedsHuman = ids(e.NeedsHuman...)
	e.NoAuto = ids(e.NoAuto...)
	e.PulledIn = ids(e.PulledIn...)
	if e.Outside == nil {
		e.Outside = []Blocker{}
	}
	return e
}

func TestMeasureEntries(t *testing.T) {
	needsHuman := beads.WithLabels([]string{"auto", "needs-human"})
	noAuto := beads.WithLabels([]string{"no-auto"})
	tests := []struct {
		name  string
		setup func(*tracker)
		entry drains.Entry
		want  Entry
	}{
		{
			name: "epic without ceiling",
			setup: func(tr *tracker) {
				tr.root("E", "The epic", beads.WithPriority(1))
				tr.child("E", "a", beads.WithPriority(1))
				tr.child("E", "b", beads.WithPriority(2), beads.WithStatus("closed"))
				tr.child("E", "c", beads.WithPriority(3), beads.WithStatus("blocked"))
				tr.child("E", "d", beads.WithPriority(0), beads.WithStatus("in_progress"), needsHuman)
				tr.child("E", "f", beads.WithPriority(4), beads.WithBlockedBy("a"))
				tr.child("E", "g", beads.WithPriority(4), beads.WithBlockedBy("b"))
			},
			entry: epic("E", nil),
			want: want(Entry{
				ID: "E", Kind: "epic", Title: "The epic", Status: "open", Priority: 1,
				Total: 6, Closed: 1, Workable: 2,
				Blocked: ids("c"), NeedsHuman: ids("d"),
			}),
		},
		{
			name: "epic with a ceiling and a pulled-in blocker",
			setup: func(tr *tracker) {
				tr.root("E", "The epic", beads.WithPriority(0))
				tr.child("E", "x", beads.WithPriority(1), beads.WithBlockedBy("y"))
				tr.child("E", "y", beads.WithPriority(3))
				tr.child("E", "z", beads.WithPriority(2))
				tr.child("E", "k", beads.WithPriority(3), beads.WithStatus("closed"))
				tr.child("E", "w", beads.WithPriority(1), beads.WithBlockedBy("k"))
				// A sub-epic's own priority is ignored by the ceiling.
				tr.child("E", "S", epicIsEpic(), beads.WithPriority(4))
				tr.child("S", "s1", beads.WithPriority(1))
				tr.child("S", "s2", beads.WithPriority(2))
			},
			entry: epic("E", ptr(1)),
			want: want(Entry{
				ID: "E", Kind: "epic", Title: "The epic", Status: "open", Priority: 0, MaxPriority: ptr(1),
				Total: 3, Closed: 0, Workable: 2, PulledIn: ids("y"),
			}),
		},
		{
			name: "an outside blocker",
			setup: func(tr *tracker) {
				tr.root("E", "The epic")
				tr.child("E", "a", beads.WithBlockedBy("ext-open", "ext-done"))
				tr.child("E", "b", beads.WithBlockedBy("ext-done"))
				tr.child("E", "c", beads.WithBlockedBy("ext-open"), beads.WithStatus("closed"))
				tr.outside("ext-open", "in_progress", 2)
				tr.outside("ext-done", "closed", 0)
			},
			entry: epic("E", nil),
			want: want(Entry{
				ID: "E", Kind: "epic", Title: "The epic", Status: "open", Priority: 1,
				Total: 3, Closed: 1, Workable: 1,
				Outside: []Blocker{{ID: "ext-open", Status: "in_progress", Priority: 2}},
			}),
		},
		{
			name: "nested sub-epics are descended into",
			setup: func(tr *tracker) {
				tr.root("E", "The epic")
				tr.child("E", "S", epicIsEpic(), noAuto)
				tr.child("S", "S2", epicIsEpic(), noAuto, beads.WithStatus("closed"))
				tr.child("S", "S3", epicIsEpic(), noAuto)
				tr.child("S3", "deep", beads.WithBlockedBy("top"))
				tr.child("E", "top")
				tr.child("S2", "gone", beads.WithStatus("closed"))
			},
			entry: epic("E", nil),
			want: want(Entry{
				ID: "E", Kind: "epic", Title: "The epic", Status: "open", Priority: 1,
				Total: 3, Closed: 1, Workable: 1, NoAuto: ids("S", "S3"),
			}),
		},
		{
			name: "no-auto and needs-human beads",
			setup: func(tr *tracker) {
				tr.root("E", "The epic")
				tr.child("E", "b2", noAuto)
				tr.child("E", "b1", beads.WithLabels([]string{"no-auto", "needs-human"}))
				tr.child("E", "done", beads.WithLabels([]string{"no-auto", "needs-human"}), beads.WithStatus("closed"))
				tr.child("E", "h", needsHuman, beads.WithStatus("blocked"))
			},
			entry: epic("E", nil),
			want: want(Entry{
				ID: "E", Kind: "epic", Title: "The epic", Status: "open", Priority: 1,
				Total: 4, Closed: 1, Workable: 2,
				Blocked: ids("h"), NeedsHuman: ids("b1", "h"), NoAuto: ids("b1", "b2"),
			}),
		},
		{
			name: "an epic with nothing under it is done",
			setup: func(tr *tracker) {
				tr.root("E", "Empty")
			},
			entry: epic("E", nil),
			want:  want(Entry{ID: "E", Kind: "epic", Title: "Empty", Status: "open", Priority: 1, Done: true}),
		},
		{
			name: "a one-bead drain, open and unblocked",
			setup: func(tr *tracker) {
				tr.f.Records["B"] = beads.Bead("B", "Lone bead", beads.WithPriority(2), noAuto)
			},
			entry: drains.Entry{ID: "B", Kind: drains.KindBead, MaxPriority: ptr(0), Note: "go"},
			want: want(Entry{
				ID: "B", Kind: "bead", Title: "Lone bead", Status: "open", Priority: 2, Note: "go",
				Total: 1, Workable: 1,
			}),
		},
		{
			// Naming a one-bead drain waives no-auto, and only an epic drain wedges.
			name: "a one-bead drain, blocked, waives no-auto and never wedges",
			setup: func(tr *tracker) {
				tr.f.Records["B"] = beads.Bead("B", "Blocked bead", beads.WithStatus("blocked"), beads.WithLabels([]string{"needs-human", "no-auto"}))
				tr.f.Statuses["B"] = "blocked"
			},
			entry: drains.Entry{ID: "B", Kind: drains.KindBead},
			want: want(Entry{
				ID: "B", Kind: "bead", Title: "Blocked bead", Status: "blocked", Priority: 1,
				Total: 1, Blocked: ids("B"), NeedsHuman: ids("B"),
			}),
		},
		{
			name: "a one-bead drain, open behind a blocker",
			setup: func(tr *tracker) {
				tr.f.Records["B"] = beads.Bead("B", "Lone bead", needsHuman, beads.WithBlockedBy("ext"))
				tr.outside("ext", "open", 3)
			},
			entry: drains.Entry{ID: "B", Kind: drains.KindBead},
			want: want(Entry{
				ID: "B", Kind: "bead", Title: "Lone bead", Status: "open", Priority: 1,
				Total: 1, NeedsHuman: ids("B"),
				Outside: []Blocker{{ID: "ext", Status: "open", Priority: 3}},
			}),
		},
		{
			name: "a one-bead drain, closed",
			setup: func(tr *tracker) {
				tr.f.Records["B"] = beads.Bead("B", "Lone bead", beads.WithStatus("closed"), needsHuman)
				tr.f.Statuses["B"] = "closed"
			},
			entry: drains.Entry{ID: "B", Kind: drains.KindBead},
			want: want(Entry{
				ID: "B", Kind: "bead", Title: "Lone bead", Status: "closed", Priority: 1,
				Total: 1, Closed: 1, Done: true,
			}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newTracker()
			tt.setup(tr)
			report, err := Measure([]drains.Entry{tt.entry}, "drains", tr.f)
			if err != nil {
				t.Fatalf("Measure: %v", err)
			}
			if len(report.Entries) != 1 {
				t.Fatalf("entries = %d, want 1", len(report.Entries))
			}
			tt.want.Rank = 1
			if tt.want.Total == tt.want.Closed {
				tt.want.Done = true
			}
			if got := report.Entries[0]; !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("entry\n got: %+v\nwant: %+v", got, tt.want)
			}
			if report.Schema != "lotan.drain.status/v1" || report.Mode != "drains" {
				t.Fatalf("report header = %q %q", report.Schema, report.Mode)
			}
		})
	}
}

func TestMeasureRanksByFreshPriorityKeepingListOrder(t *testing.T) {
	tr := newTracker()
	tr.root("A", "first", beads.WithPriority(2))
	tr.root("B", "second", beads.WithPriority(1))
	tr.root("C", "third", beads.WithPriority(2))
	tr.root("D", "fourth", beads.WithPriority(1))
	tr.f.Records["E"] = beads.Bead("E", "fifth", beads.WithPriority(0))
	entries := []drains.Entry{epic("A", nil), epic("B", nil), epic("C", nil), epic("D", nil), {ID: "E", Kind: drains.KindBead}}
	report, err := Measure(entries, "drains", tr.f)
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	var order []string
	for i, e := range report.Entries {
		order = append(order, e.ID)
		if e.Rank != i+1 {
			t.Errorf("%s rank = %d, want %d", e.ID, e.Rank, i+1)
		}
	}
	if want := []string{"E", "B", "D", "A", "C"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestMeasureNoEntries(t *testing.T) {
	report, err := Measure(nil, "legacy", beads.NewFake())
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	if report.Entries == nil || len(report.Entries) != 0 {
		t.Fatalf("entries = %#v, want empty non-nil", report.Entries)
	}
}

// failingTree is a tracker whose subtree read fails for the drain "bad" while
// every Show works.
type failingTree struct{ *beads.Fake }

func (f failingTree) FocusTree(roots []string) ([]beads.Record, error) {
	if slices.Contains(roots, "bad") {
		return nil, errs.Beadsf("tree down")
	}
	return f.Fake.FocusTree(roots)
}

func TestMeasureTrackerErrorsNameTheEntryAndReturnNoReport(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name   string
		client func() beads.Client
	}{
		{"drain bead unreadable", func() beads.Client {
			tr := newTracker()
			tr.root("good", "Fine")
			tr.root("bad", "Bad")
			tr.f.ShowErrors["bad"] = boom
			return tr.f
		}},
		{"subtree unreadable", func() beads.Client {
			tr := newTracker()
			tr.root("good", "Fine")
			tr.root("bad", "Bad")
			return failingTree{tr.f}
		}},
		{"outside blocker unreadable", func() beads.Client {
			tr := newTracker()
			tr.root("good", "Fine")
			tr.root("bad", "Bad")
			tr.child("bad", "x", beads.WithBlockedBy("ext"))
			tr.f.ShowErrors["ext"] = boom
			return tr.f
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := Measure([]drains.Entry{epic("good", nil), epic("bad", nil)}, "drains", tt.client())
			if err == nil {
				t.Fatal("Measure succeeded, want an error")
			}
			if !errors.Is(err, errs.ErrScheduler) {
				t.Errorf("error %v is not a scheduler error", err)
			}
			if !strings.Contains(err.Error(), "bad") {
				t.Errorf("error %q does not name the entry", err)
			}
			if report.Entries != nil || report.Schema != "" {
				t.Errorf("partial report %+v", report)
			}
		})
	}
}

// bdCalls counts the recorded bd calls of one subcommand.
func bdCalls(runner *process.RecordingRunner, sub string) int {
	n := 0
	for _, call := range runner.Calls {
		if len(call) > 1 && call[1] == sub {
			n++
		}
	}
	return n
}

// A real CLI over a fake bd: however many epic drains there are, and however
// deep their trees, the report costs the same two `bd list` calls (the
// tracker's parent edges, then the records of every tree), and every nested
// bead is still measured.
func TestMeasureListsTheTrackerAFixedNumberOfTimesWhateverTheDrains(t *testing.T) {
	for _, n := range []int{1, 3, 12} {
		runner := &process.RecordingRunner{}
		listing := []string{`{"id":"stray","status":"closed","issue_type":"task","priority":2}`}
		edges := []string{"stray.1 stray"}
		var entries []drains.Entry
		for i := range n {
			root := fmt.Sprintf("d%d", i)
			show := fmt.Sprintf(`{"id":%q,"title":"Drain","status":"open","issue_type":"epic","priority":1}`, root)
			runner.Register([]string{"bd", "show", "--json", "--", root}, show, 0)
			listing = append(listing, show,
				fmt.Sprintf(`{"id":"%s.1","status":"closed","issue_type":"epic","priority":2}`, root),
				fmt.Sprintf(`{"id":"%s.1.1","status":"open","issue_type":"epic","priority":2}`, root),
				fmt.Sprintf(`{"id":"%s.1.1.1","status":"open","issue_type":"task","priority":2}`, root),
				fmt.Sprintf(`{"id":"%s.2","status":"closed","issue_type":"task","priority":2}`, root))
			edges = append(edges,
				fmt.Sprintf("%s.1 %s", root, root), fmt.Sprintf("%s.1.1 %s.1", root, root),
				fmt.Sprintf("%s.1.1.1 %s.1.1", root, root), fmt.Sprintf("%s.2 %s", root, root))
			entries = append(entries, epic(root, nil))
		}
		runner.Register([]string{"bd", "list", "--json"}, "["+strings.Join(listing, ",")+"]", 0)
		runner.Register([]string{"bd", "list", "--limit", "0", "--all", "--format"}, strings.Join(edges, "\n\n"), 0)

		report, err := Measure(entries, "drains", beads.NewCLI(runner, ""))
		if err != nil {
			t.Fatalf("%d drains: Measure: %v", n, err)
		}
		if got := bdCalls(runner, "list"); got != 2 {
			t.Errorf("%d drains: %d bd list calls, want 2", n, got)
		}
		if len(report.Entries) != n {
			t.Fatalf("%d drains: %d entries measured", n, len(report.Entries))
		}
		for _, e := range report.Entries {
			if e.Total != 2 || e.Closed != 1 || e.Workable != 1 {
				t.Errorf("%d drains: %s = %d/%d closed, %d workable; want 1/2, 1", n, e.ID, e.Closed, e.Total, e.Workable)
			}
		}
	}
}

// A tracker that is down fails the first read with an error that says so, and
// nothing after it is attempted.
func TestMeasureTrackerDownFailsFirstReadSayingSo(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: []string{"bd"},
		Result: process.CommandResult{Argv: []string{"bd"}, ReturnCode: 1,
			Stderr: "Error: failed to open database: Dolt server unreachable at db:3306: dial tcp: connect: connection refused"},
	})
	report, err := Measure([]drains.Entry{epic("a", nil), epic("b", nil)}, "drains", beads.NewCLI(runner, ""))
	if err == nil || report.Entries != nil {
		t.Fatalf("Measure = %+v, %v; want no report and an error", report, err)
	}
	if !strings.Contains(err.Error(), "tracker unreachable") || !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("err = %q, want a scheduler error saying the tracker is unreachable", err)
	}
	if len(runner.Calls) != 1 {
		t.Errorf("calls = %q, want only the first read", runner.Calls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain status` is the CLI-owned drain measurement
func TestMeasureACloseoutKeepsAFinishedDrainActive(t *testing.T) {
	tr := newTracker()
	tr.root("E", "The epic")
	tr.child("E", "a", beads.WithStatus("closed"))
	closing := epic("E", nil)
	closing.Closeout = &model.EpicCloseout{Epic: "E", Stage: model.CloseoutPROpen, PRNumber: 3, PRURL: "https://example.test/pr/3", UpdatedAt: "t"}

	report, err := Measure([]drains.Entry{closing}, "drains", tr.f)
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	got := report.Entries[0]
	if got.Done || got.Closeout == nil || got.Closeout.Stage != "pr-open" || got.Closeout.PRNumber != 3 || got.Closeout.PRURL != "https://example.test/pr/3" {
		t.Fatalf("entry = %+v closeout = %+v, want not done with the closeout", got, got.Closeout)
	}

	report, err = Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	if got := report.Entries[0]; !got.Done || got.Closeout != nil {
		t.Fatalf("entry without a closeout = %+v, want done", got)
	}
}

func TestMeasureWedgedAndPostMergeEpicDrains(t *testing.T) {
	postMerge := beads.WithLabels([]string{"post-merge"})
	needsHuman := beads.WithLabels([]string{"needs-human"})

	t.Run("withheld post-merge and blocked pre-merge is wedged until CloseoutPostMerge", func(t *testing.T) {
		tr := newTracker()
		tr.root("E", "Two-phase epic")
		tr.child("E", "done", beads.WithStatus("closed"))
		tr.child("E", "pre", beads.WithStatus("blocked"), needsHuman)
		tr.child("E", "pm", postMerge)

		report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure: %v", err)
		}
		got := report.Entries[0]
		if !got.Wedged || got.Workable != 0 || !slices.Equal(got.PostMerge, []string{"pm"}) {
			t.Fatalf("entry = %+v, want wedged with 0 workable and post_merge=[pm]", got)
		}
		wantReason := "0 workable, 0 in_progress; remaining beads held (blocked: pre; needs-human: pre; post-merge: pm)"
		if got.WedgedReason != wantReason {
			t.Errorf("wedged_reason = %q, want %q", got.WedgedReason, wantReason)
		}
		text := report.Text()
		if !strings.Contains(text, "  post-merge: pm\n") || !strings.Contains(text, "  wedged: "+wantReason+"\n") {
			t.Errorf("text missing post-merge or wedged lines:\n%s", text)
		}
		raw, err := report.JSON()
		if err != nil {
			t.Fatalf("JSON: %v", err)
		}
		var parsed struct {
			Entries []struct {
				Wedged       bool     `json:"wedged"`
				WedgedReason string   `json:"wedged_reason"`
				PostMerge    []string `json:"post_merge"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal JSON: %v\n%s", err, raw)
		}
		if len(parsed.Entries) != 1 {
			t.Fatalf("JSON entries len = %d, want 1\n%s", len(parsed.Entries), raw)
		}
		gotJSON := parsed.Entries[0]
		if !gotJSON.Wedged || gotJSON.WedgedReason != wantReason || !slices.Equal(gotJSON.PostMerge, []string{"pm"}) {
			t.Errorf("wedged JSON entry = %+v, want wedged=true, wedged_reason=%q, post_merge=[pm]\n%s", gotJSON, wantReason, raw)
		}

		// Once CloseoutPostMerge lands, pm is no longer withheld and becomes workable.
		integrated := epic("E", nil)
		integrated.Closeout = &model.EpicCloseout{Epic: "E", Stage: model.CloseoutPostMerge}
		report, err = Measure([]drains.Entry{integrated}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure (post-merge): %v", err)
		}
		got = report.Entries[0]
		if got.Wedged || got.WedgedReason != "" || got.Workable != 1 || !slices.Equal(got.PostMerge, []string{"pm"}) {
			t.Fatalf("integrated entry = %+v, want not wedged with 1 workable and post_merge=[pm]", got)
		}
	})

	t.Run("closeout stage and in_progress govern wedged detection", func(t *testing.T) {
		tr := newTracker()
		tr.root("E", "Stuck epic")
		tr.child("E", "b1", beads.WithStatus("blocked"))

		// Active pr-open closeout is not wedged.
		prOpen := epic("E", nil)
		prOpen.Closeout = &model.EpicCloseout{Epic: "E", Stage: model.CloseoutPROpen}
		report, err := Measure([]drains.Entry{prOpen}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure (pr-open): %v", err)
		}
		if report.Entries[0].Wedged {
			t.Errorf("pr-open closeout should not be wedged: %+v", report.Entries[0])
		}

		// release-failed and post-merge closeouts with no workable/in_progress are wedged.
		for _, stage := range []model.CloseoutStage{model.CloseoutReleaseFailed, model.CloseoutPostMerge} {
			e := epic("E", nil)
			e.Closeout = &model.EpicCloseout{Epic: "E", Stage: stage}
			report, err := Measure([]drains.Entry{e}, "drains", tr.f)
			if err != nil {
				t.Fatalf("Measure (%s): %v", stage, err)
			}
			if !report.Entries[0].Wedged {
				t.Errorf("%s with only blocked child should be wedged: %+v", stage, report.Entries[0])
			}
		}

		// Adding an in_progress child clears wedged.
		tr.child("E", "wip", beads.WithStatus("in_progress"))
		report, err = Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure (in_progress): %v", err)
		}
		if report.Entries[0].Wedged {
			t.Errorf("epic with in_progress child should not be wedged: %+v", report.Entries[0])
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#status and drain status surface active deploy authorization
// @spec-drift-reviewed: pr-784
func TestDeployAuthSurfacesWhileActiveOrHeld(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	active := &model.DeployAuth{GrantID: "g1", GrantedBy: "ops", ExpiresAt: now.Add(time.Hour).Format(time.RFC3339), Note: "maint window"}
	for name, d := range map[string]*model.DeployAuth{
		"none":    nil,
		"expired": {GrantID: "g1", ExpiresAt: now.Add(-time.Second).Format(time.RFC3339)},
		"revoked": {GrantID: "g1", NoExpiry: true, RevokedAt: now.Format(time.RFC3339)},
	} {
		if got := NewDeployAuth(d, now, false, ""); got != nil {
			t.Errorf("%s: NewDeployAuth = %+v, want nil (inactive and unheld)", name, got)
		}
		if got := NewDeployAuth(d, now, true, "freeze"); got == nil || got.Active || got.GrantID != "" {
			t.Errorf("%s: held NewDeployAuth = %+v, want a held, inactive, grant-less surface", name, got)
		}
	}

	auth := NewDeployAuth(active, now, false, "")
	empty := Report{Schema: Schema, Mode: "drains", Entries: []Entry{}, DeployAuth: auth}
	want := "no drain is active\ndeploy-auth: active, expires " + active.ExpiresAt + " [g1] — maint window\n"
	if got := empty.Text(); got != want {
		t.Errorf("empty report text = %q, want %q (the line shows with zero drains)", got, want)
	}
	// A hold with no active grant still surfaces, grant fields omitted.
	heldOnly := NewDeployAuth(nil, now, true, "freeze")
	if heldOnly == nil || heldOnly.Active || heldOnly.Effective || !heldOnly.DeployHold || heldOnly.GrantID != "" || heldOnly.Status != "none" {
		t.Errorf("held-but-inactive = %+v", heldOnly)
	}
	heldOnlyReport := Report{Schema: Schema, Mode: "drains", DeployAuth: heldOnly}
	if got, want := heldOnlyReport.Text(), "no drain is active\ndeploy-auth: BLOCKED BY DEPLOY HOLD (freeze)\n"; got != want {
		t.Errorf("held-but-inactive text = %q, want %q", got, want)
	}
	var heldDoc struct {
		DeployAuth map[string]any `json:"deploy_auth"`
	}
	if err := json.Unmarshal(sampleJSON(t, heldOnlyReport), &heldDoc); err != nil {
		t.Fatal(err)
	}
	if _, hasGrant := heldDoc.DeployAuth["grant_id"]; heldDoc.DeployAuth["deploy_hold"] != true || heldDoc.DeployAuth["active"] != false || hasGrant {
		t.Errorf("held-but-inactive deploy_auth = %v", heldDoc.DeployAuth)
	}
	held := Report{Schema: Schema, Mode: "drains", DeployAuth: NewDeployAuth(&model.DeployAuth{GrantID: "g2", NoExpiry: true}, now, true, "incident")}
	if got, want := held.Text(), "no drain is active\ndeploy-auth: BLOCKED BY DEPLOY HOLD (incident); grant active, no expiry [g2]\n"; got != want {
		t.Errorf("held report text = %q, want %q", got, want)
	}

	var doc struct {
		DeployAuth map[string]any `json:"deploy_auth"`
	}
	if err := json.Unmarshal(sampleJSON(t, empty), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.DeployAuth["grant_id"] != "g1" || doc.DeployAuth["active"] != true || doc.DeployAuth["effective"] != true || doc.DeployAuth["note"] != "maint window" {
		t.Errorf("deploy_auth = %v", doc.DeployAuth)
	}
	if strings.Contains(string(sampleJSON(t, Report{Schema: Schema, Mode: "drains"})), "deploy_auth") {
		t.Error("a report without an active grant must omit deploy_auth")
	}
}

func TestMeasureAppliesBlocksOnTheDrainedEpic(t *testing.T) {
	newTree := func(xStatus, yStatus string) *tracker {
		tr := newTracker()
		tr.root("E", "Blocked epic", beads.WithBlockedBy("Y", "X"))
		tr.outside("X", xStatus, 1)
		tr.outside("Y", yStatus, 1)
		tr.child("E", "a")
		tr.child("E", "b")
		return tr
	}

	t.Run("open blockers make the drain wait, not wedge", func(t *testing.T) {
		report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", newTree("open", "in_progress").f)
		if err != nil {
			t.Fatalf("Measure: %v", err)
		}
		got := report.Entries[0]
		wantWaiting := []Blocker{
			{ID: "X", Status: "open", Priority: 1, Title: "outside X"},
			{ID: "Y", Status: "in_progress", Priority: 1, Title: "outside Y"},
		}
		if got.Workable != 0 || !reflect.DeepEqual(got.WaitingOn, wantWaiting) || got.Wedged || got.WedgedReason != "" {
			t.Fatalf("entry = %+v, want 0 workable, waiting on %v, not wedged", got, wantWaiting)
		}
		if len(got.Outside) != 0 {
			t.Errorf("Outside = %v, want the root's blockers kept out of it", got.Outside)
		}
		raw, err := report.JSON()
		if err != nil {
			t.Fatalf("JSON: %v", err)
		}
		if !strings.Contains(string(raw), `"waiting_on"`) || !strings.Contains(string(raw), `"title": "outside X"`) {
			t.Errorf("JSON lacks waiting_on with titles:\n%s", raw)
		}
	})

	t.Run("closed blockers release the children", func(t *testing.T) {
		report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", newTree("closed", "closed").f)
		if err != nil {
			t.Fatalf("Measure: %v", err)
		}
		got := report.Entries[0]
		if got.Workable != 2 || got.WaitingOn != nil {
			t.Fatalf("entry = %+v, want 2 workable and no WaitingOn", got)
		}
		raw, err := report.JSON()
		if err != nil {
			t.Fatalf("JSON: %v", err)
		}
		if strings.Contains(string(raw), "waiting_on") {
			t.Errorf("JSON carries waiting_on with nothing to wait on:\n%s", raw)
		}
	})

	t.Run("a blocker inside the tree is read from the tree", func(t *testing.T) {
		tr := newTracker()
		tr.root("E", "Blocked epic", beads.WithBlockedBy("in"))
		tr.child("E", "in", beads.WithPriority(2))
		tr.child("E", "other")
		report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure: %v", err)
		}
		got := report.Entries[0]
		if got.Workable != 0 || len(got.WaitingOn) != 1 || got.WaitingOn[0].ID != "in" || got.WaitingOn[0].Priority != 2 || got.Wedged {
			t.Fatalf("entry = %+v, want 0 workable, waiting on in, not wedged", got)
		}
	})
}

func TestMeasureAppliesBlocksOnEpicsInsideTheTree(t *testing.T) {
	for _, where := range []string{"outside", "inside"} {
		t.Run(where+" blocker", func(t *testing.T) {
			tr := newTracker()
			tr.root("E", "Epic")
			tr.child("E", "S", epicIsEpic(), beads.WithBlockedBy("gate"))
			tr.child("S", "s1")
			tr.child("s1", "s1a")
			tr.child("E", "free")
			if where == "outside" {
				tr.outside("gate", "open", 1)
			} else {
				tr.child("E", "gate", beads.WithStatus("in_progress"))
			}
			report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
			if err != nil {
				t.Fatalf("Measure: %v", err)
			}
			got := report.Entries[0]
			wantWorkable := 1 // free; s1 and s1a sit under the gated sub-epic
			if got.Workable != wantWorkable || len(got.WaitingOn) != 0 {
				t.Fatalf("entry = %+v, want %d workable and no WaitingOn", got, wantWorkable)
			}
		})
	}

	t.Run("nothing else workable wedges the drain", func(t *testing.T) {
		tr := newTracker()
		tr.root("E", "Epic")
		tr.child("E", "S", epicIsEpic(), beads.WithBlockedBy("gate"))
		tr.child("S", "s1")
		tr.outside("gate", "open", 1)
		report, err := Measure([]drains.Entry{epic("E", nil)}, "drains", tr.f)
		if err != nil {
			t.Fatalf("Measure: %v", err)
		}
		got := report.Entries[0]
		wantReason := "0 workable, 0 in_progress; remaining beads held (outside: gate)"
		if got.Workable != 0 || !got.Wedged || got.WedgedReason != wantReason {
			t.Fatalf("entry = %+v, want wedged with reason %q", got, wantReason)
		}
	})
}

// A blocked one-bead drain labelled no-auto waits on its block, not on a
// no-auto consent its drain entry already gave.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain status` is the CLI-owned drain measurement
func TestIdleWaitReasonsNameABlockedOneBeadDrainBlocked(t *testing.T) {
	tr := newTracker()
	tr.f.Records["B2"] = beads.Bead("B2", "Held bead", beads.WithStatus("blocked"), beads.WithLabels([]string{"no-auto"}))
	tr.f.Statuses["B2"] = "blocked"

	report, err := Measure([]drains.Entry{{ID: "B2", Kind: drains.KindBead}}, "drains", tr.f)
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	if got, want := IdleWaitReasons(report.Entries, false, nil), []string{"B2 (blocked)"}; !slices.Equal(got, want) {
		t.Errorf("IdleWaitReasons = %q, want %q", got, want)
	}
}
