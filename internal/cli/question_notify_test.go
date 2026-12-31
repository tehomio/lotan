package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notifyConfig writes an explicit --config layer with a [notifications] table.
func notifyConfig(t *testing.T, repo, webhookURL string) options {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify.toml")
	body := "[notifications]\nwebhook_url = \"" + webhookURL + "\"\nwebhook_format = \"json\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := questionOptions(repo)
	opts.config = path
	return opts
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#Non-fatal async notification hooks
func TestQuestionAskDispatchesNotification(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("LOTAN_RUN", "bead-9")
	got := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	defer srv.Close()
	repo := t.TempDir()
	opts := notifyConfig(t, repo, srv.URL)

	var stdout, stderr bytes.Buffer
	if code := runAskSubcommand([]string{"--question", "ship it?", "--no-wait"}, opts, &stdout, &stderr); code != exitOK {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	select {
	case m := <-got:
		if m["kind"] != "ask" || m["run_id"] != "bead-9" || !strings.Contains(m["summary"].(string), "ship it?") {
			t.Fatalf("notification = %v", m)
		}
	default:
		t.Fatal("no notification delivered before ask returned")
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#Non-fatal async notification hooks
func TestQuestionAskSurvivesNotificationFailure(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("LOTAN_RUN", "bead-9")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	url := srv.URL + "/SECRET-TOKEN"
	defer srv.Close()
	repo := t.TempDir()
	opts := notifyConfig(t, repo, url)

	var stdout, stderr bytes.Buffer
	if code := runAskSubcommand([]string{"--question", "still recorded?", "--no-wait"}, opts, &stdout, &stderr); code != exitOK {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) == "" {
		t.Fatal("question id not printed")
	}
	record := rawQuestionEvent(t, opts, "bead-9")
	if rawString(t, record, "run") != "bead-9" {
		t.Fatalf("question not recorded: %s", record)
	}
	if !strings.Contains(stderr.String(), "notification not delivered") || strings.Contains(stderr.String(), "SECRET-TOKEN") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
