package supervisorrun

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// promptFileExt is the extension of every prompt file; sweepPromptFiles only
// ever removes names carrying it.
const promptFileExt = ".md"

// PromptFileDir is the private (0700) directory holding the prompt files of
// the interactive prompt panes.
func PromptFileDir(home string) string {
	return filepath.Join(config.SupervisorDir(home), "prompts")
}

// PromptFilePath is the private prompt file of the prompt pane for key. The
// name is a hash of the key, so no key byte can steer it out of
// PromptFileDir.
func PromptFilePath(home, key string) string {
	return filepath.Join(PromptFileDir(home), promptFileName(key))
}

func promptFileName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:16] + promptFileExt
}

// writePromptFile atomically writes text as the 0600 prompt file for key in
// the 0700 prompt directory (created when missing; a symlinked or foreign
// directory is refused) and returns its path.
func writePromptFile(home, key, text string) (string, error) {
	dir, err := fspath.OpenPrivateDir(PromptFileDir(home), true)
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	name := promptFileName(key)
	o := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), name, []byte(text), o); err != nil {
		return "", fmt.Errorf("supervisorrun: write prompt file: %w", err)
	}
	return PromptFilePath(home, key), nil
}

// removePromptFile removes the prompt file for key; a missing file or
// directory is success.
func removePromptFile(home, key string) error {
	dir, err := fspath.OpenPrivateDir(PromptFileDir(home), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Unlinkat(int(dir.Fd()), promptFileName(key), 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("supervisorrun: remove prompt file: %w", err)
	}
	return nil
}

// sweepPromptFiles removes every regular *.md file in the prompt directory
// whose name keep does not hold (keep holds promptFileName values). A symlink
// or any other non-regular entry is left alone; a missing directory is
// success.
func sweepPromptFiles(home string, keep map[string]bool) error {
	dir, err := fspath.OpenPrivateDir(PromptFileDir(home), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("supervisorrun: list prompt files: %w", err)
	}
	fd := int(dir.Fd())
	var errs []error
	for _, name := range names {
		if !strings.HasSuffix(name, promptFileExt) || keep[name] {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("supervisorrun: sweep prompt file: %w", err))
		}
	}
	return errors.Join(errs...)
}
