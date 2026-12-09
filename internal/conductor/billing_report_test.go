package conductor

import (
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
)

// A reports.jsonl entry nests the tick's document, billing_mode included.
func TestBillingModeIsNestedUnderTheStreamedReport(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{BillingMode: "api"})

	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}
	stream := serveStream(t, f.c.StateDir, testFleet)
	if len(stream) != 1 {
		t.Fatalf("the stream holds %d records, want 1", len(stream))
	}
	report, _ := stream[0]["report"].(map[string]any)
	if report["billing_mode"] != "api" {
		t.Fatalf("record report = %#v, want billing_mode api", report)
	}
}
