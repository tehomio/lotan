// Backfill archived scheduler journals through the shared run-record fold.

package baseline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
)

const maxArchiveInput = 4 << 20

var bundledPhases = sync.OnceValues(runrecord.BundledPhases)

// PhaseMap loads the bundled formula phase declarations once. Each declaration
// identifies the payload-relative formula path and its content hash.
func PhaseMap() (runrecord.PhaseMap, error) { return bundledPhases() }

// FoldArchiveDir backfills a scheduler record without modifying the archive.
// Missing, unusable or malformed optional inputs are left to the fold as gaps.
func FoldArchiveDir(dir string, phases runrecord.PhaseMap) (runrecord.Record, error) {
	ev, err := journal.Read(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return runrecord.Record{}, err
	}
	return runrecord.Fold(ev, runrecord.Inputs{
		Origin:      runrecord.OriginScheduler,
		Derived:     true,
		Phases:      phases,
		Summary:     archiveObject(dir, "summary.json"),
		FoldedUsage: archiveObject(dir, "worker-usage.folded.json"),
	}), nil
}

func archiveObject(dir, name string) map[string]any {
	body, err := readRegular(filepath.Join(dir, name), maxArchiveInput)
	if err != nil {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var obj map[string]any
	if err := d.Decode(&obj); err != nil || d.Decode(new(any)) != io.EOF {
		return nil
	}
	return obj
}

// readRegular rejects a symlink or special file before reading, without an
// Lstat/Open race or a blocking open on a FIFO substituted at the path.
func readRegular(path string, maxBytes int64) (body []byte, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	body, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return body, err
}

// WriteRecordIfAbsent publishes a private record.json atomically, leaving any
// existing file, directory or symlink at that name untouched.
func WriteRecordIfAbsent(dir string, rec runrecord.Record) (written bool, err error) {
	path := filepath.Join(dir, archive.RecordFilename)
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	body, err := runrecord.Marshal(rec)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".record-*.tmp")
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, os.Remove(tmp.Name())) }()
	if err := writeAndSync(tmp, body); err != nil {
		return false, err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func writeAndSync(f *os.File, body []byte) (err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.Write(body); err != nil {
		return err
	}
	return f.Sync()
}
