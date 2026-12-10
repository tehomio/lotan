package hubserver

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

func TestBenchRoutesRelayToClient(t *testing.T) {
	srv, base := startServer(t, Options{RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		switch {
		case req.GetBenchList() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_BenchList{BenchList: &hubpb.BenchListResult{
				Runs: []*hubpb.BenchRunSummary{{Id: "run-1", Source: "run"}},
			}}}
		case req.GetBenchRun() != nil:
			if req.GetBenchRun().GetId() == "ghost" {
				return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, Message: "no benchmark"}}}
			}
			return &hubpb.Reply{Result: &hubpb.Reply_BenchRun{BenchRun: &hubpb.BenchRunDetail{
				Summary: &hubpb.BenchRunSummary{Id: req.GetBenchRun().GetId(), Source: req.GetBenchRun().GetKind()},
				Arms:    []*hubpb.BenchArmSummary{{Arm: "bare", UsdKnown: false}},
			}}}
		case req.GetBenchCompare() != nil:
			if req.GetBenchCompare().GetHeadId() == "other" {
				return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_INVALID, Message: "dataset differs"}}}
			}
			return &hubpb.Reply{Result: &hubpb.Reply_BenchCompare{BenchCompare: &hubpb.BenchCompareResult{
				BaseId: req.GetBenchCompare().GetBaseId(), HeadId: req.GetBenchCompare().GetHeadId(), Verdict: "keep", SignTestP: 0.25,
			}}}
		}
		return nil
	})
	api := base + "/api/v1/clients/" + fc.id()

	code, _, body := get(t, api+"/benchmarks")
	if code != http.StatusOK || field(t, body, "runs", 0, "id") != "run-1" || field(t, body, "snapshots") == nil {
		t.Fatalf("list = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetBenchList(); got.GetLimit() != defaultBenchLimit {
		t.Fatalf("default limit = %d", got.GetLimit())
	}
	if code, _, _ := get(t, api+"/benchmarks?limit=7"); code != http.StatusOK {
		t.Fatalf("list limit=7 = %d", code)
	}
	if got := recv(t, fc.requests).GetBenchList(); got.GetLimit() != 7 {
		t.Fatalf("limit = %d, want 7", got.GetLimit())
	}

	code, _, body = get(t, api+"/benchmarks/runs/run-1?kind=snapshot")
	if code != http.StatusOK || field(t, body, "summary", "id") != "run-1" || field(t, body, "arms", 0, "usdKnown") != false {
		t.Fatalf("run = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetBenchRun(); got.GetId() != "run-1" || got.GetKind() != "snapshot" {
		t.Fatalf("client got %v", got)
	}
	if code, _, _ := get(t, api+"/benchmarks/runs/ghost"); code != http.StatusNotFound {
		t.Fatalf("unknown run = %d, want 404", code)
	}
	recv(t, fc.requests) // the ghost lookup

	code, _, body = get(t, api+"/benchmarks/compare?base=a&head=b")
	if code != http.StatusOK || field(t, body, "verdict") != "keep" || field(t, body, "signTestP") != 0.25 {
		t.Fatalf("compare = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetBenchCompare(); got.GetBaseId() != "a" || got.GetHeadId() != "b" {
		t.Fatalf("client got %v", got)
	}
	if code, _, _ := get(t, api+"/benchmarks/compare?base=a&head=other"); code != http.StatusBadRequest {
		t.Fatalf("mismatched compare = %d, want 400", code)
	}

	for _, path := range []string{
		"/benchmarks?limit=0", "/benchmarks?limit=201", "/benchmarks?limit=x",
		"/benchmarks/runs/run-1?kind=bogus", "/benchmarks/compare", "/benchmarks/compare?base=a", "/benchmarks/compare?head=b",
	} {
		if code, _, body := get(t, api+path); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d %s, want 400", path, code, body)
		}
	}
	if code, _, _ := get(t, base+"/api/v1/clients/nobody/benchmarks"); code != http.StatusNotFound {
		t.Fatalf("unknown client = %d, want 404", code)
	}
}

func TestBenchRoutesAnswer501FromOlderClients(t *testing.T) {
	srv, base := startServer(t, Options{RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	// An older client does not know the benchmark kinds: it answers UNSUPPORTED
	// to them and keeps serving the rest.
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		if req.GetBacklogSearch() != nil {
			return &hubpb.Reply{Result: &hubpb.Reply_BacklogSearch{BacklogSearch: &hubpb.BacklogSearchResult{
				Beads: []*hubpb.BacklogBead{{Id: "tevel-1", Title: "still works"}},
			}}}
		}
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}}}
	})
	api := base + "/api/v1/clients/" + fc.id()

	for _, path := range []string{"/benchmarks", "/benchmarks/runs/run-1", "/benchmarks/compare?base=a&head=b"} {
		code, _, body := get(t, api+path)
		if code != http.StatusNotImplemented || field(t, body, "error") != "unsupported" {
			t.Fatalf("GET %s = %d %s, want 501 unsupported", path, code, body)
		}
	}
	if code, _, body := get(t, api+"/backlog"); code != http.StatusOK || !strings.Contains(body, "still works") {
		t.Fatalf("backlog after 501s = %d %s", code, body)
	}
}
