package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/baseline"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// maxArchivedRecordBytes caps one archived record.json read; the archive is
// worker-writable, so a planted huge file is skipped rather than read.
const maxArchivedRecordBytes = 4 << 20

// archiveMtimeSlack widens the archive-directory mtime prefilter: a directory
// whose mtime is older than the window by more than this cannot hold a run
// that ended inside it.
const archiveMtimeSlack = 24 * time.Hour

// archivedFactorySource is the standalone Layer 3 reader
// (supervisorflows.DevOpsFactorySource). It mirrors the hub's
// HubFactoryVelocitySource over the runs Lotan archived locally instead of
// hub leases and drains: each archive directory under the repository's
// [state]/archive yields a run record (record.json, else the shared fold of
// its journal and summary.json, never written back), and over the last
// devops.DefaultSLOWindow
//
//   - BuildWallP90Seconds is the p90 wall clock of the Build runs that
//     completed;
//   - RetryWasteRatio is the wall time of the Build runs that did not
//     complete (exhausted, blocked, abandoned, superseded: lost retries) over
//     all finished Build wall time;
//   - CIMergeWaitP90Seconds is the p90 of the ci_merge_wait time class of the
//     Build runs that waited on CI and merge;
//   - Samples counts the finished Build runs.
//
// Archives are immutable once moved, so a parsed archive is cached by path.
type archivedFactorySource struct {
	// archiveDir returns the archive root of t, "" when t has none.
	archiveDir func(t supervisorflows.DevOpsTarget) string
	// phases loads the bundled phase declarations the fold needs.
	phases func() (runrecord.PhaseMap, error)

	mu    sync.Mutex
	cache map[string]archivedRun
}

var _ supervisorflows.DevOpsFactorySource = (*archivedFactorySource)(nil)

// archivedRun is the part of a run record the velocity reads. usable is false
// for an archive that is not a finished Build run.
type archivedRun struct {
	usable      bool
	ended       time.Time
	wallSeconds float64
	completed   bool
	ciWait      float64
}

func newArchivedFactorySource(kit *standaloneDevOpsKit) *archivedFactorySource {
	return &archivedFactorySource{
		archiveDir: func(t supervisorflows.DevOpsTarget) string {
			kit.mu.Lock()
			cfg, ok := kit.configs[t.HubRepoID]
			kit.mu.Unlock()
			if !ok {
				return ""
			}
			return cfg.ArchiveDir()
		},
		phases: baseline.PhaseMap,
	}
}

// Velocity implements supervisorflows.DevOpsFactorySource.
func (s *archivedFactorySource) Velocity(_ context.Context, t supervisorflows.DevOpsTarget, now time.Time) (supervisorflows.DevOpsFactoryVelocity, error) {
	var v supervisorflows.DevOpsFactoryVelocity
	root := s.archiveDir(t)
	if root == "" {
		return v, errors.New("factory velocity: no archive directory for the repository")
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return v, nil
	}
	if err != nil {
		return v, fmt.Errorf("factory velocity: read archive: %w", err)
	}
	since := now.Add(-devops.DefaultSLOWindow)
	seen := make(map[string]bool, len(entries))
	defer func() { s.forget(root, seen) }()
	var builds, waits []float64
	var total, wasted float64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		seen[dir] = true
		if info, err := e.Info(); err == nil && info.ModTime().Before(since.Add(-archiveMtimeSlack)) {
			continue
		}
		r := s.load(dir)
		if !r.usable || r.ended.Before(since) || r.ended.After(now) {
			continue
		}
		v.Samples++
		total += r.wallSeconds
		if !r.completed {
			wasted += r.wallSeconds
			continue
		}
		builds = append(builds, r.wallSeconds)
		if r.ciWait > 0 {
			waits = append(waits, r.ciWait)
		}
	}
	if len(builds) > 0 {
		v.BuildWallP90Seconds = devops.Percentile(builds, 0.9)
	}
	if len(waits) > 0 {
		v.CIMergeWaitP90Seconds = devops.Percentile(waits, 0.9)
	}
	if total > 0 {
		v.RetryWasteRatio = wasted / total
	}
	return v, nil
}

// forget drops the cached archives of root that are no longer listed, so the
// cache follows the archive's pruning.
func (s *archivedFactorySource) forget(root string, seen map[string]bool) {
	prefix := root + string(filepath.Separator)
	s.mu.Lock()
	defer s.mu.Unlock()
	for dir := range s.cache {
		if strings.HasPrefix(dir, prefix) && !seen[dir] {
			delete(s.cache, dir)
		}
	}
}

// load returns the cached run of one archive directory, parsing it on first
// sight. An unreadable archive is cached as unusable.
func (s *archivedFactorySource) load(dir string) archivedRun {
	s.mu.Lock()
	r, ok := s.cache[dir]
	s.mu.Unlock()
	if ok {
		return r
	}
	rec, ok, transient := s.record(dir)
	if transient {
		// A read error that may clear (EACCES, EMFILE, ...) is retried next tick.
		return archivedRun{}
	}
	if ok && rec.Workflow == runrecord.WorkflowBuild && !rec.EndedAt.IsZero() &&
		validSeconds(rec.WallSeconds) && (rec.Time.CIMergeWait == nil || validSeconds(*rec.Time.CIMergeWait)) {
		r = archivedRun{
			usable:      true,
			ended:       rec.EndedAt,
			wallSeconds: rec.WallSeconds,
			completed:   rec.Outcome == runrecord.OutcomeCompleted,
		}
		if rec.Time.CIMergeWait != nil {
			r.ciWait = *rec.Time.CIMergeWait
		}
	}
	s.mu.Lock()
	if s.cache == nil {
		s.cache = map[string]archivedRun{}
	}
	s.cache[dir] = r
	s.mu.Unlock()
	return r
}

// validSeconds reports whether v is a usable duration: finite and not negative.
func validSeconds(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

// record reads dir's record.json, else folds its journal and summary.json
// without writing anything back. transient is true for a read error that may
// clear on its own, which the caller must not cache as a verdict on the archive.
func (s *archivedFactorySource) record(dir string) (rec runrecord.Record, ok, transient bool) {
	body, err := readArchivedRecord(filepath.Join(dir, archive.RecordFilename))
	if err == nil {
		rec, err := runrecord.Unmarshal(body)
		return rec, err == nil, false
	}
	if errors.Is(err, errArchivedRecordUnusable) || errors.Is(err, syscall.ELOOP) {
		return runrecord.Record{}, false, false
	}
	if !errors.Is(err, os.ErrNotExist) {
		return runrecord.Record{}, false, true
	}
	phases, err := s.phases()
	if err != nil {
		return runrecord.Record{}, false, true
	}
	rec, err = baseline.FoldArchiveDir(dir, phases)
	if err != nil {
		return runrecord.Record{}, false, !errors.Is(err, os.ErrNotExist)
	}
	return rec, true, false
}

// errArchivedRecordUnusable marks a record.json that is not a regular file or
// is oversize: a definitive verdict, unlike an I/O error.
var errArchivedRecordUnusable = errors.New("not a usable regular file")

// readArchivedRecord reads path when it is a regular file of at most
// maxArchivedRecordBytes, refusing a symlink or special file without a
// blocking open.
func readArchivedRecord(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchivedRecordBytes {
		return nil, errArchivedRecordUnusable
	}
	return io.ReadAll(io.LimitReader(f, maxArchivedRecordBytes))
}
