// The migration journal: a bounded, versioned, private JSON record of one
// transaction, kept at <MigrationDir>/<RepoKey>.json and replaced atomically.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// Journal phases. The forward transaction runs intent -> staged -> originals-held -> committed;
// a rollback runs rollback-intent -> new-tree-parked -> rolled-back. The terminal phases share
// their spelling with the legacy guard's (config.MigrationPhase*), which treats every other phase
// as unfinished.
const (
	phaseIntent         = "intent"
	phaseStaged         = "staged"
	phaseOriginalsHeld  = "originals-held"
	phaseCommitted      = config.MigrationPhaseCommitted
	phaseRollbackIntent = "rollback-intent"
	phaseNewTreeParked  = "new-tree-parked"
	phaseRolledBack     = config.MigrationPhaseRolledBack
	phaseAborted        = config.MigrationPhaseAborted
)

// maxJournalBytes bounds a journal read. A journal holds identities and generated names only, so
// a few KiB is plenty; anything larger is not one of ours.
const maxJournalBytes = 64 << 10

// recoveryContainerName is the directory, inside the repository's Git common directory, that
// holds one private recovery directory per transaction. The common directory is on the
// checkout's filesystem in the normal layout, git never tracks or cleans it, and every linked
// worktree shares it.
const recoveryContainerName = "shachar-state-recovery"

// recoveredName is the original .scheduler's name inside a transaction's recovery directory.
const recoveredName = "scheduler"

var txPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// rollbackRecord is the rollback part of a journal.
type rollbackRecord struct {
	// Transaction names this rollback; ParkedName is derived from it.
	Transaction string `json:"transaction"`
	// FromPhase is the forward phase the rollback started from.
	FromPhase string `json:"from_phase"`
	// ParkFrom is where the new tree was when the rollback started: "repo" (the committed
	// RepoDir), "stage" (the staging directory) or "" when there was nothing to park.
	ParkFrom string `json:"park_from"`
	// Restore says whether the original .scheduler must be moved back from recovery.
	Restore bool `json:"restore"`
}

// journal is one transaction's durable record. Paths are recorded only to be compared with the
// values recomputed from the checked layout: a journal never chooses where anything happens.
type journal struct {
	Kind         string `json:"kind"`
	Version      int    `json:"version"`
	Phase        string `json:"phase"`
	Transaction  string `json:"transaction"`
	UpdatedAt    string `json:"updated_at"`
	RepoKey      string `json:"repo_key"`
	GitCommonDir string `json:"git_common_dir"`
	SourceRoot   string `json:"source_root"`
	RepoDir      string `json:"repo_dir"`
	HasConfig    bool   `json:"has_config"`
	// Source is the original .scheduler; SourceParent the checkout root holding it.
	Source       ident `json:"source"`
	SourceParent ident `json:"source_parent"`
	// DestinationParent is ~/.shachar/repos (or dirs), where the stage and RepoDir live.
	DestinationParent ident `json:"destination_parent"`
	// EmptyDestination is an existing, empty RepoDir the transaction may remove before commit.
	EmptyDestination ident `json:"empty_destination"`
	// Stage is the staging directory, zero until reserved.
	Stage ident `json:"stage"`
	// RecoveryParent is <common>/shachar-state-recovery; Recovery the transaction's directory.
	RecoveryParent ident           `json:"recovery_parent"`
	Recovery       ident           `json:"recovery"`
	Rollback       *rollbackRecord `json:"rollback,omitempty"`
}

func (j *journal) stageName() string     { return "." + j.RepoKey + ".stage-" + j.Transaction }
func (j *journal) recoveryName() string  { return j.Transaction }
func (j *journal) parkedName() string    { return "." + j.RepoKey + ".parked-" + j.Rollback.Transaction }
func (j *journal) archiveName() string   { return j.RepoKey + "." + j.Transaction + ".json" }
func journalName(l config.Layout) string { return l.RepoKey + ".json" }

// newTransaction returns 128 random bits as lowercase hex.
func newTransaction() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("cannot generate a transaction id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// errNoJournal reports that the layout has no journal.
var errNoJournal = errors.New("no migration journal")

// readJournal loads and checks the layout's journal. It must be a private regular file of a known
// kind and version, and must describe this layout (same repository key, Git common directory and
// destination) with well-formed generated names; anything else is a foreign or corrupt journal and
// is never resumed.
func readJournal(l config.Layout) (*journal, error) {
	path := filepath.Join(l.MigrationDir, journalName(l))
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoJournal
		}
		return nil, fmt.Errorf("%s: the migration journal is not trustworthy: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil || len(data) > maxJournalBytes {
		return nil, fmt.Errorf("%s: the migration journal cannot be read or is too large", path)
	}
	var j journal
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return nil, fmt.Errorf("%s: the migration journal is corrupt (not the expected JSON)", path)
	}
	if j.Kind != config.MigrationJournalKind || j.Version != config.MigrationJournalVersion {
		return nil, fmt.Errorf("%s: the migration journal has an unknown kind or version", path)
	}
	switch {
	case j.RepoKey != l.RepoKey || j.GitCommonDir != l.GitCommonDir || j.RepoDir != l.RepoDir:
		return nil, fmt.Errorf("%s: the migration journal describes another repository or destination; refusing to resume it", path)
	case !txPattern.MatchString(j.Transaction):
		return nil, fmt.Errorf("%s: the migration journal names a malformed transaction", path)
	case j.Rollback != nil && !txPattern.MatchString(j.Rollback.Transaction):
		return nil, fmt.Errorf("%s: the migration journal names a malformed rollback transaction", path)
	case j.Rollback != nil && j.Rollback.ParkFrom != "" && j.Rollback.ParkFrom != parkFromRepo && j.Rollback.ParkFrom != parkFromStage:
		return nil, fmt.Errorf("%s: the migration journal names an unknown rollback source", path)
	}
	switch j.Phase {
	case phaseIntent, phaseStaged, phaseOriginalsHeld, phaseCommitted, phaseAborted:
	case phaseRollbackIntent, phaseNewTreeParked, phaseRolledBack:
		if j.Rollback == nil {
			return nil, fmt.Errorf("%s: the migration journal is in a rollback phase without a rollback record", path)
		}
	default:
		return nil, fmt.Errorf("%s: the migration journal names an unknown phase", path)
	}
	return &j, nil
}

// journalStore writes the journal durably: a private temporary file in the migrations directory,
// fsynced, renamed over the journal, and the directory fsynced. It is used only while the
// migration lock is held.
type journalStore struct {
	dirFd int
	name  string
}

// write installs j as the layout's journal.
func (s journalStore) write(j *journal) error {
	j.Kind, j.Version = config.MigrationJournalKind, config.MigrationJournalVersion
	j.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxJournalBytes {
		return fmt.Errorf("the migration journal would exceed %d bytes", maxJournalBytes)
	}
	tx, err := newTransaction()
	if err != nil {
		return err
	}
	tmp := "." + s.name + "." + tx + ".tmp"
	fd, err := unix.Openat(s.dirFd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot create the journal's temporary file: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = unix.Unlinkat(s.dirFd, tmp, 0)
		}
	}()
	werr := writeAll(fd, data)
	if werr == nil {
		werr = unix.Fsync(fd)
	}
	if cerr := unix.Close(fd); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("cannot write the journal: %w", werr)
	}
	if err := unix.Renameat(s.dirFd, tmp, s.dirFd, s.name); err != nil {
		return fmt.Errorf("cannot install the journal: %w", err)
	}
	ok = true
	if err := unix.Fsync(s.dirFd); err != nil {
		return fmt.Errorf("cannot sync the migrations directory: %w", err)
	}
	return nil
}

// archive moves the current (terminal) journal aside under its transaction's name with one
// no-replace rename, so a new transaction can begin while the old record is kept. A crash after
// the rename leaves only the archive, which the next run sees as "no journal": nothing to redo.
func (s journalStore) archive(j *journal) error {
	if err := renameNoReplace(s.dirFd, s.name, s.dirFd, j.archiveName()); err != nil {
		return fmt.Errorf("cannot keep the previous migration record as %s: %w", j.archiveName(), err)
	}
	return unix.Fsync(s.dirFd)
}

func writeAll(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		data = data[n:]
	}
	return nil
}
