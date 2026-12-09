package journal

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

func observerClock() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }

func TestObserverSeesEverySuccessfulAppendAndNotFailedOnes(t *testing.T) {
	t.Cleanup(func() { SetObserver(nil) })
	path := filepath.Join(t.TempDir(), "r", "journal.jsonl")

	type call struct {
		path string
		rec  events.Event
	}
	var calls []call
	var lockFailures []string
	SetObserver(func(p string, rec events.Event) {
		calls = append(calls, call{p, rec})
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			lockFailures = append(lockFailures, "open: "+err.Error())
			return
		}
		defer func() {
			if err := f.Close(); err != nil {
				t.Errorf("I/O: %v", err)
			}
		}()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			lockFailures = append(lockFailures, "flock: "+err.Error())
			return
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	})

	var returned []events.Event
	for i := 0; i < 3; i++ {
		rec, err := Append(path, Entry{Actor: "a", Event: "note", Run: "r"}, observerClock)
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		returned = append(returned, rec)
	}
	if len(calls) != 3 {
		t.Fatalf("observer calls = %d, want 3", len(calls))
	}
	for i, c := range calls {
		if c.path != filepath.Clean(path) {
			t.Errorf("call %d path = %q", i, c.path)
		}
		if !reflect.DeepEqual(c.rec, returned[i]) || c.rec.Seq != int64(i+1) {
			t.Errorf("call %d record = %+v, want %+v", i, c.rec, returned[i])
		}
	}

	file := filepath.Join(t.TempDir(), "F")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Append(filepath.Join(file, "journal.jsonl"), Entry{Event: "note"}, observerClock); err == nil {
		t.Fatal("append under a regular file succeeded")
	}
	if len(calls) != 3 {
		t.Fatalf("observer ran for a failed append: %d calls", len(calls))
	}
	if len(lockFailures) != 0 {
		t.Fatalf("lock was held while observer ran: %v", lockFailures)
	}
}

func TestObserverPanicDoesNotFailTheAppend(t *testing.T) {
	var buf bytes.Buffer
	old := stderr
	stderr = &buf
	t.Cleanup(func() { stderr = old; SetObserver(nil) })
	SetObserver(func(string, events.Event) { panic("boom\nsecond") })
	path := filepath.Join(t.TempDir(), "journal.jsonl")

	rec, err := Append(path, Entry{Actor: "a", Event: "note", Run: "r"}, observerClock)
	if err != nil || rec.Seq != 1 {
		t.Fatalf("append = %+v, %v", rec, err)
	}
	got, err := Read(path)
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], rec) {
		t.Fatalf("read = %+v, %v", got, err)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") ||
		!strings.Contains(out, "observer panicked") || !strings.Contains(out, `boom\nsecond`) {
		t.Fatalf("stderr = %q", out)
	}
	rec2, err := Append(path, Entry{Actor: "a", Event: "note", Run: "r"}, observerClock)
	if err != nil || rec2.Seq != 2 {
		t.Fatalf("second append = %+v, %v", rec2, err)
	}
}

func TestSetObserverNilIsANoOp(t *testing.T) {
	t.Cleanup(func() { SetObserver(nil) })
	SetObserver(func(string, events.Event) { t.Error("removed observer was called") })
	SetObserver(nil)
	if _, err := Append(filepath.Join(t.TempDir(), "journal.jsonl"), Entry{Event: "note"}, observerClock); err != nil {
		t.Fatal(err)
	}
}
