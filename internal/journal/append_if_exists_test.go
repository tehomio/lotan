package journal

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func TestAppendIfExists(t *testing.T) {
	entry := Entry{Run: "run-1", Actor: events.ActorWorker, Event: events.WorkerFinished}
	t.Run("present", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "journal")
		if _, err := Append(path, entry, nil); err != nil {
			t.Fatal(err)
		}
		record, err := AppendIfExists(path, entry, nil)
		if err != nil || record.Seq != 2 {
			t.Fatalf("append: record=%+v err=%v", record, err)
		}
		records, err := Read(path)
		if err != nil || len(records) != 2 {
			t.Fatalf("read: %v %v", records, err)
		}
	})
	for _, missingDir := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[missingDir], func(t *testing.T) {
			dir := t.TempDir()
			if missingDir {
				dir = filepath.Join(dir, "removed")
			}
			path := filepath.Join(dir, "journal")
			_, err := AppendIfExists(path, entry, nil)
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("err=%v", err)
			}
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("journal recreated: %v", err)
			}
			if missingDir {
				if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("directory recreated: %v", err)
				}
			}
		})
	}
}
