package drainstatus

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/testutil"
)

func sampleReport() Report {
	return Report{
		Schema: Schema,
		Mode:   "drains",
		Entries: []Entry{
			{
				ID: "tevel-aaa", Kind: "epic", Title: "Ship the thing", Status: "open", Priority: 0, Rank: 1,
				MaxPriority: ptr(1), Note: "release train",
				Total: 9, Closed: 4, Workable: 2,
				Blocked:    []string{"tevel-aaa.3", "tevel-aaa.4"},
				NeedsHuman: []string{"tevel-aaa.5"},
				NoAuto:     []string{"tevel-aaa.6", "tevel-aaa.7"},
				PulledIn:   []string{"tevel-aaa.8"},
				Outside: []Blocker{
					{ID: "tevel-ext.1", Status: "in_progress", Priority: 2},
					{ID: "tevel-ext.2", Status: "open", Priority: 0},
				},
			},
			{
				ID: "tevel-bbb", Kind: "bead", Title: "One lone bead", Status: "closed", Priority: 2, Rank: 2,
				Total: 1, Closed: 1, Done: true,
			},
			{
				ID: "tevel-ccc", Kind: "epic", Title: "Quiet epic", Status: "open", Priority: 2, Rank: 3,
				Total: 3, Workable: 3,
			},
		},
	}
}

func sampleJSON(t *testing.T, r Report) []byte {
	t.Helper()
	out, err := r.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	return out
}

func TestTextGolden(t *testing.T) {
	testutil.Golden(t, "testdata/golden/TestTextGolden/report.golden", []byte(sampleReport().Text()))
	testutil.Golden(t, "testdata/golden/TestTextGolden/empty.golden", []byte(Report{Schema: Schema, Mode: "legacy", Entries: []Entry{}}.Text()))
}

func TestJSONGolden(t *testing.T) {
	testutil.Golden(t, "testdata/golden/TestJSONGolden/report.golden", sampleJSON(t, sampleReport()))
	testutil.Golden(t, "testdata/golden/TestJSONGolden/empty.golden", sampleJSON(t, Report{Schema: Schema, Mode: "legacy", Entries: []Entry{}}))
}

func TestJSONShape(t *testing.T) {
	out := sampleJSON(t, Report{Schema: Schema, Mode: "drains"})
	if !strings.HasSuffix(string(out), "}\n") || strings.HasSuffix(string(out), "\n\n") {
		t.Errorf("JSON does not end in exactly one newline: %q", out)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("JSON is not valid: %v", err)
	}
	if entries, ok := decoded["entries"].([]any); !ok || len(entries) != 0 {
		t.Errorf("entries = %#v, want an empty array, never null", decoded["entries"])
	}
	full := sampleJSON(t, sampleReport())
	if !strings.Contains(string(full), `"max_priority": null`) {
		t.Errorf("a drain with no ceiling must render max_priority null:\n%s", full)
	}
}

func closeoutReport() Report {
	return Report{Schema: Schema, Mode: "drains", Entries: []Entry{{
		ID: "tevel-ddd", Kind: "epic", Title: "Closing out", Status: "open", Rank: 1,
		Total: 2, Closed: 2,
		Closeout: &Closeout{Stage: "awaiting-release-pr", PRNumber: 7, PRURL: "https://example.test/pr/7",
			ReleasePRNumber: 9, ReleasePRURL: "https://example.test/pr/9", Detail: "waiting for a human"},
	}}}
}

func TestCloseoutShowsInTextAndJSON(t *testing.T) {
	text := closeoutReport().Text()
	if !strings.Contains(text, "  closeout: awaiting-release-pr (PR #7 https://example.test/pr/7, release PR #9 https://example.test/pr/9) — waiting for a human\n") {
		t.Errorf("text has no closeout line:\n%s", text)
	}
	var decoded struct {
		Entries []struct {
			Done     bool           `json:"done"`
			Closeout map[string]any `json:"closeout"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(sampleJSON(t, closeoutReport()), &decoded); err != nil {
		t.Fatalf("JSON is not valid: %v", err)
	}
	c := decoded.Entries[0].Closeout
	if c["stage"] != "awaiting-release-pr" || c["pr_url"] != "https://example.test/pr/7" || c["release_pr_url"] != "https://example.test/pr/9" {
		t.Errorf("closeout = %v", c)
	}
}

func TestTextShowsWhatAWaitingDrainWaitsOn(t *testing.T) {
	r := Report{Schema: Schema, Mode: "drains", Entries: []Entry{{
		ID: "E", Kind: "epic", Title: "Blocked", Status: "open", Priority: 1, Rank: 1, Total: 4,
		WaitingOn: []Blocker{
			{ID: "lotan-1k5ri", Status: "open", Priority: 1, Title: "Title A"},
			{ID: "lotan-xc5p6", Status: "in_progress", Priority: 1},
		},
	}}}
	want := "  0/4 closed, 0 workable\n" +
		"  waiting on: lotan-1k5ri \"Title A\" (open, P1), lotan-xc5p6 (in_progress, P1)\n"
	if got := r.Text(); !strings.Contains(got, want) {
		t.Errorf("Text() = %q, want it to contain %q", got, want)
	}
	r.Entries[0].WaitingOn = nil
	if got := r.Text(); strings.Contains(got, "waiting on") {
		t.Errorf("Text() = %q, want no waiting line", got)
	}
}

func TestDrainStatusReportsFleetIdleWaitingForDecisions(t *testing.T) {
	t.Run("idle with 0 workable and 0 in_progress reports decision reasons", func(t *testing.T) {
		entries := []Entry{
			{
				ID: "ep-1", Kind: "epic", Title: "Waiting epic", Status: "open", Priority: 1, Rank: 1,
				Total: 3, Closed: 1, Workable: 0,
				Blocked:    []string{"ep-1.2", "ep-1.3"},
				NeedsHuman: []string{"ep-1.2"},
				NoAuto:     []string{"ep-1.3"},
				Wedged:     true,
			},
		}
		reasons := IdleWaitReasons(entries, false, []string{"ep-1.2: Approve $50 spend?", "ep-1.2: Approve $50 spend?"})
		if len(reasons) != 2 {
			t.Fatalf("IdleWaitReasons = %#v, want 2 deduplicated reasons", reasons)
		}
		if reasons[0] != "ep-1.2: Approve $50 spend?" || reasons[1] != "ep-1.3 (no-auto)" {
			t.Fatalf("IdleWaitReasons = %#v", reasons)
		}

		report := Report{
			Schema:         Schema,
			Mode:           "drains",
			Entries:        entries,
			IdleWaitingFor: reasons,
		}
		wantLine := "the fleet is idle, it waits for: ep-1.2: Approve $50 spend?; ep-1.3 (no-auto)\n"
		if got := FleetIdleLine(reasons); got != wantLine {
			t.Errorf("FleetIdleLine = %q, want %q", got, wantLine)
		}
		if text := report.Text(); !strings.Contains(text, wantLine) {
			t.Errorf("Text() missing fleet-idle line:\n%s", text)
		}
		raw := sampleJSON(t, report)
		var decoded struct {
			IdleWaitingFor []string `json:"idle_waiting_for"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal JSON: %v", err)
		}
		if len(decoded.IdleWaitingFor) != 2 || decoded.IdleWaitingFor[0] != "ep-1.2: Approve $50 spend?" {
			t.Errorf("JSON idle_waiting_for = %#v", decoded.IdleWaitingFor)
		}
	})

	t.Run("workable or in_progress or active closeout omits idle line", func(t *testing.T) {
		workable := []Entry{{
			ID: "ep-1", Kind: "epic", Title: "Moving", Status: "open", Priority: 1, Rank: 1,
			Total: 2, Closed: 0, Workable: 1, NeedsHuman: []string{"ep-1.2"},
		}}
		if got := IdleWaitReasons(workable, false, []string{"ep-1.2: needs decision"}); len(got) != 0 {
			t.Errorf("workable drain IdleWaitReasons = %#v, want nil", got)
		}

		stuck := []Entry{{
			ID: "ep-1", Kind: "epic", Title: "Held", Status: "open", Priority: 1, Rank: 1,
			Total: 2, Closed: 0, Workable: 0, NeedsHuman: []string{"ep-1.2"},
		}}
		if got := IdleWaitReasons(stuck, true, []string{"ep-1.2: needs decision"}); len(got) != 0 {
			t.Errorf("in-progress fleet IdleWaitReasons = %#v, want nil", got)
		}

		closing := []Entry{{
			ID: "ep-1", Kind: "epic", Title: "Closing", Status: "open", Priority: 1, Rank: 1,
			Total: 2, Closed: 1, Workable: 0, NeedsHuman: []string{"ep-1.2"},
			Closeout: &Closeout{Stage: "pr-open"},
		}}
		if got := IdleWaitReasons(closing, false, []string{"ep-1.2: needs decision"}); len(got) != 0 {
			t.Errorf("progressing closeout IdleWaitReasons = %#v, want nil", got)
		}

		done := []Entry{{
			ID: "ep-1", Kind: "epic", Title: "Done", Status: "closed", Priority: 1, Rank: 1,
			Total: 1, Closed: 1, Done: true,
		}}
		if got := IdleWaitReasons(done, false, []string{"stray"}); len(got) != 0 {
			t.Errorf("done drain IdleWaitReasons = %#v, want nil", got)
		}
	})
}

func TestFleetIdleLineFoldsMultilineAndScrubsControls(t *testing.T) {
	injected := "ep-1.2: Approve?\nno hub drain is active on acme/app\x1b[31m RED\r\nnext\u2028part"
	got := FleetIdleLine([]string{injected, "\r\n\t \x1b\x07\u202e"})
	want := "the fleet is idle, it waits for: ep-1.2: Approve? no hub drain is active on acme/app[31m RED next part\n"
	if got != want {
		t.Fatalf("FleetIdleLine = %q, want %q", got, want)
	}
	if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
		t.Fatalf("FleetIdleLine must render as exactly one line, got %q", got)
	}

	report := Report{
		Schema: Schema,
		Mode:   "drains",
		Entries: []Entry{{
			ID: "ep-1", Kind: "epic", Title: "Waiting epic", Status: "open", Priority: 1, Rank: 1,
			Total: 1, Closed: 0, Workable: 0,
		}},
		IdleWaitingFor: []string{injected},
	}
	text := report.Text()
	if strings.Contains(text, "\nno hub drain is active on acme/app") {
		t.Fatalf("Report.Text() allowed an injected line:\n%s", text)
	}
	if !strings.Contains(text, want) {
		t.Fatalf("Report.Text() missing folded idle line %q:\n%s", want, text)
	}

	if empty := FleetIdleLine([]string{"\n\r\t \x1b\x07\u202e"}); empty != "" {
		t.Fatalf("FleetIdleLine(control-only) = %q, want empty", empty)
	}
}

func TestIdleWaitReasonsFoldsAndDeduplicatesMultilineDecisions(t *testing.T) {
	entries := []Entry{{
		ID: "ep-1", Kind: "epic", Title: "Waiting epic", Status: "open", Priority: 1, Rank: 1,
		Total: 2, Closed: 0, Workable: 0,
		NeedsHuman: []string{"ep-1.2"},
		NoAuto:     []string{"ep-1.3"},
	}}
	got := IdleWaitReasons(entries, false, []string{
		"ep-1.2:\nApprove?\r\nSpend?\x1b[31m",
		"ep-1.2: Approve? Spend?[31m",
		"\x1b\n\t",
	})
	want := []string{"ep-1.2: Approve? Spend?[31m", "ep-1.3 (no-auto)"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("IdleWaitReasons = %#v, want %#v", got, want)
	}
}
