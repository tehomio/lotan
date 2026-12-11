package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

func testEvent() Event {
	return Event{Kind: KindAsk, Repo: "r", RunID: "bead-1", BeadID: "bead-1", Title: "Question", Summary: `it's "quoted" & <b>`, Timestamp: time.Unix(0, 0)}
}

func cfgWith(mutate func(*config.Notifications)) config.Notifications {
	c := config.DefaultNotifications()
	mutate(&c)
	return c
}

type recorded struct {
	argv  []string
	stdin string
}

func recordingDispatcher(cfg config.Notifications, goos string, stderr io.Writer) (*Dispatcher, *[]recorded) {
	var mu sync.Mutex
	var calls []recorded
	d := New(cfg, stderr)
	d.goos = goos
	d.run = func(_ context.Context, argv []string, stdin []byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, recorded{slices.Clone(argv), string(stdin)})
		return nil
	}
	return d, &calls
}

func TestNotifyDesktopPassesTextAsArgvNeverScriptSource(t *testing.T) {
	event := testEvent()
	event.Title = `"; do shell script "touch /tmp/pwn" --`
	d, calls := recordingDispatcher(cfgWith(func(c *config.Notifications) { c.Desktop = true }), "darwin", nil)
	d.Send(context.Background(), event)
	if len(*calls) != 1 {
		t.Fatalf("calls = %v", *calls)
	}
	argv := (*calls)[0].argv
	if argv[0] != "osascript" {
		t.Fatalf("argv = %q", argv)
	}
	for i, a := range argv {
		if a == "-e" && strings.Contains(argv[i+1], "pwn") {
			t.Fatalf("event text spliced into script: %q", argv[i+1])
		}
	}
	if !strings.HasPrefix(argv[len(argv)-2], "shachar: ") {
		t.Fatalf("title argument = %q", argv[len(argv)-2])
	}

	d, calls = recordingDispatcher(cfgWith(func(c *config.Notifications) { c.Desktop = true }), "linux", nil)
	d.Send(context.Background(), testEvent())
	if got := (*calls)[0].argv; got[0] != "notify-send" || !slices.Contains(got, "--") {
		t.Fatalf("linux argv = %q", got)
	}
}

func TestNotifyFiltersUnselectedEvents(t *testing.T) {
	d, calls := recordingDispatcher(cfgWith(func(c *config.Notifications) {
		c.Desktop = true
		c.Events = []string{KindParked}
	}), "linux", nil)
	d.Send(context.Background(), testEvent())
	if len(*calls) != 0 {
		t.Fatalf("unselected event delivered: %v", *calls)
	}
}

func TestNotifyWebhookFormatsAndEnvPreferred(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	var contentTypes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		bodies = append(bodies, m)
		contentTypes = append(contentTypes, r.Header.Get("Content-Type"))
		mu.Unlock()
	}))
	defer srv.Close()
	t.Setenv("NOTIFY_TEST_HOOK", srv.URL)

	for _, format := range []string{"slack", "teams", "json"} {
		bodies = nil
		d := New(cfgWith(func(c *config.Notifications) {
			c.WebhookURL = "https://hooks.invalid/never-used"
			c.WebhookURLEnv = "NOTIFY_TEST_HOOK"
			c.WebhookFormat = format
		}), nil)
		d.Send(context.Background(), testEvent())
		if len(bodies) != 1 || contentTypes[0] != "application/json" {
			t.Fatalf("%s: bodies = %v", format, bodies)
		}
		b := bodies[0]
		switch format {
		case "slack":
			if text, _ := b["text"].(string); !strings.Contains(text, "&lt;b&gt;") || len(b) != 1 {
				t.Fatalf("slack body = %v", b)
			}
		case "teams":
			if b["@type"] != "MessageCard" {
				t.Fatalf("teams body = %v", b)
			}
		default:
			if b["schema"] != Schema || b["kind"] != "ask" || b["run_id"] != "bead-1" {
				t.Fatalf("json body = %v", b)
			}
		}
	}
}

func TestNotifyWebhookRefusesRedirectAndLeaksNothing(t *testing.T) {
	var hit bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	secretURL := srv.URL + "/services/SECRET-TOKEN"

	var stderr bytes.Buffer
	d := New(cfgWith(func(c *config.Notifications) { c.WebhookURL = secretURL }), &stderr)
	d.Send(context.Background(), testEvent())
	if hit {
		t.Fatal("redirect was followed")
	}
	if !strings.Contains(stderr.String(), "webhook") || strings.Contains(stderr.String(), "SECRET-TOKEN") || strings.Contains(stderr.String(), srv.URL) {
		t.Fatalf("diagnostic = %q", stderr.String())
	}
	if strings.Count(stderr.String(), "\n") != 1 {
		t.Fatalf("want exactly one diagnostic line, got %q", stderr.String())
	}

	// A connection failure's *url.Error holds the URL; it must not be printed.
	srv.Close()
	stderr.Reset()
	d.Send(context.Background(), testEvent())
	if strings.Contains(stderr.String(), "SECRET-TOKEN") || strings.Contains(stderr.String(), "127.0.0.1") {
		t.Fatalf("diagnostic leaks URL: %q", stderr.String())
	}
}

func TestNotifyWebhookRefusesPlainHTTPToRemoteHost(t *testing.T) {
	var stderr bytes.Buffer
	d := New(cfgWith(func(c *config.Notifications) { c.WebhookURL = "http://hooks.example.com/SECRET-TOKEN" }), &stderr)
	d.Send(context.Background(), testEvent())
	if !strings.Contains(stderr.String(), "https") || strings.Contains(stderr.String(), "SECRET-TOKEN") {
		t.Fatalf("diagnostic = %q", stderr.String())
	}
}

func TestNotifyIsBoundedAndNeverFatal(t *testing.T) {
	d := New(cfgWith(func(c *config.Notifications) { c.Command = []string{"hang"} }), io.Discard)
	d.run = func(ctx context.Context, _ []string, _ []byte) error {
		<-ctx.Done()
		return ctx.Err()
	}
	var stderr bytes.Buffer
	d.stderr = &stderr
	start := time.Now()
	d.Send(context.Background(), testEvent())
	if elapsed := time.Since(start); elapsed > Timeout+2*time.Second {
		t.Fatalf("Send took %v", elapsed)
	}
	if !strings.Contains(stderr.String(), "command (timed out)") {
		t.Fatalf("diagnostic = %q", stderr.String())
	}

	d.run = func(context.Context, []string, []byte) error { panic("boom") }
	d.Send(context.Background(), testEvent())
}

func TestNotifyCommandReceivesJSONOnStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	out := filepath.Join(t.TempDir(), "stdin.json")
	d := New(cfgWith(func(c *config.Notifications) { c.Command = []string{"sh", "-c", `cat > "$1"`, "sh", out} }), nil)
	d.Send(context.Background(), testEvent())
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("stdin %q: %v", raw, err)
	}
	if got["schema"] != Schema || got["kind"] != "ask" || got["summary"] != testEvent().Summary {
		t.Fatalf("stdin = %v", got)
	}
}
