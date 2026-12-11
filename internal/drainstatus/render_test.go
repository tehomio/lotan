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

func TestCloseoutKeepsADrainActiveAndShowsInTextAndJSON(t *testing.T) {
	text := closeoutReport().Text()
	if !strings.Contains(text, "  closeout: awaiting-release-pr (PR #7 https://example.test/pr/7, release PR #9 https://example.test/pr/9) — waiting for a human\n") {
		t.Errorf("text has no closeout line:\n%s", text)
	}
	if strings.Contains(text, ", done") {
		t.Errorf("a drain in closeout must not read done:\n%s", text)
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

func TestNoCloseoutLeavesNoTraceInTextOrJSON(t *testing.T) {
	if strings.Contains(sampleReport().Text(), "closeout") || strings.Contains(string(sampleJSON(t, sampleReport())), "closeout") {
		t.Error("a report with no closeout must render no closeout key or line")
	}
}
