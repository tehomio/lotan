// The migration journal: a bounded, versioned, private JSON record of one
// transaction, kept outside every tree it moves and replaced atomically.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package homemigration

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

// Journal phases. The forward transaction runs intent -> staged -> originals-held -> committed;
// a rollback runs rollback-intent -> new-tree-parked -> rolled-back.
const (
	PhaseIntent         = "intent"
	PhaseStaged         = "staged"
	PhaseOriginalsHeld  = "originals-held"
	PhaseCommitted      = "committed"
	PhaseRollbackIntent = "rollback-intent"
	PhaseNewTreeParked  = "new-tree-parked"
	PhaseRolledBack     = "rolled-back"
)

// JournalName is the journal's file name directly under the XDG state base
// ($XDG_STATE_HOME, else ~/.local/state), outside every tree the migration moves.
const JournalName = "lotan-home-migration.json"

const (
	journalKind     = "lotan.home-migration"
	journalVersion  = 1
	maxJournalBytes = 64 << 10
)

// txPattern is a transaction id: a UTC timestamp and 32 random bits.
var txPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)

// journalTree is one tree of a transaction. Parent, From and To are recorded only to be compared
// with the values recomputed from Options: a journal never chooses where anything happens.
type journalTree struct {
	Name   string `json:"name"`
	Parent string `json:"parent"`
	From   string `json:"from"`
	To     string `json:"to"`
	// Source is the original tree's identity; it keeps it as the backup.
	Source ident `json:"source"`
	// Stage is the staged copy's identity, zero until staged; it keeps it once promoted to To.
	Stage ident `json:"stage"`
}

// rollbackRecord is the rollback part of a journal.
type rollbackRecord struct {
	Transaction string `json:"transaction"`
	FromPhase   string `json:"from_phase"`
}

// journal is one transaction's durable record.
type journal struct {
	Kind        string          `json:"kind"`
	Version     int             `json:"version"`
	Phase       string          `json:"phase"`
	Transaction string          `json:"transaction"`
	UpdatedAt   string          `json:"updated_at"`
	Trees       []journalTree   `json:"trees"`
	Rollback    *rollbackRecord `json:"rollback,omitempty"`
}

func stageName(tx string) string               { return ".lotan-migrate-stage-" + tx }
func backupName(from, tx string) string        { return from + ".pre-lotan-backup-" + tx }
func (j *journal) parkedName(to string) string { return to + ".rolled-back-" + j.Rollback.Transaction }

// newTransaction is a UTC timestamp (so the generated names sort and read as times) plus 32
// random bits (so two transactions in one second never collide).
func newTransaction(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("homemigration: cannot generate a transaction id: %w", err)
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:]), nil
}

// errNoJournal reports that there is no journal.
var errNoJournal = errors.New("no migration journal")

// readJournal loads the journal from the state base, refusing a symlink, a non-private file and
// anything that is not a well-formed journal of this kind and version describing these trees.
func readJournal(o Options) (*journal, error) {
	dirFd, ok, err := openAbsDir(o.StateHome)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNoJournal
	}
	defer func() { _ = unix.Close(dirFd) }()
	shown := filepath.Join(o.StateHome, JournalName)
	fd, err := unix.Openat(dirFd, JournalName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, errNoJournal
	case errors.Is(err, unix.ELOOP):
		return nil, unsafePath(shown, "a symbolic link")
	case err != nil:
		return nil, fmt.Errorf("homemigration: open %s: %w", shown, err)
	}
	f := os.NewFile(uintptr(fd), shown)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != ownerUID() || st.Mode&0o077 != 0 {
		return nil, unsafePath(shown, "not a private regular file of this user")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil {
		return nil, fmt.Errorf("homemigration: read %s: %w", shown, err)
	}
	if len(data) > maxJournalBytes {
		return nil, fmt.Errorf("homemigration: %s is larger than any migration journal", shown)
	}
	var j journal
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return nil, fmt.Errorf("homemigration: %s is not a readable migration journal: %w", shown, err)
	}
	if err := j.check(o); err != nil {
		return nil, fmt.Errorf("homemigration: %s: %w", shown, err)
	}
	return &j, nil
}

// check refuses a journal of another kind or version, with malformed generated names, or whose
// trees are not the ones Options describe.
func (j *journal) check(o Options) error {
	if j.Kind != journalKind || j.Version != journalVersion {
		return fmt.Errorf("not a %s v%d journal", journalKind, journalVersion)
	}
	if !txPattern.MatchString(j.Transaction) {
		return errors.New("malformed transaction id")
	}
	switch j.Phase {
	case PhaseIntent, PhaseStaged, PhaseOriginalsHeld, PhaseCommitted:
		if j.Rollback != nil {
			return errors.New("a forward phase carries a rollback record")
		}
	case PhaseRollbackIntent, PhaseNewTreeParked, PhaseRolledBack:
		if j.Rollback == nil || !txPattern.MatchString(j.Rollback.Transaction) {
			return errors.New("a rollback phase lacks a well-formed rollback record")
		}
	default:
		return fmt.Errorf("unknown phase %q", j.Phase)
	}
	specs := map[string]treeSpec{}
	for _, s := range o.specs() {
		specs[s.name] = s
	}
	for _, t := range j.Trees {
		s, ok := specs[t.Name]
		if !ok || s.parent != t.Parent || s.from != t.From || s.to != t.To || t.Source.zero() {
			return fmt.Errorf("its %q tree does not match this home and XDG layout", t.Name)
		}
		delete(specs, t.Name)
	}
	if len(j.Trees) == 0 {
		return errors.New("it records no tree")
	}
	return nil
}

// write replaces the journal atomically: a private temporary file in the state base, fsynced,
// renamed over the journal, and the directory fsynced. The state base is created 0700 if absent.
func (j *journal) write(o Options, phase string, now time.Time) error {
	j.Phase = phase
	j.UpdatedAt = now.UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(o.StateHome, 0o700); err != nil {
		return fmt.Errorf("homemigration: create %s: %w", o.StateHome, err)
	}
	dirFd, ok, err := openAbsDir(o.StateHome)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("homemigration: %s vanished", o.StateHome)
	}
	defer func() { _ = unix.Close(dirFd) }()
	tmp := "." + JournalName + "." + j.Transaction + ".tmp"
	_ = unix.Unlinkat(dirFd, tmp, 0)
	fd, err := unix.Openat(dirFd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("homemigration: write the journal: %w", err)
	}
	f := os.NewFile(uintptr(fd), tmp)
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(dirFd, tmp, dirFd, JournalName)
	}
	if err != nil {
		_ = unix.Unlinkat(dirFd, tmp, 0)
		return fmt.Errorf("homemigration: write the journal: %w", err)
	}
	return unix.Fsync(dirFd)
}
