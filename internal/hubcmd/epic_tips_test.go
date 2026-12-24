package hubcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubstore"
)

const tipSHA = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"

// newTestEpicTips is an epicTips whose reads answer from results (one per
// read, each released by gate) and whose onReady signals woke.
func newTestEpicTips(t *testing.T, results ...error) (tips *epicTips, gate chan struct{}, woke chan struct{}, clock *time.Time) {
	t.Helper()
	gate, woke = make(chan struct{}), make(chan struct{}, 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reads := 0
	tips = newEpicTips(t.Context(), nil, func() { woke <- struct{}{} }, nil)
	tips.now = func() time.Time { return now }
	tips.read = func(ctx context.Context, _ hubstore.Repo, _ string) (string, error) {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		err := results[reads]
		reads++
		if err != nil {
			return "", err
		}
		return tipSHA, nil
	}
	return tips, gate, woke, &now
}

func TestFinishedEpicTipReadWakesTheDispatcherAndIsServedHoweverLateItsTick(t *testing.T) {
	tips, gate, woke, clock := newTestEpicTips(t, nil, nil)
	repo := hubstore.Repo{HubRepoID: "org/repo"}

	if _, err := tips.Tip(t.Context(), repo, "e-1"); !errors.Is(err, hubdispatch.ErrEpicTipPending) {
		t.Fatalf("first Tip err = %v, want ErrEpicTipPending while the read runs", err)
	}
	gate <- struct{}{}
	<-woke // the read finishing wakes the dispatcher instead of waiting for its next tick

	// The woken tick may run after the TTL; the unserved result is still used
	// rather than holding the slot for another read.
	*clock = clock.Add(2 * epicTipTTL)
	if sha, err := tips.Tip(t.Context(), repo, "e-1"); err != nil || sha != tipSHA {
		t.Fatalf("Tip after the wake = %q, %v; want %q", sha, err, tipSHA)
	}
	if _, err := tips.Tip(t.Context(), repo, "e-1"); !errors.Is(err, hubdispatch.ErrEpicTipPending) {
		t.Fatalf("Tip of a served, expired tip err = %v, want a fresh read (ErrEpicTipPending)", err)
	}
	gate <- struct{}{}
	<-woke
}

func TestFailedEpicTipReadWakesTheDispatcherAndAnswersUnknown(t *testing.T) {
	tips, gate, woke, _ := newTestEpicTips(t, errors.New("mirror broken"))
	repo := hubstore.Repo{HubRepoID: "org/repo"}

	if _, err := tips.Tip(t.Context(), repo, "e-1"); !errors.Is(err, hubdispatch.ErrEpicTipPending) {
		t.Fatalf("first Tip err = %v, want ErrEpicTipPending while the read runs", err)
	}
	gate <- struct{}{}
	<-woke
	for range 2 {
		if sha, err := tips.Tip(t.Context(), repo, "e-1"); err != nil || sha != "" {
			t.Fatalf("Tip after a failed read = %q, %v; want \"\" (not known) without holding a slot", sha, err)
		}
	}
}

func TestEpicTipReadOfAnUnclonedMirrorWarnsNothing(t *testing.T) {
	var buf bytes.Buffer
	notReady := fmt.Errorf("%w: the mirror of org/repo is still being cloned", hubcloseout.ErrMirrorNotReady)
	tips, gate, woke, _ := newTestEpicTips(t, notReady, errors.New("mirror broken"))
	tips.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	repo := hubstore.Repo{HubRepoID: "org/repo"}

	_, _ = tips.Tip(t.Context(), repo, "e-1")
	gate <- struct{}{}
	<-woke
	if buf.Len() != 0 {
		t.Fatalf("a read of a mirror still being cloned warned: %s", buf.String())
	}
	_, _ = tips.Tip(t.Context(), repo, "e-2")
	gate <- struct{}{}
	<-woke
	if !bytes.Contains(buf.Bytes(), []byte("mirror broken")) {
		t.Fatalf("a real read failure did not warn: %q", buf.String())
	}
}

func TestCompletedFirstCloneDropsTheUnknownEpicTipAndWakesTheDispatcher(t *testing.T) {
	notReady := fmt.Errorf("%w: the mirror of org/repo is still being cloned", hubcloseout.ErrMirrorNotReady)
	tips, gate, woke, _ := newTestEpicTips(t, notReady, notReady, nil)
	repo := hubstore.Repo{HubRepoID: "org/repo"}

	// A read answered "not ready" is cached as unknown...
	_, _ = tips.Tip(t.Context(), repo, "e-1")
	gate <- struct{}{}
	<-woke
	if sha, err := tips.Tip(t.Context(), repo, "e-1"); err != nil || sha != "" {
		t.Fatalf("Tip before the clone completed = %q, %v; want \"\"", sha, err)
	}
	// ...until the clone completes: that wakes the dispatcher, whose next Tip
	// reads again rather than serving the unknown answer for the TTL.
	tips.mirrorReady("org/repo")
	<-woke
	if _, err := tips.Tip(t.Context(), repo, "e-1"); !errors.Is(err, hubdispatch.ErrEpicTipPending) {
		t.Fatalf("Tip after the clone completed err = %v, want a fresh read (ErrEpicTipPending)", err)
	}
	// A read in flight when the clone completes may predate it: its answer
	// is not cached either.
	tips.mirrorReady("org/repo")
	<-woke
	gate <- struct{}{}
	<-woke
	if _, err := tips.Tip(t.Context(), repo, "e-1"); !errors.Is(err, hubdispatch.ErrEpicTipPending) {
		t.Fatalf("Tip after a read that raced the clone err = %v, want a fresh read (ErrEpicTipPending)", err)
	}
	gate <- struct{}{}
	<-woke
	if sha, err := tips.Tip(t.Context(), repo, "e-1"); err != nil || sha != tipSHA {
		t.Fatalf("Tip of the cloned mirror = %q, %v; want %q", sha, err, tipSHA)
	}
}
