package conductor

import (
	"encoding/json"
	"testing"

	"github.com/tehomio/lotan/internal/health"
)

// The two strings below are what RenderFailure prints. They are asserted WHOLE —
// a substring match would pass for a build that dropped the trailing space
// before the parenthetical, the two-space indents, or the em dash, all of
// which a follower tailing a stream compares byte for byte against what the
// conductor printed live.
const (
	failureWithSince = "TICK FAILED — nothing was reconciled this tick " +
		"(3 failed in this episode, open since 2026-07-28T12:00:00+00:00):\n" +
		"  boom: everything\n" +
		"  the loop is still running; the next tick retries. " +
		"Full traceback on stderr, once per episode."
	failureWithoutSince = "TICK FAILED — nothing was reconciled this tick " +
		"(1 failed in this episode):\n" +
		"  boom\n" +
		"  the loop is still running; the next tick retries. " +
		"Full traceback on stderr, once per episode."
)

func TestRenderFailureNamesTheOpenEpisodeWhenOneIsDated(t *testing.T) {
	got := RenderFailure(health.TickHealth{
		Failures:  3,
		Since:     "2026-07-28T12:00:00+00:00",
		LastError: "boom: everything",
	})
	if got != failureWithSince {
		t.Fatalf("RenderFailure =\n%q\nwant\n%q", got, failureWithSince)
	}
}

func TestRenderFailureOmitsTheSinceClauseEntirelyWhenTheEpisodeHasNoDate(t *testing.T) {
	got := RenderFailure(health.TickHealth{Failures: 1, LastError: "boom"})
	if got != failureWithoutSince {
		t.Fatalf("RenderFailure =\n%q\nwant\n%q", got, failureWithoutSince)
	}
}

// TestFailureDocumentCarriesBothCountersInOrder pins the key SET, the key
// ORDER and the values: the document is both the --json failure and the
// stream's nested report, and an extra key is as much a break as a missing one.
func TestFailureDocumentCarriesBothCountersInOrder(t *testing.T) {
	raw, err := json.Marshal(NewFailureDocument(health.TickHealth{
		Consecutive: 2,
		Since:       "2026-07-28T12:00:00+00:00",
		LastError:   "boom: everything",
		Failures:    5,
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"tick_failed":true,"error":"boom: everything","failures":5,` +
		`"consecutive":2,"failing_since":"2026-07-28T12:00:00+00:00"}`
	if string(raw) != want {
		t.Fatalf("FailureDocument =\n%s\nwant\n%s", raw, want)
	}
}
