package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

const (
	briefStateFileName = "skill-briefs.json"
	briefLockName      = "skill-briefs.lock"
	briefSchemaVersion = 1

	// DigestPrefixLen is how many hex digits of the skill digest a notice
	// carries.
	DigestPrefixLen = 12
)

// BriefOptions configures BriefOnSkillChange.
type BriefOptions struct {
	// Home is the user's home directory (the brief state's root).
	Home string
	// Now is the clock for briefed_at; zero means time.Now.
	Now time.Time
	// WriteChars types text into the pane of e, through the multiplexer
	// client for e.MuxBackend. It must never reset or clear the pane.
	WriteChars func(e Entry, text string) error
}

// BriefResult reports what BriefOnSkillChange did, by supervisor id.
type BriefResult struct {
	// Briefed received the notice from this call.
	Briefed []string
	// Skipped were already briefed with this digest (by this or another
	// conductor on the host).
	Skipped []string
}

type briefRecord struct {
	Digest    string    `json:"digest"`
	BriefedAt time.Time `json:"briefed_at"`
}

type briefFile struct {
	SchemaVersion int                    `json:"schema_version"`
	Briefed       map[string]briefRecord `json:"briefed"`
}

// Notice is the fixed one-line soft-refresh notice for a supervisor skill
// digest. It carries only the first DigestPrefixLen hex digits of digest, so
// no untrusted text reaches a pane; a digest that is not that much hex is an
// error.
func Notice(digest string) (string, error) {
	d := strings.ToLower(digest)
	if len(d) < DigestPrefixLen || strings.Trim(d, "0123456789abcdef") != "" {
		return "", errors.New("supervisor: skill digest is not hex")
	}
	return "lotan: supervisor skill updated (" + d[:DigestPrefixLen] +
		") — soft refresh in place: re-read .lotan/skills/lotan-supervisor.md and re-run lotan supervisor plugins --json (do not reset context)", nil
}

// BriefOnSkillChange types the soft-refresh notice for digest into each
// entry's pane, once per (supervisor id, digest) across every conductor on
// the host: it holds the host brief lock while it checks, writes and records,
// so concurrent callers with the same digest write exactly once and the rest
// see it as briefed. A supervisor is recorded as briefed only after
// WriteChars returns nil; a failed write is reported in the returned error
// (one wrapped error per failed supervisor) and left unrecorded so a later
// call retries it. Every error is non-fatal to the caller's tick; the result
// is valid alongside it.
func BriefOnSkillChange(o BriefOptions, entries []Entry, digest string) (BriefResult, error) {
	var res BriefResult
	notice, err := Notice(digest)
	if err != nil {
		return res, err
	}
	if len(entries) == 0 {
		return res, nil
	}
	if o.WriteChars == nil {
		return res, errors.New("supervisor: no WriteChars to deliver the brief with")
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	digest = strings.ToLower(digest)

	lock, err := openLocked(config.SupervisorDir(o.Home), briefLockName, true)
	if err != nil {
		return res, err
	}
	defer lock.release()

	state, err := readBriefs(o.Home)
	switch {
	case errors.Is(err, errCorrupt):
		state = emptyBriefs() // a lost record costs at most one repeated notice
	case err != nil:
		return res, err
	}

	var errList []error
	for _, e := range entries {
		if state.Briefed[e.SupervisorID].Digest == digest {
			res.Skipped = append(res.Skipped, e.SupervisorID)
			continue
		}
		if err := o.WriteChars(e, notice); err != nil {
			errList = append(errList, fmt.Errorf("brief supervisor %s: %w", e.SupervisorID, err))
			continue
		}
		state.Briefed[e.SupervisorID] = briefRecord{Digest: digest, BriefedAt: now.UTC()}
		res.Briefed = append(res.Briefed, e.SupervisorID)
		// Record at once: a crash after the write must not repeat it.
		if err := writePrivate(lock.dir, briefStateFileName, state); err != nil {
			errList = append(errList, err)
		}
	}
	return res, errors.Join(errList...)
}

func emptyBriefs() briefFile {
	return briefFile{SchemaVersion: briefSchemaVersion, Briefed: map[string]briefRecord{}}
}

func readBriefs(home string) (briefFile, error) {
	var f briefFile
	path := config.SupervisorBriefStatePath(home)
	raw, err := readPrivate(path)
	if err != nil {
		if isNotExist(err) {
			return emptyBriefs(), nil
		}
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.SchemaVersion != briefSchemaVersion {
		return f, fmt.Errorf("%w: %s is not a schema-%d brief state", errCorrupt, path, briefSchemaVersion)
	}
	if f.Briefed == nil {
		f.Briefed = map[string]briefRecord{}
	}
	return f, nil
}
