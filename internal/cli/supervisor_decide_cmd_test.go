package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

type decideSink struct{ got chan supervisorrun.Input }

func (s *decideSink) Send(_ context.Context, in supervisorrun.Input) error {
	s.got <- in
	return nil
}

// startDecideSupervisor serves a real attach socket under a short private HOME
// with approval a1 pending, and returns the sink recording what reaches the runner.
func startDecideSupervisor(t *testing.T, id string) *decideSink {
	t.Helper()
	home, err := os.MkdirTemp("", "lsd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	store := supervisorrun.NewStore(home)
	if _, err := store.Update(func(s *supervisorrun.RuntimeState) {
		s.PendingApprovals = []supervisorrun.ApprovalRecord{{ID: "a1"}}
	}); err != nil {
		t.Fatal(err)
	}
	sink := &decideSink{got: make(chan supervisorrun.Input, 4)}
	srv, err := supervisorrun.NewAttachServer(supervisorrun.AttachConfig{
		Home: home, SupervisorID: id, Feed: supervisorrun.NewFeed(), Store: store, Logf: t.Logf,
		Dispatcher: &supervisorrun.Dispatcher{Sink: sink, Store: store},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve = %v", err)
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if fi, err := os.Lstat(srv.SocketPath()); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return sink
		}
	}
	t.Fatal("attach socket never appeared")
	return nil
}

func TestSupervisorApproveRejectOverAttachSocket(t *testing.T) {
	const id = "sup-d"
	sink := startDecideSupervisor(t, id)

	code, out, errOut := runCapture(t, "supervisor", "approve", "--note", "ok", "a1", "--id", id)
	if code != exitOK || out != "approved a1\n" || errOut != "" {
		t.Fatalf("approve = %d stdout=%q stderr=%q", code, out, errOut)
	}
	in := <-sink.got
	if in.Kind != supervisorrun.InputApproval || in.ApprovalID != "a1" || in.Decision != "approve" || in.Text != "ok" {
		t.Fatalf("approve input = %+v", in)
	}

	code, out, _ = runCapture(t, "--json", "supervisor", "reject", "--id", id, "a1")
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != exitOK ||
		doc["schema"] != supervisorDecideSchema || doc["verb"] != "reject" || doc["approval_id"] != "a1" || doc["decision"] != "reject" {
		t.Fatalf("reject --json = %d %q (%v)", code, out, err)
	}
	if in := <-sink.got; in.Decision != "reject" {
		t.Fatalf("reject input = %+v", in)
	}

	if code, _, errOut := runCapture(t, "supervisor", "approve", "--id", id, "nope"); code != exitError || !strings.Contains(errOut, "unknown approval") {
		t.Fatalf("approve nope = %d stderr=%q, want exit %d naming the unknown approval", code, errOut, exitError)
	}
}

func TestSupervisorApproveRefusals(t *testing.T) {
	t.Setenv("HOME", fitHome(t))
	if code, _, errOut := runCapture(t, "supervisor", "approve", "--id", "absent", "a1"); code != exitError || !strings.Contains(errOut, "supervisor run --id absent") {
		t.Fatalf("no socket = %d stderr=%q, want exit %d naming `supervisor run`", code, errOut, exitError)
	}
	for _, argv := range [][]string{
		{"supervisor", "approve"},
		{"supervisor", "reject", "--note", "x"},
		{"supervisor", "approve", "a1", "a2"},
	} {
		if code, _, errOut := runCapture(t, argv...); code != exitUsage || errOut == "" {
			t.Fatalf("%v = %d stderr=%q, want exit %d", argv, code, errOut, exitUsage)
		}
	}
}

func TestSupervisorAnswerRelaysThroughHub(t *testing.T) {
	var path, auth string
	var body map[string]string
	status := http.StatusNoContent
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		body = nil
		_ = json.Unmarshal(raw, &body)
		w.WriteHeader(status)
	}))
	defer ts.Close()
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)

	code, out, errOut := runCapture(t, "supervisor", "answer", "--client", "c1", "--run", "run-1", "--question-id", "q1", "--answer", "yes")
	if code != exitOK || out != "answered run-1/q1\n" || errOut != "" {
		t.Fatalf("answer = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if path != "/api/v1/clients/c1/answers" || auth != "Bearer "+supervisorTestToken ||
		body["run"] != "run-1" || body["questionId"] != "q1" || body["text"] != "yes" {
		t.Fatalf("hub saw path=%q auth set=%t body=%v", path, auth != "", body)
	}

	// An omitted --run is the scheduler journal.
	if code, out, _ := runCapture(t, "supervisor", "answer", "--client", "c1", "--question-id", "q2", "--answer", "no"); code != exitOK ||
		body["run"] != "_scheduler" || out != "answered _scheduler/q2\n" {
		t.Fatalf("answer without --run = %d %q body=%v", code, out, body)
	}

	status = http.StatusInternalServerError
	if code, _, errOut := runCapture(t, "supervisor", "answer", "--client", "c1", "--question-id", "q1", "--answer", "yes"); code != exitError || !strings.Contains(errOut, "HTTP 500") {
		t.Fatalf("hub 500 = %d stderr=%q", code, errOut)
	}
}

func TestSupervisorAnswerRefusals(t *testing.T) {
	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")

	writeHubConfig(t, addr, false)
	if code, _, errOut := runCapture(t, "supervisor", "answer", "--client", "c1", "--question-id", "q1", "--answer", "x"); code != exitError || !strings.Contains(errOut, "[server]") {
		t.Fatalf("disabled hub = %d stderr=%q", code, errOut)
	}

	writeHubConfig(t, addr, true)
	for _, argv := range [][]string{
		{"--question-id", "q1", "--answer", "x"},
		{"--client", "c1", "--answer", "x"},
		{"--client", "c1", "--question-id", "q1"},
		{"--client", "c1", "--question-id", "q1", "--answer", strings.Repeat("a", supervisorAnswerMaxBytes+1)},
		{"--client", "c1", "--question-id", "q1", "--answer", "x", "--run", "../escape"},
	} {
		if code, _, errOut := runCapture(t, append([]string{"supervisor", "answer"}, argv...)...); code != exitUsage || errOut == "" {
			t.Fatalf("answer %.60v = %d stderr=%.80q, want exit %d", argv, code, errOut, exitUsage)
		}
	}
	if calls != 0 {
		t.Fatalf("hub saw %d requests from refused or disabled answers, want 0", calls)
	}
}

func seedAnsweredQuestionEscalation(t *testing.T, home, qid string) string {
	t.Helper()
	ctx := context.Background()
	es := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	rec, _, err := es.Record(ctx, supervisorrun.EscalationFields{
		Flow: supervisorrun.QuestionWakeFlow, Kind: "worker-question",
		Repo: "o/r", Target: qid, Summary: "worker asked a question",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, rec.ID, "yes", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	return rec.ID
}

func TestSupervisorAnswerInRuntimeRefusesAdminOnlyAndReopensOnHubRefusal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stateStatus int
		questions   []*hubpb.QuestionView
		promptAdmin bool
		wantReopen  bool
	}{
		{
			name:        "admin-only question refused before relay even with admin-token fallback",
			stateStatus: http.StatusOK,
			questions:   []*hubpb.QuestionView{{Run: "run-1", QuestionId: "q-admin", Question: "deploy?", AdminOnly: true}},
			wantReopen:  true,
		},
		{
			name:        "prompt pane admin-only overrides hub state false",
			stateStatus: http.StatusOK,
			questions:   []*hubpb.QuestionView{{Run: "run-1", QuestionId: "q-admin", Question: "deploy?", AdminOnly: false}},
			promptAdmin: true,
			wantReopen:  true,
		},
		{
			name:        "hub state 500 fails closed with admin-token fallback",
			stateStatus: http.StatusInternalServerError,
		},
		{
			name:        "missing question in hub state fails closed with admin-token fallback",
			stateStatus: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var answerPosts int
			state := &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
				Questions: tc.questions,
			}}}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/clients/c1/state":
					if tc.stateStatus != http.StatusOK {
						w.WriteHeader(tc.stateStatus)
						return
					}
					raw, err := protojson.Marshal(state)
					if err != nil {
						t.Error(err)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(raw)
				case "/api/v1/clients/c1/answers":
					answerPosts++
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			// writeHubConfig configures only token_file (admin-token fallback, no supervisor_token_file).
			home := writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)
			t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
			if tc.promptAdmin {
				if _, err := supervisorrun.NewStore(home).Update(func(s *supervisorrun.RuntimeState) {
					s.PromptPanes = map[string]supervisorrun.PromptPaneRecord{
						"q-admin": {QuestionID: "q-admin", AdminOnly: true},
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			var escID string
			if tc.wantReopen {
				escID = seedAnsweredQuestionEscalation(t, home, "q-admin")
			}

			code, _, errOut := runCapture(t, "supervisor", "answer", "--client", "c1", "--run", "run-1", "--question-id", "q-admin", "--answer", "yes")
			if code != exitError {
				t.Fatalf("code=%d stderr=%q, want exit %d", code, errOut, exitError)
			}
			if answerPosts != 0 {
				t.Fatalf("hub received %d answer POSTs, want 0", answerPosts)
			}
			if tc.wantReopen {
				st, err := supervisorrun.NewStore(home).Load()
				if err != nil {
					t.Fatal(err)
				}
				if len(st.Escalations) != 1 || st.Escalations[0].ID != escID ||
					st.Escalations[0].Disposition != supervisorrun.EscalationDispositionNeedsDecision ||
					st.Escalations[0].WhatChanged == "" {
					t.Fatalf("escalation after pre-relay refusal = %+v, want reopened needs_decision with what_changed", st.Escalations)
				}
			}
		})
	}

	for _, tc := range []struct {
		name            string
		status          int
		errCode         string
		errMsg          string
		postAnswerState string // "pending", "gone", or "error"
		wantReopen      bool
	}{
		{"409 refused while still pending reopens", http.StatusConflict, "refused", "hub reply", "pending", true},
		{"403 forbidden while still pending reopens", http.StatusForbidden, "forbidden", "hub reply", "pending", true},
		{"409 refused when state re-read fails reopens", http.StatusConflict, "refused", "hub reply", "error", true},
		{"409 refused when no longer pending does not reopen", http.StatusConflict, "refused", "question is not pending", "gone", false},
		{"409 client-offline does not reopen", http.StatusConflict, "client-offline", "hub reply", "pending", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pendingState := &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
				Questions: []*hubpb.QuestionView{{Run: "run-1", QuestionId: "q1", Question: "continue?", AdminOnly: false}},
			}}}
			emptyState := &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{}}}
			var answered atomic.Bool
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/clients/c1/state":
					st := pendingState
					if answered.Load() {
						switch tc.postAnswerState {
						case "error":
							http.Error(w, "state unavailable", http.StatusInternalServerError)
							return
						case "gone":
							st = emptyState
						}
					}
					raw, _ := protojson.Marshal(st)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(raw)
				case "/api/v1/clients/c1/answers":
					answered.Store(true)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.errCode, "message": tc.errMsg})
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			home := writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)
			t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
			escID := seedAnsweredQuestionEscalation(t, home, "q1")

			code, _, errOut := runCapture(t, "supervisor", "answer", "--client", "c1", "--run", "run-1", "--question-id", "q1", "--answer", "yes")
			if code != exitError {
				t.Fatalf("code=%d stderr=%q, want exit %d", code, errOut, exitError)
			}
			st, err := supervisorrun.NewStore(home).Load()
			if err != nil {
				t.Fatal(err)
			}
			wantDisp := supervisorrun.EscalationDispositionAnswered
			if tc.wantReopen {
				wantDisp = supervisorrun.EscalationDispositionNeedsDecision
			}
			if len(st.Escalations) != 1 || st.Escalations[0].ID != escID || st.Escalations[0].Disposition != wantDisp {
				t.Fatalf("escalation = %+v, want disposition %q", st.Escalations, wantDisp)
			}
			if tc.wantReopen && st.Escalations[0].WhatChanged == "" {
				t.Fatalf("reopened escalation has empty what_changed: %+v", st.Escalations[0])
			}
		})
	}
}
