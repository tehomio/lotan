// The run record left beside a finished run's journal.
//
// The package doc comment lives in archive.go.

package archive

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// RecordFilename is the name the run record always takes inside the run
// directory.
const RecordFilename = "record.json"

// recordMode is the file mode of record.json: the one WriteSummaryWith gives
// summary.json.
const recordMode fs.FileMode = 0o644

// ErrRecordExists is returned, wrapped, by WriteRecord when the run directory
// already holds a record.json.
var ErrRecordExists = errors.New("record.json already exists")

// WriteRecord writes body, an encoded run record, as record.json in runDir and
// returns its path. The body lands in a temporary file in runDir first and is
// then linked into place, so a reader never sees a partial record.json. An
// existing record.json is never replaced: WriteRecord returns an error
// wrapping ErrRecordExists and leaves the file as it was. Like WriteSummary it
// does not create runDir.
func WriteRecord(runDir string, body []byte) (string, error) {
	path := joinPath(runDir, RecordFilename)
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("write record %s: %w", path, ErrRecordExists)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(runDir, ".record-*.tmp")
	if err != nil {
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	if err := os.Chmod(name, recordMode); err != nil {
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	// A hard link fails when the name exists, so a record.json that appears
	// after the check above is still never replaced.
	if err := os.Link(name, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("write record %s: %w", path, ErrRecordExists)
		}
		return "", fmt.Errorf("write record %s: %w", path, err)
	}
	return path, nil
}
