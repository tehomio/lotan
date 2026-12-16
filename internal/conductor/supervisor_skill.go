// The supervisor-skill baseline: the digest of the supervisor skill surface the
// last tick of this repo's state dir saw, kept in a file so a reload re-exec
// (lotan update) neither forgets it nor mistakes the first tick of the new
// image for a change.
//
// Stdlib only, on purpose: delivering the soft-refresh notice needs
// internal/supervisor, which reaches the Hub, and this package must stay free of
// that. The CLI binds delivery through Seams.NotifySupervisorSkill; all that
// lives here is when to ask for it and when to move the baseline.
//
// The blank line below keeps this header out of package-doc position:
// conductor.go owns this package's doc comment.

package conductor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SupervisorSkillBaselineFile is the baseline's name under the state dir.
const SupervisorSkillBaselineFile = "supervisor-skill-fingerprint"

// SupervisorSkillBaselinePath is where dir keeps the supervisor skill baseline.
func SupervisorSkillBaselinePath(stateDir string) string {
	return filepath.Join(stateDir, SupervisorSkillBaselineFile)
}

// syncSupervisorSkill compares the tick's supervisor skill digest with the
// recorded baseline and, when it moved, asks Seams.NotifySupervisorSkill to
// brief the live supervisors.
//
//   - No digest (no supervisor skill files): nothing to compare, nothing moves.
//   - No baseline yet: the digest becomes the baseline and nobody is briefed,
//     so a first start never sends a spurious refresh.
//   - Same digest: nothing to do, which is what makes a restart silent.
//   - A different digest: the baseline advances once the seam returns without
//     error — delivered or not, since "no live supervisor" is a finished job.
//     A seam error keeps the old baseline so the next tick retries (the
//     delivery's own host-level dedup stops a supervisor that did get the notice
//     from getting it twice); a nil seam just advances.
//
// Never fatal: every failure is one note, said once per distinct failure.
func (c *Conductor) syncSupervisorSkill(digest string) {
	if digest == "" {
		return
	}
	path := SupervisorSkillBaselinePath(c.StateDir)
	baseline, err := readSupervisorSkillBaseline(path)
	if err != nil {
		c.skillWarn(fmt.Sprintf("supervisor skill baseline unreadable: %v", err))
		return
	}
	switch {
	case baseline == digest:
		c.skillWarned = ""
		return
	case baseline != "" && c.Seams.NotifySupervisorSkill != nil:
		if _, err := c.Seams.NotifySupervisorSkill(digest); err != nil {
			c.skillWarn(fmt.Sprintf("supervisor skill update not delivered (will retry): %v", err))
			return
		}
	}
	if err := writeSupervisorSkillBaseline(path, digest); err != nil {
		c.skillWarn(fmt.Sprintf("supervisor skill baseline not saved: %v", err))
		return
	}
	c.skillWarned = ""
}

// skillWarn notifies message unless it is the one just said, so a delivery that
// keeps failing costs one line rather than one per tick.
func (c *Conductor) skillWarn(message string) {
	if message == c.skillWarned {
		return
	}
	c.skillWarned = message
	c.Seams.Notify(message)
}

// readSupervisorSkillBaseline is the recorded digest, "" when there is none. A
// file that is not a regular file, or holds anything but one hex digest, is
// read as none: the next write replaces it, at the cost of one missed notice
// at worst.
func readSupervisorSkillBaseline(path string) (string, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case !info.Mode().IsRegular():
		return "", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest := strings.TrimSpace(string(raw))
	if digest == "" || strings.Trim(digest, "0123456789abcdef") != "" {
		return "", nil
	}
	return digest, nil
}

// writeSupervisorSkillBaseline replaces the baseline atomically (private
// temp file, then rename), so a crash leaves the old digest or the new one.
func writeSupervisorSkillBaseline(path, digest string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, SupervisorSkillBaselineFile+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(digest + "\n")
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		_ = os.Remove(name)
	}
	return werr
}
