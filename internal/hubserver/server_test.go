package hubserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/hubpb"
)

func get(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// getWithOrigin GETs url with an Origin header and returns the status.
func getWithOrigin(t *testing.T, url, origin string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// field walks decoded JSON by object keys and array indexes.
func field(t *testing.T, body string, path ...any) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("invalid JSON %q: %v", body, err)
	}
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan.hub.v1` gRPC service
func TestRegisterAdmitsByVersion(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true, ServerVersion: "1.4.0", MinVersion: "1.2.0"})
	hub := dial(t, base)
	ctx := context.Background()

	old := registerRequest("tevel")
	old.ClientVersion = "1.1.9"
	_, err := hub.Register(ctx, old)
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "upgrade required (min 1.2.0, have 1.1.9)" {
		t.Fatalf("Register(old) = %v, want FailedPrecondition upgrade required", err)
	}
	for _, v := range []string{"1.2.0", "dev"} {
		req := registerRequest("tevel")
		req.ClientVersion = v
		resp, err := hub.Register(ctx, req)
		if err != nil {
			t.Fatalf("Register(%s) = %v", v, err)
		}
		if resp.GetServerVersion() != "1.4.0" || resp.GetClientId() == "" || resp.GetStaleAfter() != "30s" {
			t.Fatalf("Register(%s) = %v", v, resp)
		}
	}
	// The same port still answers plain HTTP.
	if code, _, body := get(t, base+"/healthz"); code != http.StatusOK || body != "ok\n" {
		t.Fatalf("/healthz = %d %q", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan.hub.v1` gRPC service
func TestLegacyShacharGRPCServiceIsUnimplemented(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true})
	cc, err := grpc.NewClient(strings.TrimPrefix(base, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cc.Close() }()
	err = cc.Invoke(context.Background(), "/shachar.hub.v1.HubService/Register", registerRequest("tevel"), &hubpb.RegisterResponse{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("/shachar.hub.v1.HubService/Register = %v, want Unimplemented", err)
	}
}

func TestSupersededConnectEndsAborted(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	first := newFakeClient(t, srv, hub, registerRequest("tevel"), func(*hubpb.Request) *hubpb.Reply { return nil })
	newFakeClient(t, srv, hub, registerRequest("tevel"), func(*hubpb.Request) *hubpb.Reply { return nil })
	if err := recv(t, first.ended); status.Code(err) != codes.Aborted {
		t.Fatalf("old Connect ended with %v, want Aborted", err)
	}
}

func TestRelayedRoutesRoundTrip(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		switch {
		case req.GetBacklogSearch() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_BacklogSearch{BacklogSearch: &hubpb.BacklogSearchResult{
				Beads: []*hubpb.BacklogBead{{Id: "tevel-1", Title: "found " + req.GetBacklogSearch().GetQuery(), Priority: 2}},
			}}}
		case req.GetAnswerQuestion() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}}
		case req.GetRequestResearch() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_REFUSED, Message: "already has a run"}}}
		case req.GetTerminalKill() != nil:
			return nil // never answers: the relay times out
		}
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "nope"}}}
	})
	api := base + "/api/v1/clients/" + fc.id()

	code, _, body := get(t, api+"/backlog?q=hub&limit=5")
	if code != http.StatusOK || field(t, body, "beads", 0, "title") != "found hub" {
		t.Fatalf("backlog = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetBacklogSearch(); got.GetQuery() != "hub" || got.GetLimit() != 5 {
		t.Fatalf("client got backlog search %v", got)
	}
	if code, _, _ := get(t, api+"/backlog?limit=0"); code != http.StatusBadRequest {
		t.Fatalf("backlog limit=0 = %d, want 400", code)
	}
	if code, _, _ := get(t, api+"/backlog?epics_only=1"); code != http.StatusOK {
		t.Fatalf("backlog epics_only=1 = %d, want 200", code)
	}
	if got := recv(t, fc.requests).GetBacklogSearch(); !got.GetEpicsOnly() {
		t.Fatalf("client got epics_only=%v, want true", got.GetEpicsOnly())
	}
	if code, _, _ := get(t, api+"/backlog?epics_only=true"); code != http.StatusOK {
		t.Fatalf("backlog epics_only=true = %d, want 200", code)
	}
	if got := recv(t, fc.requests).GetBacklogSearch(); !got.GetEpicsOnly() {
		t.Fatalf("client got epics_only=%v, want true", got.GetEpicsOnly())
	}
	if code, _, _ := get(t, api+"/backlog?epics_only=maybe"); code != http.StatusBadRequest {
		t.Fatalf("backlog epics_only=maybe = %d, want 400", code)
	}

	if code, body := post(t, api+"/answers", `{"run":"r1","questionId":"q1","text":"yes"}`); code != http.StatusNoContent {
		t.Fatalf("answers = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetAnswerQuestion(); got.GetRun() != "r1" || got.GetQuestionId() != "q1" || got.GetText() != "yes" {
		t.Fatalf("client got answer %v", got)
	}
	if code, body := post(t, api+"/research", `{"bead":"tevel-1"}`); code != http.StatusConflict || field(t, body, "error") != "refused" || field(t, body, "message") != "already has a run" {
		t.Fatalf("research = %d %s", code, body)
	}
	if code, body := post(t, api+"/terminals/kill", `{"machine":"m","terminal":"t"}`); code != http.StatusGatewayTimeout {
		t.Fatalf("unanswered kill = %d %s, want 504", code, body)
	}
	if code, _ := post(t, api+"/terminals", `{"machine":""}`); code != http.StatusBadRequest {
		t.Fatalf("start without machine = %d, want 400", code)
	}
	if code, body := post(t, base+"/api/v1/clients/nobody/answers", `{"run":"r","questionId":"q","text":"t"}`); code != http.StatusNotFound || !strings.Contains(body, "client-not-found") {
		t.Fatalf("unknown client = %d %s", code, body)
	}

	fc.Close()
	waitFor(t, func() bool { _, err := srv.svc.live(fc.id()); return err != nil })
	if code, body := post(t, api+"/research", `{"bead":"tevel-1"}`); code != http.StatusConflict || !strings.Contains(body, "client-offline") {
		t.Fatalf("disconnected client = %d %s", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Authenticated Hub gRPC relay for remote-host supervisor actions
func TestSupervisorActionRoutesRelay(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, Store: openTestStore(t), RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		switch {
		case req.GetClearExhausted() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_ClearExhausted{ClearExhausted: &hubpb.ClearExhaustedResult{Cleared: true}}}
		case req.GetDrainAdd() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_DrainAdd{DrainAdd: &hubpb.DrainAddResult{Admitted: true}}}
		case req.GetKillPane() != nil && req.GetKillPane().GetRunId() == "nohc":
			return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: "no hc core is configured"}}}
		case req.GetKillPane() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_ClearExhausted{ClearExhausted: &hubpb.ClearExhaustedResult{}}} // wrong kind
		}
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}}}
	})
	api := base + "/api/v1/clients/" + fc.id()

	if code, body := post(t, api+"/clear-exhausted", `{"runId":"r1","reason":"transient"}`); code != http.StatusOK || field(t, body, "cleared") != true {
		t.Fatalf("clear-exhausted = %d %s", code, body)
	}
	if got := recv(t, fc.requests).GetClearExhausted(); got.GetRunId() != "r1" || got.GetReason() != "transient" {
		t.Fatalf("client got %v", got)
	}
	if code, body := post(t, api+"/drain-add", `{"beadId":"b1"}`); code != http.StatusOK || field(t, body, "admitted") != true {
		t.Fatalf("drain-add = %d %s", code, body)
	}
	if code, body := post(t, api+"/kill-pane", `{"runId":"nohc"}`); code != http.StatusServiceUnavailable || field(t, body, "error") != "unavailable" {
		t.Fatalf("kill-pane without hc = %d %s, want 503 unavailable", code, body)
	}
	if code, body := post(t, api+"/kill-pane", `{"runId":"r1"}`); code != http.StatusInternalServerError {
		t.Fatalf("kill-pane wrong reply kind = %d %s, want 500", code, body)
	}
	// Required ids and the reason bound are the hub's to refuse; nothing is relayed.
	long := strings.Repeat("x", maxActionReasonBytes+1)
	for path, body := range map[string]string{
		"/clear-exhausted": `{}`, "/drain-add": `{}`, "/kill-pane": `{}`,
	} {
		if code, out := post(t, api+path, body); code != http.StatusBadRequest {
			t.Fatalf("%s %s = %d %s, want 400", path, body, code, out)
		}
	}
	if code, out := post(t, api+"/kill-pane", `{"runId":"r","reason":"`+long+`"}`); code != http.StatusBadRequest {
		t.Fatalf("kill-pane with a long reason = %d %s, want 400", code, out)
	}
}

// TestGovernedClientRoutesFailClosedWithoutAStore: the budgeted and audited
// routes answer 503 and relay nothing when no hub store holds their audit
// trail and budgets.
func TestGovernedClientRoutesFailClosedWithoutAStore(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		t.Errorf("relayed %v without a store", req)
		return nil
	})
	api := base + "/api/v1/clients/" + fc.id()
	for path, body := range map[string]string{
		api + "/clear-exhausted": `{"runId":"r1"}`, api + "/drain-add": `{"beadId":"b1"}`, api + "/kill-pane": `{"runId":"r1"}`,
		base + "/api/v1/leases/l1/abort": `{}`,
	} {
		if code, out := post(t, path, body); code != http.StatusServiceUnavailable || field(t, out, "error") != "unavailable" {
			t.Errorf("POST %s without a store = %d %s, want 503 unavailable", path, code, out)
		}
	}
}

// TestPaneTailAndRunEventsRelayScrubbedTelemetry: the read-only telemetry
// routes relay PaneTail and RunEvents with their bounds, return secret-free
// text, and answer 501 from a client that predates them.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Bounded worker pane-tail and run-events telemetry relay
func TestPaneTailAndRunEventsRelayScrubbedTelemetry(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		switch {
		case req.GetPaneTail() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_PaneTail{PaneTail: &hubpb.PaneTailResponse{
				RunId: req.GetPaneTail().GetRunId(), PaneId: "w1", Text: "curl -H 'Authorization: Bearer s3cr3t-value'\nok", Truncated: true,
			}}}
		case req.GetRunEvents() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_RunEvents{RunEvents: &hubpb.RunEventsResponse{
				RunId:  req.GetRunEvents().GetRunId(),
				Events: []*hubpb.RunEventView{{Seq: 1, Actor: "worker", Event: "run.started", DataJson: `{"note":"vault token=hvs.ABCDEFGHIJKLMN","text":"Authorization: Bearer [REDACTED]","n":7}`}},
			}}}
		}
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}}}
	})
	run := base + "/api/v1/clients/" + fc.id() + "/runs/r1"

	code, _, body := get(t, run+"/pane-tail?lines=40")
	if code != http.StatusOK || field(t, body, "truncated") != true || strings.Contains(body, "s3cr3t-value") || !strings.Contains(body, "[REDACTED]") {
		t.Fatalf("pane-tail = %d %s, want 200 with the bearer value redacted", code, body)
	}
	if got := recv(t, fc.requests).GetPaneTail(); got.GetRunId() != "r1" || got.GetLines() != 40 {
		t.Fatalf("client got pane tail %v", got)
	}
	code, _, body = get(t, run+"/events?limit=5")
	if code != http.StatusOK || field(t, body, "events", 0, "event") != "run.started" || strings.Contains(body, "hvs.ABCDEFGHIJKLMN") {
		t.Fatalf("events = %d %s, want 200 with the vault token redacted", code, body)
	}
	// data_json stays a JSON object: a Bearer value must not swallow the
	// closing quote and its sibling fields.
	var data map[string]any
	if err := json.Unmarshal([]byte(field(t, body, "events", 0, "dataJson").(string)), &data); err != nil ||
		data["text"] != "Authorization: Bearer [REDACTED]" || data["n"] != float64(7) {
		t.Fatalf("events data_json = %v (%v), want an object with its siblings intact", data, err)
	}
	if got := recv(t, fc.requests).GetRunEvents(); got.GetRunId() != "r1" || got.GetLimit() != 5 {
		t.Fatalf("client got run events %v", got)
	}
	for _, q := range []string{"/pane-tail?lines=0", "/pane-tail?lines=501", "/events?limit=201", "/events?limit=x"} {
		if code, _, _ := get(t, run+q); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", q, code)
		}
	}

	older := newFakeClient(t, srv, hub, registerRequest("older"), func(*hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}}}
	})
	for _, p := range []string{"/pane-tail", "/events"} {
		if code, _, body := get(t, base+"/api/v1/clients/"+older.id()+"/runs/r1"+p); code != http.StatusNotImplemented || field(t, body, "error") != "unsupported" {
			t.Errorf("GET %s from an older client = %d %s, want 501 unsupported", p, code, body)
		}
	}
}

// TestPaneDigestRelayMapsFailures: an older client that answers PaneDigest
// UNSUPPORTED is UNIMPLEMENTED over gRPC and 501 over HTTP, relay failures map
// to their gRPC codes.
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Graceful `PaneDigest` downgrade for older conductors
func TestPaneDigestRelayMapsFailures(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, RelayTimeout: 300 * time.Millisecond})
	hub := dial(t, base)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(*hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported request"}}}
	})
	ctx := context.Background()
	for clientID, want := range map[string]codes.Code{fc.id(): codes.Unimplemented, "": codes.InvalidArgument, "nobody": codes.NotFound} {
		if _, err := hub.PaneDigest(ctx, &hubpb.PaneDigestRequest{ClientId: clientID}); status.Code(err) != want {
			t.Fatalf("PaneDigest(%q) = %v, want %v", clientID, err, want)
		}
	}
	if code, _, body := get(t, base+"/api/v1/clients/"+fc.id()+"/pane-digests"); code != http.StatusNotImplemented || field(t, body, "error") != "unsupported" {
		t.Fatalf("pane-digests from an older client = %d %s, want 501 unsupported", code, body)
	}
}

// sseReader reads server-sent events as (event, data) pairs.
type sseReader struct{ sc *bufio.Scanner }

func (r sseReader) next(t *testing.T) (string, string) {
	t.Helper()
	var event, data string
	for r.sc.Scan() {
		line := r.sc.Text()
		switch {
		case line == "" && event != "":
			return event, data
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("event stream ended: %v", r.sc.Err())
	return "", ""
}

func TestEventsStreamRegistryChanges(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, ServerVersion: "1.0.0"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q", ct)
	}
	events := sseReader{bufio.NewScanner(resp.Body)}
	if ev, data := events.next(t); ev != "hub" || field(t, data, "serverVersion") != "1.0.0" {
		t.Fatalf("first event %s %s", ev, data)
	}
	if ev, data := events.next(t); ev != "clients" || len(field(t, data, "clients").([]any)) != 0 {
		t.Fatalf("second event %s %s", ev, data)
	}
	if ev, data := events.next(t); ev != "supervisors" || len(field(t, data, "supervisors").([]any)) != 0 {
		t.Fatalf("third event %s %s", ev, data)
	}

	regReq := registerRequest("tevel")
	regReq.RepoName = "tehomio/tevel"
	fc := newFakeClient(t, srv, dial(t, base), regReq, func(*hubpb.Request) *hubpb.Reply { return nil })
	if ev, data := events.next(t); ev != "clients" || field(t, data, "clients", 0, "status") != "CLIENT_STATUS_LIVE" || field(t, data, "clients", 0, "repoName") != "tehomio/tevel" {
		t.Fatalf("after register %s %s", ev, data)
	}
	fc.pushState(&hubpb.RepoState{ClosedThisSession: []string{"tevel-9"}})
	ev, data := events.next(t)
	var se struct {
		ClientID string `json:"clientId"`
		State    struct {
			ClosedThisSession []string `json:"closedThisSession"`
		} `json:"state"`
	}
	if ev != "state" || json.Unmarshal([]byte(data), &se) != nil || se.ClientID != fc.id() || len(se.State.ClosedThisSession) != 1 {
		t.Fatalf("after push %s %s", ev, data)
	}
	fc.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalsChanged{TerminalsChanged: &hubpb.TerminalsChanged{}}})
	if ev, data := events.next(t); ev != "terminals" || data != `{"clientId":"`+fc.id()+`"}` {
		t.Fatalf("after terminals change %s %s", ev, data)
	}
}

func TestTerminalAttachRelaysBytesOverWebSocket(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	fc := newFakeClient(t, srv, dial(t, base), registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		if a := req.GetTerminalAttach(); a != nil {
			if a.GetTerminal() == "missing" {
				return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, Message: "no such terminal"}}}
			}
			return &hubpb.Reply{Result: &hubpb.Reply_TerminalAttach{TerminalAttach: &hubpb.TerminalAttachResult{}}}
		}
		return nil
	})
	attach := base + "/api/v1/clients/" + fc.id() + "/terminals/attach?machine=m1&cols=80&rows=24&terminal="
	upgradeReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, attach+"missing", nil)
	upgradeReq.Header.Set("Connection", "Upgrade")
	upgradeReq.Header.Set("Upgrade", "websocket")
	upgradeReq.Header.Set("Origin", base)
	missing, err := http.DefaultClient.Do(upgradeReq)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(missing.Body)
	_ = missing.Body.Close()
	if code, body := missing.StatusCode, string(b); code != http.StatusNotFound || field(t, body, "error") != "not-found" || field(t, body, "message") != "no such terminal" {
		t.Fatalf("missing terminal = %d %s", code, body)
	}
	recv(t, fc.requests)
	if code := getWithOrigin(t, base+"/api/v1/clients/"+fc.id()+"/terminals/attach?machine=m1&terminal=t1&cols=0&rows=24", base); code != http.StatusBadRequest {
		t.Fatalf("cols=0 = %d, want 400", code)
	}

	if code := getWithOrigin(t, attach+"t1", base); code != http.StatusBadRequest {
		t.Fatalf("attach without upgrade = %d, want 400", code)
	}
	ws, err := websocket.Dial("ws"+strings.TrimPrefix(attach, "http")+"t1", "", base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	a := recv(t, fc.requests).GetTerminalAttach()
	if a.GetMachine() != "m1" || a.GetTerminal() != "t1" || a.GetCols() != 80 || a.GetRows() != 24 || a.GetStreamId() == "" {
		t.Fatalf("client got attach %v", a)
	}

	if err := websocket.Message.Send(ws, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	if in := recv(t, fc.data); in.GetStreamId() != a.GetStreamId() || string(in.GetData()) != "ls\n" {
		t.Fatalf("client got input %v", in)
	}
	if err := websocket.Message.Send(ws, `{"type":"resize","cols":100,"rows":40}`); err != nil {
		t.Fatal(err)
	}
	if rs := recv(t, fc.resizes); rs.GetCols() != 100 || rs.GetRows() != 40 {
		t.Fatalf("client got resize %v", rs)
	}

	fc.terminalOutput(a.GetStreamId(), []byte("file.txt\n"))
	var out []byte
	if err := websocket.Message.Receive(ws, &out); err != nil || string(out) != "file.txt\n" {
		t.Fatalf("browser got %q, %v", out, err)
	}
	fc.terminalExit(a.GetStreamId(), "exited", 3)
	var closed string
	if err := websocket.Message.Receive(ws, &closed); err != nil || closed != `{"type":"closed","reason":"exited","exitCode":3}` {
		t.Fatalf("browser got %q, %v", closed, err)
	}
}

func TestUIMountAndHubInfo(t *testing.T) {
	ui := fstest.MapFS{
		"index.html":    {Data: []byte("<html>hub</html>")},
		"assets/app.js": {Data: []byte("console.log(1)")},
	}
	_, base := startServer(t, Options{AllowUnauthenticated: true, ServerVersion: "1.0.0", MinVersion: "0.5.0", UI: ui})
	for path, want := range map[string]string{"/": "<html>hub</html>", "/terminals": "<html>hub</html>", "/assets/app.js": "console.log(1)"} {
		if code, _, body := get(t, base+path); code != http.StatusOK || body != want {
			t.Errorf("GET %s = %d %q, want %q", path, code, body, want)
		}
	}
	for _, p := range []string{"/missing.js", "/assets/nonexistent.foo", "/assets/nope", "/favicon.ico"} {
		if code, _, _ := get(t, base+p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	for _, p := range []string{"/supervisors/arinn-desktop.dhcp.internal.rinn.io", "/repos/c1/beads/lotan-64ns.1"} {
		code, hdr, body := get(t, base+p)
		if code != http.StatusOK || body != "<html>hub</html>" || hdr.Get("Cache-Control") != "no-cache" {
			t.Errorf("GET %s = %d %q (Cache-Control %q), want index.html no-cache", p, code, body, hdr.Get("Cache-Control"))
		}
	}
	if code, _, body := get(t, base+"/api/v1/nope"); code != http.StatusNotFound || !strings.Contains(body, "unknown API route") {
		t.Errorf("unknown API route = %d %s", code, body)
	}
	if _, _, body := get(t, base+"/api/v1/hub"); field(t, body, "minVersion") != "0.5.0" || field(t, body, "staleAfter") != "30s" {
		t.Errorf("hub info %s", body)
	}

	_, bare := startServer(t, Options{AllowUnauthenticated: true})
	if code, _, body := get(t, bare+"/"); code != http.StatusOK || !strings.Contains(body, "No dashboard bundle") {
		t.Errorf("placeholder UI = %d %q", code, body)
	}
}

func TestSupervisorHTTPAndSSE(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true, ServerVersion: "1.0.0"})

	// Validation: missing supervisorId and oversized statusText are rejected.
	if code, _ := post(t, base+"/api/v1/supervisors/heartbeat", `{"host":"host-1"}`); code != http.StatusBadRequest {
		t.Fatalf("missing supervisorId = %d, want 400", code)
	}
	tooLong := strings.Repeat("a", maxSupervisorStatusBytes+1)
	if code, _ := post(t, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"s1","statusText":"`+tooLong+`"}`); code != http.StatusBadRequest {
		t.Fatalf("oversized statusText = %d, want 400", code)
	}

	// Subscribe to SSE before heartbeating so we see the live update.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events := sseReader{bufio.NewScanner(resp.Body)}
	_, _ = events.next(t) // hub
	_, _ = events.next(t) // clients
	if ev, data := events.next(t); ev != "supervisors" || len(field(t, data, "supervisors").([]any)) != 0 {
		t.Fatalf("initial supervisors event = %s %s", ev, data)
	}

	// Heartbeat creates the supervisor and broadcasts on SSE.
	code, body := post(t, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"sup-1","host":"box-a","statusText":"watching 2 repos","terminalClientId":"cid-1","terminalId":"term-1"}`)
	if code != http.StatusOK || field(t, body, "status") != "SUPERVISOR_STATUS_LIVE" || field(t, body, "terminalMachine") != "local" {
		t.Fatalf("heartbeat = %d %s", code, body)
	}
	if ev, data := events.next(t); ev != "supervisors" || field(t, data, "supervisors", 0, "supervisorId") != "sup-1" || field(t, data, "supervisors", 0, "statusText") != "watching 2 repos" {
		t.Fatalf("sse after heartbeat = %s %s", ev, data)
	}

	// GET /api/v1/supervisors returns the registered supervisor.
	if code, _, body := get(t, base+"/api/v1/supervisors"); code != http.StatusOK || field(t, body, "supervisors", 0, "host") != "box-a" {
		t.Fatalf("GET supervisors = %d %s", code, body)
	}

	// DELETE removes it and broadcasts an empty list.
	delReq, _ := http.NewRequestWithContext(context.Background(), http.MethodDelete, base+"/api/v1/supervisors/sup-1", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE supervisor = %d, want 204", delResp.StatusCode)
	}
	if ev, data := events.next(t); ev != "supervisors" || len(field(t, data, "supervisors").([]any)) != 0 {
		t.Fatalf("sse after delete = %s %s", ev, data)
	}
}
