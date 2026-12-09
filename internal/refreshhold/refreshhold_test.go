package refreshhold

import (
	"errors"
	"github.com/tehomio/lotan/internal/config"
	"testing"
	"time"
)

func TestLockExclusionAndRelease(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	release, err := Lock(cfg, "run", 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = Lock(cfg, "run", 120*time.Millisecond)
	if !errors.Is(err, ErrBusy) || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("busy err=%v elapsed=%v", err, time.Since(start))
	}
	done := make(chan error, 1)
	attempted := make(chan struct{}, 1)
	go func() {
		r, e := lock(cfg, "run", 5*time.Second, func() {
			select {
			case attempted <- struct{}{}:
			default:
			}
		})
		if e == nil {
			r()
		}
		done <- e
	}()
	select {
	case <-attempted:
	case err := <-done:
		release()
		t.Fatalf("contender finished before observing contention: %v", err)
	}
	release()
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r, err := Lock(cfg, "run", 0)
	if err != nil {
		t.Fatal(err)
	}
	r()
}
