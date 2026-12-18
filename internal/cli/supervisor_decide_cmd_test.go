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
	"testing"
	"time"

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

func TestSupervisorHelpListsDecideVerbs(t *testing.T) {
	_, out, _ := runCapture(t, "supervisor", "--help")
	for _, want := range []string{"supervisor approve|reject", "supervisor answer --client"} {
		if !strings.Contains(out, want) {
			t.Errorf("supervisor --help lacks %q:\n%s", want, out)
		}
	}
	_, root, _ := runCapture(t, "--help")
	if !strings.Contains(root, "approve|reject|answer") {
		t.Errorf("root --help does not name approve|reject|answer:\n%s", root)
	}
}
