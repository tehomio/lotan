package usagewriter

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
)

// RecordFileName is the usage-writer record's fixed name inside the private
// Shachar home. It names the last lease holder's repository key, is
// diagnostic only and decides no role.
const RecordFileName = "usage-writer"

// ErrRecordInvalid reports a record that is not a trustworthy private regular
// file or does not hold exactly one 64-lowercase-hex key, or a key WriteRecord
// refuses. Like the lease sentinels, no error this file returns embeds a path,
// a descriptor number or file contents.
var ErrRecordInvalid = errors.New("usagewriter: the usage writer record is not one private repository key")

const (
	recordKeyLen   = 64
	maxRecordBytes = recordKeyLen + 1
)

// validRecordKey reports whether key is exactly 64 lowercase hex digits. It
// mirrors config's repository-key check without importing config.
func validRecordKey(key string) bool {
	if len(key) != recordKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ReadRecord returns the repository key held in the usage-writer record of
// homeRoot, the canonical private ~/.shachar directory (the value Acquire
// takes). An absent record or home is ("", nil); nothing is created. The file
// is opened with fspath.OpenPrivateRegular, whose rule applies unchanged: a
// symlink anywhere on the path, a non-regular, hard-linked or foreign-owned
// file, a file that is not owner-only, or a path outside the private root is
// ErrRecordInvalid, as is any content other than one 64-lowercase-hex key with
// at most one trailing newline. ReadRecord never opens, creates or locks
// LockFileName and never creates the home.
func ReadRecord(homeRoot string) (string, error) {
	f, err := fspath.OpenPrivateRegular(filepath.Join(homeRoot, RecordFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("%w: not a private regular file", ErrRecordInvalid)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil {
		return "", fmt.Errorf("%w: unreadable", ErrRecordInvalid)
	}
	key := strings.TrimSuffix(string(data), "\n")
	if !validRecordKey(key) {
		return "", fmt.Errorf("%w: not one repository key", ErrRecordInvalid)
	}
	return key, nil
}

// WriteRecord replaces the usage-writer record of homeRoot with key and a
// trailing newline, atomically (an exclusive temp file in the same directory,
// fsync, rename, directory fsync) at mode 0600. Only the lease holder calls
// it. It never creates the home, never touches LockFileName, and replaces
// whatever object holds the record's name. A key that is not 64 lowercase hex
// digits is refused with ErrRecordInvalid before any system call; a missing or
// unsafe home is reported as ErrMissing or ErrUnsafe and any other failure as
// ErrUnavailable.
func WriteRecord(homeRoot, key string) error {
	if !validRecordKey(key) {
		return fmt.Errorf("%w: refusing to write a key that is not 64 lowercase hex", ErrRecordInvalid)
	}
	dir, err := fspath.OpenPrivateDir(homeRoot, false)
	if err != nil {
		return fmt.Errorf("usagewriter: cannot write the usage writer record: %w", classifyHome(err))
	}
	defer func() { _ = dir.Close() }()
	err = fspath.WriteFileAt(int(dir.Fd()), RecordFileName, []byte(key+"\n"),
		fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}})
	if err != nil {
		return fmt.Errorf("usagewriter: cannot write the usage writer record: %w", ErrUnavailable)
	}
	return nil
}
