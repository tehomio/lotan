package throttle

import (
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Open readability episodes survive a restart
func TestFoldAccountEpisodes(t *testing.T) {
	since := t0.Add(-time.Hour)
	later := t0.Add(time.Hour)
	ev := func(name string, ts time.Time, d map[string]any) events.Event {
		return events.Event{Run: "_usage", Event: name, Data: d, TS: events.FormatTS(ts)}
	}
	unreadable := func(account, kind string, s time.Time) events.Event {
		return ev(EvAccountUnreadable, t0, map[string]any{"account": account, "kind": kind, "since": events.FormatTS(s)})
	}
	readable := func(account string) events.Event {
		return ev(EvAccountReadable, t0, map[string]any{"account": account})
	}

	t.Run("unreadable opens an episode", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("a", "token_expired", since)})
		want := map[string]UnreadableEpisode{"a": {Kind: "token_expired", Since: since}}
		if !reflect.DeepEqual(st.Unreadable, want) {
			t.Fatalf("%+v want %+v", st.Unreadable, want)
		}
	})
	t.Run("second unreadable keeps the first", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("a", "token_expired", since), unreadable("a", "other", later)})
		want := map[string]UnreadableEpisode{"a": {Kind: "token_expired", Since: since}}
		if !reflect.DeepEqual(st.Unreadable, want) {
			t.Fatalf("%+v want %+v", st.Unreadable, want)
		}
	})
	t.Run("readable closes the episode", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("a", "k", since), readable("a")})
		if st.Unreadable != nil {
			t.Fatalf("%+v", st.Unreadable)
		}
	})
	t.Run("readable keeps other accounts", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("a", "k", since), unreadable("b", "k", since), readable("a")})
		want := map[string]UnreadableEpisode{"b": {Kind: "k", Since: since}}
		if !reflect.DeepEqual(st.Unreadable, want) {
			t.Fatalf("%+v want %+v", st.Unreadable, want)
		}
	})
	t.Run("readable for an unknown account is a no-op", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("a", "k", since), readable("zzz")})
		if len(st.Unreadable) != 1 {
			t.Fatalf("%+v", st.Unreadable)
		}
		if st := Fold([]events.Event{readable("zzz")}); st.Unreadable != nil {
			t.Fatalf("%+v", st.Unreadable)
		}
	})
	t.Run("empty account is ignored", func(t *testing.T) {
		st := Fold([]events.Event{unreadable("", "k", since), readable("")})
		if st.Unreadable != nil {
			t.Fatalf("%+v", st.Unreadable)
		}
		st = Fold([]events.Event{unreadable("a", "k", since), readable("")})
		if len(st.Unreadable) != 1 {
			t.Fatalf("%+v", st.Unreadable)
		}
	})
	t.Run("unparsable since falls back to the record timestamp", func(t *testing.T) {
		e := ev(EvAccountUnreadable, later, map[string]any{"account": "a", "kind": "k", "since": "nonsense"})
		st := Fold([]events.Event{e})
		if got := st.Unreadable["a"].Since; !got.Equal(later) {
			t.Fatalf("since %v want %v", got, later)
		}
	})
	t.Run("folding further never mutates an earlier state's map", func(t *testing.T) {
		s1 := Fold([]events.Event{unreadable("a", "k", since)})
		snapshot := map[string]UnreadableEpisode{"a": {Kind: "k", Since: since}}
		s2 := s1 // shares the Unreadable map with s1
		foldAccountUnreadable(&s2, map[string]any{"account": "b", "kind": "k", "since": events.FormatTS(since)}, t0)
		if !reflect.DeepEqual(s1.Unreadable, snapshot) {
			t.Fatalf("unreadable fold mutated earlier map: %+v", s1.Unreadable)
		}
		s3 := s1
		foldAccountReadable(&s3, map[string]any{"account": "a"}, t0)
		if !reflect.DeepEqual(s1.Unreadable, snapshot) {
			t.Fatalf("readable fold mutated earlier map: %+v", s1.Unreadable)
		}
	})
}
