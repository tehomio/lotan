package journal

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func TestObserverPanicLineEscapesControlsAndCapsLength(t *testing.T) {
	var buf bytes.Buffer
	old := stderr
	stderr = &buf
	t.Cleanup(func() { stderr = old; SetObserver(nil) })
	SetObserver(func(string, events.Event) {
		panic("a\rb\x1b[31mc\x00d\u202ee" + strings.Repeat("Z", 5000))
	})
	path := filepath.Join(t.TempDir(), "x\x1b]0;evil\x07", "journal.jsonl")
	if _, err := Append(path, Entry{Actor: "a", Event: "note", Run: "r"}, observerClock); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("not one line: %q", out)
	}
	for _, r := range strings.TrimSuffix(out, "\n") {
		if r < 0x20 || r == 0x7f || r == 0x202e {
			t.Fatalf("control %U survived: %q", r, out)
		}
	}
	if len(out) > 1000 || strings.Contains(out, strings.Repeat("Z", 300)) {
		t.Fatalf("message not capped: %d bytes", len(out))
	}
	if !strings.Contains(out, "observer panicked") {
		t.Fatalf("stderr = %q", out)
	}
}
