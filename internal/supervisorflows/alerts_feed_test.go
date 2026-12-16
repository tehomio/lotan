package supervisorflows

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// helperEnv selects the re-exec helper mode in TestMain; the test binary
// stands in for the configured command.
const helperEnv = "LOTAN_ALERTS_FEED_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "feed":
		// Echo the cursor the command saw so the test can check it.
		fmt.Printf(`{"schema":%q,"cursor":%q,"channels":[{"id":"ch-1","name":"alerts-prod"}],"messages":[{"id":"msg-1","channel_id":"ch-1","title":"lag","state":"firing"}]}`,
			AlertsFeedSchema, "after:"+os.Getenv("LOTAN_ALERTS_SINCE"))
		os.Exit(0)
	case "huge":
		// A valid feed document whose size alone exceeds the body cap.
		fmt.Printf(`{"schema":%q,"cursor":"%s"}`,
			AlertsFeedSchema, strings.Repeat("y", alertsFeedBodyCap))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const feedBody = `{"schema":"lotan.supervisor.alerts.feed/v1","cursor":"c2","channels":[{"id":"ch-1","name":"alerts-prod"}],"messages":[{"id":"msg-991","channel_id":"ch-1","title":"lag","state":"firing"}]}`

func TestHTTPFeedSendsBearerFromEnvAndSinceCursor(t *testing.T) {
	t.Setenv("ALERTS_TOKEN", "s3cret-token")
	var gotAuth, gotSince, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotSince = r.URL.Query().Get("since")
		_, _ = fmt.Fprint(w, feedBody)
	}))
	defer srv.Close()

	feed, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "http", Endpoint: srv.URL + "/feed", CredentialEnv: "ALERTS_TOKEN",
	}, "c1")
	if err != nil {
		t.Fatalf("PollAlertsFeed: %v", err)
	}
	if gotAuth != "Bearer s3cret-token" {
		t.Errorf("Authorization = %q, want bearer token from ALERTS_TOKEN", gotAuth)
	}
	if gotSince != "c1" {
		t.Errorf("since = %q, want c1", gotSince)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept = %q, want application/json", gotAccept)
	}
	if feed.Cursor != "c2" || len(feed.Channels) != 1 || len(feed.Messages) != 1 || feed.Messages[0].ID != "msg-991" {
		t.Errorf("feed = %+v, want normalized cursor, channel and message", feed)
	}
}

func TestHTTPFeedRejectsSchemaMismatchAndOversizeBody(t *testing.T) {
	cases := map[string]string{
		"schema": `{"schema":"other/v1","cursor":"x"}`,
		"huge":   `{"schema":"lotan.supervisor.alerts.feed/v1","cursor":"` + strings.Repeat("y", alertsFeedBodyCap) + `"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			_, err := PollAlertsFeed(context.Background(), config.AlertSource{
				Transport: "http", Endpoint: srv.URL,
			}, "")
			if err == nil {
				t.Fatal("PollAlertsFeed succeeded, want an error")
			}
		})
	}
}

func TestHTTPFeedErrorNeverCarriesToken(t *testing.T) {
	const token = "tok-must-not-leak"
	t.Setenv("ALERTS_TOKEN", token)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "http", Endpoint: srv.URL, CredentialEnv: "ALERTS_TOKEN",
	}, "")
	if err == nil {
		t.Fatal("PollAlertsFeed succeeded on HTTP 401, want an error")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("error %q carries the token", err)
	}
}

func TestCommandFeedGetsSinceEnvAndParsesStdout(t *testing.T) {
	t.Setenv(helperEnv, "feed")
	feed, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "command", Command: []string{os.Args[0]},
	}, "c1")
	if err != nil {
		t.Fatalf("PollAlertsFeed: %v", err)
	}
	if feed.Cursor != "after:c1" {
		t.Errorf("cursor = %q, want after:c1 (LOTAN_ALERTS_SINCE)", feed.Cursor)
	}
	if len(feed.Channels) != 1 || feed.Channels[0].Name != "alerts-prod" || len(feed.Messages) != 1 {
		t.Errorf("feed = %+v, want one channel and one message", feed)
	}
}

func TestCommandFeedRejectsOversizeStdout(t *testing.T) {
	t.Setenv(helperEnv, "huge")
	_, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "command", Command: []string{os.Args[0]},
	}, "")
	if err == nil {
		t.Fatal("PollAlertsFeed succeeded on oversize stdout, want an error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %v, want the stdout cap error (exceeds)", err)
	}
}
