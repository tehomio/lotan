package beads

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

var (
	listAll   = []string{"bd", "list", "--json", "--limit", "0", "--all"}
	listEdges = []string{"bd", "list", "--limit", "0", "--all", "--format", parentEdgesFormat}
)

// FocusTree reads the whole tracker's parent edges once and the records of
// the nodes it reached once, however many roots and levels there are: closed
// nodes included, unrelated beads and non-parent edges left out, a parent
// cycle ended, each record's parent taken from its edge.
func TestCLIFocusTreeReadsEdgesOnceAndRecordsOnce(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listEdges, "c1 e1\n\nc2 e1\n\ng1 c1\n\ne1 g1\n\nx u\n\n", 0)
	records := append(slices.Clone(listAll), "--id=e1,e2,c1,c2,g1")
	runner.Register(records, `[
		{"id":"e1","status":"open"},
		{"id":"e2","status":"closed"},
		{"id":"c1","status":"closed"},
		{"id":"c2","status":"open"},
		{"id":"g1","status":"closed","parent":"c1"}
	]`, 0)
	got, err := NewCLI(runner, "").FocusTree([]string{"e1", "", "e1", "e2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]string{listEdges, records}; !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %q, want %q", runner.Calls, want)
	}
	var ids []string
	parents := map[string]string{}
	for _, r := range got {
		ids = append(ids, r.ID)
		parents[r.ID] = r.Parent
	}
	if !reflect.DeepEqual(ids, []string{"e1", "e2", "c1", "c2", "g1"}) {
		t.Errorf("ids = %v", ids)
	}
	if parents["c1"] != "e1" || parents["c2"] != "e1" || parents["g1"] != "c1" {
		t.Errorf("parents = %v", parents)
	}
}

func TestCLIFocusTreeRefusesAMalformedEdgeListing(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listEdges, "c1 e1\n<no value> <no value> <no value>\n", 0)
	got, err := NewCLI(runner, "").FocusTree([]string{"e1"})
	if got != nil || !errors.Is(err, errs.ErrBeads) {
		t.Errorf("= %v, %v; want nil, ErrBeads", got, err)
	}
}

func TestCLIFocusTreeEmptyRootsCallNothing(t *testing.T) {
	for _, roots := range [][]string{nil, {""}, {"", ""}} {
		runner := &process.RecordingRunner{}
		got, err := NewCLI(runner, "").FocusTree(roots)
		if err != nil || got == nil || len(got) != 0 || len(runner.Calls) != 0 {
			t.Errorf("FocusTree(%q) = %#v, %v, calls %q", roots, got, err, runner.Calls)
		}
	}
}

func TestCLIFocusTreeFailureIsBeadsError(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(listEdges, ``, 1)
	got, err := NewCLI(runner, "").FocusTree([]string{"e1"})
	if got != nil || !errors.Is(err, errs.ErrBeads) {
		t.Errorf("= %v, %v; want nil, ErrBeads", got, err)
	}
}

func TestCLIClosedSince(t *testing.T) {
	count := func(after string, labels ...string) []string {
		out := []string{"bd", "count", "--json", "--status", "closed", "--closed-after", after}
		for _, l := range labels {
			out = append(out, "--label-any="+l)
		}
		return out
	}
	zone := time.FixedZone("p2", 2*3600)
	cases := []struct {
		name  string
		since time.Time
		want  []string
	}{
		{"fraction rounds up", time.Date(2026, 5, 13, 12, 0, 0, 5e8, time.UTC), count("2026-05-13T12:00:00Z", "domain:alpha", "alpha")},
		{"exact second", time.Date(2026, 5, 13, 12, 0, 0, 0, time.UTC), count("2026-05-13T11:59:59Z", "domain:alpha", "alpha")},
		{"zone is UTC", time.Date(2026, 5, 13, 14, 0, 0, 0, zone), count("2026-05-13T11:59:59Z", "domain:alpha", "alpha")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"bd", "count"}, `{"count":3,"schema_version":1}`, 0)
			n, err := NewCLI(runner, "").ClosedSince(tc.since, []string{"domain:alpha", "", "alpha"})
			if err != nil || n != 3 {
				t.Fatalf("= %d, %v", n, err)
			}
			if !reflect.DeepEqual(runner.Calls, [][]string{tc.want}) {
				t.Errorf("Calls = %q, want %q", runner.Calls, tc.want)
			}
		})
	}
	for name, out := range map[string]string{
		"empty": "", "array": "[]", "string": `{"count":"3"}`, "float": `{"count":1.5}`, "missing": `{}`, "negative": `{"count":-1}`,
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"bd", "count"}, out, 0)
			if _, err := NewCLI(runner, "").ClosedSince(time.Now(), []string{"a"}); !errors.Is(err, errs.ErrBeads) {
				t.Errorf("err = %v", err)
			}
		})
	}
	t.Run("exit 1", func(t *testing.T) {
		runner := &process.RecordingRunner{}
		runner.Register([]string{"bd", "count"}, "", 1)
		if _, err := NewCLI(runner, "").ClosedSince(time.Now(), []string{"a"}); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("hyphen-leading label stays one token", func(t *testing.T) {
		runner := &process.RecordingRunner{}
		runner.Register([]string{"bd", "count"}, `{"count":1,"schema_version":1}`, 0)
		if _, err := NewCLI(runner, "").ClosedSince(time.Date(2026, 5, 13, 12, 0, 0, 0, time.UTC), []string{"-x", "--claim"}); err != nil {
			t.Fatal(err)
		}
		want := []string{"bd", "count", "--json", "--status", "closed", "--closed-after", "2026-05-13T11:59:59Z", "--label-any=-x", "--label-any=--claim"}
		if !reflect.DeepEqual(runner.Calls, [][]string{want}) {
			t.Errorf("Calls = %q, want %q", runner.Calls, want)
		}
	})
	t.Run("no labels", func(t *testing.T) {
		for _, labels := range [][]string{nil, {""}} {
			runner := &process.RecordingRunner{}
			n, err := NewCLI(runner, "").ClosedSince(time.Now(), labels)
			if n != 0 || err != nil || len(runner.Calls) != 0 {
				t.Errorf("= %d, %v, calls %q", n, err, runner.Calls)
			}
		}
	})
}
